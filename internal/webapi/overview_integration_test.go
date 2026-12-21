//go:build integration

package webapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/tuning"
)

// testOverview makes sure that the instance's lists merge only the accounts
// that the caller can read, and that an account's hold its own alone.
func testOverview(t *testing.T, e *apiEnv) {
	e.exec(`INSERT INTO problems (account_id, kind, error, last_seen_at) VALUES ($1, 'poll', '401 of a', now() - interval '2 minutes'),
		($2, 'poll', '401 of b', now() - interval '1 minute'), ($2, 'repository_sync', 'long over', now() - interval '30 days')`,
		e.a.accountID, e.b.accountID)
	e.exec(`INSERT INTO problems (account_id, kind, pull_request_id, review_id, error) VALUES ($1, $2, $3, $4, '403 on the thread')`,
		e.a.accountID, store.ProblemInlineComments, e.a.prID, e.a.reviewID)
	e.exec(`INSERT INTO followups (account_id, pull_request_id, comment_id, author, status, reason, created_at)
		VALUES ($1, $2, 5150, 'dave', 'failed', 'model timed out', now() - interval '3 minutes')`, e.a.accountID, e.a.prID)
	doc := e.scalar(`SELECT repo_files::text FROM context_packs WHERE runner_run_id = $1`, e.b.runID)
	e.exec(`UPDATE context_packs SET repo_files = jsonb_build_object('.kritika.yaml', 'rules: ['::text) WHERE runner_run_id = $1`, e.b.runID)
	t.Cleanup(func() {
		e.exec(`DELETE FROM problems WHERE account_id IN ($1, $2)`, e.a.accountID, e.b.accountID)
		e.exec(`DELETE FROM followups WHERE comment_id = 5150`)
		e.exec(`UPDATE context_packs SET repo_files = $1::jsonb WHERE runner_run_id = $2`, doc, e.b.runID)
	})
	ofA := []string{"github/wa inline_comments wa/one#7", "github/wa poll", "github/wa followup wa/one#7 5150"}
	const ofB, config = "github/wb poll", "github/wb config wb/one"
	for _, tc := range []struct {
		who, path string
		accounts  []string
		problems  []string
	}{
		{"member-a", "/api/v1", []string{"github/wa"}, ofA},
		{"member-b", "/api/v1", []string{"github/wb"}, []string{ofB, config}},
		{"admin", "/api/v1", []string{"github/wa", "github/wb"}, []string{ofA[0], ofB, ofA[1], ofA[2], config}},
		{"admin", "/api/v1/accounts/github/wa", []string{"github/wa"}, ofA},
		{"member-b", "/api/v1/accounts/github/wb", []string{"github/wb"}, []string{ofB, config}},
	} {
		t.Run(tc.who+" "+tc.path, func(t *testing.T) {
			status, body := e.getBody(tc.who, tc.path+"/activity")
			var a Activity
			if err := json.Unmarshal(body, &a); err != nil || status != 200 {
				t.Fatalf("activity: %d %s (%v)", status, body, err)
			}
			seen := map[string]bool{}
			for _, v := range a.Reviews {
				seen[v.Account] = true
				if v.Findings != (SeverityCounts{P0: 1, P2: 1}) || v.Status != store.ReviewCompleted {
					t.Errorf("review = %+v", v)
				}
			}
			if len(a.Reviews) != len(tc.accounts) || len(a.IndexRuns) != len(tc.accounts) || len(a.Findings) != 2*len(tc.accounts) {
				t.Errorf("activity = %s, want each of %v", body, tc.accounts)
			}
			for _, account := range tc.accounts {
				if !seen[account] {
					t.Errorf("no review of %s in %s", account, body)
				}
			}
			// The seeded pull requests have no opening time.
			if a.Pulls == nil || len(a.Pulls) != 0 {
				t.Errorf("pulls = %+v, want an empty list", a.Pulls)
			}

			status, body = e.getBody(tc.who, tc.path+"/problems")
			var problems []Problem
			if err := json.Unmarshal(body, &problems); err != nil || status != 200 {
				t.Fatalf("problems: %d %s (%v)", status, body, err)
			}
			got := make([]string, len(problems))
			for i, p := range problems {
				got[i] = strings.TrimSpace(fmt.Sprintf("%s %s %s", p.Account, p.Kind, p.Repository))
				if p.Pull != nil {
					got[i] += fmt.Sprintf(" %s#%d", p.Pull.Repository, p.Pull.Number)
				}
				if p.CommentID != 0 {
					got[i] += fmt.Sprintf(" %d", p.CommentID)
				}
			}
			if strings.Join(got, "\n") != strings.Join(tc.problems, "\n") {
				t.Errorf("problems =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.problems, "\n"))
			}
		})
	}
	t.Run("more problems than a page of a list holds are all served", func(t *testing.T) {
		more := tuning.Get().WebAPI.DefaultLimit + 1
		e.exec(`INSERT INTO problems (account_id, kind, error) SELECT $1, 'kind-' || n, 'refused' FROM generate_series(1, $2::int) n`,
			e.a.accountID, more)
		_, body := e.getBody("member-a", "/api/v1/problems")
		var problems []Problem
		if err := json.Unmarshal(body, &problems); err != nil || len(problems) != more+len(ofA) {
			t.Errorf("%d problems (%v), want %d", len(problems), err, more+len(ofA))
		}
	})
	for _, path := range []string{"/activity", "/problems"} {
		if status, _ := e.getBody("nobody", "/api/v1"+path); status != 401 {
			t.Errorf("anonymous %s = %d", path, status)
		}
		if status, _ := e.getBody("member-a", "/api/v1/accounts/github/wb"+path); status != 404 {
			t.Errorf("another account's %s = %d", path, status)
		}
	}
}
