// roomnoded is the roomnode device agent.
//
// It serves the BirdDog-compatible control API (port 8080) and status
// WebSocket (port 6790), the web dashboard (port 80), keeps the device config
// in the store, and talks to the fleet orchestrator when enrolled.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/elliotmatson/roomnode/internal/addons"
	"github.com/elliotmatson/roomnode/internal/addons/ndi"
	"github.com/elliotmatson/roomnode/internal/audio"
	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/birddog"
	"github.com/elliotmatson/roomnode/internal/calendar"
	"github.com/elliotmatson/roomnode/internal/clock"
	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/display"
	"github.com/elliotmatson/roomnode/internal/fleet"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
	"github.com/elliotmatson/roomnode/internal/media"
	"github.com/elliotmatson/roomnode/internal/osupdate"
	"github.com/elliotmatson/roomnode/internal/presentation"
	"github.com/elliotmatson/roomnode/internal/remote"
	"github.com/elliotmatson/roomnode/internal/remoteui"
	"github.com/elliotmatson/roomnode/internal/screen"
	"github.com/elliotmatson/roomnode/internal/share"
	"github.com/elliotmatson/roomnode/internal/sources"
	"github.com/elliotmatson/roomnode/internal/store"
	"github.com/elliotmatson/roomnode/internal/sysconf"
	"github.com/elliotmatson/roomnode/internal/web"
)

var version = "dev"

