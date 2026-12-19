package worker

import (
	"context"
	"errors"

	"golang.org/x/sync/errgroup"

	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
)

// The sticky summary must exist first. Inline delivery is best effort and
// cannot change the verdict, so these calls can share its write-back deadline.
func (p *publishPhase) postInlineAndStatus(ctx context.Context, inline []forge.InlineComment, findings int, held bool) ([]int64, error) {
	owner, repo := p.pr.ownerRepo()
	state, desc := p.verdict(findings)
	state, desc = heldForFixes(held, state, desc)
	var status errgroup.Group
	status.Go(func() error {
		defer p.timeStage("forge_status")()
		return p.client.SetStatus(ctx, owner, repo, p.pr.headSHA, state, "kritika: "+desc)
	})
	inlineDone := p.timeStage("forge_inline")
	ids, err := p.client.CreateReview(ctx, owner, repo, p.pr.number, p.pr.headSHA, inline)
	inlineDone()
	if err := status.Wait(); err != nil {
		p.logger.Warn("commit status not set", "error", err)
	}
	return ids, err
}

// resolveThreads resolves the threads of the findings this review found
// gone or settled as answered, so the forge agrees with the review. With
// onlyOwn, the forge client leaves a thread someone else wrote in open: an
// answered one has their reply, and resolves as the dismiss command resolves
// it. Best effort, like the inline review. It returns the ids of the threads
// it resolved.
func (p *publishPhase) resolveThreads(ctx context.Context, ids []int64, onlyOwn bool) map[int64]bool {
	resolved := make(map[int64]bool, len(ids))
	if len(ids) == 0 || p.trigger == jobs.TriggerRecovery {
		return resolved
	}
	defer p.timeStage("forge_resolve_threads")()
	owner, repo := p.pr.ownerRepo()
	for _, id := range ids {
		ok, err := p.client.ResolveThread(ctx, owner, repo, p.pr.number, id, onlyOwn)
		switch {
		case errors.Is(err, forge.ErrUnsupported):
			return resolved
		case err != nil:
			p.logger.Warn("finding's thread not resolved", "comment", id, "error", err)
		case ok:
			p.logger.Info("finding's thread resolved", "comment", id)
			resolved[id] = true
		}
	}
	return resolved
}
