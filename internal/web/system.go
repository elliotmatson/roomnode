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
	// CPUTemp is the CPU package temperature ("52 °C"); Fans are the
	// speeds of fans that are turning ("2100 RPM"). Sensors is every
	// reading the kernel's hwmon drivers give.
	CPUTemp string   `json:"cpu_temp,omitempty"`
	Fans    []string `json:"fans,omitempty"`
	Sensors []Sensor `json:"sensors,omitempty"`
}

// Sensor is one hwmon reading: a temperature or a fan speed.
type Sensor struct {
	Chip  string `json:"chip"`  // the driver, e.g. "coretemp"
	Label string `json:"label"` // e.g. "Package id 0" or "fan1"
	Value string `json:"value"` // e.g. "52 °C" or "2100 RPM"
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
	si.Sensors, si.CPUTemp, si.Fans = sensors(root)
	return si
}

// sensors reads /sys/class/hwmon. The CPU temperature is coretemp's
// package reading (else its hottest core, else the hottest of k10temp
// or zenpower); a fan counts when it reads above 0 RPM, since unused fan
// headers read 0.
func sensors(root string) (all []Sensor, cpu string, fans []string) {
	dirs, _ := filepath.Glob(filepath.Join(root, "sys/class/hwmon/hwmon*"))
	sort.Slice(dirs, func(i, j int) bool { return natLess(filepath.Base(dirs[i]), filepath.Base(dirs[j])) })
	read := func(p string) string {
		b, _ := os.ReadFile(p)
		return strings.TrimSpace(string(b))
	}
	pkg, hottest := -1, -1
	for _, d := range dirs {
		chip := read(filepath.Join(d, "name"))
		if chip == "" {
			continue
		}
		inputs, _ := filepath.Glob(filepath.Join(d, "*_input"))
		sort.Slice(inputs, func(i, j int) bool {
			return natLess(strings.TrimSuffix(filepath.Base(inputs[i]), "_input"), strings.TrimSuffix(filepath.Base(inputs[j]), "_input"))
		})
		for _, in := range inputs {
			base := strings.TrimSuffix(filepath.Base(in), "_input")
			n, err := strconv.Atoi(read(in))
			if err != nil {
				continue
			}
			label := read(filepath.Join(d, base+"_label"))
			if label == "" {
				label = base
			}
			switch {
			case strings.HasPrefix(base, "temp"):
				c := int(math.Round(float64(n) / 1000))
				all = append(all, Sensor{chip, label, fmt.Sprintf("%d °C", c)})
				switch chip {
				case "coretemp", "k10temp", "zenpower":
					if strings.HasPrefix(label, "Package") || label == "Tctl" {
						pkg = max(pkg, c)
					}
					hottest = max(hottest, c)
				}
			case strings.HasPrefix(base, "fan"):
				v := fmt.Sprintf("%d RPM", n)
				all = append(all, Sensor{chip, label, v})
				if n > 0 {
					fans = append(fans, v)
				}
			}
		}
	}
	if pkg < 0 {
		pkg = hottest
	}
	if pkg >= 0 {
		cpu = fmt.Sprintf("%d °C", pkg)
	}
	return all, cpu, fans
}

// natLess orders "temp2" before "temp10".
func natLess(a, b string) bool {
	ta, na := splitNum(a)
	tb, nb := splitNum(b)
	if ta != tb {
		return ta < tb
	}
	return na < nb
}

func splitNum(s string) (string, int) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(s[i:])
	return s[:i], n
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
		if b, err := os.ReadFile(filepath.Join(dir, "uevent")); err == nil && strings.Contains(string(b), "DEVTYPE=vlan") {
			if it.Up && i.Flags&net.FlagRunning != 0 {
				it.Link = "Connected"
			} else {
				it.Link = "Not connected"
			}
		} else if len(it.IPs) == 0 && !physical {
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

// AboutRows reads the hardware for the Device page's About card: the
// model and BIOS from the firmware's DMI table (readable without root;
// the serial number isn't) and the processor from /proc/cpuinfo. root is
// "/" outside tests.
func AboutRows(root string) []InfoRow {
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(root, "sys/class/dmi/id", name))
		v := strings.Join(strings.Fields(string(b)), " ")
		switch strings.ToLower(v) {
		case "", "to be filled by o.e.m.", "default string", "system product name", "not applicable", "none":
			return ""
		}
		return v
	}
	var rows []InfoRow
	vendor, model := read("sys_vendor"), read("product_name")
	if model == "" {
		vendor, model = read("board_vendor"), read("board_name")
	}
	if model != "" {
		v := vendor
		if strings.HasPrefix(v, "Intel") {
			v = "Intel"
		}
		if v != "" && !strings.HasPrefix(model, v) {
			model = v + " " + model
		}
		if b := read("board_name"); b != "" && !strings.HasSuffix(model, b) {
			model += " (board " + b + ")"
		}
		rows = append(rows, InfoRow{"Model", model})
	}
	if b, err := os.ReadFile(filepath.Join(root, "proc/cpuinfo")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "model name" {
				rows = append(rows, InfoRow{"Processor", strings.Join(strings.Fields(v), " ")})
				break
			}
		}
	}
	if v := read("bios_version"); v != "" {
		if d := read("bios_date"); d != "" {
			v += " (" + d + ")"
		}
		rows = append(rows, InfoRow{"BIOS", v})
	}
	return rows
}
