package driver

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	chromeQuietCap    = 2 * time.Second
	chromeSettleCap   = 5 * time.Second
	chromeObserveCap  = 25 * time.Second
	chromeRPCCap      = 45 * time.Second
	chromeSettlePoll  = 25 * time.Millisecond
	chromeSettleQuiet = "80"
	chromeSettleJS    = `(() => {
  const href = location.href || ''
  if (href.startsWith('chrome-error:')) {
    const m = (document.body?.innerText || '').match(/ERR_[A-Z0-9_]+/)
    return JSON.stringify({ error: m ? 'net::' + m[0] : 'page load error' })
  }
  const sg = window.stategraph
  const now = Date.now()
  if (sg?.gone && ((sg.goneURL && href !== sg.goneURL) || now - (sg.goneAt || 0) > 2500)) sg.gone = false
  if (sg?.gone) return '{}'
  const pending = sg?.pending ? [...sg.pending.values()] : []
  const waiting = pending.some((v) => v.at >= (sg.acted || 0) && now - v.at < 450) || Boolean(sg?.left && now - sg.left < 5000)
  const hasBody = Boolean(document.body && (document.body.childElementCount > 0 || (document.body.textContent || '').trim().length > 0))
  return JSON.stringify({ state: document.readyState || '', url: href, title: document.title || '', waiting, has_body: hasBody })
})()`
)

var (
	chromeProcMu        sync.Mutex
	chromeManaged       string
	chromeCmd           *exec.Cmd
	chromeTargetsMu     sync.Mutex
	chromeInputMu       sync.Mutex
	chromeActiveTargets = map[string]bool{}
	chromeOwnedTargets  = map[string]bool{}
)

const defaultExtractJS = `(() => {
  const norm = (s) => (s || '').replace(/\s+/g, ' ').trim();
  const text = (document.body?.innerText || '').trim();
  const tables = [...document.querySelectorAll('table')].slice(0, 20).map((t) =>
    [...t.querySelectorAll('tr')].slice(0, 80).map((r) =>
      [...r.querySelectorAll('th,td')].map((c) => norm(c.innerText))
    ).filter((r) => r.some(Boolean))
  ).filter((t) => t.length > 0);
  const seen = new Set();
  const links = [];
  for (const a of document.querySelectorAll('a[href]')) {
    if (links.length >= 100) break;
    const href = a.href;
    if (!href || /^(javascript|mailto|tel):/i.test(href) || seen.has(href)) continue;
    seen.add(href);
    links.push({ text: norm(a.innerText || a.getAttribute('aria-label') || a.title).slice(0, 120), href });
  }
  const json_ld = [...document.querySelectorAll('script[type="application/ld+json"]')].slice(0, 10).map((s) => {
    try { return JSON.parse(s.textContent || ''); } catch { return null; }
  }).filter(Boolean);
  return { url: location.href, title: document.title, json_ld, tables, links, text };
})()`

func wrapEvalJS(src string, async, body bool) string {
	kw, aw := "", ""
	if async {
		kw, aw = "async ", "await "
	}
	inner := "(" + src + "\n)"
	if body {
		inner = "(" + kw + "() => { " + src + "\n})()"
	}
	return "(" + kw + `() => { try { let __v = ` + aw + inner + `; if (typeof __v === "function") __v = ` + aw + `__v(); return JSON.stringify({ ok: true, value: __v === undefined ? null : __v }); } catch (e) { return JSON.stringify({ ok: false, error: String(e && e.message || e) }); } })()`
}

type chromeCDP struct {
	baseURL   string
	targetID  string
	contextID string
	sessionID string
	reuseTab  bool
	conn      *websocket.Conn
	mu        sync.Mutex
	seq       int64
	broken    bool
	closed    bool
}

func OpenChrome(ctx context.Context, targetURL string) (Driver, error) {
	fresh := cmp.Or(os.Getenv("PANDAUSE_FRESH"), os.Getenv("STATEGRAPH_FRESH")) == "1"
	reuse := !fresh && cmp.Or(os.Getenv("PANDAUSE_REUSE_TAB"), os.Getenv("STATEGRAPH_REUSE_TAB")) != "0"
	if targetURL == "" && !reuse {
		targetURL = "about:blank"
	}
	base, err := ensureChromeCDP(ctx)
	if err != nil {
		return nil, err
	}
	return openChromeSession(ctx, base, targetURL, reuse, fresh)
}

