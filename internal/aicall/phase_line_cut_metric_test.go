// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// #758 step 0: per flow slug and phase node, count non-terminal mid-call
// announces started through sayPhaseLine, heard to their end, and cut by caller
// speech on engines that cut by themselves (by clause position and cutting
// utterance), plus one "ai phase lines" summary log line per call. None of
// these counts change call behaviour.

const (
	probeFlowSlug = "mid-call-announce-probe"
	// Two-sentence Chinese mid-call announce (~9 s when spoken):
	// total weigh = 29 Han chars, final clause ("届时会有短信通知您") = 9 chars
	// (about 31% of the line; on a 9 s line ~2.79 s + 400 ms slack = ~3.19 s).
	probePhaseLineZh = "好的，已经为您登记本次升级。升级会在今晚生效，届时会有短信通知您。"
	probeOpeningZh   = "您好，这里是客服中心，请问方便接听吗？"
	probeClosingZh   = "好的，感谢您的接听，再见。"
)

const probePhaseLineFlow = `{
	"id": "mid-call-announce-probe",
	"specVersion": "v2",
	"initialNode": "welcome",
	"global": {
		"persona": "You answer the phone.",
		"alwaysAllowedTools": ["hangup"],
		"transitions": [{"on": "TOOL_RESULT", "tool": "hangup", "target": "finish"}]
	},
	"tools": {
		"confirm_offer": {"kind": "slot", "slot": "offer", "description": "confirm the offer"},
		"confirm_next":  {"kind": "slot", "slot": "next",  "description": "confirm the next step"}
	},
	"nodes": {
		"welcome": {
			"instruction": "Greet the caller.",
			"announce": {"en": "Hello, is now a good time?", "zh": "您好，这里是客服中心，请问方便接听吗？"},
			"tools": ["confirm_offer"],
			"transitions": [{"on": "TOOL_RESULT", "tool": "confirm_offer", "target": "offer"}]
		},
		"offer": {
			"instruction": "Confirm the caller heard the next steps.",
			"announce": {
				"en": "We have registered your upgrade. It starts tonight, and you will get an SMS.",
				"zh": "好的，已经为您登记本次升级。升级会在今晚生效，届时会有短信通知您。"
			},
			"tools": ["confirm_next"],
			"transitions": [{"on": "TOOL_RESULT", "tool": "confirm_next", "target": "finish"}]
		},
		"finish": {
			"instruction": "Say goodbye.",
			"announce": {"en": "Thank you, goodbye.", "zh": "好的，感谢您的接听，再见。"},
			"tools": [],
			"isTerminal": true
		}
	}
}`

type phaseLineMetricSnapshot struct {
	started map[string]int64
	heard   map[string]int64
	cuts    map[string]int64
}

type phaseLineMeter struct {
	providerName string
	before       phaseLineMetricSnapshot
}

func newPhaseLineMeter(t *testing.T, base provider.Profile) (provider.Profile, *phaseLineMeter) {
	t.Helper()
	setTurnReaders.Do(func() {
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(turnReader)))
	})
	base.Name = base.Name + "-phaseline-" + strings.ReplaceAll(t.Name(), "/", "-")
	return base, &phaseLineMeter{providerName: base.Name, before: collectPhaseLineMetrics(t, base.Name)}
}

func phaseKey(flowSlug, node string) string { return flowSlug + "/" + node }

func phaseCutKey(flowSlug, node, pos, utterance string) string {
	return flowSlug + "/" + node + "/" + pos + "/" + utterance
}

func collectPhaseLineMetrics(t *testing.T, providerName string) phaseLineMetricSnapshot {
	t.Helper()
	setTurnReaders.Do(func() {
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(turnReader)))
	})
	var rm metricdata.ResourceMetrics
	if err := turnReader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := phaseLineMetricSnapshot{
		started: map[string]int64{},
		heard:   map[string]int64{},
		cuts:    map[string]int64{},
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "aicc_bot_phase_line_started_total":
				for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
					if p, _ := dp.Attributes.Value("provider"); p.AsString() != providerName {
						continue
					}
					f, _ := dp.Attributes.Value("flow")
					n, _ := dp.Attributes.Value("node")
					if dp.Value != 0 {
						out.started[phaseKey(f.AsString(), n.AsString())] += dp.Value
					}
				}
			case "aicc_bot_phase_line_heard_total":
				for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
					if p, _ := dp.Attributes.Value("provider"); p.AsString() != providerName {
						continue
					}
					f, _ := dp.Attributes.Value("flow")
					n, _ := dp.Attributes.Value("node")
					if dp.Value != 0 {
						out.heard[phaseKey(f.AsString(), n.AsString())] += dp.Value
					}
				}
			case "aicc_bot_phase_line_cuts_total":
				for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
					if p, _ := dp.Attributes.Value("provider"); p.AsString() != providerName {
						continue
					}
					f, _ := dp.Attributes.Value("flow")
					n, _ := dp.Attributes.Value("node")
					pos, _ := dp.Attributes.Value("position")
					utt, _ := dp.Attributes.Value("utterance")
					if dp.Value != 0 {
						out.cuts[phaseCutKey(f.AsString(), n.AsString(), pos.AsString(), utt.AsString())] += dp.Value
					}
				}
			}
		}
	}
	return out
}

func diffCounts(after, before map[string]int64) map[string]int64 {
	out := map[string]int64{}
	for k, v := range after {
		if d := v - before[k]; d != 0 {
			out[k] = d
		}
	}
	return out
}

func (m *phaseLineMeter) since(t *testing.T) phaseLineMetricSnapshot {
	t.Helper()
	now := collectPhaseLineMetrics(t, m.providerName)
	return phaseLineMetricSnapshot{
		started: diffCounts(now.started, m.before.started),
		heard:   diffCounts(now.heard, m.before.heard),
		cuts:    diffCounts(now.cuts, m.before.cuts),
	}
}

func assertMapEqual(t *testing.T, label string, got, want map[string]int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s = %v, want %v", label, got, want)
		return
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", label, got, want)
			return
		}
	}
}

