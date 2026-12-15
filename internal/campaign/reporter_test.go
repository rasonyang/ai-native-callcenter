// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeClock is a scheduler whose time only moves when a test says so.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Duration
	tasks []*fakeTask
}

type fakeTask struct {
	at      time.Duration
	f       func()
	stopped bool
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTask{at: c.now + d, f: f}
	c.tasks = append(c.tasks, t)
	return func() bool { c.mu.Lock(); defer c.mu.Unlock(); was := !t.stopped; t.stopped = true; return was }
}

// advance moves time forward, running what falls due in order.
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	target := c.now + d
	c.mu.Unlock()
	for {
		c.mu.Lock()
		sort.SliceStable(c.tasks, func(i, j int) bool { return c.tasks[i].at < c.tasks[j].at })
		var next *fakeTask
		for _, t := range c.tasks {
			if !t.stopped && t.at <= target {
				next = t
				break
			}
		}
		if next == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		next.stopped = true
		c.now = next.at
		c.mu.Unlock()
		next.f()
	}
}

type reportRig struct {
	clock *fakeClock
	id    uuid.UUID
	mu    sync.Mutex
	cam   Campaign
	got   []Snapshot
	rep   *Reporter
}

func newRig() *reportRig {
	r := &reportRig{clock: &fakeClock{}, id: uuid.Must(uuid.NewV7())}
	r.cam = Campaign{ID: r.id, Status: StatusRunning, Progress: Progress{Activity: ActivityDialing, InFlight: 1}}
	r.rep = NewReporter(func(context.Context, uuid.UUID) (Campaign, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cam, nil
	}, func(s Snapshot) { r.mu.Lock(); r.got = append(r.got, s); r.mu.Unlock() }, r.clock, nil)
	return r
}

func (r *reportRig) set(f func(c *Campaign)) {
	r.mu.Lock()
	f(&r.cam)
	r.mu.Unlock()
	r.rep.Touch(r.id)
}

func (r *reportRig) events() []Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Snapshot(nil), r.got...)
}

func TestABurstOfChangesIsOneReportWithTheLastState(t *testing.T) {
	r := newRig()
	for i := 1; i <= 10; i++ {
		r.set(func(c *Campaign) { c.Progress.InFlight = i; c.Contacts.Done = i })
		r.clock.advance(30 * time.Millisecond)
	}
	if got := r.events(); len(got) != 0 {
		t.Fatalf("reported inside the window: %+v", got)
	}
	r.clock.advance(ReportInterval)
	got := r.events()
	if len(got) != 1 || got[0].InFlight != 10 || got[0].Contacts.Done != 10 {
		t.Fatalf("reports = %+v, want one carrying the tenth state", got)
	}
}

func TestChangesFurtherApartThanTheWindowAreReportedEach(t *testing.T) {
	r := newRig()
	r.set(func(c *Campaign) { c.Contacts.Done = 1 })
	r.clock.advance(1200 * time.Millisecond)
	r.set(func(c *Campaign) { c.Contacts.Done = 2 })
	r.clock.advance(1200 * time.Millisecond)
	got := r.events()
	if len(got) != 2 || got[0].Contacts.Done != 1 || got[1].Contacts.Done != 2 {
		t.Fatalf("reports = %+v, want two", got)
	}
}

func TestNothingIsReportedWhenNothingMoved(t *testing.T) {
	r := newRig()
	r.set(func(c *Campaign) {})
	r.clock.advance(2 * time.Second)
	if len(r.events()) != 1 {
		t.Fatalf("the first look must report the state once, got %+v", r.events())
	}
	// A touch with the same state, and a change that reverts inside a window.
	r.set(func(c *Campaign) {})
	r.clock.advance(2 * time.Second)
	r.set(func(c *Campaign) { c.Progress.InFlight = 5 })
	r.set(func(c *Campaign) { c.Progress.InFlight = 1 })
	r.clock.advance(2 * time.Second)
	if got := r.events(); len(got) != 1 {
		t.Fatalf("reports = %+v, want just the first", got)
	}
}

func TestAFinalStatusIsNeverDropped(t *testing.T) {
	r := newRig()
	r.set(func(c *Campaign) { c.Contacts.Done = 3 })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusCompleted; c.Progress = Progress{} })
	// Shutdown inside the window: Close reports what waits.
	r.rep.Close()
	got := r.events()
	if len(got) != 2 || got[1].Status != StatusCompleted || got[1].Activity != "" || got[1].InFlight != 0 {
		t.Fatalf("reports = %+v, want the completed state last", got)
	}
}

