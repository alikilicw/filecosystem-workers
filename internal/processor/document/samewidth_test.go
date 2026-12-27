package document

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// rawPDF writes objects 1..n as a PDF whose catalog is object 1.
func rawPDF(objects ...string) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	offsets := make([]int, len(objects))
	for i, o := range objects {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	at := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, o := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, at)
	return b.Bytes()
}

func stream(dict, body string) string {
	return fmt.Sprintf("<<%s/Length %d>>\nstream\n%s\nendstream", dict, len(body), body)
}

// widthsPDF has a first page 600 wide and four others: one half as wide with
// something of everything on it, one turned a quarter, one cropped, and one
// that is already right. Pages 1 and 2 share their resources.
func widthsPDF() []byte {
	draw := "/Pattern cs /P1 scn 50 50 100 100 re f BT /F1 24 Tf 50 300 Td (Hello) Tj ET"
	return rawPDF(
		"<</Type/Catalog/Pages 2 0 R/Outlines 14 0 R/AcroForm<</Fields[12 0 R]/DA(/F1 10 Tf 0 g)/DR<</Font<</F1 9 0 R>>>>>>>>",
		"<</Type/Pages/Count 5/Kids[3 0 R 4 0 R 5 0 R 6 0 R 7 0 R]/MediaBox[0 0 300 400]>>",
		"<</Type/Page/Parent 2 0 R/MediaBox[0 0 600 800]/Resources 10 0 R/Contents 8 0 R/Annots[11 0 R]>>",
		"<</Type/Page/Parent 2 0 R/Resources 10 0 R/Contents 8 0 R/Annots[12 0 R 13 0 R]>>",
		"<</Type/Page/Parent 2 0 R/MediaBox[0 0 200 300]/Rotate 90/Resources 10 0 R/Contents 8 0 R>>",
		"<</Type/Page/Parent 2 0 R/MediaBox[0 0 500 500]/CropBox[100 100 400 300]/Resources 10 0 R/Contents 8 0 R>>",
		"<</Type/Page/Parent 2 0 R/MediaBox[0 0 600.2 300]/Resources 10 0 R/Contents 8 0 R>>",
		stream("", draw),
		"<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>",
		"<</Font<</F1 9 0 R>>/Pattern<</P1 16 0 R>>>>",
		"<</Type/Annot/Subtype/Link/Rect[10 10 60 30]/Border[0 0 1]/Dest[4 0 R/XYZ 50 300 1.5]>>",
		"<</Type/Annot/Subtype/Widget/FT/Tx/T(name)/Rect[20 20 120 40]/P 4 0 R>>",
		"<</Type/Annot/Subtype/Ink/Rect[10 200 60 260]/InkList[[10 200 60 260]]/BS<</W 2>>/P 4 0 R>>",
		"<</Type/Outlines/First 15 0 R/Last 15 0 R/Count 1>>",
		"<</Title(There)/Parent 14 0 R/Dest[4 0 R/FitH 300]>>",
		"<</Type/Pattern/PatternType 2/Shading<</ShadingType 2/ColorSpace/DeviceRGB/Coords[50 50 150 50]/Function<</FunctionType 2/Domain[0 1]/C0[1 0 0]/C1[0 0 1]/N 1>>>>>>",
	)
}