func main() {
	var (
		apiAddr       = flag.String("api", ":8080", "BirdDog-compatible API listen address")
		wsAddr        = flag.String("ws", ":6790", "status WebSocket listen address")
		webAddr       = flag.String("web", web.DefaultAddr, "dashboard listen address")
		configPath    = flag.String("config", store.DefaultPath, "device config file (writable data partition)")
		stateDir      = flag.String("state", "/var/lib/roomnode", "writable state directory")
		secureCookies = flag.Bool("secure-cookies", false, "mark session cookies Secure (set when TLS terminates at a proxy)")
		pagesAddr     = flag.String("pages", "127.0.0.1:6791", "local listen address for the on-screen pages (idle and setup screens)")
		switchCmd     = flag.String("switch", "native", `"native" for the sway display manager, or a switch script path (prototype)`)
		ndiSources    = flag.String("ndi", "", "comma-separated static NDI source names, listed alongside discovered ones")
		addonDir      = flag.String("addon-dir", "/var/lib/roomnode/addons", "writable dir for add-on config (and the NDI runtime)")
		unitDir       = flag.String("unit-dir", "/run/systemd/system", "where generated units and drop-ins go")
		addonHelper   = flag.String("addon-helper", "", "unix socket of roomnode-helper (e.g. "+addons.DefaultHelperSocket+"); add-on changes go through it. Empty: apply directly (needs root)")
	)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	host, _ := os.Hostname()
	var (
		dm  *display.Manager
		mgr *sources.Manager
		// sysSec is set before the display starts serving pages.
		sysSec *sysconf.Section
	)
	display.MediaRoot = *stateDir
	picturesDir := filepath.Join(*stateDir, "media")
	logosDir, backgroundsDir := filepath.Join(picturesDir, "logos"), filepath.Join(picturesDir, "backgrounds")
	presDir := filepath.Join(*stateDir, "presentations")
	lib := media.New(presDir, logosDir, backgroundsDir)
	pictures := func(area string) []string {
		fs, _ := lib.List(area)
		out := make([]string, len(fs))
		for i, f := range fs {
			out[i] = f.Path
		}
		return out
	}
	cal := &calendar.Feed{Log: log, URL: func() string {
		if dm == nil {
			return ""
		}
		return dm.CalendarURL()
	}}
	idleEvents := func() []display.IdleEvent {
		var out []display.IdleEvent
		for _, e := range cal.Upcoming(6) {
			out = append(out, display.IdleEvent{Title: e.Title, Start: e.Start, End: e.End, AllDay: e.AllDay, Location: e.Location})
		}
		return out
	}
	idleZone := func() string {
		if sysSec == nil {
			return ""
		}
		return sysSec.Zone()
	}
	roomZone := func() *time.Location {
		if z := idleZone(); z != "" {
			if loc, err := time.LoadLocation(z); err == nil {
				return loc
			}
		}
		return time.Local
	}
	// Presentations from the orchestrator: media comes through the fleet
	// client (created below), and the display plays them.
	var fc *fleet.Client
	var pres *presentation.Player
	// A newly chosen presentation is put on screen, like choosing a
	// source, and so is the next one when a schedule moves on. The one in
	// the saved config at startup is not: the room keeps the source it had.
	var presMu sync.Mutex
	var presPlaying string
	var presStarted bool
	pres = presentation.New(presentation.Options{
		Dir:       presDir,
		StatePath: filepath.Join(*stateDir, "presentation-override.json"),
		LocalPath: filepath.Join(*stateDir, "local-presentations.json"),
		Fetch: fetchFunc(func(ctx context.Context, name string, w io.Writer) error {
			if fc == nil {
				return fleet.ErrNotEnrolled
			}
			return fc.Download(ctx, name, w)
		}),
		Log:  log,
		Zone: idleZone,
		OnProblems: func() {
			if fc != nil {
				fc.Poke()
			}
		},
		ClockOK: clock.Trusted(*stateDir),
		OnChange: func() {
			if mgr != nil {
				mgr.SetPresentation(pres.Assigned())
			}
			if dm != nil {
				dm.PresentationChanged()
			}
			id := pres.PlayingID()
			presMu.Lock()
			show := presStarted && id != "" && id != presPlaying
			presPlaying = id
			presMu.Unlock()
			// The schedule only takes the screen from Idle: a source
			// picked by hand holds until someone goes back to schedule.
			if show && mgr != nil && remote.ScheduleMayShow(mgr.Status().Current) {
				go func() {
					if err := mgr.Select(sources.Presentation.Name); err != nil {
						log.Warn("show presentation", "err", err)
					}
				}()
			}
		},
	})
	lib.SetKeepFree(pres.Reserve)
	var level func() audio.Level // nil without the native display
	var snd *audio.Manager
	var meter *audio.Meter
	if *switchCmd == "native" {
		snd = audio.New(log.With("component", "audio"))
		meter = &audio.Meter{}
		level = meter.Level
		go snd.Loop(ctx)
		dm = display.New(display.Options{Log: log, StateDir: *stateDir, PagesAddr: *pagesAddr, NDIViewerCmd: ndiViewerCmd(*addonDir), Timezone: idleZone, Pictures: pictures, Calendar: idleEvents, Presentation: pres, Audio: snd})
		mgr = sources.NewManager(dm)
	} else {
		mgr = sources.NewManager(display.Command{Path: *switchCmd})
	}
	remoteSet := &remote.Settings{}
	phones := remote.NewPhones(filepath.Join(*stateDir, "remote-phones.json"), roomZone)
	ctl := &remote.Controller{Pres: pres, Sources: mgr, Log: log, Remote: remoteSet}
	disc := ndi.NewDiscovery(ndi.MDNSBrowser{}, mgr.SetNDISources, log)
	if *ndiSources != "" {
		disc.Static = strings.Split(*ndiSources, ",")
	}
	// Like a BirdDog, every NDI source seen stays listed (offline) until
	// it's forgotten on the NDI page, so a computer that's off can still be
	// picked, and shows "No signal" until it's back.
	disc.Remember(filepath.Join(*stateDir, "ndi-sources.json"))
	mgr.SetNDISources(disc.Sources())

	// Config store and the sections every feature exposes.
	authn := auth.New(log)
	authn.ForceSecureCookies = *secureCookies
	// Logins survive restarts (updates restart the device).
	authn.SessionFile = filepath.Join(*stateDir, "sessions.json")
	authn.LoadSessions()
	cfg := store.New(*configPath, log)

	// One screen capturer (cached ~2 s) serves both the dashboard preview
	// and the orchestrator's preview; it needs the native sway session.
	var snapshot func(context.Context) ([]byte, error)
	if dm != nil {
		snapshot = (&screen.Capturer{}).Capture
	}

	reboot := func() error {
		if *addonHelper != "" {
			// roomnoded isn't allowed to restart the machine itself.
			if err := (addons.HelperClient{Socket: *addonHelper}).Reboot(context.Background()); err != nil {
				log.Error("reboot failed", "err", err)
				return err
			}
			return nil
		}
		if out, err := exec.Command("systemctl", "reboot").CombinedOutput(); err != nil {
			log.Error("reboot failed", "err", err, "output", strings.TrimSpace(string(out)))
			return err
		}
		return nil
	}
	// OS updates only on image installs, where RAUC is configured; other
	// devices don't advertise them and the orchestrator leaves them out.
	var (
		updater fleet.Updater
		osInst  osupdate.Installer
	)
	if _, err := os.Stat("/etc/rauc/system.conf"); err == nil {
		if *addonHelper != "" {
			// RAUC needs root: the helper downloads and installs.
			osInst = addons.HelperClient{Socket: *addonHelper}
			updater = helperUpdater{osInst}
		} else {
			updater = fleet.RAUCUpdater{Reboot: func() { _ = reboot() }}
		}
	}
	current := osupdate.CurrentVersion("/usr/lib/os-release")
	if current == "" {
		current = version
	}
	updMgr := &osupdate.Manager{
		Releases:    &osupdate.Releases{Target: osupdate.Target("/etc/rauc/system.conf")},
		Current:     current,
		Inst:        osInst,
		Log:         log,
		RebootDelay: 3 * time.Second,
		Zone:        idleZone,
		StateFile:   filepath.Join(*stateDir, "update-tried.json"),
	}
	if dm != nil {
		// The TV says it's updating, so nobody turns it off halfway.
		updMgr.OnProgress = func(st osupdate.Status) { dm.SetNotice(updateNotice(st)) }
	}
	// Identify: the display shows the device's name for a while.
	var identify func(context.Context, time.Duration) error
	if dm != nil {
		if id, ok := any(dm).(interface {
			Identify(context.Context, time.Duration) error
		}); ok {
			identify = id.Identify
		}
	}

	fc = fleet.New(fleet.Options{
		Sound:          func() *fleetapi.Sound { return fleetSound(snd, meter) },
		CredentialPath: filepath.Join(*stateDir, "fleet-credential.json"),
		Store:          fleetStore{cfg},
		Version:        version,
		Updater:        updater,
		CurrentSource:  func() string { return mgr.Status().Current },
		Control: func(a fleetapi.PresentationArgs) error {
			return ctl.Do(remote.Action{Action: a.Action, ID: a.ID, Minutes: a.Minutes, UntilNext: a.UntilNext, Source: a.Source, By: a.By})
		},
		Presentation: func() *fleetapi.PresentationStatus {
			if pres == nil {
				return nil
			}
			st := pres.Status().(presentation.Status)
			if !pres.Assigned() && len(st.Problems) == 0 {
				return nil
			}
			out := &fleetapi.PresentationStatus{Playing: st.Playing, Next: st.Next, NextAt: st.NextAt,
				Override: st.Override, By: st.By, Until: st.Until, Paused: st.Paused, OwnPlace: st.OwnPlace,
				Problems: st.Problems}
			if s := st.Storage; s.Total > 0 {
				out.Storage = &fleetapi.StorageStatus{Used: s.Used, Free: s.Free, Total: s.Total, Reserve: s.Reserve}
			}
			for _, p := range pres.List() {
				if p.Local {
					out.Local = append(out.Local, fleetapi.PresentationRef{ID: p.ID, Name: p.Name})
				}
			}
			slide := func(s *remoteui.Slide) *fleetapi.SlideStatus {
				if s == nil {
					return nil
				}
				return &fleetapi.SlideStatus{Label: s.Label, Number: s.Number, Count: s.Count}
			}
			rs := ctl.State(roomZone())
			out.Slide, out.NextSlide = slide(rs.Slide), slide(rs.Next)
			return out
		},
		Addons: func() map[string]string {
			out := map[string]string{}
			for _, sec := range cfg.Sections() {
				st, ok := sec.Status().(addons.Status)
				if !ok {
					continue
				}
				switch {
				case st.Error != "":
					out[sec.Name()] = "error: " + st.Error
				case st.State.Active():
					out[sec.Name()] = "running"
				case st.Enabled:
					out[sec.Name()] = st.State.ActiveState
				default:
					out[sec.Name()] = "off"
				}
			}
			return out
		},
		Screen: func() fleetapi.Screen {
			st := mgr.Status()
			sc := fleetapi.Screen{Connected: st.Connected, Resolution: st.Resolution, FrameRate: st.FrameRate}
			if dm != nil {
				if ds, ok := dm.Status().(display.State); ok {
					if p, ok := ds.Players["airplay"]; ok {
						switch {
						case p.Error != "":
							sc.AirPlay = "error: " + p.Error
						case p.Running && p.Connected:
							sc.AirPlay = "mirroring"
						case p.Running:
							sc.AirPlay = "ready"
						default:
							sc.AirPlay = "off"
						}
					}
				}
			}
			return sc
		},
		ListSources: func() []fleetapi.Source {
			var out []fleetapi.Source
			for _, s := range mgr.List() {
				out = append(out, fleetapi.Source{Name: s.Name, Kind: string(s.Kind)})
			}
			return out
		},
		SelectSource: mgr.Select,
		Identify:     identify,
		// Restart: shut down cleanly; systemd (Restart=always) starts us again.
		Restart:  func() error { stop(); return nil },
		Reboot:   reboot,
		Snapshot: snapshot,
		Sections: cfg,
		Logger:   log,
	})

	// Add-ons: adopt already-running units (e.g. an existing satellite.service)
	// read-only BEFORE stored settings are applied, so they are never disturbed.
	env := addons.DefaultEnv()
	env.BaseDir, env.UnitDir = *addonDir, *unitDir
	if *addonHelper != "" {
		env = helperEnv(ctx, log, *addonHelper)
	}
	env.Log = log
	env.DashboardPort = portOf(*webAddr)
	addonSections := addons.All(env)
	addons.AdoptAll(ctx, addonSections)
	go addons.RunAutoUpdates(ctx, addonSections, idleZone, log)
	ndiRuntime := ndi.New(filepath.Join(*addonDir, "ndi"), nil)

	// Name, time zone and network: changed as root through the helper.
	var sysApplier sysconf.Applier
	if *addonHelper != "" {
		sysApplier = addons.HelperClient{Socket: *addonHelper}
	}
	sysSec = sysconf.New(*stateDir, sysApplier, log)
	sysSec.OnName = func() {
		if dm != nil {
			dm.HostnameChanged()
		}
	}
	sysSec.OnRevert = func(v sysconf.Settings) {
		// Save the settings that came back, so the config file agrees.
		if raw, err := json.Marshal(v); err == nil {
			if err := cfg.Set("system", raw); err != nil {
				log.Warn("saving reverted network settings", "err", err)
			}
		}
	}

	sections := []config.Section{authn, fc, ndiRuntime, sysSec, updMgr, pres, remoteSet}
	if dm != nil {
		sections = append(sections, dm)
	}
	sections = append(sections, addonSections...)
	sections = maskSecrets(sections)
	if err := cfg.Register(sections...); err != nil {
		log.Error("config register", "err", err)
		os.Exit(1)
	}
	// A settings file that can't be read, or a rejected auth section, stops
	// the device: starting on defaults would reopen first-run setup.
	if err := web.LoadOrFail(cfg); err != nil {
		log.Error("config load", "err", err)
		os.Exit(1)
	}
	sysSec.MarkLoaded()
	splitPictures(cfg, picturesDir, logosDir, backgroundsDir, log)
	importSlides(cfg, pres, *stateDir, log)

	about := web.AboutRows("/") // hardware doesn't change while running
	webOpts := web.Options{
		Store:   cfg,
		Auth:    authn,
		Sources: mgr,
		Remote:  ctl.Do,
		Device: func() web.DeviceInfo {
			h, _ := os.Hostname()
			return web.DeviceInfo{Hostname: h, Version: version, System: web.ReadSystem("/", runtime.NumCPU()), Rows: about}
		},
		RestartDisplay: mgr.Restart,
		Reboot:         reboot,
		RefreshSources: disc.Refresh,
		NDIAddrs:       disc.Addrs,
		NDIInfo: func() map[string]web.NDISource {
			out := map[string]web.NDISource{}
			for _, s := range disc.List() {
				out[s.Name] = web.NDISource{Addr: s.Addr, Online: s.Online, Seen: s.Seen}
			}
			return out
		},
		ForgetNDI: disc.Forget,
		Log:       log,
	}
	if dm != nil {
		// Before the admin password is set, the idle screen shows how to
		// reach this dashboard.
		dm.SetSetup(authn.NeedsSetup, portOf(*webAddr))
		// The first-run page asks for the code the TV shows.
		dm.SetSetupCode(authn.SetupCode)
		webOpts.AirPlay = dm.AirPlay
		webOpts.Screen = snapshot
		webOpts.Level = level
	}
	webOpts.NetworkPending, webOpts.ConfirmNetwork = sysSec.Pending, sysSec.Confirm
	webOpts.Zones = sysconf.Zones()
	webOpts.Media = lib
	webOpts.Presentations = pres
	webOpts.Updates = updMgr
	if *addonHelper != "" {
		webOpts.BootLog = addons.HelperClient{Socket: *addonHelper}.BootLog
	}
	webOpts.NDIReady = func() bool {
		st, _ := ndiRuntime.Status().(ndi.Status)
		return st.State == ndi.StateInstalled
	}
	if identify != nil {
		webOpts.Identify = func() error { return identify(ctx, 15*time.Second) }
	}
	if dm != nil && pres != nil {
		webOpts.Phone = &web.PhoneRemote{
			Phones:   phones,
			On:       remoteSet.On,
			State:    func() remoteui.State { return ctl.State(roomZone()) },
			Media:    ctl.MayShowMedia,
			ShowCode: dm.ShowPairing,
			HideCode: dm.HidePairing,
			Zone:     roomZone,
		}
	}
	webOpts.Share = &web.Share{
		Store:  share.New(filepath.Join(*stateDir, "nearby.json")),
		Client: &share.Client{},
		Zone:   roomZone,
		Managed: func() map[string]map[string]bool {
			if fc == nil {
				return nil
			}
			return fc.Managed()
		},
	}
	if dm != nil {
		webOpts.Share.ShowCode, webOpts.Share.HideCode = dm.ShowRoomPairing, dm.HidePairing
	}
	dash, err := web.New(webOpts)
	if err != nil {
		log.Error("dashboard", "err", err)
		os.Exit(1)
	}

	srv := birddog.New(
		birddog.Device{HostName: host, FirmwareVersion: "roomnode " + version, Network: primaryNetwork},
		mgr,
		birddog.Hooks{
			Refresh: disc.Refresh,
			Reboot:  func() { _ = reboot() },
		},
		log,
	)

	if dm != nil {
		dm.Attach(mgr)
		if err := dm.Start(ctx); err != nil {
			log.Error("display", "err", err)
			os.Exit(1)
		}
	}
	// Come back to the source the room had before a restart. A room that
	// never chose one but has a presentation plays it. The source may not
	// be listed yet (the presentation loads, NDI is found), so keep trying
	// for a while.
	restore := mgr.Remember(filepath.Join(*stateDir, "source"))
	if restore == "" && pres.PlayingID() != "" {
		restore = sources.Presentation.Name
	}
	if restore != "" && restore != "Idle" {
		go func() {
			for range 60 {
				if cur := mgr.Status().Current; cur != "Idle" {
					return // someone chose a source meanwhile
				}
				err := mgr.Select(restore)
				if err == nil {
					log.Info("restored source", "source", restore)
					return
				}
				if !errors.Is(err, sources.ErrUnknownSource) {
					log.Warn("restore source", "source", restore, "err", err)
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
			log.Warn("restore source: not available", "source", restore)
		}()
	}
	presMu.Lock()
	presStarted = true
	presMu.Unlock()
	go fc.Run(ctx)
	go pres.Run(ctx)
	go disc.Run(ctx)
	go updMgr.Run(ctx)
	if dm != nil {
		cal.Zone = idleZone
		go cal.Run(ctx)
		changes, _ := cfg.Subscribe()
		go func() {
			for c := range changes {
				if c.Section == "display" {
					cal.Changed()
				}
			}
		}()
	}
	serve(log, "dashboard", *webAddr, dash.Handler())
	serve(log, "status websocket", *wsAddr, srv.Status())
	serve(log, "BirdDog-compatible API", *apiAddr, srv.API())
	log.Info("roomnoded started", "version", version)
	<-ctx.Done()
}

// helperEnv sends add-on side effects to roomnode-helper. The helper keeps
// add-on config in its own root-owned directory, so its paths are used; if
// it can't be reached in time, its defaults are used and each add-on change
// reports the connection error until it is up.
func helperEnv(ctx context.Context, log *slog.Logger, socket string) addons.Env {
	var (
		env addons.Env
		err error
	)
	for i := 0; i < 10; i++ {
		if env, err = addons.HelperEnv(ctx, socket); err == nil {
			log.Info("add-on changes go through roomnode-helper", "socket", socket, "addon_dir", env.BaseDir, "unit_dir", env.UnitDir)
			return env
		}
		select {
		case <-ctx.Done():
			return env
		case <-time.After(time.Second):
		}
	}
	log.Error("roomnode-helper unreachable; add-on changes will fail until it is running", "socket", socket, "err", err)
	return env
}

// portOf returns the port of a listen address like ":80" (80 if unclear).
func portOf(addr string) int {
	if _, p, err := net.SplitHostPort(addr); err == nil {
		if n, err := strconv.Atoi(p); err == nil {
			return n
		}
	}
	return 80
}

// primaryNetwork is the first IPv4 address and its interface's MAC, for
// the BirdDog /about reply.
func primaryNetwork() (ip, mac string) {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
				return n.IP.String(), i.HardwareAddr.String()
			}
		}
	}
	return "", ""
}

