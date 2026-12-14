// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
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
	// one moment a health indicator must not be reassuring.
	isLive := s.isCallLive(callID)
	state := api.TranscriptionStateENDED
	if isLive {
		state = api.TranscriptionStateIDLE
	}
	if s.transcripts != nil {
		if actor, ok := s.transcripts.Lookup(callID); ok {
			state = api.TranscriptionState(actor.CurrentState())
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
// The rule is a capability now: history:read:all reads any conversation, and
// without it a subject reads the calls their own agent identity is on,
// because a call id in the path is never authority on its own.
func (s *Server) mayReadTranscript(w http.ResponseWriter, r *http.Request, callID uuid.UUID) bool {
	ac, ok := mustAuth(w, r)
	if !ok {
		return false
	}
	if ac.Has(api.ScopeHistoryReadAll) {
		return true
	}
	agentID, ok := requireAgent(w, r)
	if !ok {
		return false
	}
	if s.calls == nil {
		writeError(w, http.StatusForbidden, CodeNotCallParty, "you are not on this call", nil)
		return false
	}
	for _, snap := range s.calls.CallsForAgent(agentID) {
		if snap.CallID == callID {
			return true
		}
	}
	// A finished call is not an agent's to re-read: the transcript panel exists
	// for the call in front of them, and history is supervision.
	writeError(w, http.StatusForbidden, CodeNotCallParty, "you are not on this call", nil)
	return false
}

// isCallLive reports whether more of this transcript is still coming, so a
// client knows to tail the stream rather than poll this endpoint.
func (s *Server) isCallLive(callID uuid.UUID) bool {
	if s.calls == nil {
		return false
	}
	for _, snap := range s.calls.AllCalls() {
		if snap.CallID == callID {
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
