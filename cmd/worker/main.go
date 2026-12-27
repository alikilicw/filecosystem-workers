package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alikilicw/filecosystem-workers/internal/config"
	"github.com/alikilicw/filecosystem-workers/internal/contracts"
	"github.com/alikilicw/filecosystem-workers/internal/processor/document"
	imageproc "github.com/alikilicw/filecosystem-workers/internal/processor/image"
	"github.com/alikilicw/filecosystem-workers/internal/processor/office"
	"github.com/alikilicw/filecosystem-workers/internal/processor/word"
	"github.com/alikilicw/filecosystem-workers/internal/queue"
	"github.com/alikilicw/filecosystem-workers/internal/storage"
	"github.com/alikilicw/filecosystem-workers/internal/worker"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	if err := run(log); err != nil {
		log.Error("worker terminated", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	processor, err := imageproc.NewProcessor(log, cfg.Concurrency)
	if err != nil {
		return err
	}
	defer processor.Shutdown()

	store := storage.New(cfg.S3)
	if err := store.EnsureBucket(ctx); err != nil {
		return err
	}

	broker := queue.New(cfg.RabbitURL, log)
	imageWorker := worker.NewImageWorker(store, broker, processor, log, cfg.MaxSourceBytes, cfg.JobTimeout)
	// Prefetch matches parallelism so a worker never reserves messages it
	// cannot start on while another instance sits idle.
	broker.RegisterConsumer(contracts.QueueImageJobs, cfg.Concurrency, cfg.Concurrency, imageWorker.Handle, imageWorker.Abandon)
	// Documents render their pages with the same libvips the image processor
	// started, so they need no processor of their own.
	var converter *office.Client
	if cfg.GotenbergURL != "" {
		converter = office.New(cfg.GotenbergURL, cfg.OfficeTimeout)
	} else {
		log.Warn("GOTENBERG_URL is not set: office documents cannot be opened")
	}
	// Page numbers and watermarks need a font with Turkish letters. Without
	// one those two tools fail; everything else still works.
	if err := document.InstallFonts(ctx, cfg.FontDir, os.TempDir()); err != nil {
		log.Warn("no font for page numbers and watermarks", "dir", cfg.FontDir, "error", err)
	}
	var toWord *word.Client
	if cfg.DocxURL != "" {
		toWord = word.New(cfg.DocxURL, cfg.WordTimeout)
	} else {
		log.Warn("DOCX_URL is not set: PDFs cannot be turned into Word files")
	}
	documentWorker := worker.NewDocumentWorker(store, broker, log, cfg.MaxSourceBytes, cfg.JobTimeout, converter, toWord)
	broker.RegisterConsumer(contracts.QueueDocumentJobs, cfg.DocumentConcurrency, cfg.DocumentConcurrency, documentWorker.Handle, documentWorker.Abandon)
	// Audio runs ffmpeg as a child process, one per job.
	audioWorker := worker.NewAudioWorker(store, broker, log, cfg.MaxSourceBytes, cfg.JobTimeout)
	broker.RegisterConsumer(contracts.QueueAudioJobs, cfg.AudioConcurrency, cfg.AudioConcurrency, audioWorker.Handle, audioWorker.Abandon)

	if err := broker.Start(ctx); err != nil {
		return err
	}
	defer broker.Close()

	health := &http.Server{
		Addr:              cfg.MetricsAddr,
		Handler:           healthHandler(broker),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := health.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health server failed", "error", err)
		}
	}()

	log.Info("worker ready",
		"concurrency", cfg.Concurrency,
		"document_concurrency", cfg.DocumentConcurrency,
		"audio_concurrency", cfg.AudioConcurrency,
		"queues", []string{contracts.QueueImageJobs, contracts.QueueDocumentJobs, contracts.QueueAudioJobs},
		"env", cfg.Env,
	)
	<-ctx.Done()
	log.Info("shutdown signal received")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	return health.Shutdown(shutdownCtx)
}

func healthHandler(broker *queue.Client) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !broker.Healthy() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"ready":false}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ready":true}`))
	})
	return mux
}
