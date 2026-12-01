package chunk

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveParseWorkers(t *testing.T) {
	tests := []struct {
		name     string
		maxProcs int
		want     int
	}{
		{name: "zero procs clamps to 1", maxProcs: 0, want: 1},
		{name: "negative procs clamps to 1", maxProcs: -2, want: 1},
		{name: "single core", maxProcs: 1, want: 1},
		{name: "two cores", maxProcs: 2, want: 2},
		{name: "four cores", maxProcs: 4, want: 4},
		{name: "many cores capped at 4", maxProcs: 24, want: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveParseWorkers(tt.maxProcs); got != tt.want {
				t.Fatalf("resolveParseWorkers(%d) = %d, want %d", tt.maxProcs, got, tt.want)
			}
		})
	}
}

func TestParseWorkersRespectsGOMAXPROCS(t *testing.T) {
	prev := runtime.GOMAXPROCS(2)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	if got := ParseWorkers(); got != 2 {
		t.Fatalf("ParseWorkers() at GOMAXPROCS=2 = %d, want 2", got)
	}
	runtime.GOMAXPROCS(12)
	if got := ParseWorkers(); got != defaultParseWorkers {
		t.Fatalf("ParseWorkers() at GOMAXPROCS=12 = %d, want %d", got, defaultParseWorkers)
	}
}

func TestParseOrderedOrderWorkAndSkip(t *testing.T) {
	type item struct {
		idx int
		ids []string
	}
	fixtures := []struct {
		path string
		src  string
		skip bool
	}{
		{path: "a.go", src: "package p\n\nfunc Alpha() { callA() }\n"},
		{path: "skip.txt", skip: true},
		{path: "b.py", src: "def beta():\n    return call_b()\n"},
		{path: "c.ts", src: "export function gamma(): number { return callC(); }\n"},
		{path: "skip2.yaml", skip: true},
		{path: "d.go", src: "package p\n\ntype Delta struct{ X int }\nfunc (Delta) Run() {}\n"},
	}
	type record struct {
		idx      int
		path     string
		language string
		decls    []Decl
		ids      []string
		afterIDs []string
	}
	run := func(t *testing.T, workers int) []record {
		t.Helper()
		var out []record
		err := ParseOrdered(t.Context(), Limits{}, workers,
			func(_ context.Context, emit func(ParseJob[item]) error) error {
				for i := range 36 {
					fx := fixtures[i%len(fixtures)]
					if fx.skip {
						if err := emit(ParseJob[item]{SkipParse: true, Meta: item{idx: i}}); err != nil {
							return err
						}
						continue
					}
					if err := emit(ParseJob[item]{Path: fx.path, Src: []byte(fx.src), Meta: item{idx: i}}); err != nil {
						return err
					}
				}
				return nil
			},
			func(pf *File, m *item) {
				// Tree is open inside work so Identifiers finds identifiers.
				m.ids = pf.Identifiers([]int{1, 2, 3, 4})
			},
			func(res ParseResult[item]) error {
				rec := record{idx: res.Meta.idx, ids: res.Meta.ids}
				if res.File != nil {
					rec.path = res.File.Path
					rec.language = res.File.Language
					rec.decls = res.File.Decls
					// Tree was closed in the worker, so Identifiers finds none.
					rec.afterIDs = res.File.Identifiers([]int{1, 2, 3, 4})
				}
				out = append(out, rec)
				return nil
			},
		)
		if err != nil {
			t.Fatalf("workers=%d: %v", workers, err)
		}
		return out
	}

	want := run(t, 1)
	got := run(t, 4)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parallel output differs from sequential:\ngot  %+v\nwant %+v", got, want)
	}
	for i, rec := range got {
		if rec.idx != i {
			t.Fatalf("record %d has idx %d, want in order", i, rec.idx)
		}
		if len(rec.afterIDs) != 0 {
			t.Fatalf("record %d still had open tree in consume: %v", i, rec.afterIDs)
		}
	}
}

func TestParseOrderedBoundsInFlight(t *testing.T) {
	const workers = 4
	limit := maxInFlight(workers)
	total := limit + 40
	gate := make(chan struct{})
	started := make(chan struct{})
	var emitted atomic.Int32
	src := []byte("package p\n\nfunc F() {}\n")

	errCh := make(chan error, 1)
	go func() {
		errCh <- ParseOrdered(t.Context(), Limits{}, workers,
			func(_ context.Context, emit func(ParseJob[int]) error) error {
				for i := range total {
					if err := emit(ParseJob[int]{Path: fmt.Sprintf("f%03d.go", i), Src: src, Meta: i}); err != nil {
						return err
					}
					emitted.Add(1)
				}
				return nil
			},
			func(_ *File, idx *int) {
				if *idx == 0 {
					close(started)
					<-gate
				}
			},
			func(res ParseResult[int]) error {
				return nil
			},
		)
	}()

	<-started
	// Give producer and other workers time to fill the window while item 0 is stalled.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) && int(emitted.Load()) < limit {
		time.Sleep(5 * time.Millisecond)
	}
	if n := int(emitted.Load()); n > limit {
		close(gate)
		t.Fatalf("producer emitted %d items while item 0 stalled, want at most %d", n, limit)
	}
	close(gate)
	if err := <-errCh; err != nil {
		t.Fatalf("ParseOrdered: %v", err)
	}
	if n := int(emitted.Load()); n != total {
		t.Fatalf("emitted %d items, want %d", n, total)
	}
}

