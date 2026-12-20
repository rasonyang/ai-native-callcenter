// SPDX-License-Identifier: Apache-2.0

// Package config loads runtime configuration from the environment.
//
// Every setting is an AICC_* environment variable; a .env file in the working
// directory is loaded first, and real environment variables always win over it.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // AICC_TIME_ZONE resolves in an image with no zoneinfo
	"unicode"
	"unicode/utf8"

	"github.com/rasonyang/ai-native-callcenter/internal/dayrange"
	"github.com/rasonyang/ai-native-callcenter/internal/egress"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
)

// Config is the complete runtime configuration of the application.
type Config struct {
	Env         string // "dev" | "prod"; affects logging format and error verbosity
	HTTPAddr    string // main listener, e.g. ":8080"
	MetricsAddr string // separate unauthenticated listener for /metrics, /healthz, /readyz
	// HTTPSlowRequest is AICC_HTTP_SLOW_REQUEST: a request that takes at
	// least this long is logged at INFO, like a 5xx; every other request is
	// logged at DEBUG (#304). Between 100ms and 1m; default 1s.
	HTTPSlowRequest    time.Duration
	httpSlowRequestErr error // a malformed value, refused by validate

	DatabaseURL      string
	DatabaseMaxConns int32
	// InstanceID is AICC_INSTANCE_ID: the name this process takes when several
	// aicc processes share one database. Empty is a single instance, with the
	// exclusive database lock of today. Set, the instance lock is per id and
	// the id is the value its switch receives as FS_CALLCENTER_INSTANCE_ID.
	// Must match [a-z0-9_-]{1,64} when set.
	InstanceID string

	ESLAddr     string
	ESLPassword string
	// SwitchDomain must match FreeSWITCH own $${domain}: it is the realm a
	// phone registers to and the domain an endpoint is dialled at. A queue
	// name does not carry it.
	SwitchDomain string
	// SIPProfile is the sofia profile agents register to.
	SIPProfile string
	// SIPDomain is the digest realm and the address-of-record domain issued
	// to browser phones. The internal profile challenges with
	// challenge-realm=auto_from, so the realm a phone is asked for is exactly
	// the domain it put in its From header — which is this value — and
	// a1_hash = md5(extension:AICC_SIP_DOMAIN:password) is what verifies.
	// Defaults to SwitchDomain, because a deployment that has not separated
	// the two has only one domain.
	SIPDomain string
	// SIPWSSURL is the WebSocket binding a browser phone connects to. It is
	// the internal profile's ws-binding, published to the phone rather than
	// typed into it.
	SIPWSSURL string

	// The AI voice leg. The SIP port is the target of the switch's bot
	// gateway; the RTP range sits clear of the switch's own. BotSIPHost is where
	// SIP listens; each call's SDP answer and RTP/RTCP sockets use the address
	// the switch sent the INVITE to.
	BotSIPHost string
	BotSIPPort int
	// BotAllowedPeers lists the addresses, comma-separated IPs or CIDRs, that
	// may send SIP to the bot and RTP to its calls; everything else is
	// dropped unanswered. Empty allows every peer.
	//
	// Empty is the default because no fixed list is both safe and right for
	// every shape this runs in. The switch reaches the bot from the host's LAN
	// address on a native install and in host networking, and from a compose
	// network's address in the stack; "private ranges" would admit all of
	// them and with them the whole LAN the list exists to keep out, and a host
	// whose own address is public would be refused. A deployment that exposes
	// the bot's ports names its switch here. Parsed by BotAllowedPeerPrefixes.
	BotAllowedPeers string
	BotRTPPortLow   int
	BotRTPPortHigh  int
	BotMaxCalls     int
	// BotInboundReserve is how many of BotMaxCalls an outbound reservation may
	// not take, kept for inbound calls (AICC_BOT_INBOUND_RESERVE). 0 (the
	// default) reserves nothing at reservation time. IsBotInboundReserveSet says
	// whether the variable was set at all, which decides what campaign
	// admission keeps free: see CampaignInboundReserve.
	BotInboundReserve      int
	IsBotInboundReserveSet bool
	// OverflowTightenRate and OverflowStopRate are overflow control's two
	// thresholds (AICC_OVERFLOW_TIGHTEN_RATE, AICC_OVERFLOW_STOP_RATE): the
	// share of a campaign's last 200 answered calls that met no bot above which
	// the dialer plans with the 99 % answer-rate bound, and above which it plans
	// for every ringing leg to answer until the rate is back under the first.
	OverflowTightenRate float64
	OverflowStopRate    float64
	// OverflowHold is how long an answered outbound call waits for a bot slot
	// before it is hung up as OVERFLOW (AICC_OVERFLOW_HOLD). 0 waits not at all.
	OverflowHold time.Duration
	// TrunkBreakerCount is how many consecutive TRANSIENT, LINE_REJECTED or
	// ORIGINATE_FAILED attempts pause a campaign as TRUNK_FAILURE
	// (AICC_TRUNK_BREAKER_COUNT).
	TrunkBreakerCount int
	// CarrierRefusalBreakerCount is how many consecutive attempts the carrier
	// refused as a number that does not exist or is badly formed pause a
	// campaign as CARRIER_REFUSED_NUMBERS (AICC_CARRIER_REFUSAL_BREAKER_COUNT).
	CarrierRefusalBreakerCount int
	// ProviderBreakerCount is how many consecutive answered calls ending
	// BOT_FAILED pause a campaign as PROVIDER_FAILURE
	// (AICC_PROVIDER_BREAKER_COUNT).
	ProviderBreakerCount int
	// OutboundMaxRinging caps the AI outbound legs ringing at once across every
	// campaign (AICC_OUTBOUND_MAX_RINGING). It bounds what the trunk carries
	// unanswered; the bot-capacity rule bounds the rest.
	OutboundMaxRinging int
	// CampaignFrequencyWindow is how long after any campaign reached a number
	// no other campaign may dial it (AICC_CAMPAIGN_FREQUENCY_WINDOW).
	CampaignFrequencyWindow time.Duration
	// OutboundMaxDialsPerNumberPerDay caps the dials to one callee number in a
	// local day, across every campaign and ad-hoc calls
	// (AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY). A campaign contact whose
	// number has reached it waits for the next day's calling window. 0 is off.
	OutboundMaxDialsPerNumberPerDay int
	// BotRTPDeadTimeout ends a bot call whose inbound media was flowing and
	// stopped. BotFirstMediaTimeout ends one that never received any. Zero
	// disables either; negative is refused.
	BotRTPDeadTimeout    time.Duration
	BotFirstMediaTimeout time.Duration
	// IsBotGreetingGated is whether AICC_BOT_GREETING_MEDIA_WAIT was set at
	// all: unset greets the moment the model session is ready. When set,
	// BotGreetingMediaWait is the grace: 0 waits for the first inbound RTP
	// however long, positive waits for it or this long. Negative is refused.
	IsBotGreetingGated   bool
	botGreetingWaitErr   error // a malformed value, refused by validate
	BotGreetingMediaWait time.Duration
	// BotNoInputTimeout is how long a call waits, from the moment the caller
	// has heard the bot's last word, for speech, a keypress or a new bot turn
	// before the flow gets NO_INPUT. Between 2s and 60s; there is no off.
	BotNoInputTimeout time.Duration
	botNoInputErr     error // a malformed value, refused by validate
	// BotSilenceLimit is AICC_BOT_SILENCE_LIMIT: how long a call may run with
	// neither side audible (no bot audio played, no caller speech, keypress or
	// transcript) before the platform hangs it up as SILENCE_LIMIT (#798). The
	// flow-independent bound under global.maxDurationSec. Longer than
	// BotNoInputTimeout plus the slowest tool and shorter than
	// BotMaxCallDuration; there is no off.
	BotSilenceLimit    time.Duration
	botSilenceLimitErr error // a malformed value, refused by validate
	// isBotSilenceLimitSet says the value came from the environment. Only a
	// set value is held under BotMaxCallDuration: the default follows the
	// dead-air timeout, and a call's own maximum ends it first anyway.
	isBotSilenceLimitSet bool
	// BotMaxCallDuration is AICC_BOT_MAX_CALL_DURATION: the maximum for the
	// part of a call a bot serves (#637). A flow's global.maxDurationSec may
	// not exceed it: publishing one that sets 0 or more is refused, and a
	// revision stored with such a value runs at it
	// (flow.Global.EffectiveMaxDuration). The switch ends the leg a grace
	// after it if the application has not. Between 60s and 3600s; there is no
	// off.
	BotMaxCallDuration    time.Duration
	botMaxCallDurationErr error // a malformed value, refused by validate
	// AgentMaxCallDuration is AICC_AGENT_MAX_CALL_DURATION: the maximum the
	// switch enforces on the part of a call an agent serves, counted from the
	// call's first queue entry, or from the agent's answer on a call an agent
	// places (#637). Between 60s and 86400s; there is no off.
	AgentMaxCallDuration    time.Duration
	agentMaxCallDurationErr error // a malformed value, refused by validate
	// BotEchoDumpDir is AICC_BOT_ECHO_DUMP_DIR: a directory (absolute) that
	// receives each AI call's two signals as a stereo WAV named by call id,
	// the bot's own audio on the left and the uplink on the right. A
	// development aid that records call audio; empty (the default) is off.
	BotEchoDumpDir string
	// IsBotEchoSuppressionEnabled is AICC_BOT_ECHO_SUPPRESS: keep the bot's
	// own voice coming back on an AI call's uplink out of what the provider
	// hears (internal/echoprobe). False, the default, sends the provider the
	// uplink unchanged.
	IsBotEchoSuppressionEnabled bool
	// BotBackendBase is the base URL flows' declarative HTTP tools call.
	BotBackendBase string
	// ToolAllowedHosts is AICC_TOOL_ALLOWED_HOSTS: the public hosts a flow's
	// HTTP tools may reach, comma-separated "host", "host:port" or "*.domain"
	// entries (egress.ParseAllowList). Private and loopback addresses need no
	// entry; link-local and unspecified ones are refused even when listed.
	ToolAllowedHosts string
	// OutboundEndpoint renders a destination number into a dial string for
	// the AI outbound leg, %s standing for the number: sofia/gateway/<gw>/%s.
	//
	// It must be a sofia/ dial string with exactly one %s (validate refuses
	// anything else at startup); empty is allowed.
	//
	// There is no default, and loopback is not one of the shapes this takes.
	// Which endpoint reaches a carrier is a fact about the deployment, and a
	// value that is right for one is wrong for the next; unset, placing an AI
	// outbound call is refused and says why (outbound.Config.withDefaults).
	// Routing it through the dialplan with loopback — which is what used to be
	// here — looks like it works and does not: the A leg the call is pinned to
	// is the loopback's own, gone by the time the bot has anything to say
	// about the caller, so no stamp and no transfer can find the channel (C47).
	OutboundEndpoint string
	// OutboundRingTimeout is how long an originated outbound leg (AI outbound
	// and click-to-dial) rings before the switch gives up on it
	// (AICC_OUTBOUND_RING_TIMEOUT), sent as originate_timeout. It must be
	// strictly below OutboundAnswerWindow so an answer after the window is
	// unreachable by construction; validate refuses anything else.
	OutboundRingTimeout    time.Duration
	outboundRingTimeoutErr error // a malformed value, refused by validate
	// OutboundHours (AICC_OUTBOUND_HOURS) are the outer calling hours: the
	// callee's local time of day outside which no campaign dials, whatever
	// its own calling window says (docs/design/10-campaigns.md section 8.1).
	// A campaign's window must lie wholly inside them. A range, "HH:MM-HH:MM",
	// that may cross midnight.
	OutboundHours    dayrange.Range
	outboundHoursErr error // a malformed value, refused by validate
	// OutboundSIPHeaders are appended to the AI outbound customer leg only
	// (AICC_OUTBOUND_SIP_HEADERS); see ParseOutboundSIPHeaders. The
	// application names no SBC vendor, a deployment sets its own marker.
	OutboundSIPHeaders    []SIPHeader
	outboundSIPHeadersErr error // a malformed value, refused by validate
	// OutboundCallerID is presented on click-to-dial customer legs.
	OutboundCallerID string
	// DefaultCountryCode (AICC_DEFAULT_COUNTRY_CODE) is the country calling
	// code, digits without "+", that completes a national number before it is
	// compared with the do-not-call list, imported into a campaign, and written
	// as the callback number the bot's take_message records. It defaults to 1,
	// so a national number is never ambiguous; a deployment outside the North
	// American numbering plan sets its own (docs, and deploy/README.md for the
	// stack). An empty value means unset and cannot be expressed: a non-empty
	// default cannot be blanked.
	DefaultCountryCode string
	// IsDefaultCountryCodeSet records that the operator set
	// AICC_DEFAULT_COUNTRY_CODE to a non-empty value. When false,
	// DefaultCountryCode is the built-in 1, which aicc doctor checks against
	// the do-not-call list (dnc_country_code).
	IsDefaultCountryCodeSet bool
	// TimeZone (AICC_TIME_ZONE) is the deployment's own time zone, one IANA
	// name for every reader: the call-record export dates each call in it, and
	// the listing names it so that a client turns a calendar day into the same
	// window. UTC when unset. Never "Local", which would be the host's zone
	// and differ between a container and a laptop. Nil only in a Config built
	// by hand (tests), which reads as UTC (Location).
	TimeZone    *time.Location
	timeZoneErr error // an unknown name, refused by validate
	// OutboundDialForm (AICC_OUTBOUND_DIAL_FORM) is how the campaign dialer
	// writes a number to the trunk: E164 (default), E164_NO_PLUS or NATIONAL.
	// The bot's take_message writes a callback number in it too.
	OutboundDialForm    phonenum.DialForm
	outboundDialFormErr error // a malformed value, refused by validate
	// IsBotEnabled turns the whole AI leg off, for deployments that only
	// route to people.
	IsBotEnabled bool

	// Provider is the speech model this deployment runs, resolved once at
	// startup: qwen or doubao inside mainland China, openai
	// or grok elsewhere, gateway for a self-hosted service speaking the Realtime
	// protocol. A call's language never selects it.
	Provider string
	// ProviderEndpoint and ProviderModel replace the built-in address and
	// model of that provider. The vendor's own values are defaults, not
	// facts: a deployment may reach it through a proxy, on a regional host,
	// or at a server that only speaks the same protocol. Empty keeps the
	// built-in value.
	ProviderEndpoint string
	ProviderModel    string
	// ProviderSessionLimit over ProviderSessionPeriod, and ProviderTokenLimit
	// over ProviderTokenPeriod, replace the provider profile's quota (session
	// starts, and tokens in and out together), which campaign admission and a
	// campaign call's session start pace themselves by (#604, #644). Each is
	// set by AICC_PROVIDER_*_LIMIT with AICC_PROVIDER_*_PERIOD (a Go duration;
	// empty is 60s), or by AICC_PROVIDER_*_RPM, the same limit over 60s; never
	// both. ...LimitFrom names the setting that gave the limit: empty keeps
	// the profile's default, which is set only where a vendor document gives
	// one for the default model. A limit of 0 turns it off.
	ProviderSessionLimit     int
	ProviderSessionPeriod    time.Duration
	ProviderSessionLimitFrom string
	ProviderTokenLimit       int
	ProviderTokenPeriod      time.Duration
	ProviderTokenLimitFrom   string
	providerQuotaErrs        []error // malformed or conflicting settings, refused by validate
	// ProviderDialTimeout is AICC_PROVIDER_DIAL_TIMEOUT: how long a call
	// waits for the voice provider's session to open, the dial and upgrade
	// and then the provider's confirmation, each (#240). Every bot call opens
	// one while the caller waits for the greeting, so a longer budget is
	// longer silence when the provider is slow; it is for a route that needs
	// it, not a tuning knob. Between 1s and 15s; default 3s.
	ProviderDialTimeout    time.Duration
	providerDialTimeoutErr error // a malformed value, refused by validate

	// IsTranscriptionEnabled turns live transcription of the human phase off
	// entirely. Off by default: it is a new external dependency, a new
	// listener and new spend, and doing nothing must keep today's behaviour.
	IsTranscriptionEnabled bool
	// StreamAddr is where the tapped audio arrives. Loopback by default,
	// following AICC_METRICS_ADDR: the traffic is unencrypted call audio, and
	// a default that bound every interface would be the mistake nobody
	// notices.
	StreamAddr string
	// StreamPublicURL is what the *switch* dials, which in a container is not
	// what we bind. It carries its own scheme; nothing composes one.
	StreamPublicURL string
	// StreamSecret signs the single-use attach token that is the whole of the
	// authentication on that listener.
	StreamSecret string
	// TranscribeProvider selects the recognition *client*, not merely a
	// profile: the two engines speak different wire protocols. Empty follows
	// AICC_PROVIDER, since one vendor is reachable per deployment.
	TranscribeProvider string
	// TranscribeEndpoint and TranscribeModel override the client's defaults.
	// On qwen the endpoint is effectively required: the workspace id is part
	// of the hostname, so there is no useful default to fall back on.
	TranscribeEndpoint string
	TranscribeModel    string
	// ProviderTranscribeModel overrides what the *conversation* session is
	// asked to transcribe the caller with — a different thing from
	// TranscribeModel above, which belongs to the standalone recogniser used
	// for the human phase. The literal "off" disables it: an empty value
	// means unset here, so it cannot blank a profile's own default.
	ProviderTranscribeModel string

	// Post-call transcription of recordings (issue #27, design 08 section 18).
	// Off by default; the key is ALIYUN_API_KEY, like every other DashScope
	// credential. The endpoint is the HTTPS generation URL on the workspace
	// host, not the WebSocket one AICC_TRANSCRIBE_ENDPOINT holds.
	IsPostCallTranscribeEnabled bool
	PostCallTranscribeEndpoint  string
	PostCallTranscribeModel     string
	// Recordings shorter or longer than these (seconds) are not transcribed
	// automatically.
	PostCallTranscribeMinSec int
	PostCallTranscribeMaxSec int
	// PostCallTranscribeDailyMaxMin caps the audio sent per rolling 24 hours,
	// in minutes; 0 is no cap.
	PostCallTranscribeDailyMaxMin int
	PostCallTranscribeConcurrency int
	PostCallTranscribeMaxAttempts int

	// The text model: one OpenAI-compatible Chat Completions endpoint for work
	// that is plain text in, text out, apart from the voice provider (A1). Off
	// unless the endpoint and model are both set and TEXT_LLM_API_KEY holds a
	// key. The key is read from the environment by name, like every provider
	// key, and is not an AICC_* setting.
	TextLLMEndpoint string
	TextLLMModel    string
	// TextLLMTimeout bounds one job that uses the model, end to end.
	TextLLMTimeout time.Duration
	// TextLLMContextChars is the most characters one prompt may total; a
	// transcript is shortened to fit, and a call whose prompt cannot fit gets
	// no model output at all.
	TextLLMContextChars int
	// IsWrapUpDraftEnabled turns the AI draft of after-call work on or off
	// when the text model is configured and live transcription is enabled.
	IsWrapUpDraftEnabled bool
	// IsLeadJudgeEnabled turns the judging of campaign leads on or off when
	// the text model is configured (design 10 section 11.1): after a campaign
	// call the bot handled alone ends with a lead LeadJudgeIntents lists, the
	// model reads its transcript and its verdict decides the lead, and the
	// call's webhook delivery waits for it. It needs the caller's words in the
	// bot phase's transcript, so it is off too when
	// AICC_PROVIDER_TRANSCRIBE_MODEL is "off"; it does not need live
	// transcription of the human phase.
	IsLeadJudgeEnabled bool
	// LeadJudgeIntents (AICC_LEAD_JUDGE_INTENTS) are the declared leads the
	// judge reads: HIGH, MEDIUM or both, in the order written. A call whose
	// lead is not listed is finished as with the judge off. HIGH unless set.
	LeadJudgeIntents    []string
	leadJudgeIntentsErr error
	// LeadJudgeMinDuration (AICC_LEAD_JUDGE_MIN_DURATION) is how long a
	// campaign call the bot handled alone must have lasted, answer to end, to
	// be judged whatever lead it declared, including none. Shorter calls are
	// judged only for a declared lead LeadJudgeIntents lists. 20s unless set;
	// 0 turns the rule off.
	LeadJudgeMinDuration    time.Duration
	leadJudgeMinDurationErr error
	// LeadJudgeMaxConcurrent (AICC_LEAD_JUDGE_MAX_CONCURRENT) is the most
	// text-model requests the judge has in flight; the rest wait in order
	// inside their own deadline. 8 unless set, at least 1.
	LeadJudgeMaxConcurrent    int
	leadJudgeMaxConcurrentErr error

	// Recordings. Backend FS keeps files where the switch wrote them;
	// S3 uploads them to any S3-compatible store and clears the local spool.
	RecordingBackend string
	RecordingDir     string
	S3Endpoint       string
	S3AccessKey      string
	S3SecretKey      string
	S3Bucket         string
	S3IsSSL          bool

	SessionTTL    time.Duration
	SessionCookie string
	SecureCookies bool
	// TrustedProxies is AICC_TRUSTED_PROXIES: comma-separated IPs or CIDRs
	// of the reverse proxies in front of the HTTP listener. A request from
	// one of them is recorded, in its session and its audit row, with the
	// client address its X-Forwarded-For names; from any other peer the
	// header is ignored. Empty (the default) reads no forwarding header.
	// Parsed by TrustedProxyPrefixes.
	TrustedProxies string

	LogLevel string
	// LogDir receives one log file per process start, named by start time,
	// so any run can be analysed after the fact. Empty disables the file.
	LogDir       string
	OTLPEndpoint string // empty disables trace export
	ServiceName  string

	// ExtensionRange is the pool an agent's phone number is allocated from,
	// written "low-high". One var rather than the two the RTP range uses
	// (AICC_BOT_RTP_PORT_LOW/_HIGH): a range is one decision, and the two-var
	// form lets half of it be changed on its own. Deliberate divergence —
	// please do not "make it consistent".
	//
	// Kept as written so a typo fails startup rather than silently becoming
	// the default and allocating out of the wrong pool. Parsed by
	// ExtensionPool.
	ExtensionRange string

	// QueueRange is the pool a queue's number is allocated from, written
	// "low-high". Separate from the extension pool because the two are dialled
	// for different reasons and operators read the leading digit as the answer
	// to "what am I calling".
	QueueRange string

	// RecordingRetentionDays is how long a recording is kept before the
	// retention sweep deletes it. Zero keeps it for ever, which is the
	// default: a deployment that upgrades into this feature must not start
	// deleting audio because nobody set a number.
	RecordingRetentionDays int

	// WebhookRetention bounds the delivery outbox. Two windows, because the
	// rows are read at different ages: a delivered one is checked within hours
	// of a customer asking "did you send it", a failed one weeks later by
	// somebody reconciling a month and finding a gap.
	//
	// On by default, unlike recording retention — those are irreplaceable
	// customer audio and deleting any unasked would be wrong, while these are
	// operational exhaust that grows with every call forever. Zero keeps that
	// kind of row for good.
	WebhookDeliveredRetentionDays int
	WebhookFailedRetentionDays    int

	Seed string // "" | "demo" | "fresh"
	// SeedPassword is what the demo seed gives the accounts and the static
	// extensions it creates. Rows that already exist keep their own.
	SeedPassword string
}

