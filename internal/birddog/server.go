// Package birddog serves the subset of the BirdDog RESTful API 2.0 that the
// Bitfocus Companion "birddog-converters" module uses, so a roomnode can be
// controlled like a BirdDog PLAY decoder.
//
// Calls used by the module (from its source):
//
//	GET  :8080/about      connection check, needs HostName; Format "PLAY"
//	GET  :8080/List       object whose keys are source names
//	GET  :8080/connectTo  {"sourceName": "..."}
//	POST :8080/connectTo  {"sourceName": "..."} -> {"sourceName": "..."}
//	GET  :8080/refresh    rescan sources
//	GET  :8080/reboot     reboot device
//	GET  :8080/restart    restart video
//	ws://:6790/           pushes vid_str_name, src_stat, vid_res, vid_fr, vid_disp
//
// The module (Node's HTTP client) sends no Origin or Sec-Fetch-* headers,
// so the actions stay GET for it. A web page could also make a visitor's
// browser send those GETs (an <img> tag, say); browsers mark such requests
// with Sec-Fetch-Site or Origin, and the actions refuse any request marked
// as coming from another site. The actions also accept POST.
package birddog

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/elliotmatson/roomnode/internal/sources"
)

// Device identity reported by /about.
type Device struct {
	HostName        string
	IPAddress       string
	SerialNumber    string
	FirmwareVersion string
	// Network, if set, is asked for the current address and MAC address
	// on each /about (they can change after boot).
	Network func() (ip, mac string)
}

// Hooks are device actions the API can trigger.
type Hooks struct {
	Refresh func() // rescan NDI sources
	Reboot  func() // reboot the machine
}

// Server implements the HTTP API (port 8080) and status WebSocket (port 6790).
type Server struct {
	dev   Device
	mgr   *sources.Manager
	hooks Hooks
	log   *slog.Logger
}

// New returns a Server.
func New(dev Device, mgr *sources.Manager, hooks Hooks, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{dev: dev, mgr: mgr, hooks: hooks, log: log}
}

// API returns the handler for port 8080. Paths are case-sensitive, matching
// BirdDog firmware (note "/List" with a capital L).
func (s *Server) API() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /about", s.about)
	mux.HandleFunc("GET /List", s.list)
	mux.HandleFunc("GET /connectTo", s.getConnectTo)
	mux.HandleFunc("POST /connectTo", notCrossSite(s.postConnectTo))
	for path, f := range map[string]func() error{
		"/refresh": func() error { s.run(s.hooks.Refresh); return nil },
		"/reboot":  func() error { s.run(s.hooks.Reboot); return nil },
		"/restart": s.mgr.Restart,
	} {
		mux.HandleFunc("GET "+path, notCrossSite(s.action(f)))
		mux.HandleFunc("POST "+path, notCrossSite(s.action(f)))
	}
	return mux
}

func (s *Server) run(f func()) {
	if f != nil {
		go f()
	}
}

// about mirrors a BirdDog PLAY. Companion only needs HostName (connection
// check) and Format "PLAY" (decode mode); the rest match what a PLAY's own
// dashboard shows, for other tools.
func (s *Server) about(w http.ResponseWriter, _ *http.Request) {
	ip, mac := s.dev.IPAddress, ""
	if s.dev.Network != nil {
		if i, m := s.dev.Network(); i != "" {
			ip, mac = i, m
		}
	}
	out := map[string]any{
		"HostName":            s.dev.HostName,
		"IPAddress":           ip,
		"SerialNumber":        s.dev.SerialNumber,
		"FirmwareVersion":     s.dev.FirmwareVersion,
		"Format":              "PLAY", // decode-only model: module skips /operationmode
		"Status":              "Active",
		"NetworkConfigMethod": "DHCP",
	}
	if mac != "" {
		out["MacAddress"] = mac
	}
	writeJSON(w, out)
}

func (s *Server) list(w http.ResponseWriter, _ *http.Request) {
	out := map[string]string{}
	for _, src := range s.mgr.List() {
		out[src.Name] = string(src.Kind)
	}
	writeJSON(w, out)
}

func (s *Server) getConnectTo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"sourceName": s.mgr.Status().Current})
}

func (s *Server) postConnectTo(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SourceName string `json:"sourceName"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.SourceName == "" {
		writeJSON(w, map[string]any{"success": false, "error": "sourceName required"})
		return
	}
	if err := s.mgr.Select(body.SourceName); err != nil {
		msg := err.Error()
		if errors.Is(err, sources.ErrUnknownSource) {
			msg = "unknown source: " + body.SourceName
		}
		s.log.Warn("connectTo failed", "source", body.SourceName, "err", err)
		writeJSON(w, map[string]any{"success": false, "error": msg})
		return
	}
	s.log.Info("source selected", "source", body.SourceName)
	// Companion's module ignores {"success": true} but takes sourceName
	// from any other reply to update its decode_source variable and the
	// "decode source" feedback right away.
	writeJSON(w, map[string]any{"sourceName": body.SourceName})
}

func (s *Server) action(f func() error) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if err := f(); err != nil {
			writeJSON(w, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"success": true})
	}
}

// notCrossSite refuses requests a browser marks as sent from another
// site: Sec-Fetch-Site cross-site or same-site, or an Origin whose host
// isn't this one. Clients that send neither (Companion) are let through.
func notCrossSite(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if crossSite(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func crossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site", "same-site":
		return true
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	u, err := url.Parse(o)
	return err != nil || !strings.EqualFold(u.Host, r.Host)
}

// statusMessage is the WebSocket payload, using BirdDog's key names.
func statusMessage(st sources.Status) map[string]string {
	stat := "No Source"
	if st.Connected {
		stat = "Connected"
	}
	disp := st.Resolution
	if st.FrameRate != "" {
		disp += " " + st.FrameRate
	}
	return map[string]string{
		"vid_str_name": st.Current,
		"src_stat":     stat,
		"vid_res":      st.Resolution,
		"vid_fr":       st.FrameRate,
		"vid_disp":     disp,
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
