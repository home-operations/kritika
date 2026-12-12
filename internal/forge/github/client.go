package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	gh "github.com/google/go-github/v93/github"

	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/textcut"
	"github.com/home-operations/kritika/internal/tuning"
	"github.com/home-operations/kritika/internal/webhook"
)

// Client is one App installation's access to GitHub.
type Client struct {
	app    *App
	api    *gh.Client
	tokens *InstallationTokens

	mu    sync.Mutex
	login string
}

// webBase is where repositories, files and clone URLs live.
const webBase = "https://github.com"

// perPage is the most items GitHub returns in one page: REST's per_page and
// GraphQL's first take no more.
const perPage = 100

// maxContentsBytes is the largest file GitHub's contents API inlines.
const maxContentsBytes = 1 << 20

// NewClient builds a Client for an installation.
func NewClient(app *App, installationID int64) (*Client, error) {
	tokens := app.InstallationTokens(installationID)
	api, err := app.Client(tokens)
	if err != nil {
		return nil, err
	}
	return &Client{app: app, api: api, tokens: tokens}, nil
}

// MergeBase implements forge.Client through the compare API, whose
// merge_base_commit is exactly what GitHub diffs a PR against. The pull
// request's number goes unused.
func (c *Client) MergeBase(ctx context.Context, owner, repo string, _ int, base, head string) (string, error) {
	cmp, _, err := c.api.Repositories.CompareCommits(ctx, owner, repo, base, head, &gh.ListOptions{PerPage: 1})
	if err != nil {
		return "", fmt.Errorf("github: compare %s...%s: %w", base, head, err)
	}
	sha := cmp.GetMergeBaseCommit().GetSHA()
	if sha == "" {
		return "", fmt.Errorf("github: compare %s...%s returned no merge base", base, head)
	}
	return sha, nil
}

// MergeBaseSettled implements forge.Client. The compare API computes the
// merge base when it is asked.
func (c *Client) MergeBaseSettled(context.Context, string, string, int, string, string) (bool, error) {
	return true, nil
}

// PullRequestDiff implements forge.Client from the compare of base and
// head, both commits, so the diff is of exactly those two.
func (c *Client) PullRequestDiff(ctx context.Context, owner, repo string, _ int, base, head string) (string, error) {
	diff, _, err := c.api.Repositories.CompareCommitsRaw(ctx, owner, repo, base, head, gh.RawOptions{Type: gh.Diff})
	if err != nil {
		return "", fmt.Errorf("github: diff %s...%s: %w", base, head, err)
	}
	return diff, nil
}

// CloneURL implements forge.Client.
func (c *Client) CloneURL(owner, repo string) string {
	return webBase + "/" + owner + "/" + repo + ".git"
}

// FileURL implements forge.Client.
func (c *Client) FileURL(owner, repo, sha, path string, line, endLine int) string {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	u := fmt.Sprintf("%s/%s/%s/blob/%s/%s#L%d", webBase, owner, repo, sha, strings.Join(segs, "/"), line)
	if endLine > line {
		u += fmt.Sprintf("-L%d", endLine)
	}
	return u
}

// CommitURL implements forge.Client.
func (c *Client) CommitURL(owner, repo, sha string) string {
	return fmt.Sprintf("%s/%s/%s/commit/%s", webBase, owner, repo, sha)
}

// ThreadURL implements forge.Client: GitHub scrolls the conversation tab
// to a review comment's thread by its discussion anchor.
func (c *Client) ThreadURL(owner, repo string, number int, id int64) string {
	return fmt.Sprintf("%s/%s/%s/pull/%d#discussion_r%d", webBase, owner, repo, number, id)
}

// GitToken implements forge.Client with a read-only installation token
// for repo alone.
func (c *Client) GitToken(ctx context.Context, repo string) (string, error) {
	return c.tokens.ReadOnly(ctx, repo)
}

