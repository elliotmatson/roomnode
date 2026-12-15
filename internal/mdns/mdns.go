// Package mdns finds services on the local network with one-shot multicast
// DNS queries (RFC 6762 "legacy unicast": answers come back to our port, so
// it works alongside avahi, which owns port 5353).
package mdns

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Instance is one service found.
type Instance struct {
	Name string // instance name, e.g. "Companion (studio-mac)"
	Host string // target host name
	Addr string // IPv4 address, one on this machine's own subnets if any
	Port int
}

var group = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

const (
	typeA   = 1
	typePTR = 12
	typeSRV = 33
)

// Browse asks for service (e.g. "_comp-sat-tcp._tcp") and collects
// answers until wait has passed.
//
// Replies are read by hand, label by label: instance names may contain
// dots ("HOST.EXAMPLE.COM (Cam 1)" is one label), which general DNS
// libraries reject as invalid host names.
func Browse(ctx context.Context, service string, wait time.Duration) ([]Instance, error) {
	svc := splitName(strings.TrimSuffix(service, ".") + ".local")
	rs := newRecords()
	if err := ask(ctx, query(svc, typePTR), wait, rs, svc); err != nil {
		return nil, err
	}
	// A reply can name the host (SRV) without its address. Then ask for
	// the host's address rather than use the replier's: an mDNS reflector
	// on another subnet answers for hosts that aren't it.
	var hosts [][]string
	asked := map[string]bool{}
	for k := range rs.ptr {
		if s, ok := rs.srv[k]; ok && len(rs.addr[key(s.target)]) == 0 && !asked[key(s.target)] {
			asked[key(s.target)] = true
			hosts = append(hosts, s.target)
		}
	}
	for _, h := range hosts {
		_ = ask(ctx, query(h, typeA), wait/2, rs, svc)
	}
	return rs.instances(svc), nil
}

// Interfaces lists the network interfaces multicast can be used on: up, with
// an IPv4 address, and not a tunnel. Each port and VLAN is its own network.
func Interfaces() []net.Interface {
	all, _ := net.Interfaces()
	var out []net.Interface
	for _, i := range all {
		const want = net.FlagUp | net.FlagMulticast
		if i.Flags&want == want && i.Flags&(net.FlagLoopback|net.FlagPointToPoint) == 0 && ipv4Of(i) != nil {
			out = append(out, i)
		}
	}
	return out
}

func ipv4Of(i net.Interface) net.IP {
	as, _ := i.Addrs()
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			return n.IP.To4()
		}
	}
	return nil
}

// Listen opens a socket on each network to send multicast queries from:
// the kernel sends multicast out of the interface with the socket's own
// address. Without any network it's one socket on the default route.
func Listen() ([]*net.UDPConn, error) {
	var out []*net.UDPConn
	for _, i := range Interfaces() {
		if c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ipv4Of(i)}); err == nil {
			out = append(out, c)
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	return []*net.UDPConn{c}, nil
}

// Ask sends q to the mDNS group on every network (twice: a packet can be
// lost) and calls reply, one at a time, for each answer until wait has
// passed. It fails only if q couldn't be sent anywhere.
func Ask(ctx context.Context, q []byte, wait time.Duration, reply func(msg []byte, from net.IP)) error {
	conns, err := Listen()
	if err != nil {
		return err
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	errs := make([]error, len(conns))
	for i, c := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = askOn(ctx, c, q, wait, func(msg []byte, from net.IP) {
				mu.Lock()
				defer mu.Unlock()
				reply(msg, from)
			})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err == nil {
			return nil
		}
	}
	return errors.Join(errs...)
}

func askOn(ctx context.Context, conn *net.UDPConn, q []byte, wait time.Duration, reply func([]byte, net.IP)) error {
	defer conn.Close()
	// Closing the socket ends a write or read that ignores the deadline
	// (a host that holds back multicast).
	stop := time.AfterFunc(wait+time.Second, func() { conn.Close() })
	defer stop.Stop()
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	if _, err := conn.WriteToUDP(q, group); err != nil {
		return err
	}
	// Ask twice: a packet can be lost.
	go func() {
		time.Sleep(wait / 3)
		_, _ = conn.WriteToUDP(q, group)
	}()
	buf := make([]byte, 9000)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return nil
		}
		reply(buf[:n], from.IP)
	}
}

// ask sends q and reads replies into rs until wait has passed.
func ask(ctx context.Context, q []byte, wait time.Duration, rs *records, svc []string) error {
	return Ask(ctx, q, wait, func(msg []byte, from net.IP) { rs.add(msg, svc, from) })
}

// records is what the replies said, by lower-cased name key.
type records struct {
	ptr  map[string][]string // instance key -> instance labels
	from map[string]string   // instance key -> address of the replier
	srv  map[string]srvRec   // instance key -> target, port
	addr map[string][]string // host key -> IPv4 addresses, in order seen
}

