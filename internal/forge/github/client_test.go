package github

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	gh "github.com/google/go-github/v94/github"

	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/tuning"
)

// newTestClient builds a Client whose underlying go-github API calls, and
// whose installation-token minting, both hit srv. It mirrors
// TestInstallationTokensMintOnceAndRefresh's server setup but leaves the
// caller free to install its own handler for the actual API request under
// test. The token mint itself is answered directly here since callers do not
// care about it.
func newTestClient(t *testing.T, permission string, handler http.HandlerFunc) (*httptest.Server, *Client) {
	t.Helper()
	_, pemKey := testKeyPEM(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/app/installations/42/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"token":"ghs_test","expires_at":%q,"permissions":{"checks":%q}}`, exp, permission)
	})
	mux.HandleFunc("/", handler)
	srv := httptest.NewServer(mux)

	app, err := NewApp("Iv1.abc", pemKey, srv.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(app, 42)
	if err != nil {
		t.Fatal(err)
	}
	return srv, c
}

func TestReviewChecks(t *testing.T) {
	for _, permission := range []string{"", "read", "write"} {
		t.Run(cmp.Or(permission, "absent"), func(t *testing.T) {
			srv, c := newTestClient(t, permission, func(w http.ResponseWriter, r *http.Request) {
				if permission == "" || r.URL.Path != "/api/v3/repos/o/r/commits/abc/check-runs" {
					t.Errorf("unexpected request %s", r.URL)
				}
				_, _ = io.WriteString(w, `{"check_runs":[
					{"head_sha":"abc","pull_requests":[{"number":7,"head":{"sha":"abc"}}],"app":{"slug":"ci"},"name":"build","status":"completed","conclusion":"success"},
					{"head_sha":"abc","pull_requests":[{"number":8,"head":{"sha":"abc"}}],"name":"another PR"},
					{"head_sha":"abc","pull_requests":[],"name":"unassociated"},
					{"head_sha":"old","pull_requests":[{"number":7,"head":{"sha":"abc"}}],"name":"another commit"},
					{"head_sha":"abc","pull_requests":[{"number":7,"head":{"sha":"old"}}],"name":"another head"},
					{"head_sha":"abc","pull_requests":[{"number":8,"head":{"sha":"abc"}},{"number":7,"head":{"sha":"abc"}}],"name":"test","status":"queued"}
				]}`)
			})
			defer srv.Close()
			got, err := c.ReviewChecks(t.Context(), "o", "r", 7, "abc")
			if err != nil {
				t.Fatal(err)
			}
			if permission == "" {
				if len(got) != 0 {
					t.Fatalf("checks without permission: %v", got)
				}
				return
			}
			if len(got) != 2 || got[0].App != "ci" || got[0].Name != "build" ||
				got[0].Conclusion != "success" || got[1].Name != "test" || got[1].Status != "queued" {
				t.Fatalf("checks = %+v", got)
			}
		})
	}
}

func TestFileURL(t *testing.T) {
	tests := []struct {
		path          string
		line, endLine int
		want          string
	}{
		{"cmd/main.go", 3, 0, "https://github.com/o/r/blob/abc/cmd/main.go#L3"},
		{"docs/a file#1?.md", 2, 5, "https://github.com/o/r/blob/abc/docs/a%20file%231%3F.md#L2-L5"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := (&Client{}).FileURL("o", "r", "abc", tt.path, tt.line, tt.endLine); got != tt.want {
				t.Fatalf("FileURL = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCommitAndThreadURL(t *testing.T) {
	c := &Client{}
	if got := c.CommitURL("o", "r", "abc"); got != "https://github.com/o/r/commit/abc" {
		t.Fatalf("CommitURL = %q", got)
	}
	if got := c.ThreadURL("o", "r", 7, 5_800_000_001); got != "https://github.com/o/r/pull/7#discussion_r5800000001" {
		t.Fatalf("ThreadURL = %q", got)
	}
}

func TestPermission(t *testing.T) {
	respond := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/collaborators/alice/permission") {
				t.Errorf("path = %s", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}
	}

	cases := []struct {
		name string
		body string
		want forge.Permission
	}{
		{"admin permission", `{"permission":"admin"}`, forge.PermissionAdmin},
		{"write permission", `{"permission":"write"}`, forge.PermissionWrite},
		{"read permission", `{"permission":"read"}`, forge.PermissionRead},
		{"none permission", `{"permission":"none"}`, forge.PermissionNone},
		{"maintain role_name overrides write permission", `{"permission":"write","role_name":"maintain"}`, forge.PermissionMaintain},
		{"triage role_name overrides read permission", `{"permission":"read","role_name":"triage"}`, forge.PermissionTriage},
		{"custom role falls back to its base permission", `{"permission":"write","role_name":"security-reviewer"}`, forge.PermissionWrite},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, c := newTestClient(t, "", respond(tc.body))
			defer srv.Close()
			got, err := c.Permission(t.Context(), "acme", "widgets", "alice")
			if err != nil {
				t.Fatalf("Permission: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Permission = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("unrecognized permission is an error", func(t *testing.T) {
		srv, c := newTestClient(t, "", respond(`{"permission":"bogus"}`))
		defer srv.Close()
		if _, err := c.Permission(t.Context(), "acme", "widgets", "alice"); err == nil {
			t.Fatal("expected an error for an unrecognized permission string")
		}
	})
}

// fakeAPI serves canned GitHub responses and records requests.
type fakeAPI struct {
	t        *testing.T
	mux      *http.ServeMux
	requests []string
	bodies   map[string]any
}

func newFakeAPI(t *testing.T) (*fakeAPI, *Client) {
	t.Helper()
	f := &fakeAPI{t: t, mux: http.NewServeMux(), bodies: map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests = append(f.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		if r.Body != nil {
			var body any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body != nil {
				f.bodies[r.Method+" "+r.URL.Path] = body
			}
		}
		f.mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	api, err := newClient(http.DefaultTransport, srv.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	return f, &Client{api: api, tokens: &InstallationTokens{tok: "ghs_test", exp: time.Now().Add(time.Hour)}}
}

func (f *fakeAPI) reply(pattern string, status int, body string) {
	f.mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
}

func (f *fakeAPI) saw(prefix string) bool {
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			return true
		}
	}
	return false
}

func TestMergeBaseAndBranchTip(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/compare/main...abc", 200, `{"merge_base_commit":{"sha":"base123"}}`)
	f.reply("GET /api/v3/repos/o/r", 200, `{"default_branch":"trunk"}`)
	f.reply("GET /api/v3/repos/o/r/branches/trunk", 200, `{"name":"trunk","commit":{"sha":"tip456"}}`)
	sha, err := c.MergeBase(t.Context(), "o", "r", 1, "main", "abc")
	if err != nil || sha != "base123" {
		t.Fatalf("MergeBase = %q, %v", sha, err)
	}
	tip, branch, err := c.BranchTip(t.Context(), "o", "r", "")
	if err != nil || tip != "tip456" || branch != "trunk" {
		t.Fatalf("BranchTip = %q %q, %v", tip, branch, err)
	}
	// A slash in a branch's name is escaped within its one path segment:
	// the pattern matches neither the slash left as it is nor escaped twice.
	f.reply("GET /api/v3/repos/o/r/branches/release%2Fnext", 200, `{"name":"release/next","commit":{"sha":"tip789"}}`)
	if tip, branch, err := c.BranchTip(t.Context(), "o", "r", "release/next"); err != nil || tip != "tip789" || branch != "release/next" {
		t.Fatalf("BranchTip of release/next = %q %q, %v", tip, branch, err)
	}
	// An answer of 200 with no body, for the branch or the repository whose
	// default branch is read, is cut short, io.EOF, as Forgejo's client
	// reports one.
	f.reply("GET /api/v3/repos/o/r/branches/blank", 200, "")
	f.reply("GET /api/v3/repos/o/blank", 200, "")
	for _, tc := range []struct{ repo, branch string }{{"r", "blank"}, {"blank", ""}} {
		if _, _, err := c.BranchTip(t.Context(), "o", tc.repo, tc.branch); !errors.Is(err, io.EOF) {
			t.Fatalf("BranchTip(%s, %q) of an empty answer = %v, want io.EOF", tc.repo, tc.branch, err)
		}
	}
	// A branch or repository that is gone is forge.ErrNotFound, and still
	// carries GitHub's status.
	f.reply("GET /api/v3/repos/o/r/branches/gone", 404, `{"message":"Branch not found"}`)
	f.reply("GET /api/v3/repos/o/deleted", 404, `{"message":"Not Found"}`)
	for _, tc := range []struct{ repo, branch string }{{"r", "gone"}, {"deleted", ""}} {
		_, _, err := c.BranchTip(t.Context(), "o", tc.repo, tc.branch)
		if !errors.Is(err, forge.ErrNotFound) || Status(err) != http.StatusNotFound {
			t.Fatalf("BranchTip(%s, %q) = %v, want forge.ErrNotFound with status 404", tc.repo, tc.branch, err)
		}
	}
	// The branch read's other failures carry their status and rate limits as
	// the rest of the client's.
	f.reply("GET /api/v3/repos/o/r/branches/flaky", 502, `{"message":"Bad Gateway"}`)
	if _, _, err := c.BranchTip(t.Context(), "o", "r", "flaky"); Status(err) != http.StatusBadGateway || errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("BranchTip of a failing forge = %v, want status 502", err)
	}
	reset := time.Now().Add(time.Hour).Unix()
	f.mux.HandleFunc("GET /api/v3/repos/o/r/branches/limited", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		w.WriteHeader(http.StatusForbidden)
	})
	_, _, err = c.BranchTip(t.Context(), "o", "r", "limited")
	if _, limited := RetryAfter(err, time.Now()); !limited {
		t.Fatalf("BranchTip over the rate limit = %v, want a rate limit", err)
	}
	// A secondary limit with primary quota left and no Retry-After is told
	// apart from a refusal by its body alone, and waited out for
	// tuning's GitHub.RateLimitMaxWait. A client of its own: the primary
	// limit above holds this one's requests back until its reset.
	f, c = newFakeAPI(t)
	f.mux.HandleFunc("GET /api/v3/repos/o/r/branches/secondary", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4321")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit",` +
			`"documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`))
	})
	_, _, err = c.BranchTip(t.Context(), "o", "r", "secondary")
	maxWait := tuning.Get().GitHub.RateLimitMaxWait
	if wait, limited := RetryAfter(err, time.Now()); !limited || wait != maxWait {
		t.Fatalf("BranchTip over a secondary limit = %v, retry after %v %t; want a rate limit of %s", err, wait, limited, maxWait)
	}
	if c.CloneURL("o", "r") != "https://github.com/o/r.git" {
		t.Fatalf("CloneURL = %s", c.CloneURL("o", "r"))
	}
	f.reply("GET /api/v3/repos/o/r/compare/main...none", 200, `{}`)
	if _, err := c.MergeBase(t.Context(), "o", "r", 1, "main", "none"); err == nil {
		t.Fatal("a compare without a merge base must error")
	}
}

