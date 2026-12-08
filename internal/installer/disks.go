// Package installer copies a running roomnode NUC system from the USB stick
// it booted from onto an internal disk. The stick is an ordinary roomnode
// image: the same layout, written to whatever it boots from.
package installer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// SysRoot and DevRoot are where disks are looked up; tests point them at a
// temporary directory.
var (
	SysRoot = "/sys"
	DevRoot = "/dev"
)

// MinDiskBytes is the smallest disk offered: two 3 GB system slots, the
// boot partition and room for data.
const MinDiskBytes = 8 << 30

// Partition labels of the roomnode layout (image/mkosi/mkosi.conf.d/10-nuc).
const (
	LabelESP   = "roomnode-esp"
	LabelRootA = "roomnode-root-a"
	LabelRootB = "roomnode-root-b"
	LabelData  = "roomnode-data"
)

// Disk is a whole disk, e.g. nvme0n1 or sda.
type Disk struct {
	Name       string
	Model      string
	Size       int64 // bytes
	SectorSize int64
	USB        bool
	Removable  bool
	Partitions []Partition
}

// Partition is one partition of a disk.
type Partition struct {
	Name   string // nvme0n1p2
	Number int
	Label  string // GPT partition name
}

// Path is the disk's device node.
func (d Disk) Path() string { return filepath.Join(DevRoot, d.Name) }

// Describe is how the disk is shown to a person: "Samsung SSD 980 (500 GB)".
func (d Disk) Describe() string {
	m := d.Model
	if m == "" {
		m = d.Name
	}
	return fmt.Sprintf("%s (%s)", m, HumanSize(d.Size))
}

// Part returns the device node of the partition with the given label.
func (d Disk) Part(label string) (string, bool) {
	for _, p := range d.Partitions {
		if p.Label == label {
			return filepath.Join(DevRoot, p.Name), true
		}
	}
	return "", false
}

// HumanSize prints a size the way disk makers do (decimal units).
func HumanSize(n int64) string {
	switch {
	case n >= 1e12:
		return fmt.Sprintf("%.1f TB", float64(n)/1e12)
	case n >= 1e9:
		return fmt.Sprintf("%.0f GB", float64(n)/1e9)
	default:
		return fmt.Sprintf("%.0f MB", float64(n)/1e6)
	}
}

var skipPrefixes = []string{"loop", "ram", "zram", "sr", "dm-", "md", "fd", "nbd"}

// Disks lists the disks in the computer.
func Disks() ([]Disk, error) {
	base := filepath.Join(SysRoot, "block")
	ents, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}
	var out []Disk
	for _, e := range ents {
		name := e.Name()
		if hasAnyPrefix(name, skipPrefixes) || strings.Contains(name, "boot") || strings.HasSuffix(name, "rpmb") {
			continue
		}
		d, err := ReadDisk(name)
		if err != nil {
			continue
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ReadDisk reads one disk from sysfs.
func ReadDisk(name string) (Disk, error) {
	dir := filepath.Join(SysRoot, "block", name)
	if _, err := os.Stat(filepath.Join(dir, "device")); err != nil {
		return Disk{}, fmt.Errorf("%s: not a physical disk", name)
	}
	sectors, _ := strconv.ParseInt(attr(dir, "size"), 10, 64)
	d := Disk{Name: name, Size: sectors * 512, Removable: attr(dir, "removable") == "1"}
	d.SectorSize, _ = strconv.ParseInt(attr(dir, "queue/logical_block_size"), 10, 64)
	if d.SectorSize == 0 {
		d.SectorSize = 512
	}
	if link, err := os.Readlink(dir); err == nil && strings.Contains(link, "/usb") {
		d.USB = true
	}
	d.Model = strings.Join(strings.Fields(attr(dir, "device/vendor")+" "+attr(dir, "device/model")), " ")
	if d.Size == 0 {
		return Disk{}, fmt.Errorf("%s: empty", name)
	}
	parts, _ := os.ReadDir(dir)
	for _, p := range parts {
		n, err := strconv.Atoi(attr(filepath.Join(dir, p.Name()), "partition"))
		if err != nil {
			continue
		}
		d.Partitions = append(d.Partitions, Partition{Name: p.Name(), Number: n, Label: ueventValue(filepath.Join(dir, p.Name()), "PARTNAME")})
	}
	sort.Slice(d.Partitions, func(i, j int) bool { return d.Partitions[i].Number < d.Partitions[j].Number })
	return d, nil
}

// DiskOfDevice returns the disk that holds block device maj:min (a
// partition or a whole disk).
func DiskOfDevice(maj, min uint32) (string, error) {
	p, err := filepath.EvalSymlinks(filepath.Join(SysRoot, "dev/block", fmt.Sprintf("%d:%d", maj, min)))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(p, "partition")); err == nil {
		return filepath.Base(filepath.Dir(p)), nil
	}
	return filepath.Base(p), nil
}

// Targets are the disks roomnode may be installed on: internal (not USB,
// not removable), big enough, and not the disk we booted from.
func Targets(disks []Disk, boot string) []Disk {
	var out []Disk
	for _, d := range disks {
		if d.Name == boot || d.USB || d.Removable || d.Size < MinDiskBytes {
			continue
		}
		out = append(out, d)
	}
	return out
}

// FromRemovable reports whether the boot disk is a USB stick or other
// removable disk, i.e. whether the installer should be offered.
func FromRemovable(disks []Disk, boot string) bool {
	for _, d := range disks {
		if d.Name == boot {
			return d.USB || d.Removable
		}
	}
	return false
}

// TargetTable turns `sfdisk --dump` of the boot disk into a script that
// gives the target disk the same layout: same partitions, types and names,
// fresh UUIDs, and the last (data) partition filling the disk.
func TargetTable(dump string, srcSector, dstSector int64) (string, error) {
	if srcSector != dstSector {
		return "", fmt.Errorf("the USB stick uses %d-byte sectors and the disk %d-byte sectors; this isn't supported yet", srcSector, dstSector)
	}
	var head, parts []string
	for _, line := range strings.Split(dump, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "label:"), strings.HasPrefix(line, "unit:"):
			head = append(head, line)
		case strings.Contains(line, ":") && strings.Contains(line, "start="):
			spec := line[strings.Index(line, ":")+1:]
			var fields []string
			for _, f := range strings.Split(spec, ",") {
				f = strings.TrimSpace(f)
				if f == "" || strings.HasPrefix(f, "uuid=") {
					continue
				}
				fields = append(fields, f)
			}
			parts = append(parts, strings.Join(fields, ", "))
		}
	}
	if len(head) == 0 || head[0] != "label: gpt" {
		return "", errors.New("the USB stick doesn't have a GPT partition table")
	}
	for _, l := range []string{LabelESP, LabelRootA, LabelRootB, LabelData} {
		if !strings.Contains(dump, `name="`+l+`"`) {
			return "", fmt.Errorf("the USB stick has no %s partition; is it a roomnode stick?", l)
		}
	}
	last := strings.Split(parts[len(parts)-1], ", ")
	var keep []string
	for _, f := range last {
		if !strings.HasPrefix(f, "size=") {
			keep = append(keep, f)
		}
	}
	parts[len(parts)-1] = strings.Join(keep, ", ")
	return strings.Join(head, "\n") + "\n\n" + strings.Join(parts, "\n") + "\n", nil
}

func attr(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func ueventValue(dir, key string) string {
	for _, l := range strings.Split(attr(dir, "uevent"), "\n") {
		if v, ok := strings.CutPrefix(l, key+"="); ok {
			return v
		}
	}
	return ""
}

func hasAnyPrefix(s string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
