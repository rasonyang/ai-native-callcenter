// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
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
	// voiceRetryPause is how long restoreVoice waits before it looks again after
	// a command the switch did not answer.
	voiceRetryPause = 500 * time.Millisecond
)

// MonitoringState is where a supervisor's monitoring of a call stands.
type MonitoringState string

const (
	MonitoringStateConnecting MonitoringState = "CONNECTING"
	MonitoringStateUp         MonitoringState = "UP"
	MonitoringStateFailed     MonitoringState = "FAILED"
)

// causeNotSent is the cause of a monitoring leg whose originate the switch did
// not confirm. A word of our own: no hangup said it.
const causeNotSent = "NOT_SENT"

// releasedLegLooks is how often a leg given up before its originate had
// reported is looked for, lateHangupWait apart: for longer than the originate
// asks the phone.
const releasedLegLooks = 10

// releasedLeg is a monitoring leg this process has given up or is ending, with
// the phone it was for, until it is known to have ended.
type releasedLeg struct {
	extension string
	// isLookedFor: its originate may still make the channel (endReleased), so
	// that it is not there yet says nothing.
	isLookedFor bool
}

// Monitoring is one supervisor's monitoring of one agent's call, as the API
// and the event stream show it (the contract's Monitoring).
type Monitoring struct {
	CallID               uuid.UUID       `json:"callId"`
	AgentID              uuid.UUID       `json:"agentId"`
	AgentExtensionNumber string          `json:"agentExtensionNumber"`
	Mode                 string          `json:"mode"`
	State                MonitoringState `json:"state"`
	EnteredAt            time.Time       `json:"enteredAt"`
	IsModeChange         bool            `json:"isModeChange"`
	IsInterrupted        bool            `json:"isInterrupted"`
	Cause                string          `json:"cause,omitempty"`
}

// observerOriginate is one request's monitoring leg, from the first originate
// across the retries a busy phone earns it to the leg's end, and with it the
// state its supervisor is shown.
type observerOriginate struct {
	callID          uuid.UUID
	agentID         uuid.UUID
	supervisorID    uuid.UUID
	mode            string
	extension       string
	targetChannelID string
	agentExtension  string
	// hasEndedLeg: the request ended a leg at the phone, or superseded a request
	// for it that had not settled, so a busy answer is the phone still letting
	// go rather than the supervisor on another call.
	hasEndedLeg bool

	// Guarded by Coordinator.observerMu. legID is the attempt in flight, the
	// origination_uuid its BACKGROUND_JOB names, and empty while the request
	// still waits for the old leg's kill; attempt counts them from 1, and sentAt
	// is when it was sent.
	legID   string
	attempt int
	sentAt  time.Time
	// endedCause is the hangup of legID when it was read before the job's
	// result, which decides what it means.
	endedCause string
	// isLeaving: the supervisor asked to leave, so the leg's ending is the
	// answer to that and not a failure.
	isLeaving bool
	// isPausing: the phone was busy with legID and is asked again shortly, so
	// that this leg is gone says nothing.
	isPausing bool
	// isMutedSince: the agent was muted after this leg was asked for, so the
	// mute may run after it. It is looked at when the leg comes up (keepHeard).
	isMutedSince  bool
	state         MonitoringState
	enteredAt     time.Time
	cause         string
	isModeChange  bool
	isInterrupted bool
}

func (o *observerOriginate) shown() Monitoring {
	return Monitoring{
		CallID: o.callID, AgentID: o.agentID, AgentExtensionNumber: o.agentExtension,
		Mode: o.mode, State: o.state, EnteredAt: o.enteredAt,
		IsModeChange: o.isModeChange, IsInterrupted: o.isInterrupted, Cause: o.cause,
	}
}

// publishMonitoring tells a supervisor what they are monitoring now. The
// caller holds observerMu, so the events leave in the order of the changes.
func (c *Coordinator) publishMonitoring(ctx context.Context, supervisorID uuid.UUID) {
	payload := map[string]any{}
	if o := c.monitoring[supervisorID]; o != nil {
		payload["monitoring"] = o.shown()
	}
	c.pub.Publish(ctx, events.Event{
		Type: events.TypeAgentMonitoringChanged, AgentID: &supervisorID, Payload: payload,
	}, events.Scope{AgentIDs: []uuid.UUID{supervisorID}, IsPrivate: true})
}

