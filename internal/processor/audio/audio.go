// Package audio runs ffmpeg and ffprobe for the audio worker: it measures a
// file, draws its waveform, and writes a version from the original with a
// chain of edits applied. Every version is made from the original in one
// decode and one encode, so a chain of edits never loses quality step by
// step the way re-encoding the previous version would.
package audio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"github.com/alikilicw/filecosystem-workers/internal/contracts"
)

// ErrUnreadable means the file has no audio stream ffmpeg can decode.
var ErrUnreadable = errors.New("unreadable audio")

// Probe is what ffprobe reports about a file's first audio stream.
type Probe struct {
	Codec      string
	SampleRate int
	Channels   int
	// Bitrate is in kbit/s, 0 when the file does not say.
	Bitrate    int
	DurationMs int64
	// HighDepth is a lossless stream with more than 16 bits per sample,
	// which a WAV keeps at 24.
	HighDepth bool
}

type probeOutput struct {
	Streams []struct {
		CodecName        string `json:"codec_name"`
		SampleRate       string `json:"sample_rate"`
		Channels         int    `json:"channels"`
		BitRate          string `json:"bit_rate"`
		Duration         string `json:"duration"`
		SampleFmt        string `json:"sample_fmt"`
		BitsPerRawSample string `json:"bits_per_raw_sample"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
		BitRate  string `json:"bit_rate"`
	} `json:"format"`
}

// ProbeFile measures the first audio stream of a file.
func ProbeFile(ctx context.Context, path string) (Probe, error) {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name,sample_rate,channels,bit_rate,duration,sample_fmt,bits_per_raw_sample:format=duration,bit_rate",
		"-of", "json",
		path,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return Probe{}, ctx.Err()
		}
		return Probe{}, fmt.Errorf("%w: %s", ErrUnreadable, firstLine(stderr.String()))
	}
	var out probeOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return Probe{}, fmt.Errorf("decode ffprobe output: %w", err)
	}
	if len(out.Streams) == 0 {
		return Probe{}, fmt.Errorf("%w: no audio stream", ErrUnreadable)
	}
	s := out.Streams[0]
	p := Probe{
		Codec:      s.CodecName,
		SampleRate: atoi(s.SampleRate),
		Channels:   s.Channels,
	}
	bitrate := atoi(s.BitRate)
	if bitrate == 0 {
		bitrate = atoi(out.Format.BitRate)
	}
	p.Bitrate = (bitrate + 500) / 1000
	duration := s.Duration
	if parseSeconds(duration) == 0 {
		duration = out.Format.Duration
	}
	p.DurationMs = int64(parseSeconds(duration) * 1000)
	bits := atoi(s.BitsPerRawSample)
	switch {
	case bits > 16:
		p.HighDepth = true
	case strings.HasPrefix(s.CodecName, "pcm_") && bits == 0:
		// PCM leaves bits_per_raw_sample out; the codec name says it.
		p.HighDepth = !strings.Contains(s.CodecName, "16") && !strings.Contains(s.CodecName, "8")
	}
	return p, nil
}

// SourceEncode is how a version made from this file is written unless the
// user says otherwise: the file's own format and bitrate, or the nearest the
// workers can write.
func SourceEncode(p Probe) contracts.AudioEncode {
	format := contracts.AudioMP3
	switch {
	case p.Codec == "mp3":
		format = contracts.AudioMP3
	case p.Codec == "aac":
		format = contracts.AudioM4A
	case p.Codec == "alac", p.Codec == "flac":
		format = contracts.AudioFLAC
	case strings.HasPrefix(p.Codec, "pcm_"):
		format = contracts.AudioWAV
	case p.Codec == "vorbis":
		format = contracts.AudioOGG
	case p.Codec == "opus":
		format = contracts.AudioOpus
	}
	enc := contracts.AudioEncode{Format: format}
	if !contracts.AudioLossless(format) {
		if p.Bitrate > 0 {
			enc.Bitrate = contracts.NearestAudioBitrate(format, p.Bitrate)
		} else {
			enc.Bitrate = contracts.DefaultAudioBitrate(format)
		}
	}
	return enc
}

// Playable reports whether every current browser plays a format, so the
// version itself can be the preview.
func Playable(format string) bool {
	switch format {
	case contracts.AudioMP3, contracts.AudioM4A, contracts.AudioWAV, contracts.AudioFLAC:
		return true
	}
	return false
}

// Source is what a version is made from: the original, and the files the
// chain's join steps add after it, in chain order. A probe left empty is
// read as unknown: a join then writes 44.1 kHz stereo.
type Source struct {
	Path  string
	Probe Probe
	// Joined are ffmpeg's inputs 1, 2, ... in the order the join steps
	// take them.
	Joined []Joined
}

// Joined is one file a join step adds.
type Joined struct {
	Path  string
	Probe Probe
}

// inputArgs are the -i arguments for every file of the source.
func (src Source) inputArgs() []string {
	args := []string{"-i", src.Path}
	for _, j := range src.Joined {
		args = append(args, "-i", j.Path)
	}
	return args
}

// Render writes the version at out from the source: the steps in order,
// then the encoding. highDepth keeps a WAV at 24 bits.
func Render(ctx context.Context, src Source, out string, steps []contracts.AudioStep, enc contracts.AudioEncode, highDepth bool) error {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-y"}
	args = append(args, src.inputArgs()...)
	if graph := filterGraph(src, steps); graph != "" {
		args = append(args, "-filter_complex", graph, "-map", "[out]")
	} else {
		args = append(args, "-map", "0:a:0")
	}
	// Tags (title, artist) carry over; cover art, a video stream, does not.
	args = append(args, "-map_metadata", "0")
	codec, err := codecArgs(enc, highDepth)
	if err != nil {
		return err
	}
	args = append(args, codec...)
	args = append(args, out)
	return run(ctx, args)
}

// Preview writes a small MP3 of a file a browser may not play.
func Preview(ctx context.Context, in, out string) error {
	return run(ctx, []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-y", "-i", in,
		"-map", "0:a:0", "-map_metadata", "-1",
		"-c:a", "libmp3lame", "-b:a", "128k", "-f", "mp3", out,
	})
}

// peakRate is the sample rate the waveform is drawn from: plenty for a
// picture, and cheap to decode.
const peakRate = 8000

// blockSamples is one block of the first pass, 10 ms at peakRate.
const blockSamples = peakRate / 100

// Peaks decodes a file to mono and returns its waveform, AudioPeaks values
// of 0 to 255, and its duration as decoded, which is more exact than what a
// file without a length header claims.
func Peaks(ctx context.Context, path string) ([]int, int64, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-nostdin", "-loglevel", "error", "-i", path,
		"-map", "0:a:0", "-ac", "1", "-ar", strconv.Itoa(peakRate), "-f", "s16le", "-",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, 0, fmt.Errorf("start ffmpeg: %w", err)
	}

	// The first pass keeps one peak per block; a two-hour file is 720,000
	// bytes of them, so the samples themselves never pile up in memory.
	var blocks []uint8
	reader := bufio.NewReaderSize(stdout, 64<<10)
	var sample [2]byte
	var samples int64
	peak, inBlock := 0, 0
	for {
		if _, err := io.ReadFull(reader, sample[:]); err != nil {
			break
		}
		v := int(int16(binary.LittleEndian.Uint16(sample[:])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
		samples++
		inBlock++
		if inBlock == blockSamples {
			blocks = append(blocks, uint8(min(peak>>7, 255)))
			peak, inBlock = 0, 0
		}
	}
	if inBlock > 0 {
		blocks = append(blocks, uint8(min(peak>>7, 255)))
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, fmt.Errorf("%w: %s", ErrUnreadable, firstLine(stderr.String()))
	}
	if samples == 0 {
		return nil, 0, fmt.Errorf("%w: no samples", ErrUnreadable)
	}
	return downsample(blocks, contracts.AudioPeaks), samples * 1000 / peakRate, nil
}

// downsample takes the loudest block of each of n equal slices. A file
// shorter than n blocks repeats them, so a waveform always has n points.
func downsample(blocks []uint8, n int) []int {
	out := make([]int, n)
	if len(blocks) == 0 {
		return out
	}
	for i := range n {
		from := i * len(blocks) / n
		to := (i + 1) * len(blocks) / n
		if to <= from {
			to = from + 1
		}
		top := uint8(0)
		for _, b := range blocks[from:min(to, len(blocks))] {
			top = max(top, b)
		}
		out[i] = int(top)
	}
	return out
}

// filterGraph chains the steps as one filtergraph from [0:a:0] to [out], or
// returns "" for no steps. Each step works on the timeline the one before
// it left, which is what its times are in. A join step takes the next of
// the source's joined files.
func filterGraph(src Source, steps []contracts.AudioStep) string {
	if len(steps) == 0 {
		return ""
	}
	g := graph{src: src}
	var parts []string
	cur := "0:a:0"
	for i, step := range steps {
		next := fmt.Sprintf("s%d", i)
		if i == len(steps)-1 {
			next = "out"
		}
		parts = append(parts, g.stepFilter(step, cur, next, i))
		cur = next
	}
	return strings.Join(parts, ";")
}

// graph is what the steps of one filtergraph share: the source, and how
// many of its joined files the steps so far have taken.
type graph struct {
	src    Source
	joined int
}

// sampleRate is the original's, which every step keeps.
func (g *graph) sampleRate() int {
	if g.src.Probe.SampleRate > 0 {
		return g.src.Probe.SampleRate
	}
	return 44100
}

// layout is what a join writes every file as: stereo when any of them is,
// so a mono voice memo joined to a song is heard in both ears.
func (g *graph) layout() string {
	if g.src.Probe.Channels != 1 {
		return "stereo"
	}
	for _, j := range g.src.Joined {
		if j.Probe.Channels != 1 {
			return "stereo"
		}
	}
	return "mono"
}

// denoiseDb is each denoise strength as afftdn's noise reduction, in dB.
var denoiseDb = map[string]int{
	contracts.DenoiseLight:  6,
	contracts.DenoiseMedium: 12,
	contracts.DenoiseStrong: 20,
}

func (g *graph) stepFilter(step contracts.AudioStep, in, out string, i int) string {
	start, end := seconds(step.StartMs), seconds(step.EndMs)
	switch {
	case step.Op == contracts.AudioTrim && step.Mode == contracts.TrimRemove:
		// What comes before the part and what comes after it, joined.
		a, b, c, d := fmt.Sprintf("a%d", i), fmt.Sprintf("b%d", i), fmt.Sprintf("c%d", i), fmt.Sprintf("d%d", i)
		return fmt.Sprintf(
			"[%s]asplit=2[%s][%s];[%s]atrim=end=%s,asetpts=PTS-STARTPTS[%s];[%s]atrim=start=%s,asetpts=PTS-STARTPTS[%s];[%s][%s]concat=n=2:v=0:a=1[%s]",
			in, a, b, a, start, c, b, end, d, c, d, out,
		)
	case step.Op == contracts.AudioTrim:
		return fmt.Sprintf("[%s]atrim=start=%s:end=%s,asetpts=PTS-STARTPTS[%s]", in, start, end, out)
	case step.Op == contracts.AudioVolume:
		return fmt.Sprintf("[%s]%s[%s]", in, volumeFilter(step.GainDb), out)
	case step.Op == contracts.AudioFade:
		// From zero, so the fade's times are the step's own.
		chain := []string{"asetpts=PTS-STARTPTS"}
		if step.FadeInMs > 0 {
			chain = append(chain, fmt.Sprintf("afade=t=in:st=0:d=%s", seconds(step.FadeInMs)))
		}
		if step.FadeOutMs > 0 {
			chain = append(chain, fmt.Sprintf("afade=t=out:st=%s:d=%s", seconds(step.StartMs), seconds(step.FadeOutMs)))
		}
		return fmt.Sprintf("[%s]%s[%s]", in, strings.Join(chain, ","), out)
	case step.Op == contracts.AudioSpeed && step.Mode == contracts.SpeedRate:
		// Played back at another rate, as a record at the wrong speed:
		// pitch and speed move together, and nothing is stretched.
		rate := g.sampleRate()
		return fmt.Sprintf("[%s]asetrate=%d,aresample=%d[%s]", in, int(math.Round(float64(rate)*step.Factor)), rate, out)
	case step.Op == contracts.AudioSpeed:
		return fmt.Sprintf("[%s]atempo=%s[%s]", in, strconv.FormatFloat(step.Factor, 'f', 2, 64), out)
	case step.Op == contracts.AudioPitch:
		// Both channels shifted together keep the stereo image in place.
		ratio := math.Pow(2, float64(step.Semitones)/12)
		return fmt.Sprintf("[%s]rubberband=pitch=%s:pitchq=quality:channels=together[%s]", in, strconv.FormatFloat(ratio, 'f', 6, 64), out)
	case step.Op == contracts.AudioDenoise:
		// The noise floor is tracked as it goes, so a fan that starts half
		// way through is found as well as one there from the start.
		return fmt.Sprintf("[%s]afftdn=nr=%d:nf=-50:tn=1[%s]", in, denoiseDb[step.Mode], out)
	case step.Op == contracts.AudioSilence:
		// The silence at the start, and every pause from then on, down to
		// KeepMs of each. RMS hears a breath as sound and a click as silence.
		// In ffmpeg 5.1 (the image's) a pause keeps start_silence after it
		// as well as stop_silence before it, so each is half of KeepMs; the
		// ends of the file keep half.
		threshold := strconv.FormatFloat(step.ThresholdDb, 'f', 0, 64) + "dB"
		keep, least := seconds(step.KeepMs/2), seconds(step.MinSilenceMs)
		return fmt.Sprintf(
			"[%s]silenceremove=start_periods=1:start_duration=%s:start_threshold=%s:start_silence=%s:stop_periods=-1:stop_duration=%s:stop_threshold=%s:stop_silence=%s:detection=rms:window=0.02,asetpts=N/SR/TB[%s]",
			in, least, threshold, keep, least, threshold, keep, out,
		)
	case step.Op == contracts.AudioJoin:
		return g.joinFilter(step, in, out, i)
	}
	// The API only queues known steps; an unknown one passes the audio on.
	return fmt.Sprintf("[%s]anull[%s]", in, out)
}

// joinFilter adds the step's files after the audio. Every part is brought
// to one rate and layout first, which concat and acrossfade both need. A
// crossfade longer than half a joined file is shortened to that, so a short
// jingle is not swallowed whole.
func (g *graph) joinFilter(step contracts.AudioStep, in, out string, i int) string {
	format := fmt.Sprintf("aresample=%d,aformat=sample_fmts=fltp:channel_layouts=%s", g.sampleRate(), g.layout())
	head := fmt.Sprintf("j%d_0", i)
	parts := []string{fmt.Sprintf("[%s]%s[%s]", in, format, head)}
	labels := []string{head}
	var lengths []int64
	for k := range step.Files {
		label := fmt.Sprintf("j%d_%d", i, k+1)
		parts = append(parts, fmt.Sprintf("[%d:a:0]%s[%s]", g.joined+1, format, label))
		labels = append(labels, label)
		var ms int64
		if g.joined < len(g.src.Joined) {
			ms = g.src.Joined[g.joined].Probe.DurationMs
		}
		lengths = append(lengths, ms)
		g.joined++
	}
	if step.CrossfadeMs <= 0 {
		var all strings.Builder
		for _, l := range labels {
			all.WriteString("[" + l + "]")
		}
		parts = append(parts, fmt.Sprintf("%sconcat=n=%d:v=0:a=1[%s]", all.String(), len(labels), out))
		return strings.Join(parts, ";")
	}
	cur := labels[0]
	for k, label := range labels[1:] {
		d := step.CrossfadeMs
		if lengths[k] > 0 {
			d = min(d, lengths[k]/2)
		}
		next := fmt.Sprintf("x%d_%d", i, k)
		if k == len(labels)-2 {
			next = out
		}
		if d < contracts.MinAudioClipMs {
			parts = append(parts, fmt.Sprintf("[%s][%s]concat=n=2:v=0:a=1[%s]", cur, label, next))
		} else {
			parts = append(parts, fmt.Sprintf("[%s][%s]acrossfade=d=%s:c1=tri:c2=tri[%s]", cur, label, seconds(d), next))
		}
		cur = next
	}
	return strings.Join(parts, ";")
}

// limitCeiling is where a raised level is held, 1 dB under full scale, so
// the encoder's own overshoot does not clip either.
const limitCeiling = "0.891"

// volumeFilter changes the level by db. Raising it puts a limiter after the
// gain: the loud peaks are held under full scale instead of clipping, and
// everything quieter is raised by the full amount. Its own levelling is off,
// or it would undo the gain.
func volumeFilter(db float64) string {
	f := fmt.Sprintf("volume=%sdB", strconv.FormatFloat(db, 'f', 2, 64))
	if db > 0 {
		f += ",alimiter=limit=" + limitCeiling + ":attack=5:release=50:level=0"
	}
	return f
}

// Loudness is what a loudness measurement found.
type Loudness struct {
	// IntegratedLufs is the loudness of the whole, -inf for silence.
	IntegratedLufs float64
	// TruePeakDb is the highest peak, in dB of full scale.
	TruePeakDb float64
}

// Measure decodes the source with steps applied, as a version would be
// made, and measures its loudness (EBU R128).
func Measure(ctx context.Context, src Source, steps []contracts.AudioStep) (Loudness, error) {
	const analysis = "loudnorm=print_format=json"
	var graph string
	if prefix := filterGraph(src, steps); prefix != "" {
		graph = prefix + ";[out]" + analysis + "[meas]"
	} else {
		graph = "[0:a:0]" + analysis + "[meas]"
	}
	// loudnorm writes its report at the info level, after the rest of the
	// log; it is the last brace block on stderr.
	args := []string{"-hide_banner", "-nostdin", "-nostats", "-loglevel", "info"}
	args = append(args, src.inputArgs()...)
	args = append(args, "-filter_complex", graph, "-map", "[meas]", "-f", "null", "-")
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return Loudness{}, ctx.Err()
		}
		return Loudness{}, fmt.Errorf("%w: %s", ErrUnreadable, lastLine(stderr.String()))
	}
	log := stderr.String()
	open, end := strings.LastIndex(log, "{"), strings.LastIndex(log, "}")
	if open < 0 || end < open {
		return Loudness{}, errors.New("loudnorm wrote no report")
	}
	var report struct {
		InputI  string `json:"input_i"`
		InputTP string `json:"input_tp"`
	}
	if err := json.Unmarshal([]byte(log[open:end+1]), &report); err != nil {
		return Loudness{}, fmt.Errorf("decode loudnorm report: %w", err)
	}
	return Loudness{IntegratedLufs: parseDb(report.InputI), TruePeakDb: parseDb(report.InputTP)}, nil
}

// parseDb reads a level as loudnorm writes it, where silence is "-inf".
func parseDb(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return math.Inf(-1)
	}
	return v
}

// NormalizeGain is the gain that brings audio at l to target LUFS, rounded
// to a tenth of a dB and raised by at most MaxNormalizeGainDb. Silence gets
// none: there is nothing to bring up.
func NormalizeGain(l Loudness, target float64) float64 {
	if math.IsInf(l.IntegratedLufs, 0) || math.IsNaN(l.IntegratedLufs) || l.IntegratedLufs < -70 {
		return 0
	}
	gain := min(target-l.IntegratedLufs, contracts.MaxNormalizeGainDb)
	return math.Round(gain*10) / 10
}

func codecArgs(enc contracts.AudioEncode, highDepth bool) ([]string, error) {
	var args []string
	if enc.Channels > 0 {
		args = append(args, "-ac", strconv.Itoa(enc.Channels))
	}
	if enc.SampleRate > 0 && enc.Format != contracts.AudioOpus {
		args = append(args, "-ar", strconv.Itoa(enc.SampleRate))
	}
	bitrate := func() []string {
		kbps := enc.Bitrate
		if kbps == 0 {
			kbps = contracts.DefaultAudioBitrate(enc.Format)
		}
		return []string{"-b:a", strconv.Itoa(kbps) + "k"}
	}
	switch enc.Format {
	case contracts.AudioMP3:
		args = append(args, "-c:a", "libmp3lame")
		args = append(args, bitrate()...)
		args = append(args, "-id3v2_version", "3", "-f", "mp3")
	case contracts.AudioM4A:
		args = append(args, "-c:a", "aac")
		args = append(args, bitrate()...)
		args = append(args, "-movflags", "+faststart", "-f", "ipod")
	case contracts.AudioOGG:
		args = append(args, "-c:a", "libvorbis")
		args = append(args, bitrate()...)
		args = append(args, "-f", "ogg")
	case contracts.AudioOpus:
		args = append(args, "-c:a", "libopus", "-ar", "48000")
		args = append(args, bitrate()...)
		args = append(args, "-f", "ogg")
	case contracts.AudioFLAC:
		args = append(args, "-c:a", "flac", "-f", "flac")
	case contracts.AudioWAV:
		codec := "pcm_s16le"
		if highDepth {
			codec = "pcm_s24le"
		}
		args = append(args, "-c:a", codec, "-f", "wav")
	default:
		return nil, fmt.Errorf("unknown audio format %q", enc.Format)
	}
	return args, nil
}

func run(ctx context.Context, args []string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s", ErrUnreadable, firstLine(stderr.String()))
	}
	return nil
}

func seconds(ms int64) string {
	return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64)
}

func parseSeconds(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func atoi(s string) int {
	v, _ := strconv.Atoi(strings.TrimSpace(s))
	return v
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

// lastLine is where an error is in a log written at the info level.
func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return firstLine(s)
}
