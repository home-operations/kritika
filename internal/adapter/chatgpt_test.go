package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-operations/kritika/internal/chatgpt"
	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/configfile/configfiletest"
	"github.com/home-operations/kritika/internal/model"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/tuning"
)

type planSessions struct {
	session  store.ChatGPTSession
	found    bool
	err      error
	key      string
	expired  string
	reads    int
	observed chan []chatgpt.Allowance
}

func TestChatGPTProviderFallback(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		status     int
		requests   int32
	}{
		{"HTTP plan limit", `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"spent"}}`, 429, 1},
		{"stream plan limit", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\",\"message\":\"spent\"}}}\n\n", 200, 1},
		{"provider unavailable", `{"error":{"message":"temporarily unavailable"}}`, 503, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var planCalls, apiCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/responses" {
					planCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if tt.status == 200 {
						w.Header().Set("Content-Type", "text/event-stream")
					}
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
					return
				}
				apiCalls.Add(1)
				var body struct {
					Model string `json:"model"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "fallback" ||
					r.Header.Get("Authorization") != "Bearer sk-test" || r.URL.Path != "/v1/chat/completions" {
					t.Errorf("fallback request = %+v, %v, %s", body, err, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"call-1","model":"fallback","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"cost":0.25}}`))
			}))
			t.Cleanup(srv.Close)
			sessions := &planSessions{found: true, session: store.ChatGPTSession{Credentials: chatgpt.Credentials{AccessToken: "at-1"}}}
			primary, err := model.NewChatGPT(model.ChatGPTConfig{BaseURL: srv.URL + "/v1", Tokens: &planTokens{sessions: sessions, key: "plan"}})
			if err != nil {
				t.Fatal(err)
			}
			fallback, err := model.NewOpenAI(model.OpenAIConfig{BaseURL: srv.URL + "/v1", APIKey: "sk-test", OpenRouter: true})
			if err != nil {
				t.Fatal(err)
			}
			route := Route{Ref: "plan/reviewer", Stepper: primary, Provider: configfile.Provider{Retries: 1}}
			call := Call{
				Route:    route,
				Fallback: &Route{Ref: "api/fallback", Stepper: fallback},
			}
			for range 2 {
				resp, _, served, err := call.Do(t.Context(), model.StepRequest{Messages: []model.Message{{Role: model.RoleUser, Text: "review"}}})
				if err != nil || served.Ref != "api/fallback" || resp.Text != "ok" || resp.ChatGPTPlan || resp.CostUSD != 0.25 {
					t.Fatalf("fallback = %+v on %s, %v", resp, served.Ref, err)
				}
			}
			if planCalls.Load() != tt.requests || apiCalls.Load() != 2 {
				t.Fatalf("plan requests = %d, API requests = %d; want %d and 2", planCalls.Load(), apiCalls.Load(), tt.requests)
			}
			if tt.status != 503 {
				call.Fallback = nil
				if _, _, _, err := call.Do(t.Context(), model.StepRequest{}); !errors.Is(err, model.ErrPlanLimit) {
					t.Fatalf("no fallback = %v", err)
				}
			}
		})
	}
}

func (s *planSessions) ChatGPTSession(_ context.Context, key string) (store.ChatGPTSession, bool, error) {
	s.key = key
	s.reads++
	return s.session, s.found, s.err
}

func (s *planSessions) ExpireChatGPTSession(_ context.Context, key, token string) error {
	s.key, s.expired = key, token
	return s.err
}

func (s *planSessions) UpdateChatGPTAllowances(_ context.Context, _ string, allowances []chatgpt.Allowance) error {
	s.observed <- allowances
	return nil
}

