package document

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// The worker image installs DejaVu here; elsewhere FONT_DIR points at it.
// Without the files the stamp tests are skipped, not failed: the rest of the
// package still builds and tests anywhere.
var installOnce sync.Once

func withFonts(t *testing.T) {
	t.Helper()
	dir := os.Getenv("FONT_DIR")
	if dir == "" {
		dir = "/usr/share/fonts/truetype/dejavu"
	}
	if _, err := os.Stat(dir + "/" + FontRegular + ".ttf"); err != nil {
		t.Skip("DejaVu fonts not installed")
	}
	var err error
	installOnce.Do(func() { err = InstallFonts(context.Background(), dir, os.TempDir()) })
	if err != nil {
		t.Fatal(err)
	}
}

func TestPageNumbers(t *testing.T) {
	withFonts(t)
	in := makePDF(t, 3, "A4")
	for _, opts := range []PageNumbers{
		{Template: "{n}", Position: "bc", Start: 1, Points: 10},
		{Template: "Sayfa {n} / {total} — %50", Position: "tr", Start: 1, SkipFirst: true, Points: 12},
		{Template: "{n}", Position: "bl", Start: 7, Points: 14},
	} {
		out, err := AddPageNumbers(context.Background(), in, opts)
		if err != nil {
			t.Fatalf("%+v: %v", opts, err)
		}
		if len(out) <= len(in) {
			t.Fatalf("%+v: nothing was added", opts)
		}
		if pages := inspect(t, out); len(pages) != 3 || !isA4(pages[0]) {
			t.Fatalf("%+v: pages changed: %+v", opts, pages)
		}
	}
}

func TestPageNumbersRejects(t *testing.T) {
	withFonts(t)
	one := makePDF(t, 1, "A4")
	ctx := context.Background()
	if _, err := AddPageNumbers(ctx, one, PageNumbers{Template: "{n}", Position: "xx", Start: 1, Points: 10}); err == nil {
		t.Fatal("an unknown position must fail")
	}
	if _, err := AddPageNumbers(ctx, one, PageNumbers{Template: "page", Position: "bc", Start: 1, Points: 10}); err == nil {
		t.Fatal("a template without {n} must fail")
	}
	if _, err := AddPageNumbers(ctx, one, PageNumbers{Template: "{n}", Position: "bc", Start: 1, SkipFirst: true, Points: 10}); err == nil {
		t.Fatal("skipping the only page must fail")
	}
}

// Every page gets its own stamp; the font must still be embedded once, not
// once a page, or a long document balloons.
func TestPageNumbersSize(t *testing.T) {
	withFonts(t)
	in := makePDF(t, 200, "A4")
	out, err := AddPageNumbers(context.Background(), in, PageNumbers{Template: "{n} / {total}", Position: "bc", Start: 1, Points: 10})
	if err != nil {
		t.Fatal(err)
	}
	grown := len(out) - len(in)
	t.Logf("200 pages: %d -> %d bytes (+%d)", len(in), len(out), grown)
	if grown > 2_000_000 {
		t.Fatalf("numbering 200 pages added %d bytes", grown)
	}
}

func TestWatermark(t *testing.T) {
	withFonts(t)
	in := makePDF(t, 2, "A4")
	for _, opts := range []Watermark{
		{Text: "GİZLİ — Şirket içi", Scale: 0.6, Diagonal: true, Color: "#c0392b", Opacity: 0.3},
		{Text: "Taslak %p", Scale: 0.4, Color: "#333333", Opacity: 1},
	} {
		out, err := AddWatermark(context.Background(), in, opts)
		if err != nil {
			t.Fatalf("%+v: %v", opts, err)
		}
		if pages := inspect(t, out); len(pages) != 2 || !isA4(pages[1]) {
			t.Fatalf("%+v: pages changed: %+v", opts, pages)
		}
	}
	if _, err := AddWatermark(context.Background(), in, Watermark{Text: "  ", Scale: 0.5, Color: "#000000", Opacity: 1}); err == nil {
		t.Fatal("blank text must fail")
	}
}

func TestStampWithoutFonts(t *testing.T) {
	fontsMu.RLock()
	ready := fontsRoot != ""
	fontsMu.RUnlock()
	if ready {
		t.Skip("fonts installed by another test")
	}
	_, err := AddWatermark(context.Background(), makePDF(t, 1, "A4"), Watermark{Text: "x", Scale: 0.5, Color: "#000000", Opacity: 1})
	if !errors.Is(err, ErrNoFont) {
		t.Fatalf("want ErrNoFont, got %v", err)
	}
}

// sharedFirstStream builds a document whose pages all begin with one shared
// "q" stream, the way Word writes them, followed by a stream of their own.
func sharedFirstStream(t *testing.T, n int) []byte {
	t.Helper()
	ctx := context.Background()
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(makePDF(t, n, "A4")), config())
	if err != nil {
		t.Fatal(err)
	}
	sd, err := pctx.NewStreamDictForBuf([]byte{'q', '\n'})
	if err != nil {
		t.Fatal(err)
	}
	if err := sd.Encode(); err != nil {
		t.Fatal(err)
	}
	shared, err := pctx.IndRefForNewObject(*sd)
	if err != nil {
		t.Fatal(err)
	}
	for nr := 1; nr <= n; nr++ {
		d, _, _, err := pctx.PageDict(ctx, nr, false)
		if err != nil {
			t.Fatal(err)
		}
		own, _ := d.Find("Contents")
		d.Update("Contents", types.Array{*shared, own})
	}
	var out bytes.Buffer
	if err := api.WriteContext(ctx, pctx, &out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// drawnObjects counts, page by page, the XObjects (images, stamp forms) the
// page's contents draw.
func drawnObjects(t *testing.T, pdf []byte) []int {
	t.Helper()
	ctx := context.Background()
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int, pctx.PageCount)
	for nr := 1; nr <= pctx.PageCount; nr++ {
		d, _, _, err := pctx.PageDict(ctx, nr, false)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := d.Find("Contents")
		refs := types.Array{c}
		if a, ok := c.(types.Array); ok {
			refs = a
		}
		var all strings.Builder
		for _, ref := range refs {
			sd, _, err := pctx.DereferenceStreamDict(ref)
			if err != nil || sd == nil {
				t.Fatalf("page %d: %v", nr, err)
			}
			if err := sd.Decode(); err != nil {
				t.Fatal(err)
			}
			all.Write(sd.Content)
		}
		out[nr-1] = strings.Count(all.String(), " Do")
	}
	return out
}

func TestStampsSharedFirstStream(t *testing.T) {
	withFonts(t)
	in := sharedFirstStream(t, 3)
	ctx := context.Background()
	marked, err := AddWatermark(ctx, in, Watermark{Text: "x", Scale: 0.5, Color: "#000000", Opacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	numbered, err := AddPageNumbers(ctx, in, PageNumbers{Template: "{n}", Position: "bc", Start: 1, Points: 10})
	if err != nil {
		t.Fatal(err)
	}
	for name, pdf := range map[string][]byte{"watermark": marked, "page numbers": numbered} {
		after := drawnObjects(t, pdf)
		for i, n := range drawnObjects(t, in) {
			if after[i] != n+1 {
				t.Errorf("%s: page %d draws %d objects, want %d", name, i+1, after[i], n+1)
			}
		}
	}
}
