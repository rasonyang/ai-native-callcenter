// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// AgentService is the agent presence surface used by the API.
type AgentService interface {
	Login(ctx context.Context, agentID uuid.UUID) (agents.Presence, error)
	// Logout signs an agent out, on a call or not; SignOut is the agent's own
	// request and is refused with agents.ErrOnCall while they are on one.
	Logout(ctx context.Context, agentID uuid.UUID) (agents.Presence, error)
	SignOut(ctx context.Context, agentID uuid.UUID) (agents.Presence, error)
	Ready(ctx context.Context, agentID uuid.UUID) (agents.Presence, error)
	NotReady(ctx context.Context, agentID uuid.UUID, reason agents.Reason) (agents.Presence, error)
	// An error from Presence, BoundExtensionFor, DeviceAtExtension or
	// WrapUpCall means the database could not be asked, never that the answer is no.
	Presence(ctx context.Context, agentID uuid.UUID) (agents.Presence, error)
	// CallcenterNameFor is the switch's own name for an agent, for the
	// commands that have to name them the way mod_callcenter knows them.
	CallcenterNameFor(ctx context.Context, agentID uuid.UUID) string
	// BoundExtensionFor is the phone configuration binds to an agent identity.
	// A supervisor is not signed in anywhere, so this is the only phone that
	// is theirs to be reached at.
	BoundExtensionFor(ctx context.Context, agentID uuid.UUID) (string, error)
	// DeviceAtExtension and AgentAtExtension ask about a phone rather than
	// about a person. Registration is a fact about the phone and outlives its
	// agent logging out, which is what lets a call be placed for somebody who
	// is on the floor but never signed into this application; who is signed in
	// there, if anybody, is the separate question.
	DeviceAtExtension(ctx context.Context, extensionNumber string) (isRegistered, isInService, isKnown bool, err error)
	AgentAtExtension(ctx context.Context, extensionNumber string) (agentID uuid.UUID, ok bool)
	Roster(ctx context.Context) ([]agents.RosterEntry, error)

	// EndWrapUp completes after-call work; WrapUpCall names the call it was
	// for, which is what a filing is recorded against.
	EndWrapUp(ctx context.Context, agentID uuid.UUID) (agents.Presence, error)
	WrapUpCall(ctx context.Context, agentID uuid.UUID) (callID uuid.UUID, ok bool, err error)

	// EndWrapUp completes after-call work; WrapUpCall names the call it was
	// for, which is what a filing is recorded against.
	// Configuration, as administration edits it.
	CreateAgent(ctx context.Context, cfg agents.AgentConfig) (agents.AgentConfig, error)
	// MirrorAgent tells the switch about an agent provisioned around this
	// service, in the one transaction that writes account, identity and phone.
	MirrorAgent(ctx context.Context, agentID uuid.UUID)
	UpdateAgent(ctx context.Context, cfg agents.AgentConfig) (agents.AgentConfig, error)
	DeleteAgent(ctx context.Context, agentID uuid.UUID) error
}

// SIPSessionService mints the credential an agent's phone registers with.
// Nil means the deployment issues none — issuing answers 501, revoking 204 and
// the read 404, which is what a caller needs to tell "not configured" from
// "refused".
type SIPSessionService interface {
	Issue(ctx context.Context, agentID uuid.UUID, expiresAt time.Time) (sipsession.Issued, error)
	Revoke(ctx context.Context, agentID uuid.UUID) error
	Live(ctx context.Context, agentID uuid.UUID) (sipsession.LiveSession, error)
}

// TrunkReader reports the gateways the switch holds. Read-only by design: a
// gateway is defined in the switch's own configuration, not here.
type TrunkReader interface {
	Trunks() ([]telephony.Trunk, error)
}