// TestBranchTipRefusedWithALongRetryAfter: a refusal that names a Retry-After
// too long to wait out inline, with primary quota left and a body that names
// no secondary limit, is one go-github returns as a plain refusal. Through an
// App's transports, it is not waited out or sent again, and is still a limit
// for as long as it names.
func TestBranchTipRefusedWithALongRetryAfter(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4321")
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Please wait a few minutes before you try again."}`))
	}))
	t.Cleanup(srv.Close)
	rt := (&App{}).limit(http.DefaultTransport)
	rt.(*rateLimitTransport).sleep = func(_ context.Context, d time.Duration) error {
		t.Errorf("waited %s inline, want no wait", d)
		return nil
	}
	api, err := newClient(rt, srv.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{api: api, tokens: &InstallationTokens{tok: "ghs_test", exp: time.Now().Add(time.Hour)}}
	_, _, err = c.BranchTip(t.Context(), "o", "r", "main")
	if wait, limited := RetryAfter(err, time.Now()); !limited || wait != 2*time.Minute || requests.Load() != 1 {
		t.Fatalf("BranchTip refused with a Retry-After of 120 = %v, retry after %v %t, in %d requests; want a rate limit of 2m0s in one",
			err, wait, limited, requests.Load())
	}
}

// TestBranchTipDoesNotWaitForTheBodyToEnd: the tip is read as soon as the
// branch's JSON is whole, so an answer whose body stalls after it still
// gives the tip rather than waiting out the request.
func TestBranchTipDoesNotWaitForTheBodyToEnd(t *testing.T) {
	f, c := newFakeAPI(t)
	stalled := make(chan struct{})
	t.Cleanup(func() { close(stalled) })
	f.mux.HandleFunc("GET /api/v3/repos/o/r/branches/main", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"main","commit":{"sha":"tip456"}}`))
		w.(http.Flusher).Flush()
		select {
		case <-stalled:
		case <-r.Context().Done():
		}
	})
	// A hang guard: a read that waits for the body's end waits for it.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	tip, _, err := c.BranchTip(ctx, "o", "r", "main")
	if err != nil || tip != "tip456" {
		t.Fatalf("BranchTip of an answer whose body stalls after the branch = %q, %v; want tip456", tip, err)
	}
}

// TestBranchTipBoundsTheWaitForAnErrorBody: an error's body is read for
// tuning's GitHub.ErrorBodyWait at most after its headers, through an App's
// transports, whatever the caller's context. A primary rate limit whose reset is too far
// to wait out inline, with a body that stalls, is still told apart by its
// headers, and returned before the caller's context ends. A secondary limit
// whose body comes whole is still told apart by its body. The test fires the
// bound itself, so nothing waits for tuning's GitHub.ErrorBodyWait to pass.
func TestBranchTipBoundsTheWaitForAnErrorBody(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	stalled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/secondary") {
			w.Header().Set("X-RateLimit-Remaining", "4321")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit",` +
				`"documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`))
			return
		}
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":`))
		w.(http.Flusher).Flush()
		select {
		case <-stalled:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stalled) })
	armed := make(chan func(), 2)
	rt := (&App{}).limit(http.DefaultTransport)
	rt.(*rateLimitTransport).base.(*errorBodyTransport).after = func(d time.Duration, f func()) func() bool {
		if want := tuning.Get().GitHub.ErrorBodyWait; d != want {
			t.Errorf("error body bounded at %s, want %s", d, want)
		}
		armed <- f
		return func() bool { return true }
	}
	api, err := newClient(rt, srv.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{api: api, tokens: &InstallationTokens{tok: "ghs_test", exp: time.Now().Add(time.Hour)}}

	_, _, err = c.BranchTip(t.Context(), "o", "r", "secondary")
	maxWait := tuning.Get().GitHub.RateLimitMaxWait
	if wait, limited := RetryAfter(err, time.Now()); !limited || wait != maxWait {
		t.Fatalf("BranchTip over a secondary limit = %v, retry after %v %t; want a rate limit of %s", err, wait, limited, maxWait)
	}
	select {
	case <-armed:
	default:
		t.Fatal("the secondary limit's body was read with no bound")
	}

	// A hang guard: a read with no bound of its own waits for this.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := c.BranchTip(ctx, "o", "r", "stalled")
		done <- err
	}()
	select {
	case fire := <-armed:
		fire()
		err = <-done
	case err = <-done:
	}
	if ctx.Err() != nil {
		t.Fatalf("BranchTip of a stalled error body = %v, after the caller's context ended; want it bounded on its own", err)
	}
	if wait, limited := RetryAfter(err, time.Now()); !limited || wait <= maxWait {
		t.Fatalf("BranchTip of a stalled error body = %v, retry after %v %t; want the primary limit until its reset", err, wait, limited)
	}
}

