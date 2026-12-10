// SPDX-License-Identifier: Apache-2.0

package outbound

// An AI outbound call needs a DID whose bound flow has a published revision
// (#865). A flow that exists only as a draft is refused as ErrFlowless before
// anything is dialled or recorded, just like a DID with no flow bound at all.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

type fakeFlows struct {
	mu        sync.Mutex
	published map[uuid.UUID]*flow.Spec
	err       error
}

func (f *fakeFlows) PublishedSpec(_ context.Context, id uuid.UUID) (*flow.Spec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	spec, ok := f.published[id]
	if !ok {
		return nil, store.ErrFlowNotPublished
	}
	return spec, nil
}

func (f *fakeFlows) publish(id uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.published == nil {
		f.published = map[uuid.UUID]*flow.Spec{}
	}
	f.published[id] = &flow.Spec{ID: "published"}
}

func TestDialAIRequiresAPublishedFlow(t *testing.T) {
	t.Parallel()
	draftFlowID := uuid.Must(uuid.NewV7())
	publishedFlowID := uuid.Must(uuid.NewV7())
	flows := &fakeFlows{
		published: map[uuid.UUID]*flow.Spec{
			publishedFlowID: {ID: "published"},
		},
	}

	for _, tc := range []struct {
		name string
		did  catalog.DID
		want error
	}{
		{
			name: "draft-only flow",
			did:  catalog.DID{Number: "95201", FlowID: &draftFlowID, IsEnabled: true, AllowOutbound: true},
			want: ErrFlowless,
		},
		{
			name: "published flow",
			did:  catalog.DID{Number: "95202", FlowID: &publishedFlowID, IsEnabled: true, AllowOutbound: true},
			want: nil,
		},
		{
			name: "no flow",
			did:  catalog.DID{Number: "95203", IsEnabled: true, AllowOutbound: true},
			want: ErrFlowless,
		},
		{
			name: "inbound-only with draft-only flow still reports ErrDIDNotOutbound",
			did:  catalog.DID{Number: "95204", FlowID: &draftFlowID, IsEnabled: true, AllowInbound: true},
			want: ErrDIDNotOutbound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sw := &fakeSwitch{}
			s := testService(t, sw, nil).WithFlows(flows)
			s.dids = fakeDIDs{tc.did}

			id := uuid.Must(uuid.NewV7())
			_, err := s.DialAI(context.Background(), AIDialRequest{
				CallID: id, To: "13912345678", DIDNumber: tc.did.Number,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("DialAI error = %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				if n := len(sw.originateList()); n != 0 {
					t.Errorf("a refused call (%v) originated %d times", tc.want, n)
				}
				if s.lines.Holds(id) || s.lines.InUse(tc.did.Number) != 0 {
					t.Errorf("a refused call held an outbound line")
				}
				s.mu.Lock()
				pending, jobs, legJobs := len(s.pending), len(s.jobs), len(s.legJobs)
				s.mu.Unlock()
				if pending != 0 || jobs != 0 || legJobs != 0 {
					t.Errorf("state left behind: pending=%d jobs=%d legJobs=%d", pending, jobs, legJobs)
				}
				return
			}
			if n := len(sw.originateList()); n != 1 {
				t.Errorf("originates = %d, want 1", n)
			}
		})
	}
}

// Publication is read on each placement: a draft-only DID is refused, and once
// its flow is published the same DID places calls.
func TestDialAISucceedsOnceTheFlowIsPublished(t *testing.T) {
	t.Parallel()
	flowID := uuid.Must(uuid.NewV7())
	flows := &fakeFlows{}
	sw := &fakeSwitch{}
	s := testService(t, sw, nil).WithFlows(flows)
	s.dids = fakeDIDs{{Number: "95210", FlowID: &flowID, IsEnabled: true, AllowOutbound: true}}

	if _, err := s.DialAI(context.Background(), AIDialRequest{To: "13912345678", DIDNumber: "95210"}); !errors.Is(err, ErrFlowless) {
		t.Fatalf("before publish: %v, want ErrFlowless", err)
	}
	if n := len(sw.originateList()); n != 0 {
		t.Fatalf("before publish: originates = %d, want 0", n)
	}

	flows.publish(flowID)

	if _, err := s.DialAI(context.Background(), AIDialRequest{To: "13912345678", DIDNumber: "95210"}); err != nil {
		t.Fatalf("after publish: %v", err)
	}
	if n := len(sw.originateList()); n != 1 {
		t.Errorf("after publish: originates = %d, want 1", n)
	}
}

// A store failure while checking publication fails closed: nothing is dialled
// and the error is not mistaken for an unpublished flow.
func TestDialAIFailsClosedWhenFlowLookupFails(t *testing.T) {
	t.Parallel()
	flowID := uuid.Must(uuid.NewV7())
	storeErr := errors.New("database unreachable")
	sw := &fakeSwitch{}
	s := testService(t, sw, nil).WithFlows(&fakeFlows{err: storeErr})
	s.dids = fakeDIDs{{Number: "95211", FlowID: &flowID, IsEnabled: true, AllowOutbound: true}}

	_, err := s.DialAI(context.Background(), AIDialRequest{To: "13912345678", DIDNumber: "95211"})
	if !errors.Is(err, storeErr) {
		t.Fatalf("DialAI error = %v, want wrapped %v", err, storeErr)
	}
	if errors.Is(err, ErrFlowless) {
		t.Errorf("a store error was misreported as ErrFlowless")
	}
	if n := len(sw.originateList()); n != 0 {
		t.Errorf("originates = %d, want 0", n)
	}
}
