// roomnode-installer offers to install roomnode on the computer's internal
// disk when a NUC starts from a roomnode USB stick.
//
// roomnode-installer.service runs it on tty1 before the kiosk starts:
// `--check` (ExecCondition) succeeds only when the system booted from a USB
// stick and an internal disk is there to install to. Choosing not to
// install, or having nothing to install to, exits so the kiosk starts as
// usual from the stick.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/elliotmatson/roomnode/internal/installer"
)

var version = "dev"

const (
	clear = "\033[2J\033[H"
	bold  = "\033[1m"
	red   = "\033[1;31m"
	green = "\033[1;32m"
	reset = "\033[0m"
	font  = "/usr/share/consolefonts/Lat15-TerminusBold32x16.psf.gz"
)

func main() {
	check := flag.Bool("check", false, "exit 0 only if the installer should be offered")
	dryRun := flag.Bool("dry-run", false, "show the screens but don't write to any disk")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	boot, disks, err := discover()
	if *check {
		if err != nil || !installer.FromRemovable(disks, boot.Name) || len(installer.Targets(disks, boot.Name)) == 0 {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if err != nil {
		log.Error("installer: cannot read disks", "err", err)
		return // the kiosk starts from the stick
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if _, err := os.Stat(font); err == nil {
		_ = exec.Command("setfont", font).Run()
	}
	lines := make(chan string)
	go func() {
		s := bufio.NewScanner(os.Stdin)
		for s.Scan() {
			lines <- strings.TrimSpace(s.Text())
		}
		close(lines)
	}()
	ui := &screen{lines: lines, ctx: ctx}

	for {
		boot, disks, err = discover()
		if err != nil {
			log.Error("installer: cannot read disks", "err", err)
			return
		}
		targets := installer.Targets(disks, boot.Name)
		if len(targets) == 0 {
			return
		}
		pick, ok := ui.choose(targets)
		if !ok {
			log.Info("installer: running from the USB stick without installing")
			mark("skipped")
			fmt.Print(clear + "Starting roomnode from the USB stick...\n")
			return
		}
		target := targets[pick]
		if !ui.confirm(target) {
			continue
		}
		log.Info("installer: installing", "from", boot.Name, "to", target.Name, "model", target.Model)
		if *dryRun {
			ui.message(bold+"Dry run:"+reset+" nothing was written.", "Press Enter to go back.")
			continue
		}
		in := &installer.Installer{Run: installer.Exec{}, Slot: bootSlot(), Progress: ui.progress}
		mark("installing")
		if err := in.Install(ctx, boot, target); err != nil {
			mark("error")
			log.Error("installer: failed", "err", err)
			ui.message(red+"The install didn't finish."+reset+"\n\n  "+err.Error(), "Press Enter to go back and try again.")
			continue
		}
		log.Info("installer: done", "to", target.Name)
		if err := pin(); err != nil {
			log.Warn("installer: cannot lock into memory", "err", err)
		}
		if ui.done(boot.Name) {
			if err := hardRestart(); err != nil {
				log.Error("installer: restart failed", "err", err)
			}
		}
		_ = exec.Command("systemctl", "reboot").Run()
		return
	}
}

func discover() (installer.Disk, []installer.Disk, error) {
	name, err := installer.BootDisk()
	if err != nil {
		return installer.Disk{}, nil, err
	}
	disks, err := installer.Disks()
	if err != nil {
		return installer.Disk{}, nil, err
	}
	for _, d := range disks {
		if d.Name == name {
			return d, disks, nil
		}
	}
	return installer.Disk{}, nil, fmt.Errorf("boot disk %s not found", name)
}

var slotRe = regexp.MustCompile(`\brauc\.slot=([AB])\b`)

func bootSlot() string {
	b, _ := os.ReadFile("/proc/cmdline")
	if m := slotRe.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return "A"
}

type screen struct {
	lines   <-chan string
	ctx     context.Context
	lastPct int
	step    string
}

func (s *screen) read() (string, bool) {
	select {
	case l, ok := <-s.lines:
		return l, ok
	case <-s.ctx.Done():
		return "", false
	}
}

func header() {
	fmt.Print(clear + "\n  " + bold + "roomnode installer" + reset + "  " + version + "\n\n")
}

func (s *screen) choose(targets []installer.Disk) (int, bool) {
	msg := ""
	for {
		mark("menu")
		header()
		fmt.Print("  This computer started from a roomnode USB stick.\n")
		fmt.Print("  roomnode can be installed on this computer's own disk, so the\n")
		fmt.Print("  USB stick isn't needed any more.\n\n")
		fmt.Print("  Disks in this computer:\n\n")
		for i, d := range targets {
			note := ""
			if len(d.Partitions) > 0 {
				note = "  (has data on it)"
			}
			fmt.Printf("    %d)  %s%s\n", i+1, d.Describe(), note)
		}
		fmt.Print("\n  Type the number of a disk and press Enter to install roomnode on it.\n")
		fmt.Print("  Or just press Enter to run roomnode from the USB stick instead.\n\n")
		if msg != "" {
			fmt.Print("  " + red + msg + reset + "\n\n")
		}
		fmt.Print("  > ")
		l, ok := s.read()
		if !ok || l == "" || strings.EqualFold(l, "s") {
			return 0, false
		}
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > len(targets) {
			msg = fmt.Sprintf("%q isn't one of the disks above.", l)
			continue
		}
		return n - 1, true
	}
}

func (s *screen) confirm(d installer.Disk) bool {
	mark("confirm")
	header()
	fmt.Printf("  roomnode will be installed on:\n\n    %s%s%s\n\n", bold, d.Describe(), reset)
	fmt.Print("  " + red + "Everything on this disk will be erased." + reset + "\n")
	fmt.Print("  This takes a few minutes. Don't unplug anything until it's done.\n\n")
	fmt.Print("  Type ERASE and press Enter to continue, or just press Enter to go back.\n\n  > ")
	l, ok := s.read()
	return ok && l == "ERASE"
}

func (s *screen) progress(step string, done, total int64) {
	if step != s.step {
		s.step, s.lastPct = step, -1
		fmt.Print("\n  " + step + "...")
	}
	if total <= 0 {
		return
	}
	pct := int(done * 100 / total)
	if pct == s.lastPct {
		return
	}
	s.lastPct = pct
	fmt.Printf("\r  %s... %3d%%", step, pct)
}

func (s *screen) message(text, prompt string) {
	fmt.Print("\n\n  " + text + "\n\n  " + prompt + "\n\n  > ")
	s.read()
}

// done waits for the USB stick to be unplugged (so the computer starts from
// its own disk) or for R, then returns so the caller restarts. It reports
// whether the stick was pulled out.
func (s *screen) done(stick string) bool {
	mark("done")
	header()
	fmt.Print("  " + green + "roomnode is installed." + reset + "\n\n")
	fmt.Print("  Unplug the USB stick now. The computer restarts by itself once it's out.\n\n")
	fmt.Print("  (To restart with the stick still in, type R and press Enter.)\n\n  > ")
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case l, ok := <-s.lines:
			if !ok || strings.EqualFold(l, "r") {
				return false
			}
		case <-t.C:
			if _, err := os.Stat(installer.SysRoot + "/block/" + stick); os.IsNotExist(err) {
				mark("restarting")
				fmt.Print("\n\n  Restarting...\n")
				return true
			}
		case <-s.ctx.Done():
			return false
		}
	}
}

// mark notes the screen the installer is on in the kernel log, at notice
// level: invisible on a normal (quiet) boot, and readable on a serial
// console by the QEMU test (image/scripts/qemu-install-test.sh).
func mark(stage string) {
	f, err := os.OpenFile("/dev/kmsg", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "<5>roomnode-installer: stage=%s\n", stage)
}
