// SPDX-License-Identifier: Apache-2.0

package httpapi

// The contract gate.
//
// docs/openapi.json is the product surface, not documentation of it. These
// assertions are what makes that sentence checkable rather than a thing people
// say: every route the server mounts is declared there with an authorization
// rule, every error code it can return is spelled the same in all four places
// it appears, every operation a system could reasonably need is reachable by
// an API key rather than only by a browser, every status a call operation
// or a campaign listing can answer is one that operation declares, so is
// every answer authentication gives any operation, and every query value the
// contract does not allow is refused before a handler sees it.
//
// They live in one file because they answer one question — is the contract
// still the truth? — and because a reader chasing a failure in any of them
// needs the others beside it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// ---------------------------------------------------------------------------
// (a) Every route is declared in the contract, and declares an authorization
//     rule there.
// ---------------------------------------------------------------------------

// notTheAPI names the HTTP entry points in this binary that are deliberately
// outside the contract, each with the reason it is.
//
// They are exclusions rather than omissions: the contract's own description
// says the ops listener is unauthenticated and served elsewhere, and the SPA
// is a consumer of this API rather than part of it. Anything not on this list
// and not in the contract is a route whose authorization nothing states.
var notTheAPI = map[string]string{
	"GET /metrics": "the ops listener, on its own address (AICC_METRICS_ADDR), unauthenticated by design and declared as such in the contract's description",
	"GET /healthz": "same listener: liveness, which a probe must reach before anything is up to authenticate it",
	"GET /readyz":  "same listener: readiness",
	"GET /*":       "the SPA fallback — static files, and one consumer of this API rather than part of it",
}

