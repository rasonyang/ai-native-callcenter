// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/doubao"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/gemini"
)

// providerEntry registers one voice provider: the name AICC_PROVIDER takes,
// the profile it answers with and the client that speaks its protocol.
type providerEntry struct {
	name    string
	profile func() provider.Profile
	client  providerClient
}

// providerClient makes one session on one protocol.
type providerClient func(provider.Profile, *slog.Logger, ...provider.Option) (provider.VoiceSession, error)

// providerRegistry is a set of voice providers, in the order the refusal of an
// unknown name lists them.
type providerRegistry []providerEntry

// voiceProviders is the one place a voice provider of this build is
// registered. One on a protocol already spoken is a profile and a line here;
// one on a new protocol is a package and a line here
// (docs/provider-extension.md, "The steps").
//
// It is in the composition root because it cannot be lower: the clients that
// are not the Realtime one live in sub-packages of internal/provider, and a
// package cannot import one of its own children.
var voiceProviders = mustProviderRegistry(
	providerEntry{provider.NameOpenAI, provider.OpenAIProfile, realtimeClient},
	providerEntry{provider.NameGrok, provider.GrokProfile, realtimeClient},
	providerEntry{provider.NameGateway, provider.GatewayProfile, realtimeClient},
	providerEntry{provider.NameQwen, provider.QwenProfile, realtimeClient},
	providerEntry{provider.NameDoubao, provider.DoubaoProfile, doubao.New},
	providerEntry{provider.NameGemini, provider.GeminiProfile, gemini.New},
)

// realtimeClient is provider.New in the shape the registry holds.
func realtimeClient(profile provider.Profile, log *slog.Logger, opts ...provider.Option) (provider.VoiceSession, error) {
	return provider.New(profile, log, opts...)
}

func newProviderRegistry(entries ...providerEntry) (providerRegistry, error) {
	var registry providerRegistry
	for _, entry := range entries {
		if entry.client == nil {
			return nil, fmt.Errorf("provider %q is registered without a client", entry.name)
		}
		if _, isTaken := registry.entry(entry.name); isTaken {
			return nil, fmt.Errorf("provider %q is registered twice", entry.name)
		}
		if got := entry.profile().Name; got != entry.name {
			return nil, fmt.Errorf("provider %q is registered with the profile of %q", entry.name, got)
		}
		registry = append(registry, entry)
	}
	return registry, nil
}

// mustProviderRegistry stops the process before it starts on a registry that
// is wrong: that is a defect of the build, not of a deployment.
func mustProviderRegistry(entries ...providerEntry) providerRegistry {
	registry, err := newProviderRegistry(entries...)
	if err != nil {
		panic(err)
	}
	return registry
}

func (r providerRegistry) entry(name string) (providerEntry, bool) {
	for _, entry := range r {
		if entry.name == name {
			return entry, true
		}
	}
	return providerEntry{}, false
}

func (r providerRegistry) names() []string {
	names := make([]string, len(r))
	for i, entry := range r {
		names[i] = entry.name
	}
	return names
}

// profile returns the profile of the provider this deployment runs, with its
// connection details applied. White space around the name and its letter case
// are an operator's and are ignored.
//
// Which provider answers is a property of the deployment, not of the call: it
// is resolved once at startup and every conversation uses it. A call's
// language chooses what the model is told to speak, never who it speaks to
// (phase1-decisions A1).
func (r providerRegistry) profile(name string, override provider.Override) (provider.Profile, error) {
	entry, isKnown := r.entry(strings.ToLower(strings.TrimSpace(name)))
	if !isKnown {
		return provider.Profile{}, fmt.Errorf("provider: unknown provider %q (%s)",
			name, strings.Join(r.names(), ", "))
	}
	return provider.ApplyOverride(entry.profile(), override), nil
}

// session makes a session with the client registered for the profile's name.
// There is no default: a client that speaks another protocol would dial the
// provider's address and fail on the first call.
func (r providerRegistry) session(profile provider.Profile, log *slog.Logger, opts ...provider.Option) (provider.VoiceSession, error) {
	entry, isKnown := r.entry(profile.Name)
	if !isKnown {
		return nil, fmt.Errorf("provider: no client is registered for %q", profile.Name)
	}
	return entry.client(profile, log, opts...)
}
