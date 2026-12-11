package driver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	_ "image/png"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	oswStateNS     = "https://accessibility.ubuntu.example.org/ns/state"
	oswCompNS      = "https://accessibility.ubuntu.example.org/ns/component"
	oswValNS       = "https://accessibility.ubuntu.example.org/ns/value"
	oswMaxElements = 260
	oswATTimeout   = 4 * time.Second
	oswATCooldown  = 30 * time.Second
	oswPyPref      = "import base64,json,subprocess,time,pyautogui\n" +
		"pyautogui.FAILSAFE=False\n" +
		"pyautogui.PAUSE=0\n" +
		"_s='~!@#$%^&*()_+'+chr(123)+chr(125)+'|\":>?'\n" +
		"pyautogui.isShiftCharacter=lambda c:c.isupper() or c in _s\n"
)

type oswMeta struct {
	activeApp string
	rects     map[string]Rect
	roles     map[string]string
	values    map[string]string
	tags      map[string]string
}

func newOSWMeta() oswMeta {
	return oswMeta{
		rects:  map[string]Rect{},
		roles:  map[string]string{},
		values: map[string]string{},
		tags:   map[string]string{},
	}
}

type osworldDriver struct {
	baseURL     string
	app         string
	client      *http.Client
	mu          sync.Mutex
	w           float64
	h           float64
	slowATUntil atomic.Int64
	oswMeta
}

func OpenOSWorld(ctx context.Context, baseURL, app string) (Driver, error) {
	d := &osworldDriver{
		baseURL: strings.TrimRight(baseURL, "/"),
		app:     app,
		client:  &http.Client{Timeout: 75 * time.Second},
		w:       1920,
		h:       1080,
		oswMeta: newOSWMeta(),
	}
	d.refreshScreenSize(ctx)
	return d, nil
}

func (d *osworldDriver) screenSize() (float64, float64) {
	d.mu.Lock()
	w, h := d.w, d.h
	d.mu.Unlock()
	return w, h
}

func (d *osworldDriver) setScreenSize(w, h float64) {
	if w <= 0 || h <= 0 {
		return
	}
	d.mu.Lock()
	d.w, d.h = w, h
	d.mu.Unlock()
}

func (d *osworldDriver) refreshScreenSize(ctx context.Context) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/screen_size", nil)
	if err != nil {
		return
	}
	resp, err := d.client.Do(req)
	if err != nil {
		slog.Warn("osworld screen_size failed", "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	var sz struct {
		Width  float64 `json:"width"`
		Height float64 `json:"height"`
	}
	if json.NewDecoder(resp.Body).Decode(&sz) == nil {
		d.setScreenSize(sz.Width, sz.Height)
	}
}

