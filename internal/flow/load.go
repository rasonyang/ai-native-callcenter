// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A flow is configuration that decides how a phone call goes. Everything that
// can be checked is checked here, at load, rather than discovered by a caller:
// a transition to a phase that does not exist should be a startup failure, not
// a conversation that dead-ends.

// Load parses and validates one flow, and refuses a field the spec does not
// declare, reported with every other problem in one ValidationError.
//
// It is the loader of everything that writes a flow or is about to run one
// from a file: create, update draft, publish, aicc flowadd and aicc flowsim.
// A misspelt key is the author's to fix while they are looking at it; read
// back later, the same key is a line a caller never hears.
func Load(data []byte) (*Spec, error) {
	spec, unknown, err := LoadTolerant(data)
	if len(unknown) == 0 {
		return spec, err
	}
	// The unknown fields go first: a misspelt key is often why a later
	// problem exists ("intialNode" leaves initialNode unset).
	problems := make([]string, 0, len(unknown))
	for _, field := range unknown {
		problems = append(problems, field.String())
	}
	invalid := &ValidationError{FlowID: idOf(data)}
	if errors.As(err, &invalid) {
		problems = append(problems, invalid.Problems...)
	}
	return nil, &ValidationError{FlowID: invalid.FlowID, Problems: problems}
}

// LoadTolerant is Load for a revision that is already stored: a field the spec
// does not declare is returned, for the caller to log, rather than refused.
// Every other problem still refuses the flow.
//
// It is the loader of the read paths, a call resolving its number's published
// revision and a campaign loading its flow. A row written before the loader
// knew to refuse such a key, or by a later version that declares it, must not
// stop a number from answering.
func LoadTolerant(data []byte) (*Spec, []UnknownField, error) {
	unknown := unknownFields(data)
	spec, err := load(data)
	return spec, unknown, err
}

// load parses and validates one flow, blind to keys the spec does not declare.
func load(data []byte) (*Spec, error) {
	var spec Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, &ValidationError{FlowID: idOf(data), Problems: []string{decodeProblem(err)}}
	}
	for id, node := range spec.Nodes {
		node.id = id
		spec.Nodes[id] = node
	}
	for name, tool := range spec.Tools {
		tool.name = name
		spec.Tools[name] = tool
	}
	if err := spec.validate(); err != nil {
		return nil, err
	}
	return &spec, nil
}

// decodeProblem words a JSON decoding failure as one problem that names where
// the document went wrong when the decoder knows, and never quotes the body.
func decodeProblem(err error) string {
	var typed *json.UnmarshalTypeError
	var syntax *json.SyntaxError
	switch {
	case errors.As(err, &typed) && typed.Field != "":
		return fmt.Sprintf("cannot parse %s: it is %s, want %s", typed.Field, typed.Value, typed.Type)
	case errors.As(err, &typed):
		return fmt.Sprintf("cannot parse the flow: found %s, want %s", typed.Value, typed.Type)
	case errors.As(err, &syntax):
		return fmt.Sprintf("cannot parse the flow: invalid JSON at byte %d", syntax.Offset)
	}
	// A custom decoder (a wording, a modelOnly entry) names its own field.
	msg := err.Error()
	if len(msg) > 300 {
		msg = msg[:300] + "..."
	}
	return "cannot parse: " + msg
}

// idOf is the flow's own id when the document has a readable one, for the
// error's heading; empty otherwise.
func idOf(data []byte) string {
	var head struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(data, &head) != nil {
		return ""
	}
	return head.ID
}

