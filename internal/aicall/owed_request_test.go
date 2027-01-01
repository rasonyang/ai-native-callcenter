// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// Issue #1248: a do-not-call request whose write fails is owed. The model and the
// customer are answered as if it were stored, and the platform writes it again
// until it is stored or the call is over. The clocks are synctest's: the waits
// are the real ones and take no time, and a goroutine left behind fails the test.

const (
	owedLog          = "do-not-call request not stored yet"
	storedLaterLog   = "do-not-call request recorded after a write that failed"
	givenUpLog       = "do-not-call request not stored: the call is over"
	requestNotes     = "Asked not to be called."
	doNotCallAgainEN = "Don't call me again."
)

// requestWords are the customer's words, by language.
var requestWords = map[string]struct{ refuse, accept, stop string }{
	"en": {"I don't need it.", "Yes, please send me the offer.", doNotCallAgainEN},
	"zh": {"我不需要。", "好的，请把优惠发给我。", "以后别再给我打电话了。"},
}

// faults fails or hangs the tries to store a do-not-call request as given, in
// order, then stores it; the last one goes on for ever with isForGood. Other
// leads are stored.
func faults(isForGood bool, on ...leadFault) func(int, string) leadFault {
	n := 0
	return func(_ int, intent string) leadFault {
		if intent != flow.LeadDoNotCall {
			return leadStored
		}
		n++
		switch {
		case n <= len(on):
			return on[n-1]
		case isForGood:
			return on[len(on)-1]
		}
		return leadStored
	}
}

// triedAt is when each try to store intent was made, after the first.
func (l *guardLeads) triedAt(intent string) (after []time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var first time.Time
	for _, try := range l.tries {
		if try.intent != intent {
			continue
		}
		if first.IsZero() {
			first = try.at
		}
		after = append(after, try.at.Sub(first))
	}
	return after
}

// slack is what a slow machine may add to a time of these tests; the times they
// tell apart are a second or more from each other.
const slack = 500 * time.Millisecond

// isAt reports whether each time got is the one wanted, give or take slack.
func isAt(got, want []time.Duration) bool {
	return slices.EqualFunc(got, want, func(g, w time.Duration) bool { return (g - w).Abs() <= slack })
}

// answers is one utterance of the customer's and the response to it, which
// calls tool; it returns the n-th tool answer.
func (r *leadRig) answers(t *testing.T, n int, words, tool, args string) string {
	t.Helper()
	item := fmt.Sprintf("u%d", n)
	r.callerSpoke(item)
	r.final(item, words)
	r.started()
	r.call(fmt.Sprintf("fc_%d", n), tool, args)
	r.ended()
	return r.slowResult(t, n)
}

// hangUp is the customer leaving, and the end of the call as runCall makes it.
func (r *leadRig) hangUp(t *testing.T) store.CDR {
	t.Helper()
	r.cancelDrive()
	r.leg.Stop()
	<-r.done
	return r.awaitEnd(t)
}

// logLines are the call's log lines that contain part.
func (r *leadRig) logLines(part string) (lines []string) {
	for _, line := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(line, part) {
			lines = append(lines, line)
		}
	}
	return lines
}

// assertOwedLogs checks what an operator reads: one WARN when the request became
// owed, then either one INFO when it was stored or one ERROR when it was given
// up, never the notes, and no word of it having been recorded before it was.
// That each has the call id is seen where runCall makes the logger
// (TestTheLastTryComesBeforeTheCallsRecord).
func (r *leadRig) assertOwedLogs(t *testing.T, isStored bool) {
	t.Helper()
	log := r.logs.String()
	want := map[string][]string{"WARN": {owedLog}, "INFO": {storedLaterLog}}
	if !isStored {
		want = map[string][]string{"WARN": {owedLog}, "ERROR": {givenUpLog}}
	}
	for _, level := range []string{"WARN", "ERROR"} {
		lines := r.logLines("level=" + level)
		if len(lines) != len(want[level]) {
			t.Errorf("%d lines at %s, want %d:\n%s", len(lines), level, len(want[level]), strings.Join(lines, "\n"))
		}
	}
	for level, parts := range want {
		lines := r.logLines(parts[0])
		if len(lines) != 1 || !strings.Contains(lines[0], "level="+level) {
			t.Errorf("lines with %q = %q, want one at %s", parts[0], lines, level)
		}
	}
	if strings.Contains(log, requestNotes) {
		t.Error("the log carries the notes")
	}
	before, _, _ := strings.Cut(log, storedLaterLog)
	for _, line := range strings.Split(before, "\n") {
		if strings.Contains(line, "recorded") && (strings.Contains(line, "intent=DO_NOT_CALL") || strings.Contains(line, "do-not-call")) {
			t.Errorf("the log says recorded before it was: %s", line)
		}
	}
}