func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func (c *chromeCDP) pickReusableTarget(ctx context.Context, targetURL string) (string, string) {
	raw, err := c.rpc(ctx, "Target.getTargets", nil)
	if err != nil {
		return "", ""
	}
	var res struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return "", ""
	}
	wantHost := urlHost(targetURL)
	forceAny := cmp.Or(os.Getenv("PANDAUSE_REUSE_TAB"), os.Getenv("STATEGRAPH_REUSE_TAB")) == "1"
	live := make(map[string]bool, len(res.TargetInfos))
	for _, t := range res.TargetInfos {
		if t.Type == "page" {
			live[t.TargetID] = true
		}
	}
	chromeTargetsMu.Lock()
	defer chromeTargetsMu.Unlock()
	for id := range chromeOwnedTargets {
		if !live[id] && !chromeActiveTargets[id] {
			delete(chromeOwnedTargets, id)
		}
	}
	var targetID, curURL, fallbackID, fallbackURL string
	for _, t := range res.TargetInfos {
		if t.Type != "page" || chromeActiveTargets[t.TargetID] {
			continue
		}
		if wantHost != "" && urlHost(t.URL) == wantHost {
			targetID, curURL = t.TargetID, t.URL
			break
		}
		if fallbackID == "" && (forceAny || chromeOwnedTargets[t.TargetID] || t.URL == "" || t.URL == "about:blank" || strings.HasPrefix(t.URL, "chrome://newtab")) {
			fallbackID, fallbackURL = t.TargetID, t.URL
		}
	}
	if targetID == "" {
		targetID, curURL = fallbackID, fallbackURL
	}
	if targetID != "" {
		chromeActiveTargets[targetID] = true
		chromeOwnedTargets[targetID] = true
	}
	return targetID, curURL
}

