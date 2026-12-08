package display

import (
	"encoding/json"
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

// Handler serves /idle/ and /slides/ for the kiosk browser.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /idle/{$}", page(idleHTML))
	mux.HandleFunc("GET /slides/{$}", page(slidesHTML))
	mux.HandleFunc("GET /idle/info", m.idleInfo)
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
	return mux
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

func (m *Manager) idleInfo(w http.ResponseWriter, _ *http.Request) {
	s := m.settings()
	host, _ := os.Hostname()
	var names []string
	for _, src := range m.listSources() {
		if src.Kind != "idle" {
			names = append(names, src.Name)
		}
	}
	airplay := ""
	if s.AirPlayEnabled {
		airplay = s.AirPlayName
		if airplay == "" {
			airplay = host
		}
	}
	writeJSON(w, map[string]any{
		"hostname": host,
		"ips":      localIPs(),
		"sources":  names,
		"message":  s.IdleMessage,
		"logo":     s.IdleLogo != "",
		"airplay":  airplay,
	})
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

const idleHTML = `<!doctype html><html><head><meta charset="utf-8"><title>roomnode</title>
<style>
html,body{margin:0;height:100%;background:#0b0d10;color:#e8eaed;font-family:system-ui,sans-serif;cursor:none;overflow:hidden}
main{height:100%;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:2vh;text-align:center}
#clock{font-size:12vh;font-weight:200;letter-spacing:.02em}
#date{font-size:3vh;opacity:.7}
#host{font-size:5vh;font-weight:500}
#msg{font-size:3.5vh}
.sub{font-size:2.4vh;opacity:.6}
#logo{max-height:18vh;max-width:40vw;display:none}
</style></head><body><main>
<img id="logo" src="/idle/logo" alt="">
<div id="clock"></div><div id="date"></div>
<div id="host"></div><div id="msg"></div>
<div class="sub" id="ips"></div><div class="sub" id="airplay"></div><div class="sub" id="sources"></div>
</main><script>
const $=id=>document.getElementById(id);
function tick(){const d=new Date();$('clock').textContent=d.toLocaleTimeString([], {hour:'2-digit',minute:'2-digit'});
$('date').textContent=d.toLocaleDateString([], {weekday:'long',year:'numeric',month:'long',day:'numeric'});}
async function info(){try{const i=await (await fetch('/idle/info')).json();
$('host').textContent=i.hostname;$('msg').textContent=i.message||'';
$('ips').textContent=(i.ips||[]).join('  ·  ');
$('airplay').textContent=i.airplay?('AirPlay: '+i.airplay):'';
$('sources').textContent=(i.sources&&i.sources.length)?('Sources: '+i.sources.join(', ')):'';
$('logo').style.display=i.logo?'block':'none';}catch(e){}}
tick();info();setInterval(tick,1000);setInterval(info,10000);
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
