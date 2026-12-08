package installer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Runner runs a command, optionally feeding it stdin.
type Runner interface {
	Run(ctx context.Context, stdin, name string, args ...string) (string, error)
}

// Exec runs real commands.
type Exec struct{}

func (Exec) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(lastLines(string(out), 3)))
	}
	return string(out), nil
}

// Progress reports one step: a short sentence, and bytes done of total for
// the long copies (total 0 for steps without a measure).
type Progress func(step string, done, total int64)

// Installer copies the booted system onto a target disk.
type Installer struct {
	Run      Runner
	Progress Progress
	// Slot is the rootfs slot the stick booted from ("A" or "B").
	Slot string
	// ProcMounts lists mounted filesystems; a mounted target is refused.
	ProcMounts string
	// Settle is how long to wait for the new partitions to appear.
	Settle time.Duration
}

// Install erases target and installs roomnode on it from boot.
func (in *Installer) Install(ctx context.Context, boot, target Disk) error {
	if in.Progress == nil {
		in.Progress = func(string, int64, int64) {}
	}
	if in.ProcMounts == "" {
		in.ProcMounts = "/proc/mounts"
	}
	if in.Settle == 0 {
		in.Settle = 20 * time.Second
	}
	if in.Slot != "A" && in.Slot != "B" {
		in.Slot = "A"
	}
	if target.Name == boot.Name {
		return errors.New("that's the USB stick itself")
	}
	if m, _ := os.ReadFile(in.ProcMounts); mountedOn(string(m), target.Path()) {
		return fmt.Errorf("%s is in use (mounted); unplug other drives and try again", target.Describe())
	}
	srcRoot, ok := boot.Part("roomnode-root-" + strings.ToLower(in.Slot))
	srcESP, ok2 := boot.Part(LabelESP)
	if !ok || !ok2 {
		return errors.New("the USB stick is missing roomnode partitions")
	}

	in.Progress("Reading the USB stick's layout", 0, 0)
	dump, err := in.Run.Run(ctx, "", "sfdisk", "--dump", boot.Path())
	if err != nil {
		return err
	}
	table, err := TargetTable(dump, boot.SectorSize, target.SectorSize)
	if err != nil {
		return err
	}

	in.Progress("Partitioning "+target.Describe(), 0, 0)
	if _, err := in.Run.Run(ctx, "", "wipefs", "--all", target.Path()); err != nil {
		return err
	}
	if _, err := in.Run.Run(ctx, table, "sfdisk", "--quiet", "--wipe", "always", "--wipe-partitions", "always", target.Path()); err != nil {
		return err
	}
	_, _ = in.Run.Run(ctx, "", "udevadm", "settle")
	t, err := in.waitForPartitions(ctx, target.Name)
	if err != nil {
		return err
	}
	dstESP, _ := t.Part(LabelESP)
	dstRoot, _ := t.Part(LabelRootA)
	dstB, _ := t.Part(LabelRootB)
	dstData, _ := t.Part(LabelData)

	if err := in.copyVerified(ctx, "Copying the boot files", srcESP, dstESP); err != nil {
		return err
	}
	if err := in.resetBootState(ctx, dstESP); err != nil {
		return err
	}
	if err := in.copyVerified(ctx, "Copying roomnode", srcRoot, dstRoot); err != nil {
		return err
	}
	in.Progress("Preparing the update slot", 0, 0)
	if err := zeroStart(dstB, 4<<20); err != nil {
		return err
	}
	in.Progress("Preparing storage for settings", 0, 0)
	if _, err := in.Run.Run(ctx, "", "mkfs.ext4", "-F", "-q", "-L", LabelData, dstData); err != nil {
		return err
	}
	_, _ = in.Run.Run(ctx, "", "sync")

	// Firmware finds EFI/BOOT/BOOTX64.EFI on the disk by itself; a named
	// entry first in the boot order also makes it win over other disks.
	in.Progress("Setting this disk to start first", 0, 0)
	in.bootEntry(ctx, t)
	return nil
}

// resetBootState makes the copied boot partition start slot A as a fresh
// image would, whichever slot the stick itself was running.
func (in *Installer) resetBootState(ctx context.Context, esp string) error {
	mnt, err := os.MkdirTemp("", "roomnode-esp-")
	if err != nil {
		return err
	}
	defer os.Remove(mnt)
	if _, err := in.Run.Run(ctx, "", "mount", "-t", "vfat", esp, mnt); err != nil {
		return err
	}
	_, err = in.Run.Run(ctx, "", "grub-editenv", filepath.Join(mnt, "EFI/BOOT/grubenv"), "set",
		"ORDER=A B", "A_OK=1", "A_TRY=0", "B_OK=0", "B_TRY=0")
	if _, uerr := in.Run.Run(ctx, "", "umount", mnt); err == nil {
		err = uerr
	}
	return err
}

