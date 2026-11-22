package office

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestConvert(t *testing.T) {
	var gotName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/forms/libreoffice/convert" {
			http.NotFound(w, r)
			return
		}
		file, header, err := r.FormFile("files")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotName = header.Filename
		data, _ := io.ReadAll(file)
		switch string(data) {
		case "broken":
			http.Error(w, "LibreOffice failed to process a document", http.StatusBadRequest)
		case "slow":
			time.Sleep(300 * time.Millisecond)
		case "crash":
			http.Error(w, "LibreOffice failed to convert the document", http.StatusInternalServerError)
		case "busy":
			http.Error(w, "too many requests", http.StatusTooManyRequests)
		case "html":
			w.Write([]byte("<html>"))
		default:
			w.Write([]byte("%PDF-1.7 converted"))
		}
	}))
	defer srv.Close()

	c := New(srv.URL+"/", 100*time.Millisecond)
	ctx := context.Background()

	pdf, err := c.Convert(ctx, ".docx", []byte("hello"))
	if err != nil || string(pdf) != "%PDF-1.7 converted" {
		t.Fatalf("convert: %q, %v", pdf, err)
	}
	if gotName != "document.docx" {
		t.Errorf("file name %q", gotName)
	}

	for input, wantConvert := range map[string]bool{"broken": true, "crash": true, "slow": true, "busy": false, "html": false} {
		_, err := c.Convert(ctx, ".xlsx", []byte(input))
		if err == nil {
			t.Errorf("%s: no error", input)
			continue
		}
		if errors.Is(err, ErrConvert) != wantConvert {
			t.Errorf("%s: ErrConvert = %v, want %v (%v)", input, !wantConvert, wantConvert, err)
		}
	}

	if _, err := c.Convert(ctx, "docx", nil); err == nil {
		t.Error("extension without a dot accepted")
	}
	if _, err := c.Convert(ctx, `.d"ocx`, nil); err == nil {
		t.Error("quote in extension accepted")
	}
}