// enterMonitoring moves a leg's supervisor to a state, unless the leg is no
// longer the one they are shown. The caller holds observerMu.
func (c *Coordinator) enterMonitoring(ctx context.Context, o *observerOriginate, state MonitoringState, cause string) {
	if c.monitoring[o.supervisorID] != o {
		return
	}
	o.state, o.cause, o.enteredAt = state, cause, c.clock()
	c.publishMonitoring(ctx, o.supervisorID)
}

// dropMonitoring ends a leg's state without a message, and with it whatever is
// still being asked of the phone. The caller holds observerMu.
func (c *Coordinator) dropMonitoring(ctx context.Context, o *observerOriginate) {
	if c.monitorJobs[o.extension] == o {
		delete(c.monitorJobs, o.extension)
	}
	if c.monitoring[o.supervisorID] != o {
		return
	}
	delete(c.monitoring, o.supervisorID)
	c.publishMonitoring(ctx, o.supervisorID)
}

// beginMonitoring shows a new request as connecting and takes the legs it
// replaces, which the caller ends: the supervisor's own, at whichever phone it
// was raised, and whatever is at the phone they use now. All of it is one step,
// so of two requests at once the later one holds and no leg is left without a
// state. The agent's leg is looked up under the same lock: its hangup is on the
// call before dropMonitoringOf looks for its states, so it is seen here or
// there. A request that is refused changes nothing.
func (c *Coordinator) beginMonitoring(ctx context.Context, o *observerOriginate) (ended map[string]string, err error) {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	err = c.registry.Do(o.callID, func(call *Call) {
		for _, p := range call.Parties {
			if p.IsActive() && p.AgentID != nil && *p.AgentID == o.agentID {
				o.targetChannelID, o.agentExtension = p.ChannelID, p.ExtensionNumber
				return
			}
		}
	})
	if err == nil && o.targetChannelID == "" {
		err = ErrNoAgentLeg
	}
	if err != nil {
		return nil, err
	}

	ended = map[string]string{}
	take := func(extension string) {
		legID, isPending := c.takeObserver(ctx, extension)
		if legID != "" {
			ended[legID] = extension
		}
		o.hasEndedLeg = o.hasEndedLeg || legID != "" || isPending
	}
	previous := c.monitoring[o.supervisorID]
	if previous != nil {
		take(previous.extension)
		// It may still be waiting for the kill of the leg before it.
		o.hasEndedLeg = o.hasEndedLeg || previous.state == MonitoringStateConnecting
	}
	take(o.extension)
	for _, other := range c.monitoring {
		if other != previous && other.extension == o.extension {
			c.dropMonitoring(ctx, other) // somebody else was at this phone
		}
	}
	if previous != nil && previous.callID == o.callID && previous.agentID == o.agentID {
		o.isModeChange = previous.state == MonitoringStateUp && previous.mode != o.mode ||
			previous.state == MonitoringStateConnecting && previous.isModeChange
	}
	c.monitoring[o.supervisorID] = o
	c.enterMonitoring(ctx, o, MonitoringStateConnecting, "")
	return ended, nil
}

// Monitoring is what a supervisor is monitoring, if anything.
func (c *Coordinator) Monitoring(supervisorID uuid.UUID) (Monitoring, bool) {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	o := c.monitoring[supervisorID]
	if o == nil {
		return Monitoring{}, false
	}
	return o.shown(), true
}

// LeaveMonitoring ends a supervisor's own monitoring leg, and a retry still
// waiting to raise one. With nothing to end it is a success. An error means the
// leg may still be up, and then it is still shown; esl.ErrTimeout that the kill
// was sent and may still run, in which case the leg's hangup ends the state.
func (c *Coordinator) LeaveMonitoring(ctx context.Context, supervisorID uuid.UUID) error {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	o := c.monitoring[supervisorID]
	if o == nil {
		return nil
	}
	if legID := c.observers[o.extension]; legID != "" && legID == o.legID {
		o.isLeaving = true
		c.observerMu.Unlock()
		slog.InfoContext(ctx, "the supervisor leaves the call they monitor",
			"callId", o.callID, "mode", o.mode, "supervisorExtension", o.extension, "channelId", legID)
		err := c.adapter.Hangup(legID, "NORMAL_CLEARING")
		c.observerMu.Lock()
		if err != nil && !isNoSuchChannel(err) {
			o.isLeaving = errors.Is(err, esl.ErrTimeout)
			return err
		}
		if c.observers[o.extension] == o.legID {
			c.releaseObserver(ctx, o.extension)
		}
	}
	if o.state != MonitoringStateFailed {
		c.dropMonitoring(ctx, o)
	}
	return nil
}