func (d *osworldDriver) getBytes(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("osworld %s HTTP %d", path, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (d *osworldDriver) fetchAccessibility(ctx context.Context) (string, error) {
	raw, err := d.getBytes(ctx, "/accessibility")
	if err != nil {
		return "", err
	}
	var payload struct {
		AT string `json:"AT"`
	}
	err = json.Unmarshal(raw, &payload)
	return payload.AT, err
}

func (d *osworldDriver) canvasScreen(img []byte) Screen {
	d.mu.Lock()
	d.oswMeta = newOSWMeta()
	d.mu.Unlock()
	return Screen{
		App:        cmp.Or(d.app, "ubuntu"),
		Canvas:     true,
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
		ImagePNG:   img,
	}
}

func (d *osworldDriver) atSlow() bool {
	return time.Now().UnixNano() < d.slowATUntil.Load()
}

func (d *osworldDriver) markATSlow() {
	d.slowATUntil.Store(time.Now().Add(oswATCooldown).UnixNano())
}

func (d *osworldDriver) Observe(ctx context.Context, wantImage bool) (Screen, error) {
	if d.atSlow() {
		if !wantImage {
			return d.canvasScreen(nil), nil
		}
		img, err := d.Screenshot(ctx)
		if err != nil {
			return Screen{}, err
		}
		return d.canvasScreen(img), nil
	}
	var (
		atXML      string
		atErr      error
		atDur      time.Duration
		atTimedOut bool
		img        []byte
		imgErr     error
	)
	atCtx, cancel := context.WithTimeout(ctx, oswATTimeout)
	fetchAT := func() {
		defer cancel()
		start := time.Now()
		atXML, atErr = d.fetchAccessibility(atCtx)
		atDur = time.Since(start)
		atTimedOut = atCtx.Err() != nil
	}
	if wantImage {
		var wg sync.WaitGroup
		wg.Go(fetchAT)
		wg.Go(func() { img, imgErr = d.Screenshot(ctx) })
		wg.Wait()
	} else {
		fetchAT()
	}
	slow := ctx.Err() == nil && (atTimedOut || atDur > oswATTimeout)
	if atErr != nil {
		if !wantImage {
			img, imgErr = d.Screenshot(ctx)
		}
		if imgErr != nil {
			slog.Warn("osworld screenshot failed", "err", imgErr)
		}
		if slow && len(img) > 0 {
			d.markATSlow()
			slog.Warn("osworld accessibility slow, cooling down", "elapsed", atDur, "err", atErr)
			return d.canvasScreen(img), nil
		}
		slog.Warn("osworld accessibility failed", "err", atErr)
		if len(img) == 0 {
			return Screen{}, atErr
		}
		return d.canvasScreen(img), nil
	}
	if slow {
		d.markATSlow()
		slog.Warn("osworld accessibility slow, cooling down", "elapsed", atDur)
	}
	if imgErr != nil {
		slog.Warn("osworld screenshot failed", "err", imgErr)
	}
	w, h := d.screenSize()
	screen, meta := parseATSPI(atXML, w, h, d.app)
	screen.ObservedAt = time.Now().UTC().Format(time.RFC3339)
	screen.ImagePNG = img
	d.mu.Lock()
	d.oswMeta = meta
	d.mu.Unlock()
	return screen, nil
}

func (d *osworldDriver) Screenshot(ctx context.Context) ([]byte, error) {
	raw, err := d.getBytes(ctx, "/screenshot")
	if err != nil {
		return nil, err
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(raw)); err == nil {
		d.setScreenSize(float64(cfg.Width), float64(cfg.Height))
	}
	return raw, nil
}

func resolveNormRect(r Rect, loc string, nx, ny float64) (float64, float64, bool) {
	if r.W > 0 && r.H > 0 {
		return r.X + r.W/2, r.Y + r.H/2, true
	}
	if nx > 0 || ny > 0 {
		return nx, ny, true
	}
	if rest, ok := strings.CutPrefix(loc, "pt:"); ok {
		return parsePair(rest)
	}
	return 0, 0, false
}

func (d *osworldDriver) resolvePoint(loc string, nx, ny float64) (int, int, bool) {
	d.mu.Lock()
	r, w, h := d.rects[loc], d.w, d.h
	d.mu.Unlock()
	px, py, ok := resolveNormRect(r, loc, nx, ny)
	if !ok || !(px >= 0 && px <= 1 && py >= 0 && py <= 1) {
		return 0, 0, false
	}
	return max(0, min(int(w)-1, int(px*w))), max(0, min(int(h)-1, int(py*h))), true
}

var oswPtFn = map[string]string{
	"click":        "click",
	"double_click": "doubleClick",
	"triple_click": "tripleClick",
	"right_click":  "rightClick",
	"hover":        "moveTo",
}

func isOSWTerminal(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "terminal") || strings.Contains(s, "xterm") || strings.Contains(s, "konsole") || strings.Contains(s, "alacritty") || strings.Contains(s, "kitty")
}

func (d *osworldDriver) actionScript(a Action) (string, error) {
	if a.Kind == "open" {
		return "", nil
	}
	px, py, hasPt := d.resolvePoint(a.Locator, a.X, a.Y)
	switch a.Kind {
	case "click", "double_click", "triple_click", "right_click", "hover":
		if !hasPt {
			return "", fmt.Errorf("osworld %s requires target element or coordinates", a.Kind)
		}
		return fmt.Sprintf("pyautogui.%s(%d,%d)\n", oswPtFn[a.Kind], px, py), nil
	case "select":
		if !hasPt {
			return "", errors.New("osworld select requires target element or coordinates")
		}
		if strings.TrimSpace(a.Input) == "" {
			return "", errors.New("osworld select requires an option")
		}
		return "", nil
	case "wait":
		sec := 1.0
		if v, err := strconv.ParseFloat(strings.TrimSpace(a.Input), 64); err == nil && v > 0 {
			sec = min(v, 30)
		}
		return fmt.Sprintf("time.sleep(%.3f)\n", sec), nil
	case "type":
		b64 := base64.StdEncoding.EncodeToString([]byte(a.Input))
		var b strings.Builder
		d.mu.Lock()
		role, val, tag, activeApp := d.roles[a.Locator], d.values[a.Locator], d.tags[a.Locator], d.activeApp
		d.mu.Unlock()
		isTerminal := tag == "terminal" || isOSWTerminal(a.Locator) || isOSWTerminal(activeApp) || isOSWTerminal(d.app)
		if hasPt {
			fmt.Fprintf(&b, "pyautogui.click(%d,%d)\ntime.sleep(0.15)\n", px, py)
			if role == "textbox" && val != "" && !isTerminal {
				b.WriteString("pyautogui.hotkey('ctrl','a')\npyautogui.press('backspace')\ntime.sleep(0.05)\n")
			}
		}
		fmt.Fprintf(&b, "t=base64.b64decode(%q).decode('utf-8')\n", b64)
		b.WriteString("lines=t.split('\\n')\n")
		b.WriteString("for i,line in enumerate(lines):\n")
		b.WriteString(" fields=line.split('\\t')\n")
		b.WriteString(" for j,f in enumerate(fields):\n")
		b.WriteString("  if f:\n")
		cond := "len(f)<=60 and all(32<=ord(c)<=126 for c in f)"
		if isTerminal {
			cond = "all(32<=ord(c)<=126 for c in f)"
		}
		fmt.Fprintf(&b, "   if %s: pyautogui.write(f,interval=0.005)\n", cond)
		b.WriteString("   else:\n")
		b.WriteString("    subprocess.run(['xclip','-selection','clipboard'],input=f.encode(),check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)\n")
		b.WriteString("    pyautogui.hotkey('ctrl','v')\n")
		b.WriteString("    time.sleep(0.05)\n")
		b.WriteString("  if j<len(fields)-1: pyautogui.press('tab')\n")
		b.WriteString(" if i<len(lines)-1: pyautogui.press('enter')\n")
		return b.String(), nil
	case "hotkey":
		keys := oswKeys(a.Input)
		if len(keys) == 0 {
			return "", errors.New("osworld hotkey requires keys")
		}
		raw, _ := json.Marshal(keys)
		b64 := base64.StdEncoding.EncodeToString(raw)
		return fmt.Sprintf("keys=json.loads(base64.b64decode(%q))\nif any(k not in pyautogui.KEYBOARD_KEYS for k in keys): raise ValueError('unsupported key')\npyautogui.hotkey(*keys)\n", b64), nil
	case "scroll":
		clicks := -a.DeltaY
		if clicks > 20 || clicks < -20 {
			clicks = -a.DeltaY / 100
		}
		if clicks == 0 {
			clicks = -3
		}
		if hasPt {
			return fmt.Sprintf("pyautogui.moveTo(%d,%d)\npyautogui.scroll(%d)\n", px, py, clicks), nil
		}
		return fmt.Sprintf("pyautogui.scroll(%d)\n", clicks), nil
	case "drag":
		tx, ty, hasTo := d.resolvePoint(a.ToLocator, a.ToX, a.ToY)
		if !hasPt || !hasTo {
			return "", errors.New("osworld drag requires start and end points")
		}
		return fmt.Sprintf("pyautogui.moveTo(%d,%d)\npyautogui.dragTo(%d,%d,duration=0.4,button='left')\n", px, py, tx, ty), nil
	default:
		return "", fmt.Errorf("unsupported osworld action %q", a.Kind)
	}
}

func (d *osworldDriver) Act(ctx context.Context, a Action) error {
	script, err := d.actionScript(a)
	if err != nil {
		return err
	}
	if script != "" {
		if a.Kind != "wait" {
			script += "time.sleep(0.2)\n"
		}
		return d.execPy(ctx, script)
	}
	if a.Kind == "open" {
		u, err := url.Parse(a.Input)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return errors.New("osworld open requires a web URL")
		}
		return d.execute(ctx, "xdg-open", a.Input)
	}
	px, py, _ := d.resolvePoint(a.Locator, a.X, a.Y)
	return d.selectOption(ctx, px, py, strings.TrimSpace(a.Input))
}

