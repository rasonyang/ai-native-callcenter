// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
)

// Defaults for the backfill cursor, matching the contract.
const (
	transcriptDefaultLimit = 500
	transcriptMaxLimit     = 1000
)

// GetCallTranscript serves the snapshot half of the live transcript contract.
//
// The client subscribes to the event stream *first* and then calls this, which
// looks backwards but is the only order without a hole: subscribing first can
// duplicate lines, and duplicates are removable because seq is dense, while
// snapshotting first can lose the lines that arrive between the read and the
// subscribe, and loss is not removable.
func (s *Server) GetCallTranscript(w http.ResponseWriter, r *http.Request, callID uuid.UUID, params api.GetCallTranscriptParams) {
	if s.ledger == nil {
		writeError(w, http.StatusNotFound, CodeNotFound, "no such call", nil)
		return
	}
	if !s.mayReadTranscript(w, r, callID) {
		return
	}

	hasSince := params.SinceSeq != nil && *params.SinceSeq > 0
	hasBefore := params.BeforeSeq != nil
	hasLatest := params.IsLatestPage != nil && *params.IsLatestPage

	modes := 0
	if hasSince {
		modes++
	}
	if hasBefore {
		modes++
	}
	if hasLatest {
		modes++
	}
	if modes > 1 {
		writeError(w, http.StatusBadRequest, CodeValidationFailed,
			"at most one of sinceSeq (> 0), beforeSeq, and isLatestPage may be set", nil)
		return
	}

	sinceSeq := 0
	if hasSince {
		sinceSeq = int(*params.SinceSeq)
	}
	limit := transcriptDefaultLimit
	if params.Limit != nil && *params.Limit > 0 {
		limit = min(*params.Limit, transcriptMaxLimit)
	}

	var (
		lines []store.TranscriptLine
		err   error
	)
	switch {
	case hasLatest:
		lines, err = s.ledger.ListTranscriptBefore(r.Context(), callID, nil, limit)
	case hasBefore:
		lines, err = s.ledger.ListTranscriptBefore(r.Context(), callID, params.BeforeSeq, limit)
	default:
		lines, err = s.ledger.ListTranscriptSince(r.Context(), callID, sinceSeq, limit)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the transcript", nil)
		return
	}

	// nextSinceSeq is the highest seq returned in items: on a forward (sinceSeq)
	// page an empty page keeps sinceSeq; on an isLatestPage or beforeSeq page
	// an empty page reports 0 (sinceSeq is 0 in both modes).
	next := int64(sinceSeq)
	items := make([]api.TranscriptLine, 0, len(lines))
	for _, line := range lines {
		items = append(items, transcriptLineToAPI(line))
		next = int64(line.Seq)
	}

	// The state comes from the thing that publishes it, so a snapshot and the
	// stream cannot disagree. Deriving it from call liveness — as this did —
	// reported LIVE for any call that was up, transcribing or not, which is the
	// one moment a health indicator must not be reassuring. A call that is no
	// longer live is ENDED, even if its actor is still draining.
	isLive := s.isCallLive(callID)
	state := api.TranscriptionStateENDED
	if isLive {
		state = api.TranscriptionStateIDLE
		if s.transcripts != nil {
			if actor, ok := s.transcripts.Lookup(callID); ok {
				state = api.TranscriptionState(actor.CurrentState())
			}
		}
	}
	writeJSON(w, http.StatusOK, api.CallTranscript{
		Items:        items,
		NextSinceSeq: next,
		IsLive:       isLive,
		State:        state,
	})
}

// mayReadTranscript answers who can see a conversation.
//
// It used to be written by screen — "a supervisor or an administrator can see
// any of them" — which is a sentence about who sits where, not about what a
// credential may do, and it had no answer at all for a system holding a key.
// The rule is a capability now: history:read:all reads any conversation,
// history:read:queue one the subject supervises, and without either a subject
// reads a call their own agent identity was on, live or
// finished, by the same ownership rule /cdrs/mine and the recording download
// use. A call id in the path is never authority on its own.
func (s *Server) mayReadTranscript(w http.ResponseWriter, r *http.Request, callID uuid.UUID) bool {
	ac, ok := mustAuth(w, r)
	if !ok {
		return false
	}
	if ac.Has(api.ScopeHistoryReadAll) {
		return true
	}
	set, ok := s.supervisedHistory(w, r, ac)
	if !ok {
		return false
	}
	if set != nil {
		_, _, ok := s.supervisedCall(w, r, *set, callID, CodeNotCallParty, "you are not on this call")
		return ok
	}
	agentID, ok := requireAgent(w, r)
	if !ok {
		return false
	}

	// A live call still belongs to an agent after their leg is released: a
	// transfer hands the caller to a colleague while the call is up and no
	// CDR exists yet. Every party counts, including released ones, which is
	// how a call the agent has just transferred away stays theirs to read.
	// A call the registry holds without this agent is refused at once.
	if onCall, found := s.agentOnLiveCall(callID, agentID); found {
		if onCall {
			return true
		}
		writeError(w, http.StatusForbidden, CodeNotCallParty, "you are not on this call", nil)
		return false
	}

	// Otherwise the call is finished and the ledger is the record of who was
	// on it. It can be a moment behind the registry: CallFinished writes the
	// CDR on its own goroutine, so a call that has just left the registry is
	// briefly in neither. Retry the missing row for a short window so a
	// refetch in that gap does not answer 403 for the call the agent was on.
	cdr, err := s.transcriptCDR(r.Context(), callID)
	switch {
	case err == nil:
		if agentWasOnCall(cdr, agentID) {
			return true
		}
	case errors.Is(err, pgx.ErrNoRows):
		// A call the ledger does not hold is nobody's: the same refusal as a
		// colleague's call.
	default:
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the call", nil)
		return false
	}
	writeError(w, http.StatusForbidden, CodeNotCallParty, "you are not on this call", nil)
	return false
}