func (m *phaseLineMeter) assert(t *testing.T, wantStarted, wantHeard, wantCuts map[string]int64) {
	t.Helper()
	got := m.since(t)
	assertMapEqual(t, "started", got.started, wantStarted)
	assertMapEqual(t, "heard", got.heard, wantHeard)
	assertMapEqual(t, "cuts", got.cuts, wantCuts)
}

type phaseLineCutRig struct {
	session *Session
	leg     *fakeLeg
	model   *fakeModel
	logs    *syncBuffer
	wait    *verdictWait
	clock   *holdClock
	meter   *phaseLineMeter
	callID  uuid.UUID
	ended   chan struct{}

	evMu      sync.Mutex
	turnDones []Event
}

func startPhaseLineCutRig(t *testing.T, base provider.Profile, wrap func(*fakeModel) provider.VoiceSession,
	configure func(*Config)) *phaseLineCutRig {
	t.Helper()
	profile, meter := newPhaseLineMeter(t, base)
	callID := uuid.Must(uuid.NewV7())
	r := &phaseLineCutRig{
		leg:    newFakeLeg(media.LawMu),
		model:  newFakeModel(),
		logs:   &syncBuffer{},
		wait:   newVerdictWait(),
		clock:  &holdClock{},
		meter:  meter,
		callID: callID,
		ended:  make(chan struct{}),
	}
	var voice provider.VoiceSession = r.model
	if wrap != nil {
		voice = wrap(r.model)
	}
	cfg := Config{
		BargeGuard: -1,
		NoInput:    -1,
		FlowSlug:   probeFlowSlug,
		Session: provider.SessionConfig{
			Instructions: "answer the phone",
			Language:     "zh",
			Turn:         provider.DefaultTurnDetection(),
		},
		Logger: slog.New(slog.NewTextHandler(r.logs, nil)).With("callId", callID),
	}
	if configure != nil {
		configure(&cfg)
	}
	session, err := New(r.leg, voice, withoutToolTalkHold(profile), cfg)
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	session.cutWait = r.wait.after
	session.holdAfter = r.clock.after
	if err := session.Start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	r.session = session
	t.Cleanup(func() { session.Close(context.Background()) })
	go func() {
		defer close(r.ended)
		for ev := range session.Events() {
			if ev.Type == EventTypeTurnDone {
				r.evMu.Lock()
				r.turnDones = append(r.turnDones, ev)
				r.evMu.Unlock()
			}
		}
	}()
	return r
}

func (r *phaseLineCutRig) awaitTurnDone(t *testing.T, turn int) Event {
	t.Helper()
	var got Event
	waitLong(t, fmt.Sprintf("TURN_DONE for turn %d", turn), func() bool {
		r.evMu.Lock()
		defer r.evMu.Unlock()
		for _, ev := range r.turnDones {
			if ev.Turn == turn {
				got = ev
				return true
			}
		}
		return false
	})
	return got
}

func (r *phaseLineCutRig) send(e provider.Event) { r.model.events <- e }

// startLineTurn starts a spoken-line turn with totalFrames of audio queued
// (each frame is 20 ms) and holds holdFrames still unplayed on the fake leg.
// Audio is queued onto an idle leg first so audibleSince is set (barge-in
// guard), then holdFrames is applied before ResponseDone. When finishGen is
// true, ResponseDone is sent so generation has ended and the caller is hearing
// the tail (IsGenerating == false).
func (r *phaseLineCutRig) startLineTurn(t *testing.T, text string, totalFrames, holdFrames int,
	finishGen, isAskedAgain bool) int {
	t.Helper()
	turn := r.session.currentTurn() + 1
	frameBytes := qwenFrameBytes
	if r.session.uplink.IsPassthrough() {
		frameBytes = media.FrameSamples
	}
	r.leg.holdFrames(0)
	r.send(provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true, IsLineAskedAgain: isAskedAgain})
	if text != "" {
		r.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: text, IsFinal: true})
	}
	if totalFrames > 0 {
		r.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, frameBytes*totalFrames)})
	}
	waitLong(t, "the line turn to queue audio", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq == turn && r.session.framesQueued == totalFrames
	})
	r.leg.holdFrames(holdFrames)
	if finishGen {
		r.send(provider.Event{Type: provider.EventTypeResponseDone})
		waitLong(t, "the line turn to finish generating", func() bool {
			r.session.mu.Lock()
			defer r.session.mu.Unlock()
			return r.session.turnSeq == turn && !r.session.isResponding
		})
	}
	return turn
}

func (r *phaseLineCutRig) cutBySpeech(t *testing.T, turn int, item string, isGenerating bool) {
	t.Helper()
	r.send(provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item})
	if isGenerating {
		r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
	}
	waitLong(t, "the cut to open", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		cut := r.session.bc.cut
		return cut != nil && cut.event.Turn == turn && cut.itemID == item
	})
	r.leg.holdFrames(0)
}

func (r *phaseLineCutRig) final(item, text string) {
	r.send(provider.Event{Type: provider.EventTypeInputTranscript, ItemID: item, Text: text, IsFinal: true})
}

func (r *phaseLineCutRig) phaseCutsCounted() int {
	r.session.bc.mu.Lock()
	defer r.session.bc.mu.Unlock()
	return r.session.bc.phaseLines.cuts
}

func (r *phaseLineCutRig) awaitPhaseCuts(t *testing.T, n int) {
	t.Helper()
	waitLong(t, fmt.Sprintf("%d phase line cuts to be counted", n), func() bool {
		return r.phaseCutsCounted() >= n
	})
}

func (r *phaseLineCutRig) awaitPhaseHeard(t *testing.T, n int) {
	t.Helper()
	waitLong(t, fmt.Sprintf("%d phase lines to be heard", n), func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return r.session.bc.phaseLines.heard >= n
	})
}

func (r *phaseLineCutRig) end(t *testing.T) {
	t.Helper()
	r.session.Close(context.Background())
	select {
	case <-r.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the session's stream did not close")
	}
}

