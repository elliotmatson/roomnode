package display

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/birddog"
	"github.com/elliotmatson/roomnode/internal/sources"
)

// Companion's BirdDog module switches sources with POST /connectTo. This
// follows one request through the whole chain: BirdDog API ->
// sources.Manager -> display Manager -> player started -> sway told to
// show its workspace -> status pushed back on the WebSocket.
func TestBirdDogConnectToEndToEnd(t *testing.T) {
	r := newRig(t, `{"web_url":"https://example.com"}`)
	bd := birddog.New(birddog.Device{HostName: "room-101"}, r.src, birddog.Hooks{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	api := httptest.NewServer(bd.API())
	defer api.Close()
	ws := httptest.NewServer(bd.Status())
	defer ws.Close()

	post := func(name string) map[string]any {
		t.Helper()
		resp, err := http.Post(api.URL+"/connectTo", "application/json", strings.NewReader(`{"sourceName":"`+name+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	// Companion lists sources: the NDI camera is there.
	resp, err := http.Get(api.URL + "/List")
	if err != nil {
		t.Fatal(err)
	}
	var list map[string]any
	json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if _, ok := list["CAM1"]; !ok {
		t.Fatalf("/List = %v", list)
	}

	// Switch to the NDI camera.
	if out := post("CAM1"); out["sourceName"] != "CAM1" {
		t.Fatalf("connectTo reply = %v", out)
	}
	ndi := r.p[sources.KindNDI]
	if !ndi.isRunning() || ndi.target != "CAM1" {
		t.Fatalf("NDI player: %+v", ndi.Status())
	}
	if !strings.HasSuffix(r.comp.last(), "workspace rn-ndi") {
		t.Fatalf("sway: %s", r.comp.last())
	}
	eventually(t, func() bool { return r.showing() == "CAM1" })

	// The camera starts sending video: the status socket says so, in the
	// exact words the module's feedback checks ("Connected").
	msgs := wsDial(t, ws.URL)
	ndi.setConnected(true)
	var last map[string]string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && last["src_stat"] != "Connected" {
		select {
		case last = <-msgs:
		case <-time.After(time.Until(deadline)):
		}
	}
	if last["vid_str_name"] != "CAM1" || last["src_stat"] != "Connected" {
		t.Fatalf("status = %v", last)
	}

	// Switch again: the web page player takes over, NDI stops.
	if out := post("Web"); out["sourceName"] != "Web" {
		t.Fatalf("connectTo reply = %v", out)
	}
	if ndi.isRunning() || !r.p[sources.KindWeb].isRunning() || !strings.HasSuffix(r.comp.last(), "workspace rn-web") {
		t.Fatalf("after switching to Web: ndi=%v web=%v sway=%s", ndi.isRunning(), r.p[sources.KindWeb].isRunning(), r.comp.last())
	}
	// GET /connectTo reports it; unknown names are refused and change nothing.
	resp, _ = http.Get(api.URL + "/connectTo")
	var cur map[string]string
	json.NewDecoder(resp.Body).Decode(&cur)
	resp.Body.Close()
	if cur["sourceName"] != "Web" {
		t.Fatalf("GET /connectTo = %v", cur)
	}
	if out := post("Nope"); out["success"] != false {
		t.Fatalf("unknown source reply = %v", out)
	}
	if r.src.Status().Current != "Web" {
		t.Fatal("unknown source changed the screen")
	}
}

// wsDial connects to the status WebSocket and returns its messages.
func wsDial(t *testing.T, url string) <-chan map[string]string {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", err, resp)
	}
	out := make(chan map[string]string, 16)
	go func() {
		for {
			h := make([]byte, 2)
			if _, err := io.ReadFull(br, h); err != nil {
				return
			}
			n := int(h[1] & 0x7f)
			if n == 126 {
				ext := make([]byte, 2)
				io.ReadFull(br, ext)
				n = int(ext[0])<<8 | int(ext[1])
			}
			b := make([]byte, n)
			if _, err := io.ReadFull(br, b); err != nil {
				return
			}
			var m map[string]string
			if json.Unmarshal(b, &m) == nil {
				out <- m
			}
		}
	}()
	return out
}
