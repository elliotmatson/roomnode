//go:build !linux

package wlgamma

import "errors"

// Repainter is a stand-in: Repaint always fails off Linux.
type Repainter struct{}

// New returns a Repainter.
func New(runtimeDir, display string) *Repainter { return &Repainter{} }

// Repaint fails: there's no Wayland compositor here.
func (r *Repainter) Repaint() error { return errors.New("wlgamma: Linux only") }

// Close does nothing.
func (r *Repainter) Close() {}
