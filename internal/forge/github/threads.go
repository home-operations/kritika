package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	gh "github.com/google/go-github/v93/github"

	"github.com/home-operations/kritika/internal/retryafter"
	"github.com/home-operations/kritika/internal/textcut"
	"github.com/home-operations/kritika/internal/tuning"
)

// Review threads are GraphQL-only on GitHub: REST knows the comments but
// not the thread that groups them, nor its resolved state.

var threadsQuery = fmt.Sprintf(`query($owner: String!, $repo: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      reviewThreads(first: %[1]d, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes { id isResolved comments(first: %[1]d) { nodes { databaseId author { login } } } }
      }
    }
  }
}`, perPage)

const resolveThreadMutation = `mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { isResolved } } }`

// reviewThread holds the state and authors of a review thread.
type reviewThread struct {
	ID         string `json:"id"`
	IsResolved bool   `json:"isResolved"`
	Comments   struct {
		Nodes []struct {
			DatabaseID int64 `json:"databaseId"`
			Author     struct {
				Login string `json:"login"`
			} `json:"author"`
		} `json:"nodes"`
	} `json:"comments"`
}

// ThreadResolved implements forge.Client.
func (c *Client) ThreadResolved(ctx context.Context, owner, repo string, number int, id int64) (bool, bool, error) {
	thread, err := c.findThread(ctx, owner, repo, number, id)
	if err != nil {
		return false, false, fmt.Errorf("github: read the thread of comment %d: %w", id, err)
	}
	if thread == nil {
		return false, false, nil
	}
	return thread.IsResolved, true, nil
}

// ResolveThread implements forge.Client. GitHub lets an App resolve a thread
// only with write access to the repository's contents, whatever its access to
// pull requests. So an installation without it resolves nothing.
func (c *Client) ResolveThread(ctx context.Context, owner, repo string, number int, id int64, onlyOwn bool) (bool, error) {
	can, err := c.tokens.CanWriteContents(ctx)
	if err != nil {
		return false, err
	}
	if !can {
		return false, nil
	}
	login, err := c.BotLogin(ctx)
	if err != nil {
		return false, err
	}
	thread, err := c.findThread(ctx, owner, repo, number, id)
	if err != nil {
		return false, fmt.Errorf("github: find the thread of comment %d: %w", id, err)
	}
	if thread == nil || thread.IsResolved {
		return false, nil
	}
	for _, cm := range thread.Comments.Nodes {
		if onlyOwn && !sameLogin(cm.Author.Login, login) {
			return false, nil
		}
	}
	var out struct {
		ResolveReviewThread struct {
			Thread struct {
				IsResolved bool `json:"isResolved"`
			} `json:"thread"`
		} `json:"resolveReviewThread"`
	}
	if err := c.graphql(ctx, resolveThreadMutation, map[string]any{"id": thread.ID}, &out); err != nil {
		return false, fmt.Errorf("github: resolve the thread of comment %d: %w", id, err)
	}
	return out.ResolveReviewThread.Thread.IsResolved, nil
}

// ThreadsResolved implements forge.Client, under the ids of all of a
// thread's comments: GraphQL knows the thread, REST the comments.
func (c *Client) ThreadsResolved(ctx context.Context, owner, repo string, number int) (map[int64]bool, error) {
	states := map[int64]bool{}
	err := c.eachThread(ctx, owner, repo, number, func(t *reviewThread) bool {
		for _, cm := range t.Comments.Nodes {
			states[cm.DatabaseID] = t.IsResolved
		}
		return false
	})
	if err != nil {
		return nil, fmt.Errorf("github: read the threads of #%d: %w", number, err)
	}
	return states, nil
}

// findThread pages through the pull request's review threads for the one
// holding comment id, nil when none does.
func (c *Client) findThread(ctx context.Context, owner, repo string, number int, id int64) (*reviewThread, error) {
	var found *reviewThread
	err := c.eachThread(ctx, owner, repo, number, func(t *reviewThread) bool {
		for _, cm := range t.Comments.Nodes {
			if cm.DatabaseID == id {
				found = t
				return true
			}
		}
		return false
	})
	return found, err
}

