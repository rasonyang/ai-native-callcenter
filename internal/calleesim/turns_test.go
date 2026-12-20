// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestTurnsScenarioValidation(t *testing.T) {
	const number = "18688886670"
	validTurn := `{"when":"ELAPSED","afterMs":100,"toneMs":100}`
	withSecond := func(turn string) string {
		return fmt.Sprintf(`{"numbers":{%q:[{}, {"uplink":{"kind":"TURNS","turns":[%s, %s]}}]}}`, number, validTurn, turn)
	}
	bad := []struct {
		name string
		doc  string
		want []string
	}{
		{
			name: "no turns",
			doc:  fmt.Sprintf(`{"numbers":{%q:[{"uplink":{"kind":"TURNS"}}]}}`, number),
			want: []string{number, "attempt 0", "turn"},
		},
		{
			name: "turn with no audio",
			doc:  withSecond(`{"when":"ELAPSED","afterMs":100}`),
			want: []string{number, "attempt 1", "turn 1"},
		},
		{
			name: "turn with two carriers",
			doc:  withSecond(`{"when":"ELAPSED","afterMs":100,"toneMs":100,"file":"a.wav"}`),
			want: []string{number, "attempt 1", "turn 1"},
		},
		{
			name: "unknown when",
			doc:  withSecond(`{"when":"SOON","afterMs":100,"toneMs":100}`),
			want: []string{number, "attempt 1", "turn 1", "SOON"},
		},
		{
			name: "negative afterMs",
			doc:  withSecond(`{"when":"ELAPSED","afterMs":-1,"toneMs":100}`),
			want: []string{number, "attempt 1", "turn 1", "negative"},
		},
		{
			name: "bot quiet under 100 ms",
			doc:  withSecond(`{"when":"BOT_QUIET","afterMs":99,"toneMs":100}`),
			want: []string{number, "attempt 1", "turn 1", "100"},
		},
		{
			name: "hang-up not last",
			doc:  fmt.Sprintf(`{"numbers":{%q:[{}, {"uplink":{"kind":"TURNS","turns":[{"when":"ELAPSED","afterMs":0,"isHangup":true}, %s]}}]}}`, number, validTurn),
			want: []string{number, "attempt 1", "turn 0", "last"},
		},
		{
			name: "hang-up with a non-200 final response",
			doc:  fmt.Sprintf(`{"numbers":{%q:[{"finalStatus":486,"uplink":{"kind":"TURNS","turns":[{"when":"ELAPSED","afterMs":0,"isHangup":true}]}}]}}`, number),
			want: []string{number, "attempt 0", "turn 0", "finalStatus 200"},
		},
		{
			name: "text without language",
			doc:  withSecond(`{"when":"ELAPSED","afterMs":0,"text":"喂？"}`),
			want: []string{number, "attempt 1", "turn 1", "language"},
		},
		{
			name: "turns on another kind",
			doc:  fmt.Sprintf(`{"numbers":{%q:[{"uplink":{"kind":"TONE","turns":[%s]}}]}}`, number, validTurn),
			want: []string{number, "attempt 0", "TURNS"},
		},
	}
	for _, tc := range bad {
		_, err := ParseScenario([]byte(tc.doc))
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q lacks %q", tc.name, err.Error(), want)
			}
		}
	}

	good := fmt.Sprintf(`{"numbers":{%q:[{"uplink":{"kind":"TURNS","frequencyHz":300,"turns":[
		{"when":"BOT_QUIET","afterMs":500,"toneMs":600},
		{"when":"BOT_SPEAKING","afterMs":800,"file":"voice.wav"},
		{"when":"ELAPSED","afterMs":300,"text":"喂？","language":"zh","voice":"Cherry"},
		{"when":"ELAPSED","afterMs":300,"text":"Hello?","language":"en","voice":"Nova"},
		{"when":"BOT_QUIET","afterMs":100,"isHangup":true}
	]}}]}}`, number)
	s, err := ParseScenario([]byte(good))
	if err != nil {
		t.Fatalf("a valid TURNS scenario was refused: %v", err)
	}
	if got := len(s.Numbers[number][0].Uplink.Turns); got != 5 {
		t.Errorf("parsed %d turns, want 5", got)
	}
}