func TestSameWidth(t *testing.T) {
	ctx := context.Background()
	in := widthsPDF()
	before := inspect(t, in)
	out, changed, err := SameWidth(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("want a change")
	}
	pages := inspect(t, out)
	if len(pages) != 5 {
		t.Fatalf("want 5 pages, got %d", len(pages))
	}
	for i, p := range pages {
		w, h, was := p.Width, p.Height, before[i]
		if p.Rotate != was.Rotate {
			t.Errorf("page %d: rotation went from %d to %d", i+1, was.Rotate, p.Rotate)
		}
		if math.Abs(w/h-was.Width/was.Height) > 0.001 {
			t.Errorf("page %d: stretched from %+v to %+v", i+1, was, p)
		}
		if p.Rotate%180 != 0 {
			w = h
		}
		if !near(w, 600) {
			t.Errorf("page %d: %v wide as seen, want 600", i+1, w)
		}
	}

	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(out), config())
	if err != nil {
		t.Fatal(err)
	}
	num := func(o types.Object) float64 {
		t.Helper()
		v, err := pctx.DereferenceNumber(o)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	array := func(o types.Object) types.Array {
		t.Helper()
		a, err := pctx.DereferenceArray(o)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	dict := func(o types.Object) types.Dict {
		t.Helper()
		d, err := pctx.DereferenceDict(o)
		if err != nil || d == nil {
			t.Fatalf("not a dictionary: %v, %v", o, err)
		}
		return d
	}
	want := func(what string, o types.Object, values ...float64) {
		t.Helper()
		a := array(o)
		if len(a) != len(values) {
			t.Fatalf("%s: got %v, want %v", what, a, values)
		}
		for i, v := range values {
			if math.Abs(num(a[i])-v) > 0.01 {
				t.Errorf("%s: got %v, want %v", what, a, values)
				return
			}
		}
	}
	page := func(nr int) types.Dict {
		t.Helper()
		d, _, _, err := pctx.PageDict(ctx, nr, false)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	pattern := func(nr int) types.Dict {
		return dict(dict(dict(page(nr)["Resources"])["Pattern"])["P1"])
	}

	first, second := page(1), page(2)
	link := dict(array(first["Annots"])[0])
	want("link on the page that stays", link["Rect"], 10, 10, 60, 30)
	want("where the link leads", array(link["Dest"])[2:], 100, 600, 1.5)
	want("bookmark", array(dict(dict(dict(must(pctx.Catalog()))["Outlines"])["First"])["Dest"])[2:], 600)

	annots := array(second["Annots"])
	field, ink := dict(annots[0]), dict(annots[1])
	want("form field", field["Rect"], 40, 40, 240, 80)
	da, err := pctx.DereferenceStringOrHexLiteral(field["DA"], model.V10, nil)
	if err != nil || !strings.HasPrefix(da, "/F1 20.000 Tf") {
		t.Errorf("form field text size: %q, %v", da, err)
	}
	want("ink", array(ink["InkList"])[0], 20, 400, 120, 520)
	if w := num(dict(ink["BS"])["W"]); w != 4 {
		t.Errorf("ink line width %v, want 4", w)
	}

	want("pattern on the scaled page", pattern(2)["Matrix"], 2, 0, 0, 2, 0, 0)
	if _, ok := pattern(1).Find("Matrix"); ok {
		t.Error("the pattern of the page that stays was scaled too")
	}
	want("crop box", page(4)["CropBox"], 200, 200, 800, 600)

	again, changed, err := SameWidth(ctx, out)
	if err != nil || changed || !bytes.Equal(again, out) {
		t.Errorf("a second time must change nothing: changed %v, %v", changed, err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestSameWidthAfterMerge(t *testing.T) {
	ctx := context.Background()
	joined, _, err := Open(ctx, [][]byte{makePDF(t, 1, "A4"), widthsPDF(), makePDF(t, 1, "A5")}, "", 300)
	if err != nil {
		t.Fatal(err)
	}
	// Turned and moved first, as arranging does.
	arranged, err := Organize(ctx, joined, []Ref{{Page: 7, Rotate: 90}, {Page: 3}, {Page: 1}, {Page: 4}})
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := SameWidth(ctx, arranged)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range inspect(t, out) {
		w := p.Width
		if p.Rotate%180 != 0 {
			w = p.Height
		}
		if !near(w, 595) {
			t.Errorf("page %d: %v wide as seen, want 595", i+1, w)
		}
	}
}

func TestCounts(t *testing.T) {
	got, err := Counts(context.Background(), [][]byte{makePDF(t, 2, "A4"), widthsPDF()}, "")
	if err != nil || len(got) != 2 || got[0] != 2 || got[1] != 5 {
		t.Fatalf("got %v, %v", got, err)
	}
}
