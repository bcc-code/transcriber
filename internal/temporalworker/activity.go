// Package temporalworker lets bcc-media-flows run transcriptions as a Temporal
// activity served by the transcriber itself, so no flows worker has to sit
// between Temporal and the HTTP API polling for the result.
//
// The activity only takes files in object storage: the input is an s3:// URL
// and the results are uploaded under an s3:// prefix, so a transcriber needs
// no access to flows' storage. Local paths are refused.
package temporalworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"transcriber/internal/api"
	"transcriber/internal/formats"
	"transcriber/internal/jobs"
	"transcriber/internal/objstore"
)

// ActivityName is what flows' workflows schedule and record in their history.
// Renaming it breaks replay of running workflows.
const ActivityName = "Transcribe"

// Error types flows' workflows may match on. They are not retried.
const (
	ErrorTypeJobTimeout  = "TRANSCRIBER_JOB_TIMEOUT"
	ErrorTypeCanceled    = "transcription_canceled"
	ErrorTypeInvalid     = "invalid_input"
	ErrorTypeBadResults  = "transcription_results"
	errorTypeInterrupted = "transcriber_shutting_down"
)

// Params is flows' activities.TranscribeParams. Field names are the wire format.
type Params struct {
	// File is the input, s3://bucket/key.
	File URL
	// DestinationPath is the s3://bucket/prefix the results are uploaded under.
	DestinationPath URL
	Language        string
	Model           string
}

// URL is an s3:// URL on the wire. A value that isn't a JSON string, such as
// flows' old {Drive, Path} object, is kept as its raw JSON so the activity
// refuses it as invalid input. Failing to decode it instead would be a
// retryable error, retried until the attempts run out.
type URL string

func (u *URL) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*u = URL(s)
		return nil
	}
	*u = URL(b)
	return nil
}

// Response is flows' activities.TranscribeResponse: the s3:// URLs of the
// results, every one always set.
type Response struct {
	JSONPath     string
	SRTPath      string
	WordsSRTPath string
	TXTPath      string
	Model        string `json:",omitempty"`
	NoSpeech     bool   `json:",omitempty"`
}

// Jobs is the part of the API server the activity drives, the same path an
// HTTP submission takes.
type Jobs interface {
	Submit(in api.TranscribeInput, idempotencyKey string) (jobs.Job, bool, error)
	Job(id string) (jobs.Job, bool)
	Cancel(id string) (jobs.Job, bool)
}

type Activities struct {
	// Jobs must accept s3:// paths (api.Server.EnableS3).
	Jobs Jobs
	// PollInterval is how often the job is checked and the activity heartbeats.
	PollInterval time.Duration
	// Slots, when set, is the worker's activity slot supplier, told once the
	// job is in the store and counted there.
	Slots *Slots
}

// heartbeat lets a retry find the previous attempt's job. Job IDs are random,
// so a job in this store with that ID is that job, whichever host it was
// submitted from. Extra fields from flows' older activity are ignored.
type heartbeat struct {
	JobID string `json:"job_id"`
}

// Transcribe runs one transcription and returns the files it wrote.
func (a *Activities) Transcribe(ctx context.Context, in Params) (*Response, error) {
	log := activity.GetLogger(ctx)

	if err := checkS3(string(in.File), true); err != nil {
		return nil, temporal.NewNonRetryableApplicationError("File: "+err.Error(), ErrorTypeInvalid, err)
	}
	if err := checkS3(string(in.DestinationPath), false); err != nil {
		return nil, temporal.NewNonRetryableApplicationError("DestinationPath: "+err.Error(), ErrorTypeInvalid, err)
	}

	job, err := a.resumeOrSubmit(ctx, in)
	if err != nil {
		return nil, err
	}
	detach := a.Slots.Attach()
	defer detach()

	// Right away, so an attempt that dies from here on leaves the job for its retry.
	hb := heartbeat{JobID: job.ID}
	activity.RecordHeartbeat(ctx, hb)
	log.Info("Waiting for transcription", "jobID", job.ID, "model", job.Model, "path", job.Path)

	job, err = a.wait(ctx, hb)
	if err != nil {
		return nil, err
	}
	log.Info("Transcription finished", "jobID", job.ID, "noSpeech", job.NoSpeech, "duration", job.Duration)

	response, err := a.response(job)
	if err != nil {
		// The same job writes the same files, so a retry would fail the same way.
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), ErrorTypeBadResults, err)
	}
	return response, nil
}

// resumeOrSubmit picks up the previous attempt's job when it is still in this
// store and worth waiting for, and submits a new one otherwise.
func (a *Activities) resumeOrSubmit(ctx context.Context, in Params) (jobs.Job, error) {
	log := activity.GetLogger(ctx)

	if prev := previousJobID(ctx); prev != "" {
		job, ok := a.Jobs.Job(prev)
		switch {
		case !ok:
			log.Info("Previous attempt's job is not on this transcriber; submitting a new one", "jobID", prev)
		case job.Status == jobs.StatusFailed && !timedOut(job):
			log.Warn("Previous attempt's job failed; submitting a new one", "jobID", prev, "error", job.Error)
		case job.Status == jobs.StatusCanceled:
			// Most likely the previous attempt's own cancel, when it timed out
			// or its worker stopped, so not a reason to give up.
			log.Warn("Previous attempt's job was canceled; submitting a new one", "jobID", prev)
		default:
			// Queued and running jobs are waited on, a completed one returns its
			// result, and a timed-out one fails as such.
			log.Info("Resuming previous attempt's job", "jobID", prev, "status", job.Status)
			return job, nil
		}
	}

	job, _, err := a.Jobs.Submit(api.TranscribeInput{
		Path:       string(in.File),
		OutputPath: string(in.DestinationPath),
		Language:   in.Language,
		Model:      in.Model,
		Format:     "all",
	}, idempotencyKey(ctx))
	if errors.Is(err, api.ErrInvalidInput) {
		return jobs.Job{}, temporal.NewNonRetryableApplicationError(err.Error(), ErrorTypeInvalid, err)
	}
	return job, err
}

