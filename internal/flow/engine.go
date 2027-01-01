// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"cmp"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Engine tracks one call's progress through a flow.
//
// The division of labour is the whole point: the model owns the conversation —
// what to say, how to say it, when to ask again — and the engine owns the
// phase. It never writes dialogue. It decides which tools are available now,
// what the model should be trying to accomplish, and when that has changed.
//
// One call, one engine, driven from that call's own goroutine.
type Engine struct {
	spec *Spec
	lang string
	log  *slog.Logger

	current Node
	// openingNode is the phase the lookup at the start left the call in
	// (Runtime.RunOnStart), whose announce opens the call. Empty is the initial
	// phase.
	openingNode string
	slots       map[string]any
	// collected holds the values of each collect list, in the order they were
	// first collected, keyed by the list's slot. The slot map holds their
	// rendered form (see collect).
	collected map[string][]string
	turns     int
	// turnsWithoutTool counts tool-less replies to the caller in the current
	// phase (see OnBotTurnDone), mirrored into the slot of the same name so a
	// condition can test it the way it tests turns.
	turnsWithoutTool int
	// isCallerAwaitingReply records a caller utterance with words in it since
	// the last bot turn the wall accounted for: the next completed turn is a
	// reply to the caller.
	isCallerAwaitingReply bool
	// isToolReplyNext records that the last completed turn made a tool call,
	// so the next one answers the tool's result rather than the caller.
	isToolReplyNext bool

	// isInToolBatch is set between BeginToolBatch and EndToolBatch: the tool
	// calls of one model response are being answered. batchNode is the phase
	// that response was made in, and batchMovedTo the last phase one of its
	// tools moved the call to, or empty.
	isInToolBatch bool
	batchNode     Node
	batchMovedTo  string

	// closedFrom is the phase whose rules the call had when it moved into the
	// terminal phase it is in: the one the tool was judged in (toolPhase) for a
	// move a tool's result made, else the one the call was in. A batch can still
	// be open when a silence or the time limit closes the call.
	closedFrom Node

	// onEnter, when set, is called each time the call enters a phase, once
	// the phase is current: it is how the runtime records the lead a phase
	// declares (Runtime.recordDeclaredLead). NewEngine enters the initial
	// phase before anybody can set it.
	onEnter func()
}

// NewEngine starts a call at the flow's initial phase. baseSlots seeds
// call metadata such as the caller's number.
func NewEngine(spec *Spec, lang string, baseSlots map[string]any, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	e := &Engine{
		spec:  spec,
		lang:  Lang(lang),
		log:   log.With("flowId", spec.ID),
		slots: map[string]any{},
	}
	maps.Copy(e.slots, baseSlots)
	e.slots["lang"] = e.lang
	// The service-facing form of lang (SCREAMING, as the naming spec asks of
	// enum values). Reserved: only the engine writes it, so a model can never
	// choose the language a template sends.
	e.slots["language"] = strings.ToUpper(e.lang)
	e.collected = map[string][]string{}
	for _, tool := range spec.Tools {
		if tool.Collect != nil {
			e.slots[tool.Collect.Slot] = ""
			e.slots[tool.Collect.Slot+collectCountSuffix] = 0
		}
	}
	e.enter(spec.InitialNode)
	return e
}

func (e *Engine) Spec() *Spec { return e.spec }

func (e *Engine) Lang() string { return e.lang }

func (e *Engine) NodeID() string { return e.current.id }

// IsInOpeningPhase reports whether the call is still in the phase whose line
// opened it.
func (e *Engine) IsInOpeningPhase() bool {
	return e.current.id == cmp.Or(e.openingNode, e.spec.InitialNode)
}

func (e *Engine) IsTerminal() bool { return e.current.IsTerminal }

// IsCallerNext reports whether the current phase declares that the caller
// speaks next (Node.IsCallerNext).
func (e *Engine) IsCallerNext() bool { return e.current.IsCallerNext }

