// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// #743: on a Chinese call the platform placed to a customer, a phone's call
// assistant that plays the customer is recognised by the shape of its side of
// the call, judged after every final caller transcript on the call so far. The
// lines below are synthetic: a scripted assistant that greets and then asks
// product questions, and persons who must not be recognised.

// The scripted assistant: a greeting that asks who is calling, then four long
// product questions (normalised: 9, 13, 15, 13 and 13 runes, every one a
// question). Five turns, five questions, a median of 13 and no short reply:
// the shape fires on the fifth turn and not before.
const assistantGreeting = "喂，你好，请问你是哪位？"

var assistantQuestions = []string{
	"这个套餐每个月要交多少钱呢？",
	"合约期是多长时间，中途可以取消吗？",
	"里面包含多少分钟的通话时长？",
	"需要提前预存话费才能办理吗？",
}

// assistantScript is the scripted assistant's five turns, in order.
func assistantScript() []string {
	return append([]string{assistantGreeting}, assistantQuestions...)
}

// botReply is the bot's line between two callee turns.
const botReply = "好的，我来为您介绍一下。"

// shapeSession is a session on a call judged for the rule unless the test
// says otherwise, with its log captured.
func shapeSession(language string, isPlacedToCustomer bool) (*Session, *syncBuffer) {
	logs := &syncBuffer{}
	s := &Session{cfg: Config{IsPlacedToCustomer: isPlacedToCustomer,
		Session: provider.SessionConfig{Language: language}},
		log: slog.New(slog.NewTextHandler(logs, nil)), providerName: "assistant-shape-test"}
	return s, logs
}

// say plays callee turns, each followed by a bot line of a turn numbered from
// firstTurn, and returns the hit the last one made, if any; an earlier hit
// fails the test.
func say(t *testing.T, s *Session, firstTurn int, lines ...string) *assistantHit {
	t.Helper()
	var last *assistantHit
	for i, line := range lines {
		hit := s.noteCallerFinal("", line, false)
		if hit != nil && i < len(lines)-1 {
			t.Fatalf("the rule fired on turn %d of %d (%q)", i+1, len(lines), line)
		}
		last = hit
		if i < len(lines)-1 {
			s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: firstTurn + i})
		}
	}
	return last
}

// readMachineAnswered reads aicc_bot_machine_answered_calls_total by
// "category/provider", through the reader the turn tests installed.
func readMachineAnswered(t *testing.T) map[string]int64 {
	t.Helper()
	return readCounter(t, "aicc_bot_machine_answered_calls_total", "category", "provider")
}

// readAssistantShapeCalls reads aicc_bot_assistant_shape_calls_total by
// "rule/outcome/provider".
func readAssistantShapeCalls(t *testing.T) map[string]int64 {
	t.Helper()
	return readCounter(t, "aicc_bot_assistant_shape_calls_total", "rule", "outcome", "provider")
}

// readCounter reads a counter's points by their labels, joined with "/".
func readCounter(t *testing.T, name string, labels ...string) map[string]int64 {
	t.Helper()
	setTurnReaders.Do(func() {
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(turnReader)))
	})
	var rm metricdata.ResourceMetrics
	if err := turnReader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				var key []string
				for _, label := range labels {
					v, _ := dp.Attributes.Value(attribute.Key(label))
					key = append(key, v.AsString())
				}
				out[strings.Join(key, "/")] += dp.Value
			}
		}
	}
	return out
}

