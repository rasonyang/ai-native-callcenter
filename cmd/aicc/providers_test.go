// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/wsconn"
)

// forEachRegistered runs check on every registered provider with its row of
// want. A provider with no row fails rather than being skipped, and so does a
// row with no provider.
func forEachRegistered[T any](t *testing.T, want map[string]T, check func(t *testing.T, profile provider.Profile, want T)) {
	t.Helper()
	for name := range want {
		if _, isKnown := voiceProviders.entry(name); !isKnown {
			t.Errorf("%s has a row in this table and is not registered", name)
		}
	}
	for _, entry := range voiceProviders {
		row, isPresent := want[entry.name]
		if !isPresent {
			t.Errorf("%s is registered and has no row in this table", entry.name)
			continue
		}
		t.Run(entry.name, func(t *testing.T) { check(t, entry.profile(), row) })
	}
}

// Every registered name resolves to a profile of that name, however an
// operator spells its case and whatever white space is around it.
func TestEveryRegisteredNameResolvesToItsProfile(t *testing.T) {
	t.Parallel()
	for _, name := range voiceProviders.names() {
		for _, spelled := range []string{name, " " + strings.ToUpper(name[:1]) + name[1:] + " ", strings.ToUpper(name) + "\n"} {
			profile, err := voiceProviders.profile(spelled, provider.Override{})
			if err != nil {
				t.Errorf("%q: %v", spelled, err)
			} else if profile.Name != name {
				t.Errorf("%q resolved to %s, want %s", spelled, profile.Name, name)
			}
		}
	}
}

// The refusal of a name is what an operator reads at startup, so it is held
// whole: the name as it was written, and the accepted ones in this order.
func TestTheRefusalOfAnUnknownProviderListsTheRegisteredNames(t *testing.T) {
	t.Parallel()
	const accepted = " (openai, grok, gateway, qwen, doubao, gemini)"
	for name, want := range map[string]string{
		"nonesuch":   `provider: unknown provider "nonesuch"` + accepted,
		" NoneSuch ": `provider: unknown provider " NoneSuch "` + accepted,
		"":           `provider: unknown provider ""` + accepted,
		"   ":        `provider: unknown provider "   "` + accepted,
	} {
		_, err := voiceProviders.profile(name, provider.Override{})
		if err == nil {
			t.Errorf("%q was accepted", name)
		} else if err.Error() != want {
			t.Errorf("refusal = %s\nwant      %s", err, want)
		}
	}
}

func TestDoctorRefusesAnUnknownProviderWithTheStartupText(t *testing.T) {
	h := newHarness(t)
	h.deps.cfg.Provider = "nonesuch"
	got := h.run()[DoctorCheckProviderKey].Message
	want := `AICC_PROVIDER: provider: unknown provider "nonesuch" (openai, grok, gateway, qwen, doubao, gemini)`
	if got != want {
		t.Errorf("provider_key = %s\nwant           %s", got, want)
	}
}

