// Package forgejo implements forge.Client against a Forgejo or Gitea
// instance's REST API, https://<host>/api/v1, with the standard library's
// HTTP client. Requests and responses are written out for the subset of the
// API that kritika needs, which keeps a context on every call. On Forgejo,
// kritika authenticates as an authorized integration of a user on the
// instance, with tokens that its Issuer signs. Gitea has no such integration,
// so there kritika calls with a bot user's access tokens. Gitea speaks the
// API that Forgejo does. The two parted in replying in a code conversation
// and in resolving one, and there Gitea takes routes of its own.
package forgejo

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/retryafter"
	"github.com/home-operations/kritika/internal/tuning"
	"github.com/home-operations/kritika/internal/webhook"
)

// errNoContent is a 204 answering a request that expected a body.
var errNoContent = errors.New("forgejo: no content")

// apiError is any non-2xx response.
type apiError struct {
	method, path string
	status       int
	body         string
	retryAfter   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("forgejo: %s %s: %d: %s", e.method, e.path, e.status, e.body)
}

// Unwrap makes a 404 wrap forge.ErrNotFound.
func (e *apiError) Unwrap() error {
	if e.status == http.StatusNotFound {
		return forge.ErrNotFound
	}
	return nil
}

// Status is the HTTP status of the instance's answer that err carries, 0
// when err carries none, as when the request never got an answer.
func Status(err error) int {
	if e, ok := errors.AsType[*apiError](err); ok {
		return e.status
	}
	return 0
}

// RetryAfterHeader is the Retry-After header of the instance's answer that
// err carries, "" when err carries no answer or the answer names no wait.
func RetryAfterHeader(err error) string {
	if e, ok := errors.AsType[*apiError](err); ok {
		return e.retryAfter
	}
	return ""
}

// RetryAfter is how long to wait before asking the instance again after err,
// when err is its 429 whose Retry-After names a wait.
func RetryAfter(err error, now time.Time) (time.Duration, bool) {
	if Status(err) != http.StatusTooManyRequests {
		return 0, false
	}
	return retryafter.Parse(RetryAfterHeader(err), now)
}

// Client is one authorized integration's access to a Forgejo instance,
// or one bot user's to a Gitea instance.
type Client struct {
	http     *http.Client
	api, web string
	issuer   *Issuer
	// audience names the integration that kritika calls the API as.
	// runnerAudience names the one that a runner fetches as: a second
	// integration with read access alone. So the pod that reads untrusted
	// content never holds a token that can write. runnerAudience is audience
	// when there is no second integration.
	audience, runnerAudience string
	// gitea is a Gitea instance, called with apiToken, a runner fetching
	// with runnerToken: access tokens of the bot user, split as the
	// audiences are.
	gitea                 bool
	apiToken, runnerToken string
	now                   func() time.Time

	// Bots are logins on the instance that are bots though the forge does not
	// say so, as a connection lists them. They are set before the client is
	// shared.
	Bots []string

	mu    sync.Mutex
	login string
	// token is the API token in use and expires when it does. It is replaced
	// before then. Its own lock: a call holding mu mints one.
	tokenMu sync.Mutex
	token   string
	expires time.Time
}

// NewClient builds a Client for host. host is a hostname reached over HTTPS,
// or a URL with its scheme, which tests point at a server of their own. The
// Client calls the API as the integration of audience, with tokens that
// issuer signs. Runners fetch as runnerAudience when it is set. A nil
// httpClient is defaultHTTP.
func NewClient(host string, issuer *Issuer, audience, runnerAudience string, httpClient *http.Client) (*Client, error) {
	if audience == "" {
		return nil, errors.New("forgejo: audience is required: create the authorized integration on the instance and set its audience")
	}
	c, err := newClient(host, httpClient)
	if err != nil {
		return nil, err
	}
	if runnerAudience == "" {
		runnerAudience = audience
	}
	c.issuer, c.audience, c.runnerAudience = issuer, audience, runnerAudience
	return c, nil
}

