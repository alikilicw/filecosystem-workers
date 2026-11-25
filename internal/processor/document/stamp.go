package document

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/font"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Text drawn onto pages uses an embedded TrueType font: the fonts every PDF
// reader has built in (Helvetica and friends) cover WinAnsi only, which has
// no ğ, ş, ı or İ. The font files come from the host (the worker image
// installs DejaVu), and are installed into pdfcpu once, at start.
const (
	FontRegular = "DejaVuSans"
	FontBold    = "DejaVuSans-Bold"
)

// ErrNoFont means InstallFonts has not run or failed, so no text can be
// drawn onto pages.
var ErrNoFont = errors.New("no font is installed for drawing text")

var (
	fontsMu   sync.RWMutex
	fontsRoot string
)

// InstallFonts sets up a pdfcpu configuration tree under work and installs
// FontRegular and FontBold into it from dir (DejaVuSans.ttf and
// DejaVuSans-Bold.ttf). The configuration every other operation uses is
// stateless and sees no installed fonts at all; drawing text loads this tree
// instead. Meant to run once, before any job.
func InstallFonts(ctx context.Context, dir, work string) error {
	root, err := os.MkdirTemp(work, "pdfcpu-")
	if err != nil {
		return fmt.Errorf("config dir: %w", err)
	}
	if _, _, err := model.InitializeConfiguration(root); err != nil {
		return fmt.Errorf("init pdfcpu config: %w", err)
	}
	conf, err := model.LoadConfigurationReadOnly(root)
	if err != nil {
		return fmt.Errorf("load pdfcpu config: %w", err)
	}
	fontDir, ok := conf.UserFontStore()
	if !ok {
		return errors.New("pdfcpu config has no font directory")
	}
	for _, name := range []string{FontRegular, FontBold} {
		bb, err := os.ReadFile(filepath.Join(dir, name+".ttf"))
		if err != nil {
			return fmt.Errorf("read font: %w", err)
		}
		if err := font.InstallFontFromBytesQuiet(fontDir, name, bb); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fontsMu.Lock()
	fontsRoot = root
	fontsMu.Unlock()
	return nil
}

// textConfig is config() for operations that draw text: the same relaxed,
// offline settings, read fresh from the font tree so concurrent jobs never
// share one (pdfcpu writes to the configuration it is given).
func textConfig() (*model.Configuration, error) {
	fontsMu.RLock()
	root := fontsRoot
	fontsMu.RUnlock()
	if root == "" {
		return nil, ErrNoFont
	}
	conf, err := model.LoadConfigurationReadOnly(root)
	if err != nil {
		return nil, fmt.Errorf("load pdfcpu config: %w", err)
	}
	conf.ValidationMode = model.ValidationRelaxed
	conf.Offline = true
	return conf, nil
}

// Anchors a page number may sit at, as pdfcpu names them.
var numberAnchors = map[string]bool{"tl": true, "tc": true, "tr": true, "bl": true, "bc": true, "br": true}

// numberMargin is how far a page number sits from the edges, in points
// (about 1 cm).
const numberMargin = 28

// PageNumbers is how page numbers are drawn.
//
//	Template  the text, with {n} for the number and {total} for the last
//	          number printed
//	Position  tl, tc, tr, bl, bc or br
//	Start     the number the first numbered page shows
//	SkipFirst leaves the first page (a cover) without a number; numbering
//	          starts on the second page, at Start
//	Points    the font size
type PageNumbers struct {
	Template  string
	Position  string
	Start     int
	SkipFirst bool
	Points    int
}

// AddPageNumbers draws a number onto every page of pdf (but the first, with
// SkipFirst). Each page gets its own text, worked out here rather than with
// pdfcpu's %p, whose offset cannot be negative — and Start 1 on the second
// page needs one.
func AddPageNumbers(ctx context.Context, pdf []byte, opts PageNumbers) ([]byte, error) {
	conf, err := textConfig()
	if err != nil {
		return nil, err
	}
	if !numberAnchors[opts.Position] {
		return nil, fmt.Errorf("unknown position %q", opts.Position)
	}
	if !strings.Contains(opts.Template, "{n}") {
		return nil, errors.New("template has no {n}")
	}
	pages, err := Inspect(ctx, pdf)
	if err != nil {
		return nil, err
	}
	first := 1
	if opts.SkipFirst {
		first = 2
	}
	if first > len(pages) {
		return nil, errors.New("no page to number")
	}
	last := opts.Start + len(pages) - first

	dx, dy := 0, 0
	switch opts.Position[1] {
	case 'l':
		dx = numberMargin
	case 'r':
		dx = -numberMargin
	}
	if opts.Position[0] == 't' {
		dy = -numberMargin
	} else {
		dy = numberMargin
	}
	desc := fmt.Sprintf(
		"fontname:%s, points:%d, position:%s, offset:%d %d, scalefactor:1 abs, rotation:0, fillcolor:#333333, opacity:1",
		FontRegular, opts.Points, opts.Position, dx, dy,
	)

	if pdf, err = isolateContents(ctx, pdf); err != nil {
		return nil, err
	}
	m := make(map[int]*model.Watermark, len(pages)-first+1)
	for page := first; page <= len(pages); page++ {
		text := strings.NewReplacer(
			"{n}", strconv.Itoa(opts.Start+page-first),
			"{total}", strconv.Itoa(last),
		).Replace(opts.Template)
		wm, err := api.TextWatermark(ctx, escapeText(text), desc, true, false, types.POINTS, conf)
		if err != nil {
			return nil, fmt.Errorf("page number: %w", err)
		}
		m[page] = wm
	}
	var out bytes.Buffer
	if err := api.AddWatermarksMap(ctx, bytes.NewReader(pdf), &out, m, conf); err != nil {
		return nil, fmt.Errorf("add page numbers: %w", err)
	}
	return out.Bytes(), nil
}

// Watermark is how a text watermark is drawn: across the middle of every
// page, as large as Scale of the page's width, turned along the diagonal or
// level, in Color (#rrggbb) at Opacity.
type Watermark struct {
	Text     string
	Scale    float64
	Diagonal bool
	Color    string
	Opacity  float64
}

// AddWatermark draws a text watermark onto every page of pdf. It goes over
// the content, see-through: under it, a scanned page's full-page image would
// hide it.
func AddWatermark(ctx context.Context, pdf []byte, opts Watermark) ([]byte, error) {
	conf, err := textConfig()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.Text) == "" {
		return nil, errors.New("no watermark text")
	}
	turn := "rotation:0"
	if opts.Diagonal {
		turn = "diagonal:1"
	}
	desc := fmt.Sprintf(
		"fontname:%s, points:48, position:c, scalefactor:%.2f rel, %s, fillcolor:%s, opacity:%.2f",
		FontBold, opts.Scale, turn, opts.Color, opts.Opacity,
	)
	wm, err := api.TextWatermark(ctx, escapeText(opts.Text), desc, true, false, types.POINTS, conf)
	if err != nil {
		return nil, fmt.Errorf("watermark: %w", err)
	}
	if pdf, err = isolateContents(ctx, pdf); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := api.AddWatermarks(ctx, bytes.NewReader(pdf), &out, nil, wm, conf); err != nil {
		return nil, fmt.Errorf("add watermark: %w", err)
	}
	return out.Bytes(), nil
}

