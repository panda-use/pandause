package driver

import (
	"context"
	"fmt"
	"strings"
	"time"
)

var Version = "dev"

type Rect struct {
	X float64 `json:"x,omitempty"`
	Y float64 `json:"y,omitempty"`
	W float64 `json:"w,omitempty"`
	H float64 `json:"h,omitempty"`
}

type Element struct {
	Navigation string   `json:"navigation,omitempty"`
	Role       string   `json:"role"`
	Label      string   `json:"label"`
	Locator    string   `json:"locator"`
	Value      string   `json:"value,omitempty"`
	Href       string   `json:"href,omitempty"`
	Context    string   `json:"context,omitempty"`
	Actions    []string `json:"actions,omitempty"`
	Bounds     Rect     `json:"bounds,omitempty"`
}

type Screen struct {
	App         string    `json:"app"`
	Window      string    `json:"window,omitempty"`
	URL         string    `json:"url,omitempty"`
	Title       string    `json:"title,omitempty"`
	Status      int       `json:"status,omitempty"`
	MutOrigin   string    `json:"mut_origin,omitempty"`
	MutStatus   int       `json:"mut_status,omitempty"`
	MutEndpoint string    `json:"mut_endpoint,omitempty"`
	MutSeq      int64     `json:"mut_seq,omitempty"`
	DHash       string    `json:"dhash,omitempty"`
	Busy        bool      `json:"busy,omitempty"`
	Mutating    bool      `json:"mutating,omitempty"`
	Overlay     bool      `json:"overlay,omitempty"`
	Canvas      bool      `json:"canvas,omitempty"`
	ScrollY     int       `json:"scroll_y,omitempty"`
	ScrollH     int       `json:"scroll_h,omitempty"`
	ViewportH   int       `json:"viewport_h,omitempty"`
	ObservedAt  string    `json:"observed_at,omitempty"`
	Elements    []Element `json:"elements"`
	Text        []string  `json:"text,omitempty"`
	ImagePNG    []byte    `json:"-"`
}

type Action struct {
	Kind      string  `json:"kind"`
	Locator   string  `json:"locator,omitempty"`
	Input     string  `json:"input,omitempty"`
	ToLocator string  `json:"to_locator,omitempty"`
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
	ToX       float64 `json:"to_x,omitempty"`
	ToY       float64 `json:"to_y,omitempty"`
	DeltaY    int     `json:"delta_y,omitempty"`
}

type Target struct {
	App     string
	URL     string
	Browser string
}

type Driver interface {
	Observe(ctx context.Context, wantImage bool) (Screen, error)
	Act(ctx context.Context, a Action) error
	Close() error
}

type Evaluator interface {
	Eval(ctx context.Context, js string) (string, error)
}

type Screenshotter interface {
	Screenshot(ctx context.Context) ([]byte, error)
}

const (
	maxRenderedElements = 100
	maxRenderedText     = 3000
)

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func capContext(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return fmt.Sprintf("%.90q", s)
}

func describeElement(e Element, withCoords, withClick bool, ctx string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%.20q %.100q", e.Role, e.Label)
	if e.Value != "" {
		fmt.Fprintf(&b, " %.120q", e.Value)
	}
	if len(e.Actions) > 0 && (withClick || len(e.Actions) != 1 || e.Actions[0] != "click") {
		fmt.Fprintf(&b, " (%s)", strings.Join(e.Actions, ","))
	}
	if withCoords && e.Bounds.W > 0 && e.Bounds.H > 0 {
		fmt.Fprintf(&b, " @%.2f,%.2f", e.Bounds.X+e.Bounds.W/2, e.Bounds.Y+e.Bounds.H/2)
	}
	if ctx != "" {
		b.WriteString(" in " + ctx)
	}
	return b.String()
}

func Describe(e Element) string {
	return describeElement(e, true, true, capContext(e.Context))
}

func RenderHeader(s Screen) string {
	var b strings.Builder
	fmt.Fprintf(&b, "app %.80q title %.160q", s.App, s.Title)
	if s.URL != "" {
		fmt.Fprintf(&b, " url %.300q", s.URL)
	}
	if s.MutStatus != 0 {
		fmt.Fprintf(&b, " mut_status %d", s.MutStatus)
	}
	if s.ScrollH > 0 {
		seen := min(s.ScrollY+s.ViewportH, s.ScrollH)
		fmt.Fprintf(&b, " scroll %d/%d (%d%%)", s.ScrollY, s.ScrollH, seen*100/s.ScrollH)
	}
	if s.Overlay {
		b.WriteString(" [overlay]")
	}
	b.WriteString("\n")
	return b.String()
}

func inViewport(b Rect) bool {
	return b.W > 0 && b.H > 0 && b.X < 1 && b.Y < 1 && b.X+b.W > 0 && b.Y+b.H > 0
}

func Render(s Screen) string {
	var b strings.Builder
	b.WriteString(RenderHeader(s))
	prevCtx := ""
	writeEl := func(i int, e Element) {
		ctx := capContext(e.Context)
		showCtx := ""
		if ctx != prevCtx {
			showCtx = ctx
			prevCtx = ctx
		}
		desc := describeElement(e, s.URL == "" || e.Label == "" || strings.HasPrefix(e.Locator, "oopif:"), false, showCtx)
		if e.Href != "" {
			fmt.Fprintf(&b, "[%d] %s href=%.40q\n", i, desc, e.Href)
		} else {
			fmt.Fprintf(&b, "[%d] %s\n", i, desc)
		}
	}
	if len(s.Elements) <= maxRenderedElements {
		for i, e := range s.Elements {
			writeEl(i, e)
		}
	} else {
		var vis, rest []int
		for i, e := range s.Elements {
			if inViewport(e.Bounds) {
				vis = append(vis, i)
			} else {
				rest = append(rest, i)
			}
		}
		for _, i := range append(vis, rest...)[:maxRenderedElements] {
			writeEl(i, s.Elements[i])
		}
		fmt.Fprintf(&b, "... (+%d more elements)\n", len(s.Elements)-maxRenderedElements)
	}
	size := 0
	for _, line := range s.Text {
		size += len(line)
		if size > maxRenderedText {
			break
		}
		fmt.Fprintf(&b, "text %q\n", line)
	}
	return b.String()
}
