package installer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const stickDump = `label: gpt
label-id: 5B2A4E1C-1111-4222-8333-944455556666
device: /dev/sdb
unit: sectors
first-lba: 2048
last-lba: 60063710
sector-size: 512

/dev/sdb1 : start=        2048, size=      524288, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, uuid=0A7B..., name="roomnode-esp"
/dev/sdb2 : start=      526336, size=     6291456, type=4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709, uuid=1B8C..., name="roomnode-root-a"
/dev/sdb3 : start=     6817792, size=     6291456, type=4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709, uuid=2C9D..., name="roomnode-root-b"
/dev/sdb4 : start=    13109248, size=    46954463, type=0FC63DAF-8483-4772-8E79-3D69D8477DE4, uuid=3DAE..., name="roomnode-data"
`

func TestTargetTable(t *testing.T) {
	got, err := TargetTable(stickDump, 512, 512)
	if err != nil {
		t.Fatal(err)
	}
	want := `label: gpt
unit: sectors

start=        2048, size=      524288, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name="roomnode-esp"
start=      526336, size=     6291456, type=4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709, name="roomnode-root-a"
start=     6817792, size=     6291456, type=4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709, name="roomnode-root-b"
start=    13109248, type=0FC63DAF-8483-4772-8E79-3D69D8477DE4, name="roomnode-data"
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if _, err := TargetTable(stickDump, 512, 4096); err == nil {
		t.Fatal("sector size mismatch accepted")
	}
	if _, err := TargetTable(strings.Replace(stickDump, "roomnode-data", "other", 1), 512, 512); err == nil {
		t.Fatal("non-roomnode stick accepted")
	}
}

// fakeSys builds /sys/block and /sys/dev/block entries plus device files.
type fakeSys struct {
	t        *testing.T
	sys, dev string
}

func newFakeSys(t *testing.T) *fakeSys {
	f := &fakeSys{t: t, sys: t.TempDir(), dev: t.TempDir()}
	oldSys, oldDev := SysRoot, DevRoot
	SysRoot, DevRoot = f.sys, f.dev
	t.Cleanup(func() { SysRoot, DevRoot = oldSys, oldDev })
	return f
}

func (f *fakeSys) write(p, s string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// disk adds a disk; bus is "usb" or "pci".
func (f *fakeSys) disk(name, bus, model string, bytes int64, removable bool) {
	real := filepath.Join(f.sys, "devices", bus, "host0", "block", name)
	f.write(filepath.Join(real, "size"), fmt.Sprint(bytes/512))
	rm := "0"
	if removable {
		rm = "1"
	}
	f.write(filepath.Join(real, "removable"), rm)
	f.write(filepath.Join(real, "queue/logical_block_size"), "512")
	f.write(filepath.Join(real, "device/model"), model+"\n")
	if err := os.MkdirAll(filepath.Join(f.sys, "block"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	rel, _ := filepath.Rel(filepath.Join(f.sys, "block"), real)
	if err := os.Symlink(rel, filepath.Join(f.sys, "block", name)); err != nil {
		f.t.Fatal(err)
	}
	f.write(filepath.Join(f.dev, name), "")
}

// part adds partition n with a label, as a device file of the given content.
func (f *fakeSys) part(disk, name string, n int, label string, content []byte) {
	link, _ := os.Readlink(filepath.Join(f.sys, "block", disk))
	dir := filepath.Join(f.sys, "block", link, name)
	f.write(filepath.Join(dir, "partition"), fmt.Sprint(n))
	f.write(filepath.Join(dir, "uevent"), "MAJOR=8\nPARTN="+fmt.Sprint(n)+"\nPARTNAME="+label+"\n")
	if err := os.WriteFile(filepath.Join(f.dev, name), content, 0o644); err != nil {
		f.t.Fatal(err)
	}
	devLink := filepath.Join(f.sys, "dev/block", "8:"+fmt.Sprint(n))
	if disk == "sdb" {
		if err := os.MkdirAll(filepath.Dir(devLink), 0o755); err != nil {
			f.t.Fatal(err)
		}
		_ = os.Symlink(dir, devLink)
	}
}

func TestDisks(t *testing.T) {
	f := newFakeSys(t)
	f.disk("nvme0n1", "pci", "Samsung SSD 980", 500e9, false)
	f.disk("sdb", "usb", "SanDisk Ultra", 32e9, true)
	f.disk("sdc", "pci", "Tiny", 4e9, false)
	f.part("sdb", "sdb2", 2, LabelRootA, nil)
	f.write(filepath.Join(f.sys, "block", "loop0", "size"), "100")

	disks, err := Disks()
	if err != nil {
		t.Fatal(err)
	}
	if len(disks) != 3 || disks[0].Name != "nvme0n1" || disks[1].Name != "sdb" {
		t.Fatalf("disks = %+v", disks)
	}
	if !disks[1].USB || disks[0].USB || disks[0].Describe() != "Samsung SSD 980 (500 GB)" {
		t.Fatalf("disks = %+v", disks)
	}
	boot, err := DiskOfDevice(8, 2)
	if err != nil || boot != "sdb" {
		t.Fatalf("boot = %q, %v", boot, err)
	}
	if !FromRemovable(disks, "sdb") || FromRemovable(disks, "nvme0n1") {
		t.Fatal("FromRemovable")
	}
	if tg := Targets(disks, "sdb"); len(tg) != 1 || tg[0].Name != "nvme0n1" {
		t.Fatalf("targets = %+v", tg)
	}
}

type fakeRun struct {
	t     *testing.T
	f     *fakeSys
	calls []string
	stdin string
}

func (r *fakeRun) Run(_ context.Context, stdin, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "sfdisk":
		if args[0] == "--dump" {
			return stickDump, nil
		}
		r.stdin = stdin
		// The kernel shows the new partitions.
		r.f.part("nvme0n1", "nvme0n1p1", 1, LabelESP, make([]byte, 1<<20))
		r.f.part("nvme0n1", "nvme0n1p2", 2, LabelRootA, make([]byte, 3<<20))
		r.f.part("nvme0n1", "nvme0n1p3", 3, LabelRootB, bytes.Repeat([]byte{7}, 5<<20))
		r.f.part("nvme0n1", "nvme0n1p4", 4, LabelData, make([]byte, 1<<20))
	case "efibootmgr":
		if len(args) == 0 {
			return "BootCurrent: 0001\nBoot0003* roomnode\tHD(1,GPT,...)\nBoot0001* UEFI: SanDisk\n", nil
		}
		if args[0] == "--create" {
			return "BootCurrent: 0001\nBootOrder: 0004,0001\nBoot0001* UEFI: SanDisk\nBoot0004* roomnode\tHD(1,GPT,...)\n", nil
		}
	}
	return "", nil
}

func TestInstall(t *testing.T) {
	f := newFakeSys(t)
	f.disk("nvme0n1", "pci", "Samsung SSD 980", 500e9, false)
	f.part("nvme0n1", "nvme0n1p1", 1, "old", nil)
	f.disk("sdb", "usb", "SanDisk Ultra", 32e9, true)
	esp := bytes.Repeat([]byte("E"), 1<<20)
	rootB := bytes.Repeat([]byte("B"), 3<<20)
	f.part("sdb", "sdb1", 1, LabelESP, esp)
	f.part("sdb", "sdb2", 2, LabelRootA, bytes.Repeat([]byte("A"), 3<<20))
	f.part("sdb", "sdb3", 3, LabelRootB, rootB)
	f.part("sdb", "sdb4", 4, LabelData, nil)
	mounts := filepath.Join(t.TempDir(), "mounts")
	f.write(mounts, "/dev/sdb2 / squashfs ro 0 0\n")

	boot, _ := ReadDisk("sdb")
	target, _ := ReadDisk("nvme0n1")
	r := &fakeRun{t: t, f: f}
	var steps []string
	in := &Installer{Run: r, ProcMounts: mounts, ExtraCmdline: "console=ttyS0,115200", Progress: func(s string, _, _ int64) {
		if len(steps) == 0 || steps[len(steps)-1] != s {
			steps = append(steps, s)
		}
	}}
	src, err := DiskSource(context.Background(), r, boot, "B")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Install(context.Background(), src, target); err != nil {
		t.Fatal(err)
	}
	// The slot the stick runs (B) becomes slot A on the disk.
	if got, _ := os.ReadFile(filepath.Join(f.dev, "nvme0n1p2")); !bytes.Equal(got, rootB) {
		t.Fatal("root slot not copied from the booted slot")
	}
	if got, _ := os.ReadFile(filepath.Join(f.dev, "nvme0n1p1")); !bytes.Equal(got, esp) {
		t.Fatal("ESP not copied")
	}
	if got, _ := os.ReadFile(filepath.Join(f.dev, "nvme0n1p3")); !bytes.Equal(got[:4<<20], make([]byte, 4<<20)) {
		t.Fatal("slot B not cleared")
	}
	if !strings.Contains(r.stdin, `name="roomnode-data"`) || strings.Contains(r.stdin, "uuid=") {
		t.Fatalf("table = %s", r.stdin)
	}
	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{
		"wipefs --all " + filepath.Join(f.dev, "nvme0n1"),
		"ORDER=A B A_OK=1 A_TRY=0 B_OK=0 B_TRY=0 EXTRA_CMDLINE=console=ttyS0,115200",
		"mkfs.ext4 -F -q -L roomnode-data " + filepath.Join(f.dev, "nvme0n1p4"),
		"efibootmgr --quiet --bootnum 0003 --delete-bootnum",
		"efibootmgr --create --disk " + filepath.Join(f.dev, "nvme0n1") + " --part 1 --label roomnode",
		"efibootmgr --quiet --bootnext 0004",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	if len(steps) < 5 || steps[0] != "Reading the roomnode layout" {
		t.Errorf("steps = %q", steps)
	}

	// Installing onto the stick itself, or a mounted disk, is refused.
	if err := in.Install(context.Background(), src, boot); err == nil {
		t.Fatal("installed onto the stick")
	}
	f.write(mounts, filepath.Join(f.dev, "nvme0n1p4")+" /mnt ext4 rw 0 0\n")
	if err := in.Install(context.Background(), src, target); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("mounted target: %v", err)
	}
}

// The installer ISO runs from memory: the image files are the source, and
// the root image may be shorter than the partition (just the squashfs).
func TestInstallLive(t *testing.T) {
	f := newFakeSys(t)
	f.disk("nvme0n1", "pci", "Samsung SSD 980", 500e9, false)
	f.disk("sdb", "usb", "Ventoy", 32e9, true)
	dir := t.TempDir()
	esp := bytes.Repeat([]byte("E"), 1<<20)
	root := bytes.Repeat([]byte("R"), 1<<20+4096)
	f.write(filepath.Join(dir, "layout.sfdisk"), stickDump)
	f.write(filepath.Join(dir, "esp.img"), string(esp))
	f.write(filepath.Join(dir, "root.img"), string(root))
	mounts := filepath.Join(t.TempDir(), "mounts")
	f.write(mounts, "/dev/loop0 / squashfs ro 0 0\n")

	src, err := LiveSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	disks, _ := Disks()
	tg := Targets(disks, src.Disk)
	if len(tg) != 1 || tg[0].Name != "nvme0n1" {
		t.Fatalf("targets = %+v (the Ventoy stick must never be one)", tg)
	}
	r := &fakeRun{t: t, f: f}
	in := &Installer{Run: r, ProcMounts: mounts}
	if err := in.Install(context.Background(), src, tg[0]); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(f.dev, "nvme0n1p2")); !bytes.Equal(got[:len(root)], root) {
		t.Fatal("root image not copied")
	}
	if got, _ := os.ReadFile(filepath.Join(f.dev, "nvme0n1p1")); !bytes.Equal(got, esp) {
		t.Fatal("ESP image not copied")
	}
	if strings.Contains(strings.Join(r.calls, "\n"), "sfdisk --dump") {
		t.Fatal("read a disk's layout while running from memory")
	}

	if _, err := LiveSource(t.TempDir()); err == nil {
		t.Fatal("empty directory accepted")
	}
}

func TestCmdline(t *testing.T) {
	c := "BOOT_IMAGE=/boot/vmlinuz root=/dev/loop0 roomnode.live quiet console=ttyS0,115200 console=tty1 console=ttyS1"
	if Auto(c) || !Auto(c+" roomnode.autoinstall") || Auto("roomnode.autoinstallx") {
		t.Error("Auto: wrong answer")
	}
	if !(Disk{Partitions: []Partition{{Label: LabelRootB}}}).Installed() ||
		(Disk{Partitions: []Partition{{Label: "Basic data partition"}}}).Installed() {
		t.Error("Installed: wrong answer")
	}
	if !Live(c) || Live("root=PARTUUID=x roomnode.livex") {
		t.Fatal("Live")
	}
	if got := SerialConsoles(c); got != "console=ttyS0,115200 console=ttyS1" {
		t.Fatalf("SerialConsoles = %q", got)
	}
}