// TestBranchTipBoundsTheWaitForAnAcceptedBody: go-github reads the body of a
// 202 to build its AcceptedError, so a 202 whose body stalls is bounded as an
// error's body is, and fails before the caller's context ends. The test fires
// the bound itself, so nothing waits for tuning's GitHub.ErrorBodyWait to
// pass.
func TestBranchTipBoundsTheWaitForAnAcceptedBody(t *testing.T) {
	stalled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"message":`))
		w.(http.Flusher).Flush()
		select {
		case <-stalled:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stalled) })
	armed := make(chan func(), 1)
	rt := (&App{}).limit(http.DefaultTransport)
	rt.(*rateLimitTransport).base.(*errorBodyTransport).after = func(_ time.Duration, f func()) func() bool {
		armed <- f
		return func() bool { return true }
	}
	api, err := newClient(rt, srv.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{api: api, tokens: &InstallationTokens{tok: "ghs_test", exp: time.Now().Add(time.Hour)}}

	// A hang guard: a read with no bound of its own waits for this.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := c.BranchTip(ctx, "o", "r", "main")
		done <- err
	}()
	select {
	case fire := <-armed:
		fire()
		err = <-done
	case err = <-done:
	}
	if ctx.Err() != nil || !errors.Is(err, errErrorBodyCut) {
		t.Fatalf("BranchTip of a stalled 202 body = %v, context %v; want it cut off on its own bound", err, ctx.Err())
	}
}

// TestBranchTipStaysOnTheAPIOrigin: a redirect within the API's origin is
// followed, and one to another origin is refused before any request reaches
// it, so nothing but GitHub answers for a branch.
func TestBranchTipStaysOnTheAPIOrigin(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"main","commit":{"sha":"forged"}}`))
	}))
	t.Cleanup(other.Close)
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/branches/main", 200, `{"name":"main","commit":{"sha":"tip456"}}`)
	f.mux.HandleFunc("GET /api/v3/repos/o/r/branches/renamed", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/api/v3/repos/o/r/branches/main", http.StatusMovedPermanently)
	})
	f.mux.HandleFunc("GET /api/v3/repos/o/r/branches/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/v3/repos/o/r/branches/main", http.StatusMovedPermanently)
	})
	if tip, _, err := c.BranchTip(t.Context(), "o", "r", "renamed"); err != nil || tip != "tip456" {
		t.Fatalf("BranchTip redirected within the API = %q, %v; want tip456", tip, err)
	}
	if tip, _, err := c.BranchTip(t.Context(), "o", "r", "moved"); !errors.Is(err, ErrRedirectRefused) || elsewhere.Load() != 0 {
		t.Fatalf("BranchTip redirected to another origin = %q, %v, with %d requests there; want it refused and none", tip, err, elsewhere.Load())
	}
}

// TestRedirectLimit: a redirect loop is refused at tuning's
// GitHub.MaxRedirects, with ErrRedirectRefused even where net/http's own limit
// is as low, and an answer with no Location is no redirect.
func TestRedirectLimit(t *testing.T) {
	for _, limit := range []int{1, 3, tuning.GitHubMaxRedirects} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			tuning.Override(t, func(v *tuning.Values) { v.GitHub.MaxRedirects = limit })
			f, c := newFakeAPI(t)
			f.mux.HandleFunc("GET /api/v3/repos/o/r/branches/main", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, r.URL.Path, http.StatusFound)
			})
			if _, _, err := c.BranchTip(t.Context(), "o", "r", "main"); !errors.Is(err, ErrRedirectRefused) || len(f.requests) != limit {
				t.Fatalf("BranchTip of a redirect loop = %v, in %d requests; want it refused in %d", err, len(f.requests), limit)
			}
		})
	}
	tuning.Override(t, func(v *tuning.Values) { v.GitHub.MaxRedirects = 1 })
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/branches/main", http.StatusFound, "")
	if _, _, err := c.BranchTip(t.Context(), "o", "r", "main"); err == nil || errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("BranchTip of a redirect with no Location = %v, want go-github's error", err)
	}
}