// BranchTip implements forge.Client.
func (c *Client) BranchTip(ctx context.Context, owner, repo, branch string) (string, string, error) {
	if branch == "" {
		var r gh.Repository
		resp, err := c.getJSON(ctx, fmt.Sprintf("repos/%v/%v", owner, repo), &r)
		if err != nil {
			return "", "", fmt.Errorf("github: repository %s/%s: %w", owner, repo, notFound(resp, err))
		}
		branch = r.GetDefaultBranch()
	}
	// Not Repositories.GetBranch: it bypasses go-github's response checks
	// and returns a generic status error, losing secondary rate limits that
	// can be recognized only from the response body.
	var b gh.Branch
	resp, err := c.getJSON(ctx, fmt.Sprintf("repos/%v/%v/branches/%v", owner, repo, url.PathEscape(branch)), &b)
	if err != nil {
		return "", "", fmt.Errorf("github: branch %s of %s/%s: %w", branch, owner, repo, notFound(resp, err))
	}
	if b.GetCommit().GetSHA() == "" {
		return "", "", fmt.Errorf("github: branch %s of %s/%s has no commit", branch, owner, repo)
	}
	return b.GetCommit().GetSHA(), branch, nil
}

// getJSON reads the answer to a GET of path, under the API's base URL, into
// v. go-github's BareDo checks its status and rate limits, and the body is
// decoded here as it arrives: Do reads it to its end first, which a body that
// stalls after its JSON holds up, and leaves v as it is for an empty body,
// where this fails with io.EOF, an answer cut short that a later try can get
// whole.
func (c *Client) getJSON(ctx context.Context, path string, v any) (*gh.Response, error) {
	req, err := c.api.NewRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.api.BareDo(req)
	if err != nil {
		return resp, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp, json.NewDecoder(resp.Body).Decode(v)
}

// notFound wraps err, from a call that GitHub answered with resp, as
// forge.ErrNotFound too when the answer was 404.
func notFound(resp *gh.Response, err error) error {
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %w", forge.ErrNotFound, err)
	}
	return err
}

// CommitSubject implements forge.Client.
func (c *Client) CommitSubject(ctx context.Context, owner, repo, sha string) (string, error) {
	rc, _, err := c.api.Repositories.GetCommit(ctx, owner, repo, sha, nil)
	if err != nil {
		return "", fmt.Errorf("github: commit %s of %s/%s: %w", sha, owner, repo, err)
	}
	subject, _, _ := strings.Cut(rc.GetCommit().GetMessage(), "\n")
	return strings.TrimSpace(subject), nil
}

// FileAt implements forge.Client through the contents API. It reads a file
// up to the lower of maxContentsBytes and tuning's Forge.MaxFileBytes. A
// symlink or submodule is not a file.
func (c *Client) FileAt(ctx context.Context, owner, repo, ref, path string) ([]byte, error) {
	fc, _, resp, err := c.api.Repositories.GetContents(ctx, owner, repo, path, &gh.RepositoryContentGetOptions{Ref: ref})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("github: %s of %s/%s at %s: %w", path, owner, repo, ref, fs.ErrNotExist)
	}
	if err != nil {
		return nil, fmt.Errorf("github: %s of %s/%s at %s: %w", path, owner, repo, ref, err)
	}
	if fc == nil || fc.GetType() != "file" {
		return nil, fmt.Errorf("github: %s of %s/%s at %s is not a file: %w", path, owner, repo, ref, fs.ErrNotExist)
	}
	if fc.GetSize() > min(int(tuning.Get().Forge.MaxFileBytes), maxContentsBytes) {
		return nil, fmt.Errorf("github: %s of %s/%s at %s: %w", path, owner, repo, ref, forge.ErrFileTooLarge)
	}
	content, err := fc.GetContent()
	if err != nil {
		return nil, fmt.Errorf("github: %s of %s/%s at %s: %w", path, owner, repo, ref, err)
	}
	return []byte(content), nil
}

