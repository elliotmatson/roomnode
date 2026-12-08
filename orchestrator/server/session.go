package server

// Admin sessions. The API takes "Authorization: Bearer <token>"; the UI
// keeps the same kind of token in an HttpOnly cookie. Tokens are stored
// hashed in admin_tokens together with who they belong to (the OIDC e-mail,
// or "admin" for the password).
//
// The cookie is SameSite=Lax (so it survives the redirect back from the
// identity provider) and every UI form POST carries a CSRF token derived
// from the session, plus an Origin check. Cookies are Secure when the
// request came over TLS or ROOMNODE_PUBLIC_URL is https (TLS terminated by
// a proxy in front).

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const sessionCookie = "roomnode_admin"

type session struct {
	User      string
	token     string
	viaCookie bool // the browser cookie, not an Authorization header
}

// CSRF is the form token for this session.
func (s session) CSRF() string {
	sum := sha256.Sum256([]byte("roomnode-csrf:" + s.token))
	return hex.EncodeToString(sum[:16])
}

func (s *Server) sessionFrom(r *http.Request) (session, bool) {
	tok := bearer(r)
	viaCookie := false
	if tok == "" {
		if c, err := r.Cookie(sessionCookie); err == nil {
			tok, viaCookie = c.Value, true
		}
	}
	if tok == "" {
		return session{}, false
	}
	var exp, gen, cur int64
	var user string
	// A session is only good for the current generation: "sign out
	// everywhere" bumps it.
	err := s.db.QueryRowContext(r.Context(), `SELECT t.expires_at, t.user, t.gen,
		COALESCE((SELECT CAST(value AS INTEGER) FROM settings WHERE key='session_gen'), 0)
		FROM admin_tokens t WHERE t.hash=?`, hashSecret(tok)).Scan(&exp, &user, &gen, &cur)
	if err != nil || exp <= s.now().Unix() || gen != cur {
		return session{}, false
	}
	if user == "" {
		user = "admin"
	}
	return session{User: user, token: tok, viaCookie: viaCookie}, true
}

func (s *Server) isAdmin(r *http.Request) bool {
	_, ok := s.sessionFrom(r)
	return ok
}

// who names the admin behind a request, for logs and command history.
func (s *Server) who(r *http.Request) string {
	if ss, ok := s.sessionFrom(r); ok {
		return ss.User
	}
	return ""
}

// admin guards the admin API. A Bearer token is enough. The browser cookie
// is accepted too (the UI's scripts use the API's JSON), but then a change
// must also prove it came from this site: a same-site Origin and the
// session's X-CSRF-Token, exactly like a UI form. Otherwise any page on a
// sibling host (every *.ts.net host in a tailnet is "same-site") could make
// the browser send the cookie.
func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ss, ok := s.sessionFrom(r)
		if !ok {
			httpErr(w, http.StatusUnauthorized, "admin login required")
			return
		}
		if ss.viaCookie && r.Method != http.MethodGet && r.Method != http.MethodHead {
			tok := r.Header.Get("X-CSRF-Token")
			if !s.sameOrigin(r) || tok == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(ss.CSRF())) != 1 {
				httpErr(w, http.StatusForbidden, "cross-site request refused: send the X-CSRF-Token header, or use a Bearer token")
				return
			}
		}
		h(w, r)
	}
}

func (s *Server) passwordEnabled() bool { return s.opts.AdminPassword != "" }

func (s *Server) checkPassword(pw string) bool {
	if !s.passwordEnabled() {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(pw), []byte(s.opts.AdminPassword)) == 1
}

// sessionGen is the current session generation.
func (s *Server) sessionGen(ctx context.Context) int64 {
	var g int64
	s.db.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM settings WHERE key='session_gen'`).Scan(&g)
	return g
}

// issueAdminToken creates a session token for user (subject: the OIDC
// "sub", recorded for audit).
func (s *Server) issueAdminToken(ctx context.Context, user, subject string) (string, time.Time, error) {
	tok := randomToken("rna_")
	exp := s.now().Add(s.opts.AdminTokenTTL)
	s.db.ExecContext(ctx, `DELETE FROM admin_tokens WHERE expires_at<?`, s.now().Unix())
	_, err := s.db.ExecContext(ctx, `INSERT INTO admin_tokens(hash,created_at,expires_at,user,subject,gen) VALUES(?,?,?,?,?,?)`,
		hashSecret(tok), s.now().Unix(), exp.Unix(), user, subject, s.sessionGen(ctx))
	return tok, exp, err
}

// signOutEverywhere ends every admin session, this one included: after a
// password change, or when someone leaves the team.
func (s *Server) signOutEverywhere(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES('session_gen','1')
		ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(value AS INTEGER)+1 AS TEXT)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM admin_tokens`); err != nil {
		return err
	}
	return tx.Commit()
}

// loginBodyLimit caps anonymous login posts.
const loginBodyLimit = 64 << 10

// login is the API password login.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if d := s.guard.wait(ip); d > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(d.Round(time.Second)/time.Second)+1))
		httpErr(w, http.StatusTooManyRequests, "too many failed logins; wait "+waitText(d))
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := readJSONLimit(r, &req, loginBodyLimit); err != nil {
		badBody(w, err)
		return
	}
	if !s.checkPassword(req.Password) {
		s.guard.fail(ip)
		httpErr(w, http.StatusUnauthorized, "bad password")
		return
	}
	s.guard.reset(ip)
	tok, exp, err := s.issueAdminToken(r.Context(), "admin", "")
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "expires_at": exp})
}

