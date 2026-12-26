// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// A flow with an opening line and tools is set up without its tools (Start says
// why). The tools follow in one contextUpdate when the opening turn is over, on
// every path that can end it.

const openingLine = "Thanks for calling NovaNet."

// withheldSession starts a session with a line and the test config's tool. The
// setup and the opening are on the wire when it returns.
func withheldSession(t *testing.T, f *fakeLive, tune func(*Session)) *Session {
	t.Helper()
	session, _ := testSession(t, f)
	if tune != nil {
		tune(session)
	}
	cfg := testConfig()
	cfg.OpeningText = openingLine
	start(t, session, cfg)
	f.awaitFrames(2)
	return session
}

// contextFrame is what follows the opening: the flow's instructions and tools.
func contextFrame(t *testing.T, instructions string) []byte {
	t.Helper()
	frame, err := buildContextUpdate(instructions, testConfig().Tools)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestAnOpeningLineIsSetUpWithoutTools(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := withheldSession(t, f, nil)

	setup := f.frames()[0]
	if bytes.Contains(setup, []byte(`"tools"`)) || bytes.Contains(setup, []byte("lookup_order")) {
		t.Errorf("the setup declares tools: %s", setup)
	}
	if bytes.Contains(setup, []byte(testConfig().Instructions)) || !bytes.Contains(setup, []byte(openingInstructions("en"))) {
		t.Errorf("the setup does not carry the neutral instruction in place of the flow's: %s", setup)
	}
	// Nothing sends them while the opening is in progress.
	f.send(audioFrame(pcm(1, 480), "Thanks for calling"))
	expectEvents(t, session, started, audio, words)
	if got := f.barrier(t, session); len(got) != 2 {
		t.Errorf("the tools were sent mid-opening: %v", f.kinds())
	}
}

// With no line, or with no tools, nothing changes: the tools are in the setup,
// or there is none, and no frame is ever added.
func TestNoExtraFrameWithoutALineOrWithoutTools(t *testing.T) {
	t.Run("no line", func(t *testing.T) {
		f := newFakeLive(t, acceptSetup)
		session := startedSession(t, f)
		if !bytes.Contains(f.frames()[0], []byte("lookup_order")) {
			t.Errorf("the setup of a flow with no line lacks its tools: %s", f.frames()[0])
		}
		f.send(audioFrame(pcm(1, 480), "Hello."))
		f.send(turnCompleteFrame)
		expectEvents(t, session, started, audio, words, words, done)
		if got := f.barrier(t, session); len(got) != 2 {
			t.Errorf("an extra frame was sent: %v", f.kinds())
		}
	})
	t.Run("no tools", func(t *testing.T) {
		f := newFakeLive(t, acceptSetup)
		session, _ := testSession(t, f)
		cfg := testConfig()
		cfg.Tools = nil
		cfg.OpeningText = openingLine
		start(t, session, cfg)
		f.awaitFrames(2)
		f.send(audioFrame(pcm(1, 480), "Hello."))
		f.send(turnCompleteFrame)
		expectEvents(t, session, started, audio, words, words, done)
		if got := f.barrier(t, session); len(got) != 2 {
			t.Errorf("an extra frame was sent: %v", f.kinds())
		}
	})
}

// Every way the opening turn can end delivers the tools once, and only once,
// however many turns follow.
func TestTheContextFollowsTheOpeningOnEveryPath(t *testing.T) {
	paths := []struct {
		name  string
		tune  func(*Session)
		drive func(t *testing.T, f *fakeLive, session *Session)
	}{
		{"turnComplete", nil, func(t *testing.T, f *fakeLive, s *Session) {
			f.send(audioFrame(pcm(1, 480), "Thanks."))
			f.send(turnCompleteFrame)
			expectEvents(t, s, started, audio, words, words, done)
		}},
		{"generationComplete then turnComplete", func(s *Session) { s.endHold = 5 * time.Second },
			func(t *testing.T, f *fakeLive, s *Session) {
				f.send(audioFrame(pcm(1, 480), "Thanks."))
				f.send(generationCompleteFrame)
				f.send(turnCompleteFrame)
				expectEvents(t, s, started, audio, words, words, done)
			}},
		{"generationComplete and the hold elapses", func(s *Session) { s.endHold = 20 * time.Millisecond },
			func(t *testing.T, f *fakeLive, s *Session) {
				f.send(audioFrame(pcm(1, 480), "Thanks."))
				f.send(generationCompleteFrame)
				expectEvents(t, s, started, audio, words, words, done)
			}},
		{"cut by the service's interrupted", nil, func(t *testing.T, f *fakeLive, s *Session) {
			f.send(audioFrame(pcm(1, 480), "Thanks"))
			f.send(activityStartFrame)
			f.send(interruptedFrame)
			expectEvents(t, s, started, audio, words, speech, words, cut)
		}},
		{"the caller speaks before the opening produced anything", nil, func(t *testing.T, f *fakeLive, s *Session) {
			f.send(activityStartFrame)
			expectEvents(t, s, speech)
		}},
		{"the caller is transcribed before the opening produced anything", nil, func(t *testing.T, f *fakeLive, s *Session) {
			f.send(callerWordsFrame("hello?"))
			expectEvents(t, s, heard)
		}},
		{"fenced by a keypress", nil, func(t *testing.T, f *fakeLive, s *Session) {
			f.send(audioFrame(pcm(1, 480), "Thanks"))
			expectEvents(t, s, started, audio, words)
			if err := s.Interrupt(provider.InterruptReasonDTMF, 100); err != nil {
				t.Fatal(err)
			}
			f.send(turnCompleteFrame)
			expectEvents(t, s, words, cut)
		}},
		{"pre-empted by a line", nil, func(t *testing.T, f *fakeLive, s *Session) {
			f.send(audioFrame(pcm(1, 480), "Thanks"))
			expectEvents(t, s, started, audio, words)
			if err := s.SpeakText("Please hold.", false); err != nil {
				t.Fatal(err)
			}
			f.send(turnCompleteFrame)
			expectEvents(t, s, words, cut)
			f.awaitFrames(4)
		}},
		{"abandoned by the watchdog before any audio", func(s *Session) { s.firstAudioDeadline = 150 * time.Millisecond },
			func(t *testing.T, f *fakeLive, s *Session) {
				expectEvents(t, s, started, provider.EventTypeError, done)
			}},
		{"abandoned by the watchdog partway", func(s *Session) { s.deltaStallDeadline = 150 * time.Millisecond },
			func(t *testing.T, f *fakeLive, s *Session) {
				f.send(audioFrame(pcm(1, 480), "Thanks"))
				expectEvents(t, s, started, audio, words, words, provider.EventTypeError, done)
			}},
	}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session := withheldSession(t, f, path.tune)
			path.drive(t, f, session)
			// The tools are the first contextUpdate; a line a path asked for itself
			// may precede it.
			at := -1
			for deadline := time.Now().Add(5 * time.Second); at < 0 && time.Now().Before(deadline); {
				for i, kind := range f.kinds() {
					if kind == "contextUpdate" {
						at = i
						break
					}
				}
				if at < 0 {
					select {
					case <-f.arrived:
					case <-time.After(time.Second):
					}
				}
			}
			if at < 2 {
				t.Fatalf("no context update arrived after the opening: %v", f.kinds())
			}
			if got := f.frames()[at]; !bytes.Equal(got, contextFrame(t, testConfig().Instructions)) {
				t.Errorf("the context update is\n%s\nwant\n%s", got, contextFrame(t, testConfig().Instructions))
			}

			// A second turn and the caller speaking send nothing more.
			f.send(activityStartFrame)
			f.send(callerWordsFrame("what is my order?"))
			f.send(audioFrame(pcm(2, 480), "One moment."))
			f.send(turnCompleteFrame)
			got := f.barrier(t, session)
			tools := 0
			for _, frame := range got {
				if kindOf(frame) == "contextUpdate" {
					tools++
				}
			}
			if tools != 1 {
				t.Errorf("%d context updates were sent, want exactly one: %v", tools, f.kinds())
			}
		})
	}
}

