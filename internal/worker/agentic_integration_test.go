//go:build integration

package worker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/home-operations/kritika/internal/adapter"
	"github.com/home-operations/kritika/internal/agent"
	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/configfile/configfiletest"
	"github.com/home-operations/kritika/internal/contextpack"
	"github.com/home-operations/kritika/internal/executor"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/gateway"
	"github.com/home-operations/kritika/internal/gitfetch"
	"github.com/home-operations/kritika/internal/indexer"
	"github.com/home-operations/kritika/internal/ingest"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/metrics"
	"github.com/home-operations/kritika/internal/model"
	"github.com/home-operations/kritika/internal/runspec"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/store/storetest"
	"github.com/home-operations/kritika/internal/transcript"
	"github.com/home-operations/kritika/internal/tuning"
	"github.com/home-operations/kritika/internal/webhook"
)

const agenticConfigYAML = `
providers:
  gateway:
    type: openai
    baseUrl: %[1]s/v1
    apiKey: { env: TEST_SECRET }
    concurrency: 1
  opencode:
    type: opencode
    baseUrl: %[1]s/v1
    apiKey: { env: TEST_SECRET }
review:
  model: gateway/agent-model
apps:
  acme-bot:
    accounts: [acme]
    clientId: Iv1.x
    privateKey: { env: TEST_PEM }
    webhookSecret: { env: TEST_SECRET }
  globex-bot:
    accounts: [globex]
    clientId: Iv1.y
    privateKey: { env: TEST_PEM }
    webhookSecret: { env: TEST_SECRET }
agent:
  steps: 6
  commandTimeout: 5s
rules:
  - { id: into-main, rule: Keep main releasable., when: [{ expr: 'pr.baseRef == "main"' }] }
  - { id: renovate, rule: Say what the update breaks., when: [{ expr: 'pr.headRef.startsWith("renovate/")' }] }
`

// agentJobTimeout is the harness client's JobTimeout.
const agentJobTimeout = 2 * time.Second

// modelScript is how scriptedModel answers.
type modelScript int

const (
	// scriptSubmit answers grep, then read_file, then submit_review.
	scriptSubmit modelScript = iota
	// scriptProse only ever answers in prose, so the agent never submits.
	scriptProse
	// scriptReject refuses the key and echoes it back in the error.
	scriptReject
	// scriptStall answers grep, then calls stalled and never answers again.
	scriptStall
	// scriptRun has curl fetch a release page, then submits.
	scriptRun
	// scriptRunNoSubmit calls curl, then exhausts its steps without submitting.
	scriptRunNoSubmit
	// scriptSkill reads the skill review-go, then submits.
	scriptSkill
	// scriptTruncated submits a review the output cap cut off.
	scriptTruncated
	// scriptReadDiff reads main.go's part of the diff, then submits.
	scriptReadDiff
	// scriptParts submits at once, whichever part of a split review asks.
	scriptParts
	// scriptPartFails answers the second part of a split review in prose,
	// so it never submits, and submits the others at once.
	scriptPartFails
)

// scriptedModel is an OpenAI-compatible chat completions endpoint.
type scriptedModel struct {
	mu       sync.Mutex
	script   modelScript
	step     int
	auth     []string
	systems  []string
	requests int
	// toolResults are the contents of the tool messages the model was sent.
	toolResults []string
	// maxTokens is each request's answer cap.
	maxTokens []int64
	// stalled runs once when scriptStall starts holding a request.
	stalled func()
	// bodies are the requests as the provider received them.
	bodies [][]byte
	// sessions are the conversations the requests named.
	sessions []string
	// efforts are each request's reasoning effort, "" for none.
	efforts []string
	// failMerges is how many split reviews' summary calls still fail with
	// a 503 before one is answered.
	failMerges int
	// merges are the models the summary calls asked for.
	merges []string
	// catalog is the model IDs it lists, and models those each chat
	// request asked for.
	catalog, models []string
}

func (m *scriptedModel) reset(script modelScript) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.script, m.step = script, 0
}

// failMerge records a summary call that asked for asked and reports whether
// it fails. m.mu is held.
func (m *scriptedModel) failMerge(asked string) bool {
	m.merges = append(m.merges, asked)
	if m.failMerges == 0 {
		return false
	}
	m.failMerges--
	return true
}

// serveCatalog lists m.catalog as the Models API does.
func (m *scriptedModel) serveCatalog(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	data := make([]map[string]string, 0, len(m.catalog))
	for _, id := range m.catalog {
		data = append(data, map[string]string{"id": id, "object": "model"})
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

func (m *scriptedModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Model               string `json:"model"`
		MaxCompletionTokens int64  `json:"max_completion_tokens"`
		ReasoningEffort     string `json:"reasoning_effort"`
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &req)
	merging := len(req.Messages) > 0 && strings.Contains(fmt.Sprint(req.Messages[0].Content), "writing the summary of a review that was split")
	m.mu.Lock()
	m.bodies = append(m.bodies, body)
	m.requests++
	m.step++
	step, script := m.step, m.script
	m.auth = append(m.auth, r.Header.Get("Authorization"))
	m.sessions = append(m.sessions, r.Header.Get("x-opencode-session"))
	m.maxTokens = append(m.maxTokens, req.MaxCompletionTokens)
	m.efforts = append(m.efforts, req.ReasoningEffort)
	m.models = append(m.models, req.Model)
	if len(req.Messages) > 0 && req.Messages[0].Role == "system" {
		m.systems = append(m.systems, fmt.Sprint(req.Messages[0].Content))
	}
	for _, msg := range req.Messages {
		if msg.Role == "tool" {
			m.toolResults = append(m.toolResults, fmt.Sprint(msg.Content))
		}
	}
	fail := merging && m.failMerge(req.Model)
	m.mu.Unlock()

	if fail {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"overloaded","type":"server_error"}}`))
		return
	}

	if script == scriptStall && step > 1 {
		m.mu.Lock()
		stalled := m.stalled
		m.stalled = nil
		m.mu.Unlock()
		if stalled != nil {
			stalled()
		}
		<-r.Context().Done()
		return
	}
	if script == scriptReject {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"invalid api key %s","type":"auth"}}`, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		return
	}
	message := `{"role":"assistant","content":"Still looking."}`
	finish := "stop"
	tool := func(name, args string) string {
		b, _ := json.Marshal(args)
		return fmt.Sprintf(`{"role":"assistant","content":null,"tool_calls":[{"id":"c%d","type":"function","function":{"name":%q,"arguments":%s}}]}`,
			step, name, b)
	}
	switch script {
	case scriptRun, scriptRunNoSubmit:
		finish = "tool_calls"
		message = tool("run", `{"command":"curl","args":["-sS","https://releases.example.com/b/v2"]}`)
		if step > 1 {
			message = tool("submit_review", `{"summary":{"take":"Bumps b to v2.","praise":[]},"findings":[]}`)
			if script == scriptRunNoSubmit {
				finish, message = "stop", `{"role":"assistant","content":"Still looking."}`
			}
		}
	}
	if script == scriptSkill {
		finish = "tool_calls"
		message = tool("load_skill", `{"name":"review-go"}`)
		if step > 1 {
			message = tool("submit_review", `{"summary":{"take":"Adds v3.","praise":[]},"findings":[]}`)
		}
	}
	if script == scriptParts || script == scriptPartFails {
		finish = "tool_calls"
		message = tool("submit_review", `{"summary":{"take":"Reviews its part.","praise":[]},"findings":[]}`)
		switch {
		case merging:
			message = tool("summary", `{"headline":"Adds two directories","take":"The whole change, merged.","praise":[]}`)
		case script == scriptPartFails && len(req.Messages) > 1 && strings.Contains(fmt.Sprint(req.Messages[1].Content), "this is part 2"):
			finish, message = "stop", `{"role":"assistant","content":"Still looking."}`
		}
	}
	if script == scriptReadDiff {
		finish = "tool_calls"
		message = tool("read_diff", `{"path":"main.go"}`)
		if step > 1 {
			message = tool("submit_review", `{"summary":{"take":"Adds v4.","praise":[]},"findings":[]}`)
		}
	}
	if script == scriptTruncated {
		finish = "length"
		message = tool("submit_review", `{"summary":{"take":"Adds`)
	}
	if script == scriptSubmit || script == scriptStall {
		finish = "tool_calls"
		switch step {
		case 1:
			message = tool("grep", `{"pattern":"func b"}`)
		case 2:
			message = tool("read_file", `{"path":"main.go"}`)
		default:
			message = tool("submit_review", `{"summary":{"take":"Adds b.","praise":[]},"findings":[`+
				`{"path":"main.go","line":3,"severity":"p1","category":"correctness","title":"b is unused","explanation":"Nothing calls b."}]}`)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":"x","object":"chat.completion","created":1,"model":%q,`+
		`"choices":[{"index":0,"message":%s,"finish_reason":%q}],`+
		`"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"cost":0.01}}`, cmp.Or(req.Model, "agent-model"), message, finish)
}

type agentRunRow struct {
	stop, model, errText         string
	steps                        int
	toolCalls, timeline, sources string
	input, output                int64
	cost                         float64
}

// agenticHarness drives agentic reviews of acme/widgets through River,
// the local executor and the real runner.
type agenticHarness struct {
	prepare *Prepare
	publish *Publish
	number  int
	ctx     context.Context
	st      *store.Store
	svc     *ingest.Service
	// insertOnly enqueues jobs without working them, as the web API does.
	insertOnly *river.Client[pgx.Tx]
	queue      *river.Client[pgx.Tx]
	file       *configfile.File
	account    *configfile.Account
	other      *configfile.Account
	lf         *localForge
	exec       *hookExecutor
	review     *Review
	// gatewayURL is the worker's gateway the runner calls its model
	// through, which calls sm with the account's key.
	gatewayURL string
	sm         *scriptedModel
	// fe is the gateway's embedder, used once the configuration names one.
	fe *fakeEmbedder
	// config is the configuration file h.file was parsed from.
	config string
	dir    string
	base   string
	head   string
	// fakeJob is the last River job id startReview gave a review.
	fakeJob int64
}

// setHead moves the pull request's head to head, as ingest does on a push.
func (h *agenticHarness) setHead(t *testing.T, pr *pullRequest, head string) {
	t.Helper()
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		_, err := tx.Exec(h.ctx, `UPDATE pull_requests SET head_sha = $2 WHERE id = $1`, pr.id, head)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pr.headSHA = head
}

