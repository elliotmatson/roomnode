// roomnoded is the roomnode device agent.
//
// It serves the BirdDog-compatible control API (port 8080) and status
// WebSocket (port 6790), the web dashboard (port 80), keeps the device config
// in the store, and talks to the fleet orchestrator when enrolled.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/elliotmatson/roomnode/internal/addons"
	"github.com/elliotmatson/roomnode/internal/addons/ndi"
	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/birddog"
	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/display"
	"github.com/elliotmatson/roomnode/internal/fleet"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
	"github.com/elliotmatson/roomnode/internal/sources"
	"github.com/elliotmatson/roomnode/internal/store"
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
	)
	if *switchCmd == "native" {
		dm = display.New(display.Options{Log: log, StateDir: *stateDir})
		mgr = sources.NewManager(dm)
	} else {
		mgr = sources.NewManager(display.Command{Path: *switchCmd})
	}
	disc := ndi.NewDiscovery(ndi.MDNSBrowser{}, mgr.SetNDISources, log)
	if *ndiSources != "" {
		disc.Static = strings.Split(*ndiSources, ",")
		mgr.SetNDISources(disc.Static)
	}

	// Config store and the sections every feature exposes.
	authn := auth.New(log)
	authn.ForceSecureCookies = *secureCookies
	cfg := store.New(*configPath, log)

	fc := fleet.New(fleet.Options{
		CredentialPath: filepath.Join(*stateDir, "fleet-credential.json"),
		Store:          fleetStore{cfg},
		Version:        version,
		CurrentSource:  func() string { return mgr.Status().Current },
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
		// Restart: shut down cleanly; systemd (Restart=always) starts us again.
		Restart: func() error { stop(); return nil },
		Reboot:  func() error { return exec.Command("systemctl", "reboot").Run() },
		// Identify and Snapshot (screen preview) are not implemented on the
		// device yet; the orchestrator greys those controls out.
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
	addonSections := addons.All(env)
	addons.AdoptAll(ctx, addonSections)
	ndiRuntime := ndi.New(filepath.Join(*addonDir, "ndi"), nil)

	sections := []config.Section{authn, fc, ndiRuntime}
	if dm != nil {
		sections = append(sections, dm)
	}
	sections = append(sections, addonSections...)
	sections = maskSecrets(sections)
	if err := cfg.Register(sections...); err != nil {
		log.Error("config register", "err", err)
		os.Exit(1)
	}
	if err := cfg.Load(); err != nil {
		log.Warn("config load", "err", err)
	}

	dash, err := web.New(web.Options{
		Store:   cfg,
		Auth:    authn,
		Sources: mgr,
		Device: func() web.DeviceInfo {
			return web.DeviceInfo{Hostname: host, Rows: []web.InfoRow{{Label: "Version", Value: version}}}
		},
		Log: log,
	})
	if err != nil {
		log.Error("dashboard", "err", err)
		os.Exit(1)
	}

	srv := birddog.New(
		birddog.Device{HostName: host, FirmwareVersion: "roomnode " + version},
		mgr,
		birddog.Hooks{
			Refresh: disc.Refresh,
			Reboot: func() {
				if err := exec.Command("systemctl", "reboot").Run(); err != nil {
					log.Error("reboot failed", "err", err)
				}
			},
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
	go fc.Run(ctx)
	go disc.Run(ctx)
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

func serve(log *slog.Logger, what, addr string, h http.Handler) {
	go func() {
		log.Info(what+" listening", "addr", addr)
		if err := http.ListenAndServe(addr, h); err != nil {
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