func (r *phaseLineCutRig) phaseLinesLogLines() []string {
	var out []string
	for _, line := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(line, `msg="ai phase lines"`) {
			out = append(out, line)
		}
	}
	return out
}

func (r *phaseLineCutRig) assertPhaseLinesLog(t *testing.T, want ...string) {
	t.Helper()
	lines := r.phaseLinesLogLines()
	if len(lines) != 1 {
		t.Fatalf("logged %d \"ai phase lines\" lines, want 1:\n%s", len(lines), r.logs.String())
	}
	for _, kv := range want {
		if !strings.Contains(lines[0]+" ", " "+kv+" ") {
			t.Errorf("log line %q lacks %s", lines[0], kv)
		}
	}
}

// Direct unit check of phaseLineCutPosition at exact 1 s, 4 s, and 7 s into a
// 9 s two-sentence announce, plus while still generating.
func TestPhaseLineCutPositionAt9SecondLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		played       time.Duration
		unplayed     time.Duration
		isGenerating bool
		want         string
	}{
		{"1s played while generating", 1 * time.Second, 8 * time.Second, true, obs.PhaseLineCutBeforeFinalClause},
		{"1s played after generation", 1 * time.Second, 8 * time.Second, false, obs.PhaseLineCutBeforeFinalClause},
		{"4s played after generation", 4 * time.Second, 5 * time.Second, false, obs.PhaseLineCutBeforeFinalClause},
		{"7s played inside final clause", 7 * time.Second, 2 * time.Second, false, obs.PhaseLineCutInFinalClause},
		{"still generating near end counts before", 8500 * time.Millisecond, 500 * time.Millisecond, true, obs.PhaseLineCutBeforeFinalClause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := phaseLineCutPosition(probePhaseLineZh, Event{
				Played: tc.played, Unplayed: tc.unplayed, IsGenerating: tc.isGenerating,
			})
			if got != tc.want {
				t.Errorf("phaseLineCutPosition() = %s, want %s", got, tc.want)
			}
		})
	}
}

// Cut positions through a full Session on the two-sentence mid-call announce
// (100 frames = 2000 ms; final clause is ~620 ms + 400 ms slack = ~1020 ms):
// early (1800 ms unplayed, and while still generating), middle (1200 ms
// unplayed), and inside the final clause (500 ms unplayed). A cut while still
// generating always counts BEFORE_FINAL_CLAUSE even if the queued tail is tiny
// (same rule as openingHeardToItsEnd).
func TestPhaseLineCutPositionFollowsCutInFinalClause(t *testing.T) {
	t.Parallel()
	const total = 100 // 2000 ms
	for _, tc := range []struct {
		name         string
		holdFrames   int // unplayed frames on the leg (20 ms each)
		isGenerating bool
		wantPos      string
	}{
		{"early while generating", 90, true, obs.PhaseLineCutBeforeFinalClause},
		{"early after generation", 90, false, obs.PhaseLineCutBeforeFinalClause},
		{"middle after generation", 60, false, obs.PhaseLineCutBeforeFinalClause},
		{"inside final clause", 25, false, obs.PhaseLineCutInFinalClause},
		{"still generating with small tail counts before final clause", 10, true, obs.PhaseLineCutBeforeFinalClause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
			if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
				t.Fatal(err)
			}
			turn := r.startLineTurn(t, probePhaseLineZh, total, tc.holdFrames, !tc.isGenerating, false)
			r.cutBySpeech(t, turn, "u1", tc.isGenerating)
			r.final("u1", "嗯")
			r.awaitPhaseCuts(t, 1)
			r.end(t)

			r.meter.assert(t,
				map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
				map[string]int64{},
				map[string]int64{phaseCutKey(probeFlowSlug, "offer", tc.wantPos, obs.PhaseLineCutAck): 1},
			)
		})
	}
}

// Every cutting utterance category required by #758 step 0: acknowledgements
// ("嗯", "好的"), greeting ("喂？你好"), other words ("听得到吗", "我不需要", a
// real question), blank transcript, and never transcribed before the call ends.
// Crucially, classifying a greeting for counting must NOT change cut.verdict
// (outside the opening, a greeting stays cutVerdictContent so tool refusal is
// untouched).
func TestPhaseLineCutUtteranceClassificationWithoutChangingVerdict(t *testing.T) {
	t.Parallel()
	const total = 60      // 1200 ms; final clause ~372 ms + 400 ms slack = ~772 ms
	const holdMiddle = 50 // 1000 ms unplayed -> BEFORE_FINAL_CLAUSE

	for _, tc := range []struct {
		name          string
		hasFinal      bool
		text          string
		wantUtterance string
		wantVerdict   cutVerdict
		wantLogKV     string
	}{
		{"ack 嗯", true, "嗯", obs.PhaseLineCutAck, cutVerdictAck, "cutsAck=1"},
		{"ack 好的", true, "好的", obs.PhaseLineCutAck, cutVerdictAck, "cutsAck=1"},
		{"greeting 喂？你好", true, "喂？你好", obs.PhaseLineCutGreeting, cutVerdictContent, "cutsGreeting=1"},
		{"can you hear me 听得到吗", true, "听得到吗", obs.PhaseLineCutOther, cutVerdictContent, "cutsOther=1"},
		{"objection 我不需要", true, "我不需要", obs.PhaseLineCutOther, cutVerdictContent, "cutsOther=1"},
		{"real question", true, "这个套餐每个月多少钱？", obs.PhaseLineCutOther, cutVerdictContent, "cutsOther=1"},
		{"blank transcript", true, "   ", obs.PhaseLineCutBlank, cutVerdictContent, "cutsBlank=1"},
		{"never transcribed", false, "", obs.PhaseLineCutMissing, cutVerdictUnknown, "cutsMissing=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
			if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
				t.Fatal(err)
			}
			turn := r.startLineTurn(t, probePhaseLineZh, total, holdMiddle, true, false)
			r.cutBySpeech(t, turn, "u1", false)

			r.session.bc.mu.Lock()
			cut := r.session.bc.cut
			r.session.bc.mu.Unlock()

			if tc.hasFinal {
				r.final("u1", tc.text)
				r.awaitPhaseCuts(t, 1)
				// Verify judgeCut verdict was not altered by counting.
				r.session.bc.mu.Lock()
				gotVerdict := cut.verdict
				r.session.bc.mu.Unlock()
				if gotVerdict != tc.wantVerdict {
					t.Errorf("cut.verdict = %v, want %v (counting must not change behaviour)", gotVerdict, tc.wantVerdict)
				}
			}
			r.end(t)

			r.meter.assert(t,
				map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
				map[string]int64{},
				map[string]int64{phaseCutKey(probeFlowSlug, "offer", obs.PhaseLineCutBeforeFinalClause, tc.wantUtterance): 1},
			)
			r.assertPhaseLinesLog(t,
				"callId="+r.callID.String(),
				"flow="+probeFlowSlug,
				"nodes=offer",
				"started=1", "heard=0", "cuts=1",
				"cutsBeforeFinalClause=1", "cutsInFinalClause=0",
				tc.wantLogKV,
			)
		})
	}
}

