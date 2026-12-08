// roomnoded is the roomnode device agent.
//
// Prototype scope: the BirdDog-compatible control API (port 8080) and status
// WebSocket (port 6790), driving the display through a switch script.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/elliotmatson/roomnode/internal/birddog"
	"github.com/elliotmatson/roomnode/internal/display"
	"github.com/elliotmatson/roomnode/internal/sources"
)

var version = "dev"

func main() {
	var (
		apiAddr    = flag.String("api", ":8080", "BirdDog-compatible API listen address")
		wsAddr     = flag.String("ws", ":6790", "status WebSocket listen address")
		switchCmd  = flag.String("switch", "/usr/lib/roomnode/switch", "program that changes the screen (see internal/display)")
		ndiSources = flag.String("ndi", "", "comma-separated NDI source names (until NDI discovery is built)")
	)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	host, _ := os.Hostname()
	mgr := sources.NewManager(display.Command{Path: *switchCmd})
	if *ndiSources != "" {
		mgr.SetNDISources(strings.Split(*ndiSources, ","))
	}

	srv := birddog.New(
		birddog.Device{HostName: host, FirmwareVersion: "roomnode " + version},
		mgr,
		birddog.Hooks{
			Reboot: func() {
				if err := exec.Command("systemctl", "reboot").Run(); err != nil {
					log.Error("reboot failed", "err", err)
				}
			},
		},
		log,
	)

	go func() {
		log.Info("status websocket listening", "addr", *wsAddr)
		if err := http.ListenAndServe(*wsAddr, srv.Status()); err != nil {
			log.Error("websocket server stopped", "err", err)
			os.Exit(1)
		}
	}()
	log.Info("BirdDog-compatible API listening", "addr", *apiAddr, "version", version)
	if err := http.ListenAndServe(*apiAddr, srv.API()); err != nil {
		log.Error("api server stopped", "err", err)
		os.Exit(1)
	}
}
