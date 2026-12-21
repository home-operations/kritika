//go:build integration

package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/tuning"
)

// TestProblems makes sure that a problem met again counts on its row, that a
// pull request's is hidden once a newer review of it completes, that an
// account's own is cleared, and that another account reads none of them.
func TestProblems(t *testing.T) {
	s := openStore(t)
	ctx := t.Context()
	if err := s.ApplyConfig(ctx, parse(t, twoAccounts)); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	listRepos(t, s, "alpha", "alpha/problems")
	alpha, beta := accountID(t, s, "alpha"), accountID(t, s, "beta")
	tuning.Override(t, func(v *tuning.Values) { v.Store.ErrorTextChars = 12 })
	in := func(account string, fn func(tx pgx.Tx) error) {
		t.Helper()
		if err := s.WithAccount(ctx, account, fn); err != nil {
			t.Fatal(err)
		}
	}
	var pr, review string
	in(alpha, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO pull_requests (account_id, repository_id, number, title, head_sha)
			SELECT $1, id, 7, 'Add widgets', 'h' FROM repositories WHERE account_id = $1 AND name = 'alpha/problems' RETURNING id`, alpha).Scan(&pr); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO reviews (account_id, pull_request_id, head_sha, status, created_at)
			VALUES ($1, $2, 'h', 'completed', now() - interval '1 hour') RETURNING id`, alpha, pr).Scan(&review)
	})
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM problems WHERE account_id = $1`,
			`DELETE FROM reviews WHERE pull_request_id IN (SELECT p.id FROM pull_requests p JOIN repositories r ON r.id = p.repository_id
				WHERE r.account_id = $1 AND r.name = 'alpha/problems')`,
			`DELETE FROM pull_requests USING repositories r WHERE r.id = repository_id AND r.account_id = $1 AND r.name = 'alpha/problems'`,
			`DELETE FROM repositories WHERE account_id = $1 AND name = 'alpha/problems'`} {
			if _, err := s.owner.Exec(context.Background(), q, alpha); err != nil {
				t.Error(err)
			}
		}
	})
	record := func(problems ...Problem) {
		t.Helper()
		// One transaction each: rows are listed by the time they were last seen.
		for _, p := range problems {
			in(alpha, func(tx pgx.Tx) error { return RecordProblem(ctx, tx, alpha, p) })
		}
	}
	list := func(account string) string {
		t.Helper()
		var out []string
		in(account, func(tx pgx.Tx) error {
			rows, err := ListProblems(ctx, tx, time.Now().Add(-time.Hour), 10)
			for _, r := range rows {
				at := ""
				if r.PullRequest != nil {
					at = fmt.Sprintf(" %s#%d", r.PullRequest.Repository, r.PullRequest.Number)
				}
				out = append(out, fmt.Sprintf("%s x%d%s %s", r.Kind, r.Count, at, r.Error))
			}
			return err
		})
		return strings.Join(out, ", ")
	}

	record(
		Problem{Kind: ProblemPoll, Error: "401"},
		Problem{Kind: ProblemInlineComments, PullRequestID: pr, ReviewID: review, Error: "first"},
		Problem{Kind: ProblemCommitStatus, PullRequestID: pr, Error: "403"},
		Problem{Kind: ProblemInlineComments, PullRequestID: pr, ReviewID: review, Error: "cut after twelve"},
		Problem{Kind: ProblemPoll, Error: "502"},
	)
	want := "poll x2 502, inline_comments x2 alpha/problems#7 cut after tw, commit_status x1 alpha/problems#7 403"
	if got := list(alpha); got != want {
		t.Fatalf("problems = %q, want %q", got, want)
	}
	if got := list(beta); got != "" {
		t.Fatalf("another account reads %q", got)
	}

	// Another kind of the account's stays, and so do the pull request's.
	in(alpha, func(tx pgx.Tx) error { return ClearAccountProblem(ctx, tx, alpha, ProblemRepositorySync) })
	if got := list(alpha); got != want {
		t.Fatalf("after clearing another kind: %q, want %q", got, want)
	}
	in(alpha, func(tx pgx.Tx) error { return ClearAccountProblem(ctx, tx, alpha, ProblemPoll) })
	_, ofPull, _ := strings.Cut(want, ", ")
	if got := list(alpha); got != ofPull {
		t.Fatalf("after a good poll: %q, want %q", got, ofPull)
	}

	// A newer review hides them only once it completes.
	var newer string
	in(alpha, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO reviews (account_id, pull_request_id, head_sha, status)
			VALUES ($1, $2, 'h2', 'running') RETURNING id`, alpha, pr).Scan(&newer)
	})
	if got := list(alpha); got != ofPull {
		t.Fatalf("while a newer review runs: %q, want %q", got, ofPull)
	}
	in(alpha, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE reviews SET status = 'completed' WHERE id = $1`, newer)
		return err
	})
	record(Problem{Kind: ProblemApproval, PullRequestID: pr, ReviewID: newer, Error: "422"})
	if got := list(alpha); got != "approval x1 alpha/problems#7 422" {
		t.Fatalf("after a newer review: %q, want its own problem alone", got)
	}

	if _, err := s.owner.Exec(ctx, `UPDATE problems SET last_seen_at = now() - interval '2 days' WHERE review_id = $1`, review); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SweepProblems(ctx, 0); err == nil {
		t.Fatal("a zero retention was accepted")
	}
	if n, err := s.SweepProblems(ctx, 24*time.Hour); err != nil || n < 1 {
		t.Fatalf("swept %d, %v; want the older review's problem", n, err)
	}
}

// TestRecentActivity makes sure that each list is ordered by its own time,
// and that what did no work, or is settled, is left out.
func TestRecentActivity(t *testing.T) {
	s := openStore(t)
	ctx := t.Context()
	if err := s.ApplyConfig(ctx, parse(t, soloAccount("overview"))); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	listRepos(t, s, "overview", "overview/one")
	account := accountID(t, s, "overview")
	now := time.Now().UTC().Truncate(time.Second)
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	if err := s.WithAccount(ctx, account, func(tx pgx.Tx) error {
		insert := func(sql string, args ...any) string {
			t.Helper()
			var id string
			if err := tx.QueryRow(ctx, sql+` RETURNING id`, args...).Scan(&id); err != nil {
				t.Fatal(err)
			}
			return id
		}
		var repo string
		if err := tx.QueryRow(ctx, `SELECT id FROM repositories WHERE account_id = $1`, account).Scan(&repo); err != nil {
			return err
		}
		pull := func(number int, state string, opened *time.Time) string {
			return insert(`INSERT INTO pull_requests (account_id, repository_id, number, title, head_sha, state, opened_at)
				VALUES ($1, $2, $3, 'Widgets', 'h', $4, $5)`, account, repo, number, state, opened)
		}
		reviewed := func(pr, status, head string, created, finished time.Time) string {
			return insert(`INSERT INTO reviews (account_id, pull_request_id, head_sha, status, created_at, finished_at)
				VALUES ($1, $2, $3, $4, $5, $6)`, account, pr, head, status, created, finished)
		}
		found := func(review, title string) {
			insert(`INSERT INTO findings (account_id, review_id, path, line, severity, title, explanation, fingerprint)
				VALUES ($1, $2, 'a.go', 3, 'p1', $3, 'why', $3)`, account, review, title)
		}
		first, second := pull(1, "open", new(ago(9))), pull(2, "open", new(ago(2)))
		pull(3, "closed", new(ago(1)))
		pull(4, "open", nil)

		// The review that started first finished last.
		long := reviewed(first, "completed", "h1", ago(8), ago(1))
		failed := reviewed(second, "failed", "h1", ago(3), ago(2))
		reviewed(second, "skipped", "h2", ago(1), ago(1))
		replaced := reviewed(first, "canceled", "h2", ago(1), ago(1))
		if _, err := tx.Exec(ctx, `UPDATE reviews SET replaced_by_review_id = $1 WHERE id = $2`, failed, replaced); err != nil {
			return err
		}
		insert(`INSERT INTO reviews (account_id, pull_request_id, head_sha, status) VALUES ($1, $2, 'h3', 'running')`, account, second)
		found(long, "new")

		// "old" was first reported before the window, and "gone" is
		// addressed by the later review.
		third := pull(5, "open", new(ago(400)))
		before := reviewed(third, "completed", "h1", ago(300), ago(300))
		found(before, "old")
		during := reviewed(third, "completed", "h2", ago(20), ago(20))
		found(during, "old")
		found(during, "gone")
		after := reviewed(third, "completed", "h3", ago(10), ago(10))
		found(after, "old")

		index := func(status string, created, finished time.Time) {
			insert(`INSERT INTO index_runs (account_id, repository_id, commit_sha, embed_model, embed_dims, mode, status, chunk_count, created_at, finished_at)
				VALUES ($1, $2, 'c', 'e', 8, 'full', $3, 5, $4, $5)`, account, repo, status, created, finished)
		}
		index("completed", ago(9), ago(1))
		index("failed", ago(4), ago(3))

		for i, status := range []string{"failed", "answered", "failed"} {
			insert(`INSERT INTO followups (account_id, pull_request_id, comment_id, author, status, reason, created_at)
				VALUES ($1, $2, $3, 'bob', $4, 'timed out', $5)`, account, first, 100+i, status, ago(1+i*200))
		}

		var got []string
		reviews, err := RecentReviews(ctx, tx, 3)
		if err != nil {
			return err
		}
		for _, v := range reviews {
			got = append(got, fmt.Sprintf("review #%d %s p1=%d", v.PullRequest.Number, v.Status, v.Findings.P1))
		}
		runs, err := RecentIndexRuns(ctx, tx, 5)
		if err != nil {
			return err
		}
		for _, x := range runs {
			got = append(got, fmt.Sprintf("index %s %s %d", x.Repository, x.Status, x.ChunkCount))
		}
		findings, err := RecentFindings(ctx, tx, ago(7*24), 5)
		if err != nil {
			return err
		}
		for _, f := range findings {
			got = append(got, fmt.Sprintf("finding #%d %s", f.PullRequest.Number, f.Title))
		}
		pulls, err := RecentPulls(ctx, tx, 2)
		if err != nil {
			return err
		}
		for _, p := range pulls {
			got = append(got, fmt.Sprintf("pull #%d", p.PullRequest.Number))
		}
		followups, err := FailedFollowups(ctx, tx, ago(7*24), 5)
		if err != nil {
			return err
		}
		for _, f := range followups {
			got = append(got, fmt.Sprintf("followup %d %s", f.CommentID, f.Reason))
		}
		want := []string{
			"review #1 completed p1=1", "review #2 failed p1=0", "review #5 completed p1=1",
			"index overview/one completed 5", "index overview/one failed 5",
			"finding #1 new",
			"pull #2", "pull #1",
			"followup 100 timed out",
		}
		if !slices.Equal(got, want) {
			t.Errorf("activity =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
