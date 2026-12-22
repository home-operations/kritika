package model

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// fakeStepper answers every Step with resp and records the request.
type fakeStepper struct {
	resp StepResponse
	err  error
	got  StepRequest
}

func (f *fakeStepper) Step(_ context.Context, req StepRequest) (StepResponse, error) {
	f.got = req
	return f.resp, f.err
}

func TestStructuredComplete(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}}}`)
	req := CompletionRequest{
		System: "sys", User: "review this", Model: "acme/large", Fallbacks: []string{"acme/small"}, Session: "run-1",
		Schema: schema, SchemaName: "findings", MaxTokens: 4096, Effort: EffortLow,
		Check: func(raw string) error {
			if raw == `{"summary":1}` {
				return errors.New("the summary is no string")
			}
			return nil
		},
	}
	usage := Usage{Input: 100, CacheRead: 400, CacheWrite: 50, Output: 30}
	tests := []struct {
		name    string
		resp    StepResponse
		err     error
		want    CompletionResponse
		wantErr string
		// noAnswer is whether the error is ErrNoAnswer.
		noAnswer bool
	}{
		{
			name: "the tool call's input is the raw answer",
			resp: StepResponse{
				ToolCalls: []ToolCall{{ID: "c1", Name: "findings", Input: json.RawMessage(` {"summary":"ok"} `)}},
				Stop:      StopToolUse, Usage: usage, CostUSD: 0.01, Model: "acme/large", Upstream: "Acme",
			},
			want: CompletionResponse{
				Raw: `{"summary":"ok"}`, Model: "acme/large", Upstream: "Acme",
				InputTokens: 550, CachedTokens: 400, OutputTokens: 30, CostUSD: 0.01,
			},
		},
		{
			name:    "text only is an error",
			resp:    StepResponse{Text: "I think it is fine.", Stop: StopEndTurn, Model: "acme/large"},
			wantErr: "acme/large did not call findings (stop end_turn)", noAnswer: true,
		},
		{
			name:    "an answer cut off before the call says so",
			resp:    StepResponse{Stop: StopMaxTokens, Model: "acme/large", Usage: usage, CostUSD: 0.01},
			wantErr: "acme/large was cut off after 30 output tokens", noAnswer: true,
		},
		{
			name: "an answer cut off within the call says so",
			resp: StepResponse{
				ToolCalls: []ToolCall{{ID: "c1", Name: "findings", Input: json.RawMessage(`{"summary":"o`)}}, Stop: StopMaxTokens, Model: "acme/large",
			},
			wantErr: "acme/large was cut off after 0 output tokens", noAnswer: true,
		},
		{
			name: "a cut-off call that parses can lack a field, so it is no answer",
			resp: StepResponse{
				ToolCalls: []ToolCall{{ID: "c1", Name: "findings", Input: json.RawMessage(`{}`)}}, Stop: StopMaxTokens, Model: "acme/large",
			},
			wantErr: "acme/large was cut off after 0 output tokens", noAnswer: true,
		},
		{
			name:    "a call to another tool is an error",
			resp:    StepResponse{ToolCalls: []ToolCall{{ID: "c1", Name: "other", Input: json.RawMessage(`{}`)}}},
			wantErr: "did not call findings", noAnswer: true,
		},
		{
			name:    "an answer that the check refuses is an error",
			resp:    StepResponse{ToolCalls: []ToolCall{{ID: "c1", Name: "findings", Input: json.RawMessage(`{"summary":1}`)}}, Usage: usage},
			wantErr: "the summary is no string", noAnswer: true,
		},
		{
			name:    "stepper error is returned",
			err:     errors.New("boom"),
			wantErr: "boom",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeStepper{resp: tt.resp, err: tt.err}
			got, err := Structured{Stepper: f}.Complete(t.Context(), req)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to mention %q", err, tt.wantErr)
				}
				if errors.Is(err, ErrNoAnswer) != tt.noAnswer {
					t.Fatalf("err = %v, want it to be ErrNoAnswer: %v", err, tt.noAnswer)
				}
				// What the call cost is known, whatever became of its answer.
				spent := CompletionResponse{Model: tt.resp.Model, InputTokens: tt.resp.Usage.Prompt(), CachedTokens: tt.resp.Usage.CacheRead,
					OutputTokens: tt.resp.Usage.Output, CostUSD: tt.resp.CostUSD}
				if got != spent {
					t.Fatalf("resp = %+v, want what the call cost and no answer, %+v", got, spent)
				}
			} else if err != nil {
				t.Fatalf("Complete: %v", err)
			} else if got != tt.want {
				t.Fatalf("resp = %+v, want %+v", got, tt.want)
			}

			s := f.got
			if s.Model != "acme/large" || !slices.Equal(s.Fallbacks, []string{"acme/small"}) || s.Session != "run-1" ||
				s.MaxTokens != 4096 || s.Effort != EffortLow || s.System != "sys" {
				t.Fatalf("step request = %+v; model, fallbacks, session, max tokens, effort and system must pass through", s)
			}
			if len(s.Tools) != 1 || s.Tools[0].Name != "findings" || string(s.Tools[0].InputSchema) != string(schema) {
				t.Fatalf("tools = %+v; want the one schema tool", s.Tools)
			}
			if s.ToolChoice != (ToolChoice{}) {
				t.Fatalf("tool choice = %+v; want it left to the model", s.ToolChoice)
			}
			if !s.Once {
				t.Fatal("the step is not marked once: no other step reads it back")
			}
			if len(s.Messages) != 1 || s.Messages[0].Role != RoleUser || !strings.HasPrefix(s.Messages[0].Text, "review this\n\n") ||
				!strings.Contains(s.Messages[0].Text, "calling the findings tool") {
				t.Fatalf("messages = %+v; want the single user message, told to answer by calling the tool", s.Messages)
			}
		})
	}
}

// TestStructuredNoToolCall: an answer with no tool call is an error.
func TestStructuredNoToolCall(t *testing.T) {
	if _, err := (Structured{Stepper: &fakeStepper{}}).Complete(t.Context(), CompletionRequest{SchemaName: "x"}); err == nil {
		t.Fatal("no tool call was not an error")
	}
}