// eachThread pages through the pull request's review threads, calling visit
// on each until it returns true.
func (c *Client) eachThread(ctx context.Context, owner, repo string, number int, visit func(*reviewThread) bool) error {
	var after *string
	for {
		var out struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []reviewThread `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		vars := map[string]any{"owner": owner, "repo": repo, "number": number, "after": after}
		if err := c.graphql(ctx, threadsQuery, vars, &out); err != nil {
			return err
		}
		threads := out.Repository.PullRequest.ReviewThreads
		for i := range threads.Nodes {
			if visit(&threads.Nodes[i]) {
				return nil
			}
		}
		if !threads.PageInfo.HasNextPage {
			return nil
		}
		after = &threads.PageInfo.EndCursor
	}
}

// sameLogin compares a GraphQL author login, which names a bot by its slug
// alone, with a REST login, which suffixes "[bot]".
func sameLogin(a, b string) bool {
	return strings.EqualFold(strings.TrimSuffix(a, "[bot]"), strings.TrimSuffix(b, "[bot]"))
}

// graphql posts one query with its variables through the installation's
// authenticated client and decodes data into out. A response with errors is
// an error.
func (c *Client) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphqlURL(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.api.Client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(tuning.Get().GitHub.MaxGraphQLBody)))
	if err != nil {
		return err
	}
	var env struct {
		DocumentationURL string          `json:"documentation_url"`
		Data             json.RawMessage `json:"data"`
		Errors           []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	err = json.Unmarshal(raw, &env)
	limited := strings.HasSuffix(env.DocumentationURL, "secondary-rate-limits") ||
		strings.HasSuffix(env.DocumentationURL, "#abuse-rate-limits")
	msgs, types := make([]string, len(env.Errors)), make([]string, len(env.Errors))
	for i, e := range env.Errors {
		msgs[i], types[i] = e.Message, e.Type
		limited = limited || e.Type == "RATE_LIMITED"
	}
	if resp.StatusCode != http.StatusOK {
		// The body is kept for the message: a refusal's own words say why.
		// Without the cut, a proxy's error page in full is the job's last
		// error.
		quoted := textcut.Prefix(strings.TrimSpace(string(raw)), int(tuning.Get().GitHub.MaxGraphQLErrorBytes))
		message := fmt.Sprintf("graphql: %s: %s", resp.Status, quoted)
		return graphqlError(resp, message, limited)
	}
	if err != nil {
		return fmt.Errorf("graphql: decode response: %w", err)
	}
	if len(env.Errors) > 0 && !limited {
		return &answeredError{message: "graphql: " + strings.Join(msgs, "; "), types: types}
	}
	if len(env.Errors) > 0 {
		return graphqlError(resp, "graphql: "+strings.Join(msgs, "; "), limited)
	}
	if len(env.Data) == 0 {
		return errors.New("graphql: no data")
	}
	return json.Unmarshal(env.Data, out)
}

// answeredError is a GraphQL request that GitHub answered with errors, of
// the types types. An error during execution can follow an operation's side
// effect, so only an error's type says that the operation did not run.
type answeredError struct {
	message string
	types   []string
}

func (e *answeredError) Error() string { return e.message }

// GraphQL reports limits in HTTP 200 responses too. Use the REST client's
// error types so worker retries and final-attempt handling share one policy.
func graphqlError(resp *http.Response, message string, limited bool) error {
	if resp.StatusCode == http.StatusOK && !limited {
		return errors.New(message)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return errors.New(message)
	}
	if wait, ok := retryafter.Parse(resp.Header.Get(retryafter.Header), time.Now()); ok {
		return &gh.AbuseRateLimitError{Response: resp, Message: message, RetryAfter: &wait}
	}
	if resp.Header.Get(retryafter.RateLimitRemaining) == "0" {
		if epoch, err := strconv.ParseInt(resp.Header.Get(retryafter.RateLimitReset), 10, 64); err == nil {
			return &gh.RateLimitError{
				Response: resp, Message: message, Rate: gh.Rate{Reset: gh.Timestamp{Time: time.Unix(epoch, 0)}},
			}
		}
		limited = true
	}
	if limited || resp.StatusCode == http.StatusTooManyRequests {
		return &gh.AbuseRateLimitError{Response: resp, Message: message}
	}
	return errors.New(message)
}

// graphqlURL is the GraphQL endpoint beside the REST base the client was
// built with: GitHub's own, or an Enterprise host's /api/graphql.
func (c *Client) graphqlURL() string {
	base, err := url.Parse(c.api.BaseURL())
	if err != nil || base.Host == tuning.GitHubAPIHost {
		return tuning.GitHubAPIURL + "/graphql"
	}
	return base.Scheme + "://" + base.Host + "/api/graphql"
}