func openChromeSession(ctx context.Context, base, targetURL string, reuse, fresh bool) (Driver, error) {
	conn, err := dialBrowserCDP(ctx, base)
	if err != nil {
		return nil, err
	}
	c := &chromeCDP{baseURL: base, reuseTab: reuse, conn: conn}
	var targetID, curURL string
	if reuse {
		targetID, curURL = c.pickReusableTarget(ctx, targetURL)
	}
	reusedTarget := targetID != ""
	if targetID == "" {
		params := map[string]any{"url": "about:blank"}
		if fresh {
			ctxID, err := c.rpcField(ctx, "Target.createBrowserContext", map[string]any{"disposeOnDetach": false}, "browserContextId")
			if err != nil {
				_ = conn.Close()
				return nil, err
			}
			c.contextID = ctxID
			params["browserContextId"] = ctxID
			params["width"] = 1280
			params["height"] = 840
		}
		tid, err := c.rpcField(ctx, "Target.createTarget", params, "targetId")
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		chromeTargetsMu.Lock()
		chromeActiveTargets[tid] = true
		c.reuseTab = reuse && len(chromeOwnedTargets) < 1
		if c.reuseTab {
			chromeOwnedTargets[tid] = true
		}
		chromeTargetsMu.Unlock()
		targetID, curURL = tid, "about:blank"
	}
	enTimeout := 5 * time.Second
	if reusedTarget {
		enTimeout = 2 * time.Second
	}
	if err := c.attach(ctx, targetID, enTimeout); err != nil {
		if c.targetID == "" {
			chromeTargetsMu.Lock()
			delete(chromeActiveTargets, targetID)
			delete(chromeOwnedTargets, targetID)
			chromeTargetsMu.Unlock()
			c.reuseTab = false
			if !reusedTarget {
				c.targetID = targetID
			}
		}
		_ = c.Close()
		if reusedTarget && ctx.Err() == nil {
			return openChromeSession(ctx, base, targetURL, false, fresh)
		}
		return nil, err
	}
	if targetURL != "" && targetURL != "about:blank" && targetURL != curURL {
		if err := c.navigate(ctx, targetURL, curURL); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	return c, nil
}

func (c *chromeCDP) attach(ctx context.Context, targetID string, enTimeout time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attachLocked(ctx, targetID, enTimeout)
}

func (c *chromeCDP) attachLocked(ctx context.Context, targetID string, enTimeout time.Duration) error {
	c.sessionID = ""
	sid, err := c.rpcFieldLocked(ctx, "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}, "sessionId")
	if err != nil {
		return err
	}
	c.targetID = targetID
	c.sessionID = sid
	enCtx, cancelEn := context.WithTimeout(ctx, enTimeout)
	_, err = c.rpcLocked(enCtx, "Page.enable", nil)
	cancelEn()
	if err == nil {
		bootCtx, cancelBoot := context.WithTimeout(ctx, 5*time.Second)
		_, err = c.rpcLocked(bootCtx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": "(" + browserJS + ")('boot')"})
		cancelBoot()
	}
	if err != nil {
		slog.Warn("cdp page setup", "err", err)
		if c.broken || isDeadMsg(err) || errors.Is(err, context.DeadlineExceeded) {
			c.broken = true
			return err
		}
	}
	if headers := extraHeaders(); len(headers) > 0 {
		_, _ = c.rpcLocked(ctx, "Network.enable", nil)
		_, _ = c.rpcLocked(ctx, "Network.setExtraHTTPHeaders", map[string]any{"headers": headers})
		if c.broken {
			return errors.New("cdp connection closed")
		}
	}
	return nil
}

func (c *chromeCDP) navigate(ctx context.Context, targetURL, curURL string) error {
	markGone := curURL != "" && curURL != "about:blank"
	if markGone {
		_, _ = c.rpc(ctx, "Runtime.evaluate", map[string]any{
			"expression": "window.stategraph = Object.assign(window.stategraph || {}, { gone: true, goneAt: Date.now(), goneURL: location.href })",
		})
	}
	rawNav, err := c.rpc(ctx, "Page.navigate", map[string]any{"url": targetURL})
	if err != nil {
		return err
	}
	var nav struct {
		LoaderID  string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	if json.Unmarshal(rawNav, &nav) == nil {
		if nav.ErrorText != "" {
			if nav.ErrorText == "net::ERR_HTTP_RESPONSE_CODE_FAILURE" {
				slog.Warn("cdp navigate http error", "url", targetURL, "err", nav.ErrorText)
			} else {
				return errors.New(nav.ErrorText)
			}
		}
		if nav.LoaderID == "" && markGone {
			_, _ = c.rpc(ctx, "Runtime.evaluate", map[string]any{
				"expression": "if (window.stategraph) window.stategraph.gone = false",
			})
		}
	}
	return nil
}

func extraHeaders() map[string]string {
	raw := strings.TrimSpace(cmp.Or(os.Getenv("PANDAUSE_EXTRA_HEADERS"), os.Getenv("STATEGRAPH_EXTRA_HEADERS")))
	if raw == "" {
		return nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		slog.Warn("invalid PANDAUSE_EXTRA_HEADERS", "err", err)
		return nil
	}
	return out
}

func browserWSURL(ctx context.Context, base string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/json/version", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("chrome CDP status %d", resp.StatusCode)
	}
	var ver struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ver); err != nil || ver.WebSocketDebuggerURL == "" {
		return "", errors.New("chrome CDP missing browser webSocketDebuggerUrl")
	}
	return ver.WebSocketDebuggerURL, nil
}

func dialBrowserCDP(ctx context.Context, base string) (*websocket.Conn, error) {
	ws := base
	if !strings.HasPrefix(ws, "ws://") && !strings.HasPrefix(ws, "wss://") {
		var err error
		ws, err = browserWSURL(ctx, base)
		if err != nil {
			return nil, err
		}
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, ws, nil)
	return conn, err
}

func browserRPC(ctx context.Context, base, method string, params map[string]any) (json.RawMessage, error) {
	conn, err := dialBrowserCDP(ctx, base)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return (&chromeCDP{conn: conn}).rpc(ctx, method, params)
}

func sharedChromeBase(ctx context.Context, stateDir string) string {
	if cdpAlive(ctx, "http://127.0.0.1:9222", 400*time.Millisecond) {
		return "http://127.0.0.1:9222"
	}
	if raw, err := os.ReadFile(filepath.Join(stateDir, "chrome.url")); err == nil {
		if u := strings.TrimSpace(string(raw)); u != "" && cdpAlive(ctx, u, 400*time.Millisecond) {
			return u
		}
	}
	return ""
}

func ensureChromeCDP(ctx context.Context) (string, error) {
	if explicit := strings.TrimRight(cmp.Or(os.Getenv("PANDAUSE_CDP_URL"), os.Getenv("STATEGRAPH_CDP_URL")), "/"); explicit != "" {
		if strings.HasPrefix(explicit, "ws://") || strings.HasPrefix(explicit, "wss://") {
			return explicit, nil
		}
		if cdpAlive(ctx, explicit, 5*time.Second) {
			return explicit, nil
		}
		return "", fmt.Errorf("chrome CDP not reachable at %s", explicit)
	}
	home, _ := os.UserHomeDir()
	stateDir := filepath.Join(home, ".pandause")
	if base := sharedChromeBase(ctx, stateDir); base != "" {
		return base, nil
	}
	chromeProcMu.Lock()
	defer chromeProcMu.Unlock()
	if chromeManaged != "" && cdpAlive(ctx, chromeManaged, 400*time.Millisecond) {
		return chromeManaged, nil
	}
	if base := sharedChromeBase(ctx, stateDir); base != "" {
		return base, nil
	}
	_ = os.MkdirAll(stateDir, 0o755)
	lockPath := filepath.Join(stateDir, "chrome.lock")
	if info, err := os.Stat(lockPath); err == nil && time.Since(info.ModTime()) > 15*time.Second {
		_ = os.Remove(lockPath)
	}
	lf, lockErr := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if lockErr != nil {
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) {
			if base := sharedChromeBase(ctx, stateDir); base != "" {
				return base, nil
			}
			if err := sleepCtx(ctx, 150*time.Millisecond); err != nil {
				return "", err
			}
		}
		return "", errors.New("timed out waiting for shared Chrome CDP")
	}
	_ = lf.Close()
	defer os.Remove(lockPath)
	if base := sharedChromeBase(ctx, stateDir); base != "" {
		return base, nil
	}
	bin := findChromeBinary()
	if bin == "" {
		return "", errors.New("Chrome binary not found; install Google Chrome or set PANDAUSE_CDP_URL")
	}
	port := 9222
	if l, err := net.Listen("tcp", "127.0.0.1:9222"); err == nil {
		l.Close()
	} else {
		l2, err2 := net.Listen("tcp", "127.0.0.1:0")
		if err2 != nil {
			return "", err2
		}
		port = l2.Addr().(*net.TCPAddr).Port
		l2.Close()
	}

	profile := filepath.Join(stateDir, "chrome-profile")
	_ = os.MkdirAll(profile, 0o755)
	args := []string{
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + profile,
		"--no-first-run",
		"--no-default-browser-check",
		"--window-size=1280,840",
	}
	if cmp.Or(os.Getenv("PANDAUSE_HEADLESS"), os.Getenv("STATEGRAPH_HEADLESS")) == "1" {
		args = append(args, "--headless=new")
	}
	if runtime.GOOS == "linux" {
		args = append(args, "--no-sandbox", "--disable-dev-shm-usage", "--disable-gpu")
	}
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		return "", err
	}
	chromeCmd = cmd
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cdpAlive(ctx, base, 400*time.Millisecond) {
			chromeManaged = base
			_ = os.WriteFile(filepath.Join(stateDir, "chrome.url"), []byte(base), 0o644)
			return base, nil
		}
		if err := sleepCtx(ctx, 100*time.Millisecond); err != nil {
			return "", err
		}
	}
	return "", errors.New("timed out waiting for Chrome CDP to start")
}

