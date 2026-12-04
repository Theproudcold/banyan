package assets

import (
	"bytes"
	"image"
	"image/draw"
	"image/png"
	"testing"

	native "github.com/egoist/mygo/ui"
)

func TestEmbeddedBrandMarks(t *testing.T) {
	if bytes.Equal(BrandMarkLight, BrandMarkDark) {
		t.Fatal("the light and dark brand marks should have distinct colors")
	}
	for _, mark := range []struct {
		name string
		data []byte
	}{{"light", BrandMarkLight}, {"dark", BrandMarkDark}} {
		t.Run(mark.name, func(t *testing.T) {
			svg, err := native.ParseSVG(mark.data)
			if err != nil {
				t.Fatal(err)
			}
			if w, h := svg.Size(); w != 64 || h != 64 {
				t.Fatalf("SVG dimensions = %v×%v, want 64×64", w, h)
			}
		})
	}
}

func TestEmbeddedIcons(t *testing.T) {
	icons := []struct {
		name string
		data []byte
		size int
	}{
		{"AppIcon", AppIcon, 256},
		{"TrayOK", TrayOK, 64},
		{"TrayWarn", TrayWarn, 64},
		{"TrayPaused", TrayPaused, 64},
	}
	trayPixels := make(map[string]string)
	for _, icon := range icons {
		t.Run(icon.name, func(t *testing.T) {
			img, err := png.Decode(bytes.NewReader(icon.data))
			if err != nil {
				t.Fatal(err)
			}
			want := image.Rect(0, 0, icon.size, icon.size)
			if img.Bounds() != want {
				t.Fatalf("PNG bounds = %v, want %v", img.Bounds(), want)
			}
			last := icon.size - 1
			for _, corner := range []image.Point{{X: 0, Y: 0}, {X: last, Y: 0}, {X: 0, Y: last}, {X: last, Y: last}} {
				if _, _, _, alpha := img.At(corner.X, corner.Y).RGBA(); alpha != 0 {
					t.Errorf("corner %v has alpha %d, want 0", corner, alpha)
				}
			}
			var opaque, visible int
			for y := range icon.size {
				for x := range icon.size {
					_, _, _, alpha := img.At(x, y).RGBA()
					if alpha > 0 {
						visible++
					}
					if alpha == 0xffff {
						opaque++
					}
				}
			}
			total := float64(icon.size * icon.size)
			t.Logf("%d×%d PNG, %.2f%% fully opaque, %.2f%% with nonzero alpha", icon.size, icon.size,
				100*float64(opaque)/total, 100*float64(visible)/total)
			if icon.name == "AppIcon" {
				if float64(opaque)/total < 0.85 {
					t.Errorf("opaque pixels = %d, want at least 85%%", opaque)
				}
				return
			}
			pixels := image.NewRGBA(want)
			draw.Draw(pixels, want, img, image.Point{}, draw.Src)
			key := string(pixels.Pix)
			if previous, found := trayPixels[key]; found {
				t.Errorf("tray pixels match %s", previous)
			}
			trayPixels[key] = icon.name
		})
	}
}
