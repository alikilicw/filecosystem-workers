package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alikilicw/filecosystem-workers/internal/contracts"
	"github.com/alikilicw/filecosystem-workers/internal/processor/document"
	"github.com/alikilicw/filecosystem-workers/internal/processor/limits"
	"github.com/alikilicw/filecosystem-workers/internal/processor/ocr"
	"github.com/alikilicw/filecosystem-workers/internal/processor/office"
	"github.com/alikilicw/filecosystem-workers/internal/processor/pdfa"
	"github.com/alikilicw/filecosystem-workers/internal/processor/pdfcompress"
	"github.com/alikilicw/filecosystem-workers/internal/processor/pdfrender"
	"github.com/alikilicw/filecosystem-workers/internal/processor/qpdf"
	"github.com/alikilicw/filecosystem-workers/internal/processor/word"
	"github.com/alikilicw/filecosystem-workers/internal/queue"
	"github.com/alikilicw/filecosystem-workers/internal/storage"
)

// documentFactor bounds a document relative to the upload limit: a document
// joined from several uploads may be larger than any one of them.
const documentFactor = 4

// DocumentWorker opens and edits PDFs. After a page edit the version's PDF is
// both what the user downloads and what the next edit starts from: page edits
// are lossless, so there is no separate intermediate. An export step (split,
// images, protect) is the exception: its download is the ZIP, image or
// encrypted PDF it made, while the next edit starts from the parent's PDF.
type DocumentWorker struct {
	jobIO
	maxSource int64
	timeout   time.Duration
	// office converts office documents to PDF; nil when no converter is
	// configured, and then such a file fails.
	office *office.Client
	// word turns PDFs into Word files; nil when no service is configured,
	// and then a word step fails.
	word *word.Client
}

func NewDocumentWorker(
	store *storage.Storage,
	broker *queue.Client,
	log *slog.Logger,
	maxSource int64,
	timeout time.Duration,
	converter *office.Client,
	toWord *word.Client,
) *DocumentWorker {
	return &DocumentWorker{
		jobIO:     jobIO{storage: store, broker: broker, log: log},
		maxSource: maxSource,
		timeout:   timeout,
		office:    converter,
		word:      toWord,
	}
}

// Handle always reports an outcome, failures included, for the same reason
// the image worker does: a job that disappears leaves its session locked.
func (w *DocumentWorker) Handle(ctx context.Context, body []byte) error {
	var msg contracts.JobMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		return fmt.Errorf("decode job message: %w", err)
	}
	if msg.JobID == "" || msg.InputKey == "" || msg.OutputPrefix == "" {
		return fmt.Errorf("job message is missing job_id, input_key or output_prefix")
	}

	jobCtx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	started := time.Now()
	result, err := w.process(jobCtx, msg)
	if err != nil {
		w.log.Error("document job failed",
			"job_id", msg.JobID,
			"operation", msg.Operation,
			"duration_ms", time.Since(started).Milliseconds(),
			"error", err,
		)
		return w.publish(ctx, contracts.JobResult{
			JobID:      msg.JobID,
			Status:     contracts.StatusFailed,
			Error:      err.Error(),
			Code:       failureCode(err),
			FinishedAt: time.Now().UTC(),
		})
	}

	w.log.Info("document job succeeded",
		"job_id", msg.JobID,
		"operation", msg.Operation,
		"pages", len(result.Pages),
		"result_size", result.ResultSize,
		"duration_ms", time.Since(started).Milliseconds(),
	)
	return w.publish(ctx, result)
}

// errUnreadable marks a failure caused by the file not being a PDF pdfcpu can
// read, as opposed to the worker's own trouble.
var errUnreadable = errors.New("unreadable PDF")

// errNothingToFlatten means a flatten step found no form field or
// annotation on any page.
var errNothingToFlatten = errors.New("nothing to flatten")

func failureCode(err error) string {
	switch {
	case errors.Is(err, office.ErrConvert):
		return contracts.FailConvert
	case errors.Is(err, document.ErrEncrypted):
		return contracts.FailEncrypted
	case errors.Is(err, document.ErrWrongPassword):
		return contracts.FailWrongPassword
	case errors.Is(err, document.ErrTooManyPages):
		return contracts.FailTooManyPages
	case errors.Is(err, errUnreadable):
		return contracts.FailUnreadable
	case errors.Is(err, ocr.ErrNothingToRead):
		return contracts.FailNothingToRead
	case errors.Is(err, word.ErrConvert):
		return contracts.FailWord
	case errors.Is(err, errNothingToFlatten):
		return contracts.FailNothingToFlatten
	case errors.Is(err, pdfa.ErrFonts):
		return contracts.FailPDFAFonts
	case errors.Is(err, pdfa.ErrUnsupported):
		return contracts.FailPDFA
	}
	return ""
}

