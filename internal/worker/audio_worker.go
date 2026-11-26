package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/alikilicw/filecosystem-workers/internal/contracts"
	"github.com/alikilicw/filecosystem-workers/internal/processor/audio"
	"github.com/alikilicw/filecosystem-workers/internal/queue"
	"github.com/alikilicw/filecosystem-workers/internal/storage"
)

// errTooLong means an audio file is over the length limit.
var errTooLong = errors.New("audio is too long")

// AudioWorker opens and edits audio files with ffmpeg. Unlike an image, an
// audio version keeps no intermediate of its own: every version is made
// from the original with the whole chain of steps applied, so it is decoded
// and encoded once whatever came before it.
type AudioWorker struct {
	jobIO
	maxSource int64
	timeout   time.Duration
}

func NewAudioWorker(store *storage.Storage, broker *queue.Client, log *slog.Logger, maxSource int64, timeout time.Duration) *AudioWorker {
	return &AudioWorker{
		jobIO:     jobIO{storage: store, broker: broker, log: log},
		maxSource: maxSource,
		timeout:   timeout,
	}
}

// Handle always reports an outcome, failures included: a job that
// disappears leaves its session locked.
func (w *AudioWorker) Handle(ctx context.Context, body []byte) error {
	var msg contracts.JobMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		return fmt.Errorf("decode job message: %w", err)
	}
	if msg.JobID == "" || msg.InputKey == "" || msg.OutputPrefix == "" {
		return fmt.Errorf("job message is missing job_id, input_key or output_prefix")
	}

	jobCtx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	started := time.Now()
	result, err := w.process(jobCtx, msg)
	if err != nil {
		w.log.Error("audio job failed",
			"job_id", msg.JobID,
			"operation", msg.Operation,
			"duration_ms", time.Since(started).Milliseconds(),
			"error", err,
		)
		code := ""
		switch {
		case errors.Is(err, errTooLong):
			code = contracts.FailTooLong
		case errors.Is(err, audio.ErrUnreadable):
			code = contracts.FailUnreadable
		}
		return w.publish(ctx, contracts.JobResult{
			JobID:      msg.JobID,
			Status:     contracts.StatusFailed,
			Error:      err.Error(),
			Code:       code,
			FinishedAt: time.Now().UTC(),
		})
	}

	w.log.Info("audio job succeeded",
		"job_id", msg.JobID,
		"operation", msg.Operation,
		"steps", len(msg.AudioSteps),
		"result_size", result.ResultSize,
		"duration_ms", time.Since(started).Milliseconds(),
	)
	return w.publish(ctx, result)
}

func (w *AudioWorker) process(ctx context.Context, msg contracts.JobMessage) (contracts.JobResult, error) {
	dir, err := os.MkdirTemp("", "audio-*")
	if err != nil {
		return contracts.JobResult{}, err
	}
	defer os.RemoveAll(dir)

	clock := newPhases()
	data, err := w.download(ctx, msg.InputKey, w.maxSource)
	if err != nil {
		return contracts.JobResult{}, err
	}
	// ffmpeg reads the bytes, but some demuxers guess from the name too.
	in := filepath.Join(dir, "in"+inputExt(msg.SourceName, msg.SourceMime))
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("download")

	probe, err := audio.ProbeFile(ctx, in)
	if err != nil {
		return contracts.JobResult{}, err
	}
	if probe.DurationMs > contracts.MaxAudioDurationMs {
		return contracts.JobResult{}, fmt.Errorf("%w: %d ms", errTooLong, probe.DurationMs)
	}

	var result contracts.JobResult
	switch msg.Operation {
	case contracts.OpSource:
		result, err = w.source(ctx, msg, dir, in, int64(len(data)), probe)
	case contracts.OpEdit:
		result, err = w.edit(ctx, msg, dir, in, probe)
	default:
		err = fmt.Errorf("unknown operation %q", msg.Operation)
	}
	if err != nil {
		return contracts.JobResult{}, err
	}
	clock.mark("process")
	w.log.Info("job phases", "job_id", msg.JobID, "kind", contracts.KindAudio, clock.attr())
	return result, nil
}

// source measures the original and draws its waveform. The original itself
// is the version, as an image's is.
func (w *AudioWorker) source(ctx context.Context, msg contracts.JobMessage, dir, in string, size int64, probe audio.Probe) (contracts.JobResult, error) {
	peaks, ms, err := audio.Peaks(ctx, in)
	if err != nil {
		return contracts.JobResult{}, err
	}
	if ms > contracts.MaxAudioDurationMs {
		return contracts.JobResult{}, fmt.Errorf("%w: %d ms", errTooLong, ms)
	}
	enc := audio.SourceEncode(probe)
	// The original's own format, which may be one only some browsers play
	// (or none, a WMA): a preview is made for those.
	previewKey, err := w.preview(ctx, msg, dir, in, playableSource(probe.Codec, msg.SourceMime), msg.InputKey)
	if err != nil {
		return contracts.JobResult{}, err
	}
	return contracts.JobResult{
		JobID:           msg.JobID,
		Status:          contracts.StatusSucceeded,
		ResultKey:       msg.InputKey,
		ResultName:      msg.SourceName,
		ResultSize:      size,
		ResultMime:      msg.SourceMime,
		IntermediateKey: msg.InputKey,
		PreviewKey:      previewKey,
		Audio:           info(probe, ms, peaks),
		AudioEncode:     &enc,
		FinishedAt:      time.Now().UTC(),
	}, nil
}

