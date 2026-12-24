// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// An answered leg replayed from the switch keeps its ring start, so its record
// has its ringing even when its hangup is lost later (#591).
//
// testdata/events/answered_uuid_dump.json is `uuid_dump <uuid> json` of the
// customer's leg of an AI outbound call, as a real switch (1.11.5) returned it
// after the bridge to the bot: created, 180 at 2 s, 200 at 5 s.
func TestAnAnsweredLegReplayedFromItsDumpKeepsItsRingingWhenItsHangupIsLost(t *testing.T) {
	t.Parallel()
	dump, err := os.ReadFile(filepath.Join("testdata", "events", "answered_uuid_dump.json"))
	if err != nil {
		t.Fatal(err)
	}
	const channelID = "01a2a301-2698-73e9-8cdc-b491851dd1c5"
	callID := uuid.MustParse("01a2a301-2697-75d4-a44a-d8a2979d350b")
	// The dump's Caller-Channel-Progress-Time.
	rang := time.UnixMicro(1798031093322101).UTC()

	listing := `{"row_count":1,"rows":[{"uuid":"` + channelID + `","callstate":"ACTIVE"}]}`
	cmd := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
		switch cmd {
		case "show channels as json":
			return listing, nil
		case "uuid_dump " + channelID + " json":
			return string(dump), nil
		}
		return "", nil
	}}
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, NewAdapter(cmd, "aicc.test"), noAgents{}, nullPublisher{})
	waits := holdWaits(t, c)
	ledger := &memoryLedger{}
	c.AttachCDR(NewCDRAssembler(ledger, staticQueues{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil))))

	// A restarted process: the registry is empty and adopts the leg.
	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	snap, err := registry.Snapshot(callID)
	if err != nil {
		t.Fatalf("the leg was not adopted: %v", err)
	}
	if got := partyAt(t, snap, channelID).RingStartedAt; got == nil || !got.Equal(rang) {
		t.Errorf("RingStartedAt of the adopted leg = %v, want %v", got, rang)
	}
	// No bot session survived the restart, so recovery abandons it
	// (outbound.Service.Recover) and the row is the telephony path's to write.
	c.AbandonBot(callID)

	// The leg ends unheard, and the next reading of the channels lacks it.
	listing = emptyListing
	// A channel bound after the reading began is left alone.
	time.Sleep(5 * time.Millisecond)
	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	waits.end()

	var cdr store.CDR
	waitFor(t, func() bool {
		ledger.mu.Lock()
		defer ledger.mu.Unlock()
		if len(ledger.cdrs) == 0 {
			return false
		}
		cdr = ledger.cdrs[0]
		return true
	})
	if cdr.HangupCause != VanishedCause {
		t.Errorf("hangupCause = %q, want %q", cdr.HangupCause, VanishedCause)
	}
	// Answered 1798031096323155 - rang 1798031093322101 = 3.001054 s, cut to
	// whole seconds. From the leg's creation it would be 5.
	if cdr.RingSec != 3 {
		t.Errorf("ringSec = %d, want 3", cdr.RingSec)
	}
	if got := cdr.Tech[store.CDRTechRingStartedAt]; got != "2026-12-23T13:04:53.322101Z" {
		t.Errorf("tech.ringStartedAt = %v, want 2026-12-23T13:04:53.322101Z", got)
	}
}