func serve(log *slog.Logger, what, addr string, h http.Handler) {
	go func() {
		log.Info(what+" listening", "addr", addr)
		if err := web.NewHTTPServer(addr, h).ListenAndServe(); err != nil {
			log.Error(what+" stopped", "err", err)
			os.Exit(1)
		}
	}()
}

// fleetStore adapts the config store to fleet.ConfigStore. Export uses the
// public view so secrets never leave the device.
type fleetStore struct{ s *store.Store }

func (f fleetStore) Export() (json.RawMessage, error) { return json.Marshal(f.s.ExportPublic()) }

func (f fleetStore) Import(raw json.RawMessage) error {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	return f.s.Import(doc)
}

// NDIViewer is roomnode's NDI viewer (cmd/roomnode-ndi-view).
const NDIViewer = "/usr/bin/roomnode-ndi-view"

// ndiViewerCmd is the NDI viewer command line: /etc/roomnode/ndi-viewer if
// present (display.NDIViewerFile, a site's own viewer), else roomnode's own
// viewer reading the NDI runtime from where the ndi section installs it.
func ndiViewerCmd(addonDir string) string {
	if _, err := os.Stat(display.NDIViewerFile); err == nil {
		return "" // the display manager reads the file
	}
	if _, err := os.Stat(NDIViewer); err != nil {
		return ""
	}
	lib := filepath.Join(addonDir, "ndi", "lib")
	return NDIViewer + " --lib-dir '" + strings.ReplaceAll(lib, "'", "") + "' --source {source}"
}

