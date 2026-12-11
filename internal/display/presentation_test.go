package display

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/presentation"
	"github.com/elliotmatson/roomnode/internal/sources"
)

// fakePresentation shows whatever slide the test sets.
type fakePresentation struct {
	mu       sync.Mutex
	now      *presentation.Now
	problems map[string]string // stream URL -> what the page said
}

func (f *fakePresentation) StreamProblem(url, msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.problems == nil {
		f.problems = map[string]string{}
	}
	f.problems[url] = msg
}

func (f *fakePresentation) set(n *presentation.Now) {
	f.mu.Lock()
	f.now = n
	f.mu.Unlock()
}

func (f *fakePresentation) At(time.Time) (presentation.Now, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.now == nil {
		return presentation.Now{}, false
	}
	return *f.now, true
}

func (f *fakePresentation) MediaPath(string) (string, bool) { return "", false }

// A stream plays in the presentation page, and the page's word on it is
// kept only for the stream on screen, sent as JSON.
func TestPresentationStream(t *testing.T) {
	pres := &fakePresentation{}
	m := newRigWith(t, "", func(o *Options) { o.Presentation = pres }).m
	const u = "https://live.example/hls/live.m3u8"
	pres.set(&presentation.Now{Item: presentation.Item{Slide: presentation.Slide{Type: presentation.TypeStream, URL: u, Fit: "fit"}}, Key: "k"})
	if src, _ := m.resolve(sources.Source{Name: "Presentation", Kind: sources.KindPresentation}, time.Now()); src.Kind != sources.KindPresentation {
		t.Fatalf("a stream goes to %v", src.Kind)
	}
	h := m.Handler()
	get := httptest.NewRecorder()
	h.ServeHTTP(get, httptest.NewRequest("GET", "http://127.0.0.1/presentation/now", nil))
	if !strings.Contains(get.Body.String(), `"stream":"`+u+`"`) || !strings.Contains(get.Body.String(), `"sound":false`) {
		t.Fatalf("now: %s", get.Body)
	}
	pres.set(&presentation.Now{Item: presentation.Item{Slide: presentation.Slide{Type: presentation.TypeStream, URL: u, Sound: true}}, Key: "k"})
	get = httptest.NewRecorder()
	h.ServeHTTP(get, httptest.NewRequest("GET", "http://127.0.0.1/presentation/now", nil))
	if !strings.Contains(get.Body.String(), `"sound":true`) {
		t.Fatalf("a stream with sound: %s", get.Body)
	}
	post := func(ctype, body string) {
		r := httptest.NewRequest("POST", "http://127.0.0.1/presentation/stream", strings.NewReader(body))
		r.Header.Set("Content-Type", ctype)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	post("text/plain", `{"url":"`+u+`","error":"form post"}`)
	post("application/json", `{"url":"https://other.example/x.m3u8","error":"not on screen"}`)
	post("application/json", `{"url":"`+u+`","error":"network error"}`)
	if len(pres.problems) != 1 || pres.problems[u] != "network error" {
		t.Fatalf("problems: %v", pres.problems)
	}
}

func slide(typ, url, src string) *presentation.Now {
	return &presentation.Now{Item: presentation.Item{Slide: presentation.Slide{Type: typ, URL: url, Source: src}}, Left: time.Hour}
}

// A presentation shows each slide with the right player: pictures on its
// own page, a web page in the Web player, an NDI source in the NDI player;
// with nothing ready, the idle screen.
func TestPresentationDrivesPlayers(t *testing.T) {
	old := settleTime
	settleTime = time.Millisecond
	t.Cleanup(func() { settleTime = old })
	pres := &fakePresentation{}
	pres.set(slide(presentation.TypeImage, "", ""))
	r := newRigWith(t, `{"web_url":"https://example.com"}`, func(o *Options) { o.Presentation = pres })
	r.src.SetPresentation(true)
	if err := r.src.Select("Presentation"); err != nil {
		t.Fatal(err)
	}
	page := r.p[sources.KindPresentation]
	if !page.isRunning() || !strings.HasSuffix(page.target, "/presentation/") {
		t.Fatalf("presentation page: running %v target %q", page.isRunning(), page.target)
	}
	r.comp.addWindow(Window{ID: 70, PID: page.pid})
	r.m.nudge()
	eventually(t, func() bool { return strings.HasSuffix(r.comp.last(), "workspace rn-presentation") })

	// A web slide: the Web player opens the slide's address.
	pres.set(slide(presentation.TypeWeb, "https://a.example/", ""))
	r.m.PresentationChanged()
	web := r.p[sources.KindWeb]
	eventually(t, func() bool { return web.isRunning() && web.target == "https://a.example/" })
	r.comp.addWindow(Window{ID: 71, PID: web.pid})
	time.Sleep(5 * time.Millisecond)
	r.m.nudge()
	eventually(t, func() bool { return strings.HasSuffix(r.comp.last(), "workspace rn-web") })
	if !page.isRunning() {
		t.Fatal("the presentation page should stay up between slides")
	}

	// An NDI slide.
	pres.set(slide(presentation.TypeNDI, "", "CAM2"))
	r.m.PresentationChanged()
	ndi := r.p[sources.KindNDI]
	eventually(t, func() bool { return ndi.isRunning() && ndi.target == "CAM2" })
	r.comp.addWindow(Window{ID: 72, PID: ndi.pid})
	time.Sleep(5 * time.Millisecond)
	r.m.nudge()
	eventually(t, func() bool { return strings.HasSuffix(r.comp.last(), "workspace rn-ndi") })
	eventually(t, func() bool { return !web.isRunning() })

	// Nothing to play (unassigned, or nothing downloaded): the idle screen.
	r.comp.addWindow(Window{ID: 73, PID: r.p[sources.KindIdle].pid})
	time.Sleep(5 * time.Millisecond)
	pres.set(nil)
	r.m.PresentationChanged()
	eventually(t, func() bool { return strings.HasSuffix(r.comp.last(), "workspace rn-idle") })
}