// Server owns the HTTP surface: REST, SSE and the embedded SPA.
type Server struct {
	cfg         config.Config
	auth        *auth.Service
	hub         *events.Hub
	agents      AgentService
	agentDir    AgentDirectory
	calls       CallService
	transcripts TranscriptStates
	catalog     CatalogService
	contacts    ContactService
	dnc         DNCService
	testNumbers TestNumberService
	campaigns   CampaignService
	ledger      *store.LedgerStore
	postCall    PostCallTranscriber
	flows       FlowService
	accounts    AccountService
	trunks      TrunkReader
	recordings  RecordingStreamer
	auditor     Auditor
	outbound    OutboundService
	webhooks    WebhookService
	keys        KeyService
	sipSessions SIPSessionService
	spa         http.Handler

	// trustedProxies are the peers whose X-Forwarded-For names the client
	// (AICC_TRUSTED_PROXIES); empty reads no header. See clientIP.
	trustedProxies []netip.Prefix

	// auditTimeout bounds one audit write; zero means auditWriteTimeout.
	auditTimeout time.Duration
	// requestLogger receives the per-request lines; nil means slog.Default().
	requestLogger *slog.Logger
	// streamHeartbeat overrides heartbeatInterval in tests; zero uses the
	// production 15 seconds.
	streamHeartbeat time.Duration
	// streamRecheckTimeout overrides credentialRecheckTimeout in tests; zero
	// uses the production 2 seconds.
	streamRecheckTimeout time.Duration
	// shutdown is closed once by ShutdownStreams when the HTTP server starts
	// shutting down, so open event streams return instead of holding
	// srv.Shutdown until its deadline. The mutex lets a zero-value Server
	// create the channel lazily.
	shutdownMu     sync.Mutex
	shutdown       chan struct{}
	shutdownClosed bool
}

// Deps are the services the API exposes.
type Deps struct {
	// PostCall queues post-call transcription. Nil when the feature is off.
	PostCall PostCallTranscriber
	Auth     *auth.Service
	Hub      *events.Hub
	Agents   AgentService
	AgentDir AgentDirectory
	Calls    CallService
	// Transcripts answers what state a call's transcription is in. Nil means
	// the snapshot cannot say, which is honest rather than invented.
	Transcripts TranscriptStates
	Catalog     CatalogService
	// Contacts is the customer record book; nil hides the contact endpoints.
	Contacts ContactService
	// DNC is the do-not-call list; nil hides its endpoints.
	DNC DNCService
	// TestNumbers is the list of numbers the campaign frequency window does not
	// hold back; nil hides its endpoints.
	TestNumbers TestNumberService
	// Campaigns is the AI outbound campaign model; nil hides its endpoints.
	Campaigns CampaignService
	// Ledger serves finished calls: CDRs, transcripts, recordings, reviews.
	Ledger *store.LedgerStore
	// Flows are the conversations the bot runs; nil hides the flow endpoints
	// and leaves `aicc flowadd` as the only way in.
	Flows FlowService
	// Accounts provisions people; nil leaves `aicc useradd` as the only way in.
	Accounts AccountService
	// Trunks reports the gateways the switch holds; nil leaves the card empty.
	Trunks TrunkReader
	// Recordings streams stored call audio; nil disables playback.
	Recordings RecordingStreamer
	// Auditor records mutating requests; nil disables the trail.
	Auditor Auditor
	// Outbound places calls; nil hides the dial endpoints.
	Outbound OutboundService
	// Webhooks tells a customer's own system about finished calls; nil hides
	// the subscription endpoints.
	Webhooks WebhookService
	// Keys authenticates bearer API keys and owns the key management
	// endpoints. Nil means the deployment issues none, every bearer is
	// answered with the same 401, and the /api-keys operations are not
	// mounted — the same shape every other optional dependency here has.
	Keys KeyService
	// SIPSessions mints an agent's phone credential. Nil leaves a deployment
	// with no zero-config phone, which is how one that predates this feature
	// keeps working.
	SIPSessions SIPSessionService
	// SPA may be nil during development, when the Vite dev server serves the
	// frontend instead.
	SPA http.Handler
}

// New builds the server.
func New(cfg config.Config, deps Deps) *Server {
	s := &Server{
		cfg:         cfg,
		auth:        deps.Auth,
		hub:         deps.Hub,
		agents:      deps.Agents,
		agentDir:    deps.AgentDir,
		calls:       deps.Calls,
		transcripts: deps.Transcripts,
		catalog:     deps.Catalog,
		contacts:    deps.Contacts,
		dnc:         deps.DNC,
		testNumbers: deps.TestNumbers,
		campaigns:   deps.Campaigns,
		ledger:      deps.Ledger,
		postCall:    deps.PostCall,
		flows:       deps.Flows,
		accounts:    deps.Accounts,
		trunks:      deps.Trunks,
		recordings:  deps.Recordings,
		auditor:     deps.Auditor,
		outbound:    deps.Outbound,
		webhooks:    deps.Webhooks,
		keys:        deps.Keys,
		sipSessions: deps.SIPSessions,
		spa:         deps.SPA,
		shutdown:    make(chan struct{}),
	}
	// Load has already refused a list that does not parse.
	s.trustedProxies, _ = cfg.TrustedProxyPrefixes()
	// A session that ends in the auth service (sign-out, password reset)
	// takes its open event streams with it. A CLI command builds its own
	// service with no listener; the running server's streams recheck their
	// credential on the heartbeat, so those end within one heartbeat.
	if s.auth != nil && s.hub != nil {
		s.auth.OnSessionEnded(func(end auth.SessionEnd) {
			if end.SessionID != uuid.Nil {
				s.hub.EndSession(end.SessionID)
			} else {
				s.hub.EndSessionsForUser(end.UserID)
			}
		})
	}
	return s
}

