package mdns

import (
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func TestReadAnswers(t *testing.T) {
	q := dnsmessage.MustNewName("_ndi._tcp.local.")
	inst := dnsmessage.MustNewName("STUDIO (Cam 1)._ndi._tcp.local.")
	host := dnsmessage.MustNewName("studio.local.")
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: true})
	_ = b.StartAnswers()
	_ = b.PTRResource(dnsmessage.ResourceHeader{Name: q, Class: dnsmessage.ClassINET}, dnsmessage.PTRResource{PTR: inst})
	_ = b.SRVResource(dnsmessage.ResourceHeader{Name: inst, Class: dnsmessage.ClassINET}, dnsmessage.SRVResource{Target: host, Port: 5961})
	_ = b.TXTResource(dnsmessage.ResourceHeader{Name: inst, Class: dnsmessage.ClassINET}, dnsmessage.TXTResource{TXT: []string{"a=1"}})
	_ = b.StartAdditionals()
	_ = b.AAAAResource(dnsmessage.ResourceHeader{Name: host, Class: dnsmessage.ClassINET}, dnsmessage.AAAAResource{})
	_ = b.TXTResource(dnsmessage.ResourceHeader{Name: inst, Class: dnsmessage.ClassINET}, dnsmessage.TXTResource{TXT: []string{"b=2"}})
	_ = b.AResource(dnsmessage.ResourceHeader{Name: host, Class: dnsmessage.ClassINET}, dnsmessage.AResource{A: [4]byte{10, 0, 0, 7}})
	msg, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	var p dnsmessage.Parser
	if _, err := p.Start(msg); err != nil {
		t.Fatal(err)
	}
	_ = p.SkipAllQuestions()
	ptr, srv, addr := map[string]bool{}, map[string]dnsmessage.SRVResource{}, map[string]string{}
	done := make(chan struct{})
	go func() {
		readAll(&p, q, ptr, srv, addr, &net.UDPAddr{IP: net.IPv4(10, 0, 0, 7)})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("readAll never returned (unconsumed record)")
	}
	if !ptr[inst.String()] || srv[inst.String()].Port != 5961 || addr[host.String()] != "10.0.0.7" {
		t.Fatalf("ptr=%v srv=%v addr=%v", ptr, srv, addr)
	}
	if got := instanceLabel(inst.String(), q.String()); got != "STUDIO (Cam 1)" {
		t.Fatalf("label %q", got)
	}
}
