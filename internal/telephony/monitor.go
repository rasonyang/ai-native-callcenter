// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// A supervisor's monitoring leg is an originate (Adapter.Eavesdrop) sent with
// bgapi, so its outcome is not the command's reply but the BACKGROUND_JOB the
// switch reports once the originate has finished: +OK when the phone answered
// and the eavesdrop runs, -ERR <cause> when it did not. Changing mode ends the
// leg at the phone and originates the next one at once, and a one-line browser
// phone that has not yet let go of the call it was just told to end answers
// the new INVITE 486: the originate fails USER_BUSY and the supervisor is
// connected to nothing (measured live, #203). So a busy answer is asked again,
// a bounded number of times, when the request ended a leg at that phone, and
// only then; every failure that is not asked again is logged once.
const (
	// observerBusyRetryPause is how long a mode change waits before asking the
	// supervisor's phone again after it answered busy: time for the phone to
	// finish ending the leg this request hung up.
	observerBusyRetryPause = 500 * time.Millisecond
	// observerBusyRetries bounds how many times it asks again. A phone still
	// busy after that is taken at its word.
	observerBusyRetries = 3
)

// observerOriginate is one request's monitoring leg, from the first originate
// to its result, across the retries a busy phone earns it.
type observerOriginate struct {
	callID          uuid.UUID
	agentID         uuid.UUID
	mode            string
	extension       string
	targetChannelID string
	agentExtension  string
	// hasEndedLeg: the request ended a leg at the phone, or superseded an
	// originate to it (endObserverAt), so a busy answer is the phone still
	// letting go rather than the supervisor on another call.
	hasEndedLeg bool

	// Guarded by Coordinator.observerMu. legID is the attempt in flight, the
	// origination_uuid its BACKGROUND_JOB names; attempt counts them from 1.
	legID   string
	attempt int
}

// originateObserver sends one attempt: a fresh leg id, remembered as the
// phone's leg and registered as the originate awaiting its result before the
// command is sent, so the result, a hangup or the next mode change finds it
// whichever comes first. A retry that a newer request for the phone has
// superseded (endObserverAt) sends nothing.
//
// A send that fails is not awaited: its error is the caller's to report (the
// request's answer, or retryObserver's log line), and a late result for it
// finds nothing to act on, so it is reported once.
//
// Nothing here runs on a call's actor: the agent's leg was read from it
// before the first attempt, and the command goes out with bgapi from the
// caller's goroutine — the request's, or a retry timer's.
func (c *Coordinator) originateObserver(ctx context.Context, o *observerOriginate) error {
	legID := uuid.Must(uuid.NewV7())
	c.observerMu.Lock()
	if o.attempt > 0 && c.monitorJobs[o.extension] != o {
		c.observerMu.Unlock()
		return nil
	}
	o.attempt++
	o.legID = legID.String()
	attempt := o.attempt
	if c.observers == nil {
		c.observers = map[string]string{}
	}
	c.observers[o.extension] = o.legID
	if c.monitorJobs == nil {
		c.monitorJobs = map[string]*observerOriginate{}
	}
	c.monitorJobs[o.extension] = o
	c.observerMu.Unlock()

	slog.InfoContext(ctx, "supervisor joining a call",
		"callId", o.callID, "agentId", o.agentID, "channelId", o.targetChannelID,
		"mode", o.mode, "supervisorExtension", o.extension, "observerId", legID, "attempt", attempt)
	_, err := c.adapter.Eavesdrop(legID, o.extension, o.targetChannelID, o.mode, o.callID, o.agentExtension)
	if err != nil {
		c.observerMu.Lock()
		if c.monitorJobs[o.extension] == o {
			delete(c.monitorJobs, o.extension)
		}
		c.observerMu.Unlock()
	}
	return err
}

// HandleJob reads a BACKGROUND_JOB result. The only originate this type sends
// is a supervisor's monitoring leg, matched by the leg the job names; every
// other job is somebody else's and is ignored here.
//
// It runs on the dispatch loop, so it sends nothing and waits on nothing: a
// busy phone is asked again from a timer's goroutine after
// observerBusyRetryPause.
func (c *Coordinator) HandleJob(ctx context.Context, ev SwitchEvent) {
	c.observerMu.Lock()
	var o *observerOriginate
	for _, pending := range c.monitorJobs {
		if pending.legID == ev.JobChannelID {
			o = pending
			break
		}
	}
	if o == nil {
		c.observerMu.Unlock()
		return
	}
	attempt := o.attempt
	isRetried := !ev.IsJobOK && ev.JobCause == causeUserBusy && o.hasEndedLeg && attempt <= observerBusyRetries
	if !isRetried {
		// Settled: up, or failed for good.
		delete(c.monitorJobs, o.extension)
	}
	c.observerMu.Unlock()

	switch {
	case ev.IsJobOK:
	case isRetried:
		slog.InfoContext(ctx, "the supervisor's phone is still letting go of the previous monitoring leg; asking again",
			"callId", o.callID, "mode", o.mode, "supervisorExtension", o.extension,
			"attempt", attempt, "retryAfterMs", observerBusyRetryPause.Milliseconds())
		c.afterFunc(observerBusyRetryPause, func() { c.retryObserver(ctx, o) })
	default:
		c.observerFailed(ctx, o, attempt, ev.JobCause)
	}
}

// retryObserver asks the phone again. A send that fails ends the request's
// attempts, and nobody is waiting on this goroutine to hear it, so it is
// logged here.
func (c *Coordinator) retryObserver(ctx context.Context, o *observerOriginate) {
	err := c.originateObserver(ctx, o)
	if err == nil {
		return
	}
	c.observerMu.Lock()
	attempt := o.attempt
	c.observerMu.Unlock()
	c.observerFailed(ctx, o, attempt, err.Error())
}

// observerFailed is the one line a failed monitoring leg leaves. The request
// was answered 202 when its first originate was sent, so this is the only
// account of the supervisor being connected to nothing.
func (c *Coordinator) observerFailed(ctx context.Context, o *observerOriginate, attempts int, cause string) {
	slog.WarnContext(ctx, "the supervisor's monitoring leg failed",
		"callId", o.callID, "mode", o.mode, "supervisorExtension", o.extension,
		"cause", cause, "attempts", attempts)
}

// afterFunc runs f after d on a timer's goroutine; tests replace c.after.
func (c *Coordinator) afterFunc(d time.Duration, f func()) {
	if c.after != nil {
		c.after(d, f)
		return
	}
	time.AfterFunc(d, f)
}
