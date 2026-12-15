package document

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func TestPageSpaceCorners(t *testing.T) {
	// A 100x200 page at (10, 20). As seen, its top-left corner is the stored
	// corner the rotation brings to the top-left.
	cases := []struct {
		rotate int
		x, y   float64 // where the seen top-left corner is stored
		rx, ry float64 // and the seen bottom-right one
	}{
		{0, 10, 220, 110, 20},
		{90, 10, 20, 110, 220},
		{180, 110, 20, 10, 220},
		{270, 110, 220, 10, 20},
	}
	for _, c := range cases {
		p := pageSpace{llx: 10, lly: 20, w: 100, h: 200, rotate: c.rotate}
		if x, y := p.point(0, 0); !near(x, c.x) || !near(y, c.y) {
			t.Errorf("rotate %d: top-left at (%v, %v), want (%v, %v)", c.rotate, x, y, c.x, c.y)
		}
		if x, y := p.point(1, 1); !near(x, c.rx) || !near(y, c.ry) {
			t.Errorf("rotate %d: bottom-right at (%v, %v), want (%v, %v)", c.rotate, x, y, c.rx, c.ry)
		}
	}
}

func TestCrop(t *testing.T) {
	ctx := context.Background()
	in := makePDF(t, 3, "A4")
	// Page 2 turned a quarter: as seen it is 842 wide and 595 tall.
	turned, err := Organize(ctx, in, []Ref{{Page: 1}, {Page: 2, Rotate: 90}, {Page: 3}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := Crop(ctx, turned, Rect{X: 0.1, Y: 0.2, W: 0.5, H: 0.25}, []int{1, 2})
	if err != nil {
		t.Fatal(err)
	}
	pages, err := Inspect(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	// Width and Height are the stored page: on the turned page the seen
	// width (half of 842) is its height.
	want := []Page{{Width: 297.5, Height: 210.5}, {Width: 148.75, Height: 421, Rotate: 90}, {Width: 595, Height: 842}}
	for i, p := range pages {
		if !near(p.Width, want[i].Width) || !near(p.Height, want[i].Height) || p.Rotate != want[i].Rotate {
			t.Errorf("page %d: %+v, want %+v", i+1, p, want[i])
		}
	}
}

func TestCropRejects(t *testing.T) {
	ctx := context.Background()
	in := makePDF(t, 2, "A4")
	for _, r := range []Rect{{X: 0.6, W: 0.5, H: 0.5}, {W: 0, H: 0.5}, {X: -0.1, W: 0.5, H: 0.5}} {
		if _, err := Crop(ctx, in, r, nil); err == nil {
			t.Errorf("%+v: no error", r)
		}
	}
	if _, err := Crop(ctx, in, Rect{W: 0.5, H: 0.5}, []int{3}); err == nil {
		t.Error("page 3 of 2: no error")
	}
}

func signaturePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 40, 20))
	for x := 0; x < 40; x++ {
		img.Set(x, 10, color.NRGBA{0, 0, 128, 255})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// pageContent returns the decoded contents of page nr and its XObjects.
func pageContent(t *testing.T, pdf []byte, nr int) (string, types.Dict) {
	t.Helper()
	ctx := context.Background()
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		t.Fatal(err)
	}
	d, _, _, err := pctx.PageDict(ctx, nr, true)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := contentRefs(pctx, d)
	if err != nil {
		t.Fatal(err)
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
		all.WriteByte('\n')
	}
	res, err := pctx.DereferenceDict(d["Resources"])
	if err != nil {
		t.Fatal(err)
	}
	xobjs, err := pctx.DereferenceDict(res["XObject"])
	if err != nil {
		t.Fatal(err)
	}
	return all.String(), xobjs
}

func TestSign(t *testing.T) {
	ctx := context.Background()
	in := makePDF(t, 3, "A4")
	turned, err := Organize(ctx, in, []Ref{{Page: 1}, {Page: 2, Rotate: 90}, {Page: 3}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := Sign(ctx, turned, signaturePNG(t), []Placement{
		{Page: 1, Rect: Rect{X: 0.1, Y: 0.1, W: 0.2, H: 0.1}},
		{Page: 1, Rect: Rect{X: 0.5, Y: 0.5, W: 0.2, H: 0.1}},
		{Page: 2, Rect: Rect{X: 0, Y: 0, W: 0.5, H: 0.5}},
	})
	if err != nil {
		t.Fatal(err)
	}

	c1, x1 := pageContent(t, out, 1)
	if n := strings.Count(c1, "/FcSig0 Do"); n != 2 {
		t.Errorf("page 1 draws the signature %d times, want 2:\n%s", n, c1)
	}
	// A4 is 595x842: the first rect's seen bottom-left is (59.5, 842*0.8).
	if !strings.Contains(c1, "q 119.0000 0.0000 0.0000 84.2000 59.5000 673.6000 cm /FcSig0 Do Q") {
		t.Errorf("page 1 draws the signature elsewhere:\n%s", c1)
	}
	// The page's own drawing is closed off before the signature is drawn.
	if strings.Index(c1, "Q\nq 119") < 0 || !strings.HasPrefix(c1, "q\n") {
		t.Errorf("page 1 contents are not wrapped:\n%s", c1)
	}

	// Page 2 is shown turned clockwise: the seen top-left quarter is the
	// stored bottom-left one, and the image's x axis runs up the page.
	c2, x2 := pageContent(t, out, 2)
	if !strings.Contains(c2, "q 0.0000 421.0000 -297.5000 0.0000 297.5000 0.0000 cm /FcSig0 Do Q") {
		t.Errorf("page 2 draws the signature elsewhere:\n%s", c2)
	}
	if x1["FcSig0"] == nil || x1["FcSig0"].String() != x2["FcSig0"].String() {
		t.Errorf("pages do not share one image: %v, %v", x1["FcSig0"], x2["FcSig0"])
	}

	c3, _ := pageContent(t, out, 3)
	if strings.Contains(c3, "FcSig") {
		t.Errorf("page 3 has the signature:\n%s", c3)
	}
}

func TestPlaceImages(t *testing.T) {
	ctx := context.Background()
	in := makePDF(t, 2, "A4")
	other := signaturePNG(t)
	logo := image.NewNRGBA(image.Rect(0, 0, 10, 10))
	var b bytes.Buffer
	if err := png.Encode(&b, logo); err != nil {
		t.Fatal(err)
	}
	unused := []byte("never read: no placement uses it")
	out, err := PlaceImages(ctx, in, [][]byte{other, b.Bytes(), unused}, []Placement{
		{Page: 1, Rect: Rect{X: 0.1, Y: 0.1, W: 0.2, H: 0.1}, Image: 1},
		{Page: 1, Rect: Rect{X: 0.5, Y: 0.5, W: 0.2, H: 0.1}},
		{Page: 1, Rect: Rect{X: 0.2, Y: 0.2, W: 0.1, H: 0.1}, Image: 1},
		{Page: 2, Rect: Rect{X: 0, Y: 0, W: 0.5, H: 0.5}, Image: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	c1, x1 := pageContent(t, out, 1)
	// Image 1 is named first on the page, as it is drawn first, then image 0;
	// they keep the order they were placed in.
	if strings.Count(c1, "/FcSig0 Do") != 2 || strings.Count(c1, "/FcSig1 Do") != 1 {
		t.Errorf("page 1 draws the images wrongly:\n%s", c1)
	}
	if i, j := strings.Index(c1, "/FcSig0 Do"), strings.Index(c1, "/FcSig1 Do"); i > j {
		t.Errorf("page 1 draws the images out of order:\n%s", c1)
	}
	if x1["FcSig0"].String() == x1["FcSig1"].String() {
		t.Errorf("page 1 uses one image for both: %v", x1)
	}
	_, x2 := pageContent(t, out, 2)
	if x2["FcSig0"].String() != x1["FcSig0"].String() {
		t.Errorf("pages do not share image 1: %v, %v", x1["FcSig0"], x2["FcSig0"])
	}
	if _, err := PlaceImages(ctx, in, [][]byte{other}, []Placement{{Page: 1, Rect: Rect{W: 0.1, H: 0.1}, Image: 1}}); err == nil {
		t.Error("image 1 of 1: no error")
	}
}

func TestSignRejects(t *testing.T) {
	ctx := context.Background()
	in := makePDF(t, 1, "A4")
	sig := signaturePNG(t)
	if _, err := Sign(ctx, in, sig, nil); err == nil {
		t.Error("no placements: no error")
	}
	if _, err := Sign(ctx, in, sig, []Placement{{Page: 2, Rect: Rect{W: 0.1, H: 0.1}}}); err == nil {
		t.Error("page 2 of 1: no error")
	}
	if _, err := Sign(ctx, in, sig, []Placement{{Page: 1, Rect: Rect{X: 0.95, W: 0.1, H: 0.1}}}); err == nil {
		t.Error("off the page: no error")
	}
	if _, err := Sign(ctx, in, []byte("not an image"), []Placement{{Page: 1, Rect: Rect{W: 0.1, H: 0.1}}}); err == nil {
		t.Error("bad image: no error")
	}
}
