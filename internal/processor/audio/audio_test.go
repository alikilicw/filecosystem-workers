package audio

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/alikilicw/filecosystem-workers/internal/contracts"
)

// tone writes seconds of a stereo 440 Hz sine at path, in whatever format
// the extension says.
func tone(t *testing.T, path string, seconds string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration="+seconds,
		"-ac", "2", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make tone: %v: %s", err, out)
	}
}

func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is not installed", bin)
		}
	}
}

func TestProbeAndSourceEncode(t *testing.T) {
	needFFmpeg(t)
	dir := t.TempDir()
	for _, tc := range []struct {
		file   string
		format string
		lossy  bool
	}{
		{"a.mp3", contracts.AudioMP3, true},
		{"a.wav", contracts.AudioWAV, false},
		{"a.flac", contracts.AudioFLAC, false},
		{"a.m4a", contracts.AudioM4A, true},
		{"a.ogg", contracts.AudioOGG, true},
		{"a.opus", contracts.AudioOpus, true},
		{"a.aiff", contracts.AudioWAV, false},
	} {
		path := filepath.Join(dir, tc.file)
		tone(t, path, "3")
		p, err := ProbeFile(context.Background(), path)
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if p.Channels != 2 || p.DurationMs < 2900 || p.DurationMs > 3100 {
			t.Errorf("%s: probe %+v", tc.file, p)
		}
		enc := SourceEncode(p)
		if enc.Format != tc.format {
			t.Errorf("%s: format %s, want %s", tc.file, enc.Format, tc.format)
		}
		if (enc.Bitrate > 0) != tc.lossy || !contracts.AudioBitrateOK(enc.Format, enc.Bitrate) {
			t.Errorf("%s: bitrate %d", tc.file, enc.Bitrate)
		}
	}
}

func TestRenderStepsAndFormats(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()
	in := filepath.Join(dir, "in.wav")
	tone(t, in, "10")

	keep := contracts.AudioStep{Op: contracts.AudioTrim, StartMs: 2000, EndMs: 8000, Mode: contracts.TrimKeep}
	remove := contracts.AudioStep{Op: contracts.AudioTrim, StartMs: 1000, EndMs: 3000, Mode: contracts.TrimRemove}

	for _, tc := range []struct {
		name  string
		steps []contracts.AudioStep
		want  int64
	}{
		{"none", nil, 10000},
		{"keep", []contracts.AudioStep{keep}, 6000},
		{"remove", []contracts.AudioStep{remove}, 8000},
		// Keep 2–8 s (6 s left), then cut 1–3 s of that: 4 s.
		{"chain", []contracts.AudioStep{keep, remove}, 4000},
	} {
		for _, format := range contracts.AudioFormats {
			ext, _, _ := contracts.AudioFormatInfo(format)
			out := filepath.Join(dir, tc.name+ext)
			enc := contracts.AudioEncode{Format: format, Bitrate: contracts.DefaultAudioBitrate(format)}
			if err := Render(ctx, in, out, tc.steps, enc, false); err != nil {
				t.Fatalf("%s %s: %v", tc.name, format, err)
			}
			peaks, ms, err := Peaks(ctx, out)
			if err != nil {
				t.Fatalf("%s %s: peaks: %v", tc.name, format, err)
			}
			// Lossy encoders pad a few tens of milliseconds.
			if ms < tc.want-30 || ms > tc.want+80 {
				t.Errorf("%s %s: %d ms, want %d", tc.name, format, ms, tc.want)
			}
			// lavfi's sine is at 1/8 of full scale, about 22 once mixed to mono.
			if len(peaks) != contracts.AudioPeaks || peaks[len(peaks)/2] < 15 {
				t.Errorf("%s %s: peaks %d, middle %d", tc.name, format, len(peaks), peaks[len(peaks)/2])
			}
			p, err := ProbeFile(ctx, out)
			if err != nil {
				t.Fatalf("%s %s: probe: %v", tc.name, format, err)
			}
			if got := SourceEncode(p).Format; got != format {
				t.Errorf("%s %s: wrote %s", tc.name, format, got)
			}
		}
	}
}

func TestRenderMonoAndBitrate(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()
	in := filepath.Join(dir, "in.wav")
	tone(t, in, "5")
	out := filepath.Join(dir, "out.mp3")
	enc := contracts.AudioEncode{Format: contracts.AudioMP3, Bitrate: 64, Channels: 1, SampleRate: 22050}
	if err := Render(ctx, in, out, nil, enc, false); err != nil {
		t.Fatal(err)
	}
	p, err := ProbeFile(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	if p.Channels != 1 || p.SampleRate != 22050 || p.Bitrate < 60 || p.Bitrate > 68 {
		t.Errorf("probe %+v", p)
	}
}

func TestUnreadable(t *testing.T) {
	needFFmpeg(t)
	path := filepath.Join(t.TempDir(), "x.mp3")
	if err := os.WriteFile(path, []byte("not audio at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeFile(context.Background(), path); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestDownsample(t *testing.T) {
	got := downsample([]uint8{1, 9, 3, 4}, 2)
	if got[0] != 9 || got[1] != 4 {
		t.Errorf("got %v", got)
	}
	short := downsample([]uint8{5}, 3)
	if short[0] != 5 || short[2] != 5 {
		t.Errorf("short %v", short)
	}
}
