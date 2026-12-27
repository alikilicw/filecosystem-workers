package document

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// widthTolerance is how far apart two page widths may be, in points, and
// still count as the same: sizes converted from millimetres rarely agree to
// the last digit.
const widthTolerance = 0.5

// SameWidth scales every page to the first one's width as a reader sees it,
// rotation applied, keeping its proportions. Text stays text: the drawing is
// scaled, not redrawn, and what is placed over the page in its coordinates
// (links, form fields, comments, bookmarks to a spot on it) moves with it.
// Rotation is left as it is, so a page's upright preview still fits.
// changed is false, and out is pdf itself, when every page fits already.
func SameWidth(ctx context.Context, pdf []byte) (out []byte, changed bool, err error) {
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, false, fmt.Errorf("read PDF: %w", err)
	}
	s := scaler{pctx: pctx, seen: map[int]bool{}, byPage: map[int]float64{}}
	target := 0.0
	for nr := 1; nr <= pctx.PageCount; nr++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		page, ref, attrs, err := pctx.PageDict(ctx, nr, true)
		if err != nil {
			return nil, false, fmt.Errorf("page %d: %w", nr, err)
		}
		if ref == nil || attrs == nil || attrs.MediaBox == nil {
			return nil, false, fmt.Errorf("page %d has no media box", nr)
		}
		box := attrs.MediaBox
		if attrs.CropBox != nil {
			box = attrs.CropBox
		}
		width := box.Width()
		if normalizeAngle(attrs.Rotate)%180 != 0 {
			width = box.Height()
		}
		// A page may count in units larger than a point.
		unit := 1.0
		if u, err := pctx.DereferenceNumber(page["UserUnit"]); err == nil && u > 0 {
			unit = u
		}
		if !(width > 0) {
			return nil, false, fmt.Errorf("page %d has no width", nr)
		}
		if nr == 1 {
			target = width * unit
		}
		if math.Abs(width*unit-target) <= widthTolerance {
			continue
		}
		k := target / width
		if err := s.page(page, attrs, k); err != nil {
			return nil, false, fmt.Errorf("page %d: %w", nr, err)
		}
		s.byPage[ref.ObjectNumber.Value()] = k
	}
	if len(s.byPage) == 0 {
		return pdf, false, nil
	}
	s.destinations()
	if out, err = write(ctx, pctx); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

type scaler struct {
	pctx *model.Context
	// seen holds the annotations already scaled, by object number.
	seen map[int]bool
	// byPage is the factor of every scaled page, by its object number.
	byPage map[int]float64
}

// page scales one page about its origin, so a point (x, y) of it becomes
// (k*x, k*y) and every coordinate on it is simply multiplied.
func (s scaler) page(d types.Dict, attrs *model.InheritedPageAttrs, k float64) error {
	if err := s.patterns(d, k); err != nil {
		return fmt.Errorf("patterns: %w", err)
	}
	before := []byte("q " + scaleNum(k) + " 0 0 " + scaleNum(k) + " 0 0 cm\n")
	if err := wrapContents(s.pctx, d, before, []byte("\nQ\n")); err != nil {
		return err
	}
	// These two may be inherited, so they are set on the page itself.
	d.Update("MediaBox", scaledBox(attrs.MediaBox, k).Array())
	if attrs.CropBox != nil {
		d.Update("CropBox", scaledBox(attrs.CropBox, k).Array())
	}
	for _, key := range []string{"TrimBox", "BleedBox", "ArtBox"} {
		s.numbers(d, key, k)
	}
	d.Delete("UserUnit")
	return s.annotations(d, k)
}

func scaledBox(r *types.Rectangle, k float64) *types.Rectangle {
	return types.NewRectangle(r.LL.X*k, r.LL.Y*k, r.UR.X*k, r.UR.Y*k)
}

func scaleNum(f float64) string { return strconv.FormatFloat(f, 'f', 6, 64) }

