package birddog

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/sources"
)

type fakeSwitcher struct{ shown []string }

func (f *fakeSwitcher) Show(s sources.Source) error { f.shown = append(f.shown, s.Name); return nil }
func (f *fakeSwitcher) Restart() error              { return nil }

func setup(t *testing.T) (*Server, *sources.Manager, *fakeSwitcher) {
	t.Helper()
	sw := &fakeSwitcher{}
	mgr := sources.NewManager(sw)
	mgr.SetNDISources([]string{"CAM1 (Studio)", "PROPRES (Output)"})
	return New(Device{HostName: "roomnode-test"}, mgr, Hooks{}, nil), mgr, sw
}

func get(t *testing.T, h http.Handler, path string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != 200 {
		t.Fatalf("GET %s: status %d", path, rec.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return out
}

func TestAboutLooksLikePlay(t *testing.T) {
	s, _, _ := setup(t)
	about := get(t, s.API(), "/about")
	if about["HostName"] != "roomnode-test" || about["Format"] != "PLAY" || about["Status"] != "Active" || about["NetworkConfigMethod"] != "DHCP" {
		t.Fatalf("unexpected /about: %v", about)
	}
	s.dev.Network = func() (string, string) { return "10.0.42.146", "d4:20:00:a0:44:b1" }
	about = get(t, s.API(), "/about")
	if about["IPAddress"] != "10.0.42.146" || about["MacAddress"] != "d4:20:00:a0:44:b1" {
		t.Fatalf("unexpected /about: %v", about)
	}
}

func TestListHasLocalAndNDISources(t *testing.T) {
	s, _, _ := setup(t)
	list := get(t, s.API(), "/List")
	for _, want := range []string{"Idle", "AirPlay", "Web", "Slides", "CAM1 (Studio)", "PROPRES (Output)"} {
		if _, ok := list[want]; !ok {
			t.Errorf("/List missing %q: %v", want, list)
		}
	}
}

func TestConnectToSwitchesSource(t *testing.T) {
	s, _, sw := setup(t)
	h := s.API()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/connectTo",
		strings.NewReader(`{"sourceName":"CAM1 (Studio)"}`)))
	var res map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	// Companion's module sets decode_source from sourceName (a reply with
	// "success" is ignored), so the reply names the new source.
	if res["sourceName"] != "CAM1 (Studio)" || res["success"] != nil {
		t.Fatalf("POST /connectTo: %v", res)
	}
	if len(sw.shown) != 1 || sw.shown[0] != "CAM1 (Studio)" {
		t.Fatalf("switcher not called: %v", sw.shown)
	}
	if got := get(t, h, "/connectTo")["sourceName"]; got != "CAM1 (Studio)" {
		t.Fatalf("GET /connectTo = %v", got)
	}
}

func TestConnectToUnknownSource(t *testing.T) {
	s, _, sw := setup(t)
	rec := httptest.NewRecorder()
	s.API().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/connectTo",
		strings.NewReader(`{"sourceName":"nope"}`)))
	var res map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res["success"] != false || len(sw.shown) != 0 {
		t.Fatalf("expected failure, got %v (shown %v)", res, sw.shown)
	}
}

func TestStatusWebSocketPushesChanges(t *testing.T) {
	s, mgr, _ := setup(t)
	srv := httptest.NewServer(s.Status())
	defer srv.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\n"+
		"Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"+
		"Sec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("handshake: %v %v", resp, err)
	}
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("bad accept key %q", got)
	}

	first := readFrame(t, br)
	if first["vid_str_name"] != "Idle" {
		t.Fatalf("initial status: %v", first)
	}
	if err := mgr.Select("AirPlay"); err != nil {
		t.Fatal(err)
	}
	if next := readFrame(t, br); next["vid_str_name"] != "AirPlay" {
		t.Fatalf("pushed status: %v", next)
	}
}

func readFrame(t *testing.T, r *bufio.Reader) map[string]string {
	t.Helper()
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(r, hdr); err != nil {
		t.Fatal(err)
	}
	n := int(hdr[1] & 0x7f)
	if n == 126 {
		ext := make([]byte, 2)
		_, _ = io.ReadFull(r, ext)
		n = int(ext[0])<<8 | int(ext[1])
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(buf, &m); err != nil {
		t.Fatalf("frame %q: %v", buf, err)
	}
	return m
}
