package github

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/forge"
)

// TestCommitFiles: the files go to the branch in one signed-off commit on
// the parent asked for, and GitHub's refusal is an error.
func TestCommitFiles(t *testing.T) {
	t.Run("commits", func(t *testing.T) {
		f, c := newFakeAPI(t)
		c.login = "kritika[bot]"
		f.reply("GET /api/v3/users/kritika[bot]", 200, `{"login":"kritika[bot]","id":42}`)
		f.reply("POST /api/graphql", 200, `{"data":{"createCommitOnBranch":{"commit":{"oid":"c0ffee"}}}}`)
		sha, err := c.CommitFiles(t.Context(), "o", "r", "feature", "abc123", "fix: apply suggested fixes\n\n- a.go:3 x",
			[]forge.FileChange{{Path: "a.go", Content: []byte("package a\n")}})
		if err != nil || sha != "c0ffee" {
			t.Fatalf("CommitFiles = %q, %v", sha, err)
		}
		body, _ := f.bodies["POST /api/graphql"].(map[string]any)
		input, _ := body["variables"].(map[string]any)["input"].(map[string]any)
		branch, _ := input["branch"].(map[string]any)
		message, _ := input["message"].(map[string]any)
		additions, _ := input["fileChanges"].(map[string]any)["additions"].([]any)
		if branch["repositoryNameWithOwner"] != "o/r" || branch["branchName"] != "feature" || input["expectedHeadOid"] != "abc123" {
			t.Fatalf("input = %v", input)
		}
		if message["headline"] != "fix: apply suggested fixes" ||
			message["body"] != "- a.go:3 x\n\nSigned-off-by: kritika[bot] <42+kritika[bot]@users.noreply.github.com>" {
			t.Fatalf("message = %v", message)
		}
		if len(additions) != 1 || additions[0].(map[string]any)["path"] != "a.go" ||
			additions[0].(map[string]any)["contents"] != base64.StdEncoding.EncodeToString([]byte("package a\n")) {
			t.Fatalf("additions = %v", additions)
		}
	})
	t.Run("a moved branch is refused", func(t *testing.T) {
		f, c := newFakeAPI(t)
		c.login = "kritika[bot]"
		f.reply("GET /api/v3/users/kritika[bot]", 200, `{"login":"kritika[bot]","id":42}`)
		f.reply("POST /api/graphql", 200, `{"errors":[{"type":"STALE_DATA","message":"Expected branch to point to \"abc123\" but it did not."}]}`)
		_, err := c.CommitFiles(t.Context(), "o", "r", "feature", "abc123", "fix", []forge.FileChange{{Path: "a.go"}})
		if !errors.Is(err, forge.ErrCommitRefused) || !strings.Contains(err.Error(), "Expected branch to point to") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a bot that cannot be read makes no commit", func(t *testing.T) {
		f, c := newFakeAPI(t)
		c.login = "kritika[bot]"
		f.reply("GET /api/v3/users/kritika[bot]", 502, `bad gateway`)
		_, err := c.CommitFiles(t.Context(), "o", "r", "feature", "abc123", "fix", []forge.FileChange{{Path: "a.go"}})
		if !errors.Is(err, forge.ErrCommitRefused) || f.saw("POST /api/graphql") {
			t.Fatalf("err = %v, mutation sent %v", err, f.saw("POST /api/graphql"))
		}
	})
	t.Run("an error during execution leaves the commit unknown", func(t *testing.T) {
		f, c := newFakeAPI(t)
		c.login = "kritika[bot]"
		f.reply("GET /api/v3/users/kritika[bot]", 200, `{"login":"kritika[bot]","id":42}`)
		f.reply("POST /api/graphql", 200, `{"data":{"createCommitOnBranch":null},"errors":[{"message":"Something went wrong"}]}`)
		_, err := c.CommitFiles(t.Context(), "o", "r", "feature", "abc123", "fix", []forge.FileChange{{Path: "a.go"}})
		if err == nil || errors.Is(err, forge.ErrCommitRefused) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a failure without an answer leaves the commit unknown", func(t *testing.T) {
		f, c := newFakeAPI(t)
		c.login = "kritika[bot]"
		f.reply("GET /api/v3/users/kritika[bot]", 200, `{"login":"kritika[bot]","id":42}`)
		f.reply("POST /api/graphql", 502, `bad gateway`)
		_, err := c.CommitFiles(t.Context(), "o", "r", "feature", "abc123", "fix", []forge.FileChange{{Path: "a.go"}})
		if err == nil || errors.Is(err, forge.ErrCommitRefused) {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestOpenPullRequestsFrom: the open pull requests of a branch are read by
// the branch's owner and name.
func TestOpenPullRequestsFrom(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/pulls", 200, `[{"number":7},{"number":9}]`)
	got, err := c.OpenPullRequestsFrom(t.Context(), "o", "r", "feature")
	if err != nil || len(got) != 2 || got[0] != 7 || got[1] != 9 {
		t.Fatalf("OpenPullRequestsFrom = %v, %v", got, err)
	}
	if !f.saw("GET /api/v3/repos/o/r/pulls?head=o%3Afeature&per_page=100&state=open") {
		t.Fatalf("requests = %v", f.requests)
	}
}

// TestCommit: a commit says its subject, its parents and its author.
func TestCommit(t *testing.T) {
	f, c := newFakeAPI(t)
	f.reply("GET /api/v3/repos/o/r/commits/c0ffee", 200,
		`{"sha":"c0ffee","commit":{"message":"fix: x\n\nbody"},"author":{"login":"kritika[bot]"},"parents":[{"sha":"abc"}]}`)
	got, err := c.Commit(t.Context(), "o", "r", "c0ffee")
	if err != nil || got.Subject != "fix: x" || got.Author != "kritika[bot]" || len(got.Parents) != 1 || got.Parents[0] != "abc" {
		t.Fatalf("Commit = %+v, %v", got, err)
	}
}
