package server

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeIssuer is a minimal OpenID provider: discovery, JWKS, and a token
// endpoint that checks PKCE and returns an id_token for the claims set.
type fakeIssuer struct {
	t   *testing.T
	ts  *httptest.Server
	key *rsa.PrivateKey

	mu       sync.Mutex
	codes    map[string]fakeGrant // code -> grant
	claims   map[string]any       // extra claims for the next token
	tamper   func(map[string]any) // last-minute claim changes
	tokenHit int
}

type fakeGrant struct{ nonce, challenge string }

func newFakeIssuer(t *testing.T) *fakeIssuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{t: t, key: key, codes: map[string]fakeGrant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 f.ts.URL,
			"authorization_endpoint": f.ts.URL + "/authorize",
			"token_endpoint":         f.ts.URL + "/token",
			"jwks_uri":               f.ts.URL + "/jwks",
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		e := big.NewInt(int64(key.E)).Bytes()
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(e),
		}}})
	})
	// The "browser" lands here; we hand out a code bound to the nonce.
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "roomnode" {
			http.Error(w, "bad request", 400)
			return
		}
		code := "code-" + q.Get("state")[:8]
		f.mu.Lock()
		f.codes[code] = fakeGrant{nonce: q.Get("nonce"), challenge: q.Get("code_challenge")}
		f.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		id, secret, ok := r.BasicAuth()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tokenHit++
		g, found := f.codes[r.Form.Get("code")]
		delete(f.codes, r.Form.Get("code"))
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || id != "roomnode" || secret != "s3cret" || !found ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		now := time.Now().Unix()
		c := map[string]any{"iss": f.ts.URL, "aud": "roomnode", "sub": "u1", "iat": now, "exp": now + 300, "nonce": g.nonce}
		for k, v := range f.claims {
			c[k] = v
		}
		if f.tamper != nil {
			f.tamper(c)
		}
		json.NewEncoder(w).Encode(map[string]string{"id_token": f.sign(c)})
	})
	f.ts = httptest.NewServer(mux)
	t.Cleanup(f.ts.Close)
	return f
}

func (f *fakeIssuer) sign(claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// newSSOHarness runs an orchestrator with OIDC only (no password).
func newSSOHarness(t *testing.T, iss *fakeIssuer, cfg OIDCConfig) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	var s *Server
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.Handler().ServeHTTP(w, r) }))
	cfg.Issuer, cfg.ClientID, cfg.ClientSecret = iss.ts.URL, "roomnode", "s3cret"
	var err error
	s, err = New(Options{
		DBPath:     filepath.Join(dir, "o.db"),
		ContentDir: filepath.Join(dir, "content"),
		PublicURL:  ts.URL,
		OIDC:       &cfg,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ts.Close(); s.Close() })
	return s, ts
}

// browser follows redirects across the orchestrator and the fake issuer,
// keeping cookies like a real browser.
func browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func get(t *testing.T, c *http.Client, u string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestOIDCLoginFlow(t *testing.T) {
	iss := newFakeIssuer(t)
	_, ts := newSSOHarness(t, iss, OIDCConfig{AllowedDomains: []string{"example.org"}, ProviderName: "Example"})
	iss.claims = map[string]any{"email": "ana@example.org", "email_verified": true}

	c := browser()
	// Not signed in: the UI sends us to the login page, which offers SSO and no password.
	resp, body := get(t, c, ts.URL+"/ui/groups")
	if resp.Request.URL.Path != "/ui/login" || !strings.Contains(body, "Sign in with Example") || strings.Contains(body, `name="password"`) {
		t.Fatalf("login page: %s %s", resp.Request.URL, body)
	}
	// Start -> provider -> callback -> back to where we were going.
	resp, body = get(t, c, ts.URL+"/ui/auth/start?next=/ui/groups")
	if resp.StatusCode != 200 || resp.Request.URL.Path != "/ui/groups" {
		t.Fatalf("after sign-in: %d %s", resp.StatusCode, resp.Request.URL)
	}
	if !strings.Contains(body, "Signed in as ana@example.org") {
		t.Fatalf("user not shown: %s", body)
	}
	// Sessions record the user.
	u, _ := url.Parse(ts.URL)
	var sess string
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == sessionCookie {
			sess = ck.Value
		}
	}
	if sess == "" {
		t.Fatal("no session cookie")
	}

	// Replaying the callback (code and state are single-use) fails.
	resp, _ = get(t, c, ts.URL+"/ui/auth/callback?code=code-x&state=nope")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("replayed callback: %d", resp.StatusCode)
	}
}