func TestOnlyARunningCampaignCarriesTheDialersAccount(t *testing.T) {
	c := Campaign{ID: uuid.Must(uuid.NewV7()), Status: StatusPaused, PauseReason: PauseManual,
		Progress: Progress{Activity: ActivityDialing, InFlight: 2}}
	s := SnapshotOf(c)
	// The calls placed before the pause are still counted (#919).
	if s.Activity != "" || s.NextDialAt != nil || s.InFlight != 2 || !s.HasInFlight || s.PauseReason != PauseManual {
		t.Errorf("snapshot = %+v", s)
	}
	c.Progress = Progress{}
	if s := SnapshotOf(c); s.InFlight != 0 || s.HasInFlight {
		t.Errorf("a paused campaign with no call in progress: snapshot = %+v, want no inFlight", s)
	}
}

// A paused or cancelled campaign keeps reporting its calls in progress until
// the last of them ends, then reports zero once and leaves the count out
// (#919).
func TestTheCallsOfAStoppedCampaignAreCountedDownToZero(t *testing.T) {
	for _, status := range []Status{StatusPaused, StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			r := newRig()
			r.set(func(c *Campaign) { c.Progress.InFlight = 3 })
			r.clock.advance(ReportInterval)
			r.set(func(c *Campaign) {
				c.Status = status
				c.Progress = Progress{InFlight: 3}
			})
			r.clock.advance(ReportInterval)
			for _, n := range []int{2, 1, 0} {
				r.set(func(c *Campaign) { c.Progress.InFlight = n })
				r.clock.advance(ReportInterval)
			}
			r.set(func(c *Campaign) { c.Contacts.Done = 1 })
			r.clock.advance(ReportInterval)

			type report struct {
				inFlight    int
				hasInFlight bool
			}
			want := []report{{3, true}, {3, true}, {2, true}, {1, true}, {0, true}, {0, false}}
			got := r.events()
			if len(got) != len(want) {
				t.Fatalf("reports = %+v, want %d", got, len(want))
			}
			for i, s := range got {
				if (report{s.InFlight, s.HasInFlight}) != want[i] {
					t.Errorf("report %d = %+v, want inFlight %d reported %v", i, s, want[i].inFlight, want[i].hasInFlight)
				}
				if i > 0 && (s.Status != status || s.Activity != "" || s.NextDialAt != nil) {
					t.Errorf("report %d = %+v, want %s and no dialer activity", i, s, status)
				}
			}
		})
	}
}

// The pause (or cancel) and the end of the last call can fall inside one
// window: the report before it is RUNNING with calls, the next one already has
// none. That next one still says zero, or a client keeps the last count it was
// given.
func TestCallsEndingInTheWindowOfTheStopAreCountedDownToZero(t *testing.T) {
	for _, status := range []Status{StatusPaused, StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			r := newRig()
			r.set(func(c *Campaign) { c.Progress.InFlight = 3 })
			r.clock.advance(ReportInterval)
			r.set(func(c *Campaign) { c.Status = status; c.Progress = Progress{} })
			r.clock.advance(ReportInterval)
			r.set(func(c *Campaign) { c.Contacts.Done = 1 })
			r.clock.advance(ReportInterval)
			got := r.events()
			if len(got) != 3 || got[0].InFlight != 3 || !got[0].HasInFlight {
				t.Fatalf("reports = %+v, want RUNNING with inFlight 3 first", got)
			}
			if s := got[1]; s.Status != status || !s.HasInFlight || s.InFlight != 0 {
				t.Errorf("report of the stop = %+v, want %s with inFlight 0", s, status)
			}
			if s := got[2]; s.HasInFlight {
				t.Errorf("report after it = %+v, want no inFlight", s)
			}
		})
	}
}

// A campaign paused with nothing in progress reports no count, as before.
func TestAPauseWithNoCallInProgressCarriesNoCount(t *testing.T) {
	r := newRig()
	r.set(func(c *Campaign) { c.Progress.InFlight = 0 })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusPaused; c.Progress = Progress{} })
	r.clock.advance(ReportInterval)
	got := r.events()
	if len(got) != 2 || !got[0].HasInFlight || got[1].Status != StatusPaused || got[1].HasInFlight {
		t.Fatalf("reports = %+v, want the paused one without inFlight", got)
	}
}

// A campaign resumed while calls placed before the pause are still in progress
// does not report them as zero: before the dialer has looked at it again, the
// running campaign carries the count the dialer lists, as the resource does.
func TestAResumeWithCallsInProgressIsNotReportedAsZero(t *testing.T) {
	r := newRig()
	r.set(func(c *Campaign) { c.Status = StatusPaused; c.Progress = Progress{InFlight: 2} })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusRunning; c.Progress = Progress{InFlight: 2} })
	r.clock.advance(ReportInterval)
	got := r.events()
	if len(got) != 2 || got[0].InFlight != 2 || !got[0].HasInFlight {
		t.Fatalf("reports = %+v, want the paused one with inFlight 2 first", got)
	}
	if s := got[1]; s.Status != StatusRunning || !s.HasInFlight || s.InFlight != 2 || s.Activity != "" {
		t.Errorf("report after the resume = %+v, want RUNNING with inFlight 2 and no activity yet", s)
	}
}

