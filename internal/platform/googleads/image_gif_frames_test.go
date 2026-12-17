// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"bytes"
	"image"
	"image/color"
	"image/color/palette"
	"image/gif"
	"strings"
	"testing"
)

// gifOf encodes a real GIF of frames frames, each w x h. globalPalette writes the palette
// once as a global color table; otherwise each frame carries its own local table, so both
// color-table branches of gifFrameCount are walked. A delay on every frame makes the
// encoder write a graphic control extension per frame, the block an animated GIF has.
func gifOf(t *testing.T, w, h, frames int, globalPalette bool) []byte {
	t.Helper()
	anim := &gif.GIF{}
	for i := range frames {
		img := image.NewPaletted(image.Rect(0, 0, w, h), palette.Plan9)
		img.Set(i%w, 0, color.RGBA{R: 200, A: 255})
		anim.Image = append(anim.Image, img)
		anim.Delay = append(anim.Delay, 10)
	}
	if globalPalette {
		anim.Config = image.Config{ColorModel: color.Palette(palette.Plan9), Width: w, Height: h}
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("gif encode: %v", err)
	}
	return buf.Bytes()
}

// Google takes static images only (#808): an animated GIF is refused before any mutate, in
// the byte checks every channel's images share, and a static GIF still passes.
func TestValidateImageBytes_AnimatedGIF(t *testing.T) {
	slot := demandGenImageSlots[1] // square marketing image, 300x300 minimum
	animated := gifOf(t, 300, 300, 2, false)
	for _, tc := range []struct {
		name  string
		data  []byte
		error string
	}{
		{name: "static gif, local palette", data: gifOf(t, 300, 300, 1, false)},
		{name: "static gif, global palette", data: gifOf(t, 300, 300, 1, true)},
		{name: "static gif, no trailer", data: func() []byte { g := gifOf(t, 300, 300, 1, false); return g[:len(g)-1] }()},
		{name: "png is not walked", data: pngOf(t, 300, 300)},
		{name: "animated gif, local palettes", data: animated, error: "is an animated GIF"},
		{name: "animated gif, global palette", data: gifOf(t, 300, 300, 3, true), error: "is an animated GIF"},
		{name: "truncated gif", data: animated[:len(animated)/2], error: "is not a usable GIF"},
		{name: "gif with no frame", data: append(append([]byte{}, animated[:13]...), 0x3B), error: "has no image frame"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateImageBytes(slot, "https://cdn.example.org/sq.gif", tc.data)
			if tc.error == "" {
				if err != nil {
					t.Fatalf("validateImageBytes: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.error) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.error)
			}
		})
	}
}

// gifFrameCount stops at its limit rather than walking a long animation to the end.
func TestGifFrameCount_StopsAtLimit(t *testing.T) {
	data := gifOf(t, 8, 8, 5, false)
	if n, err := gifFrameCount(data, 2); err != nil || n != 2 {
		t.Errorf("limit 2: got %d, %v; want 2", n, err)
	}
	if n, err := gifFrameCount(data, 10); err != nil || n != 5 {
		t.Errorf("limit 10: got %d, %v; want 5", n, err)
	}
}
