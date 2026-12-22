// SPDX-License-Identifier: Apache-2.0

package seed

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// The demo dataset is only worth having if somebody can sign in to it and take
// a call. Twice it could not: the agents were never bound to a phone, and the
// queues were never staffed — both invisible to a reading of the seeder, both
// obvious the moment it runs against a server. So it runs against one here.
//
// Set AICC_TEST_DATABASE_URL (see internal/testdb) and these run; without it
// they skip, loudly.

// seededStore migrates a scratch database. The tests seed it themselves.
func seededStore(t *testing.T) *store.Store {
	t.Helper()
	dsn := testdb.ScratchDSN(t, "seedtest")

	ctx := context.Background()
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st
}

func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func seedDemo(t *testing.T, st *store.Store) {
	t.Helper()
	seedDemoWith(t, st, DefaultPassword)
}

func seedDemoWith(t *testing.T, st *store.Store, password string) {
	t.Helper()
	if err := Demo(context.Background(), st, quietLog(), password); err != nil {
		t.Fatalf("Demo() error = %v", err)
	}
}

// Every seeded account signs in with the documented password and the role its
// name promises. A demo whose администратор is an agent demos the wrong thing.
func TestEverySeededAccountSignsIn(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)
	ctx := context.Background()

	for _, p := range demoPeople {
		t.Run(p.username, func(t *testing.T) {
			user, err := st.Queries.GetUserByUsername(ctx, p.username)
			if err != nil {
				t.Fatalf("no account %q after seeding: %v", p.username, err)
			}
			if string(user.Role) != p.role {
				t.Errorf("role = %s, want %s", user.Role, p.role)
			}
			ok, err := auth.VerifyPassword(DefaultPassword, user.PasswordHash)
			if err != nil || !ok {
				t.Errorf("the documented password does not open %q (ok=%v err=%v)",
					p.username, ok, err)
			}
		})
	}
}

// The two facts that made a seeded agent unable to answer anything: a phone
// nobody bound them to, and a queue nobody staffed them on. Both are what an
// agent needs before a call can be delivered, and neither is visible from
// reading the seeder.
func TestASeededAgentCanBeReachedByACall(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)
	ctx := context.Background()

	for _, p := range demoPeople {
		if p.ext == "" {
			continue
		}
		t.Run(p.username, func(t *testing.T) {
			user, err := st.Queries.GetUserByUsername(ctx, p.username)
			if err != nil {
				t.Fatal(err)
			}
			agent, err := st.Queries.GetAgentByUserID(ctx, user.ID)
			if err != nil {
				t.Fatalf("%q has no agent identity: %v", p.username, err)
			}

			// Sign-in resolves the phone from the binding; without one the
			// agent is refused with "no extension is bound to this agent".
			if agent.DefaultExtensionID == nil {
				t.Fatalf("%q is bound to no extension, so they cannot sign in at all", p.username)
			}
			ext, err := st.Queries.GetExtension(ctx, *agent.DefaultExtensionID)
			if err != nil {
				t.Fatalf("the bound extension does not exist: %v", err)
			}
			if ext.Number != p.ext {
				t.Errorf("bound to extension %s, want %s", ext.Number, p.ext)
			}

			// A tier is what makes the queue offer them a call. Without one
			// they are Available, in no queue, and offered nothing while the
			// caller waits out the timeout.
			queues, err := st.Queries.ListQueuesForAgent(ctx, agent.ID)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, q := range queues {
				names = append(names, q.Name)
			}
			if len(names) == 0 {
				t.Fatalf("%q staffs no queue, so no call is ever offered to them", p.username)
			}
			if !slices.Equal(names, p.queues) {
				t.Errorf("%q staffs %v, want %v", p.username, names, p.queues)
			}
		})
	}
}

