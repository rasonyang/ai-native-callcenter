// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/mockprovider"
)

// The conversation case of issue #853: one AI outbound call whose callee is a
// list of turns that follow what it heard, on the gateway profile against the
// mock provider in VAD mode (deploy/e2e/provider-vad.conversation.json) and on
// deploy/e2e/flow.greetingcut.json.
//
// The callee answers at 300 ms and then:
//   - BOT_QUIET 500: a 600 ms tone. The mock hears it, cancels nothing (the
//     opening has ended) and answers with a reply that speaks for 4 s and
//     calls no tool;
//   - BOT_SPEAKING 800: a 600 ms tone, which cuts that reply. The mock hears
//     it, cancels the reply being made, and answers with a reply that speaks
//     for 1 s;
//   - BOT_QUIET 500: hangs up.

// ConversationScenarioID names the case in reports.
const ConversationScenarioID = "CV1"

// ConversationNumber is dialled as sent (POST /calls), so the simulator's key
// is the same in every dial form.
const ConversationNumber = "+12025550215"

const (
	conversationFinalAfterMs = 300
	conversationToneMs       = 600
	conversationQuietMs      = 500
	conversationSpeakingMs   = 800
)

// ConversationTexts are the transcripts the mock's VAD script gives the two
// utterances, in order.
var ConversationTexts = []string{"喂？", "好的"}

// ConversationCase is the one call of the case.
type ConversationCase struct {
	ID     string
	Number string
	Callee string
}

// ConversationCases are the calls in the order they are placed.
var ConversationCases = []ConversationCase{
	{
		ID: ConversationScenarioID, Number: ConversationNumber,
		Callee: "says a 600 ms tone after the opening is quiet, cuts the 4 s reply 800 ms in, and hangs up after the 1 s reply",
	},
}

// ConversationFlowSlug names the flow the case publishes.
const ConversationFlowSlug = "e2e-conversation"

// ConversationConfig is what the run needs of its environment: the
// greeting-cut case's, with the conversation flow.
type ConversationConfig = GreetingCutConfig

// ConversationResult is the call's measurements.
type ConversationResult struct {
	Case   ConversationCase          `json:"case"`
	CallID string                    `json:"callId"`
	DID    string                    `json:"did"`
	Runs   []calleesim.AudioRun      `json:"audioRuns"`
	Mock   *mockprovider.SessionStat `json:"mockSession,omitempty"`
	CDR    *api.CDR                  `json:"cdr,omitempty"`
	Dialog *calleesim.DialogRecord   `json:"dialog,omitempty"`
}

// ConversationReport is what a run writes to report.json.
type ConversationReport struct {
	Scenario    string               `json:"scenario"`
	Passed      bool                 `json:"passed"`
	StartedAt   time.Time            `json:"startedAt"`
	FinishedAt  time.Time            `json:"finishedAt"`
	DurationSec float64              `json:"durationSec"`
	DialForm    string               `json:"dialForm"`
	Results     []ConversationResult `json:"results"`
	Timeline    []string             `json:"timeline"`
	Checks      []string             `json:"checks"`
	Failures    []string             `json:"failures"`
}

func intPointer(n int) *int { return &n }

// conversationTurns are the turns the scenario must hold for the callee.
func conversationTurns() []calleesim.Turn {
	return []calleesim.Turn{
		{When: "BOT_QUIET", AfterMs: conversationQuietMs, ToneMs: intPointer(conversationToneMs)},
		{When: "BOT_SPEAKING", AfterMs: conversationSpeakingMs, ToneMs: intPointer(conversationToneMs)},
		{When: "BOT_QUIET", AfterMs: conversationQuietMs, IsHangup: true},
	}
}

