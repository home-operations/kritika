package worker

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	gh "github.com/google/go-github/v93/github"
	gl "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/forge/forgejo"
	"github.com/home-operations/kritika/internal/forge/github"
	"github.com/home-operations/kritika/internal/forge/gitlab"
)

// appConnection is a connection of an App with clientID, its private
// key and webhook secret read from TEST_PRIVATE_KEY and TEST_WEBHOOK_SECRET.
func appConnection(t *testing.T, clientID string) *configfile.Connection {
	t.Helper()
	file, err := configfile.Parse([]byte(`
apps:
  acme-bot:
    accounts: [acme]
    clientId: ` + clientID + `
    privateKey: { env: TEST_PRIVATE_KEY }
    webhookSecret: { env: TEST_WEBHOOK_SECRET }
`))
	if err != nil {
		t.Fatal(err)
	}
	in, _ := file.Connection("acme-bot")
	return in
}

// forgejoConnection is a Forgejo connection of name with fields, its key
// and webhook secret read from TEST_PRIVATE_KEY and TEST_WEBHOOK_SECRET.
func forgejoConnection(t *testing.T, name, fields string) *configfile.Connection {
	t.Helper()
	file, err := configfile.Parse([]byte(`
forgejo:
  ` + name + `:
    host: forge.example.com
    accounts: [acme]
    ` + fields + `
    privateKey: { env: TEST_PRIVATE_KEY }
    webhookSecret: { env: TEST_WEBHOOK_SECRET }
`))
	if err != nil {
		t.Fatal(err)
	}
	in, _ := file.Connection(name)
	return in
}

// TestForgesBuildForgejoOnce: a Forgejo connection's clients share one
// integration client, whichever owner they are built for, and none is
// built before the integration's audience is known.
func TestForgesBuildForgejoOnce(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	t.Setenv("TEST_WEBHOOK_SECRET", "s")
	forges := &Forges{Issuer: "https://kritika.example.com/forgejo"}
	if _, err := forges.Build(t.Context(), forgejoConnection(t, "acme-forge", ""), "acme/widgets"); err == nil || !strings.Contains(err.Error(), "audience") {
		t.Fatalf("Build without an audience = %v; want it refused until the integration exists", err)
	}
	in := forgejoConnection(t, "acme-forge", "audience: aud-1")
	first, err := forges.Build(t.Context(), in, "acme/widgets")
	if err != nil {
		t.Fatal(err)
	}
	again, err := forges.Build(t.Context(), in, "acme/gadgets")
	if err != nil {
		t.Fatal(err)
	}
	if first != again || first.CloneURL("acme", "widgets") != "https://forge.example.com/acme/widgets.git" {
		t.Fatalf("clients = %p %p, clone URL %s", first, again, first.CloneURL("acme", "widgets"))
	}
	if tok, err := first.GitToken(t.Context(), "widgets"); err != nil || strings.Count(tok, ".") != 2 {
		t.Fatalf("GitToken = %q, %v; want a signed token", tok, err)
	}
}

func TestAppsRefuseAnotherForge(t *testing.T) {
	apps := &Forges{}
	other := &configfile.Connection{Name: "x", Forge: "bitbucket"}
	if _, err := apps.Build(t.Context(), other, "acme/widgets"); err == nil {
		t.Fatal("Build built a client for a forge kritika does not support")
	}
	if _, err := apps.Reach(t.Context(), other); err == nil {
		t.Fatal("Reach listed a forge kritika does not support")
	}
}

// TestAppsBuildOnePerConnection: a connection's clients and listings share
// one App, and with it its installation tokens. Another connection gets its
// own.
func TestAppsBuildOnePerConnection(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	t.Setenv("TEST_WEBHOOK_SECRET", "s")
	acme, globex := appConnection(t, "Iv1.acme"), appConnection(t, "Iv1.globex")
	globex.Name = "globex-bot"
	apps := &Forges{}
	first, err := apps.app(acme)
	if err != nil {
		t.Fatal(err)
	}
	again, err := apps.app(acme)
	if err != nil {
		t.Fatal(err)
	}
	other, err := apps.app(globex)
	if err != nil {
		t.Fatal(err)
	}
	if first != again || first == other || len(apps.apps) != 2 {
		t.Fatalf("apps = %d, want one per connection, the same on every use", len(apps.apps))
	}
}

