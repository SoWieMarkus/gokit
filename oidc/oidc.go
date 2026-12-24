// Package oidc logs users in through an external OpenID Connect provider
// (authorization code flow with PKCE, state and nonce).
//
// The package only proves who the user is. Accounts and sessions stay in the
// service: Begin returns the URL the browser has to open, Finish handles the
// way back and returns the verified Claims.
package oidc

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/SoWieMarkus/gokit/apperr"
)

const (
	// flowTTL is how long a user may take to log in at the provider.
	flowTTL = 10 * time.Minute
	// requestTimeout limits every request to the provider.
	requestTimeout = 10 * time.Second
	// maxCookieSize is what browsers are guaranteed to store.
	maxCookieSize = 4000
)

var (
	ErrUnavailable = apperr.New(apperr.KindBadGateway, "sso_unavailable", "the login provider is not reachable")
	ErrExpired     = apperr.New(apperr.KindInvalid, "sso_expired", "the login took too long or was started in another browser")
	ErrDenied      = apperr.New(apperr.KindForbidden, "sso_denied", "the login provider rejected the login")
	ErrFailed      = apperr.New(apperr.KindBadGateway, "sso_failed", "the login provider sent an invalid answer")
)

type Config struct {
	// Issuer is the URL of the provider, without /.well-known.
	Issuer       string
	ClientID     string
	ClientSecret string
	// RedirectURL is the callback of the service. It must be registered at
	// the provider.
	RedirectURL string
	// CookieName of the short lived cookie that ties the way back to the
	// browser that started the login. With SecureCookies it gets the __Host-
	// prefix.
	CookieName    string
	SecureCookies bool
}

// Claims identify a user at the provider. Only Issuer and Subject together
// are a stable identity, never match accounts by Username.
type Claims struct {
	Issuer  string
	Subject string
	// Username the user has at the provider, may be empty.
	Username string
	// Picture is the URL of the profile picture, may be empty. Users can
	// choose it at some providers, so do not trust where it points to.
	Picture string
}

// Client talks to one provider. Create it with New.
type Client struct {
	cfg  Config
	http *http.Client

	mu       sync.Mutex
	provider *gooidc.Provider
}

// New does not contact the provider yet, so the service also starts while the
// provider is down.
func New(cfg Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: requestTimeout}}
}

// flow is the content of the cookie.
type flow struct {
	State    string          `json:"s"`
	Nonce    string          `json:"n"`
	Verifier string          `json:"v"`
	Expires  int64           `json:"e"`
	Data     json.RawMessage `json:"d"`
}

// Begin starts a login and returns the URL the browser has to open. data comes
// back from Finish. It is stored in a cookie the user could change, so check
// it like any other input.
func (c *Client) Begin(w http.ResponseWriter, r *http.Request, data any) (string, error) {
	oauth, _, err := c.connect(r.Context())
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return "", fmt.Errorf("encode login data: %w", err)
	}
	f := flow{
		State:    rand.Text(),
		Nonce:    rand.Text(),
		Verifier: oauth2.GenerateVerifier(),
		Expires:  time.Now().Add(flowTTL).Unix(),
		Data:     raw,
	}
	encoded, err := json.Marshal(f)
	if err != nil {
		return "", fmt.Errorf("encode login flow: %w", err)
	}
	value := base64.RawURLEncoding.EncodeToString(encoded)
	if len(value) > maxCookieSize {
		return "", apperr.Invalid("sso_data_too_long", "the login request is too long")
	}
	c.setCookie(w, value, int(flowTTL.Seconds()))
	return oauth.AuthCodeURL(f.State, gooidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)), nil
}

// Finish handles the redirect back from the provider. It fills data as soon as
// the request belongs to a login of this browser, also when the login failed
// afterwards, so the caller knows where to send the user.
func (c *Client) Finish(w http.ResponseWriter, r *http.Request, data any) (Claims, error) {
	cookie, err := r.Cookie(c.cookieName())
	if err != nil {
		return Claims{}, ErrExpired
	}
	// A flow can only be used once.
	c.setCookie(w, "", -1)

	var f flow
	encoded, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || json.Unmarshal(encoded, &f) != nil || f.State == "" {
		return Claims{}, ErrExpired
	}
	query := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(f.State)) != 1 || time.Now().Unix() > f.Expires {
		return Claims{}, ErrExpired
	}
	if err := json.Unmarshal(f.Data, data); err != nil {
		return Claims{}, ErrExpired
	}
	if code := query.Get("error"); code != "" {
		slog.WarnContext(r.Context(), "login provider returned an error", "error", code, "description", query.Get("error_description"))
		return Claims{}, ErrDenied
	}

	oauth, provider, err := c.connect(r.Context())
	if err != nil {
		return Claims{}, err
	}
	claims, err := c.exchange(gooidc.ClientContext(r.Context(), c.http), oauth, provider, query.Get("code"), f)
	if err != nil {
		slog.ErrorContext(r.Context(), "login through provider failed", "error", err)
		return Claims{}, ErrFailed
	}
	return claims, nil
}

