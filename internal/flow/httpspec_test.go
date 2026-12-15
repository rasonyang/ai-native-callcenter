// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

// Every load-time refusal of an HTTP tool's block, one malformed field at a
// time, each naming the tool and what to do about it.
func TestTheLoaderRefusesAnUnsafeOrUnusableHTTPBlock(t *testing.T) {
	t.Parallel()
	const params = `{"type":"object","properties":{"id":{"type":"string"},"note":{"type":"string"}},"required":["id"]}`
	for _, tc := range []struct {
		name, http, want string
	}{
		// Credentials written as literals.
		{"literal Authorization", `{"path": "/x", "headers": {"Authorization": "Bearer abc123"}}`, "header Authorization carries a credential as a literal"},
		{"literal lower-case authorization", `{"path": "/x", "headers": {"authorization": "abc123"}}`, "carries a credential as a literal"},
		{"literal X-Api-Key", `{"path": "/x", "headers": {"X-Api-Key": "abc123"}}`, "header X-Api-Key carries a credential as a literal"},
		{"literal Cookie", `{"path": "/x", "headers": {"Cookie": "session=abc"}}`, "header Cookie carries a credential as a literal"},
		{"literal X-Auth-Token", `{"path": "/x", "headers": {"X-Auth-Token": "abc"}}`, "carries a credential as a literal"},
		{"literal X-Client-Secret", `{"path": "/x", "headers": {"X-Client-Secret": "abc"}}`, "carries a credential as a literal"},
		{"malformed secret in a credential header", `{"path": "/x", "headers": {"Authorization": "Bearer {secrets.kb_key}"}}`, "malformed secret reference"},
		{"unterminated secret", `{"path": "/x", "headers": {"X-Trace": "{secrets.KB"}}`, "malformed secret reference"},

		// Timeouts.
		{"timeout 499", `{"path": "/x", "timeoutMs": 499}`, "timeoutMs is 499"},
		{"timeout 10001", `{"path": "/x", "timeoutMs": 10001}`, "timeoutMs is 10001"},
		{"timeout 0", `{"path": "/x", "timeoutMs": 0}`, "timeoutMs is 0"},

		// Base URLs.
		{"relative baseUrl", `{"baseUrl": "/kb", "path": "/x"}`, "must be an absolute http:// or https:// URL"},
		{"baseUrl with no scheme", `{"baseUrl": "kb.example.com", "path": "/x"}`, "must be an absolute http:// or https:// URL"},
		{"ftp baseUrl", `{"baseUrl": "ftp://kb.example.com", "path": "/x"}`, "must be an absolute http:// or https:// URL"},
		{"baseUrl with credentials", `{"baseUrl": "http://user:pw@kb.example.com", "path": "/x"}`, "carries a user name or password"},
		{"baseUrl with a query", `{"baseUrl": "http://kb.example.com/?tenant=1", "path": "/x"}`, "has a query"},
		{"baseUrl with a fragment", `{"baseUrl": "http://kb.example.com/#a", "path": "/x"}`, "has a fragment"},
		{"baseUrl with no host", `{"baseUrl": "http:///x", "path": "/x"}`, "names no host"},
		{"templated baseUrl", `{"baseUrl": "http://{args.id}.example.com", "path": "/x"}`, "is a template"},

		// Secrets anywhere but a header.
		{"secret in the body", `{"path": "/x", "body": {"key": "{secrets.KB_KEY}"}}`, "body references a secret"},
		{"secret nested in the body", `{"path": "/x", "body": {"auth": {"list": ["{secrets.KB_KEY}"]}}}`, "body references a secret"},
		{"secret in the path", `{"path": "/x/{secrets.KB_KEY}"}`, "path references a secret"},
		{"secret in the query", `{"path": "/x", "query": {"key": "{secrets.KB_KEY}"}}`, "query parameter \"key\" references a secret"},

		// Paths.
		{"optional argument in the path", `{"path": "/x/{args.note}"}`, "references {args.note}, which the tool's parameters do not require"},
		{"undeclared argument in the path", `{"path": "/x/{args.order}"}`, "references {args.order}, which is not a declared parameter"},
		{"undeclared slot in the path", `{"path": "/x/{slots.nothing}"}`, "references {slots.nothing}, which nothing in this flow writes"},
		{"path starting with a reference", `{"path": "{args.id}/x"}`, "path must start with a literal \"/\""},
		{"relative path", `{"path": "api/x"}`, "path must start with a literal \"/\""},
		{"bad escape in the path", `{"path": "/x/%zz"}`, "is not a valid URL path"},
		{"literal query parameter also in http.query", `{"path": "/x?format=json", "query": {"format": "xml"}}`, "query parameter \"format\" is given both in the path and in http.query"},
		{"templated literal query parameter also in http.query", `{"path": "/x?q={args.id}", "query": {"q": "a"}}`, "is given both in the path and in http.query"},
		{"templated literal query repeating a key", `{"path": "/x?q={args.id}&q=2"}`, "query parameter \"q\" is repeated in the path"},
		{"templated literal query with an undeclared argument", `{"path": "/x?o={args.order}"}`, "query parameter \"o\" references {args.order}"},
		{"templated literal query that is not parameters", `{"path": "/x?q={args.id}&bad=%zz"}`, "cannot be read as parameters"},

		// Queries.
		{"undeclared argument in the query", `{"path": "/x", "query": {"o": "{args.order}"}}`, "query parameter \"o\" references {args.order}"},
		{"undeclared slot in the query", `{"path": "/x", "query": {"s": "{slots.nothing}"}}`, "references {slots.nothing}"},
		{"query parameter with no name", `{"path": "/x", "query": {" ": "a"}}`, "query parameter with no name"},

		// Headers.
		{"model value in a header", `{"path": "/x", "headers": {"X-Order": "{args.id}"}}`, "a header takes a literal or {secrets.NAME} only"},
		{"reserved header", `{"path": "/x", "headers": {"Host": "evil.example.com"}}`, "header Host is set by the HTTP client"},
		{"invalid header name", `{"path": "/x", "headers": {"X Bad": "1"}}`, "is not a valid header name"},
		{"header twice", `{"path": "/x", "headers": {"X-Trace": "1", "x-trace": "2"}}`, "declares header"},
		{"line break in a header", `{"path": "/x", "headers": {"X-Trace": "1\r\nX-Evil: 2"}}`, "line break"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load([]byte(toolFlowJSON(params, tc.http)))
			var invalid *ValidationError
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v, want a ValidationError", err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `tool "lookup"`) {
				t.Errorf("problems = %v, want one containing %q", invalid.Problems, tc.want)
			}
		})
	}

	// A secret reference in a collect value is refused like one in a body.
	collect := strings.Replace(toolFlowJSON(params, `{"path": "/x"}`), `"http":`,
		`"collect": {"slot": "found", "value": "{secrets.KB_KEY}"}, "http":`, 1)
	if _, err := Load([]byte(collect)); err == nil || !strings.Contains(err.Error(), "collect value references a secret") {
		t.Errorf("a secret in a collect value: %v", err)
	}
}

