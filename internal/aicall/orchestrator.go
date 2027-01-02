// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// The SIP headers the dialplan attaches to a bot leg. They are the only thing
// correlating the SIP dialog with the call the rest of the system knows.
const (
	headerCallID = "X-Aicc-Call-Id"
	headerDID    = "X-Aicc-Did"
	// Sent only on a campaign call: the campaign and the attempt that placed it.
	headerCampaignID = "X-Aicc-Campaign-Id"
	headerAttemptID  = "X-Aicc-Attempt-Id"
	headerLanguage   = "X-Aicc-Language"
	headerANI        = "X-Aicc-Ani"
	headerChannelID  = "X-Aicc-Channel-Id"
	headerCallType   = "X-Aicc-Call-Type"
	// Sent only by the AI-outbound bridge: the platform placed this call to a
	// customer, so the ANI is the person answering and the DID is our number.
	headerPlacedToCustomer = "X-Aicc-Placed-To-Customer"
)

// actionGraceCap bounds the wait between arming a transfer or hangup and the
// bridge line finishing playback. If playback never completes — the provider
// stalled mid-goodbye — the action runs anyway rather than holding the caller.
//
// The clock starts at the tool call, before the closing line even begins to
// generate, so the cap has to cover generation plus playback plus drain on the
// slower provider. Five seconds proved too tight on real calls: the line was
// still playing when the cap cut it off.
//
// Once the closing line has finished generating, the cap is moved out to
// cover the audio still queued ahead of and within it, plus lineDrainMargin;
// it never moves earlier.
const actionGraceCap = 10 * time.Second

// lineDrainMargin is the slack over the queued audio's own length that a
// generated closing line gets to finish playing.
const lineDrainMargin = 2 * time.Second

// Catalog is what the orchestrator needs to know about numbers and queues.
type Catalog interface {
	DIDs(ctx context.Context) ([]catalog.DID, error)
	Queues(ctx context.Context) ([]catalog.Queue, error)
}

// FlowSource resolves a DID's flow to a runnable spec.
type FlowSource interface {
	PublishedSpec(ctx context.Context, flowID uuid.UUID) (*flow.Spec, error)
}

// Switch is what the orchestrator does to the caller's own leg on the
// telephone switch — the leg bridged to us, not our SIP dialog.
type Switch interface {
	// TransferToExtension moves the caller's channel to a dialplan extension.
	TransferToExtension(channelID, extension, context string) error
	// StampBotLegFailed records aicc_bot_reason=BOT_LEG_FAILED on the caller's
	// channel, so the CDR says the bot never carried the call.
	StampBotLegFailed(channelID string) error
	// PlayBotUnavailable moves the caller into the bot-unavailable prompt in
	// the call's language, then a hangup.
	PlayBotUnavailable(channelID, language string) error
	// SetVariable stamps business context onto the caller's channel, so it
	// survives into the queue and the answering agent's screen pop.
	SetVariable(channelID, name, value string) error
	// EndCallerWithTheirBridge restores the switch's own teardown rule before
	// the caller is handed on. The inbound script suspends it for the bot
	// bridge; everything downstream of us expects it back.
	EndCallerWithTheirBridge(channelID string) error
	// ChannelExists asks the switch whether the caller's channel is up: how a
	// transfer it did not confirm is settled (handover.go).
	ChannelExists(channelID string) (bool, error)
}

// CallDataSource answers what business data a call was placed with. Only a
// call this application placed has any, and it never travels through the
// switch — so on a call the bot finishes alone, this is the only way that data
// reaches the ledger row the bot writes.
type CallDataSource interface {
	CallData(callID uuid.UUID) map[string]any
}

// TimelineSource answers when a call began, when its carrier-facing leg was
// answered and when it first rang, from the call the human path tracks. The bot session starts after
// both, so its own clock cannot say; without this a bot-written row lost the
// ringing before the answer.
type TimelineSource interface {
	// CallTimeline reports false when the call is not tracked (an unknown or
	// minted id, a call already gone). A zero answeredAt means the
	// carrier-facing leg has not been answered, or is not known; a zero
	// ringStartedAt that it has not sent a 180 or 183, or that is not known.
	CallTimeline(callID uuid.UUID) (createdAt, answeredAt, ringStartedAt time.Time, ok bool)
	// RecordingFactsOf returns readers, good after the call is gone, of whether
	// the switch has announced RECORD_START for the call and of the latest it
	// can end, zero once it has.
	RecordingFactsOf(callID uuid.UUID) (isStarted func() bool,
		endsBy func(now time.Time) time.Time)
	// BotSessionRuns says that a bot session runs on the call until ended is
	// called; the call's CALL_CDR is not sent before.
	BotSessionRuns(callID uuid.UUID) (ended func())
	// BotSessionOpened says which flow the session on that SIP dialog runs, and
	// started that its conversation began. The call's row tells two bots apart
	// by it: what they stamp on the caller's channel is the last one's.
	BotSessionOpened(callID uuid.UUID, sipCallID string, flowID *uuid.UUID, flowSlug string) (started func())
	// CallerLeft says that the switch ended the bot's leg and nothing had failed
	// before that. Where the session had not started, that is the caller hanging
	// up, and the human path writes the row accordingly. Said before ended is
	// called.
	CallerLeft(callID uuid.UUID)
}

// LeadSink stores the lead a campaign call has concluded so far on its attempt.
// The last write wins and its side effects (a DNC row, a callback) run once, in
// the attempt's finish transaction, so this is only a write of the current
// value. It reports false when the attempt is no longer in flight.
// store.AttemptStore is the implementation.
type LeadSink interface {
	SetLead(ctx context.Context, callID uuid.UUID, intent campaign.LeadIntent, notes string) (bool, error)
}

// ignoredTemperatureOnce keeps the "temperature is ignored" notice to one line
// per process rather than one per call.
var ignoredTemperatureOnce sync.Once

func warnIgnoredTemperature(temperature *float64, profile provider.Profile, log *slog.Logger) {
	if temperature != nil && !profile.AcceptsTemperature {
		ignoredTemperatureOnce.Do(func() {
			log.Warn("flow sets global.temperature but this provider has no such setting; it is ignored",
				"provider", profile.Name)
		})
	}
}

// SessionFactory builds a provider session; swapped out in tests.
type SessionFactory func(profile provider.Profile, log *slog.Logger) (provider.VoiceSession, error)

// SessionStarts is the process's account of provider session starts
// (ratemeter.Meter, #604, #644): every call's start is counted on it as the
// session is made, an inbound or internal call's at once (SessionStarted), a
// campaign call's once the provider's session window has room for it or its
// bound has passed (AwaitStart).
type SessionStarts interface {
	SessionStarted()
	AwaitStart(ctx context.Context, maxWait time.Duration) (ratemeter.Start, error)
}

type OrchestratorConfig struct {
	UAS      voice.Config
	Catalog  Catalog
	Flows    FlowSource
	Switch   Switch
	Sessions SessionFactory
	// SessionStarts counts each session start, and holds a campaign call's
	// for the provider's session window (startSession). Nil counts nothing
	// and holds nothing.
	SessionStarts SessionStarts
	// Ledger receives finished calls; nil disables writing.
	Ledger Ledger
	// CallData answers what business data a placed call was asked to carry.
	// Nil leaves the bot's ledger row without it.
	CallData CallDataSource
	// Timeline answers when a call began and was answered at the carrier. Nil
	// keeps the bot session's own start for both.
	Timeline TimelineSource
	// Leads receives what record_lead concludes on a campaign call. Nil makes
	// record_lead fail with a refusal the model can read.
	Leads LeadSink
	// Transcripts hands out the per-call actor that owns transcript order for
	// both phases of a call; nil disables transcripts entirely.
	Transcripts *transcript.Registry
	// AnnounceCallback tells the live event stream about a callback the bot
	// just created (isNew) or added to; nil means nobody is watching.
	AnnounceCallback func(callback store.Callback, isNew bool)
	// AnnounceBotSession tells the live event stream that the conversation on
	// a call has actually begun — which the bot leg answering does not say,
	// because the model session is opened after that and can fail. Nil means
	// nobody is watching.
	AnnounceBotSession func(callID, flowID uuid.UUID)
	// OnProviderSessionCounted tells campaign admission that a call's
	// provider session start was just counted on the rate meter, so the leg
	// leaves the dialer's unstarted term for the counts the rules already
	// read (#640). Nil means nobody is watching.
	OnProviderSessionCounted func(callID uuid.UUID)
	// Backend runs flows' declarative HTTP tools: the deployment's base URL,
	// its outbound host policy and its connection pool, shared by every call.
	// Nil leaves those tools without a backend, so each call of one fails.
	Backend *flow.Backend
	// IsGreetingGated and GreetingMediaWait hold each call's greeting until
	// the caller's inbound media has started; see Config.
	IsGreetingGated   bool
	GreetingMediaWait time.Duration
	// NoInput is how long a call waits after the caller has heard the bot's
	// last word before the flow gets NO_INPUT; see Config. Zero means the
	// session's default (8 s).
	NoInput time.Duration
	// MaxCallDuration is AICC_BOT_MAX_CALL_DURATION, the deployment's cap on
	// every call's time limit: a flow's own global.maxDurationSec runs inside
	// it (flow.Global.EffectiveMaxDuration, #637). Zero is no deployment cap,
	// and the DSL's own ceiling stands in.
	MaxCallDuration time.Duration
	// SilenceLimit is AICC_BOT_SILENCE_LIMIT: the longest a call may run with
	// neither side audible before it is hung up as SILENCE_LIMIT (#798,
	// silencelimit.go). Zero is no limit, left to tests that drive a call
	// without a clock; the deployment always sets one.
	SilenceLimit time.Duration
	// EchoDumpDir is AICC_BOT_ECHO_DUMP_DIR; see Config.EchoDumpDir. Empty is
	// off.
	EchoDumpDir string
	// IsEchoSuppressionEnabled is AICC_BOT_ECHO_SUPPRESS; see
	// Config.IsEchoSuppressionEnabled. False is off.
	IsEchoSuppressionEnabled bool
	// TimeZone is AICC_TIME_ZONE, the deployment's zone in which the standing
	// instructions render today's date and weekday (#153). Nil reads as UTC,
	// as config.Config.Location does; the orchestrator never uses the host's
	// zone.
	TimeZone *time.Location
	// Profile is the provider this deployment runs, resolved at startup. The
	// same one answers every call, whatever language it is in.
	Profile provider.Profile
	// DefaultCountryCode and DialForm are the deployment's
	// AICC_DEFAULT_COUNTRY_CODE and AICC_OUTBOUND_DIAL_FORM: take_message
	// checks a callback number against the one and writes it in the other, so
	// an agent's callback dials it the way every other call does. Empty means
	// no country code and FormE164.
	DefaultCountryCode string
	DialForm           phonenum.DialForm
	Logger             *slog.Logger
}

// Orchestrator answers bot legs and runs a conversation on each.
//
// It is the composition root of the AI side: the UAS accepts the call, a flow
// is chosen by the number dialled, the provider is the deployment's, and the
// bridge moves audio while the flow steers. Nothing below it knows the whole
// shape; nothing above it needs to.
type Orchestrator struct {
	cfg OrchestratorConfig
	uas *voice.UAS
	log *slog.Logger

	mu    sync.Mutex
	calls map[string]*activeCall

	// clips are the closing lines the platform plays itself (closing_clip.go).
	clips *clipStore

	// budgetAfter replaces time.After for the clocks drive keeps (the time
	// budget and its re-looks). Tests only.
	budgetAfter func(time.Duration) <-chan time.Time

	// toolWaitDue starts the clock a slow HTTP tool's wait line is said on
	// (flow.ToolWaitLineAfter) and returns its channel and its stop. Nil is
	// the real clock; tests put their own here.
	toolWaitDue func() (<-chan time.Time, func())
}

type activeCall struct {
	session *Session
	cancel  context.CancelFunc
	// callID is the ledger identity the switch stamped on the INVITE; Nil
	// when the header is missing or unreadable.
	callID uuid.UUID
}

// NewOrchestrator prepares the AI side. Nothing listens until Start.
func NewOrchestrator(cfg OrchestratorConfig) (*Orchestrator, error) {
	if cfg.Catalog == nil || cfg.Flows == nil || cfg.Switch == nil {
		return nil, errors.New("aicall: the orchestrator needs a catalog, flows and a switch")
	}
	if cfg.Profile.Name == "" {
		return nil, errors.New("aicall: the orchestrator needs a provider profile")
	}
	if cfg.Sessions == nil {
		cfg.Sessions = func(profile provider.Profile, log *slog.Logger) (provider.VoiceSession, error) {
			return provider.New(profile, log)
		}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.TimeZone == nil {
		cfg.TimeZone = time.UTC
	}

	o := &Orchestrator{
		cfg:   cfg,
		log:   cfg.Logger,
		calls: map[string]*activeCall{},
		clips: newClipStore(cfg),
	}
	uasCfg := cfg.UAS
	uasCfg.Logger = cfg.Logger
	o.uas = voice.NewUAS(uasCfg)
	o.uas.OnCallStarted = o.onCallStarted
	o.uas.OnCallEnded = o.onCallEnded
	// A leg that answered and could not start its media is a bot that never
	// carried a conversation. The rescue runs here, on the goroutine that is
	// about to send the BYE, so the caller has been moved off the bridge
	// before the bot leg goes: with the teardown rule on (an outbound call)
	// the BYE would otherwise take the caller down with it.
	o.uas.OnCallFailed = func(dialog *voice.Dialog, err error) {
		o.dialogLog(dialog).Error("bot leg failed before media", "error", err)
		o.rescue(dialog)
	}
	return o, nil
}

func (o *Orchestrator) Start() error { return o.uas.Start() }

// Stop refuses new calls and ends the ones in progress.
func (o *Orchestrator) Stop() {
	o.uas.Stop()

	o.mu.Lock()
	calls := make([]*activeCall, 0, len(o.calls))
	for _, call := range o.calls {
		calls = append(calls, call)
	}
	o.mu.Unlock()
	for _, call := range calls {
		call.cancel()
	}
	o.clips.stop()
}

func (o *Orchestrator) ActiveCalls() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.calls)
}

// HasSession reports whether a conversation is running here for the call with
// this ledger identity. A bot leg on the switch with no session behind it is a
// leg whose conversation went with a restart.
func (o *Orchestrator) HasSession(callID uuid.UUID) bool {
	if callID == uuid.Nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, call := range o.calls {
		if call.callID == callID {
			return true
		}
	}
	return false
}

// dialogLog is the orchestrator's logger for a line about one dialog: its SIP
// Call-ID, and the domain call id when the dialog knows it.
func (o *Orchestrator) dialogLog(dialog *voice.Dialog) *slog.Logger {
	log := o.log.With("sipCallId", dialog.SIPCallID)
	if id := dialog.CallID(); id != uuid.Nil {
		log = log.With("callId", id)
	}
	return log
}

func (o *Orchestrator) onCallStarted(dialog *voice.Dialog) {
	ctx, cancel := context.WithCancel(context.Background())

	o.mu.Lock()
	ledgerID := dialog.CallID()
	o.calls[dialog.SIPCallID] = &activeCall{cancel: cancel, callID: ledgerID}
	o.mu.Unlock()
	// Stage 1 of an AI outbound call's time to the first word; a no-op for any
	// call the application did not place.
	obs.OutboundInvited(ledgerID, dialog.InviteAt)
	obs.CallStarted(obs.CallKindBot)

	go func() {
		defer cancel()
		if err := o.runCall(ctx, dialog); err != nil {
			o.dialogLog(dialog).Error("ai call could not run", "error", err)
			o.rescue(dialog)
		}
	}()
}

