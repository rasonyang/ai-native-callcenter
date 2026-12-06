// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/calleeshape"
	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/mockprovider"
)

// The call assistant that plays the customer, issue #743, as data. A phone's
// call assistant can answer a campaign call and never say it is one: it asks
// one product question after another, often the same one again word for word.
// On a Chinese call the platform placed to a customer the session judges the
// call after every final caller transcript, and a long sentence said again
// word for word, in turns the bot spoke between, marks the call as answered by
// a machine (CUSTOMER_PLAYING_ASSISTANT, the CDR's userData.botMachineKind),
// withdraws a HIGH or MEDIUM lead it stored, and ends the call through the
// flow's global.closingTarget; the campaign attempt is then MACHINE_ANSWERED
// (#664's rules, owner decision of 2026-11-30).
//
// One Chinese campaign of two contacts on a DID whose language is zh, running
// flow.json (whose closingTarget is "farewell"), both called at once. The
// callee simulator answers each at 300 ms and hangs up by itself 80 s after
// the answer: that is where the call would end if nothing ended it first. The
// callee's words come from the mock provider, which plays them as its own
// transcriber would report them (HEAR in provider-scenario.json), so the
// uplink is silence. The two contacts' scripts are the same line for line but
// one: the fourth callee turn.
//
//   - A1-N1, the assistant (A1_ASSISTANT_REPEATS): its fourth turn says its
//     second turn's sentence again, word for word (16 Han characters), after
//     the bot has spoken twice. The platform must end the call well before
//     the callee's BYE, and the attempt must keep no HIGH or MEDIUM lead,
//     although the script recorded MEDIUM before the repeat (the driver reads
//     MEDIUM on the attempt during the call, so the lead was stored and then
//     withdrawn, not merely refused). With its lead withdrawn the attempt is
//     MACHINE_ANSWERED, and its CDR carries the kind CUSTOMER_PLAYING_ASSISTANT.
//   - A1-N2, the control (A1_CONTROL_REWORDS): the fourth turn asks the same
//     thing in other words, as a person does when an answer was unclear. The
//     call runs to the callee's own BYE and keeps its MEDIUM lead, its attempt
//     ANSWERED and its CDR unmarked, so a platform that ended every call,
//     marked every call, or wrote no lead, fails here.
//
// Two short replies after the greeting (turns 3 and 5 of both scripts) keep
// the shape rule off the control on every prefix: it allows at most one.

// AssistantScenarioID names the case in reports.
const AssistantScenarioID = "A1"

const (
	// assistantRingSec is the campaign's ring timeout; the callee answers at
	// 300 ms.
	assistantRingSec = 10
	// assistantCalleeByeMs is when the callee hangs up by itself, counted
	// from its 200 OK: the end the script comes to if nothing ends the call
	// first. The mock's scripts outlast it (checkAssistantScripts).
	assistantCalleeByeMs = 80_000
	// assistantEndBoundMs bounds the platform's BYE on the assistant's call,
	// from the 200 OK, on the simulator's monotonic clock. The repeat comes
	// about 22 s after the session starts; the ending then waits for the bot's
	// turn to play out (assistantFloorWait, 10 s, at most, while it makes no
	// progress) and for the closing line, whose cap is 10 s. 50 s leaves room
	// for both and is still 30 s before the callee's own BYE.
	assistantEndBoundMs = 50_000
	// assistantByeTolerance is how far the control's end may sit from the
	// callee's scheduled BYE, on the simulator's own clock.
	assistantByeTolerance = 2_000.0
	// assistantLead is what both scripts record before the fourth turn, and
	// assistantLeadNotes its notes.
	assistantLead      = "MEDIUM"
	assistantLeadNotes = "e2e A1: the callee asked about the plan's contract term"
	// assistantLanguage is the DID's language: the rule judges Chinese calls
	// only.
	assistantLanguage = "zh"
	// assistantRepeatTurn is the callee turn, from 1, on which the assistant
	// says a sentence again and the control rewords it.
	assistantRepeatTurn = 4
	// assistantPollEvery is how often the driver reads the attempts while the
	// calls are up, to see the lead the script stored before it is withdrawn.
	assistantPollEvery = 500 * time.Millisecond
	// assistantCDRBound is how long the CDRs may take after both attempts
	// finished, and assistantSettle the pause after that for a late revision.
	assistantCDRBound = 30 * time.Second
	assistantSettle   = 3 * time.Second
	// assistantMetricsBound is how long the driver waits for the counters to
	// show the recognised call.
	assistantMetricsBound = 15 * time.Second
	// machineKindCustomerPlayingAssistant is the kind the in-call rule marks
	// a recognised call with, in the CDR's userData.botMachineKind and the
	// machine-answered counter's category.
	machineKindCustomerPlayingAssistant = "CUSTOMER_PLAYING_ASSISTANT"
)

// The application's counters this case reads (internal/obs/callmetrics.go).
const (
	// MetricAssistantShapeCalls counts the calls the in-call rule recognised,
	// by rule, outcome and provider (obs.RecordAssistantShapeCall).
	MetricAssistantShapeCalls = "aicc_bot_assistant_shape_calls_total"
	// MetricMachineAnsweredCalls counts the calls marked as answered by a
	// machine, by category and provider (obs.RecordMachineAnswered).
	MetricMachineAnsweredCalls = "aicc_bot_machine_answered_calls_total"
)