// Everything the new fields allow, together, loads.
func TestTheLoaderAcceptsAFullHTTPBlock(t *testing.T) {
	t.Parallel()
	spec := toolFlow(t,
		`{"type":"object","properties":{"id":{"type":"string"},"page":{"type":"integer"}},"required":["id"]}`,
		`{
		  "baseUrl": "https://kb.example.com:8443/v2",
		  "path": "/items/{args.id}/by-caller/{slots.caller}/%E4%B8%AD;v=1",
		  "method": "GET",
		  "query": {"page": "{args.page}", "lang": "{slots.lang}", "fixed": "a b"},
		  "headers": {
		    "Authorization": "Bearer {secrets.KB_KEY}",
		    "X-Api-Key": "{secrets.KB_API_KEY}",
		    "Cookie": "sid={secrets.KB_SESSION}; theme=dark",
		    "Accept-Language": "zh-CN",
		    "X-Keep": "literal"
		  },
		  "timeoutMs": 10000
		}`)
	call := spec.Tools["lookup"].HTTP
	if call.Timeout().Milliseconds() != 10000 || len(call.Headers) != 5 || len(call.Query) != 3 {
		t.Errorf("loaded %+v", call)
	}
	for _, bound := range []int{MinToolTimeoutMs, MaxToolTimeoutMs} {
		toolFlow(t, `{"type":"object","properties":{}}`, `{"path": "/x", "timeoutMs": `+strconv.Itoa(bound)+`}`)
	}
}

