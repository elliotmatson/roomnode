//go:build linux

package wlgamma

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Repainter holds a gamma control for every output and sets identity
// gamma on request. The zero value isn't usable; use New. It connects
// lazily and reconnects after the compositor restarts.
type Repainter struct {
	runtimeDir, display string

	mu   sync.Mutex
	c    *conn
	next time.Time // no reconnect before this, after a failure
}

// New returns a Repainter for the Wayland display in runtimeDir (e.g.
// "wayland-1"; "" picks the first socket there).
func New(runtimeDir, display string) *Repainter {
	return &Repainter{runtimeDir: runtimeDir, display: display}
}

// Repaint makes the compositor draw a new frame on every output.
func (r *Repainter) Repaint() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.c != nil && r.c.broken() {
		r.c.close()
		r.c = nil
	}
	if r.c == nil {
		if time.Now().Before(r.next) {
			return errors.New("wlgamma: not connected")
		}
		c, err := dial(r.runtimeDir, r.display)
		if err != nil {
			r.next = time.Now().Add(5 * time.Second)
			return err
		}
		r.c = c
	}
	err := r.c.setIdentity()
	if err != nil {
		r.c.close()
		r.c = nil
	}
	return err
}

// Close drops the connection (the compositor restores the gamma).
func (r *Repainter) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.c != nil {
		r.c.close()
		r.c = nil
	}
}

const (
	displayID = 1 // wl_display

	// wl_display
	reqSync        = 0
	reqGetRegistry = 1
	evError        = 0

	// wl_registry
	reqBind  = 0
	evGlobal = 0

	// wl_callback
	evDone = 0

	// zwlr_gamma_control_manager_v1
	reqGetGammaControl = 0

	// zwlr_gamma_control_v1
	reqSetGamma  = 0
	evGammaSize  = 0
	evFailed     = 1
	ifaceOutput  = "wl_output"
	ifaceManager = "zwlr_gamma_control_manager_v1"
)

type conn struct {
	uc     *net.UnixConn
	nextID uint32

	registry uint32
	manager  uint32
	outputs  []uint32
	controls map[uint32]*control // by control id

	mu     sync.Mutex
	err    error // set when the connection broke
	done   chan struct{}
	syncCB uint32
	synced chan struct{}
}

type control struct {
	size   uint32 // ramp size; 0 until the compositor says
	failed bool
}

func socketPath(runtimeDir, display string) (string, error) {
	if runtimeDir == "" {
		runtimeDir = os.Getenv("XDG_RUNTIME_DIR")
	}
	if display == "" {
		display = os.Getenv("WAYLAND_DISPLAY")
	}
	if display == "" {
		m, _ := filepath.Glob(filepath.Join(runtimeDir, "wayland-*"))
		for _, p := range m {
			if filepath.Ext(p) != ".lock" {
				display = filepath.Base(p)
				break
			}
		}
	}
	if display == "" {
		return "", errors.New("wlgamma: no Wayland display")
	}
	if filepath.IsAbs(display) {
		return display, nil
	}
	return filepath.Join(runtimeDir, display), nil
}

