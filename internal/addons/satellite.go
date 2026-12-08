package addons

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/elliotmatson/roomnode/internal/config"
)

// SatelliteSettings configures Companion Satellite.
type SatelliteSettings struct {
	Base
	// ManageConfig lets roomnode write the Satellite config file. When false
	// (the default for an adopted install) roomnode only starts/stops the unit.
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
			Port:       16622,
			ConfigPath: "/home/satellite/satellite-config.json",
		},
		Fields: []config.Field{
			{Key: "enabled", Label: "Enabled", Type: "bool"},
			{Key: "manage_config", Label: "Manage Satellite settings", Type: "bool",
				Help: "Off: roomnode only starts and stops the existing satellite.service and leaves its config alone."},
			{Key: "host", Label: "Companion host", Type: "string", Help: "IP or hostname of the Companion server"},
			{Key: "port", Label: "Companion port", Type: "int", Help: "Satellite API port, default 16622"},
			{Key: "device_name", Label: "Device name", Type: "string", Help: "Name shown in Companion's surface list"},
			{Key: "config_path", Label: "Satellite config file", Type: "string",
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
		Adopt: func(s SatelliteSettings) SatelliteSettings {
			s.Enabled, s.ManageConfig = true, false
			return s
		},
	}, env)
}