// shutdownSignal returns the channel open event streams select on, creating
// it if the Server was built as a literal rather than by New.
func (s *Server) shutdownSignal() <-chan struct{} {
	s.shutdownMu.Lock()
	defer s.shutdownMu.Unlock()
	if s.shutdown == nil {
		s.shutdown = make(chan struct{})
	}
	return s.shutdown
}

// ShutdownStreams closes the shutdown signal every open event stream selects
// on. cmd registers it with http.Server.RegisterOnShutdown so streams end when
// shutdown starts instead of holding srv.Shutdown until its deadline.
func (s *Server) ShutdownStreams() {
	s.shutdownMu.Lock()
	defer s.shutdownMu.Unlock()
	if s.shutdown == nil {
		s.shutdown = make(chan struct{})
	}
	if !s.shutdownClosed {
		close(s.shutdown)
		s.shutdownClosed = true
	}
}

// Handler builds the router.
func (s *Server) Handler() http.Handler {
	return otelhttp.NewHandler(s.router(), "aicc")
}

// router builds the routing table. It is split from Handler so tests can walk
// the tree — the otel wrapper hides it from chi.Walk.
func (s *Server) router() chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	// middleware.RealIP is deliberately not used: it trusts client-supplied
	// forwarding headers. A deployment behind a proxy names it in
	// AICC_TRUSTED_PROXIES, and clientIP reads the header from that peer only.
	// The request log sits outside Recoverer, so it logs the status Recoverer
	// leaves: the 500 it answers a panic with, unless the handler had already
	// written a status before it panicked. A later 500 cannot replace that
	// status, so the client got it and the line keeps it.
	r.Use(s.requestLog)
	r.Use(middleware.Recoverer)

	// Every operation is mounted through the generated wrapper, which binds
	// and validates the contract's path, query and header parameters before
	// the handler sees them. Nothing parses a parameter twice.
	op := s.apiWrapper()

	r.Route("/api/v1", func(v1 chi.Router) {
		// The API answers its own misses, in the envelope, before the SPA
		// fallback can.
		//
		// chi propagates a parent's NotFound into every subrouter that has
		// none of its own (Mux.updateSubRoutes), so the r.NotFound(spa) at
		// the bottom of this function would otherwise answer an unknown
		// /api/v1 path with index.html and a 200 — which a client library
		// cannot tell from success: it either dies parsing HTML as JSON,
		// with an error that names nothing real, or believes the call
		// worked. This repository has been bitten once already, by a
		// contract operation that had no route (see routes_test.go).
		// Claiming the handlers here means the propagation skips this
		// subtree, and the SPA keeps every path outside it.
		v1.NotFound(func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"no such endpoint", map[string]any{"path": r.URL.Path})
		})
		v1.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed,
				"the endpoint does not take this method",
				map[string]any{"method": r.Method, "path": r.URL.Path})
		})

		// Request-scoped routes carry a timeout; the event stream must not.
		v1.Group(func(short chi.Router) {
			short.Use(mutatingRequestContext)
			short.Use(middleware.Timeout(30 * time.Second))

			// Signing in is the one operation with nothing to authenticate.
			short.Post("/auth/login", op.Login)
			// The contract serves itself, to anyone. A deployment that cannot
			// hand out its own API description is asking every integrator to
			// trust a file they found somewhere else.
			short.Get("/openapi.json", op.GetOpenAPI)

			// Everything else authenticates. Which credential reaches which
			// operation, and what it must carry, is the contract's answer and
			// is applied by enforceContract inside the generated wrapper — so
			// this routing table says only what exists, never who may use it.
			// That is why there is one group here where there used to be a
			// nest of role groups: a route's authorization is no longer a
			// property of where it is mounted.
			short.Group(func(private chi.Router) {
				private.Use(s.authenticate)
				private.Use(s.auditTrail)

				private.Post("/auth/logout", op.Logout)
				private.Get("/auth/me", op.GetMe)

				if s.agents != nil {
					private.Get("/agent/presence", op.GetAgentPresence)
					private.Post("/agent/login", op.AgentLogin)
					private.Post("/agent/logout", op.AgentLogout)
					private.Post("/agent/ready", op.AgentReady)
					private.Post("/agent/not-ready", op.AgentNotReady)
					private.Get("/agent/wrap-up", op.GetAgentWrapUp)
					private.Post("/agent/wrap-up", op.AgentWrapUp)
					private.Get("/agent/sip-session", op.GetAgentSIPSession)
					private.Post("/agent/sip-session", op.CreateAgentSIPSession)
					private.Delete("/agent/sip-session", op.DeleteAgentSIPSession)

					private.Get("/agents", op.ListAgents)
					private.Post("/agents/{agentId}/force-logout", op.ForceLogoutAgent)

					private.Post("/agents", op.CreateAgent)
					private.Put("/agents/{agentId}", op.UpdateAgent)
					private.Delete("/agents/{agentId}", op.DeleteAgent)
					private.Get("/users", op.ListUsers)
				}

				if s.calls != nil {
					private.Get("/calls/mine", op.ListMyCalls)
					private.Get("/calls/waiting", op.ListWaitingCalls)
					private.Post("/calls/{callId}/answer", op.AnswerCall)
					private.Post("/calls/{callId}/hold", op.HoldCall)
					private.Post("/calls/{callId}/retrieve", op.RetrieveCall)
					private.Post("/calls/{callId}/mute", op.MuteCall)
					private.Post("/calls/{callId}/unmute", op.UnmuteCall)
					private.Post("/calls/{callId}/transfer", op.TransferCall)
					private.Post("/calls/{callId}/dtmf", op.SendCallDTMF)
					private.Patch("/calls/{callId}/user-data", op.PatchUserData)
					private.Get("/calls", op.ListCalls)
					private.Post("/calls/{callId}/monitor", op.MonitorCall)
					// Ending a call: a system that dials must be able to stop
					// what it started, and the call it placed has no agent on
					// it for an agent's rule to reach. The handler decides
					// which leg goes, because an agent ends their own and
					// everybody else ends the call.
					private.Post("/calls/{callId}/hangup", op.HangupCall)
				}

				private.Get("/calls/{callId}/transcript", op.GetCallTranscript)

				if s.catalog != nil {
					private.Get("/extensions", op.ListExtensions)
					private.Post("/extensions", op.CreateExtension)
					private.Put("/extensions/{extensionId}", op.UpdateExtension)
					private.Delete("/extensions/{extensionId}", op.DeleteExtension)
					// The one way to learn a phone's credential, and the one
					// place that reading it is recorded.
					private.Get("/extensions/{extensionId}/password", op.RevealExtensionPassword)

					private.Get("/queues", op.ListQueues)
					private.Post("/queues", op.CreateQueue)
					private.Post("/queues/reload", op.ReloadQueues)
					private.Put("/queues/{queueId}", op.UpdateQueue)
					private.Delete("/queues/{queueId}", op.DeleteQueue)
					private.Get("/queues/{queueId}/agents", op.ListQueueAgents)
					private.Put("/queues/{queueId}/agents", op.StaffQueue)
					private.Delete("/queues/{queueId}/agents/{agentId}", op.UnstaffQueue)

					// Who changed what: the trail names accounts and carries
					// what their requests contained.
					private.Get("/audit-logs", op.ListAuditLogs)

					private.Post("/users", op.CreateUser)
					private.Put("/users/{userId}", op.UpdateUser)
					private.Post("/users/{userId}/password", op.ResetUserPassword)

					private.Get("/dids", op.ListDIDs)
					private.Post("/dids", op.CreateDID)
					private.Put("/dids/{didId}", op.UpdateDID)
					private.Delete("/dids/{didId}", op.DeleteDID)
				}

				if s.flows != nil {
					private.Get("/flows", op.ListFlows)
					private.Post("/flows", op.CreateFlow)
					private.Get("/flows/{flowId}", op.GetFlow)
					private.Put("/flows/{flowId}", op.UpdateFlowDraft)
					private.Post("/flows/{flowId}/publish", op.PublishFlow)
					private.Get("/flows/{flowId}/revisions/{revisionId}", op.GetFlowRevision)
				}

				if s.ledger != nil {
					private.Get("/cdrs/mine", op.ListMyCDRs)
					private.Get("/dispositions", op.ListDispositions)
					private.Get("/reports/me", op.GetMyDay)

					// A recording is heard by whoever may hear the call. The
					// handlers draw that line against the call's agent list.
					private.Get("/calls/{callId}/recordings", op.ListCallRecordings)
					private.Get("/recordings/{recordingId}/audio", op.GetRecordingAudio)

					// The batch transcript of a recording. Read with the same
					// rule as the audio; the POST is routed even when the
					// feature is off, so that it can say so (409).
					private.Get("/calls/{callId}/transcription", op.GetPostCallTranscription)
					private.Post("/calls/{callId}/transcription", op.RequestPostCallTranscription)

					private.Get("/cdrs", op.ListCDRs)
					private.Get("/cdrs/{callId}", op.GetCDR)
					private.Get("/calls/{callId}/reviews", op.ListCallReviews)
					private.Get("/calls/{callId}/queue-events", op.ListCallQueueEvents)
					private.Post("/recordings/{recordingId}/reviews", op.CreateRecordingReview)
					private.Get("/reports/overview", op.GetReportOverview)
					private.Get("/reports/queues", op.GetReportQueues)
					private.Get("/reports/daily", op.GetReportDaily)

					private.Get("/callbacks", op.ListCallbacks)
					private.Post("/callbacks/{callbackId}/claim", op.ClaimCallback)
					private.Post("/callbacks/{callbackId}/release", op.ReleaseCallback)
					private.Post("/callbacks/{callbackId}/complete", op.CompleteCallback)
				}

				if s.contacts != nil {
					private.Get("/contacts", op.ListContacts)
					private.Post("/contacts", op.CreateContact)
					private.Put("/contacts/{contactId}", op.UpdateContact)
					private.Delete("/contacts/{contactId}", op.DeleteContact)
				}

				if s.dnc != nil {
					private.Get("/dnc-numbers", op.ListDNCNumbers)
					private.Post("/dnc-numbers", op.CreateDNCNumber)
					private.Delete("/dnc-numbers/{number}", op.DeleteDNCNumber)
				}

				if s.testNumbers != nil {
					private.Get("/test-numbers", op.ListTestNumbers)
					private.Post("/test-numbers", op.CreateTestNumber)
					private.Delete("/test-numbers/{number}", op.DeleteTestNumber)
				}

				if s.campaigns != nil {
					private.Get("/campaigns", op.ListCampaigns)
					private.Post("/campaigns", op.CreateCampaign)
					private.Get("/campaigns/settings", op.GetCampaignSettings)
					private.Get("/campaigns/{campaignId}", op.GetCampaign)
					private.Patch("/campaigns/{campaignId}", op.UpdateCampaign)
					private.Delete("/campaigns/{campaignId}", op.DeleteCampaign)
					private.Post("/campaigns/{campaignId}/start", op.StartCampaign)
					private.Post("/campaigns/{campaignId}/pause", op.PauseCampaign)
					private.Post("/campaigns/{campaignId}/resume", op.ResumeCampaign)
					private.Post("/campaigns/{campaignId}/cancel", op.CancelCampaign)
					private.Get("/campaigns/{campaignId}/contacts", op.ListCampaignContacts)
					private.Get("/campaigns/{campaignId}/attempts", op.ListCampaignAttempts)
					private.Get("/campaigns/{campaignId}/outcome-summary", op.GetCampaignOutcomeSummary)
					private.Post("/campaigns/{campaignId}/contacts", op.ImportCampaignContacts)
				}

				// Where finished calls are sent is configuration, the same kind
				// of decision as defining a queue or a number — and it is
				// reachable by a properly scoped key like every other
				// configuration operation. The old rule shut the API key out of
				// it entirely; that was a rule about credentials written where
				// the contract could not state it, and it is now config:write
				// like the rest.
				if s.webhooks != nil {
					private.Get("/webhook-subscriptions", op.ListWebhookSubscriptions)
					private.Post("/webhook-subscriptions", op.CreateWebhookSubscription)
					private.Get("/webhook-subscriptions/{subscriptionId}", op.GetWebhookSubscription)
					private.Put("/webhook-subscriptions/{subscriptionId}", op.UpdateWebhookSubscription)
					private.Delete("/webhook-subscriptions/{subscriptionId}", op.DeleteWebhookSubscription)
					private.Get("/webhook-subscriptions/{subscriptionId}/deliveries", op.ListWebhookDeliveries)
				}

				if s.outbound != nil {
					private.Post("/calls", op.CreateCall)
				}

				private.Get("/system/health", op.GetSystemHealth)

				if s.keys != nil {
					private.Get("/api-keys", op.ListAPIKeys)
					private.Post("/api-keys", op.CreateAPIKey)
					private.Get("/api-keys/{keyId}", op.GetAPIKey)
					private.Patch("/api-keys/{keyId}", op.UpdateAPIKey)
					private.Post("/api-keys/{keyId}/revoke", op.RevokeAPIKey)
				}
			})
		})

		// A download: authenticated, authorised by the contract and mounted
		// through the wrapper like every operation above, without their
		// 30-second bound. The file streams for as long as the client takes to
		// read it, and the bound would cut a two-month export short in the
		// middle of a row. It holds no database connection between batches
		// (LedgerStore.ExportCDRs), so a slow reader costs a goroutine.
		v1.Group(func(download chi.Router) {
			download.Use(s.authenticate)
			download.Use(s.auditTrail)
			if s.ledger != nil {
				download.Get("/cdrs/export", op.ExportCDRs)
				download.Get("/cdrs/recordings/export", op.ExportCDRRecordings)
			}
		})

		// Long-lived stream: no timeout, it ends with the client connection.
		//
		// The one route that does not go through the wrapper. Binding the
		// contract's parameters here would reject a resume point it cannot
		// parse, and an EventSource retries a rejected request forever with
		// the same header — see StreamEvents for why that must degrade to a
		// fresh stream instead.
		//
		// Being outside the wrapper, it is also outside enforceContract, so it
		// applies the contract's rule for itself — the one place in this file
		// where authorization is written by hand, and it is written by asking
		// the same generated table.
		v1.With(s.authenticate, s.enforceContract).Get("/events", func(w http.ResponseWriter, r *http.Request) {
			s.StreamEvents(w, r, api.StreamEventsParams{})
		})
	})

	if s.spa != nil {
		r.NotFound(s.spa.ServeHTTP)
	}

	return r
}

