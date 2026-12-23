// SPDX-License-Identifier: Apache-2.0

// Command aicc is the AI Native Call Center server: one executable serving the
// REST API, the event stream and the embedded single-page application.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/aicall"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/dialer"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/httpapi"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
	"github.com/rasonyang/ai-native-callcenter/internal/recording"
	"github.com/rasonyang/ai-native-callcenter/internal/seed"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
	"github.com/rasonyang/ai-native-callcenter/internal/streamin"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/transcribe"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
	"github.com/rasonyang/ai-native-callcenter/internal/webhook"
	"github.com/rasonyang/ai-native-callcenter/web"
)

func main() {
	// Subcommands come before the server so an operator can bootstrap the
	// first administrator against an empty database.
	if len(os.Args) > 1 {
		var handler func([]string) error
		switch os.Args[1] {
		case "useradd":
			handler = runUserAdd
		case "apikey":
			handler = runAPIKey
		case "passwd":
			handler = runPasswd
		case "flowadd":
			handler = runFlowAdd
		case "flowsim":
			handler = runFlowSim
		case "transcribe-recordings":
			handler = runTranscribeRecordings
		case "doctor":
			handler = runDoctor
		case "skill":
			handler = runSkill
		case "version", "-version", "--version":
			handler = runVersion
		}
		if handler != nil {
			if err := handler(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		}
	}

	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := checkRecordingBackend(cfg); err != nil {
		return err
	}

	// Which provider answers is resolved here rather than beside the AI leg it
	// belongs to, because it decides what a flow must carry before this
	// deployment will publish one — and the seed below publishes six. An
	// unknown name is a startup failure either way, not a surprise on the
	// first call.
	profile, err := voiceProfile(cfg)
	if err != nil {
		return fmt.Errorf("AICC_PROVIDER: %w", err)
	}

	providers, err := obs.Setup(ctx, cfg.ServiceName, cfg.LogLevel,
		cfg.OTLPEndpoint, cfg.LogDir, cfg.IsDev())
	if err != nil {
		return fmt.Errorf("setup observability: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := providers.Shutdown(shutdownCtx); err != nil {
			slog.Error("shutdown observability", "error", err)
		}
	}()

	slog.Info("starting", "service", cfg.ServiceName, "env", cfg.Env, "httpAddr", cfg.HTTPAddr,
		"instanceId", cfg.InstanceID)
	warnRemovedSettings(os.LookupEnv)

	st, err := retryOpen(ctx, storeWaitBudget, func(ctx context.Context) (*store.Store, error) {
		return store.Open(ctx, cfg.DatabaseURL, cfg.DatabaseMaxConns)
	}, time.Now, sleepCtx)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	lock, err := st.AcquireInstanceLock(ctx, cfg.InstanceID)
	if err != nil {
		return fmt.Errorf("acquire instance lock: %w", err)
	}
	defer lock.Release(context.Background())

	st.FlowPublishRules = flowPublishRules(cfg, profile)
	st.FlowDraftChecks = flowDraftChecks(cfg)
	// The ledger writes an outbound call's callee in canonical form (the daily
	// dial cap counts ad-hoc calls by it), including the seed's.
	st.DefaultCountryCode = cfg.DefaultCountryCode
	// The owner this process writes on a campaign it starts or resumes, and
	// whose campaigns it reads. Set before any store is built from st.
	st.InstanceID = cfg.InstanceID

	// The startup lock covers the schema check, migrations and the seed:
	// another process starting at the same moment waits for this run and then
	// finds the work done. repairPhonelessAgents stays outside it, after the
	// seed; extension allocation has a lock of its own.
	err = st.Migrate(ctx,
		func(ctx context.Context) error { return checkSchema(ctx, st) },
		func(ctx context.Context) error {
			switch cfg.Seed {
			case "demo":
				if err := seed.Demo(ctx, st, slog.Default(), cfg.SeedPassword); err != nil {
					return fmt.Errorf("seed demo data: %w", err)
				}
			case "fresh":
				if err := seed.Fresh(ctx, st, slog.Default()); err != nil {
					return fmt.Errorf("reset demo data: %w", err)
				}
			}
			return nil
		})
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	slog.Info("database ready")

	// Agents from before a phone came with every account cannot sign in until
	// they have one (#268). After the seed, so a seeded account is repaired on
	// the start that seeded it rather than the next one.
	var repairedAgents []store.Account
	if low, high, err := cfg.ExtensionPool(); err == nil {
		repairedAgents = repairPhonelessAgents(ctx, st.Accounts(), low, high, slog.Default())
	}

	authSvc := auth.NewService(st.Queries, cfg.SessionTTL)
	hub := events.NewHub(events.NewSequence(seqReserver{st}, "events"))
	// A callback learns how its last attempt went when that call's CDR lands;
	// every screen that can act on one is told the same moment.
	st.OnCallbackSettled = settledCallback(ctx, hub)
	// A campaign contact's retry stays inside the outer calling hours. The
	// dialer (a later slice) sets st.OnAttemptFinished to wake itself.
	st.OutboundHours = cfg.OutboundHours
	st.CampaignFrequencyWindow = cfg.CampaignFrequencyWindow
	// A text model judges the lead of a campaign call the bot handled alone
	// once it ends (design 10 section 11.1). The store marks a judgement owed
	// only when the judge can make one, and only for the leads
	// AICC_LEAD_JUDGE_INTENTS lists; set before any store is built from st.
	// With no text model the judge still settles, at their deadline, the
	// judgements an earlier run left owed.
	leadJudges := leadJudge(cfg, st.LeadJudgements(), os.Getenv, slog.Default())
	st.LeadJudgeIntents = leadJudges.JudgedIntents()
	st.LeadJudgeMinDuration = leadJudges.MinDuration()
	leadJudges.Start()
	defer leadJudges.Stop()
	// The dialer is built further down, after the services it depends on; what
	// the store tells it is forwarded once it exists. Events before then are
	// not lost: the dialer reads the database when it starts.
	var campaignDialer atomic.Pointer[dialer.Dialer]
	// The reporter turns the dialer's "this campaign may have moved" into
	// CAMPAIGN_UPDATED events; it reads campaigns through the service, which
	// is built after the dialer it wraps.
	var campaignService atomic.Pointer[campaign.Service]
	campaignReporter := campaign.NewReporter(func(ctx context.Context, id uuid.UUID) (campaign.Campaign, error) {
		svc := campaignService.Load()
		if svc == nil {
			return campaign.Campaign{}, errors.New("campaign service not ready")
		}
		return svc.Load(ctx, id)
	}, announceCampaign(ctx, hub), nil, slog.Default())
	defer campaignReporter.Close()
	st.OnAttemptFinished = func(f campaign.Finished) {
		if d := campaignDialer.Load(); d != nil {
			d.AttemptFinished(f)
		}
		leadJudges.AttemptFinished(f)
	}
	st.OnDNCAdded = func() {
		if d := campaignDialer.Load(); d != nil {
			d.DNCAdded()
		}
	}
	st.OnTestNumberAdded = func() {
		if d := campaignDialer.Load(); d != nil {
			d.TestNumberAdded()
		}
	}
	hub.OnDropped = func(sub events.Subscriber) {
		slog.Warn("sse subscriber dropped", "userId", sub.UserID)
	}
	// One transcript actor per call owns the order of what was said, whichever
	// phase said it, so the bot and the human path cannot allocate a colliding
	// seq for one conversation.
	transcripts := transcript.NewRegistry(st.Ledger(), hub, slog.Default())

	// Telephony: one link to the switch, a command adapter over it, the live
	// call registry, and the agent presence service.
	link := esl.NewLink(cfg.ESLAddr, cfg.ESLPassword, telephony.Subscriptions)
	// CRIT and worse: the switch raises no event when it runs out of RTP ports,
	// only a CRIT log line (telephony.KindSwitchRTPPortsExhausted).
	link.SubscribeLogs("2")
	adapter := telephony.NewAdapter(link, cfg.SwitchDomain)
	registry := telephony.NewRegistry(hub)
	defer registry.Shutdown()

	agentSvc := agents.NewService(st.Agents(), adapter, hub)
	agentSvc.InstanceID = cfg.InstanceID
	// The agent's phone credential. It needs the directory to know which
	// extension is theirs and the switch to end a registration the previous
	// session was holding, so it is built beside both.
	sipSessions := sipsession.New(st.SIPSessions(), agentSvc, adapter, sipsession.Config{
		SIPDomain: cfg.SIPDomain,
		WSSURL:    cfg.SIPWSSURL,
		Profile:   cfg.SIPProfile,
	}, slog.Default(), time.Now)
	if err := agentSvc.Restore(ctx); err != nil {
		return fmt.Errorf("restore agent presence: %w", err)
	}

	coordinator := telephony.NewCoordinator(registry, adapter, agentSvc, hub)
	coordinator.InstanceID = cfg.InstanceID
	catalogSvc := catalog.NewService(st.Catalog(), adapter, st.Catalog())

	// Live transcription of the human phase. The tap goes on the agent's own
	// leg at the bridge, so it exists for exactly as long as the human part of
	// the conversation does.
	// tap stays nil when transcription is disabled, which is the one
	// conditional connection the composition has.
	var tap telephony.Tapper
	if cfg.IsTranscriptionEnabled {
		profile, err := transcribe.ProfileFor(cfg.TranscribeProviderName(), transcribe.Override{
			Endpoint: cfg.TranscribeEndpoint,
			Model:    cfg.TranscribeModel,
		})
		if err != nil {
			return fmt.Errorf("transcription: %w", err)
		}
		apiKey := os.Getenv(profile.APIKeyEnv)
		if apiKey == "" {
			return fmt.Errorf("transcription: %s is required for the %s recogniser",
				profile.APIKeyEnv, profile.Name)
		}

		ingest, err := streamin.New(streamin.Config{
			Addr:    cfg.StreamAddr,
			Secret:  []byte(cfg.StreamSecret),
			Profile: profile,
			NewSession: func() (transcribe.Session, error) {
				return transcribe.New(profile, apiKey, slog.Default())
			},
			Transcripts: transcripts,
			Logger:      slog.Default(),
		})
		if err != nil {
			return fmt.Errorf("transcription ingest: %w", err)
		}
		if err := ingest.Start(); err != nil {
			return err
		}
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = ingest.Stop(shutdownCtx)
		}()

		// The rate is the recogniser's, and the switch resamples to it. That
		// is why no resampler exists in this process.
		tap = streamin.NewTap(ingest, adapter,
			streamin.NormalizePublicURL(cfg.StreamPublicURL),
			profile.SampleRate, 60*time.Second, slog.Default())
		slog.Info("live transcription enabled",
			"provider", profile.Name, "model", profile.Model, "rateHz", profile.SampleRate)
	}

	// Recording storage: nil when no directory is configured, which disables
	// ingestion without disabling anything else.
	recordings, err := newRecordingStorage(cfg)
	if err != nil {
		return err
	}
	// An S3 spool — and the FS backend's store when retention asks for
	// removals — is cleared by the switch that wrote it, on the
	// application's request; the switch's directories are not the
	// application's to unlink in.
	var spoolProbe *spoolCheck
	if recordings != nil && recording.AttachSpoolReleaser(recordings, adapter) {
		if recordings.Backend() == "S3" || cfg.RecordingRetentionDays > 0 {
			spoolProbe = newSpoolCheck(adapter, cfg.RecordingDir, slog.Default())
		}
	}
	if recordings != nil {
		if s3, ok := recordings.(interface{ EnsureBucket(context.Context) error }); ok {
			if err := s3.EnsureBucket(ctx); err != nil {
				return fmt.Errorf("recording storage: %w", err)
			}
		}
		// The bucket existing proves nothing about the upload: a store can
		// answer every bucket call and still refuse the PUT. Calls work
		// without recordings, so a failure is loud, not fatal.
		selfChecked := true
		if probe, ok := recordings.(interface{ SelfCheck(context.Context) error }); ok {
			checkCtx, cancelCheck := context.WithTimeout(ctx, 30*time.Second)
			if err := probe.SelfCheck(checkCtx); err != nil {
				selfChecked = false
				slog.Error("recording storage self-check failed: recordings will not be stored",
					"error", err, "endpoint", cfg.S3Endpoint, "bucket", recordings.Bucket())
			}
			cancelCheck()
		}
		if selfChecked {
			slog.Info("recording storage ready", "backend", recordings.Backend(),
				"dir", cfg.RecordingDir, "endpoint", cfg.S3Endpoint)
		}
	}

	var recordingStorage telephony.RecordingStorage
	if recordings != nil {
		recordingStorage = recordings
	}

	// Post-call transcription: nil unless enabled, and every use of it is
	// nil-safe or guarded, so a deployment that never turns it on runs
	// exactly the code it ran before.
	postCall, err := newPostCall(cfg, st.Ledger(), recordings)
	if err != nil {
		return err
	}
	if err := postCall.Start(ctx); err != nil {
		return err
	}
	defer postCall.Stop()
	var postCallAPI httpapi.PostCallTranscriber
	if postCall != nil {
		postCallAPI = postCall
	}
	// The assembler finds a number's flow through the same directory, when it
	// implements telephony.FlowDirectory: a never-started bot's row takes the
	// DID's flow from it (#334). Asserted, so that a renamed method fails the
	// build rather than quietly emptying those rows' flowId.
	var _ telephony.FlowDirectory = catalogSvc
	cdrAssembler := telephony.NewCDRAssembler(st.Ledger(), catalogSvc, recordingStorage, slog.Default())
	if postCall != nil {
		cdrAssembler.SetRecordingOffer(postCall)
	}
	cdrAssembler.SetRecordingMetrics(recordingMetrics{})
	cdrAssembler.SetLiveCheck(registry.IsLive)
	// The bot's capacity, one number for the UAS and for the outbound
	// originator, which reserves a slot on answer.
	botSlots, err := voice.NewBotSlots(voice.BotSlotsConfig{
		Cap: cfg.BotMaxCalls, InboundReserve: cfg.BotInboundReserve,
	})
	if err != nil {
		return err
	}
	// The provider's quota as this process spends it: session starts and
	// tokens, each over its limit's period, and its latest quota refusal.
	// Every bot session feeds it, inbound and outbound; campaign admission
	// reads it (#604), and a campaign call's session start waits on it for
	// room in the session window (#644).
	quotaMeter := ratemeter.New(time.Now, ratemeter.Config{
		SessionPeriod: profile.SessionPeriod, SessionLimit: profile.SessionLimit,
		TokenPeriod: profile.TokenPeriod,
	})

	// Outbound: click-to-dial and the AI outbound leg share one originator.
	outboundSvc := outbound.New(outbound.Config{
		Slots:          botSlots,
		OverflowHold:   cfg.OverflowHold,
		EndpointFormat: cfg.OutboundEndpoint,
		SIPHeaders:     cfg.OutboundSIPHeaders,
		CallerID:       cfg.OutboundCallerID,
		RingTimeout:    cfg.OutboundRingTimeout,

		DefaultCountryCode: cfg.DefaultCountryCode,

		BotMaxCallDuration:   cfg.BotMaxCallDuration,
		AgentMaxCallDuration: cfg.AgentMaxCallDuration,
	}, adapter, catalogSvc, catalogSvc,
		st.Ledger().HasCDR,
		func(callID uuid.UUID) bool {
			_, err := registry.Snapshot(callID)
			return err == nil
		}, slog.Default()).WithDNC(st.DNC()).WithFlows(st.Flows())

	outboundSvc.SetCallStart(func(callID uuid.UUID) (time.Time, bool) {
		createdAt, _, _, ok := registry.CallTimeline(callID)
		return createdAt, ok
	})

	// Nothing is dialled until the switch has been read for the calls that
	// outlived a restart (internal/outbound/adopt.go).
	outboundSvc.HoldUntilReconciled()

	// The campaign dialer: one actor owning admission and campaign
	// transitions. It needs the bot to talk to anyone who answers, so a
	// deployment with the AI path off runs no dialer and its campaigns, if
	// any are started, dial nothing.
	var campaignController campaign.Controller
	var campaignProgress campaign.ProgressSource
	var campaignObserver campaign.Observer
	if cfg.IsBotEnabled {
		dlr := dialer.New(dialer.Config{
			MaxRinging:                 cfg.OutboundMaxRinging,
			Frequency:                  cfg.CampaignFrequencyWindow,
			MaxDialsPerNumberPerDay:    cfg.OutboundMaxDialsPerNumberPerDay,
			OutboundHours:              cfg.OutboundHours,
			DialForm:                   cfg.OutboundDialForm,
			DefaultCountryCode:         cfg.DefaultCountryCode,
			MaxCallDuration:            cfg.BotMaxCallDuration + telephony.MaxCallDurationGrace,
			TrunkBreakerCount:          cfg.TrunkBreakerCount,
			CarrierRefusalBreakerCount: cfg.CarrierRefusalBreakerCount,
			ProviderBreakerCount:       cfg.ProviderBreakerCount,
			InboundReserve:             cfg.CampaignInboundReserve(),
			OverflowTightenRate:        cfg.OverflowTightenRate,
			OverflowStopRate:           cfg.OverflowStopRate,
			// The provider's quota, each limit over its period, as the
			// profile and the deployment's settings resolved it (#604, #644).
			ProviderSessionLimit:  profile.SessionLimit,
			ProviderSessionPeriod: profile.SessionPeriod,
			ProviderTokenLimit:    profile.TokenLimit,
			ProviderTokenPeriod:   profile.TokenPeriod,
		}, dialer.Deps{
			Store:  st.Dialer(),
			Placer: outboundSvc,
			Slots:  botSlots,
			Lines:  outboundSvc,
			// Every bot session's starts, tokens and quota refusals, inbound
			// ones included.
			ProviderRate: quotaMeter,
			// A placement the switch has not confirmed counts as live: the
			// customer may be ringing, and the backstop waits for what the
			// switch does rather than settling the attempt as UNKNOWN (#221).
			IsLive: func(callID uuid.UUID) bool {
				if _, err := registry.Snapshot(callID); err == nil {
					return true
				}
				return outboundSvc.IsPlacing(callID)
			},
			Reconciled: outboundSvc.Reconciled(),
			Log:        slog.Default(),
			OnChange:   campaignReporter.Touch,
		})
		outboundSvc.SetAnswerObserver(dlr.Answered)
		outboundSvc.SetLinesFreedObserver(dlr.Wake)
		botSlots.SetOnFree(dlr.SlotFreed)
		campaignDialer.Store(dlr)
		campaignController, campaignProgress, campaignObserver = dlr, dlr, dlr
		go dlr.Run(ctx)
	} else {
		slog.Warn("the AI path is off (AICC_BOT_ENABLED): campaigns are not dialled")
	}

	// The bot's sessions, for the reconcile that runs on every connect. Set
	// once the orchestrator exists; until then no conversation can be running,
	// which is also the truth of a cold start.
	var botSessions atomic.Pointer[aicall.Orchestrator]
	hasBotSession := func(callID uuid.UUID) bool {
		o := botSessions.Load()
		return o != nil && o.HasSession(callID)
	}

	switchUUID := newSwitchUUIDCheck(adapter.UUIDVersion, slog.Default())
	botRTPRange := newBotRTPRangeCheck(adapter.SwitchRTPRange, cfg.BotRTPPortLow, cfg.BotRTPPortHigh, cfg.IsBotEnabled, slog.Default())

	// Every connection between the parts, in one place that a test can drive
	// with fakes. Nothing above this line joins two services together.
	composition{
		Registry:    registry,
		Coordinator: coordinator,
		Agents:      agentSvc,
		Catalog:     catalogSvc,
		Link:        link,
		CDR:         cdrAssembler,
		Queues:      queueCatalog{catalogSvc},
		WrapUps:     st.Ledger(),
		Drafter:     wrapUpDrafter(cfg, st.Ledger(), hub, os.Getenv, slog.Default()),
		Transcripts: transcripts,
		Audiences:   transcripts,
		Taps:        tap,
		Lines:       outboundSvc,
		Registrations: func() ([]telephony.Registration, error) {
			return adapter.Registrations(cfg.SIPProfile)
		},
		Events:      hub,
		Log:         slog.Default(),
		SwitchUUID:  switchUUID,
		BotRTPRange: botRTPRange,
		Spool:       spoolProbe,
		CallCaps: newSwitchCallCaps(adapter.SetMaxCallDurations,
			cfg.BotMaxCallDuration, cfg.AgentMaxCallDuration, slog.Default()),
		InstanceID: newSwitchInstanceIDCheck(adapter.SwitchInstanceID, cfg.InstanceID, slog.Default()),
		Reconcile: reconcileLive(coordinator, outboundSvc, hasBotSession,
			link.IsUp, slog.Default(), reconcileBackoffMin, agentSvc.ClearEndedCalls),
	}.connect()

	// Business data a request attached to a call reaches the call itself here,
	// and the bot's own session below. It deliberately never goes through the
	// switch, so these two readers are the only ways it travels.
	coordinator.AttachCallData(outboundSvc.Data())
	outboundSvc.SetBotAbandoner(coordinator.AbandonBot)
	// An originate that never makes a channel is recorded through the same
	// single CDR write path as every other call.
	outboundSvc.SetFailureLedger(st.Ledger())

	// After connect(), so the reconnect pass has run before these are added.
	link.OnConnect(mirrorOnFirstConnect(repairedAgents, agentSvc.MirrorAgent))

	// The filesystem retention sweep asks the switch to remove expired files
	// when the application may not. Close this only after every connect hook
	// (including the spool probe and reconciliation) has run, so the startup
	// pass adds no switch commands to a connection that is still settling.
	var firstConnect atomic.Bool
	switchConnected := make(chan struct{})
	link.OnConnect(func(context.Context) {
		if firstConnect.CompareAndSwap(false, true) {
			close(switchConnected)
		}
	})

	go link.Run(ctx)
	go dispatchSwitchEvents(ctx, link, coordinator, agentSvc, outboundSvc)
	coordinator.KeepQueueCalls(ctx)

	// The AI voice leg: a SIP server the switch bridges bot calls to, and the
	// orchestration that runs a conversation on each.
	if cfg.IsBotEnabled {
		slog.Info("voice provider selected",
			"provider", profile.Name, "model", profile.Model, "endpoint", profile.Endpoint,
			// Whether the caller's own words will be in the bot phase's
			// transcript at all, said at startup rather than discovered from
			// an empty column afterwards. Empty on a vendor that transcribes
			// unasked is not the same as off.
			"transcribesCaller", profile.TranscribeModel,
			// What campaign admission paces itself by, and where each number
			// came from (#604).
			"quota", providerQuotaSummary(cfg, profile))
		obs.SetProviderQuota(profile.Name, perMinute(profile.SessionLimit, profile.SessionPeriod),
			perMinute(profile.TokenLimit, profile.TokenPeriod))
		reportMissingProviderKey(slog.Default(), profile, os.Getenv)

		backend, err := toolBackend(cfg)
		if err != nil {
			return err
		}
		orchestrator, err := aicall.NewOrchestrator(botConfig(
			botUAS(cfg, botSlots),
			catalogSvc,
			st.Flows(),
			botSwitch{Adapter: adapter, coordinator: coordinator},
			st.Ledger(),
			transcripts,
			backend,
			profile,
			announceCallback(ctx, hub),
			announceBotSession(ctx, hub, registry.Involved, coordinator.AnnounceAudience),
			outboundSvc.Data(),
			registry,
			st.Attempts(),
			cfg.IsBotGreetingGated,
			cfg.BotGreetingMediaWait,
			cfg.BotNoInputTimeout,
			cfg.BotMaxCallDuration,
			cfg.BotSilenceLimit,
			cfg.BotEchoDumpDir,
			cfg.IsBotEchoSuppressionEnabled,
			cfg.DefaultCountryCode,
			cfg.OutboundDialForm,
			quotaMeter,
			func(callID uuid.UUID) {
				if d := campaignDialer.Load(); d != nil {
					d.SessionCounted(callID)
				}
			},
			cfg.Location(),
		))
		if err != nil {
			return fmt.Errorf("build ai voice leg: %w", err)
		}
		if err := orchestrator.Start(); err != nil {
			return fmt.Errorf("start ai voice leg: %w", err)
		}
		defer orchestrator.Stop()
		botSessions.Store(orchestrator)
		slog.Info("ai voice leg listening",
			"sipPort", cfg.BotSIPPort, "maxCalls", cfg.BotMaxCalls)
	}

	campaignSvc := campaign.NewService(st.Campaigns(), campaignController, campaign.Env{
		OutboundHours:      cfg.OutboundHours,
		AnswerWindow:       config.OutboundAnswerWindow,
		DefaultCountryCode: cfg.DefaultCountryCode,
	}).WithDialer(campaignProgress, campaignObserver).WithCreatedHook(campaignReporter.Touch).WithPlacer(outboundSvc)
	campaignService.Store(campaignSvc)

	var spa http.Handler
	if dist, err := web.Dist(); err == nil {
		spa = httpapi.SPAHandler(dist)
		slog.Info("serving embedded spa")
	} else {
		slog.Warn("no embedded spa; run the vite dev server", "error", err)
	}

	apiServer := httpapi.New(cfg, apiDeps(
		authSvc,
		hub,
		agentSvc,
		agentDirectory{st},
		coordinator,
		transcripts,
		catalogSvc,
		st.Contacts(),
		st.DNC(),
		st.TestNumbers(),
		campaignSvc,
		st.Ledger(),
		st.Flows(),
		st.Accounts(),
		adapter,
		recordings,
		st.Ledger(),
		outboundSvc,
		st.Webhooks(),
		httpapi.APIKeys{APIKeyStore: st.APIKeys()},
		sipSessions,
		postCallAPI,
		spa,
	))
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: the event stream is long-lived.
		IdleTimeout: 120 * time.Second,
	}
	srv.RegisterOnShutdown(apiServer.ShutdownStreams)
	readiness := httpapi.Readiness{
		Ping:        st.Pool.Ping,
		IsSwitchUp:  link.IsUp,
		Migrations:  st.MigrationStatus,
		SwitchUUID:  switchUUID.Status,
		BotRTPRange: botRTPRange.Status,
	}
	metricsSrv := &http.Server{
		Addr:              cfg.MetricsAddr,
		Handler:           httpapi.MetricsHandler(providers.MetricsHandler, readiness),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go serve(metricsSrv, "metrics")
	go serve(srv, "http")

	go purgeSessions(ctx, authSvc, sipSessions)

	// CDR delivery to whoever subscribed. The enqueue rides in the ledger's
	// own transaction, so this only drains what is already durable — every
	// slow thing (a timeout, a backoff, somebody else's outage) lives here and
	// nowhere near the call path.
	webhookWorker := webhook.New(st.Webhooks(), webhookMetrics{}, slog.Default())
	go webhookWorker.Run(ctx)
	go webhook.NewSweeper(st.Webhooks(),
		cfg.WebhookDeliveredRetentionDays, cfg.WebhookFailedRetentionDays,
		slog.Default()).Run(ctx)

	// Recording retention. Off unless AICC_RECORDING_RETENTION_DAYS says
	// otherwise, so upgrading into this feature deletes nothing until somebody
	// chooses a number.
	if recordings != nil {
		// Recordings whose booking failed at hangup are retried from the spool.
		go cdrAssembler.RunSpoolSweep(ctx)
		sweeper := recording.NewSweeper(st.Ledger(), recordings,
			cfg.RecordingRetentionDays, slog.Default())
		// An expired FS file under the switch's 0750 directories is removed
		// by the switch when the application asks; wait for the first connect
		// so the startup sweep does not fail with the link still down.
		if recordings.Backend() == "FS" && sweeper.IsEnabled() {
			slog.Info("recording retention waiting for the switch link",
				"days", cfg.RecordingRetentionDays)
			go func() {
				select {
				case <-switchConnected:
					sweeper.Run(ctx)
				case <-ctx.Done():
				}
			}()
		} else {
			go sweeper.Run(ctx)
		}
	}

	<-ctx.Done()
	slog.Info("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown http", "error", err)
	}
	if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown metrics", "error", err)
	}
	return nil
}

