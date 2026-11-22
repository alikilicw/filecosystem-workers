// Package pdfcompress makes PDFs smaller. pdfcpu does the structural part:
// it drops unused objects, shares repeated fonts and images, deflates streams
// that were stored raw and packs objects into object streams. Most of the
// size of a large PDF is usually its images, though, and those are decoded
// and written again with libvips: no larger than the page needs at the
// level's resolution, as JPEG at the level's quality. An image is replaced
// only when the new one is clearly smaller, and an image whose colours or
// transparency could come out wrong is left alone. libvips must already be
// started (the image processor does it once per process).
package pdfcompress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/filter"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Level is how hard images are worked on.
type Level struct {
	// DPI is the resolution an image may keep if it filled the largest page.
	DPI int
	// Quality is the JPEG quality images are written at.
	Quality int
}

// Levels by the names a compress step uses.
var Levels = map[string]Level{
	"light":       {DPI: 220, Quality: 82},
	"recommended": {DPI: 150, Quality: 70},
	"strong":      {DPI: 100, Quality: 50},
}

const (
	// minImageBytes is the smallest encoded image worth decoding: below it
	// the saving cannot be worth a generation of JPEG loss.
	minImageBytes = 16 << 10
	// minGain is how much smaller a new image must be to replace the old
	// one, as a fraction of the old size.
	minGain = 0.10
	// minSide keeps a downscaled image at least this many pixels on its
	// long side, whatever the page size.
	minSide = 256
	// maxPixels bounds the images decoded: a larger one is left as it is.
	maxPixels = 80_000_000
)

// Result is what Compress made.
type Result struct {
	PDF []byte
	// Images is how many images were re-encoded.
	Images int
	// Changed is false when nothing came out smaller and PDF is the input.
	Changed bool
}

// Compress returns a smaller copy of pdf, or pdf itself when it cannot be
// made smaller. pdf must not be encrypted.
func Compress(ctx context.Context, pdf []byte, level Level) (Result, error) {
	if level.DPI <= 0 || level.Quality <= 0 || level.Quality > 100 {
		return Result{}, fmt.Errorf("bad level %+v", level)
	}
	conf := model.NewStatelessConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	conf.Offline = true
	conf.OptimizeDuplicateContentStreams = true
	conf.WriteObjectStream = true
	conf.WriteXRefStream = true

	pctx, err := api.ReadValidateAndOptimize(ctx, bytes.NewReader(pdf), conf, nil)
	if err != nil {
		return Result{}, fmt.Errorf("read PDF: %w", err)
	}

	limit, err := sideLimit(ctx, pctx, level.DPI)
	if err != nil {
		return Result{}, err
	}
	masks := maskObjects(pctx.XRefTable)

	images := 0
	for objNr, entry := range pctx.XRefTable.Table {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if entry == nil || entry.Free || entry.Object == nil {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok {
			continue
		}
		if isImage(sd) && !masks[objNr] {
			if next, ok := recode(pctx.XRefTable, sd, limit, level.Quality); ok {
				entry.Object = next
				images++
				continue
			}
		}
		if next, ok := deflate(sd); ok {
			entry.Object = next
		}
	}

	var out bytes.Buffer
	if err := api.WriteContext(ctx, pctx, &out); err != nil {
		return Result{}, fmt.Errorf("write PDF: %w", err)
	}
	if out.Len() >= len(pdf) {
		return Result{PDF: pdf}, nil
	}
	return Result{PDF: out.Bytes(), Images: images, Changed: true}, nil
}

// sideLimit is the longest side, in pixels, an image needs to fill the
// largest page of the document at dpi. Where an image actually sits is in
// the content streams; no image needs more than a whole page, though.
func sideLimit(ctx context.Context, pctx *model.Context, dpi int) (int, error) {
	bounds, err := pctx.PageBoundaries(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("read page sizes: %w", err)
	}
	longest := 0.0
	for _, b := range bounds {
		box := b.MediaBox()
		if box == nil {
			continue
		}
		d := box.Dimensions()
		longest = max(longest, d.Width, d.Height)
	}
	if longest == 0 {
		return 0, errors.New("the document has no page sizes")
	}
	return max(minSide, int(math.Ceil(longest/72*float64(dpi)))), nil
}

// maskObjects are the images other images use as their transparency. They
// are kept as they are: a mask must keep its exact edges.
func maskObjects(xt *model.XRefTable) map[int]bool {
	masks := map[int]bool{}
	for _, entry := range xt.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !isImage(sd) {
			continue
		}
		for _, key := range []string{"SMask", "Mask"} {
			if ref := sd.IndirectRefEntry(key); ref != nil {
				masks[ref.ObjectNumber.Value()] = true
			}
		}
	}
	return masks
}

