package model

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/home-operations/kritika/internal/tuning"
)

// capture is one request a fake provider received.
type capture struct {
	path   string
	header http.Header
	body   map[string]any
}

// fakeProvider answers every request with status and body and records what it
// was sent. So a test can make sure that the wire behavior of an adapter is
// correct without a network.
func fakeProvider(t *testing.T, status int, body string) (*httptest.Server, *capture) {
	t.Helper()
	got := &capture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.header = r.URL.Path, r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		got.body = nil
		_ = json.Unmarshal(raw, &got.body)
		w.Header().Set("Content-Type", "application/json")
		// Keep the SDKs from retrying the error cases.
		w.Header().Set("x-should-retry", "false")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func chatCompletion(message, finish, usage, extra string) string {
	return `{"id":"x","object":"chat.completion","created":1,"model":"acme/large",` + extra +
		`"choices":[{"index":0,"message":` + message + `,"finish_reason":"` + finish + `"}],"usage":` + usage + `}`
}

const plainUsage = `{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`

func newTestOpenAI(t *testing.T, srv *httptest.Server, openRouter bool, pricing Pricing) *OpenAI {
	t.Helper()
	c, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/gw/v1", APIKey: "test-key", OpenRouter: openRouter, Pricing: pricing})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// field walks a decoded JSON body by keys and indexes.
func field(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			a, _ := v.([]any)
			if k >= len(a) {
				return nil
			}
			v = a[k]
		}
	}
	return v
}

func TestOpenAIStepResponses(t *testing.T) {
	tests := []struct {
		name       string
		openRouter bool
		pricing    Pricing
		body       string
		wantText   string
		wantCalls  []ToolCall
		wantStop   StopReason
		wantUsage  Usage
		wantCost   float64
		wantUp     string
	}{
		{
			name:      "plain text",
			body:      chatCompletion(`{"role":"assistant","content":"hello"}`, "stop", plainUsage, ""),
			wantText:  "hello",
			wantStop:  StopEndTurn,
			wantUsage: Usage{Input: 120, Output: 30},
		},
		{
			name: "tool call with raw JSON input",
			body: chatCompletion(`{"role":"assistant","content":null,"tool_calls":[
			  {"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]}`, "tool_calls", plainUsage, ""),
			wantCalls: []ToolCall{{ID: "call_1", Name: "read_file", Input: json.RawMessage(`{"path":"main.go"}`)}},
			wantStop:  StopToolUse,
			wantUsage: Usage{Input: 120, Output: 30},
		},
		{
			name:      "length is max tokens",
			body:      chatCompletion(`{"role":"assistant","content":"trunc"}`, "length", plainUsage, ""),
			wantText:  "trunc",
			wantStop:  StopMaxTokens,
			wantUsage: Usage{Input: 120, Output: 30},
		},
		{
			name: "cached tokens split out of the prompt",
			body: chatCompletion(`{"role":"assistant","content":"ok"}`, "stop",
				`{"prompt_tokens":700,"completion_tokens":59,"total_tokens":759,"prompt_tokens_details":{"cached_tokens":500}}`, ""),
			wantText:  "ok",
			wantStop:  StopEndTurn,
			wantUsage: Usage{Input: 200, CacheRead: 500, Output: 59},
		},
		{
			name:       "openrouter reports cost and upstream",
			openRouter: true,
			pricing:    Pricing{"acme/large": {Input: 1000}},
			body: chatCompletion(`{"role":"assistant","content":"ok"}`, "stop",
				`{"prompt_tokens":700,"completion_tokens":59,"total_tokens":759,"cost":0.0123,"prompt_tokens_details":{"cached_tokens":500}}`,
				`"provider":"Anthropic",`),
			wantText:  "ok",
			wantStop:  StopEndTurn,
			wantUsage: Usage{Input: 200, CacheRead: 500, Output: 59},
			wantCost:  0.0123,
			wantUp:    "Anthropic",
		},
		{
			name:      "cost computed from pricing when none is reported",
			pricing:   Pricing{"acme/large": {Input: 2, Output: 10}},
			body:      chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", `{"prompt_tokens":1000000,"completion_tokens":100000,"total_tokens":1100000}`, ""),
			wantText:  "ok",
			wantStop:  StopEndTurn,
			wantUsage: Usage{Input: 1_000_000, Output: 100_000},
			wantCost:  3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := fakeProvider(t, http.StatusOK, tt.body)
			c := newTestOpenAI(t, srv, tt.openRouter, tt.pricing)
			resp, err := c.Step(t.Context(), StepRequest{
				Model: "acme/large", System: "sys", Messages: []Message{{Role: RoleUser, Text: "hi"}}, MaxTokens: 500,
			})
			if err != nil {
				t.Fatalf("Step: %v", err)
			}
			if resp.Text != tt.wantText || resp.Stop != tt.wantStop || resp.Usage != tt.wantUsage || resp.Upstream != tt.wantUp {
				t.Fatalf("resp = %+v", resp)
			}
			if math.Abs(resp.CostUSD-tt.wantCost) > 1e-9 {
				t.Fatalf("cost = %v, want %v", resp.CostUSD, tt.wantCost)
			}
			if resp.Model != "acme/large" {
				t.Fatalf("model = %q", resp.Model)
			}
			if len(resp.ToolCalls) != len(tt.wantCalls) {
				t.Fatalf("tool calls = %+v", resp.ToolCalls)
			}
			for i, c := range tt.wantCalls {
				g := resp.ToolCalls[i]
				if g.ID != c.ID || g.Name != c.Name || string(g.Input) != string(c.Input) {
					t.Fatalf("tool call %d = %+v, want %+v", i, g, c)
				}
			}
			if got.path != "/gw/v1/chat/completions" {
				t.Fatalf("path = %q; the base URL prefix must be kept", got.path)
			}
			if got.header.Get("Authorization") != "Bearer test-key" {
				t.Fatalf("authorization = %q", got.header.Get("Authorization"))
			}
			if field(got.body, "model") != "acme/large" || field(got.body, "messages", 0, "role") != "system" ||
				field(got.body, "messages", 1, "content") != "hi" {
				t.Fatalf("request = %v", got.body)
			}
		})
	}
}

