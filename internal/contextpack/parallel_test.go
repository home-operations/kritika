package contextpack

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

func largeContextTree(t testing.TB, count int) (head, base *object.Tree, parts []Part, st storer.EncodedObjectStorer) {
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

	// Base commit with changed target files.
	write("target0.go", "package demo\n\nfunc ChangedAlpha() {\n\tOldCall()\n}\n")
	write("target1.go", "package demo\n\nfunc ChangedBeta() {\n\tOldCall()\n}\n")
	write("vendor/ignored.go", "package vendor\n\nfunc SharedDef() {}\nfunc VendorCaller() { ChangedAlpha() }\n")
	write("config.yaml", "key: SharedDef\nother: ChangedAlpha\n")
	write("binary.go", "package demo\n\x00func SharedDef() {}\n")
	for i := range count {
		switch i % 4 {
		case 0:
			// Defines SharedDef and calls ChangedAlpha across many files to stress candidate caps.
			var sb strings.Builder
			fmt.Fprintf(&sb, "package demo\n\n// SharedDef is documented here in file %d.\nfunc SharedDef() int { return %d }\n\n", i, i)
			for j := range 6 {
				fmt.Fprintf(&sb, "func CallAlpha%d_%d() { ChangedAlpha(); HelperUnique%d() }\n", i, j, i%5)
			}
			write(fmt.Sprintf("go_%03d.go", i), sb.String())
		case 1:
			// Python with decorators and comments.
			write(fmt.Sprintf("py_%03d.py", i), fmt.Sprintf(
				"# Mention ChangedBeta in comment only.\ndef plain_%d():\n    return 1\n\n@ChangedBeta\ndef decorated_%d():\n    return SharedDef()\n",
				i, i))
		case 2:
			// TypeScript definitions and callers.
			write(fmt.Sprintf("ts_%03d.ts", i), fmt.Sprintf(
				"export function HelperUnique%d(): number { return %d; }\nexport function useBeta%d(): void { ChangedBeta(); }\n",
				i%5, i, i))
		default:
			// File without any wanted identifiers (scanned, not parsed).
			write(fmt.Sprintf("quiet_%03d.go", i), fmt.Sprintf("package demo\n\nfunc Quiet%d() int { return %d }\n", i, i))
		}
	}
	baseHash, err := wt.Commit("base", &git.CommitOptions{Author: sig})
	if err != nil {
		t.Fatal(err)
	}
	write("target0.go", "package demo\n\nfunc ChangedAlpha() {\n\tSharedDef()\n\tHelperUnique0()\n\tHelperUnique1()\n}\n")
	write("target1.go", "package demo\n\nfunc ChangedBeta() {\n\tSharedDef()\n\tHelperUnique2()\n\tHelperUnique3()\n}\n")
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
	parts = []Part{
		{
			Changed: []string{"target0.go"},
			Diff:    "diff --git a/target0.go b/target0.go\n--- a/target0.go\n+++ b/target0.go\n@@ -3,3 +3,5 @@\n func ChangedAlpha() {\n-\tOldCall()\n+\tSharedDef()\n+\tHelperUnique0()\n+\tHelperUnique1()\n }\n",
		},
		{
			Changed: []string{"target1.go"},
			Diff:    "diff --git a/target1.go b/target1.go\n--- a/target1.go\n+++ b/target1.go\n@@ -3,3 +3,5 @@\n func ChangedBeta() {\n-\tOldCall()\n+\tSharedDef()\n+\tHelperUnique2()\n+\tHelperUnique3()\n }\n",
		},
	}
	return head, base, parts, r.Storer
}

func TestBuildPartsParallelEquivalence(t *testing.T) {
	smallHead, smallBase, smallDiff := repo(t)
	partsHead, parts8 := partsTree(t, 30)
	largeHead, largeBase, largeParts, _ := largeContextTree(t, 80)

	cases := []struct {
		name   string
		head   *object.Tree
		base   *object.Tree
		ignore []string
		parts  []Part
		adjust func(*Options)
	}{
		{
			name:   "pack_test fixture",
			head:   smallHead,
			base:   smallBase,
			ignore: []string{"vendor/**"},
			parts:  []Part{{Diff: smallDiff, Changed: []string{"widget.go"}}},
		},
		{
			name:  "parts_test fixture",
			head:  partsHead,
			parts: parts8,
		},
		{
			name:   "large multi-language fixture",
			head:   largeHead,
			base:   largeBase,
			ignore: []string{"vendor/**"},
			parts:  largeParts,
		},
		{
			name:   "budget truncation MaxScanFiles",
			head:   largeHead,
			base:   largeBase,
			ignore: []string{"vendor/**"},
			parts:  largeParts,
			adjust: func(o *Options) { o.MaxScanFiles = 17 },
		},
		{
			name:   "budget truncation MaxScanBytes",
			head:   largeHead,
			base:   largeBase,
			ignore: []string{"vendor/**"},
			parts:  largeParts,
			adjust: func(o *Options) { o.MaxScanBytes = 1500 },
		},
		{
			name:   "tight candidate limits",
			head:   largeHead,
			base:   largeBase,
			ignore: []string{"vendor/**"},
			parts:  largeParts,
			adjust: func(o *Options) {
				o.DefinitionsPerIdentifier = 2
				o.CallersPerSymbol = 3
			},
		},
	}

	run := func(t *testing.T, workers int, head, base *object.Tree, ignore []string, parts []Part, opts Options) ([][]Chunk, Stats) {
		t.Helper()
		overrideWorkers(t, workers)
		chunks, stats, err := BuildParts(t.Context(), head, base, ignore, parts, opts)
		if err != nil {
			t.Fatalf("workers=%d: %v", workers, err)
		}
		if stats.Workers != workers {
			t.Fatalf("stats.Workers = %d, want %d", stats.Workers, workers)
		}
		stats.Elapsed = 0
		stats.Workers = 0
		return chunks, stats
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			opts := DefaultOptions()
			if tt.adjust != nil {
				tt.adjust(&opts)
			}
			wantChunks, wantStats := run(t, 1, tt.head, tt.base, tt.ignore, tt.parts, opts)
			gotChunks, gotStats := run(t, 4, tt.head, tt.base, tt.ignore, tt.parts, opts)
			if !reflect.DeepEqual(gotStats, wantStats) {
				t.Fatalf("stats mismatch:\nworkers=4: %+v\nworkers=1: %+v", gotStats, wantStats)
			}
			if !reflect.DeepEqual(gotChunks, wantChunks) {
				t.Fatalf("chunks mismatch:\nworkers=4: %+v\nworkers=1: %+v", gotChunks, wantChunks)
			}
			if strings.Contains(tt.name, "truncation") && !gotStats.ScanTruncated {
				t.Fatalf("expected ScanTruncated=true, got %+v", gotStats)
			}
		})
	}
}

