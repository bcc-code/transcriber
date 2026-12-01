package temporalworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"transcriber/internal/api"
	"transcriber/internal/callback"
	"transcriber/internal/jobs"
	"transcriber/internal/transcriber"
	"transcriber/internal/transcriber/stub"
	"transcriber/internal/worker"
)

// blockingAdapter runs until its job is canceled or times out.
type blockingAdapter struct{ started chan struct{} }

func (a *blockingAdapter) ID() string   { return "blocking" }
func (a *blockingAdapter) Name() string { return "Blocking" }
func (a *blockingAdapter) Transcribe(ctx context.Context, _ transcriber.Request, _ transcriber.ProgressFunc) (*transcriber.Result, error) {
	close(a.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

type fixture struct {
	srv     *api.Server
	store   *jobs.Store
	acts    *Activities
	root    string
	blocked *blockingAdapter
}

func newFixture(t *testing.T, jobTimeout time.Duration) *fixture {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "temp", "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "temp", "in", "a.wav"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	blocked := &blockingAdapter{started: make(chan struct{})}
	registry := transcriber.NewRegistry("stub")
	registry.Register(stub.New("stub", "Stub"))
	registry.Register(blocked)

	ctx, cancel := context.WithCancel(context.Background())
	store := jobs.NewStore(0)
	queue := jobs.NewQueue()
	notifier := callback.NewNotifier(1, 8)
	notifier.Start(ctx)
	pool := worker.New(1, store, queue, registry, notifier, func(j jobs.Job) any { return api.ToDTO(j) },
		worker.Config{Name: "test", DefaultTimeout: jobTimeout, ScratchRoot: t.TempDir()})
	pool.Start(ctx)
	t.Cleanup(func() {
		queue.Close()
		cancel()
		pool.Wait()
		notifier.Shutdown()
	})

	srv := api.NewServer(store, queue, nil, registry, transcriber.DefaultPrompts{}, "")
	return &fixture{
		srv:   srv,
		store: store,
		root:  root,
		acts: &Activities{
			Jobs:         srv,
			Drives:       Drives{"temp": filepath.Join(root, "temp"), "isilon": filepath.Join(root, "isilon")},
			PollInterval: 20 * time.Millisecond,
		},
		blocked: blocked,
	}
}

func params(model string) Params {
	return Params{
		File:            Path{Drive: "temp", Path: "in/a.wav"},
		DestinationPath: Path{Drive: "temp", Path: "out"},
		Language:        "no",
		Model:           model,
	}
}

func newEnv(t *testing.T, acts *Activities) *testsuite.TestActivityEnvironment {
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(acts.Transcribe)
	return env
}

func applicationErrorType(err error) string {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		return appErr.Type()
	}
	return ""
}

func isNonRetryable(err error) bool {
	var appErr *temporal.ApplicationError
	return errors.As(err, &appErr) && appErr.NonRetryable()
}

func TestTranscribeWritesTranscriptsAndReturnsDrivePaths(t *testing.T) {
	f := newFixture(t, 0)
	env := newEnv(t, f.acts)

	val, err := env.ExecuteActivity(f.acts.Transcribe, params(""))
	if err != nil {
		t.Fatal(err)
	}
	var got Response
	if err := val.Get(&got); err != nil {
		t.Fatal(err)
	}
	want := Response{
		JSONPath:     Path{Drive: "temp", Path: "out/a.wav.json"},
		SRTPath:      Path{Drive: "temp", Path: "out/a.wav.srt"},
		WordsSRTPath: Path{Drive: "temp", Path: "out/a.wav.words.srt"},
		TXTPath:      Path{Drive: "temp", Path: "out/a.wav.txt"},
		Model:        "stub",
	}
	if got != want {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if _, err := os.Stat(filepath.Join(f.root, "temp", "out", "a.wav.json")); err != nil {
		t.Fatal(err)
	}
}

// The wire format is flows' activities.TranscribeParams/TranscribeResponse.
func TestWireFormatMatchesFlows(t *testing.T) {
	var p Params
	in := `{"File":{"Drive":"temp","Path":"workflows/x/a.wav"},"DestinationPath":{"Drive":"temp","Path":"workflows/x"},"Language":"no","Model":""}`
	if err := json.Unmarshal([]byte(in), &p); err != nil {
		t.Fatal(err)
	}
	if p.File != (Path{Drive: "temp", Path: "workflows/x/a.wav"}) || p.Language != "no" {
		t.Fatalf("decoded %+v", p)
	}

	out, _ := json.Marshal(Response{JSONPath: Path{"temp", "a.json"}, NoSpeech: true})
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	for _, key := range []string{"JSONPath", "SRTPath", "WordsSRTPath", "TXTPath", "NoSpeech"} {
		if _, ok := m[key]; !ok {
			t.Errorf("response has no %s: %s", key, out)
		}
	}
}

func TestTranscribeRejectsUnknownDrive(t *testing.T) {
	f := newFixture(t, 0)
	env := newEnv(t, f.acts)

	p := params("")
	p.File.Drive = "lucid"
	_, err := env.ExecuteActivity(f.acts.Transcribe, p)
	if applicationErrorType(err) != ErrorTypeInvalid || !isNonRetryable(err) {
		t.Fatalf("got %v, want non-retryable %s", err, ErrorTypeInvalid)
	}
}

func TestTranscribeRejectsUnknownModel(t *testing.T) {
	f := newFixture(t, 0)
	env := newEnv(t, f.acts)

	_, err := env.ExecuteActivity(f.acts.Transcribe, params("nope"))
	if applicationErrorType(err) != ErrorTypeInvalid || !isNonRetryable(err) {
		t.Fatalf("got %v, want non-retryable %s", err, ErrorTypeInvalid)
	}
}

func TestTranscribeResumesPreviousAttemptsJob(t *testing.T) {
	f := newFixture(t, 0)
	prev, _, err := f.srv.Submit(api.TranscribeInput{
		Path:       filepath.Join(f.root, "temp", "in", "a.wav"),
		OutputPath: filepath.Join(f.root, "temp", "out"),
		Format:     "all",
	}, "earlier-attempt")
	if err != nil {
		t.Fatal(err)
	}

	env := newEnv(t, f.acts)
	// Includes the field flows' old activity added, which must be ignored.
	env.SetHeartbeatDetails(map[string]any{"version": 1, "job_id": prev.ID, "transcriber": "http://old"})
	if _, err := env.ExecuteActivity(f.acts.Transcribe, params("")); err != nil {
		t.Fatal(err)
	}
	if n := len(f.store.List()); n != 1 {
		t.Fatalf("%d jobs in the store, want only the resumed one", n)
	}
}

func TestTranscribeSubmitsAgainWhenPreviousJobFailed(t *testing.T) {
	f := newFixture(t, 0)
	f.store.Create(jobs.Job{ID: "failed", Status: jobs.StatusFailed, Error: "boom", CreatedAt: time.Now()})

	env := newEnv(t, f.acts)
	env.SetHeartbeatDetails(heartbeat{JobID: "failed"})
	if _, err := env.ExecuteActivity(f.acts.Transcribe, params("")); err != nil {
		t.Fatal(err)
	}
	if n := len(f.store.List()); n != 2 {
		t.Fatalf("%d jobs in the store, want the failed one and a new one", n)
	}
}

func TestTranscribeJobTimeoutIsNotRetried(t *testing.T) {
	f := newFixture(t, 50*time.Millisecond)
	env := newEnv(t, f.acts)

	_, err := env.ExecuteActivity(f.acts.Transcribe, params(""))
	if applicationErrorType(err) != ErrorTypeJobTimeout || !isNonRetryable(err) {
		t.Fatalf("got %v, want non-retryable %s", err, ErrorTypeJobTimeout)
	}
}

func TestTranscribeCanceledOnTranscriberIsNotRetried(t *testing.T) {
	f := newFixture(t, 0)
	env := newEnv(t, f.acts)

	go func() {
		<-f.blocked.started
		for _, j := range f.store.List() {
			f.srv.Cancel(j.ID)
		}
	}()
	_, err := env.ExecuteActivity(f.acts.Transcribe, params("blocking"))
	if applicationErrorType(err) != ErrorTypeCanceled || !isNonRetryable(err) {
		t.Fatalf("got %v, want non-retryable %s", err, ErrorTypeCanceled)
	}
}

func TestTranscribeCancelsJobWhenWorkerStops(t *testing.T) {
	f := newFixture(t, 0)
	env := newEnv(t, f.acts)
	stop := make(chan struct{})
	env.SetWorkerStopChannel(stop)

	go func() {
		<-f.blocked.started
		close(stop)
	}()
	_, err := env.ExecuteActivity(f.acts.Transcribe, params("blocking"))
	if err == nil || isNonRetryable(err) {
		t.Fatalf("got %v, want a retryable error", err)
	}
	jobsLeft := f.store.List()
	if len(jobsLeft) != 1 || jobsLeft[0].Status != jobs.StatusCanceled {
		t.Fatalf("jobs %+v, want the one job CANCELED", jobsLeft)
	}
}
