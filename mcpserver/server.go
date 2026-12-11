package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"log/slog"
	"math"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/panda-use/pandause/driver"
	"github.com/panda-use/pandause/engine"
	"github.com/panda-use/pandause/graph"
)

const (
	maxLLMImgWidth       = 1280
	maxLLMPNGBytes       = 150 * 1024
	llmJPEGQuality       = 82
	maxBatchInlineImages = 4
)

type runInput struct {
	App            string              `json:"app" jsonschema:"target application name, bundle ID, or website domain"`
	Goal           string              `json:"goal" jsonschema:"reusable goal name (e.g. 'send email', 'approve expense')"`
	URL            string              `json:"url,omitempty" jsonschema:"optional web URL to open in Chrome or Safari"`
	Browser        string              `json:"browser,omitempty" jsonschema:"browser override"`
	Params         map[string]string   `json:"params,omitempty" jsonschema:"runtime values keyed by exact recipe slots"`
	ParamsList     []map[string]string `json:"params_list,omitempty" jsonschema:"optional list of parameter sets to replay in a single call (reusing one tab on Safari) once the goal is learned"`
	Concurrency    int                 `json:"concurrency,omitempty" jsonschema:"parallel tabs (default 4, max 8)"`
	Screenshot     bool                `json:"screenshot,omitempty" jsonschema:"attach screenshot, up to 4 images per batch"`
	SaveScreenshot string              `json:"save_screenshot,omitempty" jsonschema:"optional file path to save PNG screenshot directly to disk"`
}

type actStep struct {
	App       string  `json:"app,omitempty" jsonschema:"optional target app name or domain to switch to before acting"`
	URL       string  `json:"url,omitempty" jsonschema:"optional web URL to open when switching apps or navigating"`
	Action    string  `json:"action,omitempty" jsonschema:"action on the current observation"`
	Index     *int    `json:"index,omitempty" jsonschema:"element index [N] from keypoints"`
	ToIndex   *int    `json:"to_index,omitempty" jsonschema:"drop target index [N] for drag"`
	X         float64 `json:"x,omitempty" jsonschema:"normalized x (0..1) when clicking/dragging without index"`
	Y         float64 `json:"y,omitempty" jsonschema:"normalized y (0..1) when clicking/dragging without index"`
	ToX       float64 `json:"to_x,omitempty" jsonschema:"normalized drag target x (0..1)"`
	ToY       float64 `json:"to_y,omitempty" jsonschema:"normalized drag target y (0..1)"`
	DeltaY    float64 `json:"delta_y,omitempty" jsonschema:"scroll delta (positive scrolls down, negative scrolls up)"`
	Input     string  `json:"input,omitempty" jsonschema:"value for type (text), hotkey (keys), select (option), open (URL), or wait (seconds); always use input, never text"`
	ParamSlot string  `json:"param_slot,omitempty" jsonschema:"parameter slot name to record in recipe instead of input (e.g. email, query)"`
}

func (s actStep) toEngine() engine.ActStep {
	return engine.ActStep{
		App:       s.App,
		URL:       s.URL,
		Action:    s.Action,
		Index:     s.Index,
		ToIndex:   s.ToIndex,
		X:         s.X,
		Y:         s.Y,
		ToX:       s.ToX,
		ToY:       s.ToY,
		DeltaY:    int(math.Round(s.DeltaY)),
		Input:     s.Input,
		ParamSlot: s.ParamSlot,
	}
}

type actInput struct {
	SessionID string `json:"session_id" jsonschema:"session_id returned by run"`
	actStep
	Steps          []actStep `json:"steps,omitempty" jsonschema:"optional ordered batch of actions to execute before returning"`
	Resume         *bool     `json:"resume,omitempty" jsonschema:"auto-resume remaining recipe steps when repairing a paused replay (default true)"`
	Screenshot     bool      `json:"screenshot,omitempty" jsonschema:"attach screenshot in response"`
	SaveScreenshot string    `json:"save_screenshot,omitempty" jsonschema:"optional file path to save PNG screenshot directly to disk"`
}