func findChromeBinary() string {
	candidates := []string{
		os.Getenv("PANDAUSE_CHROME_BIN"),
		os.Getenv("STATEGRAPH_CHROME_BIN"),
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
	}
	if runtime.GOOS == "windows" {
		for _, p := range [][2]string{
			{"ProgramFiles", `Google\Chrome\Application\chrome.exe`},
			{"ProgramFiles(x86)", `Google\Chrome\Application\chrome.exe`},
			{"LocalAppData", `Google\Chrome\Application\chrome.exe`},
			{"ProgramFiles(x86)", `Microsoft\Edge\Application\msedge.exe`},
			{"ProgramFiles", `Microsoft\Edge\Application\msedge.exe`},
		} {
			if base := os.Getenv(p[0]); base != "" {
				candidates = append(candidates, filepath.Join(base, p[1]))
			}
		}
	}
	for _, c := range candidates {
		if c != "" {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func cdpAlive(ctx context.Context, base string, timeout time.Duration) bool {
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := browserWSURL(c, base)
	return err == nil
}

func (c *chromeCDP) canReconnectLocked() bool {
	return !c.closed && c.baseURL != "" && c.targetID != ""
}

func (c *chromeCDP) reconnectLocked(ctx context.Context) error {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.sessionID = ""
	c.broken = true
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, err := dialBrowserCDP(dialCtx, c.baseURL)
	cancel()
	if err != nil {
		return fmt.Errorf("cdp reconnect: %w", err)
	}
	c.conn = conn
	c.broken = false
	if err := c.attachLocked(ctx, c.targetID, 5*time.Second); err != nil {
		c.broken = true
		if c.conn != nil {
			_ = c.conn.Close()
			c.conn = nil
		}
		return fmt.Errorf("cdp reconnect: %w", err)
	}
	slog.Info("cdp reconnected", "target", c.targetID)
	return nil
}

func (c *chromeCDP) rpc(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken || c.conn == nil {
		if !c.canReconnectLocked() {
			return nil, errors.New("cdp connection closed")
		}
		if err := c.reconnectLocked(ctx); err != nil {
			slog.Warn("cdp reconnect failed", "err", err)
			return nil, err
		}
	}
	return c.rpcLocked(ctx, method, params)
}

func (c *chromeCDP) rpcLocked(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if c.broken || c.conn == nil {
		return nil, errors.New("cdp connection closed")
	}
	conn := c.conn
	netConn := conn.NetConn()
	capDL := time.Now().Add(chromeRPCCap)
	dl, ok := ctx.Deadline()
	if !ok || dl.After(capDL) {
		dl = capDL
	}
	_ = conn.SetWriteDeadline(dl)
	_ = conn.SetReadDeadline(dl)
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = netConn.SetDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()
	c.seq++
	id := c.seq
	msg := map[string]any{"id": id, "method": method}
	if c.sessionID != "" {
		msg["sessionId"] = c.sessionID
	}
	if params != nil {
		msg["params"] = params
	}
	fail := func(err error) (json.RawMessage, error) {
		c.broken = true
		_ = conn.Close()
		if c.conn == conn {
			c.conn = nil
		}
		return nil, cmp.Or(ctx.Err(), err)
	}
	if err := conn.WriteJSON(msg); err != nil {
		return fail(err)
	}
	for {
		var reply struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := conn.ReadJSON(&reply); err != nil {
			return fail(err)
		}
		if reply.ID != id {
			continue
		}
		if reply.Error != nil {
			return nil, errors.New(reply.Error.Message)
		}
		return reply.Result, nil
	}
}

func extractField(raw json.RawMessage, method, field string) (string, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	val, _ := m[field].(string)
	if val == "" {
		return "", errors.New(method + " failed")
	}
	return val, nil
}

func (c *chromeCDP) rpcField(ctx context.Context, method string, params map[string]any, field string) (string, error) {
	raw, err := c.rpc(ctx, method, params)
	if err != nil {
		return "", err
	}
	return extractField(raw, method, field)
}

func (c *chromeCDP) rpcFieldLocked(ctx context.Context, method string, params map[string]any, field string) (string, error) {
	raw, err := c.rpcLocked(ctx, method, params)
	if err != nil {
		return "", err
	}
	return extractField(raw, method, field)
}

func (c *chromeCDP) evalString(ctx context.Context, expr string, await bool) (string, bool, error) {
	params := map[string]any{"expression": expr, "returnByValue": true}
	if await {
		params["awaitPromise"] = true
	}
	raw, err := c.rpc(ctx, "Runtime.evaluate", params)
	if err != nil {
		return "", false, err
	}
	var res struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				ClassName   string `json:"className"`
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", false, err
	}
	if res.ExceptionDetails != nil {
		ex := res.ExceptionDetails.Exception
		isSyntax := ex != nil && ex.ClassName == "SyntaxError"
		msg := res.ExceptionDetails.Text
		if ex != nil && ex.Description != "" {
			msg = ex.Description
		}
		return "", isSyntax, errors.New(msg)
	}
	return res.Result.Value, false, nil
}

func (c *chromeCDP) eval(ctx context.Context, args ...string) (safariReply, error) {
	var r safariReply
	encoded, _ := json.Marshal(args)
	val, _, err := c.evalString(ctx, "("+browserJS+")(..."+string(encoded)+")", false)
	if err != nil {
		return r, err
	}
	if val == "" {
		return r, errors.New("empty eval result")
	}
	if err := json.Unmarshal([]byte(val), &r); err != nil {
		return r, err
	}
	if r.Error != "" {
		return r, errors.New(r.Error)
	}
	return r, nil
}

func (c *chromeCDP) Screenshot(ctx context.Context) ([]byte, error) {
	data, err := c.rpcField(ctx, "Page.captureScreenshot", map[string]any{"format": "png"}, "data")
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(data)
}

func isDeadMsg(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "Session with given id not found") ||
		strings.Contains(s, "No target with given id") ||
		strings.Contains(s, "Target closed") ||
		strings.Contains(s, "cdp connection closed") ||
		strings.Contains(s, "cdp reconnect")
}

func (c *chromeCDP) isDead(err error) bool {
	c.mu.Lock()
	dead := c.closed || (c.broken && !c.canReconnectLocked())
	c.mu.Unlock()
	return dead || isDeadMsg(err)
}

func (c *chromeCDP) Settle(ctx context.Context) (string, string, error) {
	began := time.Now()
	var lastURL, lastTitle string
	for {
		val, _, err := c.evalString(ctx, chromeSettleJS, false)
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if err == nil && val != "" {
			var s struct {
				State   string `json:"state"`
				URL     string `json:"url"`
				Title   string `json:"title"`
				Error   string `json:"error"`
				Waiting bool   `json:"waiting"`
				HasBody bool   `json:"has_body"`
			}
			if json.Unmarshal([]byte(val), &s) == nil {
				if s.Error != "" {
					return "", "", errors.New(s.Error)
				}
				if s.URL != "" && s.URL != "about:blank" {
					lastURL, lastTitle = s.URL, s.Title
					if !s.Waiting && (s.State == "complete" || (time.Since(began) >= chromeQuietCap && s.State == "interactive" && s.HasBody)) {
						return s.URL, s.Title, nil
					}
				}
			}
		}
		if err != nil {
			slog.Warn("chrome settle failed", "err", err)
			if c.isDead(err) {
				return "", "", err
			}
		}
		if time.Since(began) >= chromeSettleCap {
			if lastURL != "" {
				return lastURL, lastTitle, nil
			}
			return "", "", cmp.Or(err, errors.New("chrome settle timed out"))
		}
		if err := sleepCtx(ctx, 50*time.Millisecond); err != nil {
			return "", "", err
		}
	}
}

func (c *chromeCDP) Observe(ctx context.Context, wantImage bool) (Screen, error) {
	began := time.Now()
	for {
		quiet := chromeSettleQuiet
		if elapsed := time.Since(began); elapsed > chromeSettleCap {
			quiet = "0"
		} else if elapsed > chromeQuietCap {
			quiet = "loaded"
		}
		page, err := c.eval(ctx, "observe", "", quiet)
		if ctx.Err() != nil {
			return Screen{}, ctx.Err()
		}
		if err == nil && page.Ready {
			page.App = cmp.Or(page.App, "chrome")
			if wantImage {
				if png, err := c.Screenshot(ctx); err != nil {
					slog.Warn("cdp screenshot failed", "err", err)
				} else {
					page.ImagePNG = png
				}
			}
			return page.Screen, nil
		}
		if err != nil {
			slog.Warn("chrome observe failed", "err", err)
			if c.isDead(err) {
				return Screen{}, err
			}
		}
		if time.Since(began) > chromeObserveCap {
			return Screen{}, cmp.Or(err, errors.New("chrome observe timed out"))
		}
		if err := sleepCtx(ctx, chromeSettlePoll); err != nil {
			return Screen{}, err
		}
	}
}

func (c *chromeCDP) ensureVisible(ctx context.Context) bool {
	if val, _, err := c.evalString(ctx, "document.visibilityState", false); err != nil || val == "visible" {
		return false
	}
	if _, err := c.rpc(ctx, "Page.bringToFront", nil); err != nil {
		slog.Warn("cdp bringToFront", "err", err)
		return false
	}
	_ = sleepCtx(ctx, 150*time.Millisecond)
	return true
}

func (c *chromeCDP) locateStable(ctx context.Context, locator, kind string, waitStable bool) (safariReply, error) {
	pt, err := c.eval(ctx, "locate_point", locator, kind)
	if err != nil || !pt.OK || !waitStable {
		return pt, err
	}
	for range 5 {
		if err := sleepCtx(ctx, 60*time.Millisecond); err != nil {
			return pt, err
		}
		next, err := c.eval(ctx, "locate_point", locator, kind)
		if err != nil || !next.OK {
			return next, err
		}
		if math.Abs(next.X-pt.X) <= 2 && math.Abs(next.Y-pt.Y) <= 2 {
			return next, nil
		}
		pt = next
	}
	return pt, nil
}

func (c *chromeCDP) Act(ctx context.Context, a Action) error {
	if a.Kind == "open" {
		u := strings.TrimSpace(a.Input)
		if parsed, err := url.Parse(u); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("not a web address %s", a.Input)
		}
		return c.navigate(ctx, u, "current")
	}
	chromeInputMu.Lock()
	defer chromeInputMu.Unlock()
	wasHidden := c.ensureVisible(ctx)
	if a.Kind == "hotkey" {
		_, _ = c.eval(ctx, "prep_key", "", a.Input)
		return c.dispatchKey(ctx, a.Input)
	}
	if strings.HasPrefix(a.Locator, "pt:") || (a.Locator == "" && (a.X > 0 || a.Y > 0)) {
		return c.dispatchMouse(ctx, a)
	}
	if (a.Kind == "click" || a.Kind == "double_click" || a.Kind == "triple_click" || a.Kind == "right_click" || a.Kind == "hover") && a.Locator != "" {
		pt, err := c.locateStable(ctx, a.Locator, a.Kind, wasHidden)
		if err != nil {
			return err
		}
		if pt.OK {
			if a.Kind == "hover" {
				_, err := c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": pt.X, "y": pt.Y})
				return err
			}
			if err := c.clickAt(ctx, a.Kind, pt.X, pt.Y); err != nil {
				return err
			}
			if pt.Checkable && a.Kind == "click" {
				_, _ = c.eval(ctx, "verify_toggle", a.Locator, strconv.FormatBool(pt.Checked))
			}
			return nil
		}
	}
	if a.Kind == "type" {
		pt, err := c.eval(ctx, "prep_type", a.Locator)
		if err != nil {
			return err
		}
		if pt.OK {
			hasVal := pt.HasVal
			if pt.X > 0 || pt.Y > 0 {
				if err := c.clickAt(ctx, "click", pt.X, pt.Y); err != nil {
					return err
				}
				if hasVal {
					if sel, err := c.eval(ctx, "prep_type", a.Locator, "select"); err == nil {
						hasVal = sel.HasVal
					}
				}
			}
			if err := c.typeText(ctx, a.Input, hasVal); err != nil {
				return err
			}
			_, _ = c.eval(ctx, "commit_type", a.Locator)
			return nil
		}
	}
	input := a.Input
	if a.Kind == "scroll" && input == "" && a.DeltaY != 0 {
		input = strconv.Itoa(a.DeltaY)
	}
	_, err := c.eval(ctx, a.Kind, a.Locator, input, a.ToLocator)
	return err
}

