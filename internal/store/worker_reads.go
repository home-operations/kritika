package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/repoconfig"
)

type ReviewPullRequest struct {
	ID, RepositoryID, Repository    string
	Number                          int
	HeadSHA, BaseRef, Title, Author string
	AuthorIsBot                     bool
	State                           string
	Merged                          bool
	// HeadRef is the branch the pull request is from, and Fork says that
	// the branch is in another repository.
	HeadRef string
	Fork    bool
	// Applied is what kritika's suggested fixes did to it.
	Applied AppliedFixes
}

// AppliedFixes is what kritika's suggested fixes did to a pull request: Onto
// are the heads that it committed fixes onto, each recorded before it
// commits, and Commits the commits that it made. Landed are the heads among
// Onto whose commit it confirmed, and Released those whose status hold was
// released, with no commit confirmed.
type AppliedFixes struct {
	Onto, Commits, Landed, Released []string
}

// appliedColumns are AppliedFixes' columns, in its fields' order.
const appliedColumns = `applied_onto, applied_commits, applied_landed, applied_released`

// scanTargets are a's fields, for appliedColumns.
func (a *AppliedFixes) scanTargets() []any { return []any{&a.Onto, &a.Commits, &a.Landed, &a.Released} }

// Any reports whether kritika committed fixes to the pull request, or may
// have.
func (a AppliedFixes) Any() bool { return len(a.Onto) > 0 || len(a.Commits) > 0 }

// RecordAppliedOnto records sha among the heads of pull request prID that
// kritika commits fixes onto, and holds its status again where a hold on it
// was released.
func RecordAppliedOnto(ctx context.Context, tx pgx.Tx, prID, sha string) error {
	if _, err := tx.Exec(ctx, `UPDATE pull_requests SET applied_released = array_remove(applied_released, $2),
		applied_onto = CASE WHEN $2 = ANY(applied_onto) THEN applied_onto ELSE array_append(applied_onto, $2) END
		WHERE id = $1`, prID, sha); err != nil {
		return fmt.Errorf("store: record applied head: %w", err)
	}
	return nil
}

// UnrecordAppliedOnto takes sha back from the heads of pull request prID
// that kritika commits fixes onto.
func UnrecordAppliedOnto(ctx context.Context, tx pgx.Tx, prID, sha string) error {
	if _, err := tx.Exec(ctx, `UPDATE pull_requests SET applied_onto = array_remove(applied_onto, $2) WHERE id = $1`,
		prID, sha); err != nil {
		return fmt.Errorf("store: unrecord applied head: %w", err)
	}
	return nil
}

// RecordAppliedCommit records sha among the commits of fixes that kritika
// made on pull request prID, and parent, the head it made it onto, as one
// whose commit it confirmed, which holds parent's status again where a hold
// on it was released.
func RecordAppliedCommit(ctx context.Context, tx pgx.Tx, prID, parent, sha string) error {
	if _, err := tx.Exec(ctx, `UPDATE pull_requests SET
		applied_commits = CASE WHEN $3 = ANY(applied_commits) THEN applied_commits ELSE array_append(applied_commits, $3) END,
		applied_landed = CASE WHEN $2 = ANY(applied_landed) THEN applied_landed ELSE array_append(applied_landed, $2) END,
		applied_released = array_remove(applied_released, $2)
		WHERE id = $1`, prID, parent, sha); err != nil {
		return fmt.Errorf("store: record applied commit: %w", err)
	}
	return nil
}

// ApplyState is a pull request as it stands before kritika commits fixes to
// its branch: its head, whether it is open, and what kritika's fixes did to
// it.
type ApplyState struct {
	Head    string
	Open    bool
	Applied AppliedFixes
}

// ReadApplyState returns pull request prID's ApplyState.
func ReadApplyState(ctx context.Context, tx pgx.Tx, prID string) (ApplyState, error) {
	var a ApplyState
	err := tx.QueryRow(ctx, `SELECT head_sha, state = 'open', `+appliedColumns+` FROM pull_requests WHERE id = $1`, prID).
		Scan(append([]any{&a.Head, &a.Open}, a.Applied.scanTargets()...)...)
	if err != nil {
		return a, fmt.Errorf("store: read the pull request for its fixes: %w", err)
	}
	return a, nil
}

