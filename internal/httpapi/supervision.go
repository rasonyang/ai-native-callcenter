// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// A subject holding a :queue range of reads and not the :all one covers a part
// of the floor: the queues its agent identity staffs, everybody staffing one
// of them, and that agent. What a SUPERVISOR session sees, and what a key
// acting for that supervisor's agent sees, is this and the calls that belong
// to nobody (events.Involved).

// isNarrowedLive reports whether the subject sees the live floor through its
// supervised set: calls, the waiting lines, the roster, the event stream, and
// whom it may monitor or sign out.
func (a AuthContext) isNarrowedLive() bool {
	return a.Has(api.ScopeCallsReadQueue) && !a.Has(api.ScopeCallsReadAll)
}

// isNarrowedHistory is isNarrowedLive for finished calls and what hangs off
// them: CDRs, exports, queue events, recordings, transcripts and reviews.
func (a AuthContext) isNarrowedHistory() bool {
	return a.Has(api.ScopeHistoryReadQueue) && !a.Has(api.ScopeHistoryReadAll)
}

// supervisedSet resolves what the subject covers, from the staffing as it is
// now: also for a call of last month. The lists are sorted, so two sets
// compare equal when they are, and never nil, so that covering nothing cannot
// be taken for not being narrowed.
//
// A set that cannot be read is an error and not an empty set.
func (s *Server) supervisedSet(r *http.Request, ac AuthContext) (events.Supervised, error) {
	set := events.Supervised{QueueIDs: []uuid.UUID{}, AgentIDs: []uuid.UUID{}}
	agentID := ac.AgentID
	if agentID == uuid.Nil && ac.Kind == SubjectUser {
		// An account can be given its agent identity while a stream is open.
		// The heartbeat's recheck finds it here.
		id, err := s.agentDir.AgentIDForUser(r, ac.SubjectID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return set, err
		}
		agentID = id
	}
	if agentID == uuid.Nil {
		return set, nil
	}
	queueIDs, err := s.agentDir.QueuesForAgent(r, agentID)
	if err != nil {
		return set, err
	}
	agentIDs, err := s.agentDir.AgentsForQueues(r, queueIDs)
	if err != nil {
		return set, err
	}
	set.QueueIDs = sortedIDs(append(set.QueueIDs, queueIDs...))
	set.AgentIDs = sortedIDs(append(append(set.AgentIDs, agentIDs...), agentID))
	return set, nil
}

func sortedIDs(ids []uuid.UUID) []uuid.UUID {
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	return slices.Compact(ids)
}

// supervisedLive is the set the subject's live reads and actions are limited
// to, or nil when they are not. ok is false when the refusal is written.
func (s *Server) supervisedLive(w http.ResponseWriter, r *http.Request, ac AuthContext) (set *events.Supervised, ok bool) {
	return s.supervisedIf(w, r, ac, ac.isNarrowedLive())
}

// supervisedHistory is supervisedLive for the history.
func (s *Server) supervisedHistory(w http.ResponseWriter, r *http.Request, ac AuthContext) (set *events.Supervised, ok bool) {
	return s.supervisedIf(w, r, ac, ac.isNarrowedHistory())
}

func (s *Server) supervisedIf(w http.ResponseWriter, r *http.Request, ac AuthContext, isNarrowed bool) (*events.Supervised, bool) {
	if !isNarrowed {
		return nil, true
	}
	set, err := s.supervisedSet(r, ac)
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot resolve what the subject supervises",
			"error", err, "agentId", ac.AgentID)
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot read who staffs your queues", nil)
		return nil, false
	}
	return &set, true
}

// supervisedFilter limits a ledger filter to what the subject supervises. The
// filter's own agent and queue still apply, so they narrow within the set.
func (s *Server) supervisedFilter(w http.ResponseWriter, r *http.Request, filter store.CDRFilter) (store.CDRFilter, bool) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return filter, false
	}
	filter.Supervised, ok = s.supervisedHistory(w, r, ac)
	return filter, ok
}

// maySuperviseAgent authorizes acting on an agent, writing the refusal itself.
// The refusal is one for an agent outside the set and one nobody is.
func (s *Server) maySuperviseAgent(w http.ResponseWriter, r *http.Request, ac AuthContext, agentID uuid.UUID) bool {
	set, ok := s.supervisedLive(w, r, ac)
	if !ok {
		return false
	}
	if set != nil && !set.CoversAgent(agentID) {
		writeError(w, http.StatusForbidden, CodeForbidden, "not one of the agents you supervise", nil)
		return false
	}
	return true
}

// mayReviewCall authorizes quality review of a call. A subject narrowed to a
// supervised set reviews within it; one with quality:review and no such range
// reviews any call.
func (s *Server) mayReviewCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) bool {
	ac, ok := mustAuth(w, r)
	return ok && (!ac.isNarrowedHistory() || s.mayHearCall(w, r, callID))
}

// supervisedCall authorizes reading one call within the set, writing the
// refusal itself, and answers as mayReadCall does. The registry decides while
// the call is up, the ledger after, with the wait for a row still being
// written that a call just ended needs. The refusal is the caller's own, and
// one for a call outside the set and one that does not exist.
func (s *Server) supervisedCall(w http.ResponseWriter, r *http.Request, set events.Supervised, callID uuid.UUID,
	code ErrorCode, message string) (cdr store.CDR, isLoaded, ok bool) {
	isLive := false
	for _, snap := range s.calls.AllCalls() {
		if snap.CallID == callID {
			isLive, ok = true, set.Covers(snap.Involved)
		}
	}
	if !isLive {
		var err error
		cdr, err = retryMissingCDR(r.Context(), func(ctx context.Context) (store.CDR, error) {
			return s.ledger.GetSupervisedCDR(ctx, callID, set)
		}, waitCDRRetry)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the call", nil)
			return store.CDR{}, false, false
		}
		isLoaded, ok = err == nil, err == nil
	}
	if !ok {
		writeError(w, http.StatusForbidden, code, message, nil)
	}
	return cdr, isLoaded, ok
}