// CheckConversationScenario refuses a run whose simulator would not play what
// the case expects.
func CheckConversationScenario(s *calleesim.Scenario) error {
	var problems []string
	list := s.Numbers[ConversationNumber]
	switch {
	case len(list) != 1:
		problems = append(problems, fmt.Sprintf("%s: the scenario has %d behaviours for %s, want 1", ConversationScenarioID, len(list), ConversationNumber))
	default:
		b := list[0]
		if b.Final() != 200 {
			problems = append(problems, fmt.Sprintf("%s: the callee answers %d, want 200", ConversationScenarioID, b.Final()))
		}
		if b.FinalAfterMs != conversationFinalAfterMs {
			problems = append(problems, fmt.Sprintf("%s: the callee answers after %d ms, want %d", ConversationScenarioID, b.FinalAfterMs, conversationFinalAfterMs))
		}
		if len(b.Provisionals) != 1 || b.Provisionals[0].Status != 180 || b.Provisionals[0].AtMs != 100 || b.Provisionals[0].EarlyMedia {
			problems = append(problems, fmt.Sprintf("%s: the callee's provisionals are %+v, want one 180 at 100 ms with no early media", ConversationScenarioID, b.Provisionals))
		}
		if b.Uplink.Kind != calleesim.UplinkTurns || !reflect.DeepEqual(b.Uplink.Turns, conversationTurns()) {
			problems = append(problems, fmt.Sprintf("%s: the uplink is %s %+v, want TURNS %+v", ConversationScenarioID, b.Uplink.Kind, b.Uplink.Turns, conversationTurns()))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("the simulator's scenario does not match the conversation case: %s", strings.Join(problems, "; "))
	}
	return nil
}

// assessConversation makes every assertion about the one call.
func assessConversation(col *collector, d calleesim.DialogRecord, m *mockprovider.SessionStat, cdr *api.CDR) {
	pre := ConversationScenarioID + ": "
	col.that(d.IsExpected && d.Number == ConversationNumber, "%sthe dialog is the scenario's for %s (%q, expected %v)", pre, ConversationNumber, d.Number, d.IsExpected)
	col.that(d.Final != nil && d.Final.Status == 200 && d.AckAt != nil, "%sthe call was answered and acknowledged", pre)
	col.that(d.End != nil, "%sthe dialog ended", pre)
	if d.End == nil {
		return
	}
	col.that(d.End.Method == calleesim.EndedWithBye && d.End.By == calleesim.EndedByCallee,
		"%sthe dialog ended with the callee's BYE (%s %s)", pre, d.End.By, d.End.Method)

	turns := d.Turns
	col.that(len(turns) == 3, "%s%d turn(s) started, want 3", pre, len(turns))
	runs := d.Downlink.AudioRuns
	col.that(len(runs) == 3, "%sthe callee heard %d run(s), want 3: the opening, the 4 s reply and the 1 s reply", pre, len(runs))
	if len(turns) != 3 || len(runs) != 3 {
		return
	}
	const eps = 1e-6

	// 1. The opening's run ended before the first turn fired, by at least
	// 500 ms.
	if gap := turns[0].FiredAfterInviteMs - runs[0].EndAfterInviteMs; gap+eps < conversationQuietMs {
		col.that(false, "%sthe first turn fired %.0f ms after the opening's run ended, before %d ms", pre, gap, conversationQuietMs)
	} else {
		col.that(true, "%sthe first turn fired %.0f ms after the opening's run ended, at least %d ms", pre, gap, conversationQuietMs)
	}

	// 2. The first turn's frames left, and a new run (the reply) began after
	// them.
	firstLeft := turns[0].FirstFrameSentAfterInviteMs != nil && turns[0].LastFrameSentAfterInviteMs != nil
	col.that(firstLeft, "%sthe first turn's frames left (first %v, last %v)", pre, msValue(turns[0].FirstFrameSentAfterInviteMs), msValue(turns[0].LastFrameSentAfterInviteMs))
	if firstLeft {
		col.that(runs[1].StartAfterInviteMs+eps >= *turns[0].LastFrameSentAfterInviteMs,
			"%sthe reply run began at %.0f ms, after the first turn's last frame left at %.0f ms", pre, runs[1].StartAfterInviteMs, *turns[0].LastFrameSentAfterInviteMs)
	}

	// 3. The second turn fired at least 800 ms after that run began.
	if gap := turns[1].FiredAfterInviteMs - runs[1].StartAfterInviteMs; gap+eps < conversationSpeakingMs {
		col.that(false, "%sthe second turn fired %.0f ms after the reply run began, before %d ms", pre, gap, conversationSpeakingMs)
	} else {
		col.that(true, "%sthe second turn fired %.0f ms after the reply run began, at least %d ms", pre, gap, conversationSpeakingMs)
	}

	// 4. That run ended within the greeting-cut case's bound for a cut,
	// counted from the second turn's first sent frame.
	if turns[1].FirstFrameSentAfterInviteMs == nil {
		col.that(false, "%sthe second turn has no first sent frame", pre)
	} else if cut := runs[1].EndAfterInviteMs - *turns[1].FirstFrameSentAfterInviteMs; cut+eps < 0 || cut > greetingCutCutMs {
		col.that(false, "%sthe reply run ended %.0f ms after the second turn's first sent frame, want 0..%d", pre, cut, greetingCutCutMs)
	} else {
		col.that(true, "%sthe reply run ended %.0f ms after the second turn's first sent frame, within %d", pre, cut, greetingCutCutMs)
	}

	// 5. A last run followed, the hang-up turn fired at least 500 ms after
	// its end, and the dialog ended with the callee's BYE.
	lastGap := turns[2].FiredAfterInviteMs - runs[2].EndAfterInviteMs
	if lastGap+eps < conversationQuietMs {
		col.that(false, "%sthe hang-up turn fired %.0f ms after the last run ended, before %d ms", pre, lastGap, conversationQuietMs)
	} else {
		col.that(true, "%sthe hang-up turn fired %.0f ms after the last run ended, at least %d ms", pre, lastGap, conversationQuietMs)
	}
	col.that(d.End.AfterInviteMs+eps >= turns[2].FiredAfterInviteMs,
		"%sthe callee's BYE left at %.0f ms, after the hang-up turn fired at %.0f ms", pre, d.End.AfterInviteMs, turns[2].FiredAfterInviteMs)

	if m == nil {
		col.that(false, "%sthe mock provider has the call's session", pre)
	} else {
		col.that(reflect.DeepEqual(m.VADTexts, ConversationTexts), "%sthe mock heard %q, want %q in order", pre, m.VADTexts, ConversationTexts)
		col.that(int(m.VADCancels) == 1, "%s%d turn(s) were cancelled by speech, want 1", pre, m.VADCancels)
		col.that(len(m.ToolOutputs) == 0, "%sthe mock made %d tool call(s), want none", pre, len(m.ToolOutputs))
	}

	col.that(!cdr.IsContained, "%sthe CDR's isContained is %v, want false: the bot did not end the call, the callee's BYE did", pre, cdr.IsContained)
	endedBy, _ := techString(cdr.Tech, "endedBy")
	col.that(endedBy == "PEER", "%sthe CDR's tech.endedBy is %q, want PEER: the callee ended the call", pre, endedBy)
}

func msValue(v *float64) string {
	if v == nil {
		return "absent"
	}
	return fmt.Sprintf("%.0f ms", *v)
}

type conversationRun struct {
	cfg ConversationConfig
	c   *httpc
	rep *ConversationReport
	col collector
}

func (r *conversationRun) note(format string, args ...any) {
	r.rep.Timeline = append(r.rep.Timeline, fmt.Sprintf("%s  %s", time.Now().UTC().Format("15:04:05.000"), fmt.Sprintf(format, args...)))
}

// RunConversation runs the case against the environment. It writes report.json
// to cfg.OutDir and returns the report, with an error when the run was
// refused, could not proceed, or an assertion failed.
func RunConversation(ctx context.Context, cfg ConversationConfig) (*ConversationReport, error) {
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return nil, err
	}
	composeJSON, err := os.ReadFile(cfg.ComposeConfig)
	if err != nil {
		return nil, fmt.Errorf("read compose config: %w", err)
	}
	if err := CheckComposeConfig(composeJSON); err != nil {
		return nil, err
	}
	form, err := appSetting(composeJSON, "AICC_OUTBOUND_DIAL_FORM")
	if err != nil {
		return nil, err
	}
	if provider, err := appSetting(composeJSON, "AICC_PROVIDER"); err != nil || provider != "gateway" {
		return nil, fmt.Errorf("the application runs AICC_PROVIDER %q (%v); the case needs gateway, an engine that cuts by itself: run make e2e-conversation", provider, err)
	}
	scenario, err := calleesim.LoadScenario(cfg.ScenarioFile)
	if err != nil {
		return nil, err
	}
	if err := CheckConversationScenario(scenario); err != nil {
		return nil, err
	}
	if err := checkSwitch(ctx, cfg.ESLAddr, cfg.ESLPassword); err != nil {
		return nil, err
	}
	c := &httpc{base: cfg.API, client: newClient()}
	if err := waitReady(ctx, c.client, cfg.ReadyURL, cfg.Wait); err != nil {
		return nil, err
	}
	if err := c.signInWithKey(ctx, cfg.Username, cfg.Password, "e2e-conversation", keyScopes); err != nil {
		return nil, err
	}

	run := &conversationRun{cfg: cfg, c: c, rep: &ConversationReport{
		Scenario: ConversationScenarioID, StartedAt: time.Now().UTC(), DialForm: form, Results: []ConversationResult{},
	}}
	runErr := run.run(ctx)

	rep := run.rep
	rep.FinishedAt = time.Now().UTC()
	rep.DurationSec = rep.FinishedAt.Sub(rep.StartedAt).Seconds()
	rep.Checks, rep.Failures = run.col.checks, append([]string{}, run.col.failures...)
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

func (r *conversationRun) run(ctx context.Context) error {
	number := fmt.Sprintf("95%06d", rand.IntN(1_000_000))
	zh := "zh"
	did, err := r.c.publishFlowAndDIDWith(ctx, r.cfg.FlowFile, ConversationFlowSlug+"-"+number,
		"e2e conversation "+number, api.DIDWrite{Number: number, Language: &zh})
	if err != nil {
		return err
	}
	r.note("published the conversation flow on DID %s", did.Number)
	cs := ConversationCases[0]
	res, err := r.call(ctx, cs, did.Number)
	if res != nil {
		r.rep.Results = append(r.rep.Results, *res)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", cs.ID, err)
	}
	return nil
}

func (r *conversationRun) call(ctx context.Context, cs ConversationCase, did string) (*ConversationResult, error) {
	var simBefore calleesim.Report
	if err := r.c.getJSON(ctx, r.cfg.CalleeSim+"/report", &simBefore); err != nil {
		return nil, fmt.Errorf("simulator report: %w", err)
	}
	var mockBefore mockprovider.Stats
	if err := r.c.getJSON(ctx, r.cfg.MockProvider+mockprovider.StatsPath, &mockBefore); err != nil {
		return nil, fmt.Errorf("mock provider stats: %w", err)
	}
	if mockBefore.Live != 0 {
		return nil, fmt.Errorf("the mock provider has %d live session(s) before the call, so the call's session could not be told apart", mockBefore.Live)
	}

	callID := uuid.Must(uuid.NewV7())
	kind := api.CreateCallRequestKind("AI_OUTBOUND")
	var created api.CreateCallResponse
	if err := r.c.do(ctx, http.MethodPost, "/calls", api.CreateCallRequest{CallID: &callID, Kind: &kind, To: cs.Number, DID: &did}, &created, http.StatusCreated); err != nil {
		return nil, fmt.Errorf("place call: %w", err)
	}
	r.note("%s: placed call %s to %s (%s)", cs.ID, callID, cs.Number, cs.Callee)

	rep, err := waitCalleeDialog(ctx, r.c, r.cfg.CalleeSim, r.cfg.Wait, len(simBefore.Dialogs), cs.Number)
	if err != nil {
		return nil, err
	}
	var dialog *calleesim.DialogRecord
	for i := len(simBefore.Dialogs); i < len(rep.Dialogs); i++ {
		if rep.Dialogs[i].Number == cs.Number {
			dialog = &rep.Dialogs[i]
		}
	}
	r.col.that(rep.UnexpectedCount == simBefore.UnexpectedCount, "%sno unexpected dialog at the callee (%d)", cs.ID+": ", rep.UnexpectedCount-simBefore.UnexpectedCount)
	if dialog == nil {
		return nil, fmt.Errorf("the simulator recorded no dialog for %s", cs.Number)
	}

	mockSession, err := waitMockSession(ctx, r.c, r.cfg.MockProvider, mockBefore.Total+1)
	if err != nil {
		return nil, err
	}
	cdr, err := r.waitCDR(ctx, callID)
	if err != nil {
		return nil, err
	}
	assessConversation(&r.col, *dialog, mockSession, cdr)
	r.note("%s: %d downlink run(s), %d turn(s), the mock heard %q, %d cancel(s)", cs.ID,
		len(dialog.Downlink.AudioRuns), len(dialog.Turns), mockSession.VADTexts, mockSession.VADCancels)
	return &ConversationResult{
		Case: cs, CallID: callID.String(), DID: did, Runs: dialog.Downlink.AudioRuns,
		Mock: mockSession, CDR: cdr, Dialog: dialog,
	}, nil
}

func (r *conversationRun) waitCDR(ctx context.Context, callID uuid.UUID) (*api.CDR, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		var detail api.CDRDetail
		if err := r.c.do(ctx, http.MethodGet, "/cdrs/"+callID.String(), nil, &detail, http.StatusOK); err == nil {
			return &detail.CDR, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the call's CDR was not written within 30 s of the call ending")
		}
		if err := sleep(ctx, time.Second); err != nil {
			return nil, err
		}
	}
}
