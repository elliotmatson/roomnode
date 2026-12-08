package sway

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFramingRoundTrip(t *testing.T) {
	var b bytes.Buffer
	if err := WriteMessage(&b, RunCommand, []byte("workspace 1")); err != nil {
		t.Fatal(err)
	}
	raw := b.Bytes()
	if string(raw[:6]) != "i3-ipc" || binary.NativeEndian.Uint32(raw[6:10]) != 11 || binary.NativeEndian.Uint32(raw[10:14]) != RunCommand {
		t.Fatalf("bad header % x", raw[:14])
	}
	typ, p, err := ReadMessage(&b)
	if err != nil || typ != RunCommand || string(p) != "workspace 1" {
		t.Fatalf("got %d %q %v", typ, p, err)
	}
}

func TestReadMessageErrors(t *testing.T) {
	if _, _, err := ReadMessage(strings.NewReader("i3-xxx\x00\x00\x00\x00\x00\x00\x00\x00")); err == nil {
		t.Fatal("want bad magic error")
	}
	var b bytes.Buffer
	WriteMessage(&b, GetTree, []byte("{}"))
	if _, _, err := ReadMessage(bytes.NewReader(b.Bytes()[:15])); err == nil {
		t.Fatal("want short read error")
	}
}

// fakeSway answers requests with canned replies keyed by type and records
// RUN_COMMAND payloads.
type fakeSway struct {
	path     string
	replies  map[uint32]string
	commands chan string
}

func newFakeSway(t *testing.T, replies map[uint32]string) *fakeSway {
	dir, err := os.MkdirTemp("", "sw") // short path: unix sockets have a ~104 byte limit on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fakeSway{path: filepath.Join(dir, "s.sock"), replies: replies, commands: make(chan string, 16)}
	ln, err := net.Listen("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeSway) serve(c net.Conn) {
	defer c.Close()
	for {
		typ, p, err := ReadMessage(c)
		if err != nil {
			return
		}
		switch typ {
		case RunCommand:
			f.commands <- string(p)
			// Interleave an event to check the client skips it.
			WriteMessage(c, EventWindow, []byte(`{"change":"focus"}`))
			WriteMessage(c, typ, []byte(f.replies[typ]))
		case Subscribe:
			WriteMessage(c, typ, []byte(`{"success":true}`))
			WriteMessage(c, EventWindow, []byte(`{"change":"new","container":{"id":7}}`))
		default:
			WriteMessage(c, typ, []byte(f.replies[typ]))
		}
	}
}

func TestClientAgainstFakeServer(t *testing.T) {
	f := newFakeSway(t, map[uint32]string{
		RunCommand: `[{"success":true},{"success":false,"error":"No matching node"}]`,
		GetTree: `{"id":1,"type":"root","nodes":[{"id":2,"type":"output","nodes":[{"id":3,"type":"workspace","name":"rn-web",
			"nodes":[{"id":10,"type":"con","app_id":"roomnode-web","pid":42}],
			"floating_nodes":[{"id":11,"type":"floating_con","pid":43}]}]}]}`,
		GetOutputs: `[{"name":"HDMI-A-1","active":true,"current_mode":{"width":1920,"height":1080,"refresh":60000}}]`,
	})
	c, err := Dial(f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	err = c.Run("workspace rn-web; [pid=9] focus")
	if err == nil || !strings.Contains(err.Error(), "No matching node") {
		t.Fatalf("want command error, got %v", err)
	}
	if got := <-f.commands; got != "workspace rn-web; [pid=9] focus" {
		t.Fatalf("server got %q", got)
	}

	tree, err := c.Tree()
	if err != nil {
		t.Fatal(err)
	}
	w := tree.Windows()
	if len(w) != 2 || w[0].AppID != "roomnode-web" || w[0].PID != 42 || w[1].ID != 11 {
		t.Fatalf("windows: %+v", w)
	}

	outs, err := c.Outputs()
	if err != nil || len(outs) != 1 || outs[0].Name != "HDMI-A-1" || outs[0].CurrentMode.Width != 1920 {
		t.Fatalf("outputs %+v %v", outs, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev, err := SubscribeEvents(ctx, f.path, "window")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ev:
		if e.Type != EventWindow || e.Change != "new" {
			t.Fatalf("event %+v", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
	}
	cancel()
	for range ev {
	} // channel closes after cancel
}

func TestSocketPath(t *testing.T) {
	t.Setenv("SWAYSOCK", "")
	dir := t.TempDir()
	if _, err := SocketPath(dir); err == nil {
		t.Fatal("want error with no socket")
	}
	os.WriteFile(filepath.Join(dir, "sway-ipc.1000.55.sock"), nil, 0o600)
	p, err := SocketPath(dir)
	if err != nil || !strings.HasSuffix(p, "sway-ipc.1000.55.sock") {
		t.Fatal(p, err)
	}
	t.Setenv("SWAYSOCK", "/x.sock")
	if p, _ := SocketPath(dir); p != "/x.sock" {
		t.Fatal(p)
	}
}

// Stale sockets from a crashed sway are skipped for the live one, even
// when the stale one is newer or sorts last.
func TestSocketPathSkipsStale(t *testing.T) {
	t.Setenv("SWAYSOCK", "")
	dir, err := os.MkdirTemp("/tmp", "rn-sway")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(dir)
	live := filepath.Join(dir, "sway-ipc.997.8210.sock")
	l, err := net.Listen("unix", live)
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	stale := filepath.Join(dir, "sway-ipc.997.9402.sock")
	os.WriteFile(stale, nil, 0o600)
	if p, err := SocketPath(dir); err != nil || p != live {
		t.Fatalf("got %s %v, want %s", p, err, live)
	}
}
