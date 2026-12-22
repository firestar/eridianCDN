// Command shotprep crops and optimizes raw console captures for the Eridian
// site (card WEB2). Raw PNGs come from the browser tools; shotprep never
// draws or edits content, it only crops to a rectangle and re-encodes the
// pixels as an 8-bit palette PNG (median-cut, no dithering) at best
// compression. It prints the size and the mean per-channel error of each
// output so a lossy palette that hurts legibility is visible.
//
//	go run ./site/screens/_tools/shotprep -raw .fixture/web2-raw -out site/screens -spec site/screens/_tools/shotprep/shots.json
//
// The leading underscore keeps this directory out of `go build ./...` and
// `go test ./...`; it is a build helper, not part of the product or the
// published site.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"os"
	"path/filepath"
	"sort"
)

// Job is one output image: a crop of a raw capture.
type Job struct {
	In   string `json:"in"`
	Out  string `json:"out"`
	Crop [4]int `json:"crop"` // x0, y0, x1, y1 in raw pixels; all zero = whole image
}

func main() {
	raw := flag.String("raw", ".fixture/web2-raw", "directory of raw captures")
	out := flag.String("out", "site/screens", "output directory")
	spec := flag.String("spec", "site/screens/_tools/shotprep/shots.json", "JSON list of jobs")
	flag.Parse()
	log.SetFlags(0)

	b, err := os.ReadFile(*spec)
	if err != nil {
		log.Fatal(err)
	}
	var jobs []Job
	if err := json.Unmarshal(b, &jobs); err != nil {
		log.Fatalf("%s: %v", *spec, err)
	}
	for _, j := range jobs {
		if err := run(filepath.Join(*raw, j.In), filepath.Join(*out, j.Out), j.Crop); err != nil {
			log.Fatalf("%s: %v", j.Out, err)
		}
	}
}

func run(in, out string, crop [4]int) error {
	f, err := os.Open(in)
	if err != nil {
		return err
	}
	src, err := png.Decode(f)
	f.Close()
	if err != nil {
		return err
	}
	img, err := Crop(src, crop)
	if err != nil {
		return err
	}
	pal, colors := Quantize(img)
	w, err := os.Create(out)
	if err != nil {
		return err
	}
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(w, pal); err != nil {
		w.Close()
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	st, err := os.Stat(out)
	if err != nil {
		return err
	}
	r := img.Bounds()
	fmt.Printf("%-34s %4dx%-4d %7d bytes  %5d colors -> %3d  mean error %.2f\n",
		filepath.Base(out), r.Dx(), r.Dy(), st.Size(), colors, len(pal.Palette), MeanError(img, pal))
	return nil
}

// Crop returns the rectangle of src as an RGBA image anchored at (0,0).
// An all-zero rectangle keeps the whole image.
func Crop(src image.Image, c [4]int) (*image.RGBA, error) {
	r := src.Bounds()
	if c != [4]int{} {
		r = image.Rect(c[0], c[1], c[2], c[3])
		if !r.In(src.Bounds()) || r.Empty() {
			return nil, fmt.Errorf("crop %v outside image %v", r, src.Bounds())
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	draw.Draw(dst, dst.Bounds(), src, r.Min, draw.Src)
	return dst, nil
}

type entry struct {
	c [3]uint8
	n int
}

// exact is how many of the most common colors Quantize keeps unchanged.
const exact = 128

// Quantize maps img to at most 256 colors. Images that already have 256 or
// fewer distinct colors are kept exactly. Otherwise the 128 most common
// colors are kept exactly (backgrounds, text and status badge colors, which
// a plain median cut merges into grey) and a median cut of the remaining
// colors (antialiasing) fills the other 128 entries; each pixel takes its
// nearest entry. It returns the paletted image and the number of distinct
// input colors.
func Quantize(img *image.RGBA) (*image.Paletted, int) {
	hist := map[[3]uint8]int{}
	r := img.Bounds()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			o := img.PixOffset(x, y)
			hist[[3]uint8{img.Pix[o], img.Pix[o+1], img.Pix[o+2]}]++
		}
	}
	entries := make([]entry, 0, len(hist))
	for c, n := range hist {
		entries = append(entries, entry{c, n})
	}
	// Deterministic output: map iteration order is random.
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i].c, entries[j].c
		return a[0] < b[0] || a[0] == b[0] && (a[1] < b[1] || a[1] == b[1] && a[2] < b[2])
	})
	var palette color.Palette
	if len(entries) <= 256 {
		for _, e := range entries {
			palette = append(palette, color.RGBA{e.c[0], e.c[1], e.c[2], 255})
		}
	} else {
		byCount := append([]entry(nil), entries...)
		sort.SliceStable(byCount, func(i, j int) bool { return byCount[i].n > byCount[j].n })
		for _, e := range byCount[:exact] {
			palette = append(palette, color.RGBA{e.c[0], e.c[1], e.c[2], 255})
		}
		palette = append(palette, medianCut(byCount[exact:], 256-exact)...)
	}
	dst := image.NewPaletted(r, palette)
	cache := map[[3]uint8]uint8{}
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			o := img.PixOffset(x, y)
			c := [3]uint8{img.Pix[o], img.Pix[o+1], img.Pix[o+2]}
			idx, ok := cache[c]
			if !ok {
				idx = uint8(nearest(palette, c))
				cache[c] = idx
			}
			dst.SetColorIndex(x, y, idx)
		}
	}
	return dst, len(entries)
}