// An uncut mid-call announce plays out to PLAYBACK_DONE and counts started=1,
// heard=1, cuts=0, with one "ai phase lines" summary log line carrying callId.
func TestPhaseLineHeardInFullWhenNotCut(t *testing.T) {
	t.Parallel()
	campaign := uuid.Must(uuid.NewV7()).String()
	r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, func(c *Config) {
		c.CampaignID = campaign
	})
	if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
		t.Fatal(err)
	}
	r.startLineTurn(t, probePhaseLineZh, 20, 0, true, false)
	r.awaitPhaseHeard(t, 1)
	r.end(t)

	r.meter.assert(t,
		map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
		map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
		map[string]int64{},
	)
	r.assertPhaseLinesLog(t,
		"callId="+r.callID.String(),
		"flow="+probeFlowSlug,
		"campaignId="+campaign,
		"nodes=offer",
		"started=1", "heard=1", "cuts=0",
	)
}

// When the flow moves on before a mid-call announce makes a sound — either to
// another non-terminal phase with an announce (overwriting phaseLineWatch) or
// to a terminal phase with a closing line — the first announce still counts as
// started=1, heard=0, cuts=0. Terminal closing lines are excluded.
func TestPhaseLineWhenFlowMovesBeforeLineSpeaks(t *testing.T) {
	t.Parallel()
	t.Run("overwritten by another mid-call announce", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		// Before "offer"'s line even starts, the flow enters "confirm".
		const confirmLine = "请确认您的联系电话。"
		if err := r.session.SpeakPhaseLineFor("confirm", confirmLine); err != nil {
			t.Fatal(err)
		}
		r.startLineTurn(t, confirmLine, 20, 0, true, false)
		r.awaitPhaseHeard(t, 1)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{
				phaseKey(probeFlowSlug, "offer"):   1,
				phaseKey(probeFlowSlug, "confirm"): 1,
			},
			map[string]int64{
				phaseKey(probeFlowSlug, "confirm"): 1,
			},
			map[string]int64{},
		)
		r.assertPhaseLinesLog(t, "nodes=offer,confirm", "started=2", "heard=1", "cuts=0")
	})

	t.Run("overwritten by a terminal closing line", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, func(c *Config) {
			c.IsClosingLine = func(turn int) bool { return turn == 1 }
		})
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		// Terminal phase takes over before "offer"'s turn begins.
		if err := r.session.Speak(probeClosingZh, true); err != nil {
			t.Fatal(err)
		}
		// Closing line starts and is cut: must NOT count as a mid-call phase line.
		turn := r.startLineTurn(t, probeClosingZh, 50, 40, true, false)
		r.cutBySpeech(t, turn, "u1", false)
		r.final("u1", "嗯")
		waitLong(t, "closing cut counted in turn cuts", func() bool { return countedIn(r.session) >= 1 })
		r.end(t)

		r.meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
			map[string]int64{},
		)
		r.assertPhaseLinesLog(t, "nodes=offer", "started=1", "heard=0", "cuts=0")
	})
}

// Asking for line B while line A is still generating must NOT reset
// phaseLineTurn (preserving main's isPhaseLine=true on A's cancelled turn),
// and #758's node/text stay bound to each turn so a cut on A counts on A, not B.
func TestPhaseLineNewAskKeepsInFlightTurnIdentityAndPhaseLineFlag(t *testing.T) {
	t.Parallel()
	const confirmLine = "请确认您的联系电话。"

	t.Run("cancelled turn A keeps isPhaseLine=true as on main", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		turnA := r.startLineTurn(t, probePhaseLineZh, 60, 50, false, false)

		// Flow moves and asks for line B while turn A is still generating.
		if err := r.session.SpeakPhaseLineFor("confirm", confirmLine); err != nil {
			t.Fatal(err)
		}
		r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSystem})
		doneA := r.awaitTurnDone(t, turnA)
		if !doneA.isPhaseLine {
			t.Errorf("turn %d TURN_DONE.isPhaseLine = false, want true (main behaviour)", turnA)
		}

		// Line B's turn starts and plays out.
		r.startLineTurn(t, confirmLine, 20, 0, true, false)
		r.awaitPhaseHeard(t, 1)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{
				phaseKey(probeFlowSlug, "offer"):   1,
				phaseKey(probeFlowSlug, "confirm"): 1,
			},
			map[string]int64{
				phaseKey(probeFlowSlug, "confirm"): 1,
			},
			map[string]int64{},
		)
	})

	t.Run("speech cut on in-flight turn A after B is asked counts on A", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		turnA := r.startLineTurn(t, probePhaseLineZh, 60, 50, false, false)

		// Line B is asked while turn A is still generating; caller speech cuts A
		// before B's turn starts.
		if err := r.session.SpeakPhaseLineFor("confirm", confirmLine); err != nil {
			t.Fatal(err)
		}
		r.cutBySpeech(t, turnA, "u1", true)
		r.final("u1", "嗯")
		r.awaitPhaseCuts(t, 1)

		// Line B's turn starts and plays out.
		r.startLineTurn(t, confirmLine, 20, 0, true, false)
		r.awaitPhaseHeard(t, 1)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{
				phaseKey(probeFlowSlug, "offer"):   1,
				phaseKey(probeFlowSlug, "confirm"): 1,
			},
			map[string]int64{
				phaseKey(probeFlowSlug, "confirm"): 1,
			},
			map[string]int64{
				phaseCutKey(probeFlowSlug, "offer", obs.PhaseLineCutBeforeFinalClause, obs.PhaseLineCutAck): 1,
			},
		)
	})
}