// The scripted assistant is recognised on its fifth turn by its shape, and the
// mark is set before the final is told to a wait for it: a lead guard waiting
// for that utterance finds the call marked. One line says what the rule saw,
// never the words.
func TestACallAssistantIsMarkedBeforeItsFinalIsToldToAWait(t *testing.T) {
	before := readMachineAnswered(t)
	s, logs := shapeSession("zh", true)
	script := assistantScript()
	if hit := say(t, s, 1, script[:4]...); hit != nil {
		t.Fatalf("the rule fired on four turns: %+v", hit)
	}
	s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 4})

	// The fifth utterance, waited for as the lead guard waits for a final.
	s.noteCallerAnswerAsked("u5")
	s.ct.mu.Lock()
	waited := s.ct.byID("u5")
	s.ct.mu.Unlock()
	seen := make(chan string, 1)
	go func() {
		<-waited.done
		category, _ := s.machineAnswered()
		seen <- category
	}()
	hit := s.noteCallerFinal("u5", script[4], false)
	select {
	case category := <-seen:
		if category != obs.MachineCustomerPlayingAssistant {
			t.Errorf("the wait for the final saw the mark %q, want %s", category, obs.MachineCustomerPlayingAssistant)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the final was never told to the wait")
	}

	if hit == nil {
		t.Fatal("the rule did not fire on the fifth turn")
	}
	want := assistantHit{rule: obs.AssistantShapeRuleShape, calleeTurn: 5, turns: 5, questions: 5,
		medianTurn: 13}
	if *hit != want {
		t.Errorf("hit = %+v, want %+v", *hit, want)
	}
	if got, ok := s.assistantShapeHit(); !ok || got != want {
		t.Errorf("the session's hit = %+v, %v; want %+v", got, ok, want)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("%d log lines, want one:\n%s", len(lines), logs.String())
	}
	for _, field := range []string{"a call assistant playing the customer was recognised", "rule=SHAPE",
		"calleeTurn=5", "turns=5", "questions=5", "medianTurn=13", "shortRepliesAfterGreeting=0",
		"repeatTimes=0", "sentenceLength=0", "minTurns=5", "minQuestions=3", "minMedian=10",
		"maxShortReplies=1", "greetingTurns=2", "category=CUSTOMER_PLAYING_ASSISTANT",
		"isMarkedByThisRule=true"} {
		if !strings.Contains(lines[0], field) {
			t.Errorf("the hit's line lacks %s:\n%s", field, lines[0])
		}
	}
	for _, words := range script {
		if strings.Contains(logs.String(), words) {
			t.Errorf("the log carries the callee's words %q", words)
		}
	}
	after := readMachineAnswered(t)
	if got := after["CUSTOMER_PLAYING_ASSISTANT/assistant-shape-test"] -
		before["CUSTOMER_PLAYING_ASSISTANT/assistant-shape-test"]; got != 1 {
		t.Errorf("the mark was counted %d times, want once", got)
	}
}

// A sentence of ten runes or more said again word for word, in two turns the
// bot spoke between, decides by repetition, ahead of the shape: here on the
// fourth turn, before the shape could fire. Said again with no bot line
// between, or across a bot turn that is muted, it is one saying.
func TestASentenceSaidAgainAfterTheBotSpokeIsRecognisedByRepetition(t *testing.T) {
	s, logs := shapeSession("zh", true)
	q := assistantQuestions[0]
	hit := say(t, s, 1, assistantGreeting, q, assistantQuestions[1], q)
	if hit == nil {
		t.Fatal("the repeat was not recognised")
	}
	want := assistantHit{rule: obs.AssistantShapeRuleRepetition, calleeTurn: 4, turns: 4, questions: 4,
		medianTurn: 13, repeatTimes: 2, sentenceLength: 13}
	if *hit != want {
		t.Errorf("hit = %+v, want %+v", *hit, want)
	}
	if !strings.Contains(logs.String(), "rule=REPETITION") || !strings.Contains(logs.String(), "repeatTimes=2") {
		t.Errorf("the hit's line does not name the repetition:\n%s", logs.String())
	}

	// The same words in one stretch: no bot line between them.
	s, _ = shapeSession("zh", true)
	s.noteCallerFinal("", assistantGreeting, false)
	s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 1})
	s.noteCallerFinal("", q, false)
	if hit := s.noteCallerFinal("", q, false); hit != nil {
		t.Errorf("a sentence said twice with no bot line between was recognised: %+v", hit)
	}

	// The bot line between them belongs to a muted turn.
	s, _ = shapeSession("zh", true)
	s.mutedTurn = 2
	s.noteCallerFinal("", assistantGreeting, false)
	s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 1})
	s.noteCallerFinal("", q, false)
	s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 2})
	if hit := s.noteCallerFinal("", q, false); hit != nil {
		t.Errorf("a muted bot turn separated two sayings: %+v", hit)
	}
}

