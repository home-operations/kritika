//go:build integration

package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/configfile/configfiletest"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/store/storetest"
)

type recoveryPublicationForge struct {
	*localForge
	live forge.OpenPullRequest
	move string
	read func(context.Context) error
}

func (f *recoveryPublicationForge) PullRequest(ctx context.Context, _, _ string, _ int) (forge.OpenPullRequest, error) {
	if f.read != nil {
		return f.live, f.read(ctx)
	}
	return f.live, nil
}

func (f *recoveryPublicationForge) FindComment(ctx context.Context, owner, repo string, number int, login, marker string) (int64, error) {
	// Forgejo saw a push after the worker began delivery, before the
	// webhook carrying the new head reached the database.
	if f.move != "" {
		f.live.HeadSHA = f.move
	}
	return f.localForge.FindComment(ctx, owner, repo, number, login, marker)
}

func TestRecoveryPublicationChecksLiveHead(t *testing.T) {
	t.Setenv("TEST_FORGE_TOKEN", "test-token")
	t.Setenv("TEST_RECOVERY_TOKEN", "kritika_recovery_"+strings.Repeat("x", 43))
	file := configfiletest.Load(t, `
auth:
  reviewRecovery:
    token: {env: TEST_RECOVERY_TOKEN}
    author: automation-bot
    baseRef: main
    repositories: [rr/widgets]
    listenAddr: ":8443"
    tlsCertFile: /certs/tls.crt
    tlsKeyFile: /certs/tls.key
forgejo:
  rr-connection:
    host: forge.example.com
    accounts: [rr]
    privateKey: {env: TEST_FORGE_TOKEN}
    webhookSecret: {env: TEST_FORGE_TOKEN}
`)
	st := storetest.Open(t)
	ctx := t.Context()
	if err := st.ApplyConfig(ctx, file); err != nil {
		t.Fatal(err)
	}
	const repo = "rr/widgets"
	storetest.Repositories(t, st, file, repo)
	account, _ := file.Account(configfile.ForgeForgejo, "rr")
	repoID := configfile.RepositoryID(account.ID(), repo)
	head, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for i, tt := range []struct {
		name, move string
		want       store.ReviewStatus
		storeMoves bool
	}{
		{name: "same head", want: store.ReviewCompleted},
		{name: "push during summary lookup", move: next, want: store.ReviewSuperseded},
		{name: "ingest advances after the last live read", storeMoves: true, want: store.ReviewSuperseded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			number := i + 20
			jobID := int64(9000000000000 + i)
			client := &recoveryPublicationForge{
				localForge: &localForge{}, move: tt.move, live: forge.OpenPullRequest{
					Number: number, Author: "automation-bot", State: "open", HeadSHA: head, BaseRef: "main",
				},
			}
			data, err := json.Marshal(publicationInput{Version: 1,
				Review: configfile.Review{Approve: true, Apply: true}, Trigger: jobs.TriggerRecovery,
			})
			if err != nil {
				t.Fatal(err)
			}
			var pullID, reviewID string
			if err := st.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
				if err := tx.QueryRow(ctx, `INSERT INTO pull_requests (account_id, repository_id, number, author, base_ref, head_sha)
					VALUES ($1, $2, $3, 'automation-bot', 'main', $4) RETURNING id`, account.ID(), repoID, number, head).
					Scan(&pullID); err != nil {
					return err
				}
				return tx.QueryRow(ctx, `INSERT INTO reviews (account_id, pull_request_id, head_sha, status, trigger, river_job_id, publication)
					VALUES ($1, $2, $3, 'prepared', 'recovery', $4, $5) RETURNING id`, account.ID(), pullID, head, jobID, data).
					Scan(&reviewID)
			}); err != nil {
				t.Fatal(err)
			}
			if tt.storeMoves {
				reads := 0
				client.read = func(ctx context.Context) error {
					reads++
					if reads < 3 {
						return nil
					}
					return st.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
						_, err := tx.Exec(ctx, `UPDATE pull_requests SET head_sha = $1 WHERE id = $2`, next, pullID)
						return err
					})
				}
			}
			worker := &Publish{Store: st, Current: configfile.NewCurrent(file), Forges: &forges{f: client},
				Logger: slog.New(slog.DiscardHandler)}
			job := &river.Job[jobs.PublishArgs]{
				JobRow: &rivertype.JobRow{ID: jobID, Kind: jobs.QueuePublish, Attempt: 1, MaxAttempts: 2},
				Args: jobs.PublishArgs{ReviewArgs: jobs.ReviewArgs{
					AccountID: account.ID(), RepositoryID: repoID, Number: number, HeadSHA: head, Trigger: jobs.TriggerRecovery,
				}, ReviewID: reviewID},
			}
			if err := worker.Work(ctx, job); err != nil {
				t.Fatal(err)
			}
			var status store.ReviewStatus
			var current bool
			err = st.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
				var err error
				status, current, err = store.ReviewHeadStatus(ctx, tx, reviewID)
				return err
			})
			if err != nil || status != tt.want || current == tt.storeMoves {
				t.Fatalf("status = %s, stored head still exact = %t, %v; want %s and exact = %t", status, current, err, tt.want, !tt.storeMoves)
			}
			if len(client.approvals) != 0 || client.dismissals != 0 {
				t.Fatal("recovery altered approvals")
			}
			if tt.move != "" && (len(client.comments) != 0 || client.status != "" || len(client.inline) != 0) {
				t.Fatal("review evidence was published after the live head moved")
			}
			if tt.want == store.ReviewCompleted && (len(client.comments) != 1 || client.status == "") {
				t.Fatal("review evidence was not published when the live head matched")
			}
			var counted int
			err = st.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT auto_reviews FROM pull_requests WHERE id = $1`, pullID).Scan(&counted)
			})
			if err != nil || (tt.want == store.ReviewCompleted) != (counted == 1) {
				t.Fatalf("automatic review count = %d, %v", counted, err)
			}
		})
	}
	t.Run("a restart can retry its own unfinished review", func(t *testing.T) {
		testRecoveryRetriesUnfinished(t, st, file, account, repoID, head)
	})
}

func testRecoveryRetriesUnfinished(t *testing.T, st *store.Store, file *configfile.File, account *configfile.Account, repoID, head string) {
	t.Helper()
	ctx := t.Context()
	const number, jobID = 30, 9000000000030
	var pullID, reviewID string
	err := st.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO pull_requests (account_id, repository_id, number, author, base_ref, head_sha)
			VALUES ($1, $2, $3, 'automation-bot', 'main', $4) RETURNING id`, account.ID(), repoID, number, head).
			Scan(&pullID); err != nil {
			return err
		}
		if _, err := store.RecordReviewRecovery(ctx, tx, pullID, head, "origin"); err != nil {
			return err
		}
		started, err := store.StartReview(ctx, tx, store.NewReview{
			AccountID: account.ID(), PullRequestID: pullID, HeadSHA: head, Trigger: jobs.TriggerRecovery, JobID: jobID,
		})
		reviewID = started.ReviewID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	worker := &Review{Store: st, Current: configfile.NewCurrent(file), Logger: slog.New(slog.DiscardHandler)}
	newReview, _, err := worker.start(ctx, jobs.ReviewArgs{
		AccountID: account.ID(), RepositoryID: repoID, Number: number, HeadSHA: head, Trigger: jobs.TriggerRecovery,
	}, &pullRequest{id: pullID}, "", "", jobID, nil)
	if err != nil || newReview.ReviewID == "" || newReview.ReviewID == reviewID {
		t.Fatalf("retry started %+v, %v", newReview, err)
	}
	if err := st.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
		status, _, err := store.ReviewHeadStatus(ctx, tx, reviewID)
		if err == nil && status != store.ReviewFailed {
			t.Errorf("earlier attempt = %s, want failed", status)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
