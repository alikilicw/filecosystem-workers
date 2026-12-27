// Package document edits PDFs with pdfcpu: joining, reordering, dropping and
// rotating pages, cutting a document apart, putting images on pages and
// encrypting. It never draws a page; previews are rendered by libvips in
// the pdfrender package. Everything here is pure Go, so it builds and tests
// without cgo.
package document

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

var (
	// ErrEncrypted means a PDF needs a password to be opened. One that only
	// restricts printing or copying opens without one and is not reported.
	ErrEncrypted = errors.New("the PDF is password protected")
	// ErrWrongPassword means a password was given and does not open the PDF.
	ErrWrongPassword = errors.New("the password does not open the PDF")
	// ErrTooManyPages means a document would grow past the page limit.
	ErrTooManyPages = errors.New("the document has too many pages")
)

// Page is one page as pdfcpu sees it: its visible area (the crop box) in PDF
// points before rotation, and the rotation a viewer applies to it.
type Page struct {
	Width  float64
	Height float64
	Rotate int
}

// config is the pdfcpu configuration every operation uses. It is stateless
// (pdfcpu never reads or writes a config directory, which a container may not
// have), relaxed about the small spec violations real-world PDFs are full of,
// and offline.
func config() *model.Configuration {
	conf := model.NewStatelessConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	conf.Offline = true
	return conf
}

// Open turns the uploads a document is made from into one PDF. A single
// upload that needs no work comes back as is, with changed false, so the
// original bytes are what the user downloads until they edit something.
// Several uploads are joined in order. A PDF that is encrypted but opens
// without a password has its encryption removed. One that needs a password
// is opened with password and has its encryption removed too, which is what
// unlocking is; without a password it fails with ErrEncrypted, and with one
// that does not fit, with ErrWrongPassword.
func Open(ctx context.Context, inputs [][]byte, password string, maxPages int) (pdf []byte, changed bool, err error) {
	if len(inputs) == 0 {
		return nil, false, errors.New("no input")
	}
	plains := make([][]byte, len(inputs))
	readers := make([]io.ReadSeeker, len(inputs))
	for i, in := range inputs {
		p, decrypted, err := plain(ctx, in, password)
		if err != nil {
			if len(inputs) > 1 {
				return nil, false, fmt.Errorf("file %d: %w", i+1, err)
			}
			return nil, false, err
		}
		changed = changed || decrypted
		plains[i] = p
		readers[i] = bytes.NewReader(p)
	}

	if len(readers) == 1 {
		pdf = plains[0]
	} else {
		var out bytes.Buffer
		if err := api.MergeRaw(ctx, readers, &out, false, config()); err != nil {
			return nil, false, fmt.Errorf("join files: %w", err)
		}
		pdf, changed = out.Bytes(), true
	}

	n, err := api.PageCount(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, false, fmt.Errorf("count pages: %w", err)
	}
	if n > maxPages {
		return nil, false, fmt.Errorf("%w: %d pages, at most %d", ErrTooManyPages, n, maxPages)
	}
	return pdf, changed, nil
}

// plain reads one upload and returns it unencrypted. decrypted reports
// whether it had to be rewritten. The password is tried as both the user
// and the owner password: a reader cannot tell which one they were given.
func plain(ctx context.Context, in []byte, password string) (out []byte, decrypted bool, err error) {
	conf := config()
	conf.UserPW, conf.OwnerPW = password, password
	wrong := func() error {
		if password == "" {
			return ErrEncrypted
		}
		return ErrWrongPassword
	}

	pctx, err := api.ReadContext(ctx, bytes.NewReader(in), conf)
	if err != nil {
		if errors.Is(err, pdfcpu.ErrWrongPassword) {
			return nil, false, wrong()
		}
		return nil, false, fmt.Errorf("read PDF: %w", err)
	}
	if pctx.Encrypt == nil {
		return in, false, nil
	}
	var buf bytes.Buffer
	if err := api.Decrypt(ctx, bytes.NewReader(in), &buf, conf); err != nil {
		if errors.Is(err, pdfcpu.ErrWrongPassword) {
			return nil, false, wrong()
		}
		return nil, false, fmt.Errorf("remove encryption: %w", err)
	}
	return buf.Bytes(), true, nil
}