// A route the contract does not declare has no authorization at all: scope
// enforcement reads the contract, so enforceContract fails closed on it with a
// 500. That is the right behaviour and a terrible way to find out — in
// production, on the one endpoint somebody added without touching the
// contract. This is where it is found instead.
func TestEveryMountedRouteDeclaresItsAuthorization(t *testing.T) {
	t.Parallel()
	srv := New(config.Config{Env: "dev"}, Deps{
		Auth: &auth.Service{}, Agents: stubAgents{}, Calls: stubCalls{},
		Catalog: stubCatalog{}, Ledger: stubLedger(t), Contacts: stubContacts{}, DNC: stubDNC{}, TestNumbers: stubTestNumbers{}, Campaigns: stubCampaigns{},
		Outbound: stubOutbound{}, Keys: stubKeys{},
	})

	var undeclared, unauthorized []string
	err := chi.Walk(srv.router(), func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		if _, excluded := notTheAPI[method+" "+route]; excluded {
			return nil
		}
		if !strings.HasPrefix(route, apiPrefix) {
			return nil
		}
		path := strings.TrimSuffix(strings.TrimPrefix(route, apiPrefix), "/")
		if path == "" {
			return nil
		}
		sec, ok := api.SecurityForRoute(method, path)
		if !ok {
			undeclared = append(undeclared, method+" "+path)
			return nil
		}
		// Anonymous is a declaration; so is an empty scope list, which means
		// "authenticated is the whole requirement" (getMe, logout). What
		// would not be is a route the contract knows and says nothing about,
		// which cannot happen while the generator refuses an operation with
		// no `security` key at all — asserted here so that refusal cannot be
		// quietly relaxed.
		if !sec.IsAnonymous && sec.SessionScopes == nil && sec.KeyScopes == nil {
			unauthorized = append(unauthorized, method+" "+path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(undeclared) > 0 {
		sort.Strings(undeclared)
		t.Errorf("mounted and not declared in the contract: %s\n"+
			"Authorization is read from the contract, so such a route has none: it "+
			"fails closed with a 500 and nobody learns why until it is live.",
			strings.Join(undeclared, ", "))
	}
	if len(unauthorized) > 0 {
		sort.Strings(unauthorized)
		t.Errorf("declared with no credential able to reach them: %s",
			strings.Join(unauthorized, ", "))
	}
}

// ---------------------------------------------------------------------------
// (b) One error code, spelled the same in four places.
// ---------------------------------------------------------------------------

// untranslatable names the two keys under `errors` in the translation files
// that are not error codes, with the reason each is there.
//
// Registered rather than tolerated: without this list the assertion below
// would have to compare loosely, and a loose comparison is how a genuinely
// missing translation goes unnoticed.
var untranslatable = map[string]string{
	"UNKNOWN": "the frontend's fallback when a code has no wording of its own (describeError's defaultValue) — it is what the assertion below exists to keep unused",
	"rules":   "a nested map of field-level rules (errors.rules.<RULE>), reached by fieldErrorText and keyed by the `rule` param rather than by a code",
}

// The contract's ErrorCode enum, the Go constants and both translation files
// must name exactly the same set.
//
// errors.go is hand-written and nothing generated it, so a code added there
// and not to the contract is invisible to every other check in this
// repository — and a code in the contract with no wording renders as
// "Unexpected error", which turns an instruction the reader could act on into
// one they cannot.
func TestOneErrorCodeIsSpelledTheSameEverywhere(t *testing.T) {
	t.Parallel()
	contract := contractErrorCodes(t)
	goConstants := goErrorCodes(t)

	compare(t, "the contract", contract, "internal/httpapi/errors.go", goConstants)

	for _, locale := range []string{"en", "zh"} {
		compare(t, "the contract", contract,
			"web/src/locales/"+locale+"/translation.json", translationErrorCodes(t, locale))
	}
}

func compare(t *testing.T, leftName string, left []string, rightName string, right []string) {
	t.Helper()
	for _, code := range left {
		if !slices.Contains(right, code) {
			t.Errorf("%s has %s and %s does not", leftName, code, rightName)
		}
	}
	for _, code := range right {
		if !slices.Contains(left, code) {
			t.Errorf("%s has %s and %s does not", rightName, code, leftName)
		}
	}
}

// readContract is docs/openapi.json as it is on disk now, which is what the
// next generation and the next release will be built from.
func readContract(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("../../docs/openapi.json")
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	return raw
}

func contractErrorCodes(t *testing.T) []string {
	t.Helper()
	raw := readContract(t)
	var spec struct {
		Components struct {
			Schemas struct {
				ErrorCode struct {
					Enum []string `json:"enum"`
				} `json:"ErrorCode"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	codes := spec.Components.Schemas.ErrorCode.Enum
	if len(codes) == 0 {
		t.Fatal("the contract declares no ErrorCode enum")
	}
	return codes
}

// goErrorCodes reads every ErrorCode constant out of errors.go, by parsing it.
//
// Parsed rather than listed here. A hand-copied list would be a third place to
// forget a code, and it would fail in exactly the way this assertion exists to
// prevent: add CodeQuotaExceeded to errors.go, use it in a handler, forget the
// contract — the contract does not have it, this list does not have it, the
// translations do not have it, and every comparison passes while the wire
// emits a code the contract does not declare and the screen says "Unexpected
// error". errors.go is hand-written with no generator behind it, which is the
// whole reason ruling 4 asked for this assertion.
//
// The parsing approach is the one routes_test.go already uses on server.go.
func goErrorCodes(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "errors.go", nil, 0)
	if err != nil {
		t.Fatalf("parse errors.go: %v", err)
	}

	var codes []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		// Only the block that declares ErrorCode values: the type is written
		// once, on the first spec, and carries down the block.
		isErrorCode := false
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if ident, ok := value.Type.(*ast.Ident); ok {
				isErrorCode = ident.Name == "ErrorCode"
			}
			if !isErrorCode {
				continue
			}
			for _, v := range value.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				unquoted, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote %s: %v", lit.Value, err)
				}
				codes = append(codes, unquoted)
			}
		}
	}
	if len(codes) == 0 {
		t.Fatal("errors.go declares no ErrorCode constants; the parse found nothing")
	}
	return codes
}

func translationErrorCodes(t *testing.T, locale string) []string {
	t.Helper()
	raw, err := os.ReadFile("../../web/src/locales/" + locale + "/translation.json")
	if err != nil {
		t.Fatalf("read %s translations: %v", locale, err)
	}
	var file struct {
		Errors map[string]json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("parse %s translations: %v", locale, err)
	}
	var codes []string
	for key := range file.Errors {
		if _, exempt := untranslatable[key]; exempt {
			continue
		}
		codes = append(codes, key)
	}
	return codes
}

// The exemptions have to still be there. A fallback that quietly disappeared
// would make describeError render a raw key on screen, and the assertion
// above would go on passing.
func TestTheUntranslatableKeysAreStillThere(t *testing.T) {
	t.Parallel()
	for _, locale := range []string{"en", "zh"} {
		raw, err := os.ReadFile("../../web/src/locales/" + locale + "/translation.json")
		if err != nil {
			t.Fatalf("read %s translations: %v", locale, err)
		}
		var file struct {
			Errors map[string]json.RawMessage `json:"errors"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatalf("parse %s translations: %v", locale, err)
		}
		for key, why := range untranslatable {
			if _, ok := file.Errors[key]; !ok {
				t.Errorf("%s is missing errors.%s — %s", locale, key, why)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// (c) A system can reach what a person can.
// ---------------------------------------------------------------------------

// browserOnly names every operation with no bearer alternative, and why.
//
// "UI is optional. API is the product." An operation a session can reach and
// a key cannot is a capability locked inside the browser, and each one has to
// be a decision somebody made rather than a line nobody wrote. Two are:
var browserOnly = map[string]string{
	"logout":                "a session mechanism: a key has no session to end, so this is not an asymmetry of capability",
	"createRecordingReview": "a person's judgement about another person's call — reviewer_id must point at somebody who can be asked about it. Not a UI privilege: a supervisor's session token reaches it from curl just as well, and reading the scores (listCallReviews) has a bearer alternative like everything else",
}

func TestASystemCanReachWhatAPersonCan(t *testing.T) {
	t.Parallel()
	var locked []string
	for route, sec := range api.OperationSecurityByRoute {
		if sec.IsAnonymous {
			continue
		}
		if sec.KeyScopes != nil {
			continue
		}
		if _, allowed := browserOnly[sec.OperationID]; allowed {
			continue
		}
		locked = append(locked, sec.OperationID+" ("+route+")")
	}
	if len(locked) > 0 {
		sort.Strings(locked)
		t.Errorf("reachable by a browser session and by nothing else: %s\n"+
			"UI is optional and the API is the product: an operation only a browser can "+
			"perform is a capability locked inside one consumer. Give it a bearer "+
			"alternative, or register it in browserOnly with the reason.",
			strings.Join(locked, ", "))
	}

	// And the register must not outlive what it excuses.
	declared := map[string]bool{}
	for _, sec := range api.OperationSecurityByRoute {
		declared[sec.OperationID] = true
	}
	for id := range browserOnly {
		if !declared[id] {
			t.Errorf("browserOnly excuses %s, which the contract no longer declares", id)
		}
	}
}

// The generated table is the contract, so it must not have drifted from the
// interface the server implements: every operation the wrapper can call has a
// row, or enforceContract has nothing to apply.
func TestEveryContractOperationHasASecurityRow(t *testing.T) {
	t.Parallel()
	byID := map[string]bool{}
	for _, sec := range api.OperationSecurityByRoute {
		byID[sec.OperationID] = true
	}
	iface := reflect.TypeOf((*api.ServerInterface)(nil)).Elem()
	if got, want := len(byID), iface.NumMethod(); got != want {
		t.Errorf("the security table has %d operations and the server interface has %d",
			got, want)
	}
}

// ---------------------------------------------------------------------------
// (d) Every status a call operation answers is one it declares.
// ---------------------------------------------------------------------------

// callFailures is every failure callResult gives an answer of its own, spelled
// as its switch spells it. TestCallResultsBranchesAreTheOnesTheGateDrives
// holds this list to that switch, so a branch added there and not here fails
// rather than going undriven.
var callFailures = map[string]error{
	"telephony.ErrCallNotFound":       telephony.ErrCallNotFound,
	"telephony.ErrNoAgentLeg":         telephony.ErrNoAgentLeg,
	"telephony.ErrNotCallParty":       telephony.ErrNotCallParty,
	"telephony.ErrNoExtensionLeg":     telephony.ErrNoExtensionLeg,
	"telephony.ErrNotForCallType":     telephony.ErrNotForCallType,
	"telephony.ErrInvalidDTMF":        telephony.ErrInvalidDTMF,
	"telephony.ErrInvalidDestination": telephony.ErrInvalidDestination,
	"esl.ErrDown":                     esl.ErrDown,
	"esl.ErrTimeout":                  esl.ErrTimeout,
	"telephony.ErrTransferInFlight":   telephony.ErrTransferInFlight,
}

// Every operation can also succeed, find the switch unreachable, go
// unanswered by a stalled switch, or have it refuse the command for a reason
// of its own (callResult's default branch).
var everyCallOutcome = []string{"", "esl.ErrDown", "esl.ErrTimeout", "the switch refused"}

// callOperation is one operation answered through callResult, and the
// failures the coordinator method behind it can actually return. The lists
// are read from internal/telephony/coordinator.go, not from what would be
// convenient: an operation is only held to a 409 it can produce.
type callOperation struct {
	operationID string
	serve       func(*Server, http.ResponseWriter, *http.Request, uuid.UUID)
	body        string
	// as is who asks: an agent on the call, a supervisor with a phone, or a
	// system with no leg of its own (hangupCall's other reading).
	as    AuthContext
	fails []string
}

func callOperations() []callOperation {
	agent := AuthContext{Kind: SubjectUser, SubjectID: uuid.Must(uuid.NewV7()), AgentID: uuid.Must(uuid.NewV7()),
		scopes: grantedScopes(auth.RoleAgent)}
	supervisor := AuthContext{Kind: SubjectUser, SubjectID: uuid.Must(uuid.NewV7()), AgentID: uuid.Must(uuid.NewV7()),
		scopes: grantedScopes(auth.RoleSupervisor)}
	system := AuthContext{Kind: SubjectKey, SubjectID: uuid.Must(uuid.NewV7())}
	// agentChannel: the call is gone, or the agent has no live leg on it.
	onlyTheirLeg := []string{"telephony.ErrCallNotFound", "telephony.ErrNoAgentLeg"}
	// handledChannel: agentChannel, refused first on an INTERNAL call.
	handled := []string{"telephony.ErrCallNotFound", "telephony.ErrNotForCallType", "telephony.ErrNoAgentLeg"}
	return []callOperation{
		{"answerCall", (*Server).AnswerCall, "", agent, onlyTheirLeg},
		{"holdCall", (*Server).HoldCall, "", agent, handled},
		{"retrieveCall", (*Server).RetrieveCall, "", agent, handled},
		{"muteCall", (*Server).MuteCall, "", agent, onlyTheirLeg},
		{"unmuteCall", (*Server).UnmuteCall, "", agent, onlyTheirLeg},
		// Hangup: agentLegAndCause, the same two as agentChannel.
		{"hangupCall", (*Server).HangupCall, "", agent, onlyTheirLeg},
		// EndCall: the call is gone, or nobody on it is at an extension.
		{"hangupCall", (*Server).HangupCall, "", system,
			[]string{"telephony.ErrCallNotFound", "telephony.ErrNoExtensionLeg"}},
		// Transfer checks the destination, then reads the call itself:
		// INTERNAL first, then whether the asker and a caller are both on it;
		// then whether a transfer of the caller is already on its way.
		{"transferCall", (*Server).TransferCall, `{"destination":"2001"}`, agent,
			[]string{"telephony.ErrInvalidDestination", "telephony.ErrCallNotFound", "telephony.ErrNotForCallType",
				"telephony.ErrNotCallParty", "telephony.ErrTransferInFlight"}},
		// SendDTMF: the digits, agentChannel, then a far end to send them to.
		{"sendCallDTMF", (*Server).SendCallDTMF, `{"digits":"1"}`, agent,
			[]string{"telephony.ErrInvalidDTMF", "telephony.ErrCallNotFound",
				"telephony.ErrNoAgentLeg", "telephony.ErrNotCallParty"}},
		// Monitor: the call is gone, or the agent named has no leg on it.
		{"monitorCall", (*Server).MonitorCall, `{"mode":"LISTEN","agentId":"` + uuid.NewString() + `"}`,
			supervisor, onlyTheirLeg},
	}
}

// failingCalls answers every call operation with one error.
type failingCalls struct {
	stubCalls
	err error
}

func (c failingCalls) Answer(context.Context, uuid.UUID, uuid.UUID) error   { return c.err }
func (c failingCalls) Hold(context.Context, uuid.UUID, uuid.UUID) error     { return c.err }
func (c failingCalls) Retrieve(context.Context, uuid.UUID, uuid.UUID) error { return c.err }
func (c failingCalls) Mute(context.Context, uuid.UUID, uuid.UUID) error     { return c.err }
func (c failingCalls) Unmute(context.Context, uuid.UUID, uuid.UUID) error   { return c.err }
func (c failingCalls) Hangup(context.Context, uuid.UUID, uuid.UUID) error   { return c.err }
func (c failingCalls) EndCall(context.Context, uuid.UUID) error             { return c.err }
func (c failingCalls) Transfer(context.Context, uuid.UUID, uuid.UUID, string) error {
	return c.err
}
func (c failingCalls) SendDTMF(context.Context, uuid.UUID, uuid.UUID, string) error {
	return c.err
}
func (c failingCalls) Monitor(context.Context, uuid.UUID, uuid.UUID, string, string) error {
	return c.err
}

// contractResponses is the status codes each operation declares, by
// operation id.
func contractResponses(t *testing.T) map[string][]string {
	t.Helper()
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(readContract(t), &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	declared := map[string][]string{}
	for _, item := range spec.Paths {
		for _, raw := range item {
			// A path item also holds `parameters`, which is not an operation.
			var op struct {
				OperationID string                     `json:"operationId"`
				Responses   map[string]json.RawMessage `json:"responses"`
			}
			if json.Unmarshal(raw, &op) != nil || op.OperationID == "" {
				continue
			}
			for code := range op.Responses {
				declared[op.OperationID] = append(declared[op.OperationID], code)
			}
			slices.Sort(declared[op.OperationID])
		}
	}
	return declared
}

// An INTERNAL call was refused with a 409 that holdCall, retrieveCall and
// transferCall described in prose and did not declare (#269), so a client
// generated from the contract had no case for the answer the server gave.
// Every outcome each operation can reach is driven through its handler here,
// and the status that comes back must be one the operation declares.
func TestEveryCallOperationDeclaresWhatItAnswers(t *testing.T) {
	t.Parallel()
	declared := contractResponses(t)
	reached := map[string]bool{}
	for _, op := range callOperations() {
		codes, ok := declared[op.operationID]
		if !ok {
			t.Errorf("%s is not an operation in the contract", op.operationID)
			continue
		}
		for _, outcome := range append(slices.Clone(everyCallOutcome), op.fails...) {
			reached[outcome] = true
			var err error
			switch outcome {
			case "":
			case "the switch refused":
				err = errors.New("-ERR no such channel")
			default:
				err = callFailures[outcome]
				if err == nil {
					t.Fatalf("%s lists %s, which callFailures does not name", op.operationID, outcome)
				}
			}

			srv := &Server{calls: failingCalls{err: err}, agents: dialerPresence{}}
			callID := uuid.Must(uuid.NewV7())
			r := httptest.NewRequest(http.MethodPost, "/api/v1/calls/"+callID.String(),
				strings.NewReader(op.body))
			r = r.WithContext(contextWithAuth(r.Context(), op.as))
			w := httptest.NewRecorder()
			op.serve(srv, w, r, callID)

			if !slices.Contains(codes, strconv.Itoa(w.Code)) {
				if outcome == "" {
					outcome = "success"
				}
				t.Errorf("%s answers %d on %s, and the contract declares only %v: %s",
					op.operationID, w.Code, outcome, codes, w.Body)
			}
		}
	}
	for name := range callFailures {
		if !reached[name] {
			t.Errorf("no operation can return %s, so its branch in callResult is never driven", name)
		}
	}
}

// The gate is only as good as its two lists, so both are held to the code
// they describe: callFailures to the errors callResult's switch names, and
// callOperations to the handlers that answer through callOp or callResult.
func TestCallResultsBranchesAreTheOnesTheGateDrives(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "call_handlers.go", nil, 0)
	if err != nil {
		t.Fatalf("parse call_handlers.go: %v", err)
	}

	var branches, handlers []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Body == nil {
			continue
		}
		switch fn.Name.Name {
		case "callResult":
			// Every pkg.ErrX a case of the switch names; not what the
			// branches then do.
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				clause, ok := n.(*ast.CaseClause)
				if !ok {
					return true
				}
				for _, expr := range clause.List {
					ast.Inspect(expr, func(n ast.Node) bool {
						sel, ok := n.(*ast.SelectorExpr)
						if !ok || !strings.HasPrefix(sel.Sel.Name, "Err") {
							return true
						}
						if pkg, ok := sel.X.(*ast.Ident); ok {
							branches = append(branches, pkg.Name+"."+sel.Sel.Name)
						}
						return true
					})
				}
				return false
			})
		case "callOp":
		default:
			// An exported handler that answers through callOp or callResult.
			if !fn.Name.IsExported() {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if ok && (sel.Sel.Name == "callOp" || sel.Sel.Name == "callResult") {
					if !slices.Contains(handlers, fn.Name.Name) {
						handlers = append(handlers, fn.Name.Name)
					}
				}
				return true
			})
		}
	}

	named := make([]string, 0, len(callFailures))
	for name := range callFailures {
		named = append(named, name)
	}
	compare(t, "callResult", branches, "callFailures", named)

	// Operation ids are the handler names with a lower-case first letter.
	var driven []string
	for _, op := range callOperations() {
		handler := strings.ToUpper(op.operationID[:1]) + op.operationID[1:]
		if !slices.Contains(driven, handler) {
			driven = append(driven, handler)
		}
	}
	compare(t, "call_handlers.go", handlers, "callOperations", driven)
}

// ---------------------------------------------------------------------------
// (e) A bounded query parameter outside its range is refused like a
//     malformed one — and the bounds enforced are the contract's (#622).
// ---------------------------------------------------------------------------

// contractQueryBounds reads every bounded integer query parameter out of the
// contract itself, in the same shape the generator emits, so the generated
// table cannot drift from what the contract declares.
func contractQueryBounds(t *testing.T) map[string]map[string]api.QueryBound {
	t.Helper()
	raw := readContract(t)
	type specOp struct {
		Parameters []struct {
			Name   string `json:"name"`
			In     string `json:"in"`
			Schema struct {
				Ref     string `json:"$ref"`
				Type    string `json:"type"`
				Minimum *int   `json:"minimum"`
				Maximum *int   `json:"maximum"`
			} `json:"schema"`
		} `json:"parameters"`
	}
	var spec struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]struct {
				Type    string `json:"type"`
				Minimum *int   `json:"minimum"`
				Maximum *int   `json:"maximum"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	bounds := map[string]map[string]api.QueryBound{}
	for path, item := range spec.Paths {
		for method, rawOp := range item {
			switch method {
			case "get", "put", "post", "delete", "options", "head", "patch", "trace":
			default:
				continue // path-level parameters and other non-operation keys
			}
			var op specOp
			if err := json.Unmarshal(rawOp, &op); err != nil {
				t.Fatalf("parse %s %s: %v", method, path, err)
			}
			for _, p := range op.Parameters {
				if p.In != "query" || p.Name == "" {
					continue
				}
				typ, min, max := p.Schema.Type, p.Schema.Minimum, p.Schema.Maximum
				if strings.HasPrefix(p.Schema.Ref, "#/components/schemas/") {
					ref := spec.Components.Schemas[strings.TrimPrefix(p.Schema.Ref, "#/components/schemas/")]
					typ, min, max = ref.Type, ref.Minimum, ref.Maximum
				}
				if min == nil && max == nil {
					continue
				}
				key := strings.ToUpper(method) + " " + path
				if bounds[key] == nil {
					bounds[key] = map[string]api.QueryBound{}
				}
				bounds[key][p.Name] = api.QueryBound{
					Min: orZero(min), Max: orZero(max),
					HasMin: min != nil, HasMax: max != nil,
				}
				_ = typ
			}
		}
	}
	return bounds
}

func orZero(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// The generated table is the contract, stated once: any difference — a bound
// added in code, one loosened in the spec without regenerating — fails here.
func TestTheBoundsEnforcedAreTheContracts(t *testing.T) {
	t.Parallel()
	want := contractQueryBounds(t)
	if !reflect.DeepEqual(api.QueryBoundsByRoute, want) {
		t.Fatalf("the enforced query bounds have drifted from the contract:\ngot:  %v\nwant: %v\n(run make api-generate)", api.QueryBoundsByRoute, want)
	}
}

// A value outside its declared range is refused before any handler runs, the
// way the binding refuses a parameter it cannot parse: 400 naming the field.
// A value at the bound itself is a page the operation serves.
func TestABoundedParameterOutsideItsRangeIsRefused(t *testing.T) {
	t.Parallel()
	for route, params := range api.QueryBoundsByRoute {
		method, pattern, found := strings.Cut(route, " ")
		if !found {
			t.Fatalf("bounds table key %q is not \"METHOD /path\"", route)
		}
		for name, bound := range params {
			for _, tt := range []struct {
				name  string
				value *int
				want  int
			}{
				{name: "below the minimum", value: ptr(bound.Min - 1), want: http.StatusBadRequest},
				{name: "above the maximum", value: ptr(bound.Max + 1), want: http.StatusBadRequest},
				{name: "at the maximum serves a page", value: ptr(bound.Max), want: http.StatusOK},
				{name: "at the minimum serves a page", value: ptr(bound.Min), want: http.StatusOK},
				{name: "unreadable is the binding's own answer", value: nil, want: http.StatusOK},
			} {
				// Each case runs only for the side of the range the contract
				// declares: a minimum-only parameter is still refused below it.
				switch tt.name {
				case "below the minimum", "at the minimum serves a page":
					if !bound.HasMin {
						continue
					}
				case "above the maximum", "at the maximum serves a page":
					if !bound.HasMax {
						continue
					}
				}
				t.Run(route+"?"+name+"/"+tt.name, func(t *testing.T) {
					reached := false
					handler := (&Server{}).enforceQueryParams(http.HandlerFunc(
						func(w http.ResponseWriter, _ *http.Request) { reached = true; w.WriteHeader(http.StatusOK) }))
					target := apiPrefix + pattern
					q := "?"
					if tt.value != nil {
						q += name + "=" + strconv.Itoa(*tt.value)
					} else {
						q += name + "=abc"
					}
					r := httptest.NewRequest(method, target+q, nil)
					rctx := chi.NewRouteContext()
					rctx.RoutePatterns = []string{target}
					r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					if w.Code != tt.want {
						t.Fatalf("%s %s%s = %d, want %d: %s", method, pattern, q, w.Code, tt.want, w.Body)
					}
					if tt.want == http.StatusOK && !reached {
						t.Fatal("a value inside the bounds did not reach the handler")
					}
					if tt.want == http.StatusBadRequest {
						var reply struct {
							Error struct {
								Code   string         `json:"code"`
								Params map[string]any `json:"params"`
							} `json:"error"`
						}
						if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
							t.Fatalf("the refusal is not the error body: %s", w.Body)
						}
						if reply.Error.Code != string(CodeValidationFailed) || reply.Error.Params["field"] != name {
							t.Fatalf("the refusal does not name the field: %s", w.Body)
						}
					}
				})
			}
		}
	}
}

// On a real database, the four list operations whose bounded parameters gained
// their 400 declaration in #874 refuse out-of-range limit and offset values
// (and an unreadable subscriptionId) with 400 VALIDATION_FAILED naming the
// parameter, and serve 200 at their declared bounds.
func TestBoundedListOperationsRefuseOutOfRangeParameters(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Webhooks = st.Webhooks()
	})
	admin := f.seedAdmin()
	sub, err := f.st.Webhooks().Create(t.Context(), store.WebhookSubscriptionWrite{
		Name: "bounded-gate", URL: "https://example.invalid/hook", IsEnabled: true,
	})
	if err != nil {
		t.Fatalf("create webhook subscription: %v", err)
	}

	routes := []struct {
		route string
		path  string
	}{
		{route: "GET /contacts", path: "/contacts"},
		{route: "GET /dnc-numbers", path: "/dnc-numbers"},
		{route: "GET /test-numbers", path: "/test-numbers"},
		{route: "GET /webhook-subscriptions/{subscriptionId}/deliveries",
			path: "/webhook-subscriptions/" + sub.SubscriptionID.String() + "/deliveries"},
	}

	for _, rt := range routes {
		bounds := api.QueryBoundsByRoute[rt.route]
		if len(bounds) == 0 {
			t.Fatalf("%s has no entry in api.QueryBoundsByRoute", rt.route)
		}
		for _, name := range slices.Sorted(maps.Keys(bounds)) {
			bound := bounds[name]
			t.Run(rt.route+"?"+name, func(t *testing.T) {
				ask := func(val string) reply {
					q := url.Values{name: {val}}
					return f.in(t).do(call{method: http.MethodGet, path: rt.path + "?" + q.Encode(), cookie: admin})
				}
				assertRefused := func(val string) {
					t.Helper()
					r := ask(val)
					var refusal paramRefusal
					if r.status != http.StatusBadRequest || json.Unmarshal(r.body, &refusal) != nil ||
						refusal.Error.Code != string(CodeValidationFailed) || refusal.Error.Params["field"] != name {
						t.Errorf("%s=%s: %d %.200s; want 400 VALIDATION_FAILED naming %s", name, val, r.status, r.body, name)
					}
				}
				if bound.HasMin {
					assertRefused(strconv.Itoa(bound.Min - 1))
					if r := ask(strconv.Itoa(bound.Min)); r.status != http.StatusOK {
						t.Errorf("%s=%d (min): %d %.200s; want 200", name, bound.Min, r.status, r.body)
					}
				}
				if bound.HasMax {
					assertRefused(strconv.Itoa(bound.Max + 1))
					if r := ask(strconv.Itoa(bound.Max)); r.status != http.StatusOK {
						t.Errorf("%s=%d (max): %d %.200s; want 200", name, bound.Max, r.status, r.body)
					}
				}
				assertRefused("abc")
			})
		}
	}

	t.Run("GET /webhook-subscriptions/{subscriptionId}/deliveries bad subscriptionId", func(t *testing.T) {
		r := f.in(t).do(call{method: http.MethodGet, path: "/webhook-subscriptions/not-a-uuid/deliveries", cookie: admin})
		var refusal paramRefusal
		if r.status != http.StatusBadRequest || json.Unmarshal(r.body, &refusal) != nil ||
			refusal.Error.Code != string(CodeValidationFailed) || refusal.Error.Params["field"] != "subscriptionId" {
			t.Errorf("bad subscriptionId: %d %.200s; want 400 VALIDATION_FAILED naming subscriptionId", r.status, r.body)
		}
	})
}

// ---------------------------------------------------------------------------
// (f) Every status a campaign listing answers is one it declares (#621).
// ---------------------------------------------------------------------------

// campaignListings are the operations the gate below drives. Their paths and
// parameters are read from the contract.
var campaignListings = []string{"listCampaigns", "listCampaignContacts", "listCampaignAttempts"}

// unreadableText is a value that cannot be read as the parameter, for a plain
// string parameter that a listing reads as something narrower. Its schema has
// no type, format or enum to break, so the gate has to be told.
var unreadableText = map[string]string{
	"phoneNumber": "abc",
}

// contractParam is one parameter of an operation, with its schema resolved.
type contractParam struct {
	name, in, typ, format string
	enum                  []string
}

// contractOperation reads an operation's path and parameters out of the
// contract, following a $ref to a component schema.
func contractOperation(t *testing.T, operationID string) (path string, params []contractParam) {
	t.Helper()
	type schema struct {
		Ref    string   `json:"$ref"`
		Type   string   `json:"type"`
		Format string   `json:"format"`
		Enum   []string `json:"enum"`
	}
	var spec struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(readContract(t), &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	for p, item := range spec.Paths {
		for _, raw := range item {
			var op struct {
				OperationID string `json:"operationId"`
				Parameters  []struct {
					Name   string `json:"name"`
					In     string `json:"in"`
					Schema schema `json:"schema"`
				} `json:"parameters"`
			}
			// A path item also holds `parameters`, which is not an operation.
			if json.Unmarshal(raw, &op) != nil || op.OperationID != operationID {
				continue
			}
			if _, ok := item["parameters"]; ok {
				t.Fatalf("%s: path-level parameters are not read by this gate", operationID)
			}
			for _, prm := range op.Parameters {
				if prm.Name == "" {
					t.Fatalf("%s: a parameter with no name (a $ref?) is not read by this gate", operationID)
				}
				s := prm.Schema
				if name, ok := strings.CutPrefix(s.Ref, "#/components/schemas/"); ok {
					if err := json.Unmarshal(spec.Components.Schemas[name], &s); err != nil {
						t.Fatalf("%s: parameter %s: schema %s: %v", operationID, prm.Name, name, err)
					}
				}
				params = append(params, contractParam{
					name: prm.Name, in: prm.In, typ: s.Type, format: s.Format, enum: s.Enum,
				})
			}
			return p, params
		}
	}
	t.Fatalf("%s is not an operation in the contract", operationID)
	return "", nil
}

// unreadableValue is a value the parameter cannot be read as, chosen by its
// schema: outside its enum, not a number, not a boolean, not a UUID.
func unreadableValue(t *testing.T, operationID string, p contractParam) string {
	t.Helper()
	const outsideTheEnum = "NOT_A_VALUE"
	switch {
	case len(p.enum) > 0:
		if slices.Contains(p.enum, outsideTheEnum) {
			t.Fatalf("%s: %s's enum holds %s, the value this gate sends as outside it", operationID, p.name, outsideTheEnum)
		}
		return outsideTheEnum
	case p.typ == "integer":
		return "abc"
	case p.typ == "boolean":
		return "maybe"
	case p.format == "uuid":
		return "not-a-uuid"
	}
	if v, ok := unreadableText[p.name]; ok {
		return v
	}
	t.Fatalf("%s: no value is known that %s (type %q, format %q) cannot be read as: name one in unreadableText",
		operationID, p.name, p.typ, p.format)
	return ""
}

// listingStore is the campaign store behind the listing gate. It holds one
// campaign, and every read fails while it is down. The embedded Repository is
// nil, so a call no listing makes panics; the router answers that with a 500,
// which the served case reports.
type listingStore struct {
	campaign.Repository
	known  uuid.UUID
	isDown bool
}

var errListingStoreDown = errors.New("the store is down")

func (s listingStore) Get(_ context.Context, id uuid.UUID) (campaign.Campaign, error) {
	switch {
	case s.isDown:
		return campaign.Campaign{}, errListingStoreDown
	case id != s.known:
		return campaign.Campaign{}, campaign.NewNotFound()
	}
	return campaign.Campaign{ID: id, Status: campaign.StatusDraft}, nil
}

func (s listingStore) List(context.Context, campaign.ListFilter) ([]campaign.Campaign, int64, error) {
	if s.isDown {
		return nil, 0, errListingStoreDown
	}
	return nil, 0, nil
}

func (s listingStore) ListContacts(context.Context, uuid.UUID, campaign.ContactFilter) ([]campaign.Contact, int64, error) {
	if s.isDown {
		return nil, 0, errListingStoreDown
	}
	return nil, 0, nil
}

func (s listingStore) ListAttempts(context.Context, uuid.UUID, campaign.AttemptFilter) ([]campaign.Attempt, int64, error) {
	if s.isDown {
		return nil, 0, errListingStoreDown
	}
	return nil, 0, nil
}

// listingCredential is what a request to a listing presents.
type listingCredential int

const (
	aReadingKey         listingCredential = iota // a key holding campaigns:read
	noCredential                                 // neither a key nor a cookie
	aWrongKey                                    // a key the deployment does not hold
	aKeyWithoutTheScope                          // a key holding calls:read:own only
	aSessionNotVerified                          // a cookie the session store cannot verify
)

// listingCase is one path through a listing and the status it ends in.
type listingCase struct {
	name string
	// campaignID is the {campaignId} segment; empty means the campaign the
	// store holds.
	campaignID  string
	query       url.Values
	as          listingCredential
	agentHeader string
	isStoreDown bool
	want        int
	// field is the parameter a 400 must name in error.params.field.
	field string
}

// A value outside a listing's enum filter was refused with a 422 that no
// listing declared (#621): the generated binding does not check an enum, the
// campaign service did, and nothing held its answer to the contract. Each
// listing is driven through the router, with the real campaign service over an
// in-memory store, along every path that ends it: served; no credential, a
// wrong key, a key without the scope, a session the store cannot verify; an
// unreadable X-AICC-Agent-ID; every parameter with a value it cannot be read
// as (each filter outside its enum among them) and every bound crossed; an
// unknown campaign; a store that fails. Each status must be one the operation
// declares, and each status it declares must be reached, so a path the
// harness stops driving fails too.
func TestEveryCampaignListingDeclaresWhatItAnswers(t *testing.T) {
	t.Parallel()
	declared := contractResponses(t)
	for _, operationID := range campaignListings {
		path, params := contractOperation(t, operationID)
		codes := declared[operationID]

		cases := []listingCase{
			{name: "served", want: http.StatusOK},
			{name: "no credential", as: noCredential, want: http.StatusUnauthorized},
			{name: "a wrong key", as: aWrongKey, want: http.StatusUnauthorized},
			{name: "a key without campaigns:read", as: aKeyWithoutTheScope, want: http.StatusForbidden},
			{name: "a session the store cannot verify", as: aSessionNotVerified, want: http.StatusServiceUnavailable},
			{name: "an unreadable " + actAsAgentHeader, agentHeader: "not-a-uuid",
				want: http.StatusBadRequest, field: actAsAgentHeader},
			{name: "the store fails", isStoreDown: true, want: http.StatusInternalServerError},
		}
		if strings.Contains(path, "{campaignId}") {
			cases = append(cases, listingCase{name: "an unknown campaign", campaignID: uuid.NewString(),
				want: http.StatusNotFound})
		}
		for _, p := range params {
			value := unreadableValue(t, operationID, p)
			c := listingCase{name: p.name + "=" + value, want: http.StatusBadRequest, field: p.name}
			switch {
			case p.in == "path" && p.name == "campaignId":
				c.campaignID = value
			case p.in == "query":
				c.query = url.Values{p.name: {value}}
			default:
				t.Fatalf("%s: the %s parameter %s is not one this gate sends", operationID, p.in, p.name)
			}
			cases = append(cases, c)
		}
		bounds := api.QueryBoundsByRoute[http.MethodGet+" "+path]
		for _, name := range slices.Sorted(maps.Keys(bounds)) {
			bound := bounds[name]
			if bound.HasMin {
				cases = append(cases, listingCase{name: name + " below its minimum",
					query: url.Values{name: {strconv.Itoa(bound.Min - 1)}}, want: http.StatusBadRequest, field: name})
			}
			if bound.HasMax {
				cases = append(cases, listingCase{name: name + " above its maximum",
					query: url.Values{name: {strconv.Itoa(bound.Max + 1)}}, want: http.StatusBadRequest, field: name})
			}
		}

		known := uuid.Must(uuid.NewV7())
		reached := map[string]bool{}
		for _, c := range cases {
			t.Run(operationID+"/"+c.name, func(t *testing.T) {
				scope := api.ScopeCampaignsRead
				if c.as == aKeyWithoutTheScope {
					scope = api.ScopeCallsReadOwn
				}
				srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{
					Auth:      auth.NewService(queries.New(sessionDB{err: errAuthStoreDown}), time.Hour),
					Campaigns: campaign.NewService(listingStore{known: known, isDown: c.isStoreDown}, nil, campaign.Env{}),
					Keys:      aKey("s3cret", scope),
				})
				id := c.campaignID
				if id == "" {
					id = known.String()
				}
				target := apiPrefix + strings.ReplaceAll(path, "{campaignId}", id)
				if len(c.query) > 0 {
					target += "?" + c.query.Encode()
				}
				r := httptest.NewRequest(http.MethodGet, target, nil)
				switch c.as {
				case aReadingKey, aKeyWithoutTheScope:
					r.Header.Set("Authorization", "Bearer s3cret")
				case aWrongKey:
					r.Header.Set("Authorization", "Bearer wrong")
				case aSessionNotVerified:
					r.AddCookie(&http.Cookie{Name: "aicc_session", Value: "a-session-token"})
				}
				if c.agentHeader != "" {
					r.Header.Set(actAsAgentHeader, c.agentHeader)
				}
				w := httptest.NewRecorder()
				srv.router().ServeHTTP(w, r)

				status := strconv.Itoa(w.Code)
				reached[status] = true
				if !slices.Contains(codes, status) {
					t.Fatalf("%s answers %d to %s, and the contract declares only %v: %s",
						operationID, w.Code, c.name, codes, w.Body)
				}
				if w.Code != c.want {
					t.Fatalf("%s answers %d to %s, not the %d this case is for: %s",
						operationID, w.Code, c.name, c.want, w.Body)
				}
				if c.field != "" {
					var reply struct {
						Error struct {
							Params map[string]any `json:"params"`
						} `json:"error"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Error.Params["field"] != c.field {
						t.Errorf("the refusal does not name %s: %s", c.field, w.Body)
					}
				}
			})
		}
		for _, code := range codes {
			if !reached[code] {
				t.Errorf("%s declares %s and no case reaches it: the gate no longer drives that answer",
					operationID, code)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// (g) A query value outside its enum, or a date-time that is not RFC 3339,
//     is refused like a malformed one — and the values enforced are the
//     contract's (#845, #720).
// ---------------------------------------------------------------------------

// queryGateParam is one parameter of an operation as the contract declares
// it, its $ref (parameter and schema) resolved.
type queryGateParam struct {
	name, in    string
	isRequired  bool
	typ, format string
	enum        []string
	hasBound    bool
	// itemsEnum and itemsDateTime say an array's items are an enum or a
	// date-time. Array enums are checked value by value; array date-times
	// are still refused as unsupported.
	itemsEnum, itemsDateTime bool
}

// queryGateOperation is one operation: its route key ("METHOD /path", as the
// generated tables key it), its id, the statuses it declares and its
// parameters, path-level ones included.
type queryGateOperation struct {
	route, id string
	responses []string
	params    []queryGateParam
}

// contractQueryOperations reads every operation out of the contract itself,
// independent of the generated tables, so a table that drifts from the
// contract (or a generator that skips a parameter) is caught here.
func contractQueryOperations(t *testing.T) []queryGateOperation {
	t.Helper()
	var spec map[string]any
	if err := json.Unmarshal(readContract(t), &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	resolve := func(v any) map[string]any {
		m, _ := v.(map[string]any)
		for i := 0; m != nil; i++ {
			ref, ok := m["$ref"].(string)
			if !ok {
				return m
			}
			if i == 16 {
				t.Fatalf("the contract has a $ref cycle at %s", ref)
			}
			var cur any = spec
			for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
				node, _ := cur.(map[string]any)
				cur = node[part]
			}
			if m, _ = cur.(map[string]any); m == nil {
				t.Fatalf("the contract's %s names nothing", ref)
			}
		}
		return m
	}
	strs := func(where string, v any) []string {
		list, _ := v.([]any)
		out := make([]string, 0, len(list))
		for _, e := range list {
			s, ok := e.(string)
			if !ok {
				t.Fatalf("%s: enum value %v is not a string", where, e)
			}
			out = append(out, s)
		}
		return out
	}
	paths, _ := spec["paths"].(map[string]any)
	var ops []queryGateOperation
	for path, rawItem := range paths {
		item, _ := rawItem.(map[string]any)
		for _, method := range []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"} {
			op, ok := item[method].(map[string]any)
			if !ok {
				continue
			}
			o := queryGateOperation{route: strings.ToUpper(method) + " " + path}
			o.id, _ = op["operationId"].(string)
			responses, _ := op["responses"].(map[string]any)
			o.responses = slices.Sorted(maps.Keys(responses))
			declared := map[string]int{} // in+name -> index, so an operation's own replaces a path-level one
			pathLevel, _ := item["parameters"].([]any)
			own, _ := op["parameters"].([]any)
			for _, raw := range append(slices.Clone(pathLevel), own...) {
				p := resolve(raw)
				schema := resolve(p["schema"])
				if schema == nil {
					schema = map[string]any{}
				}
				qp := queryGateParam{}
				qp.name, _ = p["name"].(string)
				qp.in, _ = p["in"].(string)
				qp.isRequired, _ = p["required"].(bool)
				qp.typ, _ = schema["type"].(string)
				qp.format, _ = schema["format"].(string)
				where := o.route + " " + qp.name
				if _, ok := schema["enum"]; ok {
					qp.enum = strs(where, schema["enum"])
				}
				_, hasMin := schema["minimum"]
				_, hasMax := schema["maximum"]
				qp.hasBound = hasMin || hasMax
				if items := resolve(schema["items"]); qp.typ == "array" && items != nil {
					if _, ok := items["enum"]; ok {
						qp.itemsEnum = true
						qp.enum = strs(where, items["enum"])
					}
					qp.itemsDateTime = items["format"] == "date-time"
				}
				key := qp.in + " " + qp.name
				if i, seen := declared[key]; seen {
					o.params[i] = qp
					continue
				}
				declared[key] = len(o.params)
				o.params = append(o.params, qp)
			}
			ops = append(ops, o)
		}
	}
	slices.SortFunc(ops, func(a, b queryGateOperation) int { return strings.Compare(a.route, b.route) })
	return ops
}

// An enum filter that answered 200 with no rows for a misspelt value was a
// 400 no listing declared (#845): every operation with an enum query
// parameter declares the 400 it answers to a value outside it.
func TestEveryOperationWithAnEnumQueryParameterDeclares400(t *testing.T) {
	t.Parallel()
	found := 0
	for _, op := range contractQueryOperations(t) {
		for _, p := range op.params {
			if p.in != "query" || (len(p.enum) == 0 && !p.itemsEnum) {
				continue
			}
			found++
			if !slices.Contains(op.responses, "400") {
				t.Errorf("%s (%s) takes the enum query parameter %s and does not declare 400, which a value outside it answers",
					op.id, op.route, p.name)
			}
		}
	}
	if found == 0 {
		t.Fatal("the contract declares no enum query parameter: this gate reads it wrongly")
	}
}

// A date-time filter that answered 400 without declaring it is a status an
// integration cannot anticipate (#874): every operation with a date-time query
// parameter declares the 400 it answers to a value that is not an RFC 3339
// instant with an offset.
func TestEveryOperationWithADateTimeQueryParameterDeclares400(t *testing.T) {
	t.Parallel()
	found := 0
	for _, op := range contractQueryOperations(t) {
		for _, p := range op.params {
			if p.in != "query" || p.format != "date-time" {
				continue
			}
			found++
			if !slices.Contains(op.responses, "400") {
				t.Errorf("%s (%s) takes the date-time query parameter %s and does not declare 400, which a value that is not an RFC 3339 instant with an offset answers",
					op.id, op.route, p.name)
			}
		}
	}
	if found == 0 {
		t.Fatal("the contract declares no date-time query parameter: this gate reads it wrongly")
	}
}

// A bounded query parameter that answered 400 outside its range without
// declaring it is a status an integration cannot anticipate (#874): every
// operation with a bounded query parameter (api.QueryBoundsByRoute) declares
// the 400 enforceQueryParams answers.
func TestEveryOperationWithABoundedQueryParameterDeclares400(t *testing.T) {
	t.Parallel()
	found := 0
	for _, op := range contractQueryOperations(t) {
		for _, p := range op.params {
			if p.in != "query" || !p.hasBound {
				continue
			}
			found++
			if !slices.Contains(op.responses, "400") {
				t.Errorf("%s (%s) takes the bounded query parameter %s and does not declare 400, which a value outside its range answers",
					op.id, op.route, p.name)
			}
		}
	}
	if found == 0 {
		t.Fatal("the contract declares no bounded query parameter: this gate reads it wrongly")
	}
}

// The generated tables are the contract, stated once: an enum or a date-time
// query parameter added to the contract and not to the tables (the generator
// skipped it, or nobody regenerated) would be accepted unchecked, and fails
// here. So does one the middleware still cannot check, an array of date-times.
func TestTheQueryValuesEnforcedAreTheContracts(t *testing.T) {
	t.Parallel()
	enums := map[string]map[string][]string{}
	enumArrays := map[string]map[string][]string{}
	dateTimes := map[string][]string{}
	for _, op := range contractQueryOperations(t) {
		for _, p := range op.params {
			if p.in != "query" {
				continue
			}
			if p.itemsDateTime {
				t.Errorf("%s: the query parameter %s is an array of date-time values, which enforceQueryParams does not check",
					op.route, p.name)
			}
			if len(p.enum) > 0 {
				table := enums
				if p.itemsEnum {
					table = enumArrays
				}
				if table[op.route] == nil {
					table[op.route] = map[string][]string{}
				}
				table[op.route][p.name] = p.enum
			}
			if p.format == "date-time" {
				dateTimes[op.route] = append(dateTimes[op.route], p.name)
				slices.Sort(dateTimes[op.route])
			}
		}
	}
	if !reflect.DeepEqual(api.QueryEnumsByRoute, enums) {
		t.Errorf("the enforced enum query parameters have drifted from the contract:\ngot:  %v\nwant: %v\n(run make api-generate)",
			api.QueryEnumsByRoute, enums)
	}
	if !reflect.DeepEqual(api.QueryEnumArraysByRoute, enumArrays) {
		t.Errorf("the enforced array enum query parameters have drifted from the contract:\ngot:  %v\nwant: %v\n(run make api-generate)",
			api.QueryEnumArraysByRoute, enumArrays)
	}
	if !reflect.DeepEqual(api.QueryDateTimesByRoute, dateTimes) {
		t.Errorf("the enforced date-time query parameters have drifted from the contract:\ngot:  %v\nwant: %v\n(run make api-generate)",
			api.QueryDateTimesByRoute, dateTimes)
	}
}

// outsideTheEnum is what a client gets wrong about an enum: a value nobody
// declared, the right word in the wrong case, a misspelling, and a value that
// only looks empty. None of them may be one of the values.
func outsideTheEnum(t *testing.T, where string, values []string) []string {
	t.Helper()
	first := values[0]
	flipped := strings.ToLower(first)
	if flipped == first {
		flipped = strings.ToUpper(first)
	}
	out := []string{"NOT_A_VALUE", flipped, first[:len(first)-1], " ", "null"}
	for _, v := range out {
		if slices.Contains(values, v) {
			t.Fatalf("%s: %q is one of its values %v, and this gate sends it as outside them", where, v, values)
		}
	}
	return out
}

// queryGateValue is a value the binding and the middleware both accept for a
// parameter, chosen by its schema, for the required parameters a request
// must carry to reach the check under test.
func queryGateValue(t *testing.T, route string, p queryGateParam) string {
	t.Helper()
	switch {
	case len(p.enum) > 0:
		return p.enum[0]
	case p.format == "date-time":
		return "2026-12-01T00:00:00Z"
	case p.format == "uuid":
		return uuid.NewString()
	case p.typ == "integer":
		return "0"
	case p.typ == "boolean":
		return "true"
	case p.typ == "string":
		return "x"
	}
	t.Fatalf("%s: no value is known that %s (type %q, format %q) can be read as", route, p.name, p.typ, p.format)
	return ""
}

// queryGateRequest is a request for an operation carrying every required
// query parameter with an acceptable value, except the ones set, and an
// acceptable value in each path parameter.
func queryGateRequest(t *testing.T, op queryGateOperation, set url.Values) *http.Request {
	t.Helper()
	method, path, _ := strings.Cut(op.route, " ")
	q := url.Values{}
	for _, p := range op.params {
		switch {
		case p.in == "path":
			path = strings.ReplaceAll(path, "{"+p.name+"}", queryGateValue(t, op.route, p))
		case p.in == "query" && p.isRequired && set[p.name] == nil:
			q.Set(p.name, queryGateValue(t, op.route, p))
		case p.isRequired && p.in != "query":
			t.Fatalf("%s: the required %s parameter %s is not one this gate sends", op.route, p.in, p.name)
		}
	}
	for k, v := range set {
		q[k] = v
	}
	r := httptest.NewRequest(method, apiPrefix+path+"?"+q.Encode(), nil)
	r.Header.Set("Authorization", "Bearer s3cret")
	return r
}

// queryGateServer is the real router, with a key holding every scope and
// stores that are never reached: every request it is sent is refused before
// a handler runs.
func queryGateServer(t *testing.T) http.Handler {
	t.Helper()
	return New(config.Config{SessionCookie: "aicc_session"}, Deps{
		Catalog: stubCatalog{}, Ledger: stubLedger(t), Campaigns: stubCampaigns{},
		Keys: aKey("s3cret", api.AllScopes...),
	}).router()
}

// wantQueryRefusal asserts the 400 a refused query value gets: the error
// envelope, VALIDATION_FAILED, the field named and, when given, the rule.
func wantQueryRefusal(t *testing.T, w *httptest.ResponseRecorder, field, rule string) {
	t.Helper()
	var reply struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Params  map[string]any `json:"params"`
		} `json:"error"`
	}
	if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &reply) != nil ||
		reply.Error.Code != string(CodeValidationFailed) || reply.Error.Params["field"] != field {
		t.Fatalf("want 400 VALIDATION_FAILED naming %s, got %d: %s", field, w.Code, w.Body)
	}
	if rule != "" && reply.Error.Params["rule"] != rule {
		t.Errorf("params.rule = %v, want %s: %s", reply.Error.Params["rule"], rule, w.Body)
	}
	if reply.Error.Message == "" || strings.Contains(reply.Error.Message, "invalid identifier") {
		t.Errorf("the refusal does not say what is wrong: %q", reply.Error.Message)
	}
}