type srvRec struct {
	target []string
	port   int
}

func newRecords() *records {
	return &records{ptr: map[string][]string{}, from: map[string]string{}, srv: map[string]srvRec{}, addr: map[string][]string{}}
}

func key(labels []string) string { return strings.ToLower(strings.Join(labels, "\x00")) }

// add reads one reply. Malformed or truncated replies are dropped from
// the first bad record on.
func (rs *records) add(msg []byte, svc []string, from net.IP) {
	if len(msg) < 12 {
		return
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	rr := int(binary.BigEndian.Uint16(msg[6:])) + int(binary.BigEndian.Uint16(msg[8:])) + int(binary.BigEndian.Uint16(msg[10:]))
	off := 12
	for i := 0; i < qd; i++ {
		_, next, err := readName(msg, off)
		if err != nil || next+4 > len(msg) {
			return
		}
		off = next + 4
	}
	for i := 0; i < rr && i < 512; i++ {
		name, next, err := readName(msg, off)
		if err != nil || next+10 > len(msg) {
			return
		}
		typ := binary.BigEndian.Uint16(msg[next:])
		rdlen := int(binary.BigEndian.Uint16(msg[next+8:]))
		rd := next + 10
		if rd+rdlen > len(msg) {
			return
		}
		switch typ {
		case typePTR:
			if key(name) == key(svc) {
				if inst, _, err := readName(msg, rd); err == nil {
					rs.ptr[key(inst)] = inst
					if from != nil {
						rs.from[key(inst)] = from.String()
					}
				}
			}
		case typeSRV:
			if rdlen >= 7 {
				if target, _, err := readName(msg, rd+6); err == nil {
					rs.srv[key(name)] = srvRec{target: target, port: int(binary.BigEndian.Uint16(msg[rd+4:]))}
				}
			}
		case typeA:
			if rdlen == 4 {
				a := net.IP(msg[rd : rd+4]).String()
				if !slices.Contains(rs.addr[key(name)], a) {
					rs.addr[key(name)] = append(rs.addr[key(name)], a)
				}
			}
		}
		off = rd + rdlen
	}
}

// pickAddr chooses among a host's addresses: one on a subnet this machine
// is on (reachable without a router or firewall in between), otherwise the
// first. A computer on several networks advertises them all, and only some
// may be reachable from here.
func pickAddr(addrs []string, local []*net.IPNet) string {
	for _, a := range addrs {
		ip := net.ParseIP(a)
		for _, n := range local {
			if ip != nil && n.Contains(ip) {
				return a
			}
		}
	}
	if len(addrs) > 0 {
		return addrs[0]
	}
	return ""
}

// localNets is this machine's IPv4 subnets (loopback left out).
var localNets = func() []*net.IPNet {
	var out []*net.IPNet
	as, _ := net.InterfaceAddrs()
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			out = append(out, n)
		}
	}
	return out
}

// instances pairs each instance with its host, port and address.
func (rs *records) instances(svc []string) []Instance {
	var out []Instance
	for k, labels := range rs.ptr {
		if len(labels) != len(svc)+1 {
			continue
		}
		in := Instance{Name: labels[0]}
		if s, ok := rs.srv[k]; ok {
			in.Host = strings.Join(s.target, ".")
			in.Port = s.port
			in.Addr = pickAddr(rs.addr[key(s.target)], localNets())
		}
		if in.Addr == "" {
			in.Addr = rs.from[k]
		}
		if in.Addr != "" {
			out = append(out, in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func splitName(s string) []string { return strings.Split(strings.Trim(s, "."), ".") }

// query is a question of type qtype for name, from an ephemeral port
// (legacy unicast), so answers come straight back to us.
func query(name []string, qtype byte) []byte {
	b := []byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	b = appendName(b, name)
	return append(b, 0, qtype, 0, 1)
}

func appendName(b []byte, labels []string) []byte {
	for _, l := range labels {
		if len(l) > 63 {
			l = l[:63]
		}
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return append(b, 0)
}

// readName reads a (possibly compressed) name as raw labels and returns
// the offset just past it.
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

// Cache browses in the background and keeps the last answer.
type Cache struct {
	Service string
	Every   time.Duration // default 30s

	once sync.Once
	mu   sync.Mutex
	last []Instance
}

// Instances returns what was found most recently, starting the background
// browse on first use.
func (c *Cache) Instances() []Instance {
	c.once.Do(func() { go c.run() })
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Instance(nil), c.last...)
}

func (c *Cache) run() {
	every := c.Every
	if every == 0 {
		every = 30 * time.Second
	}
	for {
		got, err := Browse(context.Background(), c.Service, 2*time.Second)
		if err == nil {
			c.mu.Lock()
			c.last = got
			c.mu.Unlock()
		}
		time.Sleep(every)
	}
}
