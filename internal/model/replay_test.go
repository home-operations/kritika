package model

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// reply is one answer of scriptedProvider.
type reply struct {
	status int
	body   string
}

// scriptedProvider answers the nth request with the nth reply and records the
// messages of each request.
func scriptedProvider(t *testing.T, replies ...reply) (*httptest.Server, *[][]any) {
	t.Helper()
	var got [][]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Messages []any `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request: %v", err)
		}
		got = append(got, body.Messages)
		if len(got) > len(replies) {
			t.Errorf("request %d has no reply", len(got))
			w.WriteHeader(http.StatusTeapot)
			return
		}
		next := replies[len(got)-1]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(next.status)
		_, _ = w.Write([]byte(next.body))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

// asJSON decodes s, for a comparison with a decoded request.
func asJSON(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return v
}

// answered is the messages of a conversation after resp answered it and its
// calls returned "ok".
func answered(messages []Message, resp StepResponse) []Message {
	user := Message{Role: RoleUser}
	for _, c := range resp.ToolCalls {
		user.ToolResults = append(user.ToolResults, ToolResult{CallID: c.ID, Content: "ok"})
	}
	return append(slices.Clone(messages),
		Message{Role: RoleAssistant, Text: resp.Text, ToolCalls: resp.ToolCalls, ProviderOutput: resp.ProviderOutput}, user)
}

const (
	claudeThought = `[{"type":"thinking","thinking":"look <here>","signature":"sig-1"},{"type":"redacted_thinking","data":"opaque"}]`
	claudeTurn    = `[{"type":"thinking","thinking":"look <here>","signature":"sig-1"},{"type":"redacted_thinking","data":"opaque"},` +
		`{"type":"text","text":"Reading "},{"type":"text","text":"a.go."},` +
		`{"type":"tool_use","id":"tu_1","name":"read_file","input":{"path":"a<b>.go"}}]`
	claudePlain = `[{"type":"text","text":"Reading a.go."},{"type":"tool_use","id":"tu_1","name":"read_file","input":{"path":"a<b>.go"}}]`
	claudeDone  = `[{"type":"text","text":"done"}]`
	claudeError = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid signature in thinking block"}}`
	chatError   = `{"error":{"message":"The thinking of an earlier message is not valid.","type":"invalid_request_error"}}`
	wantsError  = `{"error":{"message":"The ` + "`reasoning_content`" + ` in the thinking mode must be passed back to the API.","type":"invalid_request_error"}}`
)

func newReplayAnthropic(t *testing.T, srv *httptest.Server, provider string) Stepper {
	t.Helper()
	s, err := NewStepper(ProviderAnthropic, provider, srv.URL, "k", nil, nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestAnthropicReplay: a turn that Claude thought in goes back to the provider
// that returned it block by block, and to any other as its text and calls.
func TestAnthropicReplay(t *testing.T) {
	for _, tt := range []struct {
		name     string
		provider string
		edit     func(*Message)
		want     string
	}{
		{"the same provider", "claude", nil, claudeTurn},
		{"another provider", "other", nil, claudePlain},
		{"an adapter of no provider", "", nil, claudePlain},
		{"a turn whose text changed", "claude", func(m *Message) { m.Text = "Reading." },
			strings.Replace(claudePlain, "Reading a.go.", "Reading.", 1)},
		{"a turn whose call changed", "claude", func(m *Message) { m.ToolCalls[0].ID = "tu_2" }, strings.Replace(claudePlain, "tu_1", "tu_2", 1)},
		{"a block no turn returns", "claude", func(m *Message) {
			m.ProviderOutput.Items = append(m.ProviderOutput.Items, json.RawMessage(`{"type":"document","source":{"type":"url","url":"https://example.com"}}`))
		}, claudePlain},
		{"a malformed block", "claude", func(m *Message) { m.ProviderOutput.Items[0] = json.RawMessage(`[]`) }, claudePlain},
		{"thinking alone", "claude", func(m *Message) {
			m.Text, m.ToolCalls, m.ProviderOutput.Items = "(no response)", nil, m.ProviderOutput.Items[:2]
		}, claudeThought},
		{"no block but an empty text", "claude", func(m *Message) {
			m.Text, m.ToolCalls, m.ProviderOutput.Items = "(no response)", nil, []json.RawMessage{json.RawMessage(`{"type":"text","text":""}`)}
		}, `[{"type":"text","text":"(no response)"}]`},
		{"thinking alone whose turn has a call", "claude", func(m *Message) { m.ProviderOutput.Items = m.ProviderOutput.Items[:2] }, claudePlain},
		{"an empty text block", "claude", func(m *Message) {
			m.ProviderOutput.Items = append(m.ProviderOutput.Items, json.RawMessage(`{"type":"text","text":""}`))
		}, claudeTurn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := scriptedProvider(t,
				reply{http.StatusOK, anthropicMessage(claudeTurn, "tool_use", anthropicUsage)},
				reply{http.StatusOK, anthropicMessage(claudeDone, "end_turn", anthropicUsage)})
			req := StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "review"}}}
			resp, err := newReplayAnthropic(t, srv, "claude").Step(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if kinds := resp.ProviderOutput.Kinds(); !slices.Equal(kinds, []string{"thinking", "redacted_thinking", "text", "text", "tool_use"}) {
				t.Fatalf("kinds = %q", kinds)
			}
			req.Messages = answered(req.Messages, resp)
			if tt.edit != nil {
				tt.edit(&req.Messages[1])
			}
			if _, err := newReplayAnthropic(t, srv, tt.provider).Step(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if sent := field((*got)[1][1], "content"); !reflect.DeepEqual(sent, asJSON(t, tt.want)) {
				t.Fatalf("turn sent = %s\nwant %s", mustJSON(sent), tt.want)
			}
		})
	}
}

