package temporalworker

import (
	"context"
	"sync"
	"time"

	"go.temporal.io/sdk/worker"
)

// Slots hands out Temporal activity slots only while the local (GPU) pool has
// a free worker, so a Transcribe task is only taken by a transcriber that can
// start it now and is otherwise left on the queue for another one.
//
// Temporal reserves a slot before it polls, without knowing which model the
// task wants. So the local load is counted as:
//
//	local jobs queued or running, from the store (HTTP and Temporal alike)
//	+ reserved slots still polling for a task
//	+ activities that have a task but no job yet
//
// An activity calls Attach once its job is in the store, so the job is
// counted there and not twice. A job on a cloud model is never in the local
// count, so its activity frees local capacity as soon as it attaches.
type Slots struct {
	// Capacity is the local pool's size.
	Capacity int
	// Max caps the activities taken at once whatever the pool's load, since
	// cloud-model activities don't count against Capacity.
	Max int
	// LocalActive counts local jobs that are queued or running.
	LocalActive func() int
	// Recheck is how often a blocked reservation looks at the store again;
	// jobs finishing there don't wake it.
	Recheck time.Duration

	mu       sync.Mutex
	polling  int // reserved, waiting for a task
	inFlight int // holding a task
	attached int // in-flight activities whose job is in the store
	wake     chan struct{}
}

type permitState struct{ used bool }

func (s *Slots) init() {
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
}

// free reports whether one more slot may be issued. Call with mu held.
func (s *Slots) free() bool {
	if s.Max > 0 && s.polling+s.inFlight >= s.Max {
		return false
	}
	pending := s.polling + s.inFlight - s.attached
	return s.LocalActive()+pending < s.Capacity
}

func (s *Slots) signal() {
	s.mu.Lock()
	s.init()
	wake := s.wake
	s.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// tryReserve issues a permit if a slot is free.
func (s *Slots) tryReserve() *worker.SlotPermit {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	if !s.free() {
		return nil
	}
	s.polling++
	return &worker.SlotPermit{UserData: &permitState{}}
}

func (s *Slots) ReserveSlot(ctx context.Context, _ worker.SlotReservationInfo) (*worker.SlotPermit, error) {
	recheck := s.Recheck
	if recheck <= 0 {
		recheck = time.Second
	}
	ticker := time.NewTicker(recheck)
	defer ticker.Stop()
	for {
		if permit := s.tryReserve(); permit != nil {
			return permit, nil
		}
		s.mu.Lock()
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wake:
		case <-ticker.C:
		}
	}
}

func (s *Slots) TryReserveSlot(worker.SlotReservationInfo) *worker.SlotPermit {
	return s.tryReserve()
}

func (s *Slots) MarkSlotUsed(info worker.SlotMarkUsedInfo) {
	state, _ := info.Permit().UserData.(*permitState)
	s.mu.Lock()
	defer s.mu.Unlock()
	if state == nil || state.used {
		return
	}
	state.used = true
	s.polling--
	s.inFlight++
}

func (s *Slots) ReleaseSlot(info worker.SlotReleaseInfo) {
	state, _ := info.Permit().UserData.(*permitState)
	s.mu.Lock()
	switch {
	case state == nil:
	case state.used:
		s.inFlight--
	default:
		s.polling--
	}
	s.mu.Unlock()
	s.signal()
}

func (s *Slots) MaxSlots() int { return s.Max }

// Attach marks that an in-flight activity's job is now in the store, where it
// is counted. It returns the matching Detach, which must run before the
// activity returns. Safe on a nil Slots.
func (s *Slots) Attach() (detach func()) {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	s.attached++
	s.mu.Unlock()
	// A cloud-model job just stopped counting against the local pool.
	s.signal()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.attached--
			s.mu.Unlock()
		})
	}
}

// Tuner gives activities their slots from s. The worker runs no workflows,
// local activities or Nexus tasks, so those get a token fixed supply.
func (s *Slots) Tuner() (worker.WorkerTuner, error) {
	fixed := func(n int) worker.SlotSupplier {
		supplier, _ := worker.NewFixedSizeSlotSupplier(n)
		return supplier
	}
	return worker.NewCompositeTuner(worker.CompositeTunerOptions{
		WorkflowSlotSupplier:        fixed(2),
		ActivitySlotSupplier:        s,
		LocalActivitySlotSupplier:   fixed(2),
		NexusSlotSupplier:           fixed(2),
		SessionActivitySlotSupplier: fixed(2),
	})
}