// checkRecordingBackend refuses the server when this process has an instance
// id and the file-system recording backend is configured: recordings are local
// to one host, so another instance could not serve or transcribe them. The
// commands are not refused.
func checkRecordingBackend(cfg config.Config) error {
	if cfg.InstanceID != "" && (cfg.RecordingBackend == "" || cfg.RecordingBackend == "FS") {
		return fmt.Errorf("AICC_INSTANCE_ID is set with AICC_RECORDING_BACKEND=FS: the file-system " +
			"recording backend is local to one host; set AICC_RECORDING_BACKEND=S3")
	}
	return nil
}

// checkSchema refuses a database migrated by a newer binary before goose runs,
// and logs when this process is the one that will apply migrations.
func checkSchema(ctx context.Context, st *store.Store) error {
	state, err := st.MigrationStatus(ctx)
	if err != nil {
		return fmt.Errorf("migration status: %w", err)
	}
	if state.DBVersion > state.LatestVersion {
		return fmt.Errorf("database schema version %d is newer than this binary's latest %d: "+
			"upgrade aicc or restore the database", state.DBVersion, state.LatestVersion)
	}
	if state.HasPending {
		slog.Info("applying database migrations", "fromVersion", state.DBVersion, "latestVersion", state.LatestVersion)
	}
	return nil
}

