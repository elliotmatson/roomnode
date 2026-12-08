package addons

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/elliotmatson/roomnode/internal/config"
)

// SatelliteSettings configures Companion Satellite.
type SatelliteSettings struct {
	Base
	// ManageConfig lets roomnode write the Satellite config file. It isn't
	// shown in the dashboard: an existing install's settings are read in at
	// startup, and it turns on by itself once any of them is changed, so a
	// working setup is never rewritten (or restarted) just by starting up.
	ManageConfig bool   `json:"manage_config"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	DeviceName   string `json:"device_name"`
	// ConfigPath is the JSON file the satellite unit reads. roomnode merges
	// its keys into it, keeping any other keys.
	ConfigPath string `json:"config_path"`
}

// SatelliteUnit is the unit installed by the Companion Satellite install script.
const SatelliteUnit = "satellite.service"

// NewSatellite returns the "satellite" section. It adopts an existing
// satellite.service: call Adopt before loading stored settings.
func NewSatellite(env Env) *Addon[SatelliteSettings] {
	return New(Spec[SatelliteSettings]{
		Name: "satellite", Title: "Companion Satellite", Unit: SatelliteUnit,
		Defaults: SatelliteSettings{
			ManageConfig: true,
			Port:         16622,
			ConfigPath:   SatelliteDefaultConfig,
		},
		Fields: []config.Field{
			{Key: "enabled", Label: "Run Companion Satellite", Type: "bool", Help: "Connects Stream Decks plugged into this device to a Companion server."},
			{Key: "host", Label: "Companion server", Type: "string", Placeholder: "192.168.1.20", Help: "Address of the computer running Companion."},
			{Key: "port", Label: "Companion port", Type: "int", Placeholder: "16622", Min: config.Int(1), Max: config.Int(65535), Advanced: true},
			{Key: "device_name", Label: "Name in Companion", Type: "string", Placeholder: "Same as the device name"},
			{Key: "config_path", Label: "Satellite config file", Type: "string", Advanced: true,
				Help: "JSON config read by satellite.service (keys remoteIp, remotePort, installationName)"},
		},
		Validate: func(s *SatelliteSettings) error {
			if !s.ManageConfig {
				return nil
			}
			if err := validAbsPath("config_path", s.ConfigPath); err != nil {
				return err
			}
			if s.Enabled {
				if err := validHost("host", s.Host); err != nil {
					return err
				}
			}
			if err := validPort("port", s.Port); err != nil {
				return err
			}
			return safeText("device_name", s.DeviceName, 64)
		},
		Plan: func(s SatelliteSettings, p Paths, fsys FS) (Plan, error) {
			if !s.ManageConfig || !s.Enabled {
				return Plan{}, nil
			}
			cfg := map[string]any{}
			if old, err := fsys.ReadFile(s.ConfigPath); err == nil {
				if err := json.Unmarshal(old, &cfg); err != nil {
					return Plan{}, fmt.Errorf("existing %s is not JSON; refusing to overwrite: %w", s.ConfigPath, err)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return Plan{}, err
			}
			cfg["remoteIp"] = s.Host
			cfg["remotePort"] = s.Port
			if s.DeviceName != "" {
				cfg["installationName"] = s.DeviceName
			}
			b, _ := json.MarshalIndent(cfg, "", "  ")
			return Plan{Files: []File{{Path: s.ConfigPath, Data: append(b, '\n')}}}, nil
		},
		Adopt: func(_ context.Context, env Env, s SatelliteSettings) SatelliteSettings {
			s.Enabled, s.ManageConfig = true, false
			if b, err := env.FS.ReadFile(s.ConfigPath); err == nil {
				var c struct {
					RemoteIP         string `json:"remoteIp"`
					RemotePort       int    `json:"remotePort"`
					InstallationName string `json:"installationName"`
				}
				if json.Unmarshal(b, &c) == nil {
					s.Host, s.DeviceName = c.RemoteIP, c.InstallationName
					if c.RemotePort != 0 {
						s.Port = c.RemotePort
					}
				}
			}
			return s
		},
		KeepSecrets: func(n *SatelliteSettings, prev SatelliteSettings) {
			if n.ManageConfig {
				return
			}
			// Settings saved before they were read in: keep the existing ones.
			if n.Host == "" {
				n.Host = prev.Host
			}
			if n.DeviceName == "" {
				n.DeviceName = prev.DeviceName
			}
			if n.Port == 0 {
				n.Port = prev.Port
			}
			if n.ConfigPath == "" {
				n.ConfigPath = prev.ConfigPath
			}
			n.ManageConfig = n.Host != prev.Host || n.Port != prev.Port ||
				n.DeviceName != prev.DeviceName || n.ConfigPath != prev.ConfigPath
		},
	}, env)
}