// ExtensionPool is the inclusive number range agent phones are allocated from.
func (c Config) ExtensionPool() (low, high int, err error) {
	return parseRange(c.ExtensionRange)
}

// QueuePool is the inclusive number range queues are allocated from.
func (c Config) QueuePool() (low, high int, err error) {
	return parseRange(c.QueueRange)
}

// BotAllowedPeerPrefixes is AICC_BOT_ALLOWED_PEERS parsed. Empty means every
// peer is allowed.
func (c Config) BotAllowedPeerPrefixes() ([]netip.Prefix, error) {
	return parsePeers(c.BotAllowedPeers)
}

// TrustedProxyPrefixes is AICC_TRUSTED_PROXIES parsed. Empty means no proxy
// is trusted.
func (c Config) TrustedProxyPrefixes() ([]netip.Prefix, error) {
	return parsePeers(c.TrustedProxies)
}

// parsePeers reads a comma-separated list of IP addresses and CIDR prefixes. A
// bare address is the single host.
func parsePeers(raw string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for item := range strings.SplitSeq(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if strings.Contains(item, "/") {
			prefix, err := netip.ParsePrefix(item)
			if err != nil {
				return nil, fmt.Errorf("%q is not an IP address or CIDR prefix", item)
			}
			prefixes = append(prefixes, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(item)
		if err != nil || addr.Zone() != "" {
			return nil, fmt.Errorf("%q is not an IP address or CIDR prefix", item)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, nil
}

// parseRange reads "low-high". Both ends are inclusive.
func parseRange(raw string) (low, high int, err error) {
	lo, hi, ok := strings.Cut(raw, "-")
	if !ok {
		return 0, 0, fmt.Errorf("must be written low-high, got %q", raw)
	}
	low, err = strconv.Atoi(strings.TrimSpace(lo))
	if err != nil {
		return 0, 0, fmt.Errorf("low end of %q is not a number", raw)
	}
	high, err = strconv.Atoi(strings.TrimSpace(hi))
	if err != nil {
		return 0, 0, fmt.Errorf("high end of %q is not a number", raw)
	}
	return low, high, nil
}

// The silence limit (AICC_BOT_SILENCE_LIMIT, #798): its default, and the time
// a tool may take that the limit must clear on top of the dead-air timeout
// (flow.MaxToolTimeoutMs; a test keeps the two equal).
const (
	DefaultBotSilenceLimit = 30 * time.Second
	SilenceToolAllowance   = 10 * time.Second
)

// The dead-air timeout (AICC_BOT_NO_INPUT_TIMEOUT): its default and bounds.
const (
	DefaultBotNoInputTimeout = 8 * time.Second
	MinBotNoInputTimeout     = 2 * time.Second
	MaxBotNoInputTimeout     = 60 * time.Second
)

// The maximum for the part of a call a bot serves
// (AICC_BOT_MAX_CALL_DURATION): its default and bounds.
const (
	DefaultBotMaxCallDuration = 300 * time.Second
	MinBotMaxCallDuration     = 60 * time.Second
	MaxBotMaxCallDuration     = 3600 * time.Second
)

// The maximum for the part of a call an agent serves
// (AICC_AGENT_MAX_CALL_DURATION): its default and bounds.
const (
	DefaultAgentMaxCallDuration = 3600 * time.Second
	MinAgentMaxCallDuration     = 60 * time.Second
	MaxAgentMaxCallDuration     = 86400 * time.Second
)

// The duration past which a request is logged at INFO
// (AICC_HTTP_SLOW_REQUEST): its default and bounds.
const (
	DefaultHTTPSlowRequest = time.Second
	MinHTTPSlowRequest     = 100 * time.Millisecond
	MaxHTTPSlowRequest     = time.Minute
)

// The budget for opening a voice provider session
// (AICC_PROVIDER_DIAL_TIMEOUT): its default and bounds.
const (
	DefaultProviderDialTimeout = 3 * time.Second
	MinProviderDialTimeout     = 1 * time.Second
	MaxProviderDialTimeout     = 15 * time.Second
)

// The text model (AICC_TEXT_LLM_*): its defaults and bounds.
const (
	DefaultTextLLMTimeout      = 20 * time.Second
	MaxTextLLMTimeout          = 5 * time.Minute
	DefaultTextLLMContextChars = 24000
	// MinTextLLMContextChars leaves room for the instructions themselves; a
	// budget below it could never hold a prompt.
	MinTextLLMContextChars = 4000
)

// Load reads configuration from .env (if present) and the environment.
func Load() (Config, error) {
	loadDotEnv(".env")

	greetingWait, isGreetingGated, greetingErr := envDurationIfSet("AICC_BOT_GREETING_MEDIA_WAIT")
	noInput, isNoInputSet, noInputErr := envDurationIfSet("AICC_BOT_NO_INPUT_TIMEOUT")
	if !isNoInputSet {
		noInput = DefaultBotNoInputTimeout
	}
	silenceLimit, isSilenceLimitSet, silenceLimitErr := envDurationIfSet("AICC_BOT_SILENCE_LIMIT")
	if !isSilenceLimitSet {
		// Unset, the limit keeps the default's margin over a longer dead-air
		// timeout, so a deployment that raised only that one still starts.
		silenceLimit = max(DefaultBotSilenceLimit,
			noInput+DefaultBotSilenceLimit-DefaultBotNoInputTimeout)
	}
	botMaxCall, isBotMaxCallSet, botMaxCallErr := envDurationIfSet("AICC_BOT_MAX_CALL_DURATION")
	if !isBotMaxCallSet {
		botMaxCall = DefaultBotMaxCallDuration
	}
	agentMaxCall, isAgentMaxCallSet, agentMaxCallErr := envDurationIfSet("AICC_AGENT_MAX_CALL_DURATION")
	if !isAgentMaxCallSet {
		agentMaxCall = DefaultAgentMaxCallDuration
	}
	slowRequest, isSlowRequestSet, slowRequestErr := envDurationIfSet("AICC_HTTP_SLOW_REQUEST")
	if slowRequestErr != nil {
		// envDurationIfSet's message suggests 0, which this setting refuses.
		slowRequestErr = fmt.Errorf("AICC_HTTP_SLOW_REQUEST=%q is not a duration; use a Go duration from %s to %s, such as 1s",
			os.Getenv("AICC_HTTP_SLOW_REQUEST"), MinHTTPSlowRequest, MaxHTTPSlowRequest)
	}
	if !isSlowRequestSet {
		slowRequest = DefaultHTTPSlowRequest
	}
	providerDial, isProviderDialSet, providerDialErr := envDurationIfSet("AICC_PROVIDER_DIAL_TIMEOUT")
	if !isProviderDialSet {
		providerDial = DefaultProviderDialTimeout
	}
	ringTimeout, isRingSet, ringErr := envDurationIfSet("AICC_OUTBOUND_RING_TIMEOUT")
	if !isRingSet {
		ringTimeout = DefaultOutboundRingTimeout
	}
	dialForm, dialFormErr := phonenum.ParseDialForm(env("AICC_OUTBOUND_DIAL_FORM", ""))
	outboundHeaders, outboundHeadersErr := ParseOutboundSIPHeaders(env(outboundHeadersVar, ""))
	outboundHours, outboundHoursErr := ParseOutboundHours(env("AICC_OUTBOUND_HOURS", DefaultOutboundHours))
	timeZone, timeZoneErr := ParseTimeZone(env("AICC_TIME_ZONE", DefaultTimeZone))
	leadJudgeIntents, leadJudgeIntentsErr := ParseLeadJudgeIntents(env("AICC_LEAD_JUDGE_INTENTS", DefaultLeadJudgeIntents))
	leadJudgeMinDuration, leadJudgeMinDurationErr := ParseLeadJudgeMinDuration(env("AICC_LEAD_JUDGE_MIN_DURATION", DefaultLeadJudgeMinDuration))
	leadJudgeMaxConcurrent, leadJudgeMaxConcurrentErr := ParseLeadJudgeMaxConcurrent(env("AICC_LEAD_JUDGE_MAX_CONCURRENT", DefaultLeadJudgeMaxConcurrent))
	sessionLimit, sessionPeriod, sessionFrom, sessionErrs := envProviderLimit("SESSION")
	tokenLimit, tokenPeriod, tokenFrom, tokenErrs := envProviderLimit("TOKEN")
	c := Config{
		Env:                             env("AICC_ENV", "dev"),
		HTTPAddr:                        env("AICC_HTTP_ADDR", ":8080"),
		MetricsAddr:                     env("AICC_METRICS_ADDR", "127.0.0.1:9090"),
		HTTPSlowRequest:                 slowRequest,
		httpSlowRequestErr:              slowRequestErr,
		DatabaseURL:                     env("AICC_DATABASE_URL", "postgres://aicc:aicc@127.0.0.1:5432/aicc?sslmode=disable"),
		DatabaseMaxConns:                int32(envInt("AICC_DATABASE_MAX_CONNS", 10)),
		InstanceID:                      env("AICC_INSTANCE_ID", ""),
		ESLAddr:                         env("AICC_ESL_ADDR", "127.0.0.1:18021"),
		ESLPassword:                     env("AICC_ESL_PASSWORD", "ClueCon"),
		SwitchDomain:                    env("AICC_SWITCH_DOMAIN", "127.0.0.1"),
		SIPProfile:                      env("AICC_SIP_PROFILE", "internal"),
		SIPDomain:                       env("AICC_SIP_DOMAIN", ""),
		SIPWSSURL:                       env("AICC_SIP_WSS_URL", ""),
		BotSIPHost:                      env("AICC_BOT_SIP_HOST", "0.0.0.0"),
		BotSIPPort:                      envInt("AICC_BOT_SIP_PORT", 6060),
		BotAllowedPeers:                 env("AICC_BOT_ALLOWED_PEERS", ""),
		BotRTPPortLow:                   envInt("AICC_BOT_RTP_PORT_LOW", 26000),
		BotRTPPortHigh:                  envInt("AICC_BOT_RTP_PORT_HIGH", 29999),
		BotMaxCalls:                     envInt("AICC_BOT_MAX_CALLS", 220),
		BotInboundReserve:               envInt("AICC_BOT_INBOUND_RESERVE", 0),
		IsBotInboundReserveSet:          envIsSet("AICC_BOT_INBOUND_RESERVE"),
		OverflowTightenRate:             envFloat("AICC_OVERFLOW_TIGHTEN_RATE", DefaultOverflowTightenRate),
		OverflowStopRate:                envFloat("AICC_OVERFLOW_STOP_RATE", DefaultOverflowStopRate),
		OverflowHold:                    envDuration("AICC_OVERFLOW_HOLD", DefaultOverflowHold),
		TrunkBreakerCount:               envInt("AICC_TRUNK_BREAKER_COUNT", DefaultTrunkBreakerCount),
		CarrierRefusalBreakerCount:      envInt("AICC_CARRIER_REFUSAL_BREAKER_COUNT", DefaultCarrierRefusalBreakerCount),
		ProviderBreakerCount:            envInt("AICC_PROVIDER_BREAKER_COUNT", DefaultProviderBreakerCount),
		OutboundMaxRinging:              envInt("AICC_OUTBOUND_MAX_RINGING", DefaultOutboundMaxRinging),
		CampaignFrequencyWindow:         envDuration("AICC_CAMPAIGN_FREQUENCY_WINDOW", DefaultCampaignFrequencyWindow),
		OutboundMaxDialsPerNumberPerDay: envInt("AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY", DefaultOutboundMaxDialsPerNumberPerDay),
		BotRTPDeadTimeout:               envDuration("AICC_BOT_RTP_DEAD_TIMEOUT", 5*time.Second),
		BotFirstMediaTimeout:            envDuration("AICC_BOT_FIRST_MEDIA_TIMEOUT", 30*time.Second),
		IsBotGreetingGated:              isGreetingGated,
		BotGreetingMediaWait:            greetingWait,
		botGreetingWaitErr:              greetingErr,
		BotNoInputTimeout:               noInput,
		botNoInputErr:                   noInputErr,
		BotMaxCallDuration:              botMaxCall,
		BotSilenceLimit:                 silenceLimit,
		botSilenceLimitErr:              silenceLimitErr,
		isBotSilenceLimitSet:            isSilenceLimitSet,
		botMaxCallDurationErr:           botMaxCallErr,
		AgentMaxCallDuration:            agentMaxCall,
		agentMaxCallDurationErr:         agentMaxCallErr,
		BotEchoDumpDir:                  env("AICC_BOT_ECHO_DUMP_DIR", ""),
		BotBackendBase:                  env("AICC_BOT_BACKEND_BASE", ""),
		ToolAllowedHosts:                env("AICC_TOOL_ALLOWED_HOSTS", ""),
		IsBotEnabled:                    envBool("AICC_BOT_ENABLED", true),

		IsTranscriptionEnabled:  envBool("AICC_TRANSCRIPTION_ENABLED", false),
		StreamAddr:              env("AICC_STREAM_ADDR", "127.0.0.1:8090"),
		StreamPublicURL:         env("AICC_STREAM_PUBLIC_URL", ""),
		StreamSecret:            env("AICC_STREAM_SECRET", ""),
		TranscribeProvider:      env("AICC_TRANSCRIBE_PROVIDER", ""),
		TranscribeEndpoint:      env("AICC_TRANSCRIBE_ENDPOINT", ""),
		TranscribeModel:         env("AICC_TRANSCRIBE_MODEL", ""),
		ProviderTranscribeModel: env("AICC_PROVIDER_TRANSCRIBE_MODEL", ""),

		TextLLMEndpoint:               env("AICC_TEXT_LLM_ENDPOINT", ""),
		TextLLMModel:                  env("AICC_TEXT_LLM_MODEL", ""),
		TextLLMTimeout:                envDuration("AICC_TEXT_LLM_TIMEOUT", DefaultTextLLMTimeout),
		TextLLMContextChars:           envInt("AICC_TEXT_LLM_CONTEXT_CHARS", DefaultTextLLMContextChars),
		IsWrapUpDraftEnabled:          envBool("AICC_WRAPUP_DRAFT_ENABLED", true),
		IsLeadJudgeEnabled:            envBool("AICC_LEAD_JUDGE_ENABLED", true),
		LeadJudgeIntents:              leadJudgeIntents,
		leadJudgeIntentsErr:           leadJudgeIntentsErr,
		LeadJudgeMinDuration:          leadJudgeMinDuration,
		leadJudgeMinDurationErr:       leadJudgeMinDurationErr,
		LeadJudgeMaxConcurrent:        leadJudgeMaxConcurrent,
		leadJudgeMaxConcurrentErr:     leadJudgeMaxConcurrentErr,
		IsPostCallTranscribeEnabled:   envBool("AICC_POSTCALL_TRANSCRIBE_ENABLED", false),
		PostCallTranscribeEndpoint:    env("AICC_POSTCALL_TRANSCRIBE_ENDPOINT", ""),
		PostCallTranscribeModel:       env("AICC_POSTCALL_TRANSCRIBE_MODEL", "qwen-audio-3.1-asr-flash"),
		PostCallTranscribeMinSec:      envInt("AICC_POSTCALL_TRANSCRIBE_MIN_SEC", 10),
		PostCallTranscribeMaxSec:      envInt("AICC_POSTCALL_TRANSCRIBE_MAX_SEC", 3600),
		PostCallTranscribeDailyMaxMin: envInt("AICC_POSTCALL_TRANSCRIBE_DAILY_MAX_MIN", 600),
		PostCallTranscribeConcurrency: envInt("AICC_POSTCALL_TRANSCRIBE_CONCURRENCY", 2),
		PostCallTranscribeMaxAttempts: envInt("AICC_POSTCALL_TRANSCRIBE_MAX_ATTEMPTS", 3),
		Provider:                      env("AICC_PROVIDER", "openai"),
		ProviderEndpoint:              env("AICC_PROVIDER_ENDPOINT", ""),
		ProviderModel:                 env("AICC_PROVIDER_MODEL", ""),
		ProviderSessionLimit:          sessionLimit,
		ProviderSessionPeriod:         sessionPeriod,
		ProviderSessionLimitFrom:      sessionFrom,
		ProviderTokenLimit:            tokenLimit,
		ProviderTokenPeriod:           tokenPeriod,
		ProviderTokenLimitFrom:        tokenFrom,
		providerQuotaErrs:             append(sessionErrs, tokenErrs...),
		ProviderDialTimeout:           providerDial,
		providerDialTimeoutErr:        providerDialErr,
		IsBotEchoSuppressionEnabled:   envBool("AICC_BOT_ECHO_SUPPRESS", false),
		OutboundEndpoint:              env("AICC_OUTBOUND_ENDPOINT", ""),
		OutboundRingTimeout:           ringTimeout,
		outboundRingTimeoutErr:        ringErr,
		OutboundHours:                 outboundHours,
		outboundHoursErr:              outboundHoursErr,
		OutboundSIPHeaders:            outboundHeaders,
		outboundSIPHeadersErr:         outboundHeadersErr,
		OutboundCallerID:              env("AICC_OUTBOUND_CLID", ""),
		DefaultCountryCode:            env("AICC_DEFAULT_COUNTRY_CODE", "1"),
		IsDefaultCountryCodeSet:       env("AICC_DEFAULT_COUNTRY_CODE", "") != "",
		TimeZone:                      timeZone,
		timeZoneErr:                   timeZoneErr,
		OutboundDialForm:              dialForm,
		outboundDialFormErr:           dialFormErr,
		RecordingBackend:              env("AICC_RECORDING_BACKEND", "FS"),
		RecordingDir:                  env("AICC_RECORDING_DIR", ""),
		S3Endpoint:                    env("AICC_S3_ENDPOINT", ""),
		S3AccessKey:                   env("AICC_S3_ACCESS_KEY", ""),
		S3SecretKey:                   env("AICC_S3_SECRET_KEY", ""),
		S3Bucket:                      env("AICC_S3_BUCKET", "aicc-recordings"),
		S3IsSSL:                       envBool("AICC_S3_SSL", false),
		SessionTTL:                    envDuration("AICC_SESSION_TTL", 12*time.Hour),
		SessionCookie:                 env("AICC_SESSION_COOKIE", "aicc_session"),
		SecureCookies:                 envBool("AICC_SECURE_COOKIES", false),
		TrustedProxies:                env("AICC_TRUSTED_PROXIES", ""),
		LogLevel:                      env("AICC_LOG_LEVEL", "info"),
		LogDir:                        env("AICC_LOG_DIR", "logs"),
		OTLPEndpoint:                  env("AICC_OTLP_ENDPOINT", ""),
		ServiceName:                   env("AICC_SERVICE_NAME", "aicc"),
		ExtensionRange:                env("AICC_EXTENSION_RANGE", "1000-1999"),
		QueueRange:                    env("AICC_QUEUE_RANGE", "7000-7999"),
		RecordingRetentionDays:        envInt("AICC_RECORDING_RETENTION_DAYS", 0),

		WebhookDeliveredRetentionDays: envInt("AICC_WEBHOOK_RETENTION_DELIVERED_DAYS", 7),
		WebhookFailedRetentionDays:    envInt("AICC_WEBHOOK_RETENTION_FAILED_DAYS", 30),
		Seed:                          env("AICC_SEED", ""),
		SeedPassword:                  env("AICC_SEED_PASSWORD", "aicc@123"),
	}

	// The phone's view of the switch derives from the switch's own domain
	// unless a deployment has separated them. Resolved here rather than at
	// every read, so one value is what is validated, logged and handed out.
	if c.SIPDomain == "" {
		c.SIPDomain = c.SwitchDomain
	}
	if c.SIPWSSURL == "" {
		c.SIPWSSURL = "ws://" + c.SIPDomain + ":5066/"
	}

	return c, c.validate()
}

// minPasswordLength mirrors the floor internal/auth enforces on every account
// password; config does not import auth.
const minPasswordLength = 8

func (c Config) validate() error {
	var errs []error
	if c.Env != "dev" && c.Env != "prod" {
		errs = append(errs, fmt.Errorf("AICC_ENV must be dev or prod, got %q", c.Env))
	}
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("AICC_DATABASE_URL must not be empty"))
	}
	if c.DatabaseMaxConns < 1 {
		errs = append(errs, fmt.Errorf("AICC_DATABASE_MAX_CONNS must be >= 1, got %d", c.DatabaseMaxConns))
	}
	if c.InstanceID != "" && !validInstanceID(c.InstanceID) {
		errs = append(errs, fmt.Errorf("AICC_INSTANCE_ID must match [a-z0-9_-]{1,64}, got %q", c.InstanceID))
	}
	if c.SessionTTL < time.Minute {
		errs = append(errs, fmt.Errorf("AICC_SESSION_TTL must be >= 1m, got %s", c.SessionTTL))
	}
	// Caught here rather than in the browser. A phone is handed this URL and
	// has nowhere to go with a value that is not a WebSocket one; the failure
	// would present as a softphone that never connects and says nothing about
	// why.
	//
	// Only when there is one. Load always fills it — an empty AICC_SIP_WSS_URL
	// means "unset", and unset derives from the SIP domain — so an empty value
	// reaching here is a Config assembled in code, with no phone to hand it to.
	if c.SIPWSSURL != "" {
		u, err := url.Parse(c.SIPWSSURL)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("AICC_SIP_WSS_URL is not a URL: %w", err))
		case u.Scheme != "ws" && u.Scheme != "wss":
			errs = append(errs, fmt.Errorf("AICC_SIP_WSS_URL must be ws:// or wss://, got %q", c.SIPWSSURL))
		case u.Host == "":
			errs = append(errs, fmt.Errorf("AICC_SIP_WSS_URL must name a host, got %q", c.SIPWSSURL))
		}
	}
	if _, err := egress.ParseAllowList(c.ToolAllowedHosts); err != nil {
		errs = append(errs, fmt.Errorf("AICC_TOOL_ALLOWED_HOSTS: %w", err))
	}
	if c.TextLLMEndpoint != "" {
		if !strings.HasPrefix(c.TextLLMEndpoint, "http://") && !strings.HasPrefix(c.TextLLMEndpoint, "https://") {
			errs = append(errs, fmt.Errorf(
				"AICC_TEXT_LLM_ENDPOINT must be an http:// or https:// URL, got %q", c.TextLLMEndpoint))
		}
		if c.TextLLMModel == "" {
			errs = append(errs, errors.New("AICC_TEXT_LLM_MODEL must be set when AICC_TEXT_LLM_ENDPOINT is"))
		}
		if c.TextLLMTimeout <= 0 || c.TextLLMTimeout > MaxTextLLMTimeout {
			errs = append(errs, fmt.Errorf(
				"AICC_TEXT_LLM_TIMEOUT must be above 0 and at most %s, got %s", MaxTextLLMTimeout, c.TextLLMTimeout))
		}
		if c.TextLLMContextChars < MinTextLLMContextChars {
			errs = append(errs, fmt.Errorf(
				"AICC_TEXT_LLM_CONTEXT_CHARS must be at least %d, got %d", MinTextLLMContextChars, c.TextLLMContextChars))
		}
	}
	if c.IsPostCallTranscribeEnabled {
		if !strings.HasPrefix(c.PostCallTranscribeEndpoint, "https://") {
			errs = append(errs, errors.New(
				"AICC_POSTCALL_TRANSCRIBE_ENDPOINT must be an https:// URL when post-call "+
					"transcription is enabled: the workspace id is part of the hostname, so "+
					"there is no default that could work"))
		}
		if c.PostCallTranscribeConcurrency < 1 || c.PostCallTranscribeMaxAttempts < 1 ||
			c.PostCallTranscribeMinSec < 0 || c.PostCallTranscribeDailyMaxMin < 0 {
			errs = append(errs, errors.New(
				"AICC_POSTCALL_TRANSCRIBE_CONCURRENCY and _MAX_ATTEMPTS must be at least 1, "+
					"_MIN_SEC and _DAILY_MAX_MIN at least 0"))
		}
		if c.PostCallTranscribeMaxSec != 0 && c.PostCallTranscribeMaxSec < c.PostCallTranscribeMinSec {
			errs = append(errs, errors.New(
				"AICC_POSTCALL_TRANSCRIBE_MAX_SEC must not be below _MIN_SEC (0 is no maximum)"))
		}
	}
	if c.IsTranscriptionEnabled {
		if c.StreamPublicURL == "" {
			errs = append(errs, errors.New(
				"AICC_STREAM_PUBLIC_URL must be set when transcription is enabled: "+
					"it is what the switch dials back, and it is not what we bind"))
		} else if !strings.HasPrefix(c.StreamPublicURL, "ws://") &&
			!strings.HasPrefix(c.StreamPublicURL, "wss://") {
			// Caught here rather than at the first call, where it would present
			// as a tap that silently never connects.
			errs = append(errs, fmt.Errorf(
				"AICC_STREAM_PUBLIC_URL must be ws:// or wss://, got %q", c.StreamPublicURL))
		}
		if c.StreamSecret == "" {
			errs = append(errs, errors.New(
				"AICC_STREAM_SECRET must be set when transcription is enabled: "+
					"the token it signs is the only authentication on that listener"))
		}
		if c.TranscribeProviderName() == "qwen" && c.TranscribeEndpoint == "" {
			errs = append(errs, errors.New(
				"AICC_TRANSCRIBE_ENDPOINT must be set for qwen: the workspace id is "+
					"part of the hostname, so there is no default that could work"))
		}
	}
	// A range that does not parse must not fall back to the default: the
	// symptom would be phones allocated out of a pool nobody chose, and
	// nothing about a working extension says which pool it came from.
	if low, high, err := c.ExtensionPool(); err != nil {
		errs = append(errs, fmt.Errorf("AICC_EXTENSION_RANGE %w", err))
	} else if low < 1 {
		errs = append(errs, fmt.Errorf("AICC_EXTENSION_RANGE must start at 1 or above, got %d", low))
	} else if high < low {
		errs = append(errs, fmt.Errorf(
			"AICC_EXTENSION_RANGE ends before it starts (%d-%d)", low, high))
	}
	if low, high, err := c.QueuePool(); err != nil {
		errs = append(errs, fmt.Errorf("AICC_QUEUE_RANGE %w", err))
	} else if low < 1 {
		errs = append(errs, fmt.Errorf("AICC_QUEUE_RANGE must start at 1 or above, got %d", low))
	} else if high < low {
		errs = append(errs, fmt.Errorf("AICC_QUEUE_RANGE ends before it starts (%d-%d)", low, high))
	}
	// Refused rather than skipped: dropping the entry that did not parse would
	// leave a list that refuses the switch it was meant to name, and every bot
	// call would fail with nothing on the switch's side to say why.
	if _, err := c.BotAllowedPeerPrefixes(); err != nil {
		errs = append(errs, fmt.Errorf("AICC_BOT_ALLOWED_PEERS: %w", err))
	}
	// Refused for the same reason: a proxy left out of the list records its
	// own address for every sign-in, which is the fault the setting exists
	// to fix, and nothing would say why.
	if _, err := c.TrustedProxyPrefixes(); err != nil {
		errs = append(errs, fmt.Errorf("AICC_TRUSTED_PROXIES: %w", err))
	}
	if c.BotMaxCalls < 1 {
		errs = append(errs, fmt.Errorf("AICC_BOT_MAX_CALLS must be at least 1, got %d", c.BotMaxCalls))
	} else if c.BotInboundReserve < 0 || c.BotInboundReserve >= c.BotMaxCalls {
		errs = append(errs, fmt.Errorf(
			"AICC_BOT_INBOUND_RESERVE must be 0 or more and below AICC_BOT_MAX_CALLS (%d), got %d",
			c.BotMaxCalls, c.BotInboundReserve))
	}
	if c.OverflowTightenRate <= 0 || c.OverflowTightenRate >= c.OverflowStopRate || c.OverflowStopRate > 1 {
		errs = append(errs, fmt.Errorf(
			"AICC_OVERFLOW_TIGHTEN_RATE must be above 0 and below AICC_OVERFLOW_STOP_RATE, which must be at most 1; got %g and %g",
			c.OverflowTightenRate, c.OverflowStopRate))
	}
	if c.OverflowHold < 0 || c.OverflowHold > MaxOverflowHold {
		errs = append(errs, fmt.Errorf(
			"AICC_OVERFLOW_HOLD must be between 0 and %s, got %s", MaxOverflowHold, c.OverflowHold))
	}
	if c.TrunkBreakerCount < 1 || c.TrunkBreakerCount > MaxBreakerCount {
		errs = append(errs, fmt.Errorf(
			"AICC_TRUNK_BREAKER_COUNT must be between 1 and %d, got %d", MaxBreakerCount, c.TrunkBreakerCount))
	}
	if c.CarrierRefusalBreakerCount < 1 || c.CarrierRefusalBreakerCount > MaxBreakerCount {
		errs = append(errs, fmt.Errorf(
			"AICC_CARRIER_REFUSAL_BREAKER_COUNT must be between 1 and %d, got %d", MaxBreakerCount, c.CarrierRefusalBreakerCount))
	}
	if c.ProviderBreakerCount < 1 || c.ProviderBreakerCount > MaxBreakerCount {
		errs = append(errs, fmt.Errorf(
			"AICC_PROVIDER_BREAKER_COUNT must be between 1 and %d, got %d", MaxBreakerCount, c.ProviderBreakerCount))
	}
	if c.OutboundMaxRinging < 1 || c.OutboundMaxRinging > MaxOutboundMaxRinging {
		errs = append(errs, fmt.Errorf(
			"AICC_OUTBOUND_MAX_RINGING must be between 1 and %d, got %d", MaxOutboundMaxRinging, c.OutboundMaxRinging))
	}
	if c.CampaignFrequencyWindow < 0 || c.CampaignFrequencyWindow > MaxCampaignFrequencyWindow {
		errs = append(errs, fmt.Errorf(
			"AICC_CAMPAIGN_FREQUENCY_WINDOW must be between 0 (off) and %s, got %s",
			MaxCampaignFrequencyWindow, c.CampaignFrequencyWindow))
	}
	if c.OutboundMaxDialsPerNumberPerDay < 0 || c.OutboundMaxDialsPerNumberPerDay > MaxOutboundMaxDialsPerNumberPerDay {
		errs = append(errs, fmt.Errorf(
			"AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY must be between 0 (off) and %d, got %d",
			MaxOutboundMaxDialsPerNumberPerDay, c.OutboundMaxDialsPerNumberPerDay))
	}
	if c.BotRTPDeadTimeout < 0 || c.BotFirstMediaTimeout < 0 {
		errs = append(errs, fmt.Errorf(
			"AICC_BOT_RTP_DEAD_TIMEOUT and AICC_BOT_FIRST_MEDIA_TIMEOUT must be 0 (off) or more, got %s and %s",
			c.BotRTPDeadTimeout, c.BotFirstMediaTimeout))
	}
	if c.botGreetingWaitErr != nil {
		errs = append(errs, c.botGreetingWaitErr)
	}
	if c.BotGreetingMediaWait < 0 {
		errs = append(errs, fmt.Errorf(
			"AICC_BOT_GREETING_MEDIA_WAIT must be unset, 0 (wait for media) or a positive grace, got %s",
			c.BotGreetingMediaWait))
	}
	if err := ValidateOutboundEndpoint(c.OutboundEndpoint); err != nil {
		errs = append(errs, err)
	}
	if c.outboundRingTimeoutErr != nil {
		errs = append(errs, c.outboundRingTimeoutErr)
	} else if err := ValidateOutboundRingTimeout(c.OutboundRingTimeout); err != nil {
		errs = append(errs, err)
	}
	if c.outboundHoursErr != nil {
		errs = append(errs, c.outboundHoursErr)
	}
	if err := ValidateDefaultCountryCode(c.DefaultCountryCode); err != nil {
		errs = append(errs, err)
	}
	if c.timeZoneErr != nil {
		errs = append(errs, c.timeZoneErr)
	}
	// Refused whether or not the judge is on: a list that does not parse must
	// not fall back to the default, or a deployment that meant to judge MEDIUM
	// too would judge HIGH alone with nothing to say so.
	if c.leadJudgeIntentsErr != nil {
		errs = append(errs, c.leadJudgeIntentsErr)
	}
	if c.leadJudgeMinDurationErr != nil {
		errs = append(errs, c.leadJudgeMinDurationErr)
	}
	if c.leadJudgeMaxConcurrentErr != nil {
		errs = append(errs, c.leadJudgeMaxConcurrentErr)
	}
	if c.outboundDialFormErr != nil {
		errs = append(errs, c.outboundDialFormErr)
	}
	if c.outboundSIPHeadersErr != nil {
		errs = append(errs, c.outboundSIPHeadersErr)
	} else if err := ValidateOutboundSIPHeaders(c.OutboundSIPHeaders); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, c.providerQuotaErrs...)
	if c.httpSlowRequestErr != nil {
		errs = append(errs, c.httpSlowRequestErr)
	} else if c.HTTPSlowRequest < MinHTTPSlowRequest || c.HTTPSlowRequest > MaxHTTPSlowRequest {
		errs = append(errs, fmt.Errorf(
			"AICC_HTTP_SLOW_REQUEST must be between %s and %s, got %s",
			MinHTTPSlowRequest, MaxHTTPSlowRequest, c.HTTPSlowRequest))
	}
	if c.providerDialTimeoutErr != nil {
		errs = append(errs, c.providerDialTimeoutErr)
	} else if c.ProviderDialTimeout < MinProviderDialTimeout || c.ProviderDialTimeout > MaxProviderDialTimeout {
		errs = append(errs, fmt.Errorf(
			"AICC_PROVIDER_DIAL_TIMEOUT must be between %ds and %ds, got %s",
			int(MinProviderDialTimeout.Seconds()), int(MaxProviderDialTimeout.Seconds()), c.ProviderDialTimeout))
	}
	if c.botNoInputErr != nil {
		errs = append(errs, c.botNoInputErr)
	} else if c.BotNoInputTimeout < MinBotNoInputTimeout || c.BotNoInputTimeout > MaxBotNoInputTimeout {
		errs = append(errs, fmt.Errorf(
			"AICC_BOT_NO_INPUT_TIMEOUT must be between %ds and %ds, got %s",
			int(MinBotNoInputTimeout.Seconds()), int(MaxBotNoInputTimeout.Seconds()), c.BotNoInputTimeout))
	}
	if c.botSilenceLimitErr != nil {
		errs = append(errs, c.botSilenceLimitErr)
	} else if floor := c.BotNoInputTimeout + SilenceToolAllowance; c.BotSilenceLimit <= floor {
		errs = append(errs, fmt.Errorf(
			"AICC_BOT_SILENCE_LIMIT must be longer than AICC_BOT_NO_INPUT_TIMEOUT plus the slowest tool (%s), got %s",
			floor, c.BotSilenceLimit))
	} else if c.isBotSilenceLimitSet && c.BotSilenceLimit >= c.BotMaxCallDuration {
		errs = append(errs, fmt.Errorf(
			"AICC_BOT_SILENCE_LIMIT must be shorter than AICC_BOT_MAX_CALL_DURATION (%s), got %s",
			c.BotMaxCallDuration, c.BotSilenceLimit))
	}
	if c.botMaxCallDurationErr != nil {
		errs = append(errs, c.botMaxCallDurationErr)
	} else if c.BotMaxCallDuration < MinBotMaxCallDuration || c.BotMaxCallDuration > MaxBotMaxCallDuration {
		errs = append(errs, fmt.Errorf(
			"AICC_BOT_MAX_CALL_DURATION must be between %ds and %ds, got %s",
			int(MinBotMaxCallDuration.Seconds()), int(MaxBotMaxCallDuration.Seconds()), c.BotMaxCallDuration))
	}
	if c.agentMaxCallDurationErr != nil {
		errs = append(errs, c.agentMaxCallDurationErr)
	} else if c.AgentMaxCallDuration < MinAgentMaxCallDuration || c.AgentMaxCallDuration > MaxAgentMaxCallDuration {
		errs = append(errs, fmt.Errorf(
			"AICC_AGENT_MAX_CALL_DURATION must be between %ds and %ds, got %s",
			int(MinAgentMaxCallDuration.Seconds()), int(MaxAgentMaxCallDuration.Seconds()), c.AgentMaxCallDuration))
	}
	if c.BotEchoDumpDir != "" && !filepath.IsAbs(c.BotEchoDumpDir) {
		// A relative path resolves against the working directory, which on a
		// development machine is the repository: call audio must never land
		// there.
		errs = append(errs, fmt.Errorf(
			"AICC_BOT_ECHO_DUMP_DIR must be an absolute path, got %q", c.BotEchoDumpDir))
	}
	if c.WebhookDeliveredRetentionDays < 0 || c.WebhookFailedRetentionDays < 0 {
		errs = append(errs, fmt.Errorf(
			"AICC_WEBHOOK_RETENTION_*_DAYS must be 0 or more, got %d and %d",
			c.WebhookDeliveredRetentionDays, c.WebhookFailedRetentionDays))
	}
	if c.RecordingRetentionDays < 0 {
		errs = append(errs, fmt.Errorf(
			"AICC_RECORDING_RETENTION_DAYS must be 0 or more, got %d", c.RecordingRetentionDays))
	}
	switch c.Seed {
	case "", "demo", "fresh":
	default:
		errs = append(errs, fmt.Errorf("AICC_SEED must be empty, demo or fresh, got %q", c.Seed))
	}
	// Checked at startup rather than at the first insert: the seed hashes it
	// for accounts, and eight characters is the floor auth.CreateUser and
	// auth.SetPassword enforce, so a shorter one would seed accounts nobody
	// could set that password on again. Counted in characters, as auth counts.
	if n := utf8.RuneCountInString(c.SeedPassword); c.Seed == "demo" && n < minPasswordLength {
		errs = append(errs, fmt.Errorf(
			"AICC_SEED_PASSWORD must be at least %d characters when AICC_SEED=demo, got %d",
			minPasswordLength, n))
	}
	// Not only when the demo seed runs: the stack hands the same value to the
	// switch as its default_password whatever AICC_SEED says, and there it is
	// expanded into an XML attribute (deploy/freeswitch/directory/customers.xml)
	// through the entrypoint's set_var, which refuses a double quote outright.
	// An & or < makes the directory fail to parse; a quote or whitespace ends
	// the value early. Any of them presents as phones that cannot register.
	if bad, ok := unsafeSwitchPasswordRune(c.SeedPassword); ok {
		errs = append(errs, fmt.Errorf(
			"AICC_SEED_PASSWORD must not contain %q: the switch expands it into an XML "+
				"attribute, so & < > \" ' whitespace and control characters are refused", bad))
	}
	return errors.Join(errs...)
}

