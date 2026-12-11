package driver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const macCuaBin = "/Applications/CuaDriver.app/Contents/MacOS/cua-driver"

var cuaRoles = map[string]string{
	"AXTextField": "textbox", "AXTextArea": "textbox", "AXSearchField": "textbox", "AXComboBox": "textbox",
	"text": "textbox", "entry": "textbox",
	"AXPopUpButton": "combobox", "combo box": "combobox", "combobox": "combobox",
	"AXButton": "button", "push button": "button", "toggle button": "button",
	"AXCheckBox": "checkbox", "check box": "checkbox",
	"AXRadioButton": "radio", "radio button": "radio",
	"AXMenuItem": "menuitem", "menu item": "menuitem",
}

var cuaKeys = map[string]string{
	"command": "cmd", "meta": "cmd", "super": "cmd",
	"control": "ctrl", "alt": "option", "opt": "option",
	"enter": "return", "esc": "escape", "backspace": "delete",
}

type cuaBounds struct{ X, Y, Width, Height float64 }

func (b cuaBounds) valid() bool { return b.Width > 0 && b.Height > 0 }

type cuaWindow struct {
	WindowID   int64 `json:"window_id"`
	PID        int64
	AppName    string `json:"app_name"`
	Title      string
	Bounds     cuaBounds
	IsOnScreen bool `json:"is_on_screen"`
	ZIndex     *int `json:"z_index"`
}

type cuaElement struct {
	Index                                                int    `json:"element_index"`
	Token                                                string `json:"element_token"`
	ParentIndex                                          *int   `json:"parent_index"`
	Role, Subrole, Label, Title, Identifier, Value, Help string
	Actions                                              []string
	Frame                                                struct{ X, Y, W, H float64 }
}

type cuaWindowState struct {
	WindowID         int64 `json:"window_id"`
	PID              int64
	AppName          string    `json:"app_name"`
	Title            string    `json:"window_title"`
	AltTitle         string    `json:"title"`
	SnapshotID       string    `json:"snapshot_id"`
	WindowBounds     cuaBounds `json:"window_bounds"`
	ScreenshotWidth  float64   `json:"screenshot_width"`
	ScreenshotHeight float64   `json:"screenshot_height"`
	ScreenshotOrigW  float64   `json:"screenshot_original_width"`
	ScreenshotPNGB64 string    `json:"screenshot_png_b64"`
	TreeMarkdown     string    `json:"tree_markdown"`
	Elements         []cuaElement
	Observations     []struct{ Role, Label, Value string }
}

type cuaTarget struct {
	token, role  string
	rect         Rect
	winID        int64
	bounds       cuaBounds
	shotW, shotH float64
}

type cuaDriver struct {
	app                     string
	session                 *mcp.ClientSession
	tools                   map[string]bool
	props                   map[string]bool
	mu                      sync.Mutex
	targets                 map[string]cuaTarget
	pid, winID              int64
	winBounds               cuaBounds
	shotW, shotH, deskScale float64
	hovered                 bool
}

func cuaBackground() bool {
	return cmp.Or(os.Getenv("PANDAUSE_BACKGROUND"), os.Getenv("STATEGRAPH_BACKGROUND")) == "1"
}

func cuaCmd() *exec.Cmd {
	if fields := strings.Fields(cmp.Or(os.Getenv("PANDAUSE_CUA_CMD"), os.Getenv("STATEGRAPH_CUA_CMD"))); len(fields) > 0 {
		return exec.Command(fields[0], fields[1:]...)
	}
	if p, err := exec.LookPath("cua-driver"); err == nil {
		return exec.Command(p, "mcp")
	}
	if _, err := os.Stat(macCuaBin); err == nil {
		return exec.Command(macCuaBin, "mcp")
	}
	return nil
}

func CuaAvailable() bool { return cuaCmd() != nil }

