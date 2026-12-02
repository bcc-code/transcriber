package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"transcriber/internal/api"
	"transcriber/internal/callback"
	"transcriber/internal/jobs"
	"transcriber/internal/objstore"
	"transcriber/internal/temporalworker"
	"transcriber/internal/transcriber"
	"transcriber/internal/version"
	"transcriber/internal/web"
	"transcriber/internal/worker"
)

func main() {
	port := flag.Int("port", 8888, "HTTP listen port")
	workers := flag.Int("workers", 2, "concurrent jobs on local models (GPU-bound)")
	remoteWorkers := flag.Int("remote-workers", 10, "concurrent jobs on remote (cloud API) models, independent of -workers")
	callbackWorkers := flag.Int("callback-workers", 2, "number of webhook delivery goroutines")
	defaultModel := flag.String("default-model", "stub", "model adapter ID to use when the request omits `model`")
	defaultLanguage := flag.String("default-language", "", "ISO 639-1 language hint applied when the request omits `language` (empty or `auto` = let the model detect)")
	defaultPromptFile := flag.String("default-prompt-file", "prompts/whisper.txt", "free-text prompt used when the request omits one, for Whisper-style models (missing file = no default prompt)")
	defaultKeytermsFile := flag.String("default-keyterms-file", "prompts/keyterms.txt", "comma/newline separated keyterms used when the request omits a prompt, for keyterm models such as ElevenLabs Scribe and Deepgram (missing file = fall back to -default-prompt-file)")
	stateDB := flag.String("state-db", "transcriber.db", "SQLite file holding job state, so jobs survive a restart; empty keeps state in memory only")
	retention := flag.Duration("retention", 7*24*time.Hour, "how long finished jobs (completed/failed/canceled) are kept after they end; <= 0 keeps them forever")
	jobTimeout := flag.Duration("job-timeout", 30*time.Minute, "default wall-clock timeout per job; per-request timeout_seconds overrides this; <= 0 disables")
	logFormat := flag.String("log-format", "text", "log handler: text (human-readable, dev) or json (structured, prod)")
	scratchDir := flag.String("scratch-dir", "", "directory for per-job scratch space (extracted audio chunks, raw model output); empty uses the OS temp dir. Keep this on local disk, not network storage")
	keepWorkDirs := flag.Bool("keep-work-dirs", false, "retain per-job scratch directories after completion for debugging; they are large (~115 MB per hour of audio)")
	temporalHostPort := flag.String("temporal-host-port", "", "Temporal frontend (host:port). When set, the transcriber serves bcc-media-flows' Transcribe activity itself, on s3:// files only (needs -s3-endpoint); empty disables Temporal")
	temporalNamespace := flag.String("temporal-namespace", "default", "Temporal namespace")
	temporalTaskQueue := flag.String("temporal-task-queue", "transcribe", "Temporal task queue the Transcribe activity is served on")
	temporalIdentity := flag.String("temporal-identity", "", "worker identity shown in Temporal; empty uses transcriber@<hostname>")
	temporalActivities := flag.Int("temporal-activities", 0, "cap on Transcribe activities held at once, cloud models included; local-model tasks are only taken while the local pool has a free worker. <= 0 uses -workers + -remote-workers")
	s3Endpoint := flag.String("s3-endpoint", "", "S3-compatible API (e.g. https://s3.example.com) for s3://bucket/key paths; credentials from AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY. Required with -temporal-host-port; empty refuses s3:// paths")
	s3Region := flag.String("s3-region", "", "S3 region; must match the server's (Garage: garage). Empty asks the server")
	downloadDir := flag.String("download-dir", "", "where s3:// inputs are kept while their job runs; empty uses the job's scratch dir. The aligner and qwen-asr sidecars open inputs by path, so with them use a directory they mount at the same path")
	whisperNoGPU := flag.Bool("whispercpp-no-gpu", false, "pass `-ng` to whisper-cli, forcing the CPU backend (use on hosts without a real GPU, e.g. Docker-on-Mac)")
	flag.Parse()

	handlerOpts := &slog.HandlerOptions{Level: slog.LevelInfo}
	var handler slog.Handler
	switch *logFormat {
	case "json":
		handler = slog.NewJSONHandler(os.Stderr, handlerOpts)
	case "text":
		handler = slog.NewTextHandler(os.Stderr, handlerOpts)
	default:
		fmt.Fprintf(os.Stderr, "invalid -log-format %q (want text or json)\n", *logFormat)
		os.Exit(2)
	}
	slog.SetDefault(slog.New(handler))

	defaultPrompts := transcriber.DefaultPrompts{
		Text:     readPromptFile(*defaultPromptFile, "prompt"),
		Keyterms: readPromptFile(*defaultKeytermsFile, "keyterms"),
	}

	registry := buildRegistry(*defaultModel, *whisperNoGPU)
	if _, ok := registry.Default(); !ok {
		slog.Error("default model not registered", "id", *defaultModel)
		os.Exit(1)
	}

	// Validate up-front so a typo like `-default-language=nb` doesn't silently
	// turn into auto-detect at request time. NormalizeLanguage already accepts
	// empty and "auto", so we only need to flag everything else.
	normalizedDefaultLang := transcriber.NormalizeLanguage(*defaultLanguage)
	if *defaultLanguage != "" && *defaultLanguage != "auto" && normalizedDefaultLang == "auto" {
		slog.Error("unsupported -default-language", "value", *defaultLanguage)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store := jobs.NewStore(*retention)
	if *stateDB != "" {
		var err error
		store, err = jobs.Open(ctx, *stateDB, *retention)
		if err != nil {
			slog.Error("open job store", "path", *stateDB, "err", err)
			os.Exit(1)
		}
	}
	defer store.Close()
	go store.RunPruner(ctx, time.Hour)

	queue := jobs.NewQueue()
	remoteQueue := jobs.NewQueue()
	notifier := callback.NewNotifier(*callbackWorkers, 256)

	notifier.Start(ctx)

	var objects worker.ObjectStore
	if *s3Endpoint != "" {
		client, err := objstore.New(objstore.Config{Endpoint: *s3Endpoint, Region: *s3Region})
		if err != nil {
			slog.Error("invalid -s3-endpoint", "err", err)
			os.Exit(2)
		}
		objects = client
		slog.Info("s3 paths enabled", "endpoint", *s3Endpoint, "region", *s3Region, "download_dir", *downloadDir)
	}

	toDTO := func(j jobs.Job) any { return api.ToDTO(j) }
	poolCfg := func(name string) worker.Config {
		return worker.Config{
			Name:           name,
			DefaultTimeout: *jobTimeout,
			ScratchRoot:    *scratchDir,
			KeepWorkDirs:   *keepWorkDirs,
			Objects:        objects,
			DownloadDir:    *downloadDir,
		}
	}
	// Local models compete for the GPU; cloud models only wait on a remote API,
	// so they get their own, larger pool and queue.
	pool := worker.New(*workers, store, queue, registry, notifier, toDTO, poolCfg("local"))
	remotePool := worker.New(*remoteWorkers, store, remoteQueue, registry, notifier, toDTO, poolCfg("remote"))
	// Jobs a previous process accepted but didn't finish. Pushed before the
	// pools start so they keep their place ahead of new submissions of equal
	// priority (the queue is FIFO by CreatedAt within a priority).
	for _, j := range store.Recover() {
		q := queue
		if registry.IsRemote(j.Model) {
			q = remoteQueue
		}
		q.Push(j.ID, j.Priority, j.CreatedAt)
		slog.Info("requeued job from previous run", "id", j.ID, "model", j.Model)
	}
	pool.Start(ctx)
	remotePool.Start(ctx)

	srv := api.NewServer(store, queue, remoteQueue, registry, defaultPrompts, normalizedDefaultLang)
	if objects != nil {
		srv.EnableS3()
	}

	var temporalWorker *temporalworker.Worker
	if *temporalHostPort != "" {
		if objects == nil {
			slog.Error("-temporal-host-port needs -s3-endpoint: the Transcribe activity reads and writes s3:// files only")
			os.Exit(2)
		}
		identity := *temporalIdentity
		if identity == "" {
			host, _ := os.Hostname()
			identity = "transcriber@" + host
		}
		maxActivities := *temporalActivities
		if maxActivities <= 0 {
			maxActivities = *workers + *remoteWorkers
		}
		// Every job in the local queue, HTTP or Temporal, holds or waits for
		// one of the local pool's workers.
		slots := &temporalworker.Slots{
			Capacity: *workers,
			Max:      maxActivities,
			LocalActive: func() int {
				return store.CountActive(func(j *jobs.Job) bool { return !registry.IsRemote(j.Model) })
			},
		}
		var err error
		temporalWorker, err = temporalworker.Start(ctx, temporalworker.Config{
			HostPort:  *temporalHostPort,
			Namespace: *temporalNamespace,
			TaskQueue: *temporalTaskQueue,
			Identity:  identity,
			Slots:     slots,
		}, &temporalworker.Activities{Jobs: srv, Slots: slots})
		if err != nil {
			slog.Error("temporal worker", "err", err)
			os.Exit(1)
		}
		slog.Info("temporal worker started",
			"host_port", *temporalHostPort,
			"namespace", *temporalNamespace,
			"task_queue", *temporalTaskQueue,
			"identity", identity,
			"local_capacity", *workers,
			"max_activities", maxActivities,
		)
	}

	addr := fmt.Sprintf(":%d", *port)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Routes(web.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	modelIDs := make([]string, 0, len(registry.List()))
	for _, m := range registry.List() {
		modelIDs = append(modelIDs, m.ID())
	}
	slices.Sort(modelIDs)

	go func() {
		v := version.Get()
		slog.Info("transcriber api listening",
			"addr", addr,
			"commit", v.Commit,
			"build_time", v.BuildTime,
			"workers", *workers,
			"remote_workers", *remoteWorkers,
			"default_model", *defaultModel,
			"default_language", normalizedDefaultLang,
			"models", modelIDs,
		)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("http server failed", "err", err)
			os.Exit(1)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	slog.Info("shutdown signal received")

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	_ = httpSrv.Shutdown(shutdownCtx)

	// Before the pools stop: its activities cancel their jobs, and the pools
	// must still be running to mark them CANCELED rather than leave them to be
	// requeued on the next start.
	if temporalWorker != nil {
		temporalWorker.Stop()
	}

	queue.Close()
	remoteQueue.Close()
	cancel()
	pool.Wait()
	remotePool.Wait()
	notifier.Shutdown()
	slog.Info("shutdown complete")
}

// readPromptFile returns the trimmed contents of path, or "" when path is
// empty or the file does not exist. Any other read error is fatal.
func readPromptFile(path, kind string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		p := strings.TrimSpace(string(b))
		slog.Info("loaded default "+kind, "path", path, "bytes", len(p))
		return p
	case os.IsNotExist(err):
		slog.Info("no default "+kind+" file found", "path", path)
		return ""
	default:
		slog.Error("reading default "+kind+" file", "path", path, "err", err)
		os.Exit(1)
		return ""
	}
}
