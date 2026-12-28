// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// stubFlows answers whatever a case needs and remembers what it was handed.
type stubFlows struct {
	summary  store.FlowSummary
	detail   store.FlowDetail
	revision store.FlowRevision
	err      error
	// load makes the stub read the spec as the store does, so a spec the
	// loader refuses is refused here too.
	load bool

	createdSlug string
	createdName string
	draft       []byte
	publishNote string
	published   bool
	warnings    []flow.ToolSecretProblem
}

func (f *stubFlows) List(context.Context) ([]store.FlowSummary, error) {
	return []store.FlowSummary{f.summary}, f.err
}

func (f *stubFlows) Summary(context.Context, uuid.UUID) (store.FlowSummary, error) {
	return f.summary, nil
}

func (f *stubFlows) Detail(context.Context, uuid.UUID) (store.FlowDetail, error) {
	return f.detail, f.err
}

func (f *stubFlows) Revision(context.Context, uuid.UUID, uuid.UUID) (store.FlowRevision, error) {
	return f.revision, f.err
}

func (f *stubFlows) CreateWithWarnings(_ context.Context, slug, name string, draft []byte) (uuid.UUID, []flow.ToolSecretProblem, error) {
	if f.load {
		if _, err := flow.Load(draft); err != nil {
			return uuid.Nil, nil, err
		}
	}
	f.createdSlug, f.createdName, f.draft = slug, name, draft
	return f.summary.ID, f.warnings, f.err
}

func (f *stubFlows) UpdateDraftWithWarnings(_ context.Context, _ uuid.UUID, name string, draft []byte) ([]flow.ToolSecretProblem, error) {
	if f.load {
		if _, err := flow.Load(draft); err != nil {
			return nil, err
		}
	}
	f.createdName, f.draft = name, draft
	return f.warnings, f.err
}

func (f *stubFlows) Publish(_ context.Context, _ uuid.UUID, note string) error {
	f.publishNote, f.published = note, true
	return f.err
}

const validSpecBody = `{"id":"probe","specVersion":"v2","initialNode":"welcome",` +
	`"global":{"persona":"A helpful assistant."},` +
	`"nodes":{"welcome":{"instruction":"Greet the caller."}}}`

func flowStub() *stubFlows {
	return &stubFlows{summary: store.FlowSummary{
		ID: uuid.Must(uuid.NewV7()), Slug: "probe", Name: "Probe",
		HasUnpublishedChanges: true,
		CreatedAt:             time.Now(), UpdatedAt: time.Now(),
	}}
}

// Each failure the operator can act on says something different: a slug in use
// is a name to change, a missing flow is a stale link, a storage fault is
// neither and must not be dressed up as either.
func TestFlowFailuresAreToldApart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"a slug already taken", &pgconn.PgError{Code: "23505"}, http.StatusConflict},
		{"a flow that is gone", store.ErrFlowNotFound, http.StatusNotFound},
		{"a revision the flow does not have", store.ErrFlowRevisionNotFound, http.StatusNotFound},
		{"storage down", context.DeadlineExceeded, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &Server{flows: flowStub()}
			rec := httptest.NewRecorder()
			s.writeFlowError(rec, httptest.NewRequest(http.MethodGet, "/", nil), tc.err)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// The slug is the identity automation updates a flow by. One with a space or a
// capital in it is not a thing `aicc flowadd -slug` can name back.
func TestASlugMustBeOneAutomationCanName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		slug string
		want int
	}{
		{"novanet_support", http.StatusCreated},
		{"support-en", http.StatusCreated},
		{"NovaNet", http.StatusUnprocessableEntity},
		{"nova net", http.StatusUnprocessableEntity},
		{"", http.StatusUnprocessableEntity},
		{"-leading", http.StatusUnprocessableEntity},
	} {
		t.Run(tc.slug, func(t *testing.T) {
			t.Parallel()
			f := flowStub()
			s := &Server{flows: f}
			rec := httptest.NewRecorder()
			body, _ := json.Marshal(map[string]any{
				"slug": tc.slug, "name": "Probe", "spec": json.RawMessage(validSpecBody),
			})
			s.CreateFlow(rec, post(string(body)))
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// A revision is served as the column holds it, numbers included: one an older
// version wrote beyond what a float64 carries comes back digit for digit
// rather than rounded into a different document.
func TestARevisionIsServedDigitForDigit(t *testing.T) {
	t.Parallel()
	f := flowStub()
	f.revision = store.FlowRevision{
		FlowRevisionSummary: store.FlowRevisionSummary{
			ID: uuid.Must(uuid.NewV7()), Note: "imported", CreatedAt: time.Now(), IsPublished: false,
		},
		Spec: []byte(`{"id": "probe", "global": {"maxTurns": 12345678901234567890, "temperature": 0.70}}`),
	}
	s := &Server{flows: f}
	rec := httptest.NewRecorder()

	s.GetFlowRevision(rec, httptest.NewRequest(http.MethodGet, "/", nil), f.summary.ID, f.revision.ID)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`12345678901234567890`, `0.70`, `"note":"imported"`, `"isPublished":false`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("body lacks %s: %s", want, rec.Body.String())
		}
	}
}