func keyParams(typ string, r rune) map[string]any {
	ch := string(r)
	p := map[string]any{"type": typ, "key": ch}
	if typ == "keyDown" {
		p["text"] = ch
		p["unmodifiedText"] = ch
	}
	var code string
	var vk int
	switch {
	case r >= 'a' && r <= 'z':
		vk = int(r - 'a' + 'A')
		code = "Key" + string(rune(vk))
	case r >= 'A' && r <= 'Z':
		vk, code, p["modifiers"] = int(r), "Key"+ch, 8
	case r >= '0' && r <= '9':
		vk, code = int(r), "Digit"+ch
	case r == ' ':
		vk, code = 32, "Space"
	}
	if vk > 0 {
		p["code"], p["windowsVirtualKeyCode"], p["nativeVirtualKeyCode"] = code, vk, vk
	}
	return p
}

func (c *chromeCDP) typeRune(ctx context.Context, r rune) error {
	if r >= 0x20 && r <= 0x7e {
		if _, err := c.rpc(ctx, "Input.dispatchKeyEvent", keyParams("keyDown", r)); err != nil {
			return err
		}
		_, err := c.rpc(ctx, "Input.dispatchKeyEvent", keyParams("keyUp", r))
		return err
	}
	ch := string(r)
	if _, err := c.rpc(ctx, "Input.dispatchKeyEvent", map[string]any{"type": "rawKeyDown", "key": ch}); err != nil {
		return err
	}
	if _, err := c.rpc(ctx, "Input.insertText", map[string]any{"text": ch}); err != nil {
		return err
	}
	_, err := c.rpc(ctx, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": ch})
	return err
}

func (c *chromeCDP) typeText(ctx context.Context, text string, hasVal bool) error {
	if hasVal {
		for _, typ := range []string{"keyDown", "keyUp"} {
			if _, err := c.rpc(ctx, "Input.dispatchKeyEvent", map[string]any{
				"type":                  typ,
				"key":                   "Backspace",
				"code":                  "Backspace",
				"windowsVirtualKeyCode": 8,
				"nativeVirtualKeyCode":  8,
			}); err != nil {
				return err
			}
		}
	}
	runes := []rune(text)
	if len(runes) == 0 {
		return nil
	}
	if len(runes) > 1 {
		if _, err := c.rpc(ctx, "Input.insertText", map[string]any{"text": string(runes[:len(runes)-1])}); err != nil {
			return err
		}
	}
	return c.typeRune(ctx, runes[len(runes)-1])
}

func (c *chromeCDP) clickAt(ctx context.Context, kind string, x, y float64) error {
	btn := "left"
	if kind == "right_click" {
		btn = "right"
	}
	_, _ = c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y})
	count := 1
	switch kind {
	case "double_click":
		count = 2
	case "triple_click":
		count = 3
	}
	for n := 1; n <= count; n++ {
		if _, err := c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": y, "button": btn, "clickCount": n}); err != nil {
			return err
		}
		if _, err := c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": x, "y": y, "button": btn, "clickCount": n}); err != nil {
			return err
		}
	}
	return nil
}

