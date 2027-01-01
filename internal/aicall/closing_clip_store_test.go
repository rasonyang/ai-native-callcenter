// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
)

// clipMaker is a provider session that says each line it is given. say, when
// set, makes the turn of the n-th time (from 1) this session is asked for line.
type clipMaker struct {
	*fakeModel
	say func(line string, n int) []provider.Event

	askedMu sync.Mutex
	asked   []string
}

func newClipMaker() *clipMaker { return &clipMaker{fakeModel: newFakeModel()} }

// turnSaying is one complete turn.
func turnSaying(words string, frames int) []provider.Event {
	events := []provider.Event{{Type: provider.EventTypeResponseStarted, IsSpokenLine: true},
		{Type: provider.EventTypeOutputTranscript, Text: words, IsFinal: true}}
	for range frames / 5 {
		events = append(events, provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, qwenFrameBytes*5)})
	}
	return append(events, provider.Event{Type: provider.EventTypeResponseDone})
}

func (m *clipMaker) turn(line string) {
	m.askedMu.Lock()
	m.asked = append(m.asked, line)
	n := 0
	for _, asked := range m.asked {
		if asked == line {
			n++
		}
	}
	m.askedMu.Unlock()
	events := turnSaying(line, 10)
	if m.say != nil {
		events = m.say(line, n)
	}
	for _, event := range events {
		m.events <- event
	}
}

func (m *clipMaker) Start(ctx context.Context, cfg provider.SessionConfig) error {
	err := m.fakeModel.Start(ctx, cfg)
	m.turn(cfg.OpeningText)
	return err
}

func (m *clipMaker) SpeakText(line string, _ bool) error {
	m.turn(line)
	return nil
}

func (m *clipMaker) lines() []string {
	m.askedMu.Lock()
	defer m.askedMu.Unlock()
	return slices.Sorted(slices.Values(m.asked))
}

// clipRig is a store whose sessions are makers that say lines as say does.
type clipRig struct {
	*clipStore
	logs *syncBuffer
	say  func(line string, n int) []provider.Event
	// startErr is what opening a session fails with.
	startErr error
	starts   countedStarts

	mu     sync.Mutex
	makers []*clipMaker
}

// countedStarts counts the sessions put on the rate meter.
type countedStarts struct {
	mu      sync.Mutex
	awaited int
}

func (*countedStarts) SessionStarted() {}
func (c *countedStarts) AwaitStart(context.Context, time.Duration) (ratemeter.Start, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.awaited++
	return ratemeter.Start{}, nil
}

func newClipRig(t *testing.T, profile provider.Profile) *clipRig {
	r := &clipRig{logs: &syncBuffer{}}
	r.clipStore = newClipStore(OrchestratorConfig{Profile: profile, Logger: newLogger(r.logs), SessionStarts: &r.starts,
		Sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			maker := newClipMaker()
			maker.say = r.say
			r.makers = append(r.makers, maker)
			return maker, r.startErr
		}})
	t.Cleanup(r.stop)
	return r
}

// prepared is prepare, waited for; it returns what the sessions it opened were
// asked to say.
func (r *clipRig) prepared(spec *flow.Spec, lang string) (sessions [][]string) {
	r.mu.Lock()
	before := len(r.makers)
	r.mu.Unlock()
	r.prepare(spec, lang)
	r.wg.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, maker := range r.makers[before:] {
		sessions = append(sessions, maker.lines())
	}
	return sessions
}

const noLine = "We will not call you again."

