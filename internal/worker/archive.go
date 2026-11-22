package worker

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"time"
)

// archive is a ZIP written to a temporary file. A document can export
// hundreds of pages, so the result is built on disk instead of in memory and
// streamed to the bucket from there.
type archive struct {
	file *os.File
	zip  *zip.Writer
}

func newArchive() (*archive, error) {
	f, err := os.CreateTemp("", "document-*.zip")
	if err != nil {
		return nil, fmt.Errorf("create archive: %w", err)
	}
	return &archive{file: f, zip: zip.NewWriter(f)}, nil
}

// add writes one file. Images are compressed already, so they are stored;
// PDFs are deflated.
func (a *archive) add(name string, data []byte, compress bool) error {
	method := zip.Store
	if compress {
		method = zip.Deflate
	}
	w, err := a.zip.CreateHeader(&zip.FileHeader{Name: keyName(name), Method: method, Modified: time.Now()})
	if err != nil {
		return fmt.Errorf("add %s: %w", name, err)
	}
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// finish closes the ZIP and returns its size, ready to be read from the start.
func (a *archive) finish() (int64, error) {
	if err := a.zip.Close(); err != nil {
		return 0, fmt.Errorf("close archive: %w", err)
	}
	info, err := a.file.Stat()
	if err != nil {
		return 0, err
	}
	if _, err := a.file.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// discard removes the temporary file; safe to call more than once.
func (a *archive) discard() {
	_ = a.file.Close()
	_ = os.Remove(a.file.Name())
}

// putArchive stores a finished archive.
func (w *jobIO) putArchive(ctx context.Context, key string, a *archive, size int64, name string) error {
	return w.storage.Put(ctx, key, a.file, size, "application/zip", name)
}
