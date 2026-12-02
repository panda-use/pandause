package external

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

const otherOptionDesc = "Nothing in this list should be acted on next."

type Input struct {
	Text     string
	ImagePNG []byte
}

type Usage struct {
	Calls       int
	InputTokens int
}

type usageKey struct{}

func WithUsage(ctx context.Context, u *Usage) context.Context {
	return context.WithValue(ctx, usageKey{}, u)
}

func RecordUsage(ctx context.Context, calls, inputTokens int) {
	if u, ok := ctx.Value(usageKey{}).(*Usage); ok && u != nil {
		u.Calls += calls
		u.InputTokens += inputTokens
	}
}

type Decider interface {
	Choose(ctx context.Context, input Input, instructions string, options map[string]string, thresholds ...map[string]float64) (string, float64, error)
	Yes(ctx context.Context, input Input, questions map[string]string) (map[string]float64, error)
}

func New(ctx context.Context, provider, model, apiKey string) (Decider, error) {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "none" {
		return nil, nil
	}
	if p == "" {
		if apiKey != "" {
			p = "baseten"
		} else if k := os.Getenv("BASETEN_API_KEY"); k != "" {
			p, apiKey = "baseten", k
		} else if k := cmp.Or(os.Getenv("GEMINI_API_KEY"), os.Getenv("GOOGLE_API_KEY")); k != "" {
			p, apiKey = "google", k
		} else if k := os.Getenv("OPENAI_API_KEY"); k != "" {
			p, apiKey = "openai", k
		} else {
			return nil, nil
		}
	}
	switch p {
	case "baseten", "bison":
		if apiKey = cmp.Or(apiKey, os.Getenv("BASETEN_API_KEY")); apiKey == "" {
			return nil, nil
		}
		return NewBaseten(model, apiKey)
	case "google", "gemini":
		if apiKey = cmp.Or(apiKey, os.Getenv("GEMINI_API_KEY"), os.Getenv("GOOGLE_API_KEY")); apiKey == "" {
			return nil, nil
		}
		return NewGoogle(ctx, model, apiKey)
	case "openai":
		if apiKey = cmp.Or(apiKey, os.Getenv("OPENAI_API_KEY")); apiKey == "" {
			return nil, nil
		}
		return NewOpenAI(model, apiKey)
	default:
		return nil, fmt.Errorf("unsupported decision provider %q", provider)
	}
}

func choiceCriteria(options map[string]string) []map[string]string {
	var out []map[string]string
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(options)), 254) {
		criteria := map[string]string{"other": otherOptionDesc}
		for _, k := range chunk {
			criteria[k] = options[k]
		}
		out = append(out, criteria)
	}
	return out
}

func pickChoice(probSets []map[string]float64, thresholds ...map[string]float64) (string, float64) {
	var floor map[string]float64
	if len(thresholds) > 0 {
		floor = thresholds[0]
	}
	choice, confidence, passed := "", 0.0, false
	for _, probs := range probSets {
		other := probs["other"]
		for id, p := range probs {
			pass := id != "other" && p >= max(floor[id], other)
			if pass && !passed || pass == passed && p >= confidence {
				choice, confidence, passed = id, p, pass
			}
		}
	}
	return choice, confidence
}

func withRetry[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	res, err := fn()
	if err != nil && isTransient(err) {
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(350 * time.Millisecond):
		}
		res, err = fn()
	}
	return res, err
}

func isTransient(err error) bool {
	s := err.Error()
	return strings.Contains(s, "429") || strings.Contains(s, "500") || strings.Contains(s, "502") || strings.Contains(s, "503") || strings.Contains(s, "504") || strings.Contains(s, "RESOURCE_EXHAUSTED") || strings.Contains(s, "UNAVAILABLE")
}