// startReview records a review of args.HeadSHA on pr as the worker does,
// under a River job id of its own. The checks here review heads that the pull
// request never had. So startReview moves its head there for the start, which
// refuses a head that moved (store.StartReview), and back after it.
func (h *agenticHarness) startReview(t *testing.T, args jobs.ReviewArgs, pr *pullRequest) store.Started {
	t.Helper()
	current := pr.headSHA
	h.setHead(t, pr, args.HeadSHA)
	h.fakeJob++
	s, _, err := h.review.start(h.ctx, args, pr, h.base, "", 9_000_000+h.fakeJob, nil)
	h.setHead(t, pr, current)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newAgenticHarness(t *testing.T, number int) *agenticHarness {
	t.Helper()
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	appStore := storetest.Open(t)

	h := &agenticHarness{number: number, ctx: ctx, st: appStore, sm: &scriptedModel{}, fe: &fakeEmbedder{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", h.sm.serveCatalog)
	mux.Handle("/", h.sm)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("TEST_PEM", "pem")
	t.Setenv("TEST_SECRET", "model-key")
	t.Setenv("KRITIKA_RUNNER_JOB_TEMPLATE", `{"spec":{"activeDeadlineSeconds":60}}`)
	// Credentials in the provider's URL, which the SDK prints in its errors,
	// must not reach a runner either.
	providerURL := strings.Replace(srv.URL, "http://", "http://kritika:provider-secret@", 1)
	h.config = fmt.Sprintf(agenticConfigYAML, providerURL)
	var err error
	if h.file, err = configfiletest.Parse(t, h.config); err != nil {
		t.Fatal(err)
	}
	if err := appStore.ApplyConfig(ctx, h.file); err != nil {
		t.Fatal(err)
	}
	storetest.Repositories(t, appStore, h.file, "acme/widgets")
	h.account, _ = h.file.Account(configfile.ForgeGitHub, "acme")
	h.other, _ = h.file.Account(configfile.ForgeGitHub, "globex")
	h.dir, h.base, h.head = testRepo(t)
	// The run tool's curl: prints what it was given and fetches nothing.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte("#!/bin/sh\necho fetched \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// PATH holds that curl alone, so the run tool offers nothing the host
	// happens to have.
	t.Setenv("PATH", bin)
	h.lf = &localForge{dir: h.dir, base: h.base, tip: h.head}
	h.exec = &hookExecutor{inner: &executor.Local{}, st: appStore}

	insertOnly, err := river.NewClient(riverpgxv5.New(appStore.App()), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	h.svc = ingest.NewService(appStore, insertOnly)
	h.insertOnly = insertOnly
	workers := river.NewWorkers()
	steppers := &adapter.Steppers{Build: adapter.BuildStepper}
	h.review = &Review{
		Store: appStore, Current: configfile.NewCurrent(h.file), Forges: &forges{f: h.lf},
		Executor: h.exec, Steppers: steppers, Logger: logger, superviseEvery: 50 * time.Millisecond,
	}
	gw := httptest.NewServer(&gateway.Server{
		Store: appStore, Current: h.review.Current, Logger: logger,
		Proxy: http.NotFoundHandler(), Steppers: steppers,
		Embedders: &adapter.Embedders{Build: func(configfile.Embedding) model.Embedder { return h.fe }},
	})
	t.Cleanup(gw.Close)
	h.gatewayURL = gw.URL
	h.review.GatewayURL, h.review.GatewayTokenTTL = gw.URL, time.Hour
	river.AddWorker(workers, h.review)
	h.prepare = &Prepare{Base: h.review.Base, Steppers: h.review.Steppers, WebURL: h.review.WebURL}
	river.AddWorker(workers, h.prepare)
	h.publish = &Publish{Base: h.review.Base, WebURL: h.review.WebURL}
	river.AddWorker(workers, h.publish)
	client, err := river.NewClient(riverpgxv5.New(appStore.App()), &river.Config{
		Queues: map[string]river.QueueConfig{jobs.QueueReview: {MaxWorkers: 1}, jobs.QueuePrepare: {MaxWorkers: 1}, jobs.QueuePublish: {MaxWorkers: 1}}, Workers: workers,
		FetchCooldown: 50 * time.Millisecond, FetchPollInterval: 100 * time.Millisecond,
		// Far shorter than any review: the worker's own Timeout must win.
		JobTimeout: agentJobTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The database outlives each test, so a job an earlier test left queued
	// is this queue's to run otherwise. Only this test's number keeps its
	// jobs.
	if _, err := appStore.App().Exec(ctx, `UPDATE river_job SET state = 'cancelled', finalized_at = now()
		WHERE state IN ('available', 'scheduled', 'retryable') AND coalesce((args->>'number')::int, 0) <> $1`, number); err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	h.queue = client
	t.Cleanup(func() { _ = client.Stop(context.Background()) })
	return h
}

func (h *agenticHarness) dispatch(t *testing.T, headSHA string) {
	h.dispatchBody(t, headSHA, "Adds b.")
}

func (h *agenticHarness) dispatchBody(t *testing.T, headSHA, body string) {
	t.Helper()
	h.dispatchAs(t, headSHA, body, false)
}

// dispatchAs pushes headSHA to the pull request, authored by a bot when
// bot is set.
func (h *agenticHarness) dispatchAs(t *testing.T, headSHA, body string, bot bool) {
	t.Helper()
	out, err := h.svc.Dispatch(h.ctx, ingest.Request{File: h.file, Account: h.account, Event: webhook.Event{
		Kind: webhook.KindPullRequest, Action: "synchronize", Account: "acme",
		Repository: &webhook.Repository{FullName: "acme/widgets", DefaultBranch: "main"},
		PullRequest: &webhook.PullRequest{Number: h.number, Title: "Add b", Body: body, Author: "octocat", AuthorIsBot: bot, State: "open",
			HeadRef: "f", HeadSHA: headSHA, BaseRef: "main"},
	}})
	if err != nil || out.Status != ingest.Enqueued {
		t.Fatalf("dispatch = %+v, %v", out, err)
	}
}

func (h *agenticHarness) waitReview(t *testing.T, headSHA string) (id, status, errText string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			return tx.QueryRow(h.ctx, `SELECT r.id, r.status, r.error FROM reviews r JOIN pull_requests p ON p.id = r.pull_request_id
                WHERE r.head_sha = $1 AND p.number = $2 AND r.finished_at IS NOT NULL
                ORDER BY r.created_at DESC LIMIT 1`, headSHA, h.number).Scan(&id, &status, &errText)
		})
		if err == nil {
			return id, status, errText
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no finished review for %s", headSHA)
	return "", "", ""
}

func (h *agenticHarness) agentRow(t *testing.T, reviewID string) agentRunRow {
	t.Helper()
	var r agentRunRow
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT a.stop_reason, a.model, a.error, a.steps, a.tool_calls::text, a.timeline::text,
			a.sources::text, a.input_tokens, a.output_tokens, a.cost_usd::float8
			FROM agent_runs a JOIN runner_runs r ON r.id = a.runner_run_id WHERE r.review_id = $1`, reviewID).
			Scan(&r.stop, &r.model, &r.errText, &r.steps, &r.toolCalls, &r.timeline, &r.sources, &r.input, &r.output, &r.cost)
	})
	if err != nil {
		t.Fatalf("agent run for review %s: %v", reviewID, err)
	}
	return r
}

// conversation is the conversation that the runner of reviewID kept, read as
// that runner reads its own run. It comes with the session that it was kept
// under and the run's id. found is false when the runner kept none.
func (h *agenticHarness) conversation(t *testing.T, reviewID string) (c agent.Conversation, session, runID string, found bool) {
	t.Helper()
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT id FROM runner_runs WHERE review_id = $1 ORDER BY created_at DESC LIMIT 1`, reviewID).Scan(&runID)
	}); err != nil {
		t.Fatal(err)
	}
	var raw string
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT session, conversation FROM agent_conversations WHERE runner_run_id = $1`, runID).Scan(&session, &raw)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return agent.Conversation{}, "", runID, false
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	return c, session, runID, true
}

func TestAgenticReviewEndToEnd(t *testing.T) {
	h := newAgenticHarness(t, 1)
	t.Run("the agent greps, reads and submits a finding", func(t *testing.T) { checkAgentSubmits(t, h) })
	t.Run("a push carries on the last review's conversation", func(t *testing.T) { checkAgentCarriesOn(t, h) })
	t.Run("the gateway serves a run the conversation its token names", func(t *testing.T) { checkGatewayConversation(t, h) })
	t.Run("an agent that never submits fails the review and says so", func(t *testing.T) { checkAgentNeverSubmits(t, h) })
	t.Run("a submission the output cap cut off is recorded as truncated", func(t *testing.T) { checkAgentTruncated(t, h) })
	t.Run("a run superseded after the Job still charges its tokens", func(t *testing.T) { checkAgentSupersededCharges(t, h) })
	t.Run("a key the provider echoes back is masked", func(t *testing.T) { checkAgentKeyMasked(t, h) })
	t.Run("the merge-base filter skips before the runner starts", func(t *testing.T) { checkAgentFiltered(t, h) })
	t.Run("a runner skip the worker does not repeat still sets the status", func(t *testing.T) { checkRunnerOnlySkip(t, h) })
	t.Run("a diff an admin's pr.lines exclusion keeps out is skipped unless asked for", func(t *testing.T) { checkLinesExcluded(t, h) })
	t.Run("a review outlives the client's job timeout", func(t *testing.T) { checkAgentOutlivesJobTimeout(t, h) })
	t.Run("an agent cancelled mid-run still charges its tokens", func(t *testing.T) { checkAgentCanceledCharges(t, h) })
	t.Run("a run that never got a Job is failed, not left created", func(t *testing.T) { checkFailRun(t, h) })
	t.Run("an agent spec cut short by the job ending is not retried", func(t *testing.T) { checkAgentSpecFailed(t, h) })
	t.Run("the marks say how a review of the pull request's head ended", func(t *testing.T) { checkReviewOutcome(t, h) })
	t.Run("a runner whose pod never started is retried", func(t *testing.T) { checkRunnerNeverStarted(t, h) })
	t.Run("a runner that failed before the model ran is retried", func(t *testing.T) { checkRunnerFailedBeforeModel(t, h) })
	t.Run("a capped review is capped under the lease and lets it go", func(t *testing.T) { checkAgentCappedUnderLease(t, h) })
	t.Run("a review model on no configured provider fails before its runner", func(t *testing.T) { checkAgentProviderMissing(t, h) })
	t.Run("the gateway serves a run token's steps within its budget", func(t *testing.T) { checkGatewayEndpoint(t, h) })
	t.Run("the gateway serves similar code into the agent's prompt", func(t *testing.T) { checkGatewaySimilar(t, h) })
	t.Run("an agentic review snoozes while every model slot is held", func(t *testing.T) { checkAgentSnoozes(t, h) })
	t.Run("a review snoozes while the forge's merge base lags a push", func(t *testing.T) { checkMergeBaseAwaited(t, h) })
	t.Run("the agent runs curl and the comment lists what it fetched", func(t *testing.T) { checkAgentRunsCommands(t, h) })
	t.Run("a path the file's exclusion names is skipped even when asked for", func(t *testing.T) { checkFilePathsExcluded(t, h) })
	t.Run("the agent is offered the merge base's skills and reads one", func(t *testing.T) { checkAgentReadsSkill(t, h) })
	t.Run("the agent is given a skill its scope loads without reading it", func(t *testing.T) { checkAgentLoadsSkill(t, h) })
	t.Run("the agent reads a changed file's part of the diff", func(t *testing.T) { checkAgentReadsDiff(t, h) })
	t.Run("a large pull request's run is sized for its parts", func(t *testing.T) { checkAgentSizedForParts(t, h) })
	t.Run("a large change is reviewed in parts and published as one", func(t *testing.T) { checkAgentSplitsALargeReview(t, h) })
	t.Run("another account cannot read the agent runs", func(t *testing.T) {
		count := func(accountID string) int {
			var n int
			if err := h.st.WithAccount(h.ctx, accountID, func(tx pgx.Tx) error {
				return tx.QueryRow(h.ctx, `SELECT count(*) FROM agent_runs`).Scan(&n)
			}); err != nil {
				t.Fatal(err)
			}
			return n
		}
		// One review per check that ran an agent. The runner-only skips ran
		// none, and the pr.lines check's asked-for review ran one.
		if own, foreign := count(h.account.ID()), count(h.other.ID()); own != 23 || foreign != 0 {
			t.Fatalf("acme sees %d agent runs, globex sees %d", own, foreign)
		}
	})
	t.Run("a run on a floating alias is pinned to the model it selects", func(t *testing.T) { checkAgentAliasPinned(t, h) })
	t.Run("a model route on a changed path picks the review's model", func(t *testing.T) { checkAgentRouted(t, h) })
}

// checkAgentRouted: an agent without categories on a path that the pull
// request changes replaces the default pass. It runs every step of the review
// on its model, which the summary's footer names with the route. The agent
// still replaces the default pass after a push that changes other files,
// because the route is judged over the whole pull request. The default
// model's one slot is held throughout, and a review routed to another model
// does not wait for it.
func checkAgentRouted(t *testing.T, h *agenticHarness) {
	holder := int64(-1)
	holdModelSlot(t, h, h.account, "gateway/agent-model", &holder)
	t.Cleanup(func() { holdModelSlot(t, h, h.account, "gateway/agent-model", nil) })
	agents := []configfile.Reviewer{{
		Name: "deep", Model: "gateway/agent-deep", When: []configfile.Filter{{Name: "schema", Paths: []string{"*.sql"}}},
	}}
	if err := configfile.CheckAgents(agents); err != nil {
		t.Fatal(err)
	}
	routed := *h.file
	routed.Defaults.Review.Model = &configfile.ReviewModel{Default: "gateway/agent-model"}
	routed.Defaults.Review.Agents = agents
	h.review.Current.Set(&routed)
	t.Cleanup(func() { h.review.Current.Set(h.file) })
	for _, push := range []struct{ path, content string }{
		{"schema.sql", "CREATE TABLE widgets ();\n"},
		{"main.go", "package main\n\nfunc b() {}\n\nfunc routed() {}\n"},
	} {
		h.sm.reset(scriptSubmit)
		h.sm.mu.Lock()
		h.sm.models = nil
		h.sm.mu.Unlock()
		head := h.commit(t, push.path, push.content)
		h.dispatch(t, head)
		if _, status, errText := h.waitReview(t, head); status != "completed" {
			t.Fatalf("status = %s (%s)", status, errText)
		}
		h.sm.mu.Lock()
		models := slices.Clone(h.sm.models)
		h.sm.mu.Unlock()
		h.lf.mu.Lock()
		sticky := h.lf.comments[commentBase+1]
		h.lf.mu.Unlock()
		if len(models) == 0 || slices.ContainsFunc(models, func(m string) bool { return m != "agent-deep" }) ||
			!strings.Contains(sticky, "agent-deep via deep (schema)") {
			t.Fatalf("after %s, steps asked for %v; sticky:\n%s", push.path, models, sticky)
		}
	}
}

// checkAgentAliasPinned: a review whose model is a floating alias is granted
// the model that the alias selects. Every step goes to that model and its
// kept conversation names it, so the review does not carry on a conversation
// kept under another model. The next review, whose alias selects the same
// model, carries its conversation on.
func checkAgentAliasPinned(t *testing.T, h *agenticHarness) {
	h.sm.mu.Lock()
	h.sm.catalog = []string{"agent-1", "agent-1.1", "agent-2-preview"}
	h.sm.mu.Unlock()
	aliased := *h.file
	aliased.Defaults.Review.Model = &configfile.ReviewModel{Default: "gateway/~agent-latest"}
	h.review.Current.Set(&aliased)
	t.Cleanup(func() { h.review.Current.Set(h.file) })
	review := func(name string) (runID, continued string) {
		t.Helper()
		h.sm.reset(scriptSubmit)
		h.sm.mu.Lock()
		h.sm.models = nil
		h.sm.mu.Unlock()
		head := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc "+name+"() {}\n")
		h.dispatch(t, head)
		reviewID, status, errText := h.waitReview(t, head)
		if status != "completed" {
			t.Fatalf("status = %s (%s)", status, errText)
		}
		_, _, runID, found := h.conversation(t, reviewID)
		var kept string
		if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			return tx.QueryRow(h.ctx, `SELECT model FROM agent_conversations WHERE runner_run_id = $1`, runID).Scan(&kept)
		}); err != nil || !found || kept != "gateway/~agent-latest@agent-1.1" {
			t.Fatalf("conversation kept %v under %q, err %v", found, kept, err)
		}
		if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			return tx.QueryRow(h.ctx, `SELECT coalesce(continued_from::text, '') FROM agent_runs WHERE runner_run_id = $1`, runID).Scan(&continued)
		}); err != nil {
			t.Fatal(err)
		}
		h.sm.mu.Lock()
		defer h.sm.mu.Unlock()
		if len(h.sm.models) == 0 || slices.ContainsFunc(h.sm.models, func(m string) bool { return m != "agent-1.1" }) {
			t.Fatalf("steps asked for %v", h.sm.models)
		}
		return runID, continued
	}
	first, continued := review("pinned")
	if continued != "" {
		t.Fatalf("the first review on the alias carried on %s, kept under another model", continued)
	}
	if _, continued := review("pinnedAgain"); continued != first {
		t.Fatalf("the next review carried on %q, want %s", continued, first)
	}
}

func checkAgentSubmits(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	h.dispatch(t, h.head)
	reviewID, status, errText := h.waitReview(t, h.head)
	if status != "completed" {
		t.Fatalf("status = %s (%s)", status, errText)
	}
	run := h.agentRow(t, reviewID)
	var tools map[string]int
	var timeline []map[string]any
	_ = json.Unmarshal([]byte(run.toolCalls), &tools)
	_ = json.Unmarshal([]byte(run.timeline), &timeline)
	if run.stop != "submitted" || run.steps != 3 || run.model != "agent-model" || tools["grep"] != 1 || tools["read_file"] != 1 ||
		tools["submit_review"] != 1 || len(timeline) != 3 || run.input != 300 || run.output != 30 {
		t.Fatalf("agent run = %+v", run)
	}
	var findings, usage int
	var usageModel string
	var tokens int64
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(h.ctx, `SELECT count(*) FROM findings WHERE review_id = $1 AND path = 'main.go' AND line = 3
			AND posted_inline`, reviewID).Scan(&findings); err != nil {
			return err
		}
		return tx.QueryRow(h.ctx, `SELECT count(*), max(model), sum(input_tokens + output_tokens) FROM usage
			WHERE review_id = $1 AND role = 'review'`, reviewID).Scan(&usage, &usageModel, &tokens)
	})
	// The gateway records each of the three steps as it serves it.
	if err != nil || findings != 1 || usage != 3 || usageModel != "agent-model" || tokens != 330 {
		t.Fatalf("findings=%d usage=%d model=%s tokens=%d err=%v", findings, usage, usageModel, tokens, err)
	}
	h.lf.mu.Lock()
	inline, comments, forgeStatus := inlineBodies(h.lf), len(h.lf.comments), h.lf.status
	sticky := h.lf.comments[commentBase+1]
	h.lf.mu.Unlock()
	if len(inline) != 1 || !strings.Contains(inline[0], "b is unused") || comments != 1 ||
		!strings.Contains(sticky, "/main.go#L3) [b is unused](local://acme/widgets/pull/1#r1001)") || forgeStatus != "success: kritika: 1 finding(s)" {
		t.Fatalf("inline=%v comments=%d status=%q sticky:\n%s", inline, comments, forgeStatus, sticky)
	}
	h.sm.mu.Lock()
	auth, system := h.sm.auth[0], h.sm.systems[0]
	h.sm.mu.Unlock()
	if auth != "Bearer model-key" || !strings.HasPrefix(system, "You are kritika") {
		t.Fatalf("auth=%q system=%.40q", auth, system)
	}
	if strings.Contains(system, "Repository instructions") || strings.Contains(system, "Keep functions small.") {
		t.Fatalf("the runner injected AGENTS.md into the system prompt:\n%s", system)
	}
	checkAgentRules(t, system)
	checkAgentTranscript(t, h, reviewID)
	checkConversationKept(t, h, reviewID, system)
}

// checkAgentCarriesOn pushes a commit on top of the head that
// checkAgentSubmits reviewed. The review carries on that review's
// conversation under its session. The provider is sent the earlier
// conversation whole, as its last step sent it. Then it is sent the answer to
// its submission and the turn that says what changed since.
func checkAgentCarriesOn(t *testing.T, h *agenticHarness) {
	firstID, _, _ := h.waitReview(t, h.head)
	_, firstSession, firstRun, found := h.conversation(t, firstID)
	if !found {
		t.Fatal("the first review kept no conversation")
	}
	h.sm.mu.Lock()
	first := len(h.sm.bodies)
	last := h.sm.bodies[first-1]
	h.sm.mu.Unlock()
	h.sm.reset(scriptSubmit)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc carried() {}\n")
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "completed" {
		t.Fatalf("status = %s (%s)", status, errText)
	}
	_, session, runID, found := h.conversation(t, reviewID)
	var continued string
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT coalesce(continued_from::text, '') FROM agent_runs WHERE runner_run_id = $1`, runID).Scan(&continued)
	}); err != nil || !found || session != firstSession || continued != firstRun {
		t.Fatalf("carried on %q (want %s), kept %v under session %q (want %q), err %v", continued, firstRun, found, session, firstSession, err)
	}
	h.sm.mu.Lock()
	sent := h.sm.bodies[first]
	h.sm.mu.Unlock()
	was, wasTools := chatRequest(t, last)
	now, nowTools := chatRequest(t, sent)
	if len(now) != len(was)+3 || !bytes.Equal(wasTools, nowTools) {
		t.Fatalf("the carried-on step sent %d messages after %d, tools equal %v", len(now), len(was), bytes.Equal(wasTools, nowTools))
	}
	for i := range was {
		if !bytes.Equal(was[i], now[i]) {
			t.Fatalf("message %d differs from what the last review's last step sent:\n%s\n%s", i, was[i], now[i])
		}
	}
	answer, result, turn := string(now[len(was)]), string(now[len(was)+1]), string(now[len(was)+2])
	if !strings.Contains(answer, `"name":"submit_review"`) || !strings.Contains(result, `"content":"Submitted."`) ||
		!strings.Contains(turn, "moved from "+h.head[:7]+" to "+next[:7]) || !strings.Contains(turn, "+func carried() {}") {
		t.Fatalf("after the earlier conversation:\n%s\n%s\n%s", answer, result, turn)
	}
	checkCarriedRecord(t, h, reviewID, runID, firstID, len(was)-1)
}

