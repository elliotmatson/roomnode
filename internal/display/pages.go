package display

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/media"
	"github.com/elliotmatson/roomnode/internal/qr"
	"github.com/elliotmatson/roomnode/internal/ui"
)

// The Idle and Slides sources are local pages served by roomnoded and shown
// in the kiosk browser.

var imageExt = []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".svg"}

// Handler serves /idle/ and /slides/ for the kiosk browser. It answers
// only requests addressed to this machine (Host 127.0.0.1, ::1 or
// localhost), so a web page can't reach it by DNS rebinding and read the
// setup or AirPlay code.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /idle/{$}", page(idleHTML))
	mux.HandleFunc("GET /slides/{$}", page(slidesHTML))
	mux.HandleFunc("GET /test/{$}", page(testPatternHTML))
	mux.HandleFunc("GET /presentation/{$}", page(presentationHTML))
	mux.HandleFunc("GET /presentation/now", m.presentationNow)
	mux.HandleFunc("GET /presentation/media/{sum}", m.presentationMedia)
	// The design system's fonts, shared with the dashboard.
	brand, _ := fs.Sub(ui.Static, "brand")
	mux.Handle("GET /brand/", http.StripPrefix("/brand/", http.FileServerFS(brand)))
	// Built-in background patterns, also the dashboard's thumbnails.
	patterns, _ := fs.Sub(ui.Static, "patterns")
	mux.Handle("GET /patterns/", http.StripPrefix("/patterns/", http.FileServerFS(patterns)))
	mux.HandleFunc("GET /idle/info", m.idleInfo)
	mux.HandleFunc("GET /idle/qr.svg", m.idleQR)
	mux.HandleFunc("GET /idle/logo", func(w http.ResponseWriter, r *http.Request) {
		logo := m.settings().IdleLogo
		if logo == "" {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, logo)
	})
	mux.HandleFunc("GET /idle/background", func(w http.ResponseWriter, r *http.Request) {
		bg := m.settings().IdleBackground
		if _, preset := BackgroundPreset(bg); bg == "" || preset {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, bg)
	})
	mux.HandleFunc("GET /slides/list", m.slidesList)
	mux.HandleFunc("GET /slides/img/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if name != filepath.Base(name) || strings.HasPrefix(name, ".") || !slices.Contains(imageExt, strings.ToLower(filepath.Ext(name))) {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(m.settings().SlidesDir, name))
	})
	return localOnly(mux)
}

// localOnly refuses requests whose Host isn't a loopback name.
func localOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(strings.ToLower(host), "[]")
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func page(html string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(html))
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

// IdleInfo is what the idle page shows; GET /idle/info returns it.
type IdleInfo struct {
	Hostname string   `json:"hostname"`
	IPs      []string `json:"ips"`
	Message  string   `json:"message"`
	Logo     bool     `json:"logo"`
	ShowInfo bool     `json:"show_info"`
	AirPlay  string   `json:"airplay"`          // receiver name, "" when off
	Code     string   `json:"code,omitempty"`   // AirPlay code to type
	Client   string   `json:"client,omitempty"` // phone asking for it
	Setup    bool     `json:"setup"`            // no admin password yet
	URLs     []string `json:"urls,omitempty"`   // dashboard links (setup)
	QR       bool     `json:"qr,omitempty"`     // /idle/qr.svg encodes URLs[0]
	// SetupCode is the one-time code the dashboard's first-run page asks
	// for, shown only while setup is pending.
	SetupCode string `json:"setup_code,omitempty"`
	// Identify: show the name and addresses full screen (Identify).
	Identify bool `json:"identify,omitempty"`
	// Timezone the clock shows (IANA name); "" is the browser's own.
	Timezone string `json:"timezone,omitempty"`
	// Calendar: upcoming events, shown beside the clock when not empty.
	CalendarTitle string      `json:"calendar_title,omitempty"`
	Calendar      []IdleEvent `json:"calendar,omitempty"`
	Background    bool        `json:"background,omitempty"`
	// LogoV and BackgroundV change when the picture does (its path or
	// file), so the page loads it again instead of keeping the old one.
	LogoV       string `json:"logo_v,omitempty"`
	BackgroundV string `json:"background_v,omitempty"`
	// Ground is a built-in background colour, e.g. "#2A301F".
	Ground string `json:"ground,omitempty"`
	// Pattern is a built-in pattern drawn over Ground, e.g. "/patterns/dots.svg".
	Pattern string `json:"pattern,omitempty"`
	// Notice is shown full screen (an update in progress).
	Notice *Notice `json:"notice,omitempty"`
}

