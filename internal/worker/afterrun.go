package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/runspec"
	"github.com/home-operations/kritika/internal/store"
)

// prepared is what afterRun hands the publish phase. It holds the patch id
// and the configuration, with the repository's .kritika.yaml applied and its
// templates read. It also holds the notes that the summary states and whether
// the review builds on the last completed one. Finally, it holds the ids of
// the rules that the agent was given, and, where the repository has kritika
// approve, the paths of the change that changedOwn gives.
type prepared struct {
	patchID    string
	eff        Effective
	templates  review.Templates
	notes      []string
	scope      review.Scope
	ruleIDs    []string
	ownChanged []string
}

// afterRun makes sure again that the head did not move, under the account
// transaction, and reads the context pack. The runner decided whether the
// review is skipped and what it builds on, and read the merge-base repository
// files. A skipped review ends with a success status that says why. notes are
// the worker's own notes on the repository's file. When the review goes on to
// publishing, afterRun returns a patch id. Otherwise it returns "" plus the
// terminal status that it recorded.
func (w *Review) afterRun(
	ctx context.Context, job *river.Job[jobs.ReviewArgs], account *configfile.Account, pr *pullRequest, eff Effective, notes []string,
	client forge.Client, reviewID, runID string, prior priorReview, judged json.RawMessage, logger *slog.Logger,
) (prepared, store.ReviewStatus, error) {
	args := job.Args
	pack, decision, err := w.recordPreparation(ctx, job, pr.id, reviewID, runID, prior.id, judged, eff.Confidence)
	if err != nil {
		return prepared{}, "", err
	}
	if decision.end.Status == store.ReviewSuperseded {
		logger.Info("review superseded", "patch_id", review.ShortSHA(pack.PatchID))
		return prepared{}, decision.end.Status, decision.jobError()
	}
	if decision.end.Status == store.ReviewCanceled {
		// A review that a newer one replaced leaves the head's status to that
		// one. A cancel that someone asked for reports itself.
		if decision.description == "" {
			logger.Info("review canceled before preparation: a newer review replaced it")
			return prepared{}, decision.end.Status, nil
		}
		sctx, cancel := detach(ctx)
		defer cancel()
		w.reportEnd(sctx, afterRunEnded(args, pr, reviewID, client, logger), decision.description)
		return prepared{}, decision.end.Status, nil
	}
	for stage, n := range pack.StageCounts {
		w.Metrics.ContextChunks(account.Key(), stage, n)
	}
	if decision.end.Status == store.ReviewSkipped {
		logger.Info("review skipped", "reason", pack.SkipReason, "patch_id", review.ShortSHA(pack.PatchID))
		// The skip is committed, and its job with it when the filter decided
		// it: reporting it must survive a job ending now, and a review of
		// the head someone asks for meanwhile owns the head from its start.
		sctx, cancel := detach(ctx)
		defer cancel()
		state, desc := skipVerdict(pack.carried, eff.Confidence.Gate, skipDescription(pack.SkipReason, pack.SkipDetail))
		w.ownedWrite(sctx, afterRunEnded(args, pr, reviewID, client, logger), func(ctx context.Context) error {
			owner, repo := pr.ownerRepo()
			// Under the lock, the fixes as they stand decide whether the
			// status can pass (heldForFixes).
			held, err := w.headHeld(ctx, args.AccountID, pr.repositoryID, args.HeadSHA)
			if err != nil {
				return err
			}
			state, desc := heldForFixes(held, state, desc)
			if err := client.SetStatus(ctx, owner, repo, args.HeadSHA, state, "kritika: "+desc); err != nil {
				logger.Warn("commit status not set", "error", err)
			}
			if eff.Review.Approve && args.Trigger != jobs.TriggerRecovery {
				scope := judgeApproval(ctx, w.Store, args.AccountID, pr.id, args.Trigger, eff.Review, logger)
				own, err := w.ownChanged(ctx, args.AccountID, runID, eff.Settings)
				if err != nil {
					logger.Warn("approval left as it stands", "error", err)
					return nil
				}
				if current, err := w.carriedHead(ctx, args.AccountID, pr); err != nil || !current {
					logger.Warn("approval left as it stands", "head_current", current, "error", err)
					return nil
				}
				carryApproval(ctx, logger, scope, client, pr, eff.Settings, pack.carried, pack.open, own)
			}
			return nil
		})
		if decision.disposition == reviewSnooze {
			logger.Info("labels moved while the runner judged the filter; the review is judged again")
		}
		return prepared{}, decision.end.Status, decision.jobError()
	}
	var own []string
	if eff.Review.Approve {
		if own, err = w.ownChanged(ctx, args.AccountID, runID, eff.Settings); err != nil {
			return prepared{}, "", err
		}
	}
	logger.Info("review prepared", "patch_id", review.ShortSHA(pack.PatchID), "scope", pack.Scope, "scope_reason", pack.ScopeReason)
	return prepared{
		patchID: pack.PatchID, eff: eff, templates: eff.templates(pack.Files), notes: append(slices.Clone(notes), pack.Notes...),
		scope: pack.Scope, ruleIDs: pack.RuleIDs, ownChanged: own,
	}, decision.end.Status, nil
}

