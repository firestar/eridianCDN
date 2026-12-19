package main

import (
	"image"
	"image/color"
	"testing"
)

func TestCrop(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 10, 8))
	src.Set(3, 2, color.RGBA{200, 10, 10, 255})
	got, err := Crop(src, [4]int{3, 2, 7, 6})
	if err != nil {
		t.Fatal(err)
	}
	if got.Bounds() != image.Rect(0, 0, 4, 4) {
		t.Fatalf("bounds %v", got.Bounds())
	}
	if c := got.RGBAAt(0, 0); c != (color.RGBA{200, 10, 10, 255}) {
		t.Fatalf("origin pixel %v", c)
	}
	if _, err := Crop(src, [4]int{0, 0, 11, 8}); err == nil {
		t.Fatal("crop outside the image accepted")
	}
	whole, err := Crop(src, [4]int{})
	if err != nil || whole.Bounds() != src.Bounds() {
		t.Fatalf("zero crop: %v %v", whole.Bounds(), err)
	}
}

func TestQuantizeExactWhenFewColors(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 16), uint8(y * 16), 7, 255})
		}
	}
	pal, n := Quantize(img)
	if n != 256 || len(pal.Palette) != 256 {
		t.Fatalf("colors %d palette %d", n, len(pal.Palette))
	}
	if e := MeanError(img, pal); e != 0 {
		t.Fatalf("lossless case has error %v", e)
	}
}

func TestQuantizeManyColorsKeepsDominantColor(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 200))
	bg := color.RGBA{20, 22, 26, 255}
	for y := 0; y < 200; y++ {
		for x := 0; x < 200; x++ {
			img.Set(x, y, bg)
		}
	}
	// 2,000 distinct colors in one corner, like antialiased text.
	for i := 0; i < 2000; i++ {
		img.Set(i%50, i/50, color.RGBA{uint8(i), uint8(i >> 3), uint8(i * 7), 255})
	}
	// A small badge in a saturated color must survive exactly.
	badge := color.RGBA{60, 200, 120, 255}
	for x := 100; x < 130; x++ {
		img.Set(x, 100, badge)
	}
	pal, n := Quantize(img)
	if n <= 256 || len(pal.Palette) > 256 {
		t.Fatalf("colors %d palette %d", n, len(pal.Palette))
	}
	if got := pal.Palette[pal.ColorIndexAt(150, 150)]; got != bg {
		t.Fatalf("background became %v", got)
	}
	if got := pal.Palette[pal.ColorIndexAt(110, 100)]; got != badge {
		t.Fatalf("badge became %v", got)
	}
	if e := MeanError(img, pal); e > 2 {
		t.Fatalf("mean error %v too high", e)
	}
}