// validate rejects anything that would fail mid-call.
func (s *Spec) validate() error {
	var problems []string
	report := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	if s.ID == "" {
		report("the flow has no id")
	}
	if s.SpecVersion != SpecVersion {
		report("specVersion is %q, want %q", s.SpecVersion, SpecVersion)
	}
	if len(s.Nodes) == 0 {
		report("the flow has no phases")
	}
	if s.InitialNode == "" {
		report("initialNode is not set")
	} else if entry, ok := s.Nodes[s.InitialNode]; !ok {
		report("initialNode %q is not a phase in this flow", s.InitialNode)
	} else if s.Global.IsOfferInOpening && entry.Announce.IsEmpty() {
		report("global.isOfferInOpening is set but the entry phase %q has no announce: there is no opening line for the caller to hear the offer in", s.InitialNode)
	}
	if s.Global.Persona.IsEmpty() {
		report("global.persona is empty, so the model has no character to adopt")
	}
	if s.Global.FallbackTarget != "" {
		if _, ok := s.Nodes[s.Global.FallbackTarget]; !ok {
			report("global.fallbackTarget %q is not a phase in this flow", s.Global.FallbackTarget)
		}
	}
	if s.Global.ClosingTarget != "" {
		if node, ok := s.Nodes[s.Global.ClosingTarget]; !ok {
			report("global.closingTarget %q is not a phase in this flow", s.Global.ClosingTarget)
		} else if !node.IsTerminal {
			report("global.closingTarget %q must be a terminal phase, the conversation cannot leave it again", s.Global.ClosingTarget)
		}
	}
	if s.Global.MaxTurnsWithoutTool < 0 {
		report("global.maxTurnsWithoutTool is %d; it is a count of turns, 0 to turn the wall off", s.Global.MaxTurnsWithoutTool)
	} else if s.Global.MaxTurnsWithoutTool > 0 && s.Global.ClosingTarget == "" {
		report("global.maxTurnsWithoutTool is set but global.closingTarget is empty, so the wall has nowhere to send the call")
	}
	if d := s.Global.MaxDurationSec; d != nil && *d != 0 && (*d < MinDurationLimitSec || *d > MaxDurationLimitSec) {
		report("global.maxDurationSec is %d; it is a number of seconds from %d to %d, or left out for the default", *d, MinDurationLimitSec, MaxDurationLimitSec)
	}
	if w := s.Global.CallerFirstWaitMs; w != nil {
		if *w < MinCallerFirstWaitMs || *w > MaxCallerFirstWaitMs {
			report("global.callerFirstWaitMs is %d; it is a number of milliseconds from %d to %d, or left out for the default", *w, MinCallerFirstWaitMs, MaxCallerFirstWaitMs)
		}
		if !s.Global.IsCallerFirst {
			report("global.callerFirstWaitMs is set but global.isCallerFirst is not true; it is a number of milliseconds from %d to %d and only applies when the call listens before it opens", MinCallerFirstWaitMs, MaxCallerFirstWaitMs)
		}
	}

	for _, line := range []string{s.Global.ToolWaitLine.ZH, s.Global.ToolWaitLine.EN} {
		if strings.ContainsAny(line, "?？") {
			report("global.toolWaitLine %q is a question; it must be a statement, because a caller answers a question and the answer talks over the result", line)
			break
		}
	}

	if t := s.Global.Temperature; t != nil && (math.IsNaN(*t) || *t < 0 || *t >= MaxTemperatureExclusive) {
		report("global.temperature is %v; it is a sampling temperature from 0 up to but not including %v", *t, MaxTemperatureExclusive)
	}

	// Every tool a phase names must exist, or the model will be offered
	// something that cannot run.
	known := s.knownToolNames()
	for _, name := range s.Global.AlwaysAllowedTools {
		if !slices.Contains(known, name) {
			report("global.alwaysAllowedTools names unknown tool %q", name)
		}
	}
	s.validateTransitions("global", s.Global.Transitions, &problems)

	for id, node := range s.Nodes {
		if node.Instruction.IsEmpty() {
			report("phase %q has no instruction", id)
		}
		for _, name := range node.Tools {
			if name != "*" && !slices.Contains(known, name) {
				report("phase %q allows unknown tool %q", id, name)
			}
		}
		if node.IsTerminal && len(node.Transitions) > 0 {
			report("phase %q is terminal but declares transitions", id)
		}
		if node.IsCallerNext && node.IsTerminal {
			report("phase %q is terminal but declares isCallerNext", id)
		}
		if node.IsCallerNext && !node.Announce.IsEmpty() {
			report("phase %q declares isCallerNext but has an announce: the line is the next turn, not the caller's", id)
		}
		if node.IsFlowHangupAllowed && node.IsTerminal {
			report("phase %q is terminal but declares isFlowHangupAllowed: a hangup's reason is not judged in a terminal phase", id)
		}
		if node.IsCollectingNumber && node.IsTerminal {
			report("phase %q is terminal but declares isCollectingNumber: a terminal phase counts no replies", id)
		}
		s.validateTransitions("phase "+id, node.Transitions, &problems)
		if node.Lead != nil {
			validateDeclaredLead(id, node.Lead, report)
		}
	}

	slotOwners := map[string]string{}
	for name, tool := range s.Tools {
		if tool.Description.IsEmpty() {
			report("tool %q has no description, so the model cannot tell when to use it", name)
		}
		if slices.Contains(BuiltinToolNames, name) {
			report("tool %q is the name of a built-in tool", name)
		}
		switch tool.Kind {
		case "", ToolKindHTTP:
			if tool.Slot != "" || len(tool.Enum) > 0 {
				report("tool %q is an http tool but declares slot or enum, which only a slot tool has", name)
			}
			if tool.HTTP == nil {
				report("tool %q declares no http call", name)
				continue
			}
			if tool.HTTP.Path == "" {
				report("tool %q declares no path", name)
			}
			if len(tool.Parameters) > 0 && !json.Valid(tool.Parameters) {
				report("tool %q has parameters that are not valid JSON", name)
			}
		case ToolKindSlot:
			if tool.Collect != nil {
				report("tool %q is a slot tool and must not declare collect, which only an http tool has", name)
			}
			s.validateSlotTool(name, tool, slotOwners, report)
		default:
			report("tool %q has unknown kind %q; it is %q or %q", name, tool.Kind, ToolKindHTTP, ToolKindSlot)
		}
	}

	// A name nothing writes renders as empty or never matches: a typo the
	// caller would hear instead of the author seeing it.
	declared := newDeclaredSlots(s)
	for id, node := range s.Nodes {
		checkTemplate(declared, "phase "+id+" instruction", node.Instruction, report)
		checkTemplate(declared, "phase "+id+" announce", node.Announce, report)
		if node.Lead != nil {
			checkTemplate(declared, "phase "+id+" lead notes", node.Lead.Notes, report)
		}
		checkConditions(declared, "phase "+id, node.Transitions, report)
	}
	checkTemplate(declared, "global.toolWaitLine", s.Global.ToolWaitLine, report)
	checkConditions(declared, "global", s.Global.Transitions, report)
	for name, tool := range s.Tools {
		if tool.HTTP != nil {
			checkBody(declared, "tool "+name, tool.HTTP.Body, report)
			if tool.Kind != ToolKindSlot {
				validateHTTPCall(declared, name, tool, report)
			}
		}
	}
	s.validateCollects(declared, report)
	s.validateOnStart(report)

	if len(problems) > 0 {
		return &ValidationError{FlowID: s.ID, Problems: problems}
	}
	return nil
}