func TestTheRegistryRefusesAnEntryItCannotRun(t *testing.T) {
	t.Parallel()
	qwen := providerEntry{provider.NameQwen, provider.QwenProfile, realtimeClient}
	for _, tc := range []struct {
		name    string
		entries []providerEntry
		want    string
	}{
		{"no client", []providerEntry{{provider.NameQwen, provider.QwenProfile, nil}},
			`provider "qwen" is registered without a client`},
		{"a name twice", []providerEntry{qwen, qwen}, `provider "qwen" is registered twice`},
		{"another provider's profile", []providerEntry{{provider.NameQwen, provider.GrokProfile, realtimeClient}},
			`provider "qwen" is registered with the profile of "grok"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := newProviderRegistry(tc.entries...); err == nil || err.Error() != tc.want {
				t.Errorf("err = %v, want %s", err, tc.want)
			}
			// The build's own registry is made this way, at startup.
			defer func() {
				if recover() == nil {
					t.Error("the process would have started on this registry")
				}
			}()
			mustProviderRegistry(tc.entries...)
		})
	}
}

// A profile whose name nothing registers gets no client at all, least of all
// the Realtime one.
func TestAProviderWithoutAnEntryGetsNoClient(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "not-a-real-key")
	profile := provider.OpenAIProfile()
	profile.Name = "nonesuch"
	session, err := voiceSessions(nil)(profile, nil)
	want := `provider: no client is registered for "nonesuch"`
	if session != nil || err == nil || err.Error() != want {
		t.Errorf("session = %T, err = %v, want no session and %s", session, err, want)
	}
}

// providerFileMismatches compares a registry with the two files that repeat it
// and cannot be generated from Go. Each line starts with the file and, where
// it is about one provider, its name.
func providerFileMismatches(t *testing.T, registry providerRegistry) []string {
	t.Helper()
	return append(installerMismatches(t, registry), envExampleMismatches(t, registry)...)
}

// installerMismatches asks deploy/install.sh itself, sourced as its own tests
// source it, rather than reading its text.
func installerMismatches(t *testing.T, registry providerRegistry) []string {
	t.Helper()
	const file = "deploy/install.sh"
	script, err := filepath.Abs("../../" + file)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(program string, args ...string) (string, error) {
		cmd := exec.Command("sh", append([]string{"-c", `AICC_INSTALL_LIB=1; . "$1"; shift; ` + program, "sh", script}, args...)...)
		// Nothing exported by whoever runs the tests may answer for the script.
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// The names --provider accepts, as the script's own refusal lists them;
	// "none" is the installer's value, not a provider.
	out, _ := ask(`parse_args --provider "$1"`, "no-such-provider")
	listed := regexp.MustCompile(`--provider must be (.*) or none, got`).FindStringSubmatch(out)
	if listed == nil {
		t.Fatalf("%s: the refusal of --provider lists no names: %s", file, out)
	}
	accepted := strings.Split(listed[1], ", ")

	var mismatches []string
	for _, name := range accepted {
		if _, isKnown := registry.entry(name); !isKnown {
			mismatches = append(mismatches, file+": "+name+": --provider lists it and it is not registered")
		}
	}
	for _, entry := range registry {
		at := file + ": " + entry.name + ": "
		keyEnv := entry.profile().APIKeyEnv
		if !slices.Contains(accepted, entry.name) {
			mismatches = append(mismatches, at+"the refusal of --provider does not list it")
		}
		if out, err := ask(`parse_args --provider "$1"`, entry.name); err != nil {
			mismatches = append(mismatches, at+"--provider refuses it: "+out)
		}
		if got, err := ask(`provider_key_var "$1"`, entry.name); err != nil || got != keyEnv {
			mismatches = append(mismatches, at+"provider_key_var gives "+got+", want "+keyEnv)
		}
		// A rerun over a .env that already names it.
		env := filepath.Join(t.TempDir(), ".env")
		kept := "AICC_PROVIDER=" + entry.name + "\n" + keyEnv + "=not-a-real-key\n" +
			"AICC_PROVIDER_ENDPOINT=ws://gateway.invalid/v1/realtime\n"
		if err := os.WriteFile(env, []byte(kept), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := ask(`can_prompt() { return 1; }; ENV_FILE=$1; PROVIDER_FLAG=''; resolve_provider`, env); err != nil {
			mismatches = append(mismatches, at+"a rerun over a .env naming it fails: "+out)
		}
	}
	return mismatches
}

// envExampleMismatches reads the comments above AICC_PROVIDER in .env.example:
// the key variable of each name, and the accepted values.
func envExampleMismatches(t *testing.T, registry providerRegistry) []string {
	t.Helper()
	const file = ".env.example"
	data, err := os.ReadFile("../../" + file)
	if err != nil {
		t.Fatal(err)
	}
	before, _, hasSetting := strings.Cut(string(data), "\n#AICC_PROVIDER=")
	_, section, hasSection := strings.Cut(before, "# Voice providers")
	if !hasSetting || !hasSection {
		t.Fatalf("%s: no Voice providers section above AICC_PROVIDER", file)
	}
	var words []string
	for line := range strings.Lines(section) {
		if comment, isComment := strings.CutPrefix(line, "#"); isComment {
			words = append(words, strings.Fields(comment)...)
		}
	}
	prose := strings.Join(words, " ")

	keyEnvs := map[string]string{}
	for _, m := range regexp.MustCompile(`\b([A-Z0-9_]+_API_KEY) for ([a-z0-9]+)`).FindAllStringSubmatch(prose, -1) {
		keyEnvs[m[2]] = m[1]
	}
	listed := regexp.MustCompile(`lists the accepted values \(([^)]*)\)`).FindStringSubmatch(prose)
	if listed == nil {
		t.Fatalf("%s: the comment lists no accepted values", file)
	}
	accepted := strings.Split(listed[1], ", ")

	var mismatches []string
	for _, name := range accepted {
		if _, isKnown := registry.entry(name); !isKnown {
			mismatches = append(mismatches, file+": "+name+": listed as accepted and not registered")
		}
	}
	for _, entry := range registry {
		at := file + ": " + entry.name + ": "
		keyEnv := entry.profile().APIKeyEnv
		if !slices.Contains(accepted, entry.name) {
			mismatches = append(mismatches, at+"not among the accepted values")
		}
		if got := keyEnvs[entry.name]; got != keyEnv {
			mismatches = append(mismatches, at+"the credential comment gives "+got+", want "+keyEnv)
		}
		if !strings.Contains(string(data), "\n"+keyEnv+"=\n") {
			mismatches = append(mismatches, at+"no "+keyEnv+"= line")
		}
	}
	return mismatches
}

func TestTheInstallerAndTheEnvExampleKnowEveryRegisteredProvider(t *testing.T) {
	t.Parallel()
	for _, mismatch := range providerFileMismatches(t, voiceProviders) {
		t.Error(mismatch)
	}
}

// The comparison above fails for a provider that was added to the registry and
// nowhere else, and says which file lacks which name.
func TestAProviderOnlyTheRegistryKnowsIsReportedPerFile(t *testing.T) {
	t.Parallel()
	added := providerEntry{"madeup", func() provider.Profile {
		return provider.Profile{Name: "madeup", APIKeyEnv: "MADEUP_API_KEY"}
	}, realtimeClient}
	registry, err := newProviderRegistry(append(slices.Clone(voiceProviders), added)...)
	if err != nil {
		t.Fatal(err)
	}
	mismatches := providerFileMismatches(t, registry)
	for _, file := range []string{"deploy/install.sh", ".env.example"} {
		if !slices.ContainsFunc(mismatches, func(m string) bool { return strings.HasPrefix(m, file+": madeup: ") }) {
			t.Errorf("%s does not know madeup and nothing says so: %q", file, mismatches)
		}
	}
	for _, mismatch := range mismatches {
		if !strings.Contains(mismatch, ": madeup: ") {
			t.Errorf("a mismatch about another provider: %s", mismatch)
		}
	}
}

// Which provider answers is a deployment setting. Nothing about a call — its
// language least of all — may reach into this choice.
func TestProfileIsChosenByNameNotLanguage(t *testing.T) {
	openai, err := voiceProviders.profile(provider.NameOpenAI, provider.Override{})
	if err != nil || openai.Name != provider.NameOpenAI {
		t.Fatalf("profile(openai) = %q, %v", openai.Name, err)
	}
	qwen, err := voiceProviders.profile(provider.NameQwen, provider.Override{})
	if err != nil || qwen.Name != provider.NameQwen {
		t.Fatalf("profile(qwen) = %q, %v", qwen.Name, err)
	}
	// Spelling is an operator's input, so it is forgiving about case and space.
	if got, err := voiceProviders.profile("  QWEN ", provider.Override{}); err != nil || got.Name != provider.NameQwen {
		t.Errorf("profile(\"  QWEN \") = %q, %v", got.Name, err)
	}
	// An empty name fails at startup rather than on the first call.
	if _, err := voiceProviders.profile("", provider.Override{}); err == nil {
		t.Error("an empty provider name was accepted")
	}
}

// An unknown name refuses to start, and the refusal says what the build does
// run. A deployment that silently falls back to another provider is worse than
// one that does not come up.
func TestAnUnknownProviderNamesTheOnesThereAre(t *testing.T) {
	_, err := voiceProviders.profile("cascade", provider.Override{})
	if err == nil {
		t.Fatal("an unknown provider started anyway")
	}
	for _, name := range []string{provider.NameOpenAI, provider.NameGrok, provider.NameQwen,
		provider.NameGateway, provider.NameDoubao, provider.NameGemini} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the refusal does not mention %q: %v", name, err)
		}
	}
}

// gemini is a name the registry knows, in any case and with stray white space,
// and the refusal of an unknown name lists it with the others.
func TestGeminiIsSelectableByName(t *testing.T) {
	for _, name := range []string{"gemini", " Gemini "} {
		got, err := voiceProviders.profile(name, provider.Override{})
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if got.Name != provider.NameGemini || got.APIKeyEnv != "GEMINI_API_KEY" {
			t.Errorf("%q resolved to %s with key %q", name, got.Name, got.APIKeyEnv)
		}
	}
	_, err := voiceProviders.profile("cascade", provider.Override{})
	if err == nil {
		t.Fatal("an unknown provider started anyway")
	}
	want := "(openai, grok, gateway, qwen, doubao, gemini)"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("refusal = %v, want it to list %s", err, want)
	}
}

// How each engine delivers a closing line is a profile trait (table in
// docs/provider-extension.md), and it is one capability. Only doubao makes a
// flow's terminal phases carry their own words: nothing its client sends makes
// that engine speak, and turning the rule on elsewhere would refuse flows that
// run perfectly well at publish. The same capability decides how the line
// travels: where it is off (the Realtime profiles) a tool result that ends the
// call carries the closing line itself (W-Q1, A5c) and a turn of its own
// measured 0 of 7 on qwen; on for doubao, the line keeps its own SpeakText.
func TestHowEachProfileDeliversAClosingLine(t *testing.T) {
	requiresAnnounce := map[string]bool{
		provider.NameOpenAI:  false,
		provider.NameQwen:    false,
		provider.NameGrok:    false,
		provider.NameGateway: false,
		provider.NameDoubao:  true,
		provider.NameGemini:  false,
	}
	forEachRegistered(t, requiresAnnounce, func(t *testing.T, profile provider.Profile, want bool) {
		if got := profile.RequiresTerminalAnnounce; got != want {
			t.Errorf("RequiresTerminalAnnounce = %v, want %v", got, want)
		}
	})
}

// Only doubao and gemini drop a tool result sent after a line: doubao's line
// starts a new round (doubao-findings W-D10), gemini's text turn withdraws the
// pending call (#793). So only they go without the wait line. The Realtime
// profiles answer a result after a line (the owed turn, #286) and keep it.
func TestOnlyDoubaoAndGeminiDropAToolResultSentAfterALine(t *testing.T) {
	dropsResult := map[string]bool{
		provider.NameOpenAI:  false,
		provider.NameQwen:    false,
		provider.NameGrok:    false,
		provider.NameGateway: false,
		provider.NameDoubao:  true,
		provider.NameGemini:  true,
	}
	forEachRegistered(t, dropsResult, func(t *testing.T, profile provider.Profile, want bool) {
		if got := profile.DropsToolResultAfterLine; got != want {
			t.Errorf("DropsToolResultAfterLine = %v, want %v", got, want)
		}
	})
}

// The clients that fix their model themselves, doubao and gemini, say so with
// PinsModel and no other profile does. A name the registry knows keeps its
// documented quota, and shows the model in use, when a model override arrives;
// every other profile's limits are cleared, its model unknown.
func TestOnlyTheClientsThatFixTheirModelPinItAndIgnoreAnOverride(t *testing.T) {
	t.Parallel()
	pinning := map[string]bool{
		provider.NameOpenAI:  false,
		provider.NameQwen:    false,
		provider.NameGrok:    false,
		provider.NameGateway: false,
		provider.NameDoubao:  true,
		provider.NameGemini:  true,
	}
	forEachRegistered(t, pinning, func(t *testing.T, profile provider.Profile, isPinning bool) {
		if profile.PinsModel != isPinning {
			t.Errorf("PinsModel = %v, want %v", profile.PinsModel, isPinning)
		}
		got, err := voiceProviders.profile(profile.Name, provider.Override{Model: "another-model"})
		if err != nil {
			t.Fatal(err)
		}
		kept := got.SessionLimit == profile.SessionLimit && got.TokenLimit == profile.TokenLimit
		if profile.PinsModel && !kept {
			t.Error("a pinning profile lost its limits on a model override")
		}
		if profile.PinsModel && got.Model != profile.Model {
			t.Errorf("a pinning profile shows model %q, want the one in use %q", got.Model, profile.Model)
		}
		if !profile.PinsModel && got.Model != "another-model" {
			t.Errorf("model = %q, want the override", got.Model)
		}
		if !profile.PinsModel && (got.SessionLimit != 0 || got.TokenLimit != 0) {
			t.Errorf("limits survived a model override: %d, %d", got.SessionLimit, got.TokenLimit)
		}
	})
}

func TestOnlyQwenAndGeminiAcceptTheFlowsTemperature(t *testing.T) {
	acceptsTemperature := map[string]bool{
		provider.NameOpenAI:  false,
		provider.NameQwen:    true,
		provider.NameGrok:    false,
		provider.NameGateway: false,
		provider.NameDoubao:  false,
		provider.NameGemini:  true,
	}
	forEachRegistered(t, acceptsTemperature, func(t *testing.T, profile provider.Profile, want bool) {
		if profile.AcceptsTemperature != want {
			t.Errorf("AcceptsTemperature = %v, want %v", profile.AcceptsTemperature, want)
		}
	})
}

func TestOnlyQwenIsToldTheTranscriptionLanguageAlone(t *testing.T) {
	acceptsLanguage := map[string]bool{
		provider.NameOpenAI:  false,
		provider.NameQwen:    true,
		provider.NameGrok:    false,
		provider.NameGateway: false,
		provider.NameDoubao:  false,
		provider.NameGemini:  false,
	}
	forEachRegistered(t, acceptsLanguage, func(t *testing.T, profile provider.Profile, want bool) {
		if profile.AcceptsTranscriptionLanguage != want {
			t.Errorf("AcceptsTranscriptionLanguage = %v, want %v", profile.AcceptsTranscriptionLanguage, want)
		}
	})
}

// A profile carries a per-minute quota only where a vendor document gives one
// for its default model; another model clears it, and the deployment's own
// setting wins either way, 0 turning a limit off (#604).
func TestTheQuotaLimitsAreTheDefaultModelsAndOverridable(t *testing.T) {
	t.Parallel()
	const minute = time.Minute
	tests := []struct {
		name                       string
		provider                   string
		override                   provider.Override
		wantSession, wantTok       int
		wantSessionPer, wantTokPer time.Duration
	}{
		{"qwen flash, Beijing, as documented", provider.NameQwen, provider.Override{}, 60, 100000, minute, minute},
		{"qwen named by its own default model", provider.NameQwen, provider.Override{Model: "qwen-audio-3.1-realtime-flash"}, 60, 100000, minute, minute},
		{"qwen on another model knows no limit", provider.NameQwen, provider.Override{Model: "qwen-audio-3.1-realtime-plus"}, 0, 0, minute, minute},
		{"another model with the deployment's own", provider.NameQwen,
			provider.Override{Model: "qwen-audio-3.1-realtime-plus", SessionLimit: 120, IsSessionLimitSet: true}, 120, 0, minute, minute},
		{"a limit turned off", provider.NameQwen, provider.Override{TokenLimit: 0, IsTokenLimitSet: true}, 60, 0, minute, minute},
		{"doubao, per application id", provider.NameDoubao, provider.Override{}, 60, 100000, minute, minute},
		{"doubao's model setting is ignored by its client", provider.NameDoubao, provider.Override{Model: "anything"}, 60, 100000, minute, minute},
		{"openai depends on the account's tier", provider.NameOpenAI, provider.Override{}, 0, 0, minute, minute},
		{"openai with the account's limits", provider.NameOpenAI,
			provider.Override{SessionLimit: 200, IsSessionLimitSet: true, TokenLimit: 40000, IsTokenLimitSet: true}, 200, 40000, minute, minute},
		// #644: a raised quota stated over the vendor's own periods.
		{"qwen with a raised quota over short periods", provider.NameQwen,
			provider.Override{SessionLimit: 3, SessionPeriod: time.Second, IsSessionLimitSet: true,
				TokenLimit: 60000, TokenPeriod: 12 * time.Second, IsTokenLimitSet: true},
			3, 60000, time.Second, 12 * time.Second},
		{"gemini states no vendor quota", provider.NameGemini, provider.Override{}, 0, 0, minute, minute},
		{"gemini's model setting is ignored by its client", provider.NameGemini, provider.Override{Model: "anything"}, 0, 0, minute, minute},
		{"grok", provider.NameGrok, provider.Override{}, 0, 0, minute, minute},
		{"gateway", provider.NameGateway, provider.Override{}, 0, 0, minute, minute},
	}
	isCovered := map[string]bool{}
	for _, tt := range tests {
		isCovered[tt.provider] = true
	}
	for _, name := range voiceProviders.names() {
		if !isCovered[name] {
			t.Errorf("%s is registered and has no quota case", name)
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := voiceProviders.profile(tt.provider, tt.override)
			if err != nil {
				t.Fatal(err)
			}
			if p.SessionLimit != tt.wantSession || p.TokenLimit != tt.wantTok ||
				p.SessionPeriod != tt.wantSessionPer || p.TokenPeriod != tt.wantTokPer {
				t.Errorf("limits = %d sessions per %s, %d tokens per %s, want %d per %s and %d per %s",
					p.SessionLimit, p.SessionPeriod, p.TokenLimit, p.TokenPeriod,
					tt.wantSession, tt.wantSessionPer, tt.wantTok, tt.wantTokPer)
			}
		})
	}
}

func TestTheDialBudgetIsTheDeploymentsOrTheDefault(t *testing.T) {
	t.Parallel()
	if got := provider.OpenAIProfile().DialBudget(); got != wsconn.DialTimeout {
		t.Errorf("a profile with no budget gets %s, want the default %s", got, wsconn.DialTimeout)
	}
	for _, name := range voiceProviders.names() {
		kept, err := voiceProviders.profile(name, provider.Override{})
		if err != nil {
			t.Fatal(err)
		}
		if got := kept.DialBudget(); got != wsconn.DialTimeout {
			t.Errorf("%s with no setting: budget %s, want %s", name, got, wsconn.DialTimeout)
		}
		set, err := voiceProviders.profile(name, provider.Override{DialTimeout: 8 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if got := set.DialBudget(); got != 8*time.Second {
			t.Errorf("%s with the setting at 8s: budget %s", name, got)
		}
	}
}
