package web

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/elliotmatson/roomnode/internal/players"
)

// ---- Services tab ----

// servicesPage lists every add-on, those that are on first, each linking
// to its own page.
func (s *Server) servicesPage(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "Services")
	p.Over = s.overviewData(r.Context(), true)
	for _, sv := range p.Over.Services {
		sv.View.onThisDevice(r)
		if sv.Text == "" || sv.Text == "Off" {
			p.SvcOff = append(p.SvcOff, sv)
		} else {
			p.SvcOn = append(p.SvcOn, sv)
		}
	}
	s.render(w, http.StatusOK, "services", p)
}

// ---- Diagnostics tab ----

// diagView is the read-only health of the device: what each player is
// doing and every section's raw status. Settings are on the other tabs.
type diagView struct {
	Selected, Showing, Reason, Error string
	Players                          []playerDiag
	Sections                         []sectionDiag
	BootLog                          bool
}

type playerDiag struct {
	Kind string
	players.Status
}

// sectionDiag is one section's raw status.
type sectionDiag struct{ Title, Raw string }

func (s *Server) diagnosticsPage(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "Diagnostics")
	p.Over = s.overviewData(r.Context(), false)
	d := &diagView{BootLog: s.o.BootLog != nil, Reason: p.Over.Reason}
	for _, sec := range s.o.Store.Sections() {
		st := sec.Status()
		if st == nil {
			continue
		}
		if raw, err := json.MarshalIndent(st, "", "  "); err == nil {
			d.Sections = append(d.Sections, sectionDiag{Title: sec.Title(), Raw: string(raw)})
		}
		if sec.Name() != "display" {
			continue
		}
		// Decode the players from the display state's JSON, so this
		// needs no access to the display package's types.
		var ds struct {
			Selected, Showing, Error string
			Players                  map[string]players.Status
		}
		if b, err := json.Marshal(st); err == nil && json.Unmarshal(b, &ds) == nil {
			d.Selected, d.Showing, d.Error = ds.Selected, ds.Showing, ds.Error
			for k, ps := range ds.Players {
				d.Players = append(d.Players, playerDiag{Kind: k, Status: ps})
			}
			sort.Slice(d.Players, func(i, j int) bool { return d.Players[i].Kind < d.Players[j].Kind })
		}
	}
	p.Diag = d
	s.render(w, http.StatusOK, "diagnostics", p)
}

// kindLabel names a player kind for people.
func kindLabel(k string) string {
	switch k {
	case "airplay":
		return "AirPlay"
	case "ndi":
		return "NDI"
	case "web":
		return "Web page"
	case "presentation":
		return "Presentation"
	case "idle":
		return "Idle screen"
	}
	return strings.ToUpper(k[:1]) + k[1:]
}

// itoa is strconv.Itoa for templates.
func itoa(n int) string { return strconv.Itoa(n) }