// releaseObserver forgets the leg at a phone that is being ended, or given up.
// One whose originate has not reported, or was not confirmed, is remembered
// until it has: the originate may not have made the channel yet, and the leg
// would come up with nobody shown it. HandleJob ends it then, a reconcile that
// finds it, or endReleased when the result is lost. It counts as hung up from
// here on, for a reconcile that read it before. The caller holds observerMu.
func (c *Coordinator) releaseObserver(ctx context.Context, extension string) (legID string, isPending bool) {
	legID = c.observers[extension]
	delete(c.observers, extension)
	job, isPending := c.monitorJobs[extension]
	delete(c.monitorJobs, extension)
	if legID == "" {
		return legID, isPending
	}
	c.talking.hangup(legID)
	if o := c.monitoringOfLeg(legID); isPending && !job.isPausing || o != nil && o.cause == causeNotSent {
		c.releasedLegs[legID] = releasedLeg{extension: extension, isLookedFor: true}
		c.endReleased(ctx, legID, releasedLegLooks)
	}
	return legID, isPending
}

// takeObserver is releaseObserver for a leg the caller ends. It is remembered
// in the same step, before the kill is sent, until it is known to have ended:
// a kill the switch did not get, or did not confirm, leaves the leg up, and the
// reconcile that finds it ends it. The caller holds observerMu.
func (c *Coordinator) takeObserver(ctx context.Context, extension string) (legID string, isPending bool) {
	legID, isPending = c.releaseObserver(ctx, extension)
	if _, isKnown := c.releasedLegs[legID]; legID != "" && !isKnown {
		c.releasedLegs[legID] = releasedLeg{extension: extension}
	}
	return legID, isPending
}

// observerKiller is the switch as EndLeg uses it on a monitoring leg: a kill
// the switch has confirmed is the end of the leg, also for a reconcile that
// read it before, and one it has no channel for is forgotten, unless its
// originate may still make it.
type observerKiller struct {
	*Adapter
	c *Coordinator
}

func (k observerKiller) Hangup(channelID, cause string) error {
	err := k.Adapter.Hangup(channelID, cause)
	k.c.observerMu.Lock()
	defer k.c.observerMu.Unlock()
	switch {
	case err == nil:
		k.c.talking.hangup(channelID)
		delete(k.c.releasedLegs, channelID)
	case isNoSuchChannel(err) && !k.c.releasedLegs[channelID].isLookedFor:
		delete(k.c.releasedLegs, channelID)
	}
	return err
}

// killReleased ends a released leg from a timer's goroutine, unless it has ended
// by then.
func (c *Coordinator) killReleased(ctx context.Context, legID string) {
	c.afterFunc(0, func() {
		c.observerMu.Lock()
		leg, isOpen := c.releasedLegs[legID]
		c.observerMu.Unlock()
		if isOpen {
			c.endObserverLeg(ctx, leg.extension, legID)
		}
	})
}

// endSurplusLeg ends a leg that is not the one held at its phone, remembered as
// takeObserver remembers one that is. The caller holds observerMu.
func (c *Coordinator) endSurplusLeg(ctx context.Context, o *observerOriginate) {
	c.releasedLegs[o.legID] = releasedLeg{extension: o.extension}
	c.killReleased(ctx, o.legID)
}

// endReleased looks for a released leg while its originate has not reported,
// and ends it when it is there.
func (c *Coordinator) endReleased(ctx context.Context, legID string, looks int) {
	c.afterFunc(lateHangupWait, func() {
		c.observerMu.Lock()
		leg, isOpen := c.releasedLegs[legID]
		if isOpen && looks == 1 {
			c.releasedLegs[legID] = releasedLeg{extension: leg.extension}
		}
		c.observerMu.Unlock()
		if !isOpen {
			return
		}
		if isUp, err := c.adapter.ChannelExists(legID); err == nil && isUp {
			c.endObserverLeg(ctx, leg.extension, legID)
		}
		if looks > 1 {
			c.endReleased(ctx, legID, looks-1)
		}
	})
}

