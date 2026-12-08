package auth

// A minimal OpenID Connect relying party built on the standard library:
// discovery, authorization-code flow with PKCE (S256), state and nonce,
// and RS256 ID-token verification against the provider's JWKS. It covers
// the common providers (Google, Entra ID, Okta, Authentik, Keycloak,
// Authelia). ES256/EdDSA-signed ID tokens are not supported yet.

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type discovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`

	keys   map[string]*rsa.PublicKey
	keysAt time.Time
}

type pendingLogin struct {
	nonce    string
	verifier string
	next     string
	expires  time.Time
}

type oidcState struct {
	provider *discovery
	pending  map[string]pendingLogin
}

// ErrOIDCDisabled is returned when SSO is not configured.
var ErrOIDCDisabled = errors.New("single sign-on is not enabled")

// ErrOIDCDenied is returned when the identity is valid but not allowed.
var ErrOIDCDenied = errors.New("your account is not allowed to manage this device")

func (a *Auth) oidcSettings() (Settings, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.set.OIDCEnabled {
		return Settings{}, "", ErrOIDCDisabled
	}
	return a.set, a.secret, nil
}

func (a *Auth) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

func (a *Auth) discover(ctx context.Context, issuer string) (*discovery, error) {
	a.mu.Lock()
	p := a.oidc.provider
	a.mu.Unlock()
	if p != nil && p.Issuer == strings.TrimSuffix(issuer, "/") {
		return p, nil
	}
	var d discovery
	if err := a.getJSON(ctx, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", &d); err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	if strings.TrimSuffix(d.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
		return nil, fmt.Errorf("oidc discovery: issuer mismatch %q", d.Issuer)
	}
	d.Issuer = strings.TrimSuffix(d.Issuer, "/")
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" || d.JWKSURI == "" {
		return nil, errors.New("oidc discovery: incomplete provider metadata")
	}
	a.mu.Lock()
	a.oidc.provider = &d
	a.mu.Unlock()
	return &d, nil
}

// OIDCStart redirects the browser to the identity provider. next is where
// to send the user after login (must be a local path).
func (a *Auth) OIDCStart(w http.ResponseWriter, r *http.Request, next string) error {
	set, _, err := a.oidcSettings()
	if err != nil {
		return err
	}
	p, err := a.discover(r.Context(), set.OIDCIssuer)
	if err != nil {
		return err
	}
	state, err1 := randToken()
	nonce, err2 := randToken()
	verifier, err3 := randToken()
	if err := errors.Join(err1, err2, err3); err != nil {
		return err
	}
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/"
	}
	a.mu.Lock()
	if a.oidc.pending == nil {
		a.oidc.pending = map[string]pendingLogin{}
	}
	now := a.now()
	for k, v := range a.oidc.pending {
		if now.After(v.expires) {
			delete(a.oidc.pending, k)
		}
	}
	if len(a.oidc.pending) > 1000 {
		a.mu.Unlock()
		return errors.New("too many pending sign-ins")
	}
	a.oidc.pending[state] = pendingLogin{nonce: nonce, verifier: verifier, next: next, expires: now.Add(10 * time.Minute)}
	a.mu.Unlock()

	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {set.OIDCClientID},
		"redirect_uri":          {set.OIDCRedirectURL},
		"scope":                 {"openid email profile"},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(p.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	http.Redirect(w, r, p.AuthorizationEndpoint+sep+q.Encode(), http.StatusFound)
	return nil
}

// OIDCCallback completes the login: checks state, exchanges the code,
// verifies the ID token and the allow-lists, then starts a session. It
// returns the local path to redirect to.
func (a *Auth) OIDCCallback(w http.ResponseWriter, r *http.Request) (string, error) {
	set, secret, err := a.oidcSettings()
	if err != nil {
		return "", err
	}
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		return "", fmt.Errorf("identity provider returned error: %s", e)
	}
	state, code := q.Get("state"), q.Get("code")
	a.mu.Lock()
	pl, ok := a.oidc.pending[state]
	delete(a.oidc.pending, state)
	a.mu.Unlock()
	if !ok || state == "" || a.now().After(pl.expires) {
		return "", errors.New("sign-in expired or invalid state; please try again")
	}
	if code == "" {
		return "", errors.New("missing authorization code")
	}
	p, err := a.discover(r.Context(), set.OIDCIssuer)
	if err != nil {
		return "", err
	}
	idToken, err := a.exchange(r.Context(), p, set, secret, code, pl.verifier)
	if err != nil {
		return "", err
	}
	claims, err := a.verifyIDToken(r.Context(), p, set.OIDCClientID, idToken, pl.nonce)
	if err != nil {
		return "", err
	}
	user, err := authorize(set, claims)
	if err != nil {
		a.log.Warn("oidc login denied", "user", user)
		return "", err
	}
	if _, err := a.StartSession(w, r, user); err != nil {
		return "", err
	}
	a.log.Info("oidc login", "user", user)
	return pl.next, nil
}

func (a *Auth) exchange(ctx context.Context, p *discovery, set Settings, secret, code, verifier string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {set.OIDCRedirectURL},
		"code_verifier": {verifier},
		"client_id":     {set.OIDCClientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(set.OIDCClientID), url.QueryEscape(secret))
	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("oidc token exchange: %w", err)
	}
	defer resp.Body.Close()
	var tr struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return "", fmt.Errorf("oidc token exchange: %s: %w", resp.Status, err)
	}
	if resp.StatusCode != http.StatusOK || tr.IDToken == "" {
		return "", fmt.Errorf("oidc token exchange failed: %s %s", resp.Status, tr.Error)
	}
	return tr.IDToken, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func (a *Auth) key(ctx context.Context, p *discovery, kid string) (*rsa.PublicKey, error) {
	a.mu.Lock()
	k, ok := p.keys[kid]
	fresh := a.now().Sub(p.keysAt) < time.Minute
	a.mu.Unlock()
	if ok {
		return k, nil
	}
	if fresh && p.keys != nil {
		return nil, fmt.Errorf("oidc: unknown signing key %q", kid)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := a.getJSON(ctx, p.JWKSURI, &set); err != nil {
		return nil, fmt.Errorf("oidc jwks: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, j := range set.Keys {
		if j.Kty != "RSA" {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(j.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(j.E)
		if err1 != nil || err2 != nil || len(eb) > 4 {
			continue
		}
		e := int(new(big.Int).SetBytes(eb).Int64())
		keys[j.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}
	}
	a.mu.Lock()
	p.keys, p.keysAt = keys, a.now()
	a.mu.Unlock()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("oidc: unknown signing key %q", kid)
}

func (a *Auth) verifyIDToken(ctx context.Context, p *discovery, clientID, tok, nonce string) (map[string]any, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("oidc: malformed id_token")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(hb, &hdr) != nil {
		return nil, errors.New("oidc: malformed id_token header")
	}
	if hdr.Alg != "RS256" {
		return nil, fmt.Errorf("oidc: unsupported id_token alg %q (only RS256)", hdr.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("oidc: malformed id_token signature")
	}
	pub, err := a.key(ctx, p, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return nil, errors.New("oidc: bad id_token signature")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("oidc: malformed id_token payload")
	}
	claims := map[string]any{}
	dec := json.NewDecoder(strings.NewReader(string(pb)))
	dec.UseNumber()
	if err := dec.Decode(&claims); err != nil {
		return nil, errors.New("oidc: malformed id_token payload")
	}
	if iss, _ := claims["iss"].(string); strings.TrimSuffix(iss, "/") != p.Issuer {
		return nil, errors.New("oidc: id_token issuer mismatch")
	}
	if !audContains(claims["aud"], clientID) {
		return nil, errors.New("oidc: id_token audience mismatch")
	}
	exp, ok := claims["exp"].(json.Number)
	if !ok {
		return nil, errors.New("oidc: id_token has no exp")
	}
	expi, err := exp.Int64()
	if err != nil || a.now().After(time.Unix(expi, 0).Add(time.Minute)) {
		return nil, errors.New("oidc: id_token expired")
	}
	if n, _ := claims["nonce"].(string); n == "" || n != nonce {
		return nil, errors.New("oidc: id_token nonce mismatch")
	}
	return claims, nil
}

func audContains(aud any, id string) bool {
	switch v := aud.(type) {
	case string:
		return v == id
	case []any:
		for _, x := range v {
			if s, _ := x.(string); s == id {
				return true
			}
		}
	}
	return false
}

// authorize applies the email/group allow-lists. It returns the user name
// (email if present, else subject).
func authorize(set Settings, claims map[string]any) (string, error) {
	email, _ := claims["email"].(string)
	sub, _ := claims["sub"].(string)
	user := email
	if user == "" {
		user = sub
	}
	verified := true
	if v, ok := claims["email_verified"].(bool); ok {
		verified = v
	}
	if email != "" && verified {
		for _, e := range splitList(set.OIDCAllowedEmails) {
			if strings.EqualFold(e, email) {
				return user, nil
			}
		}
	}
	allowedGroups := splitList(set.OIDCAllowedGroups)
	var groups []string
	switch g := claims[set.OIDCGroupsClaim].(type) {
	case []any:
		for _, x := range g {
			if s, ok := x.(string); ok {
				groups = append(groups, s)
			}
		}
	case string:
		groups = splitList(g)
	}
	for _, g := range groups {
		if slices.Contains(allowedGroups, g) {
			return user, nil
		}
	}
	return user, ErrOIDCDenied
}
