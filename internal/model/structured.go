package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrNoAnswer is a call that the provider answered, and whose answer is not
// the structured one asked for, or not all of it. The request succeeded, so
// the provider's retries and the fallback, which act on a request that
// failed, do not act on it.
var ErrNoAnswer = errors.New("model: no usable answer")

// Structured implements Completer on a Stepper. It offers one tool named
// SchemaName, whose input schema is the answer's, and tells the model to
// answer by calling it. The call's input is the answer. The prompt asks for
// the call rather than forcing it through tool_choice, which the newest
// models reject. It makes one step, which no other step reads back.
type Structured struct {
	Stepper Stepper
}

// answerWith ends the user message with the call the answer is.
func answerWith(name string) string {
	return fmt.Sprintf("Answer by calling the %s tool, and call nothing else; its input is your answer.", name)
}

// Complete implements Completer. An answer that the output cap cut off is
// ErrNoAnswer even where it holds a call that parses. A field that the cap
// cut off otherwise reads as one that the model chose to leave out. With
// ErrNoAnswer, the response still says what the call cost.
func (s Structured) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	step := StepRequest{
		Model: req.Model, Fallbacks: req.Fallbacks, Session: req.Session, System: req.System,
		Messages:  []Message{{Role: RoleUser, Text: req.User + "\n\n" + answerWith(req.SchemaName)}},
		Tools:     []ToolDef{{Name: req.SchemaName, InputSchema: req.Schema}},
		MaxTokens: req.MaxTokens, Effort: req.Effort, Once: true,
	}
	resp, err := s.Stepper.Step(ctx, step)
	if err != nil {
		return CompletionResponse{}, err
	}
	out := CompletionResponse{
		Model: resp.Model, Upstream: resp.Upstream,
		InputTokens: resp.Usage.Prompt(), CachedTokens: resp.Usage.CacheRead, OutputTokens: resp.Usage.Output,
		CostUSD: resp.CostUSD, Unpriced: resp.Unpriced,
	}
	if resp.Stop == StopMaxTokens {
		return out, fmt.Errorf("%w: %s was cut off after %d output tokens", ErrNoAnswer, resp.Model, resp.Usage.Output)
	}
	for _, c := range resp.ToolCalls {
		if c.Name != req.SchemaName {
			continue
		}
		raw := strings.TrimSpace(string(c.Input))
		if req.Check != nil {
			if err := req.Check(raw); err != nil {
				return out, fmt.Errorf("%w: %w", ErrNoAnswer, err)
			}
		}
		out.Raw = raw
		return out, nil
	}
	return out, fmt.Errorf("%w: %s did not call %s (stop %s)", ErrNoAnswer, resp.Model, req.SchemaName, resp.Stop)
}
