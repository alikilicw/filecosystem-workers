package qpdf

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"os/exec"
	"regexp"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func conf() *model.Configuration {
	c := model.NewStatelessConfiguration()
	c.ValidationMode = model.ValidationRelaxed
	c.Offline = true
	// A classic cross-reference table, so the test can break it.
	c.WriteXRefStream, c.WriteObjectStream = false, false
	return c
}

func samplePDF(t *testing.T) []byte {
	t.Helper()
	if _, err := exec.LookPath("qpdf"); err != nil {
		t.Skip("qpdf is not installed")
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	imp, err := api.Import("formsize:A4, position:c", types.POINTS)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := api.ImportImages(context.Background(), nil, &out, []io.Reader{&img, bytes.NewReader(img.Bytes())}, imp, conf()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func pages(t *testing.T, pdf []byte) int {
	t.Helper()
	n, err := api.PageCount(context.Background(), bytes.NewReader(pdf), conf())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return n
}

func TestRepairBrokenXRef(t *testing.T) {
	pdf := samplePDF(t)
	// Point startxref at nothing: the file no longer says where its index is.
	wrong := regexp.MustCompile(`startxref\s+\d+`)
	broken := wrong.ReplaceAll(pdf, []byte("startxref\n999999"))
	fixed, err := Repair(context.Background(), broken, "")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(fixed, []byte("startxref\n999999")) {
		t.Error("the index pointer was not rebuilt")
	}
	if n := pages(t, fixed); n != 2 {
		t.Errorf("repaired file has %d pages, want 2", n)
	}

	// Cut off before its table and trailer, qpdf has nothing to start from;
	// the worker falls back to pdfcpu then (document.Rewrite).
	at := regexp.MustCompile(`(?m)^xref\s`).FindIndex(pdf)
	if _, err := Repair(context.Background(), pdf[:at[0]], ""); !errors.Is(err, ErrUnrecoverable) {
		t.Errorf("no trailer: %v", err)
	}
}

func TestRepairDecrypts(t *testing.T) {
	pdf := samplePDF(t)
	c := conf()
	c.UserPW, c.OwnerPW = "secret", "secret"
	c.EncryptUsingAES, c.EncryptKeyLength = true, 256
	var enc bytes.Buffer
	if err := api.Encrypt(context.Background(), bytes.NewReader(pdf), &enc, c); err != nil {
		t.Fatal(err)
	}

	if _, err := Repair(context.Background(), enc.Bytes(), "wrong"); !errors.Is(err, ErrUnrecoverable) {
		t.Errorf("wrong password: %v", err)
	}
	fixed, err := Repair(context.Background(), enc.Bytes(), "secret")
	if err != nil {
		t.Fatal(err)
	}
	if n := pages(t, fixed); n != 2 {
		t.Errorf("decrypted file has %d pages", n)
	}
}

func TestRepairGarbage(t *testing.T) {
	samplePDF(t)
	if _, err := Repair(context.Background(), []byte("not a pdf"), ""); !errors.Is(err, ErrUnrecoverable) {
		t.Errorf("garbage: %v", err)
	}
}
