package ndi

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/elliotmatson/roomnode/internal/mdns"
)

// ServiceName is the DNS-SD service NDI senders advertise.
const ServiceName = "_ndi._tcp.local."

// MDNSBrowser browses _ndi._tcp with a one-shot ("legacy unicast") mDNS
// query: it sends a PTR question to 224.0.0.251:5353 from an ephemeral port
// and collects unicast replies for Window. Standard library only.
//
// TODO: query every multicast-capable interface, not just the default route.
type MDNSBrowser struct {
	Window time.Duration // how long to collect replies; default 2s
}

// Browse implements Browser.
func (m MDNSBrowser) Browse(ctx context.Context) ([]string, error) {
	window := m.Window
	if window <= 0 {
		window = 2 * time.Second
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	dl := time.Now().Add(window)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	conn.SetDeadline(dl)
	q := buildQuery(ServiceName)
	group := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	if _, err := conn.WriteToUDP(q, group); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	buf := make([]byte, 9000)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			return keys(seen), err
		}
		for _, name := range ParseResponse(buf[:n]) {
			seen[name] = true
		}
	}
	return keys(seen), nil
}

// BrowseAddrs implements AddrBrowser: the senders found, each with its
// address ("ip:port", or "" when no reply gave one).
func (m MDNSBrowser) BrowseAddrs(ctx context.Context) (map[string]string, error) {
	window := m.Window
	if window <= 0 {
		window = 2 * time.Second
	}
	found, err := mdns.Browse(ctx, "_ndi._tcp", window)
	out := map[string]string{}
	for _, in := range found {
		addr := ""
		if in.Addr != "" && in.Port > 0 {
			addr = net.JoinHostPort(in.Addr, strconv.Itoa(in.Port))
		}
		out[in.Name] = addr
	}
	return out, err
}

func buildQuery(name string) []byte {
	msg := make([]byte, 12, 64) // id 0, flags 0, 1 question
	binary.BigEndian.PutUint16(msg[4:], 1)
	for _, l := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		msg = append(msg, byte(len(l)))
		msg = append(msg, l...)
	}
	msg = append(msg, 0, 0, 12, 0, 1) // QTYPE PTR, QCLASS IN
	return msg
}

// ParseResponse extracts NDI instance names from PTR records for
// _ndi._tcp.local in a DNS message (answers and additionals). Malformed
// messages yield what could be parsed before the error.
func ParseResponse(msg []byte) []string {
	if len(msg) < 12 || msg[2]&0x80 == 0 { // not a response
		return nil
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	rrs := int(binary.BigEndian.Uint16(msg[6:])) + int(binary.BigEndian.Uint16(msg[8:])) + int(binary.BigEndian.Uint16(msg[10:]))
	off := 12
	for i := 0; i < qd; i++ {
		_, n, err := readName(msg, off)
		if err != nil || n+4 > len(msg) {
			return nil
		}
		off = n + 4
	}
	var out []string
	for i := 0; i < rrs; i++ {
		owner, n, err := readName(msg, off)
		if err != nil || n+10 > len(msg) {
			return out
		}
		typ := binary.BigEndian.Uint16(msg[n:])
		rdlen := int(binary.BigEndian.Uint16(msg[n+8:]))
		rdata := n + 10
		if rdata+rdlen > len(msg) {
			return out
		}
		if typ == 12 && isService(owner) {
			if target, _, err := readName(msg, rdata); err == nil && len(target) == 4 && isService(target[1:]) {
				out = append(out, target[0])
			}
		}
		off = rdata + rdlen
	}
	return out
}

func isService(labels []string) bool {
	return len(labels) == 3 && strings.EqualFold(labels[0], "_ndi") && strings.EqualFold(labels[1], "_tcp") && strings.EqualFold(labels[2], "local")
}

// readName reads a (possibly compressed) name as raw labels and returns the
// offset just past it in the original position.
func readName(msg []byte, off int) ([]string, int, error) {
	var labels []string
	end, jumps := -1, 0
	for {
		if off >= len(msg) {
			return nil, 0, errors.New("name overflow")
		}
		l := int(msg[off])
		switch {
		case l == 0:
			if end < 0 {
				end = off + 1
			}
			return labels, end, nil
		case l&0xC0 == 0xC0:
			if off+1 >= len(msg) || jumps > 16 {
				return nil, 0, errors.New("bad pointer")
			}
			if end < 0 {
				end = off + 2
			}
			off = int(binary.BigEndian.Uint16(msg[off:]) & 0x3FFF)
			jumps++
		case l&0xC0 != 0:
			return nil, 0, errors.New("bad label")
		default:
			if off+1+l > len(msg) {
				return nil, 0, errors.New("label overflow")
			}
			labels = append(labels, string(msg[off+1:off+1+l]))
			off += 1 + l
		}
	}
}

// cleanName trims a source name and drops control characters.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}
