// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// switchReplies is a switch whose answer to each command is the function's.
type switchReplies func(cmd string) (string, error)

func (f switchReplies) API(cmd string) (string, error) { return f(cmd) }
func (f switchReplies) BgAPI(string) (string, error)   { return "", errors.New("not used") }
func (f switchReplies) IsUp() bool                     { return true }

// listedQueues is a catalogue holding these queues, or failing to say.
type listedQueues struct {
	catalog.Store
	queues []catalog.Queue
	err    error
}

func (s listedQueues) ListQueues(context.Context) ([]catalog.Queue, error) { return s.queues, s.err }

func TestReloadQueuesAnswersAFailureForWhatItIs(t *testing.T) {
	t.Parallel()
	var queues []catalog.Queue
	for _, name := range []string{"q1", "q2", "q3", "q4"} {
		queues = append(queues, catalog.Queue{Name: name, IsEnabled: true})
	}
	const listing = "name|strategy|\nq1|x\nq2|x\nq3|x\nq4|x\ngone|x\n+OK\n"
	healthy := func(cmd string) (string, error) {
		if cmd == "callcenter_config queue list" {
			return listing, nil
		}
		return "+OK\n", nil
	}
	failing := func(command, reply string, err error) switchReplies {
		return func(cmd string) (string, error) {
			if cmd == command {
				return reply, err
			}
			return healthy(cmd)
		}
	}
	for _, tt := range []struct {
		name     string
		sw       switchReplies
		storeErr error
		status   int
		code     ErrorCode
	}{
		{"down at the start", failing("callcenter_config queue list", "", esl.ErrDown), nil,
			http.StatusServiceUnavailable, CodeSwitchDown},
		{"down after the third reload", failing("callcenter_config queue reload q4", "", esl.ErrDown), nil,
			http.StatusServiceUnavailable, CodeSwitchDown},
		{"a reload unconfirmed", failing("callcenter_config queue reload q2", "", esl.ErrTimeout), nil,
			http.StatusInternalServerError, CodeInternal},
		{"a reload refused", failing("callcenter_config queue reload q2", "-ERR Invalid Queue not found!\n", nil), nil,
			http.StatusInternalServerError, CodeInternal},
		{"the listing refused", failing("callcenter_config queue list", "-ERR Invalid!\n", nil), nil,
			http.StatusInternalServerError, CodeInternal},
		{"the database down", healthy, errors.New("connection refused"),
			http.StatusServiceUnavailable, CodeStorageDown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := &Server{catalog: catalog.NewService(listedQueues{queues: queues, err: tt.storeErr},
				telephony.NewAdapter(tt.sw, "aicc.test"), nil)}
			w := httptest.NewRecorder()

			s.ReloadQueues(w, httptest.NewRequest(http.MethodPost, "/", nil))

			if w.Code != tt.status {
				t.Errorf("status = %d, want %d: %s", w.Code, tt.status, w.Body)
			}
			if got := errorCodeOf(t, w); got != string(tt.code) {
				t.Errorf("code = %q, want %q", got, tt.code)
			}
			// Nothing is reported as done: no queue is named.
			for _, name := range []string{"q1", "q2", "q3", "q4", "gone", "reloaded", "unloaded"} {
				if strings.Contains(w.Body.String(), `"`+name) {
					t.Errorf("the refusal names %s: %s", name, w.Body)
				}
			}
		})
	}
}

// The operation has a scope of its own: it reloads and can write nothing, and
// config:write does not carry it.
func TestOnlyItsOwnScopeReloadsTheQueues(t *testing.T) {
	sw := switchReplies(func(string) (string, error) { return "+OK\n", nil })
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Catalog = catalog.NewService(st.Catalog(), telephony.NewAdapter(sw, "aicc.test"), st.Catalog())
	})
	admin := f.seedAdmin()
	if _, err := f.st.Accounts().Provision(context.Background(), store.NewAccount{
		Username: "sofia", PasswordHash: fixturePasswordHash(), DisplayName: "sofia",
		Role: string(auth.RoleSupervisor),
	}); err != nil {
		t.Fatalf("provision supervisor: %v", err)
	}
	supervisor := f.signIn("sofia")
	_, reloadKey := f.issueKey(admin, "queues:reload")
	_, configKey := f.issueKey(admin, "config:write", "config:read")

	reload := func(c call) reply { c.method, c.path = http.MethodPost, "/queues/reload"; return f.do(c) }
	const nothing = `{"reloaded":[],"unloaded":[],"kept":[]}`
	for who, c := range map[string]call{
		"a key with queues:reload": {bearer: reloadKey},
		"an administrator":         {cookie: admin},
	} {
		if got := reload(c); got.status != http.StatusOK || strings.TrimSpace(string(got.body)) != nothing {
			t.Errorf("%s: %d %s, want 200 %s", who, got.status, got.body, nothing)
		}
	}
	for who, c := range map[string]call{
		"a key with config:write": {bearer: configKey},
		"a supervisor":            {cookie: supervisor},
		"an agent":                {cookie: f.agent.cookie},
	} {
		if got := reload(c); got.status != http.StatusForbidden || got.code != "INSUFFICIENT_SCOPE" {
			t.Errorf("%s: %d %s, want 403 INSUFFICIENT_SCOPE", who, got.status, got.code)
		}
	}

	body := map[string]any{"name": "support", "extNumber": "7001"}
	const queuePath = "/queues/019ffa1d-0dc1-7b9e-b124-cffb41e90a3d"
	for _, write := range []call{
		{method: http.MethodPost, path: "/queues", body: body},
		{method: http.MethodPut, path: queuePath, body: body},
		{method: http.MethodDelete, path: queuePath},
	} {
		write.bearer = reloadKey
		if got := f.do(write); got.status != http.StatusForbidden || got.code != "INSUFFICIENT_SCOPE" {
			t.Errorf("queues:reload on %s %s: %d %s, want 403", write.method, write.path, got.status, got.code)
		}
	}

	// An unknown queue is not found, though delete reads the queues first.
	if got := f.do(call{method: http.MethodDelete, path: queuePath, cookie: admin}); got.status != http.StatusNotFound {
		t.Errorf("deleting an unknown queue: %d %s, want 404", got.status, got.body)
	}
}
