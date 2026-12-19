package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/tuning"
)

// resumePublication runs before admission. A saved runner answer can still
// need merge and confidence calls. A finalized answer only needs delivery.
func (w *publicationWorker) resumePublication(ctx context.Context, job *river.Job[jobs.ReviewArgs], file *configfile.File,
	logger *slog.Logger,
) (resumed bool, err error) {
	pickedUp := time.Now()
	var saved store.Publication
	err = w.Store.WithAccount(ctx, job.Args.AccountID, func(tx pgx.Tx) error {
		var err error
		saved, err = store.ReadPublication(ctx, tx, job.ID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || saved.Status != store.ReviewPrepared || saved.JobID != job.ID {
		return true, err
	}
	// Whatever ends the review here, a cancellation or a failure before the
	// checkpoint is restored among them, times it from its first job's pickup.
	p := &publishPhase{w: w, file: file, reviewID: saved.ReviewID, jobID: job.ID, logger: logger,
		started: startedAt(saved.Payload, pickedUp),
		pr: &pullRequest{id: saved.PullRequestID, repositoryID: saved.RepositoryID, repository: saved.Repository,
			number: saved.Number, headSHA: saved.HeadSHA, authorIsBot: saved.AuthorIsBot, closed: saved.Closed,
			headRef: saved.HeadRef, fork: saved.Fork, applied: saved.Applied}}
	if job.Kind == jobs.QueuePrepare {
		p.handoff = func(ctx context.Context, tx pgx.Tx) error {
			return p.advance(ctx, tx, job, jobs.PublishArgs{ReviewArgs: job.Args, ReviewID: saved.ReviewID})
		}
	}
	handled, handedOff := false, false
	defer func() {
		if !handled && err != nil {
			decision := decidePublication(context.Cause(ctx), "", err, true, job.Attempt >= job.MaxAttempts)
			switch decision.disposition {
			case reviewInterrupted, reviewPublicationFailed:
				err = w.finishPublication(ctx, job.Args.AccountID, p, decision)
			}
		}
		// The pull request keeps its eyes while the next stage owns the review.
		if p.client != nil && !handedOff {
			w.settlePublication(ctx, job.Args.AccountID, p)
		}
	}()
	p.account, err = w.account(file, job.Args.AccountID)
	if err != nil {
		return true, err
	}
	client, err := w.client(ctx, file, p.account, p.pr.repository)
	if err != nil {
		return true, err
	}
	p.client = client
	if p.pr.closed != "" {
		p.client = statusless{client}
	}
	if saved.CancelRequested {
		handled = true
		return true, w.cancelPublication(ctx, job, p)
	}
	// The forge is asked whether the pull request is still open before
	// anything is delivered: the approval reads the row. Whether the
	// review began on an open pull request, which is what decides the
	// status, the checkpoint knows, below.
	if job.Args.Trigger != jobs.TriggerRecovery {
		if _, err := w.refreshPullRequest(ctx, client, job.Args.AccountID, p.pr, logger); err != nil {
			return true, err
		}
	}
	answer, err := p.restore(saved.Payload)
	if err != nil {
		return true, river.JobCancel(err)
	}
	// The checkpoint knows whether the review began on an open pull request,
	// which is what set its pending status. A close since then, even one that
	// the row's timestamps put before the review, leaves the outcome to
	// replace it.
	p.client = client
	if p.pr.closed != "" {
		p.client = statusless{client}
	}
	p.logger = logger.With("account", p.account.Key(), "attempt", job.Attempt)
	p.logger.Info("resuming review publication", "review", saved.ReviewID, "run", p.runID, "job", job.ID, "stage", job.Kind,
		"queue_wait", max(0, pickedUp.Sub(job.ScheduledAt)), "since_enqueued", max(0, pickedUp.Sub(job.CreatedAt)))
	var status store.ReviewStatus
	var deliveryErr error
	if p.pending != nil {
		if job.Kind == jobs.QueuePublish {
			return true, river.JobCancel(errors.New("worker: publication answer is not finalized"))
		}
		status, deliveryErr = p.run(ctx)
	} else {
		status, deliveryErr = p.deliver(ctx, answer)
	}
	handled = true
	if deliveryErr == nil && status == store.ReviewPrepared && p.handoff != nil {
		handedOff = true
		return true, nil
	}
	return true, w.publicationEnded(ctx, job, p, status, deliveryErr)
}

// startedAt is when the review a checkpoint belongs to was picked up, or
// fallback when there is no checkpoint to read.
func startedAt(payload json.RawMessage, fallback time.Time) time.Time {
	var s struct{ Started time.Time }
	if json.Unmarshal(payload, &s) != nil {
		return fallback
	}
	return s.Started
}

func (w *publicationWorker) settlePublication(ctx context.Context, accountID string, p *publishPhase) {
	mctx, cancel := detach(ctx)
	defer cancel()
	owner, repo := p.pr.ownerRepo()
	marks := pullMarks(p.client, owner, repo, p.pr.number, p.logger)
	if !w.otherReviewRunning(mctx, p.logger, accountID, p.pr.id, p.reviewID) {
		marks.remove(mctx, forge.ReactionEyes)
	}
	marks.settle(mctx, w.reviewOutcome(mctx, p.logger, accountID, p.reviewID, nil, false))
}

func (w *publicationWorker) finishPublication(
	ctx context.Context, accountID string, p *publishPhase, decision reviewDecision,
) error {
	fctx, cancel := detach(ctx)
	defer cancel()
	ended, err := w.endReview(fctx, accountID, p.reviewID, decision.end)
	if err != nil {
		return err
	}
	if !ended {
		return decision.jobError()
	}
	level := slog.LevelInfo
	if decision.disposition == reviewPublicationFailed {
		level = slog.LevelError
	}
	p.logger.Log(fctx, level, "publication "+string(decision.end.Status), "review", p.reviewID, "error", decision.end.Error)
	if p.client != nil {
		w.reportEnd(fctx, p.ended(), decision.description)
	} else {
		p.logger.Warn("publication status and reactions not set: forge client unavailable")
	}
	if p.account != nil {
		w.Metrics.Review(p.account.Key(), string(decision.end.Status), time.Since(p.started))
	}
	return decision.jobError()
}

func (w *publicationWorker) cancelPublication(ctx context.Context, job *river.Job[jobs.ReviewArgs], p *publishPhase) error {
	cctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	cancel(river.ErrJobCancelledRemotely)
	return w.publicationEnded(cctx, job, p, store.ReviewCanceled, river.ErrJobCancelledRemotely)
}

// publicationEnded leaves retryable delivery failures prepared. The job's
// final attempt and explicit cancellation still produce terminal reviews.
func (w *publicationWorker) publicationEnded(ctx context.Context, job *river.Job[jobs.ReviewArgs], p *publishPhase,
	status store.ReviewStatus, err error,
) error {
	decision := decidePublication(context.Cause(ctx), status, err, true, job.Attempt >= job.MaxAttempts)
	if err == nil {
		if status != "" {
			w.Metrics.Review(p.account.Key(), string(status), time.Since(p.started))
			p.logger.Info("review ended", "status", status)
		}
		return nil
	}
	if decision.disposition == reviewInterrupted {
		return w.finishPublication(ctx, job.Args.AccountID, p, decision)
	}
	// Cancellation is durable before its notification can arrive. Prepared jobs
	// remain retryable so a request racing this read is handled on their retry.
	fctx, cancel := detach(ctx)
	defer cancel()
	var saved store.Publication
	readErr := w.Store.WithAccount(fctx, p.account.ID(), func(tx pgx.Tx) error {
		var err error
		saved, err = store.ReadPublication(fctx, tx, p.jobID)
		return err
	})
	if readErr == nil && saved.CancelRequested {
		return w.cancelPublication(ctx, job, p)
	}
	if decision.disposition == reviewPublicationFailed {
		return w.finishPublication(ctx, p.account.ID(), p, decision)
	}
	p.logger.Warn("publication will be retried", "review", p.reviewID, "error", err)
	return errors.Join(decision.jobError(), readErr)
}

// preparationCurrent makes sure that no durable cancellation exists, even
// when River's context already carries a shutdown cause and cannot receive a
// later cancellation. It also makes sure that no newer head or review
// overtook the review meanwhile.
func (p *publishPhase) preparationCurrent(ctx context.Context) error {
	err := p.w.Store.WithAccount(ctx, p.account.ID(), func(tx pgx.Tx) error {
		saved, err := store.ReadPublication(ctx, tx, p.jobID)
		if err != nil {
			return err
		}
		if saved.CancelRequested {
			return river.ErrJobCancelledRemotely
		}
		current, err := store.PublicationCurrent(ctx, tx, p.reviewID)
		if err != nil || current {
			return err
		}
		replaced, err := store.ReviewReplaced(ctx, tx, p.reviewID)
		if err != nil {
			return err
		}
		if replaced {
			return errReplaced
		}
		return errSuperseded
	})
	if err != nil {
		return err
	}
	return p.recoveryCurrent(ctx)
}

func (p *publishPhase) deliver(job context.Context, answer *publicationAnswer) (store.ReviewStatus, error) {
	defer p.timeStage("deliver")()
	if cause := context.Cause(job); errors.Is(cause, errJobFenced) {
		return store.ReviewSuperseded, cause
	}
	lockCtx, cancel := context.WithTimeout(context.WithoutCancel(job), 2*tuning.Get().Worker.DetachTimeout)
	defer cancel()
	var status store.ReviewStatus
	err := p.w.Store.WithPublicationLock(lockCtx, p.pr.id, func(ctx context.Context) error {
		var err error
		status, err = p.deliverLocked(ctx, answer)
		return err
	})
	return status, err
}

func (p *publishPhase) deliverLocked(lockCtx context.Context, answer *publicationAnswer) (store.ReviewStatus, error) {
	ctx, cancel := context.WithTimeout(lockCtx, tuning.Get().Worker.DetachTimeout)
	defer cancel()
	var saved store.Publication
	current := false
	err := p.w.Store.WithAccount(ctx, p.account.ID(), func(tx pgx.Tx) error {
		var err error
		saved, err = store.ReadPublication(ctx, tx, p.jobID)
		if err != nil || saved.Status != store.ReviewPrepared {
			return err
		}
		current, err = store.PublicationCurrent(ctx, tx, p.reviewID)
		return err
	})
	if err != nil || saved.Status != store.ReviewPrepared {
		return "", err
	}
	if saved.CancelRequested {
		return store.ReviewCanceled, river.ErrJobCancelledRemotely
	}
	if !current {
		ended, err := p.w.endReview(ctx, p.account.ID(), p.reviewID, store.ReviewEnd{
			Status: store.ReviewSuperseded, OnlyUnfinished: true,
		})
		if ended {
			return store.ReviewSuperseded, err
		}
		return "", err
	}
	res, unanchored := answer.Result, answer.Unanchored
	if reopened := p.recheckAnswered(ctx); len(reopened) > 0 {
		res.Findings = append(slices.Clone(res.Findings), reopened...)
		if c := p.confidence; c != nil {
			// The score rests on the risk before a path's floor, as
			// it was scored. The judge's concern and rejection only ever
			// took it lower, which the score already holds.
			counts := review.Result{Findings: slices.Concat(res.Findings, unanchored)}.Counts()
			c.Score = min(c.Score, review.Score(counts, cmp.Or(c.Rated, c.Risk), false, false))
		}
	}
	notes := slices.Clone(answer.Notes)
	pauseNote, err := p.autoReviewPauses(ctx)
	if err != nil {
		return "", err
	}
	if pauseNote != "" {
		notes = append(notes, pauseNote)
	}
	commentID, inline, err := p.writeBack(ctx, res, unanchored, answer.Model, append(notes, p.repoNotes...))
	if err == nil {
		err = p.recoveryCurrent(ctx)
	}
	if errors.Is(err, errSuperseded) {
		_, err := p.w.endReview(ctx, p.account.ID(), p.reviewID, store.ReviewEnd{
			Status: store.ReviewSuperseded, OnlyUnfinished: true,
		})
		return store.ReviewSuperseded, err
	}
	if err != nil {
		return "", err
	}
	// Delivery can consume its entire timeout after posting. Recording that
	// outcome has its own bound, while the publication lock is still held.
	fctx, finish := context.WithTimeout(lockCtx, tuning.Get().Worker.DetachTimeout)
	defer finish()
	completed, superseded := false, false
	persistDone := p.timeStage("persist")
	err = p.w.Store.WithAccount(fctx, p.account.ID(), func(tx pgx.Tx) error {
		if p.trigger == jobs.TriggerRecovery {
			// Ingestion can advance the stored head while forge calls run.
			// Do not count this review against the new head's pause budget.
			pull, err := store.LockRecoveryPull(fctx, tx, p.pr.repositoryID, p.pr.number)
			if err != nil {
				return err
			}
			if !pull.Current(p.pr.headSHA) {
				superseded = true
				_, err := store.EndReview(fctx, tx, p.reviewID, store.ReviewEnd{Status: store.ReviewSuperseded, OnlyUnfinished: true})
				return err
			}
		}
		var err error
		completed, err = store.CompletePublication(fctx, tx, store.ReviewResult{
			AccountID: p.account.ID(), ReviewID: p.reviewID, PullRequestID: p.pr.id,
			Result: review.Result{Summary: res.Summary, Findings: slices.Concat(res.Findings, unanchored)},
			Inline: inline, Model: answer.Model, CommentID: commentID, Confidence: p.confidence, Partial: p.unfinished > 0,
		}, p.trigger != jobs.TriggerManual, pauseNote != "")
		if err != nil || !completed {
			return err
		}
		// A review that is not published accepts no answer: one superseded
		// or canceled leaves its findings to the next. A dismissal recorded
		// since, by a maintainer or a concession, stands as it is.
		for _, d := range p.answered {
			if err := store.AddDismissal(fctx, tx, d); err != nil {
				return err
			}
		}
		return nil
	})
	persistDone()
	if superseded && err == nil {
		return store.ReviewSuperseded, nil
	}
	if err != nil || !completed {
		return "", err
	}
	p.resolveThreads(lockCtx, answeredThreads(p.prior.findings, p.answered), false)
	p.agentElapsed("agent_to_published")
	p.countFindings(answer.Result)
	if c := p.confidence; c != nil {
		p.w.Metrics.ConfidenceScored(p.account.Key(), c.Score, string(c.Risk))
	}
	if pauseNote != "" {
		p.logger.Info("automatic reviews paused")
	}
	return store.ReviewCompleted, nil
}