// ownChanged is what the context pack of runner run runID changes of the
// paths that steer kritika's reviews (see changedOwn).
func (w *Review) ownChanged(ctx context.Context, accountID, runID string, settings configfile.Settings) ([]string, error) {
	var changed []string
	err := w.Store.WithAccount(ctx, accountID, func(tx pgx.Tx) error {
		var err error
		changed, err = store.ContextPackPaths(ctx, tx, runID)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("worker: read the context pack's paths: %w", err)
	}
	return changedOwn(settings, changed), nil
}

// afterRunEnded is the review afterRun ends, as ownedWrite takes it.
func afterRunEnded(args jobs.ReviewArgs, pr *pullRequest, reviewID string, client forge.Client, logger *slog.Logger) endedReview {
	owner, repo := pr.ownerRepo()
	return endedReview{
		accountID: args.AccountID, reviewID: reviewID, prID: pr.id, headSHA: args.HeadSHA,
		owner: owner, repo: repo, client: client, logger: logger,
	}
}

type preparationRecord struct {
	store.ContextPackRecord
	carried *review.Confidence
	open    review.Counts
}

// recordPreparation gathers the facts for one outcome decision and persists
// it atomically. A filtered skip is final only when both of these hold:
// labels remain unchanged under the row lock shared with ingest, and the
// River job completes in the same transaction. Changed labels leave the job
// unfinished for a snooze.
func (w *Review) recordPreparation(
	ctx context.Context, job *river.Job[jobs.ReviewArgs], prID, reviewID, runID, priorID string, judged json.RawMessage,
	confidence configfile.Confidence,
) (pack preparationRecord, decision reviewDecision, err error) {
	err = w.Store.WithAccount(ctx, job.Args.AccountID, func(tx pgx.Tx) error {
		head, labels, err := store.LockPullRequestPreparation(ctx, tx, prID)
		if err != nil {
			return fmt.Errorf("worker: read preparation head and labels: %w", err)
		}
		status, canceled, replaced, err := store.LockReviewPreparation(ctx, tx, reviewID)
		if err != nil {
			return err
		}
		if replaced {
			decision = reviewDecision{end: store.ReviewEnd{Status: store.ReviewCanceled, OnlyUnfinished: true}, disposition: reviewFinish}
			return nil
		}
		if status != store.ReviewRunning {
			return fmt.Errorf("worker: review is %s before preparation", status)
		}
		if canceled {
			decision = decideInterruptedReview(river.ErrJobCancelledRemotely, nil)
			_, err = store.EndReview(ctx, tx, reviewID, decision.end)
			return err
		}
		superseded := head != job.Args.HeadSHA
		if !superseded {
			pack.ContextPackRecord, err = store.ReadContextPack(ctx, tx, runID)
			if err != nil {
				return fmt.Errorf("worker: read preparation context pack: %w", err)
			}
		}
		filtered := pack.SkipReason == string(repoconfig.SkipFiltered)
		decision = decidePreparedReview(superseded, pack.SkipReason, filtered && !bytes.Equal(labels, judged))
		if decision.disposition == reviewContinue {
			return store.MarkReviewPrepared(ctx, tx, reviewID, pack.PatchID, pack.Scope, pack.ScopeReason, priorID)
		}
		if pack.SkipReason == runspec.SkipUnchangedPatch {
			pack.carried, pack.open, _, err = carriedConfidence(ctx, tx, prID, reviewID, confidence)
			if err != nil {
				return err
			}
		}
		decision.end.PatchID = pack.PatchID
		if _, err := store.EndReview(ctx, tx, reviewID, decision.end); err != nil {
			return err
		}
		if filtered && decision.disposition == reviewFinish {
			return completeJob(ctx, tx, job)
		}
		return nil
	})
	return pack, decision, err
}