func dial(runtimeDir, display string) (*conn, error) {
	p, err := socketPath(runtimeDir, display)
	if err != nil {
		return nil, err
	}
	uc, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: p, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("wlgamma: %w", err)
	}
	c := &conn{uc: uc, nextID: 2, controls: map[uint32]*control{}, done: make(chan struct{})}
	globals := make(chan global, 64)
	go c.read(globals)

	c.registry = c.newID()
	if err := c.send(displayID, reqGetRegistry, u32(c.registry)); err != nil {
		c.close()
		return nil, err
	}
	if err := c.roundtrip(); err != nil {
		c.close()
		return nil, err
	}
	close(globals)
	var outs []global
	var mgr *global
	for g := range globals {
		switch g.iface {
		case ifaceOutput:
			outs = append(outs, g)
		case ifaceManager:
			g := g
			mgr = &g
		}
	}
	if mgr == nil {
		c.close()
		return nil, errors.New("wlgamma: the compositor has no gamma control")
	}
	c.manager = c.newID()
	if err := c.send(c.registry, reqBind, bindArgs(mgr.name, ifaceManager, 1, c.manager)); err != nil {
		c.close()
		return nil, err
	}
	for _, o := range outs {
		id := c.newID()
		if err := c.send(c.registry, reqBind, bindArgs(o.name, ifaceOutput, 1, id)); err != nil {
			c.close()
			return nil, err
		}
		c.outputs = append(c.outputs, id)
		ctl := c.newID()
		c.mu.Lock()
		c.controls[ctl] = &control{}
		c.mu.Unlock()
		if err := c.send(c.manager, reqGetGammaControl, cat(u32(ctl), u32(id))); err != nil {
			c.close()
			return nil, err
		}
	}
	if err := c.roundtrip(); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

type global struct {
	name    uint32
	iface   string
	version uint32
}

func (c *conn) newID() uint32 {
	id := c.nextID
	c.nextID++
	return id
}

func (c *conn) broken() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err != nil
}

func (c *conn) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
}

func (c *conn) close() {
	c.fail(errors.New("wlgamma: closed"))
	c.uc.Close()
	<-c.done
}

// roundtrip waits until the compositor has handled every request so far.
func (c *conn) roundtrip() error {
	cb := c.newID()
	ch := make(chan struct{})
	c.mu.Lock()
	c.syncCB, c.synced = cb, ch
	c.mu.Unlock()
	if err := c.send(displayID, reqSync, u32(cb)); err != nil {
		return err
	}
	select {
	case <-ch:
		return nil
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.err
	case <-time.After(2 * time.Second):
		return errors.New("wlgamma: the compositor didn't answer")
	}
}

// setIdentity sets every usable output's gamma to the identity ramp.
func (c *conn) setIdentity() error {
	c.mu.Lock()
	type job struct{ id, size uint32 }
	var jobs []job
	for id, ctl := range c.controls {
		if !ctl.failed && ctl.size > 1 {
			jobs = append(jobs, job{id, ctl.size})
		}
	}
	c.mu.Unlock()
	if len(jobs) == 0 {
		return errors.New("wlgamma: no output takes gamma")
	}
	for _, j := range jobs {
		fd, err := identityRamp(j.size)
		if err != nil {
			return err
		}
		err = c.sendFD(j.id, reqSetGamma, fd)
		unix.Close(fd)
		if err != nil {
			return err
		}
	}
	return nil
}

// identityRamp returns a file holding the red, green and blue identity
// ramps of size entries each, as set_gamma wants it.
func identityRamp(size uint32) (int, error) {
	fd, err := unix.MemfdCreate("roomnode-gamma", unix.MFD_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("wlgamma: %w", err)
	}
	b := make([]byte, 3*2*int(size))
	for ch := 0; ch < 3; ch++ {
		for i := uint32(0); i < size; i++ {
			v := uint16(uint64(i) * 0xffff / uint64(size-1))
			binary.LittleEndian.PutUint16(b[2*(ch*int(size)+int(i)):], v)
		}
	}
	if _, err := unix.Write(fd, b); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("wlgamma: %w", err)
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("wlgamma: %w", err)
	}
	return fd, nil
}

func (c *conn) send(obj uint32, op uint16, args []byte) error {
	_, err := c.uc.Write(message(obj, op, args))
	if err != nil {
		c.fail(err)
		return fmt.Errorf("wlgamma: %w", err)
	}
	return nil
}

func (c *conn) sendFD(obj uint32, op uint16, fd int) error {
	_, _, err := c.uc.WriteMsgUnix(message(obj, op, nil), unix.UnixRights(fd), nil)
	if err != nil {
		c.fail(err)
		return fmt.Errorf("wlgamma: %w", err)
	}
	return nil
}