// isolateContents puts a fresh, empty content stream of its own at the front
// of every page's contents.
//
// pdfcpu draws a stamp by patching a page's first content stream and adding
// one after it, and remembers each stream it has patched so it never patches
// one twice. Pages can share content streams, though — Word's PDFs start
// several pages with the same tiny "q" stream — and on every page after the
// first that starts with a shared stream pdfcpu finds it patched already and
// skips the page outright: no stamp at all. With a stream of its own in front
// of each page, the stream pdfcpu patches is never shared, and the shared
// ones are left as they were.
func isolateContents(ctx context.Context, pdf []byte) ([]byte, error) {
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	for nr := 1; nr <= pctx.PageCount; nr++ {
		d, _, _, err := pctx.PageDict(ctx, nr, false)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		contents, found := d.Find("Contents")
		if !found || contents == nil {
			// pdfcpu gives a page without contents a new stream of its own.
			continue
		}
		var rest types.Array
		switch v := contents.(type) {
		case types.Array:
			rest = v
		case types.IndirectRef:
			// Contents may point at an array object rather than a stream.
			obj, err := pctx.Dereference(v)
			if err != nil {
				return nil, fmt.Errorf("page %d contents: %w", nr, err)
			}
			if a, ok := obj.(types.Array); ok {
				rest = a
			} else {
				rest = types.Array{v}
			}
		default:
			return nil, fmt.Errorf("page %d contents: unexpected %T", nr, contents)
		}
		sd, err := pctx.NewStreamDictForBuf([]byte{'\n'})
		if err != nil {
			return nil, err
		}
		if err := sd.Encode(); err != nil {
			return nil, err
		}
		ir, err := pctx.IndRefForNewObject(*sd)
		if err != nil {
			return nil, err
		}
		d.Update("Contents", append(types.Array{*ir}, rest...))
	}
	var out bytes.Buffer
	if err := api.WriteContext(ctx, pctx, &out); err != nil {
		return nil, fmt.Errorf("write PDF: %w", err)
	}
	return out.Bytes(), nil
}

// escapeText keeps a % in the text from being read as one of pdfcpu's
// placeholders (%p, %P, %t, %v), which would otherwise swallow it.
func escapeText(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}