func serve(srv *http.Server, name string) {
	slog.Info("listening", "listener", name, "addr", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("listener failed", "listener", name, "error", err)
	}
}

// purgeSessions removes expired sessions hourly — the browser's and the
// phone's, which expire together because one is minted for the other.
//
// Housekeeping in both cases. An expired web session is already refused by the
// query that reads it, and an expired SIP session is already invisible to
// luacc.directory, so nothing here is what enforces an expiry.
func purgeSessions(ctx context.Context, svc *auth.Service, phones *sipsession.Service) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := svc.PurgeExpiredSessions(ctx)
			if err != nil {
				slog.Error("purge sessions", "error", err)
				continue
			}
			if n > 0 {
				slog.Info("purged expired sessions", "count", n)
			}
			if phones == nil {
				continue
			}
			phoned, err := phones.PurgeExpired(ctx)
			if err != nil {
				slog.Error("purge sip sessions", "error", err)
				continue
			}
			if phoned > 0 {
				slog.Info("purged expired sip sessions", "count", phoned)
			}
		}
	}
}

// dispatchSwitchEvents is the single consumer of the switch event stream. It
// normalizes each event once and hands it to whoever owns that fact: the call
// registry for channel lifecycle, the agent service for device reachability.
func dispatchSwitchEvents(ctx context.Context, link *esl.Link, coordinator *telephony.Coordinator, agentSvc *agents.Service, outboundSvc *outbound.Service) {
	for {
		select {
		case <-ctx.Done():
			return
		case raw, open := <-link.Events():
			if !open {
				return
			}
			ev, ok := telephony.Normalize(raw)
			if !ok {
				continue
			}

			switch ev.Kind {
			case telephony.KindDeviceRegistered:
				agentSvc.ObserveDevice(ctx, ev.Extension, agents.SignalRegistered)
			case telephony.KindDeviceUnregistered:
				agentSvc.ObserveDevice(ctx, ev.Extension, agents.SignalUnregistered)
			case telephony.KindDeviceState:
				// The other axis. A phone that stops answering keepalives is
				// still registered — that is what separates a live agent from
				// a crashed browser tab, and why it is not the same signal as
				// unregistering.
				signal := agents.SignalReachable
				if !ev.Registered {
					signal = agents.SignalUnreachable
				}
				agentSvc.ObserveDevice(ctx, ev.Extension, signal)
			case telephony.KindSwitchRTPPortsExhausted:
				coordinator.ReportRTPPortsExhausted(ctx, ev)
			case telephony.KindBackgroundJob:
				// A command's result belongs to whoever issued the command:
				// the coordinator for a supervisor's monitoring leg, outbound
				// below for its placements. Each ignores the other's.
				coordinator.HandleJob(ctx, ev)
			default:
				coordinator.Handle(ctx, ev)
			}
			// Outbound follows its originated legs on the same feed.
			outboundSvc.HandleSwitchEvent(ev)
		}
	}
}