// Issue implements forge.Client. GitHub files pull requests among a
// repository's issues, so one is returned as such rather than as an error.
func (c *Client) Issue(ctx context.Context, owner, repo string, number int) (forge.Issue, error) {
	issue, resp, err := c.api.Issues.Get(ctx, owner, repo, number)
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return forge.Issue{}, fmt.Errorf("github: issue %d of %s/%s: %w", number, owner, repo, forge.ErrNotFound)
	}
	if err != nil {
		return forge.Issue{}, fmt.Errorf("github: issue %d of %s/%s: %w", number, owner, repo, err)
	}
	return forge.Issue{
		Number: issue.GetNumber(), Title: issue.GetTitle(), Body: issue.GetBody(), URL: issue.GetHTMLURL(),
		PullRequest: issue.PullRequestLinks != nil,
	}, nil
}

// ReviewChecks reads one page of the latest runs using the controller's
// installation token. A commit can belong to more than one pull request.
// Omit runs GitHub does not explicitly associate with this one at this head.
func (c *Client) ReviewChecks(ctx context.Context, owner, repo string, number int, head string) ([]review.CheckRun, error) {
	ok, err := c.tokens.canReadChecks(ctx)
	if err != nil || !ok {
		return nil, err
	}
	opts := &gh.ListCheckRunsOptions{PerPage: perPage}
	runs, _, err := c.api.Checks.ListCheckRunsForRef(ctx, owner, repo, head, opts)
	if err != nil {
		return nil, fmt.Errorf("github: check runs for %s/%s#%d: %w", owner, repo, number, err)
	}
	var checks []review.CheckRun
	for _, run := range runs.CheckRuns {
		if run.GetHeadSHA() != head || !slices.ContainsFunc(run.PullRequests, func(pr *gh.PullRequest) bool {
			return pr.GetNumber() == number && pr.GetHead().GetSHA() == head
		}) {
			continue
		}
		checks = append(checks, review.CheckRun{
			App: run.GetApp().GetSlug(), Name: textcut.Prefix(run.GetName(), tuning.Get().Review.OneLineBytes),
			Status: run.GetStatus(), Conclusion: run.GetConclusion(),
		})
	}
	return checks, nil
}

// StackBelow implements forge.Client. A GitHub Enterprise Server without
// stacked pull requests has no such endpoint and answers 404, which is no
// stack.
func (c *Client) StackBelow(ctx context.Context, owner, repo string, number int) ([]forge.StackEntry, error) {
	stacks, resp, err := c.api.PullRequests.ListStacks(ctx, owner, repo, &gh.PullRequestListStacksOptions{PullRequest: number})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("github: stack of pull request %d of %s/%s: %w", number, owner, repo, err)
	}
	for _, stack := range stacks {
		var below []forge.StackEntry
		for _, pr := range stack.PullRequests {
			if pr.Number == number {
				return below, nil
			}
			below = append(below, forge.StackEntry{Number: pr.Number, Merged: pr.MergedAt != nil, Open: pr.State == stateOpen})
		}
	}
	return nil, nil
}

// BotLogin implements forge.Client. An App's comments are authored by the
// user "<slug>[bot]". The slug comes from the App itself, so nothing in the
// configuration has to repeat it.
func (c *Client) BotLogin(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.login != "" {
		return c.login, nil
	}
	slug, err := c.app.Slug(ctx)
	if err != nil {
		return "", err
	}
	c.login = slug + "[bot]"
	return c.login, nil
}

// FindComment implements forge.Client.
func (c *Client) FindComment(ctx context.Context, owner, repo string, number int, login, marker string) (int64, error) {
	for cm, err := range c.api.Issues.ListCommentsIter(ctx, owner, repo, number, &gh.IssueListCommentsOptions{PerPage: perPage}) {
		if err != nil {
			return 0, fmt.Errorf("github: list comments on #%d: %w", number, err)
		}
		if cm.GetUser().GetLogin() == login && strings.Contains(cm.GetBody(), marker) {
			return cm.GetID(), nil
		}
	}
	return 0, nil
}

// CreateComment implements forge.Client.
func (c *Client) CreateComment(ctx context.Context, owner, repo string, number int, body string) (int64, error) {
	cm, _, err := c.api.Issues.CreateComment(ctx, owner, repo, number, gh.IssueCommentRequest{Body: body})
	if err != nil {
		return 0, fmt.Errorf("github: comment on #%d: %w", number, err)
	}
	return cm.GetID(), nil
}

