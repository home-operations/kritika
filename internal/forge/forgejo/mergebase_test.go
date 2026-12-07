package forgejo

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/home-operations/kritika/internal/tuning"
)

// history is commits by SHA, each with its parents.
type history map[string][]string

// with is h and more commits.
func (h history) with(more history) history {
	out := maps.Clone(h)
	maps.Copy(out, more)
	return out
}

// reach is every commit in the history of sha, sha among them.
func (h history) reach(sha string) map[string]bool {
	seen := map[string]bool{}
	var walk func(string)
	walk = func(sha string) {
		if seen[sha] {
			return
		}
		seen[sha] = true
		for _, p := range h[sha] {
			walk(p)
		}
	}
	walk(sha)
	return seen
}

// log is the commits of from's history that are outside base's, as the
// forge lists them: from first.
func (h history) log(from, base string) []map[string]any {
	out, seen := []map[string]any{}, h.reach(base)
	for queue := []string{from}; len(queue) > 0; queue = queue[1:] {
		if sha := queue[0]; !seen[sha] {
			seen[sha] = true
			out = append(out, listed(sha, h[sha]...))
			queue = append(queue, h[sha]...)
		}
	}
	return out
}

// listed is a commit as the fake lists it.
func listed(sha string, parents ...string) map[string]any {
	ps := make([]map[string]any, 0, len(parents))
	for _, p := range parents {
		ps = append(ps, map[string]any{"sha": p})
	}
	return map[string]any{"sha": sha, "parents": ps}
}

// mainline is a base branch that went from b0 to b1 to tip.
var mainline = history{"b0": nil, "b1": {"b0"}, "tip": {"b1"}}

// line is mainline with n commits in a line on b1: h, then c1 up to the
// last.
func line(n int) history {
	name := func(i int) string {
		if i == 0 {
			return "h"
		}
		return fmt.Sprintf("c%d", i)
	}
	out := mainline.with(history{name(n - 1): {"b1"}})
	for i := range n - 1 {
		out[name(i)] = []string{name(i + 1)}
	}
	return out
}

// crossed is a pull request of pull commits and a base branch of base
// commits, both from a, that merged each other: the base branch's tip took
// the pull request's first commit, c1, and the head took the base branch's
// first, x1. x1 and c1 are both merge bases of tip and h.
func crossed(pull, base int) history {
	out := history{"a": nil, "x1": {"a"}, "c1": {"a"}}
	for i := 2; i <= pull; i++ {
		out[fmt.Sprintf("c%d", i)] = []string{fmt.Sprintf("c%d", i-1)}
	}
	for i := 2; i <= base; i++ {
		out[fmt.Sprintf("x%d", i)] = []string{fmt.Sprintf("x%d", i-1)}
	}
	out["h"] = []string{fmt.Sprintf("c%d", pull), "x1"}
	out["tip"] = []string{fmt.Sprintf("x%d", base), "c1"}
	return out
}

// mergeBaseFake serves pull request 7 at head "h" with mergeBase, onto a
// base branch at "tip", and git's answers about commits, which count their
// commits in X-Total-Count. It keeps how many pages of commits were read
// that were not asked for the count alone.
type mergeBaseFake struct {
	*fakeForge
	pages atomic.Int32
}