// checkCarriedRecord makes sure that what the dashboard reads of reviewID is
// correct.
// reviewID carried on the conversation of carried, whose last step sent sent
// messages. Its first recorded step holds only what it added to that
// conversation and the system prompt again. That step names carried, as no
// later step does, and its agent run names carried too.
func checkCarriedRecord(t *testing.T, h *agenticHarness, reviewID, runID, carried string, sent int) {
	t.Helper()
	rows := h.modelCalls(t, h.account.ID(), reviewID)
	if len(rows) < 2 || rows[0].MessagesFrom != sent || len(rows[0].Messages) != 2 || rows[0].System == nil ||
		rows[0].CarriedReviewID != carried || rows[1].CarriedReviewID != "" {
		t.Fatalf("recorded steps = %+v, want the %d messages before the first left to review %s", rows, sent, carried)
	}
	var a store.AgentRunRow
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		var err error
		a, err = store.FindAgentRun(h.ctx, tx, runID)
		return err
	}); err != nil || a.CarriedReviewID == nil || *a.CarriedReviewID != carried {
		t.Fatalf("agent run carried on %v, want %s: %v", a.CarriedReviewID, carried, err)
	}
}

// chatRequest is a chat completions request's messages and tools, raw.
func chatRequest(t *testing.T, body []byte) ([]json.RawMessage, json.RawMessage) {
	t.Helper()
	var req struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	return req.Messages, req.Tools
}

// checkGatewayConversation asks the gateway for a conversation the way a
// runner does. The gateway serves the conversation that its token names, kept
// under the run's model. It serves nothing for a token that names none,
// another model, or a conversation holding the provider's key.
func checkGatewayConversation(t *testing.T, h *agenticHarness) {
	args := jobs.ReviewArgs{AccountID: h.account.ID(), RepositoryID: configfile.RepositoryID(h.account.ID(), "acme/widgets"), Number: 1,
		HeadSHA: strings.Repeat("d", 40), Trigger: "test"}
	pr, err := loadPullRequest(h.ctx, h.st, args.AccountID, args.RepositoryID, args.Number)
	if err != nil {
		t.Fatal(err)
	}
	started := h.startReview(t, args, pr)
	reviewID, runID := started.ReviewID, started.RunID
	t.Cleanup(func() {
		_ = h.st.RevokeGatewayTokens(context.Background(), runID)
		_ = failRun(context.Background(), h.st, h.account.ID(), runID, "test run")
	})
	var kept string
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT c.runner_run_id FROM agent_conversations c JOIN runner_runs r ON r.id = c.runner_run_id
			WHERE r.account_id = $1 ORDER BY c.created_at DESC LIMIT 1`, h.account.ID()).Scan(&kept)
	}); err != nil {
		t.Fatal(err)
	}
	// A conversation the provider's key found its way into.
	var leaked string
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `INSERT INTO runner_runs (account_id, kind) VALUES ($1, 'review') RETURNING id`, h.account.ID()).Scan(&leaked)
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		_, err := tx.Exec(h.ctx, `INSERT INTO agent_conversations (runner_run_id, account_id, session, conversation, tokens, model)
			SELECT id, account_id, $2, '{"system":"the key is model-key"}', 10, 'gateway/agent-model' FROM runner_runs WHERE id = $1`, leaked, leaked)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fetch := func(continues, modelRef string) (int, []byte) {
		t.Helper()
		token, err := h.st.MintGatewayToken(h.ctx, store.GatewayGrant{
			RunID: runID, AccountID: h.account.ID(), ReviewID: reviewID, RepositoryID: pr.repositoryID, Model: modelRef, Budget: 150,
			Continues: continues,
		}, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(h.ctx, http.MethodGet, h.gatewayURL+"/v1/conversation", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}
	status, body := fetch(kept, "gateway/agent-model")
	var c agent.Conversation
	if err := json.Unmarshal(body, &c); status != http.StatusOK || err != nil || !strings.HasPrefix(c.System, "You are kritika") || len(c.Messages) == 0 {
		t.Fatalf("the kept conversation = %d, %v: %.200s", status, err, body)
	}
	for name, tc := range map[string]struct{ continues, model string }{
		"none named":            {"", "gateway/agent-model"},
		"kept on another model": {kept, "opencode/agent-model"},
		"holding the key":       {leaked, "gateway/agent-model"},
	} {
		if status, body := fetch(tc.continues, tc.model); status != http.StatusNotFound || bytes.Contains(body, []byte("model-key")) {
			t.Errorf("%s = %d: %s", name, status, body)
		}
	}
}

// checkConversationKept makes sure that the runner of reviewID kept its
// conversation for the next re-review under its own session: the system
// prompt that the provider was sent, every message as the last step sent it,
// and the model's submission last.
func checkConversationKept(t *testing.T, h *agenticHarness, reviewID, system string) {
	t.Helper()
	c, session, runID, found := h.conversation(t, reviewID)
	if !found || session != runID || c.System != system || c.Tokens != 110 || len(c.Messages) != 6 ||
		len(c.Messages[5].ToolCalls) != 1 || c.Messages[5].ToolCalls[0].Name != "submit_review" {
		t.Fatalf("kept conversation = %+v under session %q (run %s), found %v", c, session, runID, found)
	}
}

// checkAgentTranscript makes sure that the gateway recorded a review's steps
// so that they rebuild into the conversation that the provider was last sent.
// The record has no secret in any column and nothing that another account can
// read.
func checkAgentTranscript(t *testing.T, h *agenticHarness, reviewID string) {
	t.Helper()
	rows := h.modelCalls(t, h.account.ID(), reviewID)
	if len(rows) != 3 {
		t.Fatalf("%d model calls recorded, want 3", len(rows))
	}
	for i, r := range rows {
		if r.Kind != store.ModelCallAgentStep || r.Step != i || r.Model != "agent-model" || r.Usage.Input != 100 || r.CostUSD != 0.01 {
			t.Fatalf("model call %d = %+v", i, r)
		}
	}
	conv := transcript.Rebuild(rows)
	h.sm.mu.Lock()
	last := h.sm.bodies[len(h.sm.bodies)-1]
	h.sm.mu.Unlock()
	saw, err := model.DecodeChatRequest(last)
	if err != nil {
		t.Fatal(err)
	}
	var msgs []transcript.Message
	for _, turn := range conv.Turns {
		if turn.Reset {
			t.Fatalf("turn %d reset the conversation", turn.Step)
		}
		msgs = append(msgs[:turn.MessagesFrom], turn.Messages...)
	}
	got, _ := json.Marshal(msgs)
	want, _ := json.Marshal(transcript.Delta(transcript.State{}, saw, nil).Messages)
	if string(got) != string(want) {
		t.Fatalf("rebuilt conversation:\n%s\nthe provider was sent:\n%s", got, want)
	}
	if conv.System != saw.System || len(conv.Tools) != len(saw.Tools) || len(msgs) != 5 {
		t.Fatalf("system %.40q, %d tools, %d messages", conv.System, len(conv.Tools), len(msgs))
	}
	if calls := conv.Turns[2].Response.ToolCalls; len(calls) != 1 || calls[0].Name != "submit_review" ||
		!strings.Contains(string(calls[0].Input), "b is unused") {
		t.Fatalf("last response = %+v", conv.Turns[2].Response)
	}
	h.checkNoSecrets(t, `review_id = $1`, reviewID)
	if n := len(h.modelCalls(t, h.other.ID(), reviewID)); n != 0 {
		t.Fatalf("globex reads %d of acme's model calls", n)
	}
}

func (h *agenticHarness) modelCalls(t *testing.T, accountID, reviewID string) []transcript.StoredRow {
	t.Helper()
	var rows []transcript.StoredRow
	if err := h.st.WithAccount(h.ctx, accountID, func(tx pgx.Tx) error {
		var err error
		rows, err = store.ReviewModelCalls(h.ctx, tx, reviewID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

// checkStepMasked makes sure that the run's recorded step kept its text with
// the run token and provider key in it masked.
// checkStepSession steps once through the gateway on the run's behalf to an
// opencode provider. It makes sure that the provider was told the run as the
// step's conversation, because a run's steps are one, and the grant's effort.
func (h *agenticHarness) checkStepSession(t *testing.T, reviewID, runID, repositoryID string) {
	t.Helper()
	// A run's steps are its own conversation, unless its token names the
	// session of one it carries on.
	for _, carried := range []string{"", "earlier-run"} {
		token, err := h.st.MintGatewayToken(h.ctx, store.GatewayGrant{
			RunID: runID, AccountID: h.account.ID(), ReviewID: reviewID, RepositoryID: repositoryID, Model: "opencode/agent-model", Effort: "xhigh",
			Budget: 150, Session: carried,
		}, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		c, err := model.NewOpenAI(model.OpenAIConfig{BaseURL: h.gatewayURL + "/v1", APIKey: token, ReportsModel: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Step(h.ctx, model.StepRequest{Model: gateway.ModelName, Messages: []model.Message{{Role: model.RoleUser, Text: "review"}}}); err != nil {
			t.Fatal(err)
		}
		h.sm.mu.Lock()
		session, effort := h.sm.sessions[len(h.sm.sessions)-1], h.sm.efforts[len(h.sm.efforts)-1]
		h.sm.mu.Unlock()
		if want := cmp.Or(carried, runID); session != want || effort != "xhigh" {
			t.Fatalf("the provider was told session %q at effort %q, want %q at the grant's xhigh", session, effort, want)
		}
	}
	// A part of a split review is a conversation of its own, and its steps
	// are recorded as the part's: none carries on the conversation its
	// grant names, and the run's bytes count on.
	var before int64
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT coalesce(max(run_bytes), 0) FROM model_calls WHERE runner_run_id = $1`, runID).Scan(&before)
	}); err != nil {
		t.Fatal(err)
	}
	token, err := h.st.MintGatewayToken(h.ctx, store.GatewayGrant{
		RunID: runID, AccountID: h.account.ID(), ReviewID: reviewID, RepositoryID: repositoryID, Model: "opencode/agent-model", Budget: 150,
		Continues: runID,
	}, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	c, err := model.NewOpenAI(model.OpenAIConfig{BaseURL: h.gatewayURL + "/v1", APIKey: token, ReportsModel: true, Part: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Step(h.ctx, model.StepRequest{Model: gateway.ModelName, Messages: []model.Message{{Role: model.RoleUser, Text: "part two"}}}); err != nil {
		t.Fatal(err)
	}
	h.sm.mu.Lock()
	session := h.sm.sessions[len(h.sm.sessions)-1]
	h.sm.mu.Unlock()
	var part int
	var runBytes int64
	var carried *string
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT part, run_bytes, carried_from::text FROM model_calls WHERE runner_run_id = $1
			ORDER BY created_at DESC, id DESC LIMIT 1`, runID).Scan(&part, &runBytes, &carried)
	}); err != nil {
		t.Fatal(err)
	}
	if session != runID+"/2" || part != 2 || carried != nil || runBytes <= before {
		t.Fatalf("part 2's step went as session %q, part %d, carried from %v, run bytes %d after %d; want %q, 2, none, and more",
			session, part, carried, runBytes, before, runID+"/2")
	}
}

func (h *agenticHarness) checkStepMasked(t *testing.T, runID string) {
	t.Helper()
	if text := h.checkNoSecrets(t, `runner_run_id = $1`, runID); !strings.Contains(text, "review with *** and ***") {
		t.Fatalf("the step's masked text is not recorded:\n%s", text)
	}
}

// checkNoSecrets fails when any column of the model calls where selects
// holds the provider's key or URL credentials, or a run token.
func (h *agenticHarness) checkNoSecrets(t *testing.T, where string, args ...any) string {
	t.Helper()
	var text string
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT coalesce(string_agg(to_jsonb(m)::text, ''), '') FROM model_calls m WHERE `+where, args...).Scan(&text)
	}); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"model-key", "provider-secret", "krk_"} {
		if strings.Contains(text, secret) {
			t.Fatalf("a model call holds %q:\n%s", secret, text)
		}
	}
	return text
}