func (w *DocumentWorker) process(ctx context.Context, msg contracts.JobMessage) (contracts.JobResult, error) {
	switch msg.Operation {
	case contracts.OpSource:
		return w.source(ctx, msg)
	case contracts.OpEdit:
		return w.edit(ctx, msg)
	}
	return contracts.JobResult{}, fmt.Errorf("unknown operation %q", msg.Operation)
}

// source opens the uploads as one document and renders every page.
func (w *DocumentWorker) source(ctx context.Context, msg contracts.JobMessage) (contracts.JobResult, error) {
	inputs := msg.Inputs
	if len(inputs) == 0 {
		inputs = []contracts.Input{{Key: msg.InputKey, Name: msg.SourceName, Mime: msg.SourceMime}}
	}

	clock := newPhases()
	data, err := w.downloadAll(ctx, inputs)
	if err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("download")

	pdfs, converted, err := w.toPDFs(ctx, inputs, data)
	if err != nil {
		return contracts.JobResult{}, err
	}
	// One password opens every encrypted file of the set: the editor asks for
	// it once.
	password := ""
	for _, in := range inputs {
		if in.Password != "" {
			password = in.Password
			break
		}
	}
	// The repair tool rebuilds every PDF before reading it; any other tool
	// only when a PDF does not read as it is.
	repaired := false
	if msg.Repair {
		pdfs, repaired = w.repair(ctx, msg.JobID, inputs, pdfs, password)
	}
	pdf, changed, pages, err := openPages(ctx, pdfs, password)
	if err != nil && !repaired && damaged(err) {
		if fixed, ok := w.repair(ctx, msg.JobID, inputs, pdfs, password); ok {
			pdf, changed, pages, err = openPages(ctx, fixed, password)
			repaired, pdfs = err == nil, fixed
		}
	}
	if err != nil {
		return contracts.JobResult{}, readFailure(err)
	}
	changed = changed || converted || repaired
	clock.mark("open")

	all := make([]int, len(pages))
	for i := range all {
		all[i] = i + 1
	}
	previews, err := w.render(ctx, pdf, pages, all)
	if err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("render")

	from := w.origins(ctx, msg.JobID, inputs, pdfs, password, len(pages))
	infos := make([]contracts.PageInfo, len(pages))
	objects := make([]object, 0, len(pages)+1)
	for i, p := range pages {
		key := pageKey(msg.OutputPrefix, i+1)
		infos[i] = pageInfo(key, from[i], p)
		objects = append(objects, object{key, previews[i], "image/webp", "page.webp"})
	}

	// Nothing to rewrite: the upload itself is the version, as for images.
	resultKey, resultName := msg.InputKey, msg.SourceName
	if changed {
		switch {
		// Photos or scans of pages make a PDF, they are not merged into one:
		// it is named after the first, as a single image's PDF is.
		case len(inputs) > 1 && !allImages(inputs):
			resultName = mergedName(msg.SourceName)
		case converted:
			resultName = stem(msg.SourceName) + ".pdf"
		case msg.Repair:
			resultName = stem(msg.SourceName) + "-repaired.pdf"
		}
		resultKey = msg.OutputPrefix + keyName(resultName)
		objects = append(objects, object{resultKey, pdf, "application/pdf", resultName})
	}
	if err := w.putAll(ctx, objects...); err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("upload")
	w.log.Info("job phases", "job_id", msg.JobID, "inputs", len(inputs), "pages", len(pages), "pdf_bytes", len(pdf), clock.attr())

	return contracts.JobResult{
		JobID:           msg.JobID,
		Status:          contracts.StatusSucceeded,
		ResultKey:       resultKey,
		ResultName:      resultName,
		ResultSize:      int64(len(pdf)),
		ResultMime:      "application/pdf",
		IntermediateKey: resultKey,
		PreviewKey:      infos[0].PreviewKey,
		Pages:           infos,
		FinishedAt:      time.Now().UTC(),
	}, nil
}

