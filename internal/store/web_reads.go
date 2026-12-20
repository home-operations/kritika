package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/configfile"
)

// The dashboard's read queries. Each takes a transaction opened by
// WithAccount, so row-level security confines it to that account. None of
// them filters by account_id itself.

// ReviewStatus is a reviews.status value.
type ReviewStatus string

// Review statuses, as the reviews_status_check constraint lists them.
const (
	ReviewRunning    ReviewStatus = "running"
	ReviewPrepared   ReviewStatus = "prepared"
	ReviewCompleted  ReviewStatus = "completed"
	ReviewSuperseded ReviewStatus = "superseded"
	ReviewSkipped    ReviewStatus = "skipped"
	ReviewCapped     ReviewStatus = "capped"
	ReviewFailed     ReviewStatus = "failed"
	ReviewCanceled   ReviewStatus = "canceled"
)

// Valid reports whether s is a review status.
func (s ReviewStatus) Valid() bool {
	switch s {
	case ReviewRunning, ReviewPrepared, ReviewCompleted, ReviewSuperseded, ReviewSkipped, ReviewCapped, ReviewFailed, ReviewCanceled:
		return true
	}
	return false
}

// IndexRunStatus is an index_runs.status value.
type IndexRunStatus string

// Index run statuses.
const (
	IndexRunning    IndexRunStatus = "running"
	IndexCompleted  IndexRunStatus = "completed"
	IndexFailed     IndexRunStatus = "failed"
	IndexSuperseded IndexRunStatus = "superseded"
)

// FollowupStatus is a followups.status value.
type FollowupStatus string

// Follow-up statuses.
const (
	FollowupAnswered FollowupStatus = "answered"
	FollowupIgnored  FollowupStatus = "ignored"
	FollowupFailed   FollowupStatus = "failed"
)

// PullState filters pull requests by pull_requests.state.
type PullState string

// Pull request states that a list can ask for. PullAll matches both.
const (
	PullOpen   PullState = "open"
	PullClosed PullState = "closed"
	PullAll    PullState = "all"
)

// Valid reports whether s is a pull state filter.
func (s PullState) Valid() bool { return s == PullOpen || s == PullClosed || s == PullAll }

// PullIs narrows a pull request list to those that are something.
type PullIs string

// What a list can ask its pull requests to be: with automatic reviews
// paused, or with a P0 finding in their newest review.
const (
	PullPaused PullIs = "paused"
	PullP0     PullIs = "p0"
)

// Valid reports whether i is something a list can ask for.
func (i PullIs) Valid() bool { return i == PullPaused || i == PullP0 }

// Cursor is the position after the last row of a page: the sort key of that
// row (T for a time-ordered list, S for a text-ordered one) and its id, the
// tiebreak. The zero Cursor is the first page.
type Cursor struct {
	T  time.Time `json:"t,omitzero"`
	S  string    `json:"s,omitempty"`
	ID string    `json:"id,omitempty"`
}

// First reports whether c is the start of a list.
func (c Cursor) First() bool { return c.ID == "" }

// Page bounds one keyset-paginated read.
type Page struct {
	After Cursor
	Limit int
}

// ErrPageLimit is a page whose limit is not positive, and ErrCursor a
// cursor whose id is not a row id of the list it pages.
var (
	ErrPageLimit = errors.New("store: page limit must be positive")
	ErrCursor    = errors.New("store: cursor id is not a row id")
)

// check rejects a page with no room or a cursor whose id is not a row id.
func (p Page) check() error {
	if p.Limit <= 0 {
		return ErrPageLimit
	}
	// Postgres's own spelling, the one the API hands out: uuid.Validate
	// allows spellings $1::uuid refuses.
	if !p.After.First() {
		if u, err := uuid.Parse(p.After.ID); err != nil || u.String() != p.After.ID {
			return ErrCursor
		}
	}
	return nil
}

// afterID is the cursor's id as a uuid parameter, NULL on the first page.
func (p Page) afterID() any { return uuidParam(p.After.ID) }