// NewGiteaClient builds a Client for a Gitea instance at host, as NewClient
// does. The Client calls the API with token, an access token of the bot user.
// Runners fetch with runnerToken when it is set.
func NewGiteaClient(host, token, runnerToken string, httpClient *http.Client) (*Client, error) {
	if token == "" {
		return nil, errors.New("forgejo: a Gitea access token is required")
	}
	c, err := newClient(host, httpClient)
	if err != nil {
		return nil, err
	}
	c.gitea, c.apiToken, c.runnerToken = true, token, cmp.Or(runnerToken, token)
	return c, nil
}

// ErrRedirectLoop is what the default HTTP client stops a request with past
// tuning's Forgejo.MaxRedirects redirects, as net/http's does past its tenth.
// Go wraps it in a *url.Error, which is no failed connection to retry: the
// instance answers, and sends the request round again.
var ErrRedirectLoop = errors.New("forgejo: too many redirects")

// defaultHTTP is http.DefaultClient but for the error it stops a redirect
// loop with.
var defaultHTTP = &http.Client{CheckRedirect: func(_ *http.Request, via []*http.Request) error {
	if limit := tuning.Get().Forgejo.MaxRedirects; len(via) >= limit {
		return fmt.Errorf("%w: stopped after %d redirects", ErrRedirectLoop, limit)
	}
	return nil
}}

func newClient(host string, httpClient *http.Client) (*Client, error) {
	if host == "" {
		return nil, errors.New("forgejo: host is required")
	}
	web := host
	if !strings.Contains(web, "://") {
		web = "https://" + web
	}
	web = strings.TrimSuffix(web, "/")
	if u, err := url.Parse(web); err != nil || u.Host == "" {
		return nil, fmt.Errorf("forgejo: invalid host %q", host)
	}
	if httpClient == nil {
		httpClient = defaultHTTP
	}
	return &Client{http: httpClient, api: web + "/api/v1", web: web, now: time.Now}, nil
}

// bearer is the token the API is called with: Gitea's access token, or
// the one in use while it has tuning's Forgejo.TokenReuseMargin left, else a
// new one.
func (c *Client) bearer() (string, error) {
	if c.gitea {
		return c.apiToken, nil
	}
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	now := c.now()
	t := tuning.Get().Forgejo
	if c.token != "" && now.Before(c.expires.Add(-t.TokenReuseMargin)) {
		return c.token, nil
	}
	token, err := c.issuer.Token(c.audience, t.TokenTTL, now)
	if err != nil {
		return "", err
	}
	// The token carries its expiry in whole seconds, rounded down.
	c.token, c.expires = token, now.Add(t.TokenTTL).Truncate(time.Second)
	return token, nil
}

// do sends an API request and decodes its JSON answer into out, when out is
// not nil. A *string takes the body as text. body, when not nil, is sent as
// JSON.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	_, err := c.request(ctx, method, path, body, out)
	return err
}

// request is do, and it returns the answer's headers too.
func (c *Client) request(ctx context.Context, method, path string, body, out any) (http.Header, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("forgejo: encode request: %w", err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, reader)
	if err != nil {
		return nil, fmt.Errorf("forgejo: build request: %w", err)
	}
	token, err := c.bearer()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", tuning.BearerPrefix+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("forgejo: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, int64(tuning.Get().Forgejo.MaxErrorBody)))
		return resp.Header, &apiError{method: method, path: path, status: resp.StatusCode, body: string(raw),
			retryAfter: resp.Header.Get(retryafter.Header)}
	}
	if out == nil {
		return resp.Header, nil
	}
	if resp.StatusCode == http.StatusNoContent {
		return resp.Header, fmt.Errorf("forgejo: %s %s: %w", method, path, errNoContent)
	}
	if text, ok := out.(*string); ok {
		limit := int64(tuning.Get().Forgejo.MaxDiffBytes)
		raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return resp.Header, fmt.Errorf("forgejo: read %s %s: %w", method, path, err)
		}
		if int64(len(raw)) > limit {
			return resp.Header, fmt.Errorf("forgejo: %s %s: response is over %d bytes", method, path, limit)
		}
		*text = string(raw)
		return resp.Header, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return resp.Header, fmt.Errorf("forgejo: decode %s %s: %w", method, path, err)
	}
	return resp.Header, nil
}

