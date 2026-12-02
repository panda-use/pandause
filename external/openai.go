package external

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

const defaultOpenAIModel = "gpt-6-luna"

type OpenAI struct {
	client openai.Client
	model  string
}

func NewOpenAI(model, apiKey string) (*OpenAI, error) {
	opts := []option.RequestOption{option.WithAPIKey(apiKey)}
	if base := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")); base != "" {
		opts = append(opts, option.WithBaseURL(base))
	}
	return &OpenAI{
		client: openai.NewClient(opts...),
		model:  cmp.Or(model, defaultOpenAIModel),
	}, nil
}

func (o *OpenAI) Choose(ctx context.Context, input Input, instructions string, options map[string]string, thresholds ...map[string]float64) (string, float64, error) {
	if len(options) == 0 {
		return "", 0, nil
	}
	var questions []openai.DecisionNewParamsQuestionUnion
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(options)), 254) {
		choices := make([]openai.DecisionNewParamsQuestionChoiceChoice, 0, len(chunk)+1)
		choices = append(choices, openai.DecisionNewParamsQuestionChoiceChoice{
			Value:       openai.DecisionNewParamsQuestionChoiceChoiceValueUnion{OfString: openai.String("other")},
			Description: openai.String(otherOptionDesc),
		})
		for _, k := range chunk {
			choices = append(choices, openai.DecisionNewParamsQuestionChoiceChoice{
				Value:       openai.DecisionNewParamsQuestionChoiceChoiceValueUnion{OfString: openai.String(k)},
				Description: openai.String(options[k]),
			})
		}
		questions = append(questions, openai.DecisionNewParamsQuestionUnion{
			OfChoice: &openai.DecisionNewParamsQuestionChoice{
				Name:         openai.String(strconv.Itoa(len(questions))),
				Instructions: openai.DecisionNewParamsQuestionChoiceInstructionsUnion{OfString: openai.String(instructions)},
				Choices:      choices,
			},
		})
	}
	answers, err := o.decide(ctx, input, questions)
	if err != nil {
		return "", 0, err
	}
	var probSets []map[string]float64
	for _, a := range answers {
		if a.Type != "choice" {
			continue
		}
		ca := a.AsChoice()
		probs := make(map[string]float64, len(ca.Probabilities))
		for _, p := range ca.Probabilities {
			probs[p.Value.AsString()] = p.Probability
		}
		probSets = append(probSets, probs)
	}
	choice, confidence := pickChoice(probSets, thresholds...)
	return choice, confidence, nil
}

func (o *OpenAI) Yes(ctx context.Context, input Input, questions map[string]string) (map[string]float64, error) {
	qs := make([]openai.DecisionNewParamsQuestionUnion, 0, len(questions))
	for _, k := range slices.Sorted(maps.Keys(questions)) {
		qs = append(qs, openai.DecisionNewParamsQuestionUnion{
			OfPredicate: &openai.DecisionNewParamsQuestionPredicate{
				Name:         openai.String(k),
				Instructions: openai.DecisionNewParamsQuestionPredicateInstructionsUnion{OfString: openai.String(questions[k])},
			},
		})
	}
	answers, err := o.decide(ctx, input, qs)
	if err != nil {
		return nil, err
	}
	yes := make(map[string]float64, len(questions))
	for _, a := range answers {
		if a.Type == "predicate" {
			yes[a.Name] = a.AsPredicate().Probability
		}
	}
	for k := range questions {
		if _, ok := yes[k]; !ok {
			return nil, fmt.Errorf("no answer to question %q", k)
		}
	}
	return yes, nil
}

func (o *OpenAI) decide(ctx context.Context, input Input, questions []openai.DecisionNewParamsQuestionUnion) ([]openai.DecisionAnswerUnion, error) {
	in := openai.DecisionNewParamsInputUnion{OfString: openai.String(input.Text)}
	if len(input.ImagePNG) > 0 {
		dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(input.ImagePNG)
		in = openai.DecisionNewParamsInputUnion{
			OfDecisionInputMessageArray: []openai.DecisionInputMessageParam{
				{
					Content: openai.DecisionInputMessageContentUnionParam{
						OfParts: []openai.DecisionInputPartUnionParam{
							openai.DecisionInputPartParamOfInputText(input.Text),
							openai.DecisionInputPartParamOfInputImage(dataURL),
						},
					},
				},
			},
		}
	}
	res, err := withRetry(ctx, func() (*openai.Decision, error) {
		return o.client.Decisions.New(ctx, openai.DecisionNewParams{
			Model:     o.model,
			Input:     in,
			Questions: questions,
		})
	})
	if err != nil {
		return nil, err
	}
	RecordUsage(ctx, 1, int(cmp.Or(res.Usage.InputTokens, res.Usage.TotalTokens)))
	return res.Answers, nil
}