// Through the real router, on every operation: a value outside an enum query
// parameter, and a date-time query parameter given a bare date, a time with
// no offset or two values, is refused with 400 naming the parameter before
// any handler runs. The campaign listings are in it: their own check (#621)
// is still there, behind this one, and answers the same.
func TestAQueryValueTheContractDoesNotAllowIsRefused(t *testing.T) {
	t.Parallel()
	router := queryGateServer(t)
	ops := map[string]queryGateOperation{}
	for _, op := range contractQueryOperations(t) {
		ops[op.route] = op
	}
	enumRoutes := slices.Sorted(maps.Keys(api.QueryEnumsByRoute))
	if len(enumRoutes) == 0 {
		t.Fatal("no enum query parameter is enforced")
	}
	for _, route := range enumRoutes {
		params := api.QueryEnumsByRoute[route]
		for _, name := range slices.Sorted(maps.Keys(params)) {
			for _, bad := range outsideTheEnum(t, route+" "+name, params[name]) {
				t.Run(route+"?"+name+"="+bad, func(t *testing.T) {
					w := httptest.NewRecorder()
					router.ServeHTTP(w, queryGateRequest(t, ops[route], url.Values{name: {bad}}))
					wantQueryRefusal(t, w, name, unknownValueRule(name))
				})
			}
		}
	}

	enumArrayRoutes := slices.Sorted(maps.Keys(api.QueryEnumArraysByRoute))
	if len(enumArrayRoutes) == 0 {
		t.Fatal("no array enum query parameter is enforced")
	}
	for _, route := range enumArrayRoutes {
		params := api.QueryEnumArraysByRoute[route]
		for _, name := range slices.Sorted(maps.Keys(params)) {
			values := params[name]
			for _, bad := range outsideTheEnum(t, route+" "+name, values) {
				for _, set := range [][]string{{bad}, {values[0], bad}} {
					t.Run(route+"?"+name+"="+strings.Join(set, "&"+name+"="), func(t *testing.T) {
						w := httptest.NewRecorder()
						router.ServeHTTP(w, queryGateRequest(t, ops[route], url.Values{name: set}))
						wantQueryRefusal(t, w, name, unknownValueRule(name))
					})
				}
			}
		}
	}

	dateTimes := 0
	for _, op := range contractQueryOperations(t) {
		for _, p := range op.params {
			if p.in != "query" || p.format != "date-time" {
				continue
			}
			dateTimes++
			for _, bad := range [][]string{
				{"2026-12-01"},          // a bare date: the binding reads it as UTC midnight
				{"2026-12-01T00:00:00"}, // no offset: the binding's own refusal
				{"2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"}, // the binding keeps the first
			} {
				t.Run(op.route+"?"+p.name+"="+strings.Join(bad, "&"), func(t *testing.T) {
					w := httptest.NewRecorder()
					router.ServeHTTP(w, queryGateRequest(t, op, url.Values{p.name: bad}))
					wantQueryRefusal(t, w, p.name, "")
				})
			}
		}
	}
	if dateTimes == 0 {
		t.Fatal("the contract declares no date-time query parameter: this gate reads it wrongly")
	}
}

