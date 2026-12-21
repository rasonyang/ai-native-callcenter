// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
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
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/mockprovider"
	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
	"github.com/rasonyang/ai-native-callcenter/internal/transcribe"
)

// The greeting-cut case of issue #596, as data. A callee says "喂" over the
// bot's opening on an engine that cuts by itself (design 11, "Greetings over
// the opening"): the application runs the gateway profile against the mock in
// VAD mode (deploy/e2e/provider-vad.json), so each burst of the callee's
// cancels the turn being made, and its end earns a reply and a scripted
// transcript, the reply's tool call a move into the flow's terminal phase
// (deploy/e2e/flow.greetingcut.json). A greeting gets the move refused and the
// opening said again, once per call; words get the move.
//
// Five calls, one after the other, each to a number of its own that the
// simulator answers with the case's uplink (deploy/e2e/scenario.json). Each is
// read from three records: the simulator's downlink runs, on its own clock
// from the callee's media start; the mock's record of the session (the
// requests for the opening, the transcripts, the tool results: a refusal reads
// ok "0", a carried-out call ok "1"); and the CDR, where only the move ends the
// call as the bot's own.

// GreetingCutScenarioID names the case in reports.
const GreetingCutScenarioID = "G1"

const (
	// greetingCutWholeMs is the shortest run that is a telling heard whole:
	// the mock speaks four seconds a turn.
	greetingCutWholeMs = 3800
	// greetingCutCutMs bounds how long after a burst's start the run it cut
	// ends: the mock hears the burst, cancels, and the switch plays out what
	// it holds (under 100 ms on the development machine).
	greetingCutCutMs = 600
	// greetingCutByeAfterMs is when the callee hangs up: after the replay,
	// and before the no-input prompt eight seconds after the opening.
	greetingCutByeAfterMs = 10000
)

// What the callee hears, run by run.
const (
	heardCut   = "CUT"   // a run the next burst cut
	heardWhole = "WHOLE" // a telling played whole
)

// GreetingCutCase is one call of the case.
type GreetingCutCase struct {
	ID string
	// Number is dialled as sent (POST /calls), so the simulator's key is the
	// same in every dial form.
	Number string
	// Callee describes the call, for the report.
	Callee string
	Bursts []calleesim.Burst
	// Texts are the transcripts the mock gives the bursts, in order; each
	// burst lands in a turn being made and cancels it.
	Texts []string
	// Tellings is how often the application asks for the opening.
	Tellings int
	// Downlink is the runs the callee hears, in order; IsDownlinkOpen lets
	// more follow.
	Downlink       []string
	IsDownlinkOpen bool
	// Refused and Ran count the tool results that refused the reply's move
	// and that carried it out.
	Refused, Ran int
}

// GreetingCutCases are the calls in the order they are placed: the order the
// mock's utterance queue is answered in.
var GreetingCutCases = []GreetingCutCase{
	{
		ID: "G1-A", Number: "+12025550210",
		Callee: "says 喂？ over the opening; the reply speaks and calls the moving tool",
		Bursts: []calleesim.Burst{{AtMs: 1500, DurationMs: 400}}, Texts: []string{"喂？"},
		// The reply is muted, its move refused, and the opening said again.
		Tellings: 2, Downlink: []string{heardCut, heardWhole}, Refused: 1,
	},
	{
		ID: "G1-B", Number: "+12025550211",
		Callee: "says 喂，您好 over the opening; the reply speaks",
		Bursts: []calleesim.Burst{{AtMs: 1200, DurationMs: 900}}, Texts: []string{"喂，您好"},
		Tellings: 2, Downlink: []string{heardCut, heardWhole},
	},
	{
		ID: "G1-C", Number: "+12025550212",
		Callee: "says 不需要，谢谢 over the opening; the reply calls the moving tool",
		Bursts: []calleesim.Burst{{AtMs: 1500, DurationMs: 600}}, Texts: []string{"不需要，谢谢"},
		// Words: no replay, the move runs, and the terminal phase ends the call.
		Tellings: 1, Downlink: []string{heardCut}, Ran: 1,
	},
	{
		ID: "G1-D", Number: "+12025550213",
		Callee: "says 喂 over the opening and 喂？ over its replay; the second reply calls the moving tool",
		Bursts: []calleesim.Burst{{AtMs: 1500, DurationMs: 400}, {AtMs: 6000, DurationMs: 400}},
		Texts:  []string{"喂", "喂？"},
		// No third telling. The model answers the refusal: an open downlink.
		Tellings: 2, Downlink: []string{heardCut, heardCut}, IsDownlinkOpen: true, Refused: 1,
	},
	{
		ID: "G1-E", Number: "+12025550214",
		Callee:   "says nothing (control)",
		Tellings: 1, Downlink: []string{heardWhole},
	},
}

