package server

// A minimal OpenID Connect relying party on the standard library: discovery,
// authorization-code flow with PKCE (S256), state and nonce, and RS256
// ID-token verification against the provider's JWKS.
//
// Copied from internal/auth/oidc.go (the device dashboard's) and adapted for
// the orchestrator's environment-variable configuration, with these fixes:
//   - the state is bound to the browser with a short-lived cookie, so a
//     callback URL from someone else's sign-in can't log you in as them
//     (login CSRF);
//   - "azp" is checked when the token has several audiences;
//   - "nbf" and "iat" are checked as well as "exp";
//   - JWKs are only used if they are RSA signing keys of at least 2048 bits
//     with a sane exponent, and not marked for another algorithm;
//   - discovery is re-fetched after an hour, and the allow-lists also accept
//     whole e-mail domains.

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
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
	"sync"
	"time"
)

// OIDCConfig configures single sign-on for the orchestrator UI.
type OIDCConfig struct {
	Issuer       string // e.g. https://accounts.google.com
	ClientID     string
	ClientSecret string
	RedirectURL  string   // default: PublicURL + "/ui/auth/callback"
	Scopes       []string // default: openid email profile
	ProviderName string   // shown on the sign-in button, e.g. "Google"
	// Who may sign in. At least one list must be set unless AllowAll.
	AllowedEmails  []string
	AllowedDomains []string // e-mail domains, e.g. "example.org"
	AllowedGroups  []string
	GroupsClaim    string // default "groups"
	AllowAll       bool   // anyone the identity provider lets through
	// SkipEmailVerified accepts e-mails from a provider that doesn't send
	// email_verified at all (an explicit false is still refused).
	SkipEmailVerified bool
	HTTPClient        *http.Client
}

func (c *OIDCConfig) validate() error {
	if c.Issuer == "" || c.ClientID == "" {
		return errors.New("oidc: issuer and client ID are required")
	}
	if c.RedirectURL == "" {
		return errors.New("oidc: set ROOMNODE_PUBLIC_URL (or ROOMNODE_OIDC_REDIRECT_URL) so the sign-in callback URL is known")
	}
	if u, err := url.Parse(c.RedirectURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("oidc: bad redirect URL %q", c.RedirectURL)
	}
	if !c.AllowAll && len(c.AllowedEmails)+len(c.AllowedDomains)+len(c.AllowedGroups) == 0 {
		return errors.New("oidc: set ROOMNODE_OIDC_ALLOWED_EMAILS, _DOMAINS or _GROUPS (or ROOMNODE_OIDC_ALLOW_ALL=true)")
	}
	return nil
}

type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`

	fetched time.Time
	keys    map[string]*rsa.PublicKey
	keysAt  time.Time
}

type oidcProvider struct {
	cfg OIDCConfig
	hc  *http.Client
	now func() time.Time
	// stateKey signs the sign-in state cookie. It lives only in memory, so
	// a restart just makes sign-ins in progress start again.
	stateKey []byte

	mu   sync.Mutex
	disc *oidcDiscovery
}

// ErrOIDCDenied is returned when the identity is valid but not allowed.
var ErrOIDCDenied = errors.New("your account is not allowed to manage this fleet; ask an administrator to add it")

// errOIDCProvider is returned when the provider sent the browser back
// with an error instead of a code.
var errOIDCProvider = errors.New("the sign-in provider refused the sign-in")

// errOIDCState is returned when the sign-in state cookie is missing, stale
// or doesn't match.
var errOIDCState = errors.New("this sign-in link has expired or was started in another browser; please try again")

const (
	oidcStateCookie = "roomnode_oidc_state"
	oidcStateTTL    = 10 * time.Minute
)

func newOIDC(cfg OIDCConfig, now func() time.Time) (*oidcProvider, error) {
	cfg.Issuer = strings.TrimSuffix(cfg.Issuer, "/")
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"openid", "email", "profile"}
	} else if !slices.Contains(cfg.Scopes, "openid") {
		cfg.Scopes = append([]string{"openid"}, cfg.Scopes...)
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if cfg.ProviderName == "" {
		cfg.ProviderName = "single sign-on"
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return &oidcProvider{cfg: cfg, hc: hc, now: now, stateKey: key}, nil
}

func (o *oidcProvider) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := o.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

func (o *oidcProvider) discover(ctx context.Context) (*oidcDiscovery, error) {
	o.mu.Lock()
	d := o.disc
	o.mu.Unlock()
	if d != nil && o.now().Sub(d.fetched) < time.Hour {
		return d, nil
	}
	var nd oidcDiscovery
	if err := o.getJSON(ctx, o.cfg.Issuer+"/.well-known/openid-configuration", &nd); err != nil {
		if d != nil {
			return d, nil // keep using the cached metadata
		}
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	if strings.TrimSuffix(nd.Issuer, "/") != o.cfg.Issuer {
		return nil, fmt.Errorf("oidc discovery: issuer mismatch %q", nd.Issuer)
	}
	nd.Issuer = o.cfg.Issuer
	if nd.AuthorizationEndpoint == "" || nd.TokenEndpoint == "" || nd.JWKSURI == "" {
		return nil, errors.New("oidc discovery: incomplete provider metadata")
	}
	nd.fetched = o.now()
	o.mu.Lock()
	// key() updates keys under o.mu, so copy them under it too.
	if d != nil && d.JWKSURI == nd.JWKSURI {
		nd.keys, nd.keysAt = d.keys, d.keysAt
	}
	o.disc = &nd
	o.mu.Unlock()
	return &nd, nil
}

// oidcState is what the state cookie carries. Keeping it in a signed
// cookie rather than a server-side table means anonymous visitors to
// /ui/auth/start can't fill a table and block everyone's sign-in.
type oidcState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"x"`
	Expires  int64  `json:"e"`
}