func TestAMissingTextAudioFailsAtStartup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		voice string
		want  string
	}{
		{name: "explicit voice", voice: "Serena", want: "Serena"},
		{name: "default voice", want: "Cherry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			_, err := New(Config{
				Addr:     net.JoinHostPort(loopback, "0"),
				AudioDir: dir,
				Scenario: scenarioOf(t, map[string][]Behaviour{
					"1": {{Uplink: Uplink{Kind: UplinkTurns, Turns: []Turn{{
						When: "ELAPSED", AfterMs: 0, Text: "喂？", Language: "zh", Voice: tc.voice,
					}}}}},
				}),
			})
			if err == nil {
				t.Fatal("a scenario naming a text whose audio is not cached started")
			}
			for _, want := range []string{"喂？", tc.want} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err.Error(), want)
				}
			}
		})
	}
}

func loudUplinkCount(u *testUAC) int {
	n := 0
	for _, f := range u.uplinkFrames() {
		if f.rms > silenceRMS {
			n++
		}
	}
	return n
}

// A caller sends a tone, 3 s of silence and a long tone; the callee's turns
// follow the bot, and the dialog ends with the callee's BYE after the hang-up
// turn fired.
func TestTurnConversationOverSockets(t *testing.T) {
	const (
		quietMs     = 200
		speakingMs  = 300
		hangupMs    = 1500
		firstToneMs = 200
		secondTone  = 800
	)
	sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
		"1": {{
			Uplink: Uplink{Kind: UplinkTurns, FrequencyHz: 300, Turns: []Turn{
				{When: "BOT_QUIET", AfterMs: quietMs, ToneMs: intp(100)},
				{When: "BOT_SPEAKING", AfterMs: speakingMs, ToneMs: intp(200)},
				{When: "ELAPSED", AfterMs: hangupMs, IsHangup: true},
			}},
		}},
	}), nil)
	uac := newUAC(t, loopback, sim.Addr(), "1")
	uac.invite()
	final := uac.waitFinal()
	if final.status != 200 {
		t.Fatalf("final = %d, want 200", final.status)
	}
	remote := remoteRTP(t, final)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	uac.sendDownlink(ctx, remote, 0, firstToneMs*time.Millisecond)
	time.Sleep(3 * time.Second)
	uac.sendDownlink(ctx, remote, 0, secondTone*time.Millisecond)

	var rec DialogRecord
	if !within(20*time.Second, func() bool {
		rec = only(t, sim.Report())
		return rec.End != nil && len(rec.Turns) == 3 &&
			rec.Turns[0].LastFrameSentAfterInviteMs != nil &&
			rec.Turns[1].LastFrameSentAfterInviteMs != nil
	}) {
		t.Fatalf("the dialog did not end with three turns and their sent stamps: %+v", rec)
	}
	wantLoud := (100 + 200) / 20
	if !within(10*time.Second, func() bool { return loudUplinkCount(uac) >= wantLoud }) {
		t.Fatalf("the caller heard %d loud frames, want at least %d", loudUplinkCount(uac), wantLoud)
	}

	// One snapshot holds every order assertion.
	rec = only(t, sim.Report())
	const eps = 1e-6
	if len(rec.Downlink.AudioRuns) < 2 {
		t.Fatalf("the caller's two tones were recorded as %d run(s), want at least 2", len(rec.Downlink.AudioRuns))
	}
	if got, floor := rec.Turns[0].FiredAfterInviteMs, rec.Downlink.AudioRuns[0].EndAfterInviteMs+quietMs; got+eps < floor {
		t.Errorf("the BOT_QUIET turn fired at %.1f ms, before the first run's end plus %d ms (%.1f ms)", got, quietMs, floor)
	}
	if got, floor := rec.Turns[1].FiredAfterInviteMs, rec.Downlink.AudioRuns[1].StartAfterInviteMs+speakingMs; got+eps < floor {
		t.Errorf("the BOT_SPEAKING turn fired at %.1f ms, before the second run's start plus %d ms (%.1f ms)", got, speakingMs, floor)
	}
	for i := 0; i < 2; i++ {
		r := rec.Turns[i]
		if r.FirstFrameSentAfterInviteMs == nil || r.LastFrameSentAfterInviteMs == nil {
			t.Errorf("turn %d has no sent stamps: %+v", i, r)
			continue
		}
		if *r.FirstFrameSentAfterInviteMs > *r.LastFrameSentAfterInviteMs+eps {
			t.Errorf("turn %d first frame sent at %.1f ms, after its last at %.1f ms", i, *r.FirstFrameSentAfterInviteMs, *r.LastFrameSentAfterInviteMs)
		}
	}
	if got := loudUplinkCount(uac); got < wantLoud {
		t.Errorf("the caller heard %d loud frames, want at least %d (the two tone turns' frames)", got, wantLoud)
	}
	if rec.End == nil || rec.End.Method != EndedWithBye || rec.End.By != EndedByCallee {
		t.Fatalf("the dialog did not end with the callee's BYE: %+v", rec.End)
	}
	if rec.End.AfterInviteMs+eps < rec.Turns[2].FiredAfterInviteMs {
		t.Errorf("the callee's BYE left at %.1f ms, before the hang-up turn fired at %.1f ms", rec.End.AfterInviteMs, rec.Turns[2].FiredAfterInviteMs)
	}
	if rec.Turns[2].FirstFrameSentAfterInviteMs != nil || rec.Turns[2].LastFrameSentAfterInviteMs != nil {
		t.Errorf("the hang-up turn has sent frame stamps: %+v", rec.Turns[2])
	}
}