// UpdateComment implements forge.Client.
func (c *Client) UpdateComment(ctx context.Context, owner, repo string, id int64, body string) error {
	_, resp, err := c.api.Issues.UpdateComment(ctx, owner, repo, id, gh.IssueCommentRequest{Body: body})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("github: edit comment %d: %w", id, forge.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("github: edit comment %d: %w", id, err)
	}
	return nil
}

// CreateReview implements forge.Client with a COMMENT review: visible in
// the Files tab, never a required approval or a request for changes. The
// review's answer does not carry its comments, so they are listed after
// and matched to the ones sent by path and body, in order.
func (c *Client) CreateReview(
	ctx context.Context, owner, repo string, number int, headSHA string, comments []forge.InlineComment,
) ([]int64, error) {
	if len(comments) == 0 {
		return []int64{}, nil
	}
	req := &gh.PullRequestReviewRequest{CommitID: new(headSHA), Event: new("COMMENT")}
	for _, cm := range comments {
		c := &gh.DraftReviewComment{Path: new(cm.Path), Line: new(cm.Line), Side: new("RIGHT"), Body: new(cm.Body)}
		if cm.StartLine > 0 && cm.StartLine < cm.Line {
			c.StartLine, c.StartSide = new(cm.StartLine), new("RIGHT")
		}
		req.Comments = append(req.Comments, c)
	}
	posted, _, err := c.api.PullRequests.CreateReview(ctx, owner, repo, number, req)
	if err != nil {
		return nil, fmt.Errorf("github: review #%d: %w", number, err)
	}
	ids := make([]int64, len(comments))
	page := &gh.ListOptions{PerPage: perPage}
	for cm, err := range c.api.PullRequests.ListReviewCommentsIter(ctx, owner, repo, number, posted.GetID(), page) {
		if err != nil {
			return ids, fmt.Errorf("github: list the comments of review %d on #%d: %w", posted.GetID(), number, err)
		}
		for i, sent := range comments {
			if ids[i] == 0 && cm.GetPath() == sent.Path && cm.GetBody() == sent.Body {
				ids[i] = cm.GetID()
				break
			}
		}
	}
	return ids, nil
}

// Approve implements forge.Client. GitHub keeps every review that a user
// submits, so an approval of each head stacks up on a pull request that is
// pushed to often. The bot's reviews are listed first, and one already
// approving the head stands as it is. So does one of an older head while
// GitHub counts it (see approvalCounts). Where the base branch dismisses
// stale approvals none stands after a push, so the head gets a new approval.
// A head also gets one when approvalCounts fails, since the older approval
// may no longer count: the caller does not try again, and a base branch that
// wants the last push approved would stay blocked.
func (c *Client) Approve(ctx context.Context, owner, repo string, number int, headSHA string) (bool, error) {
	approvals, err := c.approvals(ctx, owner, repo, number)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(approvals, func(r *gh.PullRequestReview) bool { return r.GetCommitID() == headSHA }) {
		return false, nil
	}
	var unknown error
	if len(approvals) > 0 {
		var counts bool
		if counts, unknown = c.approvalCounts(ctx, owner, repo, number); counts {
			return false, nil
		}
	}
	req := &gh.PullRequestReviewRequest{CommitID: new(headSHA), Event: new("APPROVE")}
	if _, _, err := c.api.PullRequests.CreateReview(ctx, owner, repo, number, req); err != nil {
		return false, errors.Join(fmt.Errorf("github: approve #%d: %w", number, err), unknown)
	}
	if unknown != nil {
		slog.WarnContext(ctx, "head approved without knowing whether an older approval counts",
			"repository", owner+"/"+repo, "pull_request", number, "error", unknown)
	}
	return true, nil
}

// stateApproved is how GitHub names an approving review, and a pull request
// that its reviews approve.
const stateApproved = "APPROVED"

const reviewDecisionQuery = `query($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) { pullRequest(number: $number) { reviewDecision baseRefName } }
}`

