package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/alikilicw/filecosystem-workers/internal/contracts"
	"github.com/alikilicw/filecosystem-workers/internal/queue"
	"github.com/alikilicw/filecosystem-workers/internal/storage"
)

// jobIO is what every worker does around the actual processing: fetch
// objects, store what was made, and report the outcome.
type jobIO struct {
	storage *storage.Storage
	broker  *queue.Client
	log     *slog.Logger
}

type object struct {
	key  string
	data []byte
	mime string
	name string
}

// putAll stores the objects side by side: a job's time is mostly round trips
// to the bucket, so they should not queue behind each other. At most
// maxParallelPuts run at once, which matters for a document's page previews.
func (w *jobIO) putAll(ctx context.Context, objects ...object) error {
	const maxParallelPuts = 16
	errs := make([]error, len(objects))
	sem := make(chan struct{}, maxParallelPuts)
	var wg sync.WaitGroup
	for i, o := range objects {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			errs[i] = w.storage.Put(ctx, o.key, bytes.NewReader(o.data), int64(len(o.data)), o.mime, o.name)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (w *jobIO) download(ctx context.Context, key string, limit int64) ([]byte, error) {
	reader, err := w.storage.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()

	// One byte over the limit is enough to tell that the object is too large
	// without buffering the whole thing.
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read input: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("input exceeds %d bytes", limit)
	}
	return data, nil
}

// Abandon reports a job that kept taking the worker down as failed, so its
// session is released instead of waiting for its lock to expire.
func (w *jobIO) Abandon(ctx context.Context, body []byte) error {
	var msg contracts.JobMessage
	if err := json.Unmarshal(body, &msg); err != nil || msg.JobID == "" {
		w.log.Error("abandoned message is not a job", "error", err)
		return nil // nobody to tell; keeping it would only bring it back
	}
	w.log.Error("job abandoned", "job_id", msg.JobID, "kind", msg.Kind, "operation", msg.Operation)
	return w.publish(ctx, contracts.JobResult{
		JobID:      msg.JobID,
		Status:     contracts.StatusFailed,
		Error:      "the worker stopped while running this job, repeatedly",
		FinishedAt: time.Now().UTC(),
	})
}

func (w *jobIO) publish(ctx context.Context, result contracts.JobResult) error {
	body, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode job result: %w", err)
	}
	if err := w.broker.Publish(ctx, contracts.ExchangeEvents, contracts.RoutingKeyJobResult, body); err != nil {
		return fmt.Errorf("publish job result: %w", err)
	}
	return nil
}

// phases times the steps of one job for the log.
type phases struct {
	last time.Time
	ms   []any
}

func newPhases() *phases { return &phases{last: time.Now()} }

func (p *phases) mark(name string) {
	now := time.Now()
	p.ms = append(p.ms, slog.Int64(name+"_ms", now.Sub(p.last).Milliseconds()))
	p.last = now
}

func (p *phases) attr() slog.Attr { return slog.Group("phases", p.ms...) }

// resultName keeps the original stem and marks the file as edited, so a
// download folder full of results stays readable.
func resultName(sourceName, ext string) string {
	base := strings.TrimSuffix(sourceName, path.Ext(sourceName))
	if base == "" {
		base = "file"
	}
	return base + "-edited" + ext
}
