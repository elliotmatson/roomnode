//go:build linux

package wlgamma

import (
	"encoding/binary"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeCompositor answers the requests wlgamma makes: it offers one output
// and the gamma control manager, gives each gamma control a ramp size of
// 4, and records the ramps it is sent.
type fakeCompositor struct {
	t        *testing.T
	noGamma  bool
	mu       sync.Mutex
	ramps    [][]uint16
	controls int
}

func (f *fakeCompositor) serve(l *net.UnixListener) {
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *fakeCompositor) handle(c *net.UnixConn) {
	defer c.Close()
	send := func(obj uint32, op uint16, args []byte) { c.Write(message(obj, op, args)) }
	var registry uint32
	controlIDs := map[uint32]bool{}
	var buf []byte
	var fds []int
	tmp := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(4*8))
	for {
		n, oobn, _, _, err := c.ReadMsgUnix(tmp, oob)
		if oobn > 0 {
			msgs, _ := unix.ParseSocketControlMessage(oob[:oobn])
			for _, m := range msgs {
				got, _ := unix.ParseUnixRights(&m)
				fds = append(fds, got...)
			}
		}
		if err != nil {
			return
		}
		buf = append(buf, tmp[:n]...)
		for len(buf) >= 8 {
			obj := binary.LittleEndian.Uint32(buf)
			w := binary.LittleEndian.Uint32(buf[4:])
			op, size := uint16(w), int(w>>16)
			if len(buf) < size {
				break
			}
			args := buf[8:size]
			arg := func(i int) uint32 { return binary.LittleEndian.Uint32(args[4*i:]) }
			switch {
			case obj == displayID && op == reqGetRegistry:
				registry = arg(0)
				send(registry, evGlobal, cat(u32(1), wstr(ifaceOutput), u32(4)))
				if !f.noGamma {
					send(registry, evGlobal, cat(u32(2), wstr(ifaceManager), u32(1)))
				}
				send(registry, evGlobal, cat(u32(3), wstr("wl_seat"), u32(7)))
			case obj == displayID && op == reqSync:
				send(arg(0), evDone, u32(0))
			case obj == registry && op == reqBind:
				// name, interface, version, id: nothing to answer
			case op == reqGetGammaControl && !controlIDs[obj] && obj != registry:
				id := arg(0)
				controlIDs[id] = true
				f.mu.Lock()
				f.controls++
				f.mu.Unlock()
				send(id, evGammaSize, u32(4))
			case controlIDs[obj] && op == reqSetGamma:
				if len(fds) == 0 {
					f.t.Error("set_gamma without a file")
					break
				}
				fd := fds[0]
				fds = fds[1:]
				b := make([]byte, 3*2*4+1)
				n, _ := unix.Pread(fd, b, 0)
				unix.Close(fd)
				r := make([]uint16, n/2)
				for i := range r {
					r[i] = binary.LittleEndian.Uint16(b[2*i:])
				}
				f.mu.Lock()
				f.ramps = append(f.ramps, r)
				f.mu.Unlock()
			}
			buf = buf[size:]
		}
	}
}

func startFake(t *testing.T, f *fakeCompositor) (dir string) {
	dir = t.TempDir()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "wayland-1"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f.t = t
	go f.serve(l)
	return dir
}

func TestRepaintSetsIdentityGamma(t *testing.T) {
	f := &fakeCompositor{}
	dir := startFake(t, f)
	r := New(dir, "")
	defer r.Close()
	for range 2 {
		if err := r.Repaint(); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.ramps)
		f.mu.Unlock()
		if n == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.controls != 1 {
		t.Errorf("%d gamma controls, want 1 (one output)", f.controls)
	}
	if len(f.ramps) != 2 {
		t.Fatalf("%d ramps set, want 2", len(f.ramps))
	}
	want := []uint16{0, 0x5555, 0xaaaa, 0xffff}
	for _, r := range f.ramps {
		if len(r) != 12 {
			t.Fatalf("ramp has %d entries, want 3×4", len(r))
		}
		for ch := range 3 {
			for i, v := range want {
				if r[ch*4+i] != v {
					t.Fatalf("ramp = %v, want identity %v per channel", r, want)
				}
			}
		}
	}
}

func TestRepaintWithoutGammaControl(t *testing.T) {
	dir := startFake(t, &fakeCompositor{noGamma: true})
	r := New(dir, "")
	defer r.Close()
	if err := r.Repaint(); err == nil {
		t.Fatal("Repaint worked without a gamma control manager")
	}
}

func TestRepaintNoDisplay(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	r := New(t.TempDir(), "")
	if err := r.Repaint(); err == nil {
		t.Fatal("Repaint worked with no Wayland socket")
	}
}