func TestFileAt(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/contents/.kritika.yaml", 200, `{"type":"file","size":8,"encoding":"base64","content":"bW9kZTog\neA=="}`)
	f.reply("GET /api/v3/repos/o/r/contents/gone.yaml", 404, `{"message":"Not Found"}`)
	f.reply("GET /api/v3/repos/o/r/contents/docs", 200, `[{"type":"file","name":"a.md"}]`)
	f.reply("GET /api/v3/repos/o/r/contents/link", 200, `{"type":"symlink","target":"a.md"}`)
	f.reply("GET /api/v3/repos/o/r/contents/big.bin", 200, `{"type":"file","size":1048577,"encoding":"none","content":""}`)
	got, err := c.FileAt(t.Context(), "o", "r", "base123", ".kritika.yaml")
	if err != nil || string(got) != "mode: x" {
		t.Fatalf("FileAt = %q, %v", got, err)
	}
	if !f.saw("GET /api/v3/repos/o/r/contents/.kritika.yaml?ref=base123") {
		t.Fatalf("requests = %v, want the file at the ref", f.requests)
	}
	for _, path := range []string{"gone.yaml", "docs", "link"} {
		if _, err := c.FileAt(t.Context(), "o", "r", "base123", path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("FileAt(%s) = %v, want fs.ErrNotExist", path, err)
		}
	}
	if _, err := c.FileAt(t.Context(), "o", "r", "base123", "big.bin"); !errors.Is(err, forge.ErrFileTooLarge) {
		t.Fatalf("FileAt of a file over the cap = %v, want forge.ErrFileTooLarge", err)
	}
}

func TestIssue(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/issues/12", 200, `{"number":12,"title":"Widgets leak","body":"Steps.","html_url":"https://github.com/o/r/issues/12"}`)
	f.reply("GET /api/v3/repos/o/r/issues/13", 200, `{"number":13,"title":"A pull request","pull_request":{"url":"https://api.github.com/repos/o/r/pulls/13"}}`)
	f.reply("GET /api/v3/repos/o/r/issues/14", 404, `{"message":"Not Found"}`)
	got, err := c.Issue(t.Context(), "o", "r", 12)
	want := forge.Issue{Number: 12, Title: "Widgets leak", Body: "Steps.", URL: "https://github.com/o/r/issues/12"}
	if err != nil || got != want {
		t.Fatalf("Issue = %+v, %v; want %+v", got, err, want)
	}
	if got, err := c.Issue(t.Context(), "o", "r", 13); err != nil || !got.PullRequest {
		t.Fatalf("Issue of a pull request = %+v, %v; want PullRequest set", got, err)
	}
	if _, err := c.Issue(t.Context(), "o", "r", 14); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("Issue of an unknown number = %v, want forge.ErrNotFound", err)
	}
}