func (o *Orchestrator) onCallEnded(dialog *voice.Dialog) {
	o.mu.Lock()
	call := o.calls[dialog.SIPCallID]
	delete(o.calls, dialog.SIPCallID)
	o.mu.Unlock()
	if call != nil {
		call.cancel()
		obs.OutboundForget(call.callID)
	}

	obs.CallEnded(obs.CallKindBot)
	// The media counters are atomics the session kept all along; teardown is
	// where reading them costs nothing and where they are finally complete.
	if dialog.RTP != nil {
		sent, _, late := dialog.RTP.Health()
		lost, dropped, filled := dialog.RTP.JitterStats()
		obs.RecordRTPHealth(sent, late, lost, dropped, filled)
	}
}

// runCall is one conversation, from headers to hangup. An error is a start that
// failed, and the caller is then rescued. A call that ended before its session
// started returns none.
func (o *Orchestrator) runCall(ctx context.Context, dialog *voice.Dialog) (err error) {
	headers := dialog.CustomHeaders
	didNumber := headers[headerDID]
	language := headers[headerLanguage]
	callerChannel := headers[headerChannelID]

	// The call's domain id is the one the switch stamped on the INVITE, which
	// the dialog parsed. Without a usable one the call still needs an identity,
	// so mint it and attach it to the dialog, which makes the UAS's and the
	// media sessions' later lines carry it too.
	ledgerCallID := dialog.CallID()
	isMinted := ledgerCallID == uuid.Nil
	if isMinted {
		ledgerCallID = uuid.Must(uuid.NewV7())
		dialog.BindCallID(ledgerCallID)
		if bound := dialog.CallID(); bound != uuid.Nil {
			ledgerCallID = bound
		}
	}
	// callId is the domain call id and nothing else; the SIP Call-ID is
	// sipCallId.
	log := o.log.With("callId", ledgerCallID, "sipCallId", dialog.SIPCallID, "did", didNumber)
	if isMinted {
		log.Warn("bot leg carried no parseable call id; minted one",
			"header", headers[headerCallID])
	}

	did, err := o.findDID(ctx, didNumber)
	if err != nil {
		return err
	}
	if language == "" {
		language = did.Language
	}
	if did.FlowID == nil {
		return fmt.Errorf("number %s has no flow assigned", didNumber)
	}
	spec, err := o.cfg.Flows.PublishedSpec(ctx, *did.FlowID)
	if err != nil {
		return err
	}

	// The ledger identity is the call id minted before any leg existed, so the
	// bot's rows and the human path's rows meet on the same key.
	// An outbound conversation is the same machinery with the direction
	// stamped by whoever originated it; the default is a caller dialing in.
	direction := callTypeFromHeader(headers[headerCallType])
	recorder := newCallRecorder(ledgerCallID, time.Now(), o.transcriptActor(ledgerCallID, direction))
	// The row this session may write begins when the call did, not when the
	// bot was reached (#181).
	if o.cfg.Timeline != nil {
		if createdAt, answeredAt, ringStartedAt, ok := o.cfg.Timeline.CallTimeline(ledgerCallID); ok {
			recorder.setTimeline(createdAt, answeredAt, ringStartedAt)
		}
		recorder.isRecordingStarted, recorder.callEndsBy =
			o.cfg.Timeline.RecordingFactsOf(ledgerCallID)
		// Deferred before finish is, so it runs after it, whether finish wrote
		// a row or had none to write.
		ended := o.cfg.Timeline.BotSessionRuns(ledgerCallID)
		defer func() {
			// The context alone does not say who ended the call: the media
			// watchdog and a shutdown end it too (#1181).
			if err == nil && dialog.IsEndedByPeer() {
				o.cfg.Timeline.CallerLeft(ledgerCallID)
			}
			ended()
		}()
	}
	facts := &callFacts{
		callType:           direction,
		isPlacedToCustomer: headers[headerPlacedToCustomer] == "true",
		language:           flow.Lang(language),
		fromNumber:         headers[headerANI],
		did:                didNumber,
		flowID:             did.FlowID,
		flowSlug:           spec.ID,
		tech: map[string]any{
			"sipCallId":     dialog.SIPCallID,
			"codec":         dialog.RTP.Law().String(),
			"remoteRtpAddr": dialog.RemoteRTPAddr.String(),
		},
	}

	if o.cfg.CallData != nil {
		facts.userData = o.cfg.CallData.CallData(ledgerCallID)
	}
	defer recorder.finish(o.cfg.Ledger, facts, log)

	engine := flow.NewEngine(spec, language,
		flow.SeedSlots(headers[headerANI], spec.Entry, didNumber, facts.userData), log)
	actions := &callActions{
		orchestrator:  o,
		log:           log,
		callerChannel: callerChannel,
		fallbackQueue: did.FallbackQueueID,
		recorder:      recorder,
		facts:         facts,
		campaignID:    headers[headerCampaignID],
		attemptID:     headers[headerAttemptID],
	}
	// Deferred after finish is, so it runs before it: a lead is accepted until
	// the call has its record.
	defer actions.settleRequest()
	// An agent who hangs up first leaves the bot no chance to say what it ran,
	// and a session that dies with the process leaves it none either; either
	// way the human path writes the row, so the flow goes onto the caller's
	// channel now rather than at an ending that may never come (stampAtStart).
	actions.stampAtStart()
	conversationStarted := func() {}
	if o.cfg.Timeline != nil {
		conversationStarted = o.cfg.Timeline.BotSessionOpened(ledgerCallID, dialog.SIPCallID, facts.flowID, facts.flowSlug)
	}
	backend := o.cfg.Backend
	if backend == nil {
		backend = flow.NewBackend("")
	}
	runtime := flow.NewRuntime(engine, actions, backend,
		o.queueNames(ctx, did.FallbackQueueID), log)
	runtime.SetClock(func() time.Time { return time.Now().In(o.cfg.TimeZone) })
	if actions.isCampaign() {
		runtime.Deny(campaignDeniedTools...)
		runtime.OfferRecordLead(ctx)
	}

	// The flow's lookup at the start of the call (#84): before the provider
	// session, which would count its time waiting, and before sessionConfigFor,
	// which renders what it learned.
	if lookup := spec.Global.OnStart; lookup != "" {
		recorder.toolCall(lookup, "{}")
		output, moved := runtime.RunOnStart(ctx)
		recorder.toolResult(lookup, output, moved)
		if ctx.Err() != nil {
			log.Info("the call ended while the flow's lookup at its start ran", "tool", lookup)
			return nil
		}
	}

	profile := o.cfg.Profile
	if err := o.startSession(ctx, actions.isCampaign(), log); err != nil {
		// The call ended while its start waited: no start was counted and
		// there is nobody to rescue.
		log.Info("the call ended while its session start waited for the provider's session window")
		return nil
	}
	if counted := o.cfg.OnProviderSessionCounted; counted != nil {
		counted(ledgerCallID)
	}
	model, err := o.cfg.Sessions(profile, log)
	if err != nil {
		return fmt.Errorf("no %s provider: %w", profile.Name, err)
	}

	warnIgnoredTemperature(spec.Global.Temperature, profile, log)

	sessionCfg := o.sessionConfig(sessionConfigFor(spec, runtime, language), actions.isArmed, log)
	sessionCfg.OnPlaybackMarks = recorder.markPlaybackMarks
	sessionCfg.OnCutAcknowledged = actions.onCutAcknowledged
	// Only to label and add up cuts (#626) and mid-call phase announces (#758):
	// where a cut fell, which flow it belonged to, and the campaign its call's
	// tally belongs to.
	sessionCfg.IsClosingLine = actions.isClosingLine
	sessionCfg.CampaignID = actions.campaignID
	sessionCfg.FlowSlug = spec.ID
	// Listen before opening only on a call this platform placed to a customer:
	// on an inbound or internal call the caller expects to be greeted, and a
	// flow that serves both keeps its field (#594).
	sessionCfg.IsCallerFirst = listensFirst(spec, facts)
	if sessionCfg.IsCallerFirst {
		sessionCfg.CallerFirstWait = spec.Global.CallerFirstWait()
	}
	// Judge the callee's words for a machine's on the same calls only (#409):
	// an inbound caller who asks to leave a message is a person.
	sessionCfg.IsPlacedToCustomer = facts.isOutboundToCustomer()
	session, err := New(FromDialog(dialog), model, profile, sessionCfg)
	if err != nil {
		return err
	}
	actions.session = session
	session.ledgerCallID = ledgerCallID

	o.mu.Lock()
	if call := o.calls[dialog.SIPCallID]; call != nil {
		call.session = session
	}
	o.mu.Unlock()

	// The lookup at the start ended the call without a line: nothing the model
	// makes is heard.
	isSilentEnding := engine.IsSilentTerminal()
	if isSilentEnding {
		session.sealAfter(0)
	}

	if err := session.Start(ctx); err != nil {
		// A caller who left while the provider was being reached is no failure
		// and needs no rescue. A StartFailure is the provider's: the client
		// makes one only while the call is up (Quota.Refused), so it came first.
		var failure *provider.StartFailure
		if dialog.IsEndedByPeer() && !errors.As(err, &failure) {
			log.Info("the call ended while its provider session was being opened", "error", err)
			return nil
		}
		return err
	}
	// The lookup at the start ended the call: its opening is the closing line,
	// or it says nothing. Armed only now, so that the cap does not count the
	// time the session took to start, and a start that fails arms nothing.
	if engine.IsTerminal() {
		o.endInTerminalPhase(engine.NodeID(), session, runtime, actions, log)
		actions.countFromTheOpening()
	}
	if isSilentEnding {
		actions.markSilent()
	}
	obs.OutboundSessionReady(ledgerCallID, time.Now())
	// After the call's own session: calls come first.
	o.clips.prepare(spec, engine.Lang())
	// The session runs. From here the bot owns the row of a call it keeps, and
	// the human path is told so (stampSessionStarted). After the readiness
	// mark, so the time to the first word does not count this stamp.
	recorder.markStarted()
	conversationStarted()
	actions.stampSessionStarted()
	budget := budgetFor(spec, o.cfg.MaxCallDuration)
	log.Info("ai conversation started", "flowId", spec.ID,
		"provider", profile.Name, "language", language,
		// The time limit in effect: the flow's own, bounded by the
		// deployment's AICC_BOT_MAX_CALL_DURATION (#637).
		"maxDuration", budget.limitAfter)
	// Only now. Everything before this point could still have ended with the
	// caller being rescued to a queue without a word being said to them.
	if announce := o.cfg.AnnounceBotSession; announce != nil {
		// The flow's database identity rather than the slug in the spec: it is
		// what the ledger row will carry and what the flows screen is keyed
		// by, so a client can follow it to the revision that answered.
		announce(ledgerCallID, *did.FlowID)
	}

	if isSilentEnding {
		actions.endOnceHeard()
	}
	o.drive(ctx, session, runtime, actions, recorder,
		budget.since(recorder.botAnsweredAt, time.Now()), log)
	// The call is over. Whatever was waiting for a closing line to be heard
	// will never hear it, and the caller's channel is gone with the call.
	actions.disarm()
	return nil
}

// sessionConfigFor is everything the model needs before it hears anything: who
// it is, what phase it is in, what it may call — and the entry phase's own
// opening line, where the flow named one.
//
// The opening line belongs here rather than beside the other announcements
// because the first turn is asked for while the session is being started.
// There is no moment afterwards early enough to catch it: by the time the
// bridge is running, the greeting is already being made. Session.Start adds
// the opening gate (SessionConfig.OpeningGate) when the deployment holds the
// greeting for the caller's media; it is not part of what a flow decides.
func sessionConfigFor(spec *flow.Spec, runtime *flow.Runtime, language string) provider.SessionConfig {
	return provider.SessionConfig{
		Instructions: runtime.Instructions(),
		Language:     language,
		// The bot's own voice, published with the flow. Empty falls back
		// to the provider profile's default.
		Voice:       spec.Global.Voice,
		Temperature: spec.Global.Temperature,
		Turn:        provider.DefaultTurnDetection(),
		Tools:       runtime.Tools(),
		OpeningText: runtime.Announce(),
	}
}