// unsafeSwitchPasswordRune finds the first character that cannot survive being
// written into the switch's XML configuration as an attribute value.
func unsafeSwitchPasswordRune(password string) (rune, bool) {
	for _, r := range password {
		switch {
		case strings.ContainsRune(`&<>"'`, r), unicode.IsSpace(r), unicode.IsControl(r):
			return r, true
		case r == unicode.ReplacementChar:
			// Not valid UTF-8, which no XML parser accepts either.
			return r, true
		}
	}
	return 0, false
}

// IsDev reports whether the process runs in development mode.
func (c Config) IsDev() bool { return c.Env == "dev" }

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// DefaultOverflowHold is how long an answered outbound call may wait for a bot
// slot; MaxOverflowHold bounds it, since the customer is listening to nothing.
const (
	DefaultOverflowHold = 1500 * time.Millisecond
	MaxOverflowHold     = 10 * time.Second
)

// The campaign breakers (design 10 section 7.4): how many consecutive
// failures pause a campaign, and the largest value accepted.
const (
	DefaultTrunkBreakerCount    = 20
	DefaultProviderBreakerCount = 5
	// DefaultCarrierRefusalBreakerCount is the run of carrier refusals of the
	// number that pauses a campaign (#804).
	DefaultCarrierRefusalBreakerCount = 20
	MaxBreakerCount                   = 1000
)

