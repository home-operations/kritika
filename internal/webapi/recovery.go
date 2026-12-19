package webapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/riverqueue/river"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/store"
)

const recoveryPath = "/mcp/recovery"

var (
	recoveryHead      = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
	recoveryRequestID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
)

// ReviewRecovery wires recovery to the same forge clients and queue as the
// review workers.
type ReviewRecovery struct {
	Forges forge.Clients
	Queue  *river.Client[pgx.Tx]
}

type recoveryArgs struct {
	Forge        configfile.Forge `json:"forge" jsonschema:"forgejo"`
	Repository   string           `json:"repository" jsonschema:"the exact Forgejo repository as owner/name"`
	Number       int32            `json:"number" jsonschema:"the pull request number"`
	ExpectedHead string           `json:"expectedHead" jsonschema:"the full lowercase commit SHA to review"`
	RequestID    string           `json:"requestId" jsonschema:"an opaque correlation ID, up to 128 URL-safe characters including colon"`
}

type recoveryResult struct {
	HeadSHA string `json:"headSha"`
	Outcome string `json:"outcome"`
}

const (
	recoveryQueued     = "queued"
	recoveryRequested  = "already_requested"
	recoveryIneligible = "ineligible"
	recoveryHeadMoved  = "head_changed"
	recoveryBusy       = "busy"
)

type recoveryConfigKey struct{}

// RecoveryHandler serves only the recovery tool, on a dedicated TLS listener.
func (s *Server) RecoveryHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "kritika-recovery", Version: s.version}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "recover_review", Description: "Request one recovery review for the exact head of an eligible Forgejo pull request.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true},
	}, s.recoverReviewTool)
	transport := s.mcpTransport(srv)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.TLS == nil || r.URL.Path != s.basePath+recoveryPath {
			http.NotFound(w, r)
			return
		}
		file := s.current.Get()
		if s.recovery == nil || file.Auth.ReviewRecovery == nil {
			http.NotFound(w, r)
			return
		}
		if !file.Auth.ReviewRecovery.Authenticates(r.Header.Get("Authorization")) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kritika-recovery"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		transport.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), recoveryConfigKey{}, file)))
	})
	return s.accessLog(s.recoverer(securityHeaders(h)))
}

func (s *Server) recoverReviewTool(
	ctx context.Context, _ *mcp.CallToolRequest, a recoveryArgs,
) (*mcp.CallToolResult, recoveryResult, error) {
	file, _ := ctx.Value(recoveryConfigKey{}).(*configfile.File)
	if file == nil || !file.Auth.ReviewRecovery.AllowsRepository(a.Forge, a.Repository) {
		return nil, recoveryResult{}, errors.New("repository is outside review recovery scope")
	}
	if a.Number <= 0 || !recoveryHead.MatchString(a.ExpectedHead) || !recoveryRequestID.MatchString(a.RequestID) {
		return nil, recoveryResult{}, errors.New("provide a positive number, full lowercase expectedHead SHA and opaque requestId")
	}
	// This is independent of the MCP protocol's handling of client disconnects.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if request, ok := ctx.Value(requestKey{}).(context.Context); ok {
		defer context.AfterFunc(request, cancel)()
	}
	out, err := s.recoverReview(ctx, file, a)
	if err != nil {
		s.logger.ErrorContext(ctx, "webapi: review recovery failed", "error", err)
		return nil, recoveryResult{}, errors.New("review recovery unavailable")
	}
	return nil, out, nil
}

