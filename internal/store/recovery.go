package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/runspec"
)

// RecoveryPull is the local state that gates recovery. The caller also
// checks the live pull request and the configured repository.
type RecoveryPull struct {
	ID, HeadSHA, Author, State, BaseRef string
	Merged, Draft, Fork, Paused         bool
}

// Current reports whether the exact head remains eligible in the store.
func (p RecoveryPull) Current(head string) bool {
	return PullState(p.State) == PullOpen && !p.Merged && !p.Draft && !p.Fork && !p.Paused && p.HeadSHA == head
}

// LockRecoveryPull serializes an enqueue with ingestion and pausing. It
// must be called before taking the rerun lock: a label event does the same.
func LockRecoveryPull(ctx context.Context, tx pgx.Tx, repoID string, number int) (RecoveryPull, error) {
	var p RecoveryPull
	err := tx.QueryRow(ctx, `SELECT id, head_sha, author, state, base_ref, merged, draft, fork, paused
		FROM pull_requests WHERE repository_id = $1 AND number = $2 FOR UPDATE`, repoID, number).
		Scan(&p.ID, &p.HeadSHA, &p.Author, &p.State, &p.BaseRef, &p.Merged, &p.Draft, &p.Fork, &p.Paused)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, fmt.Errorf("store: lock pull request for recovery: %w", err)
	}
	return p, nil
}

// RecoveryEvidence distinguishes an exact-head result from an earlier
// head's result. The newest exact-head result can explicitly bar recovery.
type RecoveryEvidence struct {
	Status     ReviewStatus
	SkipReason string
	Partial    bool
	Clean      bool
	Previous   bool
	Requested  bool
}

// Recoverable reports whether the structured history supports another run.
func (e RecoveryEvidence) Recoverable() bool {
	if e.Clean {
		return false
	}
	switch e.Status {
	case "", ReviewFailed, ReviewSuperseded:
		return true
	case ReviewCompleted:
		return e.Partial
	case ReviewSkipped:
		return e.Previous && e.SkipReason == runspec.SkipUnchangedPatch
	default:
		return false
	}
}

// ReadRecoveryEvidence reads the latest result at head and whether any
// complete review of that head exists. A rollback to a head that already
// has complete coverage is not permission to pay for a new review. A queue
// retry may pass its job ID to exclude its own unfinished attempt.
func ReadRecoveryEvidence(ctx context.Context, tx pgx.Tx, pullID, head string, retryJobID int64) (RecoveryEvidence, error) {
	var e RecoveryEvidence
	err := tx.QueryRow(ctx, `SELECT coalesce(v.status, ''), coalesce(v.skip_reason, ''), coalesce(v.partial, false),
		EXISTS (SELECT 1 FROM reviews WHERE pull_request_id = $1 AND head_sha = $2 AND status = 'completed' AND NOT partial),
		EXISTS (SELECT 1 FROM reviews WHERE pull_request_id = $1 AND head_sha <> $2 AND status = 'completed'),
		EXISTS (SELECT 1 FROM review_recoveries WHERE pull_request_id = $1 AND head_sha = $2)
		FROM (SELECT 1) AS one
		LEFT JOIN LATERAL (
			SELECT status, skip_reason, partial FROM reviews WHERE pull_request_id = $1 AND head_sha = $2
				AND NOT (status IN ('running', 'prepared') AND river_job_id IS NOT DISTINCT FROM $3)
			ORDER BY created_at DESC, id DESC LIMIT 1
		) v ON true`, pullID, head, retryJobID).Scan(&e.Status, &e.SkipReason, &e.Partial, &e.Clean, &e.Previous, &e.Requested)
	if err != nil {
		return e, fmt.Errorf("store: read review recovery evidence: %w", err)
	}
	return e, nil
}

// RecordReviewRecovery claims the one request allowed for a pull and head.
// The caller inserts the job in the same transaction. River may delete old
// jobs, but that cannot erase this claim.
func RecordReviewRecovery(ctx context.Context, tx pgx.Tx, pullID, head, requestID string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO review_recoveries (account_id, pull_request_id, head_sha, request_id)
		SELECT account_id, id, $2, $3 FROM pull_requests WHERE id = $1
		ON CONFLICT (pull_request_id, head_sha) DO NOTHING`, pullID, head, requestID)
	if err != nil {
		return false, fmt.Errorf("store: record review recovery: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
