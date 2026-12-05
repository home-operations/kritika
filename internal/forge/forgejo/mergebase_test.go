package forgejo

import (
	"encoding/json"
	"fmt"
	"net/http"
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
// last, whose parent is base.
func chain(n int, base string) []map[string]any {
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
	return append(out, listed(name(n-1), base))
}

// mergeBaseFake serves pull request 7 at head "h" with mergeBase, its
// commits in pages, and the commits of one history outside another by "sha
// not".
func mergeBaseFake(t *testing.T, mergeBase string, commits []map[string]any, outside map[string][]map[string]any) *fakeForge {
	t.Helper()
	f := newFake(t)
	f.json("GET", repoAPI+"/pulls/7", 200, map[string]any{
		"number": 7, "merge_base": mergeBase, "head": map[string]any{"sha": "h"}, "user": map[string]any{"login": "x"},
	})
	f.mux.HandleFunc("GET "+repoAPI+"/pulls/7/commits", func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		from := min((page-1)*limit, len(commits))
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
		_ = json.NewEncoder(w).Encode(append([]map[string]any{}, beyond...))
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
		{name: "the merge base is the parent of a commit on the last page", mergeBase: "b1", commits: chain(long, "b1"), want: true},
		{name: "the merge base from before a rebase is no parent on any page", mergeBase: "b0", commits: chain(long, "b1")},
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
// than mergeBaseCommits is taken at the forge's word, and no page past the
// bound is asked for.
func TestMergeBaseSettledBoundsTheListing(t *testing.T) {
	size := tuning.Get().Forgejo.PageSize
	tuning.Override(t, func(v *tuning.Values) { v.Forgejo.MergeBaseCommits = size })
	tests := []struct {
		name    string
		commits int
		pages   int
		want    bool
	}{
		{name: "a pull request at the bound is judged by its commits", commits: size, pages: 1},
		{name: "a pull request past the bound is taken at the forge's word", commits: 3*size + 1, pages: 2, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// b0 is the merge base from before a rebase onto b1.
			f := mergeBaseFake(t, "b0", chain(tt.commits, "b1"), nil)
			got, err := f.client(t).MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b0", "h")
			if err != nil || got != tt.want {
				t.Fatalf("MergeBaseSettled = %v, %v, want %v", got, err, tt.want)
			}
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
	t.Run("a merge base that the pull request no longer reports is refused", func(t *testing.T) {
		c := mergeBaseFake(t, "b1", []map[string]any{listed("h", "b1")}, nil).client(t)
		_, err := c.MergeBaseSettled(t.Context(), "acme", "widgets", 7, "b0", "h")
		if err == nil || !strings.Contains(err.Error(), "moved") {
			t.Fatalf("MergeBaseSettled of an earlier merge base = %v, want a refusal", err)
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
}