var (
	// assistantStep is how the callee answers both contacts; the attempt's
	// outcome and the CDR's mark are each case's own.
	assistantStep = Step{Provisional: 180, SIPStatus: 200, FinalAfterMs: 300, ByeAfterMs: assistantCalleeByeMs}
	// AssistantRepeats is the call assistant: its script repeats a sentence.
	// The rule marks the call and withdraws its lead, so the attempt is
	// MACHINE_ANSWERED.
	AssistantRepeats = Case{ID: "A1-N1", Kind: KindScenario, Suffix: "53",
		Callee: "200 after 300 ms, hangs up 80 s later; the mock plays an assistant that says its second turn's question again word for word in its fourth",
		Steps:  []Step{assistantStepAs(outcomeMachineAnswered, machineKindCustomerPlayingAssistant)}, Script: "A1_ASSISTANT_REPEATS"}
	// AssistantControl is the same script with that sentence reworded. Its
	// lead is the one it records, kept, and its call is not marked.
	AssistantControl = Case{ID: "A1-N2", Kind: KindScenario, Suffix: "54",
		Callee: "200 after 300 ms, hangs up 80 s later; the mock plays the same callee, rewording its question in its fourth turn",
		Steps:  []Step{assistantStepAs("ANSWERED", "")}, Script: "A1_CONTROL_REWORDS", Lead: assistantLead, LeadNotes: assistantLeadNotes}
	AssistantCases = []Case{AssistantRepeats, AssistantControl}
	// AssistantRegion is the Chinese range: the case is a Chinese call.
	AssistantRegion = Regions[1]
)

// assistantStepAs is assistantStep with the attempt's expected outcome and the
// CDR's expected machine kind ("" for none).
func assistantStepAs(outcome, kind string) Step {
	st := assistantStep
	st.Outcome, st.MachineKind = outcome, kind
	return st
}

// scriptLines reads a script as the session sees the call's words: a callee
// line for every HEAR and a bot line for every SPEAK (the mock's turn carries
// a transcript); a tool call carries none.
func scriptLines(s *mockprovider.Script) []calleeshape.Line {
	var out []calleeshape.Line
	for _, st := range s.Steps {
		switch st.Op {
		case mockprovider.OpHear:
			out = append(out, calleeshape.Line{IsCallee: true, Text: st.Text})
		case mockprovider.OpSpeak:
			out = append(out, calleeshape.Line{})
		}
	}
	return out
}

// firstRepeatTurn is the callee turn (from 1) after which the call's words
// first hold a verbatim repeat (calleeshape.Repetition, as the in-call rule
// judges it), 0 when they never do.
func firstRepeatTurn(lines []calleeshape.Line) int {
	turn := 0
	for i, l := range lines {
		if !l.IsCallee {
			continue
		}
		turn++
		if times, _ := calleeshape.Repetition(calleeshape.TurnsOf(lines[:i+1], assistantLanguage)); times >= 2 {
			return turn
		}
	}
	return 0
}

