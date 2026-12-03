package model

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/home-operations/kritika/internal/tuning"
)

// bearerTransport sends key as a bearer token to the origin of a provider's
// base URL, and to no other. openai-go refuses a key over plain http:// to
// any host but loopback, and the gateway and in-cluster providers are plain
// http://, so the SDK's client holds no key.
type bearerTransport struct {
	base *url.URL
	key  string
	next http.RoundTripper
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if sameOrigin(req.URL, t.base) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", tuning.BearerPrefix+t.key)
	}
	return t.next.RoundTrip(req)
}

// sameOrigin compares as openai-go does when it follows a redirect, so a
// request that it lets through keeps the key.
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// bearerClient is client, http.DefaultClient when nil, with key sent to
// baseURL's origin.
func bearerClient(client *http.Client, baseURL, key string) *http.Client {
	out := http.Client{}
	if client != nil {
		out = *client
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		// option.WithBaseURL fails every request to this URL, so none
		// needs the key.
		return &out
	}
	next := out.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	out.Transport = bearerTransport{base: base, key: key, next: next}
	return &out
}

// withoutUserinfo is baseURL without the credentials in it. openai-go
// refuses them over plain http:// as it refuses a key, and they are never
// sent: the Authorization header takes their place.
func withoutUserinfo(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil || u.User == nil {
		// option.WithBaseURL reports a URL that does not parse.
		return baseURL
	}
	u.User = nil
	return u.String()
}
