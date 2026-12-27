// Package pdfrender draws PDF pages with libvips, which renders PDFs through
// poppler: small WebP previews for the editor, and full-size JPEG or PNG
// images for export. libvips must already be started (the image
// processor does it once per process).
package pdfrender

import (
	"context"
	"fmt"
	"math"

	"github.com/alikilicw/filecosystem-workers/internal/processor/limits"
	"github.com/davidbyttow/govips/v2/vips"
)

const (
	// previewLongSide is the long side of a page preview in pixels. The
	// editor shows pages up to about 1130 CSS pixels long (its largest zoom),
	// and screens scaled to 125% or more need more pixels than that; the grid's
	// small tiles downscale the same image. About 75 KB a page as WebP for a
	// text document, more with pictures (and twice the bytes and time of 1000),
	// so a 300-page document is a few tens of megabytes of previews.
	previewLongSide = 1600
	previewQuality  = 72
	minDPI          = 8
	maxDPI          = 200
)

// Size is a page's size in PDF points, as it will be drawn.
type Size struct {
	Width  float64
	Height float64
}

// Previews renders the given pages (1-based) of pdf. sizes holds every
// page's size, indexed from page 1, and sets the resolution so that each
// preview comes out about the same size whatever the paper. The PDF should be
// upright: whether poppler honours /Rotate is not relied on.
func Previews(ctx context.Context, pdf []byte, pages []int, sizes []Size) ([][]byte, error) {
	out := make([][]byte, len(pages))
	for i, page := range pages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if page < 1 || page > len(sizes) {
			return nil, fmt.Errorf("page %d is outside 1..%d", page, len(sizes))
		}
		preview, err := render(pdf, page, dpiFor(sizes[page-1]))
		if err != nil {
			return nil, fmt.Errorf("render page %d: %w", page, err)
		}
		out[i] = preview
	}
	return out, nil
}

// dpiFor picks the resolution that draws a page's long side at about
// previewLongSide pixels. PDF points are 1/72 inch.
func dpiFor(s Size) int {
	long := math.Max(s.Width, s.Height)
	if long <= 0 {
		return 72
	}
	dpi := int(math.Round(72 * previewLongSide / long))
	return min(max(dpi, minDPI), maxDPI)
}

// Export draws one page (1-based) of an upright pdf as an image a reader
// would recognise: turned clockwise by rotate, at dpi, but with no side
// longer than maxSide pixels. format is "jpeg" or "png".
func Export(ctx context.Context, pdf []byte, page int, size Size, dpi, rotate int, format string, maxSide int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if long := math.Max(size.Width, size.Height); long > 0 && maxSide > 0 {
		dpi = min(dpi, int(math.Floor(float64(maxSide)*72/long)))
	}
	img, err := load(pdf, page, max(dpi, 1))
	if err != nil {
		return nil, fmt.Errorf("render page %d: %w", page, err)
	}
	defer img.Close()

	angle := map[int]vips.Angle{90: vips.Angle90, 180: vips.Angle180, 270: vips.Angle270}[((rotate%360)+360)%360]
	if angle != vips.Angle0 {
		if err := img.Rotate(angle); err != nil {
			return nil, fmt.Errorf("turn page %d: %w", page, err)
		}
	}

	switch format {
	case "jpeg":
		ep := vips.NewJpegExportParams()
		ep.Quality = 90
		ep.StripMetadata = true
		data, _, err := img.ExportJpeg(ep)
		return data, err
	case "png":
		ep := vips.NewPngExportParams()
		ep.StripMetadata = true
		data, _, err := img.ExportPng(ep)
		return data, err
	}
	return nil, fmt.Errorf("cannot export pages as %q", format)
}