// Readiness is what the ops listener's /readyz asks of the process.
//
// Only Ping decides the status code, with one exception. The switch link and
// the schema version are reported beside it, one "name: value" line each, so
// an installer or an operator can read why a deployment is unhealthy without
// the probe that restarts containers acting on it: an app whose switch is down
// still serves its API, and restarting it would not bring the switch back.
//
// The exception is SwitchUUID, the one switch fact that fails readiness. A
// switch that mints a UUID of any version but 7 is a configuration fault, not
// an outage: every inbound DID call takes its call id from the switch, the
// database refuses a call id that is not v7, and so every inbound CDR would be
// lost while the app looked healthy. Readiness is the place that stops a
// rollout onto such a switch. An unknown result (not checked yet, link lost,
// the command failed) never fails readiness, for the reason a down switch
// does not.
type Readiness struct {
	Ping       func(context.Context) error
	IsSwitchUp func() bool
	Migrations func(context.Context) (store.MigrationState, error)
	// SwitchUUID is what the app last learned of the UUIDs the switch mints.
	// Nil reports unknown.
	SwitchUUID func() SwitchUUIDStatus
	// BotRTPRange is what the app last learned of the bot's RTP range against
	// the switch's. Nil reports unknown. An overlap fails readiness for the
	// reason a wrong UUID version does: it is a configuration fault that
	// loses calls at random while the app looks healthy.
	BotRTPRange func() BotRTPRangeStatus
}

