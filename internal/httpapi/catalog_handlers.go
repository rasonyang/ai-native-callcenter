// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// CatalogService is the configuration surface used by the API.
type CatalogService interface {
	Extensions(ctx context.Context) ([]catalog.Extension, error)
	CreateExtension(ctx context.Context, e catalog.Extension) (catalog.Extension, error)
	UpdateExtension(ctx context.Context, e catalog.Extension) (catalog.Extension, error)
	DeleteExtension(ctx context.Context, id uuid.UUID) error
	// ExtensionPassword is separate from the extension so a credential has to
	// be asked for by name and cannot ride along in a list or a form.
	ExtensionPassword(ctx context.Context, id uuid.UUID) (string, error)

	Queues(ctx context.Context) ([]catalog.Queue, error)
	CreateQueue(ctx context.Context, q catalog.Queue, rangeLow, rangeHigh int) (catalog.Queue, error)
	UpdateQueue(ctx context.Context, q catalog.Queue) (catalog.Queue, error)
	DeleteQueue(ctx context.Context, id uuid.UUID) error
	ReloadQueues(ctx context.Context) (catalog.QueueReload, error)

	QueueAgents(ctx context.Context, queueID uuid.UUID) ([]catalog.QueueAgent, error)
	StaffQueue(ctx context.Context, queueID, agentID uuid.UUID, level, position int) error
	UnstaffQueue(ctx context.Context, queueID, agentID uuid.UUID) error

	DIDs(ctx context.Context) ([]catalog.DID, error)
	CreateDID(ctx context.Context, d catalog.DID) (catalog.DID, error)
	UpdateDID(ctx context.Context, d catalog.DID) (catalog.DID, error)
	DeleteDID(ctx context.Context, id uuid.UUID) error
}

//
// Extensions.
//

func (s *Server) ListExtensions(w http.ResponseWriter, r *http.Request) {
	items, err := s.catalog.Extensions(r.Context())
	s.writeList(w, r, items, err)
}

func (s *Server) CreateExtension(w http.ResponseWriter, r *http.Request) {
	in := catalog.NewExtension()
	if !decode(w, r, &in) {
		return
	}
	out, err := s.catalog.CreateExtension(r.Context(), in)
	s.writeCatalog(w, r, out, err, http.StatusCreated)
}

func (s *Server) UpdateExtension(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	in := catalog.NewExtension()
	if !decode(w, r, &in) {
		return
	}
	in.ID = id
	out, err := s.catalog.UpdateExtension(r.Context(), in)
	s.writeCatalog(w, r, out, err, http.StatusOK)
}

func (s *Server) DeleteExtension(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	s.writeDeleted(w, r, s.catalog.DeleteExtension(r.Context(), id))
}

//
// Queues.
//

func (s *Server) ListQueues(w http.ResponseWriter, r *http.Request) {
	items, err := s.catalog.Queues(r.Context())
	s.writeList(w, r, items, err)
}

func (s *Server) CreateQueue(w http.ResponseWriter, r *http.Request) {
	in := catalog.NewQueue()
	if !decode(w, r, &in) {
		return
	}
	// The pool is only consulted when a number has to come out of it; a queue
	// created with one named needs no range and must not fail for want of one.
	var low, high int
	if in.ExtNumber == "" {
		var err error
		if low, high, err = s.cfg.QueuePool(); err != nil {
			slog.ErrorContext(r.Context(), "queue range unusable", "error", err)
			writeError(w, http.StatusInternalServerError, CodeInternal,
				"cannot allocate a number", nil)
			return
		}
	}
	out, err := s.catalog.CreateQueue(r.Context(), in, low, high)
	s.writeCatalog(w, r, out, err, http.StatusCreated)
}

func (s *Server) UpdateQueue(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	in := catalog.NewQueue()
	if !decode(w, r, &in) {
		return
	}
	in.ID = id
	out, err := s.catalog.UpdateQueue(r.Context(), in)
	s.writeCatalog(w, r, out, err, http.StatusOK)
}

func (s *Server) DeleteQueue(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	err := s.catalog.DeleteQueue(r.Context(), id)
	if err == nil {
		s.hub.EndSupervising(id, uuid.Nil)
	}
	s.writeDeleted(w, r, err)
}

// ReloadQueues brings the queues this instance's switch has loaded in line
// with the database. A switch failure is told apart from a database one, and an
// unconfirmed command is a failure too: nothing is reported as done, and the
// caller calls again.
func (s *Server) ReloadQueues(w http.ResponseWriter, r *http.Request) {
	out, err := s.catalog.ReloadQueues(r.Context())
	switch {
	case errors.Is(err, esl.ErrDown):
		writeError(w, http.StatusServiceUnavailable, CodeSwitchDown, "the switch is unreachable", nil)
	case errors.Is(err, catalog.ErrSwitch):
		slog.ErrorContext(r.Context(), "queues not reloaded", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal, "the switch did not reload the queues", nil)
	default:
		s.writeCatalog(w, r, out, err, http.StatusOK)
	}
}

func (s *Server) ListQueueAgents(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	items, err := s.catalog.QueueAgents(r.Context(), id)
	s.writeList(w, r, items, err)
}