// The supervisor listens in from a phone of their own, so the demo gives them
// one: an agent identity bound to 1003. They staff both queues, because a
// supervisor sees the calls and agents of the queues they staff (#979), and they
// take no call there: the history has them take none, place none and work no
// shift. Starting again changes none of it. (The name is from before #979.)
func TestTheSeededSupervisorHasAPhoneAndNoQueue(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)
	ctx := context.Background()

	before := countRows(t, st)
	seedDemo(t, st)
	if after := countRows(t, st); !maps.Equal(before, after) {
		t.Errorf("a second start changed the dataset: %v, was %v", after, before)
	}

	agentID := boundSupervisor(t, st)
	queues, err := st.Queries.ListQueuesForAgent(ctx, agentID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, q := range queues {
		names = append(names, q.Name)
	}
	if !slices.Equal(names, []string{"support-en", "support-zh"}) {
		t.Errorf("the supervisor staffs %v, want both demo queues: they see the floor of no other", names)
	}

	for what, query := range map[string]string{
		"calls":        `SELECT count(*) FROM cdrs WHERE primary_agent_id = $1 OR $1 = ANY(agent_ids)`,
		"queue events": `SELECT count(*) FROM queue_events WHERE agent_id = $1`,
		"shifts":       `SELECT count(*) FROM agent_state_logs WHERE agent_id = $1`,
	} {
		var n int
		if err := st.Pool.QueryRow(ctx, query, agentID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", what, err)
		}
		if n != 0 {
			t.Errorf("the history gives the supervisor %d %s; they oversee the queues and never sign in", n, what)
		}
	}
}

// boundSupervisor is the supervisor's agent identity, which must be bound to
// extension 1003.
func boundSupervisor(t *testing.T, st *store.Store) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	user, err := st.Queries.GetUserByUsername(ctx, "supervisor")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := st.Queries.GetAgentByUserID(ctx, user.ID)
	if err != nil {
		t.Fatalf("the supervisor has no agent identity, so no phone to listen in from: %v", err)
	}
	if agent.DefaultExtensionID == nil {
		t.Fatal("the supervisor's identity is bound to no extension")
	}
	ext, err := st.Queries.GetExtension(ctx, *agent.DefaultExtensionID)
	if err != nil {
		t.Fatalf("the bound extension does not exist: %v", err)
	}
	if ext.Number != "1003" {
		t.Errorf("the supervisor is bound to extension %s, want 1003", ext.Number)
	}
	return agent.ID
}