var bootEntryRe = regexp.MustCompile(`(?m)^Boot([0-9A-Fa-f]{4})\*? roomnode\b`)

func (in *Installer) bootEntry(ctx context.Context, t Disk) {
	if out, err := in.Run.Run(ctx, "", "efibootmgr"); err == nil {
		for _, m := range bootEntryRe.FindAllStringSubmatch(out, -1) {
			_, _ = in.Run.Run(ctx, "", "efibootmgr", "--quiet", "--bootnum", m[1], "--delete-bootnum")
		}
	}
	num := "1"
	for _, p := range t.Partitions {
		if p.Label == LabelESP {
			num = fmt.Sprint(p.Number)
		}
	}
	_, _ = in.Run.Run(ctx, "", "efibootmgr", "--quiet", "--create", "--disk", t.Path(), "--part", num,
		"--label", "roomnode", "--loader", `\EFI\BOOT\BOOTX64.EFI`)
}

func (in *Installer) waitForPartitions(ctx context.Context, name string) (Disk, error) {
	deadline := time.Now().Add(in.Settle)
	for {
		d, err := ReadDisk(name)
		if err == nil {
			found := 0
			for _, l := range []string{LabelESP, LabelRootA, LabelRootB, LabelData} {
				if p, ok := d.Part(l); ok {
					if _, err := os.Stat(p); err == nil {
						found++
					}
				}
			}
			if found == 4 {
				return d, nil
			}
		}
		if time.Now().After(deadline) {
			return Disk{}, errors.New("the new partitions didn't appear; try again")
		}
		select {
		case <-ctx.Done():
			return Disk{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// copyVerified copies src onto dst (dst must be at least as big) and reads
// both back to compare.
func (in *Installer) copyVerified(ctx context.Context, step, src, dst string) error {
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()
	size, err := sf.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := sf.Seek(0, io.SeekStart); err != nil {
		return err
	}
	df, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if dsize, err := df.Seek(0, io.SeekEnd); err == nil && dsize < size {
		df.Close()
		return fmt.Errorf("%s is smaller than %s", dst, src)
	}
	if _, err := df.Seek(0, io.SeekStart); err != nil {
		df.Close()
		return err
	}
	pw := &progressWriter{w: df, step: step, total: size, p: in.Progress}
	if _, err := io.CopyBuffer(pw, &ctxReader{ctx: ctx, r: io.LimitReader(sf, size)}, make([]byte, 4<<20)); err != nil {
		df.Close()
		return fmt.Errorf("%s: %w", step, err)
	}
	if err := df.Sync(); err != nil {
		df.Close()
		return err
	}
	if err := df.Close(); err != nil {
		return err
	}
	dropCaches()
	want, err := hashDev(ctx, src, size, nil)
	if err != nil {
		return err
	}
	got, err := hashDev(ctx, dst, size, func(done int64) { in.Progress("Checking the copy", done, size) })
	if err != nil {
		return err
	}
	if !bytes.Equal(want, got) {
		return fmt.Errorf("%s: the copy doesn't match; the disk may be failing", step)
	}
	return nil
}

func hashDev(ctx context.Context, path string, size int64, progress func(int64)) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 4<<20)
	var done int64
	r := &ctxReader{ctx: ctx, r: io.LimitReader(f, size)}
	for {
		n, err := r.Read(buf)
		h.Write(buf[:n])
		done += int64(n)
		if progress != nil && n > 0 {
			progress(done)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if done != size {
		return nil, fmt.Errorf("%s: short read", path)
	}
	return h.Sum(nil), nil
}

func zeroStart(path string, n int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.Write(make([]byte, n)); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// dropCaches makes the verify pass read the disk, not the page cache.
func dropCaches() { _ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("1"), 0) }

func mountedOn(procMounts, disk string) bool {
	for _, l := range strings.Split(procMounts, "\n") {
		f := strings.Fields(l)
		if len(f) > 0 && strings.HasPrefix(f[0], disk) {
			return true
		}
	}
	return false
}

type progressWriter struct {
	w           io.Writer
	step        string
	done, total int64
	p           Progress
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.done += int64(n)
	p.p(p.step, p.done, p.total)
	return n, err
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}
