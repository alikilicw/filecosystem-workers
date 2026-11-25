package document

import (
	"bytes"
	"context"
	"fmt"
	"regexp"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// textShow matches the operators that draw text (Tj, TJ, ' and ").
var textShow = regexp.MustCompile(`(?:^|[\s\])>])(?:Tj|TJ|'|")(?:\s|$)`)

// TextPages reports, page by page, whether a page draws any text of its
// own: in its contents or in a form it draws. A page that is only a scan
// draws an image and nothing else. Text made invisible (an OCR layer) still
// counts, so a page read once is not read again.
func TextPages(ctx context.Context, pdf []byte) ([]bool, error) {
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	out := make([]bool, pctx.PageCount)
	for nr := 1; nr <= pctx.PageCount; nr++ {
		d, _, _, err := pctx.PageDict(ctx, nr, true)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		refs, err := contentRefs(pctx, d)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		if out[nr-1], err = drawsText(pctx, refs); err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		if out[nr-1] {
			continue
		}
		if out[nr-1], err = formsDrawText(pctx, d, 2); err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
	}
	return out, nil
}

func drawsText(pctx *model.Context, refs types.Array) (bool, error) {
	for _, ref := range refs {
		sd, _, err := pctx.DereferenceStreamDict(ref)
		if err != nil {
			return false, err
		}
		if sd == nil {
			continue
		}
		if err := sd.Decode(); err != nil {
			// A stream in a filter pdfcpu cannot undo is not readable text.
			continue
		}
		if textShow.Match(sd.Content) {
			return true, nil
		}
	}
	return false, nil
}

// formsDrawText looks into the form XObjects a resource-owning dictionary
// names, and theirs, depth levels down.
func formsDrawText(pctx *model.Context, owner types.Dict, depth int) (bool, error) {
	if depth == 0 {
		return false, nil
	}
	res, err := pctx.DereferenceDict(owner["Resources"])
	if err != nil || res == nil {
		return false, err
	}
	xobjs, err := pctx.DereferenceDict(res["XObject"])
	if err != nil || xobjs == nil {
		return false, err
	}
	for _, v := range xobjs {
		sd, _, err := pctx.DereferenceStreamDict(v)
		if err != nil || sd == nil {
			continue
		}
		if sub := sd.Dict.NameEntry("Subtype"); sub == nil || *sub != "Form" {
			continue
		}
		if text, _ := drawsText(pctx, types.Array{v}); text {
			return true, nil
		}
		if text, err := formsDrawText(pctx, sd.Dict, depth-1); err != nil || text {
			return text, err
		}
	}
	return false, nil
}

// Overlay draws layers over pages: each is a one-page PDF (keyed by page,
// 1-based) the size of that page as a reader sees it, rotation applied, and
// is laid exactly over it, upright as seen. An OCR text layer is one.
func Overlay(ctx context.Context, pdf []byte, layers map[int][]byte) ([]byte, error) {
	if len(layers) == 0 {
		return pdf, nil
	}
	pdf, err := isolateContents(ctx, pdf)
	if err != nil {
		return nil, err
	}
	m := make(map[int]*model.Watermark, len(layers))
	for nr, layer := range layers {
		wm, err := api.PDFWatermarkForReadSeeker(ctx, bytes.NewReader(layer), 1,
			"position:c, scalefactor:1 abs, rotation:0, opacity:1", true, false, types.POINTS)
		if err != nil {
			return nil, fmt.Errorf("page %d layer: %w", nr, err)
		}
		m[nr] = wm
	}
	var out bytes.Buffer
	if err := api.AddWatermarksMap(ctx, bytes.NewReader(pdf), &out, m, config()); err != nil {
		return nil, fmt.Errorf("lay over pages: %w", err)
	}
	return out.Bytes(), nil
}
