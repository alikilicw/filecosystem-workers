package pdfa

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func conf() *model.Configuration {
	c := model.NewStatelessConfiguration()
	c.ValidationMode = model.ValidationRelaxed
	c.Offline = true
	return c
}

// imagePDF is a one-page PDF of a small RGB image: DeviceRGB, no fonts.
func imagePDF(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{200, 20, 20, 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	imp, err := api.Import("formsize:A4, position:c", types.POINTS)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := api.ImportImages(context.Background(), nil, &out, []io.Reader{&buf}, imp, conf()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

var now = time.Date(2026, 11, 26, 12, 30, 0, 0, time.UTC)

func TestConvert(t *testing.T) {
	ctx := context.Background()
	out, err := Convert(ctx, imagePDF(t), now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(out, []byte("%PDF-1.7")) {
		t.Errorf("header %q", out[:8])
	}

	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(out), conf())
	if err != nil {
		t.Fatal(err)
	}
	root, err := pctx.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	intents, err := pctx.DereferenceArray(root["OutputIntents"])
	if err != nil || len(intents) != 1 {
		t.Fatalf("output intents %v, %v", intents, err)
	}
	intent, _ := pctx.DereferenceDict(intents[0])
	if s := intent.NameEntry("S"); s == nil || *s != "GTS_PDFA1" {
		t.Errorf("intent S %v", s)
	}
	profile, _, err := pctx.DereferenceStreamDict(intent["DestOutputProfile"])
	if err != nil || profile == nil {
		t.Fatalf("profile: %v", err)
	}
	if n, _ := profile.Dict["N"].(types.Integer); n != 3 {
		t.Errorf("profile N %v", n)
	}

	meta, _, err := pctx.DereferenceStreamDict(root["Metadata"])
	if err != nil || meta == nil {
		t.Fatalf("metadata: %v", err)
	}
	if meta.Dict["Filter"] != nil {
		t.Error("metadata stream must not be filtered")
	}
	xmp := string(meta.Raw)
	for _, want := range []string{"<pdfaid:part>2</pdfaid:part>", "<pdfaid:conformance>B</pdfaid:conformance>",
		"<xmp:ModifyDate>2026-11-26T12:30:00+00:00</xmp:ModifyDate>", "<pdf:Producer>"} {
		if !strings.Contains(xmp, want) {
			t.Errorf("XMP lacks %s", want)
		}
	}

	info, err := pctx.DereferenceDict(*pctx.Info)
	if err != nil {
		t.Fatal(err)
	}
	if got := info["ModDate"]; got != types.StringLiteral("D:20261126123000+00'00'") {
		t.Errorf("ModDate %v: pdfcpu stamped its own over it", got)
	}
	producer, _ := types.StringOrHexLiteral(info["Producer"])
	if producer == nil || !strings.Contains(xmp, "<pdf:Producer>"+*producer+"</pdf:Producer>") {
		t.Errorf("Producer %v does not match the XMP", producer)
	}
}

func TestConvertRefusesUnembeddedFonts(t *testing.T) {
	ctx := context.Background()
	pdf := imagePDF(t)
	wm, err := api.TextWatermark(ctx, "Draft", "font:Helvetica, points:24", true, false, types.POINTS, conf())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := api.AddWatermarks(ctx, bytes.NewReader(pdf), &out, nil, wm, conf()); err != nil {
		t.Fatal(err)
	}
	_, err = Convert(ctx, out.Bytes(), now)
	if !errors.Is(err, ErrFonts) || !strings.Contains(err.Error(), "Helvetica") {
		t.Fatalf("got %v, want ErrFonts naming Helvetica", err)
	}
}

func TestOps(t *testing.T) {
	for _, tc := range []struct {
		content   string
		rgb, cmyk bool
	}{
		{"1 0 0 rg 0 0 10 10 re f", true, false},
		{"0 0 0 1 K 0 0 m 10 10 l S", false, true},
		{"0.5 g (rg k) Tj % 1 0 0 rg\n", false, false},
		{"BI /W 2 /H 1 /CS /G /BPC 8 ID \x00 k \x01 EI Q", false, false},
		{"BI /W 1 /H 1 /CS /CMYK /BPC 8 ID \x00\x00\x00\x00 EI", false, true},
		{"/DeviceRGB cs 1 0 0 sc", true, false},
	} {
		c := &converter{}
		c.ops([]byte(tc.content))
		if c.rgb != tc.rgb || c.cmyk != tc.cmyk {
			t.Errorf("%q: rgb %v cmyk %v, want %v %v", tc.content, c.rgb, c.cmyk, tc.rgb, tc.cmyk)
		}
	}
}

func TestSRGBProfile(t *testing.T) {
	p := srgbProfile
	if int(uint32(p[0])<<24|uint32(p[1])<<16|uint32(p[2])<<8|uint32(p[3])) != len(p) {
		t.Error("size field does not match")
	}
	if string(p[12:16]) != "mntr" || string(p[16:20]) != "RGB " || string(p[20:24]) != "XYZ " || string(p[36:40]) != "acsp" {
		t.Errorf("header %q", p[12:40])
	}
	if len(p)%4 != 0 {
		t.Error("profile is not 4-byte aligned")
	}
}

func TestTextString(t *testing.T) {
	if got := textString("Report"); got != "Report" {
		t.Errorf("ASCII: %q", got)
	}
	got := textString("Rapor ğış")
	if !strings.HasPrefix(string(got), "\xfe\xff") && !strings.HasPrefix(string(got), `\376\377`) {
		t.Errorf("non-ASCII is not UTF-16: %q", got)
	}
}