func OpenCua(ctx context.Context, app string) (Driver, error) {
	cmd := cuaCmd()
	if cmd == nil {
		return nil, errors.New("cua-driver not found")
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "pandause", Version: Version}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, err
	}
	tools, props := map[string]bool{}, map[string]bool{}
	if list, err := session.ListTools(ctx, nil); err == nil {
		for _, t := range list.Tools {
			tools[t.Name] = true
			m, _ := t.InputSchema.(map[string]any)
			p, _ := m["properties"].(map[string]any)
			for k := range p {
				props[t.Name+"."+k] = true
			}
		}
	}
	return &cuaDriver{
		app: app, session: session, tools: tools, props: props,
		targets: map[string]cuaTarget{},
	}, nil
}

func (c *cuaDriver) callTool(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	if cuaBackground() && c.props[name+".delivery_mode"] {
		args["delivery_mode"] = "background"
	}
	res, err := c.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, err
	}
	if res.IsError {
		return nil, fmt.Errorf("cua %s failed", name)
	}
	if name != "list_windows" && !strings.HasPrefix(name, "get_") {
		var status struct{ Effect, Code string }
		_ = decodeStructured(res, &status)
		if status.Effect == "refused" || status.Code == "background_unavailable" {
			return nil, fmt.Errorf("cua %s refused", name)
		}
	}
	return res, nil
}

func toolResultText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, item := range res.Content {
		if tc, ok := item.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	if b.Len() == 0 && res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		b.Write(raw)
	}
	return b.String()
}

func decodeStructured(res *mcp.CallToolResult, dst any) error {
	if res.StructuredContent != nil {
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, dst)
	}
	return json.Unmarshal([]byte(toolResultText(res)), dst)
}