// The dialer's own limits. 100 ringing legs is what one trunk is commonly
// asked to carry unanswered; the bot-capacity rule is the tighter bound on a
// default deployment (220 bot sessions), so this one only matters where the
// trunk, not the bot, is the scarce thing. The frequency window keeps one
// number from being worked by two campaigns in the same day.
const (
	DefaultOutboundMaxRinging      = 100
	MaxOutboundMaxRinging          = 100000
	DefaultCampaignFrequencyWindow = 24 * time.Hour
	MaxCampaignFrequencyWindow     = 30 * 24 * time.Hour
	// The daily dial cap: the 4th dial of a local day to one number is not
	// sent. 0 turns it off.
	DefaultOutboundMaxDialsPerNumberPerDay = 3
	MaxOutboundMaxDialsPerNumberPerDay     = 100
)

// Overflow control's defaults (design 10 section 6.5).
const (
	DefaultOverflowTightenRate = 0.01
	DefaultOverflowStopRate    = 0.03
)

// CampaignInboundReserve is how many bot slots campaign admission keeps free
// for inbound calls. An explicit AICC_BOT_INBOUND_RESERVE is the figure, and it
// is then also what every outbound reservation respects, so there is one number.
// Left unset, campaigns keep max(2, 10 % of AICC_BOT_MAX_CALLS) free (never
// more than leaves one slot for outbound) while a call that was admitted and
// answers may still take any free slot: refusing it would lose the lead the
// admission rule already paid for.
func (c Config) CampaignInboundReserve() int {
	if c.IsBotInboundReserveSet {
		return c.BotInboundReserve
	}
	return min(max(2, c.BotMaxCalls/10), max(c.BotMaxCalls-1, 0))
}

func envInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// envIsSet reports a variable that is set to something: an empty value means
// unset everywhere in this file.
func envIsSet(key string) bool {
	v, ok := os.LookupEnv(key)
	return ok && v != ""
}

func envBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// envDurationIfSet is envDuration for a setting where unset and zero differ:
// ok is false when the variable is unset or empty; a malformed value is an
// error, which validate refuses.
func envDurationIfSet(key string) (d time.Duration, ok bool, err error) {
	v, isSet := os.LookupEnv(key)
	if !isSet || v == "" {
		return 0, false, nil
	}
	d, err = time.ParseDuration(v)
	if err != nil {
		return 0, false, fmt.Errorf("%s=%q is not a duration; use 0, or a Go duration such as 500ms or 3s", key, v)
	}
	return d, true, nil
}

// envCountIfSet is a whole number of at least zero, for a setting where unset
// and zero differ: ok is false when the variable is unset or empty; anything
// else that is not such a number is an error, which validate refuses.
func envCountIfSet(key string) (n int, ok bool, err error) {
	v, isSet := os.LookupEnv(key)
	if !isSet || v == "" {
		return 0, false, nil
	}
	n, err = strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, false, fmt.Errorf("%s=%q is not a whole number of at least 0; leave it empty for the provider profile's default, 0 for off", key, v)
	}
	return n, true, nil
}

