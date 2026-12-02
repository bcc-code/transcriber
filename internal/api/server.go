package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"transcriber/internal/jobs"
	"transcriber/internal/objstore"
	"transcriber/internal/transcriber"
	"transcriber/internal/version"
)

type Server struct {
	store           *jobs.Store
	queue           *jobs.Queue // local (GPU-bound) jobs
	remoteQueue     *jobs.Queue // jobs for cloud adapters; nil sends everything to queue
	registry        *transcriber.Registry
	defaultPrompts  transcriber.DefaultPrompts
	defaultLanguage string
	s3              bool // s3:// paths can be fetched and stored
}

func NewServer(store *jobs.Store, queue, remoteQueue *jobs.Queue, registry *transcriber.Registry, defaultPrompts transcriber.DefaultPrompts, defaultLanguage string) *Server {
	return &Server{store: store, queue: queue, remoteQueue: remoteQueue, registry: registry, defaultPrompts: defaultPrompts, defaultLanguage: defaultLanguage}
}

// EnableS3 lets jobs use s3:// URLs for path and output_path. Without it they
// are refused, since no worker could fetch them.
func (s *Server) EnableS3() { s.s3 = true }

// Routes mounts staticHandler at "/" when non-nil; API patterns take precedence.
func (s *Server) Routes(staticHandler http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /transcription/job", s.createJob)
	mux.HandleFunc("GET /transcription/job/{id}", s.getJob)
	mux.HandleFunc("DELETE /transcription/job/{id}", s.cancelJob)
	mux.HandleFunc("GET /transcription/jobs", s.listJobs)
	mux.HandleFunc("GET /models", s.listModels)
	mux.HandleFunc("GET /config", s.config)
	mux.HandleFunc("GET /stats", s.stats)
	mux.HandleFunc("GET /version", s.version)
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /openapi.yaml", s.openapi)
	mux.HandleFunc("GET /docs", s.docs)
	mux.HandleFunc("GET /docs/redoc.standalone.js", s.docsRedocJS)
	if staticHandler != nil {
		mux.Handle("/", staticHandler)
	}
	return mux
}

// ErrInvalidInput marks a submission the caller has to fix; retrying it can't help.
var ErrInvalidInput = errors.New("invalid input")

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var in TranscribeInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	stored, created, err := s.Submit(in, r.Header.Get("Idempotency-Key"))
	switch {
	case errors.Is(err, ErrInvalidInput):
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), ErrInvalidInput.Error()+": "))
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	case !created:
		writeJSON(w, http.StatusOK, ToDTO(stored))
		return
	}
	writeJSON(w, http.StatusAccepted, ToDTO(stored))
}

// Submit validates in, fills in the server's defaults and queues the job. A
// repeated idempotencyKey returns the job it first created, with created false.
// Errors wrapping ErrInvalidInput are the caller's to fix.
func (s *Server) Submit(in TranscribeInput, idempotencyKey string) (jobs.Job, bool, error) {
	invalid := func(msg string) (jobs.Job, bool, error) {
		return jobs.Job{}, false, fmt.Errorf("%w: %s", ErrInvalidInput, msg)
	}
	if in.Path == "" {
		return invalid("missing path")
	}
	if in.OutputPath == "" {
		return invalid("missing output_path")
	}
	for field, value := range map[string]string{"path": in.Path, "output_path": in.OutputPath} {
		if !objstore.IsURL(value) {
			continue
		}
		if !s.s3 {
			return invalid(field + " is an s3:// URL but this transcriber has no S3 endpoint configured")
		}
		u, err := objstore.Parse(value)
		if err != nil {
			return invalid(field + ": " + err.Error())
		}
		if field == "path" && u.Key == "" {
			return invalid("path names a bucket, not a file")
		}
	}
	if in.TimeoutSeconds < 0 {
		return invalid("timeout_seconds must be >= 0")
	}
	if in.Priority <= 0 {
		in.Priority = 1000
	}

	model := in.Model
	if model == "" {
		def, ok := s.registry.Default()
		if !ok {
			return jobs.Job{}, false, errors.New("no default model configured")
		}
		model = def.ID()
	} else if _, ok := s.registry.Get(model); !ok {
		return invalid("unknown model: " + model)
	}

	prompt := in.Prompt
	if prompt == "" {
		// Resolve aliases so e.g. "elevenlabs-scribe" gets the keyterm list.
		adapter, _ := s.registry.Get(model)
		prompt = s.defaultPrompts.For(adapter.ID())
	}

	language := in.Language
	if language == "" {
		language = s.defaultLanguage
	}

	job := jobs.Job{
		ID:             newID(),
		Path:           in.Path,
		Language:       transcriber.NormalizeLanguage(language),
		Format:         in.Format,
		OutputPath:     in.OutputPath,
		Priority:       in.Priority,
		Callback:       in.Callback,
		Model:          model,
		Prompt:         prompt,
		Timeout:        time.Duration(in.TimeoutSeconds) * time.Second,
		IdempotencyKey: idempotencyKey,
		Status:         jobs.StatusPending,
		CreatedAt:      time.Now(),
	}
	if in.SubtitleOptions != nil {
		job.Subtitle = *in.SubtitleOptions
	}
	stored, created := s.store.CreateOrGet(job)
	if created {
		s.queueFor(stored.Model).Push(stored.ID, stored.Priority, stored.CreatedAt)
	}
	return stored, created, nil
}

