package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/model"
)

type claudeBlock map[string]any

type claudeRequest struct {
	System   []claudeBlock `json:"system"`
	Tools    []claudeBlock `json:"tools"`
	Messages []struct {
		Role    string        `json:"role"`
		Content []claudeBlock `json:"content"`
	} `json:"messages"`
}

// claude is a Messages API that checks thinking as the newest Claude models
// do. A thinking block's signature records the system prompt, the tools and
// the messages before it, and the thinking block before it. A request in which
// any of them changed since is refused. Cache markers do not count.
type claude struct {
	t       *testing.T
	answers []string
	// sent is how many requests came, refused how many were refused, and
	// thinking how many thinking blocks the last one held.
	sent, refused, thinking int
}

func (c *claude) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req claudeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		c.t.Errorf("request: %v", err)
	}
	for _, block := range req.System {
		delete(block, "cache_control")
	}
	last := ""
	// before is what comes before a block, as text that grows with each one.
	before := fmt.Sprintf("%s\n%s", encode(req.System), encode(req.Tools))
	signature := func() string { return fmt.Sprintf("%x", sha256.Sum256([]byte(before+"\n"+last))) }
	c.thinking = 0
	w.Header().Set("Content-Type", "application/json")
	c.sent++
	for i, m := range req.Messages {
		before += "\n" + m.Role
		for j, block := range m.Content {
			delete(block, "cache_control")
			if block["type"] != "thinking" {
				before += "\n" + encode(block)
				continue
			}
			c.thinking++
			if block["signature"] != signature() {
				c.refused++
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.%d.content.%d: bound to a different conversation"}}`, i, j)
				return
			}
			last, _ = block["signature"].(string)
		}
	}
	if len(c.answers) == 0 {
		c.t.Error("a request past the script")
		w.WriteHeader(http.StatusTeapot)
		return
	}
	before += "\nassistant"
	_, _ = fmt.Fprint(w, strings.Replace(c.answers[0], "$SIGNATURE", signature(), 1))
	c.answers = c.answers[1:]
}

func encode(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// thoughtful is a Messages API answer that opens with a thinking block.
func thoughtful(stop, blocks string) string {
	if blocks != "" {
		blocks = "," + blocks
	}
	return `{"id":"msg_1","type":"message","role":"assistant","model":"m","stop_reason":"` + stop + `",` +
		`"content":[{"type":"thinking","thinking":"","signature":"$SIGNATURE"}` + blocks + `],"usage":{"input_tokens":10,"output_tokens":5}}`
}

// behindGateway is a runner's client of a gateway that serves provider.
func behindGateway(t *testing.T, provider model.Stepper) model.Stepper {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		req, err := model.DecodeChatRequest(body)
		if err != nil {
			t.Errorf("gateway: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		resp, err := provider.Step(r.Context(), req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write(model.EncodeChatError("upstream_error", err.Error()))
			return
		}
		out, err := model.EncodeChatResponse("run", resp)
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)
	client, err := model.NewOpenAI(model.OpenAIConfig{BaseURL: srv.URL + "/v1", APIKey: "k", ReportsModel: true, Gateway: true})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// TestThinkingStaysValid: whatever the loop answers a turn with, it only ever
// adds to the conversation, so Claude's thinking in it stays valid to the last
// step, and in the run that carries the conversation on.
func TestThinkingStaysValid(t *testing.T) {
	const submit = `{"type":"tool_use","id":"s","name":"submit_review","input":{"verdict":"approve"}}`
	api := &claude{t: t, answers: []string{
		thoughtful("tool_use", `{"type":"text","text":"Look"},{"type":"text","text":"ing."},{"type":"tool_use","id":"g","name":"grep","input":{"q":"<a>"}}`),
		thoughtful("end_turn", ""),
		thoughtful("max_tokens", `{"type":"text","text":"It is"}`),
		thoughtful("end_turn", `{"type":"text","text":"It is fine."}`),
		thoughtful("end_turn", `{"type":"text","text":"Told to submit, and did not."}`),
		thoughtful("tool_use", submit),
		thoughtful("tool_use", `{"type":"tool_use","id":"g","name":"grep","input":{}}`),
		thoughtful("tool_use", submit),
	}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	provider, err := model.NewStepper(model.ProviderAnthropic, "claude", srv.URL, "k", nil, nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	run := Run{Stepper: behindGateway(t, provider), Model: "m", System: "sys", User: "review", Submit: testSubmitDef,
		Tools: []Tool{&fakeTool{name: "grep", output: "a.go"}}, Limits: Limits{MaxSteps: 5}}
	first := run.Do(t.Context())
	if first.Stop != StopSubmitted || api.sent != 6 || api.refused != 0 || api.thinking != 5 {
		t.Fatalf("stop %s (%s) after %d requests, %d refused, %d thinking blocks in the last", first.Stop, first.Err, api.sent, api.refused, api.thinking)
	}

	stored, err := json.Marshal(first.Conversation)
	if err != nil {
		t.Fatal(err)
	}
	run.Carried, run.User = &Conversation{}, "the head moved"
	if err := json.Unmarshal(stored, run.Carried); err != nil {
		t.Fatal(err)
	}
	second := run.Do(t.Context())
	if second.Stop != StopSubmitted || api.sent != 8 || api.refused != 0 || api.thinking != 7 {
		t.Fatalf("carried on: stop %s (%s) after %d requests, %d refused, %d thinking blocks in the last",
			second.Stop, second.Err, api.sent, api.refused, api.thinking)
	}
}
