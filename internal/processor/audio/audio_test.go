package audio

import (
	"context"
	"errors"
	"math"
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
			if err := Render(ctx, Source{Path: in}, out, tc.steps, enc, false); err != nil {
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
	if err := Render(ctx, Source{Path: in}, out, nil, enc, false); err != nil {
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

func TestNormalizeAndGain(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()
	in := filepath.Join(dir, "in.wav")
	tone(t, in, "6")

	before, err := Measure(ctx, Source{Path: in}, nil)
	if err != nil {
		t.Fatal(err)
	}
	gain := NormalizeGain(before, contracts.DefaultAudioLufs)
	if gain <= 0 {
		t.Fatalf("a quiet tone at %.1f LUFS got gain %.1f", before.IntegratedLufs, gain)
	}

	step := contracts.AudioStep{Op: contracts.AudioVolume, Mode: contracts.VolumeNormalize, TargetLufs: contracts.DefaultAudioLufs, GainDb: gain, Measured: true}
	out := filepath.Join(dir, "loud.wav")
	if err := Render(ctx, Source{Path: in}, out, []contracts.AudioStep{step}, contracts.AudioEncode{Format: contracts.AudioWAV}, false); err != nil {
		t.Fatal(err)
	}
	after, err := Measure(ctx, Source{Path: out}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(after.IntegratedLufs-contracts.DefaultAudioLufs) > 1 {
		t.Errorf("normalized to %.1f LUFS, want about %d", after.IntegratedLufs, contracts.DefaultAudioLufs)
	}
	// The limiter keeps the peaks under full scale.
	if after.TruePeakDb > 0 {
		t.Errorf("true peak %.1f dB", after.TruePeakDb)
	}

	// The measurement sees the steps before it: a 20 dB cut first reads 20 dB quieter.
	cut := contracts.AudioStep{Op: contracts.AudioVolume, Mode: contracts.VolumeGain, GainDb: -20}
	quieter, err := Measure(ctx, Source{Path: in}, []contracts.AudioStep{cut})
	if err != nil {
		t.Fatal(err)
	}
	if d := before.IntegratedLufs - quieter.IntegratedLufs; math.Abs(d-20) > 0.5 {
		t.Errorf("after -20 dB the level fell by %.1f", d)
	}

	silence := filepath.Join(dir, "silence.wav")
	if b, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "anullsrc=d=2", silence).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	l, err := Measure(ctx, Source{Path: silence}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if g := NormalizeGain(l, -14); g != 0 {
		t.Errorf("silence got gain %.1f", g)
	}
}

func TestFade(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()
	in := filepath.Join(dir, "in.wav")
	tone(t, in, "10")
	fade := contracts.AudioStep{Op: contracts.AudioFade, FadeInMs: 3000, FadeOutMs: 3000, StartMs: 7000}
	out := filepath.Join(dir, "out.wav")
	if err := Render(ctx, Source{Path: in}, out, []contracts.AudioStep{fade}, contracts.AudioEncode{Format: contracts.AudioWAV}, false); err != nil {
		t.Fatal(err)
	}
	peaks, ms, err := Peaks(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	if ms < 9970 || ms > 10030 {
		t.Errorf("%d ms", ms)
	}
	n := len(peaks)
	first, middle, last := peaks[n/100], peaks[n/2], peaks[n-n/100-1]
	if first >= middle/3 || last >= middle/3 {
		t.Errorf("not faded: start %d, middle %d, end %d", first, middle, last)
	}
}

// lavfi writes a file from a lavfi graph: for tones with gaps in them.
func lavfi(t *testing.T, path, graph string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", graph, path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lavfi: %v: %s", err, out)
	}
}

func probeOf(t *testing.T, path string) Probe {
	t.Helper()
	p, err := ProbeFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSpeedPitchDenoiseSilence(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()
	in := filepath.Join(dir, "in.wav")
	tone(t, in, "10")
	src := Source{Path: in, Probe: probeOf(t, in)}

	// Tone 2 s, silence 3 s, tone 2 s, silence 1 s.
	gappy := filepath.Join(dir, "gappy.wav")
	lavfi(t, gappy, "sine=frequency=440:sample_rate=44100:duration=8,volume='if(between(t,2,5)+gte(t,7),0,1)':eval=frame")
	silent := filepath.Join(dir, "silent.wav")
	lavfi(t, silent, "anullsrc=r=44100:cl=stereo:d=3")

	for _, tc := range []struct {
		name     string
		src      Source
		step     contracts.AudioStep
		min, max int64
	}{
		{"faster", src, contracts.AudioStep{Op: contracts.AudioSpeed, Mode: contracts.SpeedTempo, Factor: 1.25}, 7950, 8080},
		{"slower like a record", src, contracts.AudioStep{Op: contracts.AudioSpeed, Mode: contracts.SpeedRate, Factor: 0.8}, 12450, 12580},
		{"pitch up", src, contracts.AudioStep{Op: contracts.AudioPitch, Semitones: 3}, 9950, 10080},
		{"denoise", src, contracts.AudioStep{Op: contracts.AudioDenoise, Mode: contracts.DenoiseStrong}, 9950, 10080},
		// Both tones, 300 ms of the 3 s pause, and 150 ms of the second of
		// silence at the end.
		{"silence", Source{Path: gappy, Probe: probeOf(t, gappy)},
			contracts.AudioStep{Op: contracts.AudioSilence, ThresholdDb: -45, MinSilenceMs: 500, KeepMs: 300}, 4200, 4900},
	} {
		out := filepath.Join(dir, tc.name+".wav")
		if err := Render(ctx, tc.src, out, []contracts.AudioStep{tc.step}, contracts.AudioEncode{Format: contracts.AudioWAV}, false); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		peaks, ms, err := Peaks(ctx, out)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ms < tc.min || ms > tc.max {
			t.Errorf("%s: %d ms, want %d–%d", tc.name, ms, tc.min, tc.max)
		}
		if peaks[len(peaks)/4] < 10 {
			t.Errorf("%s: no sound left a quarter in (%d)", tc.name, peaks[len(peaks)/4])
		}
	}

	// All silence: nothing, or next to nothing, is left.
	out := filepath.Join(dir, "none.wav")
	step := contracts.AudioStep{Op: contracts.AudioSilence, ThresholdDb: -45, MinSilenceMs: 500, KeepMs: 200}
	if err := Render(ctx, Source{Path: silent, Probe: probeOf(t, silent)}, out, []contracts.AudioStep{step}, contracts.AudioEncode{Format: contracts.AudioWAV}, false); err != nil {
		t.Fatal(err)
	}
	if _, ms, err := Peaks(ctx, out); err == nil && ms > 400 {
		t.Errorf("silence kept %d ms", ms)
	}
}

func TestJoin(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()
	a := filepath.Join(dir, "a.wav")
	tone(t, a, "10")
	// Another rate, mono, and another format: all brought to the first's.
	b := filepath.Join(dir, "b.mp3")
	lavfi(t, b, "sine=frequency=660:sample_rate=22050:duration=3")
	c := filepath.Join(dir, "c.flac")
	tone(t, c, "4")
	src := Source{Path: a, Probe: probeOf(t, a), Joined: []Joined{{b, probeOf(t, b)}, {c, probeOf(t, c)}}}

	for _, tc := range []struct {
		name     string
		steps    []contracts.AudioStep
		min, max int64
	}{
		{"end to end", []contracts.AudioStep{{Op: contracts.AudioJoin, Files: []string{"b", "c"}}}, 16950, 17150},
		// 1 s into each: 17 less 2.
		{"crossfade", []contracts.AudioStep{{Op: contracts.AudioJoin, Files: []string{"b", "c"}, CrossfadeMs: 1000}}, 14950, 15150},
		// Each held to half its file: 1.5 s into b, 2 s into c.
		{"crossfade held to half", []contracts.AudioStep{{Op: contracts.AudioJoin, Files: []string{"b", "c"}, CrossfadeMs: 5000}}, 13450, 13650},
		// Two joins in a chain each take their own file, with a trim between.
		{"two joins", []contracts.AudioStep{
			{Op: contracts.AudioJoin, Files: []string{"b"}},
			{Op: contracts.AudioTrim, StartMs: 0, EndMs: 5000, Mode: contracts.TrimKeep},
			{Op: contracts.AudioJoin, Files: []string{"c"}},
		}, 8950, 9150},
	} {
		out := filepath.Join(dir, tc.name+".mp3")
		enc := contracts.AudioEncode{Format: contracts.AudioMP3, Bitrate: 192}
		if err := Render(ctx, src, out, tc.steps, enc, false); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_, ms, err := Peaks(ctx, out)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ms < tc.min || ms > tc.max {
			t.Errorf("%s: %d ms, want %d–%d", tc.name, ms, tc.min, tc.max)
		}
		if p := probeOf(t, out); p.Channels != 2 || p.SampleRate != 44100 {
			t.Errorf("%s: %d ch at %d Hz", tc.name, p.Channels, p.SampleRate)
		}
	}

	// Normalizing after a join measures the joined audio.
	steps := []contracts.AudioStep{{Op: contracts.AudioJoin, Files: []string{"b"}}}
	if _, err := Measure(ctx, src, steps); err != nil {
		t.Fatal(err)
	}
}