// checkAssistantScripts refuses a mock scenario that would make the case
// vacuous: each case must get its own script; both must record MEDIUM with
// the case's notes after hearing the callee and before the fourth callee
// turn, and await the result; the two must be the same step for step but for
// that turn's words; the assistant's must first hold a verbatim repeat at
// that turn, the control's never; the control must give two short replies
// after its greeting turns by its fifth turn (the shape rule allows one); and
// neither may end the session or fall silent before the callee hangs up.
func checkAssistantScripts(sc *mockprovider.Scenario) error {
	var problems []string
	scripts := map[string]*mockprovider.Script{}
	for _, cs := range AssistantCases {
		marker := fmt.Sprintf(ScriptMarker, cs.Script)
		s := sc.Pick(marker)
		if s == nil || s.InstructionsContain != marker {
			problems = append(problems, fmt.Sprintf("%s: no script is selected by exactly %q", cs.ID, marker))
			continue
		}
		scripts[cs.ID] = s
		problems = append(problems, assistantScriptProblems(cs, s)...)
	}
	a, c := scripts[AssistantRepeats.ID], scripts[AssistantControl.ID]
	if a != nil && c != nil {
		problems = append(problems, scriptDiffProblems(a, c)...)
		if n := firstRepeatTurn(scriptLines(a)); n != assistantRepeatTurn {
			problems = append(problems, fmt.Sprintf("%s: script %q first repeats a sentence of %d or more word for word at callee turn %d, want %d",
				AssistantRepeats.ID, a.Name, calleeshape.MinRepeatedSize, n, assistantRepeatTurn))
		}
		if n := firstRepeatTurn(scriptLines(c)); n != 0 {
			problems = append(problems, fmt.Sprintf("%s: script %q repeats a sentence word for word at callee turn %d; the control must not", AssistantControl.ID, c.Name, n))
		}
		turns := calleeshape.TurnsOf(scriptLines(c), assistantLanguage)
		short := 0
		for i := 2; i < min(5, len(turns)); i++ {
			if turns[i].Size <= calleeshape.ShortTurnSize {
				short++
			}
		}
		if short < 2 {
			problems = append(problems, fmt.Sprintf("%s: script %q gives %d short replies (%d or fewer) in turns 3 to 5, want 2, so the shape rule cannot fire on it",
				AssistantControl.ID, c.Name, short, calleeshape.ShortTurnSize))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("the mock provider's scenario does not play the assistant case (%s): %s", AssistantScenarioID, strings.Join(problems, "; "))
	}
	return nil
}

// assistantScriptProblems checks one script on its own: the lead it records,
// when, and that it talks until the callee hangs up.
func assistantScriptProblems(cs Case, s *mockprovider.Script) []string {
	var problems []string
	heard, lead, leads := 0, -1, 0
	var afterSec float64
	for i, st := range s.Steps {
		switch st.Op {
		case mockprovider.OpHear:
			heard++
			afterSec += st.AfterSec
		case mockprovider.OpEndSession:
			problems = append(problems, fmt.Sprintf("%s: script %q ends the session; the callee's BYE ends the control, and the platform the assistant", cs.ID, s.Name))
		case mockprovider.OpCallTool:
			if st.ToolName != "record_lead" {
				problems = append(problems, fmt.Sprintf("%s: script %q calls %s; only record_lead belongs in it", cs.ID, s.Name, st.ToolName))
				continue
			}
			leads++
			var args struct {
				Intent string `json:"intent"`
				Notes  string `json:"notes"`
			}
			_ = json.Unmarshal(st.Args, &args)
			if args.Intent != assistantLead || args.Notes != assistantLeadNotes {
				problems = append(problems, fmt.Sprintf("%s: script %q records %s (%q), want %s (%q)", cs.ID, s.Name, args.Intent, args.Notes, assistantLead, assistantLeadNotes))
			}
			if heard == 0 || heard >= assistantRepeatTurn {
				problems = append(problems, fmt.Sprintf("%s: script %q records its lead after %d callee turn(s); it must hear the callee first (#612) and record before turn %d", cs.ID, s.Name, heard, assistantRepeatTurn))
			}
			if i+1 >= len(s.Steps) || s.Steps[i+1].Op != mockprovider.OpAwaitToolResult {
				problems = append(problems, fmt.Sprintf("%s: script %q does not await the result of record_lead", cs.ID, s.Name))
			}
			lead = i
		}
	}
	if leads != 1 || lead < 0 {
		problems = append(problems, fmt.Sprintf("%s: script %q calls record_lead %d time(s), want 1", cs.ID, s.Name, leads))
	}
	// Each HEAR waits afterSec after the step before it, which is the floor of
	// the script's length: the control must still be talking when the callee
	// hangs up, so no silence of its own ends it first.
	if afterSec*1000 < assistantCalleeByeMs {
		problems = append(problems, fmt.Sprintf("%s: script %q talks for at least %.0f s, less than the callee's %d s", cs.ID, s.Name, afterSec, assistantCalleeByeMs/1000))
	}
	return problems
}

// scriptDiffProblems holds the two scripts to one difference: the words of
// the callee's repeat turn.
func scriptDiffProblems(a, c *mockprovider.Script) []string {
	if len(a.Steps) != len(c.Steps) {
		return []string{fmt.Sprintf("scripts %q and %q have %d and %d steps; they must differ only in callee turn %d", a.Name, c.Name, len(a.Steps), len(c.Steps), assistantRepeatTurn)}
	}
	var problems []string
	heard := 0
	for i := range a.Steps {
		sa, sb := a.Steps[i], c.Steps[i]
		if sa.Op == mockprovider.OpHear {
			heard++
		}
		ja, _ := json.Marshal(sa)
		jb, _ := json.Marshal(sb)
		same := string(ja) == string(jb)
		switch {
		case sa.Op == mockprovider.OpHear && heard == assistantRepeatTurn:
			if sb.Op != mockprovider.OpHear || sa.Text == sb.Text || sa.AfterSec != sb.AfterSec {
				problems = append(problems, fmt.Sprintf("step %d: callee turn %d must be words of its own in each script, at the same time", i, heard))
			}
		case !same:
			problems = append(problems, fmt.Sprintf("step %d: scripts %q and %q differ (%s, %s); they must differ only in callee turn %d", i, a.Name, c.Name, ja, jb, assistantRepeatTurn))
		}
	}
	return problems
}

// LeadSeen is a lead the driver read on an attempt while its call was up: the
// time since the campaign started, and the intent ("" while none).
type LeadSeen struct {
	AfterStartMs int64  `json:"afterStartMs"`
	Intent       string `json:"intent"`
}

// AssistantCallMeasure is what the run measured on one call.
type AssistantCallMeasure struct {
	Case string `json:"case"`
	// AnswerToEndMs is the 200 OK to the BYE on the simulator's monotonic
	// clock; AnswerToEndWallMs the same two stamps on its wall clock.
	AnswerToEndMs     float64 `json:"answerToEndMs"`
	AnswerToEndWallMs float64 `json:"answerToEndWallMs"`
	EndedBy           string  `json:"endedBy"`
	// LeadsSeen is every change of the attempt's lead the driver read while
	// the call was up; FinalLead the attempt's lead at the end.
	LeadsSeen []LeadSeen `json:"leadsSeen"`
	FinalLead string     `json:"finalLead"`
}

// AssistantReport is what a run writes to report.json.
type AssistantReport struct {
	Scenario    string    `json:"scenario"`
	Passed      bool      `json:"passed"`
	StartedAt   time.Time `json:"startedAt"`
	FinishedAt  time.Time `json:"finishedAt"`
	DurationSec float64   `json:"durationSec"`
	DialForm    string    `json:"dialForm"`
	Timeline    []string  `json:"timeline"`

	Campaign api.Campaign             `json:"campaign"`
	Attempts []api.CampaignAttempt    `json:"attempts"`
	Contacts []api.CampaignContact    `json:"contacts"`
	CDRs     []api.CDR                `json:"cdrs"`
	Dialogs  []calleesim.DialogRecord `json:"dialogs"`
	// Counters are the application's counters this case reads, as they moved
	// over the run, by label set.
	Counters map[string]map[string]float64 `json:"counters"`
	Mock     mockStatsDelta                `json:"mock"`
	Calls    []AssistantCallMeasure        `json:"calls"`
	Checks   CheckList                     `json:"checks"`
	Failures []string                      `json:"failures"`
}

// mockStatsDelta is how the mock provider's counters moved over the run.
type mockStatsDelta struct {
	Sessions, ToolCalls, ToolResults, ScriptsFailed, Unmatched int64
}

// assistantCall is one contact's part of the observation.
type assistantCall struct {
	Case     Case
	Key      string
	Attempts []api.CampaignAttempt
	Contact  *api.CampaignContact
	CDRs     []api.CDR
	Dialogs  []calleesim.DialogRecord
	Leads    []LeadSeen
}

// assistantObservation is everything the assertions read.
type assistantObservation struct {
	DID       api.DID
	Assistant assistantCall
	Control   assistantCall
	// Unexpected is the simulator's unexpected dialogs over the run.
	Unexpected int
	// Shape and Machine are the counters' movement over the run, by label set
	// (labelKey); ShapeTotal and MachineTotal over every label.
	Shape, Machine           map[string]float64
	ShapeTotal, MachineTotal float64
	Mock                     mockStatsDelta
}

// counterKey is the label set of a counter series as labelKey writes it,
// with the provider label left out (it is the deployment's).
func counterKey(l map[string]string) string {
	m := map[string]string{}
	for k, v := range l {
		if k != "provider" {
			m[k] = v
		}
	}
	return labelKey(m)
}

// counterMoves is how each series of name moved between two scrapes, by
// counterKey, and in total.
func counterMoves(before, after Metrics, name string) (map[string]float64, float64) {
	out := map[string]float64{}
	var total float64
	for _, s := range after[name] {
		out[counterKey(s.Labels)] += s.Value
		total += s.Value
	}
	for _, s := range before[name] {
		out[counterKey(s.Labels)] -= s.Value
		total -= s.Value
	}
	for k, v := range out {
		if v == 0 {
			delete(out, k)
		}
	}
	return out, total
}

// answerToEnd is the dialog's 200 OK to its end, on the simulator's
// monotonic clock and on its wall clock; ok is false when either is missing.
func answerToEnd(d calleesim.DialogRecord) (mono, wall float64, ok bool) {
	if d.Final == nil || d.End == nil {
		return 0, 0, false
	}
	return d.End.AfterInviteMs - d.Final.AfterInviteMs, float64(d.End.At.Sub(d.Final.SentAt).Milliseconds()), true
}

func leadOf(p *api.CampaignLeadIntent) string {
	if p == nil {
		return ""
	}
	return string(*p)
}

func isInterest(lead string) bool { return lead == "HIGH" || lead == "MEDIUM" }

// assessAssistant makes every assertion of the case. Durations are read on
// the simulator's monotonic clock (README, "Clocks"); the leads and the
// counters are read through the API and the metrics, on no clock.
func assessAssistant(o assistantObservation) (CheckList, []AssistantCallMeasure) {
	var col collector
	col.that(o.DID.Language == assistantLanguage, "the campaign's DID speaks %s, the only language the rule judges (%q)", assistantLanguage, o.DID.Language)

	var measures []AssistantCallMeasure
	for _, call := range []assistantCall{o.Assistant, o.Control} {
		isAssistant := call.Case.ID == AssistantRepeats.ID
		id := call.Case.ID
		m := AssistantCallMeasure{Case: id, LeadsSeen: call.Leads}

		// What the attempt and its CDR must say: the assistant's call is
		// MACHINE_ANSWERED and marked CUSTOMER_PLAYING_ASSISTANT, the
		// control's ANSWERED and unmarked.
		var want Step
		if len(call.Case.Steps) > 0 {
			want = call.Case.Steps[0]
		}
		col.that(len(call.Attempts) == 1, "%s: one attempt (%d)", id, len(call.Attempts))
		var att api.CampaignAttempt
		if len(call.Attempts) > 0 {
			att = call.Attempts[0]
		}
		col.that(att.State == attemptFinished && outcomeOf(att) == want.Outcome, "%s: the attempt is FINISHED and %s (%s, %s)", id, want.Outcome, att.State, outcomeOf(att))

		col.that(len(call.Dialogs) == 1, "%s: the callee saw exactly 1 INVITE for %s (%d)", id, call.Key, len(call.Dialogs))
		if len(call.Dialogs) == 1 {
			d := call.Dialogs[0]
			col.that(d.Final != nil && d.Final.Status == 200 && d.AckAt != nil, "%s: the callee answered with 200 and was acknowledged (%s)", id, finalText(d))
			mono, wall, ok := answerToEnd(d)
			m.AnswerToEndMs, m.AnswerToEndWallMs = mono, wall
			if d.End != nil {
				m.EndedBy = d.End.By
			}
			if isAssistant {
				col.that(ok && d.End.By == calleesim.EndedByCaller && d.End.Method == calleesim.EndedWithBye,
					"%s: the platform hung up the assistant's call with a BYE, not the callee (%s)", id, endText(d))
				col.that(ok && mono > 0 && mono <= assistantEndBoundMs,
					"%s: the call ended %.1f s after the answer, within %d s, where the callee's own BYE comes at %d s (monotonic; %.1f s as wall-clock stamps)",
					id, mono/1000, assistantEndBoundMs/1000, assistantCalleeByeMs/1000, wall/1000)
			} else {
				col.that(ok && d.End.By == calleesim.EndedByCallee && d.End.Method == calleesim.EndedWithBye,
					"%s: the control ran until the callee hung up (%s)", id, endText(d))
				col.that(ok && mono >= assistantCalleeByeMs-assistantByeTolerance && mono <= assistantCalleeByeMs+assistantByeTolerance,
					"%s: the control lasted %.1f s, the callee's own %d s (within %.0f s; monotonic; %.1f s as wall-clock stamps)",
					id, mono/1000, assistantCalleeByeMs/1000, assistantByeTolerance/1000, wall/1000)
			}
		}

		// The lead: both scripts record MEDIUM before the fourth turn. The
		// driver saw it on the attempt while the call was up, so it was
		// stored; the assistant's is withdrawn by the rule, the control's
		// kept.
		sawInterest := false
		for _, l := range call.Leads {
			if l.Intent == assistantLead {
				sawInterest = true
			}
		}
		col.that(sawInterest, "%s: the script's record_lead %s was stored on the attempt during the call (leads read: %s)", id, assistantLead, leadsText(call.Leads))
		m.FinalLead = leadOf(att.LeadIntent)
		contactLead := ""
		if call.Contact != nil {
			contactLead = leadOf(call.Contact.LeadIntent)
		}
		var cdrLead string
		col.that(len(call.CDRs) == 1, "%s: one CDR for the attempt (%d)", id, len(call.CDRs))
		if len(call.CDRs) == 1 {
			cdr := call.CDRs[0]
			cdrLead = leadOf(cdr.LeadIntent)
			col.that(cdr.Status == api.CDRStatusANSWERED, "%s: the CDR is ANSWERED (%s)", id, cdr.Status)
			col.that(deref(cdr.Language) == assistantLanguage, "%s: the CDR's language is %s (%s)", id, assistantLanguage, deref(cdr.Language))
			kind, present := machineKindOf(cdr)
			if want.MachineKind != "" {
				col.that(kind == want.MachineKind, "%s: the CDR carries the bot's machine mark, userData.%s %s (%q)", id, userDataMachineKind, want.MachineKind, kind)
			} else {
				col.that(!present, "%s: the CDR carries no machine mark (userData.%s %q)", id, userDataMachineKind, kind)
			}
		}
		if isAssistant {
			col.that(len(call.Attempts) == 1 && !isInterest(m.FinalLead),
				"%s: the attempt's lead is neither HIGH nor MEDIUM at the end (%s)", id, orNone(m.FinalLead))
			col.that(call.Contact != nil && !isInterest(contactLead),
				"%s: the contact's lead is neither HIGH nor MEDIUM (%s)", id, orNone(contactLead))
			col.that(len(call.CDRs) == 1 && !isInterest(cdrLead),
				"%s: the CDR's lead is neither HIGH nor MEDIUM (%s)", id, orNone(cdrLead))
		} else {
			col.that(m.FinalLead == assistantLead, "%s: the control's attempt keeps its %s lead (%s)", id, assistantLead, orNone(m.FinalLead))
			col.that(contactLead == assistantLead, "%s: the control's contact keeps its %s lead (%s)", id, assistantLead, orNone(contactLead))
		}
		measures = append(measures, m)
	}

	// The counters: the assistant's call, and only it, was recognised by
	// the repetition and ended, and marked by this rule, not by wording.
	repetition := labelKey(map[string]string{"outcome": "ENDED", "rule": "REPETITION"})
	col.that(o.Shape[repetition] == 1 && o.ShapeTotal == 1,
		"%s{rule=\"REPETITION\",outcome=\"ENDED\"} moved by 1, and by 1 over every label: the control was not recognised (%s)",
		MetricAssistantShapeCalls, movesText(o.Shape))
	playing := labelKey(map[string]string{"category": machineKindCustomerPlayingAssistant})
	col.that(o.Machine[playing] == 1 && o.MachineTotal == 1,
		"%s{category=\"%s\"} moved by 1, and by 1 over every category: neither call was marked by wording (%s)",
		MetricMachineAnsweredCalls, machineKindCustomerPlayingAssistant, movesText(o.Machine))

	// The mock: both scripts ran and recorded their lead.
	col.that(o.Mock.Sessions == 2 && o.Mock.Unmatched == 0 && o.Mock.ScriptsFailed == 0,
		"the mock provider opened 2 sessions, each claimed by a script, none failed (%d sessions, %d unmatched, %d failed)",
		o.Mock.Sessions, o.Mock.Unmatched, o.Mock.ScriptsFailed)
	col.that(o.Mock.ToolCalls == 2 && o.Mock.ToolResults == 2, "the mock made 2 tool calls and got 2 results (%d, %d)", o.Mock.ToolCalls, o.Mock.ToolResults)
	col.that(o.Unexpected == 0, "no unexpected dialog at the callee (%d)", o.Unexpected)
	return CheckList{Checks: nonNil(col.checks), Failures: nonNil(col.failures)}, measures
}

func orNone(lead string) string {
	if lead == "" {
		return "absent"
	}
	return lead
}

func leadsText(ls []LeadSeen) string {
	if len(ls) == 0 {
		return "none"
	}
	parts := make([]string, len(ls))
	for i, l := range ls {
		parts[i] = fmt.Sprintf("%s at +%.1f s", orNone(l.Intent), float64(l.AfterStartMs)/1000)
	}
	return strings.Join(parts, ", ")
}

func movesText(m map[string]float64) string {
	if len(m) == 0 {
		return "no series moved"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("{%s} %+.0f", strings.TrimSuffix(k, ","), m[k])
	}
	return strings.Join(parts, " ")
}

type assistantRun struct {
	cfg   CampaignConfig
	c     *httpc
	rep   *AssistantReport
	start time.Time
}

func (r *assistantRun) note(format string, args ...any) {
	r.rep.Timeline = append(r.rep.Timeline, fmt.Sprintf("%s  %s", time.Now().UTC().Format("15:04:05.000"), fmt.Sprintf(format, args...)))
}

// RunAssistant runs the case against an application as `e2e.sh up` started
// it. It writes report.json to cfg.OutDir and returns the report, with an
// error when the run was refused, could not proceed, or an assertion failed.
func RunAssistant(ctx context.Context, cfg CampaignConfig) (*AssistantReport, error) {
	cfg.Cases, cfg.Regions = AssistantCases, []Region{AssistantRegion}
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return nil, err
	}
	providerScenario, err := mockprovider.LoadScenario(cfg.ProviderScenarioFile)
	if err != nil {
		return nil, err
	}
	if err := checkAssistantScripts(providerScenario); err != nil {
		return nil, err
	}
	pre, err := preflight(ctx, cfg, "e2e-assistant", campaignScopes)
	if err != nil {
		return nil, err
	}
	run := &assistantRun{cfg: cfg, c: pre.c}
	run.rep = &AssistantReport{
		Scenario: AssistantScenarioID, StartedAt: time.Now().UTC(), DialForm: string(pre.form),
		Attempts: []api.CampaignAttempt{}, Contacts: []api.CampaignContact{}, CDRs: []api.CDR{},
		Dialogs: []calleesim.DialogRecord{}, Counters: map[string]map[string]float64{},
	}
	keys := map[string]string{}
	for _, cs := range AssistantCases {
		keys[cs.ID] = AssistantRegion.DialKey(cs, pre.form)
	}
	var chk CheckList
	obs, runErr := run.run(ctx, keys)
	if runErr == nil {
		var ms []AssistantCallMeasure
		chk, ms = assessAssistant(obs)
		run.rep.Calls = ms
		for _, m := range ms {
			run.note("%s: answer to BYE %.1f s (monotonic; %.1f s wall), ended by %s; leads read %s; final lead %s",
				m.Case, m.AnswerToEndMs/1000, m.AnswerToEndWallMs/1000, m.EndedBy, leadsText(m.LeadsSeen), orNone(m.FinalLead))
		}
	}

	rep := run.rep
	rep.FinishedAt = time.Now().UTC()
	rep.DurationSec = rep.FinishedAt.Sub(rep.StartedAt).Seconds()
	rep.Checks = chk
	rep.Failures = append([]string{}, chk.Failures...)
	if runErr != nil {
		rep.Failures = append(rep.Failures, runIncomplete+runErr.Error())
	}
	rep.Passed = len(rep.Failures) == 0
	if err := writeJSON(filepath.Join(cfg.OutDir, "report.json"), rep); err != nil && runErr == nil {
		runErr = err
	}
	if runErr != nil {
		return rep, runErr
	}
	if !rep.Passed {
		return rep, fmt.Errorf("%d assertion(s) failed: %s", len(rep.Failures), strings.Join(rep.Failures, "; "))
	}
	return rep, nil
}