// OnToolReplyNotComing records that the tool results of the turn last passed
// to OnBotTurnDone were sent without asking for a turn (Node.IsCallerNext), so
// the next turn to finish is the caller's reply, not the answer to a result:
// it counts towards maxTurnsWithoutTool like any other reply.
func (e *Engine) OnToolReplyNotComing() { e.isToolReplyNext = false }

// Slots exposes what has been collected, for templates and diagnostics.
func (e *Engine) Slots() map[string]any {
	return maps.Clone(e.slots)
}

func (e *Engine) Slot(name string) (any, bool) {
	value, ok := e.slots[name]
	return value, ok
}

// IsToolAllowed reports whether a tool may be used in the current phase, or,
// inside a tool batch, in the phase the batch's response was made in.
//
// The allowlist is what keeps a model from running ahead of itself — offering
// to book an appointment before it has identified the caller. Tools the flow
// marks as always available are exempt, because a caller asking for a person
// should never be told the current phase does not permit it.
func (e *Engine) IsToolAllowed(name string) bool {
	if slices.Contains(e.spec.Global.AlwaysAllowedTools, name) {
		return true
	}
	tools := e.toolPhase().Tools
	return slices.Contains(tools, "*") || slices.Contains(tools, name)
}

// AllowedTools lists what IsToolAllowed permits, for diagnostics.
func (e *Engine) AllowedTools() []string {
	return append(slices.Clone(e.spec.Global.AlwaysAllowedTools), e.toolPhase().Tools...)
}

// BeginToolBatch starts the tool calls of one model response. A model can ask
// for several tools at once, and it asked for all of them in the phase it was
// in when it made the response. Until EndToolBatch each of them is judged in
// that phase: allowed by its allowlist, and moved on by its rules. Otherwise
// the first tool's move would get the second refused as out of phase, though
// the model asked for both together.
//
// Moves still take effect one tool at a time, and the last one wins: a later
// tool's move replaces an earlier one's, which is logged. A terminal phase is
// the exception, as it is everywhere else: once a tool has ended the call, no
// later tool in the batch moves it. Calling it inside a batch does nothing.
func (e *Engine) BeginToolBatch() {
	if e.isInToolBatch {
		return
	}
	e.isInToolBatch = true
	e.batchNode = e.current
	e.batchMovedTo = ""
}

func (e *Engine) EndToolBatch() {
	e.isInToolBatch = false
	e.batchNode = Node{}
	e.batchMovedTo = ""
}

// toolPhase is the phase a tool call is judged in: the batch's, inside one,
// else the current one.
func (e *Engine) toolPhase() Node {
	if e.isInToolBatch {
		return e.batchNode
	}
	return e.current
}

// isFlowHangupAllowed reports whether the phase a tool call is judged in
// (toolPhase, as the allowlist is) lets the flow order a hangup
// (Node.IsFlowHangupAllowed), and names that phase.
func (e *Engine) isFlowHangupAllowed() (isAllowed bool, phase string) {
	node := e.toolPhase()
	return node.IsFlowHangupAllowed, node.id
}

// CanMoveOnTool reports whether a result of the tool could move the call to
// another phase: some rule of the phase the tool is judged in, or a flow-wide
// one, fires on that tool's result and leads somewhere else. It looks at the
// rules alone, not at their conditions, which depend on the result that does
// not exist yet, so it is an upper bound: true means "might", false means "never
// from here". It reads and changes nothing.
func (e *Engine) CanMoveOnTool(tool string) bool {
	if e.current.IsTerminal {
		return false
	}
	from := e.toolPhase()
	rules := append(slices.Clone(from.Transitions), e.spec.Global.Transitions...)
	for _, rule := range rules {
		if !rule.matches(EventTypeToolResult, tool) {
			continue
		}
		if rule.Target != from.id && rule.Target != e.current.id {
			return true
		}
	}
	return false
}