// patterns gives the page scaled copies of the patterns its content uses. A
// pattern is laid out in the page's own coordinates whatever the content has
// scaled them to, so without this a gradient would stay where it was. They
// are copies because other pages, and forms, may use the same ones.
func (s scaler) patterns(page types.Dict, k float64) error {
	res, err := s.pctx.DereferenceDict(page["Resources"])
	if err != nil || res == nil {
		return err
	}
	old, err := s.pctx.DereferenceDict(res["Pattern"])
	if err != nil || len(old) == 0 {
		return err
	}
	fresh := types.Dict{}
	for name, o := range old {
		obj, err := s.pctx.Dereference(o)
		if err != nil {
			return err
		}
		switch p := obj.(type) {
		case types.Dict:
			p = p.Clone().(types.Dict)
			s.matrix(p, k)
			ref, err := s.pctx.IndRefForNewObject(p)
			if err != nil {
				return err
			}
			fresh[name] = *ref
		case types.StreamDict:
			p = p.Clone().(types.StreamDict)
			s.matrix(p.Dict, k)
			ref, err := s.pctx.IndRefForNewObject(p)
			if err != nil {
				return err
			}
			fresh[name] = *ref
		default:
			fresh[name] = o
		}
	}
	own := types.Dict{}
	for key, v := range res {
		own[key] = v
	}
	own["Pattern"] = fresh
	page.Update("Resources", own)
	return nil
}

// matrix multiplies a pattern's matrix by the page's scale.
func (s scaler) matrix(d types.Dict, k float64) {
	m := []float64{1, 0, 0, 1, 0, 0}
	if a, err := s.pctx.DereferenceArray(d["Matrix"]); err == nil && len(a) == 6 {
		for i := range a {
			if v, err := s.pctx.DereferenceNumber(a[i]); err == nil {
				m[i] = v
			}
		}
	}
	out := make(types.Array, 6)
	for i, v := range m {
		out[i] = types.Float(v * k)
	}
	d["Matrix"] = out
}

// numbers multiplies every number in d[key], an array or an array of arrays.
// Anything else in it is left alone.
func (s scaler) numbers(d types.Dict, key string, k float64) {
	if o, ok := d.Find(key); ok && o != nil {
		d[key] = s.scaled(o, k)
	}
}

func (s scaler) scaled(o types.Object, k float64) types.Object {
	obj, err := s.pctx.Dereference(o)
	if err != nil {
		return o
	}
	switch v := obj.(type) {
	case types.Integer:
		return types.Float(float64(v) * k)
	case types.Float:
		return types.Float(float64(v) * k)
	case types.Array:
		out := make(types.Array, len(v))
		for i := range v {
			out[i] = s.scaled(v[i], k)
		}
		return out
	}
	return o
}

// annotations scales what lies over the page. An appearance is stretched to
// its annotation's Rect by the reader, so scaling the Rect scales it too; the
// other entries are what the annotation is drawn from when it is edited.
func (s scaler) annotations(page types.Dict, k float64) error {
	annots, err := s.pctx.DereferenceArray(page["Annots"])
	if err != nil {
		return fmt.Errorf("annotations: %w", err)
	}
	for _, o := range annots {
		if ref, ok := o.(types.IndirectRef); ok {
			nr := ref.ObjectNumber.Value()
			if s.seen[nr] {
				continue
			}
			s.seen[nr] = true
		}
		a, err := s.pctx.DereferenceDict(o)
		if err != nil || a == nil {
			continue
		}
		for _, key := range []string{"Rect", "RD", "QuadPoints", "Vertices", "L", "CL", "InkList", "LL", "LLE", "LLO"} {
			s.numbers(a, key, k)
		}
		if bs, err := s.pctx.DereferenceDict(a["BS"]); err == nil && bs != nil {
			bs = bs.Clone().(types.Dict)
			s.numbers(bs, "W", k)
			s.numbers(bs, "D", k)
			a["BS"] = bs
		}
		s.numbers(a, "Border", k)
		s.textSize(a, k)
	}
	return nil
}

