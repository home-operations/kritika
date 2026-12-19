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
    listenAddr: ":8443"
    tlsCertFile: /certs/tls.crt
    tlsKeyFile: /certs/tls.key
`

func TestRecoveryAuthentication(t *testing.T) {
	t.Setenv("KRITIKA_TEST_RECOVERY_TOKEN", recoveryTestToken)
	t.Setenv("KRITIKA_TEST_TOKEN", "tok")
	f := configfiletest.Load(t, testConfig+"\nauth:"+recoveryConfigFields)
	ts := newTestServerOf(t, "https://kritika.example/base", f)
	for _, tt := range []struct {
		name, path, header      string
		recovery, tls, disabled bool
		want                    int
	}{
		{name: "absent by default", path: recoveryPath, recovery: true, tls: true, disabled: true, want: http.StatusNotFound},
		{name: "no route on dashboard over HTTP", path: recoveryPath, header: "Bearer " + recoveryTestToken, want: http.StatusNotFound},
		{name: "no route on dashboard over HTTPS", path: recoveryPath, header: "Bearer " + recoveryTestToken, tls: true, want: http.StatusNotFound},
		{name: "middleware cannot assert TLS", path: recoveryPath, header: "Bearer " + recoveryTestToken,
			recovery: true, want: http.StatusNotFound},
		{name: "dashboard principal alone", path: recoveryPath, recovery: true, tls: true, want: http.StatusUnauthorized},
		{name: "wrong machine credential", path: recoveryPath, header: "Bearer " + recoveryTestToken + "x", recovery: true, tls: true,
			want: http.StatusUnauthorized},
		{name: "ordinary bearer", path: recoveryPath, header: "Bearer kritika_ordinary", recovery: true, tls: true, want: http.StatusUnauthorized},
		{name: "recovery token cannot read", path: mcpPath, header: "Bearer " + recoveryTestToken, want: http.StatusUnauthorized},
		{name: "only recovery on dedicated listener", path: mcpPath, header: "Bearer " + recoveryTestToken, recovery: true, tls: true,
			want: http.StatusNotFound},
		{name: "valid recovery credential", path: recoveryPath, header: "Bearer " + recoveryTestToken, recovery: true, tls: true,
			want: http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts.srv.recovery = &ReviewRecovery{}
			if tt.disabled {
				ts.srv.current.Set(testFile(t))
				defer ts.srv.current.Set(f)
			}
			ts.h = ts.srv.Handler()
			if tt.recovery {
				ts.h = ts.srv.RecoveryHandler()
			}
			scheme := "http://"
			if tt.tls {
				scheme = "https://"
			}
			req := httptest.NewRequest(http.MethodPost, scheme+"kritika.example/base"+tt.path,
				strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("Forwarded", "proto=https")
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
