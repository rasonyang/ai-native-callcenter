// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// The fixtures in testdata/events are the dialled leg's own events, captured
// from a real switch (1.11.3) in the e2e stack with a callee simulator ending
// calls in the ways a carrier does (#576):
//
//	A  180 at 2 s, then the far end's 408 at 25 s
//	D  183 with SDP at 2 s, then 408 at 10 s
//	E  180 at 2 s, then this platform's own CANCEL at the ring timeout
//	F  180 at 2 s, 200 at 5 s, then BYE
//	G  180 at 1 s, then the far end's own 487 at 8 s, no CANCEL (#613)
//	H  401 with a challenge, 401 again to the gateway's credentials (#1157)
//
// loadEvent reads one the way the client does: percent-encoded values.
func loadEvent(t *testing.T, name string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "events", name))
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		if decoded, err := url.QueryUnescape(v); err == nil {
			v = decoded
		}
		headers[k] = v
	}
	return headers
}

func normalized(t *testing.T, headers map[string]string) SwitchEvent {
	t.Helper()
	got, ok := Normalize(esl.NewEvent(headers, ""))
	if !ok {
		t.Fatalf("%s was not normalized", headers["Event-Name"])
	}
	return got
}

func TestNormalizeReadsRingProgressAndTheFarEndsStatusFromTheHangup(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		fixture    string
		wantRing   time.Time // zero: the leg never rang
		wantStatus int       // 0: the switch reported none
	}{
		{"180 then the far end's 408", "A_channel_hangup_complete.txt", time.UnixMicro(1794820125494569).UTC(), 408},
		{"183 with SDP sets only the media time", "D_channel_hangup_complete.txt", time.UnixMicro(1794820414834617).UTC(), 408},
		{"our own cancel leaves no status", "E_channel_hangup_complete.txt", time.UnixMicro(1794820511337144).UTC(), 0},
		{"an answered call ends 200", "F_channel_hangup_complete.txt", time.UnixMicro(1794820061595604).UTC(), 200},
		{"180 then the far end's own 487", "G_channel_hangup_complete.txt", time.UnixMicro(1794988027450080).UTC(), 487},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := normalized(t, loadEvent(t, tt.fixture))
			if got.Kind != KindChannelHangup {
				t.Fatalf("kind = %v, want a hangup", got.Kind)
			}
			if !got.RingStartedAt.Equal(tt.wantRing) {
				t.Errorf("RingStartedAt = %v, want %v", got.RingStartedAt, tt.wantRing)
			}
			if got.SIPStatus != tt.wantStatus {
				t.Errorf("SIPStatus = %d, want %d", got.SIPStatus, tt.wantStatus)
			}
		})
	}
}

// sip_term_status can hold a number of the SIP stack's own. Only 100 to 699
// is a SIP status, and the 904 of a line that refused the trunk's credentials
// becomes a cause of the platform's own, with no status beside it.
func TestNormalizeKeepsOnlyASIPStatusAndNamesAFailedAuthentication(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, cause, term string
		wantCause         string
		wantStatus        int
	}{
		{"as captured", "NORMAL_UNSPECIFIED", "904", "LINE_AUTH_FAILED", 0},
		{"no status", "NORMAL_UNSPECIFIED", "", "NORMAL_UNSPECIFIED", 0},
		{"a SIP status", "NORMAL_UNSPECIFIED", "500", "NORMAL_UNSPECIFIED", 500},
		{"904 under another cause", "CALL_REJECTED", "904", "CALL_REJECTED", 0},
		{"401 without a challenge", "CALL_REJECTED", "401", "CALL_REJECTED", 401},
		{"99", "NORMAL_UNSPECIFIED", "99", "NORMAL_UNSPECIFIED", 0},
		{"100", "NORMAL_UNSPECIFIED", "100", "NORMAL_UNSPECIFIED", 100},
		{"699", "NORMAL_UNSPECIFIED", "699", "NORMAL_UNSPECIFIED", 699},
		{"700", "NORMAL_UNSPECIFIED", "700", "NORMAL_UNSPECIFIED", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := loadEvent(t, "H_channel_hangup_complete.txt")
			if tt.name != "as captured" {
				h["Hangup-Cause"], h["variable_hangup_cause"], h["variable_sip_term_status"] = tt.cause, tt.cause, tt.term
			}
			got := normalized(t, h)
			if got.HangupCause != tt.wantCause || got.SIPStatus != tt.wantStatus || got.EndedBy != "" {
				t.Errorf("cause %s, status %d, ended by %q; want %s, %d and nobody", got.HangupCause, got.SIPStatus, got.EndedBy, tt.wantCause, tt.wantStatus)
			}
		})
	}
}