// agentDirectory resolves the agent behind a signed-in user.
type agentDirectory struct{ st *store.Store }

func (d agentDirectory) AgentIDForUser(r *http.Request, userID uuid.UUID) (uuid.UUID, error) {
	agent, err := d.st.Queries.GetAgentByUserID(r.Context(), userID)
	if err != nil {
		return uuid.Nil, err
	}
	return agent.ID, nil
}

func (d agentDirectory) UserIDForAgent(r *http.Request, agentID uuid.UUID) (uuid.UUID, error) {
	agent, err := d.st.Queries.GetAgent(r.Context(), agentID)
	if err != nil {
		return uuid.Nil, err
	}
	return agent.UserID, nil
}

func (d agentDirectory) QueuesForAgent(r *http.Request, agentID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := d.st.Queries.ListQueuesForAgent(r.Context(), agentID)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	return ids, nil
}

func (d agentDirectory) AgentsForQueues(r *http.Request, queueIDs []uuid.UUID) ([]uuid.UUID, error) {
	return d.st.Queries.ListAgentIDsForQueues(r.Context(), queueIDs)
}

// queueCatalog turns a configured queue into what the waiting line needs, so
// call control can render a queue without depending on the catalog's types.
type queueCatalog struct{ catalog *catalog.Service }