// CanMoveIntoInterest reports whether a result of the tool could move the call
// into a phase that declares a HIGH or MEDIUM lead (Node.Lead,
// IsInterestIntent): CanMoveOnTool narrowed to the rules whose target declares
// one. Like CanMoveOnTool it reads the rules alone, not their conditions, so it
// is an upper bound, and it reads and changes nothing. A tool whose moves lead
// only to phases with no lead, or with LOW, NONE or DO_NOT_CALL, is false: the
// guard that asks (#612) is for a move that says the customer agreed.
func (e *Engine) CanMoveIntoInterest(tool string) bool {
	if e.current.IsTerminal {
		return false
	}
	from := e.toolPhase()
	rules := append(slices.Clone(from.Transitions), e.spec.Global.Transitions...)
	for _, rule := range rules {
		if !rule.matches(EventTypeToolResult, tool) || rule.Target == from.id || rule.Target == e.current.id {
			continue
		}
		if e.isInterestPhase(rule.Target) {
			return true
		}
	}
	return false
}

// wouldMoveIntoInterest predicts, for a tool whose result is known before it
// runs (a slot tool), whether the call would move into a phase that declares a
// HIGH or MEDIUM lead: RecordSlot (when slot is not empty) and OnToolResult are
// run on a copy of the engine, conditions and all, and the phase the copy
// enters is looked at. Nothing of this engine changes, no phase is entered for
// real (no lead is recorded) and nothing is logged. One classification tool
// whose "agree" leads into a HIGH phase and whose "decline" into a NONE one is
// then judged by the move this call makes, not by the rules it has.
func (e *Engine) wouldMoveIntoInterest(tool string, args, result map[string]any, slot, value string) bool {
	scratch := e.scratch()
	if slot != "" {
		scratch.RecordSlot(slot, value)
	}
	moved := scratch.OnToolResult(tool, args, result)
	return moved != "" && e.isInterestPhase(moved)
}

// scratch is a copy of the engine to try a move on: it enters no phase for real
// (no lead is recorded), logs nothing and leaves this engine as it is.
func (e *Engine) scratch() *Engine {
	scratch := *e
	scratch.slots = maps.Clone(e.slots)
	scratch.collected = make(map[string][]string, len(e.collected))
	for name, values := range e.collected {
		scratch.collected[name] = slices.Clone(values)
	}
	scratch.onEnter = nil
	scratch.log = slog.New(slog.DiscardHandler)
	return &scratch
}

// doNotCallWhileClosing is the lead of a do-not-call request made with a slot
// tool once the call is in a terminal phase, which no rule leaves (#1234): the
// value is tried on a copy of the engine against the rules of the phase the
// call closed from, then the flow-wide ones, and when they lead into a phase
// that declares DO_NOT_CALL, that phase's lead is returned as entering it now
// would record it. The turn limit (guardRunawayLoop) is no rule and has no say
// here: it may be what closed the call. ok is false for any other value, and
// while the call is not closing. It changes nothing.
func (e *Engine) doNotCallWhileClosing(tool string, args map[string]any, slot, value string) (lead LeadRequest, isCut, ok bool) {
	if !e.current.IsTerminal {
		return LeadRequest{}, false, false
	}
	scratch := e.scratch()
	scratch.EndToolBatch()
	scratch.current = e.closedFrom
	scratch.RecordSlot(slot, value)
	scratch.recordToolResult(tool, args, map[string]any{"ok": boolAsFlag(true)})
	if scratch.fire(EventTypeToolResult, tool) == "" {
		return LeadRequest{}, false, false
	}
	lead, isCut, ok = scratch.declaredLead()
	return lead, isCut, ok && lead.Intent == LeadDoNotCall
}

// isToolOfClosedPhase reports whether the phase the call closed from lists the
// tool.
func (e *Engine) isToolOfClosedPhase(name string) bool {
	return slices.Contains(e.closedFrom.Tools, "*") || slices.Contains(e.closedFrom.Tools, name)
}

func (e *Engine) isInterestPhase(id string) bool {
	node, ok := e.spec.Node(id)
	return ok && node.Lead != nil && IsInterestIntent(node.Lead.Intent)
}

// Instruction is what the model should be doing now, with collected values
// substituted in.
func (e *Engine) Instruction() string {
	return e.render(e.current.Instruction.For(e.lang))
}