type failSpeakModel struct {
	*fakeModel
	fail atomic.Bool
}

func (m *failSpeakModel) SpeakText(text string, isClosing bool) error {
	if m.fail.Load() {
		return errors.New("speak failed")
	}
	return m.fakeModel.SpeakText(text, isClosing)
}

// A failed SpeakText clears isPhaseLineOwed to false (matching main) and does
// not count a start for the failed ask.
func TestPhaseLineSpeakFailureClearsOwedAndCountsNoStart(t *testing.T) {
	t.Parallel()
	var fm *failSpeakModel
	r := startPhaseLineCutRig(t, provider.QwenProfile(), func(m *fakeModel) provider.VoiceSession {
		fm = &failSpeakModel{fakeModel: m}
		return fm
	}, nil)

	if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
		t.Fatal(err)
	}
	fm.fail.Store(true)
	if err := r.session.SpeakPhaseLineFor("confirm", "请确认您的联系电话。"); err == nil {
		t.Fatal("expected SpeakPhaseLineFor to fail")
	}
	r.session.mu.Lock()
	isOwed := r.session.isPhaseLineOwed
	r.session.mu.Unlock()
	if isOwed {
		t.Error("isPhaseLineOwed = true after failed SpeakText, want false (main behaviour)")
	}

	// A spoken-line turn arriving afterwards must not be marked isPhaseLine or
	// counted as heard.
	turn := r.startLineTurn(t, probePhaseLineZh, 20, 0, true, false)
	done := r.awaitTurnDone(t, turn)
	if done.isPhaseLine {
		t.Error("turn after failed SpeakText had isPhaseLine = true, want false")
	}
	r.end(t)

	r.meter.assert(t,
		map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
		map[string]int64{},
		map[string]int64{},
	)
}

// One mid-call announce cut twice (e.g. provider re-asks with IsLineAskedAgain
// and the second turn is also cut): when the second cut supersedes the first
// before the first final arrives, the first counts MISSING once (its late final
// does not double-count it) and the second counts by its own final. A barge-in
// followed by provider Interrupted on the SAME turn counts only once.
func TestPhaseLineCutTwiceAndSupersededOnce(t *testing.T) {
	t.Parallel()
	t.Run("superseded cut counts missing once and second cut counts its final", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		turn1 := r.startLineTurn(t, probePhaseLineZh, 60, 50, false, false)
		r.cutBySpeech(t, turn1, "u1", true)

		// Provider asks the same line again before u1's final arrives; caller
		// cuts the second turn inside its final clause.
		turn2 := r.startLineTurn(t, probePhaseLineZh, 60, 20, true, true)
		r.cutBySpeech(t, turn2, "u2", false)
		r.awaitPhaseCuts(t, 1) // cut 1 settled as MISSING immediately when cut 2 opened

		r.final("u1", "我不需要") // late final for superseded cut 1: must be ignored
		r.final("u2", "好的")
		r.awaitPhaseCuts(t, 2)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
			map[string]int64{
				phaseCutKey(probeFlowSlug, "offer", obs.PhaseLineCutBeforeFinalClause, obs.PhaseLineCutMissing): 1,
				phaseCutKey(probeFlowSlug, "offer", obs.PhaseLineCutInFinalClause, obs.PhaseLineCutAck):         1,
			},
		)
		r.assertPhaseLinesLog(t, "started=1", "heard=0", "cuts=2",
			"cutsBeforeFinalClause=1", "cutsInFinalClause=1",
			"cutsMissing=1", "cutsAck=1", "cutsOther=0")
	})

	t.Run("cut on phase line superseded by cut on later reply turn", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		turn1 := r.startLineTurn(t, probePhaseLineZh, 60, 50, true, false)
		r.cutBySpeech(t, turn1, "u1", false)

		// Model replies (not a spoken line) and caller cuts that reply before
		// u1's final arrives.
		turn2 := r.session.currentTurn() + 1
		r.leg.holdFrames(40)
		r.send(provider.Event{Type: provider.EventTypeResponseStarted})
		r.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, qwenFrameBytes*50)})
		waitLong(t, "reply turn audio queued", func() bool {
			r.session.mu.Lock()
			defer r.session.mu.Unlock()
			return r.session.turnSeq == turn2 && r.session.framesQueued == 50
		})
		r.cutBySpeech(t, turn2, "u2", true)
		r.awaitPhaseCuts(t, 1)
		r.final("u1", "喂？你好") // late: must not change cut 1 from MISSING
		r.final("u2", "听得到吗")
		waitLong(t, "both turn cuts counted", func() bool { return countedIn(r.session) >= 2 })
		r.end(t)

		// Only the phase line's cut appears in aicc_bot_phase_line_cuts_total.
		r.meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
			map[string]int64{
				phaseCutKey(probeFlowSlug, "offer", obs.PhaseLineCutBeforeFinalClause, obs.PhaseLineCutMissing): 1,
			},
		)
	})

	t.Run("provider-first cancellation adopts item and counts once", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		turn := r.startLineTurn(t, probePhaseLineZh, 60, 50, false, false)
		// Qwen order: provider cancels first, then reports speech_started naming the item.
		r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
		r.send(provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u_qwen"})
		waitLong(t, "provider-first cut opened", func() bool {
			r.session.bc.mu.Lock()
			defer r.session.bc.mu.Unlock()
			cut := r.session.bc.cut
			return cut != nil && cut.event.Turn == turn && cut.itemID == "u_qwen"
		})
		r.leg.holdFrames(0)
		r.final("u_qwen", "喂？你好")
		r.awaitPhaseCuts(t, 1)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
			map[string]int64{
				phaseCutKey(probeFlowSlug, "offer", obs.PhaseLineCutBeforeFinalClause, obs.PhaseLineCutGreeting): 1,
			},
		)
	})
}