func TestOpenAIToolChoice(t *testing.T) {
	tests := []struct {
		name   string
		choice ToolChoice
		want   string
	}{
		{"zero value is auto", ToolChoice{}, `"auto"`},
		{"auto", ToolChoice{Mode: ToolChoiceAuto}, `"auto"`},
		{"required", ToolChoice{Mode: ToolChoiceRequired}, `"required"`},
		{"named tool", ToolChoice{Mode: ToolChoiceTool, Name: "submit_review"}, `{"function":{"name":"submit_review"},"type":"function"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := fakeProvider(t, http.StatusOK, chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, ""))
			c := newTestOpenAI(t, srv, false, nil)
			_, err := c.Step(t.Context(), StepRequest{
				Model: "m", Messages: []Message{{Role: RoleUser, Text: "hi"}}, ToolChoice: tt.choice,
				Tools: []ToolDef{{Name: "submit_review", Description: "Submit.", InputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)}},
			})
			if err != nil {
				t.Fatalf("Step: %v", err)
			}
			choice, _ := json.Marshal(got.body["tool_choice"])
			if string(choice) != tt.want {
				t.Fatalf("tool_choice = %s, want %s", choice, tt.want)
			}
			if field(got.body, "tools", 0, "type") != "function" || field(got.body, "tools", 0, "function", "name") != "submit_review" ||
				field(got.body, "tools", 0, "function", "description") != "Submit." ||
				field(got.body, "tools", 0, "function", "parameters", "properties", "a", "type") != "string" {
				t.Fatalf("tools = %v", got.body["tools"])
			}
		})
	}
	t.Run("named tool without a name is rejected", func(t *testing.T) {
		srv, _ := fakeProvider(t, http.StatusOK, "{}")
		c := newTestOpenAI(t, srv, false, nil)
		_, err := c.Step(t.Context(), StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "hi"}}, ToolChoice: ToolChoice{Mode: ToolChoiceTool}})
		if err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestOpenAIConversation(t *testing.T) {
	srv, got := fakeProvider(t, http.StatusOK, chatCompletion(`{"role":"assistant","content":"done"}`, "stop", plainUsage, ""))
	c := newTestOpenAI(t, srv, false, nil)
	_, err := c.Step(t.Context(), StepRequest{
		Model: "m",
		Messages: []Message{
			{Role: RoleUser, Text: "review"},
			{Role: RoleAssistant, Text: "looking", ToolCalls: []ToolCall{
				{ID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
				{ID: "c2", Name: "grep", Input: json.RawMessage(`{"pattern":"x"}`)},
			}},
			{Role: RoleUser, ToolResults: []ToolResult{{CallID: "c1", Content: "package a"}, {CallID: "c2", Content: "no such pattern", IsError: true}}},
		},
	})
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	msgs, _ := got.body["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("messages = %v; want user, assistant and one tool message per result", msgs)
	}
	if field(msgs, 1, "role") != "assistant" || field(msgs, 1, "content") != "looking" ||
		field(msgs, 1, "tool_calls", 0, "id") != "c1" || field(msgs, 1, "tool_calls", 0, "type") != "function" ||
		field(msgs, 1, "tool_calls", 0, "function", "name") != "read_file" ||
		field(msgs, 1, "tool_calls", 0, "function", "arguments") != `{"path":"a.go"}` ||
		field(msgs, 1, "tool_calls", 1, "id") != "c2" {
		t.Fatalf("assistant message = %v", msgs[1])
	}
	for i, want := range []struct{ id, content string }{{"c1", "package a"}, {"c2", "no such pattern"}} {
		m := msgs[2+i]
		content, _ := field(m, "content").(string)
		if field(m, "role") != "tool" || field(m, "tool_call_id") != want.id || !strings.Contains(content, want.content) {
			t.Fatalf("tool message %d = %v", i, m)
		}
	}
	if content, _ := field(msgs, 3, "content").(string); !strings.HasPrefix(strings.ToLower(content), "error") {
		t.Fatalf("an error result must say so, got %q", content)
	}
}

func TestOpenAIFallbacks(t *testing.T) {
	body := chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, "")
	tests := []struct {
		name       string
		openRouter bool
		fallbacks  []string
		want       []any // nil means the models key must be absent
	}{
		{"openrouter with fallbacks", true, []string{"acme/small"}, []any{"acme/large", "acme/small"}},
		{"openrouter without fallbacks", true, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := fakeProvider(t, http.StatusOK, body)
			c := newTestOpenAI(t, srv, tt.openRouter, nil)
			if _, err := c.Step(t.Context(), StepRequest{Model: "acme/large", Fallbacks: tt.fallbacks, Messages: []Message{{Role: RoleUser, Text: "hi"}}}); err != nil {
				t.Fatalf("Step: %v", err)
			}
			models, present := got.body["models"]
			if tt.want == nil {
				if present {
					t.Fatalf("models = %v; want none without fallbacks", models)
				}
				return
			}
			b1, _ := json.Marshal(models)
			b2, _ := json.Marshal(tt.want)
			if string(b1) != string(b2) {
				t.Fatalf("models = %s, want %s", b1, b2)
			}
		})
	}

	t.Run("plain openai walks fallbacks itself", func(t *testing.T) {
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Model string `json:"model"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &req)
			seen = append(seen, req.Model)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-should-retry", "false")
			if req.Model == "acme/large" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"no such model"}}`))
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		c := newTestOpenAI(t, srv, false, nil)
		resp, err := c.Step(t.Context(), StepRequest{Model: "acme/large", Fallbacks: []string{"acme/small"}, Messages: []Message{{Role: RoleUser, Text: "hi"}}})
		if err != nil {
			t.Fatalf("Step: %v", err)
		}
		if resp.Model != "acme/small" || !resp.Fallback || len(seen) != 2 || seen[1] != "acme/small" {
			t.Fatalf("model = %q, fallback = %t, seen = %v; want the fallback to answer", resp.Model, resp.Fallback, seen)
		}
	})
}

func TestOpenAIAnsweringModel(t *testing.T) {
	answeredBy := func(model string) string {
		return strings.Replace(chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, ""),
			`"model":"acme/large"`, `"model":"`+model+`"`, 1)
	}
	tests := []struct {
		name       string
		openRouter bool
		body       string
		want       string
		fallback   bool
	}{
		{name: "openrouter fell back server-side", openRouter: true, body: answeredBy("acme/small"), want: "acme/small", fallback: true},
		{name: "openrouter without a model field", openRouter: true,
			body: strings.Replace(answeredBy("x"), `"model":"x",`, "", 1), want: "acme/large"},
		{name: "plain openai names a snapshot", body: answeredBy("acme/large-2026-01-01"), want: "acme/large"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := fakeProvider(t, http.StatusOK, tt.body)
			c := newTestOpenAI(t, srv, tt.openRouter, nil)
			resp, err := c.Step(t.Context(), StepRequest{Model: "acme/large", Fallbacks: []string{"acme/small"},
				Messages: []Message{{Role: RoleUser, Text: "hi"}}})
			if err != nil {
				t.Fatalf("Step: %v", err)
			}
			if resp.Model != tt.want || resp.Fallback != tt.fallback {
				t.Fatalf("model = %q, fallback = %t; want %q, %t", resp.Model, resp.Fallback, tt.want, tt.fallback)
			}
		})
	}
}

func TestOpenRouterFallback(t *testing.T) {
	for _, tt := range []struct {
		name, served, asked string
		fallbacks           []string
		want                bool
	}{
		{"the model asked for", "acme/large", "acme/large", []string{"acme/small"}, false},
		{"a fallback", "acme/small", "acme/large", []string{"other/medium", "acme/small"}, true},
		{"no fallbacks", "acme/small", "acme/large", nil, false},
		{"a name no ID sent can name", "acme/large-2026-01-01", "acme/large", []string{"acme/small"}, false},
		{"an alias asked for", "acme/large-5", "~acme/large-latest", []string{"other/small"}, false},
		{"an alias asked for, beside a fallback of its author", "acme/large-5", "~acme/large-latest", []string{"acme/small"}, false},
		{"a fallback of the author of the alias asked for", "acme/small", "~acme/large-latest", []string{"acme/small"}, true},
		{"an alias fallback whose target does not hold its family's name", "other/gemini-4-hydrogen", "acme/large",
			[]string{"~other/gemini-flash-latest"}, true},
		{"an alias fallback of the author asked for", "acme/sonnet-5", "acme/opus-5", []string{"~acme/sonnet-latest"}, true},
		{"aliases of one author", "acme/sonnet-5", "~acme/opus-latest", []string{"~acme/sonnet-latest"}, false},
		{"an alias of another author", "acme/small", "acme/large", []string{"~other/small-latest"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := openRouterFallback(tt.served, tt.asked, tt.fallbacks); got != tt.want {
				t.Fatalf("openRouterFallback(%q, %q, %v) = %t, want %t", tt.served, tt.asked, tt.fallbacks, got, tt.want)
			}
		})
	}
}

func TestOpenAIErrors(t *testing.T) {
	srv, _ := fakeProvider(t, http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`)
	c := newTestOpenAI(t, srv, false, nil)
	_, err := c.Step(t.Context(), StepRequest{Model: "acme/large", Messages: []Message{{Role: RoleUser, Text: "hi"}}})
	if err == nil || !strings.Contains(err.Error(), "model:") || !strings.Contains(err.Error(), "acme/large") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("err = %v, want the status and the provider's reason", err)
	}
	if !Transient(err) {
		t.Fatalf("err = %v, want it transient", err)
	}
}

