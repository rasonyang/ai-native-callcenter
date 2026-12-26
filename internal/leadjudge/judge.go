// SPDX-License-Identifier: Apache-2.0

// Package leadjudge reads a finished campaign call and decides its lead
// (docs/design/10-campaigns.md section 11.1).
//
// The lead a campaign call records is the realtime model's hearing of one
// moment of audio. After a call the bot handled alone ends with a lead the
// deployment judges (AICC_LEAD_JUDGE_INTENTS: HIGH unless it lists MEDIUM
// too), or was billed for at least AICC_LEAD_JUDGE_MIN_DURATION, the CDR's
// transaction marks a judgement owed (PENDING, with a deadline) and holds the
// call's webhook deliveries; this package then makes a text-model request over
// the transcript and writes the verdict, which decides the lead and releases
// the deliveries. It never runs during a call.
//
// Every way a job can fail ends in NOT_JUDGED, the declared lead standing: the
// worker writes it when it gives up in time, and a sweep writes it for every
// judgement whose deadline passed with nothing written (a crash, a restart, a
// model slower than the deadline). The attempt rows are the queue, so a job
// lost with the process is found again by the scan at start and on a slow
// ticker.
//
// A nil *Service is a valid, inert one. A Service with no text model only
// sweeps: judgements left owed by an earlier run still reach NOT_JUDGED.
package leadjudge

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/textllm"
)

// The job's constants. The deadline and the webhook hold are
// campaign.LeadJudgeDeadline and campaign.LeadJudgeHold, which the store
// writes.
const (
	// Settle is how long a job waits after the call's CDR is written before
	// it reads the transcript: the bot's last lines land after the CDR.
	Settle = 3 * time.Second
	// DefaultTimeout and DefaultBudgetChars apply when Config leaves them
	// zero; the deployment's are AICC_TEXT_LLM_TIMEOUT and
	// AICC_TEXT_LLM_CONTEXT_CHARS.
	DefaultTimeout     = 20 * time.Second
	DefaultBudgetChars = 24000
	// DefaultMaxConcurrent applies when Config leaves MaxConcurrent zero; the
	// deployment's is AICC_LEAD_JUDGE_MAX_CONCURRENT.
	DefaultMaxConcurrent = 8
	// scanEvery is the crash-safety tick: owed judgements nobody handed the
	// service are picked up, and those past their deadline settled.
	scanEvery = 5 * time.Second
	scanLimit = 100
	// writeMargin is kept free before the deadline for writing the verdict,
	// so an answer that arrives just in time is not lost to its own write.
	writeMargin = time.Second
	// retryFloor is the least time before the deadline a retry is worth.
	retryFloor = time.Second
	// rateLimitBackoff is the first wait after the text model answers that
	// its rate limit was reached; it doubles up to rateLimitBackoffCap. A
	// Retry-After the model sends replaces it.
	rateLimitBackoff    = 500 * time.Millisecond
	rateLimitBackoffCap = 4 * time.Second
	// writeTimeout bounds the write of a verdict, which runs on a context of
	// its own because the job's may be spent; the deadline is the database's
	// to judge.
	writeTimeout = 5 * time.Second
)

// Store is what a job reads and writes; *store.LeadJudgeStore satisfies it.
type Store interface {
	LeadJudgement(ctx context.Context, callID uuid.UUID) (store.LeadJudgement, error)
	ListTranscript(ctx context.Context, callID uuid.UUID) ([]store.TranscriptLine, error)
	ApplyLeadVerdict(ctx context.Context, callID uuid.UUID, verdict campaign.LeadVerdict, reason string, cause campaign.LeadVerdictCause) (campaign.LeadIntent, bool, error)
	ExpireLeadJudgements(ctx context.Context, limit int) ([]uuid.UUID, error)
	PendingLeadJudgements(ctx context.Context, limit int) ([]store.PendingLeadJudgement, error)
}

