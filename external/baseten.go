package external

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBasetenURL   = "https://inference.baseten.co/v1/systemone"
	defaultBasetenModel = "decision-models/baseten-bison-latest"
)

type Baseten struct {
	client *http.Client
	url    string
	model  string
	apiKey string
}

func NewBaseten(model, apiKey string) (*Baseten, error) {
	return &Baseten{
		client: &http.Client{Timeout: 30 * time.Second},
		url:    cmp.Or(strings.TrimSpace(os.Getenv("BASETEN_DECISIONS_URL")), defaultBasetenURL),
		model:  cmp.Or(model, defaultBasetenModel),
		apiKey: apiKey,
	}, nil
}

type basetenAnswer struct {
	Type          string             `json:"type"`
	Probabilities map[string]float64 `json:"probabilities"`
	Noul          *float64           `json:"noul"`
}

func (b *Baseten) Choose(ctx context.Context, input Input, instructions string, options map[string]string, thresholds ...map[string]float64) (string, float64, error) {
	if len(options) == 0 {
		return "", 0, nil
	}
	questions := map[string]any{}
	for i, criteria := range choiceCriteria(options) {
		questions[strconv.Itoa(i)] = map[string]any{
			"type":         "choice",
			"instructions": instructions,
			"criteria":     criteria,
		}
	}
	answers, err := b.decide(ctx, input, questions)
	if err != nil {
		return "", 0, err
	}
	var probSets []map[string]float64
	for _, a := range answers {
		if a.Type == "choice" {
			probSets = append(probSets, a.Probabilities)
		}
	}
	choice, confidence := pickChoice(probSets, thresholds...)
	return choice, confidence, nil
}

func (b *Baseten) Yes(ctx context.Context, input Input, questions map[string]string) (map[string]float64, error) {
	qs := make(map[string]any, len(questions))
	for k, q := range questions {
		qs[k] = map[string]any{
			"type":         "noul",
			"instructions": q,
		}
	}
	answers, err := b.decide(ctx, input, qs)
	if err != nil {
		return nil, err
	}
	yes := make(map[string]float64, len(questions))
	for k := range questions {
		got, ok := answers[k]
		if !ok || got.Noul == nil {
			return nil, fmt.Errorf("no answer to question %q", k)
		}
		yes[k] = *got.Noul
	}
	return yes, nil
}

func (b *Baseten) decide(ctx context.Context, input Input, questions map[string]any) (map[string]basetenAnswer, error) {
	var state any = input.Text
	if len(input.ImagePNG) > 0 {
		dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(input.ImagePNG)
		state = map[string]any{
			"messages": []map[string]any{{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": input.Text},
					{"type": "image_url", "image_url": map[string]string{"url": dataURL}},
				},
			}},
		}
	}
	payload, err := json.Marshal(map[string]any{
		"model":     b.model,
		"state":     state,
		"questions": questions,
	})
	if err != nil {
		return nil, err
	}
	type respBody struct {
		Answers map[string]basetenAnswer `json:"answers"`
		Usage   struct {
			InputTokens int `json:"input_tokens"`
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	out, err := withRetry(ctx, func() (respBody, error) {
		var parsed respBody
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(payload))
		if err != nil {
			return parsed, err
		}
		req.Header.Set("Authorization", "Api-Key "+b.apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := b.client.Do(req)
		if err != nil {
			return parsed, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return parsed, err
		}
		if resp.StatusCode >= 400 {
			return parsed, fmt.Errorf("baseten HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		return parsed, json.Unmarshal(raw, &parsed)
	})
	if err != nil {
		return nil, err
	}
	RecordUsage(ctx, 1, cmp.Or(out.Usage.InputTokens, out.Usage.TotalTokens))
	return out.Answers, nil
}
