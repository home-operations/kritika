package webapi

import (
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/configfile"
)

func TestConfigProblem(t *testing.T) {
	for _, tc := range []struct {
		name, doc string
		// want are parts of the problem, none for no problem.
		want []string
	}{
		{name: "taken whole", doc: "ignore: [docs/**]\n"},
		{name: "does not parse", doc: "ignore: [", want: []string{"the file is ignored: "}},
		{name: "a value dropped", doc: "review:\n  model: q/big\n", want: []string{`review.model "q/big" was dropped`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := configProblem([]byte(tc.doc), configfile.Settings{})
			if (got == "") != (len(tc.want) == 0) {
				t.Fatalf("problem = %q, want %q", got, tc.want)
			}
			for _, part := range tc.want {
				if !strings.Contains(got, part) {
					t.Errorf("problem = %q, want %q in it", got, part)
				}
			}
		})
	}
}
