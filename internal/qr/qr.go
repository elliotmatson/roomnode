// Package qr encodes short text (a URL) as a QR code, so the idle screen
// can show a code a phone can scan to open the dashboard. It is a small,
// dependency-free encoder: byte mode, error correction level M, versions
// 1 to 9 (up to 180 bytes), following ISO/IEC 18004.
package qr

import (
	"errors"
	"fmt"
	"strings"
)

// Code is an encoded QR symbol. Dark(x, y) reports module colour.
type Code struct {
	Size    int
	Version int
	mods    [][]bool
}

// Dark reports whether the module at column x, row y is dark.
func (c *Code) Dark(x, y int) bool { return c.mods[y][x] }

type ecInfo struct{ ecPerBlock, g1Blocks, g1Data, g2Blocks, g2Data int }

// Level M block structure, versions 1..9.
var levelM = []ecInfo{
	{}, // version 0 unused
	{10, 1, 16, 0, 0},
	{16, 1, 28, 0, 0},
	{26, 1, 44, 0, 0},
	{18, 2, 32, 0, 0},
	{24, 2, 43, 0, 0},
	{16, 4, 27, 0, 0},
	{18, 4, 31, 0, 0},
	{22, 2, 38, 2, 39},
	{22, 3, 36, 2, 37},
}

var alignPos = [][]int{nil, nil, {6, 18}, {6, 22}, {6, 26}, {6, 30}, {6, 34}, {6, 22, 38}, {6, 24, 42}, {6, 26, 46}}

func (e ecInfo) dataCodewords() int { return e.g1Blocks*e.g1Data + e.g2Blocks*e.g2Data }

// ErrTooLong is returned for text that does not fit version 9.
var ErrTooLong = errors.New("qr: text too long")

// Encode returns the QR code for text.
func Encode(text string) (*Code, error) {
	data := []byte(text)
	ver := 0
	for v := 1; v < len(levelM); v++ {
		// 4 mode bits + 8 count bits + data
		if 4+8+8*len(data) <= 8*levelM[v].dataCodewords() {
			ver = v
			break
		}
	}
	if ver == 0 {
		return nil, ErrTooLong
	}
	ec := levelM[ver]
	cw := dataCodewords(data, ec.dataCodewords())
	all := addECC(cw, ec)

	c := &Code{Size: 17 + 4*ver, Version: ver}
	n := c.Size
	c.mods = make([][]bool, n)
	fn := make([][]bool, n)
	for i := range c.mods {
		c.mods[i] = make([]bool, n)
		fn[i] = make([]bool, n)
	}
	set := func(x, y int, dark bool) { c.mods[y][x], fn[y][x] = dark, true }

	// Timing patterns.
	for i := 0; i < n; i++ {
		set(6, i, i%2 == 0)
		set(i, 6, i%2 == 0)
	}
	// Finder patterns with separators.
	for _, p := range [][2]int{{3, 3}, {n - 4, 3}, {3, n - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y := p[0]+dx, p[1]+dy
				if x < 0 || y < 0 || x >= n || y >= n {
					continue
				}
				d := max(abs(dx), abs(dy))
				set(x, y, d != 2 && d != 4)
			}
		}
	}
	// Alignment patterns.
	pos := alignPos[ver]
	for i, ay := range pos {
		for j, ax := range pos {
			if (i == 0 && j == 0) || (i == 0 && j == len(pos)-1) || (i == len(pos)-1 && j == 0) {
				continue // overlaps a finder
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					set(ax+dx, ay+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	// Reserve format areas (drawn after masking) and the version blocks.
	drawFormat(set, n, 0)
	if ver >= 7 {
		rem := ver
		for i := 0; i < 12; i++ {
			rem = (rem << 1) ^ ((rem >> 11) * 0x1F25)
		}
		bits := ver<<12 | rem
		for i := 0; i < 18; i++ {
			dark := (bits>>i)&1 == 1
			a, b := n-11+i%3, i/3
			set(a, b, dark)
			set(b, a, dark)
		}
	}

	// Data, zigzagging up and down two columns at a time.
	i := 0
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < n; vert++ {
			for j := 0; j < 2; j++ {
				x := right - j
				y := vert
				if (right+1)&2 == 0 {
					y = n - 1 - vert
				}
				if !fn[y][x] && i < len(all)*8 {
					c.mods[y][x] = (all[i>>3]>>(7-uint(i&7)))&1 == 1
					i++
				}
			}
		}
	}

	// Pick the mask with the lowest penalty.
	best, bestScore := 0, -1
	for mask := 0; mask < 8; mask++ {
		applyMask(c.mods, fn, mask)
		drawFormat(set, n, mask)
		if s := penalty(c.mods); bestScore < 0 || s < bestScore {
			best, bestScore = mask, s
		}
		applyMask(c.mods, fn, mask) // undo (XOR)
	}
	applyMask(c.mods, fn, best)
	drawFormat(set, n, best)
	return c, nil
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func dataCodewords(data []byte, capacity int) []byte {
	var bits []bool
	put := func(v, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, (v>>i)&1 == 1)
		}
	}
	put(0b0100, 4) // byte mode
	put(len(data), 8)
	for _, b := range data {
		put(int(b), 8)
	}
	put(0, min(4, capacity*8-len(bits))) // terminator
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}
	out := make([]byte, 0, capacity)
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for j := 0; j < 8; j++ {
			if bits[i+j] {
				b |= 1 << (7 - j)
			}
		}
		out = append(out, b)
	}
	for pad := byte(0xEC); len(out) < capacity; pad ^= 0xEC ^ 0x11 {
		out = append(out, pad)
	}
	return out
}