// textSize scales the font size a form field or text comment is typed in. A
// field may take it from its parent or from the form, which other pages
// share, so the scaled one is set on the annotation itself.
func (s scaler) textSize(a types.Dict, k float64) {
	subtype := a.NameEntry("Subtype")
	if subtype == nil || (*subtype != "Widget" && *subtype != "FreeText") {
		return
	}
	da, ok := s.defaultAppearance(a)
	if !ok {
		return
	}
	fields := strings.Fields(da)
	for i, op := range fields {
		if op != "Tf" || i < 1 {
			continue
		}
		size, err := strconv.ParseFloat(fields[i-1], 64)
		if err != nil || size == 0 { // 0: sized to fit the field
			return
		}
		fields[i-1] = strconv.FormatFloat(size*k, 'f', 3, 64)
		a["DA"] = types.NewHexLiteral([]byte(strings.Join(fields, " ")))
		return
	}
}

func (s scaler) defaultAppearance(a types.Dict) (string, bool) {
	text := func(d types.Dict) (string, bool) {
		o, ok := d.Find("DA")
		if !ok || o == nil {
			return "", false
		}
		v, err := s.pctx.DereferenceStringOrHexLiteral(o, model.V10, nil)
		return v, err == nil
	}
	// A parent chain is short; the bound is against one that loops.
	for d, i := a, 0; d != nil && i < 32; i++ {
		if v, ok := text(d); ok {
			return v, true
		}
		parent, err := s.pctx.DereferenceDict(d["Parent"])
		if err != nil {
			break
		}
		d = parent
	}
	root, err := s.pctx.Catalog()
	if err != nil {
		return "", false
	}
	form, err := s.pctx.DereferenceDict(root["AcroForm"])
	if err != nil || form == nil {
		return "", false
	}
	return text(form)
}

// destinations moves every link and bookmark that points to a spot on a
// scaled page. A destination is an array of the page, a type and coordinates,
// and it can sit in a link, a bookmark, an action or a table of names, so
// they are looked for in every object rather than in each of those places.
func (s scaler) destinations() {
	for _, e := range s.pctx.Table {
		if e != nil && !e.Free {
			s.walk(e.Object)
		}
	}
}

func (s scaler) walk(o types.Object) {
	switch v := o.(type) {
	case types.Dict:
		for _, sub := range v {
			s.walk(sub)
		}
	case types.StreamDict:
		s.walk(v.Dict)
	case *types.StreamDict:
		s.walk(v.Dict)
	case types.Array:
		if s.destination(v) {
			return
		}
		for _, sub := range v {
			s.walk(sub)
		}
	}
}

func (s scaler) destination(a types.Array) bool {
	if len(a) < 2 {
		return false
	}
	ref, ok := a[0].(types.IndirectRef)
	if !ok {
		return false
	}
	k, ok := s.byPage[ref.ObjectNumber.Value()]
	if !ok {
		return false
	}
	kind, ok := a[1].(types.Name)
	if !ok {
		return false
	}
	last := len(a)
	switch kind {
	case "XYZ":
		last = min(last, 4) // the fifth is the zoom, not a place
	case "FitH", "FitV", "FitBH", "FitBV", "FitR":
	default:
		return false
	}
	for i := 2; i < last; i++ {
		a[i] = s.scaled(a[i], k)
	}
	return true
}

// Counts is how many pages each of pdfs has. password opens those that are
// encrypted, as in Open.
func Counts(ctx context.Context, pdfs [][]byte, password string) ([]int, error) {
	conf := config()
	conf.UserPW, conf.OwnerPW = password, password
	out := make([]int, len(pdfs))
	for i, pdf := range pdfs {
		n, err := api.PageCount(ctx, bytes.NewReader(pdf), conf)
		if err != nil {
			return nil, fmt.Errorf("file %d: count pages: %w", i+1, err)
		}
		if n < 1 {
			return nil, errors.New("a file has no pages")
		}
		out[i] = n
	}
	return out, nil
}
