package temporalworker

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/worker"
)

type permitInfo struct {
	worker.SlotMarkUsedInfo
	permit *worker.SlotPermit
}

func (p permitInfo) Permit() *worker.SlotPermit { return p.permit }

type releaseInfo struct {
	worker.SlotReleaseInfo
	permit *worker.SlotPermit
}

func (r releaseInfo) Permit() *worker.SlotPermit { return r.permit }

func newSlots(capacity, maxSlots int, local *atomic.Int64) *Slots {
	return &Slots{
		Capacity:    capacity,
		Max:         maxSlots,
		LocalActive: func() int { return int(local.Load()) },
		Recheck:     10 * time.Millisecond,
	}
}

func TestSlotsCountPollingReservations(t *testing.T) {
	var local atomic.Int64
	s := newSlots(2, 0, &local)

	a, b := s.TryReserveSlot(nil), s.TryReserveSlot(nil)
	if a == nil || b == nil {
		t.Fatal("two free workers should give two slots")
	}
	if s.TryReserveSlot(nil) != nil {
		t.Fatal("a third slot was issued for a pool of two")
	}
	s.ReleaseSlot(releaseInfo{permit: a}) // poll came back empty
	if s.TryReserveSlot(nil) == nil {
		t.Fatal("an unused slot was not given back")
	}
}

func TestSlotsLeaveTasksForOthersWhileHTTPJobsFillThePool(t *testing.T) {
	var local atomic.Int64
	local.Store(2)
	s := newSlots(2, 0, &local)

	if s.TryReserveSlot(nil) != nil {
		t.Fatal("took a task while HTTP jobs hold every worker")
	}

	got := make(chan *worker.SlotPermit)
	go func() {
		p, _ := s.ReserveSlot(context.Background(), nil)
		got <- p
	}()
	select {
	case <-got:
		t.Fatal("reservation did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	local.Store(1) // an HTTP job finished
	select {
	case p := <-got:
		if p == nil {
			t.Fatal("nil permit")
		}
	case <-time.After(time.Second):
		t.Fatal("reservation did not notice the free worker")
	}
}

func TestSlotsDoNotCountAnAttachedJobTwice(t *testing.T) {
	var local atomic.Int64
	s := newSlots(2, 0, &local)

	p := s.TryReserveSlot(nil)
	s.MarkSlotUsed(permitInfo{permit: p})
	// Task in hand, no job yet: it still holds its worker.
	if s.TryReserveSlot(nil) == nil || s.TryReserveSlot(nil) != nil {
		t.Fatal("an in-flight activity without a job should hold one worker")
	}

	// Its job is now in the store and counted there.
	local.Store(1)
	detach := s.Attach()
	if s.TryReserveSlot(nil) != nil {
		t.Fatal("pool full: one queued job plus one polling slot")
	}
	detach()
	detach() // idempotent
}

func TestSlotsFreeTheWorkerOnceACloudJobAttaches(t *testing.T) {
	var local atomic.Int64
	s := newSlots(1, 0, &local)

	p := s.TryReserveSlot(nil)
	s.MarkSlotUsed(permitInfo{permit: p})
	if s.TryReserveSlot(nil) != nil {
		t.Fatal("pool of one is held by the in-flight activity")
	}
	// A cloud-model job: attached, but never in the local count.
	detach := s.Attach()
	defer detach()
	if s.TryReserveSlot(nil) == nil {
		t.Fatal("a cloud job should not hold the local worker")
	}
}

func TestSlotsRespectMax(t *testing.T) {
	var local atomic.Int64
	s := newSlots(10, 1, &local)

	p := s.TryReserveSlot(nil)
	s.MarkSlotUsed(permitInfo{permit: p})
	detach := s.Attach() // cloud job, frees local capacity
	defer detach()
	if s.TryReserveSlot(nil) != nil {
		t.Fatal("issued past Max")
	}
	s.ReleaseSlot(releaseInfo{permit: p})
	if s.TryReserveSlot(nil) == nil {
		t.Fatal("released slot not reusable")
	}
}

func TestReserveSlotStopsWithItsContext(t *testing.T) {
	var local atomic.Int64
	local.Store(5)
	s := newSlots(1, 0, &local)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := s.ReserveSlot(ctx, nil); err == nil {
		t.Fatal("want the context's error")
	}
}