// envProviderLimit reads one of the provider's quota limits (kind SESSION or
// TOKEN) in either of its forms (#644): AICC_PROVIDER_<kind>_LIMIT with
// AICC_PROVIDER_<kind>_PERIOD, a count over a Go duration (empty is 60s), or
// AICC_PROVIDER_<kind>_RPM, the v0.9.0 form, the same count over 60s. from is
// the setting that gave the limit, empty when neither form is set. Setting
// both forms, a period without its limit, a period that is not a positive
// duration, or a malformed count each comes back as an error naming the
// setting, which validate refuses.
func envProviderLimit(kind string) (limit int, period time.Duration, from string, errs []error) {
	rpmKey := "AICC_PROVIDER_" + kind + "_RPM"
	limitKey := "AICC_PROVIDER_" + kind + "_LIMIT"
	periodKey := "AICC_PROVIDER_" + kind + "_PERIOD"
	rpm, isRPMSet, err := envCountIfSet(rpmKey)
	if err != nil {
		errs = append(errs, err)
	}
	n, isLimitSet, err := envCountIfSet(limitKey)
	if err != nil {
		errs = append(errs, err)
	}
	p, isPeriodSet, err := envDurationIfSet(periodKey)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("%s=%q is not a duration; use a Go duration such as 1s or 12s", periodKey, os.Getenv(periodKey)))
	case isPeriodSet && p <= 0:
		errs = append(errs, fmt.Errorf("%s must be a positive duration such as 1s or 12s, got %s", periodKey, p))
	}
	switch {
	case envIsSet(rpmKey) && envIsSet(limitKey):
		errs = append(errs, fmt.Errorf("%s and %s are both set; set one: %s counts over %s, %s over 60s",
			rpmKey, limitKey, limitKey, periodKey, rpmKey))
	case envIsSet(periodKey) && !envIsSet(limitKey):
		errs = append(errs, fmt.Errorf("%s is set without %s; set the count with its period (%s is always over 60s)",
			periodKey, limitKey, rpmKey))
	}
	switch {
	case len(errs) > 0:
		return 0, 0, "", errs
	case isLimitSet:
		if !isPeriodSet {
			p = time.Minute
		}
		return n, p, limitKey, nil
	case isRPMSet:
		return rpm, time.Minute, rpmKey, nil
	}
	return 0, 0, "", nil
}

