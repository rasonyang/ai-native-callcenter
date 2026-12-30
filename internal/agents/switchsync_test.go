// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

// overtakenStore runs a change right after a read of SyncSwitch, before the
// write that follows from it.
type overtakenStore struct {
	*fakeStore
	afterPresence, afterProfile func()
	presenceErr, profileErr     error
}

func (s *overtakenStore) LoadPresence(ctx context.Context, id uuid.UUID) (Presence, error) {
	p, err := s.fakeStore.LoadPresence(ctx, id)
	if f := s.afterPresence; f != nil {
		s.afterPresence = nil
		f()
	}
	return p, errors.Join(err, s.presenceErr)
}

func (s *overtakenStore) AgentProfile(ctx context.Context, id uuid.UUID) (Profile, error) {
	p, err := s.fakeStore.AgentProfile(ctx, id)
	if f := s.afterProfile; f != nil {
		s.afterProfile = nil
		f()
	}
	return p, errors.Join(err, s.profileErr)
}

func newOvertakenService(t *testing.T) (*Service, *overtakenStore, *fakeSwitch, uuid.UUID) {
	t.Helper()
	_, store, sw, pub, agentID := newTestService(t)
	hooked := &overtakenStore{fakeStore: store}
	svc := NewService(hooked, sw, pub)
	noteDevice(t, svc, "1001", true, true)
	if _, err := svc.Login(context.Background(), agentID); err != nil {
		t.Fatal(err)
	}
	return svc, hooked, sw, agentID
}

// overtake makes a change between a read of the sync and its write. A sync that
// holds lock is overtaken as far as the lock lets it: the change waits, and wait
// returns once it is through. One that does not is overtaken to the end, so its
// older write would come last. Neither depends on time.
func overtake(lock *sync.Mutex, change func()) (hook, wait func()) {
	done := make(chan struct{})
	run := func() { defer close(done); change() }
	return func() {
		if lock.TryLock() {
			lock.Unlock()
			run()
			return
		}
		go run()
	}, func() { <-done }
}

// A presence that changes between a retry's read and its write is what the
// switch ends with.
func TestAPresenceChangeDuringARetryIsWhatTheSwitchEndsWith(t *testing.T) {
	t.Parallel()
	svc, store, sw, agentID := newOvertakenService(t)
	ctx := context.Background()
	hook, wait := overtake(svc.statusLock(agentID), func() {
		if _, err := svc.Ready(ctx, agentID); err != nil {
			t.Errorf("Ready() error = %v", err)
		}
	})
	store.afterPresence = hook

	if _, err := svc.SyncSwitch(ctx, []uuid.UUID{agentID}); err != nil {
		t.Fatal(err)
	}
	wait()
	if older, newer := sw.lastIndex("status agent-1001 On Break"), sw.lastIndex("status agent-1001 Available"); newer < older {
		t.Errorf("the switch ends with the state the retry read, not the newer one: %q", sw.commandList())
	}
}

// The same for the configuration the contact is made of.
func TestAConfigurationChangeDuringARetryIsWhatTheSwitchEndsWith(t *testing.T) {
	t.Parallel()
	svc, store, sw, agentID := newOvertakenService(t)
	ctx := context.Background()
	hook, wait := overtake(&svc.configMu, func() {
		if _, err := svc.UpdateAgent(ctx, AgentConfig{AgentID: agentID, CallcenterName: "agent-1001", IsAutoAnswer: true}); err != nil {
			t.Errorf("UpdateAgent() error = %v", err)
		}
	})
	store.afterProfile = hook

	if _, err := svc.SyncSwitch(ctx, []uuid.UUID{agentID}); err != nil {
		t.Fatal(err)
	}
	wait()
	if older, newer := sw.lastIndex("contact agent-1001 1001 auto=false"), sw.lastIndex("contact agent-1001 1001 auto=true"); newer < older {
		t.Errorf("the switch ends with the contact the retry read, not the newer one: %q", sw.commandList())
	}
}