func (d *osworldDriver) ActBatch(ctx context.Context, acts []Action) error {
	if len(acts) == 0 {
		return nil
	}
	if len(acts) == 1 {
		return d.Act(ctx, acts[0])
	}
	var buf strings.Builder
	lastKind := ""
	flush := func() error {
		if buf.Len() == 0 {
			return nil
		}
		if lastKind != "wait" {
			buf.WriteString("time.sleep(0.2)\n")
		}
		err := d.execPy(ctx, buf.String())
		buf.Reset()
		lastKind = ""
		return err
	}
	for _, a := range acts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		script, err := d.actionScript(a)
		if err != nil {
			if ferr := flush(); ferr != nil {
				return ferr
			}
			return err
		}
		if script == "" {
			if err := flush(); err != nil {
				return err
			}
			if err := d.Act(ctx, a); err != nil {
				return err
			}
			continue
		}
		if buf.Len() > 0 && lastKind != "wait" && a.Kind != "wait" {
			buf.WriteString("time.sleep(0.05)\n")
		}
		buf.WriteString(script)
		lastKind = a.Kind
	}
	return flush()
}

func (d *osworldDriver) execPy(ctx context.Context, script string) error {
	return d.execute(ctx, "python3", "-c", oswPyPref+script)
}

func (d *osworldDriver) selectOption(ctx context.Context, px, py int, want string) error {
	if d.atSlow() {
		return errors.New("osworld select requires accessibility")
	}
	if err := d.execPy(ctx, fmt.Sprintf("pyautogui.click(%d,%d)\n", px, py)); err != nil {
		return err
	}
	if err := sleepCtx(ctx, 250*time.Millisecond); err != nil {
		return err
	}
	atCtx, cancel := context.WithTimeout(ctx, oswATTimeout)
	atXML, err := d.fetchAccessibility(atCtx)
	timedOut := atCtx.Err() != nil
	cancel()
	if err != nil {
		if ctx.Err() == nil && timedOut {
			d.markATSlow()
		}
		return err
	}
	w, h := d.screenSize()
	screen, _ := parseATSPI(atXML, w, h, d.app)
	var match *Element
	for _, el := range screen.Elements {
		if el.Role != "menuitem" && el.Role != "listitem" && el.Role != "option" {
			continue
		}
		if el.Bounds.W <= 0 || el.Bounds.H <= 0 || !optionMatches(el.Label, want) {
			continue
		}
		if match != nil {
			return errors.New("osworld select option ambiguous")
		}
		match = &el
	}
	if match == nil {
		return errors.New("osworld select option not found")
	}
	ox, oy, ok := d.resolvePoint("", match.Bounds.X+match.Bounds.W/2, match.Bounds.Y+match.Bounds.H/2)
	if !ok {
		return errors.New("osworld select option offscreen")
	}
	return d.execPy(ctx, fmt.Sprintf("pyautogui.click(%d,%d)\ntime.sleep(0.25)\n", ox, oy))
}