// An instruction update while the opening is said (the flow moved phase) is
// held, not sent: the newest text replaces the withheld one and follows the
// opening with the tools; the update after the opening is an ordinary frame.
func TestAnInstructionUpdateDuringTheOpeningReplacesTheWithheldOnes(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := withheldSession(t, f, nil)

	for _, text := range []string{"Phase two.", "Phase three."} {
		if err := session.UpdateInstructions(text); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.barrier(t, session); len(got) != 2 {
		t.Fatalf("an instruction update went out during the opening: %v", f.kinds())
	}
	f.send(audioFrame(pcm(1, 480), "Thanks."))
	f.send(turnCompleteFrame)
	expectEvents(t, session, started, audio, words, words, done)
	got := f.awaitFrames(4)
	// frames: setup, opening, the barrier's marker, the context update.
	if want := contextFrame(t, "Phase three."); !bytes.Equal(got[3], want) {
		t.Errorf("the context update is\n%s\nwant\n%s", got[3], want)
	}
	// An update after the opening is an ordinary instruction frame.
	if err := session.UpdateInstructions("Phase four."); err != nil {
		t.Fatal(err)
	}
	want, _ := buildInstructionUpdate("Phase four.")
	if got := f.awaitFrames(5); !bytes.Equal(got[4], want) {
		t.Errorf("the update after the opening is %s", got[4])
	}
}

// A tool the model calls after the opening is a normal call: answered by its
// result, which goes out as before.
func TestAToolCallAfterTheOpeningWorks(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := withheldSession(t, f, nil)
	f.send(audioFrame(pcm(1, 480), "Thanks."))
	f.send(turnCompleteFrame)
	expectEvents(t, session, started, audio, words, words, done)
	f.awaitFrames(3)

	f.send(toolCallFrame("fc_1", "lookup_order", `{"order_id":"7"}`))
	call := awaitEvent(t, session, toolCall)
	if err := session.SendToolResult(call.ToolCallID, `{"ok":1}`); err != nil {
		t.Fatal(err)
	}
	if kinds := f.barrier(t, session); len(kinds) != 4 || kindOf(kinds[3]) != "toolResponse" {
		t.Errorf("the frames were %v", f.kinds())
	}
}

// openingEndings are the ways a turn that completes can end. The write of the
// context stands for the inside of that ending, since endTurn makes it ahead of
// the events.
var openingEndings = []struct {
	name   string
	hold   time.Duration
	frames []string
}{
	{"turnComplete alone", 5 * time.Second, []string{turnCompleteFrame}},
	{"generationComplete then turnComplete", 5 * time.Second,
		[]string{generationCompleteFrame, turnCompleteFrame}},
	{"generationComplete and the hold elapses", 20 * time.Millisecond, []string{generationCompleteFrame}},
}

// A line said inside the ending of a turn, before its events are out, has a turn
// of its own: it is not the tail of the turn that is ending.
func TestALineSaidInsideTheEndingHasItsOwnTurn(t *testing.T) {
	for _, ending := range openingEndings {
		t.Run(ending.name, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session := withheldSession(t, f, func(s *Session) {
				s.endHold = ending.hold
				s.contextWrite = func([]byte) error { return s.SpeakText("Please hold.", false) }
			})

			f.send(audioFrame(pcm(1, 480), "Thanks."))
			for _, frame := range ending.frames {
				f.send(frame)
			}
			expectEvents(t, session, started, audio, words, words, done)
			f.send(audioFrame(pcm(2, 480), "Please hold."))
			f.send(generationCompleteFrame)
			f.send(turnCompleteFrame)

			got := expectSequence(t, f, session, started, audio, words, words, done)
			if !got[0].IsSpokenLine {
				t.Error("the turn that says the line is not marked as one")
			}
		})
	}
}

