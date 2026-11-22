package pdfcompress

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"os"
	"testing"

	"github.com/alikilicw/filecosystem-workers/internal/processor/document"
	"github.com/davidbyttow/govips/v2/vips"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

func TestMain(m *testing.M) {
	vips.LoggingSettings(nil, vips.LogLevelError)
	if err := vips.Startup(nil); err != nil {
		panic(err)
	}
	code := m.Run()
	vips.Shutdown()
	os.Exit(code)
}

// photo draws something with the detail of a photograph: smooth shading
// with grain, which is what JPEG settings make the most difference on.
func photo(w, h int) *image.RGBA {
	rng := rand.New(rand.NewPCG(1, 2))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			n := rng.IntN(24)
			img.Set(x, y, color.RGBA{
				R: uint8((x*255/w + n) % 256),
				G: uint8((y*255/h + n) % 256),
				B: uint8(((x+y)*127/(w+h) + n) % 256),
				A: 0xff,
			})
		}
	}
	return img
}

func jpegPDF(t *testing.T, w, h, quality int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, photo(w, h), &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	pdf, err := document.ImagePage(context.Background(), buf.Bytes(), w, h)
	if err != nil {
		t.Fatal(err)
	}
	return pdf
}

func pngPDF(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, photo(w, h)); err != nil {
		t.Fatal(err)
	}
	pdf, err := document.ImagePage(context.Background(), buf.Bytes(), w, h)
	if err != nil {
		t.Fatal(err)
	}
	return pdf
}

// check makes sure the result is a PDF with the same pages that a renderer
// can draw.
func check(t *testing.T, in, out []byte) {
	t.Helper()
	conf := model.NewStatelessConfiguration()
	want, err := api.PageCount(context.Background(), bytes.NewReader(in), conf)
	if err != nil {
		t.Fatal(err)
	}
	got, err := api.PageCount(context.Background(), bytes.NewReader(out), conf)
	if err != nil {
		t.Fatalf("result does not read: %v", err)
	}
	if got != want {
		t.Fatalf("result has %d pages, want %d", got, want)
	}
	page, err := vips.LoadImageFromBuffer(out, vips.NewImportParams())
	if err != nil {
		t.Fatalf("result does not render: %v", err)
	}
	page.Close()
}

func TestCompressJPEG(t *testing.T) {
	in := jpegPDF(t, 3000, 2000, 95)
	res, err := Compress(context.Background(), in, Levels["recommended"])
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Images != 1 {
		t.Fatalf("changed=%v images=%d, want one image re-encoded", res.Changed, res.Images)
	}
	if len(res.PDF) > len(in)/2 {
		t.Fatalf("%d bytes from %d, want at least half off", len(res.PDF), len(in))
	}
	check(t, in, res.PDF)
}

func TestCompressDeflatedImage(t *testing.T) {
	in := pngPDF(t, 1600, 1200)
	res, err := Compress(context.Background(), in, Levels["recommended"])
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Images != 1 || len(res.PDF) >= len(in)/2 {
		t.Fatalf("changed=%v images=%d bytes %d from %d", res.Changed, res.Images, len(res.PDF), len(in))
	}
	check(t, in, res.PDF)
}

func TestLevelsOrder(t *testing.T) {
	in := jpegPDF(t, 3000, 2000, 95)
	sizes := map[string]int{}
	for name, level := range Levels {
		res, err := Compress(context.Background(), in, level)
		if err != nil {
			t.Fatal(name, err)
		}
		sizes[name] = len(res.PDF)
	}
	if !(sizes["strong"] < sizes["recommended"] && sizes["recommended"] < sizes["light"]) {
		t.Fatalf("sizes do not follow the levels: %v", sizes)
	}
}

// A PDF already as small as it gets comes back as it was, never larger.
func TestNeverLarger(t *testing.T) {
	small := jpegPDF(t, 200, 150, 40)
	again, err := Compress(context.Background(), small, Levels["light"])
	if err != nil {
		t.Fatal(err)
	}
	if len(again.PDF) > len(small) {
		t.Fatalf("%d bytes from %d", len(again.PDF), len(small))
	}
	if !again.Changed && !bytes.Equal(again.PDF, small) {
		t.Fatal("unchanged result is not the input")
	}
}

func TestBadLevel(t *testing.T) {
	if _, err := Compress(context.Background(), jpegPDF(t, 100, 100, 80), Level{}); err == nil {
		t.Fatal("expected an error")
	}
}
