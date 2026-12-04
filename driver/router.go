package driver

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"
)

type Opener func(ctx context.Context, target Target) (Driver, error)

func Open(ctx context.Context, target Target) (Driver, error) {
	browser := strings.ToLower(strings.TrimSpace(target.Browser))
	app := strings.ToLower(strings.TrimSpace(target.App))
	rawURL := strings.TrimSpace(target.URL)
	if rawURL == "" && (strings.HasPrefix(app, "http://") || strings.HasPrefix(app, "https://")) {
		rawURL = strings.TrimSpace(target.App)
	}
	isChrome := browser == "chrome" || app == "chrome" || app == "google chrome" || app == "com.google.chrome"
	isSafari := browser == "safari" || app == "safari" || app == "com.apple.safari"
	if strings.TrimSpace(cmp.Or(os.Getenv("PANDAUSE_CDP_URL"), os.Getenv("STATEGRAPH_CDP_URL"))) != "" && (rawURL != "" || browser != "" || isChrome || isSafari) {
		return OpenChrome(ctx, rawURL)
	}
	pref := strings.ToLower(strings.TrimSpace(cmp.Or(os.Getenv("PANDAUSE_DRIVER"), os.Getenv("STATEGRAPH_DRIVER"))))
	if browser == "" && rawURL == "" && (pref == "cua" || strings.TrimSpace(cmp.Or(os.Getenv("PANDAUSE_CUA_CMD"), os.Getenv("STATEGRAPH_CUA_CMD"))) != "") {
		return OpenCua(ctx, target.App)
	}
	if base := strings.TrimRight(cmp.Or(os.Getenv("PANDAUSE_OSWORLD_URL"), os.Getenv("STATEGRAPH_OSWORLD_URL")), "/"); base != "" && browser == "" {
		return OpenOSWorld(ctx, base, target.App)
	}
	if isChrome {
		return OpenChrome(ctx, rawURL)
	}
	if isSafari {
		return OpenSafari(ctx, rawURL)
	}
	if rawURL != "" {
		if runtime.GOOS == "darwin" && strings.ToLower(strings.TrimSpace(cmp.Or(os.Getenv("PANDAUSE_BROWSER"), os.Getenv("STATEGRAPH_BROWSER")))) == "safari" {
			return OpenSafari(ctx, rawURL)
		}
		if findChromeBinary() != "" || runtime.GOOS != "darwin" {
			return OpenChrome(ctx, rawURL)
		}
		return OpenSafari(ctx, rawURL)
	}
	if pref == "cua" || (pref == "" && runtime.GOOS != "darwin" && CuaAvailable()) {
		return OpenCua(ctx, target.App)
	}
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("native desktop control on %s requires cua-driver (or pass a URL to automate Chrome)", runtime.GOOS)
	}
	return OpenMacOS(ctx, target.App)
}

func CanonicalApp(target Target) string {
	app := strings.TrimSpace(strings.ToLower(target.App))
	if app != "" && app != "safari" && app != "chrome" && app != "google chrome" && app != "com.google.chrome" && app != "com.apple.safari" && !strings.HasPrefix(app, "http://") && !strings.HasPrefix(app, "https://") {
		return strings.TrimPrefix(app, "www.")
	}
	raw := target.URL
	if raw == "" && (strings.HasPrefix(target.App, "http://") || strings.HasPrefix(target.App, "https://")) {
		raw = target.App
	}
	if raw != "" {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
		}
	}
	return app
}