// loadDotEnv reads KEY=VALUE lines from path, without overriding existing
// environment variables. A missing file is not an error.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if _, exists := os.LookupEnv(key); !exists {
			os.Setenv(key, value)
		}
	}
}

// TranscribeProviderName is the recognition client this deployment runs.
// Empty follows the conversational provider, because one vendor is reachable
// per deployment — but the two are separate settings, because a deployment may
// legitimately transcribe with one and converse with the other.
func (c Config) TranscribeProviderName() string {
	if c.TranscribeProvider != "" {
		return c.TranscribeProvider
	}
	return c.Provider
}

// DefaultLeadJudgeIntents is AICC_LEAD_JUDGE_INTENTS when it is unset: the
// judge reads HIGH leads alone. HIGH,MEDIUM is what v0.9.2 judged.
const DefaultLeadJudgeIntents = "HIGH"

// LeadJudgeableIntents are the values AICC_LEAD_JUDGE_INTENTS accepts: the
// declared leads a text model can read at all. They mirror campaign.LeadHigh
// and campaign.LeadMedium (campaign.IsLeadJudgeable); config does not import
// campaign.
func LeadJudgeableIntents() []string { return []string{"HIGH", "MEDIUM"} }

// ParseLeadJudgeIntents reads AICC_LEAD_JUDGE_INTENTS: a comma-separated list
// of HIGH and MEDIUM, each at most once, written in capitals as the API writes
// a lead intent. Whitespace around an item is ignored and the order written is
// kept. A list with no item, an empty item (a leading, trailing or doubled
// comma), an unknown value and a repeated one are each an error: the judge is
// turned off with AICC_LEAD_JUDGE_ENABLED=false, not with an empty list.
func ParseLeadJudgeIntents(raw string) ([]string, error) {
	const name = "AICC_LEAD_JUDGE_INTENTS"
	accepted := LeadJudgeableIntents()
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("%s must list HIGH, MEDIUM or both, got %q; "+
			"AICC_LEAD_JUDGE_ENABLED=false turns the judge off", name, raw)
	}
	var out []string
	for item := range strings.SplitSeq(raw, ",") {
		item = strings.TrimSpace(item)
		switch {
		case item == "":
			return nil, fmt.Errorf("%s has an empty item in %q (a leading, trailing or doubled comma)", name, raw)
		case !slices.Contains(accepted, item):
			return nil, fmt.Errorf("%s must list HIGH, MEDIUM or both, got %q in %q", name, item, raw)
		case slices.Contains(out, item):
			return nil, fmt.Errorf("%s names %s twice in %q", name, item, raw)
		}
		out = append(out, item)
	}
	return out, nil
}

