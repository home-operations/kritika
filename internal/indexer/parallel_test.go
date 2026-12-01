package indexer

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage/memory"

	"github.com/home-operations/kritika/internal/chunk"
	"github.com/home-operations/kritika/internal/gittest"
)

func overrideWorkers(t testing.TB, n int) {
	t.Helper()
	prev := parseWorkers
	parseWorkers = func() int { return n }
	t.Cleanup(func() { parseWorkers = prev })
}

func largeIndexTrees(t testing.TB, count int) (head, base *object.Tree, st storer.EncodedObjectStorer) {
	t.Helper()
	fs := memfs.New()
	r, err := git.Init(memory.NewStorage(), git.WithWorkTree(fs))
	if err != nil {
		t.Fatal(err)
	}
	gittest.Unsigned(t, r)
	wt, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		f, err := fs.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	// Include a mix of parseable, window-only, skipped (ignored, unindexed,
	// unknown extension, binary, invalid UTF-8, empty), and deleted files.
	write("vendor/skip.go", "package skip\n\nfunc Skip() {}\n")
	write("secret.sops.yaml", "key: encrypted\n")
	write("bad_utf8.yaml", "key: caf\xe9\n")
	write("binary.go", "package bin\n\x00func Bin() {}\n")
	write("empty.go", "")
	write("notes.unknownext", "hello world\n")
	write("gone.go", "package demo\n\nfunc Gone() {}\n")

	for i := range count {
		switch i % 5 {
		case 0:
			var sb strings.Builder
			fmt.Fprintf(&sb, "package pkg%03d\n\n", i)
			for j := range 8 {
				fmt.Fprintf(&sb, "func Fn%d_%d(x int) int {\n\treturn x + %d\n}\n\n", i, j, j)
			}
			write(fmt.Sprintf("src/go_%03d.go", i), sb.String())
		case 1:
			write(fmt.Sprintf("src/py_%03d.py", i), fmt.Sprintf(
				"class Service%d:\n    def handle(self, x):\n        return x + %d\n\ndef helper_%d(v):\n    return v * 2\n",
				i, i, i))
		case 2:
			write(fmt.Sprintf("src/ts_%03d.ts", i), fmt.Sprintf(
				"export interface Item%d { id: number }\nexport function load%d(x: Item%d): number { return x.id + %d; }\n",
				i, i, i, i))
		case 3:
			// Window-only file (no declarations grammar).
			write(fmt.Sprintf("cfg/cfg_%03d.yaml", i), strings.Repeat(fmt.Sprintf("item_%d: value\n", i), 25))
		default:
			// Skipped file interleaved between valid files.
			write(fmt.Sprintf("vendor/gen_%03d.go", i), fmt.Sprintf("package gen\n\nfunc Gen%d() {}\n", i))
		}
	}

	baseHash, err := wt.Commit("base", &git.CommitOptions{Author: sig})
	if err != nil {
		t.Fatal(err)
	}

	// Modify a subset and delete gone.go for incremental builds.
	if _, err := wt.Remove("gone.go"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < count; i += 3 {
		switch i % 5 {
		case 0:
			write(fmt.Sprintf("src/go_%03d.go", i), fmt.Sprintf("package pkg%03d\n\nfunc Updated%d(x int) int { return x + 1 }\n", i, i))
		case 1:
			write(fmt.Sprintf("src/py_%03d.py", i), fmt.Sprintf("def updated_%d(v):\n    return v + 3\n", i))
		case 3:
			write(fmt.Sprintf("cfg/cfg_%03d.yaml", i), strings.Repeat(fmt.Sprintf("updated_%d: true\n", i), 15))
		default:
			write(fmt.Sprintf("vendor/gen_%03d.go", i), fmt.Sprintf("package gen\n\nfunc GenUpdated%d() {}\n", i))
		}
	}
	write("src/added_tail.go", "package demo\n\nfunc AddedTail() {}\n")
	write("vendor/trailing_skip.go", "package skip\n\nfunc TrailingSkip() {}\n")

	headHash, err := wt.Commit("head", &git.CommitOptions{Author: sig})
	if err != nil {
		t.Fatal(err)
	}
	bc, err := r.CommitObject(baseHash)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := r.CommitObject(headHash)
	if err != nil {
		t.Fatal(err)
	}
	base, err = bc.Tree()
	if err != nil {
		t.Fatal(err)
	}
	head, err = hc.Tree()
	if err != nil {
		t.Fatal(err)
	}
	return head, base, r.Storer
}

func TestBuildParallelEquivalence(t *testing.T) {
	smallHead, smallBase := trees(t)
	largeHead, largeBase, _ := largeIndexTrees(t, 75)

	cases := []struct {
		name   string
		head   *object.Tree
		base   *object.Tree
		ignore []string
		adjust func(*Options)
	}{
		{name: "small full", head: smallHead, ignore: []string{"vendor/**"}},
		{name: "small incremental", head: smallHead, base: smallBase, ignore: []string{"vendor/**"}},
		{name: "large full", head: largeHead, ignore: []string{"vendor/**"}},
		{name: "large incremental", head: largeHead, base: largeBase, ignore: []string{"vendor/**"}},
		{name: "full MaxFiles truncation", head: largeHead, ignore: []string{"vendor/**"}, adjust: func(o *Options) { o.MaxFiles = 12 }},
		{name: "full MaxBytes truncation", head: largeHead, ignore: []string{"vendor/**"}, adjust: func(o *Options) { o.MaxBytes = 2500 }},
		{name: "full MaxChunks truncation mid-file", head: largeHead, ignore: []string{"vendor/**"}, adjust: func(o *Options) { o.MaxChunks = 25 }},
		{name: "full MaxChunks exact boundary before skip", head: smallHead, ignore: []string{"vendor/**"}, adjust: func(o *Options) { o.MaxChunks = 4 }},
		{name: "full MaxFiles zero", head: smallHead, ignore: []string{"vendor/**"}, adjust: func(o *Options) { o.MaxFiles = 0 }},
		{name: "incremental MaxFiles truncation", head: largeHead, base: largeBase, ignore: []string{"vendor/**"}, adjust: func(o *Options) { o.MaxFiles = 5 }},
		{name: "incremental MaxBytes truncation", head: largeHead, base: largeBase, ignore: []string{"vendor/**"}, adjust: func(o *Options) { o.MaxBytes = 500 }},
		{name: "incremental MaxChunks truncation", head: largeHead, base: largeBase, ignore: []string{"vendor/**"}, adjust: func(o *Options) { o.MaxChunks = 7 }},
	}

	type result struct {
		chunks  []Chunk
		changed []string
		stats   Stats
		err     error
	}
	run := func(t *testing.T, workers int, head, base *object.Tree, ignore []string, opts Options) result {
		t.Helper()
		overrideWorkers(t, workers)
		chunks, changed, stats, err := Build(t.Context(), head, base, ignore, opts)
		if stats.Workers != workers {
			t.Fatalf("stats.Workers = %d, want %d", stats.Workers, workers)
		}
		stats.Elapsed = 0
		stats.Workers = 0
		return result{chunks: chunks, changed: changed, stats: stats, err: err}
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			opts := DefaultOptions()
			if tt.adjust != nil {
				tt.adjust(&opts)
			}
			want := run(t, 1, tt.head, tt.base, tt.ignore, opts)
			got := run(t, 4, tt.head, tt.base, tt.ignore, opts)
			if !errors.Is(got.err, want.err) && (got.err == nil) != (want.err == nil) {
				t.Fatalf("err mismatch: workers=4 %v vs workers=1 %v", got.err, want.err)
			}
			if !reflect.DeepEqual(got.stats, want.stats) {
				t.Fatalf("stats mismatch:\nworkers=4: %+v\nworkers=1: %+v", got.stats, want.stats)
			}
			if !reflect.DeepEqual(got.changed, want.changed) {
				t.Fatalf("changed mismatch:\nworkers=4: %v\nworkers=1: %v", got.changed, want.changed)
			}
			if !reflect.DeepEqual(got.chunks, want.chunks) {
				t.Fatalf("chunks mismatch: workers=4 len=%d vs workers=1 len=%d", len(got.chunks), len(want.chunks))
			}
		})
	}
}