// helperUpdater installs orchestrator-requested updates through the root
// helper and restarts once the result has been reported.
type helperUpdater struct{ inst osupdate.Installer }

func (h helperUpdater) Install(ctx context.Context, u fleetapi.Update) error {
	if err := h.inst.StartUpdate(ctx, osupdate.Request{URL: u.BundleURL, Version: u.Version}); err != nil {
		return err
	}
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		st, err := h.inst.UpdateStatus(ctx)
		if err != nil || st.Busy() {
			continue
		}
		if st.State == osupdate.StateFailed {
			return errors.New(st.Error)
		}
		return nil
	}
}

func (h helperUpdater) AfterInstall() { _ = h.inst.Reboot(context.Background()) }

// updateNotice is what the screen shows for a software update's state
// (nil: nothing, back to what was showing).
func updateNotice(st osupdate.Status) *display.Notice {
	v := st.Version
	if strings.HasSuffix(v, ".raucb") {
		v = "" // a file name (installed from a link or file): not worth showing
	}
	with := func(s string) string {
		if v == "" {
			return s
		}
		return s + " " + v
	}
	switch st.State {
	case osupdate.StateDownloading:
		return &display.Notice{Title: "Updating", Detail: with("Downloading") + " · don't turn off", Percent: st.Percent}
	case osupdate.StateInstalling:
		return &display.Notice{Title: "Updating", Detail: with("Installing") + " · don't turn off", Percent: -1}
	case osupdate.StateInstalled:
		return &display.Notice{Title: "Restarting", Detail: "The update is installed", Percent: -1}
	}
	return nil
}

