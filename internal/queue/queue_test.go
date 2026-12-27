package queue

import (
	"context"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alikilicw/filecosystem-workers/internal/contracts"
)

// TestCrashingJobIsGivenUp needs a broker of its own: it uses the real queue
// names. RABBITMQ_TEST_URL says where, and without it the test is skipped.
func TestCrashingJobIsGivenUp(t *testing.T) {
	url := os.Getenv("RABBITMQ_TEST_URL")
	if url == "" {
		t.Skip("RABBITMQ_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	c := New(url, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var started atomic.Int32
	abandoned := make(chan string, 10)
	c.RegisterConsumer(contracts.QueueImageJobs, 1, 1, func(_ context.Context, body []byte) error {
		if string(body) == "good" {
			abandoned <- "good handled"
			return nil
		}
		started.Add(1)
		// What the broker sees of a worker that dies: the connection drops
		// and the message was never answered.
		c.mu.RLock()
		defer c.mu.RUnlock()
		return c.conn.Close()
	}, func(_ context.Context, body []byte) error {
		abandoned <- string(body)
		return nil
	})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-abandoned:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("no %q after %d attempts", want, started.Load())
		}
	}
	if err := c.Publish(ctx, contracts.ExchangeJobs, contracts.RoutingKeyImage, []byte("bad")); err != nil {
		t.Fatal(err)
	}
	expect("bad")
	if n := started.Load(); n != maxAttempts {
		t.Errorf("started %d times, want %d", n, maxAttempts)
	}
	// The queue goes on with the next job.
	if err := c.Publish(ctx, contracts.ExchangeJobs, contracts.RoutingKeyImage, []byte("good")); err != nil {
		t.Fatal(err)
	}
	expect("good handled")
}