// Call ending mid-line (caller hangs up while the line is playing, without
// caller speech cutting it): started=1, heard=0, cuts=0, logged on close.
func TestPhaseLineWhenCallEndsMidLine(t *testing.T) {
	t.Parallel()
	r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
	if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
		t.Fatal(err)
	}
	r.startLineTurn(t, probePhaseLineZh, 60, 50, true, false)
	// Call ends while 50 frames are still unplayed on the leg.
	r.end(t)

	r.meter.assert(t,
		map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
		map[string]int64{},
		map[string]int64{},
	)
	r.assertPhaseLinesLog(t, "nodes=offer", "started=1", "heard=0", "cuts=0")
}

// Pitfall 1: speech ignored inside the barge-in guard (not a real cut) lets the
// phase line finish playing and counts started=1, heard=1, cuts=0. A DTMF
// keypress over the line flushes it without counting a speech cut.
func TestPhaseLineSpeechInsideGuardIsHeardNotCut(t *testing.T) {
	t.Parallel()
	t.Run("speech inside guard", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, func(c *Config) {
			c.BargeGuard = 10 * time.Second
		})
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		r.startLineTurn(t, probePhaseLineZh, 30, 20, false, false)
		// Speech detected inside the barge-in guard: ignored, nothing flushed.
		r.send(provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"})
		r.final("u1", "嗯")
		r.leg.holdFrames(0)
		r.send(provider.Event{Type: provider.EventTypeResponseDone})
		r.awaitPhaseHeard(t, 1)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
		)
	})

	t.Run("dtmf keypress does not count as speech cut", func(t *testing.T) {
		t.Parallel()
		r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		r.startLineTurn(t, probePhaseLineZh, 50, 40, true, false)
		r.leg.digits <- "1"
		waitLong(t, "dtmf barge-in to flush leg", func() bool { return r.leg.clears() >= 1 })
		r.leg.holdFrames(0)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
			map[string]int64{},
		)
		r.assertPhaseLinesLog(t, "started=1", "heard=0", "cuts=0")
	})
}

