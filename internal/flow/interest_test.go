// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"maps"
	"strings"
	"testing"
)

// #612: which tool calls the application's lead guard judges. A call that
// would record the customer's interest: a move into a phase that declares a
// HIGH or MEDIUM lead, or record_lead with one. Nothing else.

func TestOnlyACallThatWouldRecordInterestClaimsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tool, args string
		want             bool
	}{
		// declaredLeadFlow's pitch: classify yes moves into close_high (HIGH).
		{"a slot tool's value that moves into a HIGH phase", "classify", `{"value": "yes"}`, true},
		{"the same tool's value that moves into DO_NOT_CALL", "classify", `{"value": "stop"}`, false},
		{"the same tool's value that moves into LOW", "classify", `{"value": "maybe"}`, false},
		{"the same tool's value that moves nowhere", "classify", `{"value": "other"}`, false},
		{"a value outside the enum: refused, it moves nowhere", "classify", `{"value": "sure"}`, false},
		{"a tool that never moves", "agree_words", `{"value": "yes please"}`, false},
		{"hangup", ToolHangup, `{"reason": "CALLER_GOODBYE"}`, false},
		{"record_lead HIGH", ToolRecordLead, `{"intent": "HIGH", "notes": "wants it"}`, true},
		{"record_lead MEDIUM, as the model may spell it", ToolRecordLead, `{"intent": " medium "}`, true},
		{"record_lead LOW", ToolRecordLead, `{"intent": "LOW"}`, false},
		{"record_lead NONE", ToolRecordLead, `{"intent": "NONE"}`, false},
		{"record_lead DO_NOT_CALL", ToolRecordLead, `{"intent": "DO_NOT_CALL"}`, false},
		{"record_lead with no intent", ToolRecordLead, `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, LangEN, nil)
			if got := r.ClaimsInterest(tc.tool, tc.args); got != tc.want {
				t.Errorf("ClaimsInterest(%s, %s) = %v, want %v", tc.tool, tc.args, got, tc.want)
			}
		})
	}
}

// Asking changes nothing: no slot, no turn, no phase, no lead, no log line of
// a phase entered.
func TestAskingWhetherACallClaimsInterestChangesNothing(t *testing.T) {
	t.Parallel()
	actions := &fakeActions{}
	r, logs := declaredLeadRuntime(t, actions, true, declaredLeadFlow, LangEN, nil)
	before := maps.Clone(r.Engine().Slots())
	beforeLog := logs.String()
	if !r.ClaimsInterest("classify", `{"value": "yes"}`) {
		t.Fatal("classify yes does not claim interest")
	}
	if got := r.Engine().Slots(); !maps.EqualFunc(got, before, func(a, b any) bool { return a == b }) {
		t.Errorf("slots changed: %v, were %v", got, before)
	}
	if r.Engine().NodeID() != "pitch" || len(actions.leads) != 0 {
		t.Errorf("the call is in %q with leads %v", r.Engine().NodeID(), actions.leads)
	}
	if got := strings.TrimPrefix(logs.String(), beforeLog); got != "" {
		t.Errorf("asking logged %q", got)
	}
	// The real call then moves as predicted.
	dispatchOK(t, r, "classify", `{"value": "yes"}`)
	if r.Engine().NodeID() != "close_high" || len(actions.leads) != 1 || actions.leads[0].Intent != LeadHigh {
		t.Errorf("the call is in %q with leads %v", r.Engine().NodeID(), actions.leads)
	}
}

// A move is judged in the phase the response was made in, as the allowlist
// and the rules are; record_lead in the phase the call is in, as Dispatch
// judges it.
func TestInterestIsJudgedWhereTheCallWouldBeJudged(t *testing.T) {
	t.Parallel()
	t.Run("a move inside a batch", func(t *testing.T) {
		t.Parallel()
		r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, LangEN, nil)
		r.BeginToolBatch()
		dispatchOK(t, r, "classify", `{"value": "maybe"}`) // now in objection, the batch still pitch's
		if !r.ClaimsInterest("classify", `{"value": "yes"}`) {
			t.Error("a later move into the HIGH phase in the same response is not judged")
		}
		r.EndToolBatch()
	})
	t.Run("record_lead in a phase that declares its own", func(t *testing.T) {
		t.Parallel()
		r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, LangEN, nil)
		dispatchOK(t, r, "classify", `{"value": "maybe"}`) // objection declares LOW
		if r.ClaimsInterest(ToolRecordLead, `{"intent": "HIGH"}`) {
			t.Error("a record_lead Dispatch refuses is judged")
		}
	})
	t.Run("not a campaign call", func(t *testing.T) {
		t.Parallel()
		r, _ := declaredLeadRuntime(t, &fakeActions{}, false, declaredLeadFlow, LangEN, nil)
		if r.ClaimsInterest(ToolRecordLead, `{"intent": "HIGH"}`) {
			t.Error("record_lead is judged on a call that does not offer it")
		}
		if !r.ClaimsInterest("classify", `{"value": "yes"}`) {
			t.Error("a move into a phase whose declaration says the customer agreed is not judged")
		}
	})
	t.Run("from a terminal phase", func(t *testing.T) {
		t.Parallel()
		r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, LangEN, nil)
		dispatchOK(t, r, "classify", `{"value": "stop"}`)
		if r.ClaimsInterest("classify", `{"value": "yes"}`) {
			t.Error("a terminal phase moves nowhere")
		}
	})
}

// A tool whose result is the backend's or the call's (here a built-in) is
// judged on its rules: one that could lead into an interest phase counts.
func TestAToolWhoseResultIsUnknownIsJudgedOnItsRules(t *testing.T) {
	t.Parallel()
	flowJSON := strings.Replace(declaredLeadFlow,
		`"tools": ["classify", "agree_words", "hangup"],`,
		`"tools": ["classify", "agree_words", "hangup", "take_message"],`, 1)
	flowJSON = strings.Replace(flowJSON,
		`{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "yes"}, "target": "close_high"},`,
		`{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "yes"}, "target": "close_high"},
				{"on": "TOOL_RESULT", "tool": "take_message", "condition": {"slot": "result.ok", "op": "EQ", "value": "1"}, "target": "close_high"},`, 1)
	r, _ := declaredLeadRuntime(t, &fakeActions{}, false, flowJSON, LangEN, nil)
	if !r.ClaimsInterest(ToolTakeMessage, `{"message": "call me"}`) {
		t.Error("a built-in whose success leads into a HIGH phase is not judged")
	}
	if !r.Engine().CanMoveIntoInterest(ToolTakeMessage) || r.Engine().CanMoveIntoInterest(ToolHangup) {
		t.Error("CanMoveIntoInterest reads the wrong rules")
	}
}

// offerFlow opens with the offer, in the entry phase's announce: the first %s
// is spliced into global, the second into the entry phase.
const offerFlow = `{
  "id": "offer_in_opening", "specVersion": "v2", "initialNode": "offer",
  "global": {"persona": "p"%s},
  "nodes": {
    "offer": {"instruction": "Make the offer."%s, "tools": []}
  }
}`

func offerSpec(global, announce string) ([]byte, func() (*Spec, error)) {
	if announce != "" {
		announce = `, "announce": ` + announce
	}
	doc := []byte(strings.Replace(strings.Replace(offerFlow, "%s", global, 1), "%s", announce, 1))
	return doc, func() (*Spec, error) { return Load(doc) }
}

// #715: a flow declares that its opening carries the offer; absent is false.
func TestAFlowCanDeclareThatItsOpeningCarriesTheOffer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		global string
		want   bool
	}{
		{`, "isOfferInOpening": true`, true},
		{``, false},
		{`, "isOfferInOpening": false`, false},
	} {
		_, load := offerSpec(tc.global, `{"en": "Hello. Renew now at 20% off, would you like it?"}`)
		spec, err := load()
		if err != nil {
			t.Fatalf("load with %q: %v", tc.global, err)
		}
		logs := &logCapture{}
		r := NewRuntime(NewEngine(spec, LangEN, nil, logs.logger()), &fakeActions{}, NewBackend(""), nil, logs.logger())
		if spec.Global.IsOfferInOpening != tc.want || r.IsOfferInOpening() != tc.want {
			t.Errorf("global %q: isOfferInOpening = %v, runtime %v; want %v",
				tc.global, spec.Global.IsOfferInOpening, r.IsOfferInOpening(), tc.want)
		}
	}
}

// Load refuses the field on a flow whose entry phase says no line of its own:
// there is no opening for the caller to hear the offer in. An announce in one
// language is a line in both (Text.For falls back).
func TestIsOfferInOpeningIsRejectedWithoutAnOpeningLine(t *testing.T) {
	t.Parallel()
	want := `global.isOfferInOpening is set but the entry phase "offer" has no announce`
	for name, announce := range map[string]string{
		"no announce":    ``,
		"empty announce": `""`,
		"both empty":     `{"en": "", "zh": ""}`,
	} {
		_, load := offerSpec(`, "isOfferInOpening": true`, announce)
		if _, err := load(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: Load = %v, want an error containing %q", name, err, want)
		}
		_, load = offerSpec(``, announce)
		if _, err := load(); err != nil {
			t.Errorf("%s without the field: %v", name, err)
		}
	}
	_, load := offerSpec(`, "isOfferInOpening": true`, `{"zh": "您好，现在续约可以打八折，请问您需要吗？"}`)
	if _, err := load(); err != nil {
		t.Errorf("an opening in one language: %v", err)
	}
}

// The refusals are conversations: ok 0, a reason that names the tool, and
// the phase's instruction as the way on, in the call's language.
func TestTheInterestRefusalsAreConversations(t *testing.T) {
	t.Parallel()
	for _, lang := range []string{LangEN, LangZH} {
		r, logs := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, lang, nil)
		started := logs.String()
		for name, output := range map[string]string{
			"unheard, said again":     r.RefuseAsUnheardOffer("classify", true),
			"unheard, not said again": r.RefuseAsUnheardOffer("classify", false),
			"declined":                r.RefuseAsDeclined("classify"),
			"unconfirmed":             r.RefuseAsUnconfirmed("classify"),
			"machine":                 r.RefuseAsMachine("classify"),
			"echo":                    r.RefuseAsEcho("classify", EchoAskAgain),
		} {
			got := decodeOutput(t, output)
			if got["ok"] != "0" || !strings.Contains(asString(got["error"]), "classify") ||
				!strings.Contains(asString(got["hint"]), r.Engine().Instruction()) {
				t.Errorf("%s %s: %s", lang, name, output)
			}
		}
		if got := strings.TrimPrefix(logs.String(), started); got != "" {
			t.Errorf("%s: the refusals logged %q; the caller logs the decision", lang, got)
		}
		if again, not := r.RefuseAsUnheardOffer("classify", true), r.RefuseAsUnheardOffer("classify", false); again == not {
			t.Errorf("%s: the opening said again or not reads the same", lang)
		}
	}
}

// #715: once the opening cannot be said again, the refusal tells the model to
// stop calling the tool and close the call. Its reason is the way on: it
// carries no hint, since the phase's instruction asks for the offer's answer.
func TestTheRefusalForAnOfferNeverHeardClosesTheCall(t *testing.T) {
	t.Parallel()
	for lang, want := range map[string][]string{
		LangEN: {"Do not call classify again on this call", "end the call", "no interest was recorded"},
		LangZH: {"这通电话不要再调用 classify", "结束通话", "没有记录任何意向"},
	} {
		r, logs := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, lang, nil)
		started := logs.String()
		output := r.RefuseAsOfferNeverHeard("classify")
		got := decodeOutput(t, output)
		if got["ok"] != "0" || got["hint"] != nil {
			t.Errorf("%s: %s, want ok 0 and no hint", lang, output)
		}
		for _, phrase := range want {
			if !strings.Contains(asString(got["error"]), phrase) {
				t.Errorf("%s: %s lacks %q", lang, output, phrase)
			}
		}
		if got := strings.TrimPrefix(logs.String(), started); got != "" {
			t.Errorf("%s: the refusal logged %q; the caller logs the decision", lang, got)
		}
		if r.Engine().NodeID() != "pitch" {
			t.Errorf("%s: the refusal moved the call to %q", lang, r.Engine().NodeID())
		}
	}
}

// #1259: once the question has been asked again often enough on a line that
// returns the bot's voice, the refusal tells the model to stop asking and close
// the call, with no hint. It does not forbid the tool, and like the refusal
// that has the question asked again it names no answer word (#635).
func TestTheLastRefusalForAnEchoClosesTheCall(t *testing.T) {
	t.Parallel()
	for lang, want := range map[string][]string{
		LangEN: {"do not ask it again", "end the call", "no interest was recorded", "that answer counts: call classify"},
		LangZH: {"不要再问了", "结束通话", "没有记录任何意向", "仍然有效,照常执行 classify"},
	} {
		r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, lang, nil)
		output := r.RefuseAsEcho("classify", EchoCloseCall)
		got := decodeOutput(t, output)
		if got["ok"] != "0" || got["hint"] != nil {
			t.Errorf("%s: %s, want ok 0 and no hint", lang, output)
		}
		for _, phrase := range want {
			if !strings.Contains(asString(got["error"]), phrase) {
				t.Errorf("%s: %s lacks %q", lang, output, phrase)
			}
		}
		for _, text := range []string{output, r.RefuseAsEcho("classify", EchoAskAgain),
			r.RefuseAsEcho("classify", EchoAskNothing)} {
			for _, word := range []string{"好的", "可以", "okay", "\"yes"} {
				if strings.Contains(text, word) {
					t.Errorf("%s: %s names the answer word %q", lang, text, word)
				}
			}
		}
	}
}

// Over an ending under way there is no turn left to ask in.
func TestTheRefusalForAnEchoAsksNothingOfAnEndingCall(t *testing.T) {
	t.Parallel()
	for lang, want := range map[string]string{
		LangEN: "ask nothing more and let it end",
		LangZH: "通话正在结束,什么都不用再问",
	} {
		r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, lang, nil)
		output := r.RefuseAsEcho("classify", EchoAskNothing)
		got := decodeOutput(t, output)
		if got["ok"] != "0" || got["hint"] != nil || !strings.Contains(asString(got["error"]), want) {
			t.Errorf("%s: %s, want ok 0, no hint and %q", lang, output, want)
		}
	}
}

// #733: a tool call the opening's own response made before any of it was
// heard is refused as a conversation that tells the model the caller has heard
// nothing yet and to go on as the phase instructs once they have. Its reason is the way on: no hint.
func TestTheRefusalOfAnOpeningsOwnCallSendsTheModelBackToItsPhase(t *testing.T) {
	t.Parallel()
	for lang, want := range map[string][]string{
		LangEN: {"record_lead was not carried out", "has not heard anything", "go on as the current phase instructs"},
		LangZH: {"没有执行 record_lead", "还没有听到", "按当前环节的要求继续"},
	} {
		r, logs := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, lang, nil)
		started := logs.String()
		output := r.RefuseWhileOpening("record_lead")
		got := decodeOutput(t, output)
		if got["ok"] != "0" || got["hint"] != nil {
			t.Errorf("%s: %s, want ok 0 and no hint", lang, output)
		}
		for _, phrase := range want {
			if !strings.Contains(asString(got["error"]), phrase) {
				t.Errorf("%s: %s lacks %q", lang, output, phrase)
			}
		}
		if got := strings.TrimPrefix(logs.String(), started); got != "" {
			t.Errorf("%s: the refusal logged %q; the caller logs the decision", lang, got)
		}
	}
}

// #635: the acknowledgement refusal must not name an answer word as an example
// of a mere acknowledgement; it explains that the words cut the bot, asks the
// model to put its question again when the opening is not replayed, and says
// that the caller's reply once finished counts, including a short "okay"/"好的".
func TestTheAcknowledgementRefusalNamesNoAnswerWordAsExampleAndInvitesAReply(t *testing.T) {
	t.Parallel()
	cases := []struct {
		lang        string
		isSaidAgain bool
		want        []string
		forbid      []string
	}{
		{
			lang:        LangEN,
			isSaidAgain: false,
			want:        []string{"cutting you off", "classify was not carried out", "Ask your question again", "counts as an answer"},
			forbid:      []string{`a short "mm-hmm" or "okay"`, "The opening is said to them again"},
		},
		{
			lang:        LangEN,
			isSaidAgain: true,
			want:        []string{"cutting you off", "classify was not carried out", "The opening is said to them again", "counts as an answer"},
			forbid:      []string{`a short "mm-hmm" or "okay"`, "Ask your question again"},
		},
		{
			lang:        LangZH,
			isSaidAgain: false,
			want:        []string{"只是应了一声", "打断了你", "没有执行 classify", "请重新把问题问一遍", "简短的“好的”或“好”也算数"},
			forbid:      []string{"如“嗯”“好的”", "开场白会再对他说一遍"},
		},
		{
			lang:        LangZH,
			isSaidAgain: true,
			want:        []string{"只是应了一声", "打断了你", "没有执行 classify", "开场白会再对他说一遍", "简短的“好的”或“好”也算数"},
			forbid:      []string{"如“嗯”“好的”", "请重新把问题问一遍"},
		},
	}
	for _, tc := range cases {
		r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, tc.lang, nil)
		output := r.RefuseAsAcknowledgement("classify", tc.isSaidAgain)
		got := decodeOutput(t, output)
		if got["ok"] != "0" || !strings.Contains(asString(got["hint"]), r.Engine().Instruction()) {
			t.Fatalf("%s (saidAgain=%v): %s", tc.lang, tc.isSaidAgain, output)
		}
		errText := asString(got["error"])
		for _, phrase := range tc.want {
			if !strings.Contains(errText, phrase) {
				t.Errorf("%s (saidAgain=%v): error %q lacks %q", tc.lang, tc.isSaidAgain, errText, phrase)
			}
		}
		for _, bad := range tc.forbid {
			if strings.Contains(errText, bad) {
				t.Errorf("%s (saidAgain=%v): error %q must not contain %q", tc.lang, tc.isSaidAgain, errText, bad)
			}
		}
		if r.Engine().NodeID() != "pitch" {
			t.Errorf("%s: the refusal moved the call to %q", tc.lang, r.Engine().NodeID())
		}
	}
}

// #904: the greeting refusal says the opening is said to the caller again only
// when it is; a greeting over the replay, which is not said a third time, is
// told to put its question again instead.
func TestTheGreetingRefusalPromisesTheOpeningOnlyWhenItIsSaidAgain(t *testing.T) {
	t.Parallel()
	cases := []struct {
		lang        string
		isSaidAgain bool
		want        []string
		forbid      []string
	}{
		{LangEN, true, []string{"said hello", "classify was not carried out", "The opening is said to them again"},
			[]string{"Ask your question again"}},
		{LangEN, false, []string{"said hello", "classify was not carried out", "Ask your question again"},
			[]string{"The opening is said to them again"}},
		{LangZH, true, []string{"打了个招呼", "没有执行 classify", "开场白会再对他说一遍"},
			[]string{"请重新把问题问一遍"}},
		{LangZH, false, []string{"打了个招呼", "没有执行 classify", "请重新把问题问一遍"},
			[]string{"开场白会再对他说一遍"}},
	}
	for _, tc := range cases {
		r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, tc.lang, nil)
		output := r.RefuseAsGreeting("classify", tc.isSaidAgain)
		got := decodeOutput(t, output)
		if got["ok"] != "0" || !strings.Contains(asString(got["hint"]), r.Engine().Instruction()) {
			t.Fatalf("%s (saidAgain=%v): %s", tc.lang, tc.isSaidAgain, output)
		}
		errText := asString(got["error"])
		for _, phrase := range tc.want {
			if !strings.Contains(errText, phrase) {
				t.Errorf("%s (saidAgain=%v): error %q lacks %q", tc.lang, tc.isSaidAgain, errText, phrase)
			}
		}
		for _, bad := range tc.forbid {
			if strings.Contains(errText, bad) {
				t.Errorf("%s (saidAgain=%v): error %q must not contain %q", tc.lang, tc.isSaidAgain, errText, bad)
			}
		}
	}
}

// #635: CloseAtAcknowledgementLoop moves a non-terminal phase to closingTarget,
// and does nothing once terminal or without a closingTarget.
func TestCloseAtAcknowledgementLoopMovesToClosingTargetOnce(t *testing.T) {
	t.Parallel()
	r, _ := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, LangZH, nil)
	want := r.Engine().Spec().Global.ClosingTarget
	if got := r.CloseAtAcknowledgementLoop(5); got != want {
		t.Fatalf("first close moved to %q, want %q", got, want)
	}
	if !r.Engine().IsTerminal() {
		t.Fatal("expected terminal phase after CloseAtAcknowledgementLoop")
	}
	if got := r.CloseAtAcknowledgementLoop(5); got != "" {
		t.Errorf("second close moved to %q, want empty", got)
	}
}

// #998: two refusals that make no claim about what the caller heard: of a call
// whose response was replaced, and of a hangup on an answer the caller cut.
func TestTheRefusalsOfALateCallSayNothingOfWhatWasHeard(t *testing.T) {
	t.Parallel()
	for lang, tc := range map[string]struct{ replaced, cut, claims []string }{
		LangEN: {
			replaced: []string{"record_lead was not carried out", "was replaced", "Go on as the current phase instructs"},
			cut:      []string{"the call was not ended", "Answer what they say next"},
			claims:   []string{"heard"},
		},
		LangZH: {
			replaced: []string{"没有执行 record_lead", "取代", "按当前环节的要求继续"},
			cut:      []string{"通话没有结束", "回应对方接下来说的话"},
			claims:   []string{"听到"},
		},
	} {
		r, logs := declaredLeadRuntime(t, &fakeActions{}, true, declaredLeadFlow, lang, nil)
		started := logs.String()
		for output, want := range map[string][]string{
			r.RefuseReplacedOpening("record_lead"): tc.replaced,
			r.RefuseWhileAnsweringCut("hangup"):    tc.cut,
		} {
			got := decodeOutput(t, output)
			if got["ok"] != "0" || got["hint"] != nil {
				t.Errorf("%s: %s, want ok 0 and no hint", lang, output)
			}
			for _, phrase := range want {
				if !strings.Contains(asString(got["error"]), phrase) {
					t.Errorf("%s: %s lacks %q", lang, output, phrase)
				}
			}
			for _, claim := range tc.claims {
				if strings.Contains(asString(got["error"]), claim) {
					t.Errorf("%s: %s says what was heard", lang, output)
				}
			}
		}
		if got := strings.TrimPrefix(logs.String(), started); got != "" {
			t.Errorf("%s: the refusals logged %q; the caller logs the decision", lang, got)
		}
	}
}