// pictureVersion names a picture file's current state (path, size and
// time), or "" when there is none.
func pictureVersion(path string) string {
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	h := fnv.New32a()
	fmt.Fprintf(h, "%s|%d|%d", path, fi.Size(), fi.ModTime().UnixNano())
	return strconv.FormatUint(uint64(h.Sum32()), 36)
}

// IdleEvent is one calendar event on the idle screen.
type IdleEvent struct {
	Title    string    `json:"title"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	AllDay   bool      `json:"all_day,omitempty"`
	Location string    `json:"location,omitempty"`
}

// IdleInfo returns what the idle page shows now.
func (m *Manager) IdleInfo() IdleInfo { return m.idleInfoFor(false) }

func (m *Manager) idleInfoFor(fromPage bool) IdleInfo {
	s := m.settings()
	host, _ := os.Hostname()
	ap := m.AirPlay()
	in := IdleInfo{Hostname: host, IPs: localIPs(), Logo: s.IdleLogo != "", ShowInfo: s.IdleShowInfo}
	in.LogoV = pictureVersion(s.IdleLogo)
	if s.IdleMessageOn {
		in.Message = s.IdleMessage
	}
	if c, preset := BackgroundPreset(s.IdleBackground); preset {
		in.Ground = c
		if pt := BackgroundPattern(s.IdleBackground); pt != "" {
			in.Pattern = "/patterns/" + pt + ".svg"
		}
	} else {
		in.Background = s.IdleBackground != ""
		in.BackgroundV = pictureVersion(s.IdleBackground)
	}
	if ap.Enabled {
		in.AirPlay = ap.Name
		in.Code, in.Client = ap.Code, ap.Client
	}
	in.Setup, in.URLs = m.Setup()
	if in.Setup {
		in.SetupCode = m.currentSetupCode()
		if len(in.URLs) > 0 {
			_, err := qr.Encode(in.URLs[0])
			in.QR = err == nil
		}
	}
	in.Identify = m.identifying(fromPage)
	in.Notice = m.currentNotice()
	if m.opt.Timezone != nil {
		in.Timezone = m.opt.Timezone()
	}
	if m.opt.Calendar != nil && s.IdleCalendarOn && s.IdleCalendar != "" {
		in.Calendar = m.opt.Calendar()
		in.CalendarTitle = s.IdleCalendarTitle
	}
	return in
}

func (m *Manager) idleInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, m.idleInfoFor(true))
}

// idleQR serves a QR code of the dashboard URL while setup is pending.
func (m *Manager) idleQR(w http.ResponseWriter, r *http.Request) {
	setup, urls := m.Setup()
	if !setup || len(urls) == 0 {
		http.NotFound(w, r)
		return
	}
	c, err := qr.Encode(urls[0])
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(c.SVG()))
}

func (m *Manager) slidesList(w http.ResponseWriter, _ *http.Request) {
	s := m.settings()
	var imgs []string
	entries, _ := os.ReadDir(s.SlidesDir)
	off := media.Hidden(s.SlidesDir)
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && !strings.HasPrefix(n, ".") && !off[n] && slices.Contains(imageExt, strings.ToLower(filepath.Ext(n))) {
			imgs = append(imgs, n)
		}
	}
	writeJSON(w, map[string]any{"interval": s.SlidesInterval, "transition": s.SlidesTransition, "images": imgs})
}

func localIPs() []string {
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return out
}

//go:embed idle.html
var idleHTML string

//go:embed testpattern.html
var testPatternHTML string

const slidesHTML = `<!doctype html><html><head><meta charset="utf-8"><title>roomnode slides</title>
<style>
html,body{margin:0;height:100%;background:#000;cursor:none;overflow:hidden}
img{position:absolute;inset:0;width:100%;height:100%;object-fit:contain;opacity:0}
img.on{opacity:1}
.fade img{transition:opacity 1s ease-in-out}
#empty{color:#888;font:3vh system-ui,sans-serif;position:absolute;inset:0;display:flex;align-items:center;justify-content:center}
</style></head><body><div id="empty">No slides</div><img id="a"><img id="b"><script>
let list=[],i=0,front=document.getElementById('a'),back=document.getElementById('b'),interval=10;
async function load(){try{const r=await (await fetch('/slides/list')).json();list=r.images||[];interval=r.interval||10;
document.body.className=r.transition==='fade'?'fade':'';document.getElementById('empty').style.display=list.length?'none':'flex';}catch(e){}}
function show(){if(!list.length)return;i=i%list.length;const name=list[i++];
back.onload=()=>{back.classList.add('on');front.classList.remove('on');[front,back]=[back,front];};
back.src='/slides/img/'+encodeURIComponent(name);}
async function loop(){if(i===0||i>=list.length)await load();show();setTimeout(loop,interval*1000);}
loop();
</script></body></html>`