// The sign-out's own status write may have failed like the one before it, so the
// retry makes it.
func TestARetryTellsTheSwitchAboutAnAgentWhoSignedOutSince(t *testing.T) {
	t.Parallel()
	svc, _, sw, agentID := newOvertakenService(t)
	ctx := context.Background()
	if _, err := svc.Logout(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	sw.clearCommands()
	if _, err := svc.SyncSwitch(ctx, []uuid.UUID{agentID}); err != nil {
		t.Fatal(err)
	}
	if !sw.seen("status agent-1001 Logged Out") {
		t.Errorf("the switch was told %q, want Logged Out", sw.commandList())
	}
	// A full pass tells it the same, and nothing else about them.
	sw.clearCommands()
	if _, err := svc.SyncSwitch(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := sw.commandList(); !slices.Equal(got, []string{"status agent-1001 Logged Out"}) {
		t.Errorf("a full pass sent %q for an agent who is signed out", got)
	}
}

// An agent the database cannot be asked about is not synced, and said so.
func TestASyncNamesAnAgentItCannotRead(t *testing.T) {
	t.Parallel()
	refused := errors.New("connection refused")
	for name, fail := range map[string]func(*overtakenStore){
		"the presence": func(s *overtakenStore) { s.presenceErr = refused },
		"the profile":  func(s *overtakenStore) { s.profileErr = refused },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, store, _, agentID := newOvertakenService(t)
			fail(store)
			for _, only := range [][]uuid.UUID{nil, {agentID}} {
				got, err := svc.SyncSwitch(context.Background(), only)
				if err != nil || len(got) != 1 || got[0].AgentID != agentID || !errors.Is(got[0].Err, refused) {
					t.Errorf("SyncSwitch(%v) = %+v, %v, want the agent with the failed read", only, got, err)
				}
			}
		})
	}
}

// silentStore never answers for a presence.
// stalledSwitch never answers the status write of one agent.
type stalledSwitch struct {
	*fakeSwitch
	name            string
	asked, released chan struct{}
}

func (s stalledSwitch) SetCallcenterAgentStatus(name, status string) error {
	if name == s.name {
		close(s.asked)
		<-s.released
	}
	return s.fakeSwitch.SetCallcenterAgentStatus(name, status)
}

func TestAStatusWriteDoesNotWaitForAnotherAgents(t *testing.T) {
	t.Parallel()
	_, store, sw, _, _ := newTestService(t)
	stalled := stalledSwitch{sw, "agent-slow", make(chan struct{}), make(chan struct{})}
	defer close(stalled.released)
	svc := NewService(store, stalled, nil)
	go svc.setStatus(Profile{AgentID: uuid.New(), CallcenterName: "agent-slow"}, Presence{})
	<-stalled.asked
	done := make(chan error, 1)
	go func() { done <- svc.setStatus(Profile{AgentID: uuid.New(), CallcenterName: "agent-1001"}, Presence{}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("a status write waited for another agent's")
	}
}

type silentStore struct{ *fakeStore }

func (silentStore) LoadPresence(ctx context.Context, _ uuid.UUID) (Presence, error) {
	<-ctx.Done()
	return Presence{}, ctx.Err()
}

// The switch events wait for the lock the status is read under, so a database
// that does not answer cannot hold it.
func TestASyncDoesNotWaitForASilentDatabaseUnderTheStatusLock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		_, store, sw, _, agentID := newTestService(t)
		svc := NewService(silentStore{store}, sw, nil)
		got, err := svc.SyncSwitch(t.Context(), []uuid.UUID{agentID})
		if err != nil || len(got) != 1 || !errors.Is(got[0].Err, context.DeadlineExceeded) {
			t.Errorf("SyncSwitch() = %+v, %v, want the read given up", got, err)
		}
	})
}

// notReady is the adapter's answer for a switch without mod_callcenter.
type notReady struct{}

func (notReady) Error() string        { return "the switch is not ready" }
func (notReady) SwitchNotReady() bool { return true }

type unreadySwitch struct{ *fakeSwitch }

func (s unreadySwitch) AddCallcenterAgent(name string) error {
	return errors.Join(s.fakeSwitch.AddCallcenterAgent(name), notReady{})
}

func (s unreadySwitch) SetCallcenterAgentStatus(name, status string) error {
	return errors.Join(s.fakeSwitch.SetCallcenterAgentStatus(name, status), notReady{})
}

// A sign-in on a switch that is not ready says so once, and a presence change
// leaves it to the sync. Not parallel: it reads the default logger.
func TestASwitchThatIsNotReadyIsNotLoggedPerSetting(t *testing.T) {
	_, store, sw, _, agentID := newTestService(t)
	svc := NewService(store, unreadySwitch{sw}, nil)
	logs := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	if _, err := svc.Login(context.Background(), agentID); err != nil {
		t.Fatal(err)
	}
	if got := sw.commandList(); !slices.Equal(got, []string{"agent add agent-1001"}) {
		t.Errorf("sent %q, want to stop at the first refusal", got)
	}
	if _, err := svc.NotReady(context.Background(), agentID, ReasonBreak); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings, want the one of the sign-in: %s", n, logs)
	}
}