// secure reports whether cookies must be Secure.
func (s *Server) secure(r *http.Request) bool {
	return r.TLS != nil || strings.HasPrefix(s.opts.PublicURL, "https://")
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, tok string, exp time.Time) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: tok, Path: "/", Expires: exp,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure(r)})
}

// sameOrigin rejects cross-site form posts: if the browser sent an Origin,
// it must be this site (the request's host, or ROOMNODE_PUBLIC_URL).
func (s *Server) sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" || o == "null" && r.Header.Get("Sec-Fetch-Site") == "same-origin" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	if u.Host == r.Host {
		return true
	}
	if pu, err := url.Parse(s.opts.PublicURL); err == nil && pu.Host != "" && pu.Host == u.Host {
		return true
	}
	return false
}

var errCSRF = errors.New("this form has expired; reload the page and try again")

// uiSession is the UI's guard: a GET without a session goes to the login
// page; a POST also needs the session's CSRF token and a same-site Origin.
func (s *Server) uiSession(w http.ResponseWriter, r *http.Request) (session, bool) {
	ss, ok := s.sessionFrom(r)
	if !ok {
		if r.Method == http.MethodGet {
			next := r.URL.RequestURI()
			http.Redirect(w, r, "/ui/login?next="+url.QueryEscape(next), http.StatusSeeOther)
		} else {
			s.uiFail(w, r, http.StatusUnauthorized, "Your session has ended. Please sign in again.")
		}
		return ss, false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		tok := r.Header.Get("X-CSRF-Token")
		if tok == "" {
			tok = r.FormValue("csrf")
		}
		if !s.sameOrigin(r) || subtle.ConstantTimeCompare([]byte(tok), []byte(ss.CSRF())) != 1 {
			s.uiFail(w, r, http.StatusForbidden, errCSRF.Error())
			return ss, false
		}
	}
	return ss, true
}

func safeNext(next string) string {
	if !strings.HasPrefix(next, "/ui/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n") {
		return "/ui/"
	}
	return next
}

// ---- UI login handlers ----

// loginErrors are the messages a redirect may ask the sign-in page to show
// (?error=<code>). Free text from the query is never shown, so nobody can
// put their own words on the real sign-in page.
var loginErrors = map[string]string{
	"expired": "Your session has ended. Please sign in again.",
	"signout": "You were signed out everywhere. Please sign in again.",
}

func (s *Server) uiLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.sessionFrom(r); ok {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	s.renderLogin(w, r, http.StatusOK, loginErrors[r.URL.Query().Get("error")])
}

func (s *Server) uiLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	if !s.sameOrigin(r) {
		s.renderLogin(w, r, http.StatusForbidden, "Please sign in from this page.")
		return
	}
	ip := s.clientIP(r)
	if d := s.guard.wait(ip); d > 0 {
		s.renderLogin(w, r, http.StatusTooManyRequests, "Too many wrong passwords. Wait "+waitText(d)+" and try again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, r, http.StatusBadRequest, "The form could not be read. Please try again.")
		return
	}
	if !s.checkPassword(r.PostFormValue("password")) {
		s.guard.fail(ip)
		s.renderLogin(w, r, http.StatusUnauthorized, "That password isn't right.")
		return
	}
	s.guard.reset(ip)
	tok, exp, err := s.issueAdminToken(r.Context(), "admin", "")
	if err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("admin signed in with the password", "ip", ip)
	s.setSessionCookie(w, r, tok, exp)
	http.Redirect(w, r, safeNext(r.PostFormValue("next")), http.StatusSeeOther)
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure(r)})
}

func (s *Server) uiLogout(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	if _, ok := s.uiSession(w, r); !ok {
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.db.ExecContext(r.Context(), `DELETE FROM admin_tokens WHERE hash=?`, hashSecret(c.Value))
	}
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

// uiLogoutAll is "Sign out everywhere": every browser and API token.
func (s *Server) uiLogoutAll(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	ss, ok := s.uiSession(w, r)
	if !ok {
		return
	}
	if err := s.signOutEverywhere(r.Context()); err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("all admin sessions revoked", "by", ss.User, "ip", s.clientIP(r))
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/ui/login?error=signout", http.StatusSeeOther)
}

func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	if err := s.oidc.start(w, r, safeNext(r.URL.Query().Get("next")), s.secure(r)); err != nil {
		s.log.Error("oidc start", "err", err)
		s.renderLogin(w, r, http.StatusBadGateway, "Couldn't reach the sign-in provider. Try again in a minute, or use the password.")
	}
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	id, next, err := s.oidc.callback(w, r, s.secure(r))
	if err != nil {
		s.log.Warn("oidc sign-in failed", "user", id.User, "sub", id.Subject, "err", err)
		var msg string
		switch {
		case errors.Is(err, ErrOIDCDenied), errors.Is(err, errOIDCState):
			msg = err.Error()
		case errors.Is(err, errOIDCProvider):
			msg = "The sign-in provider didn't let you in. Please try again."
		default: // our own checks of the token; the detail helps whoever fixes the setup
			msg = "Single sign-on didn't work. Please try again. (Details: " + err.Error() + ")"
		}
		s.renderLogin(w, r, http.StatusForbidden, msg)
		return
	}
	tok, exp, err := s.issueAdminToken(r.Context(), id.User, id.Subject)
	if err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("admin signed in", "user", id.User, "sub", id.Subject, "ip", s.clientIP(r))
	s.setSessionCookie(w, r, tok, exp)
	http.Redirect(w, r, safeNext(next), http.StatusSeeOther)
}