// splitPictures moves the pictures the logo and background once shared
// into a folder each, and points the display's settings at the new copies.
func splitPictures(cfg *store.Store, oldDir, logosDir, backgroundsDir string, log *slog.Logger) {
	moved, err := media.SplitPictures(oldDir, logosDir, backgroundsDir)
	if err != nil {
		log.Warn("moving logo and background pictures", "err", err)
	}
	if len(moved) == 0 {
		return
	}
	log.Info("logo and background pictures now have a folder each", "pictures", len(moved))
	raw, ok := cfg.Export()["display"]
	if !ok {
		return
	}
	var d map[string]any
	if json.Unmarshal(raw, &d) != nil {
		return
	}
	changed := false
	for key, i := range map[string]int{"idle_logo": 0, "idle_background": 1} {
		if p, _ := d[key].(string); p != "" {
			if to, ok := moved[p]; ok {
				d[key], changed = to[i], true
			}
		}
	}
	if !changed {
		return
	}
	b, _ := json.Marshal(d)
	if err := cfg.Set("display", b); err != nil {
		log.Warn("pointing the logo and background at their new folders", "err", err)
	}
}

// importSlides makes the old Slides source's pictures a presentation of
// the room's own, once. A room that was showing Slides plays it by default
// (the remembered "Slides" source is now Presentation).
func importSlides(cfg *store.Store, pres *presentation.Player, stateDir string, log *slog.Logger) {
	if pres.HasLocalFile() {
		return
	}
	d := struct {
		Dir        string `json:"slides_dir"`
		Interval   int    `json:"slides_interval"`
		Transition string `json:"slides_transition"`
	}{Dir: filepath.Join(stateDir, "slides"), Interval: presentation.ImageSeconds, Transition: presentation.TransitionFade}
	if raw, ok := cfg.Export()["display"]; ok {
		json.Unmarshal(raw, &d)
	}
	if d.Dir == "" || !strings.HasPrefix(filepath.Clean(d.Dir)+"/", filepath.Clean(stateDir)+"/") {
		d.Dir = filepath.Join(stateDir, "slides")
	}
	var paths []string
	if ents, err := os.ReadDir(d.Dir); err == nil {
		for _, e := range ents {
			n := e.Name()
			switch strings.ToLower(filepath.Ext(n)) {
			case ".jpg", ".jpeg", ".png", ".webp", ".gif":
				if e.Type().IsRegular() && !strings.HasPrefix(n, ".") {
					paths = append(paths, filepath.Join(d.Dir, n))
				}
			}
		}
	}
	sort.Slice(paths, func(i, j int) bool { return strings.ToLower(paths[i]) < strings.ToLower(paths[j]) })
	b, _ := os.ReadFile(filepath.Join(stateDir, "source"))
	showing := strings.EqualFold(strings.TrimSpace(string(b)), "Slides")
	err := pres.ImportSlides(paths, media.Hidden(d.Dir), d.Interval, d.Transition, showing)
	if err != nil {
		log.Warn("moving Slides pictures to a presentation", "err", err)
	}
	if len(paths) > 0 {
		log.Info("Slides pictures are now the presentation \"Slides\"", "pictures", len(paths), "default", showing)
		os.Remove(filepath.Join(d.Dir, media.HiddenFile))
		os.Remove(d.Dir) // only if empty
	}
}