func TestCommandErrorsPublished(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the run tool is offered on Linux alone")
	}
	for i, tt := range []struct {
		name   string
		script modelScript
		status string
	}{
		{"submitted", scriptRun, "completed"},
		{"incomplete", scriptRunNoSubmit, "failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newAgenticHarness(t, 71+i)
			bin, err := exec.LookPath("curl")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(bin, []byte("#!/no-such-interpreter\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			h.sm.reset(tt.script)
			h.dispatch(t, h.head)
			reviewID, status, errText := h.waitReview(t, h.head)
			if status != tt.status {
				t.Fatalf("status=%s error=%s", status, errText)
			}
			var run store.AgentRunRow
			if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
				var id string
				if err := tx.QueryRow(h.ctx, `SELECT id FROM runner_runs WHERE review_id = $1`, reviewID).Scan(&id); err != nil {
					return err
				}
				var err error
				run, err = store.FindAgentRun(h.ctx, tx, id)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(run.CommandErrors) != 1 || !strings.Contains(run.CommandErrors[0], "Command curl unavailable") {
				t.Fatalf("command errors = %v", run.CommandErrors)
			}
			h.lf.mu.Lock()
			sticky := h.lf.comments[commentBase+1]
			h.lf.mu.Unlock()
			if !strings.Contains(sticky, "Command curl unavailable") {
				t.Fatalf("summary omitted the command error: %s", sticky)
			}
		})
	}
}

func checkAgentRunsCommands(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptRun)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc v2() {}\n")
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "completed" {
		t.Fatalf("status = %s (%s)", status, errText)
	}
	// The review ran and counts among the agent runs, but the run tool is
	// offered on Linux alone, where hideEnviron is implemented: elsewhere
	// the agent's call gets "unknown tool" and fetches nothing.
	if runtime.GOOS != "linux" {
		t.Skip("the run tool is offered on Linux alone")
	}
	run := h.agentRow(t, reviewID)
	var tools map[string]int
	_ = json.Unmarshal([]byte(run.toolCalls), &tools)
	if run.stop != "submitted" || tools["run"] != 1 || run.sources != `["https://releases.example.com/b/v2"]` {
		t.Fatalf("agent run = %+v", run)
	}
	var offered, ran []string
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT a.commands_offered, a.commands_run FROM agent_runs a
			JOIN runner_runs r ON r.id = a.runner_run_id WHERE r.review_id = $1`, reviewID).Scan(&offered, &ran)
	})
	if err != nil || !slices.Equal(offered, []string{"curl"}) || !slices.Equal(ran, []string{"curl"}) {
		t.Fatalf("commands offered=%q ran=%q err=%v", offered, ran, err)
	}
	h.sm.mu.Lock()
	results, system := h.sm.toolResults, h.sm.systems[len(h.sm.systems)-1]
	h.sm.mu.Unlock()
	if len(results) == 0 || results[len(results)-1] != "exit code 0\nfetched -sS https://releases.example.com/b/v2\n" {
		t.Fatalf("tool results = %q", results)
	}
	if !strings.Contains(system, "run tool: curl.") {
		t.Fatalf("system prompt lacks the run tool:\n%s", system)
	}
	h.lf.mu.Lock()
	sticky := h.lf.comments[commentBase+1]
	h.lf.mu.Unlock()
	if !strings.Contains(sticky, "<summary>Review context · 1 source · 1/1 commands</summary>\n\n- **Sources:**\n  - <https://releases.example.com/b/v2>\n") ||
		!strings.Contains(sticky, "\n- **Commands run:** `curl`\n") {
		t.Fatalf("sticky:\n%s", sticky)
	}
}

// checkGatewayEndpoint calls the gateway the way a runner does, with a run
// token minted for a run of its own. Steps are answered through the account's
// provider and charged. They are refused once the budget is spent, for a
// model other than the run's, or without a valid token.
func checkGatewayEndpoint(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	args := jobs.ReviewArgs{AccountID: h.account.ID(), RepositoryID: configfile.RepositoryID(h.account.ID(), "acme/widgets"), Number: 1,
		HeadSHA: strings.Repeat("c", 40), Trigger: "test"}
	pr, err := loadPullRequest(h.ctx, h.st, args.AccountID, args.RepositoryID, args.Number)
	if err != nil {
		t.Fatal(err)
	}
	started := h.startReview(t, args, pr)
	reviewID, runID := started.ReviewID, started.RunID
	token, err := h.st.MintGatewayToken(h.ctx, store.GatewayGrant{
		RunID: runID, AccountID: h.account.ID(), ReviewID: reviewID, RepositoryID: pr.repositoryID, Model: "gateway/agent-model", Budget: 150,
	}, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	step := func(token, name string) (model.StepResponse, error) {
		c, err := model.NewOpenAI(model.OpenAIConfig{BaseURL: h.gatewayURL + "/v1", APIKey: token, ReportsModel: true})
		if err != nil {
			t.Fatal(err)
		}
		// Far more than one step can answer with.
		// The text carries the run's token and the provider's key, which the
		// transcript must mask.
		return c.Step(h.ctx, model.StepRequest{Model: name, Messages: []model.Message{{Role: model.RoleUser,
			Text: "review with " + token + " and model-key"}}, MaxTokens: 1 << 20})
	}
	resp, err := step(token, gateway.ModelName)
	if err != nil || resp.Model != "agent-model" || len(resp.ToolCalls) != 1 || resp.Usage.Prompt() != 100 || resp.CostUSD != 0.01 {
		t.Fatalf("step = %+v, %v", resp, err)
	}
	h.sm.mu.Lock()
	asked := h.sm.maxTokens[len(h.sm.maxTokens)-1]
	h.sm.mu.Unlock()
	if limit := agent.DefaultLimits().MaxOutputTokensPerStep; asked != limit {
		t.Fatalf("the provider was asked for %d tokens, want the step cap %d", asked, limit)
	}
	if grant, err := h.st.LookupGatewayToken(h.ctx, token); err != nil || grant.Spent != 110 {
		t.Fatalf("spent after a step = %d, %v; want the step's actual spend", grant.Spent, err)
	}
	if rows, tokens := h.usageTokens(t, reviewID); rows != 1 || tokens != 110 {
		t.Fatalf("usage rows=%d tokens=%d", rows, tokens)
	}
	h.checkStepMasked(t, runID)
	h.checkStepSession(t, reviewID, runID, pr.repositoryID)
	if _, err := step(token, "gpt-9-max"); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("a model other than the run's = %v", err)
	}
	for _, bad := range []string{"krk_", "krk_" + strings.Repeat("0", 64), "model-key"} {
		if _, err := step(bad, gateway.ModelName); err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("token %q = %v", bad, err)
		}
	}
	// A second step is still within the budget. The third is not.
	if _, err := step(token, gateway.ModelName); err != nil {
		t.Fatal(err)
	}
	h.sm.mu.Lock()
	before := h.sm.requests
	h.sm.mu.Unlock()
	if _, err := step(token, gateway.ModelName); !errors.Is(err, model.ErrBudget) || !strings.Contains(err.Error(), "budget of 150 tokens") {
		t.Fatalf("a step past the budget = %v", err)
	}
	h.sm.mu.Lock()
	after := h.sm.requests
	h.sm.mu.Unlock()
	if after != before {
		t.Fatal("a refused step reached the provider")
	}
	checkParallelSteps(t, h, store.GatewayGrant{
		RunID: runID, AccountID: h.account.ID(), ReviewID: reviewID, RepositoryID: pr.repositoryID, Model: "gateway/agent-model",
	}, step)
	if err := h.st.RevokeGatewayTokens(h.ctx, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := step(token, gateway.ModelName); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a revoked token = %v", err)
	}
	// The suites share one database. Count only this account's tokens.
	var left int
	if err := h.st.App().QueryRow(h.ctx, `SELECT count(*) FROM gateway_tokens WHERE account_id = $1`, h.account.ID()).Scan(&left); err != nil ||
		left != 0 {
		t.Fatalf("gateway tokens left after the reviews = %d, %v", left, err)
	}
	if err := failRun(h.ctx, h.st, h.account.ID(), runID, "test run"); err != nil {
		t.Fatal(err)
	}
}

// checkParallelSteps sends five steps at once on a token whose budget any
// one step spends. Each reserves before it runs, so one is served and the
// rest are refused, however they interleave.
func checkParallelSteps(t *testing.T, h *agenticHarness, grant store.GatewayGrant, step func(token, name string) (model.StepResponse, error)) {
	t.Helper()
	grant.Budget = 100
	token, err := h.st.MintGatewayToken(h.ctx, grant, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	h.sm.mu.Lock()
	before := h.sm.requests
	h.sm.mu.Unlock()
	errs := make(chan error, 5)
	for range 5 {
		go func() {
			_, err := step(token, gateway.ModelName)
			errs <- err
		}()
	}
	var served, refused int
	for range 5 {
		switch err := <-errs; {
		case err == nil:
			served++
		case errors.Is(err, model.ErrBudget):
			refused++
		default:
			t.Fatalf("parallel step = %v", err)
		}
	}
	h.sm.mu.Lock()
	after := h.sm.requests
	h.sm.mu.Unlock()
	if served != 1 || refused != 4 || after-before != 1 {
		t.Fatalf("served %d, refused %d, provider called %d times", served, refused, after-before)
	}
}

// checkAgentSnoozes holds the model's one slot for another account, which
// shares the slots of the instance's provider, and dispatches a new head:
// the agentic review is snoozed without a review row, a lease or a runner
// until the slot is let go, and then runs to completion.
func checkAgentSnoozes(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc snoozed() {}\n")
	hold := func(jobID *int64) { holdModelSlot(t, h, h.other, "gateway/agent-model", jobID) }
	holder := int64(-1)
	hold(&holder)
	h.dispatch(t, next)
	waitFor(t, 30*time.Second, "the agentic review to snooze", func() bool {
		var n int
		if err := h.st.App().QueryRow(h.ctx, `SELECT coalesce(max((metadata->>'snoozes')::int), 0) FROM river_job
			WHERE kind = 'review' AND args->>'head_sha' = $1`, next).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n >= 1
	})
	var reviews int
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT count(*) FROM reviews WHERE head_sha = $1`, next).Scan(&reviews)
	}); err != nil || reviews != 0 {
		t.Fatalf("a snoozed agentic review recorded %d reviews, %v", reviews, err)
	}
	hold(nil)
	if _, status, errText := h.waitReview(t, next); status != "completed" {
		t.Fatalf("status = %s (%s), want completed once the slot was free", status, errText)
	}
}

