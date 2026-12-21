package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/review"
)

// RecentReview is a review that ended, with the findings it reported.
type RecentReview struct {
	ID          string
	PullRequest PullRef
	Status      ReviewStatus
	Error       string
	Findings    SeverityCounts
	FinishedAt  time.Time
}

// RecentReviews lists the account's reviews that ended last, the newest
// first. A review that was skipped, or that another replaced, did no work to
// report and is left out.
func RecentReviews(ctx context.Context, tx pgx.Tx, limit int) ([]RecentReview, error) {
	rows, err := tx.Query(ctx, `SELECT v.id, r.name, p.number, p.title, p.url, v.status, v.error, v.finished_at,
			count(f.id) FILTER (WHERE f.severity = 'p0'), count(f.id) FILTER (WHERE f.severity = 'p1'),
			count(f.id) FILTER (WHERE f.severity = 'p2')
		FROM (SELECT * FROM reviews WHERE finished_at IS NOT NULL AND replaced_by_review_id IS NULL
				AND status IN ('completed', 'failed', 'capped', 'canceled')
				ORDER BY finished_at DESC, id DESC LIMIT $1) v
			JOIN pull_requests p ON p.id = v.pull_request_id JOIN repositories r ON r.id = p.repository_id
			LEFT JOIN findings f ON f.review_id = v.id
		GROUP BY v.id, v.status, v.error, v.finished_at, r.name, p.number, p.title, p.url
		ORDER BY v.finished_at DESC, v.id DESC`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: recent reviews: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (RecentReview, error) {
		var v RecentReview
		err := row.Scan(&v.ID, &v.PullRequest.Repository, &v.PullRequest.Number, &v.PullRequest.Title, &v.PullRequest.URL,
			&v.Status, &v.Error, &v.FinishedAt, &v.Findings.P0, &v.Findings.P1, &v.Findings.P2)
		return v, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: recent reviews: %w", err)
	}
	return out, nil
}

// RecentIndexRun is an index run that completed or failed.
type RecentIndexRun struct {
	ID         string
	Repository string
	Mode       string
	Status     IndexRunStatus
	ChunkCount int
	Error      string
	FinishedAt time.Time
}

// RecentIndexRuns lists the account's index runs that completed or failed
// last, the newest first.
func RecentIndexRuns(ctx context.Context, tx pgx.Tx, limit int) ([]RecentIndexRun, error) {
	rows, err := tx.Query(ctx, `SELECT x.id, r.name, x.mode, x.status, x.chunk_count, x.error, x.finished_at
		FROM index_runs x JOIN repositories r ON r.id = x.repository_id
		WHERE x.finished_at IS NOT NULL AND x.status IN ('completed', 'failed')
		ORDER BY x.finished_at DESC, x.id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: recent index runs: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[RecentIndexRun])
	if err != nil {
		return nil, fmt.Errorf("store: recent index runs: %w", err)
	}
	return out, nil
}

// RecentFinding is an open finding by when it was first reported.
type RecentFinding struct {
	ID          string
	ReviewID    string
	PullRequest PullRef
	Severity    review.Severity
	Title       string
	Path        string
	FirstSeenAt time.Time
}

// RecentFindings lists the account's open findings first reported since then,
// the newest first. Only the pull requests reviewed since are read, with
// every review of each: an older one can have reported the finding first.
func RecentFindings(ctx context.Context, tx pgx.Tx, since time.Time, limit int) ([]RecentFinding, error) {
	rows, err := tx.Query(ctx, `WITH `+findingIssuesOf(` AND v.pull_request_id IN (
			SELECT pull_request_id FROM reviews WHERE status = 'completed' AND created_at >= $1)`)+`
		SELECT l.id, l.review_id, r.name, p.number, p.title, p.url, l.severity, l.title, l.path, l.first_at
		FROM latest l JOIN pull_requests p ON p.id = l.pull_request_id JOIN repositories r ON r.id = p.repository_id
		WHERE l.first_at >= $1 AND NOT l.addressed AND NOT l.dismissed
		ORDER BY l.first_at DESC, l.severity, l.id LIMIT $2`, since, limit)
	if err != nil {
		return nil, fmt.Errorf("store: recent findings: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (RecentFinding, error) {
		var f RecentFinding
		err := row.Scan(&f.ID, &f.ReviewID, &f.PullRequest.Repository, &f.PullRequest.Number, &f.PullRequest.Title, &f.PullRequest.URL,
			&f.Severity, &f.Title, &f.Path, &f.FirstSeenAt)
		return f, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: recent findings: %w", err)
	}
	return out, nil
}

// RecentPull is an open pull request by when it was opened.
type RecentPull struct {
	ID          string
	PullRequest PullRef
	Author      string
	Draft       bool
	OpenedAt    time.Time
}

// RecentPulls lists the account's open pull requests opened last, the newest
// first. One whose opening the forge never said is left out.
func RecentPulls(ctx context.Context, tx pgx.Tx, limit int) ([]RecentPull, error) {
	rows, err := tx.Query(ctx, `SELECT p.id, r.name, p.number, p.title, p.url, p.author, p.draft, p.opened_at
		FROM pull_requests p JOIN repositories r ON r.id = p.repository_id
		WHERE p.state = 'open' AND p.opened_at IS NOT NULL
		ORDER BY p.opened_at DESC, p.id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: recent pull requests: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (RecentPull, error) {
		var p RecentPull
		err := row.Scan(&p.ID, &p.PullRequest.Repository, &p.PullRequest.Number, &p.PullRequest.Title, &p.PullRequest.URL,
			&p.Author, &p.Draft, &p.OpenedAt)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: recent pull requests: %w", err)
	}
	return out, nil
}

// FailedFollowup is a comment to kritika that it could not answer.
type FailedFollowup struct {
	CommentID   int64
	PullRequest PullRef
	Reason      string
	CreatedAt   time.Time
}

// FailedFollowups lists the account's follow-ups since then that failed, the
// newest first.
func FailedFollowups(ctx context.Context, tx pgx.Tx, since time.Time, limit int) ([]FailedFollowup, error) {
	rows, err := tx.Query(ctx, `SELECT f.comment_id, r.name, p.number, p.title, p.url, f.reason, f.created_at
		FROM followups f JOIN pull_requests p ON p.id = f.pull_request_id JOIN repositories r ON r.id = p.repository_id
		WHERE f.status = 'failed' AND f.created_at >= $1
		ORDER BY f.created_at DESC, f.id DESC LIMIT $2`, since, limit)
	if err != nil {
		return nil, fmt.Errorf("store: failed follow-ups: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (FailedFollowup, error) {
		var f FailedFollowup
		err := row.Scan(&f.CommentID, &f.PullRequest.Repository, &f.PullRequest.Number, &f.PullRequest.Title, &f.PullRequest.URL,
			&f.Reason, &f.CreatedAt)
		return f, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: failed follow-ups: %w", err)
	}
	return out, nil
}
