//go:build integration

package store

import (
	"context"
	"testing"

	"github.com/home-operations/kritika/internal/tuning"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestReadsPlanForTheirAccount: a read of an account with many rows reads no
// more of them on a connection that served an account with none first than on
// a connection of its own.
func TestReadsPlanForTheirAccount(t *testing.T) {
	s := openStore(t)
	ctx := t.Context()
	if err := s.ApplyConfig(ctx, parse(t, soloAccount("plan-quiet")+`
  plan-busy-bot:
    accounts: [plan-busy]
    clientId: Iv1.busy
    privateKey: { env: KRITIKA_TEST_TOKEN }
    webhookSecret: { env: KRITIKA_TEST_TOKEN }
`)); err != nil {
		t.Fatal(err)
	}
	listRepos(t, s, "plan-quiet", "plan-quiet/one")
	listRepos(t, s, "plan-busy", "plan-busy/one")
	quiet, busy := accountID(t, s, "plan-quiet"), accountID(t, s, "plan-busy")
	for _, stmt := range []string{
		`INSERT INTO pull_requests (account_id, repository_id, number, head_sha)
			SELECT account_id, id, n, 'h' FROM repositories, generate_series(1, 200) n WHERE name = 'plan-busy/one'`,
		`INSERT INTO reviews (account_id, pull_request_id, head_sha, status, finished_at)
			SELECT p.account_id, p.id, 'h', 'completed', now() FROM pull_requests p JOIN repositories r ON r.id = p.repository_id
			WHERE r.name = 'plan-busy/one'`,
		`INSERT INTO usage (account_id, repository_id, review_id, role, model, cost_usd)
			SELECT v.account_id, p.repository_id, v.id, 'review', 'm', 1 FROM reviews v JOIN pull_requests p ON p.id = v.pull_request_id
			JOIN repositories r ON r.id = p.repository_id, generate_series(1, 20) WHERE r.name = 'plan-busy/one'`,
		`INSERT INTO findings (account_id, review_id, path, line, severity, title, explanation)
			SELECT v.account_id, v.id, 'a.go', n, 'p0', 't', 'e' FROM reviews v JOIN pull_requests p ON p.id = v.pull_request_id
			JOIN repositories r ON r.id = p.repository_id, generate_series(1, 5) n WHERE r.name = 'plan-busy/one'`,
		`ANALYZE pull_requests, reviews, usage, findings`,
	} {
		if _, err := s.owner.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name string
		read func(ctx context.Context, tx pgx.Tx) error
	}{
		{"month usage", func(ctx context.Context, tx pgx.Tx) error { _, err := ReadMonthUsage(ctx, tx); return err }},
		{"attention", func(ctx context.Context, tx pgx.Tx) error { _, err := ReadAttention(ctx, tx); return err }},
		// With parameters, a prepared statement can keep one plan only after
		// five runs.
		{"pull requests", func(ctx context.Context, tx pgx.Tx) error {
			_, _, err := ListPulls(ctx, tx, PullFilter{}, Page{Limit: 50})
			return err
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// rowsRead runs the read once per account given, on one connection,
			// and counts the table rows that the last one read.
			rowsRead := func(accounts ...string) int64 {
				cfg, err := poolConfig(testEnv(t, "KRITIKA_TEST_APP_URL"), "kritika-app", tuning.Get().Store.AppStatementTimeout, 1)
				if err != nil {
					t.Fatal(err)
				}
				pool, err := pgxpool.NewWithConfig(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				// The counters can still hold the transactions before this one.
				counted := func(tx pgx.Tx) (n int64, err error) {
					err = tx.QueryRow(ctx, `SELECT sum(coalesce(seq_tup_read, 0) + coalesce(idx_tup_fetch, 0))
						FROM pg_stat_xact_user_tables`).Scan(&n)
					return n, err
				}
				var n int64
				for _, account := range accounts {
					if err := withAccount(ctx, pool, pgx.TxOptions{}, account, func(tx pgx.Tx) error {
						before, err := counted(tx)
						if err != nil {
							return err
						}
						if err := tt.read(ctx, tx); err != nil {
							return err
						}
						after, err := counted(tx)
						n = after - before
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				return n
			}
			own := rowsRead(busy)
			after := rowsRead(quiet, quiet, quiet, quiet, quiet, quiet, quiet, quiet, busy)
			t.Logf("rows read: %d on its own connection, %d after the quiet account", own, after)
			if after > 2*own {
				t.Errorf("read %d rows after the quiet account, want about the %d of a connection of its own", after, own)
			}
		})
	}
}