// TestAnthropicKeepsOutput: only a turn that Claude thought in, on a step that
// a later one reads back, has output to replay.
func TestAnthropicKeepsOutput(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		once bool
		want bool
	}{
		{"thinking", claudeTurn, false, true},
		{"redacted thinking", `[{"type":"redacted_thinking","data":"opaque"},{"type":"text","text":"done"}]`, false, true},
		{"no thinking", claudePlain, false, false},
		{"a step no other reads back", claudeTurn, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := scriptedProvider(t, reply{http.StatusOK, anthropicMessage(tt.body, "end_turn", anthropicUsage)})
			resp, err := newReplayAnthropic(t, srv, "claude").Step(t.Context(),
				StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "review"}}, Once: tt.once})
			if err != nil {
				t.Fatal(err)
			}
			if (resp.ProviderOutput != nil) != tt.want {
				t.Fatalf("output = %+v, want any: %v", resp.ProviderOutput, tt.want)
			}
		})
	}
}

// TestChatReasoningReplay: the reasoning fields of a chat completions turn go
// back as they came, beside its text and calls.
func TestChatReasoningReplay(t *testing.T) {
	const calls = `"content":"Reading.","tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}]`
	const details = `[{"type":"reasoning.text","text":"look <here>","signature":"sig","index":0},{"type":"reasoning.encrypted","data":"opaque"}]`
	for _, tt := range []struct {
		name      string
		typ       ProviderType
		provider  string
		once      bool
		reasoning string
		want      string
	}{
		{"DeepSeek's field", ProviderOpenAI, "p", false, `"reasoning_content":"look here"`, `"reasoning_content":"look here"`},
		{"OpenRouter's fields", ProviderOpenRouter, "p", false,
			`"reasoning":"look <here>","reasoning_details":` + details, `"reasoning":"look <here>","reasoning_details":` + details},
		{"through OpenCode", ProviderOpenCode, "p", false, `"reasoning_content":"look here"`, `"reasoning_content":"look here"`},
		{"another provider", ProviderOpenAI, "other", false, `"reasoning_content":"look here"`, ""},
		{"a step no other reads back", ProviderOpenAI, "p", true, `"reasoning_content":"look here"`, ""},
		{"a null and an empty field", ProviderOpenAI, "p", false, `"reasoning_content":"","reasoning":null`, `"reasoning_content":""`},
		{"no field", ProviderOpenAI, "p", false, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			join := func(fields string) string {
				if fields == "" {
					return `{"role":"assistant",` + calls + `}`
				}
				return `{"role":"assistant",` + calls + `,` + fields + `}`
			}
			srv, got := scriptedProvider(t,
				reply{http.StatusOK, chatCompletion(join(tt.reasoning), "tool_calls", plainUsage, "")},
				reply{http.StatusOK, chatCompletion(`{"role":"assistant","content":"done"}`, "stop", plainUsage, "")})
			step := func(provider string, req StepRequest) StepResponse {
				t.Helper()
				s, err := NewStepper(tt.typ, provider, srv.URL, "k", nil, nil, 0, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := s.Step(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				return resp
			}
			req := StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "review"}}, Once: tt.once}
			resp := step("p", req)
			req.Messages = answered(req.Messages, resp)
			step(tt.provider, req)
			if sent := (*got)[1][1]; !reflect.DeepEqual(sent, asJSON(t, join(tt.want))) {
				t.Fatalf("turn sent = %s\nwant %s", mustJSON(sent), join(tt.want))
			}
		})
	}
}

