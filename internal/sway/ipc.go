// Package sway is a minimal native client for the sway (i3-ipc) IPC protocol.
//
// Every message is framed as:
//
//	"i3-ipc" | uint32 payload length | uint32 message type | payload (JSON)
//
// with integers in the host's native byte order. Event messages have the
// high bit of the type set.
package sway

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Message types.
const (
	RunCommand    uint32 = 0
	GetWorkspaces uint32 = 1
	Subscribe     uint32 = 2
	GetOutputs    uint32 = 3
	GetTree       uint32 = 4
	GetVersion    uint32 = 7
)

// Event types (high bit set).
const (
	EventFlag      uint32 = 1 << 31
	EventWorkspace        = EventFlag | 0
	EventOutput           = EventFlag | 1
	EventWindow           = EventFlag | 3
	EventShutdown         = EventFlag | 6
)

const magic = "i3-ipc"

// maxPayload bounds replies so a corrupt stream can't allocate unbounded memory.
const maxPayload = 64 << 20

// WriteMessage writes one framed message.
func WriteMessage(w io.Writer, typ uint32, payload []byte) error {
	buf := make([]byte, 0, 14+len(payload))
	buf = append(buf, magic...)
	buf = binary.NativeEndian.AppendUint32(buf, uint32(len(payload)))
	buf = binary.NativeEndian.AppendUint32(buf, typ)
	buf = append(buf, payload...)
	_, err := w.Write(buf)
	return err
}

