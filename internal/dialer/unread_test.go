// SPDX-License-Identifier: Apache-2.0

package dialer

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// A campaign call outlives a crash and the first pass over the switch cannot
// read it (#1036). The dialer starts after that pass, as it does today, and does
// not write the attempt off: it follows the call once it has been read, and the
// attempt gets the call's own outcome. A call that is gone by then is UNKNOWN.
func TestACampaignCallTheFirstPassCouldNotReadKeepsItsAttempt(t *testing.T) {
	for _, isUp := range []bool{true, false} {
		name, want := "it is up", campaign.OutcomeAnswered
		if !isUp {
			name, want = "it is gone", campaign.OutcomeUnknown
		}
		t.Run(name, func(t *testing.T) {
			r := newRig(t, opts{})
			c := r.newCampaign("Unread", func(s *camSpec) { s.max = 1; s.ring = 30 })
			r.importContacts(c, numbers("1036", 1))
			r.start(c)
			calls := r.placer.liveCalls()
			if len(calls) != 1 {
				t.Fatalf("setup: %d calls in flight, want 1", len(calls))
			}
			callID := calls[0].Req.CallID
			r.stopDialer()

			// The new process: nothing on the books, one listed channel unread.
			var isOnTheBooks atomic.Bool
			svc := outbound.New(outbound.Config{}, &recordingSwitch{}, oneDID{}, noInternalNumbers{},
				func(context.Context, uuid.UUID) (bool, error) { return false, nil },
				func(uuid.UUID) bool { return isOnTheBooks.Load() }, slog.New(slog.DiscardHandler))
			svc.HoldUntilReconciled()
			svc.Recover(t.Context(), []telephony.LiveChannel{{ChannelID: "cust-1", IsUnread: true}}, nil, true)
			svc.MarkReconciled()
			r.dep.IsLive, r.dep.Reconciled = svc.MayBeLive, svc.Reconciled()
			r.clock.Advance(5 * time.Minute) // long past the ring timeout
			r.startDialer()
			r.settle()
			r.tick(5 * time.Minute)
			if a, err := r.st.Attempts().Get(t.Context(), callID); err != nil || a.State != campaign.AttemptDialing {
				t.Fatalf("attempt = %+v, %v; want DIALING while the channel is unread", a, err)
			}

			isOnTheBooks.Store(isUp) // the later pass has read it, or found it gone
			svc.Recover(t.Context(), nil, nil, false)
			r.tick(2 * time.Minute)
			if isUp {
				if a, err := r.st.Attempts().Get(t.Context(), callID); err != nil || a.State != campaign.AttemptDialing {
					t.Fatalf("attempt = %+v, %v; want DIALING while the call is up", a, err)
				}
				r.end(calls[0], endAnswered)
				r.settle()
			}
			a, err := r.st.Attempts().Get(t.Context(), callID)
			if err != nil || a.State != campaign.AttemptFinished || a.Outcome != want {
				t.Errorf("attempt = %+v, %v; want FINISHED/%s", a, err, want)
			}
		})
	}
}
