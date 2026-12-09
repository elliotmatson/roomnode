package auth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func init() { hashIterations = 1000 } // keep tests fast

func TestPasswordHash(t *testing.T) {
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(h, "correct horse") || VerifyPassword(h, "wrong horse") {
		t.Fatal("verify mismatch")
	}
	if VerifyPassword("garbage", "x") {
		t.Fatal("garbage hash verified")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("short password accepted")
	}
}

func TestSectionHidesSecretsAndMerges(t *testing.T) {
	a := New(nil)
	if !a.NeedsSetup() {
		t.Fatal("new Auth should need setup")
	}
	if err := a.Set(json.RawMessage(`{"password":"supersecret"}`)); err != nil {
		t.Fatal(err)
	}
	if a.NeedsSetup() || !a.CheckPassword("supersecret") {
		t.Fatal("password not set")
	}
	b, _ := json.Marshal(a.Get())
	if strings.Contains(string(b), "pbkdf2") || strings.Contains(string(b), "password_hash") {
		t.Fatalf("Get leaked hash: %s", b)
	}
	// Absent password keeps it; other fields change.
	if err := a.Set(json.RawMessage(`{"session_hours":2,"password":""}`)); err != nil {
		t.Fatal(err)
	}
	if !a.CheckPassword("supersecret") {
		t.Fatal("blank password cleared it")
	}
	// Persist round-trips through Set on a fresh Auth (store load path).
	p, _ := json.Marshal(a.Persist())
	a2 := New(nil)
	if err := a2.Set(p); err != nil {
		t.Fatal(err)
	}
	if !a2.CheckPassword("supersecret") || a2.Get().(devicePublic).SessionHours != 2 {
		t.Fatal("persisted form did not restore")
	}
	// Invalid input changes nothing.
	if err := a.Set(json.RawMessage(`{"session_hours":-4}`)); err == nil {
		t.Fatal("bad session_hours accepted")
	}
	if err := a.Set(json.RawMessage(`{"password":"short"}`)); err == nil {
		t.Fatal("short password accepted")
	}
	if a.Get().(devicePublic).SessionHours != 2 || !a.CheckPassword("supersecret") {
		t.Fatal("rejected Set changed state")
	}
}