// What the contract allows passes, so the refusal above is the check's doing
// and not the route's: every declared value of every enum query parameter, an
// empty value (no filter, as an omitted one), and RFC 3339 instants with an
// offset, fractional seconds included.
func TestAQueryValueTheContractAllowsReachesTheHandler(t *testing.T) {
	t.Parallel()
	pass := func(t *testing.T, route string, q url.Values) {
		t.Helper()
		method, pattern, _ := strings.Cut(route, " ")
		reached := false
		handler := (&Server{}).enforceQueryParams(http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) { reached = true; w.WriteHeader(http.StatusOK) }))
		r := httptest.NewRequest(method, apiPrefix+pattern+"?"+q.Encode(), nil)
		rctx := chi.NewRouteContext()
		rctx.RoutePatterns = []string{apiPrefix + pattern}
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if !reached {
			t.Fatalf("%s?%s did not reach the handler: %d %s", route, q.Encode(), w.Code, w.Body)
		}
	}
	for route, params := range api.QueryEnumsByRoute {
		for name, values := range params {
			for _, v := range append(slices.Clone(values), "") {
				t.Run(route+"?"+name+"="+v, func(t *testing.T) { pass(t, route, url.Values{name: {v}}) })
			}
		}
	}
	for route, params := range api.QueryEnumArraysByRoute {
		for name, values := range params {
			for _, v := range append(slices.Clone(values), "") {
				t.Run(route+"?"+name+"="+v, func(t *testing.T) { pass(t, route, url.Values{name: {v}}) })
			}
			t.Run(route+"?"+name+"=all", func(t *testing.T) {
				pass(t, route, url.Values{name: append(slices.Clone(values), "")})
			})
		}
	}
	for route, names := range api.QueryDateTimesByRoute {
		for _, name := range names {
			for _, v := range []string{"2026-11-30T16:00:00Z", "2026-12-01T00:00:00+08:00", "2026-12-01T00:00:00.123456+08:00", ""} {
				t.Run(route+"?"+name+"="+v, func(t *testing.T) { pass(t, route, url.Values{name: {v}}) })
			}
		}
	}
}