type observeInput struct {
	SessionID      string   `json:"session_id,omitempty" jsonschema:"active session_id from run to observe without opening a new tab"`
	App            string   `json:"app,omitempty" jsonschema:"target application name, bundle ID, or website"`
	URL            string   `json:"url,omitempty" jsonschema:"optional web URL to open in Chrome or Safari"`
	URLs           []string `json:"urls,omitempty" jsonschema:"optional list of web URLs to observe in parallel tabs"`
	Browser        string   `json:"browser,omitempty" jsonschema:"browser override"`
	Concurrency    int      `json:"concurrency,omitempty" jsonschema:"max parallel tabs for urls batch (default 4, max 8)"`
	Screenshot     bool     `json:"screenshot,omitempty" jsonschema:"attach screenshot"`
	SaveScreenshot string   `json:"save_screenshot,omitempty" jsonschema:"optional file path or directory to save PNG screenshot directly to disk"`
}

type extractInput struct {
	observeInput
	MaxChars int `json:"max_chars,omitempty" jsonschema:"max output characters per page (default 20000, max 120000)"`
	Offset   int `json:"offset,omitempty" jsonschema:"character offset for paged results"`
}

type evaluateInput struct {
	extractInput
	JS string `json:"js" jsonschema:"JavaScript to execute in the page"`
}

type markGoalInput struct {
	SessionID string `json:"session_id" jsonschema:"active session_id; extract page data first if needed"`
	Goal      string `json:"goal,omitempty" jsonschema:"optional goal name override"`
	OK        *bool  `json:"ok,omitempty" jsonschema:"true (default) saves recorded step recipe and closes session; false rejects and closes session"`
}

type graphInfoInput struct {
	App string `json:"app,omitempty" jsonschema:"filter by app"`
}

type graphInfo struct {
	Apps []graph.Stats `json:"apps"`
}

type closeInput struct {
	SessionID string `json:"session_id"`
}

func schema[T any](overrides map[reflect.Type]*jsonschema.Schema) *jsonschema.Schema {
	s, err := jsonschema.For[T](&jsonschema.ForOptions{TypeSchemas: overrides})
	if err != nil {
		panic(err)
	}
	if browser := s.Properties["browser"]; browser != nil {
		browser.Enum = []any{"chrome", "safari"}
	}
	return s
}

