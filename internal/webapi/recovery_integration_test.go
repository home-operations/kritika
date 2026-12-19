//go:build integration

package webapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/home-operations/kritika/internal/auth"
	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/configfile/configfiletest"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/runspec"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/store/storetest"
)

type recoveryForge struct {
	forge.Client
	pulls map[int]forge.OpenPullRequest
}

func (f *recoveryForge) For(context.Context, *configfile.Connection, string) (forge.Client, error) {
	return f, nil
}

func (f *recoveryForge) PullRequest(_ context.Context, _, _ string, n int) (forge.OpenPullRequest, error) {
	p, ok := f.pulls[n]
	if !ok {
		return p, forge.ErrNotFound
	}
	return p, nil
}

func TestMCPReviewRecovery(t *testing.T) {
	t.Setenv("KRITIKA_TEST_TOKEN", "test-token")
	t.Setenv("KRITIKA_TEST_RECOVERY_TOKEN", recoveryTestToken)
	cfg := configfiletest.Load(t, strings.Replace(integrationConfig, "auth:\n", "auth:"+recoveryConfigFields, 1)+`
forgejo:
  recovery-bot:
    accounts: [rc, other]
    host: forge.example.com
    privateKey: {env: KRITIKA_TEST_TOKEN}
    webhookSecret: {env: KRITIKA_TEST_TOKEN}
`)
	ctx := t.Context()
	st := storetest.Open(t)
	owner, err := pgxpool.New(ctx, storetest.Env(t, "KRITIKA_TEST_OWNER_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	if err := st.ApplyConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	storetest.Repositories(t, st, cfg, "rc/one", "rc/two")
	current := configfile.NewCurrent(cfg)
	webURL, _ := url.Parse("https://kritika.example")
	logger := slog.New(slog.DiscardHandler)
	h, err := auth.New(auth.Config{Store: st, Current: current, WebURL: webURL, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	queue, err := river.NewClient(riverpgxv5.New(st.App()), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	f := &recoveryForge{pulls: map[int]forge.OpenPullRequest{}}
	srv := New(Config{Store: st, Current: current, Auth: h, WebURL: webURL, Logger: logger,
		ReviewRecovery: &ReviewRecovery{Forges: f, Queue: queue}})
	public := httptest.NewServer(srv.Handler())
	t.Cleanup(public.Close)
	recovery := httptest.NewTLSServer(srv.RecoveryHandler())
	t.Cleanup(recovery.Close)
	e := &apiEnv{t: t, st: st, owner: owner, file: cfg}
	admin := e.token("recovery-dashboard-admin", store.SessionGrant{Role: store.RoleAdmin}, nil)
	client := mcp.NewClient(&mcp.Implementation{Name: "gateway-fixture"}, nil)
	connect := func(server *httptest.Server, token, endpoint string) (*mcp.ClientSession, error) {
		transport := server.Client().Transport
		return client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: server.URL + endpoint, HTTPClient: &http.Client{Transport: bearer{token: token, transport: transport}},
		}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	}
	for _, tt := range []struct {
		server          *httptest.Server
		token, endpoint string
	}{{recovery, admin, recoveryPath}, {public, recoveryTestToken, mcpPath}, {public, recoveryTestToken, recoveryPath}} {
		if cs, err := connect(tt.server, tt.token, tt.endpoint); err == nil {
			_ = cs.Close()
			t.Fatalf("unexpected sign-in to %s", tt.endpoint)
		}
	}
	session, err := connect(recovery, recoveryTestToken, recoveryPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if got := session.InitializeResult().ProtocolVersion; got != "2025-11-25" {
		t.Fatalf("negotiated %q, want MCP 2025-11-25", got)
	}
	list, err := session.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "recover_review" {
		t.Fatalf("recovery tools = %+v, %v", list, err)
	}
	t.Run("outside grant", func(t *testing.T) {
		for _, scope := range []struct{ forge, repo string }{{"forgejo", "rc/two"}, {"github", "rc/one"}} {
			args := map[string]any{"forge": scope.forge, "repository": scope.repo, "number": 1,
				"expectedHead": strings.Repeat("a", 40), "requestId": "one"}
			if got := callTool(t, session, "recover_review", args, nil); !strings.Contains(got, "outside review recovery scope") {
				t.Errorf("scope error = %s", got)
			}
		}
	})
	testReviewRecoveryEvidence(t, e, f, queue, session)
}

func testReviewRecoveryEvidence(t *testing.T, e *apiEnv, f *recoveryForge, queue *river.Client[pgx.Tx], session *mcp.ClientSession) {
	t.Helper()
	account, _ := e.file.Account(configfile.ForgeForgejo, "rc")
	repoID := configfile.RepositoryID(account.ID(), "rc/one")
	head, old := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for i, tt := range []struct {
		name, status, skipReason, outcome, alter string
		partial, earlier, alreadyClean, liveJob  bool
		live                                     func(*forge.OpenPullRequest)
	}{
		{name: "missing", outcome: recoveryQueued},
		{name: "failed", status: "failed", outcome: recoveryQueued},
		{name: "partial", status: "completed", partial: true, outcome: recoveryQueued},
		{name: "stale", earlier: true, outcome: recoveryQueued},
		{name: "rollback", status: "skipped", skipReason: runspec.SkipUnchangedPatch, earlier: true, outcome: recoveryQueued},
		{name: "clean", status: "completed", outcome: recoveryIneligible},
		{name: "clean before a later partial", status: "completed", partial: true, alreadyClean: true, outcome: recoveryIneligible},
		{name: "policy skip", status: "skipped", skipReason: "filtered", outcome: recoveryIneligible},
		{name: "canceled", status: "canceled", outcome: recoveryIneligible},
		{name: "capped", status: "capped", outcome: recoveryIneligible},
		{name: "paused", alter: "paused = true", outcome: recoveryIneligible},
		{name: "blocked by a job even on another head", liveJob: true, outcome: recoveryBusy},
		{name: "local ingest is behind the forge", alter: "head_sha = 'old'", outcome: recoveryBusy},
		{name: "head moved before admission", live: func(p *forge.OpenPullRequest) { p.HeadSHA = old }, outcome: recoveryHeadMoved},
		{name: "human", live: func(p *forge.OpenPullRequest) { p.Author = "a-human" }, outcome: recoveryIneligible},
		{name: "other bot", live: func(p *forge.OpenPullRequest) { p.Author = "repair-bot" }, outcome: recoveryIneligible},
		{name: "other base", live: func(p *forge.OpenPullRequest) { p.BaseRef = "stable" }, outcome: recoveryIneligible},
		{name: "closed", live: func(p *forge.OpenPullRequest) { p.State = "closed" }, outcome: recoveryIneligible},
		{name: "draft", live: func(p *forge.OpenPullRequest) { p.Draft = true }, outcome: recoveryIneligible},
		{name: "fork", live: func(p *forge.OpenPullRequest) { p.Fork = true }, outcome: recoveryIneligible},
	} {
		t.Run(tt.name, func(t *testing.T) {
			number := i + 10
			live := forge.OpenPullRequest{
				Number: number, Author: "automation-bot", State: "open", HeadSHA: head, BaseRef: "main",
			}
			if tt.live != nil {
				tt.live(&live)
			}
			f.pulls[number] = live
			prID := e.scalar(`INSERT INTO pull_requests (account_id, repository_id, number, author, base_ref, head_sha)
				VALUES ($1, $2, $3, 'automation-bot', 'main', $4) RETURNING id::text`, account.ID(), repoID, number, head)
			if tt.alter != "" {
				e.exec(`UPDATE pull_requests SET `+tt.alter+` WHERE id = $1`, prID)
			}
			record := func(sha, status, reason string, partial bool) {
				e.exec(`INSERT INTO reviews (account_id, pull_request_id, head_sha, status, trigger, partial, skip_reason, finished_at)
					VALUES ($1, $2, $3, $4, 'synchronize', $5, $6, now())`, account.ID(), prID, sha, status, partial, reason)
			}
			if tt.alreadyClean {
				record(head, "completed", "", false)
			}
			if tt.earlier {
				record(old, "completed", "", false)
			}
			if tt.status != "" {
				record(head, tt.status, tt.skipReason, tt.partial)
			}
			if tt.liveJob {
				if _, err := queue.Insert(t.Context(), jobs.ReviewArgs{
					AccountID: account.ID(), RepositoryID: repoID, Number: number, HeadSHA: old, Trigger: jobs.TriggerSynchronize,
				}, nil); err != nil {
					t.Fatal(err)
				}
			}
			args := map[string]any{"forge": "forgejo", "repository": "rc/one", "number": number, "expectedHead": head, "requestId": "original"}
			var got recoveryResult
			callTool(t, session, "recover_review", args, &got)
			wantHead := head
			if tt.outcome == recoveryHeadMoved {
				wantHead = old
			}
			if got != (recoveryResult{HeadSHA: wantHead, Outcome: tt.outcome}) {
				t.Fatalf("result = %+v; want %s on %s", got, tt.outcome, wantHead)
			}
			jobsSQL := ` FROM river_job WHERE args->>'repository_id' = $1 AND (args->>'number')::int = $2 AND args->>'trigger' = 'recovery'`
			wantJobs := "0"
			if tt.outcome == recoveryQueued {
				wantJobs = "1"
			}
			if count := e.scalar("SELECT count(*)::text"+jobsSQL, repoID, number); count != wantJobs {
				t.Fatalf("number of queued recovery jobs = %s, want %s", count, wantJobs)
			}
			if tt.outcome == recoveryQueued {
				if queuedHead := e.scalar("SELECT args->>'head_sha'"+jobsSQL, repoID, number); queuedHead != head {
					t.Fatalf("job submitted for %s instead of %s", queuedHead, head)
				}
				if gotQueue := e.scalar("SELECT queue"+jobsSQL, repoID, number); gotQueue != jobs.QueueRecovery {
					t.Fatalf("recovery job submitted to %q, want %q", gotQueue, jobs.QueueRecovery)
				}
				e.exec("DELETE"+jobsSQL, repoID, number) // River reclaimed the job before the caller retried.
				args["requestId"] = fmt.Sprintf("another-caller-%d", number)
				callTool(t, session, "recover_review", args, &got)
				if got.Outcome != recoveryRequested {
					t.Fatalf("retry after River cleanup = %+v", got)
				}
				var visible int
				err := e.st.WithAccount(t.Context(), configfile.AccountID(configfile.ForgeForgejo, "other"), func(tx pgx.Tx) error {
					return tx.QueryRow(t.Context(), `SELECT count(*) FROM review_recoveries WHERE pull_request_id = $1`, prID).Scan(&visible)
				})
				if err != nil || visible != 0 {
					t.Fatalf("other account sees %d recovery rows: %v", visible, err)
				}
			}
		})
	}
}