// A request with several wrong values is refused for the same one every
// time: the bounds first, then the enums, then the date-times, each in name
// order. A refusal that named a different field from one request to the next
// is a client's retry loop.
func TestARequestWithSeveralWrongValuesIsRefusedForTheSameOne(t *testing.T) {
	t.Parallel()
	router := queryGateServer(t)
	var export queryGateOperation
	for _, op := range contractQueryOperations(t) {
		if op.route == "GET /cdrs/export" {
			export = op
		}
	}
	for _, tc := range []struct {
		set   url.Values
		field string
	}{
		{url.Values{"status": {"NOPE"}, "language": {"fr"}, "from": {"2026-12-01"}, "billSecMin": {"-1"}, "billSecMax": {"-1"}}, "billSecMax"},
		{url.Values{"status": {"NOPE"}, "language": {"fr"}, "from": {"2026-12-01"}, "to": {"2026-12-02"}}, "language"},
		{url.Values{"from": {"2026-12-01"}, "to": {"2026-12-02"}}, "from"},
	} {
		for range 20 {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, queryGateRequest(t, export, tc.set))
			wantQueryRefusal(t, w, tc.field, "")
		}
	}
}

// ---------------------------------------------------------------------------
// (h) Every response body carries only properties its contract schema declares.
// ---------------------------------------------------------------------------