// An unset secret is an error at publish and only a warning on a draft: the
// rule reports it, naming tool, header and variable, and loading does not.
func TestAnUnsetSecretBlocksPublishNotLoad(t *testing.T) {
	t.Parallel()
	raw := toolFlowJSON(`{"type":"object","properties":{}}`, `{"path": "/x",
	  "headers": {"Authorization": "Bearer {secrets.KB_KEY}", "X-Api-Key": "{secrets.KB_API_KEY}"}}`)
	spec, err := Load([]byte(raw))
	if err != nil {
		t.Fatalf("a draft referencing an unset secret did not load: %v", err)
	}

	rule := RequireToolSecrets(secretsFrom(map[string]string{"AICC_TOOL_SECRET_KB_API_KEY": "set", "AICC_TOOL_SECRET_KB_KEY": ""}))
	err = rule(spec)
	var secrets *ToolSecretsError
	if !errors.As(err, &secrets) || len(secrets.Problems) != 1 {
		t.Fatalf("err = %v, want one structured tool-secret problem", err)
	}
	problem := secrets.Problems[0]
	if problem.Code() != ToolSecretUnsetCode || problem.Tool != "lookup" ||
		problem.Header != "Authorization" || problem.Variable != "AICC_TOOL_SECRET_KB_KEY" {
		t.Errorf("problem = %+v, want TOOL_SECRET_UNSET for lookup/Authorization/AICC_TOOL_SECRET_KB_KEY", problem)
	}
	if got := problem.Params(); len(got) != 3 || got["tool"] != "lookup" ||
		got["header"] != "Authorization" || got["variable"] != "AICC_TOOL_SECRET_KB_KEY" {
		t.Errorf("params = %v", got)
	}
	for _, want := range []string{`tool "lookup"`, "header Authorization", "AICC_TOOL_SECRET_KB_KEY"} {
		if !strings.Contains(problem.Message(), want) {
			t.Errorf("message %q does not name %s", problem.Message(), want)
		}
	}
	// Existing callers treating a publish refusal as a ValidationError keep
	// matching, with the same wording.
	var invalid *ValidationError
	if !errors.As(err, &invalid) || len(invalid.Problems) != 1 || invalid.Problems[0] != problem.Message() {
		t.Errorf("ValidationError = %+v, want the same one problem", invalid)
	}

	all := RequireToolSecrets(secretsFrom(map[string]string{
		"AICC_TOOL_SECRET_KB_KEY": "a", "AICC_TOOL_SECRET_KB_API_KEY": "b",
	}))
	if err := all(spec); err != nil {
		t.Errorf("every secret set: %v", err)
	}
}

// One structured problem per (tool, header, variable), sorted, with a repeat
// inside a header value and across tools folded together, and a slot tool's
// http block still ignored.
func TestMissingSecretProblemsAreStructuredSortedAndDeduplicated(t *testing.T) {
	t.Parallel()
	spec := &Spec{ID: "probe", Tools: map[string]Tool{
		"zeta": {HTTP: &HTTPCall{Path: "/z", Headers: map[string]string{
			"Authorization": "Bearer {secrets.Z_KEY}",
		}}},
		"alpha": {HTTP: &HTTPCall{Path: "/a", Headers: map[string]string{
			"X-Pair":  "{secrets.A}:{secrets.A}",
			"X-Other": "{secrets.B}",
		}}},
		"beta": {HTTP: &HTTPCall{Path: "/b", Headers: map[string]string{
			"X-Pair": "{secrets.A}",
		}}},
		"slot": {Kind: ToolKindSlot, Slot: "budget", HTTP: &HTTPCall{
			Path: "/never", Headers: map[string]string{"Authorization": "Bearer {secrets.A}"},
		}},
	}}
	problems := MissingSecretProblems(spec, secretsFrom(nil))
	want := []ToolSecretProblem{
		{Tool: "alpha", Header: "X-Other", Variable: "AICC_TOOL_SECRET_B"},
		{Tool: "alpha", Header: "X-Pair", Variable: "AICC_TOOL_SECRET_A"},
		{Tool: "beta", Header: "X-Pair", Variable: "AICC_TOOL_SECRET_A"},
		{Tool: "zeta", Header: "Authorization", Variable: "AICC_TOOL_SECRET_Z_KEY"},
	}
	if len(problems) != len(want) {
		t.Fatalf("problems = %v, want %v", problems, want)
	}
	for i := range want {
		if problems[i] != want[i] {
			t.Errorf("problems[%d] = %+v, want %+v", i, problems[i], want[i])
		}
	}
}

// A slot tool's http block is never sent, so its headers cannot make a
// publish wait for a secret. (Such a tool does not load, but the rule must not
// depend on that.)
func TestASlotToolsHTTPBlockNeedsNoSecret(t *testing.T) {
	t.Parallel()
	spec := &Spec{ID: "probe", Tools: map[string]Tool{
		"budget": {Kind: ToolKindSlot, Slot: "budget", HTTP: &HTTPCall{
			Path: "/x", Headers: map[string]string{"Authorization": "Bearer {secrets.KB_KEY}"},
		}},
		"lookup": {HTTP: &HTTPCall{
			Path: "/x", Headers: map[string]string{"X-Api-Key": "{secrets.OTHER}"},
		}},
	}}
	problems := MissingSecrets(spec, secretsFrom(nil))
	if len(problems) != 1 || !strings.Contains(problems[0], "AICC_TOOL_SECRET_OTHER") {
		t.Errorf("problems = %v, want only the http tool's secret", problems)
	}
}