// uuidParam passes s as a uuid parameter, NULL when it is empty, so a
// query can say "($1::uuid IS NULL OR col = $1)" and still use col's index.
func uuidParam(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// paged trims a query's limit+1 rows to the page. It returns the cursor of
// the next page, or nil at the end of the list.
func paged[T any](rows []T, limit int, key func(T) Cursor) ([]T, *Cursor) {
	if len(rows) <= limit {
		return rows, nil
	}
	rows = rows[:limit]
	next := key(rows[limit-1])
	return rows, &next
}

// AccountStats is what the account list shows of one account.
type AccountStats struct {
	Repositories int
	Reviews7d    int
	Month        MonthUsage
}

// MonthUsage is what an account's caps count: tokens and spend this calendar
// month and completed reviews today. It is also what the month's spend
// bought: the reviews that completed, what they cost together, and the median
// cost of one, nil when none completed. A review's cost is its own usage
// rows, which follow-ups and indexing have none of. A review with an unpriced
// call has no known cost, so ReviewCostUSD and MedianReviewCostUSD leave out
// the UnpricedReviews.
type MonthUsage struct {
	Tokens              int64
	CostUSD             float64
	UnpricedCalls       int64
	ReviewsToday        int64
	Reviews             int64
	UnpricedReviews     int64
	ReviewCostUSD       float64
	MedianReviewCostUSD *float64
}

// ReadAccountStats reads the account's counts. A repository counts when
// enabled also admits its traits. The month and day boundaries are the
// database's, as the worker's cap checks use.
func ReadAccountStats(ctx context.Context, tx pgx.Tx, enabled func(t configfile.RepoTraits) bool) (AccountStats, error) {
	var s AccountStats
	rows, err := tx.Query(ctx, `SELECT archived, fork, turned_on FROM repositories WHERE enabled`)
	if err != nil {
		return s, fmt.Errorf("store: account stats: %w", err)
	}
	var t configfile.RepoTraits
	if _, err := pgx.ForEachRow(rows, []any{&t.Archived, &t.Fork, &t.TurnedOn}, func() error {
		if enabled(t) {
			s.Repositories++
		}
		return nil
	}); err != nil {
		return s, fmt.Errorf("store: account stats: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM reviews WHERE status = 'completed' AND created_at >= now() - interval '7 days'`).
		Scan(&s.Reviews7d); err != nil {
		return s, fmt.Errorf("store: account stats: %w", err)
	}
	if s.Month, err = ReadMonthUsage(ctx, tx); err != nil {
		return s, err
	}
	return s, nil
}

// ReadMonthUsage reads the account's month-to-date usage.
func ReadMonthUsage(ctx context.Context, tx pgx.Tx) (MonthUsage, error) {
	m, err := readCapUsage(ctx, tx)
	if err != nil {
		return m, err
	}
	var median *float64
	err = tx.QueryRow(ctx, `WITH costs AS (
			SELECT u.cost, u.unpriced_calls FROM reviews v
			CROSS JOIN LATERAL (SELECT coalesce(sum(cost_usd), 0) AS cost, count(*) FILTER (WHERE unpriced) AS unpriced_calls
				FROM usage WHERE review_id = v.id) u
			WHERE v.status = 'completed' AND v.created_at >= date_trunc('month', now()))
		SELECT count(*), count(*) FILTER (WHERE unpriced_calls > 0), coalesce(sum(cost) FILTER (WHERE unpriced_calls = 0), 0)::float8,
			(percentile_cont(0.5) WITHIN GROUP (ORDER BY cost) FILTER (WHERE unpriced_calls = 0))::float8 FROM costs`).
		Scan(&m.Reviews, &m.UnpricedReviews, &m.ReviewCostUSD, &median)
	if err != nil {
		return m, fmt.Errorf("store: month review costs: %w", err)
	}
	m.MedianReviewCostUSD = median
	return m, nil
}

// readCapUsage reads the account's tokens and spend this month and its
// completed reviews today, MonthUsage less what the reviews cost.
func readCapUsage(ctx context.Context, tx pgx.Tx) (MonthUsage, error) {
	var m MonthUsage
	err := tx.QueryRow(ctx, `SELECT coalesce(sum(input_tokens + output_tokens), 0), coalesce(sum(cost_usd), 0)::float8,
		(SELECT count(*) FROM reviews WHERE status = 'completed' AND created_at >= date_trunc('day', now())),
		count(*) FILTER (WHERE unpriced)
		FROM usage WHERE created_at >= date_trunc('month', now())`).
		Scan(&m.Tokens, &m.CostUSD, &m.ReviewsToday, &m.UnpricedCalls)
	if err != nil {
		return m, fmt.Errorf("store: month usage: %w", err)
	}
	return m, nil
}

// ReadLastPoll reads when the account was last polled for pull requests,
// nil when it never was.
func ReadLastPoll(ctx context.Context, tx pgx.Tx) (*time.Time, error) {
	var at *time.Time
	if err := tx.QueryRow(ctx, `SELECT max(last_polled_at) FROM poll_state`).Scan(&at); err != nil {
		return nil, fmt.Errorf("store: read last poll: %w", err)
	}
	return at, nil
}

// WebhookDeliveries is when a connection's webhook last delivered a
// request that passed verification and one with no signature, each nil for
// never.
type WebhookDeliveries struct {
	Verified, Unsigned *time.Time
}

// ReadWebhookDeliveries reads when each connection last received a webhook
// that passed verification and an unsigned one, keyed by connection id. One
// that never received either is absent.
func ReadWebhookDeliveries(ctx context.Context, tx pgx.Tx) (map[string]WebhookDeliveries, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, last_webhook_at, last_unsigned_webhook_at FROM connections
		WHERE last_webhook_at IS NOT NULL OR last_unsigned_webhook_at IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("store: webhook deliveries: %w", err)
	}
	out := map[string]WebhookDeliveries{}
	var id string
	var verified, unsigned *time.Time
	if _, err := pgx.ForEachRow(rows, []any{&id, &verified, &unsigned}, func() error {
		out[id] = WebhookDeliveries{Verified: timeCopy(verified), Unsigned: timeCopy(unsigned)}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("store: webhook deliveries: %w", err)
	}
	return out, nil
}

// timeCopy is a copy of *t, nil for nil, so a row's time does not share
// the scan target the next row overwrites.
func timeCopy(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// RepoRow is one repository as the repository list shows it.
type RepoRow struct {
	ID            string
	FullName      string
	Enabled       bool
	DefaultBranch string
	configfile.RepoTraits
	// ActiveCommit and ActiveAt describe the active index generation, empty
	// when there is none. IndexTruncated is whether its full build stopped
	// at the indexer's budget.
	ActiveCommit   string
	ActiveAt       *time.Time
	IndexTruncated bool
	// LastIndexStatus and LastIndexAt describe the newest index run.
	LastIndexStatus IndexRunStatus
	LastIndexAt     *time.Time
	LastReview      *ReviewRef
}

// ReviewRef is a review's id, status and when it began.
type ReviewRef struct {
	ID        string
	Status    ReviewStatus
	CreatedAt time.Time
}

// The last review, lr, is the repository's newest that was not skipped, as
// a pull request's is.
const repoColumns = `r.id, r.name, r.enabled, r.default_branch, r.archived, r.fork, r.visibility, r.turned_on,
	coalesce(a.commit_sha, ''), coalesce(a.finished_at, a.created_at), coalesce(a.truncated, false),
	coalesce(l.status, ''), l.created_at,
	lr.id, lr.status, lr.created_at
	FROM repositories r
	LEFT JOIN index_runs a ON a.id = r.active_index_run_id
	LEFT JOIN LATERAL (SELECT status, created_at FROM index_runs x WHERE x.repository_id = r.id
		ORDER BY created_at DESC, id DESC LIMIT 1) l ON true
	LEFT JOIN LATERAL (SELECT v.id, v.status, v.created_at FROM reviews v JOIN pull_requests p ON p.id = v.pull_request_id
		WHERE p.repository_id = r.id AND v.status <> 'skipped' ORDER BY v.created_at DESC, v.id DESC LIMIT 1) lr ON true`

func scanRepo(row pgx.CollectableRow) (RepoRow, error) {
	var r RepoRow
	var status string
	var lrID, lrStatus *string
	var lrAt *time.Time
	err := row.Scan(&r.ID, &r.FullName, &r.Enabled, &r.DefaultBranch, &r.Archived, &r.Fork, &r.Visibility, &r.TurnedOn,
		&r.ActiveCommit, &r.ActiveAt, &r.IndexTruncated, &status, &r.LastIndexAt, &lrID, &lrStatus, &lrAt)
	r.LastIndexStatus = IndexRunStatus(status)
	if r.ActiveCommit == "" {
		r.ActiveAt = nil
	}
	if lrID != nil && lrStatus != nil && lrAt != nil {
		r.LastReview = &ReviewRef{ID: *lrID, Status: ReviewStatus(*lrStatus), CreatedAt: *lrAt}
	}
	return r, err
}

// RepoKind picks which of an account's repositories a list shows.
type RepoKind string

// Repository kinds. RepoInUse, the default, is the ones kritika can run:
// neither archived nor a fork, but for the forks an admin turned on.
// RepoForks is every fork not archived, RepoPublic every public repository
// not archived, fork or not, and RepoArchived every archived repository.
// Each of those holds only repositories that the account's connection
// reaches. RepoUnreachable is the rest, whatever else they are: the ones
// deleted, renamed, transferred or taken from what the connection reaches.
const (
	RepoInUse       RepoKind = ""
	RepoForks       RepoKind = "forks"
	RepoPublic      RepoKind = "public"
	RepoArchived    RepoKind = "archived"
	RepoUnreachable RepoKind = "unreachable"
)

// Valid reports whether k is a kind a list takes.
func (k RepoKind) Valid() bool {
	return k == RepoInUse || k == RepoForks || k == RepoPublic || k == RepoArchived || k == RepoUnreachable
}

// RepoFilter picks the repositories a list shows: those of Kind whose full
// name contains Query in any case, or all of Kind when Query is empty.
type RepoFilter struct {
	Kind  RepoKind
	Query string
}

// ListRepos returns a page of the account's repositories f picks, ordered
// by full name.
func ListRepos(ctx context.Context, tx pgx.Tx, f RepoFilter, p Page) ([]RepoRow, *Cursor, error) {
	if err := p.check(); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+repoColumns+`
		WHERE ($1 OR (r.name, r.id) > ($2, $3::uuid))
		  AND CASE $5
			WHEN 'unreachable' THEN NOT r.enabled
			WHEN 'forks' THEN r.enabled AND r.fork AND NOT r.archived
			WHEN 'public' THEN r.enabled AND r.visibility = 'public' AND NOT r.archived
			WHEN 'archived' THEN r.enabled AND r.archived
			ELSE r.enabled AND NOT r.archived AND (NOT r.fork OR coalesce(r.turned_on, false))
		  END
		  AND ($6 = '' OR strpos(lower(r.name), lower($6)) > 0)
		ORDER BY r.name, r.id LIMIT $4`, p.After.First(), p.After.S, p.afterID(), p.Limit+1, string(f.Kind), f.Query)
	if err != nil {
		return nil, nil, fmt.Errorf("store: list repositories: %w", err)
	}
	out, err := pgx.CollectRows(rows, scanRepo)
	if err != nil {
		return nil, nil, fmt.Errorf("store: list repositories: %w", err)
	}
	items, next := paged(out, p.Limit, func(r RepoRow) Cursor { return Cursor{S: r.FullName, ID: r.ID} })
	return items, next, nil
}

// FindRepo returns the account's repository named fullName, in any case.
func FindRepo(ctx context.Context, tx pgx.Tx, fullName string) (RepoRow, error) {
	rows, err := tx.Query(ctx, `SELECT `+repoColumns+`
		WHERE lower(r.name) = lower($1)`, fullName)
	if err != nil {
		return RepoRow{}, fmt.Errorf("store: find repository: %w", err)
	}
	repos, err := pgx.CollectRows(rows, scanRepo)
	if err != nil {
		return RepoRow{}, fmt.Errorf("store: find repository: %w", err)
	}
	if len(repos) == 0 {
		return RepoRow{}, ErrNotFound
	}
	return repos[0], nil
}

// IndexRunRow is one index_runs row.
type IndexRunRow struct {
	ID           string
	RepositoryID string
	Repository   string
	CommitSHA    string
	BaseSHA      string
	EmbedModel   string
	Mode         string
	Status       IndexRunStatus
	Trigger      string
	ChunkCount   int
	Error        string
	CreatedAt    time.Time
	FinishedAt   *time.Time
}

// ListIndexRuns returns a page of index runs, newest first, of one
// repository when repositoryID is set.
func ListIndexRuns(ctx context.Context, tx pgx.Tx, repositoryID string, p Page) ([]IndexRunRow, *Cursor, error) {
	if err := p.check(); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT x.id, x.repository_id, r.name, x.commit_sha, x.base_sha, x.embed_model, x.mode, x.status,
		x.trigger, x.chunk_count, x.error, x.created_at, x.finished_at
		FROM index_runs x JOIN repositories r ON r.id = x.repository_id
		WHERE ($1::uuid IS NULL OR x.repository_id = $1) AND ($2 OR (x.created_at, x.id) < ($3, $4::uuid))
		ORDER BY x.created_at DESC, x.id DESC LIMIT $5`,
		uuidParam(repositoryID), p.After.First(), p.After.T, p.afterID(), p.Limit+1)
	if err != nil {
		return nil, nil, fmt.Errorf("store: list index runs: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (IndexRunRow, error) {
		var x IndexRunRow
		var status string
		err := row.Scan(&x.ID, &x.RepositoryID, &x.Repository, &x.CommitSHA, &x.BaseSHA, &x.EmbedModel, &x.Mode, &status,
			&x.Trigger, &x.ChunkCount, &x.Error, &x.CreatedAt, &x.FinishedAt)
		x.Status = IndexRunStatus(status)
		return x, err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("store: list index runs: %w", err)
	}
	items, next := paged(out, p.Limit, func(x IndexRunRow) Cursor { return Cursor{T: x.CreatedAt, ID: x.ID} })
	return items, next, nil
}

// RepoFileRow is the repository's .kritika.yaml as the last review that ran
// read it: the review, the merge base it read the file at, and the file,
// nil when there was none there.
type RepoFileRow struct {
	ReviewID string
	Commit   string
	Doc      *string
}

// LastRepoFiles reads, for each of the account's repositories that has one,
// the .kritika.yaml its last review with a context pack read, keyed by
// repository id. The pack is chosen before its files are read, so only one
// pack per repository is unpacked, not every pack of the account.
func LastRepoFiles(ctx context.Context, tx pgx.Tx) (map[string]RepoFileRow, error) {
	rows, err := tx.Query(ctx, `
		SELECT x.repository_id, x.review_id, c.base_sha, c.repo_files ->> '.kritika.yaml'
		FROM (SELECT DISTINCT ON (p.repository_id) p.repository_id, r.id AS review_id, c.runner_run_id
			FROM context_packs c JOIN runner_runs rr ON rr.id = c.runner_run_id
			JOIN reviews r ON r.id = rr.review_id JOIN pull_requests p ON p.id = r.pull_request_id
			ORDER BY p.repository_id, c.created_at DESC) x
		JOIN context_packs c ON c.runner_run_id = x.runner_run_id`)
	if err != nil {
		return nil, fmt.Errorf("store: last repository files: %w", err)
	}
	type keyed struct {
		repoID string
		row    RepoFileRow
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (keyed, error) {
		var k keyed
		err := r.Scan(&k.repoID, &k.row.ReviewID, &k.row.Commit, &k.row.Doc)
		return k, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: last repository files: %w", err)
	}
	out := make(map[string]RepoFileRow, len(list))
	for _, k := range list {
		out[k.repoID] = k.row
	}
	return out, nil
}

// LastRepoFile reads the .kritika.yaml that the repository's last review with
// a context pack read. It returns ErrNotFound when no review has one yet.
func LastRepoFile(ctx context.Context, tx pgx.Tx, repositoryID string) (RepoFileRow, error) {
	var row RepoFileRow
	err := tx.QueryRow(ctx, `
		SELECT r.id, c.base_sha, c.repo_files ->> '.kritika.yaml'
		FROM context_packs c JOIN runner_runs rr ON rr.id = c.runner_run_id JOIN reviews r ON r.id = rr.review_id
		WHERE c.runner_run_id = (SELECT c.runner_run_id
			FROM context_packs c JOIN runner_runs rr ON rr.id = c.runner_run_id
			JOIN reviews r ON r.id = rr.review_id JOIN pull_requests p ON p.id = r.pull_request_id
			WHERE p.repository_id = $1 ORDER BY c.created_at DESC LIMIT 1)`, repositoryID).Scan(&row.ReviewID, &row.Commit, &row.Doc)
	if errors.Is(err, pgx.ErrNoRows) {
		return RepoFileRow{}, ErrNotFound
	}
	if err != nil {
		return RepoFileRow{}, fmt.Errorf("store: last repository file: %w", err)
	}
	return row, nil
}