// read handles events until the connection closes. Globals go to globals
// until it's closed (during dial).
func (c *conn) read(globals chan global) {
	defer close(c.done)
	sendGlobal := func(g global) (ok bool) {
		defer func() {
			if recover() != nil {
				ok = false // globals closed: a global added later
			}
		}()
		select {
		case globals <- g:
		default:
		}
		return true
	}
	var buf []byte
	tmp := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(4*8))
	for {
		n, oobn, _, _, err := c.uc.ReadMsgUnix(tmp, oob)
		if oobn > 0 {
			// No event here carries a file; close any we're sent.
			if msgs, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
				for _, m := range msgs {
					if fds, err := unix.ParseUnixRights(&m); err == nil {
						for _, fd := range fds {
							unix.Close(fd)
						}
					}
				}
			}
		}
		if err != nil {
			c.fail(err)
			return
		}
		buf = append(buf, tmp[:n]...)
		for len(buf) >= 8 {
			obj := binary.LittleEndian.Uint32(buf)
			w := binary.LittleEndian.Uint32(buf[4:])
			op, size := uint16(w), int(w>>16)
			if size < 8 {
				c.fail(errors.New("wlgamma: bad message"))
				return
			}
			if len(buf) < size {
				break
			}
			args := buf[8:size]
			c.event(obj, op, args, sendGlobal)
			buf = buf[size:]
		}
	}
}

func (c *conn) event(obj uint32, op uint16, args []byte, sendGlobal func(global) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case obj == displayID && op == evError:
		msg := ""
		if len(args) >= 12 {
			msg, _ = str(args[8:])
		}
		c.err = fmt.Errorf("wlgamma: compositor error: %s", msg)
		c.uc.Close()
	case obj == c.registry && op == evGlobal:
		if len(args) < 8 {
			return
		}
		name := binary.LittleEndian.Uint32(args)
		iface, rest := str(args[4:])
		var ver uint32
		if len(rest) >= 4 {
			ver = binary.LittleEndian.Uint32(rest)
		}
		c.mu.Unlock()
		ok := sendGlobal(global{name, iface, ver})
		c.mu.Lock()
		if !ok && iface == ifaceOutput {
			// A screen plugged in later: start over next time.
			c.err = errors.New("wlgamma: outputs changed")
		}
	case obj == c.syncCB && op == evDone && c.synced != nil:
		close(c.synced)
		c.synced = nil
	default:
		if ctl := c.controls[obj]; ctl != nil {
			switch op {
			case evGammaSize:
				if len(args) >= 4 {
					ctl.size = binary.LittleEndian.Uint32(args)
				}
			case evFailed:
				ctl.failed = true
			}
		}
	}
}

func message(obj uint32, op uint16, args []byte) []byte {
	b := make([]byte, 8, 8+len(args))
	binary.LittleEndian.PutUint32(b, obj)
	binary.LittleEndian.PutUint32(b[4:], uint32(8+len(args))<<16|uint32(op))
	return append(b, args...)
}

func u32(v uint32) []byte {
	return binary.LittleEndian.AppendUint32(nil, v)
}

func cat(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}

// wstr is a Wayland string: length with the NUL, bytes, NUL, padding.
func wstr(s string) []byte {
	n := len(s) + 1
	b := binary.LittleEndian.AppendUint32(nil, uint32(n))
	b = append(b, s...)
	b = append(b, 0)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// str reads a Wayland string and returns it and what follows.
func str(b []byte) (string, []byte) {
	if len(b) < 4 {
		return "", nil
	}
	n := int(binary.LittleEndian.Uint32(b))
	padded := (n + 3) &^ 3
	if n == 0 || len(b) < 4+padded {
		return "", nil
	}
	return string(b[4 : 4+n-1]), b[4+padded:]
}

// bindArgs are wl_registry.bind's arguments: the global's name, then the
// new id as interface, version and id (an untyped new_id).
func bindArgs(name uint32, iface string, version, id uint32) []byte {
	return cat(u32(name), wstr(iface), u32(version), u32(id))
}