// dropMonitoringOf ends the states of everybody monitoring a leg that has
// ended: the call they were on is over, which is no failure.
func (c *Coordinator) dropMonitoringOf(ctx context.Context, channelID string) {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	for _, o := range c.monitoring {
		if o.targetChannelID == channelID {
			c.dropMonitoring(ctx, o)
		}
	}
}

// monitoringOfLeg is the state a monitoring leg belongs to, nil for none. The
// caller holds observerMu.
func (c *Coordinator) monitoringOfLeg(legID string) *observerOriginate {
	for _, o := range c.monitoring {
		if o.legID == legID {
			return o
		}
	}
	return nil
}

// observerEnded reads the hangup of a monitoring leg. One this process ended is
// no longer held and changes nothing, so the end of an old leg never touches
// the one that took its place at the phone.
func (c *Coordinator) observerEnded(ctx context.Context, legID, cause string) {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	c.talking.hangup(legID)
	delete(c.releasedLegs, legID)
	isHeld := false
	for extension, held := range c.observers {
		if held == legID {
			delete(c.observers, extension)
			isHeld = true
		}
	}
	o := c.monitoringOfLeg(legID)
	switch {
	case !isHeld || o == nil:
	case o.isLeaving:
		c.dropMonitoring(ctx, o)
	case o.state == MonitoringStateConnecting:
		o.endedCause = cause
	case o.state == MonitoringStateUp:
		c.observerInterrupted(ctx, o, cause)
	}
}

// observerInterrupted tells a supervisor that their leg ended while the agent's
// call goes on. The agent's leg ends milliseconds before or after when the call
// is over, so its hangup is given lateHangupWait to arrive and end the state
// first. The caller holds observerMu.
func (c *Coordinator) observerInterrupted(ctx context.Context, o *observerOriginate, cause string) {
	c.afterFunc(lateHangupWait, func() {
		c.observerMu.Lock()
		defer c.observerMu.Unlock()
		o.isInterrupted = true
		c.enterMonitoring(ctx, o, MonitoringStateFailed, cause)
	})
}

// CheckMonitoring asks the switch, in the background, what became of a
// supervisor's leg. A hangup or a job result dropped while the link stayed up
// would otherwise leave them listening, or connecting, to nothing until the
// agent's call ends, or in the call with the page saying that they are not.
func (c *Coordinator) CheckMonitoring(ctx context.Context, supervisorID uuid.UUID) {
	go c.checkMonitoring(context.WithoutCancel(ctx), supervisorID)
}

func (c *Coordinator) checkMonitoring(ctx context.Context, supervisorID uuid.UUID) {
	c.observerMu.Lock()
	o := c.monitoring[supervisorID]
	if o == nil || o.legID == "" || o.state == MonitoringStateFailed && o.cause != causeNotSent {
		c.observerMu.Unlock()
		return
	}
	legID, state := o.legID, o.state
	c.observerMu.Unlock()
	isGone := func() bool {
		isUp, err := c.adapter.ChannelExists(legID)
		return err == nil && !isUp
	}
	if !isGone() {
		if state != MonitoringStateUp {
			c.checkAnswered(ctx, o, legID)
		}
		return
	}
	// Its events may be on their way, or the channel not made yet.
	c.afterFunc(lateHangupWait, func() {
		if !isGone() {
			return
		}
		c.observerMu.Lock()
		defer c.observerMu.Unlock()
		if c.monitoring[supervisorID] != o || o.legID != legID || o.isPausing || o.state != state ||
			state == MonitoringStateFailed || state == MonitoringStateUp && c.observers[o.extension] != legID {
			return // it has changed since, or its ending is being told
		}
		cause := o.endedCause
		if cause == "" {
			cause = VanishedCause
		}
		c.releaseObserver(ctx, o.extension)
		o.isInterrupted = o.state == MonitoringStateUp
		c.enterMonitoring(ctx, o, MonitoringStateFailed, cause)
	})
}

