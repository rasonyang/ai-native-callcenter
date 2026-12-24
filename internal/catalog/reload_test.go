// SPDX-License-Identifier: Apache-2.0

// These tests are external to the package so they can drive the service through
// the real switch adapter: the switch is faked at the wire, so what is asserted
// is the commands it would be sent and how its answers are read.
package catalog_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

const (
	cmdList    = "callcenter_config queue list"
	cmdReload  = "callcenter_config queue reload "
	cmdUnload  = "callcenter_config queue unload "
	cmdMembers = "callcenter_config queue list members "
)

// ccSwitch is a switch holding queues: it answers the callcenter_config
// commands the way mod_callcenter does.
type ccSwitch struct {
	// loaded is the queues in the switch's memory.
	loaded []string
	// members is each queue's members, by their state.
	members map[string][]string
	// callerName is every member's display name, "Caller" when empty.
	callerName string
	replies    map[string]string
	errs       map[string]error
	// down fails every command once the link is gone.
	down bool
	// onList runs when the listing is read, before it is answered.
	onList func()
	sent   []string
}

func (f *ccSwitch) API(cmd string) (string, error) {
	f.sent = append(f.sent, cmd)
	if f.down {
		return "", esl.ErrDown
	}
	if err := f.errs[cmd]; err != nil {
		return "", err
	}
	if reply, ok := f.replies[cmd]; ok {
		return reply, nil
	}
	if queue, ok := strings.CutPrefix(cmd, cmdMembers); ok {
		// As the switch prints it: the header only when there is a row.
		var out string
		name := cmp.Or(f.callerName, "Caller")
		for i, state := range f.members[queue] {
			if i == 0 {
				out = "queue|instance_id|uuid|session_uuid|cid_number|cid_name|system_epoch|joined_epoch|" +
					"rejoined_epoch|bridge_epoch|abandoned_epoch|base_score|skill_score|serving_agent|" +
					"serving_system|state|score\n"
			}
			// The switch empties the channel of a caller who gave up.
			channel := "chan"
			if state == "Abandoned" {
				channel = ""
			}
			out += queue + "|sw1|member|" + channel + "|1001|" + name +
				"|1797900000|1797900000|0|0|0|0|0|||" + state + "|1\n"
		}
		return out + "+OK\n", nil
	}
	if queue, ok := strings.CutPrefix(cmd, cmdUnload); ok {
		f.loaded = slices.DeleteFunc(f.loaded, func(n string) bool { return n == queue })
	}
	if cmd == cmdList {
		if f.onList != nil {
			f.onList()
		}
		out := "name|strategy|moh_sound\n"
		for _, name := range f.loaded {
			out += name + "|longest-idle-agent|$${hold_music}\n"
		}
		return out + "+OK\n", nil
	}
	return "+OK\n", nil
}

func (f *ccSwitch) BgAPI(string) (string, error) { return "", errors.New("not used") }
func (f *ccSwitch) IsUp() bool                   { return !f.down }

// sentWith is the queues the commands with this prefix named, in order.
func (f *ccSwitch) sentWith(prefix string) []string {
	var out []string
	for _, cmd := range f.sent {
		rest, ok := strings.CutPrefix(cmd, prefix)
		if ok && !strings.HasPrefix(rest, "members ") {
			out = append(out, rest)
		}
	}
	return out
}

type queueStore struct {
	catalog.Store
	queues []catalog.Queue
}

func storeOf(names ...string) *queueStore {
	s := &queueStore{}
	for _, name := range names {
		s.queues = append(s.queues, catalog.Queue{ID: uuid.Must(uuid.NewV7()), Name: name, IsEnabled: true})
	}
	return s
}

// disable turns queues off: still rows, but not ones the switch can load.
func (s *queueStore) disable(names ...string) {
	for i := range s.queues {
		if slices.Contains(names, s.queues[i].Name) {
			s.queues[i].IsEnabled = false
		}
	}
}

func (s *queueStore) ListQueues(context.Context) ([]catalog.Queue, error) {
	return slices.Clone(s.queues), nil
}

func (s *queueStore) UpdateQueue(_ context.Context, q catalog.Queue) (catalog.Queue, error) {
	i := slices.IndexFunc(s.queues, func(have catalog.Queue) bool { return have.ID == q.ID })
	if i < 0 {
		return catalog.Queue{}, catalog.ErrNotFound
	}
	s.queues[i] = q
	return q, nil
}

func (s *queueStore) DeleteQueue(_ context.Context, id uuid.UUID) error {
	i := slices.IndexFunc(s.queues, func(q catalog.Queue) bool { return q.ID == id })
	if i < 0 {
		return catalog.ErrNotFound
	}
	s.queues = slices.Delete(s.queues, i, i+1)
	return nil
}