// list reads every page of path, whose query gains page and limit, as long as
// the answer says there is another. That is a Link header with rel="next", or
// an X-Total-Count that the pages read fall short of. Without either, only an
// empty page is the last. The instance caps the page size asked for, and a
// listing can leave out what the bot cannot see. So a short page alone does
// not say that the listing is over. stop ends the walk early, after the
// page it was called on.
func (c *Client) list[T any](ctx context.Context, path string, query url.Values, stop func(T) bool) ([]T, error) {
	var out, last []T
	largest := 0
	for page := 1; ; page++ {
		q := url.Values{}
		maps.Copy(q, query)
		q.Set("page", strconv.Itoa(page))
		q.Set("limit", strconv.Itoa(tuning.Get().Forgejo.PageSize))
		var batch []T
		header, err := c.request(ctx, http.MethodGet, path+"?"+q.Encode(), nil, &batch)
		if err != nil {
			return nil, err
		}
		// An endpoint that does not page answers every page alike, and with
		// no header that says how many pages there are.
		headerless := len(header.Values("Link")) == 0 && header.Get("X-Total-Count") == ""
		if headerless && len(batch) > 0 && reflect.DeepEqual(batch, last) {
			return out, nil
		}
		last = batch
		largest = max(largest, len(batch))
		for _, item := range batch {
			if stop != nil && stop(item) {
				return out, nil
			}
			out = append(out, item)
		}
		if !morePages(header, page, len(batch), largest) {
			return out, nil
		}
	}
}

// morePages reads whether a listing's answer has a page after page: a Link to
// the next, or a total that the pages read so far fall short of. The total
// also counts what a listing leaves out of a page, so a page emptied that way
// does not end the walk. morePages measures the pages by the largest page
// seen. That is at most the size that the instance caps a page at, whatever
// was asked. A page is never taken for more than it held. A Link that
// names no next page ends the walk. With neither header, only an empty page
// does.
func morePages(header http.Header, page, got, largest int) bool {
	for _, link := range header.Values("Link") {
		if strings.Contains(link, `rel="next"`) {
			return true
		}
	}
	if total, err := strconv.Atoi(header.Get("X-Total-Count")); err == nil {
		return page*max(largest, 1) < total
	}
	return got > 0 && len(header.Values("Link")) == 0
}

func repoPath(owner, repo string) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}

func escapePath(path string) string {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// pullAt reads pull request number as it stands. It refuses one whose head is
// not head, or whose merge base is not base when one is given. Forgejo
// reports a pull request's merge base and diff as they are now. A review of
// an earlier head, queued before a push, must not take the new head's.
func (c *Client) pullAt(ctx context.Context, owner, repo string, number int, base, head string) (pullRequest, error) {
	var pr pullRequest
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repoPath(owner, repo), number), nil, &pr); err != nil {
		return pullRequest{}, err
	}
	if head != "" && pr.Head.SHA != head {
		return pullRequest{}, fmt.Errorf("forgejo: %s/%s#%d is at %s, not %s: the pull request moved", owner, repo, number, pr.Head.SHA, head)
	}
	if base != "" && pr.MergeBase != base {
		return pullRequest{}, fmt.Errorf("forgejo: %s/%s#%d merges from %s, not %s: the pull request moved",
			owner, repo, number, pr.MergeBase, base)
	}
	return pr, nil
}

// MergeBase implements forge.Client from the pull request, which reports the
// merge base that Forgejo computed against its base branch, when head is
// still its head. Forgejo computes it some time after a push (see
// MergeBaseSettled). base goes unused.
func (c *Client) MergeBase(ctx context.Context, owner, repo string, number int, _, head string) (string, error) {
	pr, err := c.pullAt(ctx, owner, repo, number, "", head)
	if err != nil {
		return "", fmt.Errorf("forgejo: merge base of %s/%s#%d: %w", owner, repo, number, err)
	}
	if pr.MergeBase == "" {
		return "", fmt.Errorf("forgejo: %s/%s#%d reports no merge base", owner, repo, number)
	}
	return pr.MergeBase, nil
}