// Pause with one call up, resume, pause again at once, and the call ends: the
// RUNNING report in between was read before the dialer had any account of the
// campaign. The client still holds the count 1 from the pause, so the stopped
// campaign with no call left says 0, once (#924 review).
func TestTheZeroIsSentWhateverWasReportedSinceTheLastCount(t *testing.T) {
	for _, status := range []Status{StatusPaused, StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			r := newRig()
			r.set(func(c *Campaign) {
				c.Status = StatusPaused
				c.PauseReason = PauseManual
				c.Progress = Progress{InFlight: 1}
			})
			r.clock.advance(ReportInterval)
			r.set(func(c *Campaign) { c.Status = StatusRunning; c.PauseReason = ""; c.Progress = Progress{} })
			r.clock.advance(ReportInterval)
			r.set(func(c *Campaign) {
				c.Status = status
				if status == StatusPaused {
					c.PauseReason = PauseManual
				}
				c.Progress = Progress{}
				c.Contacts.Done = 1
			})
			r.clock.advance(ReportInterval)
			r.set(func(c *Campaign) { c.Contacts.Done = 2 })
			r.clock.advance(ReportInterval)

			got := r.events()
			if len(got) != 4 {
				t.Fatalf("reports = %+v, want 4", got)
			}
			if s := got[0]; s.Status != StatusPaused || !s.HasInFlight || s.InFlight != 1 {
				t.Errorf("report of the pause = %+v, want inFlight 1", s)
			}
			if s := got[1]; s.Status != StatusRunning || s.HasInFlight {
				t.Errorf("report of the resume = %+v, want RUNNING with no account", s)
			}
			if s := got[2]; s.Status != status || !s.HasInFlight || s.InFlight != 0 {
				t.Errorf("report of the second stop = %+v, want %s with inFlight 0", s, status)
			}
			if s := got[3]; s.HasInFlight {
				t.Errorf("report after the zero = %+v, want no inFlight", s)
			}
		})
	}
}

// The same sequence as the dialer lists it: right after the resume it still
// has the call placed before the pause and no activity yet. The RUNNING report
// carries that call, and the stop after it counts down to zero.
func TestAResumeReadBeforeTheDialerLooksCarriesItsCallsAndCountsDownToZero(t *testing.T) {
	r := newRig()
	r.set(func(c *Campaign) {
		c.Status = StatusPaused
		c.PauseReason = PauseManual
		c.Progress = Progress{InFlight: 1}
	})
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusRunning; c.PauseReason = "" })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) {
		c.Status = StatusPaused
		c.PauseReason = PauseManual
		c.Progress = Progress{}
		c.Contacts.Done = 1
	})
	r.clock.advance(ReportInterval)

	got := r.events()
	if len(got) != 3 {
		t.Fatalf("reports = %+v, want 3", got)
	}
	if s := got[1]; s.Status != StatusRunning || !s.HasInFlight || s.InFlight != 1 || s.Activity != "" {
		t.Errorf("report of the resume = %+v, want RUNNING with inFlight 1 and no activity", s)
	}
	if s := got[2]; s.Status != StatusPaused || !s.HasInFlight || s.InFlight != 0 {
		t.Errorf("report of the second pause = %+v, want inFlight 0", s)
	}
}

// No zero out of nowhere: with the zero already said, or with no count above
// zero ever reported, a stop after a resume read without an account carries
// no count.
func TestAStopAfterAResumeCarriesNoZeroThatIsNotOwed(t *testing.T) {
	r := newRig()
	r.set(func(c *Campaign) { c.Progress = Progress{Activity: ActivityDialing, InFlight: 1} })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusPaused; c.Progress = Progress{} })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusRunning; c.Progress = Progress{} })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusPaused })
	r.clock.advance(ReportInterval)
	got := r.events()
	if len(got) != 4 || !got[1].HasInFlight || got[1].InFlight != 0 {
		t.Fatalf("reports = %+v, want the first pause with inFlight 0", got)
	}
	for i, s := range got[2:] {
		if s.HasInFlight {
			t.Errorf("report %d = %+v, want no inFlight: the zero was said", i+2, s)
		}
	}

	r = newRig()
	r.set(func(c *Campaign) { c.Status = StatusPaused; c.Progress = Progress{} })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusRunning })
	r.clock.advance(ReportInterval)
	r.set(func(c *Campaign) { c.Status = StatusPaused })
	r.clock.advance(ReportInterval)
	got = r.events()
	if len(got) != 3 {
		t.Fatalf("reports = %+v, want 3", got)
	}
	for i, s := range got {
		if s.HasInFlight {
			t.Errorf("report %d = %+v, want no inFlight: no count was ever reported", i, s)
		}
	}
}