// TestReasoningContentOnEveryTurn: DeepSeek takes reasoning_content on every
// assistant message or on none.
func TestReasoningContentOnEveryTurn(t *testing.T) {
	turn := func(provider, item string) Message {
		return Message{Role: RoleAssistant, Text: "looking", ProviderOutput: &ProviderOutput{Provider: provider, Items: []json.RawMessage{json.RawMessage(item)}}}
	}
	user := Message{Role: RoleUser, Text: "go on"}
	for _, tt := range []struct {
		name     string
		messages []Message
		want     []any
	}{
		{"a turn without reasoning and one of a fallback",
			[]Message{user, turn("p", `{"type":"reasoning","reasoning_content":"hm"}`), user, {Role: RoleAssistant, Text: "looking"}, user,
				turn("fallback", `{"type":"reasoning","reasoning_content":"other"}`), user},
			[]any{nil, "hm", nil, "", nil, "", nil}},
		{"a turn without reasoning alone", []Message{user, turn("p", `{"type":"reasoning","reasoning_content":""}`), user, {Role: RoleAssistant, Text: "looking"}, user},
			[]any{nil, "", nil, "", nil}},
		{"no turn has the field", []Message{user, turn("p", `{"type":"reasoning","reasoning":"hm"}`), user, {Role: RoleAssistant, Text: "looking"}, user},
			[]any{nil, nil, nil, nil, nil}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := scriptedProvider(t, reply{http.StatusOK, chatCompletion(`{"role":"assistant","content":"done"}`, "stop", plainUsage, "")})
			s, err := NewStepper(ProviderOpenAI, "p", srv.URL, "k", nil, nil, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Step(t.Context(), StepRequest{Model: "m", Messages: tt.messages}); err != nil {
				t.Fatal(err)
			}
			sent := make([]any, len((*got)[0]))
			for i, m := range (*got)[0] {
				sent[i] = field(m, "reasoning_content")
			}
			if !reflect.DeepEqual(sent, tt.want) {
				t.Fatalf("reasoning_content = %v, want %v", sent, tt.want)
			}
		})
	}
}

// TestReasoningContentWanted: DeepSeek refuses a conversation that another
// provider or model had alone until now, which then goes once more with the
// field.
func TestReasoningContentWanted(t *testing.T) {
	const other, unknown = `{"type":"reasoning","reasoning":"hm"}`, `{"error":{"message":"Unknown field reasoning_content","type":"invalid_request_error"}}`
	done := reply{http.StatusOK, chatCompletion(`{"role":"assistant","content":"done"}`, "stop", plainUsage, "")}
	for _, tt := range []struct {
		name     string
		provider string
		// item is the reasoning of the conversation's turn, which provider
		// "first" had.
		item    string
		replies []reply
		want    []any
	}{
		{"answered after another provider", "p", other, []reply{{http.StatusBadRequest, wantsError}, done}, []any{nil, ""}},
		{"answered after another model", "first", other, []reply{{http.StatusBadRequest, wantsError}, done}, []any{nil, ""}},
		{"answered without a field it does not know", "first", `{"type":"reasoning","reasoning_content":"hm"}`,
			[]reply{{http.StatusBadRequest, unknown}, done}, []any{"hm", nil}},
		{"refused again", "p", other, []reply{{http.StatusBadRequest, wantsError}, {http.StatusBadRequest, chatError}}, []any{nil, ""}},
		{"another refusal", "p", other, []reply{{http.StatusBadRequest, chatError}}, []any{nil}},
		{"another failure", "p", other, []reply{{http.StatusBadGateway, wantsError}}, []any{nil}},
		{"an adapter of no provider", "", other, []reply{{http.StatusBadRequest, wantsError}}, []any{nil}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := scriptedProvider(t, tt.replies...)
			s, err := NewStepper(ProviderOpenAI, tt.provider, srv.URL, "k", nil, nil, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			turn := Message{Role: RoleAssistant, Text: "looking", ProviderOutput: &ProviderOutput{Provider: "first", Items: []json.RawMessage{json.RawMessage(tt.item)}}}
			resp, err := s.Step(t.Context(), StepRequest{Model: "m", Messages: []Message{{Role: RoleUser, Text: "review"}, turn, {Role: RoleUser, Text: "go on"}}})
			sent := make([]any, len(*got))
			for i, messages := range *got {
				sent[i] = field(messages[1], "reasoning_content")
			}
			if !reflect.DeepEqual(sent, tt.want) {
				t.Fatalf("reasoning_content by request = %v, want %v", sent, tt.want)
			}
			if strings.HasPrefix(tt.name, "answered") {
				if err != nil || resp.Text != "done" {
					t.Fatalf("Step = %+v, %v", resp, err)
				}
				return
			}
			if refusal := tt.replies[0].body; err == nil || strings.Contains(refusal, "passed back") != strings.Contains(err.Error(), "passed back") {
				t.Fatalf("error = %v, want the first refusal %s", err, refusal)
			}
		})
	}
}