// What is asked for inside the ending of a turn is watched like anything else:
// the end of that turn does not switch the watch off, and a model that never
// answers is given up on.
func TestWhatIsSaidInsideTheEndingAndNeverAnsweredIsGivenUp(t *testing.T) {
	asks := []struct {
		name   string
		say    func(s *Session) error
		isLine bool
	}{
		{"a line", func(s *Session) error { return s.SpeakText("Please hold.", false) }, true},
		{"a cue", func(s *Session) error { return s.SendUserText("The caller pressed 2.") }, false},
	}
	for _, ask := range asks {
		for _, ending := range openingEndings {
			t.Run(ask.name+", "+ending.name, func(t *testing.T) {
				f := newFakeLive(t, acceptSetup)
				session := withheldSession(t, f, func(s *Session) {
					s.endHold = ending.hold
					s.firstAudioDeadline = 500 * time.Millisecond
					s.contextWrite = func([]byte) error { return ask.say(s) }
				})

				f.send(audioFrame(pcm(1, 480), "Thanks."))
				for _, frame := range ending.frames {
					f.send(frame)
				}
				expectEvents(t, session, started, audio, words, words, done)

				got := expectEvents(t, session, started, provider.EventTypeError, done)
				if got[0].IsSpokenLine != ask.isLine {
					t.Errorf("the turn is marked as a spoken line: %v, want %v", got[0].IsSpokenLine, ask.isLine)
				}
				if got[1].IsFatal || !got[2].IsAbandoned {
					t.Errorf("the owed turn ended as %+v after %+v", got[2], got[1])
				}
			})
		}
	}
}