// ToolWaitLine is the line said while a slow HTTP tool runs: the flow's
// global.toolWaitLine in the call's language, or that language's default, with
// collected slots rendered in.
func (e *Engine) ToolWaitLine() string {
	line := e.spec.Global.ToolWaitLine.ZH
	fallback := DefaultToolWaitLine.ZH
	if e.lang != LangZH {
		line, fallback = e.spec.Global.ToolWaitLine.EN, DefaultToolWaitLine.EN
	}
	return e.render(cmp.Or(line, fallback))
}

// Announce is the line this phase speaks on being entered, with collected
// values substituted in, trimmed of surrounding white space. Empty means the
// phase has nothing of its own to say: in a phase the call goes on from, the
// model does the talking; in a terminal one nobody does (IsSilentTerminal). It
// is the one test of whether a phase has a line: a line that renders to white
// space alone ("{slots.a} {slots.b}" with neither slot set) is none, wherever
// the question is asked (the opening, the closing line in a tool result, the
// mute of #441, a closing line owed, doubao's SpeakText, the flow simulator).
func (e *Engine) Announce() string {
	return strings.TrimSpace(e.render(e.current.Announce.For(e.lang)))
}

// IsSilentTerminal reports whether the call is in a terminal phase with no line
// of its own, as rendered for the call's language (Announce): a terminal phase
// says its announce and nothing else, so here the call ends with no other
// word, on every engine (#739). No model turn is asked for after the move, and
// the ending runs once the audio already queued has played.
func (e *Engine) IsSilentTerminal() bool {
	return e.current.IsTerminal && e.Announce() == ""
}

// declaredLead is the lead the current phase declares (Node.Lead), as it is
// recorded: its notes rendered from the slots as they are now, in the call's
// language, trimmed and cut to MaxLeadNotesRunes (isCut says they were). ok is
// false when the phase declares none.
func (e *Engine) declaredLead() (lead LeadRequest, isCut, ok bool) {
	declared := e.current.Lead
	if declared == nil {
		return LeadRequest{}, false, false
	}
	notes, isCut := leadNotes(e.render(declared.Notes.For(e.lang)))
	return LeadRequest{Intent: declared.Intent, Notes: notes}, isCut, true
}

// OnToolResult records a tool having run and moves the conversation on if a
// rule says to. It returns the new phase, or an empty string for staying put.
//
// Staying put is the common case and is deliberate: when nothing matches, the
// model is left in the same phase with the same instruction, which reads to the
// caller as being asked again rather than as an error.
func (e *Engine) OnToolResult(tool string, args, result map[string]any) string {
	judgedIn := e.toolPhase()
	e.recordToolResult(tool, args, result)

	node := e.guardRunawayLoop()
	if node == "" {
		node = e.fire(EventTypeToolResult, tool)
	}
	if node != "" && e.current.IsTerminal {
		e.closedFrom = judgedIn
	}
	if node != "" && e.isInToolBatch {
		if e.batchMovedTo != "" {
			e.log.Info("a later tool of the same response moved the call again; the earlier move is superseded",
				"tool", tool, "superseded", e.batchMovedTo, "node", node)
		}
		e.batchMovedTo = node
	}
	return node
}

// recordToolResult is the part of OnToolResult that comes before the rules:
// the counts and the slots they read.
func (e *Engine) recordToolResult(tool string, args, result map[string]any) {
	e.turns++
	e.slots["turns"] = e.turns
	e.slots["lastTool"] = tool
	// A tool just ran, so the conversation is making progress by the engine's
	// own measure: the wall counts replies since this moment, a run of silence
	// is over, and whatever the caller said before the tool call has had its
	// answer (see OnBotTurnDone).
	e.resetTurnsWithoutTool()
	e.isCallerAwaitingReply = false
	e.slots["noInput.count"] = 0

	// The transient view is replaced wholesale so a condition on result.x
	// cannot match a value left over from an earlier tool.
	for key := range e.slots {
		if strings.HasPrefix(key, "result.") {
			delete(e.slots, key)
		}
	}
	for key, value := range result {
		e.slots["result."+key] = value
		e.slots[tool+"."+key] = value
	}
	e.slots[tool+".calls"] = e.countOf(tool+".calls") + 1
	e.recordArgs(tool, args)
	e.collect(tool, args, result)
}