// queueFor picks the queue for a model: cloud adapters run in their own pool so
// they neither wait behind nor hold up local GPU jobs.
func (s *Server) queueFor(model string) *jobs.Queue {
	if s.remoteQueue != nil && s.registry.IsRemote(model) {
		return s.remoteQueue
	}
	return s.queue
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, ok := s.store.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, ToDTO(job))
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.Cancel(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, ToDTO(job))
}

// Cancel stops a running job or drops a queued one, and returns the job as it
// is afterwards. A running job ends as CANCELED once its worker sees the
// cancel, which takes a moment. False if there is no such job.
func (s *Server) Cancel(id string) (jobs.Job, bool) {
	if _, ok := s.store.Get(id); !ok {
		return jobs.Job{}, false
	}
	if !s.store.Cancel(id) {
		s.store.Update(id, func(j *jobs.Job) {
			if j.Status == jobs.StatusPending {
				j.Status = jobs.StatusCanceled
				j.EndedAt = time.Now()
			}
		})
	}
	return s.store.Get(id)
}

// Job returns a job's current state.
func (s *Server) Job(id string) (jobs.Job, bool) {
	return s.store.Get(id)
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	all := s.store.List()
	out := make([]TranscribeJob, 0, len(all))
	for _, j := range all {
		out = append(out, ToDTO(j))
	}
	writeJSON(w, http.StatusOK, out)
}

type modelInfo struct {
	ID            string                  `json:"id"`
	Name          string                  `json:"name"`
	Default       bool                    `json:"default"`
	PromptStyle   transcriber.PromptStyle `json:"prompt_style"`
	DefaultPrompt string                  `json:"default_prompt"`
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	defaultID := s.registry.DefaultID()
	models := s.registry.List()
	out := make([]modelInfo, 0, len(models))
	for _, m := range models {
		out = append(out, modelInfo{
			ID:            m.ID(),
			Name:          m.Name(),
			Default:       m.ID() == defaultID,
			PromptStyle:   transcriber.PromptStyleFor(m.ID()),
			DefaultPrompt: s.defaultPrompts.For(m.ID()),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) config(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"default_prompt":   s.defaultPrompts.Text,
		"default_keyterms": s.defaultPrompts.Keyterms,
		"default_language": s.defaultLanguage,
	})
}

// stats reports counts with capitalized JSON keys; Processed = any terminal status.
func (s *Server) stats(w http.ResponseWriter, _ *http.Request) {
	var out struct {
		Queued    int `json:"Queued"`
		Running   int `json:"Running"`
		Processed int `json:"Processed"`
	}
	for _, j := range s.store.List() {
		switch j.Status {
		case jobs.StatusPending:
			out.Queued++
		case jobs.StatusRunning:
			out.Running++
		case jobs.StatusCompleted, jobs.StatusFailed, jobs.StatusCanceled:
			out.Processed++
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, version.Get())
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	if _, ok := s.registry.Default(); !ok {
		writeError(w, http.StatusServiceUnavailable, "no default model")
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