func (q queueCatalog) QueueByName(ctx context.Context, name string) (telephony.QueueSummary, bool) {
	queue, ok := q.catalog.QueueByName(ctx, name)
	if !ok {
		return telephony.QueueSummary{}, false
	}
	return telephony.QueueSummary{
		ID:              queue.ID,
		Name:            queue.Name,
		DisplayName:     queue.DisplayName,
		SLAThresholdSec: queue.SLAThresholdSec,
	}, true
}

func (q queueCatalog) Queues(ctx context.Context) ([]telephony.QueueSummary, error) {
	queues, err := q.catalog.Queues(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]telephony.QueueSummary, 0, len(queues))
	for _, queue := range queues {
		out = append(out, telephony.QueueSummary{
			ID:              queue.ID,
			Name:            queue.Name,
			DisplayName:     queue.DisplayName,
			SLAThresholdSec: queue.SLAThresholdSec,
		})
	}
	return out, nil
}

// seqReserver adapts the store to the events package's reserver interface.
type seqReserver struct{ st *store.Store }

func (r seqReserver) ReserveSeqBlock(ctx context.Context, name string, size int64) (int64, error) {
	return r.st.Queries.ReserveSeqBlock(ctx, queries.ReserveSeqBlockParams{
		BlockSize: size,
		Name:      name,
	})
}

// webhookMetrics reports settled deliveries to the one place instrument names
// live. A thin adapter rather than an import of obs inside the worker, so the
// worker stays testable without a meter.
type webhookMetrics struct{}

// recordingMetrics reports what the assembler could not book to the one place
// instrument names are kept.
type recordingMetrics struct{}

func (recordingMetrics) IngestFailed(reason string) { obs.RecordingIngestFailed(reason) }
func (recordingMetrics) SpoolUnbooked(n int)        { obs.RecordingSpoolUnbooked(n) }

func (webhookMetrics) DeliverySucceeded(subscriptionID uuid.UUID) {
	obs.WebhookDelivered(subscriptionID.String())
}

func (webhookMetrics) DeliveryFailed(subscriptionID uuid.UUID) {
	obs.WebhookFailed(subscriptionID.String())
}