// A database seeded before the supervisor had a phone holds the account and
// nothing else. Seeding it again adds the identity and the phone, and leaves
// the account as the operator has it.
func TestSeedingAnOlderDemoGivesTheSupervisorAPhone(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)
	ctx := context.Background()

	// The older shape: the account, no identity, no extension 1003.
	user, err := st.Queries.GetUserByUsername(ctx, "supervisor")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `DELETE FROM agents WHERE user_id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `DELETE FROM extensions WHERE number = '1003'`); err != nil {
		t.Fatal(err)
	}
	if err := auth.NewService(st.Queries, time.Hour).SetPassword(ctx, user.ID, "the-operators-own"); err != nil {
		t.Fatal(err)
	}

	seedDemo(t, st)

	boundSupervisor(t, st)
	user, err = st.Queries.GetUserByUsername(ctx, "supervisor")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := auth.VerifyPassword("the-operators-own", user.PasswordHash); err != nil || !ok {
		t.Errorf("the seed replaced the supervisor's password (ok=%v err=%v)", ok, err)
	}
	if string(user.Role) != "SUPERVISOR" {
		t.Errorf("role = %s, want SUPERVISOR", user.Role)
	}
}

// 1003 is the lowest number an older demo left free, so it is the one the
// extension pool hands the next account anybody creates. That phone stays its
// owner's: the seed binds the supervisor to nothing rather than fail, and the
// reset keeps it while removing every demo phone around it.
func TestADemoNumberSomebodyElseHoldsStaysTheirs(t *testing.T) {
	st := seededStore(t)
	ctx := context.Background()

	var carolExt uuid.UUID
	if err := st.Pool.QueryRow(ctx, `
		INSERT INTO extensions (id, number, password, display_name)
		VALUES ($1, '1003', 'x', 'Carol') RETURNING id`, uuid.Must(uuid.NewV7())).
		Scan(&carolExt); err != nil {
		t.Fatal(err)
	}
	carol := uuid.Must(uuid.NewV7())
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO users (id, username, password_hash, display_name, role)
		VALUES ($1, 'carol', 'x', 'Carol', 'AGENT')`, carol); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO agents (id, user_id, callcenter_name, default_extension_id)
		VALUES ($1, $2, 'agent-carol', $3)`, uuid.Must(uuid.NewV7()), carol, carolExt); err != nil {
		t.Fatal(err)
	}

	seedDemo(t, st)

	user, err := st.Queries.GetUserByUsername(ctx, "supervisor")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := st.Queries.GetAgentByUserID(ctx, user.ID)
	if err != nil {
		t.Fatalf("the supervisor has no agent identity: %v", err)
	}
	if agent.DefaultExtensionID != nil {
		t.Errorf("the supervisor was bound to %v, a phone somebody else holds", *agent.DefaultExtensionID)
	}

	if err := Fresh(ctx, st, quietLog()); err != nil {
		t.Fatalf("Fresh() error = %v", err)
	}

	var demoPhones int
	if err := st.Pool.QueryRow(ctx, `
		SELECT count(*) FROM extensions WHERE number IN ('1000', '1001', '1002')`).Scan(&demoPhones); err != nil {
		t.Fatal(err)
	}
	if demoPhones != 0 {
		t.Errorf("%d demo phones survived the reset because one demo number is in use", demoPhones)
	}
	var stillCarols bool
	if err := st.Pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM agents a JOIN extensions e ON e.id = a.default_extension_id
		               WHERE a.user_id = $1 AND e.number = '1003')`, carol).Scan(&stillCarols); err != nil {
		t.Fatal(err)
	}
	if !stillCarols {
		t.Error("the reset took carol's phone, which the seed never created")
	}
}

// Seeding twice is what an operator actually does — a container restarts, a
// boot repeats — and it must leave one of everything.
func TestSeedingTwiceChangesNothing(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)
	before := countRows(t, st)

	seedDemo(t, st)
	after := countRows(t, st)

	for table, n := range before {
		if after[table] != n {
			t.Errorf("%s: %d rows after one seed, %d after two", table, n, after[table])
		}
	}
}