// Pitfall 6 (OpenAI): held acknowledgements over a mid-call announce are
// declined without cutting, so the line plays out and counts started=1,
// heard=1, cuts=0. Words that take the floor leave started=1, heard=0, and
// count no cut in aicc_bot_phase_line_cuts_total (matching
// aicc_bot_turn_cuts_total).
func TestPhaseLineOnOpenAIHeldBackchannelAndFloorTake(t *testing.T) {
	t.Parallel()
	t.Run("held acknowledgement declined lets line be heard in full", func(t *testing.T) {
		t.Parallel()
		var held *holdModel
		r := startPhaseLineCutRig(t, provider.OpenAIProfile(), func(m *fakeModel) provider.VoiceSession {
			held = &holdModel{fakeModel: m}
			return held
		}, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		r.startLineTurn(t, probePhaseLineZh, 30, 20, true, false)
		r.send(provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"})
		r.send(provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u1"})
		r.final("u1", "嗯")
		waitLong(t, "acknowledgement to be declined", func() bool { return len(held.declines()) == 1 })
		r.leg.holdFrames(0)
		r.awaitPhaseHeard(t, 1)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
		)
		r.assertPhaseLinesLog(t, "started=1", "heard=1", "cuts=0")
	})

	t.Run("words taking floor count started but no cut on openai", func(t *testing.T) {
		t.Parallel()
		var held *holdModel
		r := startPhaseLineCutRig(t, provider.OpenAIProfile(), func(m *fakeModel) provider.VoiceSession {
			held = &holdModel{fakeModel: m}
			return held
		}, nil)
		if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
			t.Fatal(err)
		}
		r.startLineTurn(t, probePhaseLineZh, 30, 20, true, false)
		r.send(provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"})
		r.send(provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u1"})
		r.final("u1", "我不需要")
		waitLong(t, "caller turn to be answered", func() bool { return len(held.answers()) == 1 })
		r.leg.holdFrames(0)
		r.end(t)

		r.meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
			map[string]int64{},
		)
		r.assertPhaseLinesLog(t, "started=1", "heard=0", "cuts=0")
	})
}

// Opening line cuts are excluded from aicc_bot_phase_line_* and remain in
// aicc_bot_turn_cuts_total{line=OPENING}. Calls with no mid-call announces emit
// no "ai phase lines" log line.
func TestOpeningLineIsExcludedFromPhaseLineMetrics(t *testing.T) {
	t.Parallel()
	r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, func(c *Config) {
		c.Session.OpeningText = probeOpeningZh
	})
	turn := r.startLineTurn(t, probeOpeningZh, 50, 40, true, false)
	r.cutBySpeech(t, turn, "u1", false)
	r.final("u1", "喂？你好")
	waitLong(t, "opening cut counted in turn cuts", func() bool { return countedIn(r.session) >= 1 })
	r.end(t)

	r.meter.assert(t, map[string]int64{}, map[string]int64{}, map[string]int64{})
	if lines := r.phaseLinesLogLines(); len(lines) != 0 {
		t.Errorf("logged %d \"ai phase lines\" lines on call with no mid-call announce, want 0", len(lines))
	}
}

// Drive-level test on a 3-phase probe flow (welcome -> offer -> finish):
//   - A #797 re-ask does not double-count started, and wrong words do not count
//     as heard.
//   - A greeting ("喂？你好") cutting the middle phase's announce counts as
//     GREETING / BEFORE_FINAL_CLAUSE in aicc_bot_phase_line_cuts_total while
//     still allowing the flow's moving tool to run (no behaviour change).
func TestDrivePhaseLineCountsThroughProbeFlow(t *testing.T) {
	t.Parallel()
	t.Run("re-ask does not double-count started", func(t *testing.T) {
		t.Parallel()
		profile, meter := newPhaseLineMeter(t, provider.QwenProfile())
		callID := uuid.Must(uuid.NewV7())
		logs := &syncBuffer{}
		h := startPhaseLineDriveRig(t, profile, callID, logs)

		// Play out the entry phase's opening line (turn 1) first.
		h.playOpening(t)

		// Move from welcome -> offer via confirm_offer tool (turn 2).
		h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		h.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
			ToolName: "confirm_offer", ToolArgs: `{"value":"yes"}`}
		h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitLong(t, "offer announce asked", func() bool { return len(h.model.spokenLines()) == 1 })

		// Turn says wrong words -> #797 re-asks once after playback.
		for _, e := range lineTurn([]string{"好的，请稍等一下。"}, 4, 1, false) {
			h.model.events <- e
		}
		waitLong(t, "offer announce re-asked", func() bool { return len(h.model.spokenLines()) == 2 })
		// Still only 1 start and 0 heard so far.
		meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
			map[string]int64{},
		)

		// Re-asked turn says the actual line and plays out.
		for _, e := range lineTurn([]string{probePhaseLineZh}, 4, 9, false) {
			h.model.events <- e
		}
		waitLong(t, "re-asked announce heard", func() bool {
			return meter.since(t).heard[phaseKey(probeFlowSlug, "offer")] == 1
		})
		h.session.Close(context.Background())
		<-h.done

		meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
		)
	})

	t.Run("greeting cut counted without refusing moving tool", func(t *testing.T) {
		t.Parallel()
		profile, meter := newPhaseLineMeter(t, provider.QwenProfile())
		callID := uuid.Must(uuid.NewV7())
		logs := &syncBuffer{}
		h := startPhaseLineDriveRig(t, profile, callID, logs)

		// Play out the entry phase's opening line (turn 1) first.
		h.playOpening(t)

		// Move from welcome -> offer via confirm_offer tool (turn 2).
		h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		h.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
			ToolName: "confirm_offer", ToolArgs: `{"value":"yes"}`}
		h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitLong(t, "offer announce asked", func() bool { return len(h.model.spokenLines()) == 1 })

		// Offer announce plays before final clause (50/60 frames unplayed), then cut by "喂？你好".
		lineTurnNum := h.session.currentTurn() + 1
		h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
		h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: probePhaseLineZh, IsFinal: true}
		h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, qwenFrameBytes*60)}
		waitLong(t, "offer announce audio queued", func() bool {
			h.session.mu.Lock()
			defer h.session.mu.Unlock()
			return h.session.turnSeq == lineTurnNum && h.session.framesQueued == 60
		})
		h.leg.holdFrames(50)
		h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitLong(t, "offer announce finished generating", func() bool {
			h.session.mu.Lock()
			defer h.session.mu.Unlock()
			return h.session.turnSeq == lineTurnNum && !h.session.isResponding
		})

		h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u_greet"}
		waitLong(t, "cut opened", func() bool {
			h.session.bc.mu.Lock()
			defer h.session.bc.mu.Unlock()
			return h.session.bc.cut != nil && h.session.bc.cut.event.Turn == lineTurnNum
		})
		h.leg.holdFrames(0)
		h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "u_greet",
			Text: "喂？你好", IsFinal: true}
		waitLong(t, "greeting cut counted", func() bool {
			return meter.since(t).cuts[phaseCutKey(probeFlowSlug, "offer",
				obs.PhaseLineCutBeforeFinalClause, obs.PhaseLineCutGreeting)] == 1
		})

		// Model responds to the cut with a moving tool (confirm_next -> finish):
		// must NOT be refused (behaviour unchanged).
		h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		h.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_2",
			ToolName: "confirm_next", ToolArgs: `{"value":"ok"}`}
		h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitLong(t, "flow moved to finish", func() bool {
			return strings.Contains(logs.String(), "movedTo=finish")
		})

		h.session.Close(context.Background())
		<-h.done
		if got := h.engine.NodeID(); got != "finish" {
			t.Errorf("final node = %q, want finish", got)
		}

		meter.assert(t,
			map[string]int64{phaseKey(probeFlowSlug, "offer"): 1},
			map[string]int64{},
			map[string]int64{
				phaseCutKey(probeFlowSlug, "offer", obs.PhaseLineCutBeforeFinalClause, obs.PhaseLineCutGreeting): 1,
			},
		)
		if !strings.Contains(logs.String(), `msg="ai phase lines"`) ||
			!strings.Contains(logs.String(), "callId="+callID.String()) ||
			!strings.Contains(logs.String(), "flow="+probeFlowSlug) ||
			!strings.Contains(logs.String(), "cutsGreeting=1") {
			t.Errorf("missing expected \"ai phase lines\" log line:\n%s", logs.String())
		}
	})
}