// drive consumes the bridge's events and lets the flow steer, and keeps the
// call inside its time budget (sessionBudget). The budget's clocks are
// delivered here, on the call's own goroutine, because the engine and the
// runtime they act on belong to it; nobody reading them once drive returns is
// all the cancelling they need. A handover the switch never ran is delivered
// here too, for the same reason (resumeAfterFailedHandover).
func (o *Orchestrator) drive(ctx context.Context, session *Session,
	runtime *flow.Runtime, actions *callActions, recorder *callRecorder,
	budget sessionBudget, log *slog.Logger) {

	wall := turnsWithoutToolWatch{toolCallTurn: -1}
	var ackLoop ackLoopWatch
	// finalsRead is how many final caller transcripts drive has read: the
	// session may have taken in more (isAwaitingCallerWords).
	var finalsRead int64
	var claims claimWatch
	var fw farewellWatch
	reportClaims := func(turn int, found []claim) {
		for _, c := range found {
			o.reportUnbackedClaim(turn, c, recorder, actions, log)
		}
	}
	// deadline is when the limit falls due, fixed once: the wrap-up steer
	// counts the time left from it whenever the instructions are rendered.
	deadline := time.Now().Add(budget.limitAfter)
	var wrapUpDue, limitDue <-chan time.Time
	if budget.wrapUpAfter > 0 {
		wrapUpDue = o.after(budget.wrapUpAfter)
	}
	if budget.limitAfter > 0 {
		limitDue = o.after(budget.limitAfter)
	}
	handoversFailed := actions.handoversFailed()
	// silenceDue is the silence limit's look (silencelimit.go, #798); nil with
	// no limit configured. The clock starts here, after the session started, so
	// the wait for a provider session never counts.
	var silenceDue <-chan time.Time
	if o.cfg.SilenceLimit > 0 {
		session.silence.reset(time.Now())
		silenceDue = o.after(o.cfg.SilenceLimit)
	}
	// isLimitWaiting is a limit that came due while the bot held the floor,
	// waiting for it to be free; limitDue is then its backstop.
	isLimitWaiting := false
	// afterTurn is the last turn the moment the limit is acted on follows: a
	// closing phase that says nothing seals the call after it (afterMove).
	enforceLimit := func(how limitEnforcement, afterTurn int) {
		isLimitWaiting = false
		limitDue = nil
		o.enforceSessionLimit(ctx, session, runtime, actions, recorder, how, afterTurn, log)
	}

	// batch is the tool calls of the response being answered, from the first
	// of them to that response's TURN_DONE, or one call that arrived after it.
	var batch toolBatch
	// bargedTurn is the turn the latest barge-in cut, zero for none. A turn cut
	// while it was being made reports no audio (the flush emptied the queue),
	// yet it spoke: closeToolBatch needs to know.
	var bargedTurn int
	// ended is what the last TURN_DONE said of its response: closeToolBatch
	// needs it again for a call that arrives after it (#998).
	var ended struct {
		spoke, isUnheard, isCut bool
		words                   string
	}
	// guard is the answer guard of #484 (answer_guard.go), with the count of
	// the hangups it has no words to judge (#553, wordless_hangup.go). A
	// wordless hangup still waiting for the caller's words when the call ends
	// is counted then, whichever way drive returns.
	guard := answerGuard{wordless: wordlessHangups{providerName: o.cfg.Profile.Name, log: log}}
	defer guard.wordless.onCallEnded()
	// A call marked as answered by a machine, by its wording (#409) or by the
	// assistant-shape rule (#743), says so in the row this recorder writes
	// (#664), whichever way drive returns. The session marks the call on its
	// model pump before it hands that final on, and ENDED comes only once that
	// pump has returned, so the last final before the end has marked the call
	// by then.
	defer func() {
		if kind, isMarked := session.machineAnswered(); isMarked {
			recorder.markMachineAnswered(kind)
		}
		// What the caller heard is settled too: the leg has stopped, and what
		// was still queued on it stays unheard (#1180).
		recorder.markOpening(session.openingAtEnd())
	}()
	// assistant is the ending of a call assistant playing the customer (#743,
	// assistant_ending.go): the rule's hit, and its wait for the floor. As
	// drive exits, the call's interest is withdrawn once more, and a hit
	// still waiting, or one drive never saw, is counted.
	var assistant assistantEnding
	defer o.onCallEndedForAssistant(ctx, &assistant, session, actions, log)
	// opening is what an opening that played nothing left owed: its replay,
	// and the answers to its own calls, which were not run, while the call
	// listens for the callee (#857, nothing_played.go), and those calls while
	// its response has not ended (#733, opening_calls.go).
	var opening owedOpening
	defer opening.onCallEnded(log)
	// lateTurn is the response whose late calls left the engine's tool batch
	// open, zero for none (#998).
	var lateTurn int
	// closeBatch closes the batch of the response of turn, which has ended:
	// at its TURN_DONE, or after a call that arrived later (isLate).
	closeBatch := func(turn int, isLate bool) (isQuiet bool) {
		if !isLate {
			// Not for a late call: the response's other late calls are judged
			// in the phase it was made in, as those in time were.
			runtime.EndToolBatch()
		}
		// The caller may have cut the answer since its TURN_DONE.
		isCut := ended.isCut || bargedTurn == turn
		// Such a caller has heard no answer: no anything-else cue is owed.
		isCallerSilent := batch.hasCallerSilentRefusal()
		isQuiet, refusals := o.closeToolBatch(&batch, ended.spoke, ended.isUnheard, isCut, turn,
			ended.words, session, runtime, actions, recorder, log)
		if isQuiet {
			// A late call never marked its response as one whose reply is a
			// tool's: a mark still set belongs to a call in time.
			if !isLate {
				claims.onToolReplyNotComing()
				runtime.OnToolReplyNotComing()
			}
			if refusals > 0 && !isCallerSilent {
				guard.onRefusalAnsweredQuietly(turn, runtime.Engine().NodeID(), ended.words, isCut, log)
			}
		}
		return isQuiet
	}
	events := session.Events()
	for {
		select {
		case <-wrapUpDue:
			if actions.isSettlingHandover() {
				// The call is in the phase the transfer led to, which the
				// steer would take for one already ending. Looked at again
				// later, in case the transfer never ran and the conversation
				// goes on.
				wrapUpDue = o.after(handoverWait)
				continue
			}
			wrapUpDue = nil
			o.handleWrapUpDue(ctx, session, runtime, actions, deadline, log)
			continue

		case <-limitDue:
			if actions.isSettlingHandover() {
				// The caller is being put through, unconfirmed: the handover
				// decides the ending. Looked at again later, in case it never
				// ran and the conversation goes on.
				limitDue = o.after(handoverWait)
				continue
			}
			switch {
			case isLimitWaiting:
				log.Warn("the bot kept the floor past the time limit; ending the call anyway")
				enforceLimit(limitForced, session.currentTurn())
			case session.isHoldingTheFloor():
				// Asking for a turn over one in progress is refused or cuts
				// it off; the limit waits for the floor, but not forever.
				log.Info("call reached its time limit; waiting for the bot to finish its turn")
				isLimitWaiting = true
				limitDue = o.after(cmp.Or(budget.floorWait, actionGraceCap))
			default:
				enforceLimit(limitFloorFree, session.currentTurn())
			}
			continue

		case <-silenceDue:
			silenceDue = o.onSilenceDue(ctx, o.cfg.SilenceLimit, session, actions, recorder, log)
			continue

		case failed := <-handoversFailed:
			o.resumeAfterFailedHandover(failed, session, runtime, actions, log)
			// A call assistant's ending left to the transfer is decided now
			// (#743): the conversation goes on, and nothing else ends it.
			o.onHandoverFailedForAssistant(&assistant, session, runtime, actions, log)
			continue

		case <-assistant.due:
			o.onAssistantFloorWaitDue(&assistant, session, runtime, actions, log)
			continue

		case <-ackLoop.due:
			o.onAckLoopFloorWaitDue(&ackLoop, finalsRead, isLimitWaiting, assistant.isWaiting, session,
				runtime, actions, log)
			continue

		case <-fw.due:
			o.onOwnFarewellGraceDue(&fw, &claims, isLimitWaiting, session, runtime, actions, log)
			continue

		case <-opening.due:
			// The call has stopped listening: the opening that played nothing
			// meanwhile is judged again, as at its TURN_DONE, and its calls'
			// refusals go first.
			opening.due = nil
			o.settleOpening(&opening, session, runtime, actions, recorder, log)
			continue

		case event, ok := <-events:
			if !ok {
				return
			}
			switch event.Type {
			case EventTypeCustomerSaid:
				if event.IsFinal {
					finalsRead++
				}
				if event.IsFinal && strings.TrimSpace(event.Text) != "" {
					o.onPhaseLineCallerActed(actions, log)
				}
				if event.IsFinal && event.IsBackchannel {
					// An acknowledgement said over the bot, held and
					// declined: the caller's words in the transcript, and
					// nothing else. The flow, the farewell watch and the
					// dead-air accounting never hear it. It is a turn of the
					// callee's all the same, for the rule of #743.
					// Only the answer guard notes that the caller has spoken
					// (#1186).
					recorder.sayAt(store.SpeakerCustomer, event.Text, event.SpokenAt, event.SpokenUntil)
					guard.onBackchannel()
					actions.onSpeechDeclined()
					o.onAssistantRecognised(ctx, event.assistantShape, &assistant, session, runtime,
						actions, log)
				} else if event.IsFinal {
					recorder.sayAt(store.SpeakerCustomer, event.Text, event.SpokenAt, event.SpokenUntil)
					runtime.OnCallerSpoke(event.Text)
					fw.onCallerSpoke()
					guard.onCallerWords(event.Text)
					// A recognised call has nothing to say the opening again
					// for, whatever becomes of it (canSayOpeningAgainWithin
					// and sayOpeningAgainWithin read the session's hit).
					o.onAssistantRecognised(ctx, event.assistantShape, &assistant, session, runtime,
						actions, log)
					if event.openingCut != nil {
						o.sayOpeningAgain(event.openingCut, session, runtime, actions, log)
					}
					// A run of acknowledgement cuts (#635): an ending that
					// waits is taken here once the last cut is judged, and
					// given up at words.
					isProgress, isDecided, isTakeable := ackLoop.onCallerFinal(event.Text, event.isAckCut)
					switch {
					case isProgress:
						ackLoop.startOver("CALLER_WORDS", runtime, log)
					case isDecided:
						o.decideAckLoopEnding(&ackLoop, isLimitWaiting, assistant.isWaiting,
							session, runtime, actions, log)
					case isTakeable && !isAckLoopFloorBusy(session, finalsRead):
						o.endForAckLoop(&ackLoop, false, session.currentTurn(), isLimitWaiting,
							assistant.isWaiting, session, runtime, actions, log)
					}
				}

			case EventTypeCallerSpeech:
				o.onPhaseLineCallerActed(actions, log)
				fw.onCallerSpoke()
				guard.onCallerSpeech()

			case EventTypeBotSaid:
				// Words of a muted turn (answerToolCall) were not heard: not
				// a line the bot said, and none that counts for a claim or
				// for the closing line.
				isMuted := event.IsFinal && session.isMutedTurn(event.Turn)
				if isMuted {
					log.Info("left a muted turn's words out of the transcript",
						"turn", event.Turn, "text", event.Text)
				}
				if event.IsFinal && !isMuted {
					recorder.sayBotAt(event.Turn, event.BotLine, event.Text,
						event.isUnheard || event.isLineUnheard, event.TurnStartedAt)
					// A turn the provider cancelled before any of its audio
					// reached the leg (#754): the row stays (what the model
					// wrote), and the words are judged for nothing: no claim,
					// no closing line, no goodbye for the farewell watch.
					if event.isUnheard {
						log.Info("left an unheard turn's words out of every judgement",
							"turn", event.Turn, "text", event.Text)
					}
					// A wait line is the application's words, not a claim
					// of the model's ("let me check" is what it says).
					// The flow's own line, said as written, is the application's
					// words as a wait line is: not a claim of the model's, nor
					// its goodbye (#797, phase_line.go).
					isFlowLine := event.isPhaseLine && o.isFlowLineWords(event, &actions.phaseLine, log)
					if !event.IsAside && !event.isUnheard {
						// The flow's own line too: the caller answers it as any.
						guard.value.onBotSaid(event.Turn, event.Text)
					}
					if !event.IsAside && !event.isUnheard && !isFlowLine {
						found := claims.onBotSaid(event.Turn, event.Text)
						reportClaims(event.Turn, found)
						actions.onBotSaid(event.Turn, event.Text)
						// A goodbye whose transcript landed after its turn
						// finished (and maybe after it played).
						fw.onBotSaid(event.Turn, hasFarewell(found))
						o.checkOwnFarewell(&fw, &claims, claims.standingClaim() != nil,
							isLimitWaiting, session, runtime, actions, log)
					}
				}

			case EventTypeDigit:
				o.onPhaseLineCallerActed(actions, log)
				recorder.say(store.SpeakerCustomer, "[keypad] "+event.Text)
				runtime.OnCallerKeyed()
				ackLoop.startOver("DIGIT", runtime, log)
				fw.onCallerSpoke()
				guard.onCallerActed()

			case EventTypeToolCall:
				claims.onToolCall()
				fw.onToolCall()
				wall.toolCallTurn = event.Turn
				if !batch.isOpen {
					if event.Turn != lateTurn {
						// The late calls of an earlier response no longer
						// decide what a call is judged in.
						runtime.EndToolBatch()
					}
					batch.isOpen = true
					runtime.BeginToolBatch()
				}
				switch {
				case !event.isOpeningCall:
					o.answerToolCall(ctx, event, &batch, &guard, session, runtime, actions, recorder, log)
					if batch.hasToolProgress {
						// Progress (#635), before anything queued while a
						// slow tool ran: its wait line's playback included.
						ackLoop.startOver("TOOL", runtime, log)
					}
				case event.isLate:
					// The response's end has passed and nothing of it was
					// heard: refused now, with the opening's other calls
					// (#998). Whether the opening is owed was settled then.
					opening.turn = event.Turn
					opening.refuseOpeningCall(event, false, runtime, recorder, log)
					o.settleOpening(&opening, session, runtime, actions, recorder, log)
				default:
					// The opening's own response, nothing of it heard yet: its
					// end decides whether the call runs (#733).
					opening.holdOpeningCall(event, log)
				}
				if event.isLate {
					// No TURN_DONE is coming to close its batch (#998).
					lateTurn = event.Turn
					if !closeBatch(event.Turn, true) && !event.isOpeningCall {
						// The answer asked for a turn after the response's
						// TURN_DONE, so nothing else marks that turn as the
						// reply to a tool's result.
						claims.onToolReplyComing()
					}
				}

			case EventTypeNoInput:
				guard.onSilence()
				if actions.isSettlingHandover() {
					// The caller was told they are being put through and
					// hears nothing until the switch settles it.
					continue
				}
				if actions.isTailCutNow() {
					// The customer spoke over the last of the closing line:
					// nothing is asked for, and the ending's cap bounds the
					// wait (#1245).
					continue
				}
				if isLimitWaiting {
					enforceLimit(limitCallerSilent, event.Turn)
					continue
				}
				// A call assistant's ending waiting for the floor (#743):
				// the silence says it is free. Over an ending that came
				// meanwhile it changes nothing, and the silence is handled as
				// any other.
				if assistant.isWaiting &&
					o.endForAssistant(&assistant, false, event.Turn, session, runtime, actions, log) {
					continue
				}
				if ackLoop.isWaiting &&
					o.endForAckLoop(&ackLoop, false, event.Turn, isLimitWaiting, assistant.isWaiting,
						session, runtime, actions, log) {
					continue
				}
				// A caller turn the engine dropped, with words in it, is
				// not silence (#448); without words it stays one.
				callerWords := ""
				if event.IsCallerUnanswered {
					callerWords = event.Text
				} else {
					ackLoop.reset()
				}
				o.handleDeadAir(session, runtime, actions, claims.hasFarewellWithoutHangup(), &claims,
					&guard, callerWords, event.Turn, log)
				claims.consumeFarewell()

			case EventTypeTurnDone:
				if isApplicationAside(event, &wall) {
					// The wait line said while a tool ran (sayWaitLine). It
					// is not a reply to the caller (the wall), not a turn
					// whose words a tool must back (claims), and not the
					// closing line an armed ending waits for (actions); the
					// tool batch it was said in was closed by its own
					// response's TURN_DONE, which came first.
					continue
				}
				// The opening's own calls first (#733): run if its response was
				// heard after all, refused if not. Then an opening that played
				// nothing is said again, after the refusals (nothing_played.go).
				openingRefusals, turnRefusals := o.settleOpeningCalls(ctx, &opening, event, &batch, &guard,
					session, runtime, actions, recorder, log)
				if event.isOpeningUnplayed || event.isOpeningDropped || openingRefusals > 0 {
					opening.turn = event.Turn
					opening.isUnplayed = opening.isUnplayed || event.isOpeningUnplayed
					opening.isDropped = opening.isDropped || event.isOpeningDropped
					o.settleOpening(&opening, session, runtime, actions, recorder, log)
				}
				guard.onTurnDone(event.Turn)
				// A goodbye whose only tool call was a refused hangup of a
				// silent caller is a goodbye without a hangup: the call ends
				// on it (#1186).
				isBareGoodbye := event.HasAudio && batch.isOnlyCallerSilentRefusals() &&
					isGoodbye(event.soFar.text)
				reportClaims(event.Turn, claims.onTurnDone(event.Turn,
					event.Turn == wall.toolCallTurn && !isBareGoodbye, actions.isArmed()))
				if event.IsInterrupted {
					claims.onTurnInterrupted()
				}
				fw.onTurnDone(event.Turn, event.IsInterrupted, claims.hasFarewellWithoutHangup())
				if out, ok := claims.takeCueOutcome(); ok {
					o.reportClaimCueOutcome(out, event.Turn, event.IsInterrupted, log)
				}
				actions.onTurnEnd(event)
				// The line of a non-terminal phase is judged before the batch
				// closes: closing it may move the call and ask for another line
				// (#797, phase_line.go).
				if event.isPhaseLine {
					o.onPhaseLineTurnDone(event, event.Turn == wall.toolCallTurn, session, runtime,
						actions, log)
				} else {
					o.onPhaseLineOtherTurnDone(actions, log)
				}
				wall.onTurnDone(event.Turn, event.IsInterrupted, runtime)
				// After the claim watch and the wall: both note a tool-call turn
				// as one whose reply is a tool's, which a quiet close undoes,
				// one followed by the phase's line included (#797).
				isCut := event.IsInterrupted || bargedTurn == event.Turn
				ended.spoke = (event.HasAudio || isCut) && (!event.isUnheard || event.isUnheardByCallerSpeech)
				ended.isUnheard, ended.isCut, ended.words = event.isUnheard, isCut, event.soFar.text
				if !closeBatch(event.Turn, false) && turnRefusals > 0 && session.CanAnswerQuietly() {
					// The opening's own calls are answered without a turn
					// (opening_calls.go): no reply to them is coming.
					claims.onToolReplyNotComing()
					runtime.OnToolReplyNotComing()
				}

			case EventTypeBargeIn:
				o.onPhaseLineCallerActed(actions, log)
				bargedTurn = event.Turn
				actions.onBargeIn(event)
				claims.onBargeIn(event.Turn)
				guard.value.onBargeIn(event)
				fw.due = nil
				guard.onCallerActed()

			case EventTypePlaybackDone:
				// A limit waiting for the floor goes first, ahead of the
				// turns-without-a-tool wall: both would close the call, and
				// the limit is the one that says why.
				if isLimitWaiting {
					if !actions.isArmed() {
						// A PLAYBACK_DONE already queued when the next turn
						// began is stale: the floor is held again, and the
						// backstop still bounds the wait.
						if session.isHoldingTheFloor() {
							log.Info("time limit still waiting: the bot holds the floor again")
							continue
						}
						enforceLimit(limitFloorFree, event.Turn)
						continue
					}
					// The turn that held the floor armed an ending of its
					// own; that ending, bounded by its grace cap, is the one.
					log.Info("call reached its time limit while an ending was armed; the armed action ends it")
					isLimitWaiting = false
					limitDue = nil
				}
				// A call assistant's ending waiting for the floor (#743),
				// after the time limit, which says why the call ends, and as
				// it does: a stale PLAYBACK_DONE keeps it waiting, and an
				// ending armed or decided meanwhile is the one, left to the
				// handling below.
				if assistant.isWaiting {
					if !actions.isArmed() && session.isHoldingTheFloor() {
						log.Info("a call assistant's ending is still waiting: the bot holds the floor again")
						continue
					}
					if o.endForAssistant(&assistant, false, event.Turn, session, runtime, actions, log) {
						continue
					}
				}
				// The caller having heard the wait line runs nothing: it is
				// neither a closing line nor a reply (see TURN_DONE).
				if isApplicationAside(event, &wall) {
					continue
				}
				// An acknowledgement-loop ending waiting for the floor (#635).
				// Busy, the playback is handled as any other.
				if ackLoop.isWaiting {
					if isAckLoopFloorBusy(session, finalsRead) {
						log.Info("acknowledgement-cut loop ending is still waiting: the floor is busy")
					} else if o.endForAckLoop(&ackLoop, false, event.Turn, isLimitWaiting, assistant.isWaiting,
						session, runtime, actions, log) {
						continue
					}
				}
				// The wall's close, when this turn crossed it, wins over a
				// re-ask: the call is ending, not being asked to act.
				isWallClosing := wall.crossedInTurn != 0 && wall.crossedInTurn == event.Turn
				o.handlePlaybackDone(event.Turn, event.HasAudio, &wall, session, runtime, actions, log)
				if event.HasAudio {
					claims.onAudioPlayed(event.Turn)
					fw.onAudioPlayed()
				}
				c := claims.onPlaybackDone(event.Turn)
				if c != nil && !isWallClosing {
					o.reAskClaim(*c, event.Turn, &claims, session, runtime, actions, log)
				}
				// Last: the wall's close and a re-ask have had their say, and
				// a call they are acting on is not left on the bot's goodbye.
				o.checkOwnFarewell(&fw, &claims, c != nil || claims.standingClaim() != nil,
					isLimitWaiting, session, runtime, actions, log)
				// After a re-ask of a claim or a farewell has had its say: the
				// line not said is asked for again only when nothing else is
				// (phase_line.go).
				o.onPhaseLinePlaybackDone(event, session, runtime, actions, log)

			case EventTypeFailed:
				if actions.isSettlingHandover() {
					// The caller is already being moved, unconfirmed; a
					// rescue would be a second transfer racing it.
					log.Warn("conversation failed while a transfer was unconfirmed; leaving the caller to it",
						"reason", event.Text)
					return
				}
				if actions.hasTransferFailed() {
					// The rescue is a transfer, and a transfer on this call
					// has already been sent and never ran: a second one could
					// race it (handover.go). The bot leg goes, unmarked, and
					// the dialplan sends the caller to the number's fallback
					// queue, as it does for any bot that vanished.
					log.Warn("conversation failed after a transfer that never ran; "+
						"leaving the caller to the dialplan's fallback, with no second transfer",
						"reason", event.Text)
					recorder.markFailed(hangupCauseMediaOrProvider)
					session.Close(context.Background())
					return
				}
				// The conversation cannot continue; the caller still can.
				log.Warn("conversation failed, rescuing the caller",
					"reason", event.Text)
				recorder.markFailed(hangupCauseMediaOrProvider)
				actions.rescueCaller()
				return

			case EventTypeEnded:
				return
			}
		}
	}
}