// An account that already exists keeps its password and its role. The seed runs
// on every boot, so an operator who changed a password, or promoted somebody,
// would otherwise have it undone by the next restart (owner decision D,
// 2026-09-28, which reversed the reset-on-every-seed rule).
func TestSeedingLeavesAnExistingPasswordAndRoleAlone(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)
	ctx := context.Background()

	user, err := st.Queries.GetUserByUsername(ctx, "wei")
	if err != nil {
		t.Fatal(err)
	}
	svc := auth.NewService(st.Queries, time.Hour)
	if err := svc.SetPassword(ctx, user.ID, "somebody-elses-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx,
		`UPDATE users SET role = 'SUPERVISOR' WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}

	seedDemo(t, st)

	user, err = st.Queries.GetUserByUsername(ctx, "wei")
	if err != nil {
		t.Fatal(err)
	}
	ok, err := auth.VerifyPassword("somebody-elses-password", user.PasswordHash)
	if err != nil || !ok {
		t.Errorf("the seed replaced the operator's password (ok=%v err=%v)", ok, err)
	}
	if string(user.Role) != "SUPERVISOR" {
		t.Errorf("role = %s after seeding again, want the operator's SUPERVISOR", user.Role)
	}
}

// AICC_SEED_PASSWORD is the one password a deployment names: it opens every
// seeded account and registers every seeded extension.
func TestSeedPasswordOpensAccountsAndExtensions(t *testing.T) {
	const password = "not-the-default-1"
	st := seededStore(t)
	seedDemoWith(t, st, password)
	ctx := context.Background()

	for _, p := range demoPeople {
		t.Run(p.username, func(t *testing.T) {
			user, err := st.Queries.GetUserByUsername(ctx, p.username)
			if err != nil {
				t.Fatalf("no account %q after seeding: %v", p.username, err)
			}
			ok, err := auth.VerifyPassword(password, user.PasswordHash)
			if err != nil || !ok {
				t.Errorf("AICC_SEED_PASSWORD does not open %q (ok=%v err=%v)", p.username, ok, err)
			}
			if p.ext == "" {
				return
			}
			var extPassword string
			if err := st.Pool.QueryRow(ctx,
				`SELECT password FROM extensions WHERE number = $1`, p.ext).Scan(&extPassword); err != nil {
				t.Fatalf("no extension %s after seeding: %v", p.ext, err)
			}
			if extPassword != password {
				t.Errorf("extension %s password = %q, want %q", p.ext, extPassword, password)
			}
		})
	}
}

// An agent who already has their own phone and their own queue keeps both: the
// seeder fills gaps, it does not rearrange somebody's call centre.
func TestSeedingLeavesAnExistingBindingAndStaffingAlone(t *testing.T) {
	st := seededStore(t)
	ctx := context.Background()

	// A prior installation: wei on extension 1009, staffed on support-zh.
	seedDemo(t, st)
	user, err := st.Queries.GetUserByUsername(ctx, "wei")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := st.Queries.GetAgentByUserID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	var otherExt uuid.UUID
	if err := st.Pool.QueryRow(ctx, `
		INSERT INTO extensions (id, number, password, display_name)
		VALUES ($1, '1009', 'x', 'Wei elsewhere') RETURNING id`, uuid.Must(uuid.NewV7())).
		Scan(&otherExt); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx,
		`UPDATE agents SET default_extension_id = $2 WHERE id = $1`, agent.ID, otherExt); err != nil {
		t.Fatal(err)
	}

	seedDemo(t, st)

	agent, err = st.Queries.GetAgentByUserID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if agent.DefaultExtensionID == nil || *agent.DefaultExtensionID != otherExt {
		t.Errorf("the seed moved an agent that already had a phone: %v", agent.DefaultExtensionID)
	}
}

// countRows is the shape of the dataset, table by table.
func countRows(t *testing.T, st *store.Store) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range []string{
		"users", "agents", "extensions", "queues", "queue_agents", "dids", "flows", "cdrs",
	} {
		var n int
		if err := st.Pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		out[table] = n
	}
	return out
}

// Every bundled flow is published and reachable on both of its numbers. The
// seeder used to publish one flow of six: the other five shipped in the binary
// and answered nothing, which a reading of either the directory or the table
// cannot show — only the rows can.
func TestEveryShippedFlowAnswersOnItsNumbers(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)
	ctx := context.Background()

	for _, f := range demoFlows {
		t.Run(f.file, func(t *testing.T) {
			spec, err := flowFiles.ReadFile(f.file)
			if err != nil {
				t.Fatal(err)
			}
			slug := specID(spec)

			record, err := st.Queries.GetFlowBySlug(ctx, slug)
			if err != nil {
				t.Fatalf("no flow %q after seeding: %v", slug, err)
			}
			// A flow with a draft and no published revision is a flow a call
			// refuses to run (store.ErrFlowNotPublished).
			if record.PublishedRevisionID == nil {
				t.Fatalf("flow %q has no published revision, so a call to its "+
					"numbers finds nothing to run", slug)
			}

			for _, n := range f.numbers() {
				var (
					flowID     uuid.UUID
					language   string
					fallback   *uuid.UUID
					inbound    bool
					outbound   bool
					defaultOut bool
				)
				if err := st.Pool.QueryRow(ctx, `
					SELECT flow_id, language, fallback_queue_id,
					       allow_inbound, allow_outbound, is_default_outbound
					FROM dids WHERE number = $1`,
					n.number).Scan(&flowID, &language, &fallback,
					&inbound, &outbound, &defaultOut); err != nil {
					t.Errorf("%s is not a seeded number: %v", n.number, err)
					continue
				}
				// Every demo number answers calls; the main line also places
				// them. A number seeded without its flags is a number the
				// dids CHECKs would have taken a different shape for.
				if inbound != n.allowInbound() {
					t.Errorf("%s is seeded allow_inbound=%v, want %v", n.number, inbound, n.allowInbound())
				}
				if outbound != n.allowOutbound || defaultOut != n.isDefaultOutbound {
					t.Errorf("%s is seeded allow_outbound=%v is_default_outbound=%v, want %v and %v",
						n.number, outbound, defaultOut, n.allowOutbound, n.isDefaultOutbound)
				}
				if flowID != record.ID {
					t.Errorf("%s points at flow %s, want %s (%s)", n.number, flowID, record.ID, slug)
				}
				if language != n.language {
					t.Errorf("%s answers in %q, want %q", n.number, language, n.language)
				}
				// The fallback is where the caller goes when the bot hands over
				// or cannot run: the queue of the number's language.
				var queueID uuid.UUID
				if err := st.Pool.QueryRow(ctx,
					`SELECT id FROM queues WHERE name = $1`, n.queue).Scan(&queueID); err != nil {
					t.Fatalf("the demo queue %q is missing: %v", n.queue, err)
				}
				if fallback == nil || *fallback != queueID {
					t.Errorf("%s falls back to %v, want the %s queue %s",
						n.number, fallback, n.queue, queueID)
				}
			}
		})
	}
}

// AICC_SEED=fresh is the only way back to an empty product once the volume
// exists, and it has to know about every flow and number the demo publishes —
// a slug the reset does not name is a flow that survives it.
func TestFreshRemovesEverySeededFlowAndNumber(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)

	seeded := countRows(t, st)
	if seeded["dids"] != len(demoNumbers()) || seeded["flows"] != len(demoFlows) {
		t.Fatalf("seeded %d dids and %d flows, want %d and %d",
			seeded["dids"], seeded["flows"], len(demoNumbers()), len(demoFlows))
	}

	if err := Fresh(context.Background(), st, quietLog()); err != nil {
		t.Fatalf("Fresh() error = %v", err)
	}

	after := countRows(t, st)
	if after["dids"] != 0 {
		t.Errorf("%d numbers survived the reset", after["dids"])
	}
	if after["flows"] != 0 {
		t.Errorf("%d flows survived the reset", after["flows"])
	}
}

// The reset removes every demo account, the agent identities that hang off
// them and every phone the seed created, the supervisor's included.
func TestFreshRemovesTheDemoPeopleAndTheirPhones(t *testing.T) {
	st := seededStore(t)
	seedDemo(t, st)
	ctx := context.Background()

	var usernames, extensions []string
	for _, p := range demoPeople {
		usernames = append(usernames, p.username)
		if p.ext != "" {
			extensions = append(extensions, p.ext)
		}
	}

	if err := Fresh(ctx, st, quietLog()); err != nil {
		t.Fatalf("Fresh() error = %v", err)
	}

	var accounts, phones int
	if err := st.Pool.QueryRow(ctx,
		`SELECT count(*) FROM users WHERE username = ANY($1)`, usernames).Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool.QueryRow(ctx,
		`SELECT count(*) FROM extensions WHERE number = ANY($1)`, extensions).Scan(&phones); err != nil {
		t.Fatal(err)
	}
	if accounts != 0 || phones != 0 {
		t.Errorf("%d demo accounts and %d demo phones survived the reset", accounts, phones)
	}
	// Nothing but the seed wrote to this database, so every identity is one
	// the seed made.
	if after := countRows(t, st); after["agents"] != 0 {
		t.Errorf("%d agent identities survived the reset", after["agents"])
	}
}
