package document

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// makePDF builds a PDF of n pages of one paper size from a tiny PNG.
func makePDF(t *testing.T, n int, paper string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.Black)
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	imp, err := api.Import("formsize:"+paper+", position:c", types.POINTS)
	if err != nil {
		t.Fatal(err)
	}
	readers := make([]io.Reader, n)
	for i := range readers {
		readers[i] = bytes.NewReader(pngBuf.Bytes())
	}
	var out bytes.Buffer
	if err := api.ImportImages(context.Background(), nil, &out, readers, imp, config()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func near(a, b float64) bool { return math.Abs(a-b) < 1 }

// A4 is 595x842 points, A5 420x595.
func isA4(p Page) bool { return near(p.Width, 595) && near(p.Height, 842) }
func isA5(p Page) bool { return near(p.Width, 420) && near(p.Height, 595) }

func inspect(t *testing.T, pdf []byte) []Page {
	t.Helper()
	pages, err := Inspect(context.Background(), pdf)
	if err != nil {
		t.Fatal(err)
	}
	return pages
}

func TestOpenSingleKeepsBytes(t *testing.T) {
	in := makePDF(t, 2, "A4")
	out, changed, err := Open(context.Background(), [][]byte{in}, "", 300)
	if err != nil {
		t.Fatal(err)
	}
	if changed || !bytes.Equal(in, out) {
		t.Fatal("a plain single PDF should come back untouched")
	}
}

func TestOpenJoinsInOrder(t *testing.T) {
	out, changed, err := Open(context.Background(), [][]byte{makePDF(t, 2, "A4"), makePDF(t, 1, "A5")}, "", 300)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("joining must report a change")
	}
	pages := inspect(t, out)
	if len(pages) != 3 || !isA4(pages[0]) || !isA4(pages[1]) || !isA5(pages[2]) {
		t.Fatalf("unexpected pages %+v", pages)
	}
}

func TestOpenPageLimit(t *testing.T) {
	_, _, err := Open(context.Background(), [][]byte{makePDF(t, 3, "A4")}, "", 2)
	if !errors.Is(err, ErrTooManyPages) {
		t.Fatalf("want ErrTooManyPages, got %v", err)
	}
}

func TestOpenRejectsGarbage(t *testing.T) {
	if _, _, err := Open(context.Background(), [][]byte{[]byte("not a pdf")}, "", 10); err == nil {
		t.Fatal("expected an error")
	}
}

