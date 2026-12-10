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

// servicesPage shows every add-on as a card: on or off, a few facts, and
// links to its settings and its own page.
func (s *Server) servicesPage(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "Services")
	p.Intro = "Extra programs this device can run. Turn one on from its settings."
	p.Over = s.overviewData(r.Context(), true)
	for _, sv := range p.Over.Services {
		sv.View.onThisDevice(r)
	}
	s.render(w, http.StatusOK, "services", p)
}

// ---- Diagnostics tab ----

// diagView is everything a technician may want in one place: what each
// player is doing, every section's raw status, the network and the log.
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

type sectionDiag struct {
	Title, Href string
	View        *statusView
}

func (s *Server) diagnosticsPage(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "Diagnostics")
	p.Intro = "The details behind the Status page, for troubleshooting."
	p.Over = s.overviewData(r.Context(), false)
	d := &diagView{BootLog: s.o.BootLog != nil}
	for _, sec := range s.o.Store.Sections() {
		st := sec.Status()
		if sec.Name() == "display" {
			// Decode the players from the display state's JSON, so this
			// needs no access to the display package's types.
			var ds struct {
				Selected, Showing, Reason, Error string
				Players                          map[string]players.Status
			}
			if b, err := json.Marshal(st); err == nil && json.Unmarshal(b, &ds) == nil {
				d.Selected, d.Showing, d.Reason, d.Error = ds.Selected, ds.Showing, ds.Reason, ds.Error
				for k, ps := range ds.Players {
					d.Players = append(d.Players, playerDiag{Kind: k, Status: ps})
				}
				sort.Slice(d.Players, func(i, j int) bool { return d.Players[i].Kind < d.Players[j].Kind })
			}
			continue
		}
		v := friendlyStatus(st)
		if v == nil {
			continue
		}
		href := "/settings/" + sec.Name()
		if sec.Name() == "auth" {
			href = "/system/password"
		}
		d.Sections = append(d.Sections, sectionDiag{Title: sec.Title(), Href: href, View: v})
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
	case "slides":
		return "Slides"
	case "idle":
		return "Idle screen"
	}
	return strings.ToUpper(k[:1]) + k[1:]
}

// itoa is strconv.Itoa for templates.
func itoa(n int) string { return strconv.Itoa(n) }