func (o *oidcProvider) sign(payload string) string {
	m := hmac.New(sha256.New, o.stateKey)
	m.Write([]byte("roomnode-oidc-state:" + payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (o *oidcProvider) sealState(st oidcState) string {
	b, _ := json.Marshal(st)
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + o.sign(p)
}

func (o *oidcProvider) openState(v string) (oidcState, bool) {
	var st oidcState
	p, sig, ok := strings.Cut(v, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(o.sign(p))) {
		return st, false
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil || json.Unmarshal(b, &st) != nil || st.State == "" || o.now().Unix() > st.Expires {
		return st, false
	}
	return st, true
}

// start redirects the browser to the identity provider. next must be a
// local path.
func (o *oidcProvider) start(w http.ResponseWriter, r *http.Request, next string, secure bool) error {
	p, err := o.discover(r.Context())
	if err != nil {
		return err
	}
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		next = "/ui/"
	}
	st := oidcState{State: randomToken(""), Nonce: randomToken(""), Verifier: randomToken(""), Next: next,
		Expires: o.now().Add(oidcStateTTL).Unix()}

	// Bind the state to this browser.
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Value: o.sealState(st), Path: "/ui/auth/", MaxAge: int(oidcStateTTL / time.Second),
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})

	sum := sha256.Sum256([]byte(st.Verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {o.cfg.ClientID},
		"redirect_uri":          {o.cfg.RedirectURL},
		"scope":                 {strings.Join(o.cfg.Scopes, " ")},
		"state":                 {st.State},
		"nonce":                 {st.Nonce},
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

// oidcIdentity is who signed in: User is shown and recorded (the verified
// e-mail, else the subject), Subject is the provider's stable "sub".
type oidcIdentity struct {
	User, Subject string
}

// callback completes a sign-in. It returns the identity and the local path
// to continue to.
func (o *oidcProvider) callback(w http.ResponseWriter, r *http.Request, secure bool) (id oidcIdentity, next string, err error) {
	q := r.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	// The state cookie is single-use either way.
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Path: "/ui/auth/", MaxAge: -1, HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
	if e := q.Get("error"); e != "" {
		// Logged, never shown: the text comes from the query string.
		return id, "", fmt.Errorf("%w: %s %s", errOIDCProvider, clip(e, 100), clip(q.Get("error_description"), 300))
	}
	c, cerr := r.Cookie(oidcStateCookie)
	if cerr != nil {
		return id, "", errOIDCState
	}
	pl, ok := o.openState(c.Value)
	if !ok || state == "" || subtle.ConstantTimeCompare([]byte(pl.State), []byte(state)) != 1 {
		return id, "", errOIDCState
	}
	if code == "" {
		return id, "", errors.New("missing authorization code")
	}
	p, err := o.discover(r.Context())
	if err != nil {
		return id, "", err
	}
	idToken, err := o.exchange(r.Context(), p, code, pl.Verifier)
	if err != nil {
		return id, "", err
	}
	claims, err := o.verify(r.Context(), p, idToken, pl.Nonce)
	if err != nil {
		return id, "", err
	}
	id, err = o.authorize(claims)
	return id, pl.Next, err
}
func (o *oidcProvider) exchange(ctx context.Context, p *oidcDiscovery, code, verifier string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {o.cfg.RedirectURL},
		"code_verifier": {verifier},
		"client_id":     {o.cfg.ClientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if o.cfg.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(o.cfg.ClientID), url.QueryEscape(o.cfg.ClientSecret))
	}
	resp, err := o.hc.Do(req)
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

type oidcJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func (o *oidcProvider) key(ctx context.Context, p *oidcDiscovery, kid string) (*rsa.PublicKey, error) {
	o.mu.Lock()
	k, ok := p.keys[kid]
	fresh := p.keys != nil && o.now().Sub(p.keysAt) < time.Minute
	o.mu.Unlock()
	if ok {
		return k, nil
	}
	if fresh { // don't let unknown kids hammer the provider
		return nil, fmt.Errorf("oidc: unknown signing key %q", kid)
	}
	var set struct {
		Keys []oidcJWK `json:"keys"`
	}
	if err := o.getJSON(ctx, p.JWKSURI, &set); err != nil {
		return nil, fmt.Errorf("oidc jwks: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, j := range set.Keys {
		if j.Kty != "RSA" || (j.Use != "" && j.Use != "sig") || (j.Alg != "" && j.Alg != "RS256") {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(j.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(j.E)
		if err1 != nil || err2 != nil || len(eb) == 0 || len(eb) > 4 {
			continue
		}
		n := new(big.Int).SetBytes(nb)
		e := int(new(big.Int).SetBytes(eb).Int64())
		if n.BitLen() < 2048 || e < 3 || e%2 == 0 {
			continue
		}
		keys[j.Kid] = &rsa.PublicKey{N: n, E: e}
	}
	o.mu.Lock()
	p.keys, p.keysAt = keys, o.now()
	o.mu.Unlock()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("oidc: unknown signing key %q", kid)
}

const oidcLeeway = time.Minute

func (o *oidcProvider) verify(ctx context.Context, p *oidcDiscovery, tok, nonce string) (map[string]any, error) {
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
	pub, err := o.key(ctx, p, hdr.Kid)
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
	auds := audiences(claims["aud"])
	if !slices.Contains(auds, o.cfg.ClientID) {
		return nil, errors.New("oidc: id_token audience mismatch")
	}
	if azp, ok := claims["azp"].(string); (len(auds) > 1 || ok) && azp != o.cfg.ClientID {
		return nil, errors.New("oidc: id_token authorized party mismatch")
	}
	now := o.now()
	exp, ok := numClaim(claims, "exp")
	if !ok {
		return nil, errors.New("oidc: id_token has no exp")
	}
	if now.After(exp.Add(oidcLeeway)) {
		return nil, errors.New("oidc: id_token expired")
	}
	if nbf, ok := numClaim(claims, "nbf"); ok && now.Add(oidcLeeway).Before(nbf) {
		return nil, errors.New("oidc: id_token not valid yet")
	}
	if iat, ok := numClaim(claims, "iat"); ok && now.Add(oidcLeeway).Before(iat) {
		return nil, errors.New("oidc: id_token issued in the future (check the server clock)")
	}
	if n, _ := claims["nonce"].(string); n == "" || subtle.ConstantTimeCompare([]byte(n), []byte(nonce)) != 1 {
		return nil, errors.New("oidc: id_token nonce mismatch")
	}
	return claims, nil
}

func numClaim(claims map[string]any, k string) (time.Time, bool) {
	n, ok := claims[k].(json.Number)
	if !ok {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}

func audiences(aud any) []string {
	switch v := aud.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// emailVerified reads the email_verified claim: true, or the string "true"
// some providers send. Missing counts as unverified unless the provider is
// configured as one that omits it (SkipEmailVerified); an explicit false is
// always unverified.
func (o *oidcProvider) emailVerified(claims map[string]any) bool {
	switch v := claims["email_verified"].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	case nil:
		return o.cfg.SkipEmailVerified
	}
	return false
}

// authorize applies the allow-lists. E-mail and domain rules need an e-mail
// the provider has verified. The recorded user is that verified e-mail;
// otherwise the subject, so nobody can sign their actions with a
// self-chosen address.
func (o *oidcProvider) authorize(claims map[string]any) (oidcIdentity, error) {
	email, _ := claims["email"].(string)
	sub, _ := claims["sub"].(string)
	verified := email != "" && o.emailVerified(claims)
	id := oidcIdentity{User: sub, Subject: sub}
	switch {
	case verified:
		id.User = email
	case email != "" && sub != "":
		id.User = sub + " (says " + email + ", not verified)"
	case email != "":
		id.User = email + " (not verified)"
	}
	if sub == "" && email == "" {
		return id, errors.New("oidc: id_token has neither email nor sub")
	}
	if o.cfg.AllowAll {
		return id, nil
	}
	if verified {
		for _, e := range o.cfg.AllowedEmails {
			if strings.EqualFold(e, email) {
				return id, nil
			}
		}
		if at := strings.LastIndexByte(email, '@'); at > 0 {
			dom := email[at+1:]
			for _, d := range o.cfg.AllowedDomains {
				if strings.EqualFold(strings.TrimPrefix(d, "@"), dom) {
					return id, nil
				}
			}
		}
	}
	var groups []string
	switch g := claims[o.cfg.GroupsClaim].(type) {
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
		if slices.Contains(o.cfg.AllowedGroups, g) {
			return id, nil
		}
	}
	return id, ErrOIDCDenied
}

// splitList splits a comma- or whitespace-separated list.
func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' || r == ';' })
}