func TestScanPartsCandidateLimitsEquivalence(t *testing.T) {
	head, _, _, _ := largeContextTree(t, 64)
	opts := DefaultOptions()
	opts.DefinitionsPerIdentifier = 2
	opts.CallersPerSymbol = 4

	scan := func(t *testing.T, workers int) (*builder, Stats) {
		t.Helper()
		overrideWorkers(t, workers)
		b := &builder{
			in:             Input{Head: head, Ignore: []string{"vendor/**"}},
			opts:           opts,
			parser:         &chunk.Parser{Limits: chunk.Limits{MaxBytes: opts.MaxFileBytes}},
			identifiers:    []string{"SharedDef", "HelperUnique0"},
			changedSymbols: []string{"ChangedAlpha", "ChangedBeta"},
		}
		var stats Stats
		if err := scanParts(t.Context(), []*builder{b}, &stats); err != nil {
			t.Fatalf("workers=%d: %v", workers, err)
		}
		if stats.Workers != workers {
			t.Fatalf("stats.Workers = %d, want %d", stats.Workers, workers)
		}
		stats.Workers = 0
		return b, stats
	}

	b1, s1 := scan(t, 1)
	b4, s4 := scan(t, 4)
	if !reflect.DeepEqual(s4, s1) {
		t.Fatalf("stats mismatch: workers=4 %+v vs workers=1 %+v", s4, s1)
	}
	if !reflect.DeepEqual(b4.definitions, b1.definitions) {
		t.Fatalf("definitions mismatch:\nworkers=4: %+v\nworkers=1: %+v", b4.definitions, b1.definitions)
	}
	if !reflect.DeepEqual(b4.callers, b1.callers) {
		t.Fatalf("callers mismatch:\nworkers=4: %+v\nworkers=1: %+v", b4.callers, b1.callers)
	}
	if b1.definitions["SharedDef"].count <= opts.DefinitionsPerIdentifier {
		t.Fatalf("test fixture needs >%d SharedDef definitions, got %d", opts.DefinitionsPerIdentifier, b1.definitions["SharedDef"].count)
	}
	if b1.callers["ChangedAlpha"].count <= opts.CallersPerSymbol {
		t.Fatalf("test fixture needs >%d ChangedAlpha callers, got %d", opts.CallersPerSymbol, b1.callers["ChangedAlpha"].count)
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

func TestBuildPartsMidWalkCancelNoLeak(t *testing.T) {
	plainHead, base, parts, st := largeContextTree(t, 60)
	overrideWorkers(t, 4)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wrapped := &cancelAfterReads{EncodedObjectStorer: st, limit: 10, cancel: cancel}
	head, err := object.GetTree(wrapped, plainHead.Hash)
	if err != nil {
		t.Fatal(err)
	}

	before := runtime.NumGoroutine()
	_, _, err = BuildParts(ctx, head, base, []string{"vendor/**"}, parts, DefaultOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("BuildParts err = %v, want context.Canceled", err)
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
}

func BenchmarkBuildPartsWorkers(b *testing.B) {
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
	write := func(name, content string) {
		b.Helper()
		f, err := fs.Create(name)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			b.Fatal(err)
		}
		if err := f.Close(); err != nil {
			b.Fatal(err)
		}
		if _, err := wt.Add(name); err != nil {
			b.Fatal(err)
		}
	}
	write("target.go", "package demo\n\nfunc Target() {\n\tHelper()\n}\n")
	write("helper.go", "package demo\n\nfunc Helper() {}\n")
	for i := range 200 {
		var sb strings.Builder
		fmt.Fprintf(&sb, "package demo\n\nimport \"fmt\"\n\n")
		for j := range 20 {
			fmt.Fprintf(&sb, "// Handler%d handles request %d.\nfunc Handler%d(a, b int) string {\n\tif a+b > %d {\n\t\tTarget()\n\t\treturn fmt.Sprintf(\"%%d\", a+b)\n\t}\n\treturn \"ok\"\n}\n\n", j, j, j, j)
		}
		write(fmt.Sprintf("caller%03d.go", i), sb.String())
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
	parts := []Part{{
		Changed: []string{"target.go"},
		Diff:    "diff --git a/target.go b/target.go\n--- a/target.go\n+++ b/target.go\n@@ -3,3 +3,3 @@\n func Target() {\n-\tOld()\n+\tHelper()\n }\n",
	}}
	for _, workers := range []int{1, chunk.ParseWorkers()} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			overrideWorkers(b, workers)
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := BuildParts(b.Context(), head, nil, nil, parts, DefaultOptions()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