func (c *chromeCDP) dispatchKey(ctx context.Context, combo string) error {
	parts := strings.Split(combo, "+")
	key := strings.TrimSpace(parts[len(parts)-1])
	switch strings.ToLower(key) {
	case "enter", "return":
		key = "Enter"
	case "esc", "escape":
		key = "Escape"
	case "tab":
		key = "Tab"
	case "backspace":
		key = "Backspace"
	case "space", "":
		if parts[len(parts)-1] == " " || strings.EqualFold(key, "space") {
			key = "Space"
		}
	}
	mods := 0
	for _, m := range parts[:len(parts)-1] {
		switch strings.ToLower(strings.TrimSpace(m)) {
		case "alt", "option":
			mods |= 1
		case "ctrl", "control":
			mods |= 2
		case "meta", "cmd", "command":
			mods |= 4
		case "shift":
			mods |= 8
		}
	}
	vks := map[string]int{"Enter": 13, "Escape": 27, "Tab": 9, "Backspace": 8, "ArrowDown": 40, "ArrowUp": 38, "ArrowLeft": 37, "ArrowRight": 39, "Space": 32}
	vk := vks[key]
	code := key
	if key == "Space" {
		key = " "
	}
	params := map[string]any{"type": "rawKeyDown", "key": key, "code": code, "modifiers": mods}
	if vk > 0 {
		params["windowsVirtualKeyCode"] = vk
		params["nativeVirtualKeyCode"] = vk
	}
	if key == "Enter" {
		params["text"] = "\r"
	} else if len(key) == 1 && mods == 0 {
		params["text"] = key
	}
	if _, err := c.rpc(ctx, "Input.dispatchKeyEvent", params); err != nil {
		return err
	}
	if key == "Enter" {
		_, _ = c.rpc(ctx, "Input.dispatchKeyEvent", map[string]any{"type": "char", "text": "\r", "modifiers": mods})
	}
	params["type"] = "keyUp"
	_, err := c.rpc(ctx, "Input.dispatchKeyEvent", params)
	return err
}