func addECC(data []byte, e ecInfo) []byte {
	div := rsDivisor(e.ecPerBlock)
	var blocks, ecs [][]byte
	off := 0
	for i := 0; i < e.g1Blocks+e.g2Blocks; i++ {
		n := e.g1Data
		if i >= e.g1Blocks {
			n = e.g2Data
		}
		b := data[off : off+n]
		off += n
		blocks = append(blocks, b)
		ecs = append(ecs, rsRemainder(b, div))
	}
	var out []byte
	for i := 0; i < max(e.g1Data, e.g2Data); i++ {
		for _, b := range blocks {
			if i < len(b) {
				out = append(out, b[i])
			}
		}
	}
	for i := 0; i < e.ecPerBlock; i++ {
		for _, b := range ecs {
			out = append(out, b[i])
		}
	}
	return out
}

func gfMul(x, y byte) byte {
	var z int
	for i := 7; i >= 0; i-- {
		z = (z << 1) ^ ((z >> 7) * 0x11D)
		z ^= int((y>>uint(i))&1) * int(x)
	}
	return byte(z)
}

func rsDivisor(degree int) []byte {
	d := make([]byte, degree)
	d[degree-1] = 1
	root := byte(1)
	for i := 0; i < degree; i++ {
		for j := 0; j < degree; j++ {
			d[j] = gfMul(d[j], root)
			if j+1 < degree {
				d[j] ^= d[j+1]
			}
		}
		root = gfMul(root, 0x02)
	}
	return d
}

func rsRemainder(data, div []byte) []byte {
	res := make([]byte, len(div))
	for _, b := range data {
		f := b ^ res[0]
		copy(res, res[1:])
		res[len(res)-1] = 0
		for i := range res {
			res[i] ^= gfMul(div[i], f)
		}
	}
	return res
}

// drawFormat writes both copies of the format bits for level M and mask.
func drawFormat(set func(x, y int, dark bool), n, mask int) {
	data := 0<<3 | mask // level M is 00
	rem := data
	for i := 0; i < 10; i++ {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	bits := (data<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return (bits>>i)&1 == 1 }
	for i := 0; i <= 5; i++ {
		set(8, i, bit(i))
	}
	set(8, 7, bit(6))
	set(8, 8, bit(7))
	set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		set(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		set(n-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		set(8, n-15+i, bit(i))
	}
	set(8, n-8, true) // dark module
}

func applyMask(m, fn [][]bool, mask int) {
	for y := range m {
		for x := range m[y] {
			if fn[y][x] {
				continue
			}
			var inv bool
			switch mask {
			case 0:
				inv = (x+y)%2 == 0
			case 1:
				inv = y%2 == 0
			case 2:
				inv = x%3 == 0
			case 3:
				inv = (x+y)%3 == 0
			case 4:
				inv = (x/3+y/2)%2 == 0
			case 5:
				inv = x*y%2+x*y%3 == 0
			case 6:
				inv = (x*y%2+x*y%3)%2 == 0
			case 7:
				inv = ((x+y)%2+x*y%3)%2 == 0
			}
			if inv {
				m[y][x] = !m[y][x]
			}
		}
	}
}

// penalty scores runs, 2x2 blocks and dark/light balance (rules 1, 2, 4).
func penalty(m [][]bool) int {
	n := len(m)
	score := 0
	for _, horiz := range []bool{true, false} {
		for a := 0; a < n; a++ {
			run := 1
			for b := 1; b < n; b++ {
				cur, prev := m[a][b], m[a][b-1]
				if !horiz {
					cur, prev = m[b][a], m[b-1][a]
				}
				if cur == prev {
					run++
					if run == 5 {
						score += 3
					} else if run > 5 {
						score++
					}
				} else {
					run = 1
				}
			}
		}
	}
	dark := 0
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			if m[y][x] {
				dark++
			}
			if x < n-1 && y < n-1 && m[y][x] == m[y][x+1] && m[y][x] == m[y+1][x] && m[y][x] == m[y+1][x+1] {
				score += 3
			}
		}
	}
	score += abs(dark*20-n*n*10) / (n * n) * 10
	return score
}

// SVG renders the code as a black-on-white SVG with a 4-module quiet zone.
func (c *Code) SVG() string {
	n := c.Size + 8
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges">`, n, n)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#fff"/><path fill="#000" d="`, n, n)
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			if c.mods[y][x] {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String()
}
