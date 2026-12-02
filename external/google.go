package external

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/decisions"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

const defaultGoogleModel = "gemini-decision-1"

type Google struct {
	genai *genai.Client
	model string
}

func NewGoogle(ctx context.Context, model, apiKey string) (*Google, error) {
	c, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:      apiKey,
		HTTPClient:  &http.Client{Timeout: 30 * time.Second},
		HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta"},
	})
	if err != nil {
		return nil, err
	}
	return &Google{
		genai: c,
		model: cmp.Or(model, defaultGoogleModel),
	}, nil
}

func (g *Google) Choose(ctx context.Context, input Input, instructions string, options map[string]string, thresholds ...map[string]float64) (string, float64, error) {
	if len(options) == 0 {
		return "", 0, nil
	}
	questions := map[string]decisions.Question{}
	for i, criteria := range choiceCriteria(options) {
		questions[strconv.Itoa(i)] = decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions(instructions),
			Criteria:     criteria,
		})
	}
	answers, err := g.decide(ctx, input, questions)
	if err != nil {
		return "", 0, err
	}
	var probSets []map[string]float64
	for _, a := range answers {
		if a.ChoiceAnswer != nil {
			probSets = append(probSets, a.ChoiceAnswer.GetProbabilities())
		}
	}
	choice, confidence := pickChoice(probSets, thresholds...)
	return choice, confidence, nil
}

func (g *Google) Yes(ctx context.Context, input Input, questions map[string]string) (map[string]float64, error) {
	qs := map[string]decisions.Question{}
	for k, q := range questions {
		qs[k] = decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions(q),
		})
	}
	answers, err := g.decide(ctx, input, qs)
	if err != nil {
		return nil, err
	}
	yes := map[string]float64{}
	for k := range questions {
		got := answers[k].NoulAnswer
		if got == nil {
			return nil, fmt.Errorf("no answer to question %q", k)
		}
		yes[k] = got.Noul
	}
	return yes, nil
}

func (g *Google) decide(ctx context.Context, input Input, questions map[string]decisions.Question) (map[string]decisions.Answer, error) {
	in := decisions.NewInput(input.Text)
	if len(input.ImagePNG) > 0 {
		b64 := base64.StdEncoding.EncodeToString(input.ImagePNG)
		mime := interactions.ImageContentMimeType("image/png")
		in = decisions.NewInput([]decisions.DecisionInputContent{
			decisions.NewDecisionInputContent(interactions.TextContent{Text: input.Text}),
			decisions.NewDecisionInputContent(interactions.ImageContent{Data: &b64, MimeType: &mime}),
		})
	}
	req := operations.CreateDecisionRequest{Body: decisions.CreateDecisionRequest{
		Model:     g.model,
		Input:     in,
		Questions: questions,
	}}
	res, err := withRetry(ctx, func() (*operations.CreateDecisionResponse, error) {
		return g.genai.Decisions.Create(ctx, req)
	})
	if err != nil {
		return nil, err
	}
	toks := 0
	if u := res.CreateDecisionResponse.GetUsage(); u != nil {
		if u.TotalInputTokens != nil {
			toks = *u.TotalInputTokens
		} else if u.TotalTokens != nil {
			toks = *u.TotalTokens
		}
	}
	RecordUsage(ctx, 1, toks)
	return res.CreateDecisionResponse.Answers, nil
}