// TestResendWithoutOutput: a step refused with its turns' output goes once
// more without it. The first refusal stands when that does not help, and
// nothing goes again that had no output or that failed otherwise.
func TestResendWithoutOutput(t *testing.T) {
	type provider struct {
		name, answer, refusal, output string
		typ                           ProviderType
	}
	claude := provider{typ: ProviderAnthropic, name: "anthropic", refusal: claudeError, answer: anthropicMessage(claudeDone, "end_turn", anthropicUsage),
		output: claudeTurn}
	chat := provider{typ: ProviderOpenAI, name: "openai", refusal: chatError,
		answer: chatCompletion(`{"role":"assistant","content":"done"}`, "stop", plainUsage, ""), output: `[{"type":"reasoning","reasoning_content":"hm"}]`}
	router := chat
	router.typ, router.name = ProviderOpenRouter, "openrouter"
	for _, p := range []provider{claude, chat, router} {
		for _, tt := range []struct {
			name    string
			plain   bool
			replies []reply
			sent    int
			want    string
		}{
			{"answered without it", false, []reply{{http.StatusBadRequest, p.refusal}, {http.StatusOK, p.answer}}, 2, ""},
			{"an unprocessable request", false, []reply{{http.StatusUnprocessableEntity, p.refusal}, {http.StatusOK, p.answer}}, 2, ""},
			{"refused again", false, []reply{{http.StatusBadRequest, p.refusal}, {http.StatusBadRequest, strings.Replace(p.refusal, "thinking", "second", 1)}}, 2, "thinking"},
			{"failed again", false, []reply{{http.StatusBadRequest, p.refusal}, {http.StatusBadGateway, `{}`}}, 2, "502"},
			{"another failure", false, []reply{{http.StatusBadGateway, `{}`}}, 1, "502"},
			{"nothing replayed", true, []reply{{http.StatusBadRequest, p.refusal}}, 1, "400"},
		} {
			t.Run(p.name+"/"+tt.name, func(t *testing.T) {
				srv, got := scriptedProvider(t, tt.replies...)
				s, err := NewStepper(p.typ, "p", srv.URL, "k", nil, nil, 0, nil)
				if err != nil {
					t.Fatal(err)
				}
				turn := Message{Role: RoleAssistant, Text: "Reading a.go.", ToolCalls: []ToolCall{{ID: "tu_1", Name: "read_file", Input: json.RawMessage(`{}`)}}}
				if !tt.plain {
					turn.ProviderOutput = &ProviderOutput{Provider: "p"}
					if err := json.Unmarshal([]byte(p.output), &turn.ProviderOutput.Items); err != nil {
						t.Fatal(err)
					}
				}
				resp, err := s.Step(t.Context(), StepRequest{Model: "m", Messages: []Message{
					{Role: RoleUser, Text: "review"}, turn, {Role: RoleUser, ToolResults: []ToolResult{{CallID: "tu_1", Content: "ok"}}},
				}})
				if len(*got) != tt.sent {
					t.Fatalf("requests = %d, want %d", len(*got), tt.sent)
				}
				if tt.want != "" {
					if err == nil || !strings.Contains(err.Error(), tt.want) {
						t.Fatalf("error = %v, want one with %q", err, tt.want)
					}
					return
				}
				if err != nil || resp.Text != "done" {
					t.Fatalf("Step = %+v, %v", resp, err)
				}
				first, second := string(mustJSON((*got)[0][1])), string(mustJSON((*got)[1][1]))
				if !strings.Contains(first, "reasoning_content") && !strings.Contains(first, "sig-1") {
					t.Fatalf("first turn = %s, want its output", first)
				}
				if strings.Contains(second, "reasoning_content") || strings.Contains(second, "sig-1") {
					t.Fatalf("second turn = %s, want no output", second)
				}
			})
		}
	}
}