// openAPISpec is the subset of docs/openapi.json needed to check response
// properties against their declared schemas.
type openAPISpec struct {
	Paths      map[string]map[string]json.RawMessage `json:"paths"`
	Components struct {
		Schemas map[string]openAPISchema `json:"schemas"`
	} `json:"components"`
}

type openAPIOperation struct {
	Responses map[string]struct {
		Content map[string]struct {
			Schema openAPISchema `json:"schema"`
		} `json:"content"`
	} `json:"responses"`
}

type openAPISchema struct {
	Ref                  string                   `json:"$ref"`
	Type                 json.RawMessage          `json:"type"`
	Properties           map[string]openAPISchema `json:"properties"`
	Items                *openAPISchema           `json:"items"`
	OneOf                []openAPISchema          `json:"oneOf"`
	AdditionalProperties json.RawMessage          `json:"additionalProperties"`
}

func loadOpenAPISpec(t *testing.T) openAPISpec {
	t.Helper()
	var spec openAPISpec
	if err := json.Unmarshal(readContract(t), &spec); err != nil {
		t.Fatalf("parse contract: %v", err)
	}
	return spec
}

// undeclaredProperties reports every JSON property in body that the contract
// schema for (method, path, status) does not declare.
func undeclaredProperties(t *testing.T, spec openAPISpec, method, path string, status int, body []byte) []string {
	t.Helper()
	methods, ok := spec.Paths[path]
	if !ok {
		t.Fatalf("contract has no path %s", path)
	}
	rawOp, ok := methods[strings.ToLower(method)]
	if !ok {
		t.Fatalf("contract has no %s %s", method, path)
	}
	var op openAPIOperation
	if err := json.Unmarshal(rawOp, &op); err != nil {
		t.Fatalf("parse %s %s operation: %v", method, path, err)
	}
	resp, ok := op.Responses[strconv.Itoa(status)]
	if !ok {
		t.Fatalf("contract has no %d response for %s %s", status, method, path)
	}
	content, ok := resp.Content["application/json"]
	if !ok {
		t.Fatalf("contract %s %s (%d) has no application/json schema", method, path, status)
	}
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode %s %s (%d) body: %v\nbody: %s", method, path, status, err, body)
	}
	var violations []string
	checkSchemaValue(t, spec, decoded, content.Schema, "$", &violations)
	return violations
}

func checkSchemaValue(t *testing.T, spec openAPISpec, value any, schema openAPISchema, path string, violations *[]string) {
	t.Helper()
	schemaName := path
	for schema.Ref != "" {
		name := strings.TrimPrefix(schema.Ref, "#/components/schemas/")
		resolved, ok := spec.Components.Schemas[name]
		if !ok {
			t.Fatalf("unresolved schema ref %q at %s", schema.Ref, path)
		}
		schemaName = name
		schema = resolved
	}

	switch v := value.(type) {
	case map[string]any:
		if len(schema.OneOf) > 0 {
			for _, branch := range schema.OneOf {
				// A null branch is a type declaration, not a schema with properties.
				if strings.TrimSpace(string(branch.Type)) == `"null"` {
					continue
				}
				checkSchemaValue(t, spec, v, branch, path, violations)
			}
			return
		}
		if len(schema.AdditionalProperties) > 0 {
			trimmed := strings.TrimSpace(string(schema.AdditionalProperties))
			if trimmed == "true" {
				return
			}
			if trimmed != "false" {
				var valueSchema openAPISchema
				if err := json.Unmarshal(schema.AdditionalProperties, &valueSchema); err != nil {
					t.Fatalf("parse additionalProperties at %s: %v", path, err)
				}
				for _, k := range slices.Sorted(maps.Keys(v)) {
					checkSchemaValue(t, spec, v[k], valueSchema, path+"."+k, violations)
				}
				return
			}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			propSchema, declared := schema.Properties[k]
			if !declared {
				*violations = append(*violations, fmt.Sprintf("%s.%s is not declared in %s", path, k, schemaName))
				continue
			}
			checkSchemaValue(t, spec, v[k], propSchema, path+"."+k, violations)
		}
	case []any:
		if schema.Items == nil {
			return
		}
		for i, elem := range v {
			checkSchemaValue(t, spec, elem, *schema.Items, fmt.Sprintf("%s[%d]", path, i), violations)
		}
	}
}

func assertResponseMatchesContract(t *testing.T, spec openAPISpec, method, path string, status int, body []byte) {
	t.Helper()
	if violations := undeclaredProperties(t, spec, method, path, status, body); len(violations) > 0 {
		t.Errorf("%s %s (%d) emitted undeclared properties:\n  %s\nbody: %s",
			method, path, status, strings.Join(violations, "\n  "), body)
	}
}

// fillAllFields populates every exported field of v with a deterministic
// non-zero value so that omitempty cannot hide a newly added Go struct field
// from the response-schema gate. Fields listed in skip ("TypeName.FieldName")
// are left zero (used only for write-only fields never returned on read).
func fillAllFields(v reflect.Value, skip map[string]bool) {
	fillValue(v, skip, 0)
}

var (
	uuidReflectType = reflect.TypeOf(uuid.UUID{})
	timeReflectType = reflect.TypeOf(time.Time{})
)

func fillValue(v reflect.Value, skip map[string]bool, depth int) {
	if depth > 6 || !v.CanSet() {
		return
	}
	t := v.Type()
	if t == uuidReflectType {
		v.Set(reflect.ValueOf(uuid.MustParse("01a1c5df-9644-78a1-8000-123456789abc")))
		return
	}
	if t == timeReflectType {
		v.Set(reflect.ValueOf(time.Date(2026, 11, 10, 14, 32, 7, 0, time.UTC)))
		return
	}
	switch t.Kind() {
	case reflect.String:
		v.SetString("filled")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(42)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(42)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(12.5)
	case reflect.Ptr:
		elem := reflect.New(t.Elem())
		fillValue(elem.Elem(), skip, depth+1)
		v.Set(elem)
	case reflect.Slice:
		s := reflect.MakeSlice(t, 1, 1)
		fillValue(s.Index(0), skip, depth+1)
		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMapWithSize(t, 1)
		k := reflect.New(t.Key()).Elem()
		fillValue(k, skip, depth+1)
		val := reflect.New(t.Elem()).Elem()
		if t.Elem().Kind() == reflect.Interface {
			val.Set(reflect.ValueOf("value"))
		} else {
			fillValue(val, skip, depth+1)
		}
		m.SetMapIndex(k, val)
		v.Set(m)
	case reflect.Struct:
		for i := range t.NumField() {
			sf := t.Field(i)
			if !sf.IsExported() || skip[t.Name()+"."+sf.Name] {
				continue
			}
			fillValue(v.Field(i), skip, depth+1)
		}
	}
}

func filled[T any](skip ...string) T {
	var out T
	skipSet := make(map[string]bool, len(skip))
	for _, s := range skip {
		skipSet[s] = true
	}
	fillAllFields(reflect.ValueOf(&out).Elem(), skipSet)
	return out
}

// remainingDomainAgents, remainingDomainCatalog and remainingDomainTrunks feed
// fully-populated domain structs through the real handlers of the groups that
// still write domain/store types directly instead of api.*.
type remainingDomainAgents struct {
	stubAgents
	roster []agents.RosterEntry
}

func (a remainingDomainAgents) Roster(context.Context) ([]agents.RosterEntry, error) {
	return a.roster, nil
}

type remainingDomainCatalog struct {
	stubCatalog
	ext        catalog.Extension
	queue      catalog.Queue
	queueAgent catalog.QueueAgent
	did        catalog.DID
	reload     catalog.QueueReload
}

func (c remainingDomainCatalog) Extensions(context.Context) ([]catalog.Extension, error) {
	return []catalog.Extension{c.ext}, nil
}
func (c remainingDomainCatalog) CreateExtension(context.Context, catalog.Extension) (catalog.Extension, error) {
	return c.ext, nil
}
func (c remainingDomainCatalog) UpdateExtension(context.Context, catalog.Extension) (catalog.Extension, error) {
	return c.ext, nil
}
func (c remainingDomainCatalog) Queues(context.Context) ([]catalog.Queue, error) {
	return []catalog.Queue{c.queue}, nil
}
func (c remainingDomainCatalog) CreateQueue(context.Context, catalog.Queue, int, int) (catalog.Queue, error) {
	return c.queue, nil
}
func (c remainingDomainCatalog) UpdateQueue(context.Context, catalog.Queue) (catalog.Queue, error) {
	return c.queue, nil
}
func (c remainingDomainCatalog) ReloadQueues(context.Context) (catalog.QueueReload, error) {
	return c.reload, nil
}
func (c remainingDomainCatalog) QueueAgents(context.Context, uuid.UUID) ([]catalog.QueueAgent, error) {
	return []catalog.QueueAgent{c.queueAgent}, nil
}
func (c remainingDomainCatalog) DIDs(context.Context) ([]catalog.DID, error) {
	return []catalog.DID{c.did}, nil
}
func (c remainingDomainCatalog) CreateDID(context.Context, catalog.DID) (catalog.DID, error) {
	return c.did, nil
}
func (c remainingDomainCatalog) UpdateDID(context.Context, catalog.DID) (catalog.DID, error) {
	return c.did, nil
}

type remainingDomainTrunks struct {
	trunks []telephony.Trunk
}