// Config tunes the job.
type Config struct {
	// Timeout bounds one job end to end (AICC_TEXT_LLM_TIMEOUT); the
	// judgement's deadline bounds it too, whichever comes first.
	Timeout time.Duration
	// BudgetChars is the most runes the prompt may total
	// (AICC_TEXT_LLM_CONTEXT_CHARS).
	BudgetChars int
	// Intents are the declared leads the service judges
	// (AICC_LEAD_JUDGE_INTENTS). A judgement owed for any other lead, which
	// only a run with a wider list can have left, is settled NOT_JUDGED
	// without a request. Empty, nothing is judged.
	Intents campaign.LeadJudgeIntents
	// MinDuration (AICC_LEAD_JUDGE_MIN_DURATION) is the billed duration from
	// which a call is judged whatever it declared; zero turns the rule off.
	MinDuration time.Duration
	// MaxConcurrent (AICC_LEAD_JUDGE_MAX_CONCURRENT) is the most requests in
	// flight; DefaultMaxConcurrent when zero.
	MaxConcurrent int
}

// Service runs the judgements.
type Service struct {
	store Store
	llm   textllm.Client
	cfg   Config
	log   *slog.Logger

	// The clock and the intervals, replaced by tests.
	now       func() time.Time
	settle    time.Duration
	margin    time.Duration
	scanEvery time.Duration

	// backoff is the first wait after a rate limit, replaced by tests.
	backoff time.Duration
	slots   *gate
	ctx     context.Context
	stop    context.CancelFunc
	loop    sync.WaitGroup
	jobs    sync.WaitGroup

	mu       sync.Mutex
	stopped  bool
	started  bool
	inflight map[uuid.UUID]struct{}
}

// New builds a service. llm nil means no text model: the service only
// settles deadlines. Nothing runs until Start, except jobs AttemptFinished
// hands it.
func New(st Store, llm textllm.Client, cfg Config, log *slog.Logger) *Service {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.BudgetChars <= 0 {
		cfg.BudgetChars = DefaultBudgetChars
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = DefaultMaxConcurrent
	}
	if log == nil {
		log = slog.Default()
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Service{
		store: st, llm: llm, cfg: cfg, log: log,
		now: time.Now, settle: Settle, margin: writeMargin, scanEvery: scanEvery,
		backoff: rateLimitBackoff, slots: newGate(cfg.MaxConcurrent), ctx: ctx, stop: stop,
		inflight: map[uuid.UUID]struct{}{},
	}
}

// IsJudging reports whether the service has a text model to judge with and a
// call to judge: a declared lead in its list, or a duration from which every
// call is read.
func (s *Service) IsJudging() bool {
	return s != nil && s.llm != nil && s.rule().IsOn()
}

// rule is when a call is owed a judgement.
func (s *Service) rule() campaign.LeadJudgeRule {
	return campaign.LeadJudgeRule{Intents: s.cfg.Intents, MinDuration: s.cfg.MinDuration}
}

// JudgedIntents are the declared leads the service judges, none when it does
// not judge. The store marks a judgement owed only for these
// (store.Store.LeadJudgeIntents).
func (s *Service) JudgedIntents() campaign.LeadJudgeIntents {
	if !s.IsJudging() {
		return nil
	}
	return slices.Clone(s.cfg.Intents)
}

// MinDuration is the billed duration from which the service judges a call
// whatever it declared, zero when it does not judge or the rule is off
// (store.Store.LeadJudgeMinDuration).
func (s *Service) MinDuration() time.Duration {
	if !s.IsJudging() {
		return 0
	}
	return s.cfg.MinDuration
}

// Start sweeps once (settling expired judgements and picking up owed ones),
// then keeps sweeping on a slow ticker until Stop. Safe on a nil service.
func (s *Service) Start() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped || s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.loop.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.loop.Done()
		s.sweep()
		t := time.NewTicker(s.scanEvery)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-t.C:
				s.sweep()
			}
		}
	}()
}

// Stop ends the ticker and every job, and waits for them. A judgement cut
// short stays PENDING: the next start picks it up, or settles it as
// NOT_JUDGED once its deadline has passed. Safe on a nil service.
func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.stop()
	s.loop.Wait()
	s.jobs.Wait()
}