// checkAnswered shows a leg as up whose phone has answered without its job's
// result having been read.
func (c *Coordinator) checkAnswered(ctx context.Context, o *observerOriginate, legID string) {
	d, err := c.adapter.dumpHeaders(legID)
	if err != nil || !d.isAnswered() {
		return
	}
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	if c.observers[o.extension] != legID || o.state == MonitoringStateUp {
		return // it has ended, was replaced or left, or has reported since
	}
	delete(c.monitorJobs, o.extension)
	c.observerCameUp(ctx, o)
}

// adoptObserver takes up a monitoring leg the switch has and this process does
// not know, or whose result it missed: after a restart, or a link that was
// down. A leg stamped by a build that did not name the supervisor is left
// alone, as is one whose agent is no longer on the call.
func (c *Coordinator) adoptObserver(ctx context.Context, d dumped) {
	supervisorID, supervisorErr := uuid.Parse(d.variable(observerAgentVar))
	agentID, agentErr := uuid.Parse(d.variable(observedAgentVar))
	callID, callErr := uuid.Parse(d.variable("sip_h_X-AICC-Call-Id"))
	if supervisorErr != nil || agentErr != nil || callErr != nil {
		return
	}
	o := &observerOriginate{
		callID: callID, agentID: agentID, supervisorID: supervisorID,
		mode: d.variable(ObserverVar), extension: d.variable("dialed_user"),
		agentExtension:  d.variable("origination_caller_id_number"),
		targetChannelID: d.variable(observedChannelVar),
		legID:           d.get("Unique-ID"), attempt: 1, sentAt: d.createdAt(),
		state: MonitoringStateConnecting, enteredAt: d.createdAt(),
	}
	if d.isAnswered() {
		o.state, o.enteredAt = MonitoringStateUp, d.answeredAt()
	}

	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	// A mute may have come after the leg while nobody here could tell.
	defer func() {
		if held := c.monitoringOfLeg(o.legID); held != nil {
			c.keepHeard(ctx, held)
		}
	}()
	if _, isReleased := c.releasedLegs[o.legID]; isReleased {
		c.killReleased(ctx, o.legID)
		return
	}
	if c.talking.hasHungUp(o.legID) {
		return // it ended after it was read
	}
	if known := c.monitoring[supervisorID]; known != nil {
		if known.legID != o.legID || known.isLeaving {
			// The kill of a leg that was replaced or left did not reach the
			// switch, or came before it had made the channel.
			c.endSurplusLeg(ctx, o)
		} else if known.state != MonitoringStateUp && o.state == MonitoringStateUp {
			delete(c.monitorJobs, known.extension)
			c.enterMonitoring(ctx, known, MonitoringStateUp, "")
		}
		return
	}
	isAgentThere := false
	err := c.registry.Do(callID, func(call *Call) {
		p := call.PartyByChannel(o.targetChannelID)
		isAgentThere = p != nil && p.IsActive()
	})
	if err != nil || !isAgentThere {
		return
	}
	slog.InfoContext(ctx, "taking up a supervisor's monitoring leg", "callId", callID, "agentId", agentID,
		"mode", o.mode, "supervisorExtension", o.extension, "observerId", o.legID, "state", o.state)
	c.observers[o.extension] = o.legID
	if o.state == MonitoringStateConnecting {
		c.monitorJobs[o.extension] = o
	}
	c.monitoring[supervisorID] = o
	c.publishMonitoring(ctx, supervisorID)
}

// closeVanishedObservers ends the state of every monitoring leg a complete
// listing does not show, without a message: it ended while nobody was listening
// to the switch. As in closeVanished, a leg sent after the listing began is
// exempt, and one that ended as it was made gets the time for its own events.
// A released leg that is not there has ended too, and is no longer remembered.
func (c *Coordinator) closeVanishedObservers(ctx context.Context, listed map[string]bool, snapshotStart time.Time) {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	for _, o := range c.monitoring {
		legID, state := o.legID, o.state
		if legID == "" || o.state == MonitoringStateFailed || listed[legID] || !o.sentAt.Before(snapshotStart) {
			continue
		}
		c.afterFunc(lateHangupWait, func() {
			// One sent just before the listing may not have had its channel yet.
			if isUp, err := c.adapter.ChannelExists(legID); err != nil || isUp {
				return
			}
			c.observerMu.Lock()
			defer c.observerMu.Unlock()
			if o.legID != legID || o.isPausing || o.state != state {
				return
			}
			if c.observers[o.extension] == legID {
				c.releaseObserver(ctx, o.extension)
			}
			c.dropMonitoring(ctx, o)
		})
	}
	for legID, leg := range c.releasedLegs {
		if listed[legID] || leg.isLookedFor {
			continue
		}
		c.afterFunc(lateHangupWait, func() {
			if isUp, err := c.adapter.ChannelExists(legID); err != nil || isUp {
				return
			}
			c.observerMu.Lock()
			defer c.observerMu.Unlock()
			delete(c.releasedLegs, legID)
		})
	}
}