func newMergeBaseFake(t *testing.T, commits history, mergeBase string) *mergeBaseFake {
	t.Helper()
	f := &mergeBaseFake{fakeForge: newFake(t)}
	f.json("GET", repoAPI+"/pulls/7", 200, map[string]any{
		"number": 7, "merge_base": mergeBase, "user": map[string]any{"login": "x"},
		"head": map[string]any{"sha": "h"}, "base": map[string]any{"sha": "tip"},
	})
	f.mux.HandleFunc("GET "+repoAPI+"/pulls/7/commits", func(http.ResponseWriter, *http.Request) {
		t.Error("the forge's listing of the pull request's commits was asked for")
	})
	f.mux.HandleFunc("GET "+repoAPI+"/commits", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		number, _ := strconv.Atoi(q.Get("page"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit != 1 {
			f.pages.Add(1)
		}
		all := commits.log(q.Get("sha"), q.Get("not"))
		from := min((max(number, 1)-1)*limit, len(all))
		w.Header().Set("X-Total-Count", strconv.Itoa(len(all)))
		_ = json.NewEncoder(w).Encode(all[from:min(from+limit, len(all))])
	})
	return f
}

func TestMergeBaseSettled(t *testing.T) {
	size := tuning.Get().Forgejo.PageSize
	rebased := mainline.with(history{"h": {"b1"}})
	// The pull request branched at b0 and merged the base branch at b1.
	merged := mainline.with(history{"c1": {"b0"}, "h": {"c1", "b1"}})
	// The base branch took the head.
	taken := mainline.with(history{"h": {"b1"}, "tip": {"h"}})
	tests := []struct {
		name      string
		commits   history
		mergeBase string
		// pages is how many pages of commits tell one of several merge
		// bases from a commit that is none.
		pages int
		want  bool
	}{
		{name: "the merge base is the rebased head's parent", commits: rebased, mergeBase: "b1", want: true},
		{name: "the merge base from before a rebase", commits: rebased, mergeBase: "b0", pages: 1},
		{name: "a merge base that is no commit of the head", commits: mainline.with(history{"h": {"b0"}}), mergeBase: "b1"},
		{name: "a merge base that is no commit of the base branch", commits: mainline.with(history{"y": {"b0"}, "h": {"y"}}), mergeBase: "y"},
		{name: "a head in the base branch is its own merge base", commits: taken, mergeBase: "h", want: true},
		{name: "a head in the base branch still has the merge base from before", commits: taken, mergeBase: "b0"},
		{name: "the merge base from before a rebase onto the base branch's last commit", commits: mainline.with(history{"h": {"tip"}}), mergeBase: "b1"},
		{
			name: "the merge base from before a merge of the base branch's last commit", commits: mainline.with(history{"c1": {"b0"}, "h": {"c1", "tip"}}),
			mergeBase: "b0",
		},
		{name: "the merge base is the base branch commit that the head merged", commits: merged, mergeBase: "b1", want: true},
		{name: "the merge base from before a merge of the base branch", commits: merged, mergeBase: "b0", pages: 1},
		{name: "the merge base of a pull request of three pages", commits: line(2*size + 20), mergeBase: "b1", want: true},
		{
			// The base branch is two commits past b0, so its side is read.
			name: "the merge base from before a rebase of a pull request of three pages", commits: line(2*size + 20),
			mergeBase: "b0", pages: 1,
		},
		{name: "one of two merge bases", commits: crossed(2, 2), mergeBase: "x1", pages: 1, want: true},
		{name: "the other of two merge bases", commits: crossed(2, 2), mergeBase: "c1", pages: 1, want: true},
		{name: "the merge base from before the head and the base branch merged each other", commits: crossed(2, 2), mergeBase: "a", pages: 1},
		{
			// The head is the fewer commits past x1, by one.
			name: "one of two merge bases, with three pages of commits past it on either side", commits: crossed(2*size+19, 2*size+20),
			mergeBase: "x1", pages: 3, want: true,
		},
		{
			name: "the merge base from before, with three pages of commits past it on either side", commits: crossed(2*size+18, 2*size+20),
			mergeBase: "a", pages: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newMergeBaseFake(t, tt.commits, tt.mergeBase)
			got, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, tt.mergeBase, "h")
			if err != nil || got != tt.want {
				t.Fatalf("MergeBaseSettled = %v, %v, want %v", got, err, tt.want)
			}
			if pages := int(f.pages.Load()); pages != tt.pages {
				t.Errorf("read %d pages of commits, want %d", pages, tt.pages)
			}
		})
	}
}