func loadClipFlow(t *testing.T, edit ...string) *flow.Spec {
	t.Helper()
	spec, err := flow.Load([]byte(strings.NewReplacer(edit...).Replace(clipFlow)))
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

// One session makes the clips of all fixed closing lines, and nothing is made
// twice: not for more calls, two at once included, nor for the next revision,
// unless the line, the voice or the model is another.
func TestEachClosingLineIsMadeOnce(t *testing.T) {
	r := newClipRig(t, provider.QwenProfile())
	spec := loadClipFlow(t)
	var calls sync.WaitGroup
	for range 2 {
		calls.Go(func() { r.prepare(spec, "en") })
	}
	calls.Wait()
	r.wg.Wait()
	// Not the templated line, nor the one in mid-call.
	both := slices.Sorted(slices.Values([]string{cutLine, noLine}))
	if len(r.makers) != 1 || !slices.Equal(r.makers[0].lines(), both) {
		t.Fatalf("%d sessions, the first asked for %q; want one, asked for %q", len(r.makers), r.makers[0].lines(), both)
	}
	if clip := r.of(spec, "en", cutLine); clip == nil || clip.text != cutLine || len(clip.audio) != 2 {
		t.Errorf("clip = %+v, want the line's two chunks of audio", clip)
	}
	if !r.hasAny(spec, "en") {
		t.Error("the flow is said to have no clip")
	}
	for range 50 {
		if got := r.prepared(spec, "en"); got != nil {
			t.Fatalf("a later call had clips made again: %q", got)
		}
	}
	if len(r.clips) != 2 || len(r.making) != 0 {
		t.Errorf("the store holds %d lines and is making %d, want 2 and 0", len(r.clips), len(r.making))
	}

	const edited = "We will never call you again."
	if got := r.prepared(loadClipFlow(t, noLine, edited), "en"); len(got) != 1 || !slices.Equal(got[0], []string{edited}) {
		t.Errorf("a revision with one line edited had %q made, want that line alone", got)
	}
	other := loadClipFlow(t)
	other.Global.Voice = "another-voice"
	if got := r.prepared(other, "en"); len(got) != 1 || !slices.Equal(got[0], both) {
		t.Errorf("another voice had %q made, want both lines", got)
	}
	r.profile.Model = "another-model"
	if got := r.prepared(spec, "en"); len(got) != 1 || !slices.Equal(got[0], both) {
		t.Errorf("another model had %q made, want both lines", got)
	}
	if r.starts.awaited != 4 {
		t.Errorf("%d session starts were counted on the rate meter, want 4", r.starts.awaited)
	}
	for _, maker := range r.makers {
		if !maker.isClosed {
			t.Error("a session that made clips was left open")
		}
	}
}

func TestAnEngineWithoutTheTraitMakesNoClips(t *testing.T) {
	for _, profile := range []provider.Profile{provider.DoubaoProfile(), provider.OpenAIProfile(),
		provider.GrokProfile(), provider.GeminiProfile(), provider.GatewayProfile()} {
		r := newClipRig(t, profile)
		if got := r.prepared(loadClipFlow(t), "en"); got != nil {
			t.Errorf("%s was asked for %q", profile.Name, got)
		}
	}
}

// A turn that is not the line in full is no clip: the line is said once more,
// and after a second miss it stays with the model, with one warning.
func TestAClipMustBeTheLineInFull(t *testing.T) {
	const giveUp = "level=WARN msg=\"the provider did not say a closing line as written, twice"
	spec := loadClipFlow(t, noLine, cutLine)
	abandoned := turnSaying(cutLine, 10)
	abandoned[len(abandoned)-1].IsAbandoned = true
	failed := turnSaying(cutLine, 10)
	failed[len(failed)-1].IsIncomplete = true
	cut := turnSaying(cutLine, 10)
	cut[len(cut)-1] = provider.Event{Type: provider.EventTypeInterrupted}
	for name, miss := range map[string][]provider.Event{
		"other words":      turnSaying("Thank you for calling. Goodbye, Ann.", 10),
		"more words":       turnSaying("Sure. "+cutLine, 10),
		"no audio":         turnSaying(cutLine, 0),
		"cut short":        cut,
		"given up":         abandoned,
		"failed part-way":  failed,
		"longer than kept": append(turnSaying(cutLine, 0)[:2], provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, qwenFrameBytes*1251)}, provider.Event{Type: provider.EventTypeResponseDone}),
	} {
		for _, misses := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, %d times", name, misses), func(t *testing.T) {
				r := newClipRig(t, provider.QwenProfile())
				r.say = func(line string, n int) []provider.Event {
					if n <= misses {
						return miss
					}
					// Punctuation is the transcript's own.
					return turnSaying(strings.ToLower(strings.ReplaceAll(line, ".", "!")), 10)
				}
				got := r.prepared(spec, "en")
				if len(got) != 1 || len(got[0]) != 2 {
					t.Fatalf("asked for %q, want the line twice in one session", got)
				}
				if isMade := r.of(spec, "en", cutLine) != nil; isMade != (misses == 1) {
					t.Errorf("has a clip = %v after %d misses", isMade, misses)
				}
				if n := r.logs.count(giveUp); n != misses-1 {
					t.Errorf("%d warnings, want %d:\n%s", n, misses-1, r.logs.String())
				}
				if got := r.prepared(spec, "en"); got != nil {
					t.Errorf("a later call asked for %q again", got)
				}
			})
		}
	}
}