func service(store catalog.Store, sw *ccSwitch) *catalog.Service {
	return catalog.NewService(store, telephony.NewAdapter(sw, "aicc.test"), nil)
}

func reload(t *testing.T, s *catalog.Service) catalog.QueueReload {
	t.Helper()
	got, err := s.ReloadQueues(context.Background())
	if err != nil {
		t.Fatalf("ReloadQueues() error = %v", err)
	}
	return got
}

func wantReload(t *testing.T, got catalog.QueueReload, reloaded, unloaded, kept []string) {
	t.Helper()
	if !slices.Equal(got.Reloaded, reloaded) || !slices.Equal(got.Unloaded, unloaded) ||
		!slices.Equal(got.Kept, kept) {
		t.Errorf("answer = %+v, want reloaded %q, unloaded %q, kept %q", got, reloaded, unloaded, kept)
	}
}

func TestReloadQueuesBringsTheSwitchInLineWithTheDatabase(t *testing.T) {
	t.Parallel()
	store := storeOf("q01", "q02", "q03", "q04", "q05", "q06", "q07", "q08", "q09", "q10", "q11", "q12")
	// Listed in no order: the answer is sorted whatever the switch says.
	sw := &ccSwitch{loaded: []string{"q09", "gone-b", "q01", "q02", "q03", "gone-a", "q04", "q05", "q06", "q07", "q08"}}
	svc := service(store, sw)
	nine := []string{"q01", "q02", "q03", "q04", "q05", "q06", "q07", "q08", "q09"}
	gone := []string{"gone-a", "gone-b"}

	wantReload(t, reload(t, svc), nine, gone, []string{})
	want := []string{cmdList}
	for _, q := range nine {
		want = append(want, cmdReload+q)
	}
	for _, q := range gone {
		want = append(want, cmdMembers+q, cmdUnload+q)
	}
	if !slices.Equal(sw.sent, want) {
		t.Errorf("sent\n%q\nwant\n%q", sw.sent, want)
	}

	// Again, straight after: nothing is left to unload.
	sw.sent = nil
	wantReload(t, reload(t, svc), nine, []string{}, []string{})
	if got := sw.sentWith(cmdUnload); got != nil {
		t.Errorf("the second call unloaded %q", got)
	}
}

