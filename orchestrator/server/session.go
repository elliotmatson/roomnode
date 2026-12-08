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
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const sessionCookie = "roomnode_admin"

type session struct {
	User  string
	token string
}

// CSRF is the form token for this session.
func (s session) CSRF() string {
	sum := sha256.Sum256([]byte("roomnode-csrf:" + s.token))
	return hex.EncodeToString(sum[:16])
}

func (s *Server) sessionFrom(r *http.Request) (session, bool) {
	tok := bearer(r)
	if tok == "" {
		if c, err := r.Cookie(sessionCookie); err == nil {
			tok = c.Value
		}
	}
	if tok == "" {
		return session{}, false
	}
	var exp int64
	var user string
	err := s.db.QueryRowContext(r.Context(), `SELECT expires_at,user FROM admin_tokens WHERE hash=?`, hashSecret(tok)).Scan(&exp, &user)
	if err != nil || exp <= s.now().Unix() {
		return session{}, false
	}
	if user == "" {
		user = "admin"
	}
	return session{User: user, token: tok}, true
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

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			httpErr(w, http.StatusUnauthorized, "admin login required")
			return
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

// issueAdminToken creates a session token for user.
func (s *Server) issueAdminToken(ctx context.Context, user string) (string, time.Time, error) {
	tok := randomToken("rna_")
	exp := s.now().Add(s.opts.AdminTokenTTL)
	s.db.ExecContext(ctx, `DELETE FROM admin_tokens WHERE expires_at<?`, s.now().Unix())
	_, err := s.db.ExecContext(ctx, `INSERT INTO admin_tokens(hash,created_at,expires_at,user) VALUES(?,?,?,?)`,
		hashSecret(tok), s.now().Unix(), exp.Unix(), user)
	return tok, exp, err
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// login is the API password login.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !s.limiter.Allow(ip) {
		httpErr(w, http.StatusTooManyRequests, "too many failed logins; wait a few minutes")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil || !s.checkPassword(req.Password) {
		s.limiter.Fail(ip)
		httpErr(w, http.StatusUnauthorized, "bad password")
		return
	}
	s.limiter.Reset(ip)
	tok, exp, err := s.issueAdminToken(r.Context(), "admin")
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

func (s *Server) uiLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.sessionFrom(r); ok {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	s.renderLogin(w, r, http.StatusOK, r.URL.Query().Get("error"))
}

func (s *Server) uiLogin(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(r) {
		s.renderLogin(w, r, http.StatusForbidden, "Please sign in from this page.")
		return
	}
	ip := clientIP(r)
	if !s.limiter.Allow(ip) {
		s.renderLogin(w, r, http.StatusTooManyRequests, "Too many wrong passwords. Wait a few minutes and try again.")
		return
	}
	if !s.checkPassword(r.FormValue("password")) {
		s.limiter.Fail(ip)
		s.renderLogin(w, r, http.StatusUnauthorized, "That password isn't right.")
		return
	}
	s.limiter.Reset(ip)
	tok, exp, err := s.issueAdminToken(r.Context(), "admin")
	if err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("admin signed in with the password", "ip", ip)
	s.setSessionCookie(w, r, tok, exp)
	http.Redirect(w, r, safeNext(r.FormValue("next")), http.StatusSeeOther)
}

func (s *Server) uiLogout(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.uiSession(w, r); !ok {
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.db.ExecContext(r.Context(), `DELETE FROM admin_tokens WHERE hash=?`, hashSecret(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure(r)})
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	if err := s.oidc.start(w, r, safeNext(r.URL.Query().Get("next")), s.secure(r)); err != nil {
		s.log.Error("oidc start", "err", err)
		s.renderLogin(w, r, http.StatusBadGateway, "Couldn't reach the sign-in provider: "+err.Error())
	}
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	user, next, err := s.oidc.callback(w, r, s.secure(r))
	if err != nil {
		s.log.Warn("oidc sign-in failed", "user", user, "err", err)
		s.renderLogin(w, r, http.StatusForbidden, err.Error())
		return
	}
	tok, exp, err := s.issueAdminToken(r.Context(), user)
	if err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("admin signed in", "user", user, "ip", clientIP(r))
	s.setSessionCookie(w, r, tok, exp)
	http.Redirect(w, r, safeNext(next), http.StatusSeeOther)
}
