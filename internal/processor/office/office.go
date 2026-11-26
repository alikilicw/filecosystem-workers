// Package office converts office documents (Word, Excel, PowerPoint and their
// OpenDocument kin) and web pages to PDF. The conversion itself is
// LibreOffice's, or Chromium's for a web page, run by a Gotenberg container
// next to the worker; this package is its HTTP client.
// LibreOffice stays out of the worker's process and image, so a document that
// hangs or crashes it takes down a container Gotenberg restarts, not a job
// consumer.
package office

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

// ErrConvert means the document could not be converted: it is damaged,
// password protected, or too big to finish in time. It is about the file,
// not the service.
var ErrConvert = errors.New("office document could not be converted")

// maxPDFBytes caps what is read back. A converted PDF is rarely larger than
// its source; a response bigger than this is not one the editor could open.
const maxPDFBytes = 256 << 20

// Client converts through one Gotenberg instance.
type Client struct {
	base string
	http *http.Client
}

// New returns a client for the Gotenberg at baseURL. timeout bounds one
// conversion, on top of the job's own deadline.
func New(baseURL string, timeout time.Duration) *Client {
	return &Client{
		base: strings.TrimRight(baseURL, "/"),
		http: &http.Client{Timeout: timeout},
	}
}

// Convert turns one document into a PDF. ext is the document's extension
// with its dot (".docx"): LibreOffice picks its import filter by it. An
// ".html" file is printed by Chromium instead, on A4 with its backgrounds.
// Chromium is set up (in the compose file) to load nothing but the uploaded
// file and to run no scripts, so a page cannot reach out of the container.
func (c *Client) Convert(ctx context.Context, ext string, data []byte) ([]byte, error) {
	if !strings.HasPrefix(ext, ".") || strings.ContainsAny(ext, `/\"`) {
		return nil, fmt.Errorf("office: bad extension %q", ext)
	}
	if ext == ".xlsx" {
		data = prepareXLSX(data)
	}

	endpoint, filename := c.base+"/forms/libreoffice/convert", "document"+ext
	fields := map[string]string{}
	if ext == ".html" {
		// Gotenberg prints the file named index.html.
		endpoint, filename = c.base+"/forms/chromium/convert/html", "index.html"
		fields = map[string]string{
			"paperWidth":      "8.27",
			"paperHeight":     "11.69",
			"printBackground": "true",
			// A page that sets its own print size (@page) gets it.
			"preferCssPageSize": "true",
		}
	}

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := form.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="files"; filename="`+filename+`"`)
	header.Set("Content-Type", "application/octet-stream")
	part, err := form.CreatePart(header)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())

	res, err := c.http.Do(req)
	if err != nil {
		// The client's own timeout is the document taking too long; any
		// other transport error is the service being unreachable.
		var timeout interface{ Timeout() bool }
		if ctx.Err() == nil && errors.As(err, &timeout) && timeout.Timeout() {
			return nil, fmt.Errorf("%w: timed out", ErrConvert)
		}
		return nil, fmt.Errorf("office: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		msg := strings.TrimSpace(string(detail))
		// Gotenberg cannot tell a damaged file from its own trouble: a
		// document LibreOffice chokes on comes back as a 500 that blames
		// resources, a password-protected one as a 400, a slow one as a 503.
		// So every answer counts as the file failing, except the ones that
		// can only be the setup (a route that is off, auth) or load (a full
		// queue), which are worth an operator's attention instead.
		switch res.StatusCode {
		case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
			return nil, fmt.Errorf("office: gotenberg answered %d %s", res.StatusCode, msg)
		}
		return nil, fmt.Errorf("%w: %d %s", ErrConvert, res.StatusCode, msg)
	}

	pdf, err := io.ReadAll(io.LimitReader(res.Body, maxPDFBytes+1))
	if err != nil {
		return nil, fmt.Errorf("office: read: %w", err)
	}
	if len(pdf) > maxPDFBytes {
		return nil, fmt.Errorf("%w: the PDF is larger than %d bytes", ErrConvert, maxPDFBytes)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return nil, fmt.Errorf("office: gotenberg did not answer with a PDF")
	}
	return pdf, nil
}
