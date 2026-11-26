// Package qpdf runs the qpdf command (Apache-2.0) for the two things pdfcpu
// does not do: rebuilding a damaged PDF, and drawing form fields and
// annotations into the page content. qpdf reads damaged files the way
// viewers do, recovering the objects it can find when the cross-reference
// table is wrong or missing, and writes a clean file.
package qpdf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrUnrecoverable means qpdf could not make a PDF of the file at all.
var ErrUnrecoverable = errors.New("qpdf could not recover the PDF")

// Repair rewrites pdf, rebuilding what is damaged. password, when set, opens
// an encrypted file, and the result is written without encryption.
func Repair(ctx context.Context, pdf []byte, password string) ([]byte, error) {
	var args []string
	if password != "" {
		// Read from stdin, so the password is never on a command line.
		args = append(args, "--password-file=-", "--decrypt")
	}
	return run(ctx, pdf, password, args...)
}

// Flatten draws every form field and annotation that has an appearance
// into its page, then drops it, so it can no longer be filled in or changed.
// Fields whose appearance the filling program left to the viewer
// (NeedAppearances) get one generated first.
func Flatten(ctx context.Context, pdf []byte) ([]byte, error) {
	return run(ctx, pdf, "", "--generate-appearances", "--flatten-annotations=all")
}

// GenerateAppearances gives form fields whose appearance the filling program
// left to the viewer (NeedAppearances) one of their own, keeping them fields.
// It changes nothing in a file that needs none.
func GenerateAppearances(ctx context.Context, pdf []byte) ([]byte, error) {
	return run(ctx, pdf, "", "--generate-appearances")
}

func run(ctx context.Context, pdf []byte, stdin string, args ...string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "qpdf-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in.pdf"), filepath.Join(dir, "out.pdf")
	if err := os.WriteFile(in, pdf, 0o600); err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, "qpdf", append(append([]string{}, args...), in, out)...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	// Exit status 3 is success with warnings, which is what repairing a
	// damaged file always reports.
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 3) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("%w: %s", ErrUnrecoverable, firstLine(stderr.String()))
		}
		return nil, fmt.Errorf("qpdf: %w", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("%w: no output", ErrUnrecoverable)
	}
	return data, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