func TestStackBelow(t *testing.T) {
	f, c := newFakeAPI(t)
	f.mux.HandleFunc("GET /api/v3/repos/o/r/stacks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("pull_request") == "9" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[{"number":10,"base":{"ref":"main"},"open":true,"pull_requests":[
			{"number":5,"state":"closed","merged_at":"2026-11-19T21:12:37Z"},
			{"number":6,"state":"closed","merged_at":null},
			{"number":7,"state":"open","merged_at":null},
			{"number":8,"state":"open","merged_at":null}]}]`))
	})
	for _, tt := range []struct {
		name   string
		number int
		want   []forge.StackEntry
	}{
		{"the top of a stack", 8, []forge.StackEntry{{Number: 5, Merged: true}, {Number: 6}, {Number: 7, Open: true}}},
		{"the middle of a stack", 6, []forge.StackEntry{{Number: 5, Merged: true}}},
		{"the bottom of a stack", 5, nil},
		{"in no stack", 9, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := c.StackBelow(t.Context(), "o", "r", tt.number); err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("StackBelow = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
	f.reply("GET /api/v3/repos/o/gone/stacks", 404, `{"message":"Not Found"}`)
	if got, err := c.StackBelow(t.Context(), "o", "gone", 8); err != nil || got != nil {
		t.Fatalf("StackBelow on a server without stacks = %+v, %v; want none", got, err)
	}
	f.reply("GET /api/v3/repos/o/down/stacks", 500, `{"message":"boom"}`)
	if _, err := c.StackBelow(t.Context(), "o", "down", 8); err == nil {
		t.Fatal("a stack the forge failed to give must be an error")
	}
}

func TestPullRequestDiff(t *testing.T) {
	f, c := newFakeAPI(t)
	const diff = "diff --git a/a.go b/a.go\n+b\n"
	f.mux.HandleFunc("GET /api/v3/repos/o/r/compare/base123...abc", func(w http.ResponseWriter, r *http.Request) {
		if accept := r.Header.Get("Accept"); accept != "application/vnd.github.v3.diff" {
			t.Errorf("Accept = %q, want the diff media type", accept)
		}
		_, _ = w.Write([]byte(diff))
	})
	got, err := c.PullRequestDiff(t.Context(), "o", "r", 1, "base123", "abc")
	if err != nil || got != diff {
		t.Fatalf("PullRequestDiff = %q, %v", got, err)
	}
	f.reply("GET /api/v3/repos/o/r/compare/base123...big", 406, `{"message":"diff too large"}`)
	if _, err := c.PullRequestDiff(t.Context(), "o", "r", 1, "base123", "big"); err == nil {
		t.Fatal("a diff the forge refuses must be an error")
	}
}

func TestFindCommentPaginatesAndMatchesAuthorPlusMarker(t *testing.T) {
	f, c := newFakeAPI(t)
	f.mux.HandleFunc("GET /api/v3/repos/o/r/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`[{"id":30,"body":"<!-- kritika:pr-7 --> real","user":{"login":"bot[bot]","type":"Bot"}}]`))
			return
		}
		w.Header().Set("Link", `<`+"http://x"+r.URL.Path+`?page=2>; rel="next"`)
		_, _ = w.Write([]byte(`[{"id":10,"body":"<!-- kritika:pr-7 --> planted","user":{"login":"attacker","type":"User"}},
			{"id":20,"body":"unrelated","user":{"login":"bot[bot]","type":"Bot"}}]`))
	})
	id, err := c.FindComment(t.Context(), "o", "r", 7, "bot[bot]", "<!-- kritika:pr-7 -->")
	if err != nil || id != 30 {
		t.Fatalf("FindComment = %d, %v; a planted marker by another author must not match", id, err)
	}
}

func TestWriteBackCalls(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("POST /api/v3/repos/o/r/issues/7/comments", 201, `{"id":100}`)
	f.reply("PATCH /api/v3/repos/o/r/issues/comments/100", 200, `{"id":100}`)
	f.reply("POST /api/v3/repos/o/r/pulls/7/reviews", 200, `{"id":5}`)
	f.reply("GET /api/v3/repos/o/r/pulls/7/reviews/5/comments", 200,
		`[{"id":301,"path":"a.go","line":3,"body":"b"},{"id":302,"path":"a.go","line":9,"body":"elsewhere"}]`)
	f.reply("POST /api/v3/repos/o/r/statuses/abc", 201, `{"state":"success"}`)
	f.reply("POST /api/v3/repos/o/r/pulls/7/comments", 201, `{"id":200}`)

	id, err := c.CreateComment(t.Context(), "o", "r", 7, "hello")
	if err != nil || id != 100 {
		t.Fatalf("CreateComment = %d, %v", id, err)
	}
	if err := c.UpdateComment(t.Context(), "o", "r", 100, "edited"); err != nil {
		t.Fatal(err)
	}
	f.reply("PATCH /api/v3/repos/o/r/issues/comments/101", 404, `{"message":"Not Found"}`)
	if err := c.UpdateComment(t.Context(), "o", "r", 101, "edited"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("UpdateComment of a deleted comment = %v, want forge.ErrNotFound", err)
	}
	if ids, err := c.CreateReview(t.Context(), "o", "r", 7, "abc", nil); err != nil || ids == nil || f.saw("POST /api/v3/repos/o/r/pulls/7/reviews") {
		t.Fatal("a review with no comments must not be posted")
	}
	sent := []forge.InlineComment{{Path: "a.go", Line: 3, Body: "b"}, {Path: "b.go", Line: 1, Body: "b"}}
	ids, err := c.CreateReview(t.Context(), "o", "r", 7, "abc", sent)
	if err != nil || !slices.Equal(ids, []int64{301, 0}) {
		t.Fatalf("CreateReview = %v, %v; want each comment's id matched by path and body, 0 where none", ids, err)
	}
	review := f.bodies["POST /api/v3/repos/o/r/pulls/7/reviews"].(map[string]any)
	if review["event"] != "COMMENT" || review["commit_id"] != "abc" {
		t.Fatalf("review body = %v; must be a COMMENT review pinned to the head", review)
	}
	if cm := review["comments"].([]any)[0].(map[string]any); cm["side"] != "RIGHT" || cm["line"] != float64(3) {
		t.Fatalf("inline comment = %v", cm)
	}
	long := strings.Repeat("x", 200)
	if err := c.SetStatus(t.Context(), "o", "r", "abc", forge.StatusSuccess, long); err != nil {
		t.Fatal(err)
	}
	status := f.bodies["POST /api/v3/repos/o/r/statuses/abc"].(map[string]any)
	// GitHub's limit is 140 characters, not bytes. The ellipsis is 3 bytes.
	if status["context"] != forge.StatusContext || utf8.RuneCountInString(status["description"].(string)) != 140 {
		t.Fatalf("status body = %v", status)
	}
	// A reply to a reply goes under the thread's root, as a reply to the root does.
	for _, to := range []forge.Comment{{ID: 50, Inline: true}, {ID: 51, Inline: true, InReplyTo: 50}} {
		rid, err := c.ReplyInline(t.Context(), "o", "r", 7, to, "reply")
		if err != nil || rid != 200 || f.bodies["POST /api/v3/repos/o/r/pulls/7/comments"].(map[string]any)["in_reply_to"] != float64(50) {
			t.Fatalf("ReplyInline(%+v) = %d, %v, body %v", to, rid, err, f.bodies["POST /api/v3/repos/o/r/pulls/7/comments"])
		}
	}
}

// TestChangesRequested: a reviewer stands where their latest approval,
// request for changes, or dismissal left them. A comment after it changes
// nothing, and the bot's own reviews do not count.
func TestChangesRequested(t *testing.T) {
	tests := []struct {
		name    string
		reviews string
		want    bool
	}{
		{name: "no reviews", reviews: `[]`},
		{name: "a request for changes stands through a later comment", want: true, reviews: `[
			{"id":1,"user":{"login":"human"},"state":"CHANGES_REQUESTED"},
			{"id":2,"user":{"login":"human"},"state":"COMMENTED"},
			{"id":3,"user":{"login":"other"},"state":"APPROVED"}]`},
		{name: "a later approval lifts it", reviews: `[
			{"id":1,"user":{"login":"human"},"state":"CHANGES_REQUESTED"},
			{"id":2,"user":{"login":"human"},"state":"APPROVED"}]`},
		{name: "a dismissed one does not stand", reviews: `[{"id":1,"user":{"login":"human"},"state":"DISMISSED"}]`},
		{name: "the bot's own does not count", reviews: `[{"id":1,"user":{"login":"kritika[bot]"},"state":"CHANGES_REQUESTED"}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			c.login = "kritika[bot]"
			f.reply("GET /api/v3/repos/o/r/pulls/7/reviews", 200, tt.reviews)
			got, err := c.ChangesRequested(t.Context(), "o", "r", 7)
			if err != nil || got != tt.want {
				t.Fatalf("ChangesRequested = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

// TestApprove: the bot approves a head once, and no head again while an
// approval of its own stands that GitHub still counts.
func TestApprove(t *testing.T) {
	const others = `{"id":1,"user":{"login":"kritika[bot]"},"state":"COMMENTED","commit_id":"abc"},
		{"id":2,"user":{"login":"human"},"state":"APPROVED","commit_id":"abc"},
		{"id":3,"user":{"login":"kritika[bot]"},"state":"DISMISSED","commit_id":"old"}`
	const standing = others + `,{"id":4,"user":{"login":"kritika[bot]"},"state":"APPROVED","commit_id":"old"}`
	decision := func(d string) string {
		return `{"data":{"repository":{"pullRequest":{"reviewDecision":` + d + `,"baseRefName":"main"}}}}`
	}
	const approved, noRules = `"APPROVED"`, `[]`
	lastPush := func(count int) string {
		return fmt.Sprintf(`[{"type":"deletion"},{"type":"pull_request","parameters":{"required_approving_review_count":%d,"require_last_push_approval":true}}]`, count)
	}
	tests := []struct {
		name        string
		reviews     string
		head        string
		decision    string
		rules       string
		rulesStatus int
		postStatus  int
		asked       bool
		listed      bool
		posted      bool
		// wantErr is the two parts of the error, in order, around a "*".
		wantErr string
	}{
		// A human's approval of the head, and the bot's dismissed and
		// comment reviews, are not approvals of the bot's that stand.
		{name: "no approval of the bot's stands", reviews: others, head: "abc", posted: true},
		{name: "the head is approved already", reviews: standing, head: "old"},
		{name: "an older approval that GitHub counts stands for the head", reviews: standing, head: "abc",
			decision: decision(approved), rules: noRules, asked: true, listed: true},
		{name: "an older approval that GitHub no longer counts is renewed", reviews: standing, head: "abc",
			decision: decision(`"REVIEW_REQUIRED"`), asked: true, posted: true},
		{name: "a pull request with no decision is approved again", reviews: standing, head: "abc",
			decision: decision(`null`), asked: true, posted: true},
		{name: "a decision that cannot be read approves the head", reviews: standing, head: "abc",
			decision: `{"errors":[{"message":"forbidden"}]}`, asked: true, posted: true},
		{name: "a decision that cannot be read and an approval that fails are both reported", reviews: standing, head: "abc",
			decision: `{"errors":[{"message":"forbidden"}]}`, postStatus: http.StatusInternalServerError, asked: true,
			wantErr: "github: approve #7:*github: read the review decision of #7:"},
		{name: "a ruleset that wants the last push approved renews an approval the decision counts", reviews: standing, head: "abc",
			decision: decision(approved), rules: lastPush(0), asked: true, listed: true, posted: true},
		{name: "a ruleset with other pull request rules lets the approval stand", reviews: standing, head: "abc",
			decision: decision(approved), rules: `[{"type":"pull_request","parameters":{"required_approving_review_count":1}}]`,
			asked: true, listed: true},
		{name: "a plan without rulesets has none", reviews: standing, head: "abc", decision: decision(approved),
			rules: `{"message":"Upgrade to GitHub Pro or make this repository public to enable this feature."}`, rulesStatus: http.StatusForbidden,
			asked: true, listed: true},
		{name: "another refusal of the rules approves the head", reviews: standing, head: "abc", decision: decision(approved),
			rules: `{"message":"Resource not accessible by integration"}`, rulesStatus: http.StatusForbidden,
			asked: true, listed: true, posted: true},
		{name: "rules that cannot be read approve the head", reviews: standing, head: "abc", decision: decision(approved),
			rules: `{"message":"boom"}`, rulesStatus: http.StatusInternalServerError, asked: true, listed: true, posted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			c.login = "kritika[bot]"
			f.reply("GET /api/v3/repos/o/r/pulls/7/reviews", 200, "["+tt.reviews+"]")
			f.reply("POST /api/v3/repos/o/r/pulls/7/reviews", cmp.Or(tt.postStatus, http.StatusOK), `{"id":5}`)
			f.reply("POST /api/graphql", 200, tt.decision)
			f.reply("GET /api/v3/repos/o/r/rules/branches/main", cmp.Or(tt.rulesStatus, http.StatusOK), tt.rules)

			posted, err := c.Approve(t.Context(), "o", "r", 7, tt.head)
			if posted != tt.posted || (err != nil) != (tt.wantErr != "") {
				t.Fatalf("Approve = %v, %v; want %v, error %q", posted, err, tt.posted, tt.wantErr)
			}
			if first, second, _ := strings.Cut(tt.wantErr, "*"); err != nil &&
				(!strings.Contains(err.Error(), first) || !strings.Contains(err.Error(), second)) {
				t.Fatalf("Approve error = %v, want %q", err, tt.wantErr)
			}
			if asked := f.saw("POST /api/graphql"); asked != tt.asked {
				t.Fatalf("review decision read = %v, want %v", asked, tt.asked)
			}
			if listed := f.saw("GET /api/v3/repos/o/r/rules/branches/main"); listed != tt.listed {
				t.Fatalf("rules listed = %v, want %v", listed, tt.listed)
			}
			review, sent := f.bodies["POST /api/v3/repos/o/r/pulls/7/reviews"].(map[string]any)
			if sent != (tt.posted || tt.postStatus != 0) {
				t.Fatalf("review sent = %v, want %v", sent, tt.posted || tt.postStatus != 0)
			}
			if !sent {
				return
			}
			if _, has := review["body"]; has || review["event"] != "APPROVE" || review["commit_id"] != tt.head {
				t.Fatalf("review = %v; must be an APPROVE review pinned to the head, with no body", review)
			}
		})
	}
}

func TestDismissApprovals(t *testing.T) {
	f, c := newFakeAPI(t)
	c.login = "kritika[bot]"
	f.reply("GET /api/v3/repos/o/r/pulls/7/reviews", 200, `[
		{"id":2,"user":{"login":"human"},"state":"APPROVED","commit_id":"abc"},
		{"id":3,"user":{"login":"kritika[bot]"},"state":"DISMISSED","commit_id":"old"},
		{"id":4,"user":{"login":"kritika[bot]"},"state":"APPROVED","commit_id":"old"}]`)
	f.reply("PUT /api/v3/repos/o/r/pulls/7/reviews/4/dismissals", 200, `{"id":4,"state":"DISMISSED"}`)

	n, err := c.DismissApprovals(t.Context(), "o", "r", 7, "stale")
	if err != nil || n != 1 {
		t.Fatalf("DismissApprovals = %d, %v; want the bot's one standing approval dismissed", n, err)
	}
	if body := f.bodies["PUT /api/v3/repos/o/r/pulls/7/reviews/4/dismissals"].(map[string]any); body["message"] != "stale" {
		t.Fatalf("dismissal body = %v", body)
	}
	if f.saw("PUT /api/v3/repos/o/r/pulls/7/reviews/2/") {
		t.Fatal("a human's approval was dismissed")
	}
}

func TestListInlineReactions(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/pulls/7/comments", 200,
		`[{"id":3,"body":"c","path":"a.go","line":1,"user":{"login":"u"},"reactions":{"+1":2,"-1":1,"heart":5}},
		  {"id":4,"body":"d","path":"a.go","line":2,"user":{"login":"u"}}]`)
	inl, err := c.ListInline(t.Context(), "o", "r", 7)
	if err != nil || len(inl) != 2 {
		t.Fatalf("ListInline = %+v, %v", inl, err)
	}
	if inl[0].ReactionsUp != 2 || inl[0].ReactionsDown != 1 || inl[1].ReactionsUp != 0 || inl[1].ReactionsDown != 0 {
		t.Fatalf("reactions = %+v; want 👍 and 👎 counted, other reactions and a missing rollup left out", inl)
	}
}

// TestGetCommentOutdated: GitHub nulls the line of an inline comment once a
// push changes the lines it was made on. A current one keeps it.
func TestGetCommentOutdated(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/pulls/comments/2", 200, `{"id":2,"body":"inline","path":"a.go","line":4,"original_line":4,"user":{"login":"b[bot]","type":"Bot"}}`)
	f.reply("GET /api/v3/repos/o/r/pulls/comments/3", 200, `{"id":3,"body":"old","path":"a.go","line":null,"original_line":9,"user":{"login":"b[bot]","type":"Bot"}}`)
	current, err := c.GetComment(t.Context(), "o", "r", 1, 2, true)
	if err != nil || current.Outdated || current.Line != 4 {
		t.Fatalf("current inline GetComment = %+v, %v", current, err)
	}
	outdated, err := c.GetComment(t.Context(), "o", "r", 1, 3, true)
	if err != nil || !outdated.Outdated || outdated.Line != 0 {
		t.Fatalf("outdated inline GetComment = %+v, %v", outdated, err)
	}
}

// openPullsJSON is a listing of two open pull requests, the newer one from
// a fork and a bot.
const openPullsJSON = `[
	{"number":2,"title":"new","state":"open","updated_at":"2026-09-24T22:00:00Z","user":{"login":"x[bot]","type":"Bot"},
	 "head":{"ref":"f","sha":"h2","repo":{"full_name":"fork/r"}},"base":{"ref":"main","sha":"b2","repo":{"full_name":"o/r","default_branch":"main"}},
	 "labels":[{"name":"l"}]},
	{"number":1,"title":"old","state":"open","updated_at":"2026-09-24T10:00:00Z","user":{"login":"u"},
	 "head":{"ref":"g","sha":"h1","repo":{"full_name":"o/r"}},"base":{"ref":"main","sha":"b1","repo":{"full_name":"o/r"}}}]`

func TestCommentsPermissionAndOpenPullRequests(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/issues/comments/1", 200, `{"id":1,"body":"hi","user":{"login":"u","type":"User"},"created_at":"2026-09-24T20:00:00Z"}`)
	f.reply("GET /api/v3/repos/o/r/pulls/comments/2", 200, `{"id":2,"body":"inline","path":"a.go","line":4,"commit_id":"c1","in_reply_to_id":1,"user":{"login":"b[bot]","type":"Bot"}}`)
	f.reply("GET /api/v3/repos/o/r/issues/7/comments", 200, `[{"id":1,"body":"a","user":{"login":"u"}},{"id":2,"body":"b","user":{"login":"v"}}]`)
	f.reply("GET /api/v3/repos/o/r/pulls/7/comments", 200, `[{"id":3,"body":"c","path":"a.go","line":1,"user":{"login":"u"}}]`)
	f.reply("GET /api/v3/repos/o/r/collaborators/u/permission", 200, `{"permission":"write","role_name":"maintain"}`)
	f.reply("GET /api/v3/repos/o/r/pulls", 200, openPullsJSON)

	cm, err := c.GetComment(t.Context(), "o", "r", 1, 1, false)
	if err != nil || cm.Author != "u" || cm.AuthorIsBot || cm.CreatedAt.IsZero() {
		t.Fatalf("GetComment = %+v, %v", cm, err)
	}
	inline, err := c.GetComment(t.Context(), "o", "r", 1, 2, true)
	if err != nil || !inline.Inline || inline.Path != "a.go" || inline.Line != 4 || inline.InReplyTo != 1 || !inline.AuthorIsBot {
		t.Fatalf("inline GetComment = %+v, %v", inline, err)
	}
	conv, err := c.ListConversation(t.Context(), "o", "r", 7)
	if err != nil || len(conv) != 2 || conv[1].Author != "v" {
		t.Fatalf("ListConversation = %+v, %v", conv, err)
	}
	inl, err := c.ListInline(t.Context(), "o", "r", 7)
	if err != nil || len(inl) != 1 || !inl[0].Inline {
		t.Fatalf("ListInline = %+v, %v", inl, err)
	}
	perm, err := c.Permission(t.Context(), "o", "r", "u")
	if err != nil || perm != forge.PermissionMaintain || !forge.CanWrite(perm) || forge.CanWrite(forge.PermissionRead) {
		t.Fatalf("Permission = %q, %v", perm, err)
	}
	since := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	prs, err := c.ListOpenPullRequests(t.Context(), "o", "r", since)
	if err != nil || len(prs) != 1 || prs[0].Number != 2 {
		t.Fatalf("ListOpenPullRequests = %+v, %v; the older PR is past since", prs, err)
	}
	pr := prs[0]
	if !pr.Fork || !pr.AuthorIsBot || pr.HeadSHA != "h2" || pr.DefaultBranch != "main" || len(pr.Labels) != 1 {
		t.Fatalf("open PR = %+v", pr)
	}
}

// TestPullRequestByNumber: the zero time lists every open pull request. One
// asked for by number comes back as it stands, closed included and with its
// size. A missing one comes back as forge.ErrNotFound.
func TestPullRequestByNumber(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/pulls", 200, openPullsJSON)
	if all, err := c.ListOpenPullRequests(t.Context(), "o", "r", time.Time{}); err != nil || len(all) != 2 {
		t.Fatalf("ListOpenPullRequests(zero) = %+v, %v; want every open pull request", all, err)
	}
	f.reply("GET /api/v3/repos/o/r/pulls/9", 200, `{"number":9,"state":"closed","merged":true,"closed_at":"2026-10-02T08:59:24Z",
		"additions":6824,"deletions":291,"changed_files":188,
		"head":{"ref":"f","sha":"h9","repo":{"full_name":"o/r"}},"base":{"ref":"main","repo":{"full_name":"o/r","default_branch":"main"}},
		"user":{"login":"u","type":"User"}}`)
	f.reply("GET /api/v3/repos/o/r/pulls/10", 404, `{"message":"Not Found"}`)
	closed, err := c.PullRequest(t.Context(), "o", "r", 9)
	if err != nil || closed.State != "closed" || !closed.Merged || closed.ClosedAt == nil ||
		!closed.ClosedAt.Equal(time.Date(2026, 10, 2, 8, 59, 24, 0, time.UTC)) ||
		closed.Additions != 6824 || closed.Deletions != 291 || closed.ChangedFiles != 188 {
		t.Fatalf("PullRequest(9) = %+v, %v; want it closed and merged at 08:59:24, with its size", closed, err)
	}
	if _, err := c.PullRequest(t.Context(), "o", "r", 10); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("PullRequest(10) = %v, want forge.ErrNotFound", err)
	}
}