// The ways a request comes in, each from a call that is still talking and may
// have recorded prior before.
var requestWays = map[string]func(t *testing.T, r *leadRig, lang, prior string) (answer string){
	"a slot tool while the call is closing": func(t *testing.T, r *leadRig, lang, prior string) string {
		closes := requestWords[lang].refuse
		if prior == "HIGH" {
			closes = requestWords[lang].accept
		}
		r.answers(t, 1, closes, "classify", `{"value":"decline"}`)
		r.started()
		r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
		return r.answers(t, 2, requestWords[lang].stop, "classify", `{"value":"stop"}`)
	},
	"a phase that declares it": func(t *testing.T, r *leadRig, lang, prior string) string {
		return r.answers(t, r.recordsPrior(t, lang, prior), requestWords[lang].stop, "classify", `{"value":"stop"}`)
	},
	"record_lead": func(t *testing.T, r *leadRig, lang, prior string) string {
		route := closingRequestRoutes["record_lead"]
		return r.answers(t, r.recordsPrior(t, lang, prior), requestWords[lang].stop, route[0], route[1])
	},
}

// recordsPrior records prior through record_lead and returns the number of the
// next answer.
func (r *leadRig) recordsPrior(t *testing.T, lang, prior string) int {
	t.Helper()
	if prior == "" {
		return 1
	}
	if out := r.answers(t, 1, requestWords[lang].accept, flow.ToolRecordLead, `{"intent":"`+prior+`"}`); out != `{"ok":"1"}` {
		t.Fatalf("record_lead %s = %s", prior, out)
	}
	return 2
}

// closingWith is tailFlow with lead declared by the phase a refusal closes in,
// or with none.
func closingWith(t *testing.T, lead string) string {
	t.Helper()
	if lead == "" {
		return tailFlow(t, false)
	}
	return strings.Replace(tailFlow(t, true), `{"intent": "NONE"}`, `{"intent": "`+lead+`"}`, 1)
}