// Wait blocks until every started job has finished. For tests.
func (s *Service) Wait() { s.jobs.Wait() }

// AttemptFinished is the store's attempt hook: an attempt whose judgement the
// finish just made owed starts its job, reading the transcript Settle from now.
// It returns at once. Safe on a nil service.
func (s *Service) AttemptFinished(f campaign.Finished) {
	if s == nil || !f.IsLeadJudgementOwed {
		return
	}
	s.judge(f.CallID, s.now().Add(s.settle))
}

// sweep settles every judgement past its deadline as NOT_JUDGED and starts a
// job for every one still owed that has none.
func (s *Service) sweep() {
	ctx := s.ctx
	expired, err := s.store.ExpireLeadJudgements(ctx, scanLimit)
	if err != nil && ctx.Err() == nil {
		s.log.Error("campaign lead judgements could not be settled at their deadline", "error", err)
	}
	for _, callID := range expired {
		obs.RecordLeadVerdict(string(campaign.VerdictNotJudged))
		obs.RecordLeadNotJudged(string(campaign.CauseDeadlinePassed))
		s.log.Info("campaign lead not judged before its deadline; the declared lead stands",
			"callId", callID, "verdict", campaign.VerdictNotJudged, "cause", campaign.CauseDeadlinePassed)
	}
	if s.llm == nil {
		return
	}
	pending, err := s.store.PendingLeadJudgements(ctx, scanLimit)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("owed campaign lead judgements could not be read", "error", err)
		}
		return
	}
	for _, p := range pending {
		// Settle from the CDR's write, which the deadline dates: at start, long
		// past for a judgement an earlier run left owed.
		s.judge(p.CallID, p.DeadlineAt.Add(s.settle-campaign.LeadJudgeDeadline))
	}
}

// judge starts the job for one call unless one is running.
func (s *Service) judge(callID uuid.UUID, readAt time.Time) {
	if s.llm == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	if _, running := s.inflight[callID]; running {
		s.mu.Unlock()
		return
	}
	s.inflight[callID] = struct{}{}
	s.jobs.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.jobs.Done()
		defer func() {
			s.mu.Lock()
			delete(s.inflight, callID)
			s.mu.Unlock()
		}()
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("campaign lead judgement panicked", "callId", callID, "panic", r)
			}
		}()
		s.run(callID, readAt)
	}()
}

// run is one job: read the judgement, wait for the transcript to settle,
// decide, write.
func (s *Service) run(callID uuid.UUID, readAt time.Time) {
	log := s.log.With("callId", callID)
	j, err := s.store.LeadJudgement(s.ctx, callID)
	if err != nil {
		if s.ctx.Err() == nil {
			log.Error("campaign lead judgement failed", "stage", "read the judgement", "error", err)
		}
		return
	}
	if j.Verdict != campaign.VerdictPending {
		return
	}
	if !s.rule().IsOwed(j.DeclaredLeadIntent, j.BillSec) {
		// A judgement owed by a run that judged this call is settled here, at
		// once and with no request, as a model that gave no answer would
		// leave it: the declared lead stands and the held delivery goes out
		// now. Only a restart that narrowed AICC_LEAD_JUDGE_INTENTS or raised
		// AICC_LEAD_JUDGE_MIN_DURATION gets here.
		log.Info("campaign lead not judged: the judge's rules no longer cover this call",
			"declaredLeadIntent", j.DeclaredLeadIntent, "intents", s.cfg.Intents)
		// No request was made and the judge did not get to the call in the
		// terms its owner set: the closest of the four causes is the deadline.
		s.write(log, j, outcome{verdict: campaign.VerdictNotJudged, cause: campaign.CauseDeadlinePassed})
		return
	}

	ctx, cancel := context.WithDeadline(s.ctx, j.DeadlineAt.Add(-s.margin))
	defer cancel()
	ctx, cancelJob := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancelJob()

	out := outcome{verdict: campaign.VerdictNotJudged, cause: campaign.CauseDeadlinePassed}
	if wait := readAt.Sub(s.now()); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
	if ctx.Err() == nil {
		out = s.judgeCall(ctx, log, j)
	}
	if s.ctx.Err() != nil {
		// Stopping: leave it owed for the next start or the deadline.
		return
	}
	s.write(log, j, out)
}