// Control of the test above: the same line, answered in time, is not given up.
func TestALineSaidInsideTheEndingAndAnsweredIsNotGivenUp(t *testing.T) {
	for _, ending := range openingEndings {
		t.Run(ending.name, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session := withheldSession(t, f, func(s *Session) {
				s.endHold = ending.hold
				s.firstAudioDeadline = 500 * time.Millisecond
				s.contextWrite = func([]byte) error { return s.SpeakText("Please hold.", false) }
			})

			f.send(audioFrame(pcm(1, 480), "Thanks."))
			for _, frame := range ending.frames {
				f.send(frame)
			}
			expectEvents(t, session, started, audio, words, words, done)
			f.send(audioFrame(pcm(2, 480), "Please hold."))
			f.send(generationCompleteFrame)
			f.send(turnCompleteFrame)
			expectEvents(t, session, started, audio, words, words, done)

			time.Sleep(2 * session.firstAudioDeadline)
			expectSequence(t, f, session)
		})
	}
}

// If the tools cannot be written, the call is failed loudly, never left without
// them.
func TestAFailedContextWriteFailsTheSession(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := withheldSession(t, f, func(s *Session) {
		s.contextWrite = func([]byte) error { return errors.New("write failed") }
	})

	f.send(audioFrame(pcm(1, 480), "Thanks."))
	f.send(turnCompleteFrame)
	// The failure is reported before the end of the opening that triggered it.
	events := expectEvents(t, session, started, audio, words, provider.EventTypeError, words, done)
	if !events[3].IsFatal {
		t.Errorf("a failed tools write was not fatal: %+v", events[3])
	}
	if got := f.barrier(t, session); len(got) != 2 {
		t.Errorf("frames were sent after the failed write: %v", f.kinds())
	}
}

// Closing with the tools withheld sends nothing, and a release that follows the
// close is silent: no frame, no error, nothing left running.
func TestCloseWithTheToolsWithheldSendsNothing(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session := withheldSession(t, f, nil)

	if err := session.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	session.loopMu.Lock()
	session.releaseContext("after close")
	session.loopMu.Unlock()
	for _, event := range drainEvents(t, session) {
		if event.Type == provider.EventTypeError {
			t.Errorf("an error after Close: %+v", event)
		}
	}
	if kinds := f.kinds(); len(kinds) != 2 {
		t.Errorf("the frames were %v, want the setup and the opening only", kinds)
	}
}
