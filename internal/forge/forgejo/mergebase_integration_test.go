//go:build integration

package forgejo

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// laterPages counts the pages of commits after the first that pass through
// it.
type laterPages struct{ read atomic.Int32 }

func (p *laterPages) RoundTrip(r *http.Request) (*http.Response, error) {
	if page, _ := strconv.Atoi(r.URL.Query().Get("page")); page > 1 && strings.HasSuffix(r.URL.Path, "/commits") {
		p.read.Add(1)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// TestMergeBaseSettledIntegration pushes to pull requests on real Gitea and
// Forgejo instances, which work the merge base out some time after: a rebase
// onto the base branch, a merge of it, and a push to a base branch that
// merged the pull request's earlier commits after the pull request merged
// the base branch. It makes sure that a merge base called settled is the pushed
// head's, and that every one settles.
func TestMergeBaseSettledIntegration(t *testing.T) {
	eachForge(t, func(t *testing.T, admin *forgeAdmin) {
		sfx := fmt.Sprintf("%x", time.Now().UnixNano())[8:]
		bot := "bot-" + sfx
		admin.createUser(bot)
		later := &laterPages{}
		c, err := NewGiteaClient(admin.base, admin.token(bot, "read:user", "write:repository", "write:issue"), "", &http.Client{Transport: later})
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
		// branch is a new branch of 22 commits on main: more than the
		// page-capped instance gives in a page.
		branch := func(name string) {
			t.Helper()
			write(name+".txt", name, "main")
			for n := range 21 {
				write(fmt.Sprintf("%s-%02d.txt", name, n), name, "")
			}
		}
		// open is a pull request from such a branch, head.
		open := func(head, base string) int {
			t.Helper()
			branch(head)
			var pr struct{ Number int }
			admin.call(bot, fixturePassword, "POST", repo+"/pulls", map[string]any{"title": head, "head": head, "base": base}, &pr)
			return pr.Number
		}
		tip := func(branch string) string {
			t.Helper()
			sha, _, err := c.BranchTip(t.Context(), bot, "widgets", branch)
			if err != nil {
				t.Fatal(err)
			}
			return sha
		}
		// update brings pull request number up to its base branch, by a
		// rebase onto it or a merge of it. The update does nothing until
		// the forge has counted the base branch's new commit, which it
		// also does some time after the push.
		update := func(t *testing.T, number int, style string) {
			t.Helper()
			before, err := c.PullRequest(t.Context(), bot, "widgets", number)
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
				pr, err := c.PullRequest(t.Context(), bot, "widgets", number)
				if err != nil {
					t.Fatal(err)
				}
				if pr.HeadSHA != before.HeadSHA {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("the %s of pull request %d did not move its head", style, number)
				}
				admin.call(bot, fixturePassword, "POST", fmt.Sprintf("%s/pulls/%d/update?style=%s", repo, number, style), nil, nil)
			}
		}
		// settle waits for pull request number's merge base to be called
		// settled, and makes sure that it is one of want. It returns how
		// many pages of commits after the first that answer read.
		settle := func(t *testing.T, number int, want ...string) int32 {
			t.Helper()
			pr, err := c.PullRequest(t.Context(), bot, "widgets", number)
			if err != nil {
				t.Fatal(err)
			}
			lagged, last := 0, ""
			var lastRefusal error
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the merge base did not settle on one of %v (lagged %d times, last at %s, last refusal: %v)", want, lagged, last, lastRefusal)
				}
				// The merge base is read on both sides of the question.
				// Only one that stood still through it is the one the
				// answer is about.
				base, err := c.MergeBase(t.Context(), bot, "widgets", number, "", pr.HeadSHA)
				if err != nil {
					t.Fatal(err)
				}
				read := later.read.Load()
				settled, refused := c.MergeBaseSettled(t.Context(), bot, "widgets", number, base, pr.HeadSHA)
				after, err := c.MergeBase(t.Context(), bot, "widgets", number, "", pr.HeadSHA)
				if err != nil {
					t.Fatal(err)
				}
				if refused != nil || !settled || base != after {
					lagged, last, lastRefusal = lagged+1, after, refused
					continue
				}
				if !slices.Contains(want, base) {
					t.Fatalf("a settled merge base = %s, want one of %v", base, want)
				}
				t.Logf("settled after %d lagging answers", lagged)
				return later.read.Load() - read
			}
		}

		// Two pull requests from main as it was, which then gains a commit
		// that neither has.
		rebase, merge := open("rebase", "main"), open("merge", "main")
		write("drift.txt", "main", "")
		for number, style := range map[int]string{rebase: "rebase", merge: "merge"} {
			t.Run(style, func(t *testing.T) {
				update(t, number, style)
				settle(t, number, tip("main"))
			})
		}

		// A pull request onto a base branch that shares its name with a
		// tag, which is at the commit before the one that the pull request
		// branched at. Forgejo lists the pull request's commits from the
		// tag, so the base branch's newer commit is among them. Gitea is
		// left out: on a push it also works the merge base out from the
		// tag, and which of its two answers it then reports is a matter of
		// their order.
		t.Run("tagged", func(t *testing.T) {
			if !admin.forgejo {
				t.Skip("Gitea reports a merge base from the tag")
			}
			write("tagged-trunk.txt", "tagged-trunk", "main")
			before := tip("tagged-trunk")
			write("tagged-drift.txt", "tagged-trunk", "")
			write("tagged.txt", "tagged", "tagged-trunk")
			var pr struct{ Number int }
			admin.call(bot, fixturePassword, "POST", repo+"/pulls", map[string]any{"title": "tagged", "head": "tagged", "base": "tagged-trunk"}, &pr)
			admin.call(bot, fixturePassword, "POST", repo+"/tags", map[string]any{"tag_name": "tagged-trunk", "target": before}, nil)
			write("tagged-more.txt", "tagged", "")
			settle(t, pr.Number, tip("tagged-trunk"))
		})

		// A pull request and its base branch, trunk, that merge each other:
		// the head takes trunk's commits, and trunk then takes early, the
		// pull request's commits before its last. Each of the two is a
		// merge base of the head and trunk, and the forge reports one of
		// them. Past either, each side has more commits than the
		// page-capped instance gives in a page.
		t.Run("crossed", func(t *testing.T) {
			branch("trunk")
			number := open("crossed", "trunk")
			admin.call(bot, fixturePassword, "POST", repo+"/branches", map[string]any{"new_branch_name": "early", "old_branch_name": "crossed"}, nil)
			var into struct{ Number int }
			admin.call(bot, fixturePassword, "POST", repo+"/pulls", map[string]any{"title": "trunk", "head": "trunk", "base": "early"}, &into)
			write("crossed-more.txt", "crossed", "")
			bases := []string{tip("trunk"), tip("early")}
			update(t, number, "merge")
			settle(t, number, bases[0])
			update(t, into.Number, "merge")
			if read := settle(t, number, bases...); admin.capped && read == 0 {
				t.Error("the merge base settled without a second page of commits")
			}
		})
	})
}
