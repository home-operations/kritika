package webapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/auth"
	"github.com/home-operations/kritika/internal/configfile/configfiletest"
)

const recoveryTestToken = "kritika_recovery_A123456789012345678901234567890123456789012"

const recoveryConfigFields = `
  reviewRecovery:
    token: {env: KRITIKA_TEST_RECOVERY_TOKEN}
    author: automation-bot
    baseRef: main
    repositories: [rc/one]
`

func TestRecoveryAuthentication(t *testing.T) {
	t.Setenv("KRITIKA_TEST_RECOVERY_TOKEN", recoveryTestToken)
	t.Setenv("KRITIKA_TEST_TOKEN", "tok")
	f := configfiletest.Load(t, testConfig+"\nauth:"+recoveryConfigFields)
	ts := newTestServerOf(t, "https://kritika.example/base", f)
	for _, tt := range []struct {
		name, path, header string
		configured         bool
		want               int
	}{
		{"absent by default", recoveryPath, "Bearer " + recoveryTestToken, false, http.StatusNotFound},
		{"dashboard principal alone", recoveryPath, "", true, http.StatusUnauthorized},
		{"wrong machine credential", recoveryPath, "Bearer " + recoveryTestToken + "x", true, http.StatusUnauthorized},
		{"ordinary bearer", recoveryPath, "Bearer kritika_ordinary", true, http.StatusUnauthorized},
		{"recovery token cannot read", mcpPath, "Bearer " + recoveryTestToken, true, http.StatusUnauthorized},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts.srv.recovery = &ReviewRecovery{}
			if !tt.configured {
				ts.srv.current.Set(testFile(t))
				defer ts.srv.current.Set(f)
			}
			ts.h = ts.srv.Handler()
			req := httptest.NewRequest(http.MethodPost, "/base"+tt.path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			req.Header.Set("Authorization", tt.header)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp := ts.as(&auth.Principal{Admin: true}, req)
			if resp.Code != tt.want || resp.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status = %d, cache control = %q; want %d and no-store", resp.Code, resp.Header().Get("Cache-Control"), tt.want)
			}
		})
	}
}