func TestOpenEncrypted(t *testing.T) {
	in := makePDF(t, 1, "A4")
	ctx := context.Background()

	// A user password is required to open: rejected.
	var locked bytes.Buffer
	if err := api.Encrypt(ctx, bytes.NewReader(in), &locked, model.NewAESConfiguration("secret", "owner", 256)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(ctx, [][]byte{locked.Bytes()}, "", 10); !errors.Is(err, ErrEncrypted) {
		t.Fatalf("want ErrEncrypted, got %v", err)
	}

	// Only an owner password: opens, and comes back without encryption.
	var restricted bytes.Buffer
	if err := api.Encrypt(ctx, bytes.NewReader(in), &restricted, model.NewAESConfiguration("", "owner", 256)); err != nil {
		t.Fatal(err)
	}
	out, changed, err := Open(ctx, [][]byte{restricted.Bytes()}, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("removing encryption must report a change")
	}
	pctx, err := api.ReadContext(ctx, bytes.NewReader(out), config())
	if err != nil {
		t.Fatal(err)
	}
	if pctx.Encrypt != nil {
		t.Fatal("the result is still encrypted")
	}
}

func TestOrganize(t *testing.T) {
	ctx := context.Background()
	in, _, err := Open(ctx, [][]byte{makePDF(t, 2, "A4"), makePDF(t, 1, "A5")}, "", 300)
	if err != nil {
		t.Fatal(err)
	}

	out, err := Organize(ctx, in, []Ref{{Page: 3}, {Page: 1, Rotate: 90}})
	if err != nil {
		t.Fatal(err)
	}
	pages := inspect(t, out)
	if len(pages) != 2 {
		t.Fatalf("want 2 pages, got %d", len(pages))
	}
	if !isA5(pages[0]) || pages[0].Rotate != 0 {
		t.Fatalf("page 1 should be the A5 page, unrotated: %+v", pages[0])
	}
	// The crop box is reported unrotated; the rotation is separate.
	if !isA4(pages[1]) || pages[1].Rotate != 90 {
		t.Fatalf("page 2 should be an A4 page turned 90: %+v", pages[1])
	}

	// Rotation adds up, and folds negative angles.
	again, err := Organize(ctx, out, []Ref{{Page: 1}, {Page: 2, Rotate: -90}})
	if err != nil {
		t.Fatal(err)
	}
	if got := inspect(t, again)[1].Rotate; got != 0 {
		t.Fatalf("90 then -90 should be upright, got %d", got)
	}

	if _, err := Organize(ctx, in, []Ref{{Page: 4}}); err == nil {
		t.Fatal("a missing page must fail")
	}
	if _, err := Organize(ctx, in, nil); err == nil {
		t.Fatal("an empty page list must fail")
	}
}

func TestInsert(t *testing.T) {
	ctx := context.Background()
	base := makePDF(t, 2, "A4")
	extra := makePDF(t, 1, "A5")

	for _, tc := range []struct {
		at   int
		want []bool // true where the A5 page is expected
	}{
		{0, []bool{true, false, false}},
		{1, []bool{false, true, false}},
		{2, []bool{false, false, true}},
	} {
		out, err := Insert(ctx, base, [][]byte{extra}, "", tc.at, 300)
		if err != nil {
			t.Fatalf("at %d: %v", tc.at, err)
		}
		pages := inspect(t, out)
		if len(pages) != 3 {
			t.Fatalf("at %d: want 3 pages, got %d", tc.at, len(pages))
		}
		for i, a5 := range tc.want {
			if a5 != isA5(pages[i]) {
				t.Fatalf("at %d: page %d is %+v", tc.at, i+1, pages[i])
			}
		}
	}

	if _, err := Insert(ctx, base, [][]byte{extra}, "", 3, 300); err == nil {
		t.Fatal("inserting past the end must fail")
	}
	if _, err := Insert(ctx, base, [][]byte{extra}, "", 0, 2); !errors.Is(err, ErrTooManyPages) {
		t.Fatalf("want ErrTooManyPages, got %v", err)
	}
}

func TestInsertWithPassword(t *testing.T) {
	ctx := context.Background()
	base, open := makePDF(t, 2, "A4"), makePDF(t, 1, "A5")
	var buf bytes.Buffer
	if err := api.Encrypt(ctx, bytes.NewReader(open), &buf, model.NewAESConfiguration("secret", "owner", 256)); err != nil {
		t.Fatal(err)
	}
	locked := buf.Bytes()

	if _, err := Insert(ctx, base, [][]byte{locked}, "", 2, 300); !errors.Is(err, ErrEncrypted) {
		t.Fatalf("want ErrEncrypted, got %v", err)
	}
	if _, err := Insert(ctx, base, [][]byte{locked}, "nope", 2, 300); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("want ErrWrongPassword, got %v", err)
	}
	// The password applies to the encrypted file only.
	out, err := Insert(ctx, base, [][]byte{open, locked}, "secret", 2, 300)
	if err != nil {
		t.Fatal(err)
	}
	pages := inspect(t, out)
	if len(pages) != 4 || !isA5(pages[2]) || !isA5(pages[3]) {
		t.Fatalf("want the two A5 pages at the end, got %+v", pages)
	}
}

func TestUpright(t *testing.T) {
	ctx := context.Background()
	in := makePDF(t, 2, "A4")
	turned, err := Organize(ctx, in, []Ref{{Page: 1, Rotate: 270}, {Page: 2}})
	if err != nil {
		t.Fatal(err)
	}
	pages := inspect(t, turned)
	up, err := Upright(ctx, turned, pages)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range inspect(t, up) {
		if p.Rotate != 0 {
			t.Fatalf("page %d still turned %d", i+1, p.Rotate)
		}
	}

	same, err := Upright(ctx, in, inspect(t, in))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(same, in) {
		t.Fatal("an upright PDF should come back untouched")
	}
}

