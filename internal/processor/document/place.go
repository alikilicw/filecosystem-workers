package document

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"strconv"

	"github.com/alikilicw/filecosystem-workers/internal/processor/limits"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Rect is an area of a page as a reader sees it, the page's rotation
// applied: X and Y are its top-left corner and W and H its size, each a
// fraction of the page's visible width or height, so X 0 is the left edge
// and Y 0 the top. A client draws these on the preview without knowing
// anything about PDF coordinates.
type Rect struct {
	X, Y, W, H float64
}

func (r Rect) valid() bool {
	return r.W > 0 && r.H > 0 && r.X >= 0 && r.Y >= 0 && r.X+r.W <= 1+1e-9 && r.Y+r.H <= 1+1e-9
}

// Placement puts an image onto one page (1-based) at Rect. Image is which of
// the images given to PlaceImages it is (0-based).
type Placement struct {
	Page  int
	Rect  Rect
	Image int
}

// pageSpace maps a point given as fractions of the page as seen (u right,
// v down, from the top-left) to the page's own user space. The page is shown
// turned clockwise by rotate, so seen and stored axes swap at 90 and 270.
type pageSpace struct {
	llx, lly, w, h float64
	rotate         int
}

func spaceOf(b model.PageBoundaries, rotate int) (pageSpace, error) {
	box := b.CropBox()
	if box == nil {
		return pageSpace{}, errors.New("page has no media box")
	}
	return pageSpace{box.LL.X, box.LL.Y, box.Width(), box.Height(), normalizeAngle(rotate)}, nil
}

func (p pageSpace) point(u, v float64) (x, y float64) {
	// (s, t): fractions of the stored page from its bottom-left corner.
	var s, t float64
	switch p.rotate {
	case 90:
		s, t = v, u
	case 180:
		s, t = 1-u, v
	case 270:
		s, t = 1-v, 1-u
	default:
		s, t = u, 1-v
	}
	return p.llx + s*p.w, p.lly + t*p.h
}

// Crop shows only rect of each page in pages (1-based, all when empty) by
// setting its crop box. What is outside stays in the file: a reader no
// longer shows it, but the content is still there to be extracted.
func Crop(ctx context.Context, pdf []byte, rect Rect, pages []int) ([]byte, error) {
	if !rect.valid() {
		return nil, errors.New("crop area is outside the page")
	}
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	bounds, err := pctx.PageBoundaries(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read page sizes: %w", err)
	}
	if len(pages) == 0 {
		pages = make([]int, len(bounds))
		for i := range pages {
			pages[i] = i + 1
		}
	}
	for _, nr := range pages {
		if nr < 1 || nr > len(bounds) {
			return nil, fmt.Errorf("page %d does not exist", nr)
		}
		d, _, _, err := pctx.PageDict(ctx, nr, false)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		space, err := spaceOf(bounds[nr-1], bounds[nr-1].Rot)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		x0, y0 := space.point(rect.X, rect.Y)
		x1, y1 := space.point(rect.X+rect.W, rect.Y+rect.H)
		box := types.NewRectangle(min(x0, x1), min(y0, y1), max(x0, x1), max(y0, y1))
		d.Update("CropBox", box.Array())
		// Boxes that must lie within the crop box would now stick out of it.
		for _, k := range []string{"TrimBox", "BleedBox", "ArtBox"} {
			d.Delete(k)
		}
	}
	return write(ctx, pctx)
}

// Sign draws image (a PNG or JPEG; a PNG keeps its transparency) onto pages,
// once per placement; see PlaceImages.
func Sign(ctx context.Context, pdf, image []byte, places []Placement) ([]byte, error) {
	if len(places) == 0 {
		return nil, errors.New("place the signature on at least one page")
	}
	return PlaceImages(ctx, pdf, [][]byte{image}, places)
}

