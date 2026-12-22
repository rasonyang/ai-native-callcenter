// SPDX-License-Identifier: Apache-2.0

package agents_test

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// heldStore is the real store with a point to stop at: between a change's read
// of the stored state and its write.
type heldStore struct {
	*store.AgentStore
	mu      sync.Mutex
	read    chan struct{}
	release chan struct{}
}

// holdNextChange stops the next change once it has read the state it is
// decided against, until release is closed.
func (h *heldStore) holdNextChange() (read <-chan struct{}, release chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.read, h.release = make(chan struct{}), make(chan struct{})
	return h.read, h.release
}

func (h *heldStore) hold() {
	h.mu.Lock()
	read, release := h.read, h.release
	h.read, h.release = nil, nil
	h.mu.Unlock()
	if read != nil {
		close(read)
		<-release
	}
}

func (h *heldStore) ChangePresence(ctx context.Context, id uuid.UUID, signInAt string,
	apply func(*agents.Presence) error) (agents.Presence, error) {
	return h.AgentStore.ChangePresence(ctx, id, signInAt, func(p *agents.Presence) error {
		h.hold()
		return apply(p)
	})
}

func presence(t *testing.T, on *instance, id uuid.UUID) agents.Presence {
	t.Helper()
	p, err := on.svc.Presence(t.Context(), id)
	if err != nil {
		t.Fatalf("%s: Presence() error = %v", on.name, err)
	}
	return p
}

func wrapUpCall(t *testing.T, on *instance, id uuid.UUID) (uuid.UUID, bool) {
	t.Helper()
	callID, ok, err := on.svc.WrapUpCall(t.Context(), id)
	if err != nil {
		t.Fatalf("%s: WrapUpCall() error = %v", on.name, err)
	}
	return callID, ok
}

func device(t *testing.T, on *instance, extension string) (isRegistered, isInService, isKnown bool) {
	t.Helper()
	isRegistered, isInService, isKnown, err := on.svc.DeviceAtExtension(t.Context(), extension)
	if err != nil {
		t.Fatalf("%s: DeviceAtExtension() error = %v", on.name, err)
	}
	return isRegistered, isInService, isKnown
}
