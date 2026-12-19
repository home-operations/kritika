package configfile

import (
	"fmt"
	"strings"
	"testing"
)

func TestReviewRecoveryBaseRef(t *testing.T) {
	t.Setenv("TEST_RECOVERY_TOKEN", "kritika_recovery_"+strings.Repeat("x", 43))
	for _, tt := range []struct {
		name, branch string
		valid        bool
	}{
		{name: "nested branch", branch: "release/1.x", valid: true},
		{name: "glob", branch: "release/*"},
		{name: "checkout shorthand", branch: "@{-1}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, err := load(t, fmt.Sprintf(`
auth:
  reviewRecovery:
    token: {env: TEST_RECOVERY_TOKEN}
    author: automation-bot
    baseRef: %q
    repositories: [owner/repo]
`, tt.branch))
			if !tt.valid {
				if err == nil || !strings.Contains(err.Error(), "auth.reviewRecovery.baseRef") {
					t.Fatalf("load error = %v, want an invalid baseRef", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := f.Auth.ReviewRecovery.BaseRef; got != tt.branch {
				t.Errorf("baseRef = %q, want literal %q", got, tt.branch)
			}
		})
	}
}