// TestOpenRouterInFlightBudgetIsTransient: OpenRouter's 402 for the account's
// in-flight requests says when to come back. That request is waited out and
// sent again. Its 402 for an empty balance is a refusal.
func TestOpenRouterInFlightBudgetIsTransient(t *testing.T) {
	const inFlight = `{"error":{"message":"This request would exceed your available credits given your current in-flight requests. Retry after in-flight requests settle, or add credits.","code":402,"metadata":{"reason":"in_flight_budget_exhausted","headers":{"Retry-After":"120"}}}}`
	const empty = `{"error":{"message":"Insufficient credits. Add more using https://openrouter.ai/settings/credits","code":402}}`
	tests := []struct {
		name       string
		body       string
		retryAfter string
		want       bool
	}{
		{"in-flight budget", inFlight, "120", true},
		{"empty balance", empty, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)
			c := newTestOpenAI(t, srv, true, nil)
			_, err := c.Step(t.Context(), StepRequest{Model: "acme/large", Messages: []Message{{Role: RoleUser, Text: "hi"}}})
			if err == nil || !strings.Contains(err.Error(), "402") {
				t.Fatalf("err = %v, want the 402", err)
			}
			if got := Transient(err); got != tt.want {
				t.Fatalf("Transient = %v, want %v", got, tt.want)
			}
			var want time.Duration
			if tt.want {
				want = 120 * time.Second
			}
			if got := RetryAfter(err); got != want {
				t.Fatalf("RetryAfter = %s, want %s", got, want)
			}
		})
	}
}

