package display

import (
	"encoding/json"

	"github.com/elliotmatson/roomnode/internal/qr"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
}

// IdleInfo returns what the idle page shows now.
func (m *Manager) IdleInfo() IdleInfo { return m.idleInfoFor(false) }

func (m *Manager) idleInfoFor(fromPage bool) IdleInfo {
	s := m.settings()
	host, _ := os.Hostname()
	ap := m.AirPlay()
	in := IdleInfo{Hostname: host, IPs: localIPs(), Message: s.IdleMessage, Logo: s.IdleLogo != "", ShowInfo: s.IdleShowInfo}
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
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && !strings.HasPrefix(n, ".") && slices.Contains(imageExt, strings.ToLower(filepath.Ext(n))) {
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

const idleHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>roomnode</title>
<style>
html,body{margin:0;height:100%;background:#0b0d10;color:#e8eaed;font-family:system-ui,sans-serif;cursor:none;overflow:hidden}
main{height:100%;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:2vh;text-align:center}
#clock{font-size:14vh;font-weight:200;letter-spacing:.02em}
#date{font-size:4.5vh;opacity:.85}
#msg{font-size:4.5vh;max-width:80vw}
#logo{max-height:18vh;max-width:40vw;display:none}
#foot{position:fixed;left:0;right:0;bottom:2.5vh;font-size:3vh;opacity:.8;text-align:center}
.layer{position:fixed;inset:0;display:none;flex-direction:column;align-items:center;justify-content:center;gap:3vh;background:#0b0d10;text-align:center}
.layer.on{display:flex}
.label{font-size:4.5vh}
#code{font-size:30vh;font-weight:600;letter-spacing:.12em;font-variant-numeric:tabular-nums;line-height:1}
#setup h1{font-size:7vh;font-weight:600;margin:0}
#setup .host{font-size:4.5vh}
#setup .row{display:flex;align-items:center;gap:6vw}
#setup .url{font-size:7vh;font-weight:600;color:#8ab4ff;line-height:1.2;overflow-wrap:anywhere}
#setup .url.alt{font-size:4.5vh;font-weight:500}
#setup .row>div{max-width:60vw;text-align:left}
#setup .steps{margin-top:2.5vh;font-size:4.5vh;line-height:1.5;text-align:left}
#s-code{font-weight:700;letter-spacing:.12em;font-variant-numeric:tabular-nums;color:#fff}
#qr{flex:none;width:34vh;height:34vh;background:#fff;padding:1.5vh;border-radius:1.5vh;display:none}
#ident{background:#1d4ed8}
#i-name{font-size:16vh;font-weight:700;line-height:1.05;max-width:90vw;overflow-wrap:anywhere}
#i-ips{font-size:7vh;font-variant-numeric:tabular-nums}
</style></head><body><main>
<img id="logo" src="/idle/logo" alt="">
<div id="clock"></div><div id="date"></div><div id="msg"></div>
</main><div id="foot"></div>
<div id="setup" class="layer">
  <h1>Set up this screen</h1>
  <div class="host" id="s-host"></div>
  <div class="label">On a phone or computer on the same network, open:</div>
  <div class="row"><img id="qr" alt=""><div><div id="s-urls"></div>
  <div class="steps">1. Open the address above (or scan the code)<br><span id="s-step2">2. Enter the setup code <span id="s-code"></span></span><br>3. Choose an admin password</div></div></div>
</div>
<div id="ident" class="layer">
  <div class="label">This is</div>
  <div id="i-name"></div>
  <div id="i-ips"></div>
</div>
<div id="pin" class="layer">
  <div class="label" id="pin-who">AirPlay code</div>
  <div id="code"></div>
  <div class="label">Type this code on your device to start mirroring</div>
</div>
<script>
const $=id=>document.getElementById(id);
function tick(){const d=new Date();$('clock').textContent=d.toLocaleTimeString([], {hour:'numeric',minute:'2-digit'});
$('date').textContent=d.toLocaleDateString([], {weekday:'long',year:'numeric',month:'long',day:'numeric'});}
let qrFor='';
async function info(){try{const i=await (await fetch('/idle/info',{cache:'no-store'})).json();
$('msg').textContent=i.message||'';
const ips=(i.ips||[]).filter(a=>a.indexOf(':')<0);
let foot=[];if(i.show_info){foot.push(i.hostname);if(ips.length)foot.push(ips.join(', '));if(i.airplay)foot.push('AirPlay: '+i.airplay);}
$('foot').textContent=foot.join('   ·   ');
$('logo').style.display=i.logo?'block':'none';
$('pin').classList.toggle('on',!!i.code);
if(i.code){$('code').textContent=i.code;$('pin-who').textContent=i.client?('AirPlay code for '+i.client):'AirPlay code';}
$('ident').classList.toggle('on',!!i.identify&&!i.code);
if(i.identify){$('i-name').textContent=i.hostname;$('i-ips').textContent=ips.join('   ');}
$('setup').classList.toggle('on',!!i.setup&&!i.code&&!i.identify);
if(i.setup){$('s-host').textContent=i.hostname;
$('s-code').textContent=i.setup_code||'';$('s-step2').style.display=i.setup_code?'':'none';
const box=$('s-urls');box.textContent='';let us=i.urls||[];if(us.some(u=>!u.includes('[')))us=us.filter(u=>!u.includes('['));us.slice(0,3).forEach((u,n)=>{const d=document.createElement('div');d.className=n?'url alt':'url';d.textContent=n?'or '+u:u;box.appendChild(d);});
if(!(i.urls||[]).length){const d=document.createElement('div');d.className='url';d.textContent='Waiting for a network connection…';box.appendChild(d);}
const key=(i.urls||[])[0]||'';if(i.qr&&key!==qrFor){qrFor=key;$('qr').src='/idle/qr.svg?u='+encodeURIComponent(key);}
$('qr').style.display=i.qr?'block':'none';}
}catch(e){}}
tick();info();setInterval(tick,1000);setInterval(info,1000);
</script></body></html>`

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