func TestADoNotCallRequestIsWrittenUntilItIsStored(t *testing.T) {
	sec := func(s ...int) (d []time.Duration) {
		for _, n := range s {
			d = append(d, time.Duration(n)*time.Second)
		}
		return d
	}
	// The call goes on for 4.5 s after the answer; then the customer hangs up.
	const goesOn = 4500 * time.Millisecond
	for _, store := range []struct {
		name      string
		on        []leadFault
		isForGood bool
		tries     []time.Duration
	}{
		{"fails once", []leadFault{leadFails}, false, sec(0, 1)},
		{"fails three times", []leadFault{leadFails, leadFails, leadFails}, false, sec(0, 1, 2, 3)},
		{"hangs", []leadFault{leadHangs}, false, sec(0, 3)},
		{"fails for good", []leadFault{leadFails}, true, append(sec(0, 1, 2, 3, 4), goesOn)},
		// The third try is cut off by the hangup.
		{"hangs for good", []leadFault{leadHangs}, true, append(sec(0, 3, 6), requestTryTimeout+goesOn)},
	} {
		for way, asks := range requestWays {
			for _, lang := range []string{"zh", "en"} {
				for _, prior := range []string{"HIGH", "LOW", ""} {
					t.Run(store.name+"/"+way+"/"+lang+"/after "+cmp.Or(prior, "no lead"), func(t *testing.T) {
						t.Parallel()
						synctest.Test(t, func(t *testing.T) {
							r := newLeadRig(t, leadRigOptions{flow: closingWith(t, prior), lang: lang,
								fault: faults(store.isForGood, store.on...)})
							r.actions.mu.Lock()
							r.actions.graceCap = time.Minute
							r.actions.mu.Unlock()

							out := asks(t, r, lang, prior)
							if !flow.IsToolOutputOK(out) || strings.Contains(out, "error") ||
								(way != "a phase that declares it" && out != `{"ok":"1"}`) {
								t.Errorf("the model was answered %s, want what a stored request is answered", out)
							}
							time.Sleep(goesOn)
							over := time.Now()
							cdr := r.hangUp(t)
							if took := time.Since(over); took > leadLastWriteTimeout+slack {
								t.Errorf("the last try held the call's end up for %v", took)
							}

							if got := r.leads.triedAt("DO_NOT_CALL"); !isAt(got, store.tries) {
								t.Errorf("tries after %v, want %v", got, store.tries)
							}
							var want []string
							if prior != "" {
								want = append(want, prior)
							}
							if !store.isForGood {
								want = append(want, "DO_NOT_CALL")
							}
							if got := r.leads.intents(); !slices.Equal(got, want) {
								t.Errorf("leads stored = %v, want %v", got, want)
							}
							r.assertOwedLogs(t, !store.isForGood)
							if late := cdr.EndedAt.Sub(over); late > slack {
								t.Errorf("the call's record ends %v after the call did", late)
							}
						})
					})
				}
			}
		}
	}
}

// heard is everything of a call the customer or the provider can tell apart.
type heard struct {
	frames  [][]byte
	calls   []string
	results []toolResult
	lines   []string
	cues    []string
	cause   string
	ops     []string
	took    time.Duration
}