// Only a call in Chinese is judged: the same script on a call placed to a
// customer in another language, or with none, is never recognised and never
// marked, and nothing of it is kept. Which calls count as placed to a customer
// is the orchestrator's (TestOnlyACallPlacedToACustomerIsJudgedForTheShape).
func TestOnlyAChineseCallIsJudgedForTheShape(t *testing.T) {
	for _, tc := range []struct {
		name, language string
		want           bool
	}{
		{"zh", "zh", true},
		{"zh-CN", "zh-CN", true},
		{"en", "en", false},
		{"no language", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, logs := shapeSession(tc.language, true)
			var last *assistantHit
			for i, line := range assistantScript() {
				last = s.noteCallerFinal("", line, false)
				s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: i + 1})
			}
			_, isMarked := s.machineAnswered()
			if got := last != nil; got != tc.want || isMarked != tc.want {
				t.Errorf("recognised = %v, marked = %v; want %v", got, isMarked, tc.want)
			}
			if !tc.want {
				s.ct.mu.Lock()
				kept := len(s.ct.shapeLines)
				s.ct.mu.Unlock()
				if kept != 0 || logs.String() != "" {
					t.Errorf("a call that is not judged kept %d lines and logged %q", kept, logs.String())
				}
			}
		})
	}
}

// Through the orchestrator's own gate: a call's INVITE says what it is, and
// only one the platform placed to a customer (X-Aicc-Placed-To-Customer) is
// judged; an inbound call and an internal one, in Chinese, with the same
// script, never are.
func TestOnlyACallPlacedToACustomerIsJudgedForTheShape(t *testing.T) {
	spec, err := flow.Load([]byte(claimsFlow))
	if err != nil {
		t.Fatal(err)
	}
	const zh = "X-Aicc-Language: zh\r\n"
	for _, tc := range []struct {
		name, headers string
		want          bool
	}{
		{"placed to a customer", zh + "X-Aicc-Placed-To-Customer: true\r\nX-Aicc-Call-Type: OUTBOUND\r\n", true},
		{"inbound", zh, false},
		{"internal", zh + "X-Aicc-Call-Type: INTERNAL\r\n", false},
		{"an agent's call to the bot's number", zh + "X-Aicc-Call-Type: OUTBOUND\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := newFakeModel()
			rig := newStartRig(t, startExit{sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
				return model, nil
			}}, spec)
			if err := rig.o.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(rig.o.Stop)
			callID := uuid.Must(uuid.NewV7())
			sendInviteWith(t, rig.o.uas.LocalPort(), "sip-"+callID.String(),
				"X-Aicc-Did: "+didWithQueue+"\r\nX-Aicc-Channel-Id: chan-1\r\nX-AICC-Call-ID: "+
					callID.String()+"\r\n"+tc.headers)
			awaitLogLine(t, rig.logs, "ai conversation started")

			for _, line := range assistantScript() {
				model.events <- provider.Event{Type: provider.EventTypeInputTranscript, Text: line, IsFinal: true}
				model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
				model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: botReply, IsFinal: true}
				model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			}
			// The session's loop handles events in order: once this line is
			// logged, every final before it has been judged.
			model.events <- provider.Event{Type: provider.EventTypeError, Err: errors.New("probe")}
			awaitLogLine(t, rig.logs, "model reported a recoverable error")

			recognised := false
			for _, l := range parseLogLines(t, rig.logs) {
				if strings.HasPrefix(l.msg(), "a call assistant playing the customer was recognised") {
					recognised = true
				}
			}
			if recognised != tc.want {
				t.Errorf("recognised = %v, want %v:\n%s", recognised, tc.want, rig.logs.String())
			}
		})
	}
}

// An acknowledgement the session held and declined is in the transcript as
// the caller's words, so it is a callee turn here too: two of them after the
// greeting are two short replies, and the shape does not fire. Counted as
// turns, they also move the turn the rule fires on.
func TestABackchannelFinalIsACalleeTurn(t *testing.T) {
	s, _ := shapeSession("zh", true)
	s.noteCallerFinal("", assistantGreeting, false)
	s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 1})
	s.noteCallerFinal("", assistantQuestions[0], false)
	s.noteCallerFinal("", "嗯。", true)
	s.noteCallerFinal("", "好的。", true)
	for i, q := range assistantQuestions[1:] {
		s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 2 + i})
		if hit := s.noteCallerFinal("", q, false); hit != nil {
			t.Errorf("two acknowledgements after the greeting were not counted as short replies: %+v", hit)
		}
	}

	// One is not too many, and it is one of the five turns the shape needs:
	// the shape fires on the fifth callee turn, three of them questions.
	s, _ = shapeSession("zh", true)
	s.noteCallerFinal("", assistantGreeting, false)
	s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 1})
	s.noteCallerFinal("", assistantQuestions[0], false)
	if hit := s.noteCallerFinal("", "嗯。", true); hit != nil {
		t.Fatalf("recognised on the acknowledgement: %+v", hit)
	}
	var hit *assistantHit
	for i, q := range assistantQuestions[1:] {
		s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 2 + i})
		if h := s.noteCallerFinal("", q, false); h != nil && hit == nil {
			hit = h
		}
	}
	if hit == nil || hit.calleeTurn != 5 || hit.shortReplies != 1 || hit.questions != 4 {
		t.Errorf("hit = %+v, want the shape on the fifth turn with one short reply", hit)
	}
}