func TestOpenWithPassword(t *testing.T) {
	ctx := context.Background()
	in := makePDF(t, 2, "A4")
	var locked bytes.Buffer
	if err := api.Encrypt(ctx, bytes.NewReader(in), &locked, model.NewAESConfiguration("secret", "owner", 256)); err != nil {
		t.Fatal(err)
	}

	if _, _, err := Open(ctx, [][]byte{locked.Bytes()}, "nope", 10); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("want ErrWrongPassword, got %v", err)
	}
	// The user password and the owner password both open it.
	for _, pw := range []string{"secret", "owner"} {
		out, changed, err := Open(ctx, [][]byte{locked.Bytes()}, pw, 10)
		if err != nil {
			t.Fatalf("%s: %v", pw, err)
		}
		if !changed || len(inspect(t, out)) != 2 {
			t.Fatalf("%s: want an unlocked 2-page document", pw)
		}
	}
	// A password given for a merge applies to the encrypted file only.
	out, _, err := Open(ctx, [][]byte{makePDF(t, 1, "A5"), locked.Bytes()}, "secret", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(inspect(t, out)) != 3 {
		t.Fatal("want 3 pages")
	}
}

func TestProtect(t *testing.T) {
	ctx := context.Background()
	locked, err := Protect(ctx, makePDF(t, 2, "A4"), "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(ctx, [][]byte{locked}, "", 10); !errors.Is(err, ErrEncrypted) {
		t.Fatalf("a protected PDF must need its password, got %v", err)
	}
	out, _, err := Open(ctx, [][]byte{locked}, "s3cret", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(inspect(t, out)) != 2 {
		t.Fatal("want 2 pages back")
	}
	if _, err := Protect(ctx, makePDF(t, 1, "A4"), ""); err == nil {
		t.Fatal("an empty password must be refused")
	}
}

func TestSplit(t *testing.T) {
	ctx := context.Background()
	in, _, err := Open(ctx, [][]byte{makePDF(t, 3, "A4"), makePDF(t, 2, "A5")}, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	parts, err := Split(ctx, in, []int{1, 3})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]func(Page) bool{{isA4}, {isA4, isA4}, {isA5, isA5}}
	if len(parts) != len(want) {
		t.Fatalf("want %d parts, got %d", len(want), len(parts))
	}
	for i, part := range parts {
		pages := inspect(t, part)
		if len(pages) != len(want[i]) {
			t.Fatalf("part %d has %d pages, want %d", i+1, len(pages), len(want[i]))
		}
		for j, ok := range want[i] {
			if !ok(pages[j]) {
				t.Fatalf("part %d page %d is %+v", i+1, j+1, pages[j])
			}
		}
	}
	if _, err := Split(ctx, in, []int{3, 2}); err == nil {
		t.Fatal("cuts out of order must fail")
	}
	if _, err := Split(ctx, in, []int{5}); err == nil {
		t.Fatal("a cut after the last page must fail")
	}
}

func TestImagePage(t *testing.T) {
	ctx := context.Background()
	encode := func(w, h int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	portrait, err := ImagePage(ctx, encode(30, 40), 30, 40)
	if err != nil {
		t.Fatal(err)
	}
	if p := inspect(t, portrait); len(p) != 1 || !isA4(p[0]) {
		t.Fatalf("a tall image wants a portrait A4 page, got %+v", p)
	}
	landscape, err := ImagePage(ctx, encode(40, 30), 40, 30)
	if err != nil {
		t.Fatal(err)
	}
	if p := inspect(t, landscape); len(p) != 1 || !near(p[0].Width, 842) || !near(p[0].Height, 595) {
		t.Fatalf("a wide image wants a landscape A4 page, got %+v", p)
	}
}

func TestRewriteRecoversCutOffFile(t *testing.T) {
	pdf := makePDF(t, 3, "A4")
	conf := config()
	conf.WriteXRefStream, conf.WriteObjectStream = false, false
	var classic bytes.Buffer
	if err := api.Optimize(context.Background(), bytes.NewReader(pdf), &classic, conf, nil); err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(classic.Bytes(), []byte("\nxref"))
	if at < 0 {
		t.Fatal("no cross-reference table to cut")
	}
	fixed, err := Rewrite(context.Background(), classic.Bytes()[:at+1], "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(fixed, []byte("startxref")) || !bytes.HasSuffix(bytes.TrimSpace(fixed), []byte("%%EOF")) {
		t.Error("rewritten file is not whole")
	}
	if n := len(inspect(t, fixed)); n != 3 {
		t.Errorf("%d pages, want 3", n)
	}
}
