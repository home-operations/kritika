package model

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	responsesReasoning = `{"type":"reasoning","id":"rs_1","encrypted_content":"ciphertext","summary":[]}`
	responsesCall      = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{\"path\":\"main.go\"}","status":"completed"}`
	responsesText      = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"read it"}]}`
	responsesUsage     = `"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":60,"cache_write_tokens":15},"output_tokens":10}`
)

func TestOpenAIResponsesToolLoop(t *testing.T) {
	for _, refusal := range []bool{false, true} {
		name := "reasoning replay"
		if refusal {
			name = "retry when encrypted reasoning is refused"
		}
		t.Run(name, func(t *testing.T) {
			srv, got := responsesToolServer(t, refusal)
			c, err := NewOpenAI(OpenAIConfig{
				Provider: "test", BaseURL: srv.URL + "/v1", APIKey: "test-key", Responses: true,
				Headers: map[string]string{"X-Session": SessionPlaceholder},
				Pricing: Pricing{"~sol-latest": {Input: 2, CacheRead: 1, CacheWrite: 3, Output: 5}},
			})
			if err != nil {
				t.Fatal(err)
			}
			req := StepRequest{
				Model: "~sol-latest", System: "review the change", Session: "review-7", Effort: EffortMedium, MaxTokens: 512,
				Messages:   []Message{{Role: RoleUser, Text: "check the file"}},
				Tools:      []ToolDef{{Name: "read", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
				ToolChoice: ToolChoice{Mode: ToolChoiceTool, Name: "read"},
			}
			first, err := c.Step(t.Context(), req)
			wantCalls := []ToolCall{{ID: "call_1", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)}}
			if err != nil || first.Stop != StopToolUse || !reflect.DeepEqual(first.ToolCalls, wantCalls) ||
				first.Model != "gpt-6.2-sol" || first.ChatGPTPlan || first.Unpriced ||
				first.Usage != (Usage{Input: 25, CacheRead: 60, CacheWrite: 15, Output: 10}) || math.Abs(first.CostUSD-0.000205) > 1e-9 {
				t.Fatalf("tool turn = %+v, %v", first, err)
			}
			checkResponsesToolRequest(t, <-got.bodies)

			req.Messages = answered(req.Messages, first)
			req.ToolChoice = ToolChoice{}
			req.Once = true
			next, err := c.Step(t.Context(), req)
			if err != nil || next.Text != "read it" || next.Stop != StopEndTurn || next.ProviderOutput != nil {
				t.Fatalf("final turn = %+v, %v", next, err)
			}
			wantRequests := int32(2)
			if refusal {
				wantRequests++
			}
			if reads, steps := got.catalog.Load(), got.steps.Load(); reads != 1 || steps != wantRequests {
				t.Fatalf("got %d catalog requests and %d inference requests", reads, steps)
			}
			body := <-got.bodies
			if body["include"] != nil || body["tool_choice"] != "auto" || field(body, "input", 1, "encrypted_content") != "ciphertext" ||
				field(body, "input", 2, "call_id") != "call_1" ||
				!reflect.DeepEqual(field(body, "input", 3), asJSON(t, `{"type":"function_call_output","call_id":"call_1","output":"ok"}`)) {
				t.Fatalf("follow-up request = %#v", body)
			}
			if refusal {
				body = <-got.bodies
				if field(body, "input", 1, "type") != "function_call" ||
					field(body, "input", 1, "arguments") != `{"path":"main.go"}` ||
					!reflect.DeepEqual(field(body, "input", 2), asJSON(t, `{"type":"function_call_output","call_id":"call_1","output":"ok"}`)) {
					t.Fatalf("retry request = %#v", body)
				}
			}
		})
	}
}

type responsesToolRequests struct {
	catalog atomic.Int32
	steps   atomic.Int32
	bodies  chan map[string]any
}

func responsesToolServer(t *testing.T, refusal bool) (*httptest.Server, *responsesToolRequests) {
	t.Helper()
	got := &responsesToolRequests{bodies: make(chan map[string]any, 4)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("request did not use the configured API key")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			got.catalog.Add(1)
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-6.1-sol"},{"id":"gpt-6.2-sol"}]}`))
		case "/v1/responses":
			if r.Method != http.MethodPost || r.Header.Get("X-Session") != "review-7" {
				t.Errorf("inference request %s with headers %v", r.Method, r.Header)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			got.bodies <- body
			switch n := got.steps.Add(1); {
			case n == 1:
				_, _ = w.Write([]byte(`{"status":"completed","output":[` + responsesReasoning + "," + responsesCall + `],` + responsesUsage + `}`))
			case n == 2 && refusal:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"invalid_encrypted_content","message":"reasoning cannot be read"}}`))
			default:
				_, _ = w.Write([]byte(`{"status":"completed","output":[` + responsesText + `],` + responsesUsage + `}`))
			}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func checkResponsesToolRequest(t *testing.T, body map[string]any) {
	t.Helper()
	want := asJSON(t, `{
		"store": false,
		"instructions": "review the change",
		"prompt_cache_key": "review-7",
		"max_output_tokens": 512,
		"model": "gpt-6.2-sol",
		"reasoning": {"effort":"medium"},
		"tool_choice": {"type":"function","name":"read"},
		"tools": [{
			"type":"function",
			"name":"read",
			"strict":false,
			"parameters":{"type":"object","properties":{"path":{"type":"string"}}}
		}]
	}`).(map[string]any)
	for key, expected := range want {
		if !reflect.DeepEqual(body[key], expected) {
			t.Errorf("request %s = %#v, want %#v", key, body[key], expected)
		}
	}
	if _, ok := body["include"]; ok {
		t.Errorf("request include = %#v, which a model that does not reason refuses", body["include"])
	}
	if field(body, "input", 0, "role") != "user" || field(body, "input", 0, "content") != "check the file" {
		t.Errorf("request input = %#v", body["input"])
	}
}

func TestOpenAIResponsesTerminalStatus(t *testing.T) {
	for _, tt := range []struct {
		name          string
		body          string
		wantStop      StopReason
		wantError     string
		wantTransient bool
	}{
		{"output cap", `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + responsesText + `]}`,
			StopMaxTokens, "", false},
		{"content filter", `{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}`, "", "content_filter", false},
		{"server failure", `{"status":"failed","error":{"code":"server_error","message":"overloaded"}}`, "", "overloaded", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := fakeProvider(t, http.StatusOK, tt.body)
			c, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, APIKey: "test-key", Responses: true})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Step(t.Context(), StepRequest{Model: "test-model"})
			if tt.wantError == "" {
				if err != nil || resp.Stop != tt.wantStop || resp.Text != "read it" || !resp.Unpriced || resp.ProviderOutput != nil {
					t.Fatalf("response = %+v, %v", resp, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantError) || Transient(err) != tt.wantTransient {
				t.Fatalf("error = %v (transient: %v)", err, Transient(err))
			}
		})
	}
}

func TestOpenAIResponsesReportedCost(t *testing.T) {
	for _, tt := range []struct {
		name, cost string
		want       float64
	}{
		{"exact zero", `0`, 0},
		{"object total", `{"total_cost":0.12}`, 0.12},
		{"unknown format uses pricing", `{"other":0.12}`, 0.001},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := fakeProvider(t, http.StatusOK, `{"status":"completed","provider":"gateway-upstream",`+
				`"output":[],"usage":{"output_tokens":1000,"cost":`+tt.cost+`}}`)
			c, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, APIKey: "test-key", Responses: true,
				Pricing: Pricing{"test-model": {Output: 1}}})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Step(t.Context(), StepRequest{Model: "test-model"})
			if err != nil || resp.Unpriced || resp.Upstream != "gateway-upstream" || math.Abs(resp.CostUSD-tt.want) > 1e-9 {
				t.Fatalf("response = %+v, %v, want cost %v", resp, err, tt.want)
			}
		})
	}
}
