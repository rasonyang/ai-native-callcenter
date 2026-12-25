// SPDX-License-Identifier: Apache-2.0

package leadjudge

// The evaluation set for the lead judge (#661, "Test data and verification"):
// synthetic transcripts written for these tests, never taken from a
// deployment, each with the verdict expected of it. TestEvalSetIsWellFormed
// always runs; TestEvalLive measures a real model on demand.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/textllm"
)

// evalCase is one file entry. Turns are "B: text" (the bot), "C: text" (the
// callee) and "T: name args" (a tool call, which the judge must never see).
// BotSec, optional, is the CDR's time with the bot, which the job reads with
// the judgement. DecidedBy, optional, is the code path that must decide the
// case without the model: "REPETITION" or "SHAPE"; absent, the model decides
// it (or the code's NO_EVIDENCE, for a call with no callee words or only
// sounds). Type is the case's kind; "assistant_repeat" (a call assistant that
// plays the customer and says a long sentence again word for word),
// "assistant_near_repeat" (one whose repeat differs by a character or two) and
// "assistant" (one with no repeat) are call assistants, and "person" is a real
// person.
type evalCase struct {
	ID   string `json:"id"`
	Lang string `json:"lang"`
	Type string `json:"type"`
	Lead struct {
		Intent campaign.LeadIntent `json:"intent"`
		Notes  string              `json:"notes"`
	} `json:"lead"`
	BotSec    int                  `json:"botSec,omitempty"`
	DecidedBy string               `json:"decidedBy,omitempty"`
	Turns     []string             `json:"turns"`
	Expect    campaign.LeadVerdict `json:"expect"`
}

// The paths that decide a case: the two code decisions a case may name in
// DecidedBy, the model, and the code's NO_EVIDENCE.
const (
	pathRepetition = "REPETITION"
	pathShape      = "SHAPE"
	pathModel      = "MODEL"
	pathNoEvidence = "NO_EVIDENCE"
)

// pathOf names the path that decided a call: the model when a request was
// made, else the code decision whose reason was written. Empty is none of
// them (NOT_JUDGED without a request).
func pathOf(in []line, lang string, v campaign.LeadVerdict, reason string, requests int) string {
	switch {
	case requests > 0:
		return pathModel
	case v == campaign.VerdictNoEvidence:
		return pathNoEvidence
	case v != campaign.VerdictMachine:
		return ""
	}
	turns := calleeTurns(in, lang)
	if times, _ := repetition(turns); times >= 2 && reason == repetitionReason(lang, times) {
		return pathRepetition
	}
	if ok, t, q, m, s := hasAssistantShape(turns, lang); ok && reason == shapeReason(lang, t, q, m, s) {
		return pathShape
	}
	return ""
}

// The kinds of case TestEvalSetIsWellFormed holds to their shape.
const (
	evalAssistantNearRepeat = "assistant_near_repeat"
	evalAssistant           = "assistant"
	evalPerson              = "person"
)

// isAssistant reports whether the case is a call assistant that plays the
// customer.
func (c evalCase) isAssistant() bool { return strings.HasPrefix(c.Type, evalAssistant) }

// hasNoLead reports whether the flow recorded no lead on the case (#791).
func (c evalCase) hasNoLead() bool { return !campaign.IsLeadJudgeable(c.Lead.Intent) }

func loadEvalCases(t *testing.T) []evalCase {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "eval", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no evaluation files: %v", err)
	}
	var all []evalCase
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var cases []evalCase
		if err := json.Unmarshal(raw, &cases); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		all = append(all, cases...)
	}
	return all
}

// transcript turns the case into ledger rows, tool calls included.
func (c evalCase) transcript(t *testing.T) []store.TranscriptLine {
	t.Helper()
	var lines []store.TranscriptLine
	for i, turn := range c.Turns {
		who, said, ok := strings.Cut(turn, ": ")
		if !ok {
			t.Fatalf("%s turn %d: %q has no speaker", c.ID, i, turn)
		}
		switch who {
		case "B":
			lines = append(lines, bot(said))
		case "C":
			lines = append(lines, callee(said))
		case "T":
			name, args, _ := strings.Cut(said, " ")
			lines = append(lines,
				store.TranscriptLine{Speaker: store.SpeakerBot, Kind: store.TranscriptKindToolCall,
					Content: map[string]any{"name": name, "args": args}},
				store.TranscriptLine{Speaker: store.SpeakerBot, Kind: store.TranscriptKindToolResult,
					Content: map[string]any{"name": name, "output": `{"ok":"1"}`}})
		default:
			t.Fatalf("%s turn %d: unknown speaker %q", c.ID, i, who)
		}
	}
	return lines
}