func New(eng *engine.Engine, store *graph.Store, versions ...string) *mcp.Server {
	version := driver.Version
	if len(versions) > 0 {
		version = versions[0]
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "pandause", Version: version}, nil)

	result := schema[engine.Result](map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[engine.BatchRunResult](): {Type: "object"}})
	runs := schema[engine.BatchRunResult](map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[engine.Result](): {Type: "object"}})
	observations := schema[engine.BatchObserveResult](map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[engine.ObserveItem](): {Type: "object"}})
	actions := schema[actInput](nil)
	choices := []any{"click", "double_click", "triple_click", "right_click", "hover", "type", "select", "scroll", "drag", "hotkey", "open", "wait", "switch", "observe", "dialog_accept", "dialog_dismiss"}
	actions.Properties["action"].Enum = choices
	actions.Properties["steps"].Items.Properties["action"].Enum = choices
	writes := &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)}
	inspect := &mcp.ToolAnnotations{OpenWorldHint: new(true), DestructiveHint: new(false)}
	mcp.AddTool(s, &mcp.Tool{
		Name: "run", Annotations: writes, InputSchema: schema[runInput](nil),
		OutputSchema: &jsonschema.Schema{Type: "object", AnyOf: []*jsonschema.Schema{result, runs}},
		Description:  "Run a goal. On need_decision teach with act then mark_goal. Check verified before relying on completion. Batch rows start at 1. For repeated tasks use params_list with exact slot names, teach once and inspect items and review.session_id for pauses.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in runInput) (*mcp.CallToolResult, any, error) {
		req := engine.RunRequest{
			App:            in.App,
			URL:            in.URL,
			Browser:        in.Browser,
			Goal:           in.Goal,
			Params:         in.Params,
			Screenshot:     in.Screenshot,
			SaveScreenshot: in.SaveScreenshot,
		}
		if len(in.ParamsList) > 0 {
			res, err := eng.RunBatch(ctx, req, in.ParamsList, in.Concurrency)
			if err != nil {
				return nil, nil, err
			}
			if res.Teach != nil {
				return formatResult(*res.Teach, "", in.Screenshot || in.SaveScreenshot == "")
			}
			return response(res, batchImages(&res, nil))
		}
		res, err := eng.Run(ctx, req)
		if err != nil {
			return nil, nil, err
		}
		return formatResult(res, "", in.Screenshot || (res.Status == "need_decision" && in.SaveScreenshot == ""))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "act", Annotations: writes, InputSchema: actions, OutputSchema: result,
		Description: "Act by index or normalized coordinates. Use input, never text. Set param_slot for variable values or rows. Chrome dialogs require dialog_accept or dialog_dismiss. On native macOS open menus with click and click the desired option.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in actInput) (*mcp.CallToolResult, any, error) {
		steps := make([]engine.ActStep, len(in.Steps))
		for i, st := range in.Steps {
			steps[i] = st.toEngine()
		}
		res, err := eng.Act(ctx, engine.ActRequest{
			SessionID:  in.SessionID,
			ActStep:    in.actStep.toEngine(),
			Steps:      steps,
			Resume:     in.Resume == nil || *in.Resume,
			Screenshot: in.Screenshot || in.SaveScreenshot != "",
		})
		if err != nil {
			return nil, nil, err
		}
		return formatResult(res, in.SaveScreenshot, in.Screenshot || (res.Status == "need_decision" && in.SaveScreenshot == ""))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "observe", Annotations: inspect, InputSchema: schema[observeInput](nil),
		OutputSchema: &jsonschema.Schema{Type: "object", AnyOf: []*jsonschema.Schema{result, observations}},
		Description:  "Observe an app, a web page, or a batch of URLs in parallel tabs as compact UI keypoints and check whether they match known states.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in observeInput) (*mcp.CallToolResult, any, error) {
		wantImg := in.Screenshot || in.SaveScreenshot != ""
		if in.SessionID != "" {
			res, err := eng.ObserveSession(ctx, in.SessionID, wantImg)
			if err != nil {
				return nil, nil, err
			}
			return formatResult(res, in.SaveScreenshot, in.Screenshot)
		}
		target := driver.Target{App: in.App, URL: in.URL, Browser: in.Browser}
		if len(in.URLs) > 0 {
			res, err := eng.ObserveBatch(ctx, target, in.URLs, in.Concurrency, wantImg)
			if err != nil {
				return nil, nil, err
			}
			return formatBatchObserve(res, in.SaveScreenshot, in.Screenshot)
		}
		res, err := eng.Observe(ctx, target, wantImg)
		if err != nil {
			return nil, nil, err
		}
		return formatResult(res, in.SaveScreenshot, in.Screenshot)
	})

	extract := func(ctx context.Context, in extractInput, js string) (*mcp.CallToolResult, any, error) {
		res, err := eng.Extract(ctx, engine.ExtractRequest{
			SessionID: in.SessionID, App: in.App, URL: in.URL, URLs: in.URLs, Browser: in.Browser, JS: js,
			MaxChars: in.MaxChars, Offset: in.Offset, Concurrency: in.Concurrency, Screenshot: in.Screenshot || in.SaveScreenshot != "",
		})
		if err != nil {
			return nil, nil, err
		}
		return formatExtract(res, in.SaveScreenshot, in.Screenshot)
	}
	extracted := schema[engine.ExtractResult](nil)
	mcp.AddTool(s, &mcp.Tool{
		Name: "extract", Annotations: inspect, InputSchema: schema[extractInput](nil), OutputSchema: extracted,
		Description: "Web pages only (not desktop apps). Read text, tables, links and JSON-LD from a session, URL or parallel urls. Continue at next_offset. Join paged JSON chunks before decoding.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in extractInput) (*mcp.CallToolResult, any, error) {
		return extract(ctx, in, "")
	})
	evaluate := schema[evaluateInput](nil)
	for _, prop := range []string{"urls", "concurrency", "offset"} {
		delete(evaluate.Properties, prop)
	}
	mcp.AddTool(s, &mcp.Tool{
		Name: "evaluate", Annotations: writes, InputSchema: evaluate, OutputSchema: extracted,
		Description: "Execute JavaScript once in a web session or a single URL. Can modify the page and send requests with the browser's credentials.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in evaluateInput) (*mcp.CallToolResult, any, error) {
		if strings.TrimSpace(in.JS) == "" {
			return nil, nil, errors.New("js required")
		}
		if (in.SessionID == "") == (in.URL == "") {
			return nil, nil, errors.New("provide exactly one of session_id and url")
		}
		return extract(ctx, in.extractInput, in.JS)
	})
	mcp.AddTool(s, &mcp.Tool{
		Name: "mark_goal", Annotations: writes, OutputSchema: result,
		Description: "After need_decision and act, verify the outcome before saving. Use ok=false to reject. Closes the session and on success resumes any pending batch.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in markGoalInput) (*mcp.CallToolResult, any, error) {
		res, err := eng.MarkGoal(ctx, in.SessionID, in.Goal, in.OK == nil || *in.OK)
		if err != nil {
			return nil, nil, err
		}
		return formatResult(res, "", false)
	})
	mcp.AddTool(s, &mcp.Tool{
		Name: "close_session", Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false), DestructiveHint: new(true)},
		Description: "Release a session without learning or rejecting its recipe.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in closeInput) (*mcp.CallToolResult, closeInput, error) {
		return nil, in, eng.CloseSession(in.SessionID)
	})
	mcp.AddTool(s, &mcp.Tool{
		Name: "graph_info", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
		Description: "Inspect learned goals and state statistics.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in graphInfoInput) (*mcp.CallToolResult, graphInfo, error) {
		return nil, graphInfo{Apps: store.Stats(in.App)}, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name: "graph_reset", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true, OpenWorldHint: new(false)},
		Description: "Delete learned state and recipes for an app or for all apps if omitted.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in graphInfoInput) (*mcp.CallToolResult, graphInfo, error) {
		if err := store.Reset(in.App); err != nil {
			return nil, graphInfo{}, err
		}
		return nil, graphInfo{Apps: store.Stats(in.App)}, nil
	})
	return s
}