func (t remainingDomainTrunks) Trunks() ([]telephony.Trunk, error) { return t.trunks, nil }

// TestRemainingDomainResponsesMatchTheContract marshals real responses for
// every handler group that still writes store.* or domain structs straight out
// rather than mapping onto api.* (#848). Every field of each struct is filled
// to a non-zero value so omitempty cannot hide a newly added field.
//
// As each named group moves onto api.*, remove it from this table so the list
// shrinks toward zero. Calls, CDRs, wrap-up and recordings already moved onto
// api.* and are verified separately (and end-to-end with PostgreSQL in
// call_cdr_contract_test.go).
func TestRemainingDomainResponsesMatchTheContract(t *testing.T) {
	t.Parallel()
	spec := loadOpenAPISpec(t)

	// Extension.Password is write-only: accepted on create/update and always
	// empty on every read returned by the catalog service.
	ext := filled[catalog.Extension]("Extension.Password")
	queue := filled[catalog.Queue]()
	queueAgent := filled[catalog.QueueAgent]()
	did := filled[catalog.DID]()
	reload := filled[catalog.QueueReload]()
	rosterEntry := filled[agents.RosterEntry]()
	trunk := filled[telephony.Trunk]()
	identity := filled[auth.Identity]()
	deviceAccount := "1001"

	srv := New(config.Config{Env: "dev"}, Deps{
		Agents:  remainingDomainAgents{roster: []agents.RosterEntry{rosterEntry}},
		Catalog: remainingDomainCatalog{ext: ext, queue: queue, queueAgent: queueAgent, did: did, reload: reload},
		Trunks:  remainingDomainTrunks{trunks: []telephony.Trunk{trunk}},
		Hub:     events.NewHub(events.NewSequence(&stubReserver{}, "events")),
	})

	runHandler := func(t *testing.T, fn func(w http.ResponseWriter, r *http.Request), r *http.Request) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		fn(w, r)
		if w.Code < 200 || w.Code >= 300 {
			t.Fatalf("unexpected status %d: %s", w.Code, w.Body)
		}
		return w.Body.Bytes()
	}

	mustMarshal := func(t *testing.T, v any) []byte {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %T: %v", v, err)
		}
		return raw
	}

	authReq := func(method, target string) *http.Request {
		r := httptest.NewRequest(method, target, nil)
		return r.WithContext(contextWithIdentity(r.Context(), identity))
	}

	jsonReq := func(method, target, body string) *http.Request {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		return r.WithContext(contextWithIdentity(r.Context(), identity))
	}

	someID := uuid.MustParse("01a1c5df-9644-78a1-8000-123456789abc")

	// The remaining groups that still write store.* or domain types directly.
	// Remove a group here once its handlers map onto api.*.
	groups := []struct {
		group  string
		method string
		path   string
		status int
		body   func(t *testing.T) []byte
	}{
		// Group: agents-roster (agents.RosterEntry)
		{
			group: "agents-roster", method: http.MethodGet, path: "/agents", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.ListAgents, authReq(http.MethodGet, "/api/v1/agents"))
			},
		},
		// Group: auth (loginResponse / auth.Identity, telephony.Trunk)
		{
			group: "auth", method: http.MethodGet, path: "/auth/me", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.GetMe, authReq(http.MethodGet, "/api/v1/auth/me"))
			},
		},
		{
			group: "auth", method: http.MethodPost, path: "/auth/login", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return mustMarshal(t, loginResponse{
					User: identity, IsDeviceRegistered: true, DeviceAccount: &deviceAccount,
				})
			},
		},
		{
			group: "auth", method: http.MethodGet, path: "/system/health", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.GetSystemHealth, authReq(http.MethodGet, "/api/v1/system/health"))
			},
		},
		// Group: catalog (catalog.Extension, Queue, QueueAgent, QueueReload, DID)
		{
			group: "catalog", method: http.MethodGet, path: "/extensions", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.ListExtensions, authReq(http.MethodGet, "/api/v1/extensions"))
			},
		},
		{
			group: "catalog", method: http.MethodPost, path: "/extensions", status: http.StatusCreated,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.CreateExtension, jsonReq(http.MethodPost, "/api/v1/extensions", `{"number":"1001"}`))
			},
		},
		{
			group: "catalog", method: http.MethodPut, path: "/extensions/{extensionId}", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, func(w http.ResponseWriter, r *http.Request) {
					srv.UpdateExtension(w, r, someID)
				}, jsonReq(http.MethodPut, "/api/v1/extensions/"+someID.String(), `{"number":"1001"}`))
			},
		},
		{
			group: "catalog", method: http.MethodGet, path: "/queues", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.ListQueues, authReq(http.MethodGet, "/api/v1/queues"))
			},
		},
		{
			group: "catalog", method: http.MethodPost, path: "/queues", status: http.StatusCreated,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.CreateQueue, jsonReq(http.MethodPost, "/api/v1/queues", `{"name":"support","extNumber":"7001"}`))
			},
		},
		{
			group: "catalog", method: http.MethodPut, path: "/queues/{queueId}", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, func(w http.ResponseWriter, r *http.Request) {
					srv.UpdateQueue(w, r, someID)
				}, jsonReq(http.MethodPut, "/api/v1/queues/"+someID.String(), `{"name":"support","extNumber":"7001"}`))
			},
		},
		{
			group: "catalog", method: http.MethodPost, path: "/queues/reload", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.ReloadQueues, authReq(http.MethodPost, "/api/v1/queues/reload"))
			},
		},
		{
			group: "catalog", method: http.MethodGet, path: "/queues/{queueId}/agents", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, func(w http.ResponseWriter, r *http.Request) {
					srv.ListQueueAgents(w, r, someID)
				}, authReq(http.MethodGet, "/api/v1/queues/"+someID.String()+"/agents"))
			},
		},
		{
			group: "catalog", method: http.MethodGet, path: "/dids", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.ListDIDs, authReq(http.MethodGet, "/api/v1/dids"))
			},
		},
		{
			group: "catalog", method: http.MethodPost, path: "/dids", status: http.StatusCreated,
			body: func(t *testing.T) []byte {
				return runHandler(t, srv.CreateDID, jsonReq(http.MethodPost, "/api/v1/dids", `{"number":"95001","language":"en"}`))
			},
		},
		{
			group: "catalog", method: http.MethodPut, path: "/dids/{didId}", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return runHandler(t, func(w http.ResponseWriter, r *http.Request) {
					srv.UpdateDID(w, r, someID)
				}, jsonReq(http.MethodPut, "/api/v1/dids/"+someID.String(), `{"number":"95001","language":"en"}`))
			},
		},
		// Group: dispositions (store.Disposition)
		{
			group: "dispositions", method: http.MethodGet, path: "/dispositions", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return mustMarshal(t, map[string]any{"items": []store.Disposition{filled[store.Disposition]()}})
			},
		},
		// Group: reports (store.AgentDay, Overview, QueueReport, DailyReport)
		{
			group: "reports", method: http.MethodGet, path: "/reports/me", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return mustMarshal(t, filled[store.AgentDay]())
			},
		},
		{
			group: "reports", method: http.MethodGet, path: "/reports/overview", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return mustMarshal(t, filled[store.Overview]())
			},
		},
		{
			group: "reports", method: http.MethodGet, path: "/reports/queues", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return mustMarshal(t, map[string]any{"items": []store.QueueReport{filled[store.QueueReport]()}})
			},
		},
		{
			group: "reports", method: http.MethodGet, path: "/reports/daily", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return mustMarshal(t, map[string]any{"items": []store.DailyReport{filled[store.DailyReport]()}})
			},
		},
		// Group: reviews (store.QualityReview)
		{
			group: "reviews", method: http.MethodPost, path: "/recordings/{recordingId}/reviews", status: http.StatusCreated,
			body: func(t *testing.T) []byte {
				return mustMarshal(t, filled[store.QualityReview]())
			},
		},
		{
			group: "reviews", method: http.MethodGet, path: "/calls/{callId}/reviews", status: http.StatusOK,
			body: func(t *testing.T) []byte {
				return mustMarshal(t, map[string]any{"items": []store.QualityReview{filled[store.QualityReview]()}})
			},
		},
	}

	for _, tc := range groups {
		t.Run(tc.group+"/"+tc.method+"_"+tc.path, func(t *testing.T) {
			assertResponseMatchesContract(t, spec, tc.method, tc.path, tc.status, tc.body(t))
		})
	}
}

// TestCallsCDRsAndWrapUpBoundaryMappersMatchTheContract verifies the groups
// migrated onto api.* in #848: even when every single field on the underlying
// domain/store types is populated (including PartySnapshot's internal CDR
// fields and WrapUp's both CallID and AgentID), the mapped API responses carry
// only properties declared by their contract schemas.
func TestCallsCDRsAndWrapUpBoundaryMappersMatchTheContract(t *testing.T) {
	t.Parallel()
	spec := loadOpenAPISpec(t)

	snap := filled[telephony.Snapshot]()
	waiting := filled[telephony.WaitingCall]()
	cdr := filled[store.CDR]()
	wrapUp := filled[store.WrapUp]()
	line := filled[store.TranscriptLine]()
	rec := filled[store.Recording]()

	mustMarshal := func(t *testing.T, v any) []byte {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %T: %v", v, err)
		}
		return raw
	}

	srv := &Server{}
	page := store.CDRPage{
		Items:     []store.CDR{cdr},
		CDRTotals: store.CDRTotals{Total: 1, BillSecTotal: 42, RecordingCount: 1},
	}

	cases := []struct {
		method string
		path   string
		status int
		body   []byte
	}{
		{http.MethodGet, "/calls", http.StatusOK, mustMarshal(t, api.CallList{Items: callSnapshotsToAPI([]telephony.Snapshot{snap})})},
		{http.MethodGet, "/calls/mine", http.StatusOK, mustMarshal(t, api.CallList{Items: callSnapshotsToAPI([]telephony.Snapshot{snap})})},
		{http.MethodGet, "/calls/waiting", http.StatusOK, mustMarshal(t, api.WaitingCallList{Items: waitingCallsToAPI([]telephony.WaitingCall{waiting}), Queues: []api.StaffedQueue{}})},
		{http.MethodGet, "/cdrs", http.StatusOK, mustMarshal(t, srv.cdrList(page))},
		{http.MethodGet, "/cdrs/mine", http.StatusOK, mustMarshal(t, srv.cdrList(page))},
		{http.MethodGet, "/cdrs/{callId}", http.StatusOK, mustMarshal(t, api.CDRDetail{
			CDR:        cdrToAPI(cdr),
			Transcript: []api.TranscriptLine{transcriptLineToAPI(line)},
			Recordings: recordingsToAPI([]store.Recording{rec}),
		})},
		{http.MethodGet, "/agent/wrap-up", http.StatusOK, mustMarshal(t, currentWrapUpToAPI(wrapUp))},
		{http.MethodGet, "/calls/{callId}/recordings", http.StatusOK, mustMarshal(t, api.RecordingList{Items: recordingsToAPI([]store.Recording{rec})})},
	}
	for _, tc := range cases {
		t.Run(tc.method+"_"+tc.path, func(t *testing.T) {
			assertResponseMatchesContract(t, spec, tc.method, tc.path, tc.status, tc.body)
		})
	}
}