func TestPlanTokens(t *testing.T) {
	sessions := &planSessions{found: true, session: store.ChatGPTSession{Credentials: chatgpt.Credentials{AccessToken: "at-1"}}}
	src := &planTokens{sessions: sessions, key: "github/acme/plan"}
	for _, token := range []string{"at-1", "at-2"} {
		sessions.session.Credentials.AccessToken = token
		got, err := src.Token(t.Context())
		if err != nil || got != token || sessions.key != src.key {
			t.Fatalf("Token = %q, %v for %q", got, err, sessions.key)
		}
	}
	if err := src.Expire(t.Context(), "at-1"); err != nil || sessions.expired != "at-1" || sessions.key != src.key {
		t.Fatalf("Expire = %v, token %q for %q", err, sessions.expired, sessions.key)
	}
	signedOut := time.Date(2026, 12, 10, 11, 30, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		set  func()
		// says is what the error must name, beyond the provider.
		says string
	}{
		{"missing", func() { sessions.found = false }, ""},
		{"signed out", func() {
			sessions.found = true
			sessions.session.SignedOutAt, sessions.session.SignedOutReason = signedOut, "refresh_token_reused"
		}, "refresh_token_reused at 2026-12-10T11:30:00Z"},
		{"pending", func() { sessions.session.SignedOutAt = time.Time{}; sessions.session.Credentials.AccessToken = "" }, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.set()
			got, err := src.Token(t.Context())
			if got != "" || !errors.Is(err, chatgpt.ErrSignedOut) || model.Transient(err) {
				t.Fatalf("Token = %q, %v, want a disconnected provider", got, err)
			}
			if msg := err.Error(); !strings.Contains(msg, src.key) || !strings.Contains(msg, tt.says) {
				t.Fatalf("Token error = %q, want it to name %s and %q", msg, src.key, tt.says)
			}
		})
	}
	sessions.err = errors.New("database unavailable")
	if _, err := src.Token(t.Context()); !errors.Is(err, sessions.err) {
		t.Fatalf("database error = %v", err)
	}
}

func TestPlanTokensCache(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	sessions := &planSessions{found: true, session: store.ChatGPTSession{Credentials: chatgpt.Credentials{
		AccessToken: "at-1", SavedAt: now, ExpiresIn: 3600,
	}}}
	src := &planTokens{sessions: sessions, key: "plan", now: func() time.Time { return now }}
	token := func(want string, reads int) {
		t.Helper()
		if got, err := src.Token(t.Context()); err != nil || got != want || sessions.reads != reads {
			t.Fatalf("Token = %q, %v after %d reads; want %q after %d", got, err, sessions.reads, want, reads)
		}
	}
	token("at-1", 1)
	sessions.session.Credentials.AccessToken = "at-2"
	token("at-1", 1)
	now = now.Add(tuning.Get().Adapter.PlanTokenTTL)
	token("at-2", 2)
	if err := src.Expire(t.Context(), "at-2"); err != nil {
		t.Fatal(err)
	}
	token("at-2", 3)
	// Within the refresh lead of expiry, every step reads until the leader
	// stores the renewed token.
	now = now.Add(time.Hour - tuning.Get().ChatGPT.RefreshLead - tuning.Get().Adapter.PlanTokenTTL)
	token("at-2", 4)
	token("at-2", 5)
}

func TestPlanTokensObserveOffThePath(t *testing.T) {
	sessions := &planSessions{observed: make(chan []chatgpt.Allowance)}
	src := &planTokens{sessions: sessions, key: "plan"}
	ctx, cancel := context.WithCancel(t.Context())
	returned := make(chan struct{})
	go func() {
		src.observe(ctx, []chatgpt.Allowance{{LimitID: "codex"}})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("observe waited for the write")
	}
	cancel()
	if got := <-sessions.observed; len(got) != 1 || got[0].LimitID != "codex" {
		t.Fatalf("observed %+v", got)
	}
}