func TestReloadQueuesOnASwitchWithNoneLoaded(t *testing.T) {
	t.Parallel()
	sw := &ccSwitch{}
	got := reload(t, service(storeOf("support-en"), sw))

	if !slices.Equal(sw.sent, []string{cmdList}) {
		t.Errorf("sent %q, want the listing only", sw.sent)
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"reloaded":[],"unloaded":[],"kept":[]}`; string(body) != want {
		t.Errorf("answer = %s, want %s", body, want)
	}
}

func TestReloadQueuesSendsTheSwitchItsOwnNames(t *testing.T) {
	t.Parallel()
	// 255 is what mod_callcenter's own queue columns hold.
	longest := strings.Repeat("q", 255)
	// The database has support-en; the switch also holds it under the name it
	// had when queues were qualified with the host's address.
	store := storeOf("sales_eu-2", longest, "support-en")
	sw := &ccSwitch{loaded: []string{"sales_eu-2", longest, "support-en", "support-en@192.0.2.10"}}

	wantReload(t, reload(t, service(store, sw)),
		[]string{longest, "sales_eu-2", "support-en"}, []string{"support-en@192.0.2.10"}, []string{})
	if got, want := sw.sentWith(cmdUnload), []string{"support-en@192.0.2.10"}; !slices.Equal(got, want) {
		t.Errorf("unloaded %q, want %q", got, want)
	}
}

func TestReloadQueuesKeepsADeletedQueueWhileACallerWaits(t *testing.T) {
	t.Parallel()
	sw := &ccSwitch{
		loaded: []string{"answered", "trying", "waiting"},
		members: map[string][]string{
			"waiting":  {"Waiting"},
			"trying":   {"Trying"},
			"answered": {"Answered", "Abandoned"},
		},
	}
	svc := service(storeOf(), sw)

	wantReload(t, reload(t, svc), []string{}, []string{"answered"}, []string{"trying", "waiting"})
	if got, want := sw.sentWith(cmdUnload), []string{"answered"}; !slices.Equal(got, want) {
		t.Errorf("unloaded %q, want %q", got, want)
	}

	// The callers have gone: the next call unloads what was kept.
	sw.members = nil
	wantReload(t, reload(t, svc), []string{}, []string{"trying", "waiting"}, []string{})
}

// The switch's configuration leaves a disabled queue out, and a reload of one
// drops it and then fails to load it.
func TestReloadQueuesTreatsADisabledQueueLikeADeletedOne(t *testing.T) {
	t.Parallel()
	const refused = "-ERR Invalid Queue not found!\n"
	store := storeOf("busy", "idle", "q1", "q2")
	store.disable("busy", "idle")
	sw := &ccSwitch{
		loaded:  []string{"busy", "idle", "q1", "q2"},
		members: map[string][]string{"busy": {"Waiting"}},
		replies: map[string]string{cmdReload + "busy": refused, cmdReload + "idle": refused},
	}
	svc := service(store, sw)

	wantReload(t, reload(t, svc), []string{"q1", "q2"}, []string{"idle"}, []string{"busy"})
	if got, want := sw.sentWith(cmdReload), []string{"q1", "q2"}; !slices.Equal(got, want) {
		t.Errorf("reloaded %q, want %q", got, want)
	}

	// The caller has gone.
	sw.members = nil
	wantReload(t, reload(t, svc), []string{"q1", "q2"}, []string{"busy"}, []string{})
}

// The listing is split on a separator that neither a caller's name nor a queue
// called "queue" is safe from.
func TestReloadQueuesKeepsAWaitingCallerWhateverTheListingHolds(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, queue, callerName string }{
		{"a separator in the caller's name", "busy", "ACME | Sales"},
		{"a queue called queue", "queue", "Caller"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sw := &ccSwitch{
				loaded:     []string{tt.queue},
				members:    map[string][]string{tt.queue: {"Waiting"}},
				callerName: tt.callerName,
			}

			wantReload(t, reload(t, service(storeOf(), sw)), []string{}, []string{}, []string{tt.queue})
		})
	}
}

func TestReloadQueuesDoesNotUnloadAQueueCreatedWhileItRuns(t *testing.T) {
	t.Parallel()
	store := storeOf("support-en")
	sw := &ccSwitch{loaded: []string{"support-en"}}
	// Created, and loaded by its first caller, as the switch is asked.
	sw.onList = func() {
		store.queues = append(store.queues,
			catalog.Queue{ID: uuid.Must(uuid.NewV7()), Name: "new", IsEnabled: true})
		sw.loaded = append(sw.loaded, "new")
	}

	wantReload(t, reload(t, service(store, sw)), []string{"new", "support-en"}, []string{}, []string{})
}

func TestReloadQueuesStopsAtTheFirstSwitchFailure(t *testing.T) {
	t.Parallel()
	refused := "-ERR Invalid Queue not found!\n"
	for _, tt := range []struct {
		name string
		sw   ccSwitch
		// last is the command that failed: nothing may follow it.
		last string
		want error
	}{
		{"down at the start", ccSwitch{down: true}, cmdList, esl.ErrDown},
		{"down after the third reload", ccSwitch{errs: map[string]error{cmdReload + "q4": esl.ErrDown}},
			cmdReload + "q4", esl.ErrDown},
		{"a reload unconfirmed", ccSwitch{errs: map[string]error{cmdReload + "q2": esl.ErrTimeout}},
			cmdReload + "q2", esl.ErrTimeout},
		{"a reload refused", ccSwitch{replies: map[string]string{cmdReload + "q2": refused}},
			cmdReload + "q2", catalog.ErrSwitch},
		{"the listing refused", ccSwitch{replies: map[string]string{cmdList: "-ERR Invalid!\n"}},
			cmdList, catalog.ErrSwitch},
		{"the members unread", ccSwitch{errs: map[string]error{cmdMembers + "y": esl.ErrDown}},
			cmdMembers + "y", esl.ErrDown},
		{"an unload refused", ccSwitch{replies: map[string]string{cmdUnload + "y": refused}},
			cmdUnload + "y", catalog.ErrSwitch},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sw := tt.sw
			sw.loaded = []string{"q1", "q2", "q3", "q4", "y", "z"}
			got, err := service(storeOf("q1", "q2", "q3", "q4"), &sw).ReloadQueues(context.Background())

			if !errors.Is(err, tt.want) || !errors.Is(err, catalog.ErrSwitch) {
				t.Errorf("error = %v, want a switch error that is %v", err, tt.want)
			}
			if got.Reloaded != nil || got.Unloaded != nil || got.Kept != nil {
				t.Errorf("a failure reported %+v as done", got)
			}
			if len(sw.sent) == 0 || sw.sent[len(sw.sent)-1] != tt.last {
				t.Errorf("sent %q, want %q last", sw.sent, tt.last)
			}
		})
	}
}

func TestDeleteQueueUnloadsIt(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		sw   ccSwitch
		want []string
	}{
		{"nobody waits", ccSwitch{}, []string{"support-en"}},
		{"a caller waits", ccSwitch{members: map[string][]string{"support-en": {"Waiting"}}}, nil},
		{"the switch is down", ccSwitch{down: true}, nil},
		{"the switch refuses", ccSwitch{replies: map[string]string{cmdUnload + "support-en": "-ERR no\n"}},
			[]string{"support-en"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store, sw := storeOf("sales", "support-en"), tt.sw

			if err := service(store, &sw).DeleteQueue(context.Background(), store.queues[1].ID); err != nil {
				t.Fatalf("DeleteQueue() error = %v", err)
			}
			if len(store.queues) != 1 || store.queues[0].Name != "sales" {
				t.Errorf("queues left = %+v, want sales only", store.queues)
			}
			if got := sw.sentWith(cmdUnload); !slices.Equal(got, tt.want) {
				t.Errorf("unloaded %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDeletingAnUnknownQueueSendsNothing(t *testing.T) {
	t.Parallel()
	sw := &ccSwitch{}
	err := service(storeOf("support-en"), sw).DeleteQueue(context.Background(), uuid.Must(uuid.NewV7()))

	if !errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("error = %v, want not found", err)
	}
	if sw.sent != nil {
		t.Errorf("sent %q for a queue that does not exist", sw.sent)
	}
}

// A service without a switch is one with nothing to unload from.
func TestDeleteQueueWithoutASwitch(t *testing.T) {
	t.Parallel()
	store := storeOf("support-en")
	svc := catalog.NewService(store, nil, nil)

	if err := svc.DeleteQueue(context.Background(), store.queues[0].ID); err != nil {
		t.Fatalf("DeleteQueue() error = %v", err)
	}
}

// What the switch is sent follows from the queue as the update leaves it: an
// enabled one is reloaded, a disabled one unloaded unless a caller waits in it.
func TestUpdateQueueSendsWhatTheUpdatedQueueNeeds(t *testing.T) {
	t.Parallel()
	const name = "support-en"
	refused := map[string]string{cmdUnload + name: "-ERR no\n"}
	for _, tt := range []struct {
		title                 string
		wasEnabled, isEnabled bool
		sw                    ccSwitch
		reloaded, unloaded    []string
	}{
		{"disabled, nobody waits", true, false, ccSwitch{}, nil, []string{name}},
		{"disabled, a caller waits", true, false,
			ccSwitch{members: map[string][]string{name: {"Waiting"}}}, nil, nil},
		{"disabled, a caller is being offered", true, false,
			ccSwitch{members: map[string][]string{name: {"Trying"}}}, nil, nil},
		{"another field of a disabled queue", false, false, ccSwitch{}, nil, []string{name}},
		{"another field of an enabled queue", true, true, ccSwitch{}, []string{name}, nil},
		{"enabled", false, true, ccSwitch{}, []string{name}, nil},
		{"disabled, the switch is down", true, false, ccSwitch{down: true}, nil, nil},
		{"disabled, the switch refuses", true, false, ccSwitch{replies: refused}, nil, []string{name}},
	} {
		t.Run(tt.title, func(t *testing.T) {
			t.Parallel()
			store, sw := storeOf(name), tt.sw
			sw.loaded = []string{name}
			if !tt.wasEnabled {
				store.disable(name)
			}

			updateQueue(t, service(store, &sw), store, tt.isEnabled)
			if got := sw.sentWith(cmdReload); !slices.Equal(got, tt.reloaded) {
				t.Errorf("reloaded %q, want %q", got, tt.reloaded)
			}
			if got := sw.sentWith(cmdUnload); !slices.Equal(got, tt.unloaded) {
				t.Errorf("unloaded %q, want %q", got, tt.unloaded)
			}
		})
	}
}

func TestDisableQueueWithoutASwitch(t *testing.T) {
	t.Parallel()
	store := storeOf("support-en")
	updateQueue(t, catalog.NewService(store, nil, nil), store, false)
}

// updateQueue changes the store's one queue and checks the update answers with
// the queue as it now is, whatever the switch did.
func updateQueue(t *testing.T, svc *catalog.Service, store *queueStore, isEnabled bool) {
	t.Helper()
	q := store.queues[0]
	q.DisplayName, q.IsEnabled = "Renamed", isEnabled
	got, err := svc.UpdateQueue(context.Background(), q)
	if err != nil {
		t.Fatalf("UpdateQueue() error = %v", err)
	}
	if got.ID != q.ID || got.DisplayName != "Renamed" || got.IsEnabled != isEnabled {
		t.Errorf("UpdateQueue() = %+v, want %+v", got, q)
	}
}