func (c *chromeCDP) dispatchMouse(ctx context.Context, a Action) error {
	vw, vh := 1280.0, 840.0
	if val, _, err := c.evalString(ctx, "(() => { if (window.stategraph) { window.stategraph.changed = window.stategraph.acted = Date.now(); window.stategraph.dialog = ''; } return JSON.stringify([window.innerWidth,window.innerHeight]); })()", false); err == nil {
		var dims [2]float64
		if json.Unmarshal([]byte(val), &dims) == nil && dims[0] > 0 && dims[1] > 0 {
			vw, vh = dims[0], dims[1]
		}
	}
	nx, ny := a.X, a.Y
	if nx == 0 && ny == 0 {
		if rest, ok := strings.CutPrefix(a.Locator, "pt:"); ok {
			if px, py, ok := parsePair(rest); ok {
				nx, ny = px, py
			}
		}
	}
	x, y := nx*vw, ny*vh
	if a.Kind == "hover" {
		_, err := c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y})
		return err
	}
	if a.Kind == "scroll" {
		dy := a.DeltaY
		if dy == 0 && a.Input != "" {
			dy, _ = strconv.Atoi(strings.TrimSpace(a.Input))
		}
		if dy == 0 {
			dy = 400
		}
		_, err := c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": x, "y": y, "deltaX": 0, "deltaY": float64(dy)})
		return err
	}
	if a.Kind == "drag" {
		_, _ = c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y})
		_, _ = c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1})
		_, _ = c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": a.ToX * vw, "y": a.ToY * vh, "buttons": 1})
		_, err := c.rpc(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": a.ToX * vw, "y": a.ToY * vh, "button": "left", "clickCount": 1})
		return err
	}
	if a.Kind == "type" {
		if err := c.clickAt(ctx, "click", x, y); err != nil {
			return err
		}
		return c.typeText(ctx, a.Input, false)
	}
	return c.clickAt(ctx, a.Kind, x, y)
}