func TestNormalizeTakesTheEarlierOfTheTwoProgressTimes(t *testing.T) {
	t.Parallel()
	h := loadEvent(t, "A_channel_hangup_complete.txt")

	// Neither set: the far end ended the call without a 180 or 183. Unset
	// times are written as 0, never left out.
	h["Caller-Channel-Progress-Time"], h["Caller-Channel-Progress-Media-Time"] = "0", "0"
	if got := normalized(t, h); !got.RingStartedAt.IsZero() || got.SIPStatus != 408 {
		t.Errorf("no progress: ring %v, status %d; want zero, 408", got.RingStartedAt, got.SIPStatus)
	}

	// Both set: the first of them.
	h["Caller-Channel-Progress-Time"], h["Caller-Channel-Progress-Media-Time"] = "2000000", "1000000"
	if got := normalized(t, h); !got.RingStartedAt.Equal(time.UnixMicro(1000000).UTC()) {
		t.Errorf("both set: ring %v, want the earlier", got.RingStartedAt)
	}

	// Neither header at all.
	delete(h, "Caller-Channel-Progress-Time")
	delete(h, "Caller-Channel-Progress-Media-Time")
	if got := normalized(t, h); !got.RingStartedAt.IsZero() {
		t.Errorf("no headers: ring %v, want zero", got.RingStartedAt)
	}
}

// The ring start rides the answer too, so a leg that is still up when the
// application restarts and replays its state from the switch has it (the
// replayed event carries the dump's headers).
func TestNormalizeReadsTheRingStartOnAnAnswer(t *testing.T) {
	t.Parallel()
	got := normalized(t, loadEvent(t, "F_channel_answer.txt"))
	if got.Kind != KindChannelAnswer {
		t.Fatalf("kind = %v, want an answer", got.Kind)
	}
	if want := time.UnixMicro(1794820061595604).UTC(); !got.RingStartedAt.Equal(want) {
		t.Errorf("RingStartedAt = %v, want %v", got.RingStartedAt, want)
	}
	if got.SIPStatus != 0 {
		t.Errorf("SIPStatus = %d on an answer, want 0 (only a hangup reports it)", got.SIPStatus)
	}
}

// Which side ended the leg, from the recorded hangups: the far end's 408 and
// its own 487 are refusals it sent, our ring timeout is a CANCEL we sent, and
// the answered call's BYE came from the far end. The 487 is reported with the
// cause ORIGINATOR_CANCEL, the word a cancel of ours could carry; this is what
// tells them apart.
func TestNormalizeReadsWhichSideEndedTheLeg(t *testing.T) {
	t.Parallel()
	tests := []struct {
		fixture   string
		wantCause string
		want      EndedBy
	}{
		{"A_channel_hangup_complete.txt", "RECOVERY_ON_TIMER_EXPIRE", EndedByPeer},
		{"D_channel_hangup_complete.txt", "RECOVERY_ON_TIMER_EXPIRE", EndedByPeer},
		{"E_channel_hangup_complete.txt", "NO_ANSWER", EndedByPlatform},
		{"F_channel_hangup_complete.txt", "NORMAL_CLEARING", EndedByPeer},
		{"G_channel_hangup_complete.txt", "ORIGINATOR_CANCEL", EndedByPeer},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			t.Parallel()
			got := normalized(t, loadEvent(t, tt.fixture))
			if got.HangupCause != tt.wantCause {
				t.Errorf("HangupCause = %q, want %q", got.HangupCause, tt.wantCause)
			}
			if got.EndedBy != tt.want {
				t.Errorf("EndedBy = %q, want %q", got.EndedBy, tt.want)
			}
		})
	}
}

// Every value mod_sofia writes to sip_hangup_disposition maps to a side; an
// unknown or absent one says nothing, and the switch's words never leave this
// package.
func TestEveryHangupDispositionMapsToASide(t *testing.T) {
	t.Parallel()
	h := loadEvent(t, "G_channel_hangup_complete.txt")
	for disposition, want := range map[string]EndedBy{
		"recv_bye": EndedByPeer, "recv_refuse": EndedByPeer, "recv_cancel": EndedByPeer,
		"send_bye": EndedByPlatform, "send_refuse": EndedByPlatform, "send_cancel": EndedByPlatform,
		"": "", "RECV_REFUSE": "", "send_nothing": "",
	} {
		h["variable_sip_hangup_disposition"] = disposition
		if got := normalized(t, h).EndedBy; got != want {
			t.Errorf("%q: EndedBy = %q, want %q", disposition, got, want)
		}
	}
	delete(h, "variable_sip_hangup_disposition")
	if got := normalized(t, h).EndedBy; got != "" {
		t.Errorf("no disposition: EndedBy = %q, want none", got)
	}
}

// Only the hangup carries it: an answer has no ending to report.
func TestAnAnswerSaysNothingOfWhoEndedTheLeg(t *testing.T) {
	t.Parallel()
	h := loadEvent(t, "F_channel_answer.txt")
	h["variable_sip_hangup_disposition"] = "recv_bye"
	if got := normalized(t, h).EndedBy; got != "" {
		t.Errorf("EndedBy = %q on an answer, want none", got)
	}
}