func extractPNG(res *mcp.CallToolResult, b64 string) []byte {
	if res != nil {
		for _, item := range res.Content {
			if ic, ok := item.(*mcp.ImageContent); ok && len(ic.Data) > 0 {
				return ic.Data
			}
		}
	}
	if b64 != "" {
		raw, _ := base64.StdEncoding.DecodeString(b64)
		return raw
	}
	return nil
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

func cuaRole(raw string) string {
	return firstNonEmpty(cuaRoles[raw], strings.TrimPrefix(strings.ToLower(raw), "ax"))
}

func cuaIsTextRole(role string) bool {
	return role == "textbox" || role == "text_field" || role == "entry" || role == "edit"
}

func cuaIsTooltip(role string) bool {
	return role == "helptag" || role == "help_tag" || role == "tooltip" || role == "tool tip" || role == "tool-tip"
}

func cuaZIndex(w cuaWindow) int {
	if w.ZIndex != nil {
		return *w.ZIndex
	}
	return -1
}

func pickCuaWindow(wins []cuaWindow, target string) (cuaWindow, bool) {
	t := strings.ToLower(strings.TrimSpace(target))
	var best cuaWindow
	bestRank, bestArea, bestZ, found := -1, -1.0, -1, false
	for _, w := range wins {
		a := strings.ToLower(strings.TrimSpace(w.AppName))
		if a == "" || (t == "" && a == "cua driver") {
			continue
		}
		m := 1
		if t != "" {
			if a == t {
				m = 3
			} else if strings.Contains(a, t) || strings.Contains(t, a) {
				m = 2
			} else {
				continue
			}
		}
		rank := m * 16
		if w.IsOnScreen && w.Bounds.Width > 50 && w.Bounds.Height > 50 {
			rank += 8
		}
		if strings.TrimSpace(w.Title) != "" {
			rank += 4
		}
		area, z := w.Bounds.Width*w.Bounds.Height, cuaZIndex(w)
		if !found || rank > bestRank || (rank == bestRank && (area > bestArea || (area == bestArea && z > bestZ))) {
			best, bestRank, bestArea, bestZ, found = w, rank, area, z, true
		}
	}
	return best, found
}

func (c *cuaDriver) resolveWindowsLocked(ctx context.Context) (cuaWindow, []cuaWindow, error) {
	list := func(args map[string]any) ([]cuaWindow, error) {
		res, err := c.callTool(ctx, "list_windows", args)
		if err != nil {
			return nil, err
		}
		var p struct{ Windows []cuaWindow }
		err = decodeStructured(res, &p)
		return p.Windows, err
	}
	var wins []cuaWindow
	if c.pid != 0 && c.props["list_windows.pid"] {
		wins, _ = list(map[string]any{"pid": c.pid})
	}
	mainWin, ok := pickCuaWindow(wins, c.app)
	if !ok {
		var err error
		if wins, err = list(map[string]any{"on_screen_only": false}); err != nil {
			return cuaWindow{}, nil, err
		}
		mainWin, ok = pickCuaWindow(wins, c.app)
	}
	if !ok {
		return cuaWindow{}, nil, fmt.Errorf("no window found for %q", c.app)
	}
	c.pid, c.winID = mainWin.PID, mainWin.WindowID
	if mainWin.Bounds.valid() {
		c.winBounds = mainWin.Bounds
		if c.shotW == 0 {
			c.shotW, c.shotH = mainWin.Bounds.Width, mainWin.Bounds.Height
		}
	}
	var extras []cuaWindow
	for _, w := range wins {
		if w.PID == mainWin.PID && w.WindowID != mainWin.WindowID && w.IsOnScreen && w.Bounds.Width > 50 && w.Bounds.Height > 50 {
			extras = append(extras, w)
		}
	}
	slices.SortFunc(extras, func(a, b cuaWindow) int { return cuaZIndex(b) - cuaZIndex(a) })
	return mainWin, extras[:min(len(extras), 2)], nil
}

func (c *cuaDriver) getWindowState(ctx context.Context, pid, wid int64, wantImage, wantTree bool) (*mcp.CallToolResult, cuaWindowState, error) {
	args := map[string]any{"pid": pid, "window_id": wid, "include_screenshot": wantImage}
	if !wantTree && (len(c.props) == 0 || c.props["get_window_state.include_accessibility_tree"]) {
		args["include_accessibility_tree"] = false
	} else if wantTree {
		if c.props["get_window_state.tree_format"] {
			args["tree_format"] = "elements"
		}
		if c.props["get_window_state.max_elements"] {
			args["max_elements"] = 1000
		}
	}
	res, err := c.callTool(ctx, "get_window_state", args)
	if err != nil {
		return nil, cuaWindowState{}, err
	}
	var st cuaWindowState
	err = decodeStructured(res, &st)
	if (st.PID != 0 && st.PID != pid) || (st.WindowID != 0 && st.WindowID != wid) {
		return nil, cuaWindowState{}, errors.New("cua window changed")
	}
	return res, st, err
}

func (c *cuaDriver) desktopCropPNG(ctx context.Context, wb cuaBounds) []byte {
	args := map[string]any{}
	if c.props["get_desktop_state.include_screenshot"] {
		args["include_screenshot"] = true
	}
	if c.props["get_desktop_state.include_accessibility_tree"] {
		args["include_accessibility_tree"] = false
	}
	if c.props["get_desktop_state.max_image_dimension"] {
		args["max_image_dimension"] = 0
	} else if c.props["get_desktop_state.max_dimension"] {
		args["max_dimension"] = 0
	}
	res, err := c.callTool(ctx, "get_desktop_state", args)
	if err != nil {
		slog.Warn("cua get_desktop_state failed", "err", err)
		return nil
	}
	var meta struct {
		ScreenWidth      float64 `json:"screen_width"`
		ScreenHeight     float64 `json:"screen_height"`
		ScreenshotScale  float64 `json:"screenshot_scale"`
		ScreenshotPNGB64 string  `json:"screenshot_png_b64"`
	}
	_ = decodeStructured(res, &meta)
	raw := extractPNG(res, meta.ScreenshotPNGB64)
	if len(raw) == 0 {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		slog.Warn("cua decode desktop image failed", "err", err)
		return nil
	}
	b := img.Bounds()
	scaleX, scaleY := 1.0, 1.0
	if meta.ScreenWidth > 0 {
		scaleX, scaleY = float64(b.Dx())/meta.ScreenWidth, float64(b.Dx())/meta.ScreenWidth
		if meta.ScreenHeight > 0 {
			scaleY = float64(b.Dy()) / meta.ScreenHeight
		}
	} else if meta.ScreenshotScale > 0 {
		scaleX, scaleY = meta.ScreenshotScale, meta.ScreenshotScale
	}
	if (meta.ScreenWidth > 0 || meta.ScreenshotScale > 0) && scaleX > 0.5 {
		c.deskScale = scaleX
	}
	x0 := max(b.Min.X, b.Min.X+int(wb.X*scaleX))
	y0 := max(b.Min.Y, b.Min.Y+int(wb.Y*scaleY))
	x1 := min(b.Max.X, b.Min.X+int((wb.X+wb.Width)*scaleX))
	y1 := min(b.Max.Y, b.Min.Y+int((wb.Y+wb.Height)*scaleY))
	if x1 <= x0 || y1 <= y0 {
		return nil
	}
	si, ok := img.(interface {
		SubImage(image.Rectangle) image.Image
	})
	if !ok {
		return nil
	}
	var out bytes.Buffer
	if err := png.Encode(&out, si.SubImage(image.Rect(x0, y0, x1, y1))); err != nil {
		slog.Warn("cua encode desktop crop failed", "err", err)
		return nil
	}
	return out.Bytes()
}

func (c *cuaDriver) screenshotLocked(ctx context.Context) ([]byte, error) {
	if c.hovered && c.tools["get_desktop_state"] && !cuaBackground() && c.winBounds.valid() {
		if raw := c.desktopCropPNG(ctx, c.winBounds); len(raw) > 0 {
			return raw, nil
		}
	}
	res, st, err := c.getWindowState(ctx, c.pid, c.winID, true, false)
	if err != nil && res == nil {
		return nil, err
	}
	return extractPNG(res, st.ScreenshotPNGB64), nil
}

func (c *cuaDriver) Screenshot(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pid == 0 || c.winID == 0 {
		if _, _, err := c.resolveWindowsLocked(ctx); err != nil {
			return nil, err
		}
	}
	return c.screenshotLocked(ctx)
}

func walkCuaElements(st cuaWindowState, fn func(cuaElement, string)) {
	skip := map[int]bool{}
	for _, el := range st.Elements {
		if el.Role == "AXMenuBar" || (el.ParentIndex != nil && skip[*el.ParentIndex]) {
			skip[el.Index] = true
			continue
		}
		tok := el.Token
		if tok == "" && st.SnapshotID != "" {
			tok = fmt.Sprintf("%s:%d", st.SnapshotID, el.Index)
		}
		fn(el, tok)
	}
}

func (c *cuaDriver) appendStateLocked(s *Screen, st cuaWindowState, wb cuaBounds, seenLoc map[string]int, seenText map[string]bool) bool {
	if st.WindowBounds.valid() {
		wb = st.WindowBounds
	}
	if !wb.valid() {
		wb.Width, wb.Height = 1280, 800
	}
	hasTooltip := false
	addText := func(txt string, tip bool) {
		if txt = strings.TrimSpace(txt); txt != "" {
			hasTooltip = hasTooltip || tip
			if !seenText[txt] {
				seenText[txt] = true
				s.Text = append(s.Text, txt)
			}
		}
	}
	walkCuaElements(st, func(el cuaElement, tok string) {
		if el.Role == "AXWindow" || el.Role == "AXSheet" {
			return
		}
		label, role := firstNonEmpty(el.Label, el.Title), cuaRole(el.Role)
		if role == "button" && label == "" && el.Frame.W <= 20 && el.Frame.H <= 20 {
			return
		}
		clickable := slices.ContainsFunc(el.Actions, func(a string) bool {
			return a == "AXPress" || a == "AXConfirm" || a == "AXPick" || a == "click" || a == "press" || a == "activate"
		})
		if cuaIsTooltip(role) {
			addText(firstNonEmpty(el.Value, label, el.Help), true)
			if !clickable {
				return
			}
		} else if (role == "statictext" || role == "label") && !clickable {
			addText(firstNonEmpty(el.Value, label), false)
			return
		}
		loc := fmt.Sprintf("%s[%s]", el.Role, label)
		if el.Identifier != "" {
			loc = "id:" + el.Identifier
		}
		if seenLoc[loc]++; seenLoc[loc] > 1 {
			loc = fmt.Sprintf("%s#%d", loc, seenLoc[loc])
		}
		var r Rect
		if el.Frame.W > 0 && el.Frame.H > 0 {
			r = Rect{X: (el.Frame.X - wb.X) / wb.Width, Y: (el.Frame.Y - wb.Y) / wb.Height, W: el.Frame.W / wb.Width, H: el.Frame.H / wb.Height}
		}
		c.targets[loc] = cuaTarget{token: tok, role: role, rect: r, winID: st.WindowID, bounds: wb, shotW: st.ScreenshotWidth, shotH: st.ScreenshotHeight}
		if el.Subrole == "AXSecureTextField" || role == "securetextfield" || strings.Contains(role, "password") {
			el.Value = "sensitive"
		} else if cuaIsTextRole(role) && el.Value != "" {
			el.Value = "filled"
		}
		s.Elements = append(s.Elements, Element{Role: role, Label: label, Locator: loc, Value: el.Value, Actions: el.Actions, Bounds: r})
	})
	for _, obs := range st.Observations {
		role := cuaRole(obs.Role)
		if !cuaIsTextRole(role) && !strings.Contains(role, "password") && role != "securetextfield" {
			addText(firstNonEmpty(obs.Value, obs.Label), cuaIsTooltip(role))
		}
	}
	for raw := range strings.SplitSeq(st.TreeMarkdown, "\n") {
		if strings.Contains(raw, "AXMenuBar") {
			break
		}
		for _, tag := range []string{"AXStaticText = \"", "AXHelpTag = \""} {
			if _, rest, ok := strings.Cut(raw, tag); ok {
				if val, _, ok := strings.Cut(rest, "\""); ok {
					addText(val, strings.HasPrefix(tag, "AXHelp"))
				}
			}
		}
	}
	return hasTooltip
}

func (c *cuaDriver) Observe(ctx context.Context, wantImage bool) (Screen, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.targets)
	mainWin, extras, err := c.resolveWindowsLocked(ctx)
	if err != nil {
		return Screen{}, err
	}
	useDesktop := wantImage && c.hovered && c.tools["get_desktop_state"] && !cuaBackground() && c.winBounds.valid()
	s := Screen{App: c.app, ObservedAt: time.Now().UTC().Format(time.RFC3339)}
	seenLoc, seenText := map[string]int{}, map[string]bool{}
	hasTooltip := false
	for i, w := range append([]cuaWindow{mainWin}, extras...) {
		res, st, err := c.getWindowState(ctx, w.PID, w.WindowID, i == 0 && wantImage && !useDesktop, true)
		if err != nil {
			if i == 0 {
				if res == nil {
					return Screen{}, err
				}
				slog.Warn("decode cua window state", "err", err)
				if useDesktop {
					s.ImagePNG, _ = c.screenshotLocked(ctx)
				} else {
					s.ImagePNG = extractPNG(res, "")
				}
				return s, nil
			}
			slog.Warn("cua observe extra window failed", "window_id", w.WindowID, "err", err)
			continue
		}
		if st.WindowID == 0 {
			st.WindowID = w.WindowID
		}
		if i == 0 {
			c.winID = st.WindowID
			if st.PID != 0 {
				c.pid = st.PID
			}
			if st.WindowBounds.valid() {
				c.winBounds = st.WindowBounds
			}
			if st.ScreenshotWidth > 0 && st.ScreenshotHeight > 0 {
				c.shotW, c.shotH = st.ScreenshotWidth, st.ScreenshotHeight
			} else if c.shotW <= 0 || c.shotH <= 0 {
				c.shotW, c.shotH = c.winBounds.Width, c.winBounds.Height
			}
			if c.deskScale == 0 && c.winBounds.Width > 0 {
				if sc := st.ScreenshotOrigW / c.winBounds.Width; sc > 0.5 {
					c.deskScale = sc
				} else if sc := st.ScreenshotWidth / c.winBounds.Width; sc >= 1.75 {
					c.deskScale = sc
				}
			}
			s.App, s.Title = firstNonEmpty(c.app, st.AppName), firstNonEmpty(st.Title, st.AltTitle, w.Title)
			if wantImage && !useDesktop {
				s.ImagePNG = extractPNG(res, st.ScreenshotPNGB64)
			}
			s.Window = fmt.Sprint(st.WindowID)
		}
		if c.appendStateLocked(&s, st, w.Bounds, seenLoc, seenText) {
			hasTooltip = true
		}
	}
	if useDesktop {
		if runtime.GOOS == "darwin" && !hasTooltip {
			if err := sleepCtx(ctx, 500*time.Millisecond); err != nil {
				return Screen{}, err
			}
		}
		s.ImagePNG, _ = c.screenshotLocked(ctx)
	}
	return s, nil
}