// checkMergeBaseAwaited dispatches a head whose merge base the forge has not
// worked out yet: the review is snoozed without a review row until the forge
// catches up, and then runs to completion.
func checkMergeBaseAwaited(t *testing.T, h *agenticHarness) {
	tuning.Override(t, func(v *tuning.Values) { v.Worker.MergeBaseSnooze = time.Second })
	h.sm.reset(scriptSubmit)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc lagging() {}\n")
	h.lf.setLagging(true)
	t.Cleanup(func() { h.lf.setLagging(false) })
	h.dispatch(t, next)
	waitFor(t, 30*time.Second, "the review to snooze", func() bool {
		var n int
		if err := h.st.App().QueryRow(h.ctx, `SELECT coalesce(max((metadata->>'snoozes')::int), 0) FROM river_job
			WHERE kind = 'review' AND args->>'head_sha' = $1`, next).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n >= 1
	})
	var reviews int
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT count(*) FROM reviews WHERE head_sha = $1`, next).Scan(&reviews)
	}); err != nil || reviews != 0 {
		t.Fatalf("a review awaiting its merge base recorded %d reviews, %v", reviews, err)
	}
	h.lf.setLagging(false)
	if _, status, errText := h.waitReview(t, next); status != "completed" {
		t.Fatalf("status = %s (%s), want completed once the merge base settled", status, errText)
	}
}

// holdModelSlot gives the one slot on ref, a model of a provider of the
// instance, to jobID of account, or lets it go with nil.
func holdModelSlot(t *testing.T, h *agenticHarness, account *configfile.Account, ref string, jobID *int64) {
	t.Helper()
	if err := h.st.WithAccount(h.ctx, account.ID(), func(tx pgx.Tx) error {
		_, err := tx.Exec(h.ctx, `INSERT INTO model_leases (scope, model_key, slot, account_id, job_id, expires_at)
			VALUES ('', $2, 1, CASE WHEN $3::bigint IS NULL THEN NULL ELSE $1::uuid END, $3,
				CASE WHEN $3::bigint IS NULL THEN NULL ELSE now() + interval '1 hour' END)
			ON CONFLICT (scope, model_key, slot) DO UPDATE
				SET account_id = excluded.account_id, job_id = excluded.job_id, expires_at = excluded.expires_at`,
			account.ID(), ref, jobID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func checkAgentTruncated(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptTruncated)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc cut() {}\n")
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "failed" || !strings.HasPrefix(errText, "agent stopped: truncated: submit_review was cut off at the ") {
		t.Fatalf("status = %s, error = %q", status, errText)
	}
	if run := h.agentRow(t, reviewID); run.stop != "truncated" || run.steps != 1 {
		t.Fatalf("agent run = %+v", run)
	}
}

func checkAgentNeverSubmits(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptProse)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc c() {}\n")
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "failed" || errText != "agent stopped: no_submit" {
		t.Fatalf("status = %s, error = %q", status, errText)
	}
	if run := h.agentRow(t, reviewID); run.stop != "no_submit" || run.steps != 2 {
		t.Fatalf("agent run = %+v", run)
	}
	if c, _, _, found := h.conversation(t, reviewID); found {
		t.Fatalf("a run that never submitted kept %+v", c)
	}
	if rows, tokens := h.usageTokens(t, reviewID); rows != 2 || tokens != 220 {
		t.Fatalf("an unsubmitted run still spent tokens: usage rows=%d tokens=%d", rows, tokens)
	}
	h.lf.mu.Lock()
	comments, sticky, forgeStatus := len(h.lf.comments), h.lf.comments[commentBase+1], h.lf.status
	h.lf.mu.Unlock()
	if comments != 1 || !strings.Contains(sticky, "**Review incomplete for [`"+next[:7]+"`](local://acme/widgets/commit/"+next+"):** agent stopped: no_submit.") ||
		strings.Contains(sticky, "b is unused") || forgeStatus != "error: kritika: review incomplete (agent stopped: no_submit)" {
		t.Fatalf("comments=%d status=%q sticky:\n%s", comments, forgeStatus, sticky)
	}
}

// inlineBodies lists the inline comment bodies. The caller holds the lock.
func inlineBodies(l *localForge) []string {
	out := make([]string, len(l.inline))
	for i, c := range l.inline {
		out[i] = c.Body
	}
	return out
}

// hookExecutor runs the real runner and then, once, a hook: what happens
// right after a Job ends and before the worker looks at the pull request.
type hookExecutor struct {
	inner executor.Executor

	mu    sync.Mutex
	after func()
	// hold delays the next run before it starts, as a slow node does.
	hold time.Duration
	// detach makes the next run end the way a deleted pod does: Run returns
	// as soon as ctx ends, and the runner only sees the cancellation a moment
	// later, as a terminating pod does.
	detach bool
	// unstarted, when set, ends the next run the way a pod that never
	// started does: with the error, the kubelet's start time and no
	// runner run.
	unstarted error
	// failed, when set, ends the next run the way a pod that exited before
	// its runner did anything does: with the error, started, and no
	// runner run.
	failed error
	// st, when set, reads the last run's grant as it starts: its agent
	// limits, Job deadline and token budget.
	st       *store.Store
	agent    *runspec.AgentLimits
	deadline time.Duration
	budget   int64
}

func (e *hookExecutor) Run(ctx context.Context, spec executor.Spec) executor.Result {
	e.mu.Lock()
	hold, detach, unstarted, failed := e.hold, e.detach, e.unstarted, e.failed
	e.hold, e.detach, e.unstarted, e.failed = 0, false, nil, nil
	e.agent, e.deadline, e.budget = spec.Job.Agent, spec.Deadline, 0
	if e.st != nil {
		if g, err := e.st.LookupGatewayToken(ctx, spec.Secrets.GatewayToken); err == nil {
			e.budget = g.Budget
		}
	}
	e.mu.Unlock()
	if unstarted != nil {
		return executor.Result{
			JobName: "kritika-run-unstarted", StartedAt: time.Now(), TerminationReason: "ErrImagePull", NeverStarted: true, Err: unstarted,
		}
	}
	if failed != nil {
		return executor.Result{JobName: "kritika-run-failed", StartedAt: time.Now(), ExitCode: 1, TerminationReason: "Error", Err: failed}
	}
	if detach {
		return e.runDetached(ctx, spec)
	}
	select {
	case <-time.After(hold):
	case <-ctx.Done():
		return executor.Result{JobName: "kritika-run-held", Err: context.Cause(ctx)}
	}
	res := e.inner.Run(ctx, spec)
	e.mu.Lock()
	after := e.after
	e.after = nil
	e.mu.Unlock()
	if after != nil {
		after()
	}
	return res
}

func (e *hookExecutor) runDetached(ctx context.Context, spec executor.Spec) executor.Result {
	ictx, icancel := context.WithCancelCause(context.WithoutCancel(ctx))
	done := make(chan executor.Result, 1)
	go func() { done <- e.inner.Run(ictx, spec) }()
	select {
	case res := <-done:
		icancel(nil)
		return res
	case <-ctx.Done():
		cause := context.Cause(ctx)
		time.AfterFunc(300*time.Millisecond, func() { icancel(cause) })
		return executor.Result{JobName: "kritika-run-deleted", Err: cause}
	}
}

// commit writes one file on top of the test repository's HEAD.
func (h *agenticHarness) commit(t *testing.T, name, content string) string {
	t.Helper()
	r, err := git.PlainOpen(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	wt, _ := r.Worktree()
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = wt.Add(name)
	c, err := wt.Commit("change "+name, &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@x", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	return c.String()
}

// usageTokens is the review's review-role usage: rows and tokens.
func (h *agenticHarness) usageTokens(t *testing.T, reviewID string) (rows int, tokens int64) {
	t.Helper()
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT count(*), coalesce(sum(input_tokens + output_tokens), 0) FROM usage
			WHERE review_id = $1 AND role = 'review'`, reviewID).Scan(&rows, &tokens)
	})
	if err != nil {
		t.Fatal(err)
	}
	return rows, tokens
}

func checkAgentSupersededCharges(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc d() {}\n")
	h.exec.mu.Lock()
	h.exec.after = func() {
		// A push lands as the Job ends.
		err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			_, err := tx.Exec(h.ctx, `UPDATE pull_requests SET head_sha = $1 WHERE number = 1`, strings.Repeat("f", 40))
			return err
		})
		if err != nil {
			t.Error(err)
		}
	}
	h.exec.mu.Unlock()
	h.dispatch(t, next)
	reviewID, status, _ := h.waitReview(t, next)
	if status != "superseded" {
		t.Fatalf("status = %s, want superseded", status)
	}
	if run := h.agentRow(t, reviewID); run.stop != "submitted" {
		t.Fatalf("agent run = %+v", run)
	}
	if rows, tokens := h.usageTokens(t, reviewID); rows != 3 || tokens != 330 {
		t.Fatalf("a superseded agent run must still be charged: rows=%d tokens=%d", rows, tokens)
	}
}

func checkAgentKeyMasked(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptReject)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc e() {}\n")
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	run := h.agentRow(t, reviewID)
	if status != "failed" || run.stop != "error" || !strings.Contains(run.errText, "invalid api key ***") ||
		strings.Contains(run.errText, "model-key") || strings.Contains(errText, "model-key") || !strings.Contains(errText, "***") ||
		strings.Contains(run.errText, "provider-secret") || strings.Contains(errText, "provider-secret") {
		t.Fatalf("status=%s review error=%q agent error=%q", status, errText, run.errText)
	}
	// No step was answered, so the run names no model and the review the
	// one it was granted, never the gateway's name for it.
	var reviewModel string
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT model FROM reviews WHERE id = $1`, reviewID).Scan(&reviewModel)
	}); err != nil || run.model != "" || reviewModel != "agent-model" {
		t.Fatalf("agent run model = %q, review model = %q, %v", run.model, reviewModel, err)
	}
	h.lf.mu.Lock()
	sticky := h.lf.comments[commentBase+1]
	h.lf.mu.Unlock()
	if !strings.Contains(sticky, " · agent-model</sub>") {
		t.Fatalf("sticky:\n%s", sticky)
	}
	// The provider refused the step, so nothing was spent.
	if rows, _ := h.usageTokens(t, reviewID); rows != 0 {
		t.Fatalf("usage rows = %d", rows)
	}
	// The refused step is still recorded, the key it echoed masked.
	rows := h.modelCalls(t, h.account.ID(), reviewID)
	if len(rows) == 0 || !strings.Contains(rows[0].Error, "invalid api key ***") {
		t.Fatalf("model calls = %+v", rows)
	}
	h.checkNoSecrets(t, `review_id = $1`, reviewID)
}

// checkAgentRules makes sure that the runner was given the rules whose
// conditions the worker found true of the pull request, and only those.
func checkAgentRules(t *testing.T, system string) {
	t.Helper()
	if !strings.Contains(system, "\n- into-main: Keep main releasable.") || strings.Contains(system, "- renovate:") {
		t.Fatalf("the system prompt has the wrong rules:\n%s", system)
	}
}

func checkAgentFiltered(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	h.sm.mu.Lock()
	before := h.sm.requests
	h.sm.mu.Unlock()
	base := h.commit(t, ".kritika.yaml", "trigger:\n  exclude: [{ expr: 'pr.body.contains(\"[skip-review]\")' }]\n")
	h.lf.setBase(base)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc f() {}\n")
	h.lf.mu.Lock()
	h.lf.status = ""
	h.lf.mu.Unlock()
	h.dispatchBody(t, next, "Adds f. [skip-review]")
	reviewID, status, _ := h.waitReview(t, next)
	if status != "skipped" {
		t.Fatalf("status = %s, want skipped", status)
	}
	var reason string
	var runs int
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT skip_reason, (SELECT count(*) FROM runner_runs WHERE review_id = $1) FROM reviews WHERE id = $1`,
			reviewID).Scan(&reason, &runs)
	})
	if err != nil || reason != "filtered" || runs != 0 {
		t.Fatalf("skip reason %q with %d runner run(s), %v; want filtered with none", reason, runs, err)
	}
	h.sm.mu.Lock()
	after := h.sm.requests
	h.sm.mu.Unlock()
	if rows, _ := h.usageTokens(t, reviewID); after != before || rows != 0 {
		t.Fatalf("a filtered review called the model %d time(s) and has %d usage row(s)", after-before, rows)
	}
	h.lf.mu.Lock()
	forgeStatus := h.lf.status
	h.lf.mu.Unlock()
	if forgeStatus != "success: kritika: skipped (filtered)" {
		t.Fatalf("forge status = %q", forgeStatus)
	}
}

func checkAgentOutlivesJobTimeout(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc g() {}\n")
	h.exec.mu.Lock()
	h.exec.hold = 2 * agentJobTimeout
	h.exec.mu.Unlock()
	started := time.Now()
	h.dispatch(t, next)
	_, status, errText := h.waitReview(t, next)
	if status != "completed" || time.Since(started) < 2*agentJobTimeout {
		t.Fatalf("status = %s (%s) after %s", status, errText, time.Since(started))
	}
	var reviews int
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT count(*) FROM reviews WHERE head_sha = $1`, next).Scan(&reviews)
	})
	if err != nil || reviews != 1 {
		t.Fatalf("the review was cut off and retried: %d review rows, err=%v", reviews, err)
	}
}

// checkAgentProviderMissing points the review model at a provider the
// configuration does not have: the review fails at admission, before a
// runner is spent, and the head commit says so.
func checkAgentProviderMissing(t *testing.T, h *agenticHarness) {
	missing := *h.file
	missing.Defaults.Review.Model = &configfile.ReviewModel{Default: "nowhere/model"}
	h.review.Current.Set(&missing)
	t.Cleanup(func() { h.review.Current.Set(h.file) })
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc missing() {}\n")
	h.lf.mu.Lock()
	h.lf.status = ""
	h.lf.mu.Unlock()
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "failed" || errText != `provider "nowhere" is not in the configuration` {
		t.Fatalf("status = %s, error = %q", status, errText)
	}
	var runs int
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT count(*) FROM runner_runs WHERE review_id = $1`, reviewID).Scan(&runs)
	}); err != nil || runs != 0 {
		t.Fatalf("%d runner runs for a review failed at admission, err=%v", runs, err)
	}
	h.lf.mu.Lock()
	forgeStatus := h.lf.status
	h.lf.mu.Unlock()
	if forgeStatus != `error: kritika: review failed (provider "nowhere" is not in the configuration)` {
		t.Fatalf("forge status = %q", forgeStatus)
	}
	// The pull request is marked failed as a review whose runner ran is,
	// though no eyes went on for it.
	waitFor(t, 5*time.Second, "the pull request to be marked as failed", func() bool {
		h.lf.mu.Lock()
		defer h.lf.mu.Unlock()
		on := h.lf.pullReactions[1]
		return on != nil && !on[forge.ReactionEyes] && !on[forge.ReactionDone] && on[forge.ReactionFailed]
	})
}

// checkAgentCappedUnderLease caps a review on the account's daily count,
// which earlier subtests already spent. It makes sure that the lease taken to
// read the caps is released rather than held for the capped review.
func checkAgentCappedUnderLease(t *testing.T, h *agenticHarness) {
	capped := *h.file
	capped.Defaults.Limits.ReviewsPerDay = new(1)
	h.review.Current.Set(&capped)
	t.Cleanup(func() { h.review.Current.Set(h.file) })
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc capped() {}\n")
	h.lf.mu.Lock()
	h.lf.status = ""
	h.lf.mu.Unlock()
	h.dispatch(t, next)
	_, status, errText := h.waitReview(t, next)
	if status != string(store.ReviewCapped) || !strings.Contains(errText, "reviewsPerDay") {
		t.Fatalf("status = %s (%s), want capped on reviewsPerDay", status, errText)
	}
	h.lf.mu.Lock()
	forgeStatus := h.lf.status
	h.lf.mu.Unlock()
	if forgeStatus != "success: kritika: capped ("+errText+")" {
		t.Fatalf("forge status = %q, want the cap as the description", forgeStatus)
	}
	var held int
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT count(*) FROM model_leases WHERE job_id IS NOT NULL`).Scan(&held)
	})
	if err != nil || held != 0 {
		t.Fatalf("%d leases still held after a capped review, err=%v", held, err)
	}
}

func checkAgentCanceledCharges(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptStall)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc h() {}\n")
	h.sm.mu.Lock()
	h.sm.stalled = func() {
		// A push lands while the agent waits on its second step, and
		// supervision cancels the run.
		err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			_, err := tx.Exec(h.ctx, `UPDATE pull_requests SET head_sha = $1 WHERE number = 1`, strings.Repeat("e", 40))
			return err
		})
		if err != nil {
			t.Error(err)
		}
	}
	h.sm.mu.Unlock()
	h.exec.mu.Lock()
	h.exec.detach = true
	h.exec.mu.Unlock()
	h.dispatch(t, next)
	reviewID, status, _ := h.waitReview(t, next)
	if status != "superseded" {
		t.Fatalf("status = %s, want superseded", status)
	}
	if run := h.agentRow(t, reviewID); run.stop != "canceled" || run.steps != 1 || run.input != 100 || run.output != 10 {
		t.Fatalf("agent run = %+v", run)
	}
	if rows, tokens := h.usageTokens(t, reviewID); rows != 1 || tokens != 110 {
		t.Fatalf("a cancelled agent run must still be charged: rows=%d tokens=%d", rows, tokens)
	}
}

func checkFailRun(t *testing.T, h *agenticHarness) {
	args := jobs.ReviewArgs{AccountID: h.account.ID(), RepositoryID: configfile.RepositoryID(h.account.ID(), "acme/widgets"), Number: 1,
		HeadSHA: strings.Repeat("d", 40), Trigger: "test"}
	pr, err := loadPullRequest(h.ctx, h.st, args.AccountID, args.RepositoryID, args.Number)
	if err != nil {
		t.Fatal(err)
	}
	runID := h.startReview(t, args, pr).RunID
	if err := failRun(h.ctx, h.st, h.account.ID(), runID, "worker: read pull request for the filter: boom"); err != nil {
		t.Fatal(err)
	}
	var phase, errText string
	var finished bool
	err = h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT phase, error, finished_at IS NOT NULL FROM runner_runs WHERE id = $1`, runID).
			Scan(&phase, &errText, &finished)
	})
	if err != nil || phase != "failed" || !strings.Contains(errText, "boom") || !finished {
		t.Fatalf("run phase=%q error=%q finished=%v err=%v", phase, errText, finished, err)
	}
}

