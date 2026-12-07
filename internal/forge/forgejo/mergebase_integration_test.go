//go:build integration

package forgejo

import (
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/home-operations/kritika/internal/tuning"
)

// TestMergeBaseSettledIntegration pushes to pull requests on real Gitea and
// Forgejo instances, which work the merge base out some time after: a rebase
// onto the base branch, and a merge of it. It makes sure that a merge base
// called settled is the pushed head's, and that every one settles, both by
// the pull request's commits and by counts of them.
func TestMergeBaseSettledIntegration(t *testing.T) {
	eachForge(t, func(t *testing.T, admin *forgeAdmin) {
		sfx := fmt.Sprintf("%x", time.Now().UnixNano())[8:]
		bot := "bot-" + sfx
		admin.createUser(bot)
		c, err := NewGiteaClient(admin.base, admin.token(bot, "read:user", "write:repository", "write:issue"), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		repo := "/repos/" + bot + "/widgets"
		admin.call(bot, fixturePassword, "POST", "/user/repos", map[string]any{"name": "widgets", "auto_init": true, "default_branch": "main"}, nil)
		write := func(path, branch, from string) {
			t.Helper()
			body := map[string]any{"content": base64.StdEncoding.EncodeToString([]byte(path)), "message": path, "branch": branch}
			if from != "" {
				body["branch"], body["new_branch"] = from, branch
			}
			admin.call(bot, fixturePassword, "POST", repo+"/contents/"+path, body, nil)
		}
		// Pull requests from the base branch as it was, which then gains a
		// commit that none has. Each has more commits than the page-capped
		// instance gives in a page, so the commit whose parent is the merge
		// base is on a later page than the head. The counted ones have
		// more commits than the bound that they are then judged under.
		type pull struct {
			style   string
			counted bool
		}
		pulls := []pull{{style: "rebase"}, {style: "merge"}, {style: "rebase", counted: true}, {style: "merge", counted: true}}
		branch := func(p pull) string {
			if p.counted {
				return p.style + "-counted"
			}
			return p.style
		}
		for _, p := range pulls {
			name := branch(p)
			write(name+".txt", name, "main")
			for n := range 21 {
				write(fmt.Sprintf("%s-%02d.txt", name, n), name, "")
			}
			admin.call(bot, fixturePassword, "POST", repo+"/pulls", map[string]any{"title": name, "head": name, "base": "main"}, nil)
		}
		write("drift.txt", "main", "")
		tip, _, err := c.BranchTip(t.Context(), bot, "widgets", "main")
		if err != nil {
			t.Fatal(err)
		}
		for i, p := range pulls {
			t.Run(branch(p), func(t *testing.T) {
				number, style := i+1, p.style
				if p.counted {
					tuning.Override(t, func(v *tuning.Values) { v.Forgejo.MergeBaseCommits = 10 })
				}
				before, err := c.PullRequest(t.Context(), bot, "widgets", number)
				if err != nil {
					t.Fatal(err)
				}
				lagged := 0
				var lastRefusal error
				for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("the merge base did not settle on %s (lagged %d times, last refusal: %v)", tip, lagged, lastRefusal)
					}
					pr, err := c.PullRequest(t.Context(), bot, "widgets", number)
					if err != nil {
						t.Fatal(err)
					}
					if pr.HeadSHA == before.HeadSHA {
						// The update does nothing until the forge has counted
						// the base branch's new commit, which it also does
						// some time after the push.
						admin.call(bot, fixturePassword, "POST", fmt.Sprintf("%s/pulls/%d/update?style=%s", repo, number, style), nil, nil)
						continue
					}
					// The merge base is read on both sides of the question.
					// Only one that stood still through it is the one the
					// answer is about.
					base, err := c.MergeBase(t.Context(), bot, "widgets", number, "main", pr.HeadSHA)
					if err != nil {
						t.Fatal(err)
					}
					// The client refuses a head that the pull request moved
					// on from.
					settled, refused := c.MergeBaseSettled(t.Context(), bot, "widgets", number, base, pr.HeadSHA)
					after, err := c.MergeBase(t.Context(), bot, "widgets", number, "main", pr.HeadSHA)
					if err != nil {
						t.Fatal(err)
					}
					if refused != nil || !settled || base != after {
						lagged, lastRefusal = lagged+1, refused
						continue
					}
					if base != tip {
						t.Fatalf("a settled merge base = %s, want the base branch's tip %s", base, tip)
					}
					t.Logf("settled after %d lagging answers", lagged)
					return
				}
			})
		}
	})
}