// agentOnLiveCall reports whether the registry holds the call, and whether
// the agent had any party on it, active or released. Unlike CallsForAgent this
// is not limited to agents whose leg is still up: a transfer releases the leg
// while the conversation continues.
func (s *Server) agentOnLiveCall(callID, agentID uuid.UUID) (onCall, found bool) {
	if s.calls == nil {
		return false, false
	}
	for _, snap := range s.calls.AllCalls() {
		if snap.CallID != callID {
			continue
		}
		for _, p := range snap.Parties {
			if p.AgentID != nil && *p.AgentID == agentID {
				return true, true
			}
		}
		return false, true
	}
	return false, false
}

// transcriptCDR reads a finished call's row, waiting briefly while the row
// CallFinished writes is still in flight. Only a missing row is retried: a
// storage error is a verdict about the database and goes back at once.
func (s *Server) transcriptCDR(ctx context.Context, callID uuid.UUID) (store.CDR, error) {
	return retryMissingCDR(ctx, func(ctx context.Context) (store.CDR, error) {
		return s.ledger.GetCDR(ctx, callID)
	}, waitCDRRetry)
}

func retryMissingCDR(
	ctx context.Context,
	read func(context.Context) (store.CDR, error),
	wait func(context.Context, time.Duration) error,
) (store.CDR, error) {
	cdr, err := read(ctx)
	if !errors.Is(err, pgx.ErrNoRows) {
		return cdr, err
	}
	const (
		waitStep = 10 * time.Millisecond
		maxWait  = 100 * time.Millisecond
		window   = time.Second
	)
	deadline := time.Now().Add(window)
	step := waitStep
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return store.CDR{}, err
		}
		if waitErr := wait(ctx, min(step, remaining)); waitErr != nil {
			return store.CDR{}, waitErr
		}
		cdr, err = read(ctx)
		if !errors.Is(err, pgx.ErrNoRows) {
			return cdr, err
		}
		step = min(step*2, maxWait)
	}
}

func waitCDRRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// isCallLive reports whether more of this transcript is still coming, so a
// client knows to tail the stream rather than poll this endpoint.
func (s *Server) isCallLive(callID uuid.UUID) bool {
	if s.calls == nil {
		return false
	}
	for _, snap := range s.calls.AllCalls() {
		if snap.CallID == callID && snap.State != telephony.CallEnded {
			return true
		}
	}
	return false
}

func transcriptLineToAPI(line store.TranscriptLine) api.TranscriptLine {
	out := api.TranscriptLine{
		Seq:        line.Seq,
		OccurredAt: line.OccurredAt,
		Speaker:    api.Speaker(line.Speaker),
		Kind:       api.TranscriptKind(line.Kind),
		Content:    line.Content,
		OffsetMs:   int64(line.OffsetMs),
		Source:     api.TranscriptSource(line.Source),
		PartyID:    line.PartyID,
		AgentID:    line.AgentID,
	}
	if out.Content == nil {
		out.Content = map[string]any{}
	}
	if line.SpeechStartMs != nil {
		out.SpeechStartMs = new(int64)
		*out.SpeechStartMs = int64(*line.SpeechStartMs)
	}
	if line.Language != "" {
		out.Language = &line.Language
	}
	if line.Provider != "" {
		out.Provider = &line.Provider
	}
	if line.UtteranceID != "" {
		out.UtteranceID = &line.UtteranceID
	}
	return out
}

// TranscriptStates reports the transcription state of a live call.
//
// Narrow on purpose: the snapshot needs exactly the answer the stream would
// have given, and nothing else about the transcript actor is the API's
// business.
type TranscriptStates interface {
	Lookup(callID uuid.UUID) (*transcript.Actor, bool)
}