// ReadMessage reads one framed message.
func ReadMessage(r io.Reader) (typ uint32, payload []byte, err error) {
	var hdr [14]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	if string(hdr[:6]) != magic {
		return 0, nil, fmt.Errorf("sway ipc: bad magic %q", hdr[:6])
	}
	n := binary.NativeEndian.Uint32(hdr[6:10])
	typ = binary.NativeEndian.Uint32(hdr[10:14])
	if n > maxPayload {
		return 0, nil, fmt.Errorf("sway ipc: payload too large (%d bytes)", n)
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return typ, payload, nil
}

// SocketPath returns $SWAYSOCK, or a sway socket under runtimeDir (e.g.
// /run/user/1000) when SWAYSOCK is unset. Sway leaves stale sockets behind
// when it crashes, so the newest one that accepts a connection is chosen.
func SocketPath(runtimeDir string) (string, error) {
	if p := os.Getenv("SWAYSOCK"); p != "" {
		return p, nil
	}
	if runtimeDir == "" {
		runtimeDir = os.Getenv("XDG_RUNTIME_DIR")
	}
	m, _ := filepath.Glob(filepath.Join(runtimeDir, "sway-ipc.*.sock"))
	if len(m) == 0 {
		return "", fmt.Errorf("sway ipc: no SWAYSOCK and no sway-ipc.*.sock in %q (is sway running?)", runtimeDir)
	}
	sort.SliceStable(m, func(i, j int) bool { return modTime(m[i]).After(modTime(m[j])) })
	for _, p := range m {
		if c, err := net.DialTimeout("unix", p, 250*time.Millisecond); err == nil {
			c.Close()
			return p, nil
		}
	}
	return m[0], nil
}

func modTime(p string) time.Time {
	if fi, err := os.Stat(p); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// Client is a request/response connection to sway. Safe for concurrent use.
type Client struct {
	mu   sync.Mutex
	conn net.Conn
	rd   *bufio.Reader
}

// Dial connects to the sway socket at path.
func Dial(path string) (*Client, error) {
	c, err := net.Dial("unix", path)
	if err != nil {
		return nil, fmt.Errorf("sway ipc: %w", err)
	}
	return &Client{conn: c, rd: bufio.NewReader(c)}, nil
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// Request sends one message and returns the reply payload.
func (c *Client) Request(typ uint32, payload []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := WriteMessage(c.conn, typ, payload); err != nil {
		return nil, fmt.Errorf("sway ipc: write: %w", err)
	}
	for {
		rt, rp, err := ReadMessage(c.rd)
		if err != nil {
			return nil, fmt.Errorf("sway ipc: read: %w", err)
		}
		if rt&EventFlag != 0 {
			continue // stray event; skip
		}
		if rt != typ {
			return nil, fmt.Errorf("sway ipc: reply type %d for request %d", rt, typ)
		}
		return rp, nil
	}
}

// CommandResult is one entry of a RUN_COMMAND reply.
type CommandResult struct {
	Success    bool   `json:"success"`
	ParseError bool   `json:"parse_error,omitempty"`
	Error      string `json:"error,omitempty"`
}

// Run executes sway commands (separated by ';' or ',') and returns an error
// listing every failed command.
func (c *Client) Run(cmd string) error {
	rp, err := c.Request(RunCommand, []byte(cmd))
	if err != nil {
		return err
	}
	var res []CommandResult
	if err := json.Unmarshal(rp, &res); err != nil {
		return fmt.Errorf("sway ipc: bad RUN_COMMAND reply: %w", err)
	}
	var errs []string
	for _, r := range res {
		if !r.Success {
			errs = append(errs, r.Error)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("sway: %q: %s", cmd, strings.Join(errs, "; "))
	}
	return nil
}

// Rect is a sway geometry.
type Rect struct {
	X, Y, Width, Height int
}

// Node is a container in the sway tree (subset of fields).
type Node struct {
	ID             int64   `json:"id"`
	Name           string  `json:"name"`
	Type           string  `json:"type"` // root, output, workspace, con, floating_con
	AppID          string  `json:"app_id"`
	PID            int     `json:"pid"`
	Focused        bool    `json:"focused"`
	FullscreenMode int     `json:"fullscreen_mode"`
	Rect           Rect    `json:"rect"`
	Nodes          []*Node `json:"nodes"`
	FloatingNodes  []*Node `json:"floating_nodes"`
}

// Walk calls f for n and every descendant, depth first.
func (n *Node) Walk(f func(*Node)) {
	if n == nil {
		return
	}
	f(n)
	for _, c := range n.Nodes {
		c.Walk(f)
	}
	for _, c := range n.FloatingNodes {
		c.Walk(f)
	}
}

// Windows returns all views (containers with a pid or app_id).
func (n *Node) Windows() []*Node {
	var out []*Node
	n.Walk(func(x *Node) {
		if (x.Type == "con" || x.Type == "floating_con") && (x.PID > 0 || x.AppID != "") {
			out = append(out, x)
		}
	})
	return out
}

// Tree returns the layout tree (GET_TREE).
func (c *Client) Tree() (*Node, error) {
	rp, err := c.Request(GetTree, nil)
	if err != nil {
		return nil, err
	}
	var n Node
	if err := json.Unmarshal(rp, &n); err != nil {
		return nil, fmt.Errorf("sway ipc: bad GET_TREE reply: %w", err)
	}
	return &n, nil
}

// Mode is an output mode.
type Mode struct {
	Width   int `json:"width"`
	Height  int `json:"height"`
	Refresh int `json:"refresh"` // mHz
}

// Output is one entry of GET_OUTPUTS.
type Output struct {
	Name        string `json:"name"`
	Make        string `json:"make"`
	Model       string `json:"model"`
	Active      bool   `json:"active"`
	Transform   string `json:"transform"`
	CurrentMode Mode   `json:"current_mode"`
	Modes       []Mode `json:"modes"`
	CurrentWS   string `json:"current_workspace"`
}

// Outputs returns the outputs (GET_OUTPUTS).
func (c *Client) Outputs() ([]Output, error) {
	rp, err := c.Request(GetOutputs, nil)
	if err != nil {
		return nil, err
	}
	var out []Output
	if err := json.Unmarshal(rp, &out); err != nil {
		return nil, fmt.Errorf("sway ipc: bad GET_OUTPUTS reply: %w", err)
	}
	return out, nil
}

// Event is one subscribed event.
type Event struct {
	Type    uint32
	Change  string // e.g. "new", "close", "focus" for window events
	Payload json.RawMessage
}

// SubscribeEvents opens a dedicated connection subscribed to the named
// events (e.g. "window", "output") and delivers them until ctx is done or the
// connection fails; the channel is then closed.
func SubscribeEvents(ctx context.Context, path string, events ...string) (<-chan Event, error) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return nil, fmt.Errorf("sway ipc: %w", err)
	}
	body, _ := json.Marshal(events)
	if err := WriteMessage(conn, Subscribe, body); err != nil {
		conn.Close()
		return nil, err
	}
	rd := bufio.NewReader(conn)
	typ, rp, err := ReadMessage(rd)
	if err != nil {
		conn.Close()
		return nil, err
	}
	var ok struct{ Success bool }
	if typ != Subscribe || json.Unmarshal(rp, &ok) != nil || !ok.Success {
		conn.Close()
		return nil, errors.New("sway ipc: subscribe rejected: " + string(rp))
	}
	ch := make(chan Event, 16)
	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	go func() {
		defer close(ch)
		for {
			t, p, err := ReadMessage(rd)
			if err != nil {
				return
			}
			var ev struct{ Change string }
			_ = json.Unmarshal(p, &ev)
			select {
			case ch <- Event{Type: t, Change: ev.Change, Payload: p}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}