// PullRequestDiff implements forge.Client. Forgejo diffs a pull request, not
// two commits. The diff runs from the pull request's current merge base to
// its current head. They must be base and head before the diff is read and
// still after, so a push between the two reads is caught.
func (c *Client) PullRequestDiff(ctx context.Context, owner, repo string, number int, base, head string) (string, error) {
	if _, err := c.pullAt(ctx, owner, repo, number, base, head); err != nil {
		return "", fmt.Errorf("forgejo: diff of %s/%s#%d: %w", owner, repo, number, err)
	}
	var diff string
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d.diff", repoPath(owner, repo), number), nil, &diff); err != nil {
		return "", fmt.Errorf("forgejo: diff of %s/%s#%d: %w", owner, repo, number, err)
	}
	if _, err := c.pullAt(ctx, owner, repo, number, base, head); err != nil {
		return "", fmt.Errorf("forgejo: diff of %s/%s#%d: %w", owner, repo, number, err)
	}
	return diff, nil
}

// CloneURL implements forge.Client.
func (c *Client) CloneURL(owner, repo string) string {
	return c.web + "/" + owner + "/" + repo + ".git"
}

// GitToken implements forge.Client with a token of the runner's
// integration, signed for the run, or the runner's Gitea access token:
// either forge takes it as the password of a git fetch over HTTPS.
func (c *Client) GitToken(context.Context, string) (string, error) {
	if c.gitea {
		return c.runnerToken, nil
	}
	return c.issuer.Token(c.runnerAudience, tuning.Get().Forgejo.RunnerTokenTTL, c.now())
}

// BranchTip implements forge.Client.
func (c *Client) BranchTip(ctx context.Context, owner, repo, branch string) (string, string, error) {
	if branch == "" {
		var r repository
		if err := c.do(ctx, http.MethodGet, repoPath(owner, repo), nil, &r); err != nil {
			return "", "", fmt.Errorf("forgejo: repository %s/%s: %w", owner, repo, err)
		}
		branch = r.DefaultBranch
	}
	var b repoBranch
	if err := c.do(ctx, http.MethodGet, repoPath(owner, repo)+"/branches/"+url.PathEscape(branch), nil, &b); err != nil {
		return "", "", fmt.Errorf("forgejo: branch %s of %s/%s: %w", branch, owner, repo, err)
	}
	if b.Commit.ID == "" {
		return "", "", fmt.Errorf("forgejo: branch %s of %s/%s has no commit", branch, owner, repo)
	}
	return b.Commit.ID, branch, nil
}

// CommitSubject implements forge.Client.
func (c *Client) CommitSubject(ctx context.Context, owner, repo, sha string) (string, error) {
	var cm commit
	if err := c.do(ctx, http.MethodGet, repoPath(owner, repo)+"/git/commits/"+url.PathEscape(sha), nil, &cm); err != nil {
		return "", fmt.Errorf("forgejo: commit %s of %s/%s: %w", sha, owner, repo, err)
	}
	subject, _, _ := strings.Cut(cm.Commit.Message, "\n")
	return strings.TrimSpace(subject), nil
}

// Commit implements forge.Client. Applying suggested fixes, its one
// caller, is not built for Forgejo and Gitea yet.
func (c *Client) Commit(context.Context, string, string, string) (forge.CommitInfo, error) {
	return forge.CommitInfo{}, forge.ErrUnsupported
}

// OpenPullRequestsFrom implements forge.Client. Applying suggested fixes,
// its one caller, is not built for Forgejo and Gitea yet.
func (c *Client) OpenPullRequestsFrom(context.Context, string, string, string) ([]int, error) {
	return nil, forge.ErrUnsupported
}

// CommitFiles implements forge.Client. Applying suggested fixes is not
// built for Forgejo and Gitea yet.
func (c *Client) CommitFiles(context.Context, string, string, string, string, string, []forge.FileChange) (string, error) {
	return "", forge.ErrUnsupported
}