// defaultNoInputLimit is how many consecutive silences the engine tolerates
// before supplying its own NO_INPUT rule (see defaultNoInput), when the flow
// declared none of its own for the phase the caller went quiet in. Chosen to
// match the one flow that already had a rule of its own (novanet_support's
// welcome phase, "noInput.count GTE 3"), so a flow adopting ClosingTarget
// gets the behaviour that flow's author already judged reasonable.
const defaultNoInputLimit = 3

// OnNoInput records the caller having said nothing and moves on if a rule
// says to.
//
// noInput.count is consecutive silences, not a lifetime total: any sign of
// the caller making progress resets it — words (OnCallerSpoke), a keypress
// (OnCallerKeyed) or a tool the conversation led to (OnToolResult) — so a bot
// that goes quiet once early in a long call is not one dead-air event away
// from being cut off near the end of it.
func (e *Engine) OnNoInput() string {
	e.slots["noInput.count"] = e.countOf("noInput.count") + 1
	if node := e.fire(EventTypeNoInput, ""); node != "" {
		return node
	}
	return e.defaultNoInput()
}

// defaultNoInput supplies "count >= defaultNoInputLimit -> closingTarget" when
// no rule the author wrote could ever fire on NO_INPUT from the phase the
// caller went silent in — neither the phase's own rules nor the flow-wide ones
// — and the flow named a closing target to send the call to.
//
// This is deliberately narrow: an author who wrote a rule that can fire on
// silence here, however it is conditioned, has said something about silence,
// and the engine respects that rule set exactly as written rather than
// layering a second one behind it. Without a closing target there is nowhere
// to send the call, so re-prompting forever is what the flow gets until it
// names one.
func (e *Engine) defaultNoInput() string {
	if e.current.IsTerminal || e.spec.Global.ClosingTarget == "" || e.hasDeclaredNoInputRule() {
		return ""
	}
	if e.countOf("noInput.count") < defaultNoInputLimit {
		return ""
	}
	e.log.Warn("phase declares no NO_INPUT rule; closing the call after repeated silence",
		"node", e.current.id, "count", e.countOf("noInput.count"), "target", e.spec.Global.ClosingTarget)
	return e.enter(e.spec.Global.ClosingTarget)
}

// hasDeclaredNoInputRule reports whether the author wrote any transition that
// fire() would consider for a NO_INPUT event in the current phase — its own
// rules or the flow-wide ones, matched exactly the way fire() matches them, so
// a rule with no `on` (every event) counts and one naming a tool (which a
// silence never carries) does not. It answers "can an authored rule fire on
// silence here", not "does one currently match": a GTE condition that has not
// yet been met still counts, so the default never races ahead of a rule that
// simply has not tripped yet.
func (e *Engine) hasDeclaredNoInputRule() bool {
	for _, rules := range [][]Transition{e.current.Transitions, e.spec.Global.Transitions} {
		for _, rule := range rules {
			if rule.matches(EventTypeNoInput, "") {
				return true
			}
		}
	}
	return false
}

// OnCallerSpoke records one finished caller utterance, by its transcript.
//
// An empty transcript — line noise, echo, a breath the detector took for
// speech — is nothing: it neither ends a run of silence nor gives the bot's
// next turn a caller to answer. Words do both. noInput.count resets (see
// OnNoInput), and the next completed bot turn is marked as a reply to the
// caller, which is what the turns-without-a-tool wall counts (OnBotTurnDone).
func (e *Engine) OnCallerSpoke(transcript string) {
	if strings.TrimSpace(transcript) == "" {
		return
	}
	e.slots["noInput.count"] = 0
	e.isCallerAwaitingReply = true
}

// OnCallerKeyed records a keypress. It ends a run of silence exactly as words
// do. It is not counted as a turn against the wall, which counts replies to
// something the caller said.
func (e *Engine) OnCallerKeyed() {
	e.slots["noInput.count"] = 0
}