// GreetingCutFlowSlug names the flow the case publishes.
const GreetingCutFlowSlug = "e2e-greeting-cut"

// GreetingCutConfig is what the run needs of its environment: the caller-first
// case's, with the greeting-cut flow.
type GreetingCutConfig = CallerFirstConfig

// GreetingCutResult is one call's measurements.
type GreetingCutResult struct {
	Case   GreetingCutCase           `json:"case"`
	CallID string                    `json:"callId"`
	DID    string                    `json:"did"`
	Runs   []calleesim.AudioRun      `json:"audioRuns"`
	Mock   *mockprovider.SessionStat `json:"mockSession,omitempty"`
	CDR    *api.CDR                  `json:"cdr,omitempty"`
	Dialog *calleesim.DialogRecord   `json:"dialog,omitempty"`
}

// GreetingCutReport is what a run writes to report.json.
type GreetingCutReport struct {
	Scenario    string              `json:"scenario"`
	Passed      bool                `json:"passed"`
	StartedAt   time.Time           `json:"startedAt"`
	FinishedAt  time.Time           `json:"finishedAt"`
	DurationSec float64             `json:"durationSec"`
	DialForm    string              `json:"dialForm"`
	Results     []GreetingCutResult `json:"results"`
	Timeline    []string            `json:"timeline"`
	Checks      []string            `json:"checks"`
	Failures    []string            `json:"failures"`
}

// CheckGreetingCutScenario refuses a run whose simulator would not play what
// the cases expect.
func CheckGreetingCutScenario(s *calleesim.Scenario, cases []GreetingCutCase) error {
	var problems []string
	for _, cs := range cases {
		problems = append(problems, burstCalleeProblems(s, cs.ID, cs.Number, cs.Bursts, greetingCutByeAfterMs)...)
	}
	if len(problems) > 0 {
		return fmt.Errorf("the simulator's scenario does not match the greeting-cut cases: %s", strings.Join(problems, "; "))
	}
	return nil
}

// assessGreetingCut makes every assertion about one call. opening is the
// flow's opening line, which every request for a telling carries.
func assessGreetingCut(col *collector, cs GreetingCutCase, opening string, d calleesim.DialogRecord,
	m *mockprovider.SessionStat, cdr *api.CDR) {
	pre := cs.ID + ": "
	col.that(d.IsExpected && d.Number == cs.Number, "%sthe dialog is the scenario's for %s (%q, expected %v)", pre, cs.Number, d.Number, d.IsExpected)
	col.that(d.Final != nil && d.Final.Status == 200 && d.AckAt != nil, "%sthe call was answered and acknowledged", pre)
	col.that(d.End != nil, "%sthe dialog ended", pre)

	runs := d.Downlink.AudioRuns
	if cs.IsDownlinkOpen {
		col.that(len(runs) >= len(cs.Downlink), "%sthe callee heard at least %d run(s) (%d)", pre, len(cs.Downlink), len(runs))
	} else {
		col.that(len(runs) == len(cs.Downlink), "%sthe callee heard %d run(s), want %d", pre, len(runs), len(cs.Downlink))
	}
	burst := 0
	for i, want := range cs.Downlink {
		if i >= len(runs) {
			break
		}
		ms := runs[i].EndAfterInviteMs - runs[i].StartAfterInviteMs
		if want == heardWhole {
			col.that(ms >= greetingCutWholeMs, "%srun %d played whole: %.0f ms, at least %d", pre, i+1, ms, greetingCutWholeMs)
			continue
		}
		if burst >= len(cs.Bursts) || d.UplinkStartedAfterInviteMs == nil {
			col.that(false, "%srun %d: no burst on record to have cut it", pre, i+1)
			continue
		}
		end := runs[i].EndAfterInviteMs - *d.UplinkStartedAfterInviteMs - float64(cs.Bursts[burst].AtMs)
		col.that(ms < greetingCutWholeMs && end >= 0 && end <= greetingCutCutMs,
			"%srun %d (%.0f ms) was cut by burst %d: it ended %.0f ms after the burst began, within %d", pre, i+1, ms, burst+1, end, greetingCutCutMs)
		burst++
	}

	isMoved := cs.Ran > 0
	col.that(cdr.IsContained == isMoved,
		"%sthe CDR's isContained is %v, want %v: only the move into the terminal phase ends the call as the bot's own", pre, cdr.IsContained, isMoved)

	tellings := 0
	for _, instructions := range m.ResponseInstructions {
		if strings.Contains(instructions, opening) {
			tellings++
		}
	}
	col.that(tellings == cs.Tellings, "%sthe opening was asked for %d time(s), want %d", pre, tellings, cs.Tellings)
	col.that(reflect.DeepEqual(m.VADTexts, cs.Texts), "%sthe mock heard %q, want %q", pre, m.VADTexts, cs.Texts)
	col.that(int(m.VADCancels) == len(cs.Bursts), "%s%d burst(s) cancelled a turn being made, want %d", pre, m.VADCancels, len(cs.Bursts))
	var refused, ran int
	for _, out := range m.ToolOutputs {
		switch {
		case strings.Contains(out, `"ok":"0"`):
			refused++
		case strings.Contains(out, `"ok":"1"`):
			ran++
		}
	}
	col.that(refused == cs.Refused && ran == cs.Ran && len(m.ToolOutputs) == cs.Refused+cs.Ran,
		"%sthe tool results: %d refused, %d carried out of %d, want %d and %d", pre, refused, ran, len(m.ToolOutputs), cs.Refused, cs.Ran)

	assessKeptAudio(col, pre, d)
}