// PlaceImages draws images (each a PNG or JPEG; a PNG keeps its transparency)
// onto pages,
// once per placement, upright as the reader sees the page and stretched to
// the placement's rect. Placements are drawn in order, so a later one on the
// same page lies over an earlier one. Each image is stored once, however many
// times it is drawn; one no placement uses is not stored at all.
func PlaceImages(ctx context.Context, pdf []byte, images [][]byte, places []Placement) ([]byte, error) {
	if len(places) == 0 {
		return nil, errors.New("place the image on at least one page")
	}
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	bounds, err := pctx.PageBoundaries(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read page sizes: %w", err)
	}
	refs := make([]*types.IndirectRef, len(images))
	byPage := make(map[int][]Placement)
	var order []int
	for _, p := range places {
		if p.Page < 1 || p.Page > len(bounds) {
			return nil, fmt.Errorf("page %d does not exist", p.Page)
		}
		if !p.Rect.valid() {
			return nil, fmt.Errorf("page %d: the image is outside the page", p.Page)
		}
		if p.Image < 0 || p.Image >= len(images) {
			return nil, fmt.Errorf("page %d: there is no image %d", p.Page, p.Image)
		}
		if refs[p.Image] == nil {
			// pdfcpu decodes the whole image into memory, so its size is
			// read off the header first.
			head, _, err := image.DecodeConfig(bytes.NewReader(images[p.Image]))
			if err != nil {
				return nil, fmt.Errorf("%w: image %d: %w", ErrBadImage, p.Image+1, err)
			}
			if err := limits.Pixels(head.Width, head.Height); err != nil {
				return nil, fmt.Errorf("image %d: %w", p.Image+1, err)
			}
			ref, _, _, err := model.CreateImageResource(pctx.XRefTable, bytes.NewReader(images[p.Image]))
			if err != nil {
				return nil, fmt.Errorf("%w: image %d: %w", ErrBadImage, p.Image+1, err)
			}
			refs[p.Image] = ref
		}
		if _, ok := byPage[p.Page]; !ok {
			order = append(order, p.Page)
		}
		byPage[p.Page] = append(byPage[p.Page], p)
	}

	for _, nr := range order {
		d, _, _, err := pctx.PageDict(ctx, nr, true)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		space, err := spaceOf(bounds[nr-1], bounds[nr-1].Rot)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		// Each image this page uses gets a name in its resources, once.
		names := make(map[int]string)
		var draw bytes.Buffer
		draw.WriteString("\nQ\n")
		for _, p := range byPage[nr] {
			name, ok := names[p.Image]
			if !ok {
				if name, err = addXObject(pctx, d, *refs[p.Image]); err != nil {
					return nil, fmt.Errorf("page %d: %w", nr, err)
				}
				names[p.Image] = name
			}
			r := p.Rect
			// The image's unit square: (0,0) goes to the rect's bottom-left as
			// seen, (1,0) to its bottom-right and (0,1) to its top-left.
			ox, oy := space.point(r.X, r.Y+r.H)
			ax, ay := space.point(r.X+r.W, r.Y+r.H)
			bx, by := space.point(r.X, r.Y)
			fmt.Fprintf(&draw, "q %s %s %s %s %s %s cm /%s Do Q\n",
				num(ax-ox), num(ay-oy), num(bx-ox), num(by-oy), num(ox), num(oy), name)
		}
		// The page's own drawing is wrapped in q ... Q, so whatever state it
		// leaves behind (a scaled or moved coordinate system, a clip) does
		// not move the signature.
		if err := wrapContents(pctx, d, []byte("q\n"), draw.Bytes()); err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
	}
	return write(ctx, pctx)
}

// ErrBadImage means the signature image could not be read.
var ErrBadImage = errors.New("the image could not be read")

func num(f float64) string {
	return strconv.FormatFloat(f, 'f', 4, 64)
}

// addXObject names img in the page's XObject resources and returns the name.
// The page dictionary was fetched with its inherited resources consolidated
// into it, so the resources found here are the page's to extend. They may be
// shared with other pages; one more entry does those pages no harm.
func addXObject(pctx *model.Context, page types.Dict, img types.IndirectRef) (string, error) {
	res, err := ownDict(pctx, page, "Resources")
	if err != nil {
		return "", fmt.Errorf("resources: %w", err)
	}
	xobjs, err := ownDict(pctx, res, "XObject")
	if err != nil {
		return "", fmt.Errorf("xobjects: %w", err)
	}
	for i := 0; ; i++ {
		name := "FcSig" + strconv.Itoa(i)
		if _, taken := xobjs.Find(name); !taken {
			xobjs.Insert(name, img)
			return name, nil
		}
	}
}

// ownDict returns d[key] as a dictionary that edits land in, creating it
// when missing. One held by reference is edited in place, in its object.
func ownDict(pctx *model.Context, d types.Dict, key string) (types.Dict, error) {
	v, found := d.Find(key)
	if !found || v == nil {
		fresh := types.Dict{}
		d.Insert(key, fresh)
		return fresh, nil
	}
	obj, err := pctx.Dereference(v)
	if err != nil {
		return nil, err
	}
	sub, ok := obj.(types.Dict)
	if !ok {
		return nil, fmt.Errorf("%s is %T, not a dictionary", key, obj)
	}
	return sub, nil
}

// contentRefs returns the streams a page's Contents is made of, in order:
// Contents is a stream, an array of them, or a reference to such an array.
func contentRefs(pctx *model.Context, page types.Dict) (types.Array, error) {
	contents, found := page.Find("Contents")
	if !found || contents == nil {
		return nil, nil
	}
	switch v := contents.(type) {
	case types.Array:
		return v, nil
	case types.IndirectRef:
		obj, err := pctx.Dereference(v)
		if err != nil {
			return nil, fmt.Errorf("contents: %w", err)
		}
		if a, ok := obj.(types.Array); ok {
			return a, nil
		}
		return types.Array{v}, nil
	default:
		return nil, fmt.Errorf("contents: unexpected %T", contents)
	}
}

// newStream adds a content stream holding b and returns its reference.
func newStream(pctx *model.Context, b []byte) (*types.IndirectRef, error) {
	sd, err := pctx.NewStreamDictForBuf(b)
	if err != nil {
		return nil, err
	}
	if err := sd.Encode(); err != nil {
		return nil, err
	}
	return pctx.IndRefForNewObject(*sd)
}

// wrapContents gives the page new streams of its own before and after its
// existing ones (either may be nil). The page's streams themselves are left
// as they are, since other pages may share them.
func wrapContents(pctx *model.Context, page types.Dict, before, after []byte) error {
	rest, err := contentRefs(pctx, page)
	if err != nil {
		return err
	}
	out := make(types.Array, 0, len(rest)+2)
	if before != nil {
		ref, err := newStream(pctx, before)
		if err != nil {
			return err
		}
		out = append(out, *ref)
	}
	out = append(out, rest...)
	if after != nil {
		ref, err := newStream(pctx, after)
		if err != nil {
			return err
		}
		out = append(out, *ref)
	}
	page.Update("Contents", out)
	return nil
}