// Rewrite writes pdf out again from what pdfcpu reads of it: a fresh
// cross-reference table and trailer, without encryption. pdfcpu recovers a
// file cut off before its table by scanning it for objects, which qpdf does
// not when the trailer is gone too, so it is the repair of last resort.
func Rewrite(ctx context.Context, pdf []byte, password string) ([]byte, error) {
	in, _, err := plain(ctx, pdf, password)
	if err != nil {
		return nil, err
	}
	pctx, err := api.ReadValidateAndOptimize(ctx, bytes.NewReader(in), config(), nil)
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	return write(ctx, pctx)
}

// ImagePage makes a one-page PDF of an image: an A4 page turned to match the
// image, with the image centred and as large as fits. The image must be a
// JPEG or a PNG; the worker converts anything else first.
func ImagePage(ctx context.Context, img []byte, width, height int) ([]byte, error) {
	imp, err := api.Import("formsize:A4, position:c", types.POINTS)
	if err != nil {
		return nil, fmt.Errorf("image import settings: %w", err)
	}
	imp.Scale, imp.ScaleAbs = 1, false
	if width > height {
		imp.PageDim = &types.Dim{Width: imp.PageDim.Height, Height: imp.PageDim.Width}
	}
	var out bytes.Buffer
	if err := api.ImportImages(ctx, nil, &out, []io.Reader{bytes.NewReader(img)}, imp, config()); err != nil {
		return nil, fmt.Errorf("put image on a page: %w", err)
	}
	return out.Bytes(), nil
}

// Split cuts pdf into consecutive parts: each part but the last ends on one
// of cuts (ascending, 1-based), and the last ends on the last page.
func Split(ctx context.Context, pdf []byte, cuts []int) ([][]byte, error) {
	src, err := api.ReadValidateAndOptimize(ctx, bytes.NewReader(pdf), config(), nil)
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	ends := append(append([]int{}, cuts...), src.PageCount)
	parts := make([][]byte, 0, len(ends))
	start := 1
	for _, end := range ends {
		if end < start || end > src.PageCount {
			return nil, fmt.Errorf("cut after page %d is out of order or past the end", end)
		}
		pages := make([]int, 0, end-start+1)
		for p := start; p <= end; p++ {
			pages = append(pages, p)
		}
		part, err := pdfcpu.ExtractPages(ctx, src, pages, false)
		if err != nil {
			return nil, fmt.Errorf("pages %d-%d: %w", start, end, err)
		}
		out, err := write(ctx, part)
		if err != nil {
			return nil, err
		}
		parts = append(parts, out)
		start = end + 1
	}
	return parts, nil
}

// Protect encrypts pdf with AES-256 so it opens only with password. The
// password is both the user and the owner password, and the reader may do
// everything once it is open: whoever sets it is the owner.
func Protect(ctx context.Context, pdf []byte, password string) ([]byte, error) {
	if password == "" {
		return nil, errors.New("no password")
	}
	conf := config()
	conf.UserPW, conf.OwnerPW = password, password
	conf.EncryptUsingAES, conf.EncryptKeyLength = true, 256
	conf.Permissions = model.PermissionsAll
	var out bytes.Buffer
	if err := api.Encrypt(ctx, bytes.NewReader(pdf), &out, conf); err != nil {
		return nil, fmt.Errorf("encrypt: %w", err)
	}
	return out.Bytes(), nil
}

// Inspect lists the pages of a PDF in order.
func Inspect(ctx context.Context, pdf []byte) ([]Page, error) {
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	bounds, err := pctx.PageBoundaries(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read page sizes: %w", err)
	}
	pages := make([]Page, len(bounds))
	for i, b := range bounds {
		box := b.CropBox()
		if box == nil {
			return nil, fmt.Errorf("page %d has no media box", i+1)
		}
		dim := box.Dimensions()
		pages[i] = Page{Width: dim.Width, Height: dim.Height, Rotate: normalizeAngle(b.Rot)}
	}
	return pages, nil
}

// Ref is one page of an organized document: which page of the input it is
// (1-based) and how far to turn it clockwise on top of its own rotation.
type Ref struct {
	Page   int
	Rotate int
}

