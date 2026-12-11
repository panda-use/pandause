package driver

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/publicsuffix"
)

//go:embed browser.js
var browserJS string

const (
	safariSettleCap   = 4 * time.Second
	safariObserveCap  = 25 * time.Second
	safariSettlePoll  = 15 * time.Millisecond
	safariSettleQuiet = "35"
	safariLockGrace   = 4 * time.Second
	safariOpenCap     = 20 * time.Second
	safariOpenScript  = `on run {theURL}
	tell application "Safari"
		if theURL is "" then
			if (count of windows) > 0 then
				set wId to id of front window
				return (wId as text) & " " & (index of current tab of front window)
			end if
		end if
		set others to id of windows
		make new document
		repeat
			repeat with candidate in (get id of windows)
				set opened to contents of candidate
				if others does not contain opened then
					set bounds of window id opened to {0, 40, 1280, 840}
					set URL of current tab of window id opened to theURL
					set theTab to index of current tab of window id opened
					return (opened as text) & " " & theTab
				end if
			end repeat
			delay 0.05
		end repeat
	end tell
end run`
	safariEvalScript = `ObjC.import('Foundation')
function run([window, tab, source, attached]) {
	const safari = Application('Safari')
	const win = safari.windows.byId(Number(window))
	const page = win.tabs[tab - 1]
	const stdin = $.NSFileHandle.fileHandleWithStandardInput
	const stdout = $.NSFileHandle.fileHandleWithStandardOutput
	for (;;) {
		const request = $.NSMutableData.alloc.init
		let line
		while (!line?.endsWith('\n')) {
			const chunk = stdin.availableData
			if ($.NSString.alloc.initWithDataEncoding(chunk, $.NSUTF8StringEncoding).js === '') return
			request.appendData(chunk)
			line = $.NSString.alloc.initWithDataEncoding(request, $.NSUTF8StringEncoding).js
		}
		let reply
		try {
			if (attached === 'false' && win.tabs.length !== 1) throw Error('Safari tabs changed')
			const req = JSON.parse(line)
			if (req.length === 2 && req[0] === 'nav') {
				try { safari.doJavaScript('window.stategraph = Object.assign(window.stategraph || {}, { gone: true, goneAt: Date.now() })', { in: page }) } catch {}
				page.url = req[1]
				reply = JSON.stringify({ ok: true })
			} else if (req.length === 2 && req[0] === 'evaluate') {
				reply = safari.doJavaScript(req[1], { in: page })
			} else {
				reply = safari.doJavaScript('(' + source + ')(...' + JSON.stringify(req) + ')', { in: page })
			}
		} catch (error) {
			reply = JSON.stringify({ error: String(error) })
		}
		stdout.writeData($((reply ?? '') + '\n').dataUsingEncoding($.NSUTF8StringEncoding))
	}
}`
)

var (
	safariMu   sync.Mutex
	safariPool *safari
	errLocked  = errors.New("no Safari page content; enable Safari > Develop > Allow JavaScript from Apple Events")
)

func browserSite(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return host
	}
	site, _ := publicsuffix.EffectiveTLDPlusOne(host)
	return cmp.Or(site, host)
}

type safari struct {
	site     string
	helper   *exec.Cmd
	stdin    io.Writer
	stdout   *bufio.Reader
	winID    string
	tabIdx   string
	reuse    bool
	attached bool
	broken   atomic.Bool
}

type safariReply struct {
	CrossFrames bool            `json:"cross_frames"`
	Error       string          `json:"error"`
	Ready       bool            `json:"ready"`
	OK          bool            `json:"ok"`
	HasVal      bool            `json:"has_val"`
	Value       json.RawMessage `json:"value"`
	X           float64         `json:"x"`
	Y           float64         `json:"y"`
	Screen
}

func OpenSafari(ctx context.Context, targetURL string) (Driver, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	reuse := targetURL != "" && cmp.Or(os.Getenv("PANDAUSE_FRESH"), os.Getenv("STATEGRAPH_FRESH")) != "1" && cmp.Or(os.Getenv("PANDAUSE_REUSE_TAB"), os.Getenv("STATEGRAPH_REUSE_TAB")) != "0"
	safariMu.Lock()
	if reuse && safariPool != nil {
		s := safariPool
		safariPool = nil
		safariMu.Unlock()
		if _, err := s.call(ctx, "nav", targetURL); err == nil {
			return s, nil
		}
		s.broken.Store(true)
		_ = s.Close()
		safariMu.Lock()
	}
	defer safariMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, safariOpenCap)
	defer cancel()
	out, err := osascript(ctx, safariOpenScript, targetURL)
	if err != nil {
		return nil, err
	}
	id, tab, _ := strings.Cut(out, " ")
	helper := exec.Command("osascript", "-l", "JavaScript", "-e", safariEvalScript, id, tab, browserJS, strconv.FormatBool(targetURL == ""))
	stdin, _ := helper.StdinPipe()
	stdout, _ := helper.StdoutPipe()
	return &safari{helper: helper, stdin: stdin, stdout: bufio.NewReader(stdout), winID: id, tabIdx: tab, reuse: reuse, attached: targetURL == ""}, helper.Start()
}

