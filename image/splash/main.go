// Command splash draws roomnode's boot and kiosk background picture: the
// idle screen's charcoal ground with roomnode's mark in the middle, in the
// shared design system's colours (caliche ink, mesquite-light pads). Run it after
// changing the look and commit the picture:
//
//	go run ./image/splash image/mkosi/mkosi.extra/usr/share/roomnode/splash.png
//	cp image/mkosi/mkosi.extra/usr/share/roomnode/splash.png image/mkosi/mkosi.extra/usr/share/plymouth/themes/roomnode/
package main

import (
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
)

const W, H = 1920, 1080

// bayer is a 4x4 ordered-dither matrix: it hides banding in the dark
// gradient and, unlike noise, compresses well.
var bayer = [4][4]float64{{0, 8, 2, 10}, {12, 4, 14, 6}, {3, 11, 1, 9}, {15, 7, 13, 5}}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: splash out.png")
	}
	img := image.NewNRGBA(image.Rect(0, 0, W, H))
	for y := 0; y < H; y++ {
		for x := 0; x < W; x++ {
			r, g, b := 29.0, 28.0, 24.0 // charcoal
			ink, pad := mark(float64(x)+.5, float64(y)+.5)
			r, g, b = mix(r, 246, ink), mix(g, 242, ink), mix(b, 234, ink) // caliche
			r, g, b = mix(r, 156, pad), mix(g, 191, pad), mix(b, 107, pad) // mesquite-light
			d := (bayer[y%4][x%4]+.5)/16 - .5
			img.SetNRGBA(x, y, color.NRGBA{q(r + d), q(g + d), q(b + d), 255})
		}
	}
	save(os.Args[1], img)
}

func save(path string, img image.Image) {
	f, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(f, img); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
}

// mark returns the coverage (0-1) of roomnode's mark at a pixel, split
// into the ink (screen and stand) and the two pads. The mark is the 24-unit
// icon from the dashboard (internal/web/templates/layout.html), 2-unit
// strokes, scaled up and centred a little above the middle.
func mark(x, y float64) (ink, pad float64) {
	const u = 11.0 // pixels per icon unit
	gx := (x-W/2)/u + 12
	gy := (y-(H/2-40))/u + 12
	const half = 1.0 // half the stroke, in units
	// Screen: a rectangle 3..21 x 3..15 with corner radius 2, outlined.
	qx := math.Abs(gx-12) - (9 - 2)
	qy := math.Abs(gy-9) - (6 - 2)
	box := math.Abs(math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - 2)
	// Stand: a short stem that forks at 45° into two legs, each ending at a pad.
	stand := math.Min(seg(gx, gy, 12, 15, 12, 17), math.Min(seg(gx, gy, 12, 17, 8.56, 20.44), seg(gx, gy, 12, 17, 15.44, 20.44)))
	pads := math.Min(math.Abs(math.Hypot(gx-7.5, gy-21.5)-1.5), math.Abs(math.Hypot(gx-16.5, gy-21.5)-1.5))
	cover := func(d float64) float64 { return math.Min(1, math.Max(0, (half-d)*u+.5)) }
	return cover(math.Min(box, stand)), cover(pads)
}

func seg(px, py, ax, ay, bx, by float64) float64 {
	vx, vy := bx-ax, by-ay
	t := math.Max(0, math.Min(1, ((px-ax)*vx+(py-ay)*vy)/(vx*vx+vy*vy)))
	return math.Hypot(px-(ax+t*vx), py-(ay+t*vy))
}

func mix(a, b, t float64) float64 { return a + (b-a)*t }

func q(v float64) uint8 { return uint8(math.Max(0, math.Min(255, math.Round(v)))) }
