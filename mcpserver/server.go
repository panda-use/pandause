package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"log/slog"
	"math"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wileai/stategraph-mcp/driver"
	"github.com/wileai/stategraph-mcp/engine"
	"github.com/wileai/stategraph-mcp/graph"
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
	Browser        string              `json:"browser,omitempty" jsonschema:"optional browser: chrome (default) or safari"`
	Params         map[string]string   `json:"params,omitempty" jsonschema:"ephemeral runtime parameter values (never stored in graph; optional match key narrows item/row selection)"`
	ParamsList     []map[string]string `json:"params_list,omitempty" jsonschema:"optional list of parameter sets to replay in a single call (reusing one tab on Safari) once the goal is learned"`
	Concurrency    int                 `json:"concurrency,omitempty" jsonschema:"max parallel tabs for params_list batch (default 4, max 8; keep default—loads run in parallel while clicks/typing serialize safely)"`
	Screenshot     bool                `json:"screenshot,omitempty" jsonschema:"attach PNG screenshot even when done"`
	SaveScreenshot string              `json:"save_screenshot,omitempty" jsonschema:"optional file path to save PNG screenshot directly to disk"`
}

type actStep struct {
	App       string  `json:"app,omitempty" jsonschema:"optional target app name or domain to switch to before acting"`
	URL       string  `json:"url,omitempty" jsonschema:"optional web URL to open when switching apps or navigating"`
	Action    string  `json:"action,omitempty" jsonschema:"click, double_click, triple_click, right_click, hover, type, select, scroll, drag, hotkey, open, wait, or switch"`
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
	Screenshot     bool      `json:"screenshot,omitempty" jsonschema:"attach PNG screenshot in response"`
	SaveScreenshot string    `json:"save_screenshot,omitempty" jsonschema:"optional file path to save PNG screenshot directly to disk"`
}

type observeInput struct {
	SessionID      string   `json:"session_id,omitempty" jsonschema:"active session_id from run to observe without opening a new tab"`
	App            string   `json:"app,omitempty" jsonschema:"target application name, bundle ID, or website"`
	URL            string   `json:"url,omitempty" jsonschema:"optional web URL to open in Chrome or Safari"`
	URLs           []string `json:"urls,omitempty" jsonschema:"optional list of web URLs to observe in parallel tabs"`
	Browser        string   `json:"browser,omitempty" jsonschema:"optional browser: chrome (default) or safari"`
	Concurrency    int      `json:"concurrency,omitempty" jsonschema:"max parallel tabs for urls batch (default 4, max 8)"`
	Screenshot     bool     `json:"screenshot,omitempty" jsonschema:"attach PNG screenshot"`
	SaveScreenshot string   `json:"save_screenshot,omitempty" jsonschema:"optional file path or directory to save PNG screenshot directly to disk"`
}

type extractInput struct {
	SessionID      string   `json:"session_id,omitempty" jsonschema:"active session_id from run to extract from without opening a new tab"`
	App            string   `json:"app,omitempty" jsonschema:"target website or browser when session_id is omitted"`
	URL            string   `json:"url,omitempty" jsonschema:"web URL to open and extract from"`
	URLs           []string `json:"urls,omitempty" jsonschema:"list of web URLs to open and extract in parallel tabs"`
	Browser        string   `json:"browser,omitempty" jsonschema:"optional browser: chrome (default) or safari"`
	JS             string   `json:"js,omitempty" jsonschema:"optional sync or async JavaScript expression or body to run in the page; omit for built-in structured extraction (text, tables, links, json_ld)"`
	MaxChars       int      `json:"max_chars,omitempty" jsonschema:"max output characters per page (default 20000, max 120000)"`
	Concurrency    int      `json:"concurrency,omitempty" jsonschema:"max parallel tabs for urls batch (default 4, max 8)"`
	Screenshot     bool     `json:"screenshot,omitempty" jsonschema:"attach PNG screenshot"`
	SaveScreenshot string   `json:"save_screenshot,omitempty" jsonschema:"optional file path or directory to save PNG screenshot directly to disk"`
}

