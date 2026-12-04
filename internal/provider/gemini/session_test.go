// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
)

//
// Starting.
//

// The setup is the first frame and carries the key in a header, never in the
// URL; the opening follows the answer to it.
func TestStartSendsTheSetupFirstAndTheKeyInAHeader(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session, _ := testSession(t, f)
	cfg := testConfig()
	cfg.Voice = "Puck"
	cfg.Language = "zh-CN"
	temperature := 0.4
	cfg.Temperature = &temperature
	start(t, session, cfg)

	frames := f.awaitFrames(2)
	want, err := buildSetup(setupParams{
		Instructions: cfg.Instructions, Voice: "Puck", Tools: cfg.Tools,
		LanguageCodes: []string{"cmn-CN"}, Temperature: &temperature, SilenceDurationMs: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frames[0], want) {
		t.Errorf("the first frame is\n%s\nwant\n%s", frames[0], want)
	}
	if got := f.requestHeader().Get("X-Goog-Api-Key"); got != "test-key" {
		t.Errorf("the key header is %q", got)
	}
	if strings.Contains(f.server.URL, "test-key") || strings.Contains(f.requestHeader().Get("Origin"), "test-key") {
		t.Error("the key is in the URL")
	}
	if got := session.Handshake().RequestID; got != "fake-request-1" {
		t.Errorf("the handshake carries request id %q", got)
	}
}

// The flow's voice wins; the profile's is the fallback.
func TestStartUsesTheProfilesVoiceWhenTheFlowHasNone(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session, _ := testSession(t, f)
	start(t, session, testConfig())
	var setup struct {
		Setup struct {
			GenerationConfig struct {
				SpeechConfig struct {
					VoiceConfig struct {
						PrebuiltVoiceConfig struct{ VoiceName string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(f.awaitFrames(1)[0], &setup); err != nil {
		t.Fatal(err)
	}
	if got := setup.Setup.GenerationConfig.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig.VoiceName; got != "Kore" {
		t.Errorf("the voice is %q, want the profile's", got)
	}
}

func TestNewRefusesAMissingKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	if _, err := New(provider.GeminiProfile(), nil); err == nil {
		t.Fatal("a session was built with no credential")
	}
}

// The model has no greeting of its own to repeat: a flow without an opening
// line gets a cue, in the call's language, which the model answers from its
// instructions. Never a turn with nothing in it: the service ignored that one
// on a short instruction.
func TestTheOpeningWithoutALine(t *testing.T) {
	for language, cue := range map[string]string{
		"en": "(The call has connected. Greet the caller as instructed.)",
		"zh": "（电话已接通，请按照你的指示开始问候来电者。）",
	} {
		t.Run(language, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session, _ := testSession(t, f)
			cfg := testConfig()
			cfg.Language = language
			start(t, session, cfg)

			want, _ := buildTextTurn(cue)
			got := f.awaitFrames(2)[1]
			if !bytes.Equal(got, want) {
				t.Errorf("the opening is\n%s\nwant\n%s", got, want)
			}
			if bytes.Contains(got, []byte(`"turns":[]`)) {
				t.Errorf("the opening is an empty turn: %s", got)
			}
		})
	}
}

// A flow's own line goes up as words to repeat, in the call's language, and not
// as a turn of nothing.
func TestTheOpeningLineIsSaidAsWritten(t *testing.T) {
	for _, language := range []string{"en", "zh"} {
		t.Run(language, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session, _ := testSession(t, f)
			cfg := testConfig()
			cfg.Language = language
			cfg.OpeningText = "Thanks for calling NovaNet."
			start(t, session, cfg)

			want, _ := buildTextTurn(provider.SayExactly(cfg.OpeningText, language))
			if got := f.awaitFrames(2)[1]; !bytes.Equal(got, want) {
				t.Errorf("the opening is\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// The handshake finishes at call start; only the ask for the first turn waits
// for the gate, and Start returns when it is asked for.
func TestTheOpeningWaitsForTheGate(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session, _ := testSession(t, f)
	gate := make(chan struct{})
	cfg := testConfig()
	cfg.OpeningGate = gate

	started := make(chan error, 1)
	go func() { started <- session.Start(t.Context(), cfg) }()

	// The session is up (the call is told) while Start is still waiting.
	expectEvents(t, session, provider.EventTypeSessionReady)
	if kinds := f.barrier(t, session); len(kinds) != 1 {
		t.Fatalf("frames %v went out before the gate was closed", f.kinds())
	}
	select {
	case err := <-started:
		t.Fatalf("Start returned (%v) before the gate was closed", err)
	default:
	}

	close(gate)
	if err := <-started; err != nil {
		t.Fatalf("start: %v", err)
	}
	want, _ := buildOpeningTurn(cfg.Language)
	if got := f.awaitFrames(3)[2]; !bytes.Equal(got, want) {
		t.Errorf("the opening is\n%s\nwant\n%s", got, want)
	}
}

// A gate nobody closes does not hold a call that has gone away: the context
// ends the wait, and no turn is asked for.
func TestAGateTheContextEndsAsksForNothing(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session, _ := testSession(t, f)
	cfg := testConfig()
	cfg.OpeningGate = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan error, 1)
	go func() { started <- session.Start(ctx, cfg) }()
	expectEvents(t, session, provider.EventTypeSessionReady)

	cancel()
	if err := <-started; !errors.Is(err, context.Canceled) {
		t.Fatalf("Start returned %v, want the context's error", err)
	}
	if frames := f.frames(); len(frames) != 1 {
		t.Errorf("frames %v went out for a call that never opened", f.kinds())
	}
	_ = session.Close(t.Context())
	drainEvents(t, session)
}

//
// Setup refused. Errors are close codes with a reason, before setupComplete.
//

func TestSetupRefusedWithABadField(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, refuseSetup(websocket.CloseInvalidFramePayloadData, "Unknown name \"foo\" at 'setup'"))
	meter := &fakeMeter{}
	session, _ := testSession(t, f, provider.WithMeter(meter))

	err := session.Start(t.Context(), testConfig())
	var failure *provider.StartFailure
	if !errors.As(err, &failure) {
		t.Fatalf("Start returned %v, want a classified start failure", err)
	}
	if failure.Status != "CLOSE_1007" || failure.Reason != provider.StartReasonOther {
		t.Errorf("the failure is %s/%s", failure.Status, failure.Reason)
	}
	if !strings.Contains(failure.Detail, "Unknown name") {
		t.Errorf("the failure lost the service's words: %q", failure.Detail)
	}
	if len(meter.refused()) != 0 {
		t.Error("a bad field was reported as a spent quota")
	}
	_ = session.Close(t.Context())
	drainEvents(t, session)
}

func TestSetupRefusedForTheModelOrTheKey(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, refuseSetup(websocket.ClosePolicyViolation, "API key not valid. Please pass a valid API key."))
	session, _ := testSession(t, f)

	err := session.Start(t.Context(), testConfig())
	var failure *provider.StartFailure
	if !errors.As(err, &failure) {
		t.Fatalf("Start returned %v", err)
	}
	if failure.Status != "CLOSE_1008" || failure.Reason != provider.StartReasonAuthRejected {
		t.Errorf("the failure is %s/%s", failure.Status, failure.Reason)
	}
	_ = session.Close(t.Context())
	drainEvents(t, session)
}

// A refusal that says the quota is spent reaches the meter, and is told apart
// from every other refusal by errors.Is.
func TestSetupRefusedForAQuota(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, refuseSetup(websocket.CloseInvalidFramePayloadData, "Quota exceeded for this project"))
	meter := &fakeMeter{}
	session, _ := testSession(t, f, provider.WithMeter(meter))

	err := session.Start(t.Context(), testConfig())
	if !errors.Is(err, provider.ErrQuotaExceeded) {
		t.Fatalf("Start returned %v, want a quota refusal", err)
	}
	if got := meter.refused(); len(got) != 1 || got[0] != ratemeter.LimitUnknown {
		t.Errorf("the meter was told %v", got)
	}
	_ = session.Close(t.Context())
	drainEvents(t, session)
}

// A service that never answers the setup is a timeout on the dial budget, not a
// hang; the socket is closed.
func TestSetupNeverAnswered(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, nil)
	t.Setenv("GEMINI_API_KEY", "test-key")
	profile := testProfile(f.endpoint())
	session, err := newSession(profile, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The wait for the setup is what is under test, not the dial: the dial keeps
	// the profile's long budget so a loaded machine does not fail it first.
	session.setupWait = 150 * time.Millisecond

	err = session.Start(t.Context(), testConfig())
	var failure *provider.StartFailure
	if !errors.As(err, &failure) || failure.Status != provider.StartStatusTimeout {
		t.Fatalf("Start returned %v, want a TIMEOUT start failure", err)
	}
	_ = session.Close(t.Context())
	drainEvents(t, session)
}

// A dial that fails is a start failure too, and nothing is left running.
func TestTheDialFailing(t *testing.T) {
	defer noGoroutinesLeft(t)()

	t.Setenv("GEMINI_API_KEY", "test-key")
	session, err := newSession(testProfile("ws://127.0.0.1:1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = session.Start(t.Context(), testConfig())
	var failure *provider.StartFailure
	if !errors.As(err, &failure) || failure.Status != provider.StartStatusNetwork {
		t.Fatalf("Start returned %v, want a NETWORK start failure", err)
	}
	_ = session.Close(t.Context())
}

//
// What the call actor sends.
//

// SendUserText is a user turn that asks for an answer.
func TestSendUserTextIsAUserTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	if err := session.SendUserText("The caller pressed 2."); err != nil {
		t.Fatal(err)
	}
	want, _ := buildTextTurn("The caller pressed 2.")
	if got := f.awaitFrames(3)[2]; !bytes.Equal(got, want) {
		t.Errorf("the cue is\n%s\nwant\n%s", got, want)
	}
	if err := session.SendUserText(""); err != nil {
		t.Fatal(err)
	}
	if got := f.barrier(t, session); len(got) != 3 {
		t.Errorf("an empty cue sent a frame: %v", f.kinds())
	}
}

// A mid-call instruction is one contextUpdate frame carrying nothing else, and
// asks for no turn.
func TestUpdateInstructionsIsOneContextUpdate(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	if err := session.UpdateInstructions("Phase two: confirm the order."); err != nil {
		t.Fatal(err)
	}
	want, _ := buildInstructionUpdate("Phase two: confirm the order.")
	frames := f.awaitFrames(3)
	if !bytes.Equal(frames[2], want) {
		t.Errorf("the update is\n%s\nwant\n%s", frames[2], want)
	}
	if kinds := f.kinds(); kinds[2] != "contextUpdate" {
		t.Errorf("the frame kinds are %v", kinds)
	}
	if got := f.barrier(t, session); len(got) != 3 {
		t.Errorf("the update was followed by more frames: %v", f.kinds())
	}
}

// A format this service does not take is refused before anything is dialled.
func TestStartRefusesAudioFormatsTheServiceDoesNotTake(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	for name, tune := range map[string]func(*provider.SessionConfig){
		"G.711 up":   func(c *provider.SessionConfig) { c.InputFormat = media.G711Format(media.LawMu) },
		"16 kHz up":  func(c *provider.SessionConfig) { c.InputFormat = media.PCM16Format(media.RateProviderIn) },
		"8 kHz down": func(c *provider.SessionConfig) { c.OutputFormat = media.PCM16Format(media.RateTelephone) },
		"G.711 down": func(c *provider.SessionConfig) { c.OutputFormat = media.G711Format(media.LawAlaw) },
	} {
		t.Run(name, func(t *testing.T) {
			session, _ := testSession(t, f)
			cfg := testConfig()
			tune(&cfg)
			if err := session.Start(t.Context(), cfg); err == nil {
				t.Fatal("Start accepted a format the service does not take")
			}
		})
	}
	if got := f.frames(); len(got) != 0 {
		t.Errorf("a session was dialled for a refused format: %v", f.kinds())
	}
}