// edit makes one version from its parent's PDF.
func (w *DocumentWorker) edit(ctx context.Context, msg contracts.JobMessage) (contracts.JobResult, error) {
	if msg.DocStep == nil {
		return contracts.JobResult{}, errors.New("edit job has no step")
	}
	if len(msg.Pages) == 0 {
		return contracts.JobResult{}, errors.New("edit job has no parent pages")
	}

	clock := newPhases()
	pdf, err := w.download(ctx, msg.InputKey, w.maxSource*documentFactor)
	if err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("download")

	if msg.DocStep.Op.Exports() {
		return w.export(ctx, pdf, msg, clock)
	}

	var (
		out     []byte
		infos   []contracts.PageInfo
		objects []object
	)
	switch msg.DocStep.Op {
	case contracts.DocOrganize:
		out, infos, err = w.organize(ctx, pdf, msg)
	case contracts.DocInsert:
		out, infos, objects, err = w.insert(ctx, pdf, msg)
	case contracts.DocCompress:
		out, infos, err = w.compress(ctx, pdf, msg)
	case contracts.DocPageNumbers, contracts.DocWatermark:
		out, infos, objects, err = w.stamp(ctx, pdf, msg)
	case contracts.DocCrop:
		out, infos, objects, err = w.crop(ctx, pdf, msg)
	case contracts.DocSign, contracts.DocAddImage:
		out, infos, objects, err = w.sign(ctx, pdf, msg)
	case contracts.DocOCR:
		out, infos, err = w.ocr(ctx, pdf, msg)
	case contracts.DocFlatten:
		out, infos, objects, err = w.flatten(ctx, pdf, msg)
	default:
		err = fmt.Errorf("unknown document step %q", msg.DocStep.Op)
	}
	if err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("process")

	name := resultName(msg.SourceName, ".pdf")
	switch msg.DocStep.Op {
	case contracts.DocCompress:
		name = stem(msg.SourceName) + "-compressed.pdf"
	case contracts.DocPageNumbers:
		name = stem(msg.SourceName) + "-numbered.pdf"
	case contracts.DocWatermark:
		name = stem(msg.SourceName) + "-watermarked.pdf"
	case contracts.DocCrop:
		name = stem(msg.SourceName) + "-cropped.pdf"
	case contracts.DocSign:
		name = stem(msg.SourceName) + "-signed.pdf"
	case contracts.DocAddImage:
		name = stem(msg.SourceName) + "-with-image.pdf"
	case contracts.DocOCR:
		name = stem(msg.SourceName) + "-ocr.pdf"
	case contracts.DocFlatten:
		name = stem(msg.SourceName) + "-flattened.pdf"
	}
	resultKey := msg.OutputPrefix + keyName(name)
	objects = append(objects, object{resultKey, out, "application/pdf", name})
	if err := w.putAll(ctx, objects...); err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("upload")
	w.log.Info("job phases", "job_id", msg.JobID, "step", msg.DocStep.Op, "pages", len(infos), "pdf_bytes", len(out), clock.attr())

	return contracts.JobResult{
		JobID:           msg.JobID,
		Status:          contracts.StatusSucceeded,
		ResultKey:       resultKey,
		ResultName:      name,
		ResultSize:      int64(len(out)),
		ResultMime:      "application/pdf",
		IntermediateKey: resultKey,
		PreviewKey:      infos[0].PreviewKey,
		Pages:           infos,
		FinishedAt:      time.Now().UTC(),
	}, nil
}

// organize rebuilds the page list. No page's content changes, so every
// preview is the parent's; only the rotation the viewer applies moves.
func (w *DocumentWorker) organize(ctx context.Context, pdf []byte, msg contracts.JobMessage) ([]byte, []contracts.PageInfo, error) {
	refs := make([]document.Ref, len(msg.DocStep.Pages))
	for i, r := range msg.DocStep.Pages {
		if r.Page < 1 || r.Page > len(msg.Pages) {
			return nil, nil, fmt.Errorf("page %d does not exist", r.Page)
		}
		refs[i] = document.Ref{Page: r.Page, Rotate: r.Rotate}
	}
	out, err := document.Organize(ctx, pdf, refs)
	if err != nil {
		return nil, nil, err
	}
	if msg.DocStep.SameWidth {
		if out, _, err = document.SameWidth(ctx, out); err != nil {
			return nil, nil, fmt.Errorf("same width: %w", err)
		}
	}
	pages, err := document.Inspect(ctx, out)
	if err != nil {
		return nil, nil, err
	}
	if len(pages) != len(refs) {
		return nil, nil, fmt.Errorf("organized document has %d pages, want %d", len(pages), len(refs))
	}
	infos := make([]contracts.PageInfo, len(pages))
	for i, p := range pages {
		infos[i] = sameInfo(msg.Pages[refs[i].Page-1], p)
	}
	return out, infos, nil
}

// compress makes the PDF smaller. The pages are the same pages, and a
// thumbnail does not show the difference a lower image quality makes, so
// every preview is the parent's.
func (w *DocumentWorker) compress(ctx context.Context, pdf []byte, msg contracts.JobMessage) ([]byte, []contracts.PageInfo, error) {
	level, ok := pdfcompress.Levels[msg.DocStep.Level]
	if !ok {
		return nil, nil, fmt.Errorf("unknown compress level %q", msg.DocStep.Level)
	}
	res, err := pdfcompress.Compress(ctx, pdf, level)
	if err != nil {
		return nil, nil, err
	}
	pages, err := document.Inspect(ctx, res.PDF)
	if err != nil {
		return nil, nil, err
	}
	if len(pages) != len(msg.Pages) {
		return nil, nil, fmt.Errorf("compressed document has %d pages, want %d", len(pages), len(msg.Pages))
	}
	w.log.Info("compressed", "job_id", msg.JobID, "level", msg.DocStep.Level, "images", res.Images,
		"changed", res.Changed, "bytes_in", len(pdf), "bytes_out", len(res.PDF))
	infos := make([]contracts.PageInfo, len(pages))
	for i, p := range pages {
		infos[i] = sameInfo(msg.Pages[i], p)
	}
	return res.PDF, infos, nil
}