func (r *assistantRun) run(ctx context.Context, keys map[string]string) (assistantObservation, error) {
	var obs assistantObservation
	reg := AssistantRegion

	// The simulator plays a number's n-th behaviour on its n-th INVITE: one
	// that has seen these numbers would play nothing for them.
	before, err := r.simulator(ctx)
	if err != nil {
		return obs, err
	}
	for id, key := range keys {
		if n := countDialogs(before, key); n > 0 {
			return obs, fmt.Errorf("the simulator has already seen %d INVITE(s) for %s (%s); restart it (deploy/e2e/e2e.sh assistant does)", n, key, id)
		}
	}
	base, unexpectedBase := len(before.Dialogs), before.UnexpectedCount
	metricsBefore, err := scrapeMetrics(ctx, r.c.client, r.cfg.MetricsURL)
	if err != nil {
		return obs, err
	}
	mockBefore, err := providerStats(ctx, r.c, r.cfg.MockProvider)
	if err != nil {
		return obs, err
	}

	number := fmt.Sprintf("95%06d", rand.IntN(1_000_000))
	lang := assistantLanguage
	did, err := r.c.publishFlowAndDIDWith(ctx, r.cfg.FlowFile, "e2e-assistant-"+number, "e2e assistant "+number,
		api.DIDWrite{Number: number, Language: &lang})
	if err != nil {
		return obs, err
	}
	obs.DID = did

	maxConcurrent, ring, attempts := len(AssistantCases), assistantRingSec, 1
	cc := reg.CountryCode
	var camp api.Campaign
	if err := r.c.do(ctx, http.MethodPost, "/campaigns", api.CampaignWrite{
		Name:               "e2e assistant " + did.Number,
		DIDID:              did.ID,
		TimeZone:           reg.TimeZone,
		CallingWindow:      api.CampaignCallingWindow{Days: allDays, Ranges: []api.CampaignTimeRange{{Start: "00:00", End: "24:00"}}},
		MaxConcurrent:      &maxConcurrent,
		RingTimeoutSec:     &ring,
		DefaultCountryCode: &cc,
		RetryPolicy:        &api.CampaignRetryPolicyWrite{MaxAttempts: &attempts},
	}, &camp, http.StatusCreated); err != nil {
		return obs, fmt.Errorf("create campaign: %w", err)
	}
	r.rep.Campaign = camp
	id := camp.ID.String()
	isSettled := false
	defer func() {
		if !isSettled {
			r.cancel(context.WithoutCancel(ctx), id)
		}
	}()
	rows := make([]api.CampaignContactRow, 0, len(AssistantCases))
	for _, cs := range AssistantCases {
		rows = append(rows, api.CampaignContactRow{Number: reg.Number(cs), Slots: &map[string]string{ScriptSlot: cs.Script}})
	}
	var imp api.CampaignImportResult
	if err := r.c.do(ctx, http.MethodPost, "/campaigns/"+id+"/contacts", api.CampaignContactsImport{Contacts: rows}, &imp, http.StatusOK); err != nil {
		return obs, fmt.Errorf("import the contacts: %w", err)
	}
	if imp.Imported != len(rows) || imp.Rejected != 0 || imp.Duplicates != 0 {
		return obs, fmt.Errorf("import: %d imported, %d duplicates, %d rejected of %d rows", imp.Imported, imp.Duplicates, imp.Rejected, len(rows))
	}
	if err := r.c.do(ctx, http.MethodPost, "/campaigns/"+id+"/start", nil, nil, http.StatusOK); err != nil {
		return obs, fmt.Errorf("start the campaign: %w", err)
	}
	r.start = time.Now()
	r.note("started campaign %s on DID %s (language %s, flow %s) for %s (%s) and %s (%s)", id, did.Number, did.Language,
		filepath.Base(r.cfg.FlowFile), reg.Number(AssistantRepeats), AssistantRepeats.Script, reg.Number(AssistantControl), AssistantControl.Script)

	// While the calls are up, read the attempts often enough to see the lead
	// the scripts store before the rule withdraws the assistant's.
	leads := map[string][]LeadSeen{}
	deadline := time.Now().Add(r.cfg.Wait)
	for {
		atts, err := r.attempts(ctx, id)
		if err != nil {
			return obs, err
		}
		finished := 0
		for _, a := range atts {
			lead := leadOf(a.LeadIntent)
			seen := leads[a.Number]
			if len(seen) == 0 || seen[len(seen)-1].Intent != lead {
				leads[a.Number] = append(seen, LeadSeen{AfterStartMs: time.Since(r.start).Milliseconds(), Intent: lead})
				r.note("%s: attempt %s, lead %s", a.Number, a.State, orNone(lead))
			}
			if a.State == attemptFinished {
				finished++
			}
		}
		if len(atts) == len(AssistantCases) && finished == len(atts) {
			r.note("both attempts finished")
			break
		}
		if time.Now().After(deadline) {
			return obs, fmt.Errorf("the attempts did not finish within %s (%d attempts, %d finished)", r.cfg.Wait, len(atts), finished)
		}
		if err := sleep(ctx, assistantPollEvery); err != nil {
			return obs, err
		}
	}

	// The CDRs, then a pause for a late revision.
	cdrDeadline := time.Now().Add(assistantCDRBound)
	for {
		cdrs, err := r.cdrs(ctx, id)
		if err != nil {
			return obs, err
		}
		if len(cdrs) >= len(AssistantCases) {
			break
		}
		if time.Now().After(cdrDeadline) {
			return obs, fmt.Errorf("%d CDR(s) for the campaign within %s of the attempts finishing, want %d", len(cdrs), assistantCDRBound, len(AssistantCases))
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return obs, err
		}
	}
	if err := sleep(ctx, assistantSettle); err != nil {
		return obs, err
	}
	atts, err := r.attempts(ctx, id)
	if err != nil {
		return obs, err
	}
	cts, err := r.contacts(ctx, id)
	if err != nil {
		return obs, err
	}
	cdrs, err := r.cdrs(ctx, id)
	if err != nil {
		return obs, err
	}
	post, err := r.simulator(ctx)
	if err != nil {
		return obs, err
	}
	obs.Unexpected = post.UnexpectedCount - unexpectedBase
	var dialogs []calleesim.DialogRecord
	if base <= len(post.Dialogs) {
		dialogs = post.Dialogs[base:]
	}

	// The counters move as the call ends; give them a moment to show it.
	var metricsAfter Metrics
	mDeadline := time.Now().Add(assistantMetricsBound)
	for {
		if metricsAfter, err = scrapeMetrics(ctx, r.c.client, r.cfg.MetricsURL); err != nil {
			return obs, err
		}
		if _, total := counterMoves(metricsBefore, metricsAfter, MetricAssistantShapeCalls); total >= 1 || time.Now().After(mDeadline) {
			break
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return obs, err
		}
	}
	obs.Shape, obs.ShapeTotal = counterMoves(metricsBefore, metricsAfter, MetricAssistantShapeCalls)
	obs.Machine, obs.MachineTotal = counterMoves(metricsBefore, metricsAfter, MetricMachineAnsweredCalls)
	r.rep.Counters[MetricAssistantShapeCalls], r.rep.Counters[MetricMachineAnsweredCalls] = obs.Shape, obs.Machine

	mockAfter, err := providerStats(ctx, r.c, r.cfg.MockProvider)
	if err != nil {
		return obs, err
	}
	obs.Mock = mockStatsDelta{
		Sessions: mockAfter.Total - mockBefore.Total, ToolCalls: mockAfter.ToolCalls - mockBefore.ToolCalls,
		ToolResults: mockAfter.ToolResults - mockBefore.ToolResults, ScriptsFailed: mockAfter.ScriptsFailed - mockBefore.ScriptsFailed,
		Unmatched: mockAfter.Unmatched - mockBefore.Unmatched,
	}
	r.rep.Mock = obs.Mock

	for _, cs := range AssistantCases {
		n := reg.Number(cs)
		call := assistantCall{Case: cs, Key: keys[cs.ID], Leads: leads[n]}
		for _, a := range atts {
			if a.Number == n {
				call.Attempts = append(call.Attempts, a)
			}
		}
		for i := range cts {
			if cts[i].Number == n {
				ct := cts[i]
				call.Contact = &ct
			}
		}
		for _, cdr := range cdrs {
			for _, a := range call.Attempts {
				if cdr.CallID == a.CallID {
					call.CDRs = append(call.CDRs, cdr)
				}
			}
		}
		for _, d := range dialogs {
			if d.Number == call.Key {
				call.Dialogs = append(call.Dialogs, d)
			}
		}
		if cs.ID == AssistantRepeats.ID {
			obs.Assistant = call
		} else {
			obs.Control = call
		}
	}
	isSettled = true
	r.rep.Attempts, r.rep.Contacts, r.rep.CDRs = atts, cts, cdrs
	r.rep.Dialogs = append(r.rep.Dialogs, obs.Assistant.Dialogs...)
	r.rep.Dialogs = append(r.rep.Dialogs, obs.Control.Dialogs...)
	return obs, nil
}

