package temporalworker

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
)

type Config struct {
	HostPort  string
	Namespace string
	TaskQueue string
	Identity  string
	// Slots decides when this transcriber takes another Transcribe task. It
	// must be the same Slots the Activities attach to.
	Slots *Slots
}

// Worker is a running Temporal worker. Stop it before the job pools, so its
// activities can cancel their jobs while the pools still run.
type Worker struct {
	client client.Client
	worker worker.Worker
}

// Start dials Temporal and starts polling the task queue.
func Start(ctx context.Context, cfg Config, acts *Activities) (*Worker, error) {
	logger := tlog.NewStructuredLogger(slog.Default().With("component", "temporal"))
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := client.DialContext(dialCtx, client.Options{
		HostPort:  cfg.HostPort,
		Namespace: cfg.Namespace,
		Identity:  cfg.Identity,
		Logger:    logger,
	})
	if err != nil {
		return nil, fmt.Errorf("dial temporal %s: %w", cfg.HostPort, err)
	}

	tuner, err := cfg.Slots.Tuner()
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("temporal worker tuner: %w", err)
	}
	w := worker.New(c, cfg.TaskQueue, worker.Options{
		Identity: cfg.Identity,
		Tuner:    tuner,
		// Long enough for activities to cancel their jobs and report back.
		WorkerStopTimeout:           30 * time.Second,
		DisableRegistrationAliasing: true,
	})
	w.RegisterActivityWithOptions(acts.Transcribe, activity.RegisterOptions{Name: ActivityName})
	if err := w.Start(); err != nil {
		c.Close()
		return nil, fmt.Errorf("start temporal worker: %w", err)
	}
	return &Worker{client: c, worker: w}, nil
}

// Stop signals running activities to give up, waits for them, and closes the
// connection.
func (w *Worker) Stop() {
	w.worker.Stop()
	w.client.Close()
}
