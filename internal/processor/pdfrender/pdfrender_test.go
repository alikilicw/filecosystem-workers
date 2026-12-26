package pdfrender

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"testing"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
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

func samplePDF(t *testing.T, pages int, paper string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for x := 0; x < 8; x++ {
		img.Set(x, x, color.Black)
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	imp, err := api.Import("formsize:"+paper+", position:c", types.POINTS)
	if err != nil {
		t.Fatal(err)
	}
	readers := make([]io.Reader, pages)
	for i := range readers {
		readers[i] = bytes.NewReader(pngBuf.Bytes())
	}
	conf := model.NewStatelessConfiguration()
	conf.Offline = true
	var out bytes.Buffer
	if err := api.ImportImages(context.Background(), nil, &out, readers, imp, conf); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestPreviews(t *testing.T) {
	pdf := samplePDF(t, 3, "A4")
	sizes := []Size{{595, 842}, {595, 842}, {595, 842}}

	previews, err := Previews(context.Background(), pdf, []int{1, 3}, sizes)
	if err != nil {
		t.Fatal(err)
	}
	if len(previews) != 2 {
		t.Fatalf("want 2 previews, got %d", len(previews))
	}
	for i, data := range previews {
		img, err := vips.NewImageFromBuffer(data)
		if err != nil {
			t.Fatalf("preview %d: %v", i, err)
		}
		if img.Format() != vips.ImageTypeWEBP {
			t.Fatalf("preview %d is %v, not WebP", i, img.Format())
		}
		long := max(img.Width(), img.Height())
		if long < previewLongSide-20 || long > previewLongSide+20 {
			t.Fatalf("preview %d long side %d, want about %d", i, long, previewLongSide)
		}
		if img.Height() <= img.Width() {
			t.Fatalf("an A4 portrait page rendered %dx%d", img.Width(), img.Height())
		}
		img.Close()
	}

	if _, err := Previews(context.Background(), pdf, []int{4}, sizes); err == nil {
		t.Fatal("a page past the end must fail")
	}
}

func TestDPIFor(t *testing.T) {
	if got := dpiFor(Size{595, 842}); got != 137 {
		t.Fatalf("A4: got %d dpi", got)
	}
	// 14400 pt (200 in) is the largest page PDF allows.
	if got := dpiFor(Size{14400, 14400}); got != minDPI {
		t.Fatalf("a 200 in page should clamp to %d, got %d", minDPI, got)
	}
	if got := dpiFor(Size{0, 0}); got != 72 {
		t.Fatalf("degenerate page: got %d", got)
	}
}

func TestExport(t *testing.T) {
	pdf := samplePDF(t, 2, "A4")
	a4 := Size{595, 842}
	ctx := context.Background()

	jpg, err := Export(ctx, pdf, 1, a4, 150, 0, "jpeg", 6000)
	if err != nil {
		t.Fatal(err)
	}
	img, err := vips.NewImageFromBuffer(jpg)
	if err != nil {
		t.Fatal(err)
	}
	// A4 at 150 dpi is 1240x1754.
	if img.Format() != vips.ImageTypeJPEG || img.Width() < 1235 || img.Width() > 1245 || img.Height() < 1750 || img.Height() > 1760 {
		t.Fatalf("got %v %dx%d", img.Format(), img.Width(), img.Height())
	}
	img.Close()

	// Turned a quarter, capped at 500 pixels: a landscape PNG at most 500 wide.
	png, err := Export(ctx, pdf, 2, a4, 300, 90, "png", 500)
	if err != nil {
		t.Fatal(err)
	}
	img, err = vips.NewImageFromBuffer(png)
	if err != nil {
		t.Fatal(err)
	}
	if img.Format() != vips.ImageTypePNG || img.Width() > 500 || img.Width() <= img.Height() {
		t.Fatalf("got %v %dx%d", img.Format(), img.Width(), img.Height())
	}
	img.Close()

	if _, err := Export(ctx, pdf, 1, a4, 72, 0, "gif", 6000); err == nil {
		t.Fatal("an unknown format must fail")
	}
}

func TestPageImage(t *testing.T) {
	ctx := context.Background()
	encode := func(img image.Image, jpeg bool) []byte {
		var buf bytes.Buffer
		var err error
		if jpeg {
			err = jpegEncode(&buf, img)
		} else {
			err = png.Encode(&buf, img)
		}
		if err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	// A plain JPEG within the limit goes in untouched.
	plain := encode(image.NewRGBA(image.Rect(0, 0, 40, 30)), true)
	out, w, h, err := PageImage(ctx, plain, "image/jpeg", 6000)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, plain) || w != 40 || h != 30 {
		t.Fatalf("a plain JPEG should pass through, got %dx%d", w, h)
	}

	// A transparent PNG stays a PNG; one too large is shrunk to the limit.
	clear := image.NewNRGBA(image.Rect(0, 0, 300, 100))
	out, w, h, err = PageImage(ctx, encode(clear, false), "image/png", 150)
	if err != nil {
		t.Fatal(err)
	}
	img, err := vips.NewImageFromBuffer(out)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	if img.Format() != vips.ImageTypePNG || w != 150 || h != 50 {
		t.Fatalf("got %v %dx%d", img.Format(), w, h)
	}

	if _, _, _, err := PageImage(ctx, []byte("not an image"), "image/png", 100); err == nil {
		t.Fatal("garbage must fail")
	}
}

func jpegEncode(w io.Writer, img image.Image) error { return jpeg.Encode(w, img, nil) }
