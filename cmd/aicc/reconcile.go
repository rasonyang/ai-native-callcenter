// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// liveAdopter reads the switch's channels into the registry, and then puts the
// agents talking on them back In a queue call.
type liveAdopter interface {
	AdoptLiveChannels(ctx context.Context) ([]telephony.LiveChannel, error)
	HoldQueueCalls(ctx context.Context)
}

// liveRecovery settles the channels the registry adopted and opens outbound
// admission once the first pass is done.
type liveRecovery interface {
	Recover(ctx context.Context, live []telephony.LiveChannel,
		hasBotSession func(uuid.UUID) bool, isColdStart bool) outbound.RecoveryReport
	// HasUnreadChannels reports a channel of the first pass still to be read.
	HasUnreadChannels() bool
	MarkReconciled()
}

// Retry backoff when the switch's channels, or one of them, cannot be read: 2 s,
// doubling to a cap of 30 s, for as long as the link stays up.
const (
	reconcileBackoffMin = 2 * time.Second
	reconcileBackoffMax = 30 * time.Second
)

// reconcileLive is the hook run on every connect, the first included: adopt
// what the switch holds, then settle it, then let outbound admit calls, then
// forget the agent calls stored as this instance's that the switch no longer
// has (clearEndedCalls).
//
// The first attempt runs inside the hook, before the link starts delivering
// events, so in the ordinary case nothing interleaves with it. If it fails the
// hook returns (it must: the link does not pump events until its hooks have
// returned) and a goroutine retries with backoff while the link is up. The
// gate opens on the first success and never otherwise: admitting a call while
// ignorant of those in flight is the failure the gate exists to prevent.
//
// Only the first success after the process started is a cold start: it ends
// orphaned bot calls past the session grace and schedules a second look for
// younger or unknown-age bridges. A channel it listed and could not read keeps
// the same retry running, with the gate open, until a later pass has read it or
// found it gone; when the link drops first, the next connect is that pass.
func reconcileLive(adopter liveAdopter, recovery liveRecovery, hasBotSession func(uuid.UUID) bool,
	isLinkUp func() bool, log *slog.Logger, backoffMin time.Duration,
	clearEndedCalls func(context.Context)) func(context.Context) {

	var (
		generation atomic.Int64
		hasSucceed atomic.Bool
	)
	// attempt is one pass; it reports whether no other is needed.
	attempt := func(ctx context.Context) bool {
		live, err := adopter.AdoptLiveChannels(ctx)
		if err != nil {
			log.ErrorContext(ctx, "could not read the switch's channels; outbound stays closed until they can be",
				"error", err)
			return false
		}
		rep := recovery.Recover(ctx, live, hasBotSession, !hasSucceed.Load())
		hasSucceed.Store(true)
		recovery.MarkReconciled()
		clearEndedCalls(ctx)
		log.InfoContext(ctx, "live channels reconciled",
			"held", rep.Held, "rearmed", rep.Rearmed, "resumed", rep.Resumed,
			"windowSpent", rep.WindowSpent, "answeredParked", rep.AnsweredParked,
			"orphanedBot", rep.OrphanedBot, "unrecoverable", rep.Unrecoverable, "left", rep.Left)
		// Now that the queue calls of this switch are known.
		adopter.HoldQueueCalls(ctx)
		return !recovery.HasUnreadChannels()
	}

	return func(ctx context.Context) {
		mine := generation.Add(1) // a newer connect supersedes older retries
		if attempt(ctx) {
			return
		}
		go func() {
			wait := backoffMin
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
				if generation.Load() != mine || (isLinkUp != nil && !isLinkUp()) {
					return
				}
				if attempt(ctx) {
					return
				}
				wait = min(wait*2, reconcileBackoffMax)
			}
		}()
	}
}
