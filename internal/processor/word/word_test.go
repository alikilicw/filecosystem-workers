package word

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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/convert" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		switch string(body) {
		case "%PDF-ok":
			w.Header().Set("X-Pages", "3")
			w.Header().Set("X-Skipped-Pages", "1")
			w.Write([]byte("PK\x03\x04docx"))
		case "%PDF-long":
			w.WriteHeader(http.StatusUnprocessableEntity)
			w.Write([]byte(`{"code":"too_many_pages","detail":"80 pages, at most 50"}`))
		case "%PDF-busy":
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"code":"busy"}`))
		case "%PDF-html":
			w.Write([]byte("<html>"))
		case "%PDF-slow":
			time.Sleep(300 * time.Millisecond)
			w.Write([]byte("PK\x03\x04"))
		}
	}))
	defer srv.Close()
	c := New(srv.URL+"/", 100*time.Millisecond)
	ctx := context.Background()

	got, err := c.Convert(ctx, []byte("%PDF-ok"))
	if err != nil || string(got.Docx) != "PK\x03\x04docx" || got.Pages != 3 || got.Skipped != 1 {
		t.Fatalf("ok: %+v %v", got, err)
	}
	for body, wantConvert := range map[string]bool{
		"%PDF-long": true,  // the file's fault
		"%PDF-slow": true,  // too slow counts as the file's
		"%PDF-busy": false, // the service's
		"%PDF-html": false,
	} {
		_, err := c.Convert(ctx, []byte(body))
		if err == nil {
			t.Fatalf("%s: no error", body)
		}
		if errors.Is(err, ErrConvert) != wantConvert {
			t.Errorf("%s: ErrConvert = %v, want %v (%v)", body, !wantConvert, wantConvert, err)
		}
	}
}
