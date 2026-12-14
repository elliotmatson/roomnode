package web

// The phone remote on the room (docs/design/remote.md): /remote/ serves
// the shared phone page (internal/remoteui) to phones paired with a code
// from the TV, and to anyone signed in to this dashboard.

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"time"

	"github.com/elliotmatson/roomnode/internal/remote"
	"github.com/elliotmatson/roomnode/internal/remoteui"
	"github.com/elliotmatson/roomnode/internal/screen"
)

const (
	phonePath   = "/display/remote"
	phoneCookie = "rn_phone"
)

// PhoneRemote wires the phone remote. Every field is required.
type PhoneRemote struct {
	Phones *remote.Phones
	// On is the Phone remote setting.
	On func() bool
	// State is what the room plays (remote.Controller.State).
	State func() remoteui.State
	// Media is a picture's file, for slide thumbnails.
	Media func(sum string) (string, bool)
	// ShowCode puts the pairing code on the TV until until; HideCode
	// takes it off.
	ShowCode func(code string, until time.Time) error
	HideCode func()
	// Zone is the room's time zone.
	Zone func() *time.Location
}

func (s *Server) phoneRoutes(mux *http.ServeMux) {
	if s.o.Phone == nil {
		return
	}
	mux.HandleFunc("GET /remote/{$}", func(w http.ResponseWriter, r *http.Request) { remoteui.ServePage(w) })
	mux.HandleFunc("GET /remote/{asset}", func(w http.ResponseWriter, r *http.Request) {
		if !remoteui.ServeAsset(w, r.PathValue("asset")) {
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("POST /remote/api/pair", s.phonePair)
	mux.HandleFunc("GET /remote/api/state", s.phoneAPI(s.phoneState))
	mux.HandleFunc("POST /remote/api/do", s.phoneAPI(s.phoneDo))
	mux.HandleFunc("GET /remote/api/preview", s.phoneAPI(s.phonePreview))
	mux.HandleFunc("GET /remote/api/media/{sum}", s.phoneAPI(s.phoneMedia))
}

func phoneJSON(w http.ResponseWriter, code int, v any) {
	remoteui.Headers(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func phoneErr(w http.ResponseWriter, code int, msg string, pair bool) {
	phoneJSON(w, code, map[string]any{"error": msg, "pair": pair})
}

// readPhoneJSON reads a small JSON body. Requiring the JSON type means a
// page on another site can't post it without a preflight.
func readPhoneJSON(r *http.Request, v any) error {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return errors.New("the body must be JSON")
	}
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<10)).Decode(v)
}

// phoneWho says who is asking: a signed-in dashboard user ("dashboard"),
// a paired phone ("phone", with its session's end), or nobody.
func (s *Server) phoneWho(r *http.Request) (by string, until time.Time, ok bool) {
	if _, ok := s.o.Auth.SessionFor(r); ok {
		return "dashboard", time.Time{}, true
	}
	c, err := r.Cookie(phoneCookie)
	if err != nil {
		return "", time.Time{}, false
	}
	if end, ok := s.o.Phone.Phones.Check(c.Value); ok {
		return "phone", end, true
	}
	return "", time.Time{}, false
}

type phoneCall struct {
	by    string
	until time.Time
}

func (s *Server) phoneAPI(h func(http.ResponseWriter, *http.Request, phoneCall)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		by, until, ok := s.phoneWho(r)
		on := s.o.Phone.On()
		switch {
		case !ok && !on:
			phoneErr(w, http.StatusForbidden, "The phone remote is off in this room.", false)
			return
		case !ok:
			phoneErr(w, http.StatusUnauthorized, "Pair this phone first.", true)
			return
		case by == "phone" && !on:
			phoneErr(w, http.StatusForbidden, "The phone remote is off in this room.", false)
			return
		}
		h(w, r, phoneCall{by: by, until: until})
	}
}

func (s *Server) phonePair(w http.ResponseWriter, r *http.Request) {
	if !s.o.Phone.On() {
		phoneErr(w, http.StatusForbidden, "The phone remote is off in this room.", false)
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := readPhoneJSON(r, &req); err != nil {
		phoneErr(w, http.StatusBadRequest, "Enter the code shown on the TV.", true)
		return
	}
	tok, end, err := s.o.Phone.Phones.Redeem(req.Code)
	switch {
	case errors.Is(err, remote.ErrNoCode):
		phoneErr(w, http.StatusUnauthorized, "No code is showing. Ask for a new one.", true)
		return
	case err != nil:
		s.log.Info("phone remote: wrong pairing code", "ip", r.RemoteAddr)
		phoneErr(w, http.StatusUnauthorized, "That code isn't right.", true)
		return
	}
	s.o.Phone.HideCode()
	http.SetCookie(w, &http.Cookie{Name: phoneCookie, Value: tok, Path: "/remote/", Expires: end,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil})
	s.log.Info("phone remote: phone paired", "ip", r.RemoteAddr, "until", end.Format(time.RFC3339))
	phoneJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) phoneState(w http.ResponseWriter, r *http.Request, c phoneCall) {
	st := s.o.Phone.State()
	if s.o.Device != nil {
		st.Room = s.o.Device().Hostname
	}
	if c.by == "phone" {
		st.Until = remoteui.UntilText(c.until, time.Now(), s.o.Phone.Zone())
	}
	st.Preview = s.o.Screen != nil
	phoneJSON(w, http.StatusOK, st)
}

func (s *Server) phoneDo(w http.ResponseWriter, r *http.Request, c phoneCall) {
	var req remoteui.Request
	if err := readPhoneJSON(r, &req); err != nil || !remoteui.Actions[req.Action] {
		phoneErr(w, http.StatusBadRequest, "Unknown action.", false)
		return
	}
	a := remote.Action{Action: req.Action, ID: req.ID, Source: req.Source, By: c.by}
	if req.Action == "play" {
		switch req.For {
		case "next":
			a.UntilNext = true
		case "", "0":
		default:
			var m int
			if err := json.Unmarshal([]byte(req.For), &m); err != nil || m < 0 || m > 24*60 {
				phoneErr(w, http.StatusBadRequest, "Pick how long.", false)
				return
			}
			a.Minutes = m
		}
	}
	if err := s.o.Remote(a); err != nil {
		s.log.Warn("phone remote: action failed", "action", a.Action, "by", a.By, "err", err)
		msg := "That didn't work."
		if errors.Is(err, remote.ErrRemoteOff) {
			msg = "The phone remote is off in this room."
		}
		phoneJSON(w, http.StatusOK, map[string]any{"ok": false, "message": msg})
		return
	}
	phoneJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Done."})
}

func (s *Server) phonePreview(w http.ResponseWriter, r *http.Request, _ phoneCall) {
	if s.o.Screen == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	b, err := s.o.Screen(ctx)
	remoteui.Headers(w)
	if err != nil {
		w.Header().Set("Content-Type", "image/svg+xml")
		if errors.Is(err, screen.ErrNoScreen) {
			w.Write([]byte(noScreenSVG))
		} else {
			w.Write([]byte(noPreviewSVG))
		}
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(b)
}

func (s *Server) phoneMedia(w http.ResponseWriter, r *http.Request, _ phoneCall) {
	path, ok := s.o.Phone.Media(r.PathValue("sum"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	remoteui.Headers(w)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	longTransfer(w)
	http.ServeFile(w, r, path)
}

// ---- the dashboard's Phone remote page ----

type phoneView struct {
	On     bool
	Code   string // showing on the TV
	Until  string
	Phones int
}

func (s *Server) phoneView() *phoneView {
	v := &phoneView{On: s.o.Phone.On(), Phones: s.o.Phone.Phones.Count()}
	if code, until, ok := s.o.Phone.Phones.Showing(); ok {
		v.Code, v.Until = code, until.In(s.o.Phone.Zone()).Format("15:04")
	}
	return v
}

func (s *Server) phonePairSubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.Phone == nil {
		http.NotFound(w, r)
		return
	}
	switch r.PostFormValue("op") {
	case "start":
		if !s.o.Phone.On() {
			http.Redirect(w, r, phonePath+"?error=phone-off", http.StatusSeeOther)
			return
		}
		code, until := s.o.Phone.Phones.Start()
		if err := s.o.Phone.ShowCode(code, until); err != nil {
			s.o.Phone.Phones.Stop()
			s.log.Warn("phone remote: showing the code failed", "err", err)
			http.Redirect(w, r, phonePath+"?error=phone-show", http.StatusSeeOther)
			return
		}
	case "stop":
		s.o.Phone.Phones.Stop()
		s.o.Phone.HideCode()
	case "signout":
		s.o.Phone.Phones.SignOutAll()
		s.log.Info("phone remote: every phone signed out")
	}
	http.Redirect(w, r, phonePath, http.StatusSeeOther)
}