func checkAgentSpecFailed(t *testing.T, h *agenticHarness) {
	boom := errors.New("worker: mint gateway token: boom")
	remote, cancelRemote := context.WithCancelCause(h.ctx)
	cancelRemote(river.ErrJobCancelledRemotely)
	timedOut, cancelTimeout := context.WithCancelCause(h.ctx)
	cancelTimeout(context.DeadlineExceeded)
	// River cancels a stopping client's jobs with an error of its own.
	stopped, cancelStop := context.WithCancelCause(h.ctx)
	cancelStop(errors.New("stop initiated"))
	tests := []struct {
		name        string
		ctx         context.Context
		head        string
		retried     bool
		status      store.ReviewStatus
		errPrefix   string
		forgeStatus string
	}{
		{"the job still runs: River retries", h.ctx, strings.Repeat("e", 40), true, store.ReviewFailed, boom.Error(),
			"error: kritika: review failed"},
		{"a remote cancel ends it canceled", remote, strings.Repeat("f", 40), false, store.ReviewCanceled, "",
			"error: kritika: review canceled"},
		{"a timeout ends it failed", timedOut, strings.Repeat("9", 40), false, store.ReviewFailed, "review timed out",
			"error: kritika: review timed out"},
		{"a stopping worker's cut is retried", stopped, strings.Repeat("8", 40), true, store.ReviewSuperseded, "cut by a restart", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := jobs.ReviewArgs{AccountID: h.account.ID(), RepositoryID: configfile.RepositoryID(h.account.ID(), "acme/widgets"),
				Number: 1, HeadSHA: tt.head, Trigger: "test"}
			pr, err := loadPullRequest(h.ctx, h.st, args.AccountID, args.RepositoryID, args.Number)
			if err != nil {
				t.Fatal(err)
			}
			started := h.startReview(t, args, pr)
			reviewID, runID := started.ReviewID, started.RunID
			e := endedReview{accountID: h.account.ID(), accountKey: h.account.Key(), reviewID: reviewID, prID: pr.id, headSHA: tt.head,
				owner: "acme", repo: "widgets", client: h.lf, started: time.Now(), logger: slog.New(slog.DiscardHandler)}
			h.lf.mu.Lock()
			h.lf.status = ""
			h.lf.mu.Unlock()
			err = h.review.agentSpecFailed(tt.ctx, e, runID, boom)
			if (err != nil) != tt.retried {
				t.Fatalf("agentSpecFailed = %v, want an error only when River should retry", err)
			}
			h.lf.mu.Lock()
			forgeStatus := h.lf.status
			h.lf.mu.Unlock()
			if forgeStatus != tt.forgeStatus {
				t.Fatalf("forge status = %q, want %q", forgeStatus, tt.forgeStatus)
			}
			var status, errText, phase string
			err = h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
				return tx.QueryRow(h.ctx, `SELECT r.status, coalesce(r.error, ''), rr.phase FROM reviews r, runner_runs rr
					WHERE r.id = $1 AND rr.id = $2`, reviewID, runID).Scan(&status, &errText, &phase)
			})
			if err != nil || status != string(tt.status) || !strings.HasPrefix(errText, tt.errPrefix) || phase != "failed" {
				t.Fatalf("review %s (%q), run %s, err %v; want review %s (%q...), run failed", status, errText, phase, err, tt.status, tt.errPrefix)
			}
		})
	}

	t.Run("a review a newer one replaced keeps its end", func(t *testing.T) {
		args := jobs.ReviewArgs{AccountID: h.account.ID(), RepositoryID: configfile.RepositoryID(h.account.ID(), "acme/widgets"),
			Number: 1, HeadSHA: strings.Repeat("5", 40), Trigger: "test"}
		pr, err := loadPullRequest(h.ctx, h.st, args.AccountID, args.RepositoryID, args.Number)
		if err != nil {
			t.Fatal(err)
		}
		started := h.startReview(t, args, pr)
		h.startReview(t, args, pr)
		e := endedReview{accountID: h.account.ID(), accountKey: h.account.Key(), reviewID: started.ReviewID, prID: pr.id, headSHA: args.HeadSHA,
			owner: "acme", repo: "widgets", client: h.lf, started: time.Now(), logger: slog.New(slog.DiscardHandler)}
		h.lf.mu.Lock()
		h.lf.status = ""
		h.lf.mu.Unlock()
		if err := h.review.agentSpecFailed(h.ctx, e, started.RunID, boom); err == nil {
			t.Fatal("agentSpecFailed = nil, want the spec error for River")
		}
		h.lf.mu.Lock()
		forgeStatus := h.lf.status
		h.lf.mu.Unlock()
		var status, errText string
		if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			return tx.QueryRow(h.ctx, `SELECT status, error FROM reviews WHERE id = $1`, started.ReviewID).Scan(&status, &errText)
		}); err != nil {
			t.Fatal(err)
		}
		if status != "canceled" || errText != store.ReplacedReviewError || forgeStatus != "" {
			t.Fatalf("review %s (%q), forge status %q; want the replacement's end kept and no status set", status, errText, forgeStatus)
		}
	})
}

// checkReviewOutcome: the marks say a review failed only of the pull
// request's head, and say nothing of a job River retries.
func checkReviewOutcome(t *testing.T, h *agenticHarness) {
	args := jobs.ReviewArgs{AccountID: h.account.ID(), RepositoryID: configfile.RepositoryID(h.account.ID(), "acme/widgets"),
		Number: 1, Trigger: "test"}
	pr, err := loadPullRequest(h.ctx, h.st, args.AccountID, args.RepositoryID, args.Number)
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	tests := []struct {
		name   string
		head   string
		status store.ReviewStatus
		jobErr error
		last   bool
		want   outcome
	}{
		{"failed", pr.headSHA, store.ReviewFailed, nil, false, failed},
		{"failed, and its job retried", pr.headSHA, store.ReviewFailed, boom, false, unanswered},
		{"left as it is by the last attempt's error", pr.headSHA, store.ReviewSuperseded, boom, true, failed},
		{"failed on a head the pull request moved past", strings.Repeat("7", 40), store.ReviewFailed, nil, false, unanswered},
		{"the last attempt's error on a head moved past", strings.Repeat("6", 40), store.ReviewSuperseded, boom, true, unanswered},
		{"superseded", pr.headSHA, store.ReviewSuperseded, nil, false, unanswered},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := args
			a.HeadSHA = tt.head
			reviewID := h.startReview(t, a, pr).ReviewID
			if _, err := h.review.endReview(h.ctx, args.AccountID, reviewID, store.ReviewEnd{Status: tt.status}); err != nil {
				t.Fatal(err)
			}
			if got := h.review.reviewOutcome(h.ctx, slog.New(slog.DiscardHandler), args.AccountID, reviewID, tt.jobErr, tt.last); got != tt.want {
				t.Fatalf("outcome = %d, want %d", got, tt.want)
			}
		})
	}
}

// checkRunnerFailedBeforeModel has the runner fail once before any model
// step, as one whose fetch the forge refused does: the review ends
// superseded and the job is retried, and the retry's review completes.
func checkRunnerFailedBeforeModel(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc v() {}\n")
	h.exec.mu.Lock()
	h.exec.failed = errors.New("gitfetch: fetch: the repository is missing or the token cannot see it: repository not found")
	h.exec.mu.Unlock()
	h.dispatch(t, next)
	var statuses []string
	waitFor(t, 30*time.Second, "the retried review to complete", func() bool {
		statuses = nil
		err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			rows, err := tx.Query(h.ctx, `SELECT status || ': ' || coalesce(error, '') FROM reviews WHERE head_sha = $1
				AND finished_at IS NOT NULL ORDER BY created_at`, next)
			if err != nil {
				return err
			}
			statuses, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(statuses) == 2
	})
	if statuses[0] != "superseded: its runner failed before the model ran; retried" || statuses[1] != "completed: " {
		t.Fatalf("reviews = %q", statuses)
	}
}

// checkRunnerNeverStarted has the runner's pod fail to start once, as an
// image that cannot be pulled does: the review ends superseded and the
// job is retried, and the retry's review completes.
func checkRunnerNeverStarted(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc u() {}\n")
	h.exec.mu.Lock()
	h.exec.unstarted = errors.New("executor: job kritika-run-unstarted never started: ErrImagePull")
	h.exec.mu.Unlock()
	h.dispatch(t, next)
	var statuses []string
	waitFor(t, 30*time.Second, "the retried review to complete", func() bool {
		statuses = nil
		err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			rows, err := tx.Query(h.ctx, `SELECT status || ': ' || coalesce(error, '') FROM reviews WHERE head_sha = $1
				AND finished_at IS NOT NULL ORDER BY created_at`, next)
			if err != nil {
				return err
			}
			statuses, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(statuses) == 2
	})
	if statuses[0] != "superseded: its runner did not start; retried" || statuses[1] != "completed: " {
		t.Fatalf("reviews of %s = %q", next[:7], statuses)
	}
	h.lf.mu.Lock()
	forgeStatus := h.lf.status
	h.lf.mu.Unlock()
	if !strings.HasPrefix(forgeStatus, "success: ") && !strings.HasPrefix(forgeStatus, "error: kritika: review found") {
		t.Fatalf("forge status = %q after the retry completed", forgeStatus)
	}
}