// FileAt implements forge.Client through the raw endpoint, read up to the
// size limit.
func (c *Client) FileAt(ctx context.Context, owner, repo, ref, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.api+repoPath(owner, repo)+"/raw/"+escapePath(path)+"?ref="+url.QueryEscape(ref), nil)
	if err != nil {
		return nil, fmt.Errorf("forgejo: build request: %w", err)
	}
	token, err := c.bearer()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", tuning.BearerPrefix+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("forgejo: %s of %s/%s at %s: %w", path, owner, repo, ref, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("forgejo: %s of %s/%s at %s: %w", path, owner, repo, ref, fs.ErrNotExist)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, int64(tuning.Get().Forgejo.MaxErrorBody)))
		return nil, fmt.Errorf("forgejo: %s of %s/%s at %s: %w", path, owner, repo, ref,
			&apiError{method: http.MethodGet, path: path, status: resp.StatusCode, body: string(raw),
				retryAfter: resp.Header.Get(retryafter.Header)})
	}
	limit := int64(tuning.Get().Forge.MaxFileBytes)
	content, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("forgejo: %s of %s/%s at %s: %w", path, owner, repo, ref, err)
	}
	if int64(len(content)) > limit {
		return nil, fmt.Errorf("forgejo: %s of %s/%s at %s: %w", path, owner, repo, ref, forge.ErrFileTooLarge)
	}
	return content, nil
}

// StackBelow implements forge.Client. Forgejo has no stacks.
func (c *Client) StackBelow(context.Context, string, string, int) ([]forge.StackEntry, error) {
	return nil, nil
}

// Issue implements forge.Client. Forgejo files pull requests among a
// repository's issues, so one is returned as such.
func (c *Client) Issue(ctx context.Context, owner, repo string, number int) (forge.Issue, error) {
	var is issue
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d", repoPath(owner, repo), number), nil, &is); err != nil {
		return forge.Issue{}, fmt.Errorf("forgejo: issue %d of %s/%s: %w", number, owner, repo, err)
	}
	return forge.Issue{Number: is.Number, Title: is.Title, Body: is.Body, URL: is.HTMLURL, PullRequest: is.PullRequest != nil}, nil
}

// BotLogin implements forge.Client, cached: the account behind a token
// never changes.
func (c *Client) BotLogin(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.login != "" {
		return c.login, nil
	}
	var u user
	if err := c.do(ctx, http.MethodGet, "/user", nil, &u); err != nil {
		return "", fmt.Errorf("forgejo: bot login: %w", err)
	}
	c.login = u.Login
	return c.login, nil
}

// FindComment implements forge.Client.
func (c *Client) FindComment(ctx context.Context, owner, repo string, number int, login, marker string) (int64, error) {
	comments, err := c.ListConversation(ctx, owner, repo, number)
	if err != nil {
		return 0, err
	}
	for _, cm := range comments {
		if cm.Author == login && strings.Contains(cm.Body, marker) {
			return cm.ID, nil
		}
	}
	return 0, nil
}

// CreateComment implements forge.Client.
func (c *Client) CreateComment(ctx context.Context, owner, repo string, number int, body string) (int64, error) {
	var cm comment
	path := fmt.Sprintf("%s/issues/%d/comments", repoPath(owner, repo), number)
	if err := c.do(ctx, http.MethodPost, path, commentBody{Body: body}, &cm); err != nil {
		return 0, fmt.Errorf("forgejo: comment on #%d: %w", number, err)
	}
	return cm.ID, nil
}

// UpdateComment implements forge.Client.
func (c *Client) UpdateComment(ctx context.Context, owner, repo string, id int64, body string) error {
	path := fmt.Sprintf("%s/issues/comments/%d", repoPath(owner, repo), id)
	if err := c.do(ctx, http.MethodPatch, path, commentBody{Body: body}, nil); err != nil {
		return fmt.Errorf("forgejo: edit comment %d: %w", id, err)
	}
	return nil
}

// SetStatus implements forge.Client.
func (c *Client) SetStatus(ctx context.Context, owner, repo, sha string, state forge.StatusState, description string) error {
	status := createStatus{State: string(state), Context: forge.StatusContext, Description: forge.StatusDescription(description)}
	if err := c.do(ctx, http.MethodPost, repoPath(owner, repo)+"/statuses/"+url.PathEscape(sha), status, nil); err != nil {
		return fmt.Errorf("forgejo: status on %s: %w", sha, err)
	}
	return nil
}