// A person who asks questions answers in short turns too: never recognised,
// never marked, whatever they go on to say.
func TestAPersonWhoAsksQuestionsAndAnswersBrieflyIsNotRecognised(t *testing.T) {
	s, _ := shapeSession("zh", true)
	hit := say(t, s, 1, "喂？", assistantQuestions[0], "好的。", assistantQuestions[1], "嗯，可以。",
		assistantQuestions[2], assistantQuestions[3], "那就办这个吧，谢谢。")
	if hit != nil {
		t.Errorf("a person was recognised: %+v", hit)
	}
	if _, isMarked := s.machineAnswered(); isMarked {
		t.Error("a person's call was marked")
	}
}

// The rule runs on a call wording has already marked (#409), since only this
// rule ends a call: it fires, and the mark keeps the wording's category,
// counted once, by the wording.
func TestTheShapeRuleFiresOnACallAlreadyMarkedByWording(t *testing.T) {
	before := readMachineAnswered(t)
	s, logs := shapeSession("zh", true)
	hit := say(t, s, 1, append([]string{"您好，我是机主的智能助理，请问您找机主有什么事？"}, assistantQuestions...)...)
	if hit == nil || hit.rule != obs.AssistantShapeRuleShape || hit.calleeTurn != 5 {
		t.Fatalf("hit = %+v, want the shape on the fifth turn", hit)
	}
	if category, _ := s.machineAnswered(); category != obs.MachineCallAssistant {
		t.Errorf("mark = %q, want the wording's %s kept", category, obs.MachineCallAssistant)
	}
	if !strings.Contains(logs.String(), "category=CALL_ASSISTANT") ||
		!strings.Contains(logs.String(), "isMarkedByThisRule=false") {
		t.Errorf("the hit's line does not say the wording marked the call:\n%s", logs.String())
	}
	after := readMachineAnswered(t)
	for key, want := range map[string]int64{
		"CALL_ASSISTANT/assistant-shape-test":             1,
		"CUSTOMER_PLAYING_ASSISTANT/assistant-shape-test": 0,
	} {
		if got := after[key] - before[key]; got != want {
			t.Errorf("%s gained %d, want %d", key, got, want)
		}
	}
}

// One hit per call: once the rule has fired nothing more is kept or judged,
// whatever the callee says next, and the call's hit stays the first.
func TestTheShapeRuleHitsOncePerCall(t *testing.T) {
	s, logs := shapeSession("zh", true)
	first := say(t, s, 1, assistantScript()...)
	if first == nil {
		t.Fatal("the script was not recognised")
	}
	s.ct.mu.Lock()
	kept := len(s.ct.shapeLines)
	s.ct.mu.Unlock()
	for i, q := range assistantQuestions {
		s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: 10 + i})
		if hit := s.noteCallerFinal("", q, false); hit != nil {
			t.Errorf("a second hit on %q: %+v", q, hit)
		}
	}
	s.ct.mu.Lock()
	keptAfter := len(s.ct.shapeLines)
	s.ct.mu.Unlock()
	if keptAfter != kept {
		t.Errorf("lines kept after the hit: %d, want %d", keptAfter, kept)
	}
	if got, _ := s.assistantShapeHit(); got != *first {
		t.Errorf("the call's hit became %+v, want the first, %+v", got, *first)
	}
	if n := strings.Count(logs.String(), "a call assistant playing the customer was recognised"); n != 1 {
		t.Errorf("%d hit lines, want one", n)
	}
}