// OnBotTurnDone accounts for one bot turn the model has finished producing,
// and reports whether the call now stands past the flow's
// maxTurnsWithoutTool wall (see IsPastTurnsWithoutToolWall).
//
// isToolCall says the turn made a tool call; isInterrupted that it was cut
// short. What counts is one tool-less reply to the caller: a turn that ran to
// completion, made no tool call, and followed a caller utterance with words in
// it since the last turn that was counted. Everything else counts nothing:
//
//   - the opening turn, a dead-air re-prompt and a phase's own line have no
//     caller utterance behind them;
//   - a turn that made a tool call resets the count, because the conversation
//     is making progress by the engine's own measure;
//   - the turn after a tool-call turn answers the tool's result, not the
//     caller. Skipping it is also what keeps a transcript that arrives after
//     the turn it prompted (the Realtime clients deliver the caller's
//     transcript independently of the reply) from being charged to the
//     result's turn. When the result was sent without asking for a turn
//     (Node.IsCallerNext), there is no such turn and OnToolReplyNotComing
//     takes the skip back;
//   - a turn cut short never finished replying to anybody;
//   - a reply in a phase that is collecting a number (Node.IsCollectingNumber)
//     answers one piece of it: the number is on its way, and the wall would
//     close the call on a caller who is spelling it (#220).
//
// A transcript that arrives late is therefore charged to the next reply, or
// dropped when a tool intervenes, never counted twice: the wall can only be
// late by a turn, never early.
func (e *Engine) OnBotTurnDone(isToolCall, isInterrupted bool) bool {
	switch {
	case isToolCall:
		e.resetTurnsWithoutTool()
		e.isCallerAwaitingReply = false
		e.isToolReplyNext = true
	case isInterrupted:
		// The reply to the tool, if that is what this was, is abandoned; what
		// the caller says next gets a reply that counts.
		e.isToolReplyNext = false
	case e.isToolReplyNext:
		e.isToolReplyNext = false
		e.isCallerAwaitingReply = false
	case e.isCallerAwaitingReply:
		e.isCallerAwaitingReply = false
		if !e.current.IsTerminal && !e.current.IsCollectingNumber && e.spec.Global.MaxTurnsWithoutTool > 0 {
			e.turnsWithoutTool++
			e.slots["turnsWithoutTool"] = e.turnsWithoutTool
		}
	}
	return e.IsPastTurnsWithoutToolWall()
}

// IsPastTurnsWithoutToolWall reports whether the tool-less replies in this
// phase now EXCEED the flow's maxTurnsWithoutTool — the same "more than the
// limit" the sibling maxTurns guard uses — with a closing target to go to and
// a phase the call can still leave.
func (e *Engine) IsPastTurnsWithoutToolWall() bool {
	limit := e.spec.Global.MaxTurnsWithoutTool
	return limit > 0 && e.turnsWithoutTool > limit &&
		e.spec.Global.ClosingTarget != "" && !e.current.IsTerminal
}

// CloseAtTurnsWithoutToolWall moves the call to the flow's closing target if
// it still stands past the wall, returning the new phase, or an empty string
// when nothing is to be done — a tool or a phase change since has reset the
// count, or the call has already reached a terminal phase.
//
// It is separate from OnBotTurnDone because the move must not be made when the
// wall is crossed: that turn's reply is still playing, and the goodbye asked
// for on top of it would either be refused or cut the reply off. The caller
// of the engine makes the move once the caller has heard that reply.
func (e *Engine) CloseAtTurnsWithoutToolWall() string {
	if !e.IsPastTurnsWithoutToolWall() {
		return ""
	}
	e.log.Warn("flow exceeded its turns-without-a-tool wall; closing the call",
		"node", e.current.id, "turns", e.turnsWithoutTool,
		"maxTurnsWithoutTool", e.spec.Global.MaxTurnsWithoutTool,
		"target", e.spec.Global.ClosingTarget)
	return e.enter(e.spec.Global.ClosingTarget)
}

