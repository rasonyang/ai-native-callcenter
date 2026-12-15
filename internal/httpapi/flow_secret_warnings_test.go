// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// fakeSecrets is an injected environment lookup for the tool-secret rules: a
// test sets and unsets variables between requests without touching the
// process environment.
type fakeSecrets struct {
	mu  sync.Mutex
	env map[string]string
}

func newFakeSecrets(env map[string]string) *fakeSecrets {
	copied := make(map[string]string, len(env))
	for k, v := range env {
		copied[k] = v
	}
	return &fakeSecrets{env: copied}
}

func (s *fakeSecrets) lookup(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.env[name]
	return v, ok
}

func (s *fakeSecrets) set(name, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.env[name] = value
}

func (s *fakeSecrets) unset(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.env, name)
}

// newSecretFixture is the real HTTP server on PostgreSQL with the deployment's
// publish and draft-check rules wired to the injected lookup, as cmd/aicc does
// with os.LookupEnv when the AI leg is enabled.
func newSecretFixture(t *testing.T, secrets *fakeSecrets) *fixture {
	t.Helper()
	return newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		st.FlowPublishRules = []flow.Rule{flow.RequireToolSecrets(secrets.lookup)}
		st.FlowDraftChecks = []flow.Rule{flow.RequireToolSecrets(secrets.lookup)}
		d.Flows = st.Flows()
	})
}

type flowWarningWire struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Params  struct {
		Tool     string `json:"tool"`
		Header   string `json:"header"`
		Variable string `json:"variable"`
	} `json:"params"`
}

type draftWriteWire struct {
	FlowID   string            `json:"flowId"`
	Warnings []flowWarningWire `json:"warnings"`
}

func decodeDraftWrite(t *testing.T, body []byte) (draftWriteWire, bool) {
	t.Helper()
	var out draftWriteWire
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode draft write: %v: %s", err, body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("decode draft write object: %v", err)
	}
	_, present := raw["warnings"]
	return out, present
}

func httpTool(headers map[string]string) map[string]any {
	httpCall := map[string]any{"path": "/call", "method": "GET"}
	if headers != nil {
		httpCall["headers"] = headers
	}
	return map[string]any{
		"description": "Calls the backend.",
		"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
		"http":        httpCall,
	}
}

func flowSpecWithTools(tools map[string]any) map[string]any {
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	return map[string]any{
		"id":          "probe",
		"specVersion": "v2",
		"initialNode": "welcome",
		"global":      map[string]any{"persona": "You answer questions."},
		"nodes": map[string]any{
			"welcome": map[string]any{"instruction": "Help the caller.", "tools": names},
		},
		"tools": tools,
	}
}

func singleSecretSpec(secretNames ...string) map[string]any {
	tools := map[string]any{}
	for i, secret := range secretNames {
		name := fmt.Sprintf("tool_%d", i+1)
		tools[name] = httpTool(map[string]string{
			"Authorization": "Bearer {secrets." + secret + "}",
		})
	}
	return flowSpecWithTools(tools)
}

