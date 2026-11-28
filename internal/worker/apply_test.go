package worker

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/review"
)

// TestApplicableFixes: only a finding of this review with an exact
// suggestion applies, none on a file that configures kritika, and of two
// that overlap the first in line order.
func TestApplicableFixes(t *testing.T) {
	own := func(path string) bool { return path == ".kritika.yaml" }
	got := applicableFixes([]review.Finding{
		{Path: "a.go", Line: 9, Replacement: "late"},
		{Path: "a.go", Line: 3, EndLine: 5, Replacement: "range"},
		{Path: "a.go", Line: 5, Replacement: "overlaps the range"},
		{Path: "a.go", Line: 7, Title: "no suggestion"},
		{Path: "b.go", Line: 1, Replacement: "carried", CarriedFrom: "old"},
		{Path: ".kritika.yaml", Line: 1, Replacement: "own"},
	}, own)
	var lines []string
	for path, fixes := range got {
		for _, f := range fixes {
			lines = append(lines, path+":"+f.Replacement)
		}
	}
	if strings.Join(lines, ",") != "a.go:range,a.go:late" {
		t.Fatalf("applicable = %v", lines)
	}
}

// TestSplice: each fix replaces its lines, keeping how the file ends its
// lines, and one that the file lacks or that changes nothing is left out.
func TestSplice(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		fixes         []review.Finding
		want          string
		done          int
	}{
		{name: "a line", content: "a\nb\nc\n", fixes: []review.Finding{{Line: 2, Replacement: "B"}}, want: "a\nB\nc\n", done: 1},
		{name: "a range to more lines", content: "a\nb\nc\nd\n", fixes: []review.Finding{{Line: 2, EndLine: 3, Replacement: "x\ny\nz"}},
			want: "a\nx\ny\nz\nd\n", done: 1},
		{name: "an insertion, which keeps its line", content: "a\nb\n", fixes: []review.Finding{{Line: 1, Replacement: "a\nnew"}},
			want: "a\nnew\nb\n", done: 1},
		{name: "two fixes in one file", content: "a\nb\nc\n", fixes: []review.Finding{{Line: 1, Replacement: "A"}, {Line: 3, Replacement: "C"}},
			want: "A\nb\nC\n", done: 2},
		{name: "CRLF lines", content: "a\r\nb\r\n", fixes: []review.Finding{{Line: 1, Replacement: "x\ny"}}, want: "x\r\ny\r\nb\r\n", done: 1},
		{name: "a last line without a newline", content: "a\nb", fixes: []review.Finding{{Line: 2, Replacement: "B\nC"}}, want: "a\nB\nC", done: 1},
		{name: "a CRLF file's last line without a newline", content: "a\r\nb", fixes: []review.Finding{{Line: 2, Replacement: "B\nC"}},
			want: "a\r\nB\r\nC", done: 1},
		{name: "an LF line of a file with CRLF lines too", content: "a\r\nb\nc\n", fixes: []review.Finding{{Line: 2, Replacement: "B"}},
			want: "a\r\nB\nc\n", done: 1},
		{name: "a fix that changes nothing in a file with mixed line endings", content: "a\r\nb\nc\n",
			fixes: []review.Finding{{Line: 2, Replacement: "b"}}, want: "a\r\nb\nc\n"},
		{name: "a range whose lines end each their own way", content: "a\r\nb\nc\n", fixes: []review.Finding{{Line: 1, EndLine: 2, Replacement: "A\nB"}},
			want: "A\r\nB\nc\n", done: 1},
		{name: "lines the file lacks", content: "a\n", fixes: []review.Finding{{Line: 2, Replacement: "B"}}, want: "a\n"},
		{name: "a fix that changes nothing", content: "a\nb\n", fixes: []review.Finding{{Line: 2, Replacement: "b"}}, want: "a\nb\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, done := splice(tt.content, tt.fixes)
			if got != tt.want || len(done) != tt.done {
				t.Fatalf("splice = %q with %d fix(es), want %q with %d", got, len(done), tt.want, tt.done)
			}
		})
	}
}

func TestFixesMessage(t *testing.T) {
	got := fixesMessage("abcdef1234", []review.Finding{{Path: "a.go", Line: 3, Title: "Close the body"}})
	if want := fixesHeadline + " of abcdef1\n\n- a.go:3 Close the body\n"; got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

// TestApplyFixesWithholds: nothing is applied, and the forge is not asked,
// where the repository does not ask for it, on a fork's branch, or on a
// closed pull request.
func TestApplyFixesWithholds(t *testing.T) {
	findings := []review.Finding{{Path: "a.go", Line: 1, Replacement: "x"}}
	for _, tt := range []struct {
		name  string
		apply bool
		pr    pullRequest
		note  string
	}{
		{name: "not asked for", pr: pullRequest{headRef: "f", headSHA: "h"}},
		{name: "a fork", apply: true, pr: pullRequest{headRef: "f", headSHA: "h", fork: true},
			note: "suggested fixes are not applied to a pull request from a fork"},
		{name: "a closed pull request", apply: true, pr: pullRequest{headRef: "f", headSHA: "h", closed: "the pull request is closed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pr := tt.pr
			p := &publishPhase{pr: &pr, logger: slog.New(slog.DiscardHandler), client: &approvalForge{},
				settings: configfile.Settings{Review: configfile.Review{Apply: tt.apply}}}
			applied, note := p.applyFixes(t.Context(), findings)
			if applied || note != tt.note {
				t.Fatalf("applyFixes = %v, %q; want nothing and %q", applied, note, tt.note)
			}
		})
	}
}

// TestHeldForFixes: a passing status of a head that fixes go onto is
// pending. A status that does not pass, or one of a head that no fixes go
// onto, stands.
func TestHeldForFixes(t *testing.T) {
	for _, tt := range []struct {
		name      string
		held      bool
		state     forge.StatusState
		wantState forge.StatusState
	}{
		{name: "a pass of a head fixes go onto", held: true, state: forge.StatusSuccess, wantState: forge.StatusPending},
		{name: "a failure of a head fixes go onto", held: true, state: forge.StatusFailure, wantState: forge.StatusFailure},
		{name: "a pass of another head", state: forge.StatusSuccess, wantState: forge.StatusSuccess},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if state, _ := heldForFixes(tt.held, tt.state, "no findings"); state != tt.wantState {
				t.Fatalf("state = %s, want %s", state, tt.wantState)
			}
		})
	}
}
