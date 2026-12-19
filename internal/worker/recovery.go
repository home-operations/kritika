package worker

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/store"
)

// checkRecovery rechecks the limited grant and the live head. The normal
// worker also checks the stored head under its start and publication locks.
func (b *Base) checkRecovery(ctx context.Context, account *configfile.Account, client forge.Client, pr *pullRequest) error {
	file := b.Current.Get()
	grant := file.Auth.ReviewRecovery
	if !grant.AllowsRepository(account.Forge, pr.repository) {
		return errSuperseded
	}
	err := b.Store.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
		repo, err := store.FindRepo(ctx, tx, pr.repository)
		if err != nil {
			return err
		}
		if repo.ID != pr.repositoryID || !repo.Enabled || !file.Runs(account, repo.RepoTraits) {
			return errSuperseded
		}
		paused, err := store.PullRequestPaused(ctx, tx, pr.repositoryID, pr.number)
		if paused {
			return errSuperseded
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return errSuperseded
	}
	if err != nil {
		return err
	}
	owner, repo := pr.ownerRepo()
	live, err := client.PullRequest(ctx, owner, repo, pr.number)
	if errors.Is(err, forge.ErrNotFound) {
		return errSuperseded
	}
	if err != nil {
		return fmt.Errorf("worker: read live recovery head: %w", err)
	}
	if live.HeadSHA != pr.headSHA || !live.CanRecover(pr.number, grant) {
		return errSuperseded
	}
	return nil
}

func (p *publishPhase) recoveryCurrent(ctx context.Context) error {
	if p.trigger == jobs.TriggerRecovery {
		return p.w.checkRecovery(ctx, p.account, p.client, p.pr)
	}
	return nil
}

// recoveryCanStart rechecks evidence after a queue wait. A normal job admitted
// in the meantime takes precedence, and may already have completed the review.
func recoveryCanStart(ctx context.Context, tx pgx.Tx, args jobs.ReviewArgs, prID string, jobID int64) error {
	pull, err := store.LockRecoveryPull(ctx, tx, args.RepositoryID, args.Number)
	if err != nil {
		return err
	}
	if pull.ID != prID || !pull.Current(args.HeadSHA) {
		return store.ErrHeadMoved
	}
	busy, err := jobs.OtherPullQueued(ctx, tx, args.AccountID, args.RepositoryID, args.Number, jobID)
	if err != nil {
		return err
	}
	if busy {
		return store.ErrPublicationBusy
	}
	e, err := store.ReadRecoveryEvidence(ctx, tx, prID, args.HeadSHA, jobID)
	if err != nil {
		return err
	}
	if !e.Requested || !e.Recoverable() {
		return store.ErrHeadMoved
	}
	return nil
}