// outcome is what a job decided: the verdict, its reason, the requests it
// took, and for NOT_JUDGED why.
type outcome struct {
	verdict  campaign.LeadVerdict
	reason   string
	requests int
	cause    campaign.LeadVerdictCause
}

// notJudged is a NOT_JUDGED outcome with its cause.
func notJudged(cause campaign.LeadVerdictCause, requests int) outcome {
	return outcome{verdict: campaign.VerdictNotJudged, cause: cause, requests: requests}
}

// write applies a verdict to the judgement and logs what it left.
func (s *Service) write(log *slog.Logger, j store.LeadJudgement, o outcome) {
	wctx, cancelWrite := context.WithTimeout(s.ctx, writeTimeout)
	defer cancelWrite()
	lead, applied, err := s.store.ApplyLeadVerdict(wctx, j.CallID, o.verdict, o.reason, o.cause)
	if err != nil {
		log.Error("campaign lead judgement failed", "stage", "write the verdict", "verdict", o.verdict, "cause", o.cause, "error", err)
		return
	}
	if !applied {
		log.Info("campaign lead verdict discarded: the judgement was settled or its deadline passed",
			"verdict", o.verdict, "cause", o.cause, "requests", o.requests)
		return
	}
	obs.RecordLeadVerdict(string(o.verdict))
	if o.verdict == campaign.VerdictNotJudged {
		obs.RecordLeadNotJudged(string(o.cause))
	}
	log.Info("campaign lead judged", "verdict", o.verdict, "cause", o.cause, "declaredLeadIntent", j.DeclaredLeadIntent,
		"leadIntent", lead, "requests", o.requests)
}

// decide is judgeCall without its cause.
func (s *Service) decide(ctx context.Context, log *slog.Logger, j store.LeadJudgement) (campaign.LeadVerdict, string, int) {
	o := s.judgeCall(ctx, log, j)
	return o.verdict, o.reason, o.requests
}