// StaffQueue puts an agent on a queue. Who supervises them changes with it, so
// the event streams scoped by the staffing before it end and are opened again;
// UnstaffQueue, DeleteQueue and DeleteAgent do the same.
func (s *Server) StaffQueue(w http.ResponseWriter, r *http.Request, queueID uuid.UUID) {
	var in struct {
		AgentID  uuid.UUID `json:"agentId"`
		Level    int       `json:"level"`
		Position int       `json:"position"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Level == 0 {
		in.Level = 1
	}
	if in.Position == 0 {
		in.Position = 1
	}
	err := s.catalog.StaffQueue(r.Context(), queueID, in.AgentID, in.Level, in.Position)
	if err == nil {
		s.hub.EndSupervising(queueID, in.AgentID)
	}
	s.writeDeleted(w, r, err)
}

func (s *Server) UnstaffQueue(w http.ResponseWriter, r *http.Request, queueID, agentID uuid.UUID) {
	err := s.catalog.UnstaffQueue(r.Context(), queueID, agentID)
	if err == nil {
		s.hub.EndSupervising(queueID, agentID)
	}
	s.writeDeleted(w, r, err)
}

//
// Numbers.
//

func (s *Server) ListDIDs(w http.ResponseWriter, r *http.Request) {
	items, err := s.catalog.DIDs(r.Context())
	if err == nil {
		err = s.markCampaignReady(r.Context(), items)
	}
	s.writeList(w, r, items, err)
}

func (s *Server) CreateDID(w http.ResponseWriter, r *http.Request) {
	in := catalog.NewDID()
	if !decode(w, r, &in) {
		return
	}
	out, err := s.catalog.CreateDID(r.Context(), in)
	out, err = s.withCampaignReady(r.Context(), out, err)
	s.writeCatalog(w, r, out, err, http.StatusCreated)
}

func (s *Server) UpdateDID(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	in := catalog.NewDID()
	if !decode(w, r, &in) {
		return
	}
	in.ID = id
	out, err := s.catalog.UpdateDID(r.Context(), in)
	out, err = s.withCampaignReady(r.Context(), out, err)
	s.writeCatalog(w, r, out, err, http.StatusOK)
}

// withCampaignReady completes a number a write returned.
func (s *Server) withCampaignReady(ctx context.Context, d catalog.DID, err error) (catalog.DID, error) {
	if err != nil {
		return d, err
	}
	one := []catalog.DID{d}
	if err := s.markCampaignReady(ctx, one); err != nil {
		return d, err
	}
	return one[0], nil
}

func (s *Server) DeleteDID(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	s.writeDeleted(w, r, s.catalog.DeleteDID(r.Context(), id))
}

//
// Shared plumbing.
//

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, CodeValidationFailed, "malformed request body", nil)
		return false
	}
	return true
}

func (s *Server) writeList(w http.ResponseWriter, r *http.Request, items any, err error) {
	if err != nil {
		s.writeCatalogError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) writeCatalog(w http.ResponseWriter, r *http.Request, item any, err error, status int) {
	if err != nil {
		s.writeCatalogError(w, r, err)
		return
	}
	writeJSON(w, status, item)
}

func (s *Server) writeDeleted(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		s.writeCatalogError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeCatalogError maps service errors onto the API vocabulary. A unique
// violation from the database is reported as a conflict rather than an
// internal error, because it means the operator picked a number that is taken.
// So is the refusal to delete an extension an agent works at: the database is
// the guard there, and a guard that reports itself as "storage down" teaches
// the operator to retry rather than to unbind.
func (s *Server) writeCatalogError(w http.ResponseWriter, r *http.Request, err error) {
	if status, code, message, params, ok := campaignRefusal(err); ok {
		writeError(w, status, code, message, params)
		return
	}
	switch {
	case violatesConstraint(err, "fk_campaigns_dids"):
		writeError(w, http.StatusConflict, CodeConflict,
			"a campaign dials from this number; delete or cancel the campaign first", nil)
	case violatesConstraint(err, "fk_agents_extensions"):
		writeError(w, http.StatusConflict, CodeExtensionAssignedToAgent,
			"an agent has that extension as their phone; unbind them before deleting it", nil)
	// A write that names a row which does not exist: the request is wrong, not
	// the database. No delete that answers here can raise these three.
	case violatesConstraint(err, "fk_queue_agents_agents"):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, "no such agent",
			map[string]any{"field": "agentId", "rule": "AGENT_NOT_FOUND"})
	case violatesConstraint(err, "fk_dids_flows"):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, "no such flow",
			map[string]any{"field": "flowId", "rule": "FLOW_NOT_FOUND"})
	case violatesConstraint(err, "fk_dids_queues"):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, "no such queue",
			map[string]any{"field": "fallbackQueueId", "rule": "QUEUE_NOT_FOUND"})
	case errors.Is(err, catalog.ErrValidation):
		// The refusal names its field and rule so the form can highlight the
		// input it belongs to; the message stays for API callers reading raw
		// responses.
		var invalid *catalog.ValidationError
		var params map[string]any
		if errors.As(err, &invalid) {
			params = map[string]any{"rule": invalid.Rule}
			if invalid.Field != "" {
				params["field"] = invalid.Field
			}
		}
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, err.Error(), params)
	// The second is a queue deleted while an agent was being put on it.
	case errors.Is(err, catalog.ErrNotFound), violatesConstraint(err, "fk_queue_agents_queues"):
		writeError(w, http.StatusNotFound, CodeNotFound, "not found", nil)
	case isUniqueViolation(err):
		writeError(w, http.StatusConflict, CodeConflict, "that identifier is already in use", nil)
	default:
		slog.ErrorContext(r.Context(), "catalog request failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot complete the change", nil)
	}
}
