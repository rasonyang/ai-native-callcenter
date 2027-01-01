// SPDX-License-Identifier: Apache-2.0

// Package store owns database access: the connection pool, embedded
// migrations, and the sqlc-generated query layer.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/dayrange"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// advisoryLockKey guards against two application instances driving one
// FreeSWITCH and one database. It is a footgun guard, not leader election.
const advisoryLockKey int64 = 0x41494343 // "AICC"

// extensionPoolLockKey serialises the allocation of extension and queue numbers.
//
// It must not be advisoryLockKey, and the reason is easy to miss: session-level
// and transaction-level advisory locks share one keyspace, and this process
// holds the instance lock on a dedicated connection for its whole life.
// Reusing that key would make the first allocation wait for a lock we are
// never going to release — a hang with no error and no timeout.
const extensionPoolLockKey int64 = 0x414943430001 // "AICC" + 1

// startupLockKey serialises migrations and the seed across processes. It is a
// single-key lock, in the same keyspace as advisoryLockKey,
// extensionPoolLockKey, testNumberLockKey and adminRemovalLockKey, and distinct
// from all of them; it can never meet either two-key lock (callAttemptLockClass
// or instanceLockClass).
const startupLockKey int64 = 0x414943430002 // "AICC" + 2

// adminRemovalLockKey serialises the changes that take an active administrator
// away (AccountStore.Update). It shares the keyspace of advisoryLockKey,
// extensionPoolLockKey, startupLockKey and testNumberLockKey and must differ
// from all of them.
const adminRemovalLockKey int64 = 0x414943430004 // "AICC" + 4

// callAttemptLockClass is the first of the two 32-bit keys of the lock that
// serialises a callback attempt's mark with its call's CDR (lockCallAttempt);
// the second is taken from the call id. PostgreSQL keeps two-key advisory
// locks in a keyspace of their own, so this can never meet a single-key lock,
// whatever a call id hashes to.
const callAttemptLockClass int32 = 0x41494343 // "AICC"

// instanceLockClass is the first of the two 32-bit keys of the per-id instance
// lock taken when AICC_INSTANCE_ID is set; the second is a hash of the id.
// Two-key advisory locks live in a keyspace of their own, so this can never
// meet a single-key lock, whatever an id hashes to. Its class differs from
// callAttemptLockClass, so the two two-key locks can never meet either.
const instanceLockClass int32 = 0x41494344 // "AICC" + 1

// Store is the database facade handed to services.
type Store struct {
	Pool *pgxpool.Pool
	// Queries is the sqlc-generated query set bound to the pool.
	Queries *queries.Queries
	// OnCallbackSettled, when set, is told about every callback whose last
	// attempt just learned how it went — from a CDR landing. The store cannot
	// reach the event stream, so whoever wires it up hands in the announcer.
	OnCallbackSettled func(Callback)
	// OnCallbackFiled, when set, is told about every callback a campaign call
	// filed for its lead, after the transaction that wrote it holds: the CDR's,
	// a verdict's, or the sweep's of overdue judgements.
	OnCallbackFiled func(Callback)
	// OnAttemptFinished, when set, is told about every campaign attempt whose
	// outcome was just written or revised, after the transaction holds. The
	// dialer's actor wakes on it; the store cannot reach the actor, so whoever
	// wires it up hands it in.
	OnAttemptFinished func(campaign.Finished)
	// OnDNCAdded, when set, is told that a number was newly put on the
	// do-not-call list, so the dialer can skip the contacts waiting on it.
	OnDNCAdded func()
	// OnTestNumberAdded, when set, is told that a number was newly put on the
	// list of test numbers, so the dialer can make the contacts that the
	// frequency window or the daily dial cap deferred for it due at once.
	OnTestNumberAdded func()
	// CampaignFrequencyWindow is the deployment's cross-campaign frequency
	// window (AICC_CAMPAIGN_FREQUENCY_WINDOW). A contact listing says, from it,
	// until when another campaign's call holds a contact back. Zero is off.
	CampaignFrequencyWindow time.Duration
	// DefaultCountryCode (AICC_DEFAULT_COUNTRY_CODE, digits, no "+") completes a
	// national callee when the ledger writes an outbound call's canonical
	// number (cdrs.to_number_e164), which the daily dial cap counts by.
	DefaultCountryCode string
	// InstanceID (AICC_INSTANCE_ID) is the owner this process writes on a
	// campaign it starts or resumes, and the owner whose campaigns it reads:
	// empty means no id, so campaigns with no owner are its own.
	InstanceID string
	// OutboundHours are the deployment's outer calling hours
	// (AICC_OUTBOUND_HOURS). A campaign contact's retry is never scheduled
	// outside them. The zero value means no outer limit.
	OutboundHours dayrange.Range
	// LeadJudgeIntents are the declared leads a text model judges on campaign
	// calls (design 10 section 11.1, AICC_LEAD_JUDGE_INTENTS): a CDR that
	// finishes a bot-only campaign call with one of them marks its judgement
	// owed and holds the call's webhook deliveries for it. Empty, no call is
	// judged for its declared lead. Read when Ledger and Attempts are built, so
	// set it before.
	LeadJudgeIntents campaign.LeadJudgeIntents
	// LeadJudgeMinDuration (AICC_LEAD_JUDGE_MIN_DURATION) is the billed
	// duration, answer to end, from which a bot-only campaign call is judged
	// whatever lead it declared, including none; zero turns the rule off. One
	// judgement per call: a call that also declared a listed lead is owed it
	// once. Read when Ledger and Attempts are built, so set it before.
	LeadJudgeMinDuration time.Duration
	// FlowPublishRules are the checks a flow must pass, beyond loading, before
	// this deployment will let it answer a call. They depend on what the
	// installation runs — which speech provider, today — and the store has no
	// way to know that, so whoever wires it up hands them in. Every path that
	// publishes goes through FlowStore, which is what makes one place enough.
	FlowPublishRules []flow.Rule
	// FlowDraftChecks are publish rules a saved draft is only warned about:
	// the problem is real, but it may be fixed outside the flow before anyone
	// publishes it (a tool secret the operator has yet to set). A failure is
	// logged and the draft is stored.
	FlowDraftChecks []flow.Rule
}