// fetchFunc adapts a function to presentation.Fetcher.
type fetchFunc func(ctx context.Context, name string, w io.Writer) error

func (f fetchFunc) Download(ctx context.Context, name string, w io.Writer) error {
	return f(ctx, name, w)
}

// fleetSound is the room's sound for the orchestrator: the output, the
// volume, and the loudest moment since about the last heartbeat. Asking
// keeps the meter listening while the room reports to an orchestrator.
func fleetSound(snd *audio.Manager, meter *audio.Meter) *fleetapi.Sound {
	if snd == nil {
		return nil
	}
	st := snd.Status()
	out := &fleetapi.Sound{Volume: st.Volume, Error: st.Error}
	chosen := ""
	for _, o := range st.Outputs {
		if o.Current {
			out.Output = o.Label
		}
		if o.Key == st.Chosen {
			chosen = o.Label
		}
	}
	if st.Chosen != "" {
		out.Chosen, out.Missing = chosen, chosen == ""
		if chosen == "" {
			out.Chosen = st.Chosen[strings.LastIndexAny(st.Chosen, ":/")+1:]
		}
	}
	if meter != nil {
		const window = 30 * time.Second
		if p, ok := meter.Recent(window, 75*time.Second); ok {
			out.Peak, out.PeakSeconds = &p, int(window/time.Second)
		}
	}
	return out
}
