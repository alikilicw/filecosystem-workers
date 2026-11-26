package document

import (
	"bytes"
	"context"
	"fmt"

	"github.com/pdfcpu/pdfcpu/pkg/api"
)

// Annotated lists the pages (1-based, ascending) that carry a form field or
// an annotation flattening would draw into them. Links and the pop-ups of
// comments are left out: nearly every PDF has links, and flattening leaves
// them alone.
func Annotated(ctx context.Context, pdf []byte) ([]int, error) {
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), config())
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	var pages []int
	for nr := 1; nr <= pctx.PageCount; nr++ {
		d, _, _, err := pctx.PageDict(ctx, nr, false)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", nr, err)
		}
		annots, err := pctx.DereferenceArray(d["Annots"])
		if err != nil {
			continue
		}
		for _, o := range annots {
			a, err := pctx.DereferenceDict(o)
			if err != nil || a == nil {
				continue
			}
			if st := a.NameEntry("Subtype"); st != nil && (*st == "Link" || *st == "Popup") {
				continue
			}
			pages = append(pages, nr)
			break
		}
	}
	return pages, nil
}
