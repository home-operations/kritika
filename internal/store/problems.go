package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/tuning"
)

// ProblemKind is what kritika could not do on a forge.
type ProblemKind string

// Problem kinds. Poll and repository sync problems are an account's, and the
// others a pull request's.
const (
	ProblemInlineComments ProblemKind = "inline_comments"
	ProblemCommitStatus   ProblemKind = "commit_status"
	ProblemApproval       ProblemKind = "approval"
	ProblemFixes          ProblemKind = "fixes"
	ProblemSummary        ProblemKind = "summary"
	ProblemThreads        ProblemKind = "threads"
	ProblemPoll           ProblemKind = "poll"
	ProblemRepositorySync ProblemKind = "repository_sync"
)

// Problem is one thing a forge refused. PullRequestID and ReviewID are empty
// for an account's.
type Problem struct {
	Kind                    ProblemKind
	PullRequestID, ReviewID string
	Error                   string
}

// RecordProblem counts p against its review, pull request or account: a row
// the first time, and that row's count and newest error after.
func RecordProblem(ctx context.Context, tx pgx.Tx, accountID string, p Problem) error {
	if _, err := tx.Exec(ctx, `INSERT INTO problems (account_id, kind, pull_request_id, review_id, error)
		VALUES ($1, $2, $3, $4, left($5, $6))
		ON CONFLICT (account_id, kind, pull_request_id, review_id)
		DO UPDATE SET error = EXCLUDED.error, count = problems.count + 1, last_seen_at = now()`,
		accountID, string(p.Kind), uuidParam(p.PullRequestID), uuidParam(p.ReviewID), p.Error, tuning.Get().Store.ErrorTextChars); err != nil {
		return fmt.Errorf("store: record %s problem: %w", p.Kind, err)
	}
	return nil
}

// ClearAccountProblem deletes the account's own problem of a kind: the next
// success is its end.
func ClearAccountProblem(ctx context.Context, tx pgx.Tx, accountID string, kind ProblemKind) error {
	if _, err := tx.Exec(ctx, `DELETE FROM problems WHERE account_id = $1 AND kind = $2 AND pull_request_id IS NULL`,
		accountID, string(kind)); err != nil {
		return fmt.Errorf("store: clear %s problem: %w", kind, err)
	}
	return nil
}

// ProblemRow is one recorded problem. PullRequest is nil for an account's.
type ProblemRow struct {
	ID          string
	Kind        ProblemKind
	ReviewID    string
	PullRequest *PullRef
	Error       string
	Count       int64
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// ListProblems lists the account's problems last seen since then, the newest
// first. It leaves out those of a pull request that a newer review of it
// completed after: what that review could not do has rows of its own.
func ListProblems(ctx context.Context, tx pgx.Tx, since time.Time, limit int) ([]ProblemRow, error) {
	rows, err := tx.Query(ctx, `SELECT b.id, b.kind, coalesce(b.review_id::text, ''), b.error, b.count, b.first_seen_at, b.last_seen_at,
			r.name, p.number, p.title, p.url
		FROM problems b LEFT JOIN reviews v ON v.id = b.review_id
			LEFT JOIN pull_requests p ON p.id = b.pull_request_id LEFT JOIN repositories r ON r.id = p.repository_id
		WHERE b.last_seen_at >= $1 AND NOT EXISTS (SELECT 1 FROM reviews n WHERE n.pull_request_id = b.pull_request_id
			AND n.status = 'completed' AND n.created_at > coalesce(v.created_at, b.last_seen_at))
		ORDER BY b.last_seen_at DESC, b.id DESC LIMIT $2`, since, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list problems: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ProblemRow, error) {
		var b ProblemRow
		var repository, title, url *string
		var number *int
		err := row.Scan(&b.ID, &b.Kind, &b.ReviewID, &b.Error, &b.Count, &b.FirstSeenAt, &b.LastSeenAt, &repository, &number, &title, &url)
		if err == nil && number != nil {
			b.PullRequest = &PullRef{Repository: *repository, Number: *number, Title: *title, URL: *url}
		}
		return b, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: list problems: %w", err)
	}
	return out, nil
}

// SweepProblems deletes every account's problems last seen more than
// olderThan ago, a batch at a time, and returns how many it deleted. Owner
// connection, leader only, like SweepModelCalls.
func (s *Store) SweepProblems(ctx context.Context, olderThan time.Duration) (int64, error) {
	if s.owner == nil {
		return 0, errors.New("store: SweepProblems needs the owner connection")
	}
	if olderThan <= 0 {
		return 0, fmt.Errorf("store: problem retention %s is not positive", olderThan)
	}
	n, err := s.sweepBatches(ctx, `DELETE FROM problems WHERE id IN (
		SELECT id FROM problems WHERE last_seen_at < now() - make_interval(secs => $1) LIMIT $2)`,
		olderThan, tuning.Get().Store.ModelCallSweepBatch)
	if err != nil {
		return n, fmt.Errorf("store: sweep problems: %w", err)
	}
	return n, nil
}
