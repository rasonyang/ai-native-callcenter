// SPDX-License-Identifier: Apache-2.0

package httpapi

// POST /calls with kind=AI_OUTBOUND refuses a DID whose bound flow has never
// been published with 409 CONFLICT before anything is dialled or written, and
// accepts the same request with 201 once the flow is published (#865). Real
// PostgreSQL for the flow store and ledger, the real outbound service, and a
// switch that counts what it is told.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

func TestAnAIOutboundCallWithAnUnpublishedFlowIsRefusedUntilPublished(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.ScratchDSN(t, "didunpub"), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	rawSpec, err := json.Marshal(outageFlow(1))
	if err != nil {
		t.Fatalf("marshal flow spec: %v", err)
	}
	draftFlowID, err := st.Flows().Create(ctx, "draft-only-flow", "Draft Only", rawSpec)
	if err != nil {
		t.Fatalf("create draft flow: %v", err)
	}

	dids := &editableDIDs{dids: []catalog.DID{
		{
			ID: uuid.Must(uuid.NewV7()), Number: "95401", Language: "en",
			FlowID: &draftFlowID, IsEnabled: true, AllowOutbound: true,
		},
		{
			ID: uuid.Must(uuid.NewV7()), Number: "95402", Language: "en",
			IsEnabled: true, AllowOutbound: true,
		},
	}}
	sw := &countingSwitch{}
	svc := outbound.New(
		outbound.Config{EndpointFormat: "sofia/gateway/pstn_gateway/%s"},
		sw, dids, nil,
		st.Ledger().HasCDR,
		func(uuid.UUID) bool { return false },
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	).WithFlows(st.Flows())
	s := &dncStack{t: t, st: st, sw: sw, server: &Server{
		cfg: config.Config{}, outbound: svc,
		agents: dialerPresence{}, agentDir: dialerDirectory{},
	}}

	session := AuthContext{
		Kind: SubjectUser, SubjectID: uuid.Must(uuid.NewV7()), SubjectName: "ada",
		scopes: grantedScopes(auth.RoleAdmin),
	}
	callers := []struct {
		name string
		ac   AuthContext
	}{{"session cookie", session}, {"API key", keySubject()}}

	dial := func(ac AuthContext, did string) (int, string, string, uuid.UUID) {
		id := uuid.Must(uuid.NewV7())
		a := s.post(ac, fmt.Sprintf(
			`{"kind":"AI_OUTBOUND","did":%q,"to":"13912345678","callId":"%s"}`, did, id))
		var env struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(a.body, &env)
		return a.status, a.Error.Code, env.Error.Message, id
	}

	// Before publish: both credentials get 409 CONFLICT, no originate, no CDR.
	for _, c := range callers {
		for _, tc := range []struct{ name, did string }{
			{"draft-only flow", "95401"},
			{"no flow", "95402"},
		} {
			before := sw.count()
			status, code, msg, id := dial(c.ac, tc.did)
			if status != http.StatusConflict || code != "CONFLICT" {
				t.Errorf("%s, %s: %d %q, want 409 CONFLICT", c.name, tc.name, status, code)
			}
			if msg != "the DID has no published flow" {
				t.Errorf("%s, %s: message %q, want %q", c.name, tc.name, msg, "the DID has no published flow")
			}
			if sw.count() != before || s.hasCDR(id) {
				t.Errorf("%s, %s: a refused call originated or wrote a CDR", c.name, tc.name)
			}
		}
	}

	// Publish the flow, then repeat the exact same request with both credentials.
	if err := st.Flows().Publish(ctx, draftFlowID, "initial publish"); err != nil {
		t.Fatalf("publish flow: %v", err)
	}
	for _, c := range callers {
		before := sw.count()
		status, code, _, _ := dial(c.ac, "95401")
		if status != http.StatusCreated {
			t.Errorf("%s after publish: %d %q, want 201", c.name, status, code)
		}
		if sw.count() != before+1 {
			t.Errorf("%s after publish: originates = %d, want %d", c.name, sw.count(), before+1)
		}
	}
}