// ocr lays a text layer over the pages that have no text. The layer is
// invisible, so every preview is the parent's.
func (w *DocumentWorker) ocr(ctx context.Context, pdf []byte, msg contracts.JobMessage) ([]byte, []contracts.PageInfo, error) {
	pages, err := document.Inspect(ctx, pdf)
	if err != nil {
		return nil, nil, err
	}
	if len(pages) != len(msg.Pages) {
		return nil, nil, fmt.Errorf("document has %d pages, want %d", len(pages), len(msg.Pages))
	}
	res, err := ocr.Run(ctx, pdf, pages, ocr.Options{Langs: msg.DocStep.Langs, Force: msg.DocStep.Force})
	if err != nil {
		return nil, nil, err
	}
	w.log.Info("read text", "job_id", msg.JobID, "langs", msg.DocStep.Langs, "pages_read", len(res.Read), "pages", len(pages))
	infos := make([]contracts.PageInfo, len(pages))
	for i, p := range pages {
		infos[i] = sameInfo(msg.Pages[i], p)
	}
	return res.PDF, infos, nil
}

// flatten draws form fields and annotations into the pages that have them,
// and renders those again.
func (w *DocumentWorker) flatten(ctx context.Context, pdf []byte, msg contracts.JobMessage) ([]byte, []contracts.PageInfo, []object, error) {
	touched, err := document.Annotated(ctx, pdf)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(touched) == 0 {
		return nil, nil, nil, errNothingToFlatten
	}
	out, err := qpdf.Flatten(ctx, pdf)
	if err != nil {
		if errors.Is(err, qpdf.ErrUnrecoverable) {
			return nil, nil, nil, fmt.Errorf("%w: %w", errUnreadable, err)
		}
		return nil, nil, nil, err
	}
	w.log.Info("flattened", "job_id", msg.JobID, "pages", touched)
	infos, objects, err := w.redraw(ctx, out, msg, touched)
	return out, infos, objects, err
}

// Font sizes for page numbers, in points, and watermark widths, as a share
// of the page width, by size step.
var (
	numberPoints = map[string]int{contracts.SizeSmall: 9, contracts.SizeMedium: 11, contracts.SizeLarge: 14}
	markScale    = map[string]float64{contracts.SizeSmall: 0.35, contracts.SizeMedium: 0.55, contracts.SizeLarge: 0.8}
)

// stamp draws page numbers or a watermark. Every page's content changes, so
// every page is rendered again.
func (w *DocumentWorker) stamp(ctx context.Context, pdf []byte, msg contracts.JobMessage) ([]byte, []contracts.PageInfo, []object, error) {
	s := msg.DocStep
	var (
		out []byte
		err error
	)
	if s.Op == contracts.DocPageNumbers {
		points, ok := numberPoints[s.Size]
		if !ok {
			return nil, nil, nil, fmt.Errorf("unknown size %q", s.Size)
		}
		out, err = document.AddPageNumbers(ctx, pdf, document.PageNumbers{
			Template: s.Text, Position: s.Position, Start: s.Start, SkipFirst: s.SkipFirst, Points: points,
		})
	} else {
		scale, ok := markScale[s.Size]
		if !ok {
			return nil, nil, nil, fmt.Errorf("unknown size %q", s.Size)
		}
		out, err = document.AddWatermark(ctx, pdf, document.Watermark{
			Text: s.Text, Scale: scale, Diagonal: s.Diagonal, Color: s.Color, Opacity: s.Opacity,
		})
	}
	if err != nil {
		return nil, nil, nil, err
	}
	infos, objects, err := w.redraw(ctx, out, msg, nil)
	return out, infos, objects, err
}

// crop narrows the crop box of the selected pages, all when none are.
func (w *DocumentWorker) crop(ctx context.Context, pdf []byte, msg contracts.JobMessage) ([]byte, []contracts.PageInfo, []object, error) {
	s := msg.DocStep
	if s.Box == nil {
		return nil, nil, nil, errors.New("crop job has no box")
	}
	out, err := document.Crop(ctx, pdf, document.Rect{X: s.Box.X, Y: s.Box.Y, W: s.Box.W, H: s.Box.H}, s.Select)
	if err != nil {
		return nil, nil, nil, err
	}
	infos, objects, err := w.redraw(ctx, out, msg, s.Select)
	return out, infos, objects, err
}

