package oidc_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/SoWieMarkus/gokit/oidc"
	"github.com/SoWieMarkus/gokit/oidc/oidctest"
)

const callback = "http://localhost/callback"

type data struct{ ReturnTo string }

func newClient(issuer, secret string) *oidc.Client {
	return oidc.New(oidc.Config{
		Issuer: issuer, ClientID: "app", ClientSecret: secret, RedirectURL: callback, CookieName: "app_sso",
	})
}

// begin starts a login and returns the flow cookie and the URL at the provider.
func begin(t *testing.T, c *oidc.Client) (*http.Cookie, string) {
	t.Helper()
	w := httptest.NewRecorder()
	target, err := c.Begin(w, httptest.NewRequest(http.MethodPost, "/", http.NoBody), data{ReturnTo: "/settings"})
	if err != nil {
		t.Fatal(err)
	}
	return w.Result().Cookies()[0], target
}

// visit opens the provider and returns the query it redirects back with.
func visit(t *testing.T, target string) url.Values {
	t.Helper()
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := browser.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	location, err := res.Location()
	if err != nil {
		t.Fatalf("provider did not redirect: %d", res.StatusCode)
	}
	if !strings.HasPrefix(location.String(), callback) {
		t.Fatalf("unexpected redirect %s", location)
	}
	return location.Query()
}

func finish(c *oidc.Client, cookie *http.Cookie, query url.Values) (oidc.Claims, data, error) {
	r := httptest.NewRequest(http.MethodGet, "/callback?"+query.Encode(), http.NoBody)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	var d data
	claims, err := c.Finish(httptest.NewRecorder(), r, &d)
	return claims, d, err
}

func TestLogin(t *testing.T) {
	t.Parallel()
	p := oidctest.Start(t, "app", "secret")
	p.SetPicture("https://id.example/anna.png")
	c := newClient(p.Issuer, "secret")
	cookie, target := begin(t, c)
	query := visit(t, target)

	claims, d, err := finish(c, cookie, query)
	if err != nil {
		t.Fatal(err)
	}
	if want := (oidc.Claims{Issuer: p.Issuer, Subject: oidctest.Subject("anna"), Username: "anna", Picture: "https://id.example/anna.png"}); claims != want {
		t.Fatalf("got %+v, want %+v", claims, want)
	}
	if d.ReturnTo != "/settings" {
		t.Fatalf("data got lost: %+v", d)
	}
	// The provider accepts a code only once.
	if _, _, err := finish(c, cookie, query); !errors.Is(err, oidc.ErrFailed) {
		t.Fatalf("expected a replay to fail, got %v", err)
	}
}

func TestLoginOfAnotherBrowserIsRejected(t *testing.T) {
	t.Parallel()
	c := newClient(oidctest.Start(t, "app", "secret").Issuer, "secret")
	_, attackerTarget := begin(t, c)
	attackerQuery := visit(t, attackerTarget)
	victimCookie, _ := begin(t, c)

	if _, _, err := finish(c, nil, attackerQuery); !errors.Is(err, oidc.ErrExpired) {
		t.Fatalf("no cookie: got %v", err)
	}
	if _, _, err := finish(c, victimCookie, attackerQuery); !errors.Is(err, oidc.ErrExpired) {
		t.Fatalf("foreign state: got %v", err)
	}
	// Even with the right state, the code belongs to another flow (PKCE, nonce).
	victimCookie, victimTarget := begin(t, c)
	mixed := visit(t, victimTarget)
	mixed.Set("code", attackerQuery.Get("code"))
	if _, _, err := finish(c, victimCookie, mixed); !errors.Is(err, oidc.ErrFailed) {
		t.Fatalf("foreign code: got %v", err)
	}
}

func TestProviderErrors(t *testing.T) {
	t.Parallel()
	p := oidctest.Start(t, "app", "secret")

	c := newClient(p.Issuer, "secret")
	cookie, target := begin(t, c)
	query := visit(t, target)
	query.Del("code")
	query.Set("error", "access_denied")
	if _, d, err := finish(c, cookie, query); !errors.Is(err, oidc.ErrDenied) || d.ReturnTo != "/settings" {
		t.Fatalf("denied: got %v %+v", err, d)
	}

	c = newClient(p.Issuer, "wrong")
	cookie, target = begin(t, c)
	if _, _, err := finish(c, cookie, visit(t, target)); !errors.Is(err, oidc.ErrFailed) {
		t.Fatalf("wrong secret: got %v", err)
	}

	down := httptest.NewServer(nil)
	down.Close()
	if _, err := newClient(down.URL, "secret").Begin(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", http.NoBody), nil); !errors.Is(err, oidc.ErrUnavailable) {
		t.Fatalf("provider down: got %v", err)
	}
}