// A call whose request is owed goes as one whose request is stored at once:
// the same audio, the same requests to the provider, the same ending.
func TestTheConversationIsTheSameWhenTheRequestIsOwed(t *testing.T) {
	scenes := map[string]func(t *testing.T, opts leadRigOptions, tool, args string) *tailCall{
		"early in the closing line": func(t *testing.T, opts leadRigOptions, tool, args string) *tailCall {
			c := closingTailOn(t, opts, 300, 250)
			c.speechStarted("u2")
			c.cut.await(t, "the interruption to be counted", func() bool { return c.cut.interruptions() == 1 })
			c.asksNotToBeCalled(t, tool, args)
			c.answersTheRequest(t)
			return c
		},
		"in its last 1.5 s": func(t *testing.T, opts leadRigOptions, tool, args string) *tailCall {
			c := closingTailOn(t, opts, 125, 25)
			c.cutsIn(t)
			c.asksNotToBeCalled(t, tool, args)
			c.answersTheRequest(t)
			return c
		},
		"after a phase move": func(t *testing.T, opts leadRigOptions, tool, args string) *tailCall {
			const ownLine = "We will not call you again."
			opts.flow, opts.lang = closingRequestFlow, "en"
			r := newLeadRig(t, opts)
			r.leg.manual()
			c := &tailCall{leadRig: r, frameBytes: qwenFrameBytes}
			if out := r.answers(t, 1, doNotCallAgainEN, "classify", `{"value":"stop"}`); !strings.Contains(out, ownLine) {
				t.Errorf("tool result = %s, want the closing line in it", out)
			}
			c.started()
			c.audio(answerFrames)
			c.saysWords(ownLine)
			c.ended()
			waitLong(t, "the line to be queued", func() bool { return c.leg.Pending() == answerFrames })
			waitLong(t, "the line to finish generating", r.actions.isLineSpokenForTest)
			c.leg.play(answerFrames)
			return c
		},
	}
	stores := map[string]func() func(int, string) leadFault{
		"fails once":     func() func(int, string) leadFault { return faults(false, leadFails) },
		"fails for good": func() func(int, string) leadFault { return faults(true, leadFails) },
		"hangs":          func() func(int, string) leadFault { return faults(false, leadHangs) },
	}
	run := func(t *testing.T, scene func(*testing.T, leadRigOptions, string, string) *tailCall, route [2]string, name string) (h heard) {
		synctest.Test(t, func(t *testing.T) {
			var opts leadRigOptions
			if fault := stores[name]; fault != nil {
				opts.fault = fault()
			}
			from := time.Now()
			c := scene(t, opts, route[0], route[1])
			waitLong(t, "the call to end", c.isFinished)
			<-c.done
			h.took = time.Since(from)
			cdr := c.awaitEnd(t)
			c.model.mu.Lock()
			h.calls = slices.Clone(c.model.calls)
			c.model.mu.Unlock()
			h.frames, h.results = c.leg.sentFrames(), c.model.recordedToolResults()
			h.lines, h.cues = c.model.spokenLines(), c.model.recordedUserText()
			h.cause, h.ops = cdr.HangupCause, c.sw.recorded()
			wantStored := name != "fails for good"
			if got := c.leads.intents(); slices.Contains(got, "DO_NOT_CALL") != wantStored {
				t.Errorf("leads stored = %v, want the request among them: %v", got, wantStored)
			}
		})
		return h
	}
	for at, scene := range scenes {
		for tool, route := range closingRequestRoutes {
			if at == "after a phase move" && tool == "record_lead" {
				continue
			}
			t.Run(at+"/"+tool, func(t *testing.T) {
				want := run(t, scene, route, "stores at once")
				if len(want.frames) == 0 || want.cause != "NORMAL_CLEARING" {
					t.Fatalf("the call to compare with heard %d frames and ended on %q", len(want.frames), want.cause)
				}
				for name := range stores {
					got := run(t, scene, route, name)
					if name == "hangs" {
						// The model waits for the first try's limit, and for nothing else.
						if late := got.took - want.took; !isAt([]time.Duration{late}, []time.Duration{requestTryTimeout}) {
							t.Errorf("%s: the call took %v longer, want the try's limit", name, late)
						}
						got.took = want.took
					}
					if late := (got.took - want.took).Abs(); late > slack {
						t.Errorf("%s: the call took %v longer", name, late)
					}
					got.took = want.took
					if !reflect.DeepEqual(got, want) {
						t.Errorf("%s: the call differs:\n got %d frames, %v %v %q %q %s %q\nwant %d frames, %v %v %q %q %s %q", name,
							len(got.frames), got.calls, got.results, got.lines, got.cues, got.cause, got.ops,
							len(want.frames), want.calls, want.results, want.lines, want.cues, want.cause, want.ops)
					}
				}
			})
		}
	}
}

// talking is a campaign call that talks, whose store treats a do-not-call
// request as fault says.
func talking(t *testing.T, fault func(int, string) leadFault) *leadRig {
	t.Helper()
	r := newLeadRig(t, leadRigOptions{flow: closingRequestFlow, lang: "en", fault: fault})
	r.actions.mu.Lock()
	r.actions.graceCap = time.Minute
	r.actions.mu.Unlock()
	return r
}

