package web

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/store"
)

// NewHTTPServer returns an http.Server for addr with timeouts suited to
// the dashboard and the device APIs, so slow or idle clients can't hold
// connections open. Long-lived handlers (the status WebSocket) hijack the
// connection and set their own deadlines; handlers that move large files
// lengthen theirs (longTransfer).
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
}

// transferTime is how long one large upload or download may take: a
// 4 GB bundle over a slow link, in place of the server's ReadTimeout and
// WriteTimeout.
const transferTime = 30 * time.Minute

// longTransfer gives the request on w transferTime to read its body and
// write its answer. Without it the server's ReadTimeout also cancels the
// request's context once its body has been read.
func longTransfer(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	end := time.Now().Add(transferTime)
	_ = rc.SetReadDeadline(end)
	_ = rc.SetWriteDeadline(end)
}

// longUpload is a request whose body may be large: pictures, an update
// bundle, a presentation bundle.
func longUpload(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost:
		return r.URL.Path == "/media/upload" ||
			strings.HasPrefix(r.URL.Path, presentationsPath+"/") && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data")
	case http.MethodPut:
		return r.URL.Path == "/system/update/bundle" || r.URL.Path == presentationsPath+"/import"
	}
	return false
}

// longUploads lengthens the deadlines of large uploads from a signed-in
// session. It runs before Require, which reads a multipart body for its
// CSRF token, so the handler is too late to do it.
func (s *Server) longUploads(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if longUpload(r) {
			if _, ok := s.o.Auth.SessionFor(r); ok {
				longTransfer(w)
			}
		}
		h.ServeHTTP(w, r)
	})
}

// LoadOrFail loads stored settings and decides whether the device may
// start. A missing file is fine (a new device). A file that can't be read
// or parsed, or a stored value that a critical section (auth, always, and
// any named) rejects, is an error: starting on defaults would mean no
// admin password, and anyone on the network could claim the device
// through first-run setup. Other sections that reject their stored value
// keep defaults and the dashboard shows the problem (Store.LoadErrors).
func LoadOrFail(st *store.Store, critical ...string) error {
	err := st.Load()
	if err == nil {
		return nil
	}
	loadErrs := st.LoadErrors()
	if len(loadErrs) == 0 {
		return fmt.Errorf("settings could not be loaded; refusing to start on defaults (fix or remove the file): %w", err)
	}
	for _, name := range append([]string{"auth"}, critical...) {
		if e, ok := loadErrs[name]; ok {
			return fmt.Errorf("stored %s settings were rejected; refusing to start without them: %w", name, e)
		}
	}
	return nil
}

// hostAllowed is the DNS-rebinding check: the Host header must be an IP
// address, localhost, a single-label name, a .local/.lan/.home.arpa/
// .ts.net name, this device's hostname with any domain, or one of extra.
func hostAllowed(host string, extra []string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil || host == "localhost" || !strings.Contains(host, ".") {
		return true
	}
	for _, suf := range []string{".local", ".lan", ".home.arpa", ".ts.net", ".localhost"} {
		if strings.HasSuffix(host, suf) {
			return true
		}
	}
	if name, err := os.Hostname(); err == nil && name != "" {
		name = strings.ToLower(strings.SplitN(name, ".", 2)[0])
		if strings.SplitN(host, ".", 2)[0] == name {
			return true
		}
	}
	for _, e := range extra {
		if strings.EqualFold(strings.TrimSuffix(e, "."), host) {
			return true
		}
	}
	return false
}

func (s *Server) checkHost(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostAllowed(r.Host, s.o.AllowedHosts) {
			http.Error(w, "This address isn't one this device answers to. Open it by its IP address or name.", http.StatusMisdirectedRequest)
			return
		}
		h.ServeHTTP(w, r)
	})
}