func fnv32Hex(s string) string {
	norm := strings.ToLower(strings.Join(strings.Fields(s), " "))
	if norm == "" {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(norm))
	return fmt.Sprintf("%08x", h.Sum32())
}

func optionMatches(cur, want string) bool {
	cur = strings.Join(strings.Fields(cur), " ")
	want = strings.Join(strings.Fields(want), " ")
	if cur == "" || want == "" {
		return false
	}
	if h, ok := strings.CutPrefix(want, "opth:"); ok {
		return h != "" && strings.EqualFold(fnv32Hex(cur), h)
	}
	return strings.EqualFold(cur, want)
}

func (d *osworldDriver) execute(ctx context.Context, command ...string) error {
	raw, _ := json.Marshal(map[string]any{"command": command, "shell": false})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/execute", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("osworld execute HTTP %d", resp.StatusCode)
	}
	var result struct {
		Status     string
		ReturnCode *int
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if result.Status != "success" || result.ReturnCode == nil {
		return errors.New("osworld execute failed")
	}
	if *result.ReturnCode != 0 {
		return fmt.Errorf("osworld command exited with code %d", *result.ReturnCode)
	}
	return nil
}

func (d *osworldDriver) Close() error { return nil }

type atspiFrame struct {
	tag, app, name, val string
	showing, visible    bool
	enabled, editable   bool
	expand, checkable   bool
	checked, selected   bool
	focusable, hasBox   bool
	x, y, w, h          float64
	text                []byte
}