type cancelAfterReads struct {
	storer.EncodedObjectStorer
	limit  int
	reads  int
	cancel context.CancelFunc
}

func (s *cancelAfterReads) EncodedObject(typ plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	if typ == plumbing.BlobObject {
		s.reads++
		if s.reads >= s.limit {
			s.cancel()
		}
	}
	return s.EncodedObjectStorer.EncodedObject(typ, h)
}

func TestBuildMidWalkCancelNoLeak(t *testing.T) {
	plainHead, plainBase, st := largeIndexTrees(t, 60)
	overrideWorkers(t, 4)

	for _, incremental := range []bool{false, true} {
		name := "full"
		if incremental {
			name = "incremental"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wrapped := &cancelAfterReads{EncodedObjectStorer: st, limit: 8, cancel: cancel}
			head, err := object.GetTree(wrapped, plainHead.Hash)
			if err != nil {
				t.Fatal(err)
			}
			var base *object.Tree
			if incremental {
				base, err = object.GetTree(wrapped, plainBase.Hash)
				if err != nil {
					t.Fatal(err)
				}
			}
			before := runtime.NumGoroutine()
			_, _, _, err = Build(ctx, head, base, []string{"vendor/**"}, DefaultOptions())
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Build err = %v, want context.Canceled", err)
			}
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
		})
	}
}

func BenchmarkIndexBuild(b *testing.B) {
	fs := memfs.New()
	r, err := git.Init(memory.NewStorage(), git.WithWorkTree(fs))
	if err != nil {
		b.Fatal(err)
	}
	gittest.Unsigned(b, r)
	wt, err := r.Worktree()
	if err != nil {
		b.Fatal(err)
	}
	for i := range 200 {
		var sb strings.Builder
		fmt.Fprintf(&sb, "package pkg%03d\n\nimport \"fmt\"\n\n", i)
		for j := range 20 {
			fmt.Fprintf(&sb, "// Handler%d processes item %d.\nfunc Handler%d(a, b int) string {\n\treturn fmt.Sprintf(\"%%d\", a+b+%d)\n}\n\n", j, j, j, j)
		}
		name := fmt.Sprintf("f%03d.go", i)
		f, err := fs.Create(name)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := f.Write([]byte(sb.String())); err != nil {
			b.Fatal(err)
		}
		if err := f.Close(); err != nil {
			b.Fatal(err)
		}
		if _, err := wt.Add(name); err != nil {
			b.Fatal(err)
		}
	}
	h, err := wt.Commit("head", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}})
	if err != nil {
		b.Fatal(err)
	}
	c, err := r.CommitObject(h)
	if err != nil {
		b.Fatal(err)
	}
	head, err := c.Tree()
	if err != nil {
		b.Fatal(err)
	}

	for _, workers := range []int{1, chunk.ParseWorkers()} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			overrideWorkers(b, workers)
			b.ReportAllocs()
			for b.Loop() {
				chunks, _, _, err := Build(b.Context(), head, nil, nil, DefaultOptions())
				if err != nil {
					b.Fatal(err)
				}
				if len(chunks) == 0 {
					b.Fatal("built 0 chunks")
				}
			}
		})
	}
}