func isImage(sd types.StreamDict) bool {
	st := sd.Subtype()
	return st != nil && *st == "Image"
}

// recode writes an image again as a smaller JPEG. ok is false when the image
// is one to leave alone or nothing smaller came out.
func recode(xt *model.XRefTable, sd types.StreamDict, limit, quality int) (types.StreamDict, bool) {
	if len(sd.Raw) < minImageBytes {
		return sd, false
	}
	// Stencil masks, inverted or remapped samples, colour-key masks and
	// masks with a matte colour all depend on exact sample values.
	if b := sd.BooleanEntry("ImageMask"); b != nil && *b {
		return sd, false
	}
	if _, found := sd.Find("Decode"); found {
		return sd, false
	}
	if mask, found := sd.Find("Mask"); found {
		if _, isArray := mask.(types.Array); isArray {
			return sd, false
		}
	}
	if smask, found := sd.Find("SMask"); found {
		if d, _, err := xt.DereferenceStreamDict(smask); err != nil || d == nil {
			return sd, false
		} else if _, matte := d.Find("Matte"); matte {
			return sd, false
		}
	}

	bpc, _, err := xt.DereferenceIntegerEntry(sd.Dict, "BitsPerComponent")
	if err != nil || bpc == nil || *bpc != 8 {
		return sd, false
	}
	width, _, err := xt.DereferenceIntegerEntry(sd.Dict, "Width")
	if err != nil || width == nil {
		return sd, false
	}
	height, _, err := xt.DereferenceIntegerEntry(sd.Dict, "Height")
	if err != nil || height == nil {
		return sd, false
	}
	w, h := int(*width), int(*height)
	if w < 1 || h < 1 || w*h > maxPixels {
		return sd, false
	}
	bands := colorBands(xt, sd.Dict)
	if bands == 0 {
		return sd, false
	}

	img, ok := load(sd, w, h, bands)
	if !ok {
		return sd, false
	}
	defer img.Close()
	if img.Bands() != bands || img.Width() != w || img.Height() != h {
		return sd, false
	}

	if long := max(w, h); long > limit {
		if err := img.Resize(float64(limit)/float64(long), vips.KernelLanczos3); err != nil {
			return sd, false
		}
	}
	params := vips.NewJpegExportParams()
	params.Quality = quality
	params.StripMetadata = true
	params.Interlace = false
	params.OptimizeCoding = true
	jpeg, _, err := img.ExportJpeg(params)
	if err != nil || float64(len(jpeg)) > float64(len(sd.Raw))*(1-minGain) {
		return sd, false
	}

	next := types.StreamDict{Dict: sd.Dict.Clone().(types.Dict)}
	for _, key := range []string{"Filter", "DecodeParms", "Length", "DL"} {
		next.Delete(key)
	}
	next.Update("Width", types.Integer(img.Width()))
	next.Update("Height", types.Integer(img.Height()))
	next.Update("BitsPerComponent", types.Integer(8))
	next.InsertName("Filter", filter.DCT)
	next.Content = jpeg
	// Without a filter pipeline Encode stores Content as the raw stream,
	// which is what a JPEG in a PDF is.
	if err := next.Encode(); err != nil {
		return sd, false
	}
	next.FilterPipeline = []types.PDFFilter{{Name: filter.DCT}}
	return next, true
}