// CloseAtSessionLimit moves the call to the flow's closing target because it
// has run out of time (Global.EffectiveMaxDuration), returning the new phase,
// or an empty string when there is nowhere to go — the flow has no closing
// target, or the call is already in a terminal phase. The limit in effect
// depends on the deployment's cap, which the engine does not know; the
// orchestrator that keeps the clock logs it when the call starts.
func (e *Engine) CloseAtSessionLimit() string {
	target := e.spec.Global.ClosingTarget
	if target == "" || e.current.IsTerminal {
		return ""
	}
	e.log.Warn("flow reached its time limit; closing the call",
		"node", e.current.id, "target", target)
	return e.enter(target)
}

// CloseAtAssistantAnswered moves the call to the flow's closing target because
// the application recognised a phone's call assistant playing the customer
// (#743): what answered is no person, and the call ends. It returns the new
// phase, or an empty string when there is nowhere to go: the flow has no
// closing target, or the call is already in a terminal phase. The rule that
// recognised it is the application's, which logs it.
func (e *Engine) CloseAtAssistantAnswered() string {
	target := e.spec.Global.ClosingTarget
	if target == "" || e.current.IsTerminal {
		return ""
	}
	e.log.Warn("a call assistant playing the customer answered; closing the call",
		"node", e.current.id, "target", target)
	return e.enter(target)
}

// CloseAtUnhungFarewell moves the call to the flow's closing target because the
// bot said goodbye in words, made no tool call, and the caller has gone quiet
// (#147). It returns the new phase, or an empty string when there is nowhere to
// go: no closing target, or the call is already in a terminal phase.
func (e *Engine) CloseAtUnhungFarewell() string {
	target := e.spec.Global.ClosingTarget
	if target == "" || e.current.IsTerminal {
		return ""
	}
	e.log.Warn("the bot said goodbye without a tool call; closing the call",
		"node", e.current.id, "target", target)
	return e.enter(target)
}

// CloseAtAcknowledgementLoop moves the call to the flow's closing target
// because the caller answered a run of turns with acknowledgements only and no
// tool call succeeded or moved the call (#635). It returns the new phase, or an
// empty string when there is nowhere to go: no closing target, or the call is
// already in a terminal phase.
func (e *Engine) CloseAtAcknowledgementLoop(count int) string {
	target := e.spec.Global.ClosingTarget
	if target == "" || e.current.IsTerminal {
		return ""
	}
	e.log.Warn("caller answered a run of turns with acknowledgements only and no tool call succeeded; closing the call",
		"node", e.current.id, "turns", count, "target", target)
	return e.enter(target)
}

// ReturnTo puts the call back in a phase it moved out of, because the move
// never happened on the line: a transfer to a person that the switch never
// ran leaves the call in the terminal phase the transfer led to ("you are
// being put through"), where no rule fires and no guard of a live
// conversation runs, while the caller is in fact still talking to the bot.
//
// It is not entering the phase. No visit is counted and no announce is due:
// the caller has been in this phase before and heard its line. What the move
// changed is put back: the phase and its "node" slot. What measures the
// conversation since its last progress starts over, as on any phase change:
// the turns-without-a-tool count, the run of silence (the silence the caller
// sat through while the platform waited on the switch was not theirs), and
// whether the next turn answers the caller or a tool. Collected slots, tool
// results and the maxTurns count stay: they happened.
//
// It reports false and changes nothing for a phase the flow does not have, or
// a terminal one, which would leave the call where it is.
func (e *Engine) ReturnTo(nodeID string) bool {
	node, ok := e.spec.Node(nodeID)
	if !ok || node.IsTerminal {
		e.log.Error("cannot return to the phase", "node", nodeID, "from", e.current.id,
			"isKnown", ok)
		return false
	}
	from := e.current.id
	e.current = node
	e.slots["node"] = nodeID
	e.resetTurnsWithoutTool()
	e.slots["noInput.count"] = 0
	e.isCallerAwaitingReply = false
	e.isToolReplyNext = false
	e.log.Info("flow returned to phase", "node", nodeID, "from", from)
	return true
}

func (e *Engine) resetTurnsWithoutTool() {
	e.turnsWithoutTool = 0
	e.slots["turnsWithoutTool"] = 0
}

