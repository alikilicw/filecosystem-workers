package image

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"
	"time"

	"github.com/alikilicw/filecosystem-workers/internal/contracts"
	"github.com/alikilicw/filecosystem-workers/internal/processor/limits"
)

// hugePNG is a PNG whose header claims side x side pixels. Its data is cut
// short: the size must be refused before any of it is read.
func hugePNG(side uint32) []byte {
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(name string, data []byte) {
		body := append([]byte(name), data...)
		_ = binary.Write(&out, binary.BigEndian, uint32(len(data)))
		out.Write(body)
		_ = binary.Write(&out, binary.BigEndian, crc32.ChecksumIEEE(body))
	}
	header := binary.BigEndian.AppendUint32(nil, side)
	header = binary.BigEndian.AppendUint32(header, side)
	chunk("IHDR", append(header, 8, 2, 0, 0, 0))
	var data bytes.Buffer
	z := zlib.NewWriter(&data)
	_, _ = z.Write(make([]byte, 1024))
	_ = z.Close()
	chunk("IDAT", data.Bytes())
	chunk("IEND", nil)
	return out.Bytes()
}

func TestHugeImageIsRefusedBeforeDecoding(t *testing.T) {
	started := time.Now()
	_, err := testProcessor.Source(context.Background(), hugePNG(16000), "image/png")
	if !errors.Is(err, limits.ErrTooManyPixels) {
		t.Fatalf("err = %v", err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestResizeCannotMakeAHugeImage(t *testing.T) {
	src := sourceOf(t, source(t, 40, 40), "image/png")
	step := &contracts.ImageStep{Op: contracts.StepResize, Width: 16384, Height: 16384}
	if _, err := testProcessor.Edit(context.Background(), src.Intermediate, nil, step, src.Encode); !errors.Is(err, limits.ErrTooManyPixels) {
		t.Fatalf("err = %v", err)
	}
}

func TestExpiredJobStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	data := source(t, 40, 40)
	if _, err := testProcessor.Source(ctx, data, "image/png"); !errors.Is(err, context.Canceled) {
		t.Errorf("source: %v", err)
	}
	src := sourceOf(t, data, "image/png")
	if _, err := testProcessor.Edit(ctx, src.Intermediate, nil, nil, src.Encode); !errors.Is(err, context.Canceled) {
		t.Errorf("edit: %v", err)
	}
}