// BotRTPRangeState is how the bot's RTP range stands against the switch's.
type BotRTPRangeState string

const (
	// BotRTPRangeUnknown: not read yet, read failed, link lost or the switch's
	// range is invalid. Never fails readiness.
	BotRTPRangeUnknown BotRTPRangeState = ""
	// BotRTPRangeOff: the AI leg is off, so the bot binds no port.
	BotRTPRangeOff BotRTPRangeState = "OFF"
	// BotRTPRangeOK: the two ranges share no port.
	BotRTPRangeOK BotRTPRangeState = "OK"
	// BotRTPRangeOverlaps: the two ranges share a port; fails readiness.
	BotRTPRangeOverlaps BotRTPRangeState = "OVERLAPS_SWITCH"
)

// BotRTPRangeStatus is the result of comparing the bot's RTP range with the
// switch's.
type BotRTPRangeStatus struct {
	State                  BotRTPRangeState
	BotLow, BotHigh        int
	SwitchStart, SwitchEnd int
}

// IsViolation reports ranges known to overlap.
func (s BotRTPRangeStatus) IsViolation() bool { return s.State == BotRTPRangeOverlaps }

// line is the status's /readyz value.
func (s BotRTPRangeStatus) line() string {
	switch s.State {
	case BotRTPRangeOff:
		return "off"
	case BotRTPRangeOK:
		return fmt.Sprintf("ok bot=%d-%d switch=%d-%d", s.BotLow, s.BotHigh, s.SwitchStart, s.SwitchEnd)
	case BotRTPRangeOverlaps:
		return fmt.Sprintf("OVERLAPS_SWITCH bot=%d-%d switch=%d-%d",
			s.BotLow, s.BotHigh, s.SwitchStart, s.SwitchEnd)
	}
	return "unknown"
}