// ReleaseAppliedOnto releases the status hold on sha, a head of pull
// request prID that kritika committed fixes onto, or tried to. sha stays
// among the heads, so the pull request is still not approved.
func ReleaseAppliedOnto(ctx context.Context, tx pgx.Tx, prID, sha string) error {
	if _, err := tx.Exec(ctx, `UPDATE pull_requests SET applied_released = array_append(applied_released, $2)
		WHERE id = $1 AND $2 = ANY(applied_onto) AND NOT $2 = ANY(applied_released)`, prID, sha); err != nil {
		return fmt.Errorf("store: release applied head: %w", err)
	}
	return nil
}

// HeadHeld reports whether kritika committed fixes onto commit sha of
// repository repositoryID, or tried to, for any of its pull requests, with
// the hold not released or the commit confirmed. A commit status belongs to
// the repository and the commit, not to a pull request, so none of
// kritika's passes sha then.
func HeadHeld(ctx context.Context, tx pgx.Tx, repositoryID, sha string) (bool, error) {
	var held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests
		WHERE repository_id = $1 AND $2 = ANY(applied_onto) AND (NOT $2 = ANY(applied_released) OR $2 = ANY(applied_landed)))`,
		repositoryID, sha).Scan(&held); err != nil {
		return false, fmt.Errorf("store: read whether fixes hold the head: %w", err)
	}
	return held, nil
}

// ReadAppliedFixes returns what kritika's suggested fixes did to pull
// request prID.
func ReadAppliedFixes(ctx context.Context, tx pgx.Tx, prID string) (AppliedFixes, error) {
	var a AppliedFixes
	if err := tx.QueryRow(ctx, `SELECT `+appliedColumns+` FROM pull_requests WHERE id = $1`, prID).
		Scan(a.scanTargets()...); err != nil {
		return a, fmt.Errorf("store: read applied fixes: %w", err)
	}
	return a, nil
}

func FindReviewPullRequest(ctx context.Context, tx pgx.Tx, repositoryID string, number int) (ReviewPullRequest, error) {
	var pr ReviewPullRequest
	targets := append([]any{&pr.ID, &pr.RepositoryID, &pr.Repository, &pr.Number, &pr.HeadSHA, &pr.BaseRef, &pr.Title, &pr.Author,
		&pr.AuthorIsBot, &pr.State, &pr.Merged, &pr.HeadRef, &pr.Fork}, pr.Applied.scanTargets()...)
	err := tx.QueryRow(ctx, `SELECT p.id, p.repository_id, r.name, p.number, p.head_sha, p.base_ref, p.title, p.author,
		p.author_is_bot, p.state, p.merged, p.head_ref, p.fork, `+appliedColumns+`
		FROM pull_requests p JOIN repositories r ON r.id = p.repository_id
		WHERE p.repository_id = $1 AND p.number = $2`, repositoryID, number).
		Scan(targets...)
	if errors.Is(err, pgx.ErrNoRows) {
		return pr, ErrNotFound
	}
	if err != nil {
		return pr, fmt.Errorf("store: read review pull request: %w", err)
	}
	return pr, nil
}

func PullRequestHead(ctx context.Context, tx pgx.Tx, prID string) (string, error) {
	var head string
	if err := tx.QueryRow(ctx, `SELECT head_sha FROM pull_requests WHERE id = $1`, prID).Scan(&head); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("store: read pull request head: %w", err)
	}
	return head, nil
}

func PullRequestBody(ctx context.Context, tx pgx.Tx, prID string) (string, error) {
	var body string
	if err := tx.QueryRow(ctx, `SELECT body FROM pull_requests WHERE id = $1`, prID).Scan(&body); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("store: read pull request body: %w", err)
	}
	return body, nil
}

// LockPullRequestLabels holds the row through the caller's transaction so
// the label check can be atomic with job completion.
func LockPullRequestLabels(ctx context.Context, tx pgx.Tx, prID string) (json.RawMessage, error) {
	var labels json.RawMessage
	if err := tx.QueryRow(ctx, `SELECT labels FROM pull_requests WHERE id = $1 FOR UPDATE`, prID).Scan(&labels); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: lock pull request labels: %w", err)
	}
	return labels, nil
}

// LockPullRequestPreparation reads the head and filter labels from the same
// locked row so ingest cannot change either before preparation commits.
func LockPullRequestPreparation(ctx context.Context, tx pgx.Tx, prID string) (string, json.RawMessage, error) {
	var head string
	var labels json.RawMessage
	err := tx.QueryRow(ctx, `SELECT head_sha, labels FROM pull_requests WHERE id = $1 FOR UPDATE`, prID).Scan(&head, &labels)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, fmt.Errorf("store: lock pull request preparation: %w", err)
	}
	return head, labels, nil
}

// LockReviewPreparation serializes preparation with dashboard cancellation
// and with a newer review's start: it returns the review's status, whether
// a cancel was asked of it, and whether a newer review replaced it.
func LockReviewPreparation(ctx context.Context, tx pgx.Tx, reviewID string) (status ReviewStatus, canceled, replaced bool, err error) {
	err = tx.QueryRow(ctx, `SELECT status, cancel_requested_at IS NOT NULL, replaced_by_review_id IS NOT NULL
		FROM reviews WHERE id = $1 FOR UPDATE`, reviewID).Scan(&status, &canceled, &replaced)
	if err != nil {
		return "", false, false, fmt.Errorf("store: lock review preparation: %w", err)
	}
	return status, canceled, replaced, nil
}

func ReadFilterPullRequest(ctx context.Context, tx pgx.Tx, prID string) (repoconfig.PullRequest, error) {
	var pr repoconfig.PullRequest
	var openedAt *time.Time
	err := tx.QueryRow(ctx, `SELECT number, title, author, state, merged, draft, fork, author_is_bot, head_ref, head_sha, base_ref,
		url, body, opened_at, labels FROM pull_requests WHERE id = $1`, prID).
		Scan(&pr.Number, &pr.Title, &pr.Author, &pr.State, &pr.Merged, &pr.Draft, &pr.Fork, &pr.Bot, &pr.HeadRef, &pr.HeadSHA,
			&pr.BaseRef, &pr.URL, &pr.Body, &openedAt, &pr.Labels)
	if errors.Is(err, pgx.ErrNoRows) {
		return repoconfig.PullRequest{}, ErrNotFound
	}
	if err != nil {
		return repoconfig.PullRequest{}, fmt.Errorf("store: read pull request for the filter: %w", err)
	}
	if openedAt != nil {
		pr.CreatedAt = *openedAt
	}
	return pr, nil
}

// RunnerHeartbeatAge uses the clock that stamped the heartbeat. The boolean
// distinguishes a run that has not sent a heartbeat from one just received.
func RunnerHeartbeatAge(ctx context.Context, tx pgx.Tx, runID string) (time.Duration, bool, error) {
	var seconds *float64
	if err := tx.QueryRow(ctx, `SELECT extract(epoch FROM now() - heartbeat_at)::float8 FROM runner_runs WHERE id = $1`, runID).
		Scan(&seconds); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, ErrNotFound
		}
		return 0, false, fmt.Errorf("store: read runner heartbeat: %w", err)
	}
	if seconds == nil {
		return 0, false, nil
	}
	return time.Duration(*seconds * float64(time.Second)), true, nil
}

func RunnerPhase(ctx context.Context, tx pgx.Tx, runID string) (string, error) {
	var phase string
	if err := tx.QueryRow(ctx, `SELECT phase FROM runner_runs WHERE id = $1`, runID).Scan(&phase); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("store: read runner phase: %w", err)
	}
	return phase, nil
}

// StickyCommentID returns zero when no sticky comment was recorded.
func StickyCommentID(ctx context.Context, tx pgx.Tx, prID string) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `SELECT forge_comment_id FROM sticky_comments WHERE pull_request_id = $1`, prID).Scan(&id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("store: read sticky comment: %w", err)
	}
	return id, nil
}