// sign draws the uploaded image (a signature, or any picture for
// add_image) at each of the step's places.
func (w *DocumentWorker) sign(ctx context.Context, pdf []byte, msg contracts.JobMessage) ([]byte, []contracts.PageInfo, []object, error) {
	s := msg.DocStep
	if len(msg.Inputs) == 0 || (s.Op == contracts.DocSign && len(msg.Inputs) != 1) {
		return nil, nil, nil, fmt.Errorf("%s job has %d images", s.Op, len(msg.Inputs))
	}
	images := make([][]byte, len(msg.Inputs))
	for i, in := range msg.Inputs {
		image, err := w.download(ctx, in.Key, w.maxSource)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("image %d: %w", i+1, err)
		}
		images[i] = image
	}
	places := make([]document.Placement, len(s.Places))
	var touched []int
	for i, p := range s.Places {
		places[i] = document.Placement{Page: p.Page, Rect: document.Rect{X: p.Box.X, Y: p.Box.Y, W: p.Box.W, H: p.Box.H}, Image: p.Image}
		if !slices.Contains(touched, p.Page) {
			touched = append(touched, p.Page)
		}
	}
	out, err := document.PlaceImages(ctx, pdf, images, places)
	if err != nil {
		if errors.Is(err, document.ErrBadImage) {
			return nil, nil, nil, fmt.Errorf("%w: %w", errUnreadable, err)
		}
		return nil, nil, nil, err
	}
	slices.Sort(touched)
	infos, objects, err := w.redraw(ctx, out, msg, touched)
	return out, infos, objects, err
}

// redraw lists the pages of out, an edit of the parent that keeps its page
// count, and renders changed (1-based, every page when empty) again; every
// other page keeps the parent's preview.
func (w *DocumentWorker) redraw(ctx context.Context, out []byte, msg contracts.JobMessage, changed []int) ([]contracts.PageInfo, []object, error) {
	pages, err := document.Inspect(ctx, out)
	if err != nil {
		return nil, nil, err
	}
	if len(pages) != len(msg.Pages) {
		return nil, nil, fmt.Errorf("edited document has %d pages, want %d", len(pages), len(msg.Pages))
	}
	if len(changed) == 0 {
		changed = make([]int, len(pages))
		for i := range changed {
			changed[i] = i + 1
		}
	}
	previews, err := w.render(ctx, out, pages, changed)
	if err != nil {
		return nil, nil, err
	}
	infos := make([]contracts.PageInfo, len(pages))
	for i, p := range pages {
		infos[i] = sameInfo(msg.Pages[i], p)
	}
	objects := make([]object, len(changed))
	for i, nr := range changed {
		key := pageKey(msg.OutputPrefix, nr)
		infos[nr-1] = pageInfo(key, msg.Pages[nr-1].File, pages[nr-1])
		objects[i] = object{key, previews[i], "image/webp", "page.webp"}
	}
	return infos, objects, nil
}

// insert adds other PDFs' pages and renders only those.
func (w *DocumentWorker) insert(ctx context.Context, pdf []byte, msg contracts.JobMessage) ([]byte, []contracts.PageInfo, []object, error) {
	if len(msg.Inputs) == 0 {
		return nil, nil, nil, errors.New("insert job has no files")
	}
	data, err := w.downloadAll(ctx, msg.Inputs)
	if err != nil {
		return nil, nil, nil, err
	}
	others, _, err := w.toPDFs(ctx, msg.Inputs, data)
	if err != nil {
		return nil, nil, nil, err
	}
	at := msg.DocStep.At
	out, err := document.Insert(ctx, pdf, others, msg.DocStep.Password, at, contracts.MaxDocumentPages)
	if err != nil {
		return nil, nil, nil, readFailure(err)
	}
	pages, err := document.Inspect(ctx, out)
	if err != nil {
		return nil, nil, nil, err
	}
	added := len(pages) - len(msg.Pages)
	if added < 1 || at > len(msg.Pages) {
		return nil, nil, nil, fmt.Errorf("inserted document has %d pages from %d", len(pages), len(msg.Pages))
	}

	fresh := make([]int, added)
	for i := range fresh {
		fresh[i] = at + i + 1
	}
	previews, err := w.render(ctx, out, pages, fresh)
	if err != nil {
		return nil, nil, nil, err
	}

	from := w.origins(ctx, msg.JobID, msg.Inputs, others, msg.DocStep.Password, added)
	infos := make([]contracts.PageInfo, len(pages))
	objects := make([]object, 0, added)
	for i, p := range pages {
		switch {
		case i < at:
			infos[i] = sameInfo(msg.Pages[i], p)
		case i < at+added:
			key := pageKey(msg.OutputPrefix, i+1)
			infos[i] = pageInfo(key, from[i-at], p)
			objects = append(objects, object{key, previews[i-at], "image/webp", "page.webp"})
		default:
			infos[i] = sameInfo(msg.Pages[i-added], p)
		}
	}
	return out, infos, objects, nil
}