type oswParsed struct {
	el  Element
	app string
	tag string
}

func parseATSPI(xmlStr string, sw, sh float64, fallbackApp string) (Screen, oswMeta) {
	s := Screen{App: fallbackApp}
	meta := newOSWMeta()
	if xmlStr == "" {
		return s, meta
	}
	dec := xml.NewDecoder(strings.NewReader(xmlStr))
	var stack []atspiFrame
	var items []oswParsed
	var curApp, activeApp, activeTitle string
	locCount := map[string]int{}
	seenText := map[string]bool{}
	hasLargeCanvas := false

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			f := atspiFrame{tag: strings.ToLower(t.Name.Local), app: curApp}
			var cx, cy, cw, ch float64
			var hasPos, hasSz, active bool
			for _, a := range t.Attr {
				switch {
				case a.Name.Local == "name" && a.Name.Space == "":
					f.name = strings.TrimSpace(a.Value)
				case a.Name.Space == oswStateNS:
					if a.Value == "true" {
						switch a.Name.Local {
						case "showing":
							f.showing = true
						case "visible":
							f.visible = true
						case "enabled":
							f.enabled = true
						case "editable":
							f.editable = true
						case "expandable":
							f.expand = true
						case "checkable":
							f.checkable = true
						case "checked":
							f.checked = true
						case "selected":
							f.selected = true
						case "focusable":
							f.focusable = true
						case "active":
							active = true
						}
					}
				case a.Name.Space == oswCompNS:
					if a.Name.Local == "screencoord" {
						cx, cy, hasPos = parsePair(a.Value)
					} else if a.Name.Local == "size" {
						cw, ch, hasSz = parsePair(a.Value)
					}
				case a.Name.Space == oswValNS && a.Name.Local == "value":
					f.val = strings.TrimSpace(a.Value)
				}
			}
			f.x, f.y, f.w, f.h = cx, cy, cw, ch
			f.hasBox = hasPos && hasSz && cw > 0 && ch > 0 && cx+cw > 0 && cy+ch > 0 && cx < sw && cy < sh
			if f.tag == "application" {
				curApp = f.name
				f.app = curApp
			}
			if (f.tag == "frame" || f.tag == "dialog") && active && f.name != "" {
				activeApp = curApp
				activeTitle = f.name
			}
			stack = append(stack, f)
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text = append(stack[len(stack)-1].text, t...)
			}
		case xml.EndElement:
			if len(stack) == 0 {
				continue
			}
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if f.tag == "application" {
				curApp = ""
				continue
			}
			if !f.showing || !f.visible || !f.hasBox {
				continue
			}
			if (f.tag == "drawing-area" || (f.tag == "canvas" && f.name == "")) && (f.w*f.h)/(sw*sh) >= 0.35 {
				hasLargeCanvas = true
			}
			txt := strings.Join(strings.Fields(string(f.text)), " ")
			if f.tag == "label" || f.tag == "static" || f.tag == "heading" || f.tag == "paragraph" || f.tag == "status-bar" || f.tag == "terminal" {
				line := cmp.Or(txt, f.name)
				if line != "" && !seenText[line] && len(s.Text) < 200 {
					seenText[line] = true
					s.Text = append(s.Text, line)
				}
			}
			role := atspiRole(f.tag)
			if role == "" && f.tag == "canvas" && f.name != "" && (f.w*f.h)/(sw*sh) < 0.25 {
				role = "listitem"
			}
			if role == "" && f.tag == "label" && f.name != "" && f.w >= 20 && f.h >= 14 && f.w < sw*0.45 && f.h < 90 && (f.app != "gnome-shell" || f.name == "Activities") {
				role = "listitem"
			}
			if role == "" {
				continue
			}
			if role != "listitem" && role != "option" && !(f.enabled || f.editable || f.expand || f.checkable || f.focusable) {
				continue
			}
			label := f.name
			if label == "" && role != "textbox" {
				label = txt
			}
			if label == "" && role != "textbox" && role != "slider" {
				continue
			}
			if role == "listitem" && (f.w > sw*0.85 || f.h > 200) {
				continue
			}
			if len(items) >= oswMaxElements*2 {
				continue
			}
			r := Rect{X: f.x / sw, Y: f.y / sh, W: f.w / sw, H: f.h / sh}
			appKey := strings.ToLower(strings.TrimSpace(cmp.Or(f.app, activeApp, fallbackApp, "desktop")))
			loc := buildOSWLocator(appKey, role, f.name, r, locCount)
			val := f.val
			if f.tag == "password-text" {
				val = "sensitive"
			} else if (role == "checkbox" || role == "radio") && f.checked {
				val = "checked"
			} else if role == "textbox" && (val != "" || txt != "" && txt != label) {
				val = "filled"
			} else if f.selected && val == "" {
				val = "selected"
			}
			actions := []string{"click"}
			if role == "textbox" {
				actions = []string{"type"}
			} else if role == "combobox" {
				actions = []string{"click", "select"}
			}
			items = append(items, oswParsed{
				el: Element{
					Role:    role,
					Label:   label,
					Locator: loc,
					Value:   val,
					Actions: actions,
					Bounds:  r,
				},
				app: appKey,
				tag: f.tag,
			})
		}
	}
	if activeApp != "" && !strings.EqualFold(activeApp, "gnome-shell") {
		filtered := make([]oswParsed, 0, len(items))
		for _, it := range items {
			if !strings.EqualFold(it.app, "gnome-shell") {
				filtered = append(filtered, it)
			}
		}
		if len(filtered) >= 3 {
			items = filtered
		}
	}
	if len(items) > oswMaxElements {
		items = items[:oswMaxElements]
	}
	for _, it := range items {
		loc := it.el.Locator
		meta.rects[loc] = it.el.Bounds
		meta.roles[loc] = it.el.Role
		meta.values[loc] = it.el.Value
		meta.tags[loc] = it.tag
		s.Elements = append(s.Elements, it.el)
	}
	s.App = cmp.Or(activeApp, fallbackApp, "ubuntu")
	meta.activeApp = s.App
	s.Title = activeTitle
	s.Canvas = hasLargeCanvas && len(s.Elements) < 10
	return s, meta
}