// judgeCall reads the transcript and asks the model. Some calls are decided in
// code, without a request: one with no callee line, or only greetings and
// acknowledgement sounds from the callee, is NO_EVIDENCE; one whose callee said
// the same long sentence again in a later turn is MACHINE, and then one whose
// callee's turns have a call assistant's shape (a run of long question turns
// with no short reply after the greeting) is MACHINE too. Every failure is
// NOT_JUDGED, with the cause it is counted under:
//
//	reading the transcript, building the prompt   MODEL_ERROR (DEADLINE_PASSED if the context ended)
//	no slot, or no time for a request             DEADLINE_PASSED
//	a request that ran out of time                TIMED_OUT
//	rate limited until the time ran out           RATE_LIMITED
//	any other failure, an unusable answer         MODEL_ERROR
func (s *Service) judgeCall(ctx context.Context, log *slog.Logger, j store.LeadJudgement) outcome {
	lines, err := s.store.ListTranscript(ctx, j.CallID)
	if err != nil {
		log.Error("campaign lead judgement failed", "stage", "read the transcript", "error", err)
		return notJudged(causeOfContext(ctx), 0)
	}
	in := inputOf(lines)
	lang := languageOf(j.Language, in)
	if !hasCallee(in) {
		return outcome{verdict: campaign.VerdictNoEvidence, reason: noCalleeReason(lang)}
	}
	if saysOnlySounds(in) {
		return outcome{verdict: campaign.VerdictNoEvidence, reason: onlySoundsReason(lang)}
	}
	turns := calleeTurns(in, lang)
	if times, length := repetition(turns); times >= 2 {
		// A call assistant that plays the customer says the same long
		// sentence again; a person on a phone does not.
		log.Info("campaign lead decided in code: the callee said a long sentence again word for word",
			"times", times, "sentenceLength", length, "minRepeatedLength", minRepeatedRunes)
		return outcome{verdict: campaign.VerdictMachine, reason: repetitionReason(lang, times)}
	}
	if ok, t, q, m, short := hasAssistantShape(turns, lang); ok {
		// A person who asks many questions answers in short turns somewhere.
		log.Info("campaign lead decided in code: the callee's turns have a call assistant's shape",
			"turns", t, "questions", q, "medianTurn", m, "shortRepliesAfterGreeting", short,
			"minTurns", minShapeTurns, "minQuestions", minShapeQuestions, "minMedianTurn", minShapeMedian,
			"maxShortReplies", maxShapeShortReplies)
		return outcome{verdict: campaign.VerdictMachine, reason: shapeReason(lang, t, q, m, short)}
	}
	facts := factsOf(turns, lang, j.BotSec)
	system, user, ok := render(in, facts, j.DeclaredLeadIntent, j.LeadNotes, lang, s.cfg.BudgetChars)
	if !ok {
		log.Error("campaign lead judgement failed", "stage", "build the prompt",
			"error", "the transcript does not fit the prompt budget", "budgetChars", s.cfg.BudgetChars)
		return notJudged(campaign.CauseModelError, 0)
	}

	// A call whose flow declared a lead goes before one read for its duration.
	release, err := s.slots.acquire(ctx, hasDeclaredLead(j.DeclaredLeadIntent))
	if err != nil {
		log.Warn("campaign lead judgement failed", "stage", "wait for a slot", "error", err)
		return notJudged(campaign.CauseDeadlinePassed, 0)
	}
	defer release()

	// Two requests for a failure of any kind but a rate limit; a rate limit is
	// waited out, with backoff, for as long as the context leaves room.
	requests, failures, backoff := 0, 0, s.backoff
	last := campaign.CauseDeadlinePassed
	for failures < 2 {
		if requests > 0 && !s.hasTimeForRetry(ctx) {
			break
		}
		requests++
		answer, err := s.llm.Complete(ctx, textllm.Request{System: system, User: user, JSON: true})
		if err == nil {
			verdict, reason, perr := parseAnswer(answer)
			if perr == nil {
				return outcome{verdict: verdict, reason: reason, requests: requests}
			}
			err = perr
			log.Warn("campaign lead judgement: invalid answer", "attempt", requests, "error", err)
		} else {
			log.Warn("campaign lead judgement: the text model failed", "attempt", requests, "error", err)
		}
		last = causeOfFailure(err)
		if last == campaign.CauseRateLimited {
			wait := backoff
			var rl *textllm.RateLimitedError
			if errors.As(err, &rl) && rl.RetryAfter > 0 {
				wait = rl.RetryAfter
			}
			if !s.waitFor(ctx, wait) {
				break
			}
			backoff = min(backoff*2, rateLimitBackoffCap)
			continue
		}
		failures++
	}
	return notJudged(last, requests)
}

// waitFor sleeps d and reports whether it did, which it does not when the
// context leaves less than d plus retryFloor, or ends meanwhile: a retry that
// could not finish is not made.
func (s *Service) waitFor(ctx context.Context, d time.Duration) bool {
	if deadline, ok := ctx.Deadline(); ok && deadline.Sub(s.now()) < d+retryFloor {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// causeOfFailure is the NOT_JUDGED cause of a failed request or an unusable
// answer.
func causeOfFailure(err error) campaign.LeadVerdictCause {
	var ne net.Error
	switch {
	case errors.Is(err, textllm.ErrRateLimited):
		return campaign.CauseRateLimited
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return campaign.CauseTimedOut
	}
	return campaign.CauseModelError
}

// causeOfContext is the cause of a job that failed at a step that makes no
// request: the deadline when its context ended, else a failure.
func causeOfContext(ctx context.Context) campaign.LeadVerdictCause {
	if ctx.Err() != nil {
		return campaign.CauseDeadlinePassed
	}
	return campaign.CauseModelError
}

// hasTimeForRetry reports whether the job's context leaves room for another
// request.
func (s *Service) hasTimeForRetry(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || deadline.Sub(s.now()) >= retryFloor
}