// A later lead and an owed request, in every order.
func TestALaterLeadAndAnOwedRequest(t *testing.T) {
	record := closingRequestRoutes["record_lead"]
	high := [2]string{flow.ToolRecordLead, `{"intent":"HIGH","notes":"Wants it."}`}
	words := requestWords["en"]
	all := func(intents map[string]leadFault) func(int, string) leadFault {
		return func(_ int, intent string) leadFault { return intents[intent] }
	}
	for name, tc := range map[string]struct {
		fault func(int, string) leadFault
		run   func(t *testing.T, r *leadRig)
		tries []string
		want  []string
	}{
		"the request is repeated while the call is closing": {faults(false, leadFails),
			func(t *testing.T, r *leadRig) {
				r.answers(t, 1, words.stop, "classify", `{"value":"stop"}`)
				r.answers(t, 2, words.stop, "classify", `{"value":"stop"}`)
				r.answers(t, 3, words.stop, record[0], record[1])
			}, []string{"DO_NOT_CALL", "DO_NOT_CALL"}, []string{"DO_NOT_CALL"}},
		"the request is repeated before the closing": {faults(false, leadFails),
			func(t *testing.T, r *leadRig) {
				r.answers(t, 1, words.stop, record[0], record[1])
				r.answers(t, 2, words.stop, record[0], record[1])
			}, []string{"DO_NOT_CALL", "DO_NOT_CALL"}, []string{"DO_NOT_CALL"}},
		"the request is repeated and fails again": {faults(false, leadFails, leadFails),
			func(t *testing.T, r *leadRig) {
				r.answers(t, 1, words.stop, record[0], record[1])
				if out := r.answers(t, 2, words.stop, record[0], record[1]); out != `{"ok":"1"}` {
					t.Errorf("the repeated request was answered %s", out)
				}
				if n := len(r.logLines(owedLog)); n != 1 {
					t.Errorf("%d lines say the request is owed, want one", n)
				}
			}, []string{"DO_NOT_CALL", "DO_NOT_CALL", "DO_NOT_CALL"}, []string{"DO_NOT_CALL"}},
		"a later HIGH is stored": {faults(false, leadFails),
			func(t *testing.T, r *leadRig) {
				r.answers(t, 1, words.stop, record[0], record[1])
				r.answers(t, 2, words.accept, high[0], high[1])
			}, []string{"DO_NOT_CALL", "HIGH"}, []string{"HIGH"}},
		"a later HIGH fails too": {func(n int, _ string) leadFault {
			if n <= 2 {
				return leadFails
			}
			return leadStored
		}, func(t *testing.T, r *leadRig) {
			r.answers(t, 1, words.stop, record[0], record[1])
			if out := r.answers(t, 2, words.accept, high[0], high[1]); flow.IsToolOutputOK(out) {
				t.Errorf("a HIGH that was not stored was answered %s", out)
			}
		}, []string{"DO_NOT_CALL", "HIGH", "DO_NOT_CALL"}, []string{"DO_NOT_CALL"}},
		"a closing phase with NONE after it": {faults(false, leadFails),
			func(t *testing.T, r *leadRig) {
				r.answers(t, 1, words.stop, record[0], record[1])
				r.answers(t, 2, words.refuse, "classify", `{"value":"decline"}`)
			}, []string{"DO_NOT_CALL", "DO_NOT_CALL"}, []string{"DO_NOT_CALL"}},
		// The retry that is on its way is cut off and not waited for, and
		// nothing of the older request is written after the HIGH.
		"a later HIGH crosses a retry that hangs": {faults(false, leadFails, leadHangs),
			func(t *testing.T, r *leadRig) {
				r.answers(t, 1, words.stop, record[0], record[1])
				time.Sleep(requestRetryWait + 500*time.Millisecond)
				from := time.Now()
				if r.actions.canHearOut() || time.Since(from) != 0 {
					t.Errorf("a cut waited %v for the retry, or found no request", time.Since(from))
				}
				r.answers(t, 2, words.accept, high[0], high[1])
				if took := time.Since(from); took > slack {
					t.Errorf("the HIGH waited %v for the retry", took)
				}
			}, []string{"DO_NOT_CALL", "DO_NOT_CALL", "HIGH"}, []string{"HIGH"}},
		"a later HIGH after a retry has stored it": {faults(false, leadFails),
			func(t *testing.T, r *leadRig) {
				r.answers(t, 1, words.stop, record[0], record[1])
				time.Sleep(requestRetryWait + 500*time.Millisecond)
				r.answers(t, 2, words.accept, high[0], high[1])
			}, []string{"DO_NOT_CALL", "DO_NOT_CALL", "HIGH"}, []string{"DO_NOT_CALL", "HIGH"}},
		// Not accepted is final.
		"the attempt takes no lead at the first try": {all(map[string]leadFault{"DO_NOT_CALL": leadRejected}),
			func(t *testing.T, r *leadRig) {
				if out := r.answers(t, 1, words.stop, record[0], record[1]); flow.IsToolOutputOK(out) {
					t.Errorf("a request that is not taken was answered %s", out)
				}
			}, []string{"DO_NOT_CALL"}, nil},
		"the attempt takes no lead at a retry": {faults(false, leadFails, leadRejected),
			func(t *testing.T, r *leadRig) { r.answers(t, 1, words.stop, record[0], record[1]) },
			[]string{"DO_NOT_CALL", "DO_NOT_CALL"}, nil},
		"the attempt takes no lead at a repeated request": {faults(false, leadFails, leadRejected),
			func(t *testing.T, r *leadRig) {
				r.answers(t, 1, words.stop, record[0], record[1])
				r.answers(t, 2, words.stop, record[0], record[1])
			}, []string{"DO_NOT_CALL", "DO_NOT_CALL"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r := talking(t, tc.fault)
				tc.run(t, r)
				time.Sleep(5 * time.Second)
				r.hangUp(t)
				r.leads.mu.Lock()
				var tried []string
				for _, try := range r.leads.tries {
					tried = append(tried, try.intent)
				}
				r.leads.mu.Unlock()
				if !slices.Equal(tried, tc.tries) {
					t.Errorf("tries = %v, want %v", tried, tc.tries)
				}
				if got := r.leads.intents(); !slices.Equal(got, tc.want) {
					t.Errorf("leads stored = %v, want %v", got, tc.want)
				}
				wantErrors := 0
				if strings.Contains(name, "takes no lead") {
					wantErrors = 1
				}
				requestErrors := slices.DeleteFunc(r.logLines("level=ERROR"), func(l string) bool {
					return !strings.Contains(l, requestRejectedLog)
				})
				if len(requestErrors) != wantErrors {
					t.Errorf("%d errors for the request, want %d:\n%s", len(requestErrors), wantErrors, r.logs.String())
				}
			})
		})
	}
}