// The words are kept only up to maxShapeLines: a call that has not shown the
// shape by then is not judged further.
func TestTheShapeRuleKeepsAtMostItsLines(t *testing.T) {
	s, _ := shapeSession("zh", true)
	for i := range maxShapeLines {
		s.noteBotLine(Event{Type: EventTypeBotSaid, Text: botReply, IsFinal: true, Turn: i + 1})
	}
	if hit := say(t, s, maxShapeLines+1, assistantScript()...); hit != nil {
		t.Errorf("judged past the cap: %+v", hit)
	}
	s.ct.mu.Lock()
	kept := len(s.ct.shapeLines)
	s.ct.mu.Unlock()
	if kept != maxShapeLines {
		t.Errorf("%d lines kept, want %d", kept, maxShapeLines)
	}
}

// shapeBridge is a session over the fakes on a Chinese call placed to a
// customer, as the orchestrator configures one.
func shapeBridge(t *testing.T) (*Session, *fakeLeg, *fakeModel) {
	t.Helper()
	session, leg, model := startBridge(t, provider.QwenProfile())
	awaitBridgeEvent(t, session, EventTypeReady)
	session.cfg.Session.Language = "zh"
	session.cfg.IsPlacedToCustomer = true
	return session, leg, model
}

// callerFinals reads the session's events until n final CUSTOMER_SAIDs and
// wantDigits DIGITs have come, and returns the finals, skipping everything
// else.
func callerFinals(t *testing.T, session *Session, n, wantDigits int) (finals []Event) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	digits := 0
	for len(finals) < n || digits < wantDigits {
		select {
		case event, ok := <-session.Events():
			if !ok {
				t.Fatalf("the stream closed after %d finals", len(finals))
			}
			switch {
			case event.Type == EventTypeCustomerSaid && event.IsFinal:
				finals = append(finals, event)
			case event.Type == EventTypeDigit:
				digits++
			}
		case <-deadline:
			t.Fatalf("%d finals and %d keypresses arrived, want %d and %d", len(finals), digits, n, wantDigits)
		}
	}
	return finals
}

// Through the session's own event loop: the bot's final transcripts are its
// lines, so a question said again after the bot spoke is recognised, and the
// hit rides on the CUSTOMER_SAID of the final that made it, and on no other.
func TestTheHitRidesOnTheFinalThatMadeIt(t *testing.T) {
	session, _, model := shapeBridge(t)
	q := assistantQuestions[0]
	for _, line := range []string{assistantGreeting, q, assistantQuestions[1], q} {
		model.events <- provider.Event{Type: provider.EventTypeInputTranscript, Text: line, IsFinal: true}
		model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: botReply, IsFinal: true}
		model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	}
	finals := callerFinals(t, session, 4, 0)
	for i, final := range finals[:3] {
		if final.assistantShape != nil {
			t.Errorf("final %d carries a hit: %+v", i+1, final.assistantShape)
		}
	}
	hit := finals[3].assistantShape
	if hit == nil || hit.rule != obs.AssistantShapeRuleRepetition || hit.calleeTurn != 4 {
		t.Fatalf("the fourth final carries %+v, want the repetition on the fourth turn", hit)
	}
	if category, _ := session.machineAnswered(); category != obs.MachineCustomerPlayingAssistant {
		t.Errorf("mark = %q, want %s", category, obs.MachineCustomerPlayingAssistant)
	}
}

// A keypress is no transcript: it is never a callee turn, so presses between
// the assistant's questions are no short replies, and the shape still fires on
// the fifth spoken turn.
func TestKeypressesAreNeverCalleeTurns(t *testing.T) {
	session, leg, model := shapeBridge(t)
	script := assistantScript()
	for i, line := range script {
		model.events <- provider.Event{Type: provider.EventTypeInputTranscript, Text: line, IsFinal: true}
		if i == len(script)-1 {
			break
		}
		model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: botReply, IsFinal: true}
		model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		if i == 1 {
			// Two presses after the greeting exchange, seen before the next
			// final is sent.
			leg.digits <- "1"
			leg.digits <- "2"
			callerFinals(t, session, 2, 2)
		}
	}
	finals := callerFinals(t, session, 3, 0)
	hit := finals[2].assistantShape
	if hit == nil || hit.rule != obs.AssistantShapeRuleShape || hit.turns != 5 || hit.shortReplies != 0 {
		t.Fatalf("the fifth final carries %+v, want the shape on five spoken turns with no short reply", hit)
	}
}