// after is drive's clock: time.After, whose timer is collected once nobody
// holds its channel, so a clock drive stops reading needs no stopping.
func (o *Orchestrator) after(d time.Duration) <-chan time.Time {
	if o.budgetAfter != nil {
		return o.budgetAfter(d)
	}
	return time.After(d)
}

// reportUnbackedClaim records a claim the bot made with no tool call behind
// it (claimWatch). It is counted, logged and written to the call's record, so
// the rate can be measured and the engines compared (#44); what is done about
// a lookup, transfer or message claim is reAskClaim's and handleDeadAir's
// (#438). The log carries the words that matched and not the line, which is
// the transcript's to keep.
//
// The claim is also stamped on the caller's channel as soon as it is recorded,
// not only at a handover: a session cut mid-call falls back to a queue without
// one, and the human path's row has to carry what the bot claimed.
func (o *Orchestrator) reportUnbackedClaim(turn int, c claim, recorder *callRecorder,
	actions *callActions, log *slog.Logger) {
	log.Warn("the bot claimed an action no tool call backs",
		"claim", c.kind, "turn", turn, "phrase", c.phrase)
	obs.RecordUnbackedClaim(c.kind, o.cfg.Profile.Name)
	recorder.markUnbackedClaim(c.kind)
	if actions.callerChannel != "" {
		actions.stampUnbackedClaims(recorder)
	}
}

// reAskClaim asks the model once, at the end of the turn that made it, to do
// what an unbacked lookup, transfer or message claim said it was doing (#438).
// The caller has heard the promise by now and is waiting; the model is the only
// one who can make it true, and the cue says which tool and that nothing has
// run. It is not sent when the call is ending or being handed over, when the
// phase is terminal, or when the bot has the floor again.
func (o *Orchestrator) reAskClaim(c claim, turn int, claims *claimWatch, session *Session,
	runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	if actions.isArmed() || actions.isSettlingHandover() || runtime.Engine().IsTerminal() ||
		session.isHoldingTheFloor() {
		return
	}
	o.sendClaimCue(c, turn, claimCueOnPlayback, false, "", claims, session, runtime, actions, log)
}

// sendClaimCue sends the cue for a claim and records that the next finished
// turn answers it. A dead-air cue that could not be sent leaves the silence
// watched, as handleDeadAir's own does (#228). One sent at PLAYBACK_DONE needs
// nothing of the kind: the session arms the dead-air watch after every
// PLAYBACK_DONE itself, and a stray re-arm request would outlive that cycle.
func (o *Orchestrator) sendClaimCue(c claim, turn int, trigger string, isCallerSilent bool,
	callerWords string, claims *claimWatch, session *Session, runtime *flow.Runtime, actions *callActions,
	log *slog.Logger) {

	tools := claimTools(runtime, c.kind)
	cue := claimCue(runtime.Engine().Lang(), c, tools, isCallerSilent, callerWords)
	if err := session.SendCue(cue); err != nil {
		log.Warn("could not re-ask an unbacked claim", "claim", c.kind, "turn", turn,
			"trigger", trigger, "error", err)
		if trigger == claimCueOnNoInput && !actions.isArmed() {
			session.RewatchDeadAir()
		}
		return
	}
	claims.cueSent(c.kind, trigger)
	log.Info("asked the bot to act on a claim no tool call backs",
		"claim", c.kind, "turn", turn, "trigger", trigger, "tools", tools)
}

// reportClaimCueOutcome records how a claim cue fared once the turn that
// answered it is done: backed when that turn called a tool. A turn the caller
// cut off with no call in it says nothing about the cue.
func (o *Orchestrator) reportClaimCueOutcome(out claimCueOutcome, turn int, isInterrupted bool,
	log *slog.Logger) {

	if isInterrupted && !out.isBacked {
		return
	}
	outcome := obs.ClaimCueNotBacked
	if out.isBacked {
		outcome = obs.ClaimCueBacked
	}
	log.Info("a claim cue was answered", "claim", out.kind, "turn", turn,
		"trigger", out.trigger, "outcome", outcome)
	obs.RecordClaimCue(out.kind, o.cfg.Profile.Name, out.trigger, outcome)
}

// hangupCauseMediaOrProvider is what a failed AI call is released with: the
// bot could not go on, and nothing says which half of it broke.
const hangupCauseMediaOrProvider = "MEDIA_OR_PROVIDER_FAILURE"