// A call assistant is recognised while a request is owed: its HIGH is withdrawn
// and the request is still written, or stays if a retry has stored it already.
func TestAWithdrawalLeavesTheOwedRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		on   []leadFault
		want []string
	}{
		"a retry is under way":       {[]leadFault{leadFails, leadHangs}, []string{"HIGH", "NONE", "DO_NOT_CALL"}},
		"a retry has just stored it": {[]leadFault{leadFails}, []string{"HIGH", "DO_NOT_CALL"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := talking(t, faults(false, tc.on...))
				r.answers(t, r.recordsPrior(t, "en", "HIGH"), doNotCallAgainEN, flow.ToolRecordLead, `{"intent":"DO_NOT_CALL"}`)
				time.Sleep(requestRetryWait + 500*time.Millisecond)
				r.actions.withdrawInterest(t.Context())
				time.Sleep(5 * time.Second)
				if got := r.leads.intents(); !slices.Equal(got, tc.want) {
					t.Errorf("leads stored during the call = %v, want %v", got, tc.want)
				}
				r.hangUp(t)
				if got := r.leads.intents(); !slices.Equal(got, tc.want) {
					t.Errorf("leads stored = %v, want %v", got, tc.want)
				}
			})
		})
	}
}

// The customer hangs up during the first try, which that cuts off: the last try
// is still made.
func TestAHangupDuringTheFirstTryIsNotTheEndOfTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := talking(t, faults(false, leadHangs))
		r.callerSpoke("u1")
		r.final("u1", doNotCallAgainEN)
		r.started()
		route := closingRequestRoutes["record_lead"]
		r.call("fc_1", route[0], route[1])
		r.ended()
		time.Sleep(time.Second)
		r.hangUp(t)
		if got := r.leads.triedAt("DO_NOT_CALL"); !isAt(got, []time.Duration{0, time.Second}) {
			t.Errorf("tries after %v, want one at the hangup", got)
		}
		if got := r.leads.intents(); !slices.Equal(got, []string{"DO_NOT_CALL"}) {
			t.Errorf("leads stored = %v, want the request", got)
		}
		r.assertOwedLogs(t, true)
	})
}

