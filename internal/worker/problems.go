package worker

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/store"
)

// recordProblems records what a forge refused review e, for the dashboard. The
// job of a review that ended can be over, so the write has a deadline of its
// own. It is best effort: a review never fails for want of it.
func (b *Base) recordProblems(ctx context.Context, e endedReview, problems ...store.Problem) {
	if len(problems) == 0 {
		return
	}
	dctx, cancel := detach(ctx)
	defer cancel()
	if err := b.Store.WithAccount(dctx, e.accountID, func(tx pgx.Tx) error {
		for _, p := range problems {
			p.PullRequestID, p.ReviewID = e.prID, e.reviewID
			if err := store.RecordProblem(dctx, tx, e.accountID, p); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		e.logger.Warn("problems not recorded", "problems", len(problems), "error", err)
	}
}

// statusNotSet logs that the commit status of review e could not be set, and
// records it.
func (b *Base) statusNotSet(ctx context.Context, e endedReview, err error) {
	const msg = "commit status not set"
	e.logger.Warn(msg, "error", err)
	b.recordProblems(ctx, e, newProblem(store.ProblemCommitStatus, msg, err))
}

func newProblem(kind store.ProblemKind, msg string, err error) store.Problem {
	return store.Problem{Kind: kind, Error: msg + ": " + err.Error()}
}

// problem logs that msg, with err and args, and keeps it for the end of the
// delivery to record. An attempt that is made again keeps none: the next one
// meets the same problems, or gets past them.
func (p *publishPhase) problem(kind store.ProblemKind, msg string, err error, args ...any) {
	p.logger.Warn(msg, append(args, "error", err)...)
	p.problems = append(p.problems, newProblem(kind, msg, err))
}