// TestTheResponseSchemaGateCatchesUndeclaredProperties proves the gate is not
// a rubber stamp: adding an undeclared property to a Go struct (whether nested
// in a party, a wrap-up, or a domain struct) is caught and named.
func TestTheResponseSchemaGateCatchesUndeclaredProperties(t *testing.T) {
	t.Parallel()
	spec := loadOpenAPISpec(t)

	type driftedParty struct {
		api.PartySnapshot
		SecretSwitchToken string `json:"secretSwitchToken,omitempty"`
	}
	type driftedCall struct {
		api.CallSnapshot
		Parties []driftedParty `json:"parties"`
	}
	callBody, err := json.Marshal(map[string]any{
		"items": []driftedCall{{
			CallSnapshot: callSnapshotToAPI(filled[telephony.Snapshot]()),
			Parties: []driftedParty{{
				PartySnapshot:     partySnapshotToAPI(filled[telephony.PartySnapshot]()),
				SecretSwitchToken: "leaked",
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotCall := undeclaredProperties(t, spec, http.MethodGet, "/calls", http.StatusOK, callBody)
	if len(gotCall) != 1 || !strings.Contains(gotCall[0], "secretSwitchToken") {
		t.Errorf("GET /calls violations = %v, want one naming secretSwitchToken", gotCall)
	}

	// Raw store.CDR with store.WrapUp still leaks wrapUp.callId if written
	// straight out without mapping onto api.CDR — this is the exact regression
	// #848 fixed.
	rawCDRBody, err := json.Marshal(map[string]any{
		"items":          []store.CDR{filled[store.CDR]()},
		"total":          1,
		"billSecTotal":   42,
		"recordingCount": 0,
		"timeZone":       "UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	gotCDR := undeclaredProperties(t, spec, http.MethodGet, "/cdrs", http.StatusOK, rawCDRBody)
	if len(gotCDR) != 1 || !strings.Contains(gotCDR[0], "wrapUp.callId") {
		t.Errorf("raw store.CDR violations = %v, want one naming wrapUp.callId", gotCDR)
	}

	// Raw store.WrapUp written straight to GET /agent/wrap-up leaks agentId.
	rawWrapUpBody, err := json.Marshal(filled[store.WrapUp]())
	if err != nil {
		t.Fatal(err)
	}
	gotWrapUp := undeclaredProperties(t, spec, http.MethodGet, "/agent/wrap-up", http.StatusOK, rawWrapUpBody)
	if len(gotWrapUp) != 1 || !strings.Contains(gotWrapUp[0], "agentId") {
		t.Errorf("raw store.WrapUp violations = %v, want one naming agentId", gotWrapUp)
	}
}

// ---------------------------------------------------------------------------
// (i) Every answer authentication gives is one the operation declares (#866).
// ---------------------------------------------------------------------------

// sessionDB is the sessions table auth.Service reads, without a database:
// every token is a live session of an account with role and status, or every
// read fails with err. The embedded DBTX is nil, so a query the session check
// does not make panics.
type sessionDB struct {
	queries.DBTX
	role, status string
	err          error
}

// QueryRow answers GetSessionByTokenHash, the one query the check makes.
func (db sessionDB) QueryRow(context.Context, string, ...any) pgx.Row { return db }

// Scan writes the two columns the check reads at their places in
// GetSessionByTokenHash's column list: the session's seven, then the user's
// id, username, password hash, display name, role and status.
func (db sessionDB) Scan(dest ...any) error {
	if db.err != nil {
		return db.err
	}
	*dest[11].(*string) = db.role
	*dest[12].(*string) = db.status
	return nil
}

// downKeys is a key store that cannot be read.
type downKeys struct{ stubKeys }

var errAuthStoreDown = errors.New("the database is unreachable")

func (downKeys) AuthenticateKey(context.Context, string) (KeySubject, error) {
	return KeySubject{}, errAuthStoreDown
}

// authCase is one way authentication, or the contract's authorization, ends a
// request before any handler runs, and the answer it gives today.
type authCase struct {
	name string
	// isKey presents the key s3cret; otherwise the request presents a session
	// cookie, which db verifies.
	isKey bool
	db    sessionDB
	// keys is the key store; nil is one whose s3cret holds every scope.
	keys    KeyService
	header  map[string]string
	status  int
	code    ErrorCode
	reaches func(api.OperationSecurity) bool
}

// A cookie whose session the store could not verify was answered 503
// STORAGE_DOWN on every operation a session reaches, and 57 of them did not
// declare it (#866): a client generated from the contract had no case for a
// database outage. Every authenticated operation is driven through the router
// along every path on which authentication or enforceContract ends it, and
// each answer must be the one that path gives today and one the operation
// declares. A key whose store fails stays 401 INVALID_CREDENTIALS.
//
// Not driven, because no request reaches them: a key without a scope on
// getMe, which takes any key; a session without a scope on an operation an
// agent reaches, because an agent holds the fewest scopes of any role.
func TestEveryAuthenticatedOperationDeclaresWhatAuthenticationAnswers(t *testing.T) {
	t.Parallel()
	admin := sessionDB{role: string(auth.RoleAdmin), status: auth.StatusActive}
	agentScopes := grantedScopes(auth.RoleAgent)
	cases := []authCase{
		{name: "a session the store cannot verify", db: sessionDB{err: errAuthStoreDown},
			status: http.StatusServiceUnavailable, code: CodeStorageDown},
		{name: "a key the store cannot verify", isKey: true, keys: downKeys{},
			status: http.StatusUnauthorized, code: CodeInvalidCredentials},
		{name: "a key without the scope", isKey: true, keys: aKey("s3cret"),
			status: http.StatusForbidden, code: CodeInsufficientScope,
			reaches: func(sec api.OperationSecurity) bool { return len(sec.KeyScopes) > 0 }},
		{name: "a key where no key is taken", isKey: true,
			status: http.StatusUnauthorized, code: CodeInvalidCredentials,
			reaches: func(sec api.OperationSecurity) bool { return sec.KeyScopes == nil }},
		{name: "a key with an unreadable " + actAsAgentHeader, isKey: true,
			header: map[string]string{actAsAgentHeader: "not-a-uuid"},
			status: http.StatusBadRequest, code: CodeValidationFailed},
		{name: "a session write without its CSRF header", db: admin,
			status: http.StatusForbidden, code: CodeForbidden,
			reaches: func(sec api.OperationSecurity) bool { return sec.NeedsCSRF }},
		{name: "a suspended account's session", db: sessionDB{role: admin.role, status: auth.StatusSuspended},
			status: http.StatusForbidden, code: CodeUserSuspended},
		{name: "a session that sends " + actAsAgentHeader, db: admin,
			header: map[string]string{actAsAgentHeader: uuid.NewString()},
			status: http.StatusForbidden, code: CodeAgentImpersonationNotAllowed},
		{name: "an agent's session without the scope", db: sessionDB{role: string(auth.RoleAgent), status: auth.StatusActive},
			header: map[string]string{csrfHeader: "1"},
			status: http.StatusForbidden, code: CodeInsufficientScope,
			reaches: func(sec api.OperationSecurity) bool {
				return slices.ContainsFunc(sec.SessionScopes, func(s string) bool { return !slices.Contains(agentScopes, s) })
			}},
	}

	declared := contractResponses(t)
	ops := map[string]queryGateOperation{}
	for _, op := range contractQueryOperations(t) {
		ops[op.route] = op
	}
	routers := make([]http.Handler, len(cases))
	for i, c := range cases {
		keys := c.keys
		if keys == nil {
			keys = aKey("s3cret", api.AllScopes...)
		}
		// Every optional dependency, so that every operation is mounted. None
		// of them is called: every request is refused before its handler.
		routers[i] = New(config.Config{SessionCookie: "aicc_session"}, Deps{
			Auth: auth.NewService(queries.New(c.db), time.Hour), Agents: stubAgents{}, Calls: stubCalls{},
			Catalog: stubCatalog{}, Ledger: stubLedger(t), Contacts: stubContacts{}, DNC: stubDNC{},
			TestNumbers: stubTestNumbers{}, Campaigns: stubCampaigns{}, Flows: &stubFlows{},
			Webhooks: &stubWebhooks{}, Outbound: stubOutbound{}, Keys: keys,
		}).router()
	}

	for _, route := range slices.Sorted(maps.Keys(api.OperationSecurityByRoute)) {
		sec := api.OperationSecurityByRoute[route]
		if sec.IsAnonymous {
			continue
		}
		for i, c := range cases {
			if c.reaches != nil && !c.reaches(sec) {
				continue
			}
			t.Run(sec.OperationID+"/"+c.name, func(t *testing.T) {
				r := queryGateRequest(t, ops[route], nil)
				if !c.isKey {
					r.Header.Del("Authorization")
					r.AddCookie(&http.Cookie{Name: "aicc_session", Value: "a-session-token"})
				}
				for name, value := range c.header {
					r.Header.Set(name, value)
				}
				w := httptest.NewRecorder()
				routers[i].ServeHTTP(w, r)

				var reply struct {
					Error struct {
						Code ErrorCode `json:"code"`
					} `json:"error"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &reply)
				if w.Code != c.status || reply.Error.Code != c.code {
					t.Errorf("%s (%s) answers %d %s to %s, not the %d %s authentication gives it: %s",
						sec.OperationID, route, w.Code, reply.Error.Code, c.name, c.status, c.code, w.Body)
				}
				if codes := declared[sec.OperationID]; !slices.Contains(codes, strconv.Itoa(w.Code)) {
					t.Errorf("%s (%s) answers %d to %s, and the contract declares only %v",
						sec.OperationID, route, w.Code, c.name, codes)
				}
			})
		}
	}
}

// The 403 that every authenticated operation declares named FORBIDDEN,
// USER_SUSPENDED and NOT_CALL_PARTY, and not INSUFFICIENT_SCOPE or
// AGENT_IMPERSONATION_NOT_ALLOWED (#902), although
// TestEveryAuthenticatedOperationDeclaresWhatAuthenticationAnswers holds every
// such operation to answering both with 403. A reader of the reference wrote
// no branch for the code that names the missing scope. Every 403 an operation
// declares, its own or the shared component, must name each code that
// authentication or enforceContract answers with 403.
func TestEveryDeclared403NamesTheCodesAuthenticationAnswers(t *testing.T) {
	t.Parallel()
	type response struct {
		Ref         string `json:"$ref"`
		Description string `json:"description"`
	}
	var spec struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Responses map[string]response `json:"responses"`
		} `json:"components"`
	}
	if err := json.Unmarshal(readContract(t), &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	// Each description once, with the operations that declare it: all but
	// one of them share the Forbidden component.
	declaredBy := map[string][]string{}
	for _, item := range spec.Paths {
		for _, raw := range item {
			var op struct {
				OperationID string              `json:"operationId"`
				Responses   map[string]response `json:"responses"`
			}
			if json.Unmarshal(raw, &op) != nil || op.OperationID == "" {
				continue
			}
			declared, ok := op.Responses["403"]
			if !ok {
				continue
			}
			if name, isRef := strings.CutPrefix(declared.Ref, "#/components/responses/"); isRef {
				if declared, ok = spec.Components.Responses[name]; !ok {
					t.Fatalf("%s: its 403 refers to the response %s, which the contract does not define", op.OperationID, name)
				}
			}
			declaredBy[declared.Description] = append(declaredBy[declared.Description], op.OperationID)
		}
	}
	if len(declaredBy) == 0 {
		t.Fatal("no operation declares a 403; the contract was not read as expected")
	}

	authentication := []ErrorCode{CodeForbidden, CodeInsufficientScope, CodeUserSuspended, CodeAgentImpersonationNotAllowed}
	for _, description := range slices.Sorted(maps.Keys(declaredBy)) {
		ops := declaredBy[description]
		slices.Sort(ops)
		named := strings.FieldsFunc(description, func(r rune) bool {
			return (r < 'A' || r > 'Z') && r != '_'
		})
		for _, code := range authentication {
			if !slices.Contains(named, string(code)) {
				t.Errorf("the 403 of %d operations (%s, ...) does not name %s: %q",
					len(ops), ops[0], code, description)
			}
		}
	}
}
