// roomnode-installer offers to install roomnode on the computer's internal
// disk when a NUC starts from a roomnode USB stick: the disk image written
// to a stick, or the installer ISO (written to a stick, or a file on a
// Ventoy stick), which runs roomnode from memory.
//
// roomnode-installer.service runs it on tty1 before the kiosk starts:
// `--check` (ExecCondition) succeeds only when the system started from a USB
// stick or the ISO and an internal disk is there to install to. Choosing not
// to install, or having nothing to install to, exits so the kiosk starts as
// usual.
//
// With roomnode.autoinstall (the ISO's first boot entry) it asks nothing:
// after a countdown it installs on the computer's only disk and powers off,
// so a stick can go from NUC to NUC without a keyboard. More than one disk,
// or roomnode already on the disk, and it erases nothing.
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

	cmdline, _ := os.ReadFile("/proc/cmdline")
	live := installer.Live(string(cmdline))
	boot, disks, err := discover(live)
	if *check {
		// Say why, in the journal: this decides whether the boot waits on
		// the installer's screen.
		var names []string
		for _, d := range disks {
			names = append(names, fmt.Sprintf("%s(usb=%v removable=%v %dMB)", d.Name, d.USB, d.Removable, d.Size>>20))
		}
		targets := installer.Targets(disks, boot.Name)
		offer := err == nil && len(targets) > 0 && (live || installer.FromRemovable(disks, boot.Name))
		log.Info("installer check", "offer", offer, "live", live, "boot", boot.Name, "disks", strings.Join(names, " "), "targets", len(targets), "err", err)
		if !offer {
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
	ui := &screen{lines: lines, ctx: ctx, live: live}
	// install puts roomnode on target, showing progress.
	install := func(target installer.Disk) error {
		log.Info("installer: installing", "from", boot.Name, "live", live, "to", target.Name, "model", target.Model)
		in := &installer.Installer{Run: installer.Exec{}, Progress: ui.progress,
			ExtraCmdline: installer.SerialConsoles(string(cmdline))}
		mark("installing")
		var src installer.Source
		var err error
		if live {
			src, err = installer.LiveSource(installer.LiveDir)
		} else {
			src, err = installer.DiskSource(ctx, in.Run, boot, bootSlot(string(cmdline)))
		}
		if err == nil {
			err = in.Install(ctx, src, target)
		}
		if err != nil {
			mark("error")
			log.Error("installer: failed", "err", err)
		}
		return err
	}

	// Automatic (the ISO's first boot entry): the computer's only disk, a
	// countdown in case a person is there, then power off. Anything else
	// falls back to the menu below.
	auto := installer.Auto(string(cmdline)) && !*dryRun
	for {
		boot, disks, err = discover(live)
		if err != nil {
			log.Error("installer: cannot read disks", "err", err)
			return
		}
		targets := installer.Targets(disks, boot.Name)
		if len(targets) == 0 {
			return
		}
		if auto {
			auto = false // once; after that, the menu
			switch {
			case len(targets) > 1:
				ui.note = fmt.Sprintf("This computer has %d disks, so choose one.", len(targets))
			case targets[0].Installed():
				// Most likely the stick was left in after an install.
				if ui.countdown("roomnode is already on "+targets[0].Describe()+".", "Powering off", 15) {
					powerOff(log)
					return
				}
			default:
				if !ui.countdown("roomnode will be installed on "+bold+targets[0].Describe()+reset+".\n\n  "+
					red+"Everything on this disk will be erased."+reset, "Installing", 15) {
					break
				}
				header()
				fmt.Print("  Installing roomnode on " + targets[0].Describe() + ".\n  Don't turn the computer off.\n")
				if err := install(targets[0]); err != nil {
					ui.message(red+"The install didn't finish."+reset+"\n\n  "+err.Error(), "Press Enter to go back.")
					continue
				}
				log.Info("installer: done", "to", targets[0].Name)
				mark("done")
				header()
				fmt.Print("  " + green + "roomnode is installed." + reset + "\n\n  Powering off. Remove the USB stick before turning the computer on again.\n")
				time.Sleep(5 * time.Second)
				powerOff(log)
				return
			}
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
		if *dryRun {
			ui.message(bold+"Dry run:"+reset+" nothing was written.", "Press Enter to go back.")
			continue
		}
		if err := install(target); err != nil {
			ui.message(red+"The install didn't finish."+reset+"\n\n  "+err.Error(), "Press Enter to go back and try again.")
			continue
		}
		log.Info("installer: done", "to", target.Name)
		if err := pin(); err != nil {
			log.Warn("installer: cannot lock into memory", "err", err)
		}
		// The stick to wait for: the disk it booted from, or, running from
		// memory, any USB or removable disk (the ISO's stick, or Ventoy's).
		var sticks []string
		if live {
			for _, d := range disks {
				if d.USB || d.Removable {
					sticks = append(sticks, d.Name)
				}
			}
		} else {
			sticks = []string{boot.Name}
		}
		if ui.done(sticks) {
			if err := hardRestart(); err != nil {
				log.Error("installer: restart failed", "err", err)
			}
		}
		_ = exec.Command("systemctl", "reboot").Run()
		return
	}
}

// powerOff turns the computer off: through systemd, or straight away if
// that fails.
func powerOff(log *slog.Logger) {
	mark("poweroff")
	if err := exec.Command("systemctl", "poweroff").Run(); err == nil {
		select {} // systemd stops this service on the way down
	}
	if err := hardPowerOff(); err != nil {
		log.Error("installer: power off failed", "err", err)
	}
}

// discover finds the boot disk and the disks in the computer. Running from
// memory there is no boot disk: the zero Disk is returned with the others.
func discover(live bool) (installer.Disk, []installer.Disk, error) {
	if live {
		disks, err := installer.Disks()
		return installer.Disk{}, disks, err
	}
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

func bootSlot(cmdline string) string {
	if m := slotRe.FindStringSubmatch(cmdline); m != nil {
		return string(m[1])
	}
	return "A"
}

type screen struct {
	live    bool
	lines   <-chan string
	ctx     context.Context
	lastPct int
	step    string
	note    string // shown once on the menu, in red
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
	msg := s.note
	s.note = ""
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
		if s.live {
			fmt.Print("  Or just press Enter to try roomnode without installing it\n")
			fmt.Print("  (nothing is kept when the computer restarts).\n\n")
		} else {
			fmt.Print("  Or just press Enter to run roomnode from the USB stick instead.\n\n")
		}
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

// countdown shows text and counts down secs seconds before action
// ("Installing in 9 s"). It reports true when time ran out and false when
// someone pressed Enter, to choose from the menu instead.
func (s *screen) countdown(text, action string, secs int) bool {
	mark("countdown")
	header()
	fmt.Print("  " + text + "\n\n")
	t := time.NewTicker(time.Second)
	defer t.Stop()
	lines := s.lines
	for n := secs; n > 0; n-- {
		fmt.Printf("\r  %s in %2d s. Press Enter to choose instead. ", action, n)
		select {
		case _, ok := <-lines:
			if ok {
				return false
			}
			lines = nil // no input at all: keep counting
			<-t.C
		case <-t.C:
		case <-s.ctx.Done():
			return false
		}
	}
	fmt.Print("\n")
	return true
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

// done waits for one of the sticks to be unplugged (so the computer starts
// from its own disk) or for R, then returns so the caller restarts. It
// reports whether a stick was pulled out.
func (s *screen) done(sticks []string) bool {
	mark("done")
	header()
	fmt.Print("  " + green + "roomnode is installed." + reset + "\n\n")
	if len(sticks) > 0 {
		fmt.Print("  Unplug the USB stick now. The computer restarts by itself once it's out.\n\n")
		fmt.Print("  (To restart with the stick still in, type R and press Enter.)\n\n  > ")
	} else {
		fmt.Print("  Take out the installer disc or stick, then press Enter to restart.\n\n  > ")
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case l, ok := <-s.lines:
			if !ok || strings.EqualFold(l, "r") || len(sticks) == 0 {
				return false
			}
		case <-t.C:
			for _, stick := range sticks {
				if _, err := os.Stat(installer.SysRoot + "/block/" + stick); os.IsNotExist(err) {
					mark("restarting")
					fmt.Print("\n\n  Restarting...\n")
					return true
				}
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
