package forgejo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/home-operations/kritika/internal/tuning"
)

// leftOut turns off a part of a listed commit that costs the forge time to
// work out: its signature's check, its files and their counts.
const leftOut = "false"

// MergeBaseSettled implements forge.Client. Forgejo and Gitea work a pull
// request's merge base out on a queue after a push to it or to its base
// branch. Until its turn comes, the pull request reports the merge base from
// before the push. A review against that one takes the commits that the base
// branch gained since for the pull request's own change.
//
// The pull request's commits are listed from git as it stands, whatever the
// queue did: the commits of the head's history that are outside the merge
// base's. So a merge base in step with them is none of them, is a parent of
// one of them, and has every other such parent in its history. The git ref
// that they are listed from follows the pushed branch a moment later. Until
// it does, head is not among them, or is one that another of them builds on,
// as after a push that took the branch back to an earlier commit.
//
// base is the merge base that the pull request must still report. A pull
// request with more commits than MergeBaseCommits is taken at the forge's
// word.
func (c *Client) MergeBaseSettled(ctx context.Context, owner, repo string, number int, base, head string) (bool, error) {
	if _, err := c.pullAt(ctx, owner, repo, number, base, head); err != nil {
		return false, fmt.Errorf("forgejo: merge base of %s/%s#%d: %w", owner, repo, number, err)
	}
	limit, read := tuning.Get().Forgejo.MergeBaseCommits, 0
	commits, err := c.list(ctx, fmt.Sprintf("%s/pulls/%d/commits", repoPath(owner, repo), number),
		url.Values{"verification": {leftOut}, "files": {leftOut}}, func(listedCommit) bool {
			read++
			return read > limit
		})
	if err != nil {
		return false, fmt.Errorf("forgejo: commits of %s/%s#%d: %w", owner, repo, number, err)
	}
	if read > limit {
		return true, nil
	}
	if len(commits) == 0 {
		// The head is in the base branch, where it is its own merge base.
		return base == head, nil
	}
	listed := make(map[string]bool, len(commits))
	for _, cm := range commits {
		listed[cm.SHA] = true
	}
	if !listed[head] {
		return false, nil
	}
	var outside []string
	for _, cm := range commits {
		for _, parent := range cm.Parents {
			if parent.SHA == head {
				return false, nil
			}
			if !listed[parent.SHA] && !slices.Contains(outside, parent.SHA) {
				outside = append(outside, parent.SHA)
			}
		}
	}
	if !slices.Contains(outside, base) {
		return false, nil
	}
	for _, parent := range outside {
		if parent == base {
			continue
		}
		within, err := c.inHistory(ctx, owner, repo, parent, base)
		if err != nil || !within {
			return false, err
		}
	}
	return true, nil
}

// inHistory reports whether commit is in the history of tip. It asks for one
// commit of commit's history that is outside tip's, and there is none.
func (c *Client) inHistory(ctx context.Context, owner, repo, commit, tip string) (bool, error) {
	q := url.Values{
		"sha": {commit}, "not": {tip}, "limit": {"1"},
		"stat": {leftOut}, "verification": {leftOut}, "files": {leftOut},
	}
	var beyond []listedCommit
	if err := c.do(ctx, http.MethodGet, repoPath(owner, repo)+"/commits?"+q.Encode(), nil, &beyond); err != nil {
		return false, fmt.Errorf("forgejo: commits of %s outside %s in %s/%s: %w", commit, tip, owner, repo, err)
	}
	return len(beyond) == 0, nil
}