// render draws the given pages (1-based) of pdf upright.
func (w *DocumentWorker) render(ctx context.Context, pdf []byte, pages []document.Page, which []int) ([][]byte, error) {
	upright, err := document.Upright(ctx, pdf, pages)
	if err != nil {
		return nil, err
	}
	sizes := make([]pdfrender.Size, len(pages))
	for i, p := range pages {
		sizes[i] = pdfrender.Size{Width: p.Width, Height: p.Height}
	}
	return pdfrender.Previews(ctx, upright, which, sizes)
}

// downloadAll fetches the inputs in order, holding the whole set to the
// document limit as well as each file to the upload limit.
func (w *DocumentWorker) downloadAll(ctx context.Context, inputs []contracts.Input) ([][]byte, error) {
	budget := w.maxSource * documentFactor
	out := make([][]byte, len(inputs))
	for i, in := range inputs {
		limit := min(w.maxSource, budget)
		if limit <= 0 {
			return nil, fmt.Errorf("inputs exceed %d bytes together", w.maxSource*documentFactor)
		}
		data, err := w.download(ctx, in.Key, limit)
		if err != nil {
			return nil, fmt.Errorf("file %d: %w", i+1, err)
		}
		budget -= int64(len(data))
		out[i] = data
	}
	return out, nil
}

// pdfaOutput rewrites the document as PDF/A-2b. Form fields that leave their
// look to the viewer get an appearance first, which PDF/A requires.
func (w *DocumentWorker) pdfaOutput(ctx context.Context, pdf []byte, msg contracts.JobMessage) (output, error) {
	in := pdf
	if fixed, err := qpdf.GenerateAppearances(ctx, pdf); err == nil {
		in = fixed
	} else if ctx.Err() != nil {
		return output{}, ctx.Err()
	} else {
		w.log.Warn("pdfa: appearances not generated", "job_id", msg.JobID, "error", err)
	}
	data, err := pdfa.Convert(ctx, in, time.Now())
	if err != nil {
		return output{}, err
	}
	return output{data: data, name: stem(msg.SourceName) + "-pdfa.pdf", mime: "application/pdf"}, nil
}

// openPages opens the PDFs as one document and lists its pages.
func openPages(ctx context.Context, pdfs [][]byte, password string) ([]byte, bool, []document.Page, error) {
	pdf, changed, err := document.Open(ctx, pdfs, password, contracts.MaxDocumentPages)
	if err != nil {
		return nil, false, nil, err
	}
	pages, err := document.Inspect(ctx, pdf)
	if err != nil {
		return nil, false, nil, err
	}
	return pdf, changed, pages, nil
}

