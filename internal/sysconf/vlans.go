package sysconf

// VLANs: a wired port can carry tagged networks besides its own untagged
// one, so a room can be on separate control, audio and video networks with
// one cable. The port lists its VLAN IDs ("eno1.vlans": "20 30") and each
// VLAN is then a port of its own, with settings under "eno1.20.". An
// untagged port's settings and a VLAN's are the same, except that a VLAN
// has a name and isn't used for internet traffic unless it's the main port.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
)

// MaxVLANs is how many VLANs one port can have.
const MaxVLANs = 16

// maxIfName is the longest interface name Linux allows.
const maxIfName = 15

// ParseVLANs reads a list of VLAN IDs separated by spaces or commas,
// sorted and without repeats.
func ParseVLANs(s string) ([]int, error) {
	var out []int
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		n, err := strconv.Atoi(f)
		if err != nil || !ValidVLAN(n) {
			return nil, fmt.Errorf("VLAN %q isn't a number from 1 to 4094", f)
		}
		out = append(out, n)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > MaxVLANs {
		return nil, fmt.Errorf("a port can have up to %d VLANs", MaxVLANs)
	}
	return out, nil
}

// ValidVLAN reports whether id can be a VLAN ID.
func ValidVLAN(id int) bool { return id >= 1 && id <= 4094 }

func vlanText(ids []int) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.Itoa(id)
	}
	return strings.Join(s, " ")
}

// VLANKey names a VLAN in the settings: "eno1.20".
func VLANKey(parent string, id int) string { return parent + "." + strconv.Itoa(id) }

// SplitVLAN splits a VLAN's settings key into its port and ID.
func SplitVLAN(key string) (parent string, id int, ok bool) {
	parent, tag, ok := strings.Cut(key, ".")
	if !ok || !ValidPortName(parent) {
		return "", 0, false
	}
	id, err := strconv.Atoi(tag)
	if err != nil || !ValidVLAN(id) || strconv.Itoa(id) != tag {
		return "", 0, false
	}
	return parent, id, true
}

// validPort reports whether key names a port or a VLAN on one.
func validPort(key string) bool {
	_, _, vlan := SplitVLAN(key)
	return vlan || ValidPortName(key)
}

// VLANDevice is the interface name of a VLAN: its key, or with a long port
// name (USB adapters are named after their MAC address) the end of it.
func VLANDevice(parent string, id int) string {
	tag := "." + strconv.Itoa(id)
	if over := len(parent) + len(tag) - maxIfName; over > 0 {
		parent = parent[over:]
	}
	return parent + tag
}

// VLANParent finds the port a VLAN interface is on, "" if dev isn't one.
func VLANParent(dev string) string {
	base, tag, ok := strings.Cut(dev, ".")
	if !ok || base == "" {
		return ""
	}
	id, err := strconv.Atoi(tag)
	if err != nil || !ValidVLAN(id) {
		return ""
	}
	for _, p := range PortList() {
		if !p.WiFi && VLANDevice(p.Name, id) == dev {
			return p.Name
		}
	}
	return ""
}

// vlanIDs are the VLANs on a port.
func (p Port) vlanIDs() []int {
	ids, _ := ParseVLANs(p.VLANs)
	return ids
}

// normalizeVLANs tidies the ports' VLAN lists, gives each VLAN listed an
// entry, and drops the settings of those no longer listed.
func (v *Settings) normalizeVLANs() {
	listed := map[string]bool{}
	for n, p := range v.Ports {
		if _, _, vlan := SplitVLAN(n); vlan {
			continue
		}
		ids, err := ParseVLANs(p.VLANs)
		if err != nil {
			continue // Validate reports it
		}
		p.VLANs = vlanText(ids)
		v.Ports[n] = p
		for _, id := range ids {
			listed[VLANKey(n, id)] = true
		}
	}
	for k := range listed {
		if _, ok := v.Ports[k]; !ok {
			v.Ports[k] = Port{}
		}
	}
	for n := range v.Ports {
		if _, _, vlan := SplitVLAN(n); vlan && !listed[n] {
			delete(v.Ports, n)
		}
	}
	if _, _, vlan := SplitVLAN(v.Main); vlan && !listed[v.Main] {
		v.Main = ""
	}
}

// withVLANs lists ports with the VLANs set on each after it. Key is the
// name settings use; Name is the interface.
func (v Settings) withVLANs(ports []PortInfo) []PortInfo {
	var out []PortInfo
	wired := 0
	for _, p := range ports {
		if !p.WiFi {
			wired++
		}
	}
	for _, p := range ports {
		p.Key = p.Name
		out = append(out, p)
		if p.WiFi {
			continue
		}
		for _, id := range v.Ports[p.Name].vlanIDs() {
			k := VLANKey(p.Name, id)
			l := fmt.Sprintf("VLAN %d", id)
			if name := v.Ports[k].Name; name != "" {
				l = name + " (" + l
				if wired > 1 {
					l += ", " + p.Name
				}
				l += ")"
			} else if wired > 1 {
				l += " (" + p.Name + ")"
			}
			out = append(out, PortInfo{Key: k, Name: VLANDevice(p.Name, id), Parent: p.Name, VLAN: id, Label: l})
		}
	}
	return out
}

// networks is the ports and VLANs of the settings in use, for other
// sections' network port choices.
var networks atomic.Pointer[Settings]

// Networks lists the device's network ports and the VLANs on them.
func Networks() []PortInfo {
	var v Settings
	if p := networks.Load(); p != nil {
		v = *p
	}
	return v.withVLANs(PortList())
}

// publish makes cur's VLANs show in Networks. Caller holds mu.
func (s *Section) publish() {
	v := s.cur.clone()
	networks.Store(&v)
}
