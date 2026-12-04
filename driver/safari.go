package driver

import (
	"bufio"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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
	safariOpenScript  = `on run {theWindow, theURL, show}
	tell application "Safari"
		if theURL is "" then
			try
				set wId to theWindow as integer
				return (wId as text) & " " & (index of current tab of window id wId)
			end try
			if (count of windows) > 0 then
				set wId to id of front window
				return (wId as text) & " " & (index of current tab of front window)
			end if
		end if
		try
			set theTab to index of (make new tab at end of tabs of window id (theWindow as integer) with properties {URL:theURL})
			if show is "1" then set current tab of window id (theWindow as integer) to tab theTab of window id (theWindow as integer)
			return theWindow & " " & theTab
		end try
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
function run([window, tab, source]) {
	const safari = Application('Safari')
	const page = safari.windows.byId(Number(window)).tabs[tab - 1]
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
			const req = JSON.parse(line)
			if (req[0] === 'nav') {
				const cur = String(page.url() || '')
				if (req[1] && req[1] !== 'about:blank' && req[1] !== cur) {
					try { safari.doJavaScript('window.stategraph = Object.assign(window.stategraph || {}, { gone: true })', { in: page }) } catch {}
					page.url = req[1]
				}
				reply = JSON.stringify({ ok: true })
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
	safariMu     sync.Mutex
	safariWindow string
	safariPool   []*safari
	safariOwned  int
	SafariShow   = "1"
	errLocked    = errors.New("Safari returned no page content; enable Safari > Develop > Allow JavaScript from Apple Events")
)

type safari struct {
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
	Error     string  `json:"error"`
	Ready     bool    `json:"ready"`
	OK        bool    `json:"ok"`
	HasVal    bool    `json:"has_val"`
	Checkable bool    `json:"checkable"`
	Checked   bool    `json:"checked"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Screen
}

func OpenSafari(ctx context.Context, targetURL string) (Driver, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	reuse := cmp.Or(os.Getenv("PANDAUSE_FRESH"), os.Getenv("STATEGRAPH_FRESH")) != "1" && cmp.Or(os.Getenv("PANDAUSE_REUSE_TAB"), os.Getenv("STATEGRAPH_REUSE_TAB")) != "0"
	safariMu.Lock()
	for reuse && len(safariPool) > 0 {
		s := safariPool[len(safariPool)-1]
		safariPool = safariPool[:len(safariPool)-1]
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
	show := SafariShow
	if safariOwned > 0 {
		show = "0"
	}
	out, err := osascript(ctx, safariOpenScript, safariWindow, targetURL, show)
	if err != nil {
		return nil, err
	}
	id, tab, _ := strings.Cut(out, " ")
	safariWindow = id
	helper := exec.Command("osascript", "-l", "JavaScript", "-e", safariEvalScript, id, tab, browserJS)
	stdin, _ := helper.StdinPipe()
	stdout, _ := helper.StdoutPipe()
	attached := targetURL == ""
	own := !attached && reuse && safariOwned == 0
	if own {
		safariOwned++
	}
	return &safari{helper: helper, stdin: stdin, stdout: bufio.NewReader(stdout), winID: id, tabIdx: tab, reuse: own, attached: attached}, helper.Start()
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
			if wantImage {
				page.ImagePNG = captureWindowPNG(ctx, "Safari")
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
	_, err := s.call(ctx, a.Kind, loc, input, a.ToLocator)
	return err
}

func (s *safari) Eval(ctx context.Context, js string) (string, error) {
	src := strings.TrimSpace(js)
	if src == "" {
		src = defaultExtractJS
	}
	script := `on run {w, t, code}
	tell application "Safari"
		return do JavaScript code in tab (t as integer) of window id (w as integer)
	end tell
end run`
	out, err := osascript(ctx, script, s.winID, s.tabIdx, wrapEvalJS(src, false, false))
	if (err != nil || out == "") && src != defaultExtractJS {
		out, err = osascript(ctx, script, s.winID, s.tabIdx, wrapEvalJS(src, false, true))
	}
	if err != nil {
		return "", err
	}
	return parseExtractReply(out)
}

func (s *safari) Close() error {
	if s.reuse && !s.broken.Load() && s.helper != nil && s.helper.Process != nil {
		safariMu.Lock()
		safariPool = append(safariPool, s)
		safariMu.Unlock()
		return nil
	}
	if s.reuse {
		safariMu.Lock()
		if safariOwned > 0 {
			safariOwned--
		}
		if s.broken.Load() {
			safariWindow = ""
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
			close tab (t as integer) of window id (w as integer)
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
	safariOwned = 0
	safariMu.Unlock()
	for _, s := range pool {
		s.reuse = false
		s.attached = true
		_ = s.Close()
	}
}
