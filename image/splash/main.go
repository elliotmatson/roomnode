// Command splash draws roomnode's boot and kiosk background picture: the
// idle screen's dark gradient with a screen mark in the middle. Run it after
// changing the look and commit the picture:
//
//	go run ./image/splash image/mkosi/mkosi.extra/usr/share/roomnode/splash.png
//	cp image/mkosi/mkosi.extra/usr/share/roomnode/splash.png image/mkosi/mkosi.extra/usr/share/plymouth/themes/roomnode/
//	go run ./image/splash -dot image/mkosi/mkosi.extra/usr/share/plymouth/themes/roomnode/dot.png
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
	if len(os.Args) == 3 && os.Args[1] == "-dot" {
		save(os.Args[2], dot(28))
		return
	}
	if len(os.Args) != 2 {
		log.Fatal("usage: splash out.png | splash -dot dot.png")
	}
	img := image.NewNRGBA(image.Rect(0, 0, W, H))
	for y := 0; y < H; y++ {
		for x := 0; x < W; x++ {
			r, g, b := background(float64(x), float64(y))
			a := mark(float64(x)+.5, float64(y)+.5)
			r, g, b = mix(r, 245, a), mix(g, 247, a), mix(b, 250, a)
			d := (bayer[y%4][x%4]+.5)/16 - .5
			img.SetNRGBA(x, y, color.NRGBA{q(r + d), q(g + d), q(b + d), 255})
		}
	}
	save(os.Args[1], img)
}

// dot is one spinner dot: a white anti-aliased disc on transparency. The
// boot screen turns a ring of them, fading each by its place in the ring.
func dot(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	c, r := float64(size)/2, float64(size)/2-1
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			d := math.Hypot(float64(x)+.5-c, float64(y)+.5-c)
			a := math.Min(1, math.Max(0, r-d+.5))
			img.SetNRGBA(x, y, color.NRGBA{245, 247, 250, q(a * 255)})
		}
	}
	return img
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

// background is the idle screen's: a 160° dark gradient, a blue glow top
// left and a purple one bottom right.
func background(x, y float64) (r, g, b float64) {
	a := 160 * math.Pi / 180
	dx, dy := math.Sin(a), -math.Cos(a)
	half := (math.Abs(W*dx) + math.Abs(H*dy)) / 2
	t := ((x-W/2)*dx + (y-H/2)*dy) / (2 * half) + .5
	t = math.Min(1, math.Max(0, t/.6))
	r, g, b = mix(11, 7, t), mix(16, 10, t), mix(32, 16, t)
	glow := func(cx, cy, rx, ry, cr, cg, cb, alpha float64) {
		d := math.Hypot((x-cx)/rx, (y-cy)/ry)
		k := alpha * math.Max(0, 1-d/.7)
		r, g, b = mix(r, cr, k), mix(g, cg, k), mix(b, cb, k)
	}
	glow(.12*W, .08*H, .6*W, .6*H, 37, 99, 235, .42)
	glow(.95*W, 1.0*H, .55*W, .55*H, 124, 58, 237, .30)
	return
}

// mark is the coverage (0-1) of a screen outline with a stand, centred a
// little above the middle.
func mark(x, y float64) float64 {
	cx, cy := W/2.0, H/2.0-40
	const sw, sh, rad, line = 200.0, 128.0, 18.0, 9.0
	// Rounded rectangle outline.
	qx := math.Abs(x-cx) - (sw/2 - rad)
	qy := math.Abs(y-cy) - (sh/2 - rad)
	box := math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - rad
	d := math.Abs(box)
	// Stand: a short neck and a foot.
	neck := seg(x, y, cx, cy+sh/2, cx, cy+sh/2+30)
	foot := seg(x, y, cx-48, cy+sh/2+30, cx+48, cy+sh/2+30)
	d = math.Min(d, math.Min(neck, foot))
	return .92 * math.Min(1, math.Max(0, line/2-d+.5))
}

func seg(px, py, ax, ay, bx, by float64) float64 {
	vx, vy := bx-ax, by-ay
	t := math.Max(0, math.Min(1, ((px-ax)*vx+(py-ay)*vy)/(vx*vx+vy*vy)))
	return math.Hypot(px-(ax+t*vx), py-(ay+t*vy))
}

func mix(a, b, t float64) float64 { return a + (b-a)*t }

func q(v float64) uint8 { return uint8(math.Max(0, math.Min(255, math.Round(v)))) }
