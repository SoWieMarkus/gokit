// Package oidctest is a small OpenID Connect provider for tests and local
// development. It knows no passwords: never expose it to a network.
package oidctest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	keyID      = "test"
	userCookie = "dev_idp_user"
)

// Provider is an http.Handler that serves the provider under Issuer.
type Provider struct {
	Issuer string
	// Clients maps client ids to their secrets.
	Clients map[string]string
	// Interactive asks for a username in the browser and remembers it.
	// Otherwise everybody is logged in as User.
	Interactive bool

	key *rsa.PrivateKey
	mux *http.ServeMux

	mu      sync.Mutex
	user    string
	picture string
	codes   map[string]grant
	// tokens maps access tokens to usernames.
	tokens map[string]string
}

type grant struct {
	clientID, redirectURI, nonce, challenge, user string
}

// New creates a provider. Subjects are derived from the username.
func New(issuer string, clients map[string]string) (*Provider, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	p := &Provider{
		Issuer: issuer, Clients: clients, key: key, mux: http.NewServeMux(),
		user: "anna", codes: map[string]grant{}, tokens: map[string]string{},
	}
	p.mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	p.mux.HandleFunc("GET /jwks", p.jwks)
	p.mux.HandleFunc("GET /authorize", p.authorize)
	p.mux.HandleFunc("POST /token", p.token)
	p.mux.HandleFunc("GET /userinfo", p.userinfo)
	p.mux.HandleFunc("GET /logout", p.logout)
	return p, nil
}

// Start runs a provider for the duration of a test.
func Start(t *testing.T, clientID, clientSecret string) *Provider {
	t.Helper()
	p, err := New("", map[string]string{clientID: clientSecret})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	p.Issuer = srv.URL
	return p
}

// SetUser changes who is logged in at the provider.
func (p *Provider) SetUser(username string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.user = username
}

// SetPicture changes the URL of the profile picture everybody has. There is
// none by default.
func (p *Provider) SetPicture(target string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.picture = target
}

// Subject of a username.
func Subject(username string) string { return "sub-" + username }

func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) { p.mux.ServeHTTP(w, r) }

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"issuer":                                p.Issuer,
		"authorization_endpoint":                p.Issuer + "/authorize",
		"token_endpoint":                        p.Issuer + "/token",
		"jwks_uri":                              p.Issuer + "/jwks",
		"userinfo_endpoint":                     p.Issuer + "/userinfo",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (p *Provider) jwks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key: p.key.Public(), KeyID: keyID, Algorithm: string(jose.RS256), Use: "sig",
	}}})
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Dev login</title>
<style>body{font:16px system-ui;max-width:20rem;margin:15vh auto;padding:0 1rem}input,button{font:inherit;padding:.5rem;width:100%;box-sizing:border-box;margin-top:.5rem}</style>
<h1>Dev login</h1><p>Log in to <b>{{.Client}}</b>. Any name works.</p>
<form>{{range $k, $v := .Params}}<input type="hidden" name="{{$k}}" value="{{index $v 0}}">{{end}}
<label>Username<input name="user" required autofocus></label><button>Continue</button></form>`))

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect, err := url.Parse(q.Get("redirect_uri"))
	_, known := p.Clients[q.Get("client_id")]
	if err != nil || !known || redirect.Hostname() != "localhost" && redirect.Hostname() != "127.0.0.1" {
		http.Error(w, "unknown client or redirect_uri", http.StatusBadRequest)
		return
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("state") == "" {
		http.Error(w, "state and PKCE are required", http.StatusBadRequest)
		return
	}

	p.mu.Lock()
	user := p.user
	p.mu.Unlock()
	if p.Interactive {
		user = q.Get("user")
		if cookie, err := r.Cookie(userCookie); err == nil && user == "" {
			user = cookie.Value
		}
		if user == "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_ = loginPage.Execute(w, map[string]any{"Client": q.Get("client_id"), "Params": q})
			return
		}
		http.SetCookie(w, &http.Cookie{Name: userCookie, Value: user, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode}) //nolint:gosec // local http only
	}

	code := rand.Text()
	p.mu.Lock()
	p.codes[code] = grant{
		clientID: q.Get("client_id"), redirectURI: q.Get("redirect_uri"),
		nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), user: user,
	}
	p.mu.Unlock()
	back := redirect.Query()
	back.Set("code", code)
	back.Set("state", q.Get("state"))
	redirect.RawQuery = back.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound) //nolint:gosec // limited to localhost above
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	code := r.PostFormValue("code")
	p.mu.Lock()
	g, found := p.codes[code]
	delete(p.codes, code)
	p.mu.Unlock()

	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	want, known := p.Clients[id]
	if !known || want != secret || !found || g.clientID != id || g.redirectURI != r.PostFormValue("redirect_uri") ||
		g.challenge != base64.RawURLEncoding.EncodeToString(sum[:]) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"error": "invalid_grant"})
		return
	}

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: p.key, KeyID: keyID}}, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	now := time.Now()
	// The username is left out on purpose: it is in the userinfo.
	idToken, err := jwt.Signed(signer).Claims(map[string]any{
		"iss": p.Issuer, "sub": Subject(g.user), "aud": id, "nonce": g.nonce,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}).Serialize()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	access := rand.Text()
	p.mu.Lock()
	p.tokens[access] = g.user
	p.mu.Unlock()
	writeJSON(w, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "id_token": idToken})
}

func (p *Provider) userinfo(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	user, ok := p.tokens[trimBearer(r.Header.Get("Authorization"))]
	picture := p.picture
	p.mu.Unlock()
	if !ok {
		http.Error(w, "unknown token", http.StatusUnauthorized)
		return
	}
	claims := map[string]string{"sub": Subject(user), "preferred_username": user}
	if picture != "" {
		claims["picture"] = picture
	}
	writeJSON(w, claims)
}

func (p *Provider) logout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: userCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode}) //nolint:gosec // local http only
	_, _ = w.Write([]byte("logged out"))
}

func trimBearer(header string) string {
	const prefix = "Bearer "
	if len(header) < len(prefix) {
		return ""
	}
	return header[len(prefix):]
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