// A messy draft with twelve tools: set secrets, three unset secrets across
// four tools (one referenced twice in one header value and sharing a secret
// with another tool), tools with no secret, and a slot tool. Exactly one
// warning per (tool, header, variable), sorted, with no duplicates.
//
// A slot tool carrying an http block is refused by the loader (so it cannot be
// created through the API); flow.TestASlotToolsHTTPBlockNeedsNoSecret covers
// that its http headers never warn.
func TestAMessyTwelveToolDraftWarnsOncePerToolHeaderAndVariable(t *testing.T) {
	secrets := newFakeSecrets(map[string]string{
		"AICC_TOOL_SECRET_KB_KEY":        "live-kb-value",
		"AICC_TOOL_SECRET_CRM_TOKEN":     "live-crm-value",
		"AICC_TOOL_SECRET_BILLING_KEY":   "live-billing-value",
		"AICC_TOOL_SECRET_CATALOG_TOKEN": "live-catalog-value",
	})
	f := newSecretFixture(t, secrets)
	admin := f.seedAdmin()

	tools := map[string]any{
		"kb":      httpTool(map[string]string{"Authorization": "Bearer {secrets.KB_KEY}"}),
		"crm":     httpTool(map[string]string{"X-Api-Key": "{secrets.CRM_TOKEN}"}),
		"billing": httpTool(map[string]string{"X-Billing-Key": "{secrets.BILLING_KEY}"}),
		"catalog": httpTool(map[string]string{"Authorization": "Bearer {secrets.CATALOG_TOKEN}"}),
		"alpha": httpTool(map[string]string{
			"X-Pair": "{secrets.ALPHA}:{secrets.ALPHA}",
		}),
		"alpha_two": httpTool(map[string]string{
			"X-Pair": "{secrets.ALPHA}",
		}),
		"beta": httpTool(map[string]string{
			"Authorization": "Bearer {secrets.BETA}",
		}),
		"gamma": httpTool(map[string]string{
			"X-Gamma": "{secrets.GAMMA}",
		}),
		"search": httpTool(map[string]string{"Accept": "application/json"}),
		"health": httpTool(nil),
		"status": httpTool(map[string]string{"X-Client": "aicc"}),
		"budget_slot": map[string]any{
			"kind":        "slot",
			"slot":        "budget",
			"description": "Record the caller's budget.",
		},
	}

	created := f.do(call{method: http.MethodPost, path: "/flows", cookie: admin, body: map[string]any{
		"slug": "messy", "name": "Messy", "spec": flowSpecWithTools(tools),
	}})
	if created.status != http.StatusCreated {
		t.Fatalf("create = %d (%s): %s", created.status, created.code, created.body)
	}
	out, present := decodeDraftWrite(t, created.body)
	if !present {
		t.Fatalf("draft write has no warnings: %s", created.body)
	}
	want := []flowWarningWire{
		warningFor("alpha", "X-Pair", "AICC_TOOL_SECRET_ALPHA"),
		warningFor("alpha_two", "X-Pair", "AICC_TOOL_SECRET_ALPHA"),
		warningFor("beta", "Authorization", "AICC_TOOL_SECRET_BETA"),
		warningFor("gamma", "X-Gamma", "AICC_TOOL_SECRET_GAMMA"),
	}
	if len(out.Warnings) != len(want) {
		t.Fatalf("warnings = %+v, want %+v", out.Warnings, want)
	}
	seen := map[string]bool{}
	for i := range want {
		got, exp := out.Warnings[i], want[i]
		if got.Code != "TOOL_SECRET_UNSET" || got.Params != exp.Params || got.Message != exp.Message {
			t.Errorf("warnings[%d] = %+v, want %+v", i, got, exp)
		}
		key := got.Params.Tool + "\x00" + got.Params.Header + "\x00" + got.Params.Variable
		if seen[key] {
			t.Errorf("duplicate warning for %s", key)
		}
		seen[key] = true
	}
	for _, value := range []string{"live-kb-value", "live-crm-value", "live-billing-value", "live-catalog-value"} {
		if strings.Contains(string(created.body), value) {
			t.Errorf("draft write response carries secret value %q", value)
		}
	}
}