func startPhaseLineDriveRig(t *testing.T, profile provider.Profile, callID uuid.UUID, logSink *syncBuffer) *toolPath {
	t.Helper()
	spec, err := flow.Load([]byte(probePhaseLineFlow))
	if err != nil {
		t.Fatalf("load probe flow: %v", err)
	}
	log := slog.New(slog.NewTextHandler(logSink, nil)).With("callId", callID)
	var actionsRef atomic.Pointer[callActions]
	leg := newFakeLeg(media.LawMu)
	model := newFakeModel()
	cfg := Config{
		BargeGuard: -1,
		NoInput:    -1,
		FlowSlug:   spec.ID,
		Logger:     log,
		Session: provider.SessionConfig{
			Instructions: "answer the phone",
			Language:     "zh",
			OpeningText:  probeOpeningZh,
			Turn:         provider.DefaultTurnDetection(),
		},
		IsEndingArmed: func() bool {
			a := actionsRef.Load()
			return a != nil && a.isArmed()
		},
		IsClosingLine: func(turn int) bool {
			a := actionsRef.Load()
			return a != nil && a.isClosingLine(turn)
		},
	}
	session, err := New(leg, model, withoutToolTalkHold(profile), cfg)
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	session.cutWait = newVerdictWait().after
	session.holdAfter = (&holdClock{}).after
	if err := session.Start(t.Context()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	t.Cleanup(func() { session.Close(context.Background()) })
	awaitBridgeEvent(t, session, EventTypeReady)

	o := testOrchestrator(t, &fakeSwitch{})
	o.cfg.Profile = profile
	engine := flow.NewEngine(spec, "zh", nil, log)
	actions := &callActions{orchestrator: o, session: session, log: log, callerChannel: "chan-9"}
	recorder := newStartedRecorder(callID, time.Now(), nil)
	actions.recorder = recorder
	actionsRef.Store(actions)
	runtime := flow.NewRuntime(engine, actions, flow.NewBackend(""), nil, log)

	h := &toolPath{session: session, leg: leg, model: model, actions: actions, engine: engine, done: make(chan struct{})}
	go func() {
		defer close(h.done)
		o.drive(t.Context(), session, runtime, actions, recorder, sessionBudget{}, log)
	}()
	return h
}

func (h *toolPath) playOpening(t *testing.T) {
	t.Helper()
	// Non-zero PCM16 so nothing_played.go sees audible speech on the opening.
	audio := make([]byte, qwenFrameBytes*10)
	for i := 1; i < len(audio); i += 2 {
		audio[i] = 0x10
	}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: probeOpeningZh, IsFinal: true}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: audio}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "opening turn heard", func() bool { return h.session.isOpeningHeard() })
}

// End-to-end Orchestrator.handleCall check: verifies that production wiring
// sets sessionCfg.FlowSlug = spec.ID (orchestrator.go) so both the metrics'
// flow label and the "ai phase lines" summary log line carry the flow slug.
func TestOrchestratorWiresFlowSlugIntoPhaseLineMetrics(t *testing.T) {
	spec, err := flow.Load([]byte(probePhaseLineFlow))
	if err != nil {
		t.Fatalf("load probe flow: %v", err)
	}
	profile, meter := newPhaseLineMeter(t, withoutToolTalkHold(provider.QwenProfile()))
	flowID := uuid.Must(uuid.NewV7())
	callID := uuid.Must(uuid.NewV7())
	logs := &syncBuffer{}
	model := newFakeModel()

	uasCfg := voice.DefaultConfig()
	uasCfg.SIPHost, uasCfg.SIPPort = "127.0.0.1", 0
	o, err := NewOrchestrator(OrchestratorConfig{
		Catalog: &fakeCatalog{dids: []catalog.DID{{
			ID: uuid.Must(uuid.NewV7()), Number: "95001", Language: "zh",
			FlowID: &flowID, IsEnabled: true,
		}}},
		Flows:   claimsFlows{spec},
		Switch:  &fakeSwitch{},
		Profile: profile,
		UAS:     uasCfg,
		Sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
			return model, nil
		},
		Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Stop)

	sendInvite(t, o.uas.LocalPort(), "phase-line-flowslug-sip-id",
		[]string{"X-AICC-Call-ID: " + callID.String()})
	awaitLogLine(t, logs, "ai conversation started")

	// Play out the entry phase's opening turn (audible non-zero PCM16).
	openingAudio := make([]byte, qwenFrameBytes*4)
	for i := 1; i < len(openingAudio); i += 2 {
		openingAudio[i] = 0x10
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: probeOpeningZh, IsFinal: true}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: openingAudio}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "opening turn audio queued", func() bool {
		return strings.Contains(logs.String(), "answerToFirstAudioMs")
	})

	// Move welcome -> offer via confirm_offer tool so sayPhaseLine asks for
	// offer's mid-call announce.
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
		ToolName: "confirm_offer", ToolArgs: `{"value":"yes"}`}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "offer announce started with flow slug", func() bool {
		return meter.since(t).started[phaseKey(spec.ID, "offer")] == 1
	})

	o.Stop()
	awaitLogLine(t, logs, "ai phase lines")

	meter.assert(t,
		map[string]int64{phaseKey(spec.ID, "offer"): 1},
		map[string]int64{},
		map[string]int64{},
	)
	found := false
	for _, l := range parseLogLines(t, logs) {
		if l.msg() != "ai phase lines" {
			continue
		}
		found = true
		if got, _ := l.attrs["flow"].(string); got != spec.ID {
			t.Errorf("ai phase lines flow = %q, want %q", got, spec.ID)
		}
		if got, _ := l.attrs["callId"].(string); got != callID.String() {
			t.Errorf("ai phase lines callId = %q, want %q", got, callID.String())
		}
	}
	if !found {
		t.Fatalf("no \"ai phase lines\" log line found:\n%s", logs.String())
	}
}

// Re-asking a pending line before its first ask gets a turn preserves the
// pending line's node/text rather than copying the previous turn's identity.
func TestPhaseLineRetryWhileOwedKeepsPendingNode(t *testing.T) {
	t.Parallel()
	const confirmLine = "请确认您的联系电话。"
	r := startPhaseLineCutRig(t, provider.QwenProfile(), nil, nil)

	// Line A starts and plays out.
	if err := r.session.SpeakPhaseLineFor("offer", probePhaseLineZh); err != nil {
		t.Fatal(err)
	}
	r.startLineTurn(t, probePhaseLineZh, 20, 0, true, false)
	r.awaitPhaseHeard(t, 1)

	// Line B is asked, then re-asked before B's first turn has started.
	if err := r.session.SpeakPhaseLineFor("confirm", confirmLine); err != nil {
		t.Fatal(err)
	}
	if err := r.session.SpeakPhaseLine(confirmLine); err != nil {
		t.Fatal(err)
	}
	r.startLineTurn(t, confirmLine, 20, 0, true, false)
	r.awaitPhaseHeard(t, 2)
	r.end(t)

	r.meter.assert(t,
		map[string]int64{
			phaseKey(probeFlowSlug, "offer"):   1,
			phaseKey(probeFlowSlug, "confirm"): 1,
		},
		map[string]int64{
			phaseKey(probeFlowSlug, "offer"):   1,
			phaseKey(probeFlowSlug, "confirm"): 1,
		},
		map[string]int64{},
	)
}
