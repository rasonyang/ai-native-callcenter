// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
)

// #1091: a colleague dials the extension of an agent who is on a call. The page
// shows the first call of GET /calls/mine, and that stays the one the agent is
// on, for a session and for an API key acting for the agent. Needs
// AICC_TEST_DATABASE_URL.
func TestTheCallAnAgentIsOnStaysFirstWhenAnotherIsOffered(t *testing.T) {
	f := newSignOutFloor(t)
	_, key := f.issueKey(f.admin, "calls:read:own")
	current := f.queueCall(true)
	offered := f.mariaDialsWei()
	want := []uuid.UUID{current.id, f.callOf(offered.channel)}

	for name, as := range map[string]call{
		"session": {cookie: f.wei.cookie},
		"API key": {bearer: key, actAs: f.wei.agentID.String()},
	} {
		as.method, as.path = http.MethodGet, "/calls/mine"
		// Many reads: one in the right order proves nothing.
		for read := range 50 {
			got := f.do(as)
			if got.status != http.StatusOK {
				t.Fatalf("%s: GET /calls/mine = %d: %.200s", name, got.status, got.body)
			}
			var list api.CallList
			if err := json.Unmarshal(got.body, &list); err != nil {
				t.Fatalf("%s: decode the calls: %v", name, err)
			}
			var ids []uuid.UUID
			for _, item := range list.Items {
				ids = append(ids, item.CallID)
			}
			if !slices.Equal(ids, want) {
				t.Fatalf("%s: read %d lists %v, want %v", name, read, ids, want)
			}
		}
	}
}