// colorBands is how many bands the image's colour space has, or 0 for a
// colour space a JPEG cannot hold as it is: CMYK (Adobe JPEGs store it
// inverted), indexed, separations, Lab and anything unusual.
func colorBands(xt *model.XRefTable, d types.Dict) int {
	obj, found := d.Find("ColorSpace")
	if !found {
		return 0
	}
	obj, err := xt.Dereference(obj)
	if err != nil {
		return 0
	}
	switch cs := obj.(type) {
	case types.Name:
		switch cs {
		case "DeviceRGB", "CalRGB":
			return 3
		case "DeviceGray", "CalGray":
			return 1
		}
	case types.Array:
		if len(cs) != 2 {
			return 0
		}
		if name, ok := cs[0].(types.Name); !ok || name != "ICCBased" {
			return 0
		}
		profile, _, err := xt.DereferenceStreamDict(cs[1])
		if err != nil || profile == nil {
			return 0
		}
		n, _, err := xt.DereferenceIntegerEntry(profile.Dict, "N")
		if err != nil || n == nil {
			return 0
		}
		if *n == 1 || *n == 3 {
			return int(*n)
		}
	}
	return 0
}

// load decodes the image's samples into libvips: a JPEG as it is, deflated
// samples by way of an uncompressed PNG. Any other encoding is left alone.
func load(sd types.StreamDict, w, h, bands int) (*vips.ImageRef, bool) {
	filters := sd.FilterPipeline
	if len(filters) != 1 {
		return nil, false
	}
	switch filters[0].Name {
	case filter.DCT:
		if filters[0].DecodeParms != nil {
			return nil, false
		}
		img, err := vips.NewImageFromBuffer(sd.Raw)
		if err != nil {
			return nil, false
		}
		return img, true

	case filter.Flate:
		if err := sd.Decode(); err != nil || len(sd.Content) < w*h*bands {
			return nil, false
		}
		var pic image.Image
		if bands == 1 {
			pic = &image.Gray{Pix: sd.Content[:w*h], Stride: w, Rect: image.Rect(0, 0, w, h)}
		} else {
			rgba := image.NewRGBA(image.Rect(0, 0, w, h))
			for i, j := 0, 0; i < w*h*3; i, j = i+3, j+4 {
				rgba.Pix[j], rgba.Pix[j+1], rgba.Pix[j+2], rgba.Pix[j+3] = sd.Content[i], sd.Content[i+1], sd.Content[i+2], 0xff
			}
			pic = rgba
		}
		var buf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.NoCompression}
		if err := enc.Encode(&buf, pic); err != nil {
			return nil, false
		}
		img, err := vips.NewImageFromBuffer(buf.Bytes())
		if err != nil {
			return nil, false
		}
		return img, true
	}
	return nil, false
}

// deflate compresses a stream stored without any filter. Metadata streams
// stay readable as plain XML, as archival readers expect them to be.
func deflate(sd types.StreamDict) (types.StreamDict, bool) {
	if len(sd.FilterPipeline) > 0 || len(sd.Raw) < 64 {
		return sd, false
	}
	if _, found := sd.Find("Filter"); found {
		return sd, false
	}
	if t := sd.Type(); t != nil && (*t == "Metadata" || *t == "XRef") {
		return sd, false
	}
	raw := sd.Raw
	next := sd
	next.Dict = sd.Dict.Clone().(types.Dict)
	next.Content = raw
	next.FilterPipeline = []types.PDFFilter{{Name: filter.Flate}}
	next.InsertName("Filter", filter.Flate)
	if err := next.Encode(); err != nil || len(next.Raw) >= len(raw) {
		return sd, false
	}
	return next, true
}