func (c *chromeCDP) Eval(ctx context.Context, js string) (string, error) {
	src := strings.TrimSpace(js)
	if src == "" {
		src = defaultExtractJS
	}
	val, isSyntax, err := c.evalString(ctx, wrapEvalJS(src, true, false), true)
	if err != nil && isSyntax && src != defaultExtractJS {
		val, _, err = c.evalString(ctx, wrapEvalJS(src, true, true), true)
	}
	if err != nil {
		return "", err
	}
	return parseExtractReply(val)
}

func parseExtractReply(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty eval result")
	}
	var reply struct {
		OK    bool            `json:"ok"`
		Value json.RawMessage `json:"value"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		return raw, nil
	}
	if !reply.OK {
		return "", errors.New(cmp.Or(reply.Error, "extract eval failed"))
	}
	var str string
	if json.Unmarshal(reply.Value, &str) == nil {
		return str, nil
	}
	return string(reply.Value), nil
}

func (c *chromeCDP) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	tid, sid, ctxID := c.targetID, c.sessionID, c.contextID
	keep := c.reuseTab && !c.broken
	c.sessionID = ""
	c.mu.Unlock()
	if tid != "" {
		defer func() {
			chromeTargetsMu.Lock()
			delete(chromeActiveTargets, tid)
			chromeTargetsMu.Unlock()
		}()
		if !keep {
			chromeTargetsMu.Lock()
			delete(chromeOwnedTargets, tid)
			chromeTargetsMu.Unlock()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if sid != "" {
		_, _ = c.rpc(ctx, "Target.detachFromTarget", map[string]any{"sessionId": sid})
	}
	cleanup := func(method string, params map[string]any) {
		if _, err := c.rpc(ctx, method, params); err != nil && c.baseURL != "" {
			_, _ = browserRPC(ctx, c.baseURL, method, params)
		}
	}
	if !keep && tid != "" {
		cleanup("Target.closeTarget", map[string]any{"targetId": tid})
	}
	if ctxID != "" {
		cleanup("Target.disposeBrowserContext", map[string]any{"browserContextId": ctxID})
	}
	c.mu.Lock()
	c.broken = true
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.mu.Unlock()
	return nil
}

func CloseManagedChrome() {
	chromeProcMu.Lock()
	defer chromeProcMu.Unlock()
	if chromeCmd != nil && chromeCmd.Process != nil {
		if chromeManaged != "" {
			client := &http.Client{Timeout: 500 * time.Millisecond}
			if resp, err := client.Get(chromeManaged + "/json/list"); err == nil {
				var tabs []struct {
					Type string `json:"type"`
				}
				_ = json.NewDecoder(resp.Body).Decode(&tabs)
				resp.Body.Close()
				pages := 0
				for _, t := range tabs {
					if t.Type == "page" {
						pages++
					}
				}
				if pages > 1 {
					return
				}
			}
		}
		_ = chromeCmd.Process.Kill()
		_ = chromeCmd.Wait()
		chromeCmd = nil
		chromeManaged = ""
	}
}
