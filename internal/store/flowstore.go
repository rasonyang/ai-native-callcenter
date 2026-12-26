// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// FlowStore keeps conversation flows.
//
// The draft is what an author edits; a revision is an immutable copy taken at
// publish time. Calls only ever run the published revision, so an edit in
// progress can never change what a live number does.
type FlowStore struct {
	q *queries.Queries
	// publishRules are what this deployment demands of a flow on top of it
	// being loadable. See Store.FlowPublishRules.
	publishRules []flow.Rule
	// draftChecks are warned about when a draft is saved. See
	// Store.FlowDraftChecks.
	draftChecks []flow.Rule
}

// Flows returns the flow store.
func (s *Store) Flows() *FlowStore {
	return &FlowStore{q: s.Queries, publishRules: s.FlowPublishRules, draftChecks: s.FlowDraftChecks}
}

// draftProblems runs the draft checks over a spec and returns the structured
// warnings and the rule failures. Nothing is logged here: only a draft that was
// actually stored gets the "flow draft saved" line.
func (f *FlowStore) draftProblems(spec *flow.Spec) ([]flow.ToolSecretProblem, []error) {
	var warnings []flow.ToolSecretProblem
	var failures []error
	for _, check := range f.draftChecks {
		if err := check(spec); err != nil {
			failures = append(failures, err)
			var secrets *flow.ToolSecretsError
			if errors.As(err, &secrets) {
				warnings = append(warnings, secrets.Problems...)
			}
		}
	}
	return warnings, failures
}

// logDraftProblems logs what the draft checks found in a saved draft. Only
// rule problems are logged, which name tools, headers and variables and never
// a value.
func logDraftProblems(ctx context.Context, flowID uuid.UUID, slug string, spec *flow.Spec, failures []error) {
	for _, err := range failures {
		slog.WarnContext(ctx, "flow draft saved with a problem that will block its publish",
			"flow", slug, "flowId", flowID, "specId", spec.ID, "problem", err.Error())
	}
}

// ErrFlowNotPublished distinguishes a flow that exists but has never been
// published from one that does not exist.
var ErrFlowNotPublished = errors.New("store: flow has no published revision")

// ErrFlowNotFound is asked for a flow that is not there.
var ErrFlowNotFound = errors.New("store: no such flow")

// FlowSummary is a flow's identity and publication state, without its spec:
// a roster of flows has no business shipping every document.
type FlowSummary struct {
	ID                  uuid.UUID
	Slug                string
	Name                string
	PublishedRevisionID *uuid.UUID
	// PublishedAt is nil while the flow has never gone live.
	PublishedAt *time.Time
	// HasUnpublishedChanges is the gap between what is written and what
	// answers the phone: the draft differs from the published revision, or
	// nothing is published at all.
	HasUnpublishedChanges bool
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// FlowRevisionSummary is one publish that happened. The snapshot itself is not
// carried: a history of thirty publishes has no business shipping thirty
// specs, and Revision reads the one that is wanted.
type FlowRevisionSummary struct {
	ID          uuid.UUID
	Note        string
	CreatedAt   time.Time
	IsPublished bool
}

// FlowRevision is one publish with the spec it stored, byte for byte as the
// column holds it.
type FlowRevision struct {
	FlowRevisionSummary
	Spec []byte
}

// ErrFlowRevisionNotFound is asked for a revision the flow does not have:
// one that does not exist, or one that belongs to another flow.
var ErrFlowRevisionNotFound = errors.New("store: no such revision of this flow")

// FlowDetail is one flow with the draft an author edits and the publishes
// behind it.
type FlowDetail struct {
	Flow      FlowSummary
	DraftSpec []byte
	Revisions []FlowRevisionSummary
}

// HasPublishedRevision reports whether a flow has a published revision without
// loading or parsing its spec. Returns false for a flow that has never been
// published or does not exist.
func (f *FlowStore) HasPublishedRevision(ctx context.Context, flowID uuid.UUID) (bool, error) {
	ok, err := f.q.HasPublishedFlowRevision(ctx, flowID)
	if err != nil {
		return false, fmt.Errorf("check published revision for flow %s: %w", flowID, err)
	}
	return ok, nil
}

// PublishedSpec loads and parses the published revision of a flow.
//
// Validation runs again here even though publishing validated: the parsed spec
// is what a live call will follow, and trusting stored bytes over the current
// loader's rules is how version drift becomes a mid-call surprise.
func (f *FlowStore) PublishedSpec(ctx context.Context, flowID uuid.UUID) (*flow.Spec, error) {
	raw, err := f.q.GetPublishedSpec(ctx, flowID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrFlowNotPublished
		}
		return nil, fmt.Errorf("load published flow %s: %w", flowID, err)
	}
	spec, err := loadStoredRevision(ctx, flowID, raw)
	if err != nil {
		return nil, fmt.Errorf("published flow %s: %w", flowID, err)
	}
	return spec, nil
}