// ValidationError is everything wrong with a flow rather than the first thing.
//
// The list is the point: an author fixing a spec should see the whole report
// at once, not discover it one save at a time. The joined message is what a
// startup log wants; the slice is what an editor puts next to the lines.
type ValidationError struct {
	// FlowID is the spec's own id, which may itself be one of the problems.
	FlowID   string
	Problems []string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("flow %s is not usable:\n  - %s",
		e.FlowID, strings.Join(e.Problems, "\n  - "))
}

// Rule is a check a spec must pass beyond being loadable.
//
// It is separate from validate for one reason: validate answers "is this a
// flow", which is the same question everywhere, and a Rule answers "may this
// flow run here", which is not. A deployment applies the rules its own
// installation implies, on publish, because that is the operation a caller can
// hear.
type Rule func(*Spec) error

// RequireTerminalAnnounce refuses a flow whose terminal phases have no line of
// their own.
//
// A phase the conversation does not leave exists to say one thing: the
// goodbye, the hand-over script. Every phase before it can leave the wording
// to the model because the model is answering the caller — but a terminal
// phase has nobody to answer. It is reached, it says its own line, and the call
// ends; without a line it says nothing at all, on every engine, and no model
// turn is asked for after the move (Engine.IsSilentTerminal, #739). That is a
// choice a flow makes on purpose (a machine answered, hang up silently), and on
// an engine that takes a tool result only with a turn (doubao) it cannot be
// kept as cleanly: the result's turn is generated and muted rather than never
// asked for. So there the rule stands, and a flow says its terminal lines.
//
// It is a publish-time rule and not a load-time one on purpose. The same flow
// is perfectly good on an engine that answers a tool call quietly, and a spec
// that loads on one installation and not on another would make the dialect a
// property of the host.
func RequireTerminalAnnounce(spec *Spec) error {
	var nodes []string
	for id, node := range spec.Nodes {
		if node.IsTerminal && node.Announce.IsEmpty() {
			nodes = append(nodes, id)
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	slices.Sort(nodes)
	return &MissingAnnounceError{FlowID: spec.ID, Nodes: nodes}
}

// RequireMaxDurationWithin refuses a flow whose global.maxDurationSec is 0 or
// above the deployment's cap, AICC_BOT_MAX_CALL_DURATION (#637).
//
// Nothing may turn the limit off: the cap is the most a bot serves a call on
// this deployment, and the switch ends the leg shortly after it whatever the
// flow says. A value above the cap is refused rather than lowered, so what the
// author wrote is what the call does. A flow that leaves the field out is
// accepted: it runs at DefaultMaxDurationSec, or at the cap when that is
// shorter (Global.EffectiveMaxDuration).
//
// A publish rule and not a load check, like RequireTerminalAnnounce: the cap is
// a property of the deployment, and a revision already stored with such a
// value must keep loading. It runs at the cap. A cap of zero or less is no
// deployment cap, and the DSL's own ceiling stands in.
func RequireMaxDurationWithin(deploymentCap time.Duration) Rule {
	deploymentCap = durationCapOrCeiling(deploymentCap)
	capText := strconv.FormatFloat(deploymentCap.Seconds(), 'f', -1, 64) + "s"
	return func(spec *Spec) error {
		d := spec.Global.MaxDurationSec
		if d == nil {
			return nil
		}
		var problem string
		switch limit := time.Duration(*d) * time.Second; {
		case *d == 0:
			problem = fmt.Sprintf("global.maxDurationSec is 0, which no longer turns the limit off: "+
				"no call may run longer than this deployment's AICC_BOT_MAX_CALL_DURATION (%s); "+
				"leave the field out, or set it to a number of seconds up to the cap", capText)
		case limit > deploymentCap:
			problem = fmt.Sprintf("global.maxDurationSec is %d, above this deployment's "+
				"AICC_BOT_MAX_CALL_DURATION (%s); set it to the cap or less, or leave it out", *d, capText)
		default:
			return nil
		}
		return &ValidationError{FlowID: spec.ID, Problems: []string{problem}}
	}
}

// MissingAnnounceError names every terminal phase that would have nothing to
// say. Like ValidationError it reports the whole list rather than the first,
// so an author fixes the flow once.
type MissingAnnounceError struct {
	FlowID string
	Nodes  []string
}

func (e *MissingAnnounceError) Error() string {
	return fmt.Sprintf("flow %s cannot run on this deployment: its speech provider "+
		"cannot be prompted to speak by text, so a phase the call does not leave "+
		"needs an announce of its own; these have none: %s",
		e.FlowID, strings.Join(e.Nodes, ", "))
}

// validateDeclaredLead checks a phase's lead declaration (Node.Lead): its
// shape, and an intent the record_lead tool would accept, written exactly as
// the enum spells it. The tool forgives a model's lower case; a flow is
// written once, by a person, and checked here.
func validateDeclaredLead(id string, lead *DeclaredLead, report func(string, ...any)) {
	for _, problem := range lead.problems {
		report("phase %q lead %s", id, problem)
	}
	if lead.isIntentUnreadable {
		return
	}
	intents := strings.Join(LeadIntents, ", ")
	switch {
	case lead.Intent == "":
		report("phase %q lead declares no intent; it is one of %s", id, intents)
	case slices.Contains(LeadIntents, lead.Intent):
	case slices.Contains(LeadIntents, strings.ToUpper(strings.TrimSpace(lead.Intent))):
		report("phase %q lead intent is %q; write it as %q, in capitals", id, lead.Intent,
			strings.ToUpper(strings.TrimSpace(lead.Intent)))
	default:
		report("phase %q lead intent is %q; it is one of %s", id, lead.Intent, intents)
	}
}

// knownToolNames is everything a phase may legitimately allow: the flow's own
// declarative tools plus the built-ins every flow gets.
func (s *Spec) knownToolNames() []string {
	names := make([]string, 0, len(s.Tools)+len(BuiltinToolNames))
	for name := range s.Tools {
		names = append(names, name)
	}
	return append(names, BuiltinToolNames...)
}

func (s *Spec) validateTransitions(where string, rules []Transition, problems *[]string) {
	for i, rule := range rules {
		if rule.Target == "" {
			*problems = append(*problems,
				fmt.Sprintf("%s transition %d names no target", where, i))
		} else if _, ok := s.Nodes[rule.Target]; !ok {
			*problems = append(*problems,
				fmt.Sprintf("%s transition %d targets %q, which is not a phase in this flow",
					where, i, rule.Target))
		}
		if rule.On != "" && rule.On != EventTypeToolResult && rule.On != EventTypeNoInput {
			*problems = append(*problems,
				fmt.Sprintf("%s transition %d fires on unknown event %q", where, i, rule.On))
		}
		// A silence carries no tool, so such a rule could never fire: it is a
		// rule that says something about silence and does nothing about it.
		if rule.On == EventTypeNoInput && rule.Tool != "" {
			*problems = append(*problems,
				fmt.Sprintf("%s transition %d fires on NO_INPUT but names tool %q, which a silence never carries",
					where, i, rule.Tool))
		}
		if err := validateCondition(rule.Condition); err != nil {
			*problems = append(*problems,
				fmt.Sprintf("%s transition %d: %v", where, i, err))
		}
	}
}

// validateCondition checks the operator set at load time, so a mistyped
// operator is a startup error rather than a rule that silently never fires.
func validateCondition(condition *Condition) error {
	if condition == nil {
		return nil
	}
	if len(condition.All) > 0 || len(condition.Any) > 0 {
		for _, sub := range append(slices.Clone(condition.All), condition.Any...) {
			if err := validateCondition(&sub); err != nil {
				return err
			}
		}
		return nil
	}
	if !knownOperators[condition.Op] {
		return fmt.Errorf("unknown operator %q", condition.Op)
	}
	if condition.Slot == "" {
		return fmt.Errorf("condition with operator %s names no slot", condition.Op)
	}
	return nil
}

func (s *Spec) validateSlotTool(name string, tool Tool, owners map[string]string, report func(string, ...any)) {
	if tool.HTTP != nil {
		report("tool %q is a slot tool and must not declare http: it records a value and calls nothing", name)
	}
	if len(tool.Parameters) > 0 {
		report("tool %q is a slot tool and must not declare parameters: its one argument is %q", name, slotToolValueArg)
	}
	switch {
	case tool.Slot == "":
		report("slot tool %q names no slot", name)
	case !slotNamePattern.MatchString(tool.Slot):
		report("slot tool %q writes slot %q, which is not a single name of letters, digits and underscores", name, tool.Slot)
	case slices.Contains(reservedSlotNames, tool.Slot):
		report("slot tool %q writes slot %q, which the engine owns", name, tool.Slot)
	default:
		if other, taken := owners[tool.Slot]; taken {
			report("slot tools %q and %q both write slot %q", other, name, tool.Slot)
		}
		owners[tool.Slot] = name
	}
	seen := map[string]bool{}
	for _, v := range tool.Enum {
		if strings.TrimSpace(v) == "" || strings.TrimSpace(v) != v || len([]rune(v)) > MaxSlotValueLen {
			report("slot tool %q has enum value %q; it must be non-empty, trimmed and at most %d characters", name, v, MaxSlotValueLen)
		}
		if seen[v] {
			report("slot tool %q lists enum value %q twice", name, v)
		}
		seen[v] = true
	}
}

// validateOnStart checks global.onStart: an HTTP tool of the flow whose request
// needs nothing a starting call does not have. No model passes it arguments,
// and a slot something writes later would be sent empty.
func (s *Spec) validateOnStart(report func(string, ...any)) {
	name := s.Global.OnStart
	if name == "" {
		return
	}
	tool, ok := s.Tools[name]
	switch {
	case slices.Contains(BuiltinToolNames, name):
		report("global.onStart names the built-in tool %q; it must name an http tool of this flow", name)
		return
	case !ok:
		report("global.onStart names unknown tool %q", name)
		return
	case tool.Kind == ToolKindSlot:
		report("global.onStart names the slot tool %q; it must name an http tool of this flow", name)
		return
	case tool.HTTP == nil:
		return // reported with the tool
	}

	check := func(where string, value any) {
		for _, ref := range templateRefs(value) {
			switch source, field := ref[1], ref[2]; {
			case source == "args":
				report("global.onStart: tool %q %s references {args.%s}, but no model passes arguments at the start of the call", name, where, field)
			case !isStartSlot(field):
				report("global.onStart: tool %q %s references {slots.%s}, which nothing has written at the start of the call", name, where, field)
			}
		}
	}
	parts, _ := tool.HTTP.urlParts()
	check("path", parts.path)
	for _, param := range sortedKeys(parts.query) {
		check(fmt.Sprintf("query parameter %q", param), parts.query[param])
	}
	check("body", tool.HTTP.Body)

	for _, rule := range slices.Concat(s.Nodes[s.InitialNode].Transitions, s.Global.Transitions) {
		target, ok := s.Nodes[rule.Target]
		if !ok || !rule.matches(EventTypeToolResult, name) {
			continue
		}
		// The offer is heard in the opening line, which is the announce of the
		// phase the lookup leaves the call in.
		if s.Global.IsOfferInOpening && !target.IsTerminal && target.Announce.IsEmpty() {
			report("global.isOfferInOpening is set but global.onStart can move the call to phase %q, which has no announce: there is no opening line for the caller to hear the offer in", rule.Target)
		}
		// A declared lead is recorded on entry, and nobody has spoken yet.
		if target.Lead != nil && IsInterestIntent(target.Lead.Intent) {
			report("global.onStart can move the call to phase %q, which declares a %s lead: it would be recorded before the caller has said a word", rule.Target, target.Lead.Intent)
		}
	}
}

// templateRefs lists every {args.x} and {slots.y} in a request template, each
// as templateReference's submatches, map keys in order.
func templateRefs(value any) [][]string {
	var refs [][]string
	switch x := value.(type) {
	case string:
		refs = templateReference.FindAllStringSubmatch(x, -1)
	case map[string]any:
		for _, key := range sortedKeys(x) {
			refs = append(refs, templateRefs(x[key])...)
		}
	case []any:
		for _, item := range x {
			refs = append(refs, templateRefs(item)...)
		}
	}
	return refs
}

func checkTemplate(d declaredSlots, where string, text Text, report func(string, ...any)) {
	for _, lang := range []string{text.EN, text.ZH} {
		for _, name := range slotRefs(lang) {
			if !d.has(name) {
				report("%s references {slots.%s}, %s", where, name, d.unwrittenReason(name))
			}
		}
	}
}

func checkBody(d declaredSlots, where string, body map[string]any, report func(string, ...any)) {
	for _, ref := range templateRefs(body) {
		if ref[1] == "slots" && !d.has(ref[2]) {
			report("%s body references {slots.%s}, %s", where, ref[2], d.unwrittenReason(ref[2]))
		}
	}
}

func checkConditions(d declaredSlots, where string, rules []Transition, report func(string, ...any)) {
	for i, rule := range rules {
		for _, slot := range conditionSlots(rule.Condition) {
			if !d.has(slot) {
				report("%s transition %d tests slot %q, %s", where, i, slot, d.unwrittenReason(slot))
			}
		}
	}
}

func conditionSlots(c *Condition) []string {
	if c == nil {
		return nil
	}
	if len(c.All) > 0 || len(c.Any) > 0 {
		var slots []string
		for _, sub := range append(slices.Clone(c.All), c.Any...) {
			slots = append(slots, conditionSlots(&sub)...)
		}
		return slots
	}
	if c.Slot == "" {
		return nil
	}
	return []string{c.Slot}
}

func slotRefs(template string) []string {
	var names []string
	for _, m := range slotReference.FindAllStringSubmatch(template, -1) {
		names = append(names, m[1])
	}
	return names
}

// validateCollects checks every tool's collect rule. Only an http tool may
// have one (a slot tool is reported where it is validated), its slot must not
// be a name something else writes, and what it reads must exist.
func (s *Spec) validateCollects(d declaredSlots, report func(string, ...any)) {
	names := make([]string, 0, len(s.Tools))
	for name, tool := range s.Tools {
		if tool.Collect != nil && tool.Kind != ToolKindSlot {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		rule := s.Tools[name].Collect
		switch {
		case rule.Slot == "":
			report("tool %q collect names no slot", name)
		case !collectSlotPattern.MatchString(rule.Slot):
			report("tool %q collects into slot %q, which is not a name of letters, digits and underscores, with dots between segments", name, rule.Slot)
		default:
			for _, written := range []string{rule.Slot, rule.Slot + collectCountSuffix} {
				if reason := s.collectCollision(d, name, written); reason != "" {
					report("tool %q collects into slot %q, but %q is %s", name, rule.Slot, written, reason)
				}
			}
		}
		if strings.TrimSpace(rule.Value) == "" {
			report("tool %q collect has no value", name)
		}
		args := toolArgNames(s.Tools[name])
		for _, m := range templateReference.FindAllStringSubmatch(rule.Value, -1) {
			switch {
			case m[1] == "args" && !slices.Contains(args, m[2]):
				report("tool %q collect value references {args.%s}, which is not a declared parameter of the tool", name, m[2])
			case m[1] == "slots" && !d.has(m[2]):
				report("tool %q collect value references {slots.%s}, %s", name, m[2], d.unwrittenReason(m[2]))
			}
		}
		if err := validateCondition(rule.When); err != nil {
			report("tool %q collect when: %v", name, err)
		}
		for _, slot := range conditionSlots(rule.When) {
			if !d.has(slot) {
				report("tool %q collect when tests slot %q, %s", name, slot, d.unwrittenReason(slot))
			}
		}
	}
}

// collectCollision says what already owns a slot name a collect list would
// write, or returns an empty string when the name is free.
func (s *Spec) collectCollision(d declaredSlots, owner, written string) string {
	if slices.Contains(engineSlots, written) {
		return "written by the engine"
	}
	for _, root := range []string{"result", "userData", "noInput"} {
		if written == root || strings.HasPrefix(written, root+".") {
			return "in the namespace of " + root + ", which the engine owns"
		}
	}
	if id, ok := strings.CutSuffix(written, ".visits"); ok {
		if _, isNode := s.Nodes[id]; isNode {
			return "the visit counter of phase " + id
		}
	}
	for _, toolName := range d.toolNames() {
		rest, ok := strings.CutPrefix(written, toolName+".")
		if !ok {
			continue
		}
		if rest == "calls" || rest == "ok" || strings.HasPrefix(rest, "args.") {
			return "written by the engine for tool " + toolName
		}
		if tool, isFlowTool := s.Tools[toolName]; isFlowTool {
			if tool.HTTP != nil {
				if _, mapped := tool.HTTP.Result[rest]; mapped {
					return "a result field of tool " + toolName
				}
			}
		} else if d.resultKeys[rest] {
			return "a result field of built-in tool " + toolName
		}
	}
	for name, tool := range s.Tools {
		if tool.Kind == ToolKindSlot && tool.Slot == written {
			return "the slot of slot tool " + name
		}
		if c := tool.Collect; c != nil && name != owner {
			if c.Slot == written || c.Slot+collectCountSuffix == written {
				return "also written by the collect of tool " + name
			}
		}
	}
	return ""
}