// FileURL implements forge.Client.
func (c *Client) FileURL(owner, repo, sha, path string, line, endLine int) string {
	u := fmt.Sprintf("%s/%s/%s/src/commit/%s/%s#L%d", c.web, owner, repo, sha, escapePath(path), line)
	if endLine > line {
		u += fmt.Sprintf("-L%d", endLine)
	}
	return u
}

// CommitURL implements forge.Client.
func (c *Client) CommitURL(owner, repo, sha string) string {
	return fmt.Sprintf("%s/%s/%s/commit/%s", c.web, owner, repo, sha)
}

// ThreadURL implements forge.Client: a submitted review's code comment is
// anchored on the conversation tab like any comment.
func (c *Client) ThreadURL(owner, repo string, number int, id int64) string {
	return fmt.Sprintf("%s/%s/%s/pulls/%d#issuecomment-%d", c.web, owner, repo, number, id)
}

// Permission implements forge.Client. Forgejo reports owner for the
// repository's owner, above its admin collaborator level, and answers the
// lookup for a repository or site admin alone.
func (c *Client) Permission(ctx context.Context, owner, repo, login string) (forge.Permission, error) {
	var p collaboratorPermission
	path := repoPath(owner, repo) + "/collaborators/" + url.PathEscape(login) + "/permission"
	if err := c.do(ctx, http.MethodGet, path, nil, &p); err != nil {
		return "", fmt.Errorf("forgejo: permission of %s on %s/%s: %w", login, owner, repo, err)
	}
	level := forge.Permission(p.Permission)
	if p.Permission == "owner" {
		level = forge.PermissionAdmin
	}
	if !level.Valid() {
		return "", fmt.Errorf("forgejo: unrecognized permission %q for %s on %s/%s", p.Permission, login, owner, repo)
	}
	return level, nil
}

// ListOpenPullRequests implements forge.Client. Forgejo sorts by update
// time server-side, so the walk stops at the first one older than since.
func (c *Client) ListOpenPullRequests(ctx context.Context, owner, repo string, since time.Time) ([]forge.OpenPullRequest, error) {
	q := url.Values{"state": {"open"}, "sort": {"recentupdate"}}
	prs, err := c.list(ctx, repoPath(owner, repo)+"/pulls", q, func(pr pullRequest) bool { return pr.UpdatedAt.Before(since) })
	if err != nil {
		return nil, fmt.Errorf("forgejo: list open pull requests of %s/%s: %w", owner, repo, err)
	}
	out := make([]forge.OpenPullRequest, 0, len(prs))
	for _, pr := range prs {
		out = append(out, c.openPullRequest(pr))
	}
	return out, nil
}

// PullRequest implements forge.Client.
func (c *Client) PullRequest(ctx context.Context, owner, repo string, number int) (forge.OpenPullRequest, error) {
	var pr pullRequest
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repoPath(owner, repo), number), nil, &pr); err != nil {
		return forge.OpenPullRequest{}, fmt.Errorf("forgejo: pull request %d of %s/%s: %w", number, owner, repo, err)
	}
	out := c.openPullRequest(pr)
	out.ClosedAt = pr.ClosedAt
	out.Additions, out.Deletions, out.ChangedFiles = pr.Additions, pr.Deletions, pr.ChangedFiles
	return out, nil
}

// Repository is one repository an account has, as Reach lists them.
type Repository struct {
	FullName, DefaultBranch string
	Archived, Fork          bool
	// Visibility is public, private or internal, as GitHub names what
	// Forgejo's private and internal flags say.
	Visibility string
}