// PageImage prepares an uploaded image to become a PDF page: its first
// frame, turned upright by its EXIF orientation, in sRGB, with no side
// longer than maxSide, as a JPEG, or as a PNG when it has transparency. A
// JPEG that needs none of that is returned as it is. width and height are
// the result's pixels.
func PageImage(ctx context.Context, data []byte, mime string, maxSide int) (out []byte, width, height int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	img, err := vips.LoadImageFromBuffer(data, vips.NewImportParams())
	if err != nil {
		return nil, 0, 0, fmt.Errorf("read image: %w", err)
	}
	defer img.Close()
	if err := limits.Pixels(img.Width(), img.Height()); err != nil {
		return nil, 0, 0, err
	}
	if err := onePage(img); err != nil {
		return nil, 0, 0, err
	}

	srgb := img.Interpretation() == vips.InterpretationSRGB || img.Interpretation() == vips.InterpretationBW
	fits := max(img.Width(), img.Height()) <= maxSide
	if mime == "image/jpeg" && img.Orientation() <= 1 && srgb && fits {
		return data, img.Width(), img.Height(), nil
	}

	if err := img.AutoRotate(); err != nil {
		return nil, 0, 0, fmt.Errorf("orient image: %w", err)
	}
	if !srgb {
		if err := img.ToColorSpace(vips.InterpretationSRGB); err != nil {
			return nil, 0, 0, fmt.Errorf("convert to sRGB: %w", err)
		}
	}
	if long := max(img.Width(), img.Height()); long > maxSide {
		if err := img.Resize(float64(maxSide)/float64(long), vips.KernelLanczos3); err != nil {
			return nil, 0, 0, fmt.Errorf("shrink image: %w", err)
		}
	}
	if img.HasAlpha() {
		ep := vips.NewPngExportParams()
		ep.StripMetadata = true
		out, _, err = img.ExportPng(ep)
	} else {
		ep := vips.NewJpegExportParams()
		ep.Quality = 92
		ep.StripMetadata = true
		out, _, err = img.ExportJpeg(ep)
	}
	if err != nil {
		return nil, 0, 0, fmt.Errorf("encode image: %w", err)
	}
	return out, img.Width(), img.Height(), nil
}

// load draws one page on white: a page with no background of its own is
// transparent, and a page is paper.
func load(pdf []byte, page, dpi int) (*vips.ImageRef, error) {
	params := vips.NewImportParams()
	params.Page.Set(page - 1)
	params.Density.Set(dpi)
	img, err := vips.LoadImageFromBuffer(pdf, params)
	if err != nil {
		return nil, err
	}
	// The dpi is kept to a sane image for any real page, but it cannot go
	// low enough for a page that claims to be kilometres wide.
	if err := limits.Pixels(img.Width(), img.Height()); err != nil {
		img.Close()
		return nil, err
	}
	if err := onePage(img); err != nil {
		img.Close()
		return nil, err
	}
	if img.HasAlpha() {
		if err := img.Flatten(&vips.Color{R: 255, G: 255, B: 255}); err != nil {
			img.Close()
			return nil, fmt.Errorf("flatten: %w", err)
		}
	}
	return img, nil
}

// onePage marks an image as the single page it is. A page loaded from a PDF
// (or the first frame of an animation) still carries the file's page count,
// and govips treats an image with several pages as a strip of frames: a
// quarter turn would then shuffle it instead of turning it.
func onePage(img *vips.ImageRef) error {
	if img.Pages() <= 1 {
		return nil
	}
	if err := img.SetPages(1); err != nil {
		return fmt.Errorf("set page count: %w", err)
	}
	return nil
}

func render(pdf []byte, page, dpi int) ([]byte, error) {
	img, err := load(pdf, page, dpi)
	if err != nil {
		return nil, err
	}
	defer img.Close()

	ep := vips.NewWebpExportParams()
	ep.Quality = previewQuality
	ep.StripMetadata = true
	data, _, err := img.ExportWebp(ep)
	if err != nil {
		return nil, fmt.Errorf("encode preview: %w", err)
	}
	return data, nil
}