func TestOpenPullRequestForkDetection(t *testing.T) {
	base := &gh.Repository{FullName: new("acme/widgets")}
	tests := []struct {
		name string
		head *gh.Repository
		want bool
	}{
		{"a deleted head repo is a fork", nil, true},
		{"the base repo is not", &gh.Repository{FullName: new("acme/widgets")}, false},
		{"another repo is", &gh.Repository{FullName: new("someone/widgets")}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := &gh.PullRequest{Head: &gh.PullRequestBranch{Repo: tt.head}, Base: &gh.PullRequestBranch{Repo: base}}
			if got := openPullRequest(pr).Fork; got != tt.want {
				t.Fatalf("Fork = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCommentListingsAreBounded: a listing stops at tuning's
// GitHub.MaxListedComments rather than reading a pull request's every
// comment into memory.
func TestCommentListingsAreBounded(t *testing.T) {
	tuning.Override(t, func(v *tuning.Values) { v.GitHub.MaxListedComments = 2 })
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/issues/7/comments", 200,
		`[{"id":1,"body":"a","user":{"login":"u"}},{"id":2,"body":"b","user":{"login":"u"}},{"id":3,"body":"c","user":{"login":"u"}}]`)
	f.reply("GET /api/v3/repos/o/r/pulls/7/comments", 200,
		`[{"id":4,"body":"a","path":"a.go","line":1,"user":{"login":"u"}},{"id":5,"body":"b","path":"a.go","line":2,"user":{"login":"u"}},
		  {"id":6,"body":"c","path":"a.go","line":3,"user":{"login":"u"}}]`)
	conv, err := c.ListConversation(t.Context(), "o", "r", 7)
	if err != nil || len(conv) != 2 || conv[1].ID != 2 {
		t.Fatalf("ListConversation = %+v, %v; want the two oldest", conv, err)
	}
	inl, err := c.ListInline(t.Context(), "o", "r", 7)
	if err != nil || len(inl) != 2 || inl[1].ID != 5 {
		t.Fatalf("ListInline = %+v, %v; want the two oldest", inl, err)
	}
}

// TestReactions: a conversation comment and an inline one are reacted to,
// and the reaction taken off, in their own namespaces.
func TestReactions(t *testing.T) {
	tests := []struct {
		name    string
		comment forge.Comment
		path    string
	}{
		{name: "conversation comment", comment: forge.Comment{ID: 5}, path: "/api/v3/repos/o/r/issues/comments/5/reactions"},
		{name: "inline comment", comment: forge.Comment{ID: 6, Inline: true}, path: "/api/v3/repos/o/r/pulls/comments/6/reactions"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			f.reply("POST "+tt.path, 201, `{"id":77,"content":"eyes"}`)
			f.reply("DELETE "+tt.path+"/77", 204, ``)
			id, err := c.React(t.Context(), "o", "r", tt.comment, forge.ReactionEyes)
			if err != nil || id != 77 || f.bodies["POST "+tt.path].(map[string]any)["content"] != "eyes" {
				t.Fatalf("React = %d, %v, body %v", id, err, f.bodies["POST "+tt.path])
			}
			if err := c.Unreact(t.Context(), "o", "r", tt.comment, id); err != nil || !f.saw("DELETE "+tt.path+"/77") {
				t.Fatalf("Unreact = %v, requests %v", err, f.requests)
			}
		})
	}

	t.Run("a refused reaction is an error", func(t *testing.T) {
		f, c := newFakeAPI(t)
		f.reply("POST /api/v3/repos/o/r/issues/comments/5/reactions", 403, `{"message":"Resource not accessible by integration"}`)
		if _, err := c.React(t.Context(), "o", "r", forge.Comment{ID: 5}, forge.ReactionEyes); err == nil {
			t.Fatal("React = nil, want the forge's refusal")
		}
	})
}

// TestPullRequestReactions: a pull request's own reactions are its issue's.
func TestPullRequestReactions(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("POST /api/v3/repos/o/r/issues/7/reactions", 201, `{"id":78,"content":"+1"}`)
	f.reply("DELETE /api/v3/repos/o/r/issues/7/reactions/78", 204, ``)
	id, err := c.ReactToPullRequest(t.Context(), "o", "r", 7, forge.ReactionDone)
	if err != nil || id != 78 || f.bodies["POST /api/v3/repos/o/r/issues/7/reactions"].(map[string]any)["content"] != "+1" {
		t.Fatalf("ReactToPullRequest = %d, %v, body %v", id, err, f.bodies["POST /api/v3/repos/o/r/issues/7/reactions"])
	}
	if err := c.UnreactToPullRequest(t.Context(), "o", "r", 7, id); err != nil || !f.saw("DELETE /api/v3/repos/o/r/issues/7/reactions/78") {
		t.Fatalf("UnreactToPullRequest = %v, requests %v", err, f.requests)
	}
}

// TestFindReactions: the bot's own reaction of a content is found among the
// reactions of that content on a comment or a pull request. None of someone
// else's counts.
func TestFindReactions(t *testing.T) {
	const listed = `[{"id":70,"content":"confused","user":{"login":"someone"}},{"id":71,"content":"confused","user":{"login":"kritika[bot]"}}]`
	tests := []struct {
		name string
		path string
		find func(c *Client) (int64, error)
	}{
		{name: "conversation comment", path: "/api/v3/repos/o/r/issues/comments/5/reactions", find: func(c *Client) (int64, error) {
			return c.Reaction(t.Context(), "o", "r", forge.Comment{ID: 5}, forge.ReactionFailed)
		}},
		{name: "inline comment", path: "/api/v3/repos/o/r/pulls/comments/6/reactions", find: func(c *Client) (int64, error) {
			return c.Reaction(t.Context(), "o", "r", forge.Comment{ID: 6, Inline: true}, forge.ReactionFailed)
		}},
		{name: "pull request", path: "/api/v3/repos/o/r/issues/7/reactions", find: func(c *Client) (int64, error) {
			return c.PullRequestReaction(t.Context(), "o", "r", 7, forge.ReactionFailed)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			c.login = "kritika[bot]"
			f.reply("GET "+tt.path, 200, listed)
			if id, err := tt.find(c); err != nil || id != 71 || !f.saw("GET "+tt.path+"?content=confused") {
				t.Fatalf("found %d, %v, requests %v", id, err, f.requests)
			}
		})
	}
	t.Run("none of the bot's", func(t *testing.T) {
		f, c := newFakeAPI(t)
		c.login = "kritika[bot]"
		f.reply("GET /api/v3/repos/o/r/issues/7/reactions", 200, `[{"id":70,"content":"confused","user":{"login":"someone"}}]`)
		if id, err := c.PullRequestReaction(t.Context(), "o", "r", 7, forge.ReactionFailed); err != nil || id != 0 {
			t.Fatalf("found %d, %v", id, err)
		}
	})
}
