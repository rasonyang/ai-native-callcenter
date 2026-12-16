// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// startGated starts a session on a leg whose media has not started.
func startGated(t *testing.T, cfg Config) (*Session, *fakeLeg, *fakeModel, *syncBuffer) {
	t.Helper()
	leg := newFakeLeg(media.LawMu)
	leg.holdMedia()
	model := newFakeModel()
	logs := &syncBuffer{}
	cfg.Session = provider.SessionConfig{Instructions: "answer the phone", Turn: provider.DefaultTurnDetection()}
	cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	cfg.BargeGuard, cfg.NoInput = -1, -1

	session, err := New(leg, model, provider.OpenAIProfile(), cfg)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := session.Start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { session.Close(context.Background()) })
	return session, leg, model, logs
}

func startedGate(model *fakeModel) <-chan struct{} {
	model.mu.Lock()
	defer model.mu.Unlock()
	return model.startCfg.OpeningGate
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func awaitClosed(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(2 * time.Second):
		t.Fatalf("the gate did not open: %s", what)
	}
}

func TestACallWithNoGreetingSettingAsksForTheGreetingImmediately(t *testing.T) {
	_, _, model, _ := startGated(t, Config{})
	if gate := startedGate(model); gate != nil {
		t.Error("the model was started with an opening gate although none was configured")
	}
}

func TestTheGreetingWaitsForTheFirstInboundMedia(t *testing.T) {
	_, leg, model, logs := startGated(t, Config{IsGreetingGated: true})
	gate := startedGate(model)
	if gate == nil {
		t.Fatal("no gate was handed to the model")
	}
	time.Sleep(50 * time.Millisecond)
	if isClosed(gate) {
		t.Fatal("the gate opened before any media arrived")
	}

	leg.startMedia()
	awaitClosed(t, gate, "first media arrived")
	if !strings.Contains(logs.String(), "reason=MEDIA") {
		t.Errorf("the log does not say media opened the gate:\n%s", logs.String())
	}
}

func TestTheGreetingGraceOpensTheGateWithoutMedia(t *testing.T) {
	_, leg, model, logs := startGated(t, Config{IsGreetingGated: true, GreetingMediaWait: 80 * time.Millisecond})
	gate := startedGate(model)
	if isClosed(gate) {
		t.Fatal("the gate was open at once")
	}
	awaitClosed(t, gate, "grace elapsed")
	if !strings.Contains(logs.String(), "reason=GRACE") {
		t.Errorf("the log does not say the grace opened the gate:\n%s", logs.String())
	}

	// Media arriving later is still measured, and does not log a second opening.
	leg.startMedia()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "first media") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := strings.Count(logs.String(), "greeting gate opened"); n != 1 {
		t.Errorf("gate opening logged %d times, want once", n)
	}
	if !strings.Contains(logs.String(), "first media") {
		t.Errorf("late media was not measured:\n%s", logs.String())
	}
}

func TestAZeroGraceWaitsForMediaHoweverLong(t *testing.T) {
	_, _, model, _ := startGated(t, Config{IsGreetingGated: true, GreetingMediaWait: 0})
	gate := startedGate(model)
	time.Sleep(150 * time.Millisecond)
	if isClosed(gate) {
		t.Error("a zero grace opened the gate without media")
	}
}

func TestTheGreetingGateOpensWhenTheLegStops(t *testing.T) {
	_, leg, model, logs := startGated(t, Config{IsGreetingGated: true})
	gate := startedGate(model)
	leg.Stop()
	awaitClosed(t, gate, "the leg stopped")
	if !strings.Contains(logs.String(), "reason=LEG_STOPPED") {
		t.Errorf("the log does not say the leg ending opened the gate:\n%s", logs.String())
	}
}

func TestTheGreetingGateOpensWhenTheCallContextEnds(t *testing.T) {
	leg := newFakeLeg(media.LawMu)
	leg.holdMedia()
	model := newFakeModel()
	logs := &syncBuffer{}
	session, err := New(leg, model, provider.OpenAIProfile(), Config{
		IsGreetingGated: true, BargeGuard: -1, NoInput: -1,
		Session: provider.SessionConfig{Instructions: "x", Turn: provider.DefaultTurnDetection()},
		Logger:  slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	if err := session.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close(context.Background()) })
	gate := startedGate(model)
	cancel()
	awaitClosed(t, gate, "ctx ended")
	if !strings.Contains(logs.String(), "reason=CTX") {
		t.Errorf("the log does not say the context opened the gate:\n%s", logs.String())
	}
}

func TestMediaThatHasAlreadyStartedOpensTheGateAtOnce(t *testing.T) {
	leg := newFakeLeg(media.LawMu) // media already started
	model := newFakeModel()
	session, err := New(leg, model, provider.OpenAIProfile(), Config{
		IsGreetingGated: true, BargeGuard: -1, NoInput: -1,
		Session: provider.SessionConfig{Instructions: "x", Turn: provider.DefaultTurnDetection()},
		Logger:  slog.New(slog.NewTextHandler(&syncBuffer{}, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close(context.Background()) })
	awaitClosed(t, startedGate(model), "media was already up")
}

// playFirstFrame plays one frame and returns once its first-audio line is in
// logs. The leg holds the frame before queueFrame records the first audio, so
// waiting for the frame alone can read the log before the line is written (#698).
func playFirstFrame(t *testing.T, session *Session, model *fakeModel, leg *fakeLeg, logs *syncBuffer) {
	t.Helper()
	awaitBridgeEvent(t, session, EventTypeReady)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples)}
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(leg.sentFrames()) < 1 {
		t.Fatal("the frame never reached the leg")
	}
	deadline = time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "answerToFirstAudioMs=") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if out := logs.String(); !strings.Contains(out, "answerToFirstAudioMs=") {
		t.Fatalf("the frame reached the leg but its first-audio line was never logged:\n%s", out)
	}
}