// checkS3 accepts only s3:// URLs; file says the URL must name an object.
func checkS3(value string, file bool) error {
	if !objstore.IsURL(value) {
		return fmt.Errorf("want an %sbucket/key URL, got %q", objstore.Scheme, value)
	}
	u, err := objstore.Parse(value)
	if err != nil {
		return err
	}
	if file && u.Key == "" {
		return fmt.Errorf("%s names a bucket, not a file", value)
	}
	return nil
}

func previousJobID(ctx context.Context) string {
	if !activity.HasHeartbeatDetails(ctx) {
		return ""
	}
	var hb heartbeat
	// flows' first activity heartbeated the bare string "Transcribe"; that
	// fails to decode and is treated as no job.
	if err := activity.GetHeartbeatDetails(ctx, &hb); err != nil {
		return ""
	}
	return hb.JobID
}

// idempotencyKey is per attempt, because a reused key returns the old job even
// when it failed. The run ID, because a rerun can reuse a workflow ID.
func idempotencyKey(ctx context.Context) string {
	info := activity.GetInfo(ctx)
	return fmt.Sprintf("temporal/%s/%s/%d", info.WorkflowExecution.RunID, info.ActivityID, info.Attempt)
}

func (a *Activities) wait(ctx context.Context, hb heartbeat) (jobs.Job, error) {
	interval := a.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		activity.RecordHeartbeat(ctx, hb)

		job, ok := a.Jobs.Job(hb.JobID)
		if !ok {
			return jobs.Job{}, fmt.Errorf("transcription job %s disappeared from the store", hb.JobID)
		}
		switch job.Status {
		case jobs.StatusCompleted:
			return job, nil
		case jobs.StatusFailed:
			if timedOut(job) {
				// Another attempt would run into the same limit and spend it on the GPU again.
				err := fmt.Errorf("transcription job %s stopped at the transcriber's job timeout", job.ID)
				return job, temporal.NewNonRetryableApplicationError(err.Error(), ErrorTypeJobTimeout, err)
			}
			return job, fmt.Errorf("transcription job %s failed: %s", job.ID, job.Error)
		case jobs.StatusCanceled:
			// Someone stopped it on the transcriber. A retry would undo that.
			err := fmt.Errorf("transcription job %s was canceled on the transcriber", job.ID)
			return job, temporal.NewNonRetryableApplicationError(err.Error(), ErrorTypeCanceled, err)
		}

		select {
		case <-ctx.Done():
			// Timed out or canceled in Temporal: nobody wants the result, and a
			// retry would otherwise run beside it.
			a.cancelAndSettle(hb.JobID)
			return job, ctx.Err()
		case <-activity.GetWorkerStopChannel(ctx):
			// The transcriber is going down. Canceling here rather than leaving
			// the job to be recovered on restart means the retry, which may land
			// on another transcriber, is the only run.
			a.cancelAndSettle(hb.JobID)
			return job, temporal.NewApplicationError("transcriber shut down during the job", errorTypeInterrupted)
		case <-ticker.C:
		}
	}
}

// cancelAndSettle cancels a job and waits briefly for its worker to mark it
// CANCELED. During shutdown the pools stop right after, and a job still
// RUNNING then would be requeued on the next start with nobody waiting for it.
func (a *Activities) cancelAndSettle(id string) {
	if _, ok := a.Jobs.Cancel(id); !ok {
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := a.Jobs.Job(id)
		if !ok || isTerminal(job.Status) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (a *Activities) response(job jobs.Job) (*Response, error) {
	byFormat := map[string]string{}
	for _, result := range job.Results {
		// Before the extension check: ".words.srt" also ends in ".srt".
		if strings.HasSuffix(result, "."+formats.WordsSRT) {
			byFormat[formats.WordsSRT] = result
			continue
		}
		if i := strings.LastIndex(result, "."); i >= 0 {
			byFormat[result[i+1:]] = result
		}
	}

	var errs []error
	path := func(format string) string {
		url, ok := byFormat[format]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("transcriber wrote no %s file", format))
		case !objstore.IsURL(url):
			errs = append(errs, fmt.Errorf("%s result %s was not uploaded", format, url))
		}
		return url
	}
	response := &Response{
		JSONPath:     path(formats.JSON),
		SRTPath:      path(formats.SRT),
		WordsSRTPath: path(formats.WordsSRT),
		TXTPath:      path(formats.TXT),
		Model:        job.Model,
		NoSpeech:     job.NoSpeech,
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return response, nil
}

// timedOut reports whether the pool stopped the job at its time limit.
func timedOut(job jobs.Job) bool {
	return job.Status == jobs.StatusFailed && job.Error == "timeout"
}

func isTerminal(status string) bool {
	return status == jobs.StatusCompleted || status == jobs.StatusFailed || status == jobs.StatusCanceled
}