func osascript(ctx context.Context, script string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "osascript", append([]string{"-e", script, "--"}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("osascript: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func (s *safari) call(ctx context.Context, args ...string) (safariReply, error) {
	var r safariReply
	ctx, cancel := context.WithTimeout(ctx, safariObserveCap)
	defer cancel()
	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	stop := context.AfterFunc(ctx, func() {
		s.broken.Store(true)
		if s.helper != nil && s.helper.Process != nil {
			_ = s.helper.Process.Kill()
		}
	})
	defer stop()
	encoded, _ := json.Marshal(args)
	if _, err := s.stdin.Write(append(encoded, '\n')); err != nil {
		s.broken.Store(true)
		return r, err
	}
	out, err := s.stdout.ReadBytes('\n')
	if err := cmp.Or(ctx.Err(), err); err != nil {
		s.broken.Store(true)
		return r, err
	}
	if len(out) <= 1 {
		return r, errLocked
	}
	err = json.Unmarshal(out, &r)
	if r.Error != "" {
		err = errors.New(r.Error)
	}
	return r, err
}

func (s *safari) Observe(ctx context.Context, wantImage bool) (Screen, error) {
	began := time.Now()
	for quiet := safariSettleQuiet; ; {
		if time.Since(began) > safariSettleCap {
			quiet = "0"
		}
		page, err := s.call(ctx, "observe", "", quiet)
		if ctx.Err() != nil {
			return Screen{}, ctx.Err()
		}
		if err == nil && page.Ready {
			s.site = browserSite(page.URL)
			if wantImage {
				if page.ImagePNG, err = s.Screenshot(ctx); err != nil {
					slog.Warn("safari screenshot failed", "err", err)
				}
			}
			return page.Screen, nil
		}
		if err == errLocked && time.Since(began) > safariLockGrace {
			return Screen{}, err
		}
		if err != nil {
			slog.Warn("safari observe failed", "err", err)
		}
		if time.Since(began) > safariObserveCap {
			return Screen{}, cmp.Or(err, errors.New("safari observe timed out"))
		}
		if err := sleepCtx(ctx, safariSettlePoll); err != nil {
			return Screen{}, err
		}
	}
}

func (s *safari) Act(ctx context.Context, a Action) error {
	loc := a.Locator
	input := a.Input
	if a.Kind == "scroll" {
		if strings.HasPrefix(loc, "pt:") {
			loc = ""
		}
		if input == "" && a.DeltaY != 0 {
			input = strconv.Itoa(a.DeltaY)
		}
	}
	_, err := s.call(ctx, a.Kind, loc, input, a.ToLocator, s.site)
	return err
}

func (s *safari) Eval(ctx context.Context, js string) (string, error) {
	src := strings.TrimSpace(js)
	if src == "" {
		src = defaultExtractJS
	}
	ctx, cancel := context.WithTimeout(ctx, safariObserveCap)
	defer cancel()
	key := "window.__pandause_" + rand.Text()
	start := func(body bool) error {
		_, err := s.call(ctx, "evaluate", wrapEvalJS(src, body)+".then(v => "+key+" = v); '{}'")
		return err
	}
	err := start(false)
	if err != nil && strings.Contains(err.Error(), "SyntaxError") {
		err = start(true)
	}
	for err == nil {
		page, e := s.call(ctx, "evaluate", "(() => {const v = "+key+"; delete "+key+"; return v || '{}'})()")
		if e != nil {
			return "", e
		}
		if page.OK {
			return string(page.Value), nil
		}
		err = sleepCtx(ctx, safariSettlePoll)
	}
	return "", err
}

func (s *safari) Screenshot(ctx context.Context) ([]byte, error) {
	file, err := os.CreateTemp("", "pandause-*.png")
	if err != nil {
		return nil, err
	}
	file.Close()
	defer os.Remove(file.Name())
	_, err = osascript(ctx, `on run {w, t, fn}
	tell application "Safari"
		if (index of current tab of window id (w as integer)) is not (t as integer) then error "Safari tab changed"
	end tell
	do shell script "/usr/sbin/screencapture -xo -l " & (w as integer) & " " & quoted form of fn
end run`, s.winID, s.tabIdx, file.Name())
	if err != nil {
		return nil, err
	}
	return os.ReadFile(file.Name())
}

func (s *safari) Close() error {
	if s.reuse && !s.broken.Load() {
		safariMu.Lock()
		if safariPool == nil {
			safariPool = s
			safariMu.Unlock()
			return nil
		}
		safariMu.Unlock()
	}
	var err error
	if s.helper != nil && s.helper.Process != nil {
		err = s.helper.Process.Kill()
		s.helper.Wait()
	}
	if !s.attached && s.winID != "" && s.tabIdx != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = osascript(ctx, `on run {w, t}
	tell application "Safari"
		try
			if (count tabs of window id (w as integer)) is 1 then close tab (t as integer) of window id (w as integer)
		end try
	end tell
end run`, s.winID, s.tabIdx)
	}
	return err
}

func CloseSafariPool() {
	safariMu.Lock()
	pool := safariPool
	safariPool = nil
	safariMu.Unlock()
	if pool != nil {
		pool.reuse = false
		_ = pool.Close()
	}
}