func TestForgeCacheBuildsOnce(t *testing.T) {
	t.Setenv("TEST_WEBHOOK_SECRET", "s")
	t.Setenv("TEST_PRIVATE_KEY", "pem")
	builds := 0
	cache := &ForgeCache{Build: func(context.Context, *configfile.Connection, string) (forge.Client, error) {
		builds++
		return nil, nil
	}}
	in := appConnection(t, "Iv1.a")
	for range 3 {
		if _, err := cache.For(t.Context(), in, "acme/widgets"); err != nil {
			t.Fatal(err)
		}
	}
	if builds != 1 || len(cache.clients) != 1 {
		t.Fatalf("builds = %d, clients = %d; want one per connection and owner", builds, len(cache.clients))
	}
}

// TestForgeCacheBuildsPerOwner: a GitHub App has a connection, and a token,
// per account. So repositories of different owners get their own client, and
// repositories of one owner share one.
func TestForgeCacheBuildsPerOwner(t *testing.T) {
	t.Setenv("TEST_PRIVATE_KEY", "pem")
	t.Setenv("TEST_WEBHOOK_SECRET", "s")
	in := appConnection(t, "Iv1.a")
	var built []string
	cache := &ForgeCache{Build: func(_ context.Context, _ *configfile.Connection, repo string) (forge.Client, error) {
		built = append(built, repo)
		return nil, nil
	}}
	for _, repo := range []string{"acme/widgets", "acme/gadgets", "Other/tools", "other/more"} {
		if _, err := cache.For(t.Context(), in, repo); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"acme/widgets", "Other/tools"}; !slices.Equal(built, want) {
		t.Fatalf("built for %q, want %q", built, want)
	}
}