// A hang-up turn fires during early media but the callee's BYE waits until the
// 200 OK has gone out.
func TestAHangupTurnWaitsForTheAnswer(t *testing.T) {
	const finalAfter = 800
	sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
		"1": {{
			Provisionals: []Provisional{{Status: 183, AtMs: 0, EarlyMedia: true}},
			FinalAfterMs: finalAfter,
			Uplink: Uplink{Kind: UplinkTurns, Turns: []Turn{
				{When: "ELAPSED", AfterMs: 0, IsHangup: true},
			}},
		}},
	}), nil)
	uac := newUAC(t, loopback, sim.Addr(), "1")
	uac.invite()
	uac.waitResponse(183, "INVITE")
	final := uac.waitFinal()
	if final.status != 200 {
		t.Fatalf("final = %d, want 200", final.status)
	}
	eventually(t, "the callee's BYE", func() bool { return uac.byeCount() == 1 })
	rec := only(t, sim.Report())
	if rec.End == nil || rec.End.Method != EndedWithBye || rec.End.By != EndedByCallee {
		t.Fatalf("end = %+v", rec.End)
	}
	if len(rec.Turns) != 1 {
		t.Fatalf("turns = %+v, want 1", rec.Turns)
	}
	if rec.Turns[0].FiredAfterInviteMs >= rec.Final.AfterInviteMs {
		t.Errorf("the hang-up turn fired at %.1f ms, want it early during early media, before the 200 at %.1f ms",
			rec.Turns[0].FiredAfterInviteMs, rec.Final.AfterInviteMs)
	}
	if rec.End.At.Before(rec.Final.SentAt) {
		t.Errorf("the callee's BYE left at %s, before the 200 OK at %s", rec.End.At, rec.Final.SentAt)
	}
}

// A caller that sends a tone without a pause gets no BOT_QUIET turn. afterMs
// is 2 s so a stalled test goroutine, which the brief allows about a second
// of, cannot open a gap long enough to fire it; 120 frames take at least
// 2.4 s of real time at one frame per 20 ms tick.
func TestContinuousToneNeverFiresABotQuietTurn(t *testing.T) {
	const (
		afterMs = 2000
		frames  = 120
	)
	sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
		"1": {{
			Uplink: Uplink{Kind: UplinkTurns, Turns: []Turn{
				{When: "BOT_QUIET", AfterMs: afterMs, ToneMs: intp(20)},
			}},
		}},
	}), nil)
	uac := newUAC(t, loopback, sim.Addr(), "1")
	uac.invite()
	final := uac.waitFinal()
	if final.status != 200 {
		t.Fatalf("final = %d, want 200", final.status)
	}
	remote := remoteRTP(t, final)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		uac.sendDownlink(ctx, remote, 0, 30*time.Second)
	}()

	var rec DialogRecord
	if !within(15*time.Second, func() bool {
		rec = only(t, sim.Report())
		return rec.Downlink.Frames >= frames
	}) {
		cancel()
		<-done
		t.Fatalf("the simulator heard %d frames, want at least %d", rec.Downlink.Frames, frames)
	}
	rec = only(t, sim.Report())
	cancel()
	<-done
	if len(rec.Turns) != 0 {
		t.Fatalf("a tone without a pause fired %d turn(s): %+v", len(rec.Turns), rec.Turns)
	}
}