// damaged reports whether opening failed on the file's structure, which
// rebuilding it may fix, rather than on a password, the page limit or time.
func damaged(err error) bool {
	return !(errors.Is(err, document.ErrEncrypted) || errors.Is(err, document.ErrWrongPassword) ||
		errors.Is(err, document.ErrTooManyPages) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
}

// repair rebuilds each uploaded PDF through qpdf, decrypting it with
// password when one is given. A file qpdf cannot rebuild stays as it was,
// so opening it reports the real trouble (a missing password, say). ok
// reports whether any file was rebuilt.
func (w *DocumentWorker) repair(ctx context.Context, jobID string, inputs []contracts.Input, pdfs [][]byte, password string) (out [][]byte, ok bool) {
	out = make([][]byte, len(pdfs))
	for i, pdf := range pdfs {
		out[i] = pdf
		if kind, ext, _ := contracts.InputMime(inputs[i].Mime); kind != contracts.KindDocument || ext != ".pdf" {
			continue
		}
		fixed, err := qpdf.Repair(ctx, pdf, password)
		if err != nil {
			// qpdf gives up on a file with no trailer at all; pdfcpu may
			// still find its objects.
			var rerr error
			if fixed, rerr = document.Rewrite(ctx, pdf, password); rerr != nil {
				w.log.Warn("repair failed", "job_id", jobID, "file", i+1, "qpdf", err, "pdfcpu", rerr)
				continue
			}
			w.log.Info("repaired with pdfcpu", "job_id", jobID, "file", i+1, "qpdf", err)
		}
		out[i], ok = fixed, true
	}
	if ok {
		w.log.Info("repaired", "job_id", jobID, "files", len(pdfs))
	}
	return out, ok
}

// readFailure marks errors that come from the file being unreadable, keeping
// the more specific encrypted and page-limit causes as they are.
func readFailure(err error) error {
	if errors.Is(err, document.ErrEncrypted) || errors.Is(err, document.ErrWrongPassword) || errors.Is(err, document.ErrTooManyPages) || errors.Is(err, limits.ErrTooManyPixels) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("%w: %w", errUnreadable, err)
}

// pageInfo describes a page made from the upload file.
func pageInfo(previewKey, file string, p document.Page) contracts.PageInfo {
	return contracts.PageInfo{PreviewKey: previewKey, Width: p.Width, Height: p.Height, Rotate: p.Rotate, File: file}
}

// sameInfo describes a page that is still the parent's: its preview and the
// upload it came from are the parent's too.
func sameInfo(parent contracts.PageInfo, p document.Page) contracts.PageInfo {
	return pageInfo(parent.PreviewKey, parent.File, p)
}

// origins is the id of the upload behind each of the pages pdfs, one per
// input, make together. It only labels the pages, so when they cannot be
// told apart the job goes on without: the ids are then empty.
func (w *DocumentWorker) origins(ctx context.Context, jobID string, inputs []contracts.Input, pdfs [][]byte, password string, pages int) []string {
	out := make([]string, 0, pages)
	if len(inputs) == 1 {
		for range pages {
			out = append(out, inputs[0].ID)
		}
		return out
	}
	counts, err := document.Counts(ctx, pdfs, password)
	if err == nil && len(counts) == len(inputs) {
		for i, n := range counts {
			for range n {
				out = append(out, inputs[i].ID)
			}
		}
	}
	if len(out) != pages {
		w.log.Warn("cannot tell which file each page came from", "job_id", jobID, "pages", pages, "counted", len(out), "error", err)
		return make([]string, pages)
	}
	return out
}

func pageKey(prefix string, page int) string {
	return prefix + "pages/" + strconv.Itoa(page) + ".webp"
}

// keyName is the last segment of a result's key. The CDN names a download
// after it, so it carries the file's own name; a slash in that name must not
// open a new level in the bucket.
func keyName(name string) string {
	return strings.NewReplacer("/", "_", "\\", "_").Replace(name)
}

// stem is a file name without its extension, or "document".
func stem(name string) string {
	if s := strings.TrimSuffix(name, path.Ext(name)); s != "" {
		return s
	}
	return "document"
}

func allImages(inputs []contracts.Input) bool {
	for _, in := range inputs {
		if kind, _, _ := contracts.InputMime(in.Mime); kind != contracts.KindImage {
			return false
		}
	}
	return true
}

func mergedName(first string) string {
	name := resultName(first, ".pdf")
	return name[:len(name)-len("-edited.pdf")] + "-merged.pdf"
}

// toPDFs turns every image among the inputs into a one-page PDF and every
// office document into the PDF LibreOffice makes of it, leaving the PDFs as
// they are. converted reports whether anything was.
func (w *DocumentWorker) toPDFs(ctx context.Context, inputs []contracts.Input, data [][]byte) (pdfs [][]byte, converted bool, err error) {
	pdfs = make([][]byte, len(data))
	for i, in := range inputs {
		kind, ext, _ := contracts.InputMime(in.Mime)
		if contracts.IsOffice(in.Mime) {
			if w.office == nil {
				return nil, false, errors.New("no office converter is configured")
			}
			started := time.Now()
			pdf, err := w.office.Convert(ctx, ext, data[i])
			if err != nil {
				return nil, false, fmt.Errorf("file %d: %w", i+1, err)
			}
			w.log.Info("office converted", "ext", ext, "bytes", len(data[i]), "pdf_bytes", len(pdf), "duration_ms", time.Since(started).Milliseconds())
			pdfs[i], converted = pdf, true
			continue
		}
		if kind != contracts.KindImage {
			pdfs[i] = data[i]
			continue
		}
		img, width, height, err := pdfrender.PageImage(ctx, data[i], in.Mime, contracts.MaxImageSide)
		if err != nil {
			return nil, false, readFailure(fmt.Errorf("file %d: %w", i+1, err))
		}
		page, err := document.ImagePage(ctx, img, width, height)
		if err != nil {
			return nil, false, readFailure(fmt.Errorf("file %d: %w", i+1, err))
		}
		pdfs[i], converted = page, true
	}
	return pdfs, converted, nil
}

// output is what an export step made: bytes for a single file, or an
// archive on disk.
type output struct {
	data []byte
	arc  *archive
	name string
	mime string
}

// export makes the download of an export step. The version keeps the
// parent's pages and PDF, so the next edit picks up where the parent was.
func (w *DocumentWorker) export(ctx context.Context, pdf []byte, msg contracts.JobMessage, clock *phases) (contracts.JobResult, error) {
	var (
		out output
		err error
	)
	switch msg.DocStep.Op {
	case contracts.DocSplit:
		out, err = splitOutput(ctx, pdf, msg)
	case contracts.DocImages:
		out, err = imagesOutput(ctx, pdf, msg)
	case contracts.DocProtect:
		var data []byte
		data, err = document.Protect(ctx, pdf, msg.DocStep.Password)
		out = output{data: data, name: stem(msg.SourceName) + "-protected.pdf", mime: "application/pdf"}
	case contracts.DocWord:
		out, err = w.wordOutput(ctx, pdf, msg)
	case contracts.DocPDFA:
		out, err = w.pdfaOutput(ctx, pdf, msg)
	default:
		err = fmt.Errorf("unknown export %q", msg.DocStep.Op)
	}
	if out.arc != nil {
		defer out.arc.discard()
	}
	if err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("process")

	key := msg.OutputPrefix + keyName(out.name)
	size := int64(len(out.data))
	if out.arc != nil {
		if size, err = out.arc.finish(); err != nil {
			return contracts.JobResult{}, err
		}
		err = w.putArchive(ctx, key, out.arc, size, out.name)
	} else {
		err = w.putAll(ctx, object{key, out.data, out.mime, out.name})
	}
	if err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("upload")
	w.log.Info("job phases", "job_id", msg.JobID, "step", msg.DocStep.Op, "pages", len(msg.Pages), "result_bytes", size, clock.attr())

	return contracts.JobResult{
		JobID:           msg.JobID,
		Status:          contracts.StatusSucceeded,
		ResultKey:       key,
		ResultName:      out.name,
		ResultSize:      size,
		ResultMime:      out.mime,
		IntermediateKey: msg.InputKey,
		PreviewKey:      msg.Pages[0].PreviewKey,
		Pages:           msg.Pages,
		FinishedAt:      time.Now().UTC(),
	}, nil
}

// splitOutput cuts the document and zips the parts, each named after the
// pages it holds.
func splitOutput(ctx context.Context, pdf []byte, msg contracts.JobMessage) (output, error) {
	cuts := msg.DocStep.Cuts
	parts, err := document.Split(ctx, pdf, cuts)
	if err != nil {
		return output{}, err
	}
	arc, err := newArchive()
	if err != nil {
		return output{}, err
	}
	base := stem(msg.SourceName)
	out := output{arc: arc, name: base + "-split.zip", mime: "application/zip"}
	start := 1
	for i, part := range parts {
		end := len(msg.Pages)
		if i < len(cuts) {
			end = cuts[i]
		}
		pages := strconv.Itoa(start)
		if end > start {
			pages += "-" + strconv.Itoa(end)
		}
		if err := arc.add(base+"-"+pages+".pdf", part, true); err != nil {
			return out, err
		}
		start = end + 1
	}
	return out, nil
}

// imagesOutput draws the chosen pages as images: one file for one page, a
// ZIP for several.
func imagesOutput(ctx context.Context, pdf []byte, msg contracts.JobMessage) (output, error) {
	step := msg.DocStep
	pages, err := document.Inspect(ctx, pdf)
	if err != nil {
		return output{}, err
	}
	which := step.Select
	if len(which) == 0 {
		which = make([]int, len(pages))
		for i := range which {
			which[i] = i + 1
		}
	}
	upright, err := document.Upright(ctx, pdf, pages)
	if err != nil {
		return output{}, err
	}
	ext, mime := ".jpg", "image/jpeg"
	if step.Format == "png" {
		ext, mime = ".png", "image/png"
	}
	draw := func(page int) ([]byte, error) {
		if page < 1 || page > len(pages) {
			return nil, fmt.Errorf("page %d does not exist", page)
		}
		p := pages[page-1]
		return pdfrender.Export(ctx, upright, page, pdfrender.Size{Width: p.Width, Height: p.Height},
			step.DPI, p.Rotate, step.Format, contracts.MaxImageSide)
	}

	base := stem(msg.SourceName)
	if len(which) == 1 {
		data, err := draw(which[0])
		return output{data: data, name: base + "-page-" + strconv.Itoa(which[0]) + ext, mime: mime}, err
	}

	arc, err := newArchive()
	if err != nil {
		return output{}, err
	}
	out := output{arc: arc, name: base + "-images.zip", mime: "application/zip"}
	width := len(strconv.Itoa(len(pages)))
	for _, page := range which {
		data, err := draw(page)
		if err != nil {
			return out, err
		}
		if err := arc.add(fmt.Sprintf("%s-%0*d%s", base, width, page, ext), data, false); err != nil {
			return out, err
		}
	}
	return out, nil
}

// wordOutput turns the document into a .docx through the docx service.
func (w *DocumentWorker) wordOutput(ctx context.Context, pdf []byte, msg contracts.JobMessage) (output, error) {
	if w.word == nil {
		return output{}, errors.New("no docx service is configured (DOCX_URL)")
	}
	if len(msg.Pages) > contracts.MaxWordPages {
		return output{}, fmt.Errorf("%w: %d pages, at most %d", word.ErrConvert, len(msg.Pages), contracts.MaxWordPages)
	}
	res, err := w.word.Convert(ctx, pdf)
	if err != nil {
		return output{}, err
	}
	if res.Skipped > 0 {
		// Left out of the file: worth knowing how often it happens.
		w.log.Warn("word: pages left out", "job_id", msg.JobID, "pages", res.Pages, "skipped", res.Skipped)
	}
	return output{data: res.Docx, name: stem(msg.SourceName) + ".docx", mime: word.Mime}, nil
}
