// Package word turns PDFs into Word documents. The conversion is done by the
// docx service (filecosystem-docx, Python) in a container next to the worker;
// this package is its HTTP client. Like LibreOffice behind Gotenberg, the
// converter stays out of the worker's process: a PDF that hangs or crashes
// it costs one of the service's child processes, not a job consumer.
package word

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Mime is the content type of a .docx file.
const Mime = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

// ErrConvert means the PDF could not be converted: it is damaged, has too
// many pages, or took too long. It is about the file, not the service.
var ErrConvert = errors.New("PDF could not be turned into a Word file")

// maxDocxBytes caps what is read back. A .docx holds the PDF's images, so
// it is about as large as the PDF at most.
const maxDocxBytes = 256 << 20

// Client converts through one docx service.
type Client struct {
	endpoint string
	http     *http.Client
}

// New returns a client for the service at baseURL. timeout bounds one
// conversion, on top of the job's own deadline.
func New(baseURL string, timeout time.Duration) *Client {
	return &Client{
		endpoint: strings.TrimRight(baseURL, "/") + "/convert",
		http:     &http.Client{Timeout: timeout},
	}
}

// Result is a converted document.
type Result struct {
	Docx []byte
	// Pages is how many pages the PDF had; Skipped how many of them the
	// converter could not lay out and left out of the file.
	Pages, Skipped int
}

// Convert turns a PDF into a .docx.
func (c *Client) Convert(ctx context.Context, pdf []byte) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(pdf))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/pdf")

	res, err := c.http.Do(req)
	if err != nil {
		var timeout interface{ Timeout() bool }
		if ctx.Err() == nil && errors.As(err, &timeout) && timeout.Timeout() {
			return Result{}, fmt.Errorf("%w: timed out", ErrConvert)
		}
		return Result{}, fmt.Errorf("word: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		var failure struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
		}
		detail, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		_ = json.Unmarshal(detail, &failure)
		switch res.StatusCode {
		case http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
			// The file's fault: damaged, too long, too slow.
			return Result{}, fmt.Errorf("%w: %s %s", ErrConvert, failure.Code, failure.Detail)
		}
		// Busy (429), missing route, or the service's own trouble: an
		// operator's matter, and the job may succeed when retried.
		return Result{}, fmt.Errorf("word: service answered %d %s", res.StatusCode, strings.TrimSpace(string(detail)))
	}

	docx, err := io.ReadAll(io.LimitReader(res.Body, maxDocxBytes+1))
	if err != nil {
		return Result{}, fmt.Errorf("word: read: %w", err)
	}
	if len(docx) > maxDocxBytes {
		return Result{}, fmt.Errorf("%w: the Word file is larger than %d bytes", ErrConvert, maxDocxBytes)
	}
	if !bytes.HasPrefix(docx, []byte("PK\x03\x04")) {
		return Result{}, fmt.Errorf("word: the service did not answer with a .docx")
	}
	pages, _ := strconv.Atoi(res.Header.Get("X-Pages"))
	skipped, _ := strconv.Atoi(res.Header.Get("X-Skipped-Pages"))
	return Result{Docx: docx, Pages: pages, Skipped: skipped}, nil
}
