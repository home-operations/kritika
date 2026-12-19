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
    listenAddr: ":8443"
    tlsCertFile: /certs/tls.crt
    tlsKeyFile: /certs/tls.key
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

func TestReviewRecoveryRequiresTLSConfiguration(t *testing.T) {
	t.Setenv("TEST_RECOVERY_TOKEN", "kritika_recovery_"+strings.Repeat("x", 43))
	const config = `
auth:
  reviewRecovery:
    token: {env: TEST_RECOVERY_TOKEN}
    author: automation-bot
    baseRef: main
    repositories: [owner/repo]
`
	for _, tt := range []struct{ name, fields, want string }{
		{"missing address", "", "listenAddr"},
		{"malformed address", "    listenAddr: https://example.com:8443/path\n", "listenAddr"},
		{"missing certificate", "    listenAddr: ':8443'\n    tlsKeyFile: /certs/tls.key\n", "tlsCertFile"},
		{"missing key", "    listenAddr: ':8443'\n    tlsCertFile: /certs/tls.crt\n", "tlsKeyFile"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, config+tt.fields)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("load error = %v, want %s", err, tt.want)
			}
		})
	}
}