// loadStoredRevision loads a published revision on a read path: a call
// resolving its number's flow, a campaign loading its own. A field the spec
// does not declare is logged, one warning each, and the flow runs: a row
// stored before the loader refused such a key, or by a version that declares
// it, must never stop a number from answering. Every write path refuses the
// same key (flow.Load).
func loadStoredRevision(ctx context.Context, flowID uuid.UUID, raw []byte) (*flow.Spec, error) {
	spec, unknown, err := flow.LoadTolerant(raw)
	if err != nil {
		return nil, err
	}
	for _, field := range unknown {
		slog.WarnContext(ctx, "published flow has a field the spec does not declare; loading it anyway",
			"flowId", flowID, "specId", spec.ID, "problem", field.String())
	}
	return spec, nil
}

// Create stores a new flow with a draft. The draft must already be a valid
// spec: there is no point storing what could never publish.
func (f *FlowStore) Create(ctx context.Context, slug, name string, draft []byte) (uuid.UUID, error) {
	id, _, err := f.CreateWithWarnings(ctx, slug, name, draft)
	return id, err
}

// CreateWithWarnings is Create, also returning the draft-check problems the
// API reports as warnings. The draft is stored either way: a warning names
// what will block publishing, not what blocks saving.
func (f *FlowStore) CreateWithWarnings(ctx context.Context, slug, name string, draft []byte) (uuid.UUID, []flow.ToolSecretProblem, error) {
	spec, err := flow.Load(draft)
	if err != nil {
		return uuid.Nil, nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, nil, err
	}
	warnings, failures := f.draftProblems(spec)
	_, err = f.q.CreateFlow(ctx, queries.CreateFlowParams{
		ID: id, Slug: slug, Name: name, DraftSpec: draft,
	})
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("create flow %s: %w", slug, err)
	}
	logDraftProblems(ctx, id, slug, spec, failures)
	return id, warnings, nil
}

// Publish snapshots the current draft as an immutable revision and points the
// flow at it.
//
// This is where the deployment's own rules refuse, and only here. A draft is
// something an author is still working on; publishing is the one operation a
// caller can hear, so it is the one that has to be answerable on this
// installation rather than merely well formed.
func (f *FlowStore) Publish(ctx context.Context, flowID uuid.UUID, note string) error {
	record, err := f.q.GetFlow(ctx, flowID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFlowNotFound
		}
		return fmt.Errorf("publish flow %s: %w", flowID, err)
	}
	spec, err := flow.Load(record.DraftSpec)
	if err != nil {
		return fmt.Errorf("publish flow %s: draft is not publishable: %w", flowID, err)
	}
	for _, rule := range f.publishRules {
		if err := rule(spec); err != nil {
			return err
		}
	}
	// A campaign call has no way to a person (design 10 section 10), so a
	// revision that adds one cannot go live under a campaign that has not
	// finished. A draft is free to change; only publishing is refused.
	if err := refuseTransferWhileCampaigned(spec,
		func() (int64, error) { return f.q.CountLiveCampaignsOnFlow(ctx, &flowID) },
		"PUBLISH_BLOCKED",
		"this revision can transfer the caller to a person, and a campaign that has not finished dials with this flow; cancel the campaign or remove the transfer"); err != nil {
		return err
	}

	revisionID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	if _, err := f.q.CreateFlowRevision(ctx, queries.CreateFlowRevisionParams{
		ID: revisionID, FlowID: flowID, Spec: record.DraftSpec, Note: note,
	}); err != nil {
		return fmt.Errorf("snapshot flow %s: %w", flowID, err)
	}
	if err := f.q.SetPublishedRevision(ctx, queries.SetPublishedRevisionParams{
		ID: flowID, PublishedRevisionID: &revisionID,
	}); err != nil {
		return fmt.Errorf("point flow %s at its revision: %w", flowID, err)
	}
	return nil
}

// UpdateDraft replaces a flow's draft.
//
// It validates for the same reason Create does: a draft that cannot publish is
// a spec nobody can use, and storing it only moves the failure to whoever
// presses Publish. The name travels with it because both are what an author
// edits; the slug does not, being the identity automation updates the flow by.
func (f *FlowStore) UpdateDraft(ctx context.Context, flowID uuid.UUID, name string, draft []byte) error {
	_, err := f.UpdateDraftWithWarnings(ctx, flowID, name, draft)
	return err
}

