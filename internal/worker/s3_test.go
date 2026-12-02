package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"transcriber/internal/jobs"
	"transcriber/internal/transcriber"
)

// fakeObjects is an in-memory bucket.
type fakeObjects struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (f *fakeObjects) Download(_ context.Context, src, dst string) error {
	f.mu.Lock()
	body, ok := f.objects[src]
	f.mu.Unlock()
	if !ok {
		return errors.New("download " + src + ": no such file")
	}
	if err := os.WriteFile(dst, body, 0o600); err != nil {
		return err
	}
	return os.Chmod(dst, 0o644)
}

func (f *fakeObjects) Upload(_ context.Context, src, dst string) error {
	body, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[dst] = body
	return nil
}

// echoAdapter transcribes a file as its contents, and records where it was.
type echoAdapter struct{ input chan string }

func (echoAdapter) ID() string   { return "echo" }
func (echoAdapter) Name() string { return "Echo" }

func (a echoAdapter) Transcribe(_ context.Context, req transcriber.Request, _ transcriber.ProgressFunc) (*transcriber.Result, error) {
	a.input <- req.InputPath
	body, err := os.ReadFile(req.InputPath)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(string(body))
	return &transcriber.Result{Transcription: &transcriber.Transcription{
		Language: "en",
		Text:     text,
		Segments: []transcriber.Segment{{Start: 0, End: 1, Text: text}},
	}}, nil
}

func runS3Job(t *testing.T, objects ObjectStore, downloadDir string, job jobs.Job) (jobs.Job, string) {
	t.Helper()
	store := jobs.NewStore(0)
	queue := jobs.NewQueue()
	t.Cleanup(queue.Close)
	registry := transcriber.NewRegistry("echo")
	adapter := echoAdapter{input: make(chan string, 1)}
	registry.Register(adapter)
	cfg := Config{ScratchRoot: filepath.Join(t.TempDir(), "scratch"), DownloadDir: downloadDir}
	if objects != nil {
		cfg.Objects = objects
	}
	pool := New(1, store, queue, registry, nil, func(j jobs.Job) any { return j }, cfg)
	pool.Start(t.Context())

	job.Status, job.CreatedAt, job.Model = jobs.StatusPending, time.Now(), "echo"
	store.Create(job)
	queue.Push(job.ID, 1, job.CreatedAt)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := store.Get(job.ID); ok && isTerminal(j.Status) {
			select {
			case in := <-adapter.input:
				return j, in
			default:
				return j, ""
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return jobs.Job{}, ""
}

func TestPool_S3InputAndOutput(t *testing.T) {
	objects := &fakeObjects{objects: map[string][]byte{
		"s3://staging/run1/talk.wav": []byte("hello from s3\n"),
	}}
	downloads := filepath.Join(t.TempDir(), "downloads")

	job, input := runS3Job(t, objects, downloads, jobs.Job{
		ID:         "s3job",
		Path:       "s3://staging/run1/talk.wav",
		OutputPath: "s3://staging/run1/out",
		Format:     "json,txt",
	})
	if job.Status != jobs.StatusCompleted {
		t.Fatalf("status %s: %s", job.Status, job.Error)
	}

	// The adapter got a local copy in the download dir, readable by sidecars.
	if !strings.HasPrefix(input, downloads+string(filepath.Separator)) {
		t.Errorf("adapter read %s, want a file under %s", input, downloads)
	}
	if left, _ := os.ReadDir(downloads); len(left) != 0 {
		t.Errorf("download dir not cleaned up: %v", left)
	}

	want := []string{"s3://staging/run1/out/talk.wav.json", "s3://staging/run1/out/talk.wav.txt"}
	if strings.Join(job.Results, ",") != strings.Join(want, ",") {
		t.Errorf("results = %v, want %v", job.Results, want)
	}
	if job.Result != want[0] {
		t.Errorf("result = %s, want the json", job.Result)
	}
	if got := string(objects.objects["s3://staging/run1/out/talk.wav.txt"]); got != "hello from s3\n" {
		t.Errorf("uploaded txt = %q", got)
	}
}

func TestPool_S3InputWithLocalOutput(t *testing.T) {
	objects := &fakeObjects{objects: map[string][]byte{"s3://b/a.wav": []byte("hi")}}
	out := filepath.Join(t.TempDir(), "out")

	// No download dir: the copy goes in the job's scratch dir.
	job, _ := runS3Job(t, objects, "", jobs.Job{ID: "mixed", Path: "s3://b/a.wav", OutputPath: out, Format: "txt"})
	if job.Status != jobs.StatusCompleted {
		t.Fatalf("status %s: %s", job.Status, job.Error)
	}
	if want := filepath.Join(out, "a.wav.txt"); len(job.Results) != 1 || job.Results[0] != want {
		t.Errorf("results = %v, want [%s]", job.Results, want)
	}
}

func TestPool_S3Failures(t *testing.T) {
	cases := []struct {
		name    string
		objects ObjectStore
		path    string
		wantErr string
	}{
		{"missing object", &fakeObjects{objects: map[string][]byte{}}, "s3://b/nope.wav", "no such file"},
		{"no endpoint", nil, "s3://b/a.wav", "no S3 endpoint"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, _ := runS3Job(t, tc.objects, "", jobs.Job{ID: "f", Path: tc.path, OutputPath: t.TempDir(), Format: "txt"})
			if job.Status != jobs.StatusFailed || !strings.Contains(job.Error, tc.wantErr) {
				t.Fatalf("got %s %q, want FAILED with %q", job.Status, job.Error, tc.wantErr)
			}
		})
	}
}