// fake is the fake store holding one case.
func (c evalCase) fake(t *testing.T, deadlineIn time.Duration) *fakeStore {
	st := newFakeStore(c.Lead.Intent, c.Lang, deadlineIn, c.transcript(t)...)
	st.j.LeadNotes, st.j.BotSec = c.Lead.Notes, c.BotSec
	return st
}

// The set covers what the issues' test lists ask for (#661, #741), in both
// languages, and every case can be judged: a valid lead and verdict, a
// transcript that renders, tool rows that never reach the prompt, a call with
// no callee words decided in code, and each case decided by the path it names
// (DecidedBy) in the production decision. No person is decided in code, and
// the model still has call assistants to judge in both languages.
func TestEvalSetIsWellFormed(t *testing.T) {
	t.Parallel()
	cases := loadEvalCases(t)
	seen := map[string]bool{}
	byLang := map[string]map[campaign.LeadVerdict]int{"zh": {}, "en": {}}
	modelAssistants := map[string]int{}
	noLead := map[string]int{}
	for _, c := range cases {
		if seen[c.ID] {
			t.Errorf("%s: duplicate id", c.ID)
		}
		seen[c.ID] = true
		if byLang[c.Lang] == nil {
			t.Errorf("%s: language %q is neither zh nor en", c.ID, c.Lang)
			continue
		}
		if c.hasNoLead() {
			// #791: a call that recorded none, asked whether the callee agreed.
			if c.Lead.Intent != campaign.LeadNone || c.Lead.Notes != "" || !strings.Contains(c.ID, "-nolead-") {
				t.Errorf("%s: a no-lead case has intent NONE, no notes and a -nolead- id, got %q %q", c.ID, c.Lead.Intent, c.Lead.Notes)
			}
			noLead[c.Lang+"/"+string(c.Expect)]++
		} else if !campaign.IsLeadJudgeable(c.Lead.Intent) {
			t.Errorf("%s: lead %q is not one a judge reads", c.ID, c.Lead.Intent)
		}
		valid := false
		for _, v := range modelVerdicts {
			valid = valid || v == c.Expect
		}
		if !valid {
			t.Errorf("%s: expected verdict %q is not one the model may give", c.ID, c.Expect)
		}
		byLang[c.Lang][c.Expect]++

		in := inputOf(c.transcript(t))
		if !hasCallee(in) {
			if c.Expect != campaign.VerdictNoEvidence {
				t.Errorf("%s: no callee line, so NO_EVIDENCE in code, but %s is expected", c.ID, c.Expect)
			}
			st := c.fake(t, time.Minute)
			llm := &fakeLLM{replies: []func(context.Context) (string, error){says(`{"verdict":"CONFIRMED"}`)}}
			v, _, n := newTestService(st, llm).decide(context.Background(), quiet(), st.j)
			if v != campaign.VerdictNoEvidence || n != 0 {
				t.Errorf("%s: decided %s with %d requests, want NO_EVIDENCE with none", c.ID, v, n)
			}
			continue
		}
		lang := languageOf(c.Lang, in)
		facts := factsOf(calleeTurns(in, lang), lang, c.BotSec)
		if c.Type == evalAssistantNearRepeat && !facts.isNearRepeat {
			t.Errorf("%s: the facts carry no near repeat", c.ID)
		}
		if c.isAssistant() && (c.Expect != campaign.VerdictMachine || c.BotSec < 110 || c.BotSec > 130) {
			t.Errorf("%s: an assistant case expects %s over %d s, want MACHINE over 110 to 130 s", c.ID, c.Expect, c.BotSec)
		}
		if c.Type == evalPerson && (c.Expect == campaign.VerdictMachine || c.BotSec <= 0 || c.BotSec >= 110) {
			t.Errorf("%s: a person case expects %s over %d s, want a person's verdict over a shorter call", c.ID, c.Expect, c.BotSec)
		}

		// The production decision, with a model that would answer UNDECIDED:
		// the path it took must be the one the case names.
		st := c.fake(t, time.Minute)
		llm := &fakeLLM{replies: []func(context.Context) (string, error){says(`{"verdict":"UNDECIDED"}`)}}
		v, reason, n := newTestService(st, llm).decide(context.Background(), quiet(), st.j)
		path := pathOf(in, lang, v, reason, n)
		want := c.DecidedBy
		switch {
		case want != "" && want != pathRepetition && want != pathShape:
			t.Errorf("%s: decidedBy %q is neither %s nor %s", c.ID, want, pathRepetition, pathShape)
		case want == "" && saysOnlySounds(in):
			want = pathNoEvidence
		case want == "":
			want = pathModel
		}
		if path != want {
			t.Errorf("%s: decided by %q (%s, %q, %d requests), want %q", c.ID, path, v, reason, n, want)
		}
		if path != pathModel && v != c.Expect {
			t.Errorf("%s: decided %s in code, but %s is expected", c.ID, v, c.Expect)
		}
		if c.Type == evalPerson && path != pathModel {
			t.Errorf("%s: a person is decided by %s, not by the model", c.ID, path)
		}
		if c.isAssistant() && path == pathModel {
			modelAssistants[c.Lang]++
		}

		system, user, ok := render(in, facts, c.Lead.Intent, c.Lead.Notes, lang, DefaultBudgetChars)
		if !ok {
			t.Errorf("%s: does not render", c.ID)
		}
		// The question follows the declaration: a call with none is never
		// shown a lead to check, and a declared one never gets the other prompt.
		w := wordsFor[lang]
		if c.hasNoLead() != (system == w.noLeadSystem) || c.hasNoLead() == strings.Contains(user, w.leadHeader) {
			t.Errorf("%s: the prompt does not match the case's declared lead %q", c.ID, c.Lead.Intent)
		}
		if c.BotSec > 0 && !strings.Contains(user, fmt.Sprint(c.BotSec)) {
			t.Errorf("%s: the prompt does not carry the time with the bot", c.ID)
		}
		for _, turn := range c.Turns {
			if tool, isTool := strings.CutPrefix(turn, "T: "); isTool {
				name, args, _ := strings.Cut(tool, " ")
				if strings.Contains(user, name) || strings.Contains(user, args) {
					t.Errorf("%s: the prompt carries the tool row %q", c.ID, tool)
				}
			}
		}
	}
	for lang, counts := range byLang {
		for _, v := range modelVerdicts {
			if counts[v] == 0 {
				t.Errorf("%s: no case expects %s", lang, v)
			}
		}
	}
	for _, lang := range []string{"zh", "en"} {
		for _, v := range modelVerdicts {
			if noLead[lang+"/"+string(v)] == 0 {
				t.Errorf("%s: no no-lead case expects %s", lang, v)
			}
		}
	}
	// Assistants the code rules leave to the model, so the prompt is still
	// measured on them.
	for lang, least := range map[string]int{"zh": 2, "en": 1} {
		if modelAssistants[lang] < least {
			t.Errorf("%s: %d call assistant cases are left to the model, want at least %d", lang, modelAssistants[lang], least)
		}
	}
	for _, id := range []string{
		"clear-yes", "question-then-yes", "polite-refusal", "deferral", "voicemail", "call-assistant",
		"acks-only", "no-callee", "other-script", "agree-then-retract",
		// #741: a call assistant that plays the customer, and the people it
		// must not be confused with.
		"assistant-question-run-1", "assistant-question-run-2", "assistant-repeat-1",
		"person-one-question", "person-three-questions", "person-five-questions", "person-short-repeat",
		// #1065: a callee who asks for a person to call back, and the deferral
		// and the refusal it must not be confused with.
		"callback-asked-first", "callback-interested", "callback-busy", "callback-after-person",
		"busy-call-later", "declined-no-calls", "nolead-callback-asked",
	} {
		for _, lang := range []string{"zh", "en"} {
			if !seen[lang+"-"+id] {
				t.Errorf("the issue's case %s-%s is missing", lang, id)
			}
		}
	}
	for _, id := range []string{
		"zh-assistant-question-run-3", "zh-assistant-repeat-2", "zh-assistant-near-repeat", "zh-person-mid-repeat",
	} {
		if !seen[id] {
			t.Errorf("the issue's case %s is missing", id)
		}
	}
}

