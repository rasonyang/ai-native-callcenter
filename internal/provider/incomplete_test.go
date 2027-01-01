// SPDX-License-Identifier: Apache-2.0

package provider

import "testing"

// Only a response the provider reports as completed is known to have all its
// audio (#382).
func TestTheEndOfAResponseSaysWhetherItCompleted(t *testing.T) {
	for status, want := range map[string]bool{statusCompleted: false, "failed": true, "incomplete": true, "": true} {
		t.Run("status="+status, func(t *testing.T) {
			f, session := startControlled(t, QwenProfile())
			f.send(map[string]any{"type": "response.created", "response": map[string]any{"id": "r1"}})
			events := endTurnAndCollect(t, f, session, status)
			if got := events[len(events)-1].IsIncomplete; got != want {
				t.Errorf("IsIncomplete = %v, want %v", got, want)
			}
		})
	}
}
