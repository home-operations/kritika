package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"

	gh "github.com/google/go-github/v93/github"

	"github.com/home-operations/kritika/internal/forge"
)

// commitOnBranchMutation commits file contents onto a branch. GitHub signs a
// commit made this way and marks it verified, and refuses it when the branch
// no longer points at expectedHeadOid.
const commitOnBranchMutation = `mutation($input: CreateCommitOnBranchInput!) {
  createCommitOnBranch(input: $input) { commit { oid } }
}`

// refusal reports whether a GraphQL error of type t refused the commit
// outright: STALE_DATA is a branch that no longer points at the parent, and
// FORBIDDEN a commit that the installation may not make, as one changing a
// workflow file.
func refusal(t string) bool { return t == "STALE_DATA" || t == "FORBIDDEN" }

// CommitFiles implements forge.Client. An answer with an error that refusal
// names made no commit. The message's first line is the commit's headline.
// The commit ends with a Signed-off-by line of the App's bot, for a
// repository that checks for one (DCO).
func (c *Client) CommitFiles(
	ctx context.Context, owner, repo, branch, parent, message string, files []forge.FileChange,
) (string, error) {
	// The mutation is not sent until the bot is known, so a failure to know
	// it made no commit.
	login, err := c.BotLogin(ctx)
	if err != nil {
		return "", fmt.Errorf("github: commit to %s of %s/%s: %w: %w", branch, owner, repo, forge.ErrCommitRefused, err)
	}
	bot, _, err := c.api.Users.Get(ctx, login)
	if err != nil {
		return "", fmt.Errorf("github: commit to %s of %s/%s: read %s: %w: %w", branch, owner, repo, login, forge.ErrCommitRefused, err)
	}
	headline, body, _ := strings.Cut(message, "\n")
	signoff := fmt.Sprintf("Signed-off-by: %s <%d+%s@users.noreply.github.com>", login, bot.GetID(), login)
	additions := make([]map[string]string, len(files))
	for i, f := range files {
		additions[i] = map[string]string{"path": f.Path, "contents": base64.StdEncoding.EncodeToString(f.Content)}
	}
	input := map[string]any{
		"branch":          map[string]string{"repositoryNameWithOwner": owner + "/" + repo, "branchName": branch},
		"expectedHeadOid": parent,
		"message":         map[string]string{"headline": headline, "body": strings.TrimSpace(strings.TrimSpace(body) + "\n\n" + signoff)},
		"fileChanges":     map[string]any{"additions": additions},
	}
	var out struct {
		CreateCommitOnBranch struct {
			Commit struct {
				OID string `json:"oid"`
			} `json:"commit"`
		} `json:"createCommitOnBranch"`
	}
	if err := c.graphql(ctx, commitOnBranchMutation, map[string]any{"input": input}, &out); err != nil {
		if ae, ok := errors.AsType[*answeredError](err); ok && slices.ContainsFunc(ae.types, refusal) {
			return "", fmt.Errorf("github: commit to %s of %s/%s: %w: %w", branch, owner, repo, forge.ErrCommitRefused, err)
		}
		return "", fmt.Errorf("github: commit to %s of %s/%s: %w", branch, owner, repo, err)
	}
	if out.CreateCommitOnBranch.Commit.OID == "" {
		return "", fmt.Errorf("github: commit to %s of %s/%s: no commit in the response", branch, owner, repo)
	}
	return out.CreateCommitOnBranch.Commit.OID, nil
}

// stateOpen is GitHub's state of an open pull request.
const stateOpen = "open"

// OpenPullRequestsFrom implements forge.Client. Two pull requests are enough
// to tell a branch that more than one shares, so it reads one page.
func (c *Client) OpenPullRequestsFrom(ctx context.Context, owner, repo, branch string) ([]int, error) {
	prs, _, err := c.api.PullRequests.List(ctx, owner, repo, &gh.PullRequestListOptions{
		State: stateOpen, Head: owner + ":" + branch, PerPage: perPage,
	})
	if err != nil {
		return nil, fmt.Errorf("github: open pull requests from %s of %s/%s: %w", branch, owner, repo, err)
	}
	numbers := make([]int, len(prs))
	for i, pr := range prs {
		numbers[i] = pr.GetNumber()
	}
	return numbers, nil
}

// Commit implements forge.Client.
func (c *Client) Commit(ctx context.Context, owner, repo, sha string) (forge.CommitInfo, error) {
	rc, _, err := c.api.Repositories.GetCommit(ctx, owner, repo, sha, nil)
	if err != nil {
		return forge.CommitInfo{}, fmt.Errorf("github: commit %s of %s/%s: %w", sha, owner, repo, err)
	}
	subject, _, _ := strings.Cut(rc.GetCommit().GetMessage(), "\n")
	info := forge.CommitInfo{Subject: strings.TrimSpace(subject), Author: rc.GetAuthor().GetLogin()}
	for _, parent := range rc.Parents {
		info.Parents = append(info.Parents, parent.GetSHA())
	}
	return info, nil
}