func (c *cuaDriver) selectPopupOption(ctx context.Context, pid, wid int64, token, want string) error {
	if c.tools["set_value"] && !strings.HasPrefix(want, "opth:") {
		_, err := c.callTool(ctx, "set_value", map[string]any{"pid": pid, "window_id": wid, "element_token": token, "value": want})
		return err
	}
	if _, err := c.callTool(ctx, "click", map[string]any{"pid": pid, "window_id": wid, "element_token": token, "action": "press"}); err != nil {
		return err
	}
	_, st, err := c.getWindowState(ctx, pid, wid, false, true)
	if err != nil {
		return err
	}
	var matches []string
	walkCuaElements(st, func(el cuaElement, tok string) {
		if cuaRole(el.Role) != "menuitem" {
			return
		}
		lbl := firstNonEmpty(el.Label, el.Title)
		if optionMatches(lbl, want) {
			matches = append(matches, tok)
		}
	})
	if len(matches) != 1 || matches[0] == "" {
		_, _ = c.callTool(ctx, "press_key", map[string]any{"pid": pid, "window_id": wid, "key": "escape"})
		return errors.New("expected one matching popup option")
	}
	_, err = c.callTool(ctx, "click", map[string]any{"pid": pid, "window_id": wid, "element_token": matches[0], "action": "press"})
	return err
}