// DefaultLeadJudgeMinDuration is AICC_LEAD_JUDGE_MIN_DURATION when it is
// unset: a campaign call the bot handled alone that lasted 20 seconds or more
// is judged whatever lead it declared.
const DefaultLeadJudgeMinDuration = "20s"

// DefaultLeadJudgeMaxConcurrent is AICC_LEAD_JUDGE_MAX_CONCURRENT when it is
// unset.
const DefaultLeadJudgeMaxConcurrent = "8"

// ParseLeadJudgeMinDuration reads AICC_LEAD_JUDGE_MIN_DURATION: a Go duration,
// 0 for the rule off. A negative value and anything that is not a duration are
// errors, so a typo never falls back to the default behind the operator's back.
func ParseLeadJudgeMinDuration(raw string) (time.Duration, error) {
	const name = "AICC_LEAD_JUDGE_MIN_DURATION"
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a duration; use 0 to turn the rule off, or a Go duration such as 20s", name, raw)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s=%q is negative; use 0 to turn the rule off, or a Go duration such as 20s", name, raw)
	}
	return d, nil
}

// ParseLeadJudgeMaxConcurrent reads AICC_LEAD_JUDGE_MAX_CONCURRENT: a whole
// number of at least 1.
func ParseLeadJudgeMaxConcurrent(raw string) (int, error) {
	const name = "AICC_LEAD_JUDGE_MAX_CONCURRENT"
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s=%q is not a whole number of at least 1", name, raw)
	}
	return n, nil
}

// DefaultTimeZone is AICC_TIME_ZONE when it is unset.
const DefaultTimeZone = "UTC"

// ParseTimeZone resolves AICC_TIME_ZONE, an IANA time zone name such as
// Asia/Shanghai. "Local" is refused: it names whatever zone the host happens
// to be in, which is not a setting. The zone database is compiled in
// (time/tzdata), so a name resolves in a container that ships none.
func ParseTimeZone(name string) (*time.Location, error) {
	if name == "Local" {
		return nil, errors.New(`AICC_TIME_ZONE must be an IANA time zone name such as Asia/Shanghai or UTC, got "Local"`)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("AICC_TIME_ZONE must be an IANA time zone name such as Asia/Shanghai or UTC, got %q", name)
	}
	return loc, nil
}

// Location is the deployment's time zone (TimeZone), UTC when none was
// loaded.
func (c Config) Location() *time.Location {
	if c.TimeZone == nil {
		return time.UTC
	}
	return c.TimeZone
}

// validInstanceID reports whether id matches [a-z0-9_-]{1,64}, the same
// pattern the switch's entrypoint enforces on FS_CALLCENTER_INSTANCE_ID.
func validInstanceID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, ch := range id {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' && ch != '-' {
			return false
		}
	}
	return true
}

// ValidateDefaultCountryCode accepts empty (unset) or 1 to 3 ASCII digits with
// no "+" and no leading zero: a country calling code.
func ValidateDefaultCountryCode(code string) error {
	if code == "" {
		return nil
	}
	if len(code) > 3 || code[0] == '0' {
		return fmt.Errorf("AICC_DEFAULT_COUNTRY_CODE must be 1 to 3 digits without a leading zero or +, got %q", code)
	}
	for _, ch := range code {
		if ch < '0' || ch > '9' {
			return fmt.Errorf("AICC_DEFAULT_COUNTRY_CODE must be 1 to 3 digits without a leading zero or +, got %q", code)
		}
	}
	return nil
}