// Open creates the pool and verifies connectivity.
func Open(ctx context.Context, databaseURL string, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = maxConns
	cfg.MaxConnLifetime = time.Hour
	cfg.HealthCheckPeriod = 30 * time.Second

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return &Store{Pool: pool, Queries: queries.New(pool)}, nil
}

func (s *Store) Close() { s.Pool.Close() }

// Migrate takes the database's startup advisory lock, and while holding it
// calls before (when set), applies all embedded migrations, then calls after
// (when set). It is the only entry point that migrates: the migration itself
// is unexported, so no caller can migrate without the startup lock. The server
// passes the schema check as before and the seed as after; the commands pass
// nil for both and migrate alone.
func (s *Store) Migrate(ctx context.Context, before, after func(context.Context) error) error {
	// The startup lock is held on a connection outside the pool: the instance
	// lock already holds one pooled connection for the process life, and a
	// small AICC_DATABASE_MAX_CONNS must still leave room for the schema check
	// and goose.
	conn, err := pgx.ConnectConfig(ctx, s.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return fmt.Errorf("connect for startup lock: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var ok bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", startupLockKey).Scan(&ok); err != nil {
		return fmt.Errorf("startup lock: %w", err)
	}
	if !ok {
		slog.Info("waiting for the database startup lock: another process is migrating or seeding")
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", startupLockKey); err != nil {
			return fmt.Errorf("wait for startup lock: %w", err)
		}
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", startupLockKey)
	}()
	if before != nil {
		if err := before(ctx); err != nil {
			return err
		}
	}
	if err := s.migrate(ctx); err != nil {
		return err
	}
	if after != nil {
		return after(ctx)
	}
	return nil
}

// migrate applies all embedded migrations. Callers hold the startup lock
// through Migrate.
func (s *Store) migrate(ctx context.Context) error {
	migrations, err := fs.Sub(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("migrations directory: %w", err)
	}
	db := stdlib.OpenDBFromPool(s.Pool)
	defer db.Close()

	versions, err := database.NewStore(database.DialectPostgres, goose.DefaultTablename)
	if err != nil {
		return fmt.Errorf("version store: %w", err)
	}
	// A Provider holds its own settings. goose's package functions keep theirs
	// in package variables, which two migrations in one process would share.
	p, err := goose.NewProvider(goose.DialectCustom, db, migrations,
		goose.WithStore(searchPathStore{versions}),
		goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

// searchPathStore is goose's version store, asking whether its table exists the
// way it reads it: anywhere on the search_path. goose's own answer looks in the
// first schema only, so a Provider would find no table further down, create an
// empty one in front of it and migrate the database again from the start.
type searchPathStore struct{ database.Store }

// TableExists is what a Provider asks before it creates the version table.
func (s searchPathStore) TableExists(ctx context.Context, db database.DBTxConn) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, s.Tablename()).Scan(&exists)
	return exists, err
}

// MigrationState is where the database's schema stands against the
// migrations embedded in this binary.
type MigrationState struct {
	// DBVersion is the highest version the database records as applied; 0
	// when it has never been migrated.
	DBVersion int64
	// LatestVersion is the highest migration this binary carries.
	LatestVersion int64
	// HasPending is whether this binary has a migration the database lacks.
	HasPending bool
}