func (c *cuaDriver) Act(ctx context.Context, a Action) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hovered = false
	call := func(name string, args map[string]any) error {
		_, err := c.callTool(ctx, name, args)
		return err
	}
	if a.Kind == "open" {
		if cuaBackground() {
			return errors.New("cua launch requires foreground mode")
		}
		key := "name"
		if strings.Contains(a.Input, ".") && (len(c.props) == 0 || c.props["launch_app.bundle_id"]) {
			key = "bundle_id"
		} else if c.props["launch_app.app"] && !c.props["launch_app.name"] {
			key = "app"
		}
		err := call("launch_app", map[string]any{key: a.Input})
		c.pid, c.winID = 0, 0
		clear(c.targets)
		return err
	}
	if c.pid == 0 || c.winID == 0 {
		if _, _, err := c.resolveWindowsLocked(ctx); err != nil {
			return err
		}
	}
	pid, wid := c.pid, c.winID
	tgt := c.targets[a.Locator]
	wb, sw, sh, ds := c.winBounds, c.shotW, c.shotH, c.deskScale
	if tgt.winID != 0 && tgt.winID != wid {
		wid = tgt.winID
		wb, sw, sh = tgt.bounds, tgt.shotW, tgt.shotH
	}
	dest := c.targets[a.ToLocator]
	nx, ny, hasPt := resolveNormRect(tgt.rect, a.Locator, a.X, a.Y)
	tnx, tny, hasTo := resolveNormRect(dest.rect, a.ToLocator, a.ToX, a.ToY)
	if !wb.valid() {
		wb.Width, wb.Height = 1280, 800
	}
	if sw <= 0 || sh <= 0 {
		sw, sh = wb.Width, wb.Height
	}
	args := map[string]any{"pid": pid, "window_id": wid}
	addTarget := func() {
		if tgt.token != "" {
			args["element_token"] = tgt.token
		} else if hasPt {
			args["x"], args["y"] = nx*sw, ny*sh
		}
	}
	switch a.Kind {
	case "click", "double_click", "right_click":
		if tgt.token == "" && !hasPt {
			return errors.New("cua click requires target element or coordinates")
		}
		addTarget()
		return call(a.Kind, args)
	case "triple_click":
		if !hasPt || !c.props["click.count"] {
			return errors.New("cua triple_click requires a point and click count support")
		}
		args["x"], args["y"], args["count"] = nx*sw, ny*sh, 3
		return call("click", args)
	case "select":
		if tgt.token == "" || a.Input == "" {
			return errors.New("cua select requires an element token and option")
		}
		return c.selectPopupOption(ctx, pid, wid, tgt.token, a.Input)
	case "type":
		if c.tools["set_value"] && tgt.token != "" && cuaIsTextRole(tgt.role) {
			return call("set_value", map[string]any{"pid": pid, "window_id": wid, "element_token": tgt.token, "value": a.Input})
		}
		addTarget()
		args["text"] = a.Input
		return call("type_text", args)
	case "hotkey":
		var keys []string
		for _, p := range strings.Split(a.Input, "+") {
			if k := strings.ToLower(strings.TrimSpace(p)); k != "" {
				keys = append(keys, firstNonEmpty(cuaKeys[k], k))
			}
		}
		if len(keys) == 0 {
			return errors.New("cua hotkey requires keys")
		}
		if tgt.token != "" && len(keys) == 1 {
			args["element_token"] = tgt.token
		}
		if len(keys) == 1 {
			args["key"] = keys[0]
			return call("press_key", args)
		}
		args["keys"] = keys
		return call("hotkey", args)
	case "scroll":
		addTarget()
		dir, amt := "down", a.DeltaY
		if amt < 0 {
			dir, amt = "up", -amt
		}
		if amt > 50 {
			amt /= 40
		}
		if amt <= 0 {
			amt = 3
		}
		args["direction"], args["amount"], args["by"] = dir, min(50, amt), "line"
		return call("scroll", args)
	case "drag":
		if dest.winID != 0 && dest.winID != wid {
			return errors.New("cua cross-window drag unsupported")
		}
		if !hasPt || !hasTo {
			return errors.New("cua drag requires start and end points")
		}
		args["from_x"], args["from_y"], args["to_x"], args["to_y"] = nx*sw, ny*sh, tnx*sw, tny*sh
		if !cuaBackground() && c.props["drag.delivery_mode"] {
			args["delivery_mode"] = "foreground"
		}
		return call("drag", args)
	case "hover":
		if !hasPt {
			return errors.New("cua hover requires target element or coordinates")
		}
		sx, sy := wb.X+nx*wb.Width, wb.Y+ny*wb.Height
		if cuaBackground() {
			if c.props["move_cursor.target"] {
				return call("move_cursor", map[string]any{
					"target": map[string]any{"kind": "window", "pid": pid, "window_id": wid},
					"x":      nx * sw, "y": ny * sh,
				})
			}
			return errors.New("cua background hover requires window targeting")
		}
		if len(c.tools) == 0 || c.tools["bring_to_front"] {
			_ = call("bring_to_front", map[string]any{"pid": pid, "window_id": wid})
		}
		if ds <= 0 {
			ds = 1
		}
		moveDesktop := func(x, y float64) error {
			mv := map[string]any{"x": x, "y": y}
			if len(c.props) == 0 || c.props["move_cursor.scope"] {
				mv["scope"] = "desktop"
				mv["x"], mv["y"] = x*ds, y*ds
			}
			if c.props["move_cursor.delivery_mode"] {
				mv["delivery_mode"] = "foreground"
			}
			return call("move_cursor", mv)
		}
		_ = moveDesktop(max(0.0, sx-18), max(0.0, sy-18))
		if err := sleepCtx(ctx, 80*time.Millisecond); err != nil {
			return err
		}
		if err := moveDesktop(sx, sy); err != nil {
			return err
		}
		dwell := 1200 * time.Millisecond
		if runtime.GOOS == "darwin" {
			dwell = 1800 * time.Millisecond
		}
		if err := sleepCtx(ctx, dwell); err != nil {
			return err
		}
		c.hovered = true
		return nil
	default:
		return fmt.Errorf("unsupported cua action %q", a.Kind)
	}
}

func (c *cuaDriver) Close() error {
	if c.session == nil {
		return nil
	}
	return c.session.Close()
}
