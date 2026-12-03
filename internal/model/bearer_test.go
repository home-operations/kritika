package model

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestBearerClientKeepsTheKeyOnItsOrigin(t *testing.T) {
	var elsewhere http.Header
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { elsewhere = r.Header.Clone() }))
	defer other.Close()
	var home []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		home = append(home, r.URL.Path+" "+r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL, http.StatusFound)
		case "/around":
			http.Redirect(w, r, "/v1", http.StatusFound)
		}
	}))
	defer srv.Close()

	given := &http.Client{}
	client := bearerClient(given, srv.URL+"/v1", "k")
	if given.Transport != nil {
		t.Fatal("the caller's client must stay as it was")
	}
	for _, path := range []string{"/away", "/around"} {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	want := []string{"/away Bearer k", "/around Bearer k", "/v1 Bearer k"}
	if len(home) != len(want) || home[0] != want[0] || home[1] != want[1] || home[2] != want[2] {
		t.Fatalf("the provider got %q, want %q", home, want)
	}
	if elsewhere == nil || elsewhere.Get("Authorization") != "" {
		t.Fatalf("another origin got headers %v, want a request without the key", elsewhere)
	}
}

func TestBearerClientWithoutABaseURLSendsNoKey(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer srv.Close()
	resp, err := bearerClient(nil, "http://bad host/v1", "k").Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got == nil || got.Get("Authorization") != "" {
		t.Fatalf("headers = %v, want a request without the key", got)
	}
}

func TestSameOriginMindsDefaultPorts(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"https://provider.example:443/v1", "https://provider.example/v1/models", true},
		{"http://Provider.example/v1", "http://provider.example:80/", true},
		{"http://provider.example/v1", "https://provider.example/v1", false},
		{"http://provider.example:8080/v1", "http://provider.example/v1", false},
		{"http://provider.example/v1", "http://other.example/v1", false},
	} {
		a, _ := url.Parse(tt.a)
		b, _ := url.Parse(tt.b)
		if got := sameOrigin(a, b); got != tt.want {
			t.Errorf("sameOrigin(%s, %s) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

// TestBaseURLCredentialsStayHome: openai-go refuses credentials in a plain
// http:// URL, and the configured key is what a provider is sent.
func TestBaseURLCredentialsStayHome(t *testing.T) {
	withCredentials := func(srv *httptest.Server) string {
		return strings.Replace(srv.URL, "http://", "http://kritika:url-secret@", 1) + "/v1"
	}
	check := func(t *testing.T, got *capture, want string) {
		t.Helper()
		if auth := got.header.Get("Authorization"); auth != want {
			t.Fatalf("Authorization = %q, want %q", auth, want)
		}
	}
	t.Run("openai", func(t *testing.T) {
		srv, got := fakeProvider(t, http.StatusOK, chatCompletion(`{"role":"assistant","content":"ok"}`, "stop", plainUsage, ""))
		c, err := NewOpenAI(OpenAIConfig{BaseURL: withCredentials(srv), APIKey: "test-key"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Step(t.Context(), StepRequest{Model: "m"}); err != nil {
			t.Fatal(err)
		}
		check(t, got, "Bearer test-key")
	})
	t.Run("embedder", func(t *testing.T) {
		srv, got := fakeProvider(t, http.StatusOK,
			`{"object":"list","model":"emb","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)
		if _, _, err := NewOpenAIEmbedder(withCredentials(srv), "k", "emb", 1).Embed(t.Context(), []string{"x"}); err != nil {
			t.Fatal(err)
		}
		check(t, got, "Bearer k")
	})
	t.Run("chatgpt", func(t *testing.T) {
		srv, got := fakeProvider(t, http.StatusUnauthorized, `{}`)
		c, err := NewChatGPT(ChatGPTConfig{BaseURL: withCredentials(srv), Provider: testPlan, Tokens: &tokens{token: "at-1"}})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Step(t.Context(), StepRequest{Model: "m"})
		if got.header == nil {
			t.Fatal("no request was sent")
		}
		check(t, got, "Bearer at-1")
	})
}
