package driver

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

//go:embed macos.swift
var macosSwift string

var (
	buildOnce     sync.Once
	helperBin     string
	buildErr      error
	screenshotOff bool
	screenshotMu  sync.Mutex
	macPoolMu     sync.Mutex
	macPool       *macProc
)

type macProc struct {
	cmd    *exec.Cmd
	stdin  io.Writer
	stdout *bufio.Reader
	stderr bytes.Buffer
	mu     sync.Mutex
	dead   atomic.Bool
}

type macos struct {
	app string
}

type macosReply struct {
	Screen
	ImageB64 string `json:"image_b64"`
	Error    string `json:"error"`
}

func resolveMacHelper() (string, error) {
	buildOnce.Do(func() {
		var dirs []string
		if exe, err := os.Executable(); err == nil {
			dirs = append(dirs, filepath.Dir(exe))
			if real, err := filepath.EvalSymlinks(exe); err == nil {
				dirs = append(dirs, filepath.Dir(real))
			}
		}
		if cwd, err := os.Getwd(); err == nil {
			dirs = append(dirs, cwd)
		}
		for _, d := range dirs {
			cand := filepath.Join(d, "sg-macos")
			if _, err := os.Stat(cand); err == nil {
				helperBin = cand
				return
			}
		}
		home, err := os.UserHomeDir()
		if err != nil {
			buildErr = err
			return
		}
		dir := filepath.Join(home, ".stategraph")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			buildErr = err
			return
		}
		src := filepath.Join(dir, "macos.swift")
		bin := filepath.Join(dir, "sg-macos")
		if old, err := os.ReadFile(src); err == nil && string(old) == macosSwift {
			if _, err := os.Stat(bin); err == nil {
				helperBin = bin
				return
			}
		}
		if err := os.WriteFile(src, []byte(macosSwift), 0o644); err != nil {
			buildErr = err
			return
		}
		out, err := exec.Command("swiftc", "-O", src, "-o", bin).CombinedOutput()
		if err != nil {
			buildErr = errors.New("compile sg-macos: " + string(out))
			return
		}
		helperBin = bin
	})
	return helperBin, buildErr
}

func sharedMacProc() (*macProc, error) {
	macPoolMu.Lock()
	defer macPoolMu.Unlock()
	if macPool != nil && !macPool.dead.Load() {
		return macPool, nil
	}
	bin, err := resolveMacHelper()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p := &macProc{cmd: cmd, stdin: stdin, stdout: bufio.NewReaderSize(stdout, 4*1024*1024)}
	cmd.Stderr = &p.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	macPool = p
	return p, nil
}

func CloseMacOSHelper() {
	macPoolMu.Lock()
	p := macPool
	macPool = nil
	macPoolMu.Unlock()
	if p != nil && p.cmd != nil && p.cmd.Process != nil {
		p.dead.Store(true)
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	}
}

func OpenMacOS(ctx context.Context, app string) (Driver, error) {
	if _, err := sharedMacProc(); err != nil {
		return nil, err
	}
	return &macos{app: app}, nil
}

func (m *macos) call(ctx context.Context, payload map[string]any) (macosReply, error) {
	if ctx.Err() != nil {
		return macosReply{}, ctx.Err()
	}
	p, err := sharedMacProc()
	if err != nil {
		return macosReply{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var r macosReply
	stop := context.AfterFunc(ctx, func() {
		p.dead.Store(true)
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	})
	defer stop()
	raw, _ := json.Marshal(payload)
	if _, err := p.stdin.Write(append(raw, '\n')); err != nil {
		p.dead.Store(true)
		return r, err
	}
	line, err := p.stdout.ReadBytes('\n')
	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	if err != nil {
		p.dead.Store(true)
		if detail := strings.TrimSpace(p.stderr.String()); detail != "" {
			return r, errors.New(err.Error() + ": " + detail)
		}
		return r, err
	}
	if err := json.Unmarshal(line, &r); err != nil {
		return r, err
	}
	if r.Error != "" {
		return r, errors.New(r.Error)
	}
	if r.ImageB64 != "" {
		if img, err := base64.StdEncoding.DecodeString(r.ImageB64); err == nil {
			r.ImagePNG = img
		}
	}
	return r, nil
}

func (m *macos) Observe(ctx context.Context, wantImage bool) (Screen, error) {
	r, err := m.call(ctx, map[string]any{
		"op":         "observe",
		"app":        m.app,
		"want_image": wantImage,
	})
	if err != nil {
		return Screen{}, err
	}
	return r.Screen, nil
}

func (m *macos) Screenshot(ctx context.Context) ([]byte, error) {
	r, err := m.call(ctx, map[string]any{
		"op":  "screenshot",
		"app": m.app,
	})
	if err != nil {
		return nil, err
	}
	return r.ImagePNG, nil
}

func (m *macos) Act(ctx context.Context, a Action) error {
	_, err := m.call(ctx, map[string]any{
		"op":         "act",
		"app":        m.app,
		"kind":       a.Kind,
		"locator":    a.Locator,
		"input":      a.Input,
		"to_locator": a.ToLocator,
		"x":          a.X,
		"y":          a.Y,
		"to_x":       a.ToX,
		"to_y":       a.ToY,
		"delta_y":    a.DeltaY,
	})
	return err
}

func (m *macos) Close() error { return nil }

func captureWindowPNG(ctx context.Context, app string) []byte {
	screenshotMu.Lock()
	off := screenshotOff
	screenshotMu.Unlock()
	if off {
		return nil
	}
	png, err := (&macos{app: app}).Screenshot(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		screenshotMu.Lock()
		screenshotOff = true
		screenshotMu.Unlock()
		slog.Warn("window screenshot disabled", "app", app, "err", err)
		return nil
	}
	return png
}