// answerToolCall runs a tool the model asked for, answers it, and follows up
// whatever phase change the result caused. A result that stays in the phase
// but changes what the phase's instruction renders (a lookup that overwrites a
// slot the instruction quotes) re-pins the standing instructions too, before
// the answer, so the turn it asks for already runs under the fresh text and
// not under the previous record's.
//
// One move is answered differently: into a terminal phase that has a line of
// its own, on a profile that puts that line in the tool result (any profile
// without Profile.RequiresTerminalAnnounce). There the tool result's hint IS
// the line — SayExactly in place of the new phase's instruction — and the turn
// the result produces is the line's turn; nothing else is asked for. Asking for
// the line in a turn of its own on top of the result, as every other move does,
// lost to the result on qwen every time it was measured (0 of 7): the model
// answers the last thing on the caller's side of the conversation, which is the
// tool result, over a per-response override. With the line in the result it was
// said 7 of 7 on qwen, and as often as the other path on openai
// (docs/design/qwen-findings.md, W-Q1).
//
// A line in the result is a request the model may not follow. In a batch that
// ends the call (record_lead and hangup in one response) the single turn that
// answers both results followed the talk phase's instruction for the first
// instead (#262); the closing-line accounting holds that turn's words against
// the line and asks for it once more (callActions.onTurnDone).
//
// Doubao keeps its own SpeakText, because that is exact by construction and a
// direction to a model is not. A phase that is not terminal keeps it on every
// client: the direction would stay in the history and nobody has measured what
// it does to the turns after it.
//
// That SpeakText waits for the batch: the call belongs to a response that may
// ask for more tools, and a line pre-empts. Said now, it would cancel the
// response before its later calls arrived, and on doubao, which
// wait for every call's answer, it would go out while one was still owed.
// closeToolBatch says it once the response is over and every call answered.
//
// On an engine that puts a mid-call line's direction in the conversation
// (Profile.NeedsDirectedLineInConversation, qwen) and can answer without a
// turn, the answers of such a batch wait for it too (#797, isHeldForLine):
// the move's, and every later one while the line is still owed. Answered the
// ordinary way, each asked for a turn that the line then cancelled, and a few
// words of that turn could reach the caller ahead of the line.
func (o *Orchestrator) answerToolCall(ctx context.Context, event Event, batch *toolBatch,
	guard *answerGuard, session *Session, runtime *flow.Runtime, actions *callActions,
	recorder *callRecorder, log *slog.Logger) {

	recorder.toolCallAt(event.ToolName, event.ToolArgs, event.TurnStartedAt)
	if runtime.IsHTTPTool(event.ToolName) {
		// A slow tool must not keep the closing line, nor the answers before it
		// (#382).
		if batch.clip != nil {
			o.startClip(batch, false, session, runtime, actions, recorder, log)
		} else if batch.isDeferred {
			o.releaseHeld(batch, session, recorder, log)
		}
	}
	// Asked before the call runs: Dispatch can move the phase, and the tool is
	// judged in the phase it was called in. So is whether this is a hangup the
	// guard has no words to judge, counted if it runs (#553), and the phase the
	// call is in as it arrives, which the count names.
	isSlotTool := runtime.IsSlotTool(event.ToolName)
	isWordless := isWordlessHangup(event, runtime, actions)
	wasAllowed := runtime.IsToolAllowed(event.ToolName)
	node := runtime.Engine().NodeID()
	var output, moved string
	isReplayOwed, didDispatch := false, false
	refusal := o.refusesHangup(event, batch, guard, session.CanAnswerQuietly(), runtime, actions, log)
	var replay *openCut
	record := recorder.toolResult
	// run is the call past the guards of its move: a slot value is judged
	// against the caller's words (#198, value_guard.go), and the tool runs.
	run := func() {
		question, isContradicted := o.judgeSlotValue(event, &guard.value, session, runtime, actions, log)
		if question != "" {
			output = question
			return
		}
		if isContradicted {
			record = recorder.contradictedResult
		}
		o.keepRefused(event, &guard.value, runtime, recorder, log)
		didDispatch = true
		isDoNotCall := runtime.IsDoNotCallWhileClosing(event.ToolName, event.ToolArgs)
		output, moved = o.dispatch(ctx, event, batch, session, runtime, actions, log)
		if isDoNotCall && runtime.IsDoNotCallKept() {
			actions.answerCutClosingLine()
		}
	}
	switch {
	case refusal != refusalNone:
		// The response was answering the caller, or the caller has done nothing
		// the reason could name: what was said plays on, and nothing runs. This is the refusal that asks for a turn; a held one
		// is sent quietly with its other text (closeToolBatch).
		output = refusal.output(runtime, event.ToolName, true, false)
	case event.cut != nil && runtime.CanMoveOnTool(event.ToolName) &&
		o.refusesOnCut(event, session, runtime, actions, &output, &isReplayOwed, log):
		// The engine cut the bot for a bare acknowledgement, or the opening
		// for a greeting or for words no transcript made known, and this
		// response answers it: a tool that would move the call is refused as a
		// conversation, and a tool that only reads is not (docs/design/11).
		// A cut of the opening that the wait settled is said again here, once
		// the refusal is answered, as when the final lands while the call
		// waits: no transcript will bring it to the drive loop (#610).
		if isReplayOwed {
			defer o.sayOpeningAgain(event.cut, session, runtime, actions, log)
		}
	case runtime.ClaimsInterest(event.ToolName, event.ToolArgs):
		// A call that would record the customer's interest is judged on the
		// timing and the words of the caller utterance it answers (#612,
		// lead_guard.go), before anything runs. Refused, it is a conversation;
		// under guard A the opening is said again once the refusal is answered,
		// as on a cut the wait settled, and under the offer rule (#715) on its
		// budget of two.
		var isRefused bool
		var replays int
		output, replay, replays, isRefused = o.refusesInterest(event, &guard.interest, session, runtime, actions, log)
		if !isRefused {
			run()
			break
		}
		if replay != nil {
			defer o.sayOpeningAgainWithin(replay, replays, session, runtime, actions, log)
		}
	default:
		run()
		if isWordless && flow.IsToolOutputOK(output) {
			// Counted, never acted on: the hangup runs as it would anyway.
			guard.wordless.onHangupPassed(flow.ParseHangupReason(event.ToolArgs), event.Turn, node)
		}
	}
	if event.ToolName != flow.ToolHangup && !flow.IsToolOutputOK(output) {
		actions.onToolRefused(event.Turn)
	}
	if didDispatch && wasAllowed && (flow.IsToolOutputOK(output) || moved != "") {
		batch.hasToolProgress = true
	}

	// Into a closing phase that has a line of its own, the line is the only
	// goodbye (#441): whatever the response that made this call says is not
	// played, on either path below. Before the answer, which is what brings
	// the line's turn into being; the muting is fenced off at that turn.
	if moved != "" && runtime.Engine().IsTerminal() && runtime.Announce() != "" {
		flush := session.MuteTurn(event.Turn, event.ToolName)
		recorder.markPlaybackMarks(flush.marks)
	}

	// Into a closing phase with no line of its own, nothing more is said
	// (#739): no turn is asked for, and the ending runs once what is already
	// queued has played. Every answer from then on goes the same way, the rest
	// of this response's and any later one's; a terminal phase is never left,
	// so no later move of the response can take it back.
	if (moved != "" && runtime.Engine().IsSilentTerminal()) || session.isSealedNow() {
		o.answerInSilence(event, output, moved, refusal, record, batch, session, runtime, actions, recorder, log)
		return
	}

	if !o.isLineTheToolAnswer(moved, runtime) {
		// Decided before the result is written. A refusal moves nothing, so
		// the batch it reads is the same here as below.
		isRefusalHeld := refusal != refusalNone && o.isRefusalHeld(batch, session, actions)
		if !isRefusalHeld {
			// A held refusal's line is written when it is sent: which text it
			// carries is decided then.
			record(event.ToolName, output, moved)
		}
		if moved == "" && runtime.IsInstructionStale() {
			// Nothing is armed and no line is said: the phase did not change.
			// A move later in the batch re-pins through enterPhase anyway.
			log.Info("a tool result changed the phase's instruction; re-pinning",
				"tool", event.ToolName, "node", runtime.Engine().NodeID())
			if err := session.Reinstruct(runtime.Instructions()); err != nil {
				log.Warn("could not update instructions", "error", err)
			}
		}
		if moved != "" {
			// A phase change re-pins the standing instructions, which is what
			// keeps collected facts alive past a provider's context limits.
			// It goes BEFORE the answer: the answer is what asks the model for
			// its next turn, and a turn asked for first runs under the phase
			// the call just left (the model answered the new phase's question
			// with the old phase's instruction). Same order as the terminal
			// path below. A later move in the batch replaces this one's line.
			o.enterPhase(moved, session, runtime, actions, log)
			batch.lineOwedIn = ""
			if runtime.Announce() != "" {
				batch.lineOwedIn = moved
			}
		}
		if isRefusalHeld {
			batch.held = append(batch.held, heldAnswer{id: event.ToolCallID, tool: event.ToolName,
				output: output, refusal: refusal})
			batch.isHeldForLine = batch.isHeldForLine || batch.lineOwedIn != ""
			log.Debug("a refused hangup's answer waits for the end of the response",
				"node", runtime.Engine().NodeID())
			return
		}
		if o.isHeldForLine(batch, session, actions) {
			batch.held = append(batch.held, heldAnswer{id: event.ToolCallID, tool: event.ToolName, output: output})
			batch.isHeldForLine = true
			log.Debug("an answer of a batch that owes the phase's line waits for the end of the response",
				"tool", event.ToolName, "node", runtime.Engine().NodeID(), "lineOwedIn", batch.lineOwedIn)
			return
		}
		if o.isAnswerHeld(isSlotTool, output, batch, session, runtime, actions) {
			batch.held = append(batch.held, heldAnswer{id: event.ToolCallID, tool: event.ToolName, output: output})
			log.Debug("a slot tool's answer waits for the end of the response",
				"tool", event.ToolName, "node", runtime.Engine().NodeID())
			return
		}
		o.answerNow(event, output, batch, session, runtime, recorder, log)
		return
	}
	// The line rides in this answer; an earlier move's line is superseded.
	batch.lineOwedIn = ""

	if clip := o.closingClip(event, batch, session, runtime); clip != nil {
		// The platform says the line itself at the end of this response
		// (closeToolBatch); no answer of the batch asks for a turn (#382).
		output = provider.MergeHint(output, lineBeingSaid(clip.text, runtime.Engine().Lang()))
		record(event.ToolName, output, moved)
		o.enterPhase(moved, session, runtime, actions, log)
		batch.clip, batch.clipAnswers = clip, answeredSeq(event)
		actions.useClip(clip)
		batch.held = append(batch.held, heldAnswer{id: event.ToolCallID, tool: event.ToolName, output: output})
		log.Info("the phase's own line is played from its clip; the tool's answer asks for no turn", "node", moved)
		return
	}

	// The flow's own hint for the move is the new phase's instruction; the
	// line replaces it, in the language the line is written in. The phase's
	// instruction still reaches the model, as the standing instructions.
	output = provider.MergeHint(output,
		provider.SayExactly(runtime.Announce(), runtime.Engine().Lang()))
	record(event.ToolName, output, moved)

	// Before the answer, both of them. The instructions first, so the turn the
	// answer asks for runs under the terminal phase's. The ending second: it
	// remembers the turn in progress and waits for the playback of a later
	// one, and the answer is what brings the line's turn into existence —
	// arming after it would race that turn into being before it was recorded,
	// and no playback would ever count.
	o.enterPhase(moved, session, runtime, actions, log)
	log.Info("the tool's answer asks for the phase's own line", "node", moved)
	o.answerNow(event, output, batch, session, runtime, recorder, log)
}

// answerNow sends a tool call's answer, asking the model for the turn that
// answers it, after the answers held back for the batch (releaseHeld). Every
// answer that is not held goes this way, and it is what makes the batch one
// that asked for a turn: the answers after it ride on that turn. Where the line
// of a closing phase may be played from a clip, it is sent, and the turn asked
// for, at the end of the response (isAnswerDeferred).
func (o *Orchestrator) answerNow(event Event, output string, batch *toolBatch,
	session *Session, runtime *flow.Runtime, recorder *callRecorder, log *slog.Logger) {

	if o.isAnswerDeferred(batch, runtime) {
		batch.held = append(batch.held, heldAnswer{id: event.ToolCallID, tool: event.ToolName, output: output})
		batch.isTurnAsked, batch.isDeferred = true, true
		return
	}
	o.releaseHeld(batch, session, recorder, log)
	batch.isTurnAsked = true
	if err := session.AnswerTool(event.ToolCallID, output); err != nil {
		log.Warn("could not answer a tool call", "tool", event.ToolName, "error", err)
	}
}

// answerInSilence answers a tool call on a call that is ending in a terminal
// phase with no line of its own, or is moving into one with this call (moved):
// a terminal phase says its announce and nothing else (#739).
//
// The move first, in this order. The session is sealed after the turn that
// made the call (Session.sealAfter): that turn and any earlier tail play to
// their end, and no later turn is heard, whoever asks for it; a later turn
// that began while the tool ran is fenced, and only if it has already queued
// audio is the queue flushed, ahead of it too (sealAfter). The phase is
// entered (enterPhase: the standing instructions re-pinned, a FLOW_END hangup
// armed unless the tool armed its own ending, hangup or transfer_to_agent), and
// the armed ending is made a silent one (callActions.markSilent): no closing
// line is owed, and the ending runs once what is queued has played, from the
// end of this response (closeToolBatch, which starts that watch once the
// response's last call is in and the last move is known).
//
// Then the answers, this one and any held for the batch, in the order the
// calls came: all of them without asking for a turn, so the conversation has
// every result and nothing is owed for any of them (askedForATurn is never
// claimed, so no floor is held for one). A model that cannot answer without a
// turn (doubao, which cannot publish such a flow but may run a stored
// revision) is answered the ordinary way, and the turn that brings is muted
// by the seal. A held refusal of a hangup goes with the text for a refusal
// read with the caller's next words, as a quiet one does in closeToolBatch.
func (o *Orchestrator) answerInSilence(event Event, output, moved string, refusal guardRefusal,
	record func(name, output, movedTo string), batch *toolBatch, session *Session, runtime *flow.Runtime, actions *callActions,
	recorder *callRecorder, log *slog.Logger) {

	if batch.isDeferred {
		// The turn they ask for is muted by the seal, as if they had gone out.
		o.releaseHeld(batch, session, recorder, log)
	}
	if moved != "" {
		session.sealAfter(event.Turn)
		batch.isSilent = true
		batch.lineOwedIn = ""
		o.enterPhase(moved, session, runtime, actions, log)
		actions.markSilent()
		log.Info("the call moved into a closing phase with no line of its own; nothing more is said, "+
			"and the call ends once what is already queued has played",
			"tool", event.ToolName, "node", moved, "turn", event.Turn,
			"isQuietAnswer", session.CanAnswerQuietly())
	}
	held := batch.held
	batch.held = nil
	for _, answer := range held {
		heldOutput := answer.output
		if answer.refusal != refusalNone {
			heldOutput = answer.refusal.output(runtime, answer.tool, false, false)
			recorder.toolResult(answer.tool, heldOutput, "")
		}
		o.answerWithoutATurn(answer.id, answer.tool, heldOutput, session, log)
	}
	if refusal != refusalNone {
		output = refusal.output(runtime, event.ToolName, false, false)
	}
	record(event.ToolName, output, moved)
	o.answerWithoutATurn(event.ToolCallID, event.ToolName, output, session, log)
}

// answerWithoutATurn sends a tool call's answer asking for no turn
// (Session.AnswerToolQuietly), or, on a model that cannot, the ordinary way,
// whose turn the session's seal mutes (answerInSilence).
func (o *Orchestrator) answerWithoutATurn(id, tool, output string, session *Session, log *slog.Logger) {
	if session.CanAnswerQuietly() {
		if err := session.AnswerToolQuietly(id, output); err != nil {
			log.Warn("could not answer a tool call quietly", "tool", tool, "error", err)
		}
		return
	}
	log.Info("this provider takes a tool result only with a turn; the turn it brings is not played",
		"tool", tool)
	if err := session.AnswerTool(id, output); err != nil {
		log.Warn("could not answer a tool call", "tool", tool, "error", err)
	}
}

// isAnswerHeld reports whether a tool call's answer is held back until its
// response ends, to be sent without asking for a turn when the response spoke
// and the batch ends in a phase where the caller speaks next
// (Node.IsCallerNext). It is decided at the call only so far as the answer
// can be: that the batch can still end quietly. Whether it does is not known
// until TURN_DONE (closeToolBatch), since a later tool of the batch may move
// the call, or be one that must be answered with a turn.
//
// All of these hold at the call:
//
//   - the flow declares a caller-next phase and the model can answer quietly;
//     otherwise nothing is ever held, and answers go out as they arrive;
//   - the tool is a slot tool and its result is ok: a refusal gets a turn, so
//     the model can correct itself;
//   - no answer of the batch has asked for a turn already: one that did covers
//     the rest;
//   - nothing is armed and no phase line is owed by this move: those need the
//     turn the answer asks for, or, where the line's own turn follows the
//     answers, hold them for it (isHeldForLine, asked first).
func (o *Orchestrator) isAnswerHeld(isSlotTool bool, output string, batch *toolBatch,
	session *Session, runtime *flow.Runtime, actions *callActions) bool {

	return isSlotTool &&
		!batch.isTurnAsked &&
		batch.lineOwedIn == "" &&
		session.CanAnswerQuietly() &&
		runtime.Engine().Spec().HasCallerNextPhase() &&
		flow.IsToolOutputOK(output) &&
		!actions.isArmed()
}

// isHeldForLine reports whether a tool call's answer is held back until its
// response ends because the batch owes a phase's line (#797): this call or an
// earlier one of the batch moved the call into a phase it goes on from, with
// a line of its own (toolBatch.lineOwedIn). Any answer, whatever the tool and
// whatever its result: the line's turn is the one that follows them.
// closeToolBatch sends them without a turn, then asks for the line, if the
// line is still owed then; otherwise the ordinary way.
//
// Only where the line is asked for with its direction in the conversation as a
// caller message (answersAheadOfLine). Not when an answer of the batch has
// already asked for a turn (the rest ride on it, and the line pre-empts it)
// or an ending is armed (an armed ending keeps its path).
func (o *Orchestrator) isHeldForLine(batch *toolBatch, session *Session, actions *callActions) bool {
	return batch.lineOwedIn != "" &&
		!batch.isTurnAsked &&
		!actions.isArmed() &&
		o.answersAheadOfLine(session)
}

// answersAheadOfLine reports whether the answers of a batch that owes a
// phase's line go without a turn ahead of the line (#797): on a model that can
// answer without one, and a profile that puts a mid-call line's direction in
// the conversation as a caller message (NeedsDirectedLineInConversation). The
// line's turn is then made with the results in view and the direction as the
// last caller message. With the per-response override alone a line after a
// quiet result was said 0 of 3 (qwen-findings W-Q1), so a profile without the
// trait keeps the result's own turn, which the line cancels.
func (o *Orchestrator) answersAheadOfLine(session *Session) bool {
	return o.cfg.Profile.NeedsDirectedLineInConversation && session.CanAnswerQuietly()
}

// isRefusalHeld reports whether the answer guard's refusal of a hangup (#484)
// is held back until its response ends, to be sent without asking for a turn
// if the batch can go quiet (closeToolBatch, #555). As for a slot tool's
// answer (isAnswerHeld): only on a model that can answer quietly, with no
// answer of the batch that asked for a turn already and nothing armed, and no
// phase line owed, unless the line's turn follows the batch's answers
// (answersAheadOfLine, #797). Otherwise it goes out at once, the ordinary way.
func (o *Orchestrator) isRefusalHeld(batch *toolBatch, session *Session, actions *callActions) bool {
	return !batch.isTurnAsked &&
		(batch.lineOwedIn == "" || o.answersAheadOfLine(session)) &&
		session.CanAnswerQuietly() &&
		!actions.isArmed()
}

// releaseHeld sends the answers held for the batch the ordinary way, in the
// order they were made: the first asks for the turn and the rest ride on it.
// A held refusal goes with the text that asks for a turn, which it was made
// with, and its line is written to the transcript now.
func (o *Orchestrator) releaseHeld(batch *toolBatch, session *Session, recorder *callRecorder,
	log *slog.Logger) {

	held := batch.held
	batch.held, batch.isDeferred = nil, false
	for _, answer := range held {
		if answer.refusal != refusalNone {
			recorder.toolResult(answer.tool, answer.output, "")
		}
		if err := session.AnswerTool(answer.id, answer.output); err != nil {
			log.Warn("could not answer a tool call", "tool", answer.tool, "error", err)
		}
	}
}