// journal is the order in which a call's last lead and its record are written.
type journal struct {
	isAway bool
	*fakeLedger
	mu     sync.Mutex
	writes []string
}

func (j *journal) add(what string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.writes = append(j.writes, what)
}

func (j *journal) all() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.writes)
}

func (j *journal) InsertCDR(ctx context.Context, cdr store.CDR) error {
	j.add("CDR")
	return j.fakeLedger.InsertCDR(ctx, cdr)
}

// SetLead fails every do-not-call request but the last try, which is the one
// with more time than a try during the call has, and that one too when isAway.
func (j *journal) SetLead(ctx context.Context, _ uuid.UUID, intent campaign.LeadIntent, _ string) (bool, error) {
	due, _ := ctx.Deadline()
	isLast := ctx.Err() == nil && time.Until(due) > requestTryTimeout
	if intent == campaign.LeadDoNotCall && (!isLast || j.isAway) {
		return false, context.DeadlineExceeded
	}
	j.add(string(intent))
	return true, nil
}

// However the call ends, the last try comes before its record, and nothing
// after it: a real UAS and runCall.
func TestTheLastTryComesBeforeTheCallsRecord(t *testing.T) {
	spec, err := flow.Load([]byte(closingRequestFlow))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		limit  time.Duration
		isAway bool
		end    func(c *bookedCall)
	}{
		"the store never recovers": {0, true, func(c *bookedCall) {
			c.request(1, flow.ToolRecordLead, `{"intent":"DO_NOT_CALL"}`)
			c.peer.bye()
		}},
		"the customer hangs up": {0, false, func(c *bookedCall) {
			c.request(1, flow.ToolRecordLead, `{"intent":"DO_NOT_CALL"}`)
			c.peer.bye()
		}},
		"the closing line ends": {0, false, func(c *bookedCall) {
			c.request(1, "classify", `{"value":"stop"}`)
			c.says("We will not call you again.")
		}},
		"the time limit": {time.Second, false, func(c *bookedCall) {
			c.request(1, flow.ToolRecordLead, `{"intent":"DO_NOT_CALL"}`)
			c.says(requestAnswer)
			waitLong(c.t, "the closing line to be asked for", func() bool { return len(c.model.spokenLines()) == 1 })
			c.says(cutLine)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j := &journal{fakeLedger: newFakeLedger(), isAway: tc.isAway}
			flowID := uuid.Must(uuid.NewV7())
			c := newBookedCall(t, OrchestratorConfig{
				Catalog: &fakeCatalog{dids: []catalog.DID{{ID: uuid.Must(uuid.NewV7()), Number: "95001",
					Language: "en", FlowID: &flowID, IsEnabled: true}}},
				Flows: claimsFlows{spec}, Ledger: j, Leads: j, MaxCallDuration: tc.limit,
			}, uuid.Must(uuid.NewV7()), "95001", "+8613800138000")
			tc.end(c)
			waitLong(t, "the call's record", func() bool { return len(j.rows()) == 1 })
			want, settledLog := []string{"DO_NOT_CALL", "CDR"}, storedLaterLog
			if tc.isAway {
				want, settledLog = []string{"CDR"}, givenUpLog
			}
			if got := j.all(); !slices.Equal(got, want) {
				t.Errorf("written: %v, want %v", got, want)
			}
			time.Sleep(requestRetryWait + 200*time.Millisecond)
			if got := len(j.all()); got != len(want) {
				t.Errorf("%d writes, want none after the record", got)
			}
			for _, part := range []string{owedLog, settledLog} {
				if n := c.logs.count(part); n != 1 {
					t.Errorf("%d lines with %q, want one:\n%s", n, part, c.logs.String())
				}
			}
			assertEveryDialogLineCarries(t, parseLogLines(t, c.logs), "sip-"+c.id.String(), c.id)
		})
	}
}

