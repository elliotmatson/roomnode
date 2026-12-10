package web

import (
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Interface is one network interface for the dashboard.
type Interface struct {
	Name  string   `json:"name"`
	MAC   string   `json:"mac,omitempty"`
	IPs   []string `json:"ips"`
	Speed string   `json:"speed,omitempty"` // e.g. "1 Gb/s"
	Up    bool     `json:"up"`
	// Link is "Connected", "No cable" or "" (unknown).
	Link string `json:"link,omitempty"`
}

// SystemInfo is read from the running system (Linux /proc and /sys; other
// systems get what the standard library knows).
type SystemInfo struct {
	Uptime     time.Duration `json:"-"`
	UptimeText string        `json:"uptime,omitempty"`
	Load       string        `json:"load,omitempty"`   // 1-minute load average
	Memory     string        `json:"memory,omitempty"` // "1.2 GB of 7.6 GB used"
	CPUs       int           `json:"cpus,omitempty"`
	Interfaces []Interface   `json:"interfaces"`
}

// ReadSystem reads SystemInfo. root is "/" outside tests.
func ReadSystem(root string, cpus int) SystemInfo {
	si := SystemInfo{CPUs: cpus}
	if b, err := os.ReadFile(filepath.Join(root, "proc/uptime")); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			if secs, err := strconv.ParseFloat(f[0], 64); err == nil {
				si.Uptime = time.Duration(secs) * time.Second
				si.UptimeText = HumanDuration(si.Uptime)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "proc/loadavg")); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			si.Load = f[0]
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "proc/meminfo")); err == nil {
		kv := map[string]float64{}
		for _, l := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(l, ":")
			if f := strings.Fields(v); ok && len(f) > 0 {
				n, _ := strconv.ParseFloat(f[0], 64)
				kv[k] = n * 1024
			}
		}
		if t := kv["MemTotal"]; t > 0 {
			si.Memory = fmt.Sprintf("%s of %s used", humanBytes(t-kv["MemAvailable"]), humanBytes(t))
		}
	}
	si.Interfaces = interfaces(root)
	return si
}

func interfaces(root string) []Interface {
	ifs, _ := net.Interfaces()
	var out []Interface
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 {
			continue
		}
		it := Interface{Name: i.Name, MAC: i.HardwareAddr.String(), Up: i.Flags&net.FlagUp != 0}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLinkLocalUnicast() {
				it.IPs = append(it.IPs, n.IP.String())
			}
		}
		dir := filepath.Join(root, "sys/class/net", i.Name)
		_, err := os.Stat(filepath.Join(dir, "device"))
		physical := err == nil
		if b, err := os.ReadFile(filepath.Join(dir, "carrier")); err == nil && physical {
			if strings.TrimSpace(string(b)) == "1" {
				it.Link = "Connected"
			} else {
				it.Link = "No cable"
			}
		} else if physical && !it.Up {
			it.Link = "Off"
		}
		if len(it.IPs) == 0 && !physical {
			continue // a bridge or tunnel with nothing useful
		}
		sort.SliceStable(it.IPs, func(a, b int) bool { return strings.Contains(it.IPs[b], ":") && !strings.Contains(it.IPs[a], ":") })
		if b, err := os.ReadFile(filepath.Join(root, "sys/class/net", i.Name, "speed")); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > 0 {
				if n >= 1000 && n%1000 == 0 {
					it.Speed = fmt.Sprintf("%d Gb/s", n/1000)
				} else {
					it.Speed = fmt.Sprintf("%d Mb/s", n)
				}
			}
		}
		out = append(out, it)
	}
	return out
}

// HumanDuration formats d like "3 days, 4 hours" or "12 minutes".
func HumanDuration(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return strconv.Itoa(n) + " " + unit + "s"
	}
	switch {
	case days > 0:
		return plural(days, "day") + ", " + plural(hours, "hour")
	case hours > 0:
		return plural(hours, "hour") + ", " + plural(mins, "minute")
	default:
		return plural(mins, "minute")
	}
}

func humanBytes(b float64) string {
	const gb = 1 << 30
	if b >= gb {
		return fmt.Sprintf("%.1f GB", b/gb)
	}
	if b < 1<<20 {
		return fmt.Sprintf("%.0f KB", math.Ceil(b/(1<<10)))
	}
	return fmt.Sprintf("%.0f MB", b/(1<<20))
}
