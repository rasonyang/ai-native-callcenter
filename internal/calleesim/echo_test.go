// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// toneFrame is a 20 ms frame of a square wave of the given amplitude.
func toneFrame(law media.Law, amplitude int16) []byte {
	samples := make([]int16, media.FrameSamples)
	for i := range samples {
		samples[i] = amplitude
		if i%16 >= 8 {
			samples[i] = -amplitude
		}
	}
	return law.Encode(nil, samples)
}

// What was heard comes back delay later and at the level, one frame per tick
// whatever the arrival jitter, mixed into the callee's own audio.
func TestTheEchoComesBackLateAndQuieter(t *testing.T) {
	const law = media.LawMu
	start := time.Unix(1_000_000, 0)
	e := newEchoPath(law, &Echo{DelayMs: 400, LevelDb: -20}, start)
	own := toneFrame(law, 1000)
	for k := range 60 {
		at := start.Add(time.Duration(k) * 20 * time.Millisecond)
		if k < 30 {
			// 8000 for a frame, silence for the next, 15 ms late now and then.
			amplitude := int16(8000 * (k % 2))
			e.hear(toneFrame(law, amplitude), at.Add(time.Duration(k%3/2)*15*time.Millisecond))
		}
		var mine []byte
		if k >= 25 && k < 35 {
			mine = own
		}
		got := e.mixLocked(mine, at)
		isEcho := k >= 20 && k < 50
		if got == nil {
			if isEcho || mine != nil {
				t.Fatalf("tick %d: nothing sent", k)
			}
			continue
		}
		want := 0.0
		if isEcho && k%2 == 1 {
			want = 800
		}
		if mine != nil {
			want += 1000
		}
		if rms := frameRMS(law, got); math.Abs(rms-want) > 0.05*want+10 {
			t.Errorf("tick %d: level %.0f, want %.0f", k, rms, want)
		}
	}
}

// A trunk that loses a frame now and then does not shorten the delay: the
// measurement under test takes an echo whose delay walks for somebody talking.
func TestTheEchoKeepsItsDelayOverLostFrames(t *testing.T) {
	const law, delay = media.LawMu, 400
	start := time.Unix(1_000_000, 0)
	e := newEchoPath(law, &Echo{DelayMs: delay}, start)
	sent := 0
	for k := range 1000 {
		at := start.Add(time.Duration(k) * 20 * time.Millisecond)
		// The level says which frame it is.
		level := func(k int) float64 { return float64(500 + 300*(k%50)) }
		if k%25 != 24 {
			e.hear(toneFrame(law, int16(level(k))), at)
		}
		got := e.mixLocked(nil, at)
		if got == nil {
			continue
		}
		sent++
		rms := frameRMS(law, got)
		isOnTime := false
		for late := delay/20 - 1; late <= delay/20; late++ {
			isOnTime = isOnTime || math.Abs(rms-level(k-late)) < 0.05*level(k-late)
		}
		if !isOnTime {
			t.Fatalf("tick %d: level %.0f is not the frame heard %d ms before", k, rms, delay)
		}
	}
	if sent < 900 {
		t.Errorf("%d frames sent back, want at least 900", sent)
	}
}

func TestTheEchoIsSilentBeforeItsStart(t *testing.T) {
	const law = media.LawMu
	start := time.Unix(1_000_000, 0)
	e := newEchoPath(law, &Echo{DelayMs: 100, LevelDb: 0, AfterMs: 400}, start)
	for k := range 40 {
		at := start.Add(time.Duration(k) * 20 * time.Millisecond)
		e.hear(toneFrame(law, 8000), at)
		if got := e.mixLocked(nil, at) != nil; got != (k >= 20) {
			t.Errorf("tick %d: echo sent = %v", k, got)
		}
	}
}

func TestEchoScenarioIsValidated(t *testing.T) {
	for echo, want := range map[string]string{
		`{"delayMs":400,"levelDb":-18,"afterMs":9000}`: "",
		`{"levelDb":-18}`:                            "delayMs",
		`{"delayMs":2001,"levelDb":-18}`:             "delayMs",
		`{"delayMs":400,"levelDb":3}`:                "levelDb",
		`{"delayMs":400,"levelDb":-61}`:              "levelDb",
		`{"delayMs":400,"levelDb":-18,"afterMs":-1}`: "afterMs",
	} {
		_, err := ParseScenario([]byte(`{"numbers":{"1":[{"uplink":{"echo":` + echo + `}}]}}`))
		if (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("echo %s: %v, want an error naming %q", echo, err, want)
		}
	}
}

// Over sockets: the caller hears its own tone come back, and the record's
// stamps are of the callee's own audio, not of the echo before it.
func TestEchoOverSockets(t *testing.T) {
	sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
		"silent": {{Uplink: Uplink{Echo: &Echo{DelayMs: 100, LevelDb: -6}}}},
		"talks": {{Uplink: Uplink{Kind: UplinkTurns, Echo: &Echo{DelayMs: 100, LevelDb: -6},
			Turns: []Turn{{When: "BOT_QUIET", AfterMs: 800, ToneMs: intp(100)}}}}},
	}), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, number := range []string{"silent", "talks"} {
		t.Run(number, func(t *testing.T) {
			uac := newUAC(t, loopback, sim.Addr(), number)
			uac.invite()
			remote := remoteRTP(t, uac.waitFinal())
			uac.ack()
			uac.sendDownlink(ctx, remote, 0, 400*time.Millisecond)
			if !within(10*time.Second, func() bool { return loudUplinkCount(uac) >= 15 }) {
				t.Fatalf("the caller heard %d loud frames of its own tone, want at least 15", loudUplinkCount(uac))
			}
			record := func() (rec DialogRecord) {
				for _, d := range sim.Report().Dialogs {
					if d.Number == number {
						rec = d
					}
				}
				return rec
			}
			if number == "silent" {
				if sent := record().UplinkFirstFrameSentAfterInviteMs; sent != nil {
					t.Errorf("the echo was recorded as the callee's first frame, at %.1f ms", *sent)
				}
				return
			}
			if !within(10*time.Second, func() bool {
				turns := record().Turns
				return len(turns) == 1 && turns[0].LastFrameSentAfterInviteMs != nil
			}) {
				t.Fatalf("the turn was not sent: %+v", record())
			}
			turn := record().Turns[0]
			if *turn.FirstFrameSentAfterInviteMs < turn.FiredAfterInviteMs {
				t.Errorf("the turn's first frame was recorded at %.1f ms, before it fired at %.1f ms",
					*turn.FirstFrameSentAfterInviteMs, turn.FiredAfterInviteMs)
			}
		})
	}
}
