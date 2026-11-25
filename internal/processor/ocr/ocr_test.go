package ocr

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/alikilicw/filecosystem-workers/internal/processor/document"
	"github.com/alikilicw/filecosystem-workers/internal/processor/pdfrender"
	"github.com/davidbyttow/govips/v2/vips"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

var startOnce sync.Once

func setup(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tesseract"); err != nil {
		t.Skip("tesseract is not installed")
	}
	startOnce.Do(func() { vips.Startup(&vips.Config{}) })
}

// imagePDF is a one-page A4 PDF holding a PNG.
func imagePDF(t *testing.T, img []byte) []byte {
	t.Helper()
	cfg, err := png.DecodeConfig(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	pdf, err := document.ImagePage(context.Background(), img, cfg.Width, cfg.Height)
	if err != nil {
		t.Fatal(err)
	}
	return pdf
}

func whitePage(t *testing.T) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 60, 85))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return imagePDF(t, b.Bytes())
}

// rectLayer is a one-page PDF w×h points with a red box from (x0, y0) to
// (x1, y1), as fractions of the page from its top-left corner.
func rectLayer(w, h, x0, y0, x1, y1 float64) []byte {
	content := fmt.Sprintf("1 0 0 rg %.2f %.2f %.2f %.2f re f", x0*w, (1-y1)*h, (x1-x0)*w, (y1-y0)*h)
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Contents 4 0 R >>", w, h),
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offs := make([]int, len(objs))
	for i, o := range objs {
		offs[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF", len(objs)+1, xref)
	return b.Bytes()
}

// redBox finds the red area of an image, as fractions from the top-left.
func redBox(t *testing.T, img []byte) (x0, y0, x1, y1 float64) {
	t.Helper()
	m, _, err := image.Decode(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	b := m.Bounds()
	minX, minY, maxX, maxY := b.Max.X, b.Max.Y, -1, -1
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := m.At(x, y).RGBA()
			if r > 0xc000 && g < 0x4000 && bl < 0x4000 {
				minX, minY, maxX, maxY = min(minX, x), min(minY, y), max(maxX, x), max(maxY, y)
			}
		}
	}
	if maxX < 0 {
		t.Fatal("no red in the image")
	}
	w, h := float64(b.Dx()), float64(b.Dy())
	return float64(minX) / w, float64(minY) / h, float64(maxX+1) / w, float64(maxY+1) / h
}

func near(a, b float64) bool { return a-b < 0.01 && b-a < 0.01 }

// seen renders page 1 of pdf as a reader sees it.
func seen(t *testing.T, pdf []byte, dpi int) []byte {
	t.Helper()
	ctx := context.Background()
	pages, err := document.Inspect(ctx, pdf)
	if err != nil {
		t.Fatal(err)
	}
	p := pages[0]
	upright, err := document.Upright(ctx, pdf, pages)
	if err != nil {
		t.Fatal(err)
	}
	img, err := pdfrender.Export(ctx, upright, 1, pdfrender.Size{Width: p.Width, Height: p.Height}, dpi, p.Rotate, "png", 4000)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// A layer the size of a page as seen lands where it is seen, whichever way
// the page is turned.
func TestOverlayGeometry(t *testing.T) {
	setup(t)
	ctx := context.Background()
	for _, rot := range []int{0, 90, 180, 270} {
		pdf, err := document.Organize(ctx, whitePage(t), []document.Ref{{Page: 1, Rotate: rot}})
		if err != nil {
			t.Fatal(err)
		}
		pages, err := document.Inspect(ctx, pdf)
		if err != nil {
			t.Fatal(err)
		}
		w, h := pages[0].Width, pages[0].Height
		if pages[0].Rotate%180 != 0 {
			w, h = h, w
		}
		out, err := document.Overlay(ctx, pdf, map[int][]byte{1: rectLayer(w, h, 0.1, 0.1, 0.3, 0.2)})
		if err != nil {
			t.Fatalf("rotate %d: %v", rot, err)
		}
		x0, y0, x1, y1 := redBox(t, seen(t, out, 72))
		if !near(x0, 0.1) || !near(y0, 0.1) || !near(x1, 0.3) || !near(y1, 0.2) {
			t.Errorf("rotate %d: red at (%.3f, %.3f)-(%.3f, %.3f), want (0.1, 0.1)-(0.3, 0.2)", rot, x0, y0, x1, y1)
		}
	}
}

var hexString = regexp.MustCompile(`<([0-9A-Fa-f]{4,})>`)

// layerText pulls the text out of every content stream in pdf: Tesseract
// writes it as hex UTF-16 strings.
func layerText(t *testing.T, pdf []byte) string {
	t.Helper()
	pctx, err := api.ReadContext(context.Background(), bytes.NewReader(pdf), model.NewDefaultConfiguration())
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, entry := range pctx.XRefTable.Table {
		if entry == nil {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || sd.Dict.NameEntry("Subtype") != nil && *sd.Dict.NameEntry("Subtype") == "Image" {
			continue
		}
		if err := sd.Decode(); err != nil || bytes.Contains(sd.Content, []byte("begincmap")) {
			continue
		}
		for _, m := range hexString.FindAllSubmatch(sd.Content, -1) {
			out.WriteString(decodeHex(string(m[1])))
		}
		out.WriteByte(' ')
	}
	return out.String()
}

func decodeHex(s string) string {
	b, err := hex.DecodeString(s)
	if err != nil || len(b)%2 != 0 {
		return ""
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
	}
	return string(utf16.Decode(u))
}

// A scan of typeset text comes back with that text in an invisible layer,
// turned or not; read again, there is nothing left to read.
func TestRunReadsScan(t *testing.T) {
	setup(t)
	ctx := context.Background()
	fonts := os.Getenv("FONT_DIR")
	if fonts == "" {
		fonts = "/usr/share/fonts/truetype/dejavu"
	}
	if err := document.InstallFonts(ctx, fonts, t.TempDir()); err != nil {
		t.Skipf("fonts: %v", err)
	}
	// Headline-sized, not poster-sized: on letters a few hundred pixels
	// high Tesseract drops the dots of ü as specks.
	typeset, err := document.AddWatermark(ctx, whitePage(t), document.Watermark{
		Text: "Merhaba Dünya", Scale: 0.3, Color: "#000000", Opacity: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Typeset pages have text: nothing to do unless forced.
	pages, err := document.Inspect(ctx, typeset)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, typeset, pages, Options{Langs: []string{"tur"}}); !errors.Is(err, ErrNothingToRead) {
		t.Fatalf("typeset page: %v, want ErrNothingToRead", err)
	}

	img := seen(t, typeset, 300)
	for _, rot := range []int{0, 90} {
		// A page turned 90° in the PDF holding a scan lying on its side: the
		// reader sees it upright, and that is how it must be read.
		raw := img
		if rot != 0 {
			vimg, err := vips.NewImageFromBuffer(img)
			if err != nil {
				t.Fatal(err)
			}
			if err := vimg.Rotate(vips.Angle270); err != nil {
				t.Fatal(err)
			}
			raw, _, err = vimg.ExportPng(vips.NewPngExportParams())
			vimg.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		turned, err := document.Organize(ctx, imagePDF(t, raw), []document.Ref{{Page: 1, Rotate: rot}})
		if err != nil {
			t.Fatal(err)
		}
		pages, err := document.Inspect(ctx, turned)
		if err != nil {
			t.Fatal(err)
		}
		res, err := Run(ctx, turned, pages, Options{Langs: []string{"tur", "eng"}})
		if err != nil {
			t.Fatalf("rotate %d: %v", rot, err)
		}
		if len(res.Read) != 1 {
			t.Errorf("rotate %d: read %v, want page 1", rot, res.Read)
		}
		if text := layerText(t, res.PDF); !strings.Contains(text, "Merhaba") || !strings.Contains(text, "Dünya") {
			t.Errorf("rotate %d: layer text %q, want Merhaba Dünya", rot, text)
		}
		if _, err := Run(ctx, res.PDF, pages, Options{Langs: []string{"tur"}}); !errors.Is(err, ErrNothingToRead) {
			t.Errorf("rotate %d: second run %v, want ErrNothingToRead", rot, err)
		}
	}
}