// checkRunnerOnlySkip has the runner skip a bot's rebase as unchanged. The
// worker reads the last review again after the run and does not skip it: the
// review that the runner matched changes as its Job ends.
func checkRunnerOnlySkip(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc k() {}\n")
	base, _ := h.lf.MergeBase(h.ctx, "", "", 0, "", "")
	fetched, err := gitfetch.Run(h.ctx, gitfetch.Fetch{CloneURL: h.dir, Head: next, Base: base})
	if err != nil {
		t.Fatal(err)
	}
	patch := fetched.PatchID
	_ = fetched.Close()
	// The last review had this head's patch, but the forge reported another
	// patch for it, so the worker's own check before the runner passes.
	var lastID string
	err = h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `INSERT INTO reviews (account_id, pull_request_id, head_sha, merge_base_sha, patch_id, forge_patch_id,
			status, trigger, finished_at) SELECT $1, id, $2, $3, $4, 'another', 'completed', 'synchronize', now()
			FROM pull_requests WHERE number = 1 RETURNING id`, h.account.ID(), h.head, base, patch).Scan(&lastID)
	})
	if err != nil {
		t.Fatal(err)
	}
	h.lf.mu.Lock()
	h.lf.status = ""
	h.lf.mu.Unlock()
	h.exec.mu.Lock()
	h.exec.after = func() {
		err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			_, err := tx.Exec(h.ctx, `UPDATE reviews SET patch_id = 'changed' WHERE id = $1`, lastID)
			return err
		})
		if err != nil {
			t.Error(err)
		}
	}
	h.exec.mu.Unlock()
	h.dispatchAs(t, next, "Adds k.", true)
	reviewID, status, _ := h.waitReview(t, next)
	if status != "skipped" {
		t.Fatalf("status = %s, want skipped", status)
	}
	var skip, recorded string
	var agentRows int
	err = h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT c.skip_reason, v.skip_reason, (SELECT count(*) FROM agent_runs a WHERE a.runner_run_id = r.id)
			FROM runner_runs r JOIN context_packs c ON c.runner_run_id = r.id JOIN reviews v ON v.id = r.review_id
			WHERE r.review_id = $1`, reviewID).Scan(&skip, &recorded, &agentRows)
	})
	if err != nil || skip != runspec.SkipUnchangedPatch || recorded != skip || agentRows != 0 {
		t.Fatalf("pack skip = %q, the review's %q, with %d agent run(s), %v; want %s on both with none", skip, recorded, agentRows, err, runspec.SkipUnchangedPatch)
	}
	h.waitForgeStatus(t, "success: kritika: skipped (patch unchanged since the last review)")
}

// checkLinesExcluded has the admin exclude by pr.lines under what a push
// changes. The runner skips the review before any model call, and the commit
// status names the condition. A review that someone asks for runs the agent
// anyway.
func checkLinesExcluded(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	h.sm.mu.Lock()
	before := h.sm.requests
	h.sm.mu.Unlock()
	limited, err := configfiletest.Parse(t, h.config+"trigger: { exclude: [{ name: too-large, expr: pr.lines > 2 }] }\n")
	if err != nil {
		t.Fatal(err)
	}
	h.review.Current.Set(limited)
	t.Cleanup(func() { h.review.Current.Set(h.file) })
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc large() {}\n\nfunc larger() {}\n")
	h.lf.mu.Lock()
	h.lf.status = ""
	h.lf.mu.Unlock()
	h.dispatch(t, next)
	reviewID, status, _ := h.waitReview(t, next)
	if status != "skipped" {
		t.Fatalf("status = %s, want skipped", status)
	}
	h.checkRunnerFiltered(t, reviewID, "too-large")
	h.sm.mu.Lock()
	after := h.sm.requests
	h.sm.mu.Unlock()
	if after != before {
		t.Fatalf("a skipped review called the model %d time(s)", after-before)
	}

	// Asked for, as "@acme-bot review" does, the same head is reviewed
	// whatever the admin's lists say.
	if status := h.rerun(t, next); status != "completed" {
		t.Fatalf("status = %s, want completed: a review someone asked for passes the admin's lists", status)
	}
}

// checkFilePathsExcluded has the repository's .kritika.yaml exclude by a
// changed path: the worker lets the pull request through to the runner,
// which skips it, and a review someone asks for is skipped the same way.
func checkFilePathsExcluded(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	h.sm.mu.Lock()
	before := h.sm.requests
	h.sm.mu.Unlock()
	base := h.commit(t, ".kritika.yaml", "trigger:\n  exclude: [{ name: generated, paths: ['*_gen.go'] }]\n")
	h.lf.setBase(base)
	next := h.commit(t, "api_gen.go", "package main\n\nfunc generated() {}\n")
	h.lf.mu.Lock()
	h.lf.status = ""
	h.lf.mu.Unlock()
	h.dispatch(t, next)
	reviewID, status, _ := h.waitReview(t, next)
	if status != "skipped" {
		t.Fatalf("status = %s, want skipped", status)
	}
	h.checkRunnerFiltered(t, reviewID, "generated")

	h.lf.mu.Lock()
	h.lf.status = ""
	h.lf.mu.Unlock()
	if status := h.rerun(t, next); status != "skipped" {
		t.Fatalf("status = %s, want skipped: the file's lists apply to a review someone asked for", status)
	}
	h.checkRunnerFiltered(t, latestReviewID(h.ctx, t, h.st, h.account.ID(), next), "generated")
	h.sm.mu.Lock()
	after := h.sm.requests
	h.sm.mu.Unlock()
	if after != before {
		t.Fatalf("a skipped review called the model %d time(s)", after-before)
	}
}

// checkAgentReadsDiff reviews a change whose agent reads main.go's part of
// the diff with read_diff, which numbers each line as the head has it.
func checkAgentReadsDiff(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptReadDiff)
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc v2() {}\n\nfunc v3() {}\n\nfunc v4() {}\n")
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "completed" {
		t.Fatalf("status = %s (%s)", status, errText)
	}
	run := h.agentRow(t, reviewID)
	var tools map[string]int
	_ = json.Unmarshal([]byte(run.toolCalls), &tools)
	if run.stop != "submitted" || tools["read_diff"] != 1 {
		t.Fatalf("agent run = %+v", run)
	}
	h.sm.mu.Lock()
	results := slices.Clone(h.sm.toolResults)
	h.sm.mu.Unlock()
	if len(results) == 0 || !strings.Contains(results[len(results)-1], "\n9\t+func v4() {}\n") {
		t.Fatalf("tool results = %q, want main.go's diff with the head's line numbers last", results)
	}
}

// checkAgentSizedForParts reviews a pull request that the forge reports at
// the size of #667's. Its runner can split it into the eight parts that
// agent.parts allows, and its grant covers them. Its Job deadline covers them
// one at a time, however many model slots the review holds as it starts.
// Those are its own slot and the slots it found free, all of which it lets go
// once it ends.
func checkAgentSizedForParts(t *testing.T, h *agenticHarness) {
	h.lf.setSize(forge.OpenPullRequest{Additions: 6824, Deletions: 291, ChangedFiles: 188})
	defer h.lf.setSize(forge.OpenPullRequest{})
	wide := *h.file
	wide.Providers = maps.Clone(h.file.Providers)
	gw := wide.Providers["gateway"]
	gw.Concurrency = 3
	wide.Providers["gateway"] = gw
	t.Cleanup(func() { h.review.Current.Set(h.file) })
	for i, tc := range []struct {
		file     *configfile.File
		parallel int
	}{{file: h.file, parallel: 1}, {file: &wide, parallel: 3}} {
		h.review.Current.Set(tc.file)
		h.sm.reset(scriptReadDiff)
		next := h.commit(t, "main.go", fmt.Sprintf("package main\n\nfunc b() {}\n\nfunc v2() {}\n\nfunc v3() {}\n\nfunc v4() {}\n\nfunc v5() {}\n\nfunc sized%d() {}\n", i))
		h.dispatch(t, next)
		_, status, errText := h.waitReview(t, next)
		if status != "completed" {
			t.Fatalf("concurrency %d: status = %s (%s)", tc.parallel, status, errText)
		}
		h.exec.mu.Lock()
		limits, deadline, budget := h.exec.agent, h.exec.deadline, h.exec.budget
		h.exec.mu.Unlock()
		if limits == nil {
			t.Fatalf("concurrency %d: the run had no agent", tc.parallel)
		}
		want := min(time.Duration(8*limits.TimeoutSeconds)*time.Second, tuning.Get().JobTimeout.MaxAgentTimeout()) + tuning.Get().JobTimeout.AgentFetchHeadroom
		if limits.Parts != 8 || limits.Slots[limits.Pools["default"]] != tc.parallel || budget != 8*limits.MaxTokens || deadline != want {
			t.Fatalf("concurrency %d: agent = %+v, budget = %d, deadline = %s; want 8 parts, %d at once, 8 times the tokens and %s",
				tc.parallel, limits, budget, deadline, tc.parallel, want)
		}
		// The job lets its own slot go as it returns, a moment after the
		// review's status says it ended.
		for until := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			var held int
			err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
				return tx.QueryRow(h.ctx, `SELECT count(*) FROM model_leases WHERE job_id IS NOT NULL`).Scan(&held)
			})
			if err != nil {
				t.Fatal(err)
			}
			if held == 0 {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("concurrency %d: %d leases still held after the review", tc.parallel, held)
			}
		}
	}
}

// checkAgentSplitsALargeReview reviews a change of two directories of about
// 40 KiB each, which the forge reports large enough to split. Each part's
// agent submits under a part of its own, and the review is published as one.
// One more call writes its summary from theirs. The review model fails that
// call twice, its provider's one retry included, and review.fallback on the
// other provider answers.
//
// Two pushes of two more such directories are then reviewed in parts too. On
// the first, the fallback fails the call as well, and the summary joins the
// parts' own. On the second, the second part never submits. That review is
// published with the first part's summary and the second's files named, and
// is incomplete for the commit status.
func checkAgentSplitsALargeReview(t *testing.T, h *agenticHarness) {
	config := h.config
	for _, r := range [][2]string{
		{"concurrency: 1\n  opencode:", "concurrency: 1\n    retries: 1\n  opencode:"},
		{"model: gateway/agent-model\n", "model: gateway/agent-model\n  fallback: opencode/merge-model\n"},
	} {
		if !strings.Contains(config, r[0]) {
			t.Fatalf("the harness configuration has no %q", r[0])
		}
		config = strings.Replace(config, r[0], r[1], 1)
	}
	routed, err := configfiletest.Parse(t, config)
	if err != nil {
		t.Fatal(err)
	}
	h.review.Current.Set(routed)
	t.Cleanup(func() { h.review.Current.Set(h.file) })
	body := strings.Repeat("// "+strings.Repeat("x", 60)+"\n", 650)
	for _, dir := range []string{"a", "b", "c", "d", "e", "f"} {
		if err := os.MkdirAll(filepath.Join(h.dir, "split", dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.lf.setSize(forge.OpenPullRequest{Additions: 1300, ChangedFiles: 2})
	defer h.lf.setSize(forge.OpenPullRequest{})
	h.commit(t, "split/a/one.go", "package a\n"+body)
	for i, round := range []struct {
		script     modelScript
		files      [2]string
		failMerges int
		// asked are the models the summary calls asked for, and merged
		// whether one of them wrote the summary.
		asked      []string
		merged     bool
		wantStatus string
		wantNote   string
	}{
		{
			script: scriptParts, files: [2]string{"split/a/one.go", "split/b/two.go"}, failMerges: 2,
			asked: []string{"agent-model", "agent-model", "merge-model"}, merged: true, wantStatus: "success",
		},
		{
			script: scriptParts, files: [2]string{"split/c/three.go", "split/d/four.go"}, failMerges: 3,
			asked: []string{"agent-model", "agent-model", "merge-model"}, wantStatus: "success", wantNote: "writing one from them failed",
		},
		{script: scriptPartFails, files: [2]string{"split/e/five.go", "split/f/six.go"}, wantStatus: "error: kritika: review incomplete",
			wantNote: "Part 2 of 2 ended before it submitted, so its files went unreviewed: split/f/six.go"},
	} {
		h.sm.reset(round.script)
		h.sm.mu.Lock()
		h.sm.failMerges, h.sm.merges = round.failMerges, nil
		h.sm.mu.Unlock()
		if i > 0 {
			h.commit(t, round.files[0], "package c\n"+body)
		}
		next := h.commit(t, round.files[1], "package d\n"+body)
		h.dispatch(t, next)
		reviewID, status, errText := h.waitReview(t, next)
		if status != "completed" {
			t.Fatalf("round %d: status = %s (%s)", i+1, status, errText)
		}
		var stops []string
		var parts, indexes []int
		var partial bool
		var merges int
		var mergedBy string
		err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			if err := tx.QueryRow(h.ctx, `SELECT array(SELECT p->>'stop' FROM jsonb_array_elements(a.parts) p),
				array(SELECT (s->>'index')::int FROM jsonb_array_elements(a.timeline) s), v.partial
				FROM agent_runs a JOIN runner_runs r ON r.id = a.runner_run_id JOIN reviews v ON v.id = r.review_id
				WHERE r.review_id = $1`, reviewID).Scan(&stops, &indexes, &partial); err != nil {
				return err
			}
			if err := tx.QueryRow(h.ctx, `SELECT count(*), coalesce(string_agg(model, ','), '') FROM model_calls
				WHERE review_id = $1 AND kind = 'merge'`, reviewID).Scan(&merges, &mergedBy); err != nil {
				return err
			}
			return tx.QueryRow(h.ctx, `SELECT array(SELECT DISTINCT part FROM model_calls WHERE review_id = $1 AND kind = 'agent_step'
				ORDER BY part)`, reviewID).Scan(&parts)
		})
		if err != nil {
			t.Fatal(err)
		}
		h.lf.mu.Lock()
		sticky, forgeStatus := h.lf.comments[commentBase+1], h.lf.status
		h.lf.mu.Unlock()
		h.sm.mu.Lock()
		asked := h.sm.merges
		h.sm.mu.Unlock()
		// The parts' steps are numbered across the run, the second part's two
		// answers in prose too. Only the review that left a part's files
		// unreviewed is partial. Its one finished part's summary needs no
		// merging.
		wantStops, wantIndexes, wantMerges := []string{"submitted", "submitted"}, []int{0, 1}, 1
		if round.script == scriptPartFails {
			wantStops[1], wantIndexes, wantMerges = "no_submit", []int{0, 1, 2}, 0
		}
		if !slices.Equal(indexes, wantIndexes) || partial != (round.script == scriptPartFails) {
			t.Fatalf("round %d: timeline indexes %v, partial %v", i+1, indexes, partial)
		}
		if merged := strings.Contains(sticky, "The whole change, merged."); merges != wantMerges || merged != round.merged {
			t.Fatalf("round %d: %d merge calls, merged take shown %v; want %d, %v", i+1, merges, merged, wantMerges, round.merged)
		}
		// The summary call is recorded once, under the model it last went
		// to: the fallback, whether it answered or failed as well.
		if !slices.Equal(asked, round.asked) || (wantMerges == 1) != (mergedBy == "merge-model") {
			t.Fatalf("round %d: summary calls asked %q, recorded under %q; want %q, the fallback's", i+1, asked, mergedBy, round.asked)
		}
		if !slices.Equal(stops, wantStops) || !slices.Equal(parts, []int{1, 2}) || !strings.Contains(sticky, "Reviewed in 2 parts") ||
			!strings.HasPrefix(forgeStatus, round.wantStatus) || (round.script == scriptPartFails) != strings.Contains(sticky, "went unreviewed") ||
			!strings.Contains(sticky, round.wantNote) {
			t.Fatalf("round %d: parts stopped %q, steps in parts %v, status %q, sticky:\n%s", i+1, stops, parts, forgeStatus, sticky)
		}
	}
}

// checkAgentReadsSkill keeps a skill at the merge base and reviews a change
// on top: the system prompt lists the skill, load_skill returns its file,
// and the agent run and the summary say it was offered and read.
func checkAgentReadsSkill(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSkill)
	const skill = "---\nname: review-go\ndescription: How Go changes are reviewed here.\n---\n# Reviewing Go\n\nWrap every error.\n"
	if err := os.MkdirAll(filepath.Join(h.dir, ".agents", "skills", "review-go"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.lf.setBase(h.commit(t, ".agents/skills/review-go/SKILL.md", skill))
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc v2() {}\n\nfunc v3() {}\n")
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "completed" {
		t.Fatalf("status = %s (%s)", status, errText)
	}
	run := h.agentRow(t, reviewID)
	var tools map[string]int
	_ = json.Unmarshal([]byte(run.toolCalls), &tools)
	var offered, opened []string
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT a.skills_offered, a.skills_opened FROM agent_runs a
			JOIN runner_runs r ON r.id = a.runner_run_id WHERE r.review_id = $1`, reviewID).Scan(&offered, &opened)
	})
	if err != nil || run.stop != "submitted" || tools["load_skill"] != 1 ||
		!slices.Equal(offered, []string{"review-go"}) || !slices.Equal(opened, []string{"review-go"}) {
		t.Fatalf("agent run = %+v offered=%q opened=%q err=%v", run, offered, opened, err)
	}
	h.sm.mu.Lock()
	results, system := slices.Clone(h.sm.toolResults), h.sm.systems[len(h.sm.systems)-1]
	h.sm.mu.Unlock()
	if !strings.Contains(system, "\n\n## Skills\n\n") || !strings.HasSuffix(system, "\n\n- review-go: How Go changes are reviewed here.") {
		t.Fatalf("system prompt does not end with the skill's listing:\n%s", system)
	}
	if len(results) == 0 || results[len(results)-1] != skill {
		t.Fatalf("tool results = %q, want the skill's file last", results)
	}
	h.lf.mu.Lock()
	sticky := h.lf.comments[commentBase+1]
	h.lf.mu.Unlock()
	if !strings.Contains(sticky, " · 1/1 skills") || !strings.Contains(sticky, "\n- **Skills read:** `review-go`\n") {
		t.Fatalf("sticky:\n%s", sticky)
	}
}

