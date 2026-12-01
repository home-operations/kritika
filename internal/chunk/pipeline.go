package chunk

import (
	"context"
	"math"
	"runtime"
	"runtime/debug"
	"sync"

	"github.com/home-operations/kritika/internal/tuning"
)

// ParseJob is one item fed into ParseOrdered. When SkipParse is true,
// ParseOrdered skips tree-sitter parsing and forwards Meta straight to the
// consumer in emission order with a nil File.
type ParseJob[T any] struct {
	Path      string
	Src       []byte
	Meta      T
	SkipParse bool
}

// ParseResult is the ordered output of ParseOrdered for one ParseJob.
// For parsed jobs, File has already had Close called so its parse tree is
// returned to the arena pool as soon as the worker finishes; File's
// declarations, source bytes, line offsets, and lead continuations stay intact.
type ParseResult[T any] struct {
	File *File
	Meta T
}

// ParseWorkers returns how many goroutines ParseOrdered uses when its caller
// passes workers <= 0: tuning's Chunk.ParseWorkers when positive, or
// GOMAXPROCS capped to the process memory limit divided by
// Chunk.ParseMemoryBudget, with at least 1.
func ParseWorkers() int {
	t := tuning.Get().Chunk
	return resolveParseWorkers(t.ParseWorkers, runtime.GOMAXPROCS(0), debug.SetMemoryLimit(-1), int64(t.ParseMemoryBudget))
}

func resolveParseWorkers(configured, maxProcs int, memLimit, parseBudget int64) int {
	if configured > 0 {
		return configured
	}
	n := max(maxProcs, 1)
	if memLimit > 0 && memLimit < math.MaxInt64 && parseBudget > 0 {
		if byMem := max(int64(1), memLimit/parseBudget); int64(n) > byMem {
			n = int(byMem)
		}
	}
	return n
}

// ParseOrdered runs produce sequentially, parses non-skipped jobs in parallel
// across workers (each owning a Parser with limits), runs work (if non-nil) on
// each parsed File in the worker before immediately closing its parse tree,
// and passes results to consume strictly in emission order.
//
// Closing the parse tree inside the worker returns tree-sitter's arena to its
// pool right away instead of pinning arenas inside the reorder buffer.
//
// When workers <= 0, ParseWorkers chooses the worker count. When workers
// resolves to 1, everything runs synchronously on the caller's goroutine.
func ParseOrdered[T any](
	ctx context.Context,
	limits Limits,
	workers int,
	produce func(ctx context.Context, emit func(ParseJob[T]) error) error,
	work func(*File, *T),
	consume func(ParseResult[T]) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if workers <= 0 {
		workers = ParseWorkers()
	}
	if workers == 1 {
		return parseSequential(ctx, limits, produce, work, consume)
	}
	return parseParallel(ctx, limits, workers, produce, work, consume)
}

func parseSequential[T any](
	ctx context.Context,
	limits Limits,
	produce func(ctx context.Context, emit func(ParseJob[T]) error) error,
	work func(*File, *T),
	consume func(ParseResult[T]) error,
) error {
	p := &Parser{Limits: limits}
	err := produce(ctx, func(job ParseJob[T]) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var pf *File
		if !job.SkipParse {
			pf = p.Parse(job.Path, job.Src)
			if work != nil {
				work(pf, &job.Meta)
			}
			pf.Close()
		}
		return consume(ParseResult[T]{File: pf, Meta: job.Meta})
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}

type indexedJob[T any] struct {
	seq uint64
	job ParseJob[T]
}

type indexedResult[T any] struct {
	seq  uint64
	file *File
	meta T
}

func parseParallel[T any](
	ctx context.Context,
	limits Limits,
	workers int,
	produce func(ctx context.Context, emit func(ParseJob[T]) error) error,
	work func(*File, *T),
	consume func(ParseResult[T]) error,
) error {
	// Bound in-flight items to 2x workers so a slow file at the head of the
	// reorder buffer cannot grow memory unboundedly. Sizing jobs and results
	// to the same bound guarantees sends never block once a token is held.
	inFlight := 2 * workers
	tokens := make(chan struct{}, inFlight)
	jobs := make(chan indexedJob[T], inFlight)
	results := make(chan indexedResult[T], inFlight)

	pctx, cancel := context.WithCancel(ctx)
	var prodWG sync.WaitGroup
	defer func() {
		cancel()
		prodWG.Wait()
	}()

	var workersWG sync.WaitGroup
	for range workers {
		workersWG.Go(func() {
			p := &Parser{Limits: limits}
			for j := range jobs {
				if pctx.Err() != nil {
					return
				}
				pf := p.Parse(j.job.Path, j.job.Src)
				if pctx.Err() != nil {
					pf.Close()
					return
				}
				if work != nil {
					work(pf, &j.job.Meta)
				}
				pf.Close()
				results <- indexedResult[T]{seq: j.seq, file: pf, meta: j.job.Meta}
			}
		})
	}

	var prodErr error
	prodWG.Go(func() {
		defer func() {
			close(jobs)
			workersWG.Wait()
			close(results)
		}()
		var seq uint64
		prodErr = produce(pctx, func(job ParseJob[T]) error {
			select {
			case tokens <- struct{}{}:
			case <-pctx.Done():
				return pctx.Err()
			}
			if pctx.Err() != nil {
				<-tokens
				return pctx.Err()
			}
			s := seq
			seq++
			if job.SkipParse {
				results <- indexedResult[T]{seq: s, meta: job.Meta}
			} else {
				jobs <- indexedJob[T]{seq: s, job: job}
			}
			return nil
		})
		if prodErr != nil {
			cancel()
		}
	})

	var consErr error
	pending := make(map[uint64]indexedResult[T], inFlight)
	var next uint64
	for r := range results {
		if consErr != nil || pctx.Err() != nil {
			continue
		}
		pending[r.seq] = r
		for pctx.Err() == nil {
			cur, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			next++
			err := consume(ParseResult[T]{File: cur.file, Meta: cur.meta})
			<-tokens
			if err != nil {
				consErr = err
				cancel()
				break
			}
		}
	}

	prodWG.Wait()
	if consErr != nil {
		return consErr
	}
	if prodErr != nil {
		return prodErr
	}
	return ctx.Err()
}