type markGoalInput struct {
	SessionID string `json:"session_id" jsonschema:"active session_id (always closed by mark_goal; call extract(session_id) first if you need page data)"`
	Goal      string `json:"goal,omitempty" jsonschema:"optional goal name override"`
	OK        *bool  `json:"ok,omitempty" jsonschema:"true (default) saves recorded step recipe and closes session; false rejects and closes session"`
}

type graphInfoInput struct {
	App   string `json:"app,omitempty" jsonschema:"filter stats by app"`
	Reset bool   `json:"reset,omitempty" jsonschema:"clear learned recipes and states for app (or all apps if app empty)"`
}

func New(eng *engine.Engine, store *graph.Store) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "stategraph-mcp", Version: "1.0.0"}, nil)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "run",
		Description: "Run a computer-use goal using the hybrid 3-layer step-recipe engine (Layer 1 deterministic recipe replay -> Layer 2 fast per-step regrounding -> Layer 3 you). For ANY repetitive or multi-item task (2+ items), pass ALL raw items upfront in params_list with default concurrency (parallel page loads with serialized clicks/typing): if the goal is not learned yet, run pauses on item #1 (need_decision) so you teach it once via act + mark_goal(ok=true), and mark_goal automatically replays all remaining items. Learned param_item/param_row steps match organic elements automatically and return isolated misses as need_decision with top visible candidates without halting the batch; structural breaks pause with review.session_id where act(session_id) resolves and resumes. For reading multiple pages/URLs in open-ended research, prefer extract(urls=[...]) (or reuse one session via act(action='open')) instead of spawning many separate run() sessions.",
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
				return errResult(err), nil, nil
			}
			if res.Teach != nil {
				return formatResult(*res.Teach, "", in.Screenshot || (res.Teach.Status == "need_decision" && in.SaveScreenshot == "")), nil, nil
			}
			raw, _ := json.Marshal(res)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, nil
		}
		res, err := eng.Run(ctx, req)
		if err != nil {
			return errResult(err), nil, nil
		}
		return formatResult(res, "", in.Screenshot || (res.Status == "need_decision" && in.SaveScreenshot == "")), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "act",
		Description: "Execute one UI action (or a batch of steps, optionally switching app/url for multi-app workflows) for a paused session (use input, never text, for typed text, hotkeys, select options, URLs, or wait seconds), record sanitized recipe steps (zero PII stored; pass param_slot for inputs or clicked cards/rows tied to a parameter), and when resolving a paused replay/batch review step verify the resulting state and resume remaining steps.",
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
			return errResult(err), nil, nil
		}
		return formatResult(res, in.SaveScreenshot, in.Screenshot || (res.Status == "need_decision" && in.SaveScreenshot == "")), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "observe",
		Description: "Observe an app, a web page, or a batch of URLs in parallel tabs as compact UI keypoints and check whether they match known states.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in observeInput) (*mcp.CallToolResult, any, error) {
		wantImg := in.Screenshot || in.SaveScreenshot != ""
		if in.SessionID != "" {
			res, err := eng.ObserveSession(ctx, in.SessionID, wantImg)
			if err != nil {
				return errResult(err), nil, nil
			}
			return formatResult(res, in.SaveScreenshot, in.Screenshot), nil, nil
		}
		target := driver.Target{App: in.App, URL: in.URL, Browser: in.Browser}
		if len(in.URLs) > 0 {
			res, err := eng.ObserveBatch(ctx, target, in.URLs, in.Concurrency, wantImg)
			if err != nil {
				return errResult(err), nil, nil
			}
			return formatBatchObserve(res, in.SaveScreenshot, in.Screenshot), nil, nil
		}
		res, err := eng.Observe(ctx, target, wantImg)
		if err != nil {
			return errResult(err), nil, nil
		}
		return formatResult(res, in.SaveScreenshot, in.Screenshot), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "extract",
		Description: "Web pages only (not desktop apps). Read-only data extraction from an active web session tab, a URL, or parallel urls[] (zero PII stored). For reading multiple pages/URLs in open-ended research, prefer extract(urls=[...]) (or reusing one session via act(action='open')) instead of spawning many separate run() sessions. Never use extract to click, fill forms, or drive interactive UI—use run and act for UI interactions. Omit js for full text, tables, links, and JSON-LD; pass js for read-only DOM queries or same-origin fetch().",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in extractInput) (*mcp.CallToolResult, any, error) {
		res, err := eng.Extract(ctx, engine.ExtractRequest{
			SessionID:   in.SessionID,
			App:         in.App,
			URL:         in.URL,
			URLs:        in.URLs,
			Browser:     in.Browser,
			JS:          in.JS,
			MaxChars:    in.MaxChars,
			Concurrency: in.Concurrency,
			Screenshot:  in.Screenshot || in.SaveScreenshot != "",
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return formatExtract(res, in.SaveScreenshot, in.Screenshot), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "mark_goal",
		Description: "Only call after teaching or repairing a paused session (need_decision -> act), not after run() already returned done. Always closes the session: ok=true (default) saves the recorded step recipe and closes the session; ok=false rejects and closes it. Call extract(session_id) before mark_goal if you need data from the final page. If the session started from a cold run(params_list=...) or a paused batch review, ok=true automatically replays all remaining items and returns the batch summary + any exceptions.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in markGoalInput) (*mcp.CallToolResult, any, error) {
		res, err := eng.MarkGoal(ctx, in.SessionID, in.Goal, in.OK == nil || *in.OK)
		if err != nil {
			return errResult(err), nil, nil
		}
		return formatResult(res, "", false), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "graph_info",
		Description: "Inspect learned step recipes and state statistics (zero PII) or reset learned data.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in graphInfoInput) (*mcp.CallToolResult, any, error) {
		if in.Reset {
			store.Reset(in.App)
		}
		raw, _ := json.Marshal(store.Stats(in.App))
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, nil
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

func formatResult(res engine.Result, savePath string, attachImage bool) *mcp.CallToolResult {
	if savePath != "" && res.ScreenshotPath == "" && len(res.ImagePNG) > 0 {
		res.ScreenshotPath = engine.SavePNG(savePath, res.ImagePNG)
	}
	raw, _ := json.Marshal(res)
	content := []mcp.Content{&mcp.TextContent{Text: string(raw)}}
	if attachImage && len(res.ImagePNG) > 0 {
		content = append(content, imageContent(res.ImagePNG))
	}
	return &mcp.CallToolResult{Content: content}
}

func appendBatchImage(content []mcp.Content, raw []byte) []mcp.Content {
	if len(raw) == 0 || len(content)-1 >= maxBatchInlineImages {
		return content
	}
	return append(content, imageContent(raw))
}

func formatExtract(res engine.ExtractResult, savePath string, attachImage bool) *mcp.CallToolResult {
	if savePath != "" {
		if len(res.ImagePNG) > 0 {
			res.ScreenshotPath = engine.SavePNG(batchShotPath(savePath, 0, 1), res.ImagePNG)
		}
		for i := range res.Items {
			if len(res.Items[i].ImagePNG) > 0 {
				res.Items[i].ScreenshotPath = engine.SavePNG(batchShotPath(savePath, i, len(res.Items)), res.Items[i].ImagePNG)
			}
		}
	}
	raw, _ := json.Marshal(res)
	content := []mcp.Content{&mcp.TextContent{Text: string(raw)}}
	if attachImage {
		content = appendBatchImage(content, res.ImagePNG)
		for _, it := range res.Items {
			content = appendBatchImage(content, it.ImagePNG)
		}
	}
	return &mcp.CallToolResult{Content: content}
}

func formatBatchObserve(res engine.BatchObserveResult, savePath string, attachImage bool) *mcp.CallToolResult {
	if savePath != "" {
		for i := range res.Items {
			if it := res.Items[i].Result; it != nil && it.ScreenshotPath == "" && len(it.ImagePNG) > 0 {
				it.ScreenshotPath = engine.SavePNG(batchShotPath(savePath, i, len(res.Items)), it.ImagePNG)
			}
		}
	}
	raw, _ := json.Marshal(res)
	content := []mcp.Content{&mcp.TextContent{Text: string(raw)}}
	if attachImage {
		for _, it := range res.Items {
			if it.Result != nil {
				content = appendBatchImage(content, it.ImagePNG)
			}
		}
	}
	return &mcp.CallToolResult{Content: content}
}

func errResult(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
	}
}
