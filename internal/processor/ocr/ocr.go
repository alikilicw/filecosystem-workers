// Package ocr makes scanned PDF pages searchable. Each page that draws no
// text of its own is rendered as the reader sees it, read by Tesseract, and
// given an invisible text layer laid exactly over it: the page looks the
// same, but its words can be found, selected and copied.
//
// Tesseract runs as a command (tesseract-ocr in the worker image), one page
// at a time, writing a text-only PDF page whose size is the image's at the
// resolution it is told; that page is the layer.
package ocr

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/alikilicw/filecosystem-workers/internal/processor/document"
	"github.com/alikilicw/filecosystem-workers/internal/processor/pdfrender"
)

const (
	// dpi is what pages are rendered at for reading: Tesseract does best
	// with text around 10 pixels high or more, which 300 dpi gives body text.
	dpi = 300
	// maxSide keeps a poster-sized page from becoming a huge image.
	maxSide = 7000
)

// Languages Tesseract has data for in the worker image, by the names the
// API uses (Tesseract's own).
var Languages = []string{"tur", "eng"}

// ErrNothingToRead means every page already has text, so there is nothing
// for OCR to add.
var ErrNothingToRead = errors.New("every page already has text")

// Options say how to read.
type Options struct {
	// Langs are Tesseract language names, at least one.
	Langs []string
	// Force reads pages that already draw text too.
	Force bool
}

// Result is the document with its text layers, and which pages (1-based)
// were read.
type Result struct {
	PDF  []byte
	Read []int
}

// Run reads the pages of pdf (pages as document.Inspect lists them) that
// need it and lays their text over them.
func Run(ctx context.Context, pdf []byte, pages []document.Page, opts Options) (Result, error) {
	if len(opts.Langs) == 0 {
		return Result{}, errors.New("no language to read")
	}
	for _, lang := range opts.Langs {
		if !known(lang) {
			return Result{}, fmt.Errorf("unknown language %q", lang)
		}
	}
	hasText, err := document.TextPages(ctx, pdf)
	if err != nil {
		return Result{}, err
	}
	if len(hasText) != len(pages) {
		return Result{}, fmt.Errorf("document has %d pages, want %d", len(hasText), len(pages))
	}
	var targets []int
	for i, text := range hasText {
		if opts.Force || !text {
			targets = append(targets, i+1)
		}
	}
	if len(targets) == 0 {
		return Result{}, ErrNothingToRead
	}

	upright, err := document.Upright(ctx, pdf, pages)
	if err != nil {
		return Result{}, err
	}
	dir, err := os.MkdirTemp("", "ocr-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)

	layers := make(map[int][]byte, len(targets))
	for _, nr := range targets {
		p := pages[nr-1]
		size := pdfrender.Size{Width: p.Width, Height: p.Height}
		res := resolution(size)
		// Rendered turned as the reader sees it, so lines run left to right.
		img, err := pdfrender.Export(ctx, upright, nr, size, res, p.Rotate, "png", maxSide)
		if err != nil {
			return Result{}, fmt.Errorf("page %d: %w", nr, err)
		}
		layer, err := read(ctx, dir, nr, img, res, opts.Langs)
		if err != nil {
			return Result{}, fmt.Errorf("page %d: %w", nr, err)
		}
		layers[nr] = layer
	}

	out, err := document.Overlay(ctx, pdf, layers)
	if err != nil {
		return Result{}, err
	}
	return Result{PDF: out, Read: targets}, nil
}

func known(lang string) bool {
	for _, l := range Languages {
		if l == lang {
			return true
		}
	}
	return false
}

// resolution is the dpi a page is rendered at: dpi, unless that would make
// its long side longer than maxSide pixels. Export caps it the same way; the
// number is needed here too, since Tesseract must be told it to size its
// page right.
func resolution(s pdfrender.Size) int {
	long := math.Max(s.Width, s.Height)
	if long <= 0 {
		return dpi
	}
	return max(1, min(dpi, int(math.Floor(maxSide*72/long))))
}

// read runs Tesseract on one page image and returns its text-only PDF page.
func read(ctx context.Context, dir string, nr int, img []byte, res int, langs []string) ([]byte, error) {
	in := filepath.Join(dir, "page-"+strconv.Itoa(nr)+".png")
	base := filepath.Join(dir, "page-"+strconv.Itoa(nr))
	if err := os.WriteFile(in, img, 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(in)
	cmd := exec.CommandContext(ctx, "tesseract", in, base,
		"-l", strings.Join(langs, "+"),
		"--dpi", strconv.Itoa(res),
		"-c", "textonly_pdf=1",
		"pdf")
	// One thread per page: the worker already runs jobs side by side.
	cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("tesseract: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	out := base + ".pdf"
	defer os.Remove(out)
	return os.ReadFile(out)
}
