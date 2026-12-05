package forgejo

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/tuning"
)

// listed is a commit as the fake lists it.
func listed(sha string, parents ...string) map[string]any {
	ps := make([]map[string]any, 0, len(parents))
	for _, p := range parents {
		ps = append(ps, map[string]any{"sha": p})
	}
	return map[string]any{"sha": sha, "parents": ps}
}

// chain is n commits in a line, the newest first: head, then c1 up to the
// last, whose parent is b1.
func chain(n int) []map[string]any {
	name := func(i int) string {
		if i == 0 {
			return "h"
		}
		return fmt.Sprintf("c%d", i)
	}
	out := make([]map[string]any, 0, n)
	for i := range n - 1 {
		out = append(out, listed(name(i), name(i+1)))
	}
	return append(out, listed(name(n-1), "b1"))
}

// mergeBaseFake serves pull request 7 at head "h" with mergeBase, onto a
// base branch at "tip", its commits in pages, and the commits of one history
// outside another by "sha not". It counts every listing in X-Total-Count.
func mergeBaseFake(t *testing.T, mergeBase string, commits []map[string]any, outside map[string][]map[string]any) *fakeForge {
	t.Helper()
	f := newFake(t)
	f.json("GET", repoAPI+"/pulls/7", 200, map[string]any{
		"number": 7, "merge_base": mergeBase, "user": map[string]any{"login": "x"},
		"head": map[string]any{"sha": "h"}, "base": map[string]any{"sha": "tip"},
	})
	f.mux.HandleFunc("GET "+repoAPI+"/pulls/7/commits", func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		from := min((max(page, 1)-1)*limit, len(commits))
		w.Header().Set("X-Total-Count", strconv.Itoa(len(commits)))
		_ = json.NewEncoder(w).Encode(append([]map[string]any{}, commits[from:min(from+limit, len(commits))]...))
	})
	f.mux.HandleFunc("GET "+repoAPI+"/commits", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		key := q.Get("sha") + " not " + q.Get("not")
		beyond, ok := outside[key]
		if !ok {
			t.Errorf("unexpected history question %q", key)
		}
		if q.Get("limit") != "1" {
			t.Errorf("history question %q asks for limit %q, want one commit", key, q.Get("limit"))
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(len(beyond)))
		_ = json.NewEncoder(w).Encode(append([]map[string]any{}, beyond[:min(1, len(beyond))]...))
	})
	return f
}