// TestMergeBaseSettledBoundsTheCommits: no more than mergeBaseCommits are
// read past the merge base, and the forge is then one that cannot say.
func TestMergeBaseSettledBoundsTheCommits(t *testing.T) {
	size := tuning.Get().Forgejo.PageSize
	tuning.Override(t, func(v *tuning.Values) { v.Forgejo.MergeBaseCommits = size })
	// The base branch went more commits than the bound past b0, and the
	// pull request was then rebased onto it.
	far := history{"b0": nil, "f0": {"b0"}, "h": {"tip"}}
	for i := range size {
		far[fmt.Sprintf("f%d", i+1)] = []string{fmt.Sprintf("f%d", i)}
	}
	far["tip"] = []string{fmt.Sprintf("f%d", size)}
	tests := []struct {
		name      string
		commits   history
		mergeBase string
		pages     int
		want      bool
		wantErr   bool
	}{
		// The head, and the base branch's tip, are one more commit past x1.
		{name: "the fewer commits are at the bound", commits: crossed(size-1, 3*size), mergeBase: "x1", pages: 1, want: true},
		{name: "a large pull request, with few commits of the base branch to read", commits: crossed(3*size, 2), mergeBase: "x1", pages: 1, want: true},
		{name: "both sides are past the bound", commits: crossed(size, size), mergeBase: "x1", wantErr: true},
		{name: "the merge base from before a rebase, with both sides past the bound", commits: far, mergeBase: "b0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newMergeBaseFake(t, tt.commits, tt.mergeBase)
			got, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, tt.mergeBase, "h")
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("MergeBaseSettled = %v, %v, want %v (an error: %v)", got, err, tt.want, tt.wantErr)
			}
			if pages := int(f.pages.Load()); pages != tt.pages {
				t.Errorf("read %d pages of commits, want %d", pages, tt.pages)
			}
		})
	}
}

func TestMergeBaseSettledErrors(t *testing.T) {
	rebased := mainline.with(history{"h": {"b1"}})
	pull := func(base map[string]any) map[string]any {
		return map[string]any{"number": 7, "merge_base": "x1", "head": map[string]any{"sha": "h"}, "base": base, "user": map[string]any{"login": "x"}}
	}
	t.Run("a pull request past the head is refused", func(t *testing.T) {
		c := newMergeBaseFake(t, rebased, "b1").client(t)
		_, err := c.MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b1", "older")
		if err == nil || !strings.Contains(err.Error(), "moved") {
			t.Fatalf("MergeBaseSettled of an earlier head = %v, want a refusal", err)
		}
	})
	t.Run("a merge base that the pull request no longer reports is not settled", func(t *testing.T) {
		f := newMergeBaseFake(t, rebased, "b1")
		settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b0", "h")
		if err != nil || settled {
			t.Fatalf("MergeBaseSettled of an earlier merge base = %v, %v, want false", settled, err)
		}
		if asked := f.called("GET " + repoAPI + "/commits"); asked != 0 {
			t.Errorf("asked %d history questions about a merge base that the forge replaced, want none", asked)
		}
	})
	t.Run("a pull request that reports no base branch commit is an error", func(t *testing.T) {
		f := newFake(t)
		f.json("GET", repoAPI+"/pulls/7", 200, pull(map[string]any{}))
		if settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "x1", "h"); err == nil || settled {
			t.Fatalf("MergeBaseSettled = %v, %v, want an error", settled, err)
		}
	})
	t.Run("a history question that fails is an error", func(t *testing.T) {
		f := newFake(t)
		f.json("GET", repoAPI+"/pulls/7", 200, pull(map[string]any{"sha": "tip"}))
		f.json("GET", repoAPI+"/commits", 500, map[string]any{"message": "boom"})
		if settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "x1", "h"); err == nil || settled {
			t.Fatalf("MergeBaseSettled = %v, %v, want an error", settled, err)
		}
	})
	t.Run("a forge that gives no count of commits is an error", func(t *testing.T) {
		f := newFake(t)
		f.json("GET", repoAPI+"/pulls/7", 200, pull(map[string]any{"sha": "tip"}))
		f.json("GET", repoAPI+"/commits", 200, []map[string]any{})
		if settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "x1", "h"); err == nil || settled {
			t.Fatalf("MergeBaseSettled = %v, %v, want an error", settled, err)
		}
	})
	t.Run("a page of commits that fails is an error, not a settled merge base", func(t *testing.T) {
		f := newFake(t)
		commits := crossed(2, 2)
		f.json("GET", repoAPI+"/pulls/7", 200, pull(map[string]any{"sha": "tip"}))
		f.mux.HandleFunc("GET "+repoAPI+"/commits", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("limit") != "1" {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			all := commits.log(r.URL.Query().Get("sha"), r.URL.Query().Get("not"))
			w.Header().Set("X-Total-Count", strconv.Itoa(len(all)))
			_ = json.NewEncoder(w).Encode(all[:min(1, len(all))])
		})
		if settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "x1", "h"); err == nil || settled {
			t.Fatalf("MergeBaseSettled = %v, %v, want an error", settled, err)
		}
	})
}