func warningFor(tool, header, variable string) flowWarningWire {
	var w flowWarningWire
	w.Code = "TOOL_SECRET_UNSET"
	w.Params.Tool, w.Params.Header, w.Params.Variable = tool, header, variable
	secretName := strings.TrimPrefix(variable, flow.SecretEnvPrefix)
	w.Message = fmt.Sprintf(
		"tool %q header %s references {secrets.%s}, but %s is not set on this deployment",
		tool, header, secretName, variable)
	return w
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A secret's value appears in no response body (draft writes, detail reads,
// publish errors) and in no log line.
func TestAToolSecretValueNeverReachesAResponseOrLog(t *testing.T) {
	const value = "live-7c1d2e3f"
	secrets := newFakeSecrets(map[string]string{"AICC_TOOL_SECRET_KB_KEY": value})
	f := newSecretFixture(t, secrets)
	admin := f.seedAdmin()

	logs := &logBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	spec := flowSpecWithTools(map[string]any{
		"kb":  httpTool(map[string]string{"Authorization": "Bearer {secrets.KB_KEY}"}),
		"crm": httpTool(map[string]string{"X-Api-Key": "{secrets.CRM_TOKEN}"}),
	})
	bodies := []string{}
	check := func(label, body string) {
		t.Helper()
		bodies = append(bodies, body)
		if strings.Contains(body, value) {
			t.Errorf("%s carries the secret value: %s", label, body)
		}
	}

	created := f.do(call{method: http.MethodPost, path: "/flows", cookie: admin, body: map[string]any{
		"slug": "hygiene", "name": "Hygiene", "spec": spec,
	}})
	check("create draft", string(created.body))
	if created.status != http.StatusCreated {
		t.Fatalf("create = %d (%s): %s", created.status, created.code, created.body)
	}
	out, _ := decodeDraftWrite(t, created.body)
	if len(out.Warnings) != 1 || out.Warnings[0].Params.Variable != "AICC_TOOL_SECRET_CRM_TOKEN" {
		t.Fatalf("warnings = %+v, want only the unset CRM_TOKEN", out.Warnings)
	}

	updated := f.do(call{method: http.MethodPut, path: "/flows/" + out.FlowID, cookie: admin, body: map[string]any{
		"name": "Hygiene", "spec": spec,
	}})
	check("update draft", string(updated.body))
	if updated.status != http.StatusOK {
		t.Fatalf("update = %d (%s): %s", updated.status, updated.code, updated.body)
	}

	detail := f.do(call{method: http.MethodGet, path: "/flows/" + out.FlowID, cookie: admin})
	check("get flow", string(detail.body))
	if detail.status != http.StatusOK {
		t.Fatalf("get = %d (%s): %s", detail.status, detail.code, detail.body)
	}
	if !strings.Contains(string(detail.body), "{secrets.KB_KEY}") {
		t.Errorf("stored draft should keep the reference: %s", detail.body)
	}

	published := f.do(call{method: http.MethodPost, path: "/flows/" + out.FlowID + "/publish", cookie: admin,
		body: map[string]any{}})
	check("publish refusal", string(published.body))
	if published.status != http.StatusUnprocessableEntity || published.code != "VALIDATION_FAILED" {
		t.Fatalf("publish = %d (%s): %s", published.status, published.code, published.body)
	}

	if text := logs.String(); strings.Contains(text, value) {
		t.Errorf("log carries the secret value:\n%s", text)
	}
	for _, body := range bodies {
		if strings.Contains(body, value) {
			t.Fatalf("response body leaked the value: %s", body)
		}
	}
}

// A draft's warnings change as the draft and the environment change, and once
// the last variable is set the response has no warnings and publishes.
func TestDraftWarningsFollowTheDraftAndTheEnvironment(t *testing.T) {
	secrets := newFakeSecrets(nil)
	f := newSecretFixture(t, secrets)
	admin := f.seedAdmin()

	spec := singleSecretSpec("ALPHA", "BETA")
	created := f.do(call{method: http.MethodPost, path: "/flows", cookie: admin, body: map[string]any{
		"slug": "over-time", "name": "Over time", "spec": spec,
	}})
	if created.status != http.StatusCreated {
		t.Fatalf("create = %d (%s): %s", created.status, created.code, created.body)
	}
	first, _ := decodeDraftWrite(t, created.body)
	if len(first.Warnings) != 2 {
		t.Fatalf("warnings after create = %+v, want two", first.Warnings)
	}

	// Remove the first tool: one unset secret remains.
	oneTool := flowSpecWithTools(map[string]any{
		"tool_2": httpTool(map[string]string{"Authorization": "Bearer {secrets.BETA}"}),
	})
	updated := f.do(call{method: http.MethodPut, path: "/flows/" + first.FlowID, cookie: admin, body: map[string]any{
		"name": "Over time", "spec": oneTool,
	}})
	if updated.status != http.StatusOK {
		t.Fatalf("update = %d (%s): %s", updated.status, updated.code, updated.body)
	}
	second, _ := decodeDraftWrite(t, updated.body)
	if len(second.Warnings) != 1 || second.Warnings[0].Params.Variable != "AICC_TOOL_SECRET_BETA" {
		t.Fatalf("warnings after removing one = %+v, want only BETA", second.Warnings)
	}

	// Set the remaining variable: no warnings.
	secrets.set("AICC_TOOL_SECRET_BETA", "live-beta-9001")
	updated = f.do(call{method: http.MethodPut, path: "/flows/" + first.FlowID, cookie: admin, body: map[string]any{
		"name": "Over time", "spec": oneTool,
	}})
	if updated.status != http.StatusOK {
		t.Fatalf("update after setting secret = %d (%s): %s", updated.status, updated.code, updated.body)
	}
	third, present := decodeDraftWrite(t, updated.body)
	if present && len(third.Warnings) != 0 {
		t.Errorf("warnings after setting the variable = %+v, want absent or empty", third.Warnings)
	}

	published := f.do(call{method: http.MethodPost, path: "/flows/" + first.FlowID + "/publish", cookie: admin,
		body: map[string]any{}})
	if published.status != http.StatusOK {
		t.Fatalf("publish = %d (%s): %s", published.status, published.code, published.body)
	}
}

// The same draft saves with warnings and is refused at publish; the 422's
// problems and structured warnings match the draft's warnings item for item.
func TestPublishRefusalCarriesTheSameStructuredProblemsAsTheDraftWarnings(t *testing.T) {
	secrets := newFakeSecrets(nil)
	f := newSecretFixture(t, secrets)
	admin := f.seedAdmin()

	spec := singleSecretSpec("ALPHA", "BETA")
	created := f.do(call{method: http.MethodPost, path: "/flows", cookie: admin, body: map[string]any{
		"slug": "compare", "name": "Compare", "spec": spec,
	}})
	if created.status != http.StatusCreated {
		t.Fatalf("create = %d (%s): %s", created.status, created.code, created.body)
	}
	createdOut, _ := decodeDraftWrite(t, created.body)

	updated := f.do(call{method: http.MethodPut, path: "/flows/" + createdOut.FlowID, cookie: admin, body: map[string]any{
		"name": "Compare", "spec": spec,
	}})
	if updated.status != http.StatusOK {
		t.Fatalf("update = %d (%s): %s", updated.status, updated.code, updated.body)
	}
	draft, _ := decodeDraftWrite(t, updated.body)
	if len(draft.Warnings) != 2 {
		t.Fatalf("draft warnings = %+v, want two", draft.Warnings)
	}

	refused := f.do(call{method: http.MethodPost, path: "/flows/" + createdOut.FlowID + "/publish", cookie: admin,
		body: map[string]any{}})
	if refused.status != http.StatusUnprocessableEntity || refused.code != "VALIDATION_FAILED" {
		t.Fatalf("publish = %d (%s): %s", refused.status, refused.code, refused.body)
	}
	var body struct {
		Error struct {
			Code   string `json:"code"`
			Params struct {
				Problems []string          `json:"problems"`
				Warnings []flowWarningWire `json:"warnings"`
			} `json:"params"`
		} `json:"error"`
	}
	if err := json.Unmarshal(refused.body, &body); err != nil {
		t.Fatalf("decode refusal: %v: %s", err, refused.body)
	}
	if len(body.Error.Params.Problems) != len(draft.Warnings) ||
		len(body.Error.Params.Warnings) != len(draft.Warnings) {
		t.Fatalf("refusal params = %+v, want %d problems matching the draft warnings", body.Error.Params, len(draft.Warnings))
	}
	for i, warning := range draft.Warnings {
		if body.Error.Params.Problems[i] != warning.Message {
			t.Errorf("params.problems[%d] = %q, want %q", i, body.Error.Params.Problems[i], warning.Message)
		}
		got := body.Error.Params.Warnings[i]
		if got.Code != warning.Code || got.Message != warning.Message || got.Params != warning.Params {
			t.Errorf("params.warnings[%d] = %+v, want %+v", i, got, warning)
		}
	}
}

// With the AI leg disabled there are no draft warnings and no publish refusal.
func TestWithTheAILegDisabledUnsetSecretsNeitherWarnNorBlockPublish(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	spec := singleSecretSpec("ALPHA")

	created := f.do(call{method: http.MethodPost, path: "/flows", cookie: admin, body: map[string]any{
		"slug": "disabled", "name": "Disabled", "spec": spec,
	}})
	if created.status != http.StatusCreated {
		t.Fatalf("create = %d (%s): %s", created.status, created.code, created.body)
	}
	out, present := decodeDraftWrite(t, created.body)
	if present && len(out.Warnings) != 0 {
		t.Errorf("warnings with the AI leg off = %+v, want none", out.Warnings)
	}
	published := f.do(call{method: http.MethodPost, path: "/flows/" + out.FlowID + "/publish", cookie: admin,
		body: map[string]any{}})
	if published.status != http.StatusOK {
		t.Fatalf("publish with the AI leg off = %d (%s): %s", published.status, published.code, published.body)
	}
}

// Malformed references are still loader errors (422 on the draft write), never
// warnings.
func TestAMalformedSecretReferenceIsStillARefusedDraftWrite(t *testing.T) {
	secrets := newFakeSecrets(nil)
	f := newSecretFixture(t, secrets)
	admin := f.seedAdmin()
	spec := flowSpecWithTools(map[string]any{
		"lookup": httpTool(map[string]string{"Authorization": "Bearer {secrets.kb_key}"}),
	})

	created := f.do(call{method: http.MethodPost, path: "/flows", cookie: admin, body: map[string]any{
		"slug": "malformed", "name": "Malformed", "spec": spec,
	}})
	if created.status != http.StatusUnprocessableEntity || created.code != "VALIDATION_FAILED" {
		t.Fatalf("create = %d (%s): %s", created.status, created.code, created.body)
	}
	var body struct {
		Error struct {
			Params struct {
				Problems []string          `json:"problems"`
				Warnings []flowWarningWire `json:"warnings"`
			} `json:"params"`
		} `json:"error"`
	}
	if err := json.Unmarshal(created.body, &body); err != nil {
		t.Fatalf("decode refusal: %v", err)
	}
	if len(body.Error.Params.Warnings) != 0 {
		t.Errorf("warnings on malformed reference = %+v, want none", body.Error.Params.Warnings)
	}
	joined := strings.Join(body.Error.Params.Problems, "\n")
	if !strings.Contains(joined, "malformed secret reference") {
		t.Errorf("problems = %q, want the malformed reference reported", body.Error.Params.Problems)
	}
	if strings.Contains(string(created.body), "TOOL_SECRET_UNSET") {
		t.Errorf("malformed reference became a warning: %s", created.body)
	}
}

// A scoped API key with config:write receives the same warnings as a session
// cookie.
func TestAScopedAPIKeyGetsTheSameDraftWarningsAsASessionCookie(t *testing.T) {
	secrets := newFakeSecrets(nil)
	f := newSecretFixture(t, secrets)
	admin := f.seedAdmin()
	_, key := f.issueKey(admin, "config:write")
	spec := singleSecretSpec("ALPHA", "BETA")

	byCookie := f.do(call{method: http.MethodPost, path: "/flows", cookie: admin, body: map[string]any{
		"slug": "cookie-flow", "name": "Cookie flow", "spec": spec,
	}})
	byKey := f.do(call{method: http.MethodPost, path: "/flows", bearer: key, body: map[string]any{
		"slug": "key-flow", "name": "Key flow", "spec": spec,
	}})
	if byCookie.status != http.StatusCreated || byKey.status != http.StatusCreated {
		t.Fatalf("create: cookie = %d (%s), key = %d (%s)",
			byCookie.status, byCookie.code, byKey.status, byKey.code)
	}
	cookieOut, _ := decodeDraftWrite(t, byCookie.body)
	keyOut, _ := decodeDraftWrite(t, byKey.body)
	if len(cookieOut.Warnings) != 2 || len(keyOut.Warnings) != 2 {
		t.Fatalf("warnings: cookie = %+v, key = %+v, want both two", cookieOut.Warnings, keyOut.Warnings)
	}
	for i := range cookieOut.Warnings {
		if cookieOut.Warnings[i] != keyOut.Warnings[i] {
			t.Errorf("warnings[%d]: cookie = %+v, key = %+v", i, cookieOut.Warnings[i], keyOut.Warnings[i])
		}
	}

	cookieUpdate := f.do(call{method: http.MethodPut, path: "/flows/" + cookieOut.FlowID, cookie: admin,
		body: map[string]any{"name": "Cookie flow", "spec": spec}})
	keyUpdate := f.do(call{method: http.MethodPut, path: "/flows/" + keyOut.FlowID, bearer: key,
		body: map[string]any{"name": "Key flow", "spec": spec}})
	if cookieUpdate.status != http.StatusOK || keyUpdate.status != http.StatusOK {
		t.Fatalf("update: cookie = %d (%s), key = %d (%s)",
			cookieUpdate.status, cookieUpdate.code, keyUpdate.status, keyUpdate.code)
	}
	cookieUpdated, _ := decodeDraftWrite(t, cookieUpdate.body)
	keyUpdated, _ := decodeDraftWrite(t, keyUpdate.body)
	if len(cookieUpdated.Warnings) != 2 || len(keyUpdated.Warnings) != 2 {
		t.Fatalf("update warnings: cookie = %+v, key = %+v, want both two", cookieUpdated.Warnings, keyUpdated.Warnings)
	}
	for i := range cookieUpdated.Warnings {
		if cookieUpdated.Warnings[i] != keyUpdated.Warnings[i] {
			t.Errorf("update warnings[%d]: cookie = %+v, key = %+v", i, cookieUpdated.Warnings[i], keyUpdated.Warnings[i])
		}
	}
}