func TestFirstBotAudioBeforeMediaIsRecordedAsSuch(t *testing.T) {
	session, leg, model, logs := startGated(t, Config{})
	playFirstFrame(t, session, model, leg, logs)
	out := logs.String()
	if !strings.Contains(out, "answerToFirstAudioMs=") || !strings.Contains(out, "isBeforeMedia=true") {
		t.Errorf("first audio before media was not recorded as such:\n%s", out)
	}
}

func TestFirstBotAudioAfterMediaIsRecordedAsHeard(t *testing.T) {
	session, leg, model, logs := startGated(t, Config{})
	leg.startMedia()
	playFirstFrame(t, session, model, leg, logs)
	out := logs.String()
	if !strings.Contains(out, "first bot audio") || !strings.Contains(out, "isBeforeMedia=false") {
		t.Errorf("first audio after media was not recorded as heard:\n%s", out)
	}
}

func TestRecordFirstAudioLogsObservedLineAndMetricAttribute(t *testing.T) {
	setTurnReaders.Do(func() {
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(turnReader)))
	})
	metricCounts := func(t *testing.T, providerName string) map[bool]int64 {
		t.Helper()
		var rm metricdata.ResourceMetrics
		if err := turnReader.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		out := map[bool]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "aicc_bot_first_audio_ms" {
					continue
				}
				for _, dp := range m.Data.(metricdata.Histogram[int64]).DataPoints {
					p, _ := dp.Attributes.Value("provider")
					if p.AsString() != providerName {
						continue
					}
					before, ok := dp.Attributes.Value("before_media")
					if !ok {
						t.Fatalf("aicc_bot_first_audio_ms has no before_media attribute: %v", dp.Attributes)
					}
					out[before.AsBool()] = int64(dp.Count)
				}
			}
		}
		return out
	}

	cases := []struct {
		name       string
		provider   string
		isHeld     bool
		wantLevel  string
		wantMsg    string
		wantBefore bool
	}{
		{"media started before the frame", "first-audio-started", false, "INFO", "first bot audio", false},
		{"media not yet started", "first-audio-held", true, "INFO", "first bot audio queued before the first inbound packet", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			leg := newFakeLeg(media.LawMu)
			if tc.isHeld {
				leg.holdMedia()
			}
			leg.answeredAt = time.Now().Add(-200 * time.Millisecond)
			logs := &syncBuffer{}
			s := &Session{
				leg:          leg,
				log:          slog.New(slog.NewJSONHandler(logs, nil)),
				providerName: tc.provider,
			}
			before := metricCounts(t, tc.provider)
			s.recordFirstAudio()
			after := metricCounts(t, tc.provider)

			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			if len(lines) != 1 {
				t.Fatalf("recordFirstAudio logged %d lines, want 1:\n%s", len(lines), logs.String())
			}
			var entry map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
				t.Fatalf("decode log line: %v\n%s", err, lines[0])
			}
			if entry["level"] != tc.wantLevel {
				t.Errorf("level = %v, want %s", entry["level"], tc.wantLevel)
			}
			if entry["msg"] != tc.wantMsg {
				t.Errorf("msg = %v, want %q", entry["msg"], tc.wantMsg)
			}
			if entry["isBeforeMedia"] != tc.wantBefore {
				t.Errorf("isBeforeMedia = %v, want %v", entry["isBeforeMedia"], tc.wantBefore)
			}
			if _, ok := entry["answerToFirstAudioMs"]; !ok {
				t.Errorf("answerToFirstAudioMs is missing from the line: %s", lines[0])
			}

			if got := after[tc.wantBefore] - before[tc.wantBefore]; got != 1 {
				t.Errorf("aicc_bot_first_audio_ms{before_media=%v} gained %d, want 1", tc.wantBefore, got)
			}
			if got := after[!tc.wantBefore] - before[!tc.wantBefore]; got != 0 {
				t.Errorf("aicc_bot_first_audio_ms{before_media=%v} gained %d, want 0", !tc.wantBefore, got)
			}
		})
	}
}

func TestFirstBotAudioIsRecordedOncePerCall(t *testing.T) {
	session, leg, model, logs := startGated(t, Config{})
	leg.startMedia()
	playFirstFrame(t, session, model, leg, logs)
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples*3)}
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := strings.Count(logs.String(), "answerToFirstAudioMs"); n != 1 {
		t.Errorf("first audio logged %d times, want once", n)
	}
}

// Media can be up long before Start runs: the lookup, the flow load and the
// provider dial sit between the ACK and Start. The measurement is the packet's
// arrival, not the moment the watch looked.
func TestAnswerToFirstMediaIsMeasuredAtThePacketNotAtStart(t *testing.T) {
	leg := newFakeLeg(media.LawMu)
	leg.answeredAt = time.Now().Add(-5 * time.Second)
	leg.firstMediaAt = leg.answeredAt.Add(120 * time.Millisecond)
	logs := &syncBuffer{}
	session, err := New(leg, newFakeModel(), provider.OpenAIProfile(), Config{
		BargeGuard: -1, NoInput: -1,
		Session: provider.SessionConfig{Instructions: "x", Turn: provider.DefaultTurnDetection()},
		Logger:  slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close(context.Background()) })

	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "first media") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "answerToFirstMediaMs=120") {
		t.Errorf("first media was not measured at the packet's time:\n%s", logs.String())
	}
}
