// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// RecordingStreamer opens stored call audio for playback.
type RecordingStreamer interface {
	Open(ctx context.Context, key string) (io.ReadSeekCloser, int64, error)
}

// mayReadCall authorizes reading a call's record or recordings, writing the
// refusal itself. history:read:all reads any call and history:read:queue a call
// the subject supervises, live or finished; without either the subject reads
// only a call their agent identity was on (agentWasOnCall), the same line
// /cdrs/mine draws.
//
// Every refusal for a subject without history:read:all — a colleague's call or
// one the ledger does not hold — is the same 403, so an agent cannot tell one
// from the other. A storage error is not a verdict about ownership and stays
// 500 STORAGE_DOWN, as it is when history:read:all reads the call. The CDR and
// whether it was loaded are returned because deciding for an agent already
// read it; history:read:all needs no read to be authorized, so a caller that
// only needs the decision pays for none.
func (s *Server) mayReadCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) (store.CDR, bool, bool) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return store.CDR{}, false, false
	}
	if ac.Has(api.ScopeHistoryReadAll) {
		return store.CDR{}, false, true
	}
	set, ok := s.supervisedHistory(w, r, ac)
	if !ok {
		return store.CDR{}, false, false
	}
	if set != nil {
		return s.supervisedCall(w, r, *set, callID, CodeForbidden, "not one of your calls")
	}
	agentID, ok := requireAgent(w, r)
	if !ok {
		return store.CDR{}, false, false
	}
	cdr, err := s.ledger.GetCDR(r.Context(), callID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// A call the ledger has not written is nobody's yet; same refusal
			// as a colleague's call.
			writeError(w, http.StatusForbidden, CodeForbidden, "not one of your calls", nil)
			return store.CDR{}, false, false
		}
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the call", nil)
		return store.CDR{}, false, false
	}
	if !agentWasOnCall(cdr, agentID) {
		writeError(w, http.StatusForbidden, CodeForbidden, "not one of your calls", nil)
		return store.CDR{}, false, false
	}
	return cdr, true, true
}

// mayHearCall authorizes access to a call's audio.
func (s *Server) mayHearCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) bool {
	_, _, ok := s.mayReadCall(w, r, callID)
	return ok
}

// agentWasOnCall is the ownership rule itself: the same line /cdrs/mine
// draws, primary or anywhere in the call's agent list.
func agentWasOnCall(cdr store.CDR, agentID uuid.UUID) bool {
	if cdr.PrimaryAgentID != nil && *cdr.PrimaryAgentID == agentID {
		return true
	}
	return slices.Contains(cdr.AgentIDs, agentID)
}

// ListCallRecordings lists a call's audio artifacts.
func (s *Server) ListCallRecordings(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	if !s.mayHearCall(w, r, callID) {
		return
	}
	recordings, err := s.ledger.RecordingsByCall(r.Context(), callID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot list recordings", nil)
		return
	}
	writeJSON(w, http.StatusOK, api.RecordingList{Items: recordingsToAPI(recordings)})
}

func recordingsToAPI(rows []store.Recording) []api.Recording {
	out := make([]api.Recording, 0, len(rows))
	for _, r := range rows {
		item := api.Recording{
			ID:          r.ID,
			CallID:      r.CallID,
			Backend:     api.RecordingBackend(r.Backend),
			ObjectKey:   r.ObjectKey,
			SizeBytes:   r.SizeBytes,
			DurationSec: r.DurationSec,
			Format:      api.RecordingFormat(r.Format),
			CreatedAt:   r.CreatedAt,
		}
		if r.Bucket != "" {
			v := r.Bucket
			item.Bucket = &v
		}
		out = append(out, item)
	}
	return out
}

// GetRecordingAudio streams one recording.
//
// ServeContent does the heavy lifting: range requests for scrubbing, and
// conditional responses. The reader seeks, which is what makes that possible
// on both backends.
func (s *Server) GetRecordingAudio(w http.ResponseWriter, r *http.Request, recordingID uuid.UUID) {
	rec, err := s.ledger.GetRecording(r.Context(), recordingID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, CodeNotFound, "no such recording", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the recording", nil)
		return
	}
	if !s.mayHearCall(w, r, rec.CallID) {
		return
	}
	if s.recordings == nil {
		writeError(w, http.StatusNotFound, CodeNotFound, "recording storage is not configured", nil)
		return
	}

	audio, _, err := s.recordings.Open(r.Context(), rec.ObjectKey)
	if err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, "the audio is no longer stored", nil)
		return
	}
	defer audio.Close()

	w.Header().Set("Content-Type", "audio/wav")
	http.ServeContent(w, r, rec.CallID.String()+".wav", rec.CreatedAt, audio)
}

// reviewRequest is a reviewer scoring a recording.
type reviewRequest struct {
	Scores     map[string]int `json:"scores"`
	TotalScore int            `json:"totalScore"`
	Notes      string         `json:"notes"`
}

// CreateRecordingReview records a quality review against a recording.
func (s *Server) CreateRecordingReview(w http.ResponseWriter, r *http.Request, recordingID uuid.UUID) {
	var req reviewRequest
	if !decode(w, r, &req) {
		return
	}
	if req.TotalScore < 0 || req.TotalScore > 100 {
		writeError(w, http.StatusBadRequest, CodeValidationFailed, "totalScore out of range",
			map[string]any{"min": 0, "max": 100})
		return
	}

	rec, err := s.ledger.GetRecording(r.Context(), recordingID)
	if err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, "no such recording", nil)
		return
	}

	if !s.mayReviewCall(w, r, rec.CallID) {
		return
	}

	// A score is a person's judgement and reviewer_id must point at somebody
	// who can be asked about it. The contract enforces that by giving this
	// operation no bearer alternative at all — a key cannot reach it, whatever
	// scopes it holds — so the subject here is always a user.
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	review, err := s.ledger.InsertQualityReview(r.Context(), store.QualityReview{
		RecordingID: rec.ID,
		CallID:      rec.CallID,
		ReviewerID:  ac.ActorUserID,
		Scores:      req.Scores,
		TotalScore:  req.TotalScore,
		Notes:       req.Notes,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot save the review", nil)
		return
	}
	writeJSON(w, http.StatusCreated, review)
}

// ListCallReviews lists a call's reviews.
func (s *Server) ListCallReviews(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	if !s.mayReviewCall(w, r, callID) {
		return
	}
	reviews, err := s.ledger.ReviewsByCall(r.Context(), callID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot list reviews", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": reviews})
}