// dispatch runs the tool a call asked for and returns what Runtime.Dispatch
// does. A built-in, a slot tool or record_lead runs here and answers at once.
//
// An HTTP tool can take up to its timeoutMs (10 s at most), and a caller must
// not sit through that in silence (#286): when it has not returned
// flow.ToolWaitLineAfter after it started, sayWaitLine decides whether the
// caller hears the wait line. So the tool runs on a goroutine of its own and
// this one waits for it, for the clock, and then for it again. Nothing else
// happens on the call's goroutine meanwhile, so the runtime and the engine are
// the tool's alone while it runs and the call's again once the result has
// been received: the single-owner rule holds, handed over twice through the
// result channel. What the wait touches — the session, the armed ending, the
// log — is safe from any goroutine. The model's own events queue up behind it.
//
// Once a batch has said its wait line, the rest of it runs here: a second line
// would only repeat the first. So does every tool on a provider that drops a
// tool result sent after a line (Profile.DropsToolResultAfterLine):
// there the caller would hear the line and then nothing.
func (o *Orchestrator) dispatch(ctx context.Context, event Event, batch *toolBatch,
	session *Session, runtime *flow.Runtime, actions *callActions,
	log *slog.Logger) (output, moved string) {

	if batch.isWaitLineSaid || o.cfg.Profile.DropsToolResultAfterLine ||
		!runtime.IsHTTPTool(event.ToolName) {
		return runtime.Dispatch(ctx, event.ToolName, event.ToolArgs)
	}
	line := runtime.ToolWaitLine()
	type result struct{ output, moved string }
	done := make(chan result, 1)
	go func() {
		output, moved := runtime.Dispatch(ctx, event.ToolName, event.ToolArgs)
		done <- result{output, moved}
	}()

	due, stop := o.startToolWait()
	defer stop()
	select {
	case r := <-done:
		return r.output, r.moved
	case <-due:
	}
	o.sayWaitLine(line, event.ToolName, batch, session, actions, log)
	r := <-done
	return r.output, r.moved
}

// startToolWait starts the wait line's clock (toolWaitDue).
func (o *Orchestrator) startToolWait() (<-chan time.Time, func()) {
	if o.toolWaitDue != nil {
		return o.toolWaitDue()
	}
	timer := time.NewTimer(flow.ToolWaitLineAfter)
	return timer.C, func() { timer.Stop() }
}

// sayWaitLine says the wait line for a tool still running at
// flow.ToolWaitLineAfter, if the caller would hear nothing else.
//
// Only when nothing is playing (Session.isQuiet): the model often speaks its
// own filler in the turn it calls the tool from, and that turn may have
// finished generating long before the caller has finished hearing it. Not
// over an armed ending either: the caller is about to be handed on or let go,
// and what they hear next is the closing line.
//
// The line goes out through SpeakAside, which is SpeakText with its turn
// marked (Event.IsAside), and the result is answered whenever it comes: the
// providers keep the answer's turn behind the line's (Realtime owes it past
// the line's request; doubao holds the result until the line's turn ends) and
// give it to a caller who talks over the line all the same.
//
// Unlike a phase's line (closeToolBatch), this one cannot wait for the batch:
// it is said precisely because a call of the batch is still owed. An engine
// that drops the owed call's result once a line has been spoken (doubao-findings
// W-D10) never gets here: dispatch keeps its tools synchronous.
func (o *Orchestrator) sayWaitLine(line, tool string, batch *toolBatch, session *Session,
	actions *callActions, log *slog.Logger) {

	switch {
	case line == "":
		return
	case actions.isArmed():
		log.Info("a tool is running long; no wait line over an armed ending", "tool", tool)
		return
	case !session.isQuiet():
		log.Info("a tool is running long; no wait line, the caller is hearing the bot", "tool", tool)
		return
	}
	if err := session.SpeakAside(line); err != nil {
		log.Warn("could not say the wait line", "tool", tool, "error", err)
		return
	}
	batch.isWaitLineSaid = true
	log.Info("a tool is running long; said the wait line", "tool", tool,
		"afterMs", flow.ToolWaitLineAfter.Milliseconds())
}

// isApplicationAside reports whether a TURN_DONE or PLAYBACK_DONE belongs to a
// turn that only said a wait line. A turn marked as one that made a tool call
// after all (a model that answered the line's request with a call) is the
// model's turn, and is counted as such.
func isApplicationAside(event Event, wall *turnsWithoutToolWatch) bool {
	return event.IsAside && event.Turn != wall.toolCallTurn
}

// isLineTheToolAnswer reports whether a tool result that moved the call to
// moved should carry the new phase's line itself, rather than have it asked for
// in a turn of its own: only into a terminal phase with a line, and only on a
// profile that puts that line in the result. See answerToolCall.
func (o *Orchestrator) isLineTheToolAnswer(moved string, runtime *flow.Runtime) bool {
	return moved != "" &&
		!o.cfg.Profile.RequiresTerminalAnnounce &&
		runtime.Engine().IsTerminal() &&
		runtime.Announce() != ""
}

// afterMove follows up a phase change: the standing instructions are re-pinned
// so collected facts survive a provider's context limits, the phase's own line
// is said where it has one, and a terminal phase ends the call once its closing
// words have been heard. Without that last rule a conversation that reaches
// goodbye simply stays open, with the bot politely re-engaging the silence
// forever.
//
// A terminal phase with no line of its own says nothing at all (#739): the
// session is sealed after afterTurn, the last turn before the event the move
// was decided on (the silence's, the crossing reply's playback, the moment
// the time limit was acted on), so a turn that began after it is muted even
// if drive saw it begin first (Session.sealAfter), and the ending runs once
// what is already queued has played (callActions.endOnceHeard). This is the
// path of the engine's own moves, which none of them follows with a cue.
//
// It reports whether the turn the move called for is settled: the new phase's
// own line was asked for, or the phase says nothing. A caller that was about
// to ask for a turn of its own (a goodbye cue) must not: the line is that
// turn, and a phase that says nothing has none.
func (o *Orchestrator) afterMove(moved string, afterTurn int, session *Session,
	runtime *flow.Runtime, actions *callActions, log *slog.Logger) (isTurnSettled bool) {

	if moved == "" {
		return false
	}
	if runtime.Engine().IsSilentTerminal() {
		session.sealAfter(afterTurn)
		o.enterPhase(moved, session, runtime, actions, log)
		actions.markSilent()
		log.Info("the flow moved the call into a closing phase with no line of its own; "+
			"nothing is asked of the model, and the call ends once what is already queued has played",
			"node", moved)
		actions.endOnceHeard()
		return true
	}
	o.enterPhase(moved, session, runtime, actions, log)
	// Last, and that ordering is load-bearing on a terminal phase. Arming
	// remembers the turn it happened in and waits for the playback of a later
	// one, because the closing line is spoken in a turn of its own. Asking for
	// the line first would race that turn into existence before the turn is
	// recorded, and then no playback would ever count: the call would end ten
	// seconds later on the grace cap, in silence the caller has to sit through.
	return o.sayPhaseLine(session, runtime, actions, log)
}

// sayPhaseLine asks for the current phase's own line, where it has one, and
// reports whether it did.
//
// The line of a phase the call goes on from is watched (phaseLineWatch, #797):
// if the turn that was asked to say it did not, it is asked for once more. A
// terminal phase's is checked by the armed ending instead
// (callActions.onTurnDone).
func (o *Orchestrator) sayPhaseLine(session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) bool {

	line := runtime.Announce()
	if line == "" {
		return false
	}
	node := runtime.Engine().NodeID()
	if runtime.Engine().IsTerminal() {
		if err := session.Speak(line, true); err != nil {
			log.Warn("could not say the phase's own line", "node", node, "error", err)
			return false
		}
		return true
	}
	if err := session.SpeakPhaseLineFor(node, line); err != nil {
		log.Warn("could not say the phase's own line", "node", node, "error", err)
		return false
	}
	actions.phaseLine.asked(node, line)
	return true
}

// toolBatch is the tool calls of one model response, answered one at a time as
// they arrive and closed by the response's TURN_DONE (Engine.BeginToolBatch).
// A call that arrives after that TURN_DONE (Event.isLate) is closed as soon as it
// is answered (#998). The engine's batch stays open behind it until another
// response's call or a TURN_DONE, so that the response's late calls are judged in
// one phase.
type toolBatch struct {
	isOpen bool
	// isWaitLineSaid says a tool of this batch ran long enough for the wait
	// line and it was said (sayWaitLine): one line covers the whole batch.
	isWaitLineSaid bool
	// lineOwedIn is the phase the batch's last move went to, when that phase
	// has a line of its own that waits for the batch to close
	// (answerToolCall). Empty is no line owed.
	lineOwedIn string
	// held are the answers kept back so far, in the order the calls came
	// (isAnswerHeld, isRefusalHeld, isHeldForLine). Empty once an answer has
	// asked for a turn.
	held []heldAnswer
	// isHeldForLine says an answer was held because the batch owed a phase's
	// line (isHeldForLine, #797). Such a batch goes without a turn only if the
	// line follows it; when a later move took the line back, it goes the
	// ordinary way.
	isHeldForLine bool
	// isTurnAsked says an answer of this batch has gone out with a request for
	// a turn (answerNow): the batch is answered the ordinary way.
	isTurnAsked bool
	// isDeferred says that request is still to be made: it waits, with the
	// answers, for the end of the response (isAnswerDeferred).
	isDeferred bool
	// clip is the closing line the platform says at the end of the response,
	// nil for none (closingClip). clipAnswers is the caller utterance that
	// response answers, and isClipStarted says the clip has been handed over
	// (startClip).
	clip          *lineClip
	clipAnswers   int
	isClipStarted bool
	// isSilent says the batch's last move went into a terminal phase with no
	// line of its own (answerInSilence, #739): every answer went without a
	// turn, and the batch's close starts the watch that ends the call once
	// what is queued has played.
	isSilent bool
	// hasToolProgress says a tool call of this batch was allowed, dispatched,
	// and succeeded or moved the call: progress, which starts ackLoopWatch's
	// run over (#635). A call refused before it ran, or one that failed and
	// moved nothing, is none.
	hasToolProgress bool
}

// heldAnswer is a tool call's answer kept back until its response ends.
type heldAnswer struct {
	id, tool, output string
	// refusal marks the answer guard's refusal of a hangup (#484, #1186),
	// held by isRefusalHeld rather than isAnswerHeld. Its output is the text
	// that asks for a turn; sent quietly, it carries the other one
	// (closeToolBatch). It is not in the transcript until it is sent.
	refusal guardRefusal
}

// hasCallerSilentRefusal reports whether the batch holds a refusal of a silent
// caller's hangup (#1186).
func (b *toolBatch) hasCallerSilentRefusal() bool {
	for _, answer := range b.held {
		if answer.refusal.isCallerSilent() {
			return true
		}
	}
	return false
}

// isOnlyCallerSilentRefusals reports whether every tool call of the batch was a
// silent caller's hangup that was refused (#1186), and none is answered yet: its
// response called no tool that ran.
func (b *toolBatch) isOnlyCallerSilentRefusals() bool {
	if !b.isOpen || b.isTurnAsked || b.isSilent || len(b.held) == 0 {
		return false
	}
	for _, answer := range b.held {
		if !answer.refusal.isCallerSilent() {
			return false
		}
	}
	return true
}

// closeToolBatch closes the batch of the response that has just finished, if
// there is one (the caller has ended the engine's batch, unless a late call is
// being closed): it sends the answers held for it and says the line its last
// move left owed. Every call of the batch has been answered by now: they all arrive
// before the response's TURN_DONE, or the batch is the one call that arrived
// after it, closed on what that TURN_DONE said (#998). A call that has moved on
// since, other than by a tool (the time limit), said its own phase's line on the
// way, and owes nothing more.
//
// The held answers go out one of three ways, decided once for the batch.
//
//   - Quietly, then the line (#797), when answers were held for a phase's line
//     (isHeldForLine) and the line is still owed in the phase the call is in,
//     with no answer of the batch that asked for a turn, nothing armed, and a
//     session that can still say a line (not sealed, not closed). The line's
//     turn follows the results; whether the response spoke does not matter.
//     The answers go first, so the line's turn is made with them in view.
//   - Quietly (Session.AnswerToolQuietly) when the response spoke (spoke:
//     audio queued, or the caller cut it; an unheard turn counts as speaking
//     only when the caller's speech cut it, because the caller is speaking
//     and the provider answers that speech itself, while an abandoned or
//     otherwise cancelled unheard turn does not, #789), the batch ended in a
//     phase where the caller speaks next, and nothing is owed to the caller:
//     no line, no armed ending, no answer of the batch that asked for a turn
//     or was held for a line a later move took back. The caller's reply, or
//     their silence, is the next turn.
//   - Otherwise the ordinary way, as if they had gone out at the call: the first
//     asks for the turn, the rest ride on it, ahead of a line still owed, which
//     pre-empts that turn.
//
// A line that cannot be asked for after the answers went quietly (its request
// failed on the way to the provider: the pre-checks leave nothing else) leaves
// no turn owed. The silence after the response is watched all the same: its
// own end armed the dead-air watch, audio or none, and nothing on this path
// makes that watch stale, so the caller is not left on a line nobody watches.
//
// The answer guard's refusal of a hangup (#484) is held under the same rules
// and goes quietly whenever they allow, whatever the response's words (words,
// the TURN_DONE's) ended in (#555): the response answered the caller, so the
// caller speaks next, or stays silent and the dead-air path asks them. A
// refusal that asked for a turn after an answer ending in a statement had qwen
// flash say the whole answer again. Sent quietly, it carries the text for a
// refusal read with the caller's next words (flow.Runtime.
// RefuseWhileAnswering). A batch that also holds slot answers is quiet only
// when they would be: in a caller-next phase.
//
// It reports whether the answers went quietly, so that the caller can tell the
// reply bookkeeping that no tool reply is coming (it runs after the turn was
// accounted for as one that made a tool call), and how many of them were
// refusals, so that it can tell the guard (answerGuard.
// onRefusalAnsweredQuietly).
//
// A quiet close followed by the line reports isQuiet too, and no refusals.
// isQuiet, because the turn that follows is the line's, not a reply to the
// results. No refusals, because the anything-else cue is owed to a dead air
// after the response's answer, and here the line is the last thing the caller
// hears (its TURN_DONE drops the cue anyway, answerGuard.onTurnDone).
//
// isAnswerCut says the caller cut the answer the response gave: a refusal sent
// quietly then does not say they heard it (#998).
//
// A batch that held answers and was closed on an unheard turn, when the line
// rule is not the one deciding it, logs one INFO line with its turn, how many
// answers were held and its decision (isQuiet), so that live calls can count
// it (#789).
func (o *Orchestrator) closeToolBatch(batch *toolBatch, spoke, isUnheard, isAnswerCut bool, turn int,
	words string, session *Session, runtime *flow.Runtime, actions *callActions,
	recorder *callRecorder, log *slog.Logger) (isQuiet bool, refusals int) {

	if !batch.isOpen {
		return false, 0
	}
	if batch.isSilent {
		// The response that moved the call into a closing phase with no line of
		// its own has ended, and every call of it went without a turn
		// (answerInSilence): no line, no held answer, and the call ends once
		// what is queued has played (#739).
		*batch = toolBatch{}
		actions.endOnceHeard()
		return true, 0
	}
	if batch.clip != nil {
		// The line of the closing phase is the platform's to say (#382), and
		// the model is asked for nothing.
		o.startClip(batch, isAnswerCut, session, runtime, actions, recorder, log)
		*batch = toolBatch{}
		return true, 0
	}
	node := runtime.Engine().NodeID()
	lineOwedIn := batch.lineOwedIn
	isLineDue := lineOwedIn != "" && lineOwedIn == node
	for _, answer := range batch.held {
		if answer.refusal != refusalNone {
			refusals++
		}
		if answer.refusal == refusalCallerSilentAgain {
			// It asks for no turn, whether or not the response spoke (#1186).
			spoke = true
		}
	}
	hasSlotAnswers := len(batch.held) > refusals
	isLineNext := isLineDue && batch.isHeldForLine && !batch.isTurnAsked && !actions.isArmed() &&
		!session.isSealedNow() && !session.isClosed()
	isQuiet = isLineNext || (len(batch.held) > 0 && !batch.isTurnAsked && !batch.isHeldForLine && spoke &&
		lineOwedIn == "" && !actions.isArmed() &&
		(!hasSlotAnswers || runtime.Engine().IsCallerNext()))
	if isUnheard && len(batch.held) > 0 && !isLineNext {
		log.Info("a tool batch was closed on an unheard turn",
			"turn", turn, "held", len(batch.held), "isQuiet", isQuiet)
	}
	if refusals > 0 {
		log.Info("the response whose hangup was refused has ended",
			"endsInQuestion", endsInQuestion(words), "isQuiet", isQuiet,
			"node", node)
	}
	switch {
	case isLineNext:
		log.Info("the batch's last move owes the phase's line; "+
			"tool results sent without asking for a turn, then the phase's line",
			"tools", len(batch.held), "refusals", refusals, "node", node)
		o.answerHeldQuietly(batch.held, isAnswerCut, session, runtime, recorder, log)
	case isQuiet:
		log.Info("the response answered the caller and the caller speaks next; "+
			"tool results sent without asking for a turn",
			"tools", len(batch.held), "refusals", refusals, "node", node)
		o.answerHeldQuietly(batch.held, isAnswerCut, session, runtime, recorder, log)
	default:
		o.releaseHeld(batch, session, recorder, log)
	}
	*batch = toolBatch{}
	if isLineDue && !o.sayPhaseLine(session, runtime, actions, log) && isLineNext {
		log.Warn("the phase's line could not be asked for after the batch's results went without a turn; "+
			"nothing is owed, and the silence after the response is watched", "node", node)
	}
	if isLineNext {
		return true, 0
	}
	return isQuiet, refusals
}