// bookedCall is a campaign call on a real UAS, run by runCall, with a model the
// test speaks for.
type bookedCall struct {
	t     *testing.T
	id    uuid.UUID
	model *fakeModel
	peer  *invitePeer
	logs  *syncBuffer
}

func newBookedCall(t *testing.T, cfg OrchestratorConfig, callID uuid.UUID, did, to string) *bookedCall {
	t.Helper()
	c := &bookedCall{t: t, id: callID, model: newFakeModel(), logs: &syncBuffer{}}
	uasCfg := voice.DefaultConfig()
	uasCfg.SIPHost, uasCfg.SIPPort = "127.0.0.1", 0
	cfg.UAS, cfg.Switch, cfg.Profile = uasCfg, &fakeSwitch{}, provider.QwenProfile()
	var isCallStarted atomic.Bool
	cfg.Sessions = func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
		if isCallStarted.Swap(true) {
			return newFakeModel(), nil // the session that makes the closing line's clip (#382)
		}
		return c.model, nil
	}
	cfg.Logger = slog.New(newJSONHandler(c.logs))
	o, err := NewOrchestrator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Stop)
	c.peer = sendInviteWith(t, o.uas.LocalPort(), "sip-"+callID.String(),
		"X-Aicc-Did: "+did+"\r\nX-Aicc-Ani: "+to+"\r\nX-Aicc-Language: en\r\nX-Aicc-Channel-Id: chan-1\r\nX-AICC-Call-ID: "+callID.String()+
			"\r\nX-Aicc-Call-Type: OUTBOUND\r\nX-Aicc-Placed-To-Customer: true\r\nX-Aicc-Campaign-Id: c-1\r\nX-Aicc-Attempt-Id: a-1\r\n")
	awaitLogLine(t, c.logs, "ai conversation started")
	// The customer's line, silent: nothing plays before its first packet, and a
	// leg with none is dead.
	stopped := make(chan struct{})
	t.Cleanup(func() { <-stopped }) // before the socket closes
	go func() {
		defer close(stopped)
		for seq := 1; t.Context().Err() == nil; seq++ {
			c.peer.speak(t, seq, 0xff)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	return c
}

// request is the customer's utterance and the response that calls tool, the
// n-th tool call of the call; it is answered ok.
func (c *bookedCall) request(n int, tool, args string) {
	c.t.Helper()
	words := doNotCallAgainEN
	if strings.Contains(args, "HIGH") {
		words = requestWords["en"].accept
	}
	item := fmt.Sprintf("u%d", n)
	for _, e := range []provider.Event{
		{Type: provider.EventTypeSpeechStarted, ItemID: item},
		{Type: provider.EventTypeSpeechStopped, ItemID: item},
		{Type: provider.EventTypeInputTranscript, ItemID: item, Text: words, IsFinal: true},
		{Type: provider.EventTypeResponseStarted},
		{Type: provider.EventTypeToolCall, ToolCallID: fmt.Sprintf("fc_%d", n), ToolName: tool, ToolArgs: args},
		{Type: provider.EventTypeResponseDone},
	} {
		c.model.events <- e
	}
	waitLong(c.t, "the tool call to be answered", func() bool { return len(c.model.recordedToolResults()) >= n })
	if out := c.model.recordedToolResults()[n-1].output; !flow.IsToolOutputOK(out) {
		c.t.Errorf("%s was answered %s", tool, out)
	}
}

func (c *bookedCall) says(line string) {
	for _, e := range []provider.Event{
		{Type: provider.EventTypeResponseStarted},
		{Type: provider.EventTypeAudioDelta, Audio: make([]byte, 10*qwenFrameBytes)},
		{Type: provider.EventTypeOutputTranscript, Text: line, IsFinal: true},
		{Type: provider.EventTypeResponseDone},
	} {
		c.model.events <- e
	}
}
