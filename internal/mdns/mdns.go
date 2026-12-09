// Package mdns finds services on the local network with one-shot multicast
// DNS queries (RFC 6762 "legacy unicast": answers come back to our port, so
// it works alongside avahi, which owns port 5353).
package mdns

import (
	"context"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Instance is one service found.
type Instance struct {
	Name string // instance name, e.g. "Companion (studio-mac)"
	Host string // target host name
	Addr string // IPv4 address
	Port int
}

var group = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

// Browse asks for service (e.g. "_companion-satellite._tcp") and collects
// answers until wait has passed.
func Browse(ctx context.Context, service string, wait time.Duration) ([]Instance, error) {
	qname, err := dnsmessage.NewName(strings.TrimSuffix(service, ".") + ".local.")
	if err != nil {
		return nil, err
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{})
	b.EnableCompression()
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: qname, Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET})
	q, err := b.Finish()
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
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
		return nil, err
	}
	// Ask twice: a packet can be lost.
	go func() {
		time.Sleep(wait / 3)
		_, _ = conn.WriteToUDP(q, group)
	}()

	ptr := map[string]bool{}
	srv := map[string]dnsmessage.SRVResource{}
	addr := map[string]string{}
	buf := make([]byte, 9000)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		var p dnsmessage.Parser
		if _, err := p.Start(buf[:n]); err != nil {
			continue
		}
		_ = p.SkipAllQuestions()
		readAll(&p, qname, ptr, srv, addr, from)
	}
	var out []Instance
	for name := range ptr {
		in := Instance{Name: instanceLabel(name, qname.String())}
		if s, ok := srv[name]; ok {
			in.Host = strings.TrimSuffix(s.Target.String(), ".")
			in.Port = int(s.Port)
			in.Addr = addr[s.Target.String()]
		}
		if in.Addr == "" {
			in.Addr = addr["from:"+name]
		}
		if in.Addr != "" {
			out = append(out, in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// readAll reads the answer and additional records of a reply. Every
// record must be consumed (read or skipped in its own section): a record
// left unread is returned again by the next header call, forever.
func readAll(p *dnsmessage.Parser, q dnsmessage.Name, ptr map[string]bool,
	srv map[string]dnsmessage.SRVResource, addr map[string]string, from *net.UDPAddr) {
	for i := 0; i < 256; i++ {
		h, err := p.AnswerHeader()
		if err != nil {
			break
		}
		if !read(p, h, q, ptr, srv, addr, from) && p.SkipAnswer() != nil {
			return
		}
	}
	if p.SkipAllAuthorities() != nil {
		return
	}
	for i := 0; i < 256; i++ {
		h, err := p.AdditionalHeader()
		if err != nil {
			break
		}
		if !read(p, h, q, ptr, srv, addr, nil) && p.SkipAdditional() != nil {
			return
		}
	}
}

// read consumes a PTR, SRV or A record and reports true; other types are
// left for the caller to skip.
func read(p *dnsmessage.Parser, h dnsmessage.ResourceHeader, q dnsmessage.Name, ptr map[string]bool,
	srv map[string]dnsmessage.SRVResource, addr map[string]string, from *net.UDPAddr) bool {
	switch h.Type {
	case dnsmessage.TypePTR:
		r, err := p.PTRResource()
		if err == nil && strings.EqualFold(h.Name.String(), q.String()) {
			ptr[r.PTR.String()] = true
			if from != nil {
				addr["from:"+r.PTR.String()] = from.IP.String()
			}
		}
	case dnsmessage.TypeSRV:
		if r, err := p.SRVResource(); err == nil {
			srv[h.Name.String()] = r
		}
	case dnsmessage.TypeA:
		if r, err := p.AResource(); err == nil {
			addr[h.Name.String()] = net.IP(r.A[:]).String()
		}
	default:
		return false
	}
	return true
}

// instanceLabel turns "Studio\032Mac._companion-satellite._tcp.local." into
// "Studio Mac".
func instanceLabel(name, service string) string {
	s := strings.TrimSuffix(name, "."+service)
	s = strings.TrimSuffix(s, service)
	return strings.ReplaceAll(strings.ReplaceAll(s, `\032`, " "), `\`, "")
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
