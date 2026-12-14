package birddog

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// A minimal server-push WebSocket (RFC 6455): text frames out, client frames
// read only to notice disconnects. Enough for BirdDog's status socket without
// pulling in a dependency.

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Hijack clears the server's timeouts, and the socket only writes when the
// source changes, so without its own a client that vanished (power cut,
// cable pulled) would hold one of MaxStatusClients for good. So: a ping
// every pingEvery, and a client that sends nothing (not even the pong
// every client owes a ping, RFC 6455 5.5.2) for readWait is gone. Vars so
// tests can shorten them.
var (
	pingEvery = 30 * time.Second
	readWait  = 2*pingEvery + 10*time.Second
)

// MaxStatusClients caps open status sockets; more are refused with 503.
const MaxStatusClients = 32

// Status returns the handler for port 6790. Each client gets the current
// status on connect and every change after that.
func (s *Server) Status() http.Handler {
	slots := make(chan struct{}, MaxStatusClients)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "too many status clients", http.StatusServiceUnavailable)
			return
		}
		conn, rw, err := upgrade(w, r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer conn.Close()

		updates, unsubscribe := s.mgr.Subscribe()
		defer unsubscribe()

		closed := make(chan struct{})
		go func() { // drain client frames until it goes away or goes quiet
			_, _ = io.Copy(io.Discard, &aliveReader{conn: conn, r: rw.Reader})
			close(closed)
		}()

		write := func(frame func(io.Writer) error) error {
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := frame(rw.Writer); err != nil {
				return err
			}
			return rw.Flush()
		}
		send := func(v any) error {
			b, _ := json.Marshal(v)
			return write(func(w io.Writer) error { return writeTextFrame(w, b) })
		}

		if err := send(statusMessage(s.mgr.Status())); err != nil {
			return
		}
		ping := time.NewTicker(pingEvery)
		defer ping.Stop()
		for {
			select {
			case st, ok := <-updates:
				if !ok || send(statusMessage(st)) != nil {
					return
				}
			case <-ping.C:
				if write(writePingFrame) != nil {
					return
				}
			case <-closed:
				return
			case <-r.Context().Done():
				return
			}
		}
	})
}

type badRequest string

func (e badRequest) Error() string { return string(e) }

func upgrade(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		return nil, nil, badRequest("websocket upgrade required")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		return nil, nil, badRequest("missing Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, badRequest("hijacking not supported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
	if err == nil {
		err = rw.Flush()
	}
	if err == nil {
		err = conn.SetReadDeadline(time.Now().Add(readWait))
	}
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, rw, nil
}

// aliveReader reads from the client, giving it readWait more after
// anything it sends.
type aliveReader struct {
	conn net.Conn
	r    io.Reader
}

func (a *aliveReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 {
		_ = a.conn.SetReadDeadline(time.Now().Add(readWait))
	}
	return n, err
}

func writePingFrame(w io.Writer) error {
	_, err := w.Write([]byte{0x89, 0}) // FIN + ping, no payload
	return err
}

func writeTextFrame(w io.Writer, payload []byte) error {
	hdr := []byte{0x81} // FIN + text
	switch n := len(payload); {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 126, 0, 0)
		binary.BigEndian.PutUint16(hdr[2:], uint16(n))
	default:
		hdr = append(hdr, 127, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}