// assessKeptAudio checks the kept received audio the record names: 8 kHz mono
// 16-bit, in the run directory the driver mounts (so the name reads here),
// reaching the last run's end, with each run's span in it above SilenceRMS.
func assessKeptAudio(col *collector, pre string, d calleesim.DialogRecord) {
	if d.DownlinkAudioFile == "" {
		col.that(false, "%sthe record names no kept downlink audio file", pre)
		return
	}
	col.that(true, "%sthe record names its kept downlink audio %q", pre, d.DownlinkAudioFile)
	wav, err := os.ReadFile(d.DownlinkAudioFile)
	if err != nil {
		col.that(false, "%sthe kept downlink audio cannot be read: %v", pre, err)
		return
	}
	pcm, err := transcribe.ParseWAV(wav)
	if err != nil {
		col.that(false, "%sthe kept downlink audio is not a 16-bit PCM WAV: %v", pre, err)
		return
	}
	if pcm.Rate != 8000 || len(pcm.Channels) != 1 {
		col.that(false, "%sthe kept downlink audio is %d Hz with %d channel(s), want 8 kHz mono 16-bit", pre, pcm.Rate, len(pcm.Channels))
		return
	}
	col.that(true, "%sthe kept downlink audio is 8 kHz mono 16-bit", pre)
	samples := pcm.Channels[0]
	runs := d.Downlink.AudioRuns
	if len(runs) == 0 {
		col.that(false, "%sthe kept downlink audio has no run to check against", pre)
		return
	}
	last := runs[len(runs)-1]
	need := int(math.Round(last.EndAfterInviteMs*8)) + media.FrameSamples
	col.that(len(samples) >= need,
		"%sthe kept downlink audio has %d samples and reaches the last run's end (%d samples)", pre, len(samples), need)
	for i, run := range runs {
		start := int(math.Round(run.StartAfterInviteMs * 8))
		end := int(math.Round(run.EndAfterInviteMs*8)) + media.FrameSamples
		if start < 0 || start >= len(samples) || end > len(samples) || start >= end {
			col.that(false, "%srun %d's span (samples %d..%d) is outside the kept downlink audio (%d samples)", pre, i+1, start, end, len(samples))
			continue
		}
		rms := samplesRMS(samples[start:end])
		col.that(rms > partysim.SilenceRMS,
			"%srun %d's span in the kept downlink audio is %.1f, above SilenceRMS %d", pre, i+1, rms, partysim.SilenceRMS)
	}
}

