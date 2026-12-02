package temporalworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/converter"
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

// bucket is an in-memory object store.
type bucket struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (b *bucket) Download(_ context.Context, src, dst string) error {
	b.mu.Lock()
	body, ok := b.objects[src]
	b.mu.Unlock()
	if !ok {
		return errors.New("download " + src + ": no such file")
	}
	return os.WriteFile(dst, body, 0o644)
}

func (b *bucket) Upload(_ context.Context, src, dst string) error {
	body, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[dst] = body
	return nil
}

func (b *bucket) has(url string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.objects[url]
	return ok
}

type fixture struct {
	srv     *api.Server
	store   *jobs.Store
	acts    *Activities
	bucket  *bucket
	blocked *blockingAdapter
}

func newFixture(t *testing.T, jobTimeout time.Duration) *fixture {
	t.Helper()
	objects := &bucket{objects: map[string][]byte{"s3://staging/in/a.wav": []byte("x")}}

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
		worker.Config{Name: "test", DefaultTimeout: jobTimeout, ScratchRoot: t.TempDir(), Objects: objects})
	pool.Start(ctx)
	t.Cleanup(func() {
		queue.Close()
		cancel()
		pool.Wait()
		notifier.Shutdown()
	})

	srv := api.NewServer(store, queue, nil, registry, transcriber.DefaultPrompts{}, "")
	srv.EnableS3()
	return &fixture{
		srv:    srv,
		store:  store,
		bucket: objects,
		acts: &Activities{
			Jobs:         srv,
			PollInterval: 20 * time.Millisecond,
		},
		blocked: blocked,
	}
}

func params(model string) Params {
	return Params{
		File:            "s3://staging/in/a.wav",
		DestinationPath: "s3://staging/out",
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

func TestTranscribeUploadsTranscriptsAndReturnsTheirURLs(t *testing.T) {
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
		JSONPath:     "s3://staging/out/a.wav.json",
		SRTPath:      "s3://staging/out/a.wav.srt",
		WordsSRTPath: "s3://staging/out/a.wav.words.srt",
		TXTPath:      "s3://staging/out/a.wav.txt",
		Model:        "stub",
	}
	if got != want {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	for _, url := range []string{want.JSONPath, want.SRTPath, want.WordsSRTPath, want.TXTPath} {
		if !f.bucket.has(url) {
			t.Errorf("%s was not uploaded", url)
		}
	}
}

// The wire format is flows' activities.TranscribeParams/TranscribeResponse.
func TestWireFormat(t *testing.T) {
	var p Params
	in := `{"File":"s3://staging/x/a.wav","DestinationPath":"s3://staging/x","Language":"no","Model":""}`
	if err := json.Unmarshal([]byte(in), &p); err != nil {
		t.Fatal(err)
	}
	if p.File != "s3://staging/x/a.wav" || p.DestinationPath != "s3://staging/x" || p.Language != "no" {
		t.Fatalf("decoded %+v", p)
	}

	out, _ := json.Marshal(Response{JSONPath: "s3://staging/x/a.json", NoSpeech: true})
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	for _, key := range []string{"JSONPath", "SRTPath", "WordsSRTPath", "TXTPath", "NoSpeech"} {
		if _, ok := m[key]; !ok {
			t.Errorf("response has no %s: %s", key, out)
		}
	}
}

func TestTranscribeRejectsAnythingButS3(t *testing.T) {
	for name, edit := range map[string]func(*Params){
		"local input":       func(p *Params) { p.File = "/mnt/temp/in/a.wav" },
		"local destination": func(p *Params) { p.DestinationPath = "/mnt/temp/out" },
		"bucket as input":   func(p *Params) { p.File = "s3://staging" },
		"no bucket":         func(p *Params) { p.DestinationPath = "s3:///out" },
		"empty":             func(p *Params) { p.File = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, 0)
			env := newEnv(t, f.acts)
			p := params("")
			edit(&p)
			_, err := env.ExecuteActivity(f.acts.Transcribe, p)
			if applicationErrorType(err) != ErrorTypeInvalid || !isNonRetryable(err) {
				t.Fatalf("got %v, want non-retryable %s", err, ErrorTypeInvalid)
			}
			if n := len(f.store.List()); n != 0 {
				t.Fatalf("%d jobs submitted, want none", n)
			}
		})
	}
}

// flows' old {Drive, Path} input must fail once, as invalid input, not with
// a decode error that Temporal retries until the attempts run out.
func TestTranscribeRefusesTheOldDrivePathInput(t *testing.T) {
	f := newFixture(t, 0)
	env := newEnv(t, f.acts)
	old := map[string]any{
		"File":            map[string]string{"Drive": "temp", "Path": "x/a.wav"},
		"DestinationPath": map[string]string{"Drive": "temp", "Path": "x"},
		"Language":        "no",
	}
	// As the worker does: flows' payload decoded by the default data converter.
	dc := converter.GetDefaultDataConverter()
	payloads, err := dc.ToPayloads(old)
	if err != nil {
		t.Fatal(err)
	}
	var p Params
	if err := dc.FromPayloads(payloads, &p); err != nil {
		t.Fatalf("decoding the old input must not fail (that error would be retried): %v", err)
	}
	_, err = env.ExecuteActivity(f.acts.Transcribe, p)
	if applicationErrorType(err) != ErrorTypeInvalid || !isNonRetryable(err) {
		t.Fatalf("got %v, want non-retryable %s", err, ErrorTypeInvalid)
	}
}

func TestTranscribeFailsWhenTheInputIsMissing(t *testing.T) {
	f := newFixture(t, 0)
	env := newEnv(t, f.acts)
	p := params("")
	p.File = "s3://staging/in/missing.wav"
	_, err := env.ExecuteActivity(f.acts.Transcribe, p)
	if err == nil {
		t.Fatal("want an error")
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
		Path:       "s3://staging/in/a.wav",
		OutputPath: "s3://staging/out",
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