// MigrationStatus reports the schema version without changing anything.
//
// It is what `aicc doctor` asks, so it must be safe against a database that a
// running server owns, and against one nobody has migrated yet. The goose
// Provider's GetVersions and HasPending are not safe on their own for the
// second case: both create goose_db_version when it is missing (v3.27.3,
// Provider.initialize → ensureVersionTable). So the table's existence is
// asked first through searchPathStore, and the Provider is built with the same
// store and consulted only once there is a table for it to read — at which
// point it writes nothing.
func (s *Store) MigrationStatus(ctx context.Context) (MigrationState, error) {
	migrations, err := fs.Sub(migrationFS, "migrations")
	if err != nil {
		return MigrationState{}, fmt.Errorf("migrations directory: %w", err)
	}
	db := stdlib.OpenDBFromPool(s.Pool)
	defer db.Close()

	versions, err := database.NewStore(database.DialectPostgres, goose.DefaultTablename)
	if err != nil {
		return MigrationState{}, fmt.Errorf("version store: %w", err)
	}
	versionStore := searchPathStore{versions}
	p, err := goose.NewProvider(goose.DialectCustom, db, migrations,
		goose.WithStore(versionStore),
		goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return MigrationState{}, fmt.Errorf("read migrations: %w", err)
	}
	sources := p.ListSources()
	state := MigrationState{LatestVersion: sources[len(sources)-1].Version}

	exists, err := versionStore.TableExists(ctx, db)
	if err != nil {
		return MigrationState{}, fmt.Errorf("look for the version table: %w", err)
	}
	if !exists {
		state.HasPending = true
		return state, nil
	}

	if state.DBVersion, _, err = p.GetVersions(ctx); err != nil {
		return MigrationState{}, fmt.Errorf("read schema version: %w", err)
	}
	if state.HasPending, err = p.HasPending(ctx); err != nil {
		return MigrationState{}, fmt.Errorf("compare schema version: %w", err)
	}
	return state, nil
}

var ErrInstanceLocked = errors.New("another aicc instance is already running against this database")

// InstanceLock holds the database advisory lock for process lifetime. With no
// instance id it is the exclusive single-instance lock on advisoryLockKey.
// With an id it is a shared lock on advisoryLockKey plus an exclusive lock on
// the id's two-key pair: two different ids run together, a second process with
// the same id is refused, and a process with no id and one with an id refuse
// each other.
type InstanceLock struct {
	conn       *pgxpool.Conn
	instanceID string
}

// AcquireInstanceLock takes the advisory lock, or returns ErrInstanceLocked.
// With an instance id the refusal names the id. If the per-id lock cannot be
// taken after the shared lock is held, the shared lock is released first.
func (s *Store) AcquireInstanceLock(ctx context.Context, instanceID string) (*InstanceLock, error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection: %w", err)
	}
	if instanceID == "" {
		var ok bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", advisoryLockKey).Scan(&ok); err != nil {
			conn.Release()
			return nil, fmt.Errorf("advisory lock: %w", err)
		}
		if !ok {
			conn.Release()
			return nil, ErrInstanceLocked
		}
		return &InstanceLock{conn: conn}, nil
	}

	var shared bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock_shared($1)", advisoryLockKey).Scan(&shared); err != nil {
		conn.Release()
		return nil, fmt.Errorf("advisory lock (shared): %w", err)
	}
	if !shared {
		conn.Release()
		return nil, fmt.Errorf("%w: instance id %q", ErrInstanceLocked, instanceID)
	}
	class, key := instanceLockKeys(instanceID)
	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2)", class, key).Scan(&locked); err != nil {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock_shared($1)", advisoryLockKey)
		conn.Release()
		return nil, fmt.Errorf("instance advisory lock: %w", err)
	}
	if !locked {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock_shared($1)", advisoryLockKey)
		conn.Release()
		return nil, fmt.Errorf("%w: instance id %q", ErrInstanceLocked, instanceID)
	}
	return &InstanceLock{conn: conn, instanceID: instanceID}, nil
}

// instanceLockKeys maps an instance id to the two-key advisory lock pair.
// FNV-1a is deterministic across processes; a collision between two ids only
// makes them mutually exclusive, which is safe.
func instanceLockKeys(instanceID string) (int32, int32) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(instanceID))
	return instanceLockClass, int32(h.Sum32())
}

// Release drops the advisory lock.
func (l *InstanceLock) Release(ctx context.Context) {
	if l == nil || l.conn == nil {
		return
	}
	if l.instanceID == "" {
		_, _ = l.conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", advisoryLockKey)
	} else {
		class, key := instanceLockKeys(l.instanceID)
		_, _ = l.conn.Exec(ctx, "SELECT pg_advisory_unlock($1, $2)", class, key)
		_, _ = l.conn.Exec(ctx, "SELECT pg_advisory_unlock_shared($1)", advisoryLockKey)
	}
	l.conn.Release()
	l.conn = nil
}