func TestOIDCRejects(t *testing.T) {
	iss := newFakeIssuer(t)
	_, ts := newSSOHarness(t, iss, OIDCConfig{AllowedEmails: []string{"boss@example.org"}, AllowedGroups: []string{"av-team"}})

	try := func(claims map[string]any, tamper func(map[string]any)) (int, string) {
		iss.mu.Lock()
		iss.claims, iss.tamper = claims, tamper
		iss.mu.Unlock()
		resp, body := get(t, browser(), ts.URL+"/ui/auth/start")
		return resp.StatusCode, body
	}
	if code, _ := try(map[string]any{"email": "boss@example.org", "email_verified": true}, nil); code != 200 {
		t.Fatalf("allowed email: %d", code)
	}
	// Some providers send the claim as a string.
	if code, _ := try(map[string]any{"email": "boss@example.org", "email_verified": "true"}, nil); code != 200 {
		t.Fatalf("allowed email, string claim: %d", code)
	}
	if code, _ := try(map[string]any{"email": "x@example.org", "groups": []string{"av-team"}}, nil); code != 200 {
		t.Fatalf("allowed group: %d", code)
	}
	cases := map[string]struct {
		claims map[string]any
		tamper func(map[string]any)
		want   string
	}{
		"not allowed":       {map[string]any{"email": "eve@example.org"}, nil, "not allowed"},
		"unverified email":  {map[string]any{"email": "boss@example.org", "email_verified": false}, nil, "not allowed"},
		"no email_verified": {map[string]any{"email": "boss@example.org"}, nil, "not allowed"},
		"string false":      {map[string]any{"email": "boss@example.org", "email_verified": "false"}, nil, "not allowed"},
		"wrong audience":    {map[string]any{"email": "boss@example.org"}, func(c map[string]any) { c["aud"] = "other" }, "audience"},
		"wrong issuer":      {map[string]any{"email": "boss@example.org"}, func(c map[string]any) { c["iss"] = "https://evil.example" }, "issuer"},
		"expired":           {map[string]any{"email": "boss@example.org"}, func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }, "expired"},
		"wrong nonce":       {map[string]any{"email": "boss@example.org"}, func(c map[string]any) { c["nonce"] = "x" }, "nonce"},
		"wrong azp":         {map[string]any{"email": "boss@example.org"}, func(c map[string]any) { c["azp"] = "other" }, "authorized party"},
	}
	for name, tc := range cases {
		code, body := try(tc.claims, tc.tamper)
		if code != http.StatusForbidden || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d %q", name, code, body)
		}
	}

	// A callback without the state cookie (another browser) is refused.
	c := &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if strings.HasPrefix(r.URL.Path, "/ui/auth/callback") {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	iss.claims, iss.tamper = map[string]any{"email": "boss@example.org"}, nil
	jar, _ := cookiejar.New(nil)
	c.Jar = jar
	resp, _ := get(t, c, ts.URL+"/ui/auth/start")
	cb := resp.Header.Get("Location")
	if cb == "" {
		t.Fatal("no callback redirect")
	}
	resp, body := get(t, &http.Client{}, cb)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "another browser") {
		t.Fatalf("cross-browser callback: %d %s", resp.StatusCode, body)
	}
}

func TestOIDCConfigValidation(t *testing.T) {
	_, err := newOIDC(OIDCConfig{Issuer: "https://x", ClientID: "a", RedirectURL: "https://o/ui/auth/callback"}, time.Now)
	if err == nil || !strings.Contains(err.Error(), "ALLOWED") {
		t.Fatalf("missing allow-list accepted: %v", err)
	}
	_, err = newOIDC(OIDCConfig{Issuer: "https://x", ClientID: "a", AllowAll: true}, time.Now)
	if err == nil {
		t.Fatal("missing redirect URL accepted")
	}
}

// Cookies are Secure when the public URL is https, even though the
// request reached us over plain HTTP (TLS ends at a proxy).
func TestSecureCookieBehindProxy(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{
		DBPath: filepath.Join(dir, "o.db"), ContentDir: filepath.Join(dir, "c"), AdminPassword: "pw",
		PublicURL: "https://fleet.example.ts.net", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", ts.URL+"/ui/login", strings.NewReader("password=pw"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://fleet.example.ts.net")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var found bool
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookie {
			found = true
			if !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode {
				t.Fatalf("cookie flags: %+v", ck)
			}
		}
	}
	if resp.StatusCode != http.StatusSeeOther || !found {
		t.Fatalf("login: %d %v", resp.StatusCode, resp.Cookies())
	}
}
