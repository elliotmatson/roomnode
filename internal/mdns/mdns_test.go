package mdns

import (
	"encoding/binary"
	"net"
	"testing"
)

// reply builds an mDNS response by hand. Names are label lists; a name
// whose first element is "@ptr" is compressed: a pointer to the offset
// given by the second element (an int).
type reply struct {
	b     []byte
	count int
}

func newReply() *reply { return &reply{b: make([]byte, 12)} }

func (r *reply) name(labels []string) { r.b = appendName(r.b, labels) }

func (r *reply) rr(name []string, typ uint16, rdata func()) {
	r.name(name)
	r.b = binary.BigEndian.AppendUint16(r.b, typ)
	r.b = binary.BigEndian.AppendUint16(r.b, 1)
	r.b = binary.BigEndian.AppendUint32(r.b, 120)
	lenAt := len(r.b)
	r.b = append(r.b, 0, 0)
	start := len(r.b)
	rdata()
	binary.BigEndian.PutUint16(r.b[lenAt:], uint16(len(r.b)-start))
	r.count++
}

func (r *reply) bytes() []byte {
	r.b[2] = 0x84 // response, authoritative
	binary.BigEndian.PutUint16(r.b[6:], uint16(r.count))
	return r.b
}

func TestRecordsWithDotsInInstanceName(t *testing.T) {
	svc := splitName("_ndi._tcp.local")
	inst := append([]string{"EMSTUDIO.THEPROMISEDLAN.ONLINE (EM-STUDIO - NDI 1)"}, svc...)
	host := []string{"EM-STUDIO", "local"}

	r := newReply()
	r.rr(svc, typePTR, func() { r.name(inst) })
	r.rr(inst, 16, func() { r.b = append(r.b, 3, 'a', '=', '1') }) // TXT, skipped
	r.rr(inst, typeSRV, func() {
		r.b = append(r.b, 0, 0, 0, 0)
		r.b = binary.BigEndian.AppendUint16(r.b, 5961)
		// Compressed target: "EM-STUDIO" then a pointer to "local" in
		// the PTR's owner name (offset 12 + len("_ndi")+1 + len("_tcp")+1).
		r.b = append(r.b, 9)
		r.b = append(r.b, "EM-STUDIO"...)
		r.b = binary.BigEndian.AppendUint16(r.b, 0xC000|uint16(12+5+5))
	})
	r.rr(host, 28, func() { r.b = append(r.b, make([]byte, 16)...) }) // AAAA, skipped
	r.rr(host, typeA, func() { r.b = append(r.b, 10, 0, 20, 108) })

	rs := newRecords()
	rs.add(r.bytes(), svc, net.IPv4(10, 0, 20, 1))
	got := rs.instances(svc)
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	in := got[0]
	if in.Name != "EMSTUDIO.THEPROMISEDLAN.ONLINE (EM-STUDIO - NDI 1)" || in.Port != 5961 ||
		in.Host != "EM-STUDIO.local" || in.Addr != "10.0.20.108" {
		t.Fatalf("got %+v", in)
	}
}

func TestRecordsCaseAndFallbackAddress(t *testing.T) {
	svc := splitName("_companion-satellite._tcp.local")
	inst := append([]string{"Companion"}, svc...)
	r := newReply()
	r.rr([]string{"_COMPANION-SATELLITE", "_TCP", "LOCAL"}, typePTR, func() { r.name(inst) })
	rs := newRecords()
	rs.add(r.bytes(), svc, net.IPv4(10, 0, 0, 5))
	got := rs.instances(svc)
	if len(got) != 1 || got[0].Addr != "10.0.0.5" || got[0].Port != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestRecordsTruncated(t *testing.T) {
	svc := splitName("_ndi._tcp.local")
	r := newReply()
	r.rr(svc, typePTR, func() { r.name(append([]string{"Cam"}, svc...)) })
	msg := r.bytes()
	rs := newRecords()
	for n := 0; n < len(msg); n++ {
		rs.add(msg[:n], svc, nil) // must not panic
	}
}

func TestPickAddrPrefersLocalSubnet(t *testing.T) {
	_, dev, _ := net.ParseCIDR("10.0.40.0/22")
	addrs := []string{"10.0.20.10", "10.0.20.108", "10.0.43.157"}
	if got := pickAddr(addrs, []*net.IPNet{dev}); got != "10.0.43.157" {
		t.Fatalf("got %s, want the address on the local subnet", got)
	}
	if got := pickAddr(addrs, nil); got != "10.0.20.10" {
		t.Fatalf("got %s, want the first", got)
	}
	if got := pickAddr(nil, []*net.IPNet{dev}); got != "" {
		t.Fatalf("got %q", got)
	}
}