func TestOIDCConfigValidation(t *testing.T) {
	good := Settings{SessionHours: 1, OIDCEnabled: true, OIDCIssuer: "https://id.example.com",
		OIDCClientID: "roomnode", OIDCRedirectURL: "http://10.0.0.5/auth/oidc/callback",
		OIDCAllowedEmails: "a@example.com"}
	if err := ValidateOIDC(good, "s3cret"); err != nil {
		t.Fatalf("good config rejected: %v", err)
	}
	cases := map[string]func(*Settings, *string){
		"http issuer":      func(s *Settings, _ *string) { s.OIDCIssuer = "http://id.example.com" },
		"relative issuer":  func(s *Settings, _ *string) { s.OIDCIssuer = "id.example.com" },
		"no client id":     func(s *Settings, _ *string) { s.OIDCClientID = "" },
		"no secret":        func(_ *Settings, sec *string) { *sec = "" },
		"bad redirect":     func(s *Settings, _ *string) { s.OIDCRedirectURL = "http://10.0.0.5/elsewhere" },
		"no restrictions":  func(s *Settings, _ *string) { s.OIDCAllowedEmails = "" },
		"redirect garbage": func(s *Settings, _ *string) { s.OIDCRedirectURL = "::" },
	}
	for name, mut := range cases {
		s, sec := good, "s3cret"
		mut(&s, &sec)
		if err := ValidateOIDC(s, sec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	loop := good
	loop.OIDCIssuer = "http://127.0.0.1:5556"
	if err := ValidateOIDC(loop, "x"); err != nil {
		t.Errorf("loopback http issuer rejected: %v", err)
	}
	// Through Set: enabling OIDC without a secret fails and changes nothing.
	a := New(nil)
	a.AllowOIDC = true
	if err := a.Set(json.RawMessage(`{"oidc_enabled":true,"oidc_issuer":"https://id.example.com"}`)); err == nil {
		t.Fatal("incomplete OIDC accepted")
	}
	if a.OIDCEnabled() {
		t.Fatal("state changed")
	}
}

func TestSessionsAndMiddleware(t *testing.T) {
	a := New(nil)
	a.Set(json.RawMessage(`{"password":"supersecret"}`))
	protected := a.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, _ := FromContext(r)
		w.Write([]byte("hello " + s.User))
	}))

	// No session: page redirects, API 401.
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("got %d %s", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, httptest.NewRequest("GET", "/api/sections", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("api got %d", rec.Code)
	}

	// Login.
	rec = httptest.NewRecorder()
	if err := a.PasswordLogin(rec, httptest.NewRequest("POST", "/login", nil), "supersecret"); err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie = %+v", cookies)
	}
	c := cookies[0]

	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(c)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Body.String() != "hello admin" {
		t.Fatalf("body %q", rec.Body.String())
	}

	// POST without CSRF is refused; with it, allowed.
	req = httptest.NewRequest("POST", "/x", nil)
	req.AddCookie(c)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no-csrf POST got %d", rec.Code)
	}
	s, _ := a.SessionFor(req)
	req = httptest.NewRequest("POST", "/x", strings.NewReader(url.Values{"csrf_token": {s.CSRF}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(c)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("csrf POST got %d", rec.Code)
	}

	// Expiry.
	a.now = func() time.Time { return time.Now().Add(13 * time.Hour) }
	if _, ok := a.SessionFor(req); ok {
		t.Fatal("session survived expiry")
	}
	a.now = time.Now

	// Logout.
	rec = httptest.NewRecorder()
	a.StartSession(rec, req, "admin")
	c2 := rec.Result().Cookies()[0]
	req = httptest.NewRequest("POST", "/logout", nil)
	req.AddCookie(c2)
	a.Logout(httptest.NewRecorder(), req)
	if _, ok := a.SessionFor(req); ok {
		t.Fatal("session survived logout")
	}
}

func TestPasswordChangeEndsSessions(t *testing.T) {
	a := New(nil)
	a.Set(json.RawMessage(`{"password":"supersecret"}`))
	rec := httptest.NewRecorder()
	a.StartSession(rec, httptest.NewRequest("GET", "/", nil), AdminUser)
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(rec.Result().Cookies()[0])
	a.Set(json.RawMessage(`{"password":"anothersecret"}`))
	if _, ok := a.SessionFor(req); ok {
		t.Fatal("session survived password change")
	}
}

func TestRateLimit(t *testing.T) {
	a := New(nil)
	a.Set(json.RawMessage(`{"password":"supersecret"}`))
	now := time.Now()
	a.limiter.now = func() time.Time { return now }
	req := httptest.NewRequest("POST", "/login", nil)
	req.RemoteAddr = "192.0.2.1:5555"
	for i := 0; i < 5; i++ {
		if err := a.PasswordLogin(httptest.NewRecorder(), req, "nope"); err != ErrBadPassword {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if err := a.PasswordLogin(httptest.NewRecorder(), req, "supersecret"); err != ErrRateLimited {
		t.Fatalf("expected rate limit, got %v", err)
	}
	other := httptest.NewRequest("POST", "/login", nil)
	other.RemoteAddr = "192.0.2.2:5555"
	if err := a.PasswordLogin(httptest.NewRecorder(), other, "supersecret"); err != nil {
		t.Fatalf("other IP blocked: %v", err)
	}
	now = now.Add(16 * time.Minute)
	if err := a.PasswordLogin(httptest.NewRecorder(), req, "supersecret"); err != nil {
		t.Fatalf("not unblocked after window: %v", err)
	}
}

func TestSameOrigin(t *testing.T) {
	r := httptest.NewRequest("POST", "http://dev.local/login", nil)
	if !SameOrigin(r) {
		t.Error("no origin should pass")
	}
	r.Header.Set("Origin", "http://dev.local")
	if !SameOrigin(r) {
		t.Error("same origin rejected")
	}
	r.Header.Set("Origin", "http://evil.example")
	if SameOrigin(r) {
		t.Error("cross origin accepted")
	}
}

// fakeIdP is a minimal OIDC provider for the full-flow test.
type fakeIdP struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	claims map[string]any // extra claims for the next token
	nonce  string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 f.srv.URL,
			"authorization_endpoint": f.srv.URL + "/authorize",
			"token_endpoint":         f.srv.URL + "/token",
			"jwks_uri":               f.srv.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		id, sec, _ := r.BasicAuth()
		if id != "roomnode" || sec != "s3cret" || r.FormValue("code") != "good-code" || r.FormValue("code_verifier") == "" {
			http.Error(w, `{"error":"invalid_grant"}`, 400)
			return
		}
		claims := map[string]any{"iss": f.srv.URL, "aud": "roomnode", "sub": "u1",
			"exp": time.Now().Add(time.Hour).Unix(), "nonce": f.nonce}
		for k, v := range f.claims {
			claims[k] = v
		}
		json.NewEncoder(w).Encode(map[string]string{"id_token": f.sign(claims)})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) sign(claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	sum := sha256.Sum256([]byte(in))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func oidcLogin(t *testing.T, a *Auth, f *fakeIdP, claims map[string]any) (*httptest.ResponseRecorder, string, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := a.OIDCStart(rec, httptest.NewRequest("GET", "/auth/oidc/start", nil), "/sections/auth"); err != nil {
		t.Fatal(err)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	q := loc.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "roomnode" {
		t.Fatalf("bad auth URL %s", loc)
	}
	f.nonce, f.claims = q.Get("nonce"), claims
	cb := httptest.NewRequest("GET", "/auth/oidc/callback?code=good-code&state="+url.QueryEscape(q.Get("state")), nil)
	rec = httptest.NewRecorder()
	next, err := a.OIDCCallback(rec, cb)
	return rec, next, err
}

func TestOIDCFlow(t *testing.T) {
	f := newFakeIdP(t)
	a := New(nil)
	a.AllowOIDC = true
	a.HTTPClient = f.srv.Client()
	u, _ := url.Parse(f.srv.URL)
	set := map[string]any{
		"oidc_enabled": true, "oidc_issuer": "http://" + u.Host, "oidc_client_id": "roomnode",
		"oidc_client_secret": "s3cret", "oidc_redirect_url": "http://dev.local/auth/oidc/callback",
		"oidc_allowed_emails": "boss@example.com", "oidc_allowed_groups": "av-admins",
	}
	b, _ := json.Marshal(set)
	if err := a.Set(b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mustJSON(a.Get()), "s3cret") {
		t.Fatal("client secret leaked in Get")
	}

	rec, next, err := oidcLogin(t, a, f, map[string]any{"email": "boss@example.com", "email_verified": true})
	if err != nil {
		t.Fatal(err)
	}
	if next != "/sections/auth" || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("next=%q cookies=%v", next, rec.Result().Cookies())
	}

	if _, _, err := oidcLogin(t, a, f, map[string]any{"email": "x@example.com", "groups": []string{"av-admins"}}); err != nil {
		t.Fatalf("group login: %v", err)
	}
	if _, _, err := oidcLogin(t, a, f, map[string]any{"email": "x@example.com", "groups": []string{"staff"}}); err != ErrOIDCDenied {
		t.Fatalf("expected denial, got %v", err)
	}
	if _, _, err := oidcLogin(t, a, f, map[string]any{"email": "boss@example.com", "email_verified": false}); err != ErrOIDCDenied {
		t.Fatalf("unverified email allowed: %v", err)
	}
	if _, _, err := oidcLogin(t, a, f, map[string]any{"email": "boss@example.com", "aud": "someone-else"}); err == nil {
		t.Fatal("wrong audience accepted")
	}
	if _, _, err := oidcLogin(t, a, f, map[string]any{"email": "boss@example.com", "nonce": "replayed"}); err == nil {
		t.Fatal("wrong nonce accepted")
	}
	if _, _, err := oidcLogin(t, a, f, map[string]any{"email": "boss@example.com", "exp": time.Now().Add(-time.Hour).Unix()}); err == nil {
		t.Fatal("expired token accepted")
	}
	// Bad state.
	if _, err := a.OIDCCallback(httptest.NewRecorder(), httptest.NewRequest("GET", "/auth/oidc/callback?code=good-code&state=forged", nil)); err == nil {
		t.Fatal("forged state accepted")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Devices ignore single sign-on: old stored OIDC settings load but are
// dropped, and nothing about OIDC is shown or saved.
func TestDeviceIgnoresOIDC(t *testing.T) {
	a := New(nil)
	old := `{"session_hours":3,"password_hash":"","oidc_enabled":true,"oidc_issuer":"https://id.example.com","oidc_client_secret":"s3cret"}`
	if err := a.Set(json.RawMessage(old)); err != nil {
		t.Fatalf("old config with OIDC did not load: %v", err)
	}
	if a.OIDCEnabled() {
		t.Fatal("OIDC enabled on a device")
	}
	for _, v := range []any{a.Get(), a.Persist(), a.Status()} {
		b, _ := json.Marshal(v)
		if strings.Contains(string(b), "oidc") || strings.Contains(string(b), "s3cret") {
			t.Fatalf("OIDC leaked: %s", b)
		}
	}
	for _, f := range a.Fields() {
		if strings.HasPrefix(f.Key, "oidc") || f.Key == "password" {
			t.Fatalf("unexpected field %q", f.Key)
		}
	}
}

func TestCheckCurrent(t *testing.T) {
	a := New(nil)
	a.Set(json.RawMessage(`{"password":"supersecret"}`))
	r := httptest.NewRequest("POST", "/password", nil)
	if err := a.CheckCurrent(r, "supersecret"); err != nil {
		t.Fatal(err)
	}
	if err := a.CheckCurrent(r, "wrong"); err != ErrWrongCurrent {
		t.Fatalf("got %v", err)
	}
}

func TestSessionsSurviveRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sessions.json")
	a := New(nil)
	a.SessionFile = file
	rec := httptest.NewRecorder()
	if _, err := a.StartSession(rec, httptest.NewRequest("GET", "/", nil), AdminUser); err != nil {
		t.Fatal(err)
	}
	cookie := rec.Result().Cookies()[0]
	b, _ := os.ReadFile(file)
	if strings.Contains(string(b), cookie.Value) {
		t.Fatal("session file holds the raw token")
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	b2 := New(nil)
	b2.SessionFile = file
	b2.LoadSessions()
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(cookie)
	if _, ok := b2.SessionFor(req); !ok {
		t.Fatal("login lost across restart")
	}
	// Logging out removes it from the file too.
	b2.Logout(httptest.NewRecorder(), req)
	c := New(nil)
	c.SessionFile = file
	c.LoadSessions()
	if _, ok := c.SessionFor(req); ok {
		t.Fatal("logged-out session came back")
	}
}
