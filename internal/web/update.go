package web

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/osupdate"
)

// bootLog shows the system log as plain text: ?boot=previous for the
// start before this one.
func (s *Server) bootLog(w http.ResponseWriter, r *http.Request) {
	if s.o.BootLog == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	out, err := s.o.BootLog(ctx, r.URL.Query().Get("boot") == "previous")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(out)
}

// updateSubmit installs the chosen version (any on the channel list, so
// going back works too).
func (s *Server) updateSubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.Updates == nil {
		http.NotFound(w, r)
		return
	}
	v, link := r.PostFormValue("version"), r.PostFormValue("url")
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var err error
	if link != "" {
		err = s.o.Updates.InstallURL(ctx, link)
	} else {
		err = s.o.Updates.Install(ctx, v)
	}
	if err != nil {
		s.log.Warn("software update not started", "version", v, "err", err)
		p := s.buildPage(r, mustSpec(s, "/system/updates"), nil)
		p.Error = "The update didn't start: " + sentence(err.Error())
		s.render(w, http.StatusBadRequest, "page", p)
		return
	}
	s.log.Info("software update requested on dashboard", "version", v, "ip", auth.ClientIP(r))
	http.Redirect(w, r, "/system/updates?msg=updating", http.StatusSeeOther)
}

// updateUpload saves an uploaded bundle (sent as the request body by
// app.js, with the CSRF token in a header) and installs it.
func (s *Server) updateUpload(w http.ResponseWriter, r *http.Request) {
	if s.o.Updates == nil {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Dir(osupdate.UploadPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		http.Error(w, "can't save the update file", http.StatusInternalServerError)
		return
	}
	f, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		http.Error(w, "can't save the update file", http.StatusInternalServerError)
		return
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, r.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o644)
	}
	if err == nil {
		err = os.Rename(f.Name(), osupdate.UploadPath)
	}
	if err != nil {
		http.Error(w, "the update file didn't arrive whole: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.o.Updates.InstallUploaded(r.Context()); err != nil {
		os.Remove(osupdate.UploadPath)
		http.Error(w, sentence(err.Error()), http.StatusConflict)
		return
	}
	s.log.Info("software update uploaded on dashboard", "ip", auth.ClientIP(r))
	writeJSON(w, http.StatusOK, map[string]string{"next": "/system/updates?msg=updating"})
}

// apiUpdate reports the update in progress (the Device page polls it).
func (s *Server) apiUpdate(w http.ResponseWriter, r *http.Request) {
	if s.o.Updates == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	in := s.o.Updates.Info(ctx, false)
	writeJSON(w, http.StatusOK, map[string]any{"current": in.Current, "job": in.Job})
}

func mustSpec(s *Server, path string) pageSpec {
	sp, _ := s.spec(path)
	return sp
}