// guardRunawayLoop sends a call that has made too many tool calls to the
// fallback phase. A model that loops would otherwise keep a caller on the line
// indefinitely, being asked the same question.
func (e *Engine) guardRunawayLoop() string {
	target := e.spec.Global.FallbackTarget
	switch {
	case e.spec.Global.MaxTurns <= 0, e.turns <= e.spec.Global.MaxTurns,
		target == "", target == e.current.id, e.current.IsTerminal:
		return ""
	}

	e.log.Warn("flow exceeded its turn limit, falling back",
		"turns", e.turns, "maxTurns", e.spec.Global.MaxTurns, "target", target)
	return e.enter(target)
}

// fire evaluates the current phase's rules, then the flow-wide ones. A tool
// result inside a tool batch is evaluated against the batch's phase instead
// (BeginToolBatch).
//
// Node rules come first so a phase can override a cross-cutting rule; within
// each set, lower priority wins and equal priorities keep their declared order.
func (e *Engine) fire(event EventType, tool string) string {
	if e.current.IsTerminal {
		return ""
	}

	from := e.current
	if event == EventTypeToolResult {
		from = e.toolPhase()
	}
	rules := append(sortedRules(from.Transitions), sortedRules(e.spec.Global.Transitions)...)
	for _, rule := range rules {
		if !rule.matches(event, tool) {
			continue
		}
		ok, err := evaluate(rule.Condition, e.slots)
		if err != nil {
			// Loading validates the operators, so this is a slot holding an
			// unexpected shape rather than a malformed flow. Skipping the rule
			// keeps the call going.
			e.log.Error("transition condition could not be evaluated",
				"node", from.id, "target", rule.Target, "error", err)
			continue
		}
		if !ok {
			continue
		}
		// An explicit instruction to stay, or a move to where an earlier tool
		// of the batch has already taken the call.
		if rule.Target == from.id || rule.Target == e.current.id {
			return ""
		}
		return e.enter(rule.Target)
	}
	return ""
}

func (r Transition) matches(event EventType, tool string) bool {
	if r.On != "" && r.On != event {
		return false
	}
	return r.Tool == "" || r.Tool == tool
}

// sortedRules orders by priority while keeping declaration order within a
// priority, so a flow author can read the file top to bottom.
func sortedRules(rules []Transition) []Transition {
	ordered := slices.Clone(rules)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Priority < ordered[j].Priority
	})
	return ordered
}

func (e *Engine) enter(nodeID string) string {
	node, ok := e.spec.Node(nodeID)
	if !ok {
		// Loading rejects unknown targets, so reaching this means the spec was
		// mutated after loading. Staying put keeps the call alive.
		e.log.Error("flow refers to a phase that does not exist", "node", nodeID)
		return ""
	}

	if node.IsTerminal {
		e.closedFrom = e.current
	}
	e.current = node
	e.slots["node"] = nodeID
	// The wall bounds tool-less replies within one phase: a new phase is new
	// progress, whether a tool or a silence moved the call there.
	e.resetTurnsWithoutTool()
	e.slots[nodeID+".visits"] = e.countOf(nodeID+".visits") + 1
	e.log.Info("flow entered phase", "node", nodeID, "visits", e.slots[nodeID+".visits"])
	if e.onEnter != nil {
		e.onEnter()
	}
	return nodeID
}

func (e *Engine) countOf(slot string) int {
	if n, ok := asNumber(e.slots[slot]); ok {
		return int(n)
	}
	return 0
}

var slotReference = regexp.MustCompile(`\{slots\.([A-Za-z0-9_.\-]+)\}`)

// render substitutes {slots.name} references. A missing slot renders as
// nothing, so a half-filled instruction reads as an incomplete sentence rather
// than as a template someone forgot to fill.
func (e *Engine) render(template string) string {
	if !strings.Contains(template, "{slots.") {
		return template
	}
	return slotReference.ReplaceAllStringFunc(template, func(match string) string {
		name := slotReference.FindStringSubmatch(match)[1]
		return asString(e.slots[name])
	})
}