// TestStalledProviderTimesOut: an adapter built for a provider gives up on a
// request by the provider's timeout, and the failure is transient.
func TestStalledProviderTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	steppers := map[string]func() (Stepper, error){
		"chatgpt": func() (Stepper, error) {
			return NewChatGPT(ChatGPTConfig{BaseURL: srv.URL + "/v1", Provider: testPlan, Tokens: &tokens{token: "at-1"},
				RequestTimeout: 50 * time.Millisecond})
		},
	}
	for _, pt := range []ProviderType{ProviderOpenAI, ProviderOpenRouter, ProviderOpenCode, ProviderAnthropic} {
		steppers[string(pt)] = func() (Stepper, error) {
			return NewStepper(pt, "", srv.URL, "k", nil, Pricing{}, 50*time.Millisecond, nil)
		}
	}
	for name, build := range steppers {
		t.Run(name, func(t *testing.T) {
			s, err := build()
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = s.Step(t.Context(), StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "hi"}}})
			if err == nil || !Transient(err) || time.Since(start) > time.Second {
				t.Fatalf("err = %v after %s, want a transient timeout by the provider's", err, time.Since(start))
			}
		})
	}
}

func TestNewOpenAIRejects(t *testing.T) {
	tests := []struct {
		name string
		cfg  OpenAIConfig
	}{
		{"no key", OpenAIConfig{BaseURL: "https://gw.example.com/v1"}},
		{"relative base URL", OpenAIConfig{BaseURL: "gw.example.com/v1", APIKey: "k"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewOpenAI(tt.cfg); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

// TestOpenAIOpenRouterCaching: an OpenRouter request asks for automatic
// prompt caching and usage accounting at the top level. A plain OpenAI
// request, whose API rejects unknown fields, sends neither.
func TestOpenAIOpenRouterCaching(t *testing.T) {
	body := chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, "")
	for _, openRouter := range []bool{true, false} {
		srv, got := fakeProvider(t, http.StatusOK, body)
		c := newTestOpenAI(t, srv, openRouter, nil)
		if _, err := c.Step(t.Context(), StepRequest{Model: "acme/large", Messages: []Message{{Role: RoleUser, Text: "hi"}}}); err != nil {
			t.Fatalf("Step: %v", err)
		}
		_, hasCache := got.body["cache_control"]
		_, hasUsage := got.body["usage"]
		if hasCache != openRouter || hasUsage != openRouter {
			t.Fatalf("openRouter %v: cache_control present %v, usage present %v", openRouter, hasCache, hasUsage)
		}
		if openRouter && field(got.body, "cache_control", "type") != "ephemeral" {
			t.Fatalf("cache_control = %v", got.body["cache_control"])
		}
	}
	// A step no other reads back asks for no caching, whose writes cost
	// more than an uncached prompt.
	srv, got := fakeProvider(t, http.StatusOK, body)
	if _, err := newTestOpenAI(t, srv, true, nil).Step(t.Context(), StepRequest{
		Model: "acme/large", Messages: []Message{{Role: RoleUser, Text: "hi"}}, Once: true,
	}); err != nil {
		t.Fatalf("Step: %v", err)
	}
	if _, hasCache := got.body["cache_control"]; hasCache || field(got.body, "usage", "include") != true {
		t.Fatalf("a step once: cache_control = %v, usage = %v", got.body["cache_control"], got.body["usage"])
	}
}

// TestOpenAIEffort: the effort goes out as OpenRouter's reasoning object or
// as the chat completions parameter, and not at all when unset.
func TestOpenAIEffort(t *testing.T) {
	body := chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, "")
	for _, tt := range []struct {
		name       string
		openRouter bool
		effort     Effort
		wantObject any
		wantParam  any
	}{
		{"openrouter", true, EffortHigh, "high", nil},
		{"openai", false, EffortMinimal, nil, "minimal"},
		{"openrouter unset", true, "", nil, nil},
		{"openai unset", false, "", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := fakeProvider(t, http.StatusOK, body)
			c := newTestOpenAI(t, srv, tt.openRouter, nil)
			if _, err := c.Step(t.Context(), StepRequest{Model: "acme/large", Messages: []Message{{Role: RoleUser, Text: "hi"}}, Effort: tt.effort}); err != nil {
				t.Fatalf("Step: %v", err)
			}
			if object, param := field(got.body, "reasoning", "effort"), got.body["reasoning_effort"]; object != tt.wantObject || param != tt.wantParam {
				t.Fatalf("reasoning.effort = %v, reasoning_effort = %v; want %v and %v", object, param, tt.wantObject, tt.wantParam)
			}
		})
	}
	t.Run("a level that is none is rejected", func(t *testing.T) {
		srv, _ := fakeProvider(t, http.StatusOK, body)
		c := newTestOpenAI(t, srv, false, nil)
		_, err := c.Step(t.Context(), StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "hi"}}, Effort: "turbo"})
		if err == nil || !strings.Contains(err.Error(), `effort must be none, minimal, low, medium, high, xhigh or max, got "turbo"`) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestAdaptersIdentifyKritika(t *testing.T) {
	Version = "1.2.3"
	t.Cleanup(func() { Version = "dev" })
	const want = "kritika/1.2.3"
	t.Run("openai", func(t *testing.T) {
		srv, got := fakeProvider(t, http.StatusOK, chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, ""))
		if _, err := newTestOpenAI(t, srv, false, nil).Step(t.Context(), StepRequest{Model: "m"}); err != nil {
			t.Fatal(err)
		}
		if ua := got.header.Get("User-Agent"); ua != want {
			t.Fatalf("User-Agent = %q, want %q", ua, want)
		}
	})
	t.Run("anthropic", func(t *testing.T) {
		srv, got := fakeProvider(t, http.StatusOK, anthropicMessage(`[{"type":"text","text":"ok"}]`, "end_turn", anthropicUsage))
		if _, err := newTestAnthropic(t, srv, nil).Step(t.Context(), StepRequest{Model: "m"}); err != nil {
			t.Fatal(err)
		}
		if ua := got.header.Get("User-Agent"); ua != want {
			t.Fatalf("User-Agent = %q, want %q", ua, want)
		}
	})
	t.Run("embedder", func(t *testing.T) {
		srv, got := fakeProvider(t, http.StatusOK,
			`{"object":"list","model":"emb","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)
		if _, _, err := NewOpenAIEmbedder(srv.URL, "k", "emb", 1).Embed(t.Context(), []string{"x"}); err != nil {
			t.Fatal(err)
		}
		if ua := got.header.Get("User-Agent"); ua != want {
			t.Fatalf("User-Agent = %q, want %q", ua, want)
		}
	})
}

func TestOpenAISessionHeader(t *testing.T) {
	for _, tt := range []struct {
		name     string
		openCode bool
		session  string
		want     string
	}{
		{"opencode names the conversation", true, "run-1", "run-1"},
		{"opencode without a session sends none", true, "", ""},
		{"openai never sends one", false, "run-1", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := fakeProvider(t, http.StatusOK, chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, ""))
			c, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", APIKey: "k", OpenCode: tt.openCode})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Step(t.Context(), StepRequest{Model: "m", Session: tt.session}); err != nil {
				t.Fatal(err)
			}
			if h := got.header.Get(OpenCodeSessionHeader); h != tt.want {
				t.Fatalf("%s = %q, want %q", OpenCodeSessionHeader, h, tt.want)
			}
		})
	}
}

// TestOpenAIConfiguredHeaders: a provider's headers reach every request, the
// catalog's too, and replace kritika's own. A header that names the session
// carries the step's session. A request without a session leaves the session
// off, or sends kritika's own header of that name.
func TestOpenAIConfiguredHeaders(t *testing.T) {
	srv, got := fakeProvider(t, http.StatusOK, chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, ""))
	c, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", APIKey: "k", Headers: map[string]string{
		"x-tag": "kritika", "User-Agent": "mine", "x-session": "{session}", "X-Title": "kritika-{session}",
	}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, session, title string) {
		t.Helper()
		if h := got.header; h.Get("x-tag") != "kritika" || h.Get("User-Agent") != "mine" || h.Get("x-session") != session || h.Get("X-Title") != title {
			t.Fatalf("headers = %v, want x-tag, User-Agent, x-session %q and X-Title %q", h, session, title)
		}
	}
	for _, tt := range []struct{ name, session, title string }{
		{"a step names its session", "run-1/2", "kritika-run-1/2"},
		{"a step without a session", "", "kritika"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := c.Step(t.Context(), StepRequest{Model: "m", Session: tt.session}); err != nil {
				t.Fatal(err)
			}
			check(t, tt.session, tt.title)
		})
	}
	t.Run("the catalog", func(t *testing.T) {
		// The fake answers every path with a completion, which is no catalog.
		_, _ = c.client.Models.List(t.Context())
		if got.path != "/v1/models" {
			t.Fatalf("path = %s", got.path)
		}
		check(t, "", "kritika")
	})
}

// TestRequestTimeoutOverrides: a client built with its own request timeout
// gives up on a stalled server by that timeout, not by the default step
// timeout. The gateway's budgets nest, so the runner always outlasts the gateway,
// which outlasts one provider request on either of a step's providers.
func TestRequestTimeoutOverrides(t *testing.T) {
	step := tuning.Get().Model.DefaultStepTimeout
	for _, tt := range []struct{ primary, fallback time.Duration }{
		{step, step}, {step, 30 * time.Minute}, {30 * time.Minute, time.Minute},
	} {
		budget := StepBudget(tt.primary, tt.fallback)
		if request := GatewayRequestTimeout(budget); request <= budget || budget <= tt.primary+tt.fallback {
			t.Fatalf("timeouts do not nest: request %s, budget %s, steps %s and %s", request, budget, tt.primary, tt.fallback)
		}
	}
	if got := StepBudget(step, step); got != 12*time.Minute {
		t.Fatalf("the default budget = %s, want 12m", got)
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	s, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, APIKey: "k", RequestTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = s.Step(t.Context(), StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "hi"}}})
	if err == nil || !Transient(err) || time.Since(start) > step/2 {
		t.Fatalf("err = %v after %s, want a transient timeout well before the default step timeout", err, time.Since(start))
	}
}

// TestOpenAIRequestTimeoutHeader: the runner's client of the gateway names
// how long it waits on every request, in seconds. A provider's client
// sends no such header.
func TestOpenAIRequestTimeoutHeader(t *testing.T) {
	for _, tt := range []struct {
		name    string
		gateway bool
		want    string
	}{{"gateway", true, "1620"}, {"provider", false, ""}} {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get(RequestTimeoutHeader)
				http.Error(w, "nope", http.StatusTeapot)
			}))
			t.Cleanup(srv.Close)
			s, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, APIKey: "k", Gateway: tt.gateway, RequestTimeout: 27 * time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = s.Step(t.Context(), StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "hi"}}})
			if got != tt.want {
				t.Fatalf("%s = %q, want %q", RequestTimeoutHeader, got, tt.want)
			}
		})
	}
}

// TestOpenAIPartHeader: a client made for a part of a split review names that
// part on every request. A client made for no part sends no header.
func TestOpenAIPartHeader(t *testing.T) {
	for _, tt := range []struct {
		part int
		want string
	}{{0, ""}, {3, "3"}} {
		srv, got := fakeProvider(t, http.StatusOK, chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, ""))
		c, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", APIKey: "k", Part: tt.part})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Step(t.Context(), StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "hi"}}}); err != nil {
			t.Fatal(err)
		}
		if h := got.header.Get(PartHeader); h != tt.want {
			t.Fatalf("part %d: %s = %q, want %q", tt.part, PartHeader, h, tt.want)
		}
	}
}

// TestOpenAIClientsDropEnvironmentHeaders: the headers that openai-go adds
// from OPENAI_ORG_ID, OPENAI_PROJECT_ID and OPENAI_CUSTOM_HEADERS, and the
// keys of OPENAI_API_KEY and OPENAI_ADMIN_KEY, never leave kritika, whichever
// OpenAI client sends the request.
func TestOpenAIClientsDropEnvironmentHeaders(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "key-env")
	t.Setenv("OPENAI_ADMIN_KEY", "admin-env")
	t.Setenv("OPENAI_ORG_ID", "org-env")
	t.Setenv("OPENAI_PROJECT_ID", "proj-env")
	t.Setenv("OPENAI_CUSTOM_HEADERS", "X-From-Env: leaked\nX-Also: leaked\ncontent-type: text/plain\nAccept: text/plain\nAuthorization: Bearer env\nUser-Agent: env")
	check := func(t *testing.T, h http.Header) {
		t.Helper()
		for _, name := range []string{"OpenAI-Organization", "OpenAI-Project", "X-From-Env", "X-Also"} {
			if v := h.Get(name); v != "" {
				t.Errorf("%s = %q came from the environment", name, v)
			}
		}
		if got := h.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := h.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q, want application/json", got)
		}
		if got := h.Get("User-Agent"); got != userAgent() {
			t.Errorf("User-Agent = %q, want %q", got, userAgent())
		}
		if got := h.Get("Authorization"); got == "" || strings.HasSuffix(got, "env") {
			t.Errorf("Authorization = %q, want the configured credential", got)
		}
	}
	t.Run("openai", func(t *testing.T) {
		srv, got := fakeProvider(t, http.StatusOK, chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, ""))
		if _, err := newTestOpenAI(t, srv, false, nil).Step(t.Context(), StepRequest{Model: "m"}); err != nil {
			t.Fatal(err)
		}
		check(t, got.header)
	})
	t.Run("embedder", func(t *testing.T) {
		srv, got := fakeProvider(t, http.StatusOK,
			`{"object":"list","model":"emb","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)
		if _, _, err := NewOpenAIEmbedder(srv.URL, "k", "emb", 1).Embed(t.Context(), []string{"x"}); err != nil {
			t.Fatal(err)
		}
		check(t, got.header)
	})
	t.Run("chatgpt", func(t *testing.T) {
		var sent http.Header
		client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			sent = r.Header.Clone()
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		})}
		c, err := NewChatGPT(ChatGPTConfig{Tokens: &tokens{token: "at-1"}, HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Step(t.Context(), StepRequest{Model: "m"})
		if sent == nil {
			t.Fatal("no request was sent")
		}
		check(t, sent)
	})
}
