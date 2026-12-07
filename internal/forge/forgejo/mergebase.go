package forgejo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/home-operations/kritika/internal/tuning"
)

// leftOut turns off a part of a listed commit that costs the forge time to
// work out: its signature's check, its files and their counts.
const leftOut = "false"

// notIn names the commit whose history a listing of commits leaves out.
const notIn = "not"

// MergeBaseSettled implements forge.Client. Forgejo and Gitea work a pull
// request's merge base out on a queue after a push to it or to its base
// branch. Until its turn comes, the pull request reports the merge base from
// before the push. A review against that one takes the commits that the base
// branch gained since for the pull request's own change.
//
// The pull request reports the commits that its head and its base branch
// are at as git has them, whatever the queue did, and every question here
// is about commits by SHA. The forge's own listing of the pull request's
// commits is not asked for: it follows the pushed branch a moment later,
// and Forgejo lists it from the base branch by its bare name, which is a
// tag's where one has that name.
//
// base is a merge base of the two when it is in the history of both and no
// commit that builds on it is. Where the head has as many commits outside
// base's history as outside the base branch's, the two share base's history
// and nothing more. Where it has more, they share more. If one of the two
// is in the history of the other, it is their one merge base, and base is
// from before the push. If neither is, they merged each other, or base is
// from before the push. Then the commits past base on the side that has
// fewer of them are read, and those with base as a parent must not be in
// the other side's history. Neither side is read past MergeBaseCommits.
//
// A base that the pull request reports no more is not the head's either:
// the forge replaced it.
func (c *Client) MergeBaseSettled(ctx context.Context, owner, repo string, number int, base, head string) (bool, error) {
	pr, err := c.pullAt(ctx, owner, repo, number, "", head)
	if err != nil {
		return false, fmt.Errorf("forgejo: merge base of %s/%s#%d: %w", owner, repo, number, err)
	}
	if pr.MergeBase != base {
		return false, nil
	}
	tip := pr.Base.SHA
	if tip == "" {
		return false, fmt.Errorf("forgejo: %s/%s#%d reports no commit of its base branch", owner, repo, number)
	}
	for _, of := range []string{head, tip} {
		within, err := c.inHistory(ctx, owner, repo, base, of)
		if err != nil || !within {
			return false, err
		}
	}
	ahead, err := c.beyond(ctx, owner, repo, head, base)
	if err != nil {
		return false, err
	}
	past, err := c.beyond(ctx, owner, repo, head, tip)
	if err != nil || ahead == past {
		return err == nil, err
	}
	if past == 0 {
		// The head is in the base branch's history, and is their merge base.
		return false, nil
	}
	behind, err := c.beyond(ctx, owner, repo, tip, base)
	// ahead-past commits past base are in both histories, and they are all
	// of the base branch's where it is in the head's history.
	if err != nil || ahead-past == behind {
		return false, err
	}
	from, other, count := head, tip, ahead
	if behind < ahead {
		from, other, count = tip, head, behind
	}
	if limit := tuning.Get().Forgejo.MergeBaseCommits; count > limit {
		return false, fmt.Errorf("forgejo: %s/%s#%d and its base branch are each more than %d commits past %s", owner, repo, number, limit, base)
	}
	query := url.Values{"sha": {from}, notIn: {base}, "stat": {leftOut}, "verification": {leftOut}, "files": {leftOut}}
	commits, err := c.list[listedCommit](ctx, repoPath(owner, repo)+"/commits", query, nil)
	if err != nil {
		return false, fmt.Errorf("forgejo: commits of %s past %s in %s/%s: %w", from, base, owner, repo, err)
	}
	for _, cm := range commits {
		for _, parent := range cm.Parents {
			if parent.SHA != base {
				continue
			}
			within, err := c.inHistory(ctx, owner, repo, cm.SHA, other)
			if err != nil || within {
				return false, err
			}
		}
	}
	return true, nil
}

// inHistory reports whether commit is in the history of tip.
func (c *Client) inHistory(ctx context.Context, owner, repo, commit, tip string) (bool, error) {
	n, err := c.beyond(ctx, owner, repo, commit, tip)
	return err == nil && n == 0, err
}

// beyond is how many commits of commit's history are outside tip's, which
// the first page of them says, of any size.
func (c *Client) beyond(ctx context.Context, owner, repo, commit, tip string) (int, error) {
	query := url.Values{"sha": {commit}, notIn: {tip}, "limit": {"1"}, "stat": {leftOut}, "verification": {leftOut}, "files": {leftOut}}
	path := repoPath(owner, repo) + "/commits?" + query.Encode()
	header, err := c.request(ctx, http.MethodGet, path, nil, &[]listedCommit{})
	if err != nil {
		return 0, fmt.Errorf("forgejo: count the commits of %s outside %s in %s/%s: %w", commit, tip, owner, repo, err)
	}
	total, err := strconv.Atoi(header.Get("X-Total-Count"))
	if err != nil {
		return 0, fmt.Errorf("forgejo: no count of the commits of %s outside %s in %s/%s: %w", commit, tip, owner, repo, err)
	}
	return total, nil
}