// UpdateDraftWithWarnings is UpdateDraft, also returning the draft-check
// problems the API reports as warnings.
func (f *FlowStore) UpdateDraftWithWarnings(ctx context.Context, flowID uuid.UUID, name string, draft []byte) ([]flow.ToolSecretProblem, error) {
	spec, err := flow.Load(draft)
	if err != nil {
		return nil, err
	}
	warnings, failures := f.draftProblems(spec)
	if _, err := f.q.UpdateFlowDraft(ctx, queries.UpdateFlowDraftParams{
		ID: flowID, Name: name, DraftSpec: draft,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrFlowNotFound
		}
		return nil, fmt.Errorf("update flow %s: %w", flowID, err)
	}
	logDraftProblems(ctx, flowID, flowID.String(), spec, failures)
	return warnings, nil
}

// List returns every flow's identity and publication state.
func (f *FlowStore) List(ctx context.Context) ([]FlowSummary, error) {
	rows, err := f.q.ListFlowSummaries(ctx)
	if err != nil {
		return nil, fmt.Errorf("list flows: %w", err)
	}
	out := make([]FlowSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, FlowSummary{
			ID: row.ID, Slug: row.Slug, Name: row.Name,
			PublishedRevisionID:   row.PublishedRevisionID,
			PublishedAt:           timeOrNil(row.PublishedAt),
			HasUnpublishedChanges: row.HasUnpublishedChanges,
			CreatedAt:             row.CreatedAt.Time,
			UpdatedAt:             row.UpdatedAt.Time,
		})
	}
	return out, nil
}

// Summary is one flow's identity and publication state.
func (f *FlowStore) Summary(ctx context.Context, flowID uuid.UUID) (FlowSummary, error) {
	row, err := f.q.GetFlowSummary(ctx, flowID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return FlowSummary{}, ErrFlowNotFound
		}
		return FlowSummary{}, fmt.Errorf("read flow %s: %w", flowID, err)
	}
	return FlowSummary{
		ID: row.ID, Slug: row.Slug, Name: row.Name,
		PublishedRevisionID:   row.PublishedRevisionID,
		PublishedAt:           timeOrNil(row.PublishedAt),
		HasUnpublishedChanges: row.HasUnpublishedChanges,
		CreatedAt:             row.CreatedAt.Time,
		UpdatedAt:             row.UpdatedAt.Time,
	}, nil
}

// Detail is one flow with its draft and its publication history.
func (f *FlowStore) Detail(ctx context.Context, flowID uuid.UUID) (FlowDetail, error) {
	summary, err := f.Summary(ctx, flowID)
	if err != nil {
		return FlowDetail{}, err
	}
	draft, err := f.q.GetFlowDraft(ctx, flowID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return FlowDetail{}, ErrFlowNotFound
		}
		return FlowDetail{}, fmt.Errorf("read draft of flow %s: %w", flowID, err)
	}
	rows, err := f.q.ListFlowRevisions(ctx, flowID)
	if err != nil {
		return FlowDetail{}, fmt.Errorf("read revisions of flow %s: %w", flowID, err)
	}
	revisions := make([]FlowRevisionSummary, 0, len(rows))
	for _, row := range rows {
		revisions = append(revisions, FlowRevisionSummary{
			ID: row.ID, Note: row.Note,
			CreatedAt: row.CreatedAt.Time, IsPublished: row.IsPublished,
		})
	}
	return FlowDetail{Flow: summary, DraftSpec: draft, Revisions: revisions}, nil
}

// Revision is one revision of a flow with the spec it stored.
//
// Nothing loads the spec. A revision published before today's loader
// tightened a rule is the one a reader most needs to see in order to fix it,
// and restoring it goes through UpdateDraft, which refuses it there with every
// problem it has. Revisions are immutable, so this is a read of history, never
// a way to change it.
func (f *FlowStore) Revision(ctx context.Context, flowID, revisionID uuid.UUID) (FlowRevision, error) {
	row, err := f.q.GetFlowRevision(ctx, queries.GetFlowRevisionParams{FlowID: flowID, ID: revisionID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return FlowRevision{}, ErrFlowRevisionNotFound
		}
		return FlowRevision{}, fmt.Errorf("read revision %s of flow %s: %w", revisionID, flowID, err)
	}
	return FlowRevision{
		FlowRevisionSummary: FlowRevisionSummary{
			ID: row.ID, Note: row.Note,
			CreatedAt: row.CreatedAt.Time, IsPublished: row.IsPublished,
		},
		Spec: row.Spec,
	}, nil
}

// timeOrNil keeps "never happened" distinct from the zero instant.
func timeOrNil(ts pgtype.Timestamptz) *time.Time {
	if !ts.Valid {
		return nil
	}
	t := ts.Time
	return &t
}