func TestChatGPTStepperProviderIDs(t *testing.T) {
	f := &configfile.File{
		Providers: map[string]configfile.Provider{"plan": {Type: configfile.ProviderChatGPT}},
	}
	a := &configfile.Account{Forge: configfile.ForgeGitHub, Name: "acme",
		Providers: map[string]configfile.Provider{"own": {Type: configfile.ProviderChatGPT}}}
	sessions := &planSessions{}
	steppers := &Steppers{Build: StepperBuilder(sessions)}
	for _, tt := range []struct{ provider, key string }{{"plan", "plan"}, {"own", "github/acme/own"}} {
		t.Run(tt.provider, func(t *testing.T) {
			s, err := steppers.Stepper(f, a, tt.provider)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Step(t.Context(), model.StepRequest{Model: "m"}); !errors.Is(err, chatgpt.ErrSignedOut) || sessions.key != tt.key {
				t.Fatalf("Step = %v, key %q, want %q", err, sessions.key, tt.key)
			}
		})
	}
}

// TestStepperTagsReasoning: a turn's reasoning names its provider by ID, so
// accounts' providers of one name never get each other's.
func TestStepperTagsReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok","reasoning_content":"hm"},"finish_reason":"stop"}],` +
			`"content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"text","text":"ok"}],"usage":{}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ADAPTER_TEST_KEY", "k")
	for _, typ := range []configfile.ProviderType{configfile.ProviderOpenRouter, configfile.ProviderOpenAI, configfile.ProviderOpenCode, configfile.ProviderAnthropic} {
		t.Run(string(typ), func(t *testing.T) {
			provider := fmt.Sprintf("{ type: %s, baseUrl: %q, apiKey: { env: ADAPTER_TEST_KEY } }", typ, srv.URL)
			f := configfiletest.Load(t, "providers: { shared: "+provider+" }\nreview: { model: shared/m }\n"+
				"accounts: { acme: { providers: { own: "+provider+" } } }\n"+
				"apps: { bot: { accounts: [acme], clientId: Iv1.test, privateKey: { env: ADAPTER_TEST_KEY }, webhookSecret: { env: ADAPTER_TEST_KEY } } }\n")
			steppers := &Steppers{Build: BuildStepper}
			for name, id := range map[string]string{"shared": "shared", "own": "github/acme/own"} {
				s, err := steppers.Stepper(f, &f.Accounts[0], name)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := s.Step(t.Context(), model.StepRequest{Model: "m", Messages: []model.Message{{Role: model.RoleUser, Text: "hi"}}})
				if err != nil || resp.ProviderOutput == nil || resp.ProviderOutput.Provider != id {
					t.Fatalf("%s: Step = %+v, %v; want output of provider %q", name, resp.ProviderOutput, err, id)
				}
			}
		})
	}
}

// TestChatGPTStepperTagsOutput: a plan's output names its provider's
// session, which only that provider replays.
func TestChatGPTStepperTagsOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\ndata: " +
			`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],` +
			`"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"))
	}))
	t.Cleanup(srv.Close)
	plan := configfile.Provider{Type: configfile.ProviderChatGPT, BaseURL: srv.URL + "/v1"}
	f := &configfile.File{Providers: map[string]configfile.Provider{"plan": plan}}
	a := &configfile.Account{Forge: configfile.ForgeGitHub, Name: "acme", Providers: map[string]configfile.Provider{"own": plan}}
	sessions := &planSessions{found: true, session: store.ChatGPTSession{Credentials: chatgpt.Credentials{AccessToken: "at-1"}}}
	steppers := &Steppers{Build: StepperBuilder(sessions)}
	for _, tt := range []struct{ provider, key string }{{"plan", "plan"}, {"own", "github/acme/own"}} {
		t.Run(tt.provider, func(t *testing.T) {
			s, err := steppers.Stepper(f, a, tt.provider)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := s.Step(t.Context(), model.StepRequest{Model: "m"})
			if err != nil || resp.ProviderOutput == nil || resp.ProviderOutput.Provider != tt.key {
				t.Fatalf("Step = %+v, %v; want output of provider %q", resp.ProviderOutput, err, tt.key)
			}
		})
	}
}