func (s *Server) recoverReview(ctx context.Context, file *configfile.File, a recoveryArgs) (recoveryResult, error) {
	out := recoveryResult{HeadSHA: a.ExpectedHead, Outcome: recoveryIneligible}
	owner, _, _ := strings.Cut(a.Repository, "/")
	account, ok := file.Account(a.Forge, owner)
	if !ok {
		return out, nil
	}
	var repo store.RepoRow
	err := s.store.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
		var err error
		repo, err = store.FindRepo(ctx, tx, a.Repository)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil || !repo.Enabled || !file.Runs(account, repo.RepoTraits) {
		return out, err
	}
	conn := file.ConnectionFor(account)
	if conn == nil {
		return out, nil
	}
	client, err := s.recovery.Forges.For(ctx, conn, repo.FullName)
	if err != nil {
		return out, fmt.Errorf("webapi: recovery forge: %w", err)
	}
	owner, name, _ := strings.Cut(repo.FullName, "/")
	live, err := client.PullRequest(ctx, owner, name, int(a.Number))
	if errors.Is(err, forge.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("webapi: read live recovery pull request: %w", err)
	}
	if !live.CanRecover(int(a.Number), file.Auth.ReviewRecovery) || !recoveryHead.MatchString(live.HeadSHA) {
		return out, nil
	}
	if live.HeadSHA != a.ExpectedHead {
		return recoveryResult{HeadSHA: live.HeadSHA, Outcome: recoveryHeadMoved}, nil
	}
	if skip, _, err := file.Settings(account).Filters.Skips(live.FilterVars(jobs.TriggerSynchronize), nil); err != nil || skip {
		return out, err
	}
	err = s.store.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
		var err error
		out.Outcome, err = s.queueRecovery(ctx, tx, file, account, repo, a)
		return err
	})
	return out, err
}

func (s *Server) queueRecovery(
	ctx context.Context, tx pgx.Tx, file *configfile.File, account *configfile.Account, repo store.RepoRow, a recoveryArgs,
) (string, error) {
	// Recheck the repository after the live forge read.
	repo, err := store.FindRepo(ctx, tx, repo.FullName)
	if errors.Is(err, store.ErrNotFound) {
		return recoveryIneligible, nil
	}
	if err != nil || !repo.Enabled || !file.Runs(account, repo.RepoTraits) {
		return recoveryIneligible, err
	}
	n := int(a.Number)
	p, err := store.LockRecoveryPull(ctx, tx, repo.ID, n)
	if errors.Is(err, store.ErrNotFound) {
		return recoveryIneligible, nil
	}
	if err != nil || p.State != "open" || p.Merged || p.Draft || p.Fork || p.Paused ||
		p.BaseRef != file.Auth.ReviewRecovery.BaseRef || !strings.EqualFold(p.Author, file.Auth.ReviewRecovery.Author) {
		return recoveryIneligible, err
	}
	if p.HeadSHA != a.ExpectedHead {
		return recoveryBusy, nil // Ingestion has not settled on the live head.
	}
	if err := jobs.LockRerun(ctx, tx, account.ID(), repo.ID, n); err != nil {
		return "", err
	}
	// Check the queue before evidence: a job finishing between reads has
	// already recorded its result by the time the evidence is read.
	queued, err := jobs.PullQueued(ctx, tx, account.ID(), repo.ID, n)
	if err != nil {
		return "", err
	}
	running, err := store.OtherReviewRunning(ctx, tx, p.ID, "")
	if err != nil {
		return "", err
	}
	e, err := store.ReadRecoveryEvidence(ctx, tx, p.ID, a.ExpectedHead, 0)
	switch {
	case err != nil:
		return "", err
	case e.Requested:
		return recoveryRequested, nil
	case queued || running:
		return recoveryBusy, nil
	case !e.Recoverable():
		return recoveryIneligible, nil
	}
	recorded, err := store.RecordReviewRecovery(ctx, tx, p.ID, a.ExpectedHead, a.RequestID)
	if err != nil {
		return "", err
	}
	if !recorded {
		return recoveryRequested, nil
	}
	if err := jobs.EnqueueRecovery(ctx, tx, s.recovery.Queue, account.ID(), repo.ID, n, a.ExpectedHead); err != nil {
		return "", err
	}
	return recoveryQueued, nil
}