// greetingCutOpening is the flow's opening line in Chinese, the call's
// language.
func greetingCutOpening(flowFile string) (string, error) {
	data, err := os.ReadFile(flowFile)
	if err != nil {
		return "", err
	}
	var spec struct {
		InitialNode string `json:"initialNode"`
		Nodes       map[string]struct {
			Announce map[string]string `json:"announce"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return "", fmt.Errorf("flow %s: %w", flowFile, err)
	}
	opening := spec.Nodes[spec.InitialNode].Announce["zh"]
	if opening == "" {
		return "", fmt.Errorf("flow %s: the entry phase has no zh announce", flowFile)
	}
	return opening, nil
}

type greetingCutRun struct {
	cfg     GreetingCutConfig
	opening string
	c       *httpc
	rep     *GreetingCutReport
	col     collector
}

func (r *greetingCutRun) note(format string, args ...any) {
	r.rep.Timeline = append(r.rep.Timeline, fmt.Sprintf("%s  %s", time.Now().UTC().Format("15:04:05.000"), fmt.Sprintf(format, args...)))
}

// RunGreetingCut runs the cases against the environment. It writes
// report.json to cfg.OutDir and returns the report, with an error when the
// run was refused, could not proceed, or an assertion failed.
func RunGreetingCut(ctx context.Context, cfg GreetingCutConfig) (*GreetingCutReport, error) {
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
		return nil, fmt.Errorf("the application runs AICC_PROVIDER %q (%v); the case needs gateway, an engine that cuts by itself: run make e2e-greeting-cut", provider, err)
	}
	scenario, err := calleesim.LoadScenario(cfg.ScenarioFile)
	if err != nil {
		return nil, err
	}
	if err := CheckGreetingCutScenario(scenario, GreetingCutCases); err != nil {
		return nil, err
	}
	opening, err := greetingCutOpening(cfg.FlowFile)
	if err != nil {
		return nil, err
	}
	if err := checkSwitch(ctx, cfg.ESLAddr, cfg.ESLPassword); err != nil {
		return nil, err
	}
	c := &httpc{base: cfg.API, client: newClient()}
	if err := waitReady(ctx, c.client, cfg.ReadyURL, cfg.Wait); err != nil {
		return nil, err
	}
	if err := c.signInWithKey(ctx, cfg.Username, cfg.Password, "e2e-greeting-cut", keyScopes); err != nil {
		return nil, err
	}

	run := &greetingCutRun{cfg: cfg, opening: opening, c: c, rep: &GreetingCutReport{
		Scenario: GreetingCutScenarioID, StartedAt: time.Now().UTC(), DialForm: form, Results: []GreetingCutResult{},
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

func (r *greetingCutRun) run(ctx context.Context) error {
	number := fmt.Sprintf("95%06d", rand.IntN(1_000_000))
	// The callee greets in Chinese: the call's language is the one its
	// greetings are judged in.
	zh := "zh"
	did, err := r.c.publishFlowAndDIDWith(ctx, r.cfg.FlowFile, GreetingCutFlowSlug+"-"+number,
		"e2e greeting cut "+number, api.DIDWrite{Number: number, Language: &zh})
	if err != nil {
		return err
	}
	r.note("published the greeting-cut flow on DID %s", did.Number)

	for _, cs := range GreetingCutCases {
		res, err := r.call(ctx, cs, did.Number)
		if res != nil {
			r.rep.Results = append(r.rep.Results, *res)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", cs.ID, err)
		}
	}
	return nil
}

// call places one case's call and measures it.
func (r *greetingCutRun) call(ctx context.Context, cs GreetingCutCase, did string) (*GreetingCutResult, error) {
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

	rep, err := waitGreetingCutDialog(ctx, r.c, r.cfg.CalleeSim, r.cfg.Wait, len(simBefore.Dialogs), cs.Number)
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

	mockSession, err := waitMockSession(ctx, r.c, r.cfg.MockProvider, mockBefore.Total+1)
	if err != nil {
		return nil, err
	}
	cdr, err := r.waitCDR(ctx, callID)
	if err != nil {
		return nil, err
	}
	assessGreetingCut(&r.col, cs, r.opening, *dialog, mockSession, cdr)
	r.note("%s: %d downlink run(s), the mock heard %q, %d tool result(s)", cs.ID, len(dialog.Downlink.AudioRuns), mockSession.VADTexts, len(mockSession.ToolOutputs))
	return &GreetingCutResult{
		Case: cs, CallID: callID.String(), DID: did, Runs: dialog.Downlink.AudioRuns,
		Mock: mockSession, CDR: cdr, Dialog: dialog,
	}, nil
}

// waitGreetingCutDialog waits for the simulator's dialog for number, past
// the first prior ones, to have ended and named its kept downlink audio
// file, which the record names only once the file is complete.
func waitGreetingCutDialog(ctx context.Context, c *httpc, calleeSim string, wait time.Duration, prior int, number string) (calleesim.Report, error) {
	var rep calleesim.Report
	deadline := time.Now().Add(wait)
	for {
		if err := c.getJSON(ctx, calleeSim+"/report", &rep); err == nil {
			for i := prior; i < len(rep.Dialogs); i++ {
				d := rep.Dialogs[i]
				if d.Number == number && d.End != nil && d.DownlinkAudioFile != "" {
					return rep, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return rep, fmt.Errorf("the simulator did not record a dialog for %s that ended and named its kept audio within %s", number, wait)
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return rep, err
		}
	}
}

// waitCDR waits for the call's CDR, written as the call ends.
func (r *greetingCutRun) waitCDR(ctx context.Context, callID uuid.UUID) (*api.CDR, error) {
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