// A session that is refused or breaks leaves its lines to a later call, and
// keeps those it had made.
func TestARefusedOrBrokenSessionIsTriedAgainByALaterCall(t *testing.T) {
	const quota = "isQuota=true"
	t.Run("refused for its quota", func(t *testing.T) {
		r := newClipRig(t, provider.QwenProfile())
		r.startErr = fmt.Errorf("dial: %w", provider.ErrQuotaExceeded)
		spec := loadClipFlow(t)
		r.prepared(spec, "en")
		if r.hasAny(spec, "en") || r.logs.count(quota) != 1 {
			t.Errorf("has a clip = %v; log:\n%s", r.hasAny(spec, "en"), r.logs.String())
		}
		r.startErr = nil
		if got := r.prepared(spec, "en"); len(got) != 1 || len(got[0]) != 2 {
			t.Errorf("the next call had %q made, want both lines", got)
		}
	})
	t.Run("broken after its first line", func(t *testing.T) {
		r := newClipRig(t, provider.QwenProfile())
		isFirst := true
		r.say = func(line string, _ int) []provider.Event {
			if isFirst {
				isFirst = false
				return turnSaying(line, 10)
			}
			return []provider.Event{{Type: provider.EventTypeError, Err: errors.New("the line went dead"), IsFatal: true}}
		}
		spec := loadClipFlow(t)
		r.prepared(spec, "en")
		r.say = nil
		if got := r.prepared(spec, "en"); len(got) != 1 || len(got[0]) != 1 {
			t.Errorf("the next call had %q made, want the one line left", got)
		}
		if r.of(spec, "en", cutLine) == nil || r.of(spec, "en", noLine) == nil {
			t.Error("a line is without a clip")
		}
	})
}

// The calls come first in the provider's session window (#382): with no room
// left, or with a call waiting for some, no session is started, none is counted,
// and nothing stands in the calls' way. A later call has the clips made.
func TestMakingClipsTakesNoCallsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		meter := ratemeter.New(time.Now, ratemeter.Config{SessionPeriod: time.Minute, SessionLimit: 1})
		r := newClipRig(t, provider.QwenProfile())
		r.clipStore.starts = meter
		spec := loadClipFlow(t)
		meter.SessionStarted()
		began := time.Now()
		if got := r.prepared(spec, "en"); got != nil || time.Since(began) != 0 {
			t.Errorf("with a full window %q was asked for after %v; want nothing, at once", got, time.Since(began))
		}
		const bound = 2 * time.Hour
		waited := make(chan time.Duration, 1)
		meter.Pace(bound, func(s ratemeter.Start) { waited <- s.Waited })
		if got := r.prepared(spec, "en"); got != nil {
			t.Errorf("with a call waiting %q was asked for", got)
		}
		if reading := meter.Read(); reading.Starts != 1 || reading.StartsWaiting != 1 {
			t.Errorf("starts = %d, waiting = %d; want the calls' own, 1 and 1", reading.Starts, reading.StartsWaiting)
		}
		if got := <-waited; got != time.Minute {
			t.Errorf("the call waited %v, want the window's minute", got)
		}
		if n := r.logs.count("left to a later call"); n != 2 || r.logs.count("level=WARN") != 0 {
			t.Errorf("%d notes, want 2 and no warning:\n%s", n, r.logs.String())
		}
		time.Sleep(time.Minute)
		if got := r.prepared(spec, "en"); len(got) != 1 || len(got[0]) != 2 {
			t.Errorf("with room again %q was asked for, want both lines", got)
		}
		if got := meter.Read().Starts; got != 1 {
			t.Errorf("starts = %d, want the clips' session counted", got)
		}
	})
}

// A provider that goes quiet: stopping the server ends the session at once and
// leaves no goroutine, and without a stop the session ends by itself.
func TestAQuietProviderHoldsNothing(t *testing.T) {
	quiet := func(string, int) []provider.Event { return nil }
	t.Run("stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { // fails on a goroutine left behind
			r := newClipRig(t, provider.QwenProfile())
			r.say = quiet
			spec := loadClipFlow(t)
			r.prepare(spec, "en")
			synctest.Wait()
			began := time.Now()
			r.stop()
			if took := time.Since(began); took != 0 || len(r.makers) != 1 || !r.makers[0].isClosed {
				t.Errorf("stop took %v with %d sessions opened; want the one closed at once", took, len(r.makers))
			}
			if r.logs.count("level=WARN") != 0 {
				t.Errorf("a shutdown was reported as a failure:\n%s", r.logs.String())
			}
			if got := r.prepared(spec, "en"); got != nil {
				t.Errorf("a session was opened after the stop: %q", got)
			}
		})
	})
	t.Run("left alone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newClipRig(t, provider.QwenProfile())
			r.say = quiet
			spec := loadClipFlow(t)
			r.prepared(spec, "en")
			if !r.makers[0].isClosed {
				t.Error("the session was left open")
			}
			r.say = nil
			if got := r.prepared(spec, "en"); len(got) != 1 {
				t.Errorf("the next call had %q made, want both lines", got)
			}
		})
	})
}