func encodeLLMImage(raw []byte) ([]byte, string) {
	src, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return raw, "image/png"
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return raw, "image/png"
	}
	if w <= maxLLMImgWidth && len(raw) <= maxLLMPNGBytes {
		if format == "jpeg" {
			return raw, "image/jpeg"
		}
		return raw, "image/png"
	}
	out := src
	if w > maxLLMImgWidth {
		nw := maxLLMImgWidth
		nh := max(1, h*nw/w)
		out = downscaleBilinear(src, nw, nh)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: llmJPEGQuality}); err != nil {
		slog.Warn("encode llm jpeg", "err", err)
		return raw, "image/png"
	}
	return buf.Bytes(), "image/jpeg"
}

func toPix(src image.Image) ([]uint8, int) {
	switch s := src.(type) {
	case *image.RGBA:
		if s.Rect.Min == (image.Point{}) {
			return s.Pix, s.Stride
		}
	case *image.NRGBA:
		if s.Rect.Min == (image.Point{}) {
			return s.Pix, s.Stride
		}
	}
	b := src.Bounds()
	rgba := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	return rgba.Pix, rgba.Stride
}

func downscaleBilinear(src image.Image, nw, nh int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	pix, stride := toPix(src)
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	denX, denY := float64(max(1, nw-1)), float64(max(1, nh-1))
	for dy := range nh {
		sy := float64(dy) * float64(h-1) / denY
		y0, y1 := int(sy), min(int(sy)+1, h-1)
		wy := uint32((sy - float64(y0)) * 256)
		iy, drow := 256-wy, dy*dst.Stride
		for dx := range nw {
			sx := float64(dx) * float64(w-1) / denX
			x0, x1 := int(sx), min(int(sx)+1, w-1)
			wx := uint32((sx - float64(x0)) * 256)
			ix := 256 - wx
			w00, w10, w01, w11 := ix*iy, wx*iy, ix*wy, wx*wy
			o00, o10, o01, o11 := y0*stride+x0*4, y0*stride+x1*4, y1*stride+x0*4, y1*stride+x1*4
			o := drow + dx*4
			dst.Pix[o] = uint8((uint32(pix[o00])*w00 + uint32(pix[o10])*w10 + uint32(pix[o01])*w01 + uint32(pix[o11])*w11) >> 16)
			dst.Pix[o+1] = uint8((uint32(pix[o00+1])*w00 + uint32(pix[o10+1])*w10 + uint32(pix[o01+1])*w01 + uint32(pix[o11+1])*w11) >> 16)
			dst.Pix[o+2] = uint8((uint32(pix[o00+2])*w00 + uint32(pix[o10+2])*w10 + uint32(pix[o01+2])*w01 + uint32(pix[o11+2])*w11) >> 16)
			dst.Pix[o+3] = 255
		}
	}
	return dst
}

