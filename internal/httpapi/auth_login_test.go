// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #1103: the login and GET /auth/me say the same about the agent's phone.
// Everything here goes through the real router, service and database.

// devicePart is what both answers say about the phone.
type devicePart struct {
	IsDeviceRegistered *bool   `json:"isDeviceRegistered"`
	DeviceAccount      *string `json:"deviceAccount"`
}

// expectDevice checks an answer's two fields; an empty account means the phone
// is not registered.
func expectDevice(t *testing.T, what string, got reply, account string) {
	t.Helper()
	var d devicePart
	if err := json.Unmarshal(got.body, &d); err != nil || got.status != http.StatusOK || d.IsDeviceRegistered == nil {
		t.Errorf("%s = %d %.300s (%v), want 200 with isDeviceRegistered", what, got.status, got.body, err)
		return
	}
	said := ""
	if d.DeviceAccount != nil {
		said = *d.DeviceAccount
	}
	if *d.IsDeviceRegistered != (account != "") || said != account || (d.DeviceAccount != nil) != (account != "") {
		t.Errorf("%s = %.300s, want the registered phone %q", what, got.body, account)
	}
}

// login signs in and returns the answer with the session cookie it set, empty
// when it set none.
func (f *fixture) login(username, password string) (got reply, cookie string) {
	f.t.Helper()
	got = f.do(call{method: http.MethodPost, path: "/auth/login",
		body: map[string]string{"username": username, "password": password}})
	for _, c := range (&http.Response{Header: got.header}).Cookies() {
		if c.Name == "aicc_session" {
			cookie = c.Value
		}
	}
	return got, cookie
}

func TestLoginAndMeAgreeOnThePhone(t *testing.T) {
	var svc *agents.Service
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		svc = agents.NewService(st.Agents(), noSwitch{}, d.Hub)
		d.Agents = svc
	})
	_, supervisor := f.accountAndSession("login-supervisor", auth.RoleSupervisor, 1200)
	_, admin := f.accountAndSession("login-admin", auth.RoleAdmin, 0)
	if admin.AgentID != nil {
		t.Fatalf("administrator was provisioned with agent identity %s", *admin.AgentID)
	}
	noPhone := f.phoneless("login-phoneless", string(auth.RoleAgent))
	f.exec(`UPDATE users SET password_hash = $1 WHERE id = $2`, fixturePasswordHash(), noPhone.UserID)

	bound := func(a seeded) string {
		t.Helper()
		ext, err := svc.BoundExtensionFor(t.Context(), a.agentID)
		if err != nil || ext == "" {
			t.Fatalf("bound extension of %s = %q, %v", a.name, ext, err)
		}
		return ext
	}
	agentPhone, otherPhone := bound(f.agent), bound(f.other)
	supervisorPhone := bound(seeded{name: "login-supervisor", agentID: *supervisor.AgentID})
	svc.ObserveDevice(t.Context(), agentPhone, agents.SignalRegistered)
	svc.ObserveDevice(t.Context(), supervisorPhone, agents.SignalRegistered)
	// This phone was there and has gone.
	svc.ObserveDevice(t.Context(), otherPhone, agents.SignalRegistered)
	svc.ObserveDevice(t.Context(), otherPhone, agents.SignalUnregistered)

	for _, tc := range []struct{ name, username, account string }{
		{"an agent with a registered phone", "mina", agentPhone},
		{"an agent whose phone is not registered", "tomas", ""},
		{"an agent with no phone bound", "login-phoneless", ""},
		{"a supervisor with a registered phone", "login-supervisor", supervisorPhone},
		{"an administrator with no agent identity", "login-admin", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			logs := captureLogs(t)
			got, cookie := f.login(tc.username, seedPassword)
			expectDevice(t, "POST /auth/login", got, tc.account)
			if strings.Contains(logs.String(), "level=WARN") {
				t.Errorf("the login warned although every read succeeded:\n%s", logs)
			}
			expectDevice(t, "GET /auth/me", f.do(call{method: http.MethodGet, path: "/auth/me", cookie: cookie}), tc.account)
		})
	}
}

// A phone that cannot be looked up is no reason to refuse a login.
func TestAFailedPhoneReadDoesNotRefuseTheLogin(t *testing.T) {
	f, flaky, extension := newFlakyFixture(t)
	rename := func(from, to string) func() {
		return func() { f.exec(`ALTER TABLE ` + from + ` RENAME TO ` + to) }
	}
	for _, tc := range []struct {
		name            string
		breaks, repairs func()
		meStatus        int
	}{
		{"the profile", func() { flaky.isProfileAway = true }, func() { flaky.isProfileAway = false },
			http.StatusServiceUnavailable},
		{"the registration", rename("extension_devices", "devices_away"), rename("devices_away", "extension_devices"),
			http.StatusServiceUnavailable},
		// The session's own lookup of the agent treats a failure as no agent.
		{"the agent of the account", rename("agents", "agents_away"), rename("agents_away", "agents"),
			http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			logs := captureLogs(t)
			tc.breaks()
			got, cookie := f.login("mina", seedPassword)
			warnings := strings.Count(logs.String(), "level=WARN")
			me := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: cookie})
			tc.repairs()

			expectDevice(t, "POST /auth/login", got, "")
			if warnings != 1 {
				t.Errorf("the login logged %d warnings, want 1:\n%s", warnings, logs)
			}
			if me.status != tc.meStatus {
				t.Errorf("GET /auth/me meanwhile = %d %.200s, want %d", me.status, me.body, tc.meStatus)
			}
			expectDevice(t, "GET /auth/me afterwards, with the login's cookie",
				f.do(call{method: http.MethodGet, path: "/auth/me", cookie: cookie}), extension)
		})
	}
}

func TestARefusedLoginSaysNothingOfThePhone(t *testing.T) {
	f, _, _ := newFlakyFixture(t)
	f.exec(`UPDATE users SET status = 'SUSPENDED' WHERE id = $1`, f.other.userID)
	for _, tc := range []struct {
		name, username, password string
		status                   int
		code                     ErrorCode
	}{
		{"a wrong password", "mina", "not-" + seedPassword, http.StatusUnauthorized, CodeInvalidCredentials},
		{"a suspended account", "tomas", seedPassword, http.StatusForbidden, CodeUserSuspended},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			got, cookie := f.login(tc.username, tc.password)
			if got.status != tc.status || got.code != string(tc.code) || cookie != "" ||
				strings.Contains(string(got.body), "evice") {
				t.Errorf("POST /auth/login = %d %.300s, cookie %q, want %d %s and no cookie",
					got.status, got.body, cookie, tc.status, tc.code)
			}
		})
	}
}