func (r *assistantRun) cancel(ctx context.Context, id string) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := r.c.do(cctx, http.MethodPost, "/campaigns/"+id+"/cancel", nil, nil, http.StatusOK, http.StatusConflict); err != nil {
		r.note("cancel campaign %s: %v", id, err)
		return
	}
	r.note("cancelled campaign %s", id)
}

func (r *assistantRun) attempts(ctx context.Context, id string) ([]api.CampaignAttempt, error) {
	var l api.CampaignAttemptList
	if err := r.c.do(ctx, http.MethodGet, "/campaigns/"+id+"/attempts?limit=100", nil, &l, http.StatusOK); err != nil {
		return nil, fmt.Errorf("list attempts: %w", err)
	}
	sort.SliceStable(l.Items, func(i, j int) bool { return l.Items[i].StartedAt.Before(l.Items[j].StartedAt) })
	return l.Items, nil
}

func (r *assistantRun) contacts(ctx context.Context, id string) ([]api.CampaignContact, error) {
	var l api.CampaignContactList
	if err := r.c.do(ctx, http.MethodGet, "/campaigns/"+id+"/contacts?limit=100", nil, &l, http.StatusOK); err != nil {
		return nil, fmt.Errorf("list contacts: %w", err)
	}
	return l.Items, nil
}

func (r *assistantRun) cdrs(ctx context.Context, id string) ([]api.CDR, error) {
	var l api.CDRList
	if err := r.c.do(ctx, http.MethodGet, "/cdrs?limit=200&campaignId="+id, nil, &l, http.StatusOK); err != nil {
		return nil, fmt.Errorf("list cdrs: %w", err)
	}
	return l.Items, nil
}

func (r *assistantRun) simulator(ctx context.Context) (calleesim.Report, error) {
	var rep calleesim.Report
	if err := r.c.getJSON(ctx, r.cfg.CalleeSim+"/report", &rep); err != nil {
		return rep, fmt.Errorf("simulator report: %w", err)
	}
	return rep, nil
}
