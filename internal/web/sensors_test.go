package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeHwmon(t *testing.T, root, dir string, files map[string]string) {
	t.Helper()
	d := filepath.Join(root, "sys/class/hwmon", dir)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range files {
		if err := os.WriteFile(filepath.Join(d, k), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSensors(t *testing.T) {
	root := t.TempDir()
	writeHwmon(t, root, "hwmon10", map[string]string{"name": "nct6683",
		"fan1_input": "2150", "fan2_input": "0", "temp1_input": "41000", "temp1_label": "Local"})
	writeHwmon(t, root, "hwmon2", map[string]string{"name": "coretemp",
		"temp1_input": "52400", "temp1_label": "Package id 0",
		"temp2_input": "55000", "temp2_label": "Core 0",
		"temp10_input": "49000", "temp10_label": "Core 8"})
	writeHwmon(t, root, "hwmon3", map[string]string{"name": "acpitz", "temp1_input": "27800"})

	all, cpu, fans := sensors(root)
	if cpu != "52 °C" {
		t.Errorf("cpu %q, want the package reading", cpu)
	}
	if len(fans) != 1 || fans[0] != "2150 RPM" {
		t.Errorf("fans %v, want only the turning one", fans)
	}
	var got []string
	for _, s := range all {
		got = append(got, s.Chip+"/"+s.Label+"="+s.Value)
	}
	want := "coretemp/Package id 0=52 °C coretemp/Core 0=55 °C coretemp/Core 8=49 °C acpitz/temp1=28 °C " +
		"nct6683/fan1=2150 RPM nct6683/fan2=0 RPM nct6683/Local=41 °C"
	if strings.Join(got, " ") != want {
		t.Errorf("sensors\n got %s\nwant %s", strings.Join(got, " "), want)
	}

	// No package reading: the hottest core.
	root = t.TempDir()
	writeHwmon(t, root, "hwmon0", map[string]string{"name": "coretemp", "temp2_input": "60000", "temp3_input": "58000"})
	if _, cpu, _ := sensors(root); cpu != "60 °C" {
		t.Errorf("cpu %q, want the hottest core", cpu)
	}
	// Nothing at all.
	if all, cpu, fans := sensors(t.TempDir()); all != nil || cpu != "" || fans != nil {
		t.Errorf("empty root gave %v %q %v", all, cpu, fans)
	}
}

func TestDiagnosticsShowsSensors(t *testing.T) {
	e := newEnv(t, func(e *env, o *Options) {
		o.Device = func() DeviceInfo {
			return DeviceInfo{Hostname: "room", System: SystemInfo{CPUTemp: "52 °C", Fans: []string{"2150 RPM", "900 RPM"},
				Sensors: []Sensor{{"coretemp", "Package id 0", "52 °C"}}}}
		}
	})
	e.setupAndLogin()
	_, page := e.do("GET", "/diagnostics", nil, nil)
	for _, want := range []string{"52 °C</b><span>CPU temperature", "2150 RPM</b><span>Fan</span>", "900 RPM</b><span>Fan 2</span>", "<summary>Sensors</summary>", "<td>Package id 0</td>"} {
		if !strings.Contains(page, want) {
			t.Errorf("diagnostics lacks %q", want)
		}
	}
}