func imageContent(raw []byte) *mcp.ImageContent {
	data, mime := encodeLLMImage(raw)
	return &mcp.ImageContent{Data: data, MIMEType: mime}
}

func batchShotPath(savePath string, idx, total int) string {
	p := strings.TrimSpace(savePath)
	isPNG := strings.HasSuffix(strings.ToLower(p), ".png")
	if total == 1 && isPNG {
		return p
	}
	dir := p
	if isPNG {
		dir = p[:len(p)-4]
	}
	return filepath.Join(dir, fmt.Sprintf("%02d.png", idx+1))
}

func response(value any, images [][]byte) (*mcp.CallToolResult, any, error) {
	var content []mcp.Content
	for _, img := range images {
		if len(img) == 0 {
			continue
		}
		if len(content) == 0 {
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, nil, err
			}
			content = append(content, &mcp.TextContent{Text: string(raw)})
		}
		content = append(content, imageContent(img))
		if len(content) > maxBatchInlineImages {
			break
		}
	}
	return &mcp.CallToolResult{Content: content}, value, nil
}

func batchImages(batch *engine.BatchRunResult, images [][]byte) [][]byte {
	if batch != nil {
		for _, item := range batch.Items {
			images = append(images, item.ImagePNG)
		}
	}
	return images
}

func formatResult(res engine.Result, savePath string, attachImage bool) (*mcp.CallToolResult, any, error) {
	if savePath != "" && res.ScreenshotPath == "" && len(res.ImagePNG) > 0 {
		res.ScreenshotPath = engine.SavePNG(savePath, res.ImagePNG)
	}
	var images [][]byte
	if attachImage {
		images = append(images, res.ImagePNG)
	}
	return response(res, batchImages(res.Batch, images))
}

func formatExtract(res engine.ExtractResult, savePath string, attachImage bool) (*mcp.CallToolResult, any, error) {
	var images [][]byte
	save := func(img []byte, i int, path *string) {
		if savePath != "" && len(img) > 0 {
			*path = engine.SavePNG(batchShotPath(savePath, i, max(1, len(res.Items))), img)
		}
		if attachImage {
			images = append(images, img)
		}
	}
	save(res.ImagePNG, 0, &res.ScreenshotPath)
	for i, item := range res.Items {
		save(item.ImagePNG, i, &res.Items[i].ScreenshotPath)
	}
	return response(res, images)
}

func formatBatchObserve(res engine.BatchObserveResult, savePath string, attachImage bool) (*mcp.CallToolResult, any, error) {
	var images [][]byte
	for i, item := range res.Items {
		if item.Result == nil {
			continue
		}
		if savePath != "" && len(item.ImagePNG) > 0 {
			result := *item.Result
			result.ScreenshotPath = engine.SavePNG(batchShotPath(savePath, i, len(res.Items)), item.ImagePNG)
			res.Items[i].Result = &result
		}
		if attachImage {
			images = append(images, item.ImagePNG)
		}
	}
	return response(res, images)
}