// answerHeldQuietly sends a batch's held answers without asking for a turn, in
// the order the calls came. A held refusal of a hangup carries the text for a
// refusal read with the caller's next words (flow.Runtime.
// RefuseWhileAnswering, or RefuseWhileAnsweringCut when isAnswerCut), and its
// line is written to the transcript now.
func (o *Orchestrator) answerHeldQuietly(held []heldAnswer, isAnswerCut bool, session *Session,
	runtime *flow.Runtime, recorder *callRecorder, log *slog.Logger) {

	for _, answer := range held {
		output := answer.output
		if answer.refusal != refusalNone {
			output = answer.refusal.output(runtime, answer.tool, false, isAnswerCut)
			recorder.toolResult(answer.tool, output, "")
		}
		if err := session.AnswerToolQuietly(answer.id, output); err != nil {
			log.Warn("could not answer a tool call quietly", "tool", answer.tool, "error", err)
		}
	}
}

// enterPhase re-pins the standing instructions for the phase the call has just
// moved to and, when that phase is terminal, arms the call's ending.
func (o *Orchestrator) enterPhase(moved string, session *Session,
	runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	// The call has left the entry phase: the opening is not owed any more.
	session.clearOpeningOwed()
	if err := session.Reinstruct(runtime.Instructions()); err != nil {
		log.Warn("could not update instructions", "error", err)
	}
	if runtime.Engine().IsTerminal() {
		o.endInTerminalPhase(moved, session, runtime, actions, log)
	}
}

// endInTerminalPhase arms the ending of a call that is in a terminal phase.
func (o *Orchestrator) endInTerminalPhase(node string, session *Session,
	runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	o.armTheEnding(node, runtime.Engine().IsSilentTerminal(), session, actions, log)
	// A closing line owed to the caller keeps an audio-less turn, or one
	// that says something else, from ending the call
	// (callActions.expectClosingLine). Doubao says its line itself and is
	// not asked to.
	if runtime.Announce() != "" && !o.cfg.Profile.RequiresTerminalAnnounce {
		actions.expectClosingLine(runtime.Announce())
	}
}

// armTheEnding schedules the end of a call the flow has concluded, for once the
// caller has heard what the terminal phase had to say. isSilent says the phase
// has nothing to say (#739); its caller makes the ending a silent one.
func (o *Orchestrator) armTheEnding(moved string, isSilent bool, session *Session,
	actions *callActions, log *slog.Logger) {

	// Unless the tool that moved us here already armed the call's ending.
	// A phase is usually terminal *because* of that tool — transfer_to_agent
	// lands in a "we're putting you through" phase, hangup in a goodbye.
	// Arming keeps what is armed, but the flow's own ending would still mark
	// the ledger a hangup over a transfer, so it is not attempted at all.
	if actions.isArmed() {
		log.Info("flow reached a terminal phase; the armed action ends the call",
			"node", moved, "isSilent", isSilent)
		return
	}
	if isSilent {
		log.Info("flow reached a terminal phase with no line of its own; the call ends once what is queued has played",
			"node", moved)
	} else {
		log.Info("flow reached a terminal phase; the call ends after the closing line",
			"node", moved)
	}
	// The flow concluding the call is containment, exactly like the
	// hangup tool concluding it — the ledger must not tell them apart.
	if actions.recorder != nil {
		actions.recorder.markHangup()
	}
	actions.arm(context.Background(), func() {
		actions.markFinished("FLOW_END")
		session.Close(context.Background())
	})
}

// handleDeadAir asks the model to re-engage a silent caller, or moves the flow
// on when its rules treat silence as an answer.
//
// The order:
//
//  1. A caller turn the engine dropped, with words in it (callerWords, #448),
//     beats the flow's NO_INPUT rules, the unhung-farewell backstop and the
//     silent-caller cue: that caller was not silent. The flow is told nothing
//     (no rule, no default count), and the model is asked to answer them. A
//     standing unbacked claim (#438) and such a turn get one merged cue (owner
//     decision, 2026-11-04), the claim's own bookkeeping unchanged. Speech
//     without a transcript cannot be told from echo or line noise, so it is
//     not words and falls through as a silence.
//  2. The flow's NO_INPUT rules.
//  3. The unhung-farewell backstop, the fallback for what the grace of the
//     bot's own goodbye did not catch (farewell.go): the call is hung up, and
//     the closing target's announce is not said.
//  4. A standing unbacked claim's cue.
//  5. The silent-caller cue: the goodbye cue when this silence moved the flow
//     into a terminal phase whose line could not be asked for, the
//     anything-else cue (anythingElseCue) when it follows the answer of a
//     refused hangup that ended in a statement and was answered quietly
//     (#555), the generic one otherwise. A move into a terminal phase with no
//     line of its own sends none (afterMove, #739).
//
// Before all of it, a call already ending in a terminal phase with no line of
// its own (Session.sealAfter, #739) is asked nothing: its silent ending, if it
// is still waiting, runs now.
//
// guard is the call's answer guard (nil when there is none to consult). What
// it owes is owed to this dead air whatever takes it: the caller's words (1),
// a step before 5 that takes the silence, and a move at this silence all drop
// it. The NO_INPUT is counted and the flow's rules run exactly as for any
// silence; only the cue's words differ.
//
// isFarewellUnhung says the bot's last finished turn said goodbye in words
// and made no tool call (claimWatch). That conversation is over and nobody
// ended it, and asking the model anything makes it re-open a call it closed
// (#147: "are you still there?", a second goodbye, a hangup 22 s late). Nor is
// the flow's closing line said: the caller has heard a goodbye, and a second
// one is the defect (#453). So the engine moves to the flow's closing target,
// for the final node and the record, and the call is hung up with no line and
// no cue (endAtOwnFarewell). That holds on a campaign call, in a flow with no
// closing target and in a terminal phase. Not when an ending is already armed:
// it keeps its own.
//
// claims is the call's claim watch (nil when there is none to consult). A
// lookup, transfer or message the bot promised and never made (#438) gets the
// claim cue in place of the generic one, which would ask for the promise again.
func (o *Orchestrator) handleDeadAir(session *Session, runtime *flow.Runtime,
	actions *callActions, isFarewellUnhung bool, claims *claimWatch, guard *answerGuard,
	callerWords string, silenceAfter int, log *slog.Logger) {

	if session.isSealedNow() {
		// The call is ending in a closing phase with no line of its own
		// (#739): nothing is asked of the model, whatever the caller did. The
		// silence says nothing is playing, so a silent ending still waiting
		// runs now.
		log.Info("dead air while the call ends in a phase that says nothing; nothing is asked",
			"node", runtime.Engine().NodeID(), "isCallerUnanswered", callerWords != "")
		actions.runSilentEndingNow()
		return
	}
	// Asked before the flow is told: the phase is still the one the silence
	// fell in.
	isAnythingElse := guard.takeAnythingElse(runtime.Engine().NodeID(), actions)
	if callerWords != "" {
		o.answerDroppedTurn(callerWords, session, runtime, actions, claims, log)
		return
	}

	moved := runtime.OnNoInput()
	// A move that carried words of its own has already asked for the next
	// turn, and those words are the flow's answer to the silence. The cue is
	// sent only when no line was: asking for both is two turns at once — one
	// provider refuses the second, another says both — and the cue would
	// contradict a closing line the flow has just chosen.
	if o.afterMove(moved, silenceAfter, session, runtime, actions, log) {
		return
	}

	if isFarewellUnhung && !actions.isArmed() {
		turn := 0
		if claims != nil {
			turn = claims.lastDoneTurn
		}
		o.endAtOwnFarewell("the bot said goodbye without hanging up and the caller went quiet; "+
			"hanging up without the closing line", "DEAD_AIR", turn,
			session, runtime, actions, log)
		return
	}

	// A caller waiting on a lookup, transfer or message the bot promised and
	// never made (#438) is not waiting for "the current question", which the
	// model has defined as that promise: the cue names the tool instead. Not
	// when the flow has just moved to a closing phase, whose goodbye is next.
	if c := claims.standingClaim(); c != nil && !actions.isArmed() && !(moved != "" && runtime.Engine().IsTerminal()) {
		o.sendClaimCue(*c, claims.standingTurn, claimCueOnNoInput, true, "", claims, session,
			runtime, actions, log)
		return
	}

	// A model that closed the conversation in words and never called hangup
	// (#147) is waiting here too, and "repeat the current question" made it
	// re-ask a question it had already filed. So the cue says which way to
	// go: a closed conversation is ended with the tool, silently.
	cue := "(The caller has been silent. If your last turn closed the conversation " +
		"(a goodbye or a closing line), call hangup now without saying anything. " +
		"Otherwise gently check that they are still there and briefly repeat the current question.)"
	if runtime.Engine().Lang() == flow.LangZH {
		cue = "（来电者一直没有说话。如果你上一轮已经结束了对话（道别或说了结束语），请立即调用 hangup，不要再说话。" +
			"否则请温和地确认对方是否还在线，并简短重复当前的问题。）"
	}
	switch {
	case moved != "" && runtime.Engine().IsTerminal():
		// The flow has decided the conversation is over; the model's next words
		// are the goodbye, not another prompt.
		cue = goodbyeCue(runtime.Engine().Lang(), true)
	case isAnythingElse && moved == "":
		// The last thing the caller heard was an answer, not a question, and
		// "repeat the current question" had the answer said again (#555).
		log.Info("dead air after the answer of a refused hangup; asking only whether anything else is needed",
			"node", runtime.Engine().NodeID())
		cue = anythingElseCue(runtime.Engine().Lang())
	}
	if err := session.SendCue(cue); err != nil {
		log.Warn("could not prompt a silent caller", "error", err)
		// No turn will follow, so no playback ends and nothing would watch
		// the silence again: the count would stay here and neither the
		// flow's NO_INPUT rule nor the closing target could ever fire (#228).
		// An armed ending has its own cap and needs no watch.
		if !actions.isArmed() {
			session.RewatchDeadAir()
		}
	}
}

// answerDroppedTurn handles dead air that follows a caller turn the engine
// dropped and that was transcribed with words (#448). The flow is not told of a
// silence: runtime.OnNoInput is not called, so no NO_INPUT rule and no
// closingTarget default fire and noInput.count does not move. The unhung
// farewell backstop does not run either: a caller who spoke after the goodbye
// was not silent (owner decision 3).
//
// With a standing unbacked claim the claim cue goes out merged with the
// caller's words, through sendClaimCue so its bookkeeping is unchanged. Without
// one the model gets the answer cue. The words are never logged: transcripts
// belong in the transcript.
func (o *Orchestrator) answerDroppedTurn(callerWords string, session *Session,
	runtime *flow.Runtime, actions *callActions, claims *claimWatch, log *slog.Logger) {

	c := claims.standingClaim()
	isClaimStanding := c != nil && !actions.isArmed()
	log.Info("dead air after a caller turn the engine never answered; asking the bot to answer it",
		"isClaimStanding", isClaimStanding)
	if isClaimStanding {
		o.sendClaimCue(*c, claims.standingTurn, claimCueOnNoInput, true, callerWords, claims,
			session, runtime, actions, log)
		return
	}
	cue := "(The caller spoke and got no reply. Answer what they last said; " +
		"if you did not catch it, briefly ask them to repeat it.)"
	if runtime.Engine().Lang() == flow.LangZH {
		cue = "（来电者说了话，但没有得到回复。请回答对方刚才说的话；如果你没有听清，请简短地请对方再说一遍。）"
	}
	if err := session.SendCue(cue); err != nil {
		log.Warn("could not ask the bot to answer a caller", "error", err)
		if !actions.isArmed() {
			session.RewatchDeadAir()
		}
	}
}

// goodbyeCue asks the model for the goodbye of a call the flow has closed on
// its own when no line can say it: the closing phase's line could not be asked
// for, or the time limit closed a flow that has no closing phase. A closing
// phase with no line of its own gets no cue: it says nothing (#739). A caller
// who went silent is told goodbye as someone who may have gone; one who is
// still talking, as someone who is there.
func goodbyeCue(lang string, isCallerSilent bool) string {
	switch {
	case isCallerSilent && lang == flow.LangZH:
		return "（来电者似乎已离开。请简短道别，通话随后会结束。）"
	case isCallerSilent:
		return "(The caller seems to have gone. Say a brief goodbye; the call will end.)"
	case lang == flow.LangZH:
		return "（通话即将结束。请感谢来电者并简短道别，通话随后会结束。）"
	default:
		return "(The call is ending now. Thank the caller and say a brief goodbye; the call will end.)"
	}
}

// turnsWithoutToolWatch follows the model's turns for the flow's
// maxTurnsWithoutTool wall, on the call's own goroutine. The engine counts;
// this knows which turn is which, which the engine cannot.
type turnsWithoutToolWatch struct {
	// toolCallTurn is the turn the latest tool call arrived in, so the turn's
	// TURN_DONE can tell the engine it made one. -1 before any.
	toolCallTurn int
	// crossedInTurn is the completed turn after which the call stood past the
	// wall, and whose playback the move waits for. 0 is none: turns are
	// numbered from 1.
	crossedInTurn int
}