func (c *Client) exchange(ctx context.Context, oauth *oauth2.Config, provider *gooidc.Provider, code string, f flow) (Claims, error) {
	token, err := oauth.Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return Claims{}, fmt.Errorf("exchange code: %w", err)
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		return Claims{}, errors.New("token response has no id_token")
	}
	idToken, err := provider.VerifierContext(ctx, &gooidc.Config{ClientID: c.cfg.ClientID}).Verify(ctx, raw)
	if err != nil {
		return Claims{}, fmt.Errorf("verify id token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(f.Nonce)) != 1 {
		return Claims{}, errors.New("nonce does not match")
	}
	if idToken.Subject == "" {
		return Claims{}, errors.New("id token has no subject")
	}

	var profile struct {
		Username string `json:"preferred_username"`
		Picture  string `json:"picture"`
	}
	if err := idToken.Claims(&profile); err != nil {
		return Claims{}, fmt.Errorf("read claims: %w", err)
	}
	claims := Claims{Issuer: idToken.Issuer, Subject: idToken.Subject, Username: profile.Username, Picture: profile.Picture}
	if (claims.Username == "" || claims.Picture == "") && provider.UserInfoEndpoint() != "" {
		// Some providers only put the profile into the userinfo endpoint.
		err := addUserInfo(ctx, provider, token, &claims)
		if err != nil && claims.Username == "" {
			return Claims{}, err
		}
		if err != nil {
			// Nobody should be locked out because of a missing picture.
			slog.WarnContext(ctx, "login without the profile picture", "error", err)
		}
	}
	return claims, nil
}

// addUserInfo fills what the id token did not say about the user.
func addUserInfo(ctx context.Context, provider *gooidc.Provider, token *oauth2.Token, claims *Claims) error {
	info, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
	if err != nil {
		return fmt.Errorf("get userinfo: %w", err)
	}
	if info.Subject != claims.Subject {
		return errors.New("userinfo belongs to another user")
	}
	var profile struct {
		Username string `json:"preferred_username"`
		Picture  string `json:"picture"`
	}
	if err := info.Claims(&profile); err != nil {
		return fmt.Errorf("read userinfo: %w", err)
	}
	claims.Username = cmp.Or(claims.Username, profile.Username)
	claims.Picture = cmp.Or(claims.Picture, profile.Picture)
	return nil
}

// connect loads the provider's configuration once and keeps it. Failures are
// not kept, the next login tries again.
func (c *Client) connect(ctx context.Context) (*oauth2.Config, *gooidc.Provider, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.provider == nil {
		provider, err := gooidc.NewProvider(gooidc.ClientContext(ctx, c.http), c.cfg.Issuer)
		if err != nil {
			slog.ErrorContext(ctx, "login provider is not reachable", "issuer", c.cfg.Issuer, "error", err)
			return nil, nil, ErrUnavailable
		}
		c.provider = provider
	}
	return &oauth2.Config{
		ClientID:     c.cfg.ClientID,
		ClientSecret: c.cfg.ClientSecret,
		Endpoint:     c.provider.Endpoint(),
		RedirectURL:  c.cfg.RedirectURL,
		Scopes:       []string{gooidc.ScopeOpenID, "profile"},
	}, c.provider, nil
}

func (c *Client) cookieName() string {
	if c.cfg.SecureCookies {
		return "__Host-" + c.cfg.CookieName
	}
	return c.cfg.CookieName
}

func (c *Client) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure is only off for local http development
		Name:     c.cookieName(),
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   c.cfg.SecureCookies,
		// Lax, because the provider redirects back from another site.
		SameSite: http.SameSiteLaxMode,
	})
}
