package web

// The Tailscale page's connection card: Connect (logging in through the
// browser, or with an auth key), waiting for the login or the admin's
// approval, connected, and Disconnect. The rest of the add-on's settings
// are the ordinary form below it.

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/elliotmatson/roomnode/internal/auth"
)

// tailscaleView is the connection card.
type tailscaleView struct {
	// State: off, starting, login, approval or connected.
	State    string
	LoginURL string
	Name     string   // e.g. room-101.tailnet.ts.net
	IPs      []string // Tailscale addresses
	Shared   []sharedView
	HasKey   bool // an auth key is saved
}

type sharedView struct {
	Name, URL string
	Public    bool
}

// tailscaleState reads the add-on's settings and status.
func (s *Server) tailscaleState() *tailscaleView {
	sec, ok := s.o.Store.Section("tailscale")
	if !ok {
		return nil
	}
	v := &tailscaleView{State: "off"}
	val := toMap(sec.Get())
	if k, _ := val["auth_key"].(string); k != "" {
		v.HasKey = true
	}
	if on, _ := val["enabled"].(bool); !on {
		return v
	}
	st := toMap(sec.Status())
	x, _ := st["extra"].(map[string]any)
	state, _ := x["backend_state"].(string)
	login, _ := x["login_url"].(string)
	switch {
	case state == "Running":
		v.State = "connected"
	case state == "NeedsMachineAuth":
		v.State = "approval"
	case strings.HasPrefix(login, "https://"):
		v.State, v.LoginURL = "login", login
	default:
		v.State = "starting"
	}
	name, _ := x["dns_name"].(string)
	v.Name = strings.TrimSuffix(name, ".")
	if ips, ok := x["ips"].([]any); ok {
		for _, ip := range ips {
			if s, ok := ip.(string); ok {
				v.IPs = append(v.IPs, s)
			}
		}
	}
	if sh, ok := x["shared"].([]any); ok {
		for _, e := range sh {
			m, _ := e.(map[string]any)
			n, _ := m["name"].(string)
			u, _ := m["url"].(string)
			pub, _ := m["public"].(bool)
			if strings.HasPrefix(u, "https://") {
				v.Shared = append(v.Shared, sharedView{Name: n, URL: u, Public: pub})
			}
		}
	}
	return v
}

// tailscaleConnect turns Tailscale on (with an auth key, if one was
// typed). Pressed again while not connected, it starts over, for a fresh
// login link.
func (s *Server) tailscaleConnect(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.o.Store.Section("tailscale")
	if !ok {
		http.NotFound(w, r)
		return
	}
	val := toMap(sec.Get())
	if key := strings.TrimSpace(r.PostFormValue("auth_key")); key != "" {
		val["auth_key"] = key
	}
	if on, _ := val["enabled"].(bool); on {
		if st := s.tailscaleState(); st != nil && st.State != "connected" {
			off := map[string]any{}
			for k, v := range val {
				off[k] = v
			}
			off["enabled"] = false
			b, _ := json.Marshal(off)
			s.o.Store.Set("tailscale", b)
		}
	}
	val["enabled"] = true
	b, _ := json.Marshal(val)
	if err := s.o.Store.Set("tailscale", b); err != nil {
		s.log.Warn("tailscale connect", "err", err)
		http.Redirect(w, r, "/settings/tailscale?error=ts-connect", http.StatusSeeOther)
		return
	}
	s.log.Info("tailscale connect on dashboard", "ip", auth.ClientIP(r))
	http.Redirect(w, r, "/settings/tailscale", http.StatusSeeOther)
}

// tailscaleDisconnect turns Tailscale off.
func (s *Server) tailscaleDisconnect(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.o.Store.Section("tailscale")
	if !ok {
		http.NotFound(w, r)
		return
	}
	val := toMap(sec.Get())
	val["enabled"] = false
	b, _ := json.Marshal(val)
	if err := s.o.Store.Set("tailscale", b); err != nil {
		s.log.Warn("tailscale disconnect", "err", err)
	}
	s.log.Info("tailscale disconnect on dashboard", "ip", auth.ClientIP(r))
	http.Redirect(w, r, "/settings/tailscale", http.StatusSeeOther)
}
