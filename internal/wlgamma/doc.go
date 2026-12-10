// Package wlgamma makes sway repaint the screen, by setting each output's
// gamma (wlr-gamma-control-unstable-v1) to the identity ramp: no visible
// change, but sway 1.10 draws a new frame for it.
//
// roomnoded needs that because sway 1.10 doesn't draw a new window opacity
// for a window without borders or a title bar until the window itself
// draws again (sway bug #8580, fixed in 1.11; roomnode issue #1). Fades and the windows hidden
// while a source loads both work by window opacity, so after each opacity
// change the display package asks for a repaint.
//
// It speaks just enough of the Wayland wire protocol for that, without a
// Wayland library. It only works on Linux; elsewhere Repaint fails.
package wlgamma