// checkAgentLoadsSkill keeps a skill at the merge base whose scope loads
// it: the system prompt carries its instructions, the agent submits without
// a load_skill call, and the run and the summary count the skill as read.
func checkAgentLoadsSkill(t *testing.T, h *agenticHarness) {
	h.sm.reset(scriptSubmit)
	const skill = "---\nname: review-go\ndescription: How Go changes are reviewed here.\n---\n# Reviewing Go\n\nWrap every error, and name the function.\n"
	if err := os.MkdirAll(filepath.Join(h.dir, ".agents", "skills", "review-go"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.commit(t, ".agents/skills/review-go/SKILL.md", skill)
	h.lf.setBase(h.commit(t, ".kritika.yaml", "skills:\n  scope:\n    review-go: { load: true }\n"))
	next := h.commit(t, "main.go", "package main\n\nfunc b() {}\n\nfunc v2() {}\n\nfunc v3() {}\n\nfunc loaded() {}\n")
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "completed" {
		t.Fatalf("status = %s (%s)", status, errText)
	}
	run := h.agentRow(t, reviewID)
	var tools map[string]int
	_ = json.Unmarshal([]byte(run.toolCalls), &tools)
	var offered, opened []string
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT a.skills_offered, a.skills_opened FROM agent_runs a
			JOIN runner_runs r ON r.id = a.runner_run_id WHERE r.review_id = $1`, reviewID).Scan(&offered, &opened)
	})
	h.lf.mu.Lock()
	sticky := h.lf.comments[commentBase+1]
	h.lf.mu.Unlock()
	if err != nil || run.stop != "submitted" || tools["load_skill"] != 0 ||
		!slices.Equal(offered, []string{"review-go"}) || !slices.Equal(opened, []string{"review-go"}) {
		t.Fatalf("agent run = %+v offered=%q opened=%q err=%v\nsticky:\n%s", run, offered, opened, err, sticky)
	}
	h.sm.mu.Lock()
	system := h.sm.systems[len(h.sm.systems)-1]
	h.sm.mu.Unlock()
	if !strings.Contains(system, "\n\n## Skills\n\n") ||
		!strings.HasSuffix(system, "\n\n### review-go\n\n# Reviewing Go\n\nWrap every error, and name the function.") ||
		strings.Contains(system, "- review-go:") {
		t.Fatalf("system prompt does not end with the skill given whole:\n%s", system)
	}
	if !strings.Contains(sticky, " · 1/1 skills") || !strings.Contains(sticky, "\n- **Skills read:** `review-go`\n") {
		t.Fatalf("sticky:\n%s", sticky)
	}
}

// checkRunnerFiltered makes sure that the runner skipped reviewID as filtered
// by the condition named and ran no agent, and that the commit status says
// so.
func (h *agenticHarness) checkRunnerFiltered(t *testing.T, reviewID, name string) {
	t.Helper()
	var skip, detail, recorded string
	var agentRows int
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT c.skip_reason, c.skip_detail, v.skip_reason, (SELECT count(*) FROM agent_runs a WHERE a.runner_run_id = r.id)
			FROM runner_runs r JOIN context_packs c ON c.runner_run_id = r.id JOIN reviews v ON v.id = r.review_id
			WHERE r.review_id = $1`, reviewID).Scan(&skip, &detail, &recorded, &agentRows)
	})
	if err != nil || skip != "filtered" || detail != name || recorded != skip || agentRows != 0 {
		t.Fatalf("pack skip = %q by %q, the review's %q, with %d agent run(s), %v; want filtered by %q on both with none",
			skip, detail, recorded, agentRows, err, name)
	}
	h.waitForgeStatus(t, "success: kritika: skipped (filtered: "+name+")")
}

// waitForgeStatus waits for the forge's commit status to be want: a skip's
// status follows its row's commit, under the publication lock.
func (h *agenticHarness) waitForgeStatus(t *testing.T, want string) {
	t.Helper()
	var got string
	waitFor(t, 5*time.Second, "commit status "+want, func() bool {
		h.lf.mu.Lock()
		defer h.lf.mu.Unlock()
		got = h.lf.status
		return got == want
	})
}

// rerun asks for another review of head, whose last one is finished, as
// "@acme-bot review" does, and returns the status the new one ends with.
func (h *agenticHarness) rerun(t *testing.T, head string) string {
	t.Helper()
	// The finished review's job settles after its row does, and a re-run
	// is refused while the job is still live.
	waitRiverJobCompleted(h.ctx, t, h.st, h.account.ID(), latestReviewID(h.ctx, t, h.st, h.account.ID(), head))
	var finishedBefore int
	err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(h.ctx, `SELECT count(*) FROM reviews WHERE head_sha = $1 AND finished_at IS NOT NULL`, head).Scan(&finishedBefore); err != nil {
			return err
		}
		_, err := jobs.EnqueueRerun(h.ctx, tx, h.insertOnly, h.account.ID(), configfile.RepositoryID(h.account.ID(), "acme/widgets"), h.number)
		return err
	})
	if err != nil {
		t.Fatalf("EnqueueRerun: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		var finished int
		var status string
		err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
			return tx.QueryRow(h.ctx, `SELECT count(*), coalesce((SELECT status FROM reviews WHERE head_sha = $1 AND finished_at IS NOT NULL
				ORDER BY created_at DESC LIMIT 1), '') FROM reviews WHERE head_sha = $1 AND finished_at IS NOT NULL`, head).Scan(&finished, &status)
		})
		if err != nil {
			t.Fatal(err)
		}
		if finished > finishedBefore {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("no review of %s finished after the one asked for", head)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// checkGatewaySimilar indexes acme/widgets and makes sure that stage 4 works
// through the gateway. The runner asks for it before its prompt. The gateway
// answers from the index outside the changed paths and charges the embedding
// to the run. The gateway refuses a run without a pack or past its budget.
func checkGatewaySimilar(t *testing.T, h *agenticHarness) {
	withIndex, err := configfiletest.Parse(t, h.config+"embedding: { model: gateway/fake-embed, dims: 8 }\n")
	if err != nil {
		t.Fatal(err)
	}
	h.review.Current.Set(withIndex)
	t.Cleanup(func() { h.review.Current.Set(h.file) })
	repoID := configfile.RepositoryID(h.account.ID(), "acme/widgets")
	code := "func b() {}\n\nfunc c() {}\n"
	// The index holds main.go as the base has it, which the pull request
	// changes, so stage 4 leaving it out is not for want of its chunks.
	if chunks := seedIndex(t, h, withIndex.Embedding, repoID, map[string]string{"other.go": code}); !slices.ContainsFunc(chunks,
		func(c indexer.Chunk) bool { return c.Path == "main.go" && strings.Contains(c.Text, "func b() {}") }) {
		t.Fatalf("the index holds no main.go chunk like the change: %+v", chunks)
	}

	h.sm.reset(scriptSubmit)
	h.sm.mu.Lock()
	first := len(h.sm.bodies)
	h.sm.mu.Unlock()
	next := h.commit(t, "main.go", "package main\n\n"+code)
	h.dispatch(t, next)
	reviewID, status, errText := h.waitReview(t, next)
	if status != "completed" {
		t.Fatalf("status = %s (%s)", status, errText)
	}
	h.sm.mu.Lock()
	prompt := string(h.sm.bodies[first])
	h.sm.mu.Unlock()
	if !strings.Contains(prompt, "### similar: other.go lines 3-3 (function c)") || strings.Contains(prompt, "### similar: main.go") ||
		!strings.Contains(prompt, `"name":"search_code"`) || !strings.Contains(prompt, "search the repository by meaning") {
		t.Fatalf("stage 4 or search_code missing or wrong in the agent's first request:\n%s", prompt)
	}
	var stages string
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT c.stages::text FROM context_packs c JOIN runner_runs r ON r.id = c.runner_run_id
			WHERE r.review_id = $1`, reviewID).Scan(&stages)
	}); err != nil || !strings.Contains(stages, `"stage": "similar"`) || !strings.Contains(stages, `"path": "other.go"`) {
		t.Fatalf("the pack lacks stage 4: %v\n%s", err, stages)
	}
	var embedded int
	var tokens int64
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		return tx.QueryRow(h.ctx, `SELECT count(*), coalesce(sum(input_tokens), 0) FROM usage WHERE review_id = $1 AND role = 'embedding'`,
			reviewID).Scan(&embedded, &tokens)
	}); err != nil || embedded != 1 || tokens <= 0 {
		t.Fatalf("embedding usage rows=%d tokens=%d err=%v", embedded, tokens, err)
	}

	checkSimilarRoute(t, h, repoID, code)
}

// seedIndex commits files, makes that commit the pull request's base, and
// makes an active index generation for repoID of the base's whole tree: the
// chunks that indexer.Build cuts of it, each embedded as the index job embeds
// it. So the index holds what an index of the base would, main.go included,
// which a pull request changes and stage 4 must not repeat. A review shows
// only the similar code that its head has. It returns the chunks.
func seedIndex(t *testing.T, h *agenticHarness, emb *configfile.Embedding, repoID string, files map[string]string) []indexer.Chunk {
	t.Helper()
	base := h.commitTree(t, files, nil)
	h.lf.setBase(base)
	r, err := git.PlainOpen(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := r.CommitObject(plumbing.NewHash(base))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := commit.Tree()
	if err != nil {
		t.Fatal(err)
	}
	chunks, _, _, err := indexer.Build(h.ctx, tree, nil, nil, indexer.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	staged := make([]store.StagedChunk, len(chunks))
	inputs := make([]string, len(chunks))
	for i, c := range chunks {
		staged[i] = store.StagedChunk{
			Path: c.Path, Language: c.Language, Symbol: c.Symbol, Kind: c.Kind, Scope: c.Scope, Text: c.Text,
			StartLine: c.StartLine, EndLine: c.EndLine, Signature: c.Signature,
		}
		inputs[i] = staged[i].EmbedText(emb.DocumentPrompt)
	}
	if _, err := h.st.EnsureIndexSchema(h.ctx, "kritika_app", emb.Model, emb.Dims, emb.DocumentPrompt); err != nil {
		t.Fatal(err)
	}
	vectors, _, err := h.fe.Embed(h.ctx, inputs)
	if err != nil {
		t.Fatal(err)
	}
	err = h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		var runID string
		if err := tx.QueryRow(h.ctx, `INSERT INTO index_runs (account_id, repository_id, commit_sha, embed_model, embed_dims, mode, status)
			VALUES ($1, $2, $3, $4, $5, 'full', 'completed') RETURNING id`, h.account.ID(), repoID, base, emb.Model, emb.Dims).Scan(&runID); err != nil {
			return err
		}
		if err := store.InsertIndexChunks(h.ctx, tx, h.account.ID(), repoID, runID, staged, vectors); err != nil {
			return err
		}
		_, err := tx.Exec(h.ctx, `UPDATE repositories SET active_index_run_id = $2 WHERE id = $1`, repoID, runID)
		return err
	})
	if err != nil {
		t.Fatalf("seed the index: %v", err)
	}
	return chunks
}

// checkSimilarRoute calls the similar-code route a runner searches: refused
// without a valid token or with an empty query, answered from the index, and
// refused once the run's budget is spent.
func checkSimilarRoute(t *testing.T, h *agenticHarness, repoID, code string) {
	t.Helper()
	query := "main.go\n" + code
	similar := func(token string, body string) (int, contextpack.SimilarResponse) {
		t.Helper()
		req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.gatewayURL+runspec.SimilarPath, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out contextpack.SimilarResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	encode := func(req contextpack.SimilarRequest) string {
		b, _ := json.Marshal(req)
		return string(b)
	}
	if code, _ := similar("krk_"+strings.Repeat("0", 64), encode(contextpack.SimilarRequest{Queries: []string{query}})); code != http.StatusUnauthorized {
		t.Fatalf("an unknown token = %d", code)
	}
	args := jobs.ReviewArgs{AccountID: h.account.ID(), RepositoryID: repoID, Number: 1, HeadSHA: strings.Repeat("d", 40), Trigger: "test"}
	pr, err := loadPullRequest(h.ctx, h.st, args.AccountID, args.RepositoryID, args.Number)
	if err != nil {
		t.Fatal(err)
	}
	started := h.startReview(t, args, pr)
	reviewID, runID := started.ReviewID, started.RunID
	// A budget the first call's embedding overruns: it is reserved while
	// the run has spent nothing, and the second finds it spent.
	token, err := h.st.MintGatewayToken(h.ctx, store.GatewayGrant{
		RunID: runID, AccountID: h.account.ID(), ReviewID: reviewID, RepositoryID: repoID, Model: "gateway/agent-model", Budget: 1,
	}, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"an empty query": `{"queries":[" "]}`, "not json": `{`, "an unknown kind": `{"queries":["x"],"kind":"other"}`,
		"too many queries": encode(contextpack.SimilarRequest{Queries: slices.Repeat([]string{query}, tuning.Get().ContextPack.SimilarQueries+1)}),
	} {
		if code, _ := similar(token, body); code != http.StatusBadRequest {
			t.Fatalf("%s = %d", name, code)
		}
	}
	// No queries embed nothing and spend nothing: they only ask whether there
	// is an index.
	if code, out := similar(token, `{"queries":[]}`); code != http.StatusOK || !out.Indexed || len(out.Chunks) != 0 {
		t.Fatalf("no queries = %d %+v", code, out)
	}
	code200, out := similar(token, encode(contextpack.SimilarRequest{Queries: []string{query}, Exclude: []string{"main.go"}}))
	if code200 != http.StatusOK || !out.Indexed || len(out.Chunks) == 0 || out.Chunks[0].Path != "other.go" ||
		slices.ContainsFunc(out.Chunks, func(c contextpack.Chunk) bool { return c.Path == "main.go" || c.Stage != contextpack.StageSimilar }) {
		t.Fatalf("similar = %d %+v", code200, out)
	}
	grant, err := h.st.LookupGatewayToken(h.ctx, token)
	if err != nil || grant.Spent <= 0 || grant.Spent >= int64(len(query))/4+1 {
		t.Fatalf("spent = %d, %v; want the embedding's tokens, not the reservation", grant.Spent, err)
	}
	if code, _ := similar(token, encode(contextpack.SimilarRequest{Queries: []string{query}})); code != http.StatusTooManyRequests {
		t.Fatalf("a call past the run's budget = %d", code)
	}
	// A repository without an index answers indexed false, so the runner
	// offers no search tool.
	otherRepo := configfile.RepositoryID(h.account.ID(), "acme/gadgets")
	if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
		_, err := tx.Exec(h.ctx, `INSERT INTO repositories (id, account_id, name) VALUES ($1, $2, 'acme/gadgets')
			ON CONFLICT DO NOTHING`, otherRepo, h.account.ID())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	token2, err := h.st.MintGatewayToken(h.ctx, store.GatewayGrant{
		RunID: runID, AccountID: h.account.ID(), ReviewID: reviewID, RepositoryID: otherRepo, Model: "gateway/agent-model", Budget: 1000,
	}, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if code, out := similar(token2, encode(contextpack.SimilarRequest{Queries: []string{query}})); code != http.StatusOK || out.Indexed || len(out.Chunks) != 0 {
		t.Fatalf("an unindexed repository = %d %+v", code, out)
	}
	if err := h.st.RevokeGatewayTokens(h.ctx, runID); err != nil {
		t.Fatal(err)
	}
}

func (h *agenticHarness) setForges(f forge.Clients) {
	h.review.Forges, h.prepare.Forges, h.publish.Forges = f, f, f
}

func (h *agenticHarness) setMetrics(m *metrics.Metrics) {
	h.review.Metrics, h.prepare.Metrics, h.publish.Metrics = m, m, m
}

func (h *agenticHarness) setSteppers(s *adapter.Steppers) {
	h.review.Steppers, h.prepare.Steppers = s, s
}