// originateObserver sends one attempt: a fresh leg id, remembered as the
// phone's leg and registered as the originate awaiting its result before the
// command is sent, so the result, a hangup or the next mode change finds it
// whichever comes first. A request that a newer one, a leave or a sign-out has
// overtaken sends nothing.
//
// A send that fails is not awaited: its error is the caller's to report (the
// request's answer, or retryObserver's log line). The state changes in the same
// step as the wait ends, so a late result finds the one or the other. A first
// send that certainly did not run leaves no state: the request's answer says so.
//
// Nothing here runs on a call's actor: the agent's leg was read from it
// before the first attempt, and the command goes out with bgapi from the
// caller's goroutine — the request's, or a retry timer's.
func (c *Coordinator) originateObserver(ctx context.Context, o *observerOriginate) error {
	legID := uuid.Must(uuid.NewV7())
	c.observerMu.Lock()
	if o.isLeaving {
		c.dropMonitoring(ctx, o) // the leave was sent and not confirmed
	}
	if c.monitoring[o.supervisorID] != o || o.state != MonitoringStateConnecting {
		c.observerMu.Unlock()
		return nil
	}
	o.attempt++
	o.legID, o.endedCause, o.isPausing, o.sentAt = legID.String(), "", false, time.Now()
	attempt := o.attempt
	c.observers[o.extension] = o.legID
	c.monitorJobs[o.extension] = o
	c.observerMu.Unlock()

	slog.InfoContext(ctx, "supervisor joining a call",
		"callId", o.callID, "agentId", o.agentID, "channelId", o.targetChannelID,
		"mode", o.mode, "supervisorExtension", o.extension, "observerId", legID, "attempt", attempt)
	_, err := c.adapter.Eavesdrop(legID, o.supervisorID, o.extension, o.targetChannelID, o.mode, o.callID, o.agentID, o.agentExtension)
	if err != nil {
		c.observerMu.Lock()
		defer c.observerMu.Unlock()
		if c.monitorJobs[o.extension] != o {
			return nil // it has reported, so it was sent, or it is no longer wanted
		}
		delete(c.monitorJobs, o.extension)
		if attempt > 1 || errors.Is(err, esl.ErrTimeout) {
			c.enterMonitoring(ctx, o, MonitoringStateFailed, causeNotSent)
		} else {
			c.dropMonitoring(ctx, o)
		}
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
	if _, isReleased := c.releasedLegs[ev.JobChannelID]; isReleased {
		if ev.IsJobOK {
			c.killReleased(ctx, ev.JobChannelID)
		} else {
			delete(c.releasedLegs, ev.JobChannelID)
		}
	}
	var o *observerOriginate
	for _, pending := range c.monitorJobs {
		if pending.legID == ev.JobChannelID {
			o = pending
			break
		}
	}
	if o == nil {
		// A send the switch did not confirm in time can have run after all. Its
		// leg is held until it ends.
		if late := c.monitoringOfLeg(ev.JobChannelID); late != nil && ev.IsJobOK && late.cause == causeNotSent &&
			c.observers[late.extension] == late.legID {
			c.observerCameUp(ctx, late)
		}
		c.observerMu.Unlock()
		return
	}
	attempt := o.attempt
	isRetried := !ev.IsJobOK && ev.JobCause == causeUserBusy && o.hasEndedLeg && !o.isLeaving && attempt <= observerBusyRetries
	o.isPausing = isRetried
	if !isRetried {
		// Settled: up, or failed for good.
		delete(c.monitorJobs, o.extension)
	}
	switch {
	case ev.IsJobOK:
		c.observerCameUp(ctx, o)
		if o.endedCause != "" {
			c.observerInterrupted(ctx, o, o.endedCause)
		}
	case o.isLeaving:
		c.dropMonitoring(ctx, o)
	case !isRetried:
		c.enterMonitoring(ctx, o, MonitoringStateFailed, ev.JobCause)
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
		logObserverFailed(ctx, o, attempt, ev.JobCause)
	}
}

// observerCameUp shows a leg that has connected, or ends it when its supervisor
// is leaving: the kill of the leave can have come before the switch had made
// the channel. The caller holds observerMu.
func (c *Coordinator) observerCameUp(ctx context.Context, o *observerOriginate) {
	if o.isLeaving {
		legID := o.legID
		c.afterFunc(0, func() { c.endObserverLeg(ctx, o.extension, legID) })
		return
	}
	c.enterMonitoring(ctx, o, MonitoringStateUp, "")
	if o.isMutedSince {
		c.keepHeard(ctx, o)
	}
}

// keepHeardOn follows a mute of an agent's leg: the customer goes on hearing
// every supervisor in BARGE on it (#1197). A leg that is not up yet may be
// attached already, and is looked at when it is: until its originate has
// reported it must not be transferred.
func (c *Coordinator) keepHeardOn(ctx context.Context, channelID string) {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	for _, o := range c.monitoring {
		if o.targetChannelID == channelID {
			o.isMutedSince = true
			c.keepHeard(ctx, o)
		}
	}
}

// keepHeard restarts, in the background, the eavesdrop of a supervisor in BARGE
// whom the agent's mute silences. The caller holds observerMu.
func (c *Coordinator) keepHeard(ctx context.Context, o *observerOriginate) {
	if o.mode != "BARGE" || o.state != MonitoringStateUp {
		return
	}
	ctx, legID := context.WithoutCancel(ctx), o.legID
	c.afterFunc(0, func() { c.restoreVoice(ctx, o, legID) })
}

// restoreVoice is one look of keepHeard, and the restart if it is needed. Once
// the switch has taken that, the leg is attached behind the mute or ends, which
// its hangup tells. The agent is never unmuted for it. A leg that is being ended
// meanwhile stays so: the switch does not transfer a channel that hangs up.
//
// A command that was not answered, or got no turn on the link, is followed by
// another look. A link that drops ends them, and the next connect looks again
// (adoptObserver).
func (c *Coordinator) restoreVoice(ctx context.Context, o *observerOriginate, legID string) {
	c.observerMu.Lock()
	isUp := c.monitoring[o.supervisorID] == o && o.state == MonitoringStateUp
	c.observerMu.Unlock()
	if !isUp {
		return
	}
	isSilenced, err := c.adapter.IsEavesdropMuted(o.targetChannelID)
	if err == nil && !isSilenced {
		return
	}
	isSent := err == nil
	if isSent {
		err = c.adapter.RestartEavesdrop(legID, o.targetChannelID)
	}
	log := slog.With("callId", o.callID, "supervisorExtension", o.extension, "observerId", legID)
	if err == nil {
		log.InfoContext(ctx, "restarted the supervisor's eavesdrop behind the agent's mute")
		return
	}
	log.WarnContext(ctx, "could not make sure that the customer hears the supervisor", "error", err)
	switch {
	case errors.Is(err, esl.ErrTimeout), errors.Is(err, esl.ErrDown):
		if c.adapter.IsUp() {
			c.afterFunc(voiceRetryPause, func() { c.restoreVoice(ctx, o, legID) })
		}
	case !isSent: // no list: the agent's leg is gone, and its hangup ends the state
	case isNoSuchChannel(err):
		c.checkMonitoring(ctx, o.supervisorID) // its hangup is on its way, or was lost
	default:
		// The leg is up and not heard. A read of the state tries again.
		c.observerMu.Lock()
		defer c.observerMu.Unlock()
		o.isMutedSince = true
		c.enterMonitoring(ctx, o, MonitoringStateFailed, causeNotSent)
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
	logObserverFailed(ctx, o, attempt, err.Error())
}

// logObserverFailed is the one line in the log about a monitoring leg that did
// not come up. The request was answered 202 when its first originate was sent.
func logObserverFailed(ctx context.Context, o *observerOriginate, attempts int, cause string) {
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