// Repositories lists the repositories of account, an organization or a user,
// that the bot can see. The users route lists an organization's too. It asks
// the token for the repository scope alone, where the organizations route
// asks for the organization scope as well.
//
// A user whose profile is private is 404 on that route to anyone but the
// user and site admins, whatever repositories of theirs the bot has access
// to (Forgejo's routers/api/v1/permissions/individual_perms_checker.go, and
// Gitea's individualPermsChecker). Then the bot's own listing stands in,
// narrowed to the account, and partial says so. That listing holds the
// repositories the bot owns or has an access entry for. Under a private
// profile, the bot reaches the repositories it collaborates on and no other,
// public or not (models/perm/access/repo_permission.go on both forges), and
// a collaboration has an entry. Except that Gitea keeps none for a read-only
// collaboration on a public repository, which that listing then lacks: what
// a partial listing lacks is not known to be out of reach. An account that
// does not exist is 404 too, and the bot's listing has nothing under it:
// the error says not found.
func (c *Client) Repositories(ctx context.Context, account string) (repos []Repository, partial bool, err error) {
	listed, err := c.list[repository](ctx, "/users/"+url.PathEscape(account)+"/repos", nil, nil)
	if errors.Is(err, forge.ErrNotFound) {
		notFound := err
		partial = true
		if listed, err = c.ownRepositories(ctx, account); err == nil && len(listed) == 0 {
			err = notFound
		}
	}
	if err != nil {
		return nil, false, fmt.Errorf("forgejo: list repositories of %s: %w", account, err)
	}
	repos = make([]Repository, 0, len(listed))
	for _, r := range listed {
		repos = append(repos, Repository{
			FullName: r.FullName, DefaultBranch: r.DefaultBranch, Archived: r.Archived, Fork: r.Fork, Visibility: r.visibility(),
		})
	}
	return repos, partial, nil
}

// ownRepositories is the bot's own listing, GET /user/repos, narrowed to
// the repositories under account. Forgejo spells the owner as the account
// does, in its own case.
func (c *Client) ownRepositories(ctx context.Context, account string) ([]repository, error) {
	all, err := c.list[repository](ctx, "/user/repos", nil, nil)
	if err != nil {
		return nil, err
	}
	var out []repository
	for _, r := range all {
		if owner, _, ok := strings.Cut(r.FullName, "/"); ok && strings.EqualFold(owner, account) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (c *Client) conversationComment(cm comment) forge.Comment {
	return forge.Comment{
		ID: cm.ID, Author: cm.User.Login, AuthorIsBot: c.isBot(cm.User), Body: cm.Body, CreatedAt: cm.CreatedAt,
	}
}

// inlineComment maps a code comment that replies to root, 0 when it is one.
func (c *Client) inlineComment(cm pullReviewComment, root int64) forge.Comment {
	return forge.Comment{
		ID: cm.ID, Author: cm.User.Login, AuthorIsBot: c.isBot(cm.User), Body: cm.Body, CreatedAt: cm.CreatedAt,
		Inline: true, Path: cm.Path, Line: cm.Position, InReplyTo: root,
	}
}

func fullName(r *repository) string {
	if r == nil {
		return ""
	}
	return r.FullName
}

func (c *Client) openPullRequest(pr pullRequest) forge.OpenPullRequest {
	out := forge.OpenPullRequest{UpdatedAt: pr.UpdatedAt}
	out.Number, out.Title, out.Body = pr.Number, pr.Title, pr.Body
	out.Author, out.AuthorIsBot = pr.User.Login, c.isBot(pr.User)
	out.State, out.Merged, out.Draft = pr.State, pr.Merged, pr.Draft
	// A fork PR's head lives in another repository than its base. A deleted
	// fork leaves head.repo null, which is not the base repository either.
	out.Fork = pr.Head.Repo == nil || fullName(pr.Head.Repo) != fullName(pr.Base.Repo)
	out.HeadRef, out.HeadSHA, out.BaseRef = pr.Head.Ref, pr.Head.SHA, pr.Base.Ref
	out.URL, out.CreatedAt = pr.HTMLURL, pr.CreatedAt
	if pr.Base.Repo != nil {
		out.DefaultBranch = pr.Base.Repo.DefaultBranch
	}
	for _, l := range pr.Labels {
		out.Labels = append(out.Labels, webhook.Label{Name: l.Name, Color: l.Color})
	}
	return out
}

func (c *Client) isBot(u user) bool {
	return webhook.IsBot(u.Type, u.Login) || slices.ContainsFunc(c.Bots, func(b string) bool { return strings.EqualFold(b, u.Login) })
}