func TestMergeBaseSettled(t *testing.T) {
	// Three pages at the default page size, the last of them short.
	long := 2*tuning.Get().Forgejo.PageSize + 20
	rebased := []map[string]any{listed("h", "b1")}
	// The pull request branched at b0 and merged the base branch at b1.
	merged := []map[string]any{listed("h", "c1", "b1"), listed("c1", "b0")}
	tests := []struct {
		name      string
		mergeBase string
		commits   []map[string]any
		outside   map[string][]map[string]any
		want      bool
	}{
		{name: "the merge base is the rebased head's parent", mergeBase: "b1", commits: rebased, want: true},
		{name: "the merge base from before a rebase is no parent of the head", mergeBase: "b0", commits: rebased},
		{name: "the commits are still those of the head before the push", mergeBase: "b0", commits: []map[string]any{listed("old", "b0")}},
		{
			// The head before, a merge of h and the base branch at b1, is
			// still what the commits are listed from.
			name: "the commits are still those of a later head that the push took the branch back from", mergeBase: "b1",
			commits: []map[string]any{listed("m", "h", "b1"), listed("h", "b0")},
		},
		{name: "a head in the base branch is its own merge base", mergeBase: "h", want: true},
		{name: "a head in the base branch still has the merge base from before", mergeBase: "b0"},
		{
			name: "the merge base is the base branch commit that the head merged", mergeBase: "b1", commits: merged,
			outside: map[string][]map[string]any{"b0 not b1": nil}, want: true,
		},
		{
			name: "the merge base from before a merge of the base branch has the merged commit outside its history", mergeBase: "b0",
			commits: merged, outside: map[string][]map[string]any{"b1 not b0": {listed("b1", "b0")}},
		},
		{name: "the merge base is the parent of a commit on the last page", mergeBase: "b1", commits: chain(long), want: true},
		{name: "the merge base from before a rebase is no parent on any page", mergeBase: "b0", commits: chain(long)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := mergeBaseFake(t, tt.mergeBase, tt.commits, tt.outside).client(t)
			got, err := c.MergeBaseSettled(t.Context(), "acme", "widgets", 7, tt.mergeBase, "h")
			if err != nil || got != tt.want {
				t.Fatalf("MergeBaseSettled = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

// TestMergeBaseSettledBoundsTheListing: a pull request with more commits
// than mergeBaseCommits is judged by counts of them, and no page past the
// bound is asked for.
func TestMergeBaseSettledBoundsTheListing(t *testing.T) {
	size := tuning.Get().Forgejo.PageSize
	tuning.Override(t, func(v *tuning.Values) { v.Forgejo.MergeBaseCommits = size })
	// The pull request was rebased from b0 onto b1, and the base branch
	// went on to tip since.
	large := chain(3*size + 1)
	inBoth := map[string][]map[string]any{"b1 not h": nil, "b1 not tip": nil}
	with := func(outside map[string][]map[string]any, more map[string][]map[string]any) map[string][]map[string]any {
		out := maps.Clone(outside)
		maps.Copy(out, more)
		return out
	}
	tests := []struct {
		name      string
		mergeBase string
		commits   []map[string]any
		outside   map[string][]map[string]any
		pages     int
		want      bool
	}{
		{name: "a pull request at the bound is judged by its commits", mergeBase: "b0", commits: chain(size), pages: 1},
		{
			name: "a large pull request has as many commits past its merge base as it lists", mergeBase: "b1", commits: large,
			outside: with(inBoth, map[string][]map[string]any{"h not b1": large}), pages: 3, want: true,
		},
		{
			// b1 is one more commit of the head that is outside b0.
			name: "a large pull request has more commits past the merge base from before a rebase", mergeBase: "b0", commits: large,
			outside: map[string][]map[string]any{"h not b0": append(slices.Clone(large), listed("b1", "b0"))}, pages: 3,
		},
		{
			name: "a large pull request still lists the commits of the head before the push", mergeBase: "b1",
			commits: append([]map[string]any{listed("old", "h")}, large...), pages: 3,
		},
		{
			// x has as many of the head's commits past it as b1 has, and
			// is no commit of the head.
			name: "a merge base outside a large pull request's head is not its own", mergeBase: "x", commits: large,
			outside: map[string][]map[string]any{"h not x": large, "x not h": {listed("x", "b0")}}, pages: 3,
		},
		{
			name: "a merge base outside the base branch is not a large pull request's own", mergeBase: "b1", commits: large,
			outside: map[string][]map[string]any{"h not b1": large, "b1 not h": nil, "b1 not tip": {listed("b1", "b0")}}, pages: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := mergeBaseFake(t, tt.mergeBase, tt.commits, tt.outside)
			got, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, tt.mergeBase, "h")
			if err != nil || got != tt.want {
				t.Fatalf("MergeBaseSettled = %v, %v, want %v", got, err, tt.want)
			}
			// Two pages find the pull request to be past the bound, and
			// one page of a single commit counts it.
			if pages := f.called("GET " + repoAPI + "/pulls/7/commits"); pages != tt.pages {
				t.Errorf("read %d pages of commits, want %d", pages, tt.pages)
			}
		})
	}
}

func TestMergeBaseSettledErrors(t *testing.T) {
	t.Run("a pull request past the head is refused", func(t *testing.T) {
		c := mergeBaseFake(t, "b1", nil, nil).client(t)
		_, err := c.MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b1", "older")
		if err == nil || !strings.Contains(err.Error(), "moved") {
			t.Fatalf("MergeBaseSettled of an earlier head = %v, want a refusal", err)
		}
	})
	t.Run("a merge base that the pull request no longer reports is not settled", func(t *testing.T) {
		f := mergeBaseFake(t, "b1", []map[string]any{listed("h", "b1")}, nil)
		settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b0", "h")
		if err != nil || settled {
			t.Fatalf("MergeBaseSettled of an earlier merge base = %v, %v, want false", settled, err)
		}
		if pages := f.called("GET " + repoAPI + "/pulls/7/commits"); pages != 0 {
			t.Errorf("read %d pages of commits for a merge base that the forge replaced, want none", pages)
		}
	})
	t.Run("a listing that fails is an error, not a settled merge base", func(t *testing.T) {
		f := newFake(t)
		f.json("GET", repoAPI+"/pulls/7", 200, map[string]any{
			"number": 7, "merge_base": "b1", "head": map[string]any{"sha": "h"}, "user": map[string]any{"login": "x"},
		})
		f.json("GET", repoAPI+"/pulls/7/commits", 500, map[string]any{"message": "boom"})
		if settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b1", "h"); err == nil || settled {
			t.Fatalf("MergeBaseSettled = %v, %v, want an error", settled, err)
		}
	})
	t.Run("a history question that fails is an error", func(t *testing.T) {
		f := newFake(t)
		f.json("GET", repoAPI+"/pulls/7", 200, map[string]any{
			"number": 7, "merge_base": "b1", "head": map[string]any{"sha": "h"}, "user": map[string]any{"login": "x"},
		})
		f.mux.HandleFunc("GET "+repoAPI+"/pulls/7/commits", func(w http.ResponseWriter, r *http.Request) {
			page := []map[string]any{}
			if r.URL.Query().Get("page") == "1" {
				page = append(page, listed("h", "c1", "b1"), listed("c1", "b0"))
			}
			_ = json.NewEncoder(w).Encode(page)
		})
		f.json("GET", repoAPI+"/commits", 500, map[string]any{"message": "boom"})
		if settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b1", "h"); err == nil || settled {
			t.Fatalf("MergeBaseSettled = %v, %v, want an error", settled, err)
		}
	})
	t.Run("a large pull request whose forge gives no count is an error", func(t *testing.T) {
		tuning.Override(t, func(v *tuning.Values) { v.Forgejo.MergeBaseCommits = 1 })
		f := newFake(t)
		f.json("GET", repoAPI+"/pulls/7", 200, map[string]any{
			"number": 7, "merge_base": "b1", "user": map[string]any{"login": "x"},
			"head": map[string]any{"sha": "h"}, "base": map[string]any{"sha": "tip"},
		})
		f.json("GET", repoAPI+"/pulls/7/commits", 200, []map[string]any{listed("h", "c1"), listed("c1", "b1")})
		if settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b1", "h"); err == nil || settled {
			t.Fatalf("MergeBaseSettled = %v, %v, want an error", settled, err)
		}
	})
	t.Run("a large pull request that reports no base branch commit is an error", func(t *testing.T) {
		tuning.Override(t, func(v *tuning.Values) { v.Forgejo.MergeBaseCommits = 1 })
		f := newFake(t)
		f.json("GET", repoAPI+"/pulls/7", 200, map[string]any{
			"number": 7, "merge_base": "b1", "head": map[string]any{"sha": "h"}, "user": map[string]any{"login": "x"},
		})
		f.json("GET", repoAPI+"/pulls/7/commits", 200, []map[string]any{listed("h", "c1"), listed("c1", "b1")})
		if settled, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b1", "h"); err == nil || settled {
			t.Fatalf("MergeBaseSettled = %v, %v, want an error", settled, err)
		}
	})
}