// TestForgeCacheBuildsOutsideItsLock: a build that hangs on the forge holds
// up neither another connection's client nor a caller whose context ends
// meanwhile. The callers of its own key share the one build.
func TestForgeCacheBuildsOutsideItsLock(t *testing.T) {
	t.Setenv("TEST_PRIVATE_KEY", "pem")
	t.Setenv("TEST_WEBHOOK_SECRET", "s")
	slow, fast := appConnection(t, "Iv1.slow"), appConnection(t, "Iv1.fast")
	fast.Name = "fast-bot"
	release := make(chan struct{})
	var mu sync.Mutex
	builds := map[string]int{}
	cache := &ForgeCache{Build: func(_ context.Context, in *configfile.Connection, _ string) (forge.Client, error) {
		mu.Lock()
		builds[in.Name]++
		mu.Unlock()
		if in == slow {
			<-release
		}
		return nil, nil
	}}
	// Two callers of the slow connection share one build.
	started := make(chan struct{}, 2)
	for range 2 {
		go func() {
			started <- struct{}{}
			_, _ = cache.For(t.Context(), slow, "acme/widgets")
		}()
	}
	<-started
	<-started
	done := make(chan error, 1)
	go func() {
		_, err := cache.For(t.Context(), fast, "acme/widgets")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("another connection's client waited on the slow build")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := cache.For(ctx, slow, "acme/gadgets"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a caller whose context ended got %v, want its deadline", err)
	}
	close(release)
	if _, err := cache.For(t.Context(), slow, "acme/widgets"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if builds[slow.Name] != 1 || builds[fast.Name] != 1 {
		t.Fatalf("builds = %v, want one per connection", builds)
	}
}

// TestForgeCacheBuildOutlivesItsFirstCaller: the caller that started a
// build ending does not fail the build for the callers sharing it.
func TestForgeCacheBuildOutlivesItsFirstCaller(t *testing.T) {
	t.Setenv("TEST_PRIVATE_KEY", "pem")
	t.Setenv("TEST_WEBHOOK_SECRET", "s")
	in := appConnection(t, "Iv1.app")
	building, release := make(chan struct{}), make(chan struct{})
	cache := &ForgeCache{Build: func(ctx context.Context, _ *configfile.Connection, _ string) (forge.Client, error) {
		close(building)
		<-release
		return nil, ctx.Err()
	}}
	first, cancel := context.WithCancel(t.Context())
	firstDone := make(chan error, 1)
	go func() {
		_, err := cache.For(first, in, "acme/widgets")
		firstDone <- err
	}()
	<-building
	second := make(chan error, 1)
	go func() {
		_, err := cache.For(t.Context(), in, "acme/widgets")
		second <- err
	}()
	cancel()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled caller got %v, want its cancellation", err)
	}
	// The second caller can join the build or find it done. Either way, the
	// build must not see the first caller's cancellation.
	close(release)
	if err := <-second; err != nil {
		t.Fatalf("a caller sharing the build got %v", err)
	}
}

// gitlabConnection is a GitLab connection serving acme, with fields.
func gitlabConnection(t *testing.T, fields string) *configfile.Connection {
	t.Helper()
	t.Setenv("TEST_GL_TOKEN", "glpat-api")
	t.Setenv("TEST_GL_READ", "glpat-read")
	t.Setenv("TEST_GL_HOOK", "whsec_c2lnbmluZy1rZXk=")
	file, err := configfile.Parse([]byte(`
gitlab:
  acme-lab:
    host: gitlab.example.com
    accounts: [acme]
    ` + fields + `
    token: { env: TEST_GL_TOKEN }
    webhookSecret: { env: TEST_GL_HOOK }
`))
	if err != nil {
		t.Fatal(err)
	}
	in, _ := file.Connection("acme-lab")
	return in
}

// TestForgesBuildGitLabOnce: a GitLab connection's clients share one
// client, whichever owner they are built for, and runners fetch with the
// read-only token.
func TestForgesBuildGitLabOnce(t *testing.T) {
	in := gitlabConnection(t, "runnerToken: { env: TEST_GL_READ }")
	forges := &Forges{}
	first, err := forges.Build(t.Context(), in, "acme/widgets")
	if err != nil {
		t.Fatal(err)
	}
	again, err := forges.Build(t.Context(), in, "other/sub/gadgets")
	if err != nil {
		t.Fatal(err)
	}
	if first != again || first.CloneURL("acme", "sub/widgets") != "https://gitlab.example.com/acme/sub/widgets.git" {
		t.Fatalf("clients = %p %p, clone URL %s", first, again, first.CloneURL("acme", "sub/widgets"))
	}
	if tok, err := first.GitToken(t.Context(), "widgets"); err != nil || tok != "glpat-read" {
		t.Fatalf("GitToken = %q, %v; want the read-only token", tok, err)
	}
}

// TestForgesBuildGiteaOnce: a Gitea connection's clients share one client,
// whichever owner they are built for. That client calls with the bot's access
// token, and runners fetch with the read-only one.
func TestForgesBuildGiteaOnce(t *testing.T) {
	t.Setenv("TEST_GT_TOKEN", "gitea-api")
	t.Setenv("TEST_GT_READ", "gitea-read")
	t.Setenv("TEST_GT_HOOK", "gitea-hook")
	file, err := configfile.Parse([]byte(`
gitea:
  acme-tea:
    host: gitea.example.com
    accounts: [acme]
    token: { env: TEST_GT_TOKEN }
    runnerToken: { env: TEST_GT_READ }
    webhookSecret: { env: TEST_GT_HOOK }
    bots: [deps]
`))
	if err != nil {
		t.Fatal(err)
	}
	in, _ := file.Connection("acme-tea")
	forges := &Forges{}
	first, err := forges.Build(t.Context(), in, "acme/widgets")
	if err != nil {
		t.Fatal(err)
	}
	again, err := forges.Build(t.Context(), in, "other/gadgets")
	if err != nil {
		t.Fatal(err)
	}
	if first != again || first.CloneURL("acme", "widgets") != "https://gitea.example.com/acme/widgets.git" {
		t.Fatalf("clients = %p %p, clone URL %s", first, again, first.CloneURL("acme", "widgets"))
	}
	if tok, err := first.GitToken(t.Context(), "widgets"); err != nil || tok != "gitea-read" {
		t.Fatalf("GitToken = %q, %v; want the read-only token", tok, err)
	}
	if c, ok := first.(*forgejo.Client); !ok || !slices.Equal(c.Bots, []string{"deps"}) {
		t.Fatalf("client bots = %+v; want the connection's", first)
	}
}

// TestForgesReachReportsAnAccountItCannotList: on a Forgejo or Gitea
// connection, an account whose listing fails holds its error, and the
// connection's other accounts are listed. An account the forge does not
// show, as it does not one with a private profile, is listed from the bot's
// own repositories, as a partial listing.
func TestForgesReachReportsAnAccountItCannotList(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/users/acme/repos", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[{"full_name": "acme/widgets", "default_branch": "main", "private": true}]`)
	})
	for _, hidden := range []string{"shy", "nobody"} {
		mux.HandleFunc("GET /api/v1/users/"+hidden+"/repos", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"message": "Visit Project"}`, http.StatusNotFound)
		})
	}
	mux.HandleFunc("GET /api/v1/users/other/repos", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /api/v1/user/repos", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[{"full_name": "acme/widgets", "default_branch": "main", "private": true}, {"full_name": "Shy/shared", "default_branch": "main", "private": true}]`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := forgejo.NewGiteaClient(srv.URL, "gitea-api", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	forges := &Forges{bots: map[string]*forgejo.Client{"acme-tea": c}}
	in := &configfile.Connection{Name: "acme-tea", Forge: configfile.ForgeGitea, Accounts: []string{"nobody", "other", "acme", "shy"}}
	reach, err := forges.Reach(t.Context(), in)
	if err != nil || len(reach) != 4 || reach["nobody"].Err == nil || reach["other"].Err == nil || len(reach["acme"].Repos) != 1 || reach["acme"].Repos[0].FullName != "acme/widgets" || reach["acme"].Partial ||
		len(reach["shy"].Repos) != 1 || reach["shy"].Repos[0].FullName != "Shy/shared" || !reach["shy"].Partial {
		t.Fatalf("Reach = %+v, %v; want acme listed, shy listed as partial and the failing accounts' errors", reach, err)
	}
}

// TestForgeCachePullRequestAuthor: the author a GitLab webhook leaves out
// is read from the merge request.
func TestForgeCachePullRequestAuthor(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/projects/{project}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"default_branch": "main"}`)
	})
	mux.HandleFunc("GET /api/v4/projects/{project}/merge_requests/7", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("project") != "acme/sub/widgets" {
			t.Errorf("project = %q", r.PathValue("project"))
		}
		_, _ = io.WriteString(w, `{"iid": 7, "state": "opened", "author": {"id": 3, "username": "renovate"}}`)
	})
	mux.HandleFunc("GET /api/v4/users/3", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id": 3, "username": "renovate", "bot": true}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cache := &ForgeCache{Build: func(context.Context, *configfile.Connection, string) (forge.Client, error) {
		return gitlab.NewClient(srv.URL, "glpat-api", "", nil)
	}}
	login, bot, err := cache.PullRequestAuthor(t.Context(), gitlabConnection(t, ""), "acme/sub/widgets", 7)
	if err != nil || login != "renovate" || !bot {
		t.Fatalf("PullRequestAuthor = %q, %v, %v", login, bot, err)
	}
}

// emptyBranchAnswer is what the Forgejo client returns for a branch whose
// endpoint answers 200 and closes the answer with no body.
func emptyBranchAnswer(t *testing.T) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
	}))
	t.Cleanup(srv.Close)
	c, err := forgejo.NewGiteaClient(srv.URL, "gitea-api", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.BranchTip(t.Context(), "o", "r", "main")
	if !errors.Is(err, io.EOF) {
		t.Fatalf("BranchTip of an empty answer = %v, want io.EOF", err)
	}
	return err
}

// gitHubBranchAnswer is what the GitHub client returns for a branch whose
// endpoint answers as branch does.
func gitHubBranchAnswer(t *testing.T, branch http.HandlerFunc) error {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v3/app/installations/42/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"token":"ghs_test","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)
	})
	mux.HandleFunc("GET /api/v3/repos/o/r/branches/main", branch)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	app, err := github.NewApp("Iv1.abc", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		srv.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	c, err := github.NewClient(app, 42)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.BranchTip(t.Context(), "o", "r", "main")
	if err == nil {
		t.Fatal("BranchTip succeeded")
	}
	return err
}

// plainBehindHTTPS is what a Forgejo client's branch lookup fails with when
// its https URL reaches a plain HTTP listener.
func plainBehindHTTPS(t *testing.T) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	c, err := forgejo.NewGiteaClient(strings.Replace(srv.URL, "http://", "https://", 1), "gitea-api", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.BranchTip(t.Context(), "o", "r", "main")
	if !errors.Is(err, http.ErrSchemeMismatch) {
		t.Fatalf("BranchTip over https of a plain listener = %v, want http.ErrSchemeMismatch", err)
	}
	return err
}

// forgejoBranchAnswer is what a Gitea client's branch lookup fails with when
// the instance answers it with handler.
func forgejoBranchAnswer(t *testing.T, handler http.HandlerFunc) error {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := forgejo.NewGiteaClient(srv.URL, "gitea-api", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.BranchTip(t.Context(), "o", "r", "main")
	if err == nil {
		t.Fatal("BranchTip succeeded")
	}
	return err
}

// TestTransientForge: a forge that answers 5xx, 408 or 429, or does not
// answer, may answer a later try, as may a lookup of its host that timed
// out, and a forge that closed an answer with no body. A forge that refused
// the request, a certificate that does not verify, a host that does not
// resolve, an https URL that a plain HTTP listener answers, a redirect loop,
// a missing file,
// and GitHub's rate limit, which ForgeRateLimit waits out for as long as
// the limit says, are not transient.
func TestTransientForge(t *testing.T) {
	answer := func(status int) error {
		return fmt.Errorf("github: branch main of o/r: %w", &gh.ErrorResponse{Response: &http.Response{StatusCode: status}})
	}
	unanswered := func(err error) error {
		return fmt.Errorf("forgejo: branch main of o/r: %w", &url.Error{Op: "Get", URL: "https://forgejo.example", Err: err})
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "bad gateway", err: answer(http.StatusBadGateway), want: true},
		{name: "unavailable", err: fmt.Errorf("gitlab: branch main of o/r: %w", &gl.ErrorResponse{StatusCode: http.StatusServiceUnavailable}),
			want: true},
		{name: "request timeout", err: answer(http.StatusRequestTimeout), want: true},
		{name: "too many requests", err: answer(http.StatusTooManyRequests), want: true},
		{name: "connection refused", err: &url.Error{Op: "Get", URL: "https://api.github.com", Err: errors.New("connection refused")}, want: true},
		{name: "cut short", err: fmt.Errorf("github: read: %w", io.ErrUnexpectedEOF), want: true},
		{name: "empty answer", err: emptyBranchAnswer(t), want: true},
		// go-github's Do decodes nothing from a 200 with no body and
		// returns no error.
		{name: "empty GitHub answer", err: gitHubBranchAnswer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
		}), want: true},
		{name: "GitHub redirect off its origin", err: gitHubBranchAnswer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.example/repos/o/r/branches/main", http.StatusFound)
		})},
		{name: "GitHub redirect loop", err: gitHubBranchAnswer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		})},
		{name: "Forgejo redirect loop", err: forgejoBranchAnswer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		})},
		{name: "connection reset", err: unanswered(&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}), want: true},
		// An answer's body read after its headers fails with no *url.Error.
		{name: "connection reset in the body", err: fmt.Errorf("forgejo: README.md of o/r at main: %w",
			&net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}), want: true},
		{name: "dns timeout", err: unanswered(&net.DNSError{Err: "i/o timeout", Name: "forgejo.example", IsTimeout: true}), want: true},
		{name: "dns server failure", err: unanswered(&net.DNSError{Err: "server misbehaving", Name: "forgejo.example", IsTemporary: true}),
			want: true},
		{name: "unknown host", err: unanswered(&net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "no such host", Name: "forgejo.example", IsNotFound: true}})},
		{name: "unknown authority", err: unanswered(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}})},
		{name: "wrong host", err: unanswered(&tls.CertificateVerificationError{Err: x509.HostnameError{Certificate: &x509.Certificate{}, Host: "forgejo.example"}})},
		{name: "expired", err: unanswered(x509.CertificateInvalidError{Reason: x509.Expired})},
		{name: "bare unknown authority", err: unanswered(x509.UnknownAuthorityError{})},
		{name: "bare wrong host", err: unanswered(x509.HostnameError{Certificate: &x509.Certificate{}, Host: "forgejo.example"})},
		{name: "plain http behind https", err: plainBehindHTTPS(t)},
		{name: "not found", err: answer(http.StatusNotFound)},
		{name: "forbidden", err: answer(http.StatusForbidden)},
		{name: "no file", err: fmt.Errorf("github: .kritika.yaml: %w", fs.ErrNotExist)},
		{name: "rate limit", err: &gh.RateLimitError{Rate: gh.Rate{Reset: gh.Timestamp{Time: time.Now().Add(time.Minute)}},
			Response: &http.Response{StatusCode: http.StatusForbidden}}},
		{name: "other", err: errors.New("worker: no connection serves account")},
		{name: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transientForge(tc.err); got != tc.want {
				t.Fatalf("transientForge(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