// onTurnDone accounts for one finished turn and records whether the call now
// stands past the wall, and after which turn.
//
// Every turn re-decides it. A turn that follows the crossing one supersedes it
// — the caller talked over the reply, or answered it and got another — and the
// one after it is what the caller must hear before the goodbye; if that turn
// was a tool call, the count is back at zero and there is nothing to wait for.
func (w *turnsWithoutToolWatch) onTurnDone(turn int, isInterrupted bool, runtime *flow.Runtime) {
	isPast := runtime.OnBotTurnDone(turn == w.toolCallTurn, isInterrupted)
	w.crossedInTurn = 0
	if isPast {
		w.crossedInTurn = turn
	}
}

// handlePlaybackDone runs what waited for the caller to hear a turn: an armed
// action first, then the maxTurnsWithoutTool wall.
//
// The wall's move is made here, on the playback of the reply that crossed it,
// and not when the count crossed. Then the model had only just finished that
// reply, the caller had not heard it, and — with the provider's own turn
// detection answering the same utterance — the goodbye asked for on top of it
// was refused on qwen, so the call ended on the reply after it with no goodbye
// at all. Here the floor is free and the reply has been heard. A caller who
// talks over the reply first supersedes it: barge-in flushes the turn, its
// playback never completes, and the turn the caller's words produce decides
// again (turnsWithoutToolWatch.onTurnDone).
func (o *Orchestrator) handlePlaybackDone(turn int, hasAudio bool, wall *turnsWithoutToolWatch,
	session *Session, runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	// An action already armed ends the call its own way; the wall has nothing
	// to add to it.
	wasArmed := actions.isArmed()
	actions.onPlaybackDone(turn, hasAudio)
	if wasArmed || wall.crossedInTurn == 0 || turn != wall.crossedInTurn {
		return
	}
	wall.crossedInTurn = 0

	moved := runtime.CloseAtTurnsWithoutToolWall()
	if moved == "" || o.afterMove(moved, turn, session, runtime, actions, log) {
		return
	}
	if err := session.SendCue(goodbyeCue(runtime.Engine().Lang(), false)); err != nil {
		log.Warn("could not ask for the goodbye", "error", err)
	}
}

func (o *Orchestrator) findDID(ctx context.Context, number string) (catalog.DID, error) {
	dids, err := o.cfg.Catalog.DIDs(ctx)
	if err != nil {
		return catalog.DID{}, fmt.Errorf("read numbers: %w", err)
	}
	for _, did := range dids {
		if did.Number == number && did.IsEnabled {
			return did, nil
		}
	}
	return catalog.DID{}, fmt.Errorf("no enabled number %q", number)
}

// queueNames is what a transfer on this number may name, offered to the model
// as an enum.
//
// The number's own queue when it has one, and nothing else. A caller on a
// mobile-support line asking for a person wants that line's agents, and the
// number is where an operator said which those are — the model has no way to
// know and no business guessing. Offered the whole catalogue it guessed
// reasonably and wrongly: on a Chinese call it picked support-zh, a real queue
// staffed by nobody who works this number, and the caller waited on hold music
// for an agent who was sitting in another queue.
//
// Every queue only when the number names none. Then there is nothing better to
// go on, and a model choosing among real queues still beats one inventing a
// name.
//
// Disabled queues are included either way: the tool refuses them with a reason
// the bot can explain ("we are closed"), which is a better conversation than a
// model that cannot name the queue the caller is asking for.
func (o *Orchestrator) queueNames(ctx context.Context, fallbackQueueID *uuid.UUID) []string {
	queues, err := o.cfg.Catalog.Queues(ctx)
	if err != nil {
		o.log.Error("read queues", "error", err)
		return nil
	}
	if fallbackQueueID != nil {
		for _, queue := range queues {
			if queue.ID == *fallbackQueueID {
				return []string{queue.Name}
			}
		}
	}
	names := make([]string, 0, len(queues))
	for _, queue := range queues {
		names = append(names, queue.Name)
	}
	return names
}

func (o *Orchestrator) findQueue(ctx context.Context, name string) (catalog.Queue, bool) {
	queues, err := o.cfg.Catalog.Queues(ctx)
	if err != nil {
		o.log.Error("read queues", "error", err)
		return catalog.Queue{}, false
	}
	for _, queue := range queues {
		if queue.Name == name || queue.ExtNumber == name {
			return queue, true
		}
	}
	return catalog.Queue{}, false
}

// rescue sends a caller whose conversation never started to the number's
// fallback queue, so a broken provider degrades to a longer wait rather than
// to a dead line. It then ends the bot leg.
//
// A call the platform placed to a customer follows the rules of the inline
// continuation of its bridge (telephony.BridgeToBot): the caller's channel is
// stamped aicc_bot_reason=BOT_LEG_FAILED first; a campaign call is then left
// alone (ending the bot leg hangs it up, and it never goes to a person, design
// 10 section 10); a single call goes to its number's fallback queue when that
// queue exists and is enabled and otherwise hears the bot-unavailable prompt.
// An inbound call keeps the queue-or-nothing rule: its dialplan owns the
// rest.
func (o *Orchestrator) rescue(dialog *voice.Dialog) {
	headers := dialog.CustomHeaders
	defer dialog.Stop()
	log := o.dialogLog(dialog)

	channel := headers[headerChannelID]
	if channel == "" {
		log.Warn("bot leg failed and the caller's channel is unknown; nothing to rescue")
		return
	}
	if headers[headerPlacedToCustomer] == "true" {
		o.rescuePlaced(dialog, channel)
		return
	}
	queue, ok := o.fallbackQueue(log, headers[headerDID], false)
	if !ok {
		log.Info("no fallback queue for the number; the dialplan decides what the caller hears",
			"did", headers[headerDID])
		return
	}
	o.transferToFallback(dialog, channel, queue)
}

func (o *Orchestrator) rescuePlaced(dialog *voice.Dialog, channel string) {
	headers := dialog.CustomHeaders
	log := o.dialogLog(dialog)

	if err := o.cfg.Switch.StampBotLegFailed(channel); err != nil {
		log.Warn("could not stamp the caller's channel with the failed bot leg", "error", err)
	}
	if headers[headerCampaignID] != "" {
		log.Info("campaign call: the bot leg failed; ending it, which hangs the customer up")
		return
	}
	if queue, ok := o.fallbackQueue(log, headers[headerDID], true); ok {
		o.transferToFallback(dialog, channel, queue)
		return
	}
	log.Info("no fallback queue; playing the bot-unavailable prompt")
	if err := o.cfg.Switch.PlayBotUnavailable(channel, headers[headerLanguage]); isUnconfirmed(err) {
		log.Warn("bot-unavailable prompt sent and not confirmed; the switch may still run it", "error", err)
	} else if err != nil {
		log.Error("bot-unavailable prompt failed", "error", err)
	}
}

// fallbackQueue is the number's fallback queue. mustBeEnabled refuses a closed
// one: an inbound call keeps sending to it (its dialplan reads the same
// column), a call placed to a customer takes the prompt instead.
//
// Every refusal says why on log (the dialog's logger), so a caller left
// without a rescue can be explained from the logs.
func (o *Orchestrator) fallbackQueue(log *slog.Logger, didNumber string, mustBeEnabled bool) (catalog.Queue, bool) {
	did, err := o.findDID(context.Background(), didNumber)
	if err != nil {
		log.Warn("could not read the number to find its fallback queue", "did", didNumber, "error", err)
		return catalog.Queue{}, false
	}
	if did.FallbackQueueID == nil {
		log.Info("the number has no fallback queue", "did", didNumber)
		return catalog.Queue{}, false
	}
	queues, err := o.cfg.Catalog.Queues(context.Background())
	if err != nil {
		log.Warn("could not read the queues to find the fallback queue", "did", didNumber, "error", err)
		return catalog.Queue{}, false
	}
	for _, queue := range queues {
		if queue.ID == *did.FallbackQueueID {
			if mustBeEnabled && !queue.IsEnabled {
				log.Info("the fallback queue is closed", "did", didNumber, "queue", queue.Name)
			}
			return queue, !mustBeEnabled || queue.IsEnabled
		}
	}
	log.Warn("the number's fallback queue is not in the catalogue", "did", didNumber,
		"queueId", *did.FallbackQueueID)
	return catalog.Queue{}, false
}

func (o *Orchestrator) transferToFallback(dialog *voice.Dialog, channel string, queue catalog.Queue) {
	o.dialogLog(dialog).Info("transferring the caller to the fallback queue", "queue", queue.Name)
	// The rule goes back on before the caller is handed to a queue, as the
	// dialplan does after a failed bridge: from the queue an agent's hangup
	// must end the call (aicc_queue.lua assumes a bridged caller who hung up
	// is gone). An inbound caller still has the off rule the script set.
	if err := o.cfg.Switch.EndCallerWithTheirBridge(channel); err != nil {
		o.dialogLog(dialog).Warn("could not restore the caller's teardown rule before the fallback", "error", err)
	}
	if err := o.cfg.Switch.TransferToExtension(channel, queue.ExtNumber, ""); isUnconfirmed(err) {
		o.dialogLog(dialog).Warn("fallback transfer sent and not confirmed; the switch may still run it",
			"error", err)
	} else if err != nil {
		o.dialogLog(dialog).Error("fallback transfer failed", "error", err)
	}
}

// callTypeFromHeader reads the type hint a dialplan or the platform stamped on
// the bot leg. Anything else, including no header (a carrier's caller), is
// INBOUND.
func callTypeFromHeader(v string) callType {
	switch callType(v) {
	case callTypeOutbound, callTypeInternal:
		return callType(v)
	}
	return callTypeInbound
}

// sessionConfig is the per-call session Config: the deployment's settings from
// OrchestratorConfig around what this call's flow and ending state supply.
func (o *Orchestrator) sessionConfig(session provider.SessionConfig, isEndingArmed func() bool, log *slog.Logger) Config {
	return Config{
		Session:                  session,
		IsGreetingGated:          o.cfg.IsGreetingGated,
		GreetingMediaWait:        o.cfg.GreetingMediaWait,
		NoInput:                  o.cfg.NoInput,
		EchoDumpDir:              o.cfg.EchoDumpDir,
		IsEchoSuppressionEnabled: o.cfg.IsEchoSuppressionEnabled,
		IsEndingArmed:            isEndingArmed,
		Logger:                   log,
	}
}

// refusesOnCut judges a tool that could move the call, made in the response
// that answers a cut the engine made by itself, by the verdict on the words
// that cut (docs/design/11-backchannels.md), waiting for it up to
// cutVerdictWait. A bare acknowledgement, a greeting over the opening, or words
// over the opening that no transcript made known (#610) refuse it as a
// conversation; it reports whether it did, with the refusal in output. Where
// the verdict owes the opening once more, the refusal says so when the opening
// is said again: it was asked for on this cut, or can still be (the call is in
// its entry phase, no ending is armed or under way, and it has not been said
// again). Words not known are refused only together with that remedy;
// otherwise the tool runs as it always did. isReplayOwed says the caller is to
// say the opening again once the refusal is answered: the wait settled the
// cut, and no transcript will. One line says what was decided.
func (o *Orchestrator) refusesOnCut(event Event, session *Session, runtime *flow.Runtime,
	actions *callActions, output *string, isReplayOwed *bool, log *slog.Logger) bool {

	cut := event.cut
	verdict, waited, isExpired := session.cutVerdictOf(cut)
	isOwed, isAsked := session.openingReplayOf(cut)
	isSaidAgain := isOwed && (isAsked || o.canSayOpeningAgain(session, runtime, actions))
	isRefused := verdict.refusesMove()
	if verdict == cutVerdictWordsUnknown && !isSaidAgain {
		isRefused = false
	}
	playedMs := int64(-1)
	if cut.event.Played >= 0 {
		playedMs = cut.event.Played.Milliseconds()
	}
	log.Info("a tool that could move the call answers a cut the engine made",
		"tool", event.ToolName, "turn", event.Turn, "verdict", verdict.String(),
		"isOpening", cut.isOpening, "playedMs", playedMs, "waitedMs", waited.Milliseconds(),
		"isRefused", isRefused, "isOpeningSaidAgain", isSaidAgain)
	if !isRefused {
		return false
	}
	switch verdict {
	case cutVerdictGreeting:
		*output = runtime.RefuseAsGreeting(event.ToolName, isSaidAgain)
	case cutVerdictWordsUnknown:
		*output = runtime.RefuseAsUnheardOpening(event.ToolName)
		*isReplayOwed = isExpired
	default:
		*output = runtime.RefuseAsAcknowledgement(event.ToolName, isSaidAgain)
	}
	return true
}

// canSayOpeningAgain reports whether sayOpeningAgain would say the opening now:
// the call is still in its entry phase, no ending is armed or under way, the
// call has not been recognised as a call assistant playing the customer (#743:
// there is no customer to say it to, whether or not its ending has begun), and
// the opening has not been said again for a cut this call.
func (o *Orchestrator) canSayOpeningAgain(session *Session, runtime *flow.Runtime, actions *callActions) bool {
	return o.canSayOpeningAgainWithin(session, runtime, actions, 1)
}

// canSayOpeningAgainWithin is canSayOpeningAgain on a budget of replays per
// call (Session.SayOpeningAgainWithin): the opening has been said again fewer
// times than that.
func (o *Orchestrator) canSayOpeningAgainWithin(session *Session, runtime *flow.Runtime, actions *callActions,
	budget int) bool {
	return o.openingReplayRefusal(session, runtime, actions, budget) == replayNotRefused
}

// openingReplayRefusal is canSayOpeningAgainWithin's judgement with its
// reason: the first of its terms the call fails, empty when it fails none.
func (o *Orchestrator) openingReplayRefusal(session *Session, runtime *flow.Runtime, actions *callActions,
	budget int) replayRefusal {
	switch {
	case !runtime.Engine().IsInOpeningPhase():
		return replayLeftEntryPhase
	case actions.IsEndingUnderway():
		return replayEnding
	case session.isAssistantRecognised():
		return replayAssistantShape
	case session.cutReplayCount() >= budget:
		return replayBudgetSpent
	}
	return replayNotRefused
}

// sayOpeningAgain says the opening line once more after a greeting cut it,
// words no transcript made known, or an acknowledgement before its final
// clause (docs/design/11-backchannels.md, #610, #598), only where
// canSayOpeningAgain allows it, once per call.
func (o *Orchestrator) sayOpeningAgain(cut *openCut, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) {
	o.sayOpeningAgainWithin(cut, 1, session, runtime, actions, log)
}

// sayOpeningAgainWithin is sayOpeningAgain on a budget of replays per call:
// one, or maxOfferReplays for the lead guard's offer rule (#715).
func (o *Orchestrator) sayOpeningAgainWithin(cut *openCut, budget int, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) {

	if !runtime.Engine().IsInOpeningPhase() || actions.IsEndingUnderway() ||
		session.isAssistantRecognised() {
		log.Info("the opening was cut, but the call has moved on; not said again",
			"node", runtime.Engine().NodeID(), "verdict", session.verdictName(cut),
			"isAssistantShape", session.isAssistantRecognised())
		session.clearOpeningOwed()
		return
	}
	session.SayOpeningAgainWithin(cut, budget)
}