func medianCut(entries []entry, max int) color.Palette {
	boxes := [][]entry{entries}
	for len(boxes) < max {
		// Split the box with the widest channel range (classic median cut,
		// so rare but distinct hues still get their own entry).
		best, bestCh, bestScore := -1, 0, 0
		for i, b := range boxes {
			if len(b) < 2 {
				continue
			}
			ch, rng := widest(b)
			if rng > bestScore {
				best, bestCh, bestScore = i, ch, rng
			}
		}
		if best < 0 {
			break
		}
		b := boxes[best]
		sort.SliceStable(b, func(i, j int) bool { return b[i].c[bestCh] < b[j].c[bestCh] })
		total := 0
		for _, e := range b {
			total += e.n
		}
		cut, acc := 1, 0
		for i, e := range b[:len(b)-1] {
			acc += e.n
			if acc*2 >= total {
				cut = i + 1
				break
			}
		}
		boxes[best] = b[:cut]
		boxes = append(boxes, b[cut:])
	}
	pal := make(color.Palette, 0, len(boxes))
	for _, b := range boxes {
		var s [3]int
		n := 0
		for _, e := range b {
			for k := 0; k < 3; k++ {
				s[k] += int(e.c[k]) * e.n
			}
			n += e.n
		}
		pal = append(pal, color.RGBA{uint8((s[0] + n/2) / n), uint8((s[1] + n/2) / n), uint8((s[2] + n/2) / n), 255})
	}
	return pal
}

func widest(b []entry) (ch, rng int) {
	for k := 0; k < 3; k++ {
		lo, hi := 255, 0
		for _, e := range b {
			v := int(e.c[k])
			lo, hi = min(lo, v), max(hi, v)
		}
		if hi-lo > rng {
			ch, rng = k, hi-lo
		}
	}
	return ch, rng
}

func nearest(p color.Palette, c [3]uint8) int {
	best, bestD := 0, 1<<30
	for i, pc := range p {
		q := pc.(color.RGBA)
		dr, dg, db := int(q.R)-int(c[0]), int(q.G)-int(c[1]), int(q.B)-int(c[2])
		if d := dr*dr + dg*dg + db*db; d < bestD {
			best, bestD = i, d
		}
	}
	return best
}

// MeanError is the mean absolute per-channel difference (0-255) between
// the cropped capture and its palette encoding.
func MeanError(a *image.RGBA, b *image.Paletted) float64 {
	r := a.Bounds()
	var sum, n int
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			o := a.PixOffset(x, y)
			q := b.Palette[b.ColorIndexAt(x, y)].(color.RGBA)
			sum += abs(int(a.Pix[o])-int(q.R)) + abs(int(a.Pix[o+1])-int(q.G)) + abs(int(a.Pix[o+2])-int(q.B))
			n += 3
		}
	}
	if n == 0 {
		return 0
	}
	return float64(sum) / float64(n)
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