// approvalCounts is whether GitHub still counts an approval of an older head
// of the pull request. Its review decision must say approved: where a
// required approval must be of the last push, an older one leaves the
// decision at a review required. With no approval required the decision does
// not reflect that rule, so a ruleset of the base branch that wants the last
// push approved also means that the older approval does not count. GitHub
// refuses the rules of a private repository whose plan has no rulesets, and
// such a repository has none.
func (c *Client) approvalCounts(ctx context.Context, owner, repo string, number int) (bool, error) {
	var out struct {
		Repository struct {
			PullRequest struct {
				ReviewDecision string `json:"reviewDecision"`
				BaseRefName    string `json:"baseRefName"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	vars := map[string]any{"owner": owner, "repo": repo, "number": number}
	if err := c.graphql(ctx, reviewDecisionQuery, vars, &out); err != nil {
		return false, fmt.Errorf("github: read the review decision of #%d: %w", number, err)
	}
	pr := out.Repository.PullRequest
	if pr.ReviewDecision != stateApproved {
		return false, nil
	}
	page := &gh.ListOptions{PerPage: perPage}
	for rule, err := range c.api.Repositories.ListRulesForBranchIter(ctx, owner, repo, pr.BaseRefName, page) {
		if noRulesets(err) {
			break
		}
		if err != nil {
			return false, fmt.Errorf("github: list the rules of %s for #%d: %w", pr.BaseRefName, number, err)
		}
		if r, ok := rule.(*gh.PullRequestBranchRule); ok && r.Parameters.RequireLastPushApproval {
			return false, nil
		}
	}
	return true, nil
}

// noRulesets is whether err is GitHub's refusal to list rules for a
// repository whose plan has none: a 403 that tells the owner to upgrade, as
// in "Upgrade to GitHub Pro or make this repository public to enable this
// feature."
func noRulesets(err error) bool {
	e, ok := errors.AsType[*gh.ErrorResponse](err)
	return ok && e.Response != nil && e.Response.StatusCode == http.StatusForbidden && strings.HasPrefix(e.Message, "Upgrade to GitHub ")
}

// DismissApprovals implements forge.Client.
func (c *Client) DismissApprovals(ctx context.Context, owner, repo string, number int, message string) (int, error) {
	approvals, err := c.approvals(ctx, owner, repo, number)
	if err != nil {
		return 0, err
	}
	for i, r := range approvals {
		if _, _, err := c.api.PullRequests.DismissReview(ctx, owner, repo, number, r.GetID(),
			gh.PullRequestDismissReviewRequest{Message: message}); err != nil {
			return i, fmt.Errorf("github: dismiss review %d on #%d: %w", r.GetID(), number, err)
		}
	}
	return len(approvals), nil
}

// ChangesRequested implements forge.Client. GitHub keeps every review a
// user submits, oldest first: where a reviewer stands is their latest one
// that approved, requested changes or was dismissed, a comment changing
// nothing.
func (c *Client) ChangesRequested(ctx context.Context, owner, repo string, number int) (bool, error) {
	login, err := c.BotLogin(ctx)
	if err != nil {
		return false, err
	}
	stands := map[string]string{}
	for r, err := range c.api.PullRequests.ListReviewsIter(ctx, owner, repo, number, &gh.ListOptions{PerPage: perPage}) {
		if err != nil {
			return false, fmt.Errorf("github: list reviews on #%d: %w", number, err)
		}
		switch state := r.GetState(); state {
		case stateApproved, "CHANGES_REQUESTED", "DISMISSED":
			stands[r.GetUser().GetLogin()] = state
		}
	}
	delete(stands, login)
	for _, state := range stands {
		if state == "CHANGES_REQUESTED" {
			return true, nil
		}
	}
	return false, nil
}

// approvals lists the bot's reviews of the pull request that approve it
// and stand: GitHub reports a dismissed one as DISMISSED.
func (c *Client) approvals(ctx context.Context, owner, repo string, number int) ([]*gh.PullRequestReview, error) {
	login, err := c.BotLogin(ctx)
	if err != nil {
		return nil, err
	}
	var out []*gh.PullRequestReview
	for r, err := range c.api.PullRequests.ListReviewsIter(ctx, owner, repo, number, &gh.ListOptions{PerPage: perPage}) {
		if err != nil {
			return nil, fmt.Errorf("github: list reviews on #%d: %w", number, err)
		}
		if r.GetUser().GetLogin() == login && r.GetState() == stateApproved {
			out = append(out, r)
		}
	}
	return out, nil
}

// GetComment implements forge.Client. GitHub resolves a comment by id alone.
func (c *Client) GetComment(ctx context.Context, owner, repo string, _ int, id int64, inline bool) (forge.Comment, error) {
	if inline {
		cm, _, err := c.api.PullRequests.GetComment(ctx, owner, repo, id)
		if err != nil {
			return forge.Comment{}, fmt.Errorf("github: review comment %d: %w", id, err)
		}
		return inlineComment(cm), nil
	}
	cm, _, err := c.api.Issues.GetComment(ctx, owner, repo, id)
	if err != nil {
		return forge.Comment{}, fmt.Errorf("github: comment %d: %w", id, err)
	}
	return conversationComment(cm), nil
}

// ListConversation implements forge.Client.
func (c *Client) ListConversation(ctx context.Context, owner, repo string, number int) ([]forge.Comment, error) {
	opts := &gh.IssueListCommentsOptions{Sort: new("created"), Direction: new("asc"), PerPage: perPage}
	var out []forge.Comment
	for cm, err := range c.api.Issues.ListCommentsIter(ctx, owner, repo, number, opts) {
		if err != nil {
			return nil, fmt.Errorf("github: list comments on #%d: %w", number, err)
		}
		if out = append(out, conversationComment(cm)); len(out) >= tuning.Get().GitHub.MaxListedComments {
			break
		}
	}
	return out, nil
}

// ListInline implements forge.Client.
func (c *Client) ListInline(ctx context.Context, owner, repo string, number int) ([]forge.Comment, error) {
	opts := &gh.PullRequestListCommentsOptions{Sort: "created", Direction: "asc", PerPage: perPage}
	var out []forge.Comment
	for cm, err := range c.api.PullRequests.ListCommentsIter(ctx, owner, repo, number, opts) {
		if err != nil {
			return nil, fmt.Errorf("github: list review comments on #%d: %w", number, err)
		}
		if out = append(out, inlineComment(cm)); len(out) >= tuning.Get().GitHub.MaxListedComments {
			break
		}
	}
	return out, nil
}

// Permission implements forge.Client.
func (c *Client) Permission(ctx context.Context, owner, repo, login string) (forge.Permission, error) {
	level, _, err := c.api.Repositories.GetPermissionLevel(ctx, owner, repo, login)
	if err != nil {
		return "", fmt.Errorf("github: permission of %s on %s/%s: %w", login, owner, repo, err)
	}
	// role_name carries maintain and triage, which permission folds into
	// write and read. A custom repository role puts its own name there, and
	// its base role in permission.
	p := forge.Permission(level.GetRoleName())
	if !p.Valid() {
		p = forge.Permission(level.GetPermission())
	}
	if !p.Valid() {
		return "", fmt.Errorf("github: unrecognized permission %q for %s on %s/%s", p, login, owner, repo)
	}
	return p, nil
}

// ReplyInline implements forge.Client. The reply goes under the thread's
// top-level comment: GitHub takes no replies to replies.
func (c *Client) ReplyInline(ctx context.Context, owner, repo string, number int, to forge.Comment, body string) (int64, error) {
	root := to.ID
	if to.InReplyTo != 0 {
		root = to.InReplyTo
	}
	cm, _, err := c.api.PullRequests.CreateCommentInReplyTo(ctx, owner, repo, number, body, root)
	if err != nil {
		return 0, fmt.Errorf("github: reply to review comment %d: %w", root, err)
	}
	return cm.GetID(), nil
}

// React implements forge.Client.
func (c *Client) React(ctx context.Context, owner, repo string, to forge.Comment, content string) (int64, error) {
	create := c.api.Reactions.CreateIssueCommentReaction
	if to.Inline {
		create = c.api.Reactions.CreatePullRequestCommentReaction
	}
	r, _, err := create(ctx, owner, repo, to.ID, content)
	if err != nil {
		return 0, fmt.Errorf("github: react to comment %d: %w", to.ID, err)
	}
	return r.GetID(), nil
}

// Unreact implements forge.Client.
func (c *Client) Unreact(ctx context.Context, owner, repo string, from forge.Comment, id int64) error {
	remove := c.api.Reactions.DeleteIssueCommentReaction
	if from.Inline {
		remove = c.api.Reactions.DeletePullRequestCommentReaction
	}
	if _, err := remove(ctx, owner, repo, from.ID, id); err != nil {
		return fmt.Errorf("github: remove reaction %d from comment %d: %w", id, from.ID, err)
	}
	return nil
}

// ReactToPullRequest implements forge.Client. A pull request's own
// reactions are its issue's.
func (c *Client) ReactToPullRequest(ctx context.Context, owner, repo string, number int, content string) (int64, error) {
	r, _, err := c.api.Reactions.CreateIssueReaction(ctx, owner, repo, number, content)
	if err != nil {
		return 0, fmt.Errorf("github: react to #%d: %w", number, err)
	}
	return r.GetID(), nil
}

// UnreactToPullRequest implements forge.Client.
func (c *Client) UnreactToPullRequest(ctx context.Context, owner, repo string, number int, id int64) error {
	if _, err := c.api.Reactions.DeleteIssueReaction(ctx, owner, repo, number, id); err != nil {
		return fmt.Errorf("github: remove reaction %d from #%d: %w", id, number, err)
	}
	return nil
}

// Reaction implements forge.Client.
func (c *Client) Reaction(ctx context.Context, owner, repo string, on forge.Comment, content string) (int64, error) {
	list := c.api.Reactions.ListIssueCommentReactionsIter
	if on.Inline {
		list = c.api.Reactions.ListPullRequestCommentReactionsIter
	}
	opts := &gh.ListReactionOptions{Content: content, PerPage: perPage}
	id, err := c.ownReaction(ctx, list(ctx, owner, repo, on.ID, opts))
	if err != nil {
		return 0, fmt.Errorf("github: list reactions on comment %d: %w", on.ID, err)
	}
	return id, nil
}

// PullRequestReaction implements forge.Client. A pull request's own
// reactions are its issue's.
func (c *Client) PullRequestReaction(ctx context.Context, owner, repo string, number int, content string) (int64, error) {
	opts := &gh.ListReactionOptions{Content: content, PerPage: perPage}
	id, err := c.ownReaction(ctx, c.api.Reactions.ListIssueReactionsIter(ctx, owner, repo, number, opts))
	if err != nil {
		return 0, fmt.Errorf("github: list reactions on #%d: %w", number, err)
	}
	return id, nil
}

// ownReaction returns the id of the first of reactions the bot left, 0
// when none is its.
func (c *Client) ownReaction(ctx context.Context, reactions iter.Seq2[*gh.Reaction, error]) (int64, error) {
	login, err := c.BotLogin(ctx)
	if err != nil {
		return 0, err
	}
	for r, err := range reactions {
		if err != nil {
			return 0, err
		}
		if r.GetUser().GetLogin() == login {
			return r.GetID(), nil
		}
	}
	return 0, nil
}

func conversationComment(cm *gh.IssueComment) forge.Comment {
	return forge.Comment{
		ID: cm.GetID(), Author: cm.GetUser().GetLogin(), AuthorIsBot: webhook.IsBot(cm.GetUser().GetType(), cm.GetUser().GetLogin()),
		Body: cm.GetBody(), CreatedAt: cm.GetCreatedAt().Time,
	}
}

func inlineComment(cm *gh.PullRequestComment) forge.Comment {
	return forge.Comment{
		ID: cm.GetID(), Author: cm.GetUser().GetLogin(), AuthorIsBot: webhook.IsBot(cm.GetUser().GetType(), cm.GetUser().GetLogin()),
		Body: cm.GetBody(), CreatedAt: cm.GetCreatedAt().Time,
		Inline: true, Path: cm.GetPath(), Line: cm.GetLine(), Outdated: webhook.Outdated(cm.Line, cm.OriginalLine), InReplyTo: cm.GetInReplyTo(),
		ReactionsUp: cm.GetReactions().GetPlusOne(), ReactionsDown: cm.GetReactions().GetMinusOne(),
	}
}

// ListOpenPullRequests implements forge.Client. GitHub sorts by update
// time server-side, so the walk stops at the first page item older than
// since.
func (c *Client) ListOpenPullRequests(ctx context.Context, owner, repo string, since time.Time) ([]forge.OpenPullRequest, error) {
	opts := &gh.PullRequestListOptions{State: stateOpen, Sort: "updated", Direction: "desc", PerPage: perPage}
	var out []forge.OpenPullRequest
	for pr, err := range c.api.PullRequests.ListIter(ctx, owner, repo, opts) {
		if err != nil {
			return nil, fmt.Errorf("github: list open pull requests of %s/%s: %w", owner, repo, err)
		}
		if pr.GetUpdatedAt().Before(since) {
			break
		}
		out = append(out, openPullRequest(pr))
	}
	return out, nil
}

// PullRequest implements forge.Client.
func (c *Client) PullRequest(ctx context.Context, owner, repo string, number int) (forge.OpenPullRequest, error) {
	pr, resp, err := c.api.PullRequests.Get(ctx, owner, repo, number)
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return forge.OpenPullRequest{}, fmt.Errorf("github: pull request %d of %s/%s: %w", number, owner, repo, forge.ErrNotFound)
	}
	if err != nil {
		return forge.OpenPullRequest{}, fmt.Errorf("github: pull request %d of %s/%s: %w", number, owner, repo, err)
	}
	out := openPullRequest(pr)
	if pr.ClosedAt != nil {
		out.ClosedAt = &pr.ClosedAt.Time
	}
	out.Additions, out.Deletions, out.ChangedFiles = pr.GetAdditions(), pr.GetDeletions(), pr.GetChangedFiles()
	return out, nil
}

func openPullRequest(pr *gh.PullRequest) forge.OpenPullRequest {
	head, base := pr.GetHead(), pr.GetBase()
	out := forge.OpenPullRequest{
		Number: pr.GetNumber(), Title: pr.GetTitle(), Author: pr.GetUser().GetLogin(),
		AuthorIsBot: webhook.IsBot(pr.GetUser().GetType(), pr.GetUser().GetLogin()),
		State:       pr.GetState(), Merged: pr.GetMerged(), Draft: pr.GetDraft(),
		// A deleted fork leaves head.repo null, which is not the base repo
		// either, as the webhook parser rules.
		Fork:    head.GetRepo() == nil || head.GetRepo().GetFullName() != base.GetRepo().GetFullName(),
		HeadRef: head.GetRef(), HeadSHA: head.GetSHA(), BaseRef: base.GetRef(),
		URL: pr.GetHTMLURL(), Body: pr.GetBody(), CreatedAt: pr.GetCreatedAt().Time,
		UpdatedAt: pr.GetUpdatedAt().Time, DefaultBranch: base.GetRepo().GetDefaultBranch(),
	}
	for _, l := range pr.Labels {
		out.Labels = append(out.Labels, webhook.Label{Name: l.GetName(), Color: l.GetColor()})
	}
	return out
}

// SetStatus implements forge.Client.
func (c *Client) SetStatus(ctx context.Context, owner, repo, sha string, state forge.StatusState, description string) error {
	status := gh.RepoStatus{
		State: new(string(state)), Context: new(forge.StatusContext), Description: new(forge.StatusDescription(description)),
	}
	if _, _, err := c.api.Repositories.CreateStatus(ctx, owner, repo, sha, status); err != nil {
		return fmt.Errorf("github: status on %s: %w", sha, err)
	}
	return nil
}