// evalResult is one case's outcome against a real model, and the path that
// decided it.
type evalResult struct {
	got      campaign.LeadVerdict
	reason   string
	requests int
	by       string
}

// runEvalCase runs the production decision on the case: the same filtering,
// prompt, budget, parsing and one retry the job makes.
func runEvalCase(t *testing.T, client textllm.Client, c evalCase) evalResult {
	st := c.fake(t, time.Minute)
	s := New(st, client, Config{Timeout: DefaultTimeout * 3, BudgetChars: DefaultBudgetChars}, quiet())
	ctx, cancel := context.WithTimeout(context.Background(), DefaultTimeout*3)
	defer cancel()
	v, reason, n := s.decide(ctx, quiet(), st.j)
	in := inputOf(c.transcript(t))
	return evalResult{got: v, reason: reason, requests: n, by: pathOf(in, languageOf(c.Lang, in), v, reason, n)}
}

func formatEvalRow(c evalCase, r evalResult) string {
	status := "AGREE"
	switch {
	case r.got == campaign.VerdictNotJudged:
		status = "NOT_JUDGED"
	case r.got != c.Expect:
		status = "DIFF"
	}
	return fmt.Sprintf("%-30s %-4s %-12s %-12s %-10s %-11s %d  %s\n", c.ID, c.Lang, c.Expect, r.got, status,
		r.by, r.requests, strings.ReplaceAll(r.reason, "\n", " "))
}