func TestParseOrderedErrorsAndCancellation(t *testing.T) {
	src := []byte("package p\n\nfunc F() {}\n")
	errBoom := errors.New("boom")

	assertNoGoroutineLeak := func(t *testing.T, before int) {
		t.Helper()
		for range 50 {
			if runtime.NumGoroutine() <= before {
				return
			}
			runtime.Gosched()
			time.Sleep(2 * time.Millisecond)
		}
		if after := runtime.NumGoroutine(); after > before {
			t.Fatalf("goroutines leaked: before=%d after=%d", before, after)
		}
	}

	t.Run("consumer error", func(t *testing.T) {
		before := runtime.NumGoroutine()
		for _, workers := range []int{1, 4} {
			var consumed []int
			err := ParseOrdered(t.Context(), Limits{}, workers,
				func(ctx context.Context, emit func(ParseJob[int]) error) error {
					for i := range 50 {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						if err := emit(ParseJob[int]{Path: fmt.Sprintf("f%02d.go", i), Src: src, Meta: i}); err != nil {
							return err
						}
					}
					return nil
				},
				nil,
				func(res ParseResult[int]) error {
					consumed = append(consumed, res.Meta)
					if res.Meta == 5 {
						return errBoom
					}
					return nil
				},
			)
			if !errors.Is(err, errBoom) {
				t.Fatalf("workers=%d: err = %v, want %v", workers, err, errBoom)
			}
			if !reflect.DeepEqual(consumed, []int{0, 1, 2, 3, 4, 5}) {
				t.Fatalf("workers=%d: consumed = %v, want [0..5]", workers, consumed)
			}
		}
		assertNoGoroutineLeak(t, before)
	})

	t.Run("producer error", func(t *testing.T) {
		before := runtime.NumGoroutine()
		for _, workers := range []int{1, 4} {
			err := ParseOrdered(t.Context(), Limits{}, workers,
				func(_ context.Context, emit func(ParseJob[int]) error) error {
					for i := range 10 {
						if i == 4 {
							return errBoom
						}
						if err := emit(ParseJob[int]{Path: fmt.Sprintf("f%02d.go", i), Src: src, Meta: i}); err != nil {
							return err
						}
					}
					return nil
				},
				nil,
				func(ParseResult[int]) error { return nil },
			)
			if !errors.Is(err, errBoom) {
				t.Fatalf("workers=%d: err = %v, want %v", workers, err, errBoom)
			}
		}
		assertNoGoroutineLeak(t, before)
	})

	t.Run("pre-canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, workers := range []int{1, 4} {
			err := ParseOrdered(ctx, Limits{}, workers,
				func(_ context.Context, _ func(ParseJob[int]) error) error {
					t.Fatal("produce should not run on canceled ctx")
					return nil
				},
				nil,
				func(ParseResult[int]) error { return nil },
			)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("workers=%d: err = %v, want context.Canceled", workers, err)
			}
		}
	})

	t.Run("mid-walk cancel", func(t *testing.T) {
		before := runtime.NumGoroutine()
		ctx, cancel := context.WithCancel(t.Context())
		err := ParseOrdered(ctx, Limits{}, 4,
			func(pctx context.Context, emit func(ParseJob[int]) error) error {
				for i := range 100 {
					if i == 10 {
						cancel()
					}
					if pctx.Err() != nil {
						return pctx.Err()
					}
					if err := emit(ParseJob[int]{Path: fmt.Sprintf("f%02d.go", i), Src: src, Meta: i}); err != nil {
						return err
					}
				}
				return nil
			},
			nil,
			func(ParseResult[int]) error { return nil },
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		assertNoGoroutineLeak(t, before)
	})
}

func BenchmarkParseOrdered(b *testing.B) {
	type file struct {
		path string
		src  []byte
	}
	const count = 200
	files := make([]file, count)
	for i := range files {
		var sb strings.Builder
		fmt.Fprintf(&sb, "package pkg%03d\n\nimport \"fmt\"\n\n", i)
		for j := range 25 {
			fmt.Fprintf(&sb, "// Handler%d handles request %d for file %d.\n", j, j, i)
			fmt.Fprintf(&sb, "func Handler%d(a, b int) string {\n\tsum := a + b + %d\n\tif sum > 10 {\n\t\treturn fmt.Sprintf(\"%%d\", sum)\n\t}\n\treturn \"small\"\n}\n\n", j, j)
		}
		files[i] = file{path: fmt.Sprintf("pkg%03d.go", i), src: []byte(sb.String())}
	}
	for _, workers := range []int{1, ParseWorkers()} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var decls int
				err := ParseOrdered(b.Context(), Limits{}, workers,
					func(_ context.Context, emit func(ParseJob[struct{}]) error) error {
						for _, f := range files {
							if err := emit(ParseJob[struct{}]{Path: f.path, Src: f.src}); err != nil {
								return err
							}
						}
						return nil
					},
					nil,
					func(res ParseResult[struct{}]) error {
						decls += len(res.File.Decls)
						return nil
					},
				)
				if err != nil {
					b.Fatal(err)
				}
				if decls == 0 {
					b.Fatal("parsed 0 declarations")
				}
			}
		})
	}
}