// edit writes a version from the original with every step of the chain.
func (w *AudioWorker) edit(ctx context.Context, msg contracts.JobMessage, dir, in string, source audio.Probe) (contracts.JobResult, error) {
	if msg.AudioEncode == nil {
		return contracts.JobResult{}, errors.New("edit job has no encoding")
	}
	enc := *msg.AudioEncode
	ext, mime, ok := contracts.AudioFormatInfo(enc.Format)
	if !ok {
		return contracts.JobResult{}, fmt.Errorf("unknown audio format %q", enc.Format)
	}
	out := filepath.Join(dir, "out"+ext)
	render := enc
	/* Below 32 kHz an MP3 is MPEG-2, which tops out at 160 kbit/s: LAME
	   would quietly write less than was asked for. Resampling to 44.1 kHz
	   keeps the bitrate the page promised. */
	kbps := enc.Bitrate
	if kbps == 0 {
		kbps = contracts.DefaultAudioBitrate(enc.Format)
	}
	if enc.Format == contracts.AudioMP3 && enc.SampleRate == 0 && source.SampleRate > 0 && source.SampleRate < 32000 && kbps > 160 {
		render.SampleRate = 44100
	}
	if err := audio.Render(ctx, in, out, msg.AudioSteps, render, source.HighDepth); err != nil {
		return contracts.JobResult{}, err
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return contracts.JobResult{}, err
	}
	probe, err := audio.ProbeFile(ctx, out)
	if err != nil {
		return contracts.JobResult{}, err
	}
	peaks, ms, err := audio.Peaks(ctx, out)
	if err != nil {
		return contracts.JobResult{}, err
	}

	// A conversion keeps the name, as a file manager's "save as" would; a
	// version that changed the sound itself is marked as edited.
	name := stem(msg.SourceName) + ext
	if len(msg.AudioSteps) > 0 {
		name = resultName(msg.SourceName, ext)
	}
	resultKey := msg.OutputPrefix + keyName(name)
	if err := w.putAll(ctx, object{resultKey, data, mime, name}); err != nil {
		return contracts.JobResult{}, err
	}
	previewKey, err := w.preview(ctx, msg, dir, out, audio.Playable(enc.Format), resultKey)
	if err != nil {
		return contracts.JobResult{}, err
	}
	return contracts.JobResult{
		JobID:           msg.JobID,
		Status:          contracts.StatusSucceeded,
		ResultKey:       resultKey,
		ResultName:      name,
		ResultSize:      int64(len(data)),
		ResultMime:      mime,
		IntermediateKey: msg.InputKey,
		PreviewKey:      previewKey,
		Audio:           info(probe, ms, peaks),
		AudioEncode:     &enc,
		FinishedAt:      time.Now().UTC(),
	}, nil
}

// preview is what the browser plays: the file itself when every browser
// can, otherwise an MP3 made from it.
func (w *AudioWorker) preview(ctx context.Context, msg contracts.JobMessage, dir, file string, playable bool, fileKey string) (string, error) {
	if playable {
		return fileKey, nil
	}
	out := filepath.Join(dir, "preview.mp3")
	if err := audio.Preview(ctx, file, out); err != nil {
		return "", err
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return "", err
	}
	key := msg.OutputPrefix + "preview.mp3"
	if err := w.putAll(ctx, object{key, data, "audio/mpeg", "preview.mp3"}); err != nil {
		return "", err
	}
	return key, nil
}

func info(p audio.Probe, durationMs int64, peaks []int) *contracts.AudioInfo {
	return &contracts.AudioInfo{
		DurationMs: durationMs,
		SampleRate: p.SampleRate,
		Channels:   p.Channels,
		Codec:      p.Codec,
		Bitrate:    p.Bitrate,
		Peaks:      peaks,
	}
}

// playableSource reports whether every browser plays an upload as it is.
// The codec decides, not the name: an .m4a may hold ALAC, which Chrome does
// not play.
func playableSource(codec, mime string) bool {
	switch {
	case codec == "mp3", codec == "flac":
		return true
	case codec == "aac":
		// AAC in an MP4 container; a raw ADTS stream plays less widely.
		return mime == "audio/mp4" || mime == "audio/x-m4a" || mime == "audio/m4a"
	case codec == "pcm_s16le", codec == "pcm_s24le", codec == "pcm_u8":
		return strings.Contains(mime, "wav") || strings.Contains(mime, "wave")
	}
	return false
}

// inputExt is the extension the input is stored under in the job's
// directory: the upload's own, when it has a sane one.
func inputExt(name, mime string) string {
	ext := strings.ToLower(path.Ext(name))
	if len(ext) >= 2 && len(ext) <= 6 && strings.Trim(ext[1:], "abcdefghijklmnopqrstuvwxyz0123456789") == "" {
		return ext
	}
	if _, ext, ok := contracts.InputMime(mime); ok {
		return ext
	}
	return ".bin"
}