// Organize rebuilds the page list: the result holds exactly the pages refs
// names, in that order, each turned by its Rotate. Pages left out are
// dropped. A page may appear only once.
func Organize(ctx context.Context, pdf []byte, refs []Ref) ([]byte, error) {
	if len(refs) == 0 {
		return nil, errors.New("a document needs at least one page")
	}
	src, err := api.ReadValidateAndOptimize(ctx, bytes.NewReader(pdf), config(), nil)
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	// Each page is turned in the source first, where it still has its own
	// number (pages are unique in refs), in at most three passes, one per
	// angle; then the pages are copied out in their new order.
	order := make([]int, len(refs))
	byAngle := map[int]types.IntSet{}
	for i, r := range refs {
		if r.Page < 1 || r.Page > src.PageCount {
			return nil, fmt.Errorf("page %d does not exist", r.Page)
		}
		order[i] = r.Page
		if r.Rotate%90 != 0 {
			return nil, fmt.Errorf("rotation %d is not a multiple of 90", r.Rotate)
		}
		angle := normalizeAngle(r.Rotate)
		if angle == 0 {
			continue
		}
		if byAngle[angle] == nil {
			byAngle[angle] = types.IntSet{}
		}
		byAngle[angle][r.Page] = true
	}
	for angle, pages := range byAngle {
		if err := pdfcpu.RotatePages(ctx, src, pages, angle); err != nil {
			return nil, fmt.Errorf("rotate pages: %w", err)
		}
	}
	dst, err := pdfcpu.ExtractPages(ctx, src, order, false)
	if err != nil {
		return nil, fmt.Errorf("collect pages: %w", err)
	}
	return write(ctx, dst)
}

// Insert puts the pages of others into pdf after its first at pages. password
// opens those that are encrypted, as in Open.
func Insert(ctx context.Context, pdf []byte, others [][]byte, password string, at, maxPages int) ([]byte, error) {
	if len(others) == 0 {
		return nil, errors.New("nothing to insert")
	}
	before, err := api.PageCount(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, fmt.Errorf("count pages: %w", err)
	}
	if at < 0 || at > before {
		return nil, fmt.Errorf("insert position %d is outside 0..%d", at, before)
	}

	readers := []io.ReadSeeker{bytes.NewReader(pdf)}
	for i, o := range others {
		p, _, err := plain(ctx, o, password)
		if err != nil {
			return nil, fmt.Errorf("file %d: %w", i+1, err)
		}
		readers = append(readers, bytes.NewReader(p))
	}
	var joined bytes.Buffer
	if err := api.MergeRaw(ctx, readers, &joined, false, config()); err != nil {
		return nil, fmt.Errorf("join files: %w", err)
	}

	total, err := api.PageCount(ctx, bytes.NewReader(joined.Bytes()), config())
	if err != nil {
		return nil, fmt.Errorf("count pages: %w", err)
	}
	if total > maxPages {
		return nil, fmt.Errorf("%w: %d pages, at most %d", ErrTooManyPages, total, maxPages)
	}
	if at == before {
		return joined.Bytes(), nil
	}

	// The new pages were appended; move them to their place.
	refs := make([]Ref, 0, total)
	for p := 1; p <= at; p++ {
		refs = append(refs, Ref{Page: p})
	}
	for p := before + 1; p <= total; p++ {
		refs = append(refs, Ref{Page: p})
	}
	for p := at + 1; p <= before; p++ {
		refs = append(refs, Ref{Page: p})
	}
	return Organize(ctx, joined.Bytes(), refs)
}

// Upright returns a copy of pdf with every page's rotation taken out, so a
// renderer draws each page the way its content is laid out whether or not it
// honours /Rotate. Previews are made from it and turned by the viewer.
func Upright(ctx context.Context, pdf []byte, pages []Page) ([]byte, error) {
	refs := make([]Ref, len(pages))
	rotated := false
	for i, p := range pages {
		refs[i] = Ref{Page: i + 1, Rotate: normalizeAngle(-p.Rotate)}
		rotated = rotated || p.Rotate != 0
	}
	if !rotated {
		return pdf, nil
	}
	return Organize(ctx, pdf, refs)
}

func write(ctx context.Context, pctx *model.Context) ([]byte, error) {
	var out bytes.Buffer
	if err := api.WriteContext(ctx, pctx, &out); err != nil {
		return nil, fmt.Errorf("write PDF: %w", err)
	}
	return out.Bytes(), nil
}

func normalizeAngle(deg int) int {
	return ((deg % 360) + 360) % 360
}