// SwitchUUIDStatus is the result of asking the switch to mint a UUID.
type SwitchUUIDStatus struct {
	// Checked is false while the result is unknown.
	Checked bool
	// Version is the UUID version the switch minted; meaningful when Checked.
	Version int
}

// IsViolation reports a switch known to mint something other than v7.
func (s SwitchUUIDStatus) IsViolation() bool { return s.Checked && s.Version != 7 }

// line is the status's /readyz value.
func (s SwitchUUIDStatus) line() string {
	switch {
	case !s.Checked:
		return "unknown"
	case s.Version == 7:
		return "v7"
	}
	return fmt.Sprintf("NOT_V7 version=%d (set uuid-version=7 in switch.conf.xml; needs FreeSWITCH 1.11 or later)", s.Version)
}

// readyzTimeout bounds one readiness report, so a wedged database answers the
// probe with 503 instead of holding it open.
const readyzTimeout = 3 * time.Second

// MetricsHandler builds the unauthenticated ops listener: metrics, liveness
// and readiness. It is served on a separate address.
//
// The /readyz body is plain text with stable lines, which `aicc doctor` reads:
//
//	ready                  (or the database error)
//	database: ok           (or the database error)
//	switch: up|down
//	migrations: <db>/<latest>  (or "unknown")
//	switch-uuid: v7|unknown|NOT_V7 version=<n> (...)  (NOT_V7 answers 503)
//	bot-rtp-range: off|unknown|ok bot=<low>-<high> switch=<start>-<end>|OVERLAPS_SWITCH bot=... switch=...  (OVERLAPS_SWITCH answers 503)
func MetricsHandler(metrics http.Handler, ready Readiness) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyzTimeout)
		defer cancel()

		status, head, database := http.StatusOK, "ready", "ok"
		if err := ready.Ping(ctx); err != nil {
			status, head = http.StatusServiceUnavailable, oneLine(err)
			database = head
		}
		sw := "down"
		if ready.IsSwitchUp() {
			sw = "up"
		}
		migrations := "unknown"
		if status == http.StatusOK {
			if m, err := ready.Migrations(ctx); err == nil {
				migrations = fmt.Sprintf("%d/%d", m.DBVersion, m.LatestVersion)
			}
		}

		var swUUID SwitchUUIDStatus
		if ready.SwitchUUID != nil {
			swUUID = ready.SwitchUUID()
		}
		if swUUID.IsViolation() && status == http.StatusOK {
			status = http.StatusServiceUnavailable
			head = "the switch mints UUID version " + strconv.Itoa(swUUID.Version) + ", not 7"
		}

		var botRTP BotRTPRangeStatus
		if ready.BotRTPRange != nil {
			botRTP = ready.BotRTPRange()
		}
		if botRTP.IsViolation() && status == http.StatusOK {
			status = http.StatusServiceUnavailable
			head = "the bot's RTP port range overlaps the switch's"
		}

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "%s\ndatabase: %s\nswitch: %s\nmigrations: %s\nswitch-uuid: %s\nbot-rtp-range: %s\n",
			head, database, sw, migrations, swUUID.line(), botRTP.line())
	})
	return mux
}

// oneLine keeps an error on the line it is reported on, so it cannot forge
// one of the lines after it.
func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}