func buildOSWLocator(app, role, name string, r Rect, counts map[string]int) string {
	clean := strings.Join(strings.Fields(strings.NewReplacer("[", " ", "]", " ").Replace(name)), " ")
	if len(clean) > 40 {
		clean = clean[:40]
	}
	var base string
	if clean != "" && role != "listitem" {
		base = fmt.Sprintf("osw:%s|%s[%s]", app, role, clean)
	} else {
		base = fmt.Sprintf("pt:%.3f,%.3f", r.X+r.W/2, r.Y+r.H/2)
	}
	counts[base]++
	if counts[base] > 1 && !strings.HasPrefix(base, "pt:") {
		return fmt.Sprintf("%s#%d", base, counts[base])
	}
	return base
}

func atspiRole(tag string) string {
	switch tag {
	case "push-button", "toggle-button", "button", "icon":
		return "button"
	case "text", "entry", "password-text", "spin-button", "terminal", "searchbox", "textbox", "textfield", "textarea":
		return "textbox"
	case "combo-box":
		return "combobox"
	case "check-box", "check-menu-item":
		return "checkbox"
	case "radio-button", "radio-menu-item":
		return "radio"
	case "page-tab", "tabelement":
		return "tab"
	case "menu-item", "menu":
		return "menuitem"
	case "option":
		return "option"
	case "slider":
		return "slider"
	case "link":
		return "link"
	case "list-item", "tree-item", "table-cell":
		return "listitem"
	}
	return ""
}

func parsePair(s string) (float64, float64, bool) {
	s = strings.TrimSpace(strings.Trim(s, "()"))
	a, b, ok := strings.Cut(s, ",")
	if !ok {
		return 0, 0, false
	}
	x, err1 := strconv.ParseFloat(strings.TrimSpace(a), 64)
	y, err2 := strconv.ParseFloat(strings.TrimSpace(b), 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return x, y, true
}

var oswKeyAliases = map[string]string{
	"control": "ctrl", "option": "alt",
	"meta": "win", "cmd": "win", "command": "win", "super": "win",
	"return": "enter", "escape": "esc", "del": "delete",
	"arrowup": "up", "arrowdown": "down", "arrowleft": "left", "arrowright": "right",
}

func oswKeys(combo string) []string {
	var out []string
	for p := range strings.SplitSeq(combo, "+") {
		if k := strings.ToLower(strings.TrimSpace(p)); k != "" {
			out = append(out, cmp.Or(oswKeyAliases[k], k))
		}
	}
	return out
}
