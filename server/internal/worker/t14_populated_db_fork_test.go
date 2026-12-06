package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const t14PopulatedDatabasePrefix = "morde_worker_e2e_"

type t14PopulatedDatabaseForks struct {
	adminPool            *pgxpool.Pool
	databaseNames        []string
	createdDatabaseNames []string
	pools                []*pgxpool.Pool
}

// newT14PopulatedDatabaseForks clones an owned, populated worker test database
// into two independent databases. The source must have no open connections.
// Only local PostgreSQL and the random database names used by
// newF01TemporaryStore are accepted; the source is never rewritten.
func newT14PopulatedDatabaseForks(t *testing.T, dsn, sourceDatabase string) *t14PopulatedDatabaseForks {
	t.Helper()

	baseConfig, err := pgxpool.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		t.Fatal("invalid local PostgreSQL test DSN")
	}
	if !m09MCPUnknownLocalPostgresHost(baseConfig.ConnConfig.Host) {
		t.Fatal("populated database forks require a local PostgreSQL host")
	}
	if !t14IsTemporaryWorkerDatabaseName(sourceDatabase) {
		t.Fatal("populated database forks require an owned random worker test database")
	}

	adminConfig := baseConfig.Copy()
	adminConfig.ConnConfig.Database = "postgres"
	connectCtx, connectCancel := context.WithTimeout(context.Background(), 30*time.Second)
	adminPool, err := pgxpool.NewWithConfig(connectCtx, adminConfig)
	connectCancel()
	if err != nil {
		t.Fatal("connect to local PostgreSQL test server")
	}

	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		adminPool.Close()
		t.Fatal("generate isolated worker test database names")
	}
	forks := &t14PopulatedDatabaseForks{
		adminPool: adminPool,
		databaseNames: []string{
			t14PopulatedDatabasePrefix + "t14_clone_a_" + hex.EncodeToString(random[:]),
			t14PopulatedDatabasePrefix + "t14_clone_b_" + hex.EncodeToString(random[:]),
		},
		pools: make([]*pgxpool.Pool, 2),
	}
	t.Cleanup(func() {
		if err := forks.cleanup(); err != nil {
			t.Errorf("remove populated database clones: %v", err)
		}
		adminPool.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var sourceOwnedAndConnectable bool
	if err := adminPool.QueryRow(ctx, `SELECT pg_get_userbyid(datdba)=current_user AND datallowconn
FROM pg_database WHERE datname=$1`, sourceDatabase).Scan(&sourceOwnedAndConnectable); err != nil {
		t.Fatal("verify populated source is an owned worker test database")
	}
	if !sourceOwnedAndConnectable {
		t.Fatal("populated source database is missing, not owned by this test role, or unavailable")
	}

	// Prevent a new client from connecting between the zero-session check and
	// CREATE DATABASE ... TEMPLATE. Existing sessions are never terminated.
	if _, err := adminPool.Exec(ctx, `ALTER DATABASE `+t14QuoteDatabaseIdentifier(sourceDatabase)+` WITH ALLOW_CONNECTIONS false`); err != nil {
		t.Fatal("temporarily block connections to the populated source database")
	}
	sourceConnectionsBlocked := true
	restoreSourceConnections := func() error {
		if !sourceConnectionsBlocked {
			return nil
		}
		if _, err := adminPool.Exec(context.Background(), `ALTER DATABASE `+t14QuoteDatabaseIdentifier(sourceDatabase)+` WITH ALLOW_CONNECTIONS true`); err != nil {
			return err
		}
		sourceConnectionsBlocked = false
		return nil
	}
	t.Cleanup(func() {
		if err := restoreSourceConnections(); err != nil {
			t.Errorf("restore source database connections during cleanup: %v", err)
		}
	})
	defer func() {
		if err := restoreSourceConnections(); err != nil {
			t.Errorf("restore source database connections: %v", err)
		}
	}()
	var activeSourceConnections int
	if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=$1`, sourceDatabase).Scan(&activeSourceConnections); err != nil {
		t.Fatal("check source database connections before cloning")
	}
	if activeSourceConnections != 0 {
		t.Fatalf("populated source database has %d active connections; close its pools before cloning", activeSourceConnections)
	}

	for _, cloneName := range forks.databaseNames {
		if _, err := adminPool.Exec(ctx, `CREATE DATABASE `+t14QuoteDatabaseIdentifier(cloneName)+` TEMPLATE `+t14QuoteDatabaseIdentifier(sourceDatabase)); err != nil {
			t.Fatalf("clone populated source database into an isolated branch: %v", err)
		}
		forks.createdDatabaseNames = append(forks.createdDatabaseNames, cloneName)
	}
	if err := restoreSourceConnections(); err != nil {
		t.Fatalf("restore source database connections after cloning: %v", err)
	}

	for i, cloneName := range forks.databaseNames {
		cloneConfig := baseConfig.Copy()
		cloneConfig.ConnConfig.Database = cloneName
		cloneCtx, cloneCancel := context.WithTimeout(ctx, 30*time.Second)
		pool, err := pgxpool.NewWithConfig(cloneCtx, cloneConfig)
		cloneCancel()
		if err != nil {
			t.Fatalf("connect to isolated populated database clone %d", i+1)
		}
		forks.pools[i] = pool
	}
	return forks
}

func (forks *t14PopulatedDatabaseForks) cleanup() error {
	for i, pool := range forks.pools {
		if pool != nil {
			pool.Close()
			forks.pools[i] = nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cleanupErr error
	for i := len(forks.createdDatabaseNames) - 1; i >= 0; i-- {
		name := forks.createdDatabaseNames[i]
		var exists bool
		if err := forks.adminPool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname=$1)`, name).Scan(&exists); err != nil {
			cleanupErr = joinT14CleanupError(cleanupErr, fmt.Errorf("check clone database before removal: %w", err))
			continue
		}
		if !exists {
			continue
		}
		if _, err := forks.adminPool.Exec(ctx, `DROP DATABASE `+t14QuoteDatabaseIdentifier(name)+` WITH (FORCE)`); err != nil {
			cleanupErr = joinT14CleanupError(cleanupErr, fmt.Errorf("drop isolated clone database: %w", err))
		}
	}
	return cleanupErr
}

func t14IsTemporaryWorkerDatabaseName(name string) bool {
	suffix := strings.TrimPrefix(name, t14PopulatedDatabasePrefix)
	if suffix == name || len(suffix) != 16 {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}

func t14QuoteDatabaseIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func joinT14CleanupError(current, next error) error {
	if current == nil {
		return next
	}
	return fmt.Errorf("%w; %w", current, next)
}

func TestT14PopulatedDatabaseForksPreserveAndIsolateSnapshot(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("CH_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("CH_TEST_DATABASE_URL is unset; local populated database fork test was not run")
	}
	baseConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("CH_TEST_DATABASE_URL is invalid")
	}
	if !m09MCPUnknownLocalPostgresHost(baseConfig.ConnConfig.Host) {
		t.Skip("populated database fork test requires local PostgreSQL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	adminConfig := baseConfig.Copy()
	adminConfig.ConnConfig.Database = "postgres"
	adminPool, err := pgxpool.NewWithConfig(ctx, adminConfig)
	if err != nil {
		t.Fatal("connect to local PostgreSQL test server")
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		adminPool.Close()
		t.Fatal("generate synthetic source database name")
	}
	sourceDatabase := t14PopulatedDatabasePrefix + hex.EncodeToString(random[:])
	sourcePool := (*pgxpool.Pool)(nil)
	sourceCreated := false
	t.Cleanup(func() {
		if sourcePool != nil {
			sourcePool.Close()
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		if sourceCreated {
			var exists bool
			if err := adminPool.QueryRow(cleanupCtx, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname=$1)`, sourceDatabase).Scan(&exists); err != nil {
				t.Errorf("check synthetic source database cleanup: %v", err)
			} else if exists {
				if _, err := adminPool.Exec(cleanupCtx, `DROP DATABASE `+t14QuoteDatabaseIdentifier(sourceDatabase)+` WITH (FORCE)`); err != nil {
					t.Errorf("drop synthetic source database: %v", err)
				}
			}
		}
		adminPool.Close()
	})
	if _, err := adminPool.Exec(ctx, `CREATE DATABASE `+t14QuoteDatabaseIdentifier(sourceDatabase)); err != nil {
		t.Fatal("create synthetic populated source database")
	}
	sourceCreated = true
	sourceConfig := baseConfig.Copy()
	sourceConfig.ConnConfig.Database = sourceDatabase
	sourcePool, err = pgxpool.NewWithConfig(ctx, sourceConfig)
	if err != nil {
		t.Fatal("connect to synthetic populated source database")
	}

	identityID := "89be23d3-75ae-47df-9e6b-9bb5a9dd5db2"
	identityCiphertext := []byte{0x19, 0x2a, 0x3b, 0x4c}
	checkpointCiphertext := []byte{0x41, 0x00, 0x42, 0xff, 0x7f}
	checkpointDigest := []byte{0x01, 0x02, 0x03, 0x04}
	for _, statement := range []string{
		`CREATE TABLE service_identity (singleton boolean PRIMARY KEY, instance_id uuid NOT NULL, identity_ciphertext bytea NOT NULL)`,
		`CREATE TABLE task_agent_checkpoints (task_id text NOT NULL, owner_id text NOT NULL, agent_session_id text NOT NULL, from_seq bigint NOT NULL, through_seq bigint NOT NULL, digest bytea NOT NULL, ciphertext bytea NOT NULL, PRIMARY KEY (task_id, owner_id, agent_session_id, from_seq))`,
		`CREATE TABLE t14_snapshot_data (key text PRIMARY KEY, value bytea NOT NULL)`,
	} {
		if _, err := sourcePool.Exec(ctx, statement); err != nil {
			t.Fatalf("create synthetic source table: %v", err)
		}
	}
	if _, err := sourcePool.Exec(ctx, `INSERT INTO service_identity(singleton,instance_id,identity_ciphertext) VALUES (true,$1,$2)`, identityID, identityCiphertext); err != nil {
		t.Fatal("seed synthetic service identity")
	}
	if _, err := sourcePool.Exec(ctx, `INSERT INTO task_agent_checkpoints(task_id,owner_id,agent_session_id,from_seq,through_seq,digest,ciphertext) VALUES ('task-t14','owner-t14','parent-session',4,7,$1,$2)`, checkpointDigest, checkpointCiphertext); err != nil {
		t.Fatal("seed synthetic sealed checkpoint")
	}
	if _, err := sourcePool.Exec(ctx, `INSERT INTO t14_snapshot_data(key,value) VALUES ('baseline',$1)`, []byte("source-value")); err != nil {
		t.Fatal("seed synthetic source row")
	}
	wantSnapshot, err := t14SnapshotJSON(ctx, sourcePool)
	if err != nil {
		t.Fatal("read synthetic source snapshot")
	}
	sourcePool.Close()
	sourcePool = nil

	forks := newT14PopulatedDatabaseForks(t, dsn, sourceDatabase)
	for i, pool := range forks.pools {
		gotSnapshot, err := t14SnapshotJSON(ctx, pool)
		if err != nil {
			t.Fatalf("read clone %d initial snapshot: %v", i+1, err)
		}
		if gotSnapshot != wantSnapshot {
			t.Fatalf("clone %d did not preserve all source rows", i+1)
		}
		var gotIdentity string
		if err := pool.QueryRow(ctx, `SELECT instance_id::text FROM service_identity WHERE singleton=true`).Scan(&gotIdentity); err != nil || gotIdentity != identityID {
			t.Fatalf("clone %d service identity = %q, err=%v; want preserved identity", i+1, gotIdentity, err)
		}
		var gotCiphertext []byte
		if err := pool.QueryRow(ctx, `SELECT ciphertext FROM task_agent_checkpoints WHERE task_id='task-t14'`).Scan(&gotCiphertext); err != nil || !bytes.Equal(gotCiphertext, checkpointCiphertext) {
			t.Fatalf("clone %d sealed checkpoint ciphertext was not preserved: err=%v", i+1, err)
		}
	}

	if _, err := forks.pools[0].Exec(ctx, `INSERT INTO t14_snapshot_data(key,value) VALUES ('branch-a',$1)`, []byte("only-in-a")); err != nil {
		t.Fatal("write branch A")
	}
	if _, err := forks.pools[1].Exec(ctx, `UPDATE t14_snapshot_data SET value=$1 WHERE key='baseline'`, []byte("only-in-b")); err != nil {
		t.Fatal("write branch B")
	}
	if _, err := forks.pools[1].Exec(ctx, `UPDATE task_agent_checkpoints SET ciphertext=$1 WHERE task_id='task-t14'`, []byte("changed-sealed-payload")); err != nil {
		t.Fatal("update branch B sealed checkpoint")
	}
	var branchAHasA, branchBHasA bool
	if err := forks.pools[0].QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM t14_snapshot_data WHERE key='branch-a')`).Scan(&branchAHasA); err != nil {
		t.Fatal("verify branch A write")
	}
	if err := forks.pools[1].QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM t14_snapshot_data WHERE key='branch-a')`).Scan(&branchBHasA); err != nil {
		t.Fatal("verify branch B isolation")
	}
	if !branchAHasA || branchBHasA {
		t.Fatalf("branch write leaked: branch A sees its row=%t, branch B sees branch A row=%t", branchAHasA, branchBHasA)
	}
	var branchABaseline, branchBCheckpoint []byte
	if err := forks.pools[0].QueryRow(ctx, `SELECT value FROM t14_snapshot_data WHERE key='baseline'`).Scan(&branchABaseline); err != nil {
		t.Fatal("read branch A baseline after branch B write")
	}
	if !bytes.Equal(branchABaseline, []byte("source-value")) {
		t.Fatal("branch B baseline update leaked into branch A")
	}
	if err := forks.pools[0].QueryRow(ctx, `SELECT ciphertext FROM task_agent_checkpoints WHERE task_id='task-t14'`).Scan(&branchBCheckpoint); err != nil {
		t.Fatal("read branch A checkpoint after branch B write")
	}
	if !bytes.Equal(branchBCheckpoint, checkpointCiphertext) {
		t.Fatal("branch B checkpoint update leaked into branch A")
	}

	sourcePool, err = pgxpool.NewWithConfig(ctx, sourceConfig)
	if err != nil {
		t.Fatal("reopen synthetic source database for snapshot check")
	}
	unchangedSource, err := t14SnapshotJSON(ctx, sourcePool)
	if err != nil || unchangedSource != wantSnapshot {
		t.Fatalf("clone writes changed source snapshot: err=%v", err)
	}
	sourcePool.Close()
	sourcePool = nil

	if err := forks.cleanup(); err != nil {
		t.Fatalf("explicitly clean populated database clones: %v", err)
	}
	var remainingClones int
	if err := forks.adminPool.QueryRow(ctx, `SELECT count(*) FROM pg_database WHERE datname = ANY($1::text[])`, forks.databaseNames).Scan(&remainingClones); err != nil {
		t.Fatal("verify clone cleanup")
	}
	if remainingClones != 0 {
		t.Fatalf("clone cleanup left %d test databases", remainingClones)
	}
}

func t14SnapshotJSON(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var snapshot string
	err := pool.QueryRow(ctx, `SELECT jsonb_build_object(
  'service_identity', (SELECT jsonb_build_object('singleton',singleton,'instance_id',instance_id::text,'identity_ciphertext',encode(identity_ciphertext,'hex')) FROM service_identity),
  'checkpoints', (SELECT COALESCE(jsonb_agg(jsonb_build_object('task_id',task_id,'owner_id',owner_id,'session_id',agent_session_id,'from_seq',from_seq,'through_seq',through_seq,'digest',encode(digest,'hex'),'ciphertext',encode(ciphertext,'hex')) ORDER BY task_id,owner_id,agent_session_id,from_seq),'[]'::jsonb) FROM task_agent_checkpoints),
  'data', (SELECT COALESCE(jsonb_agg(jsonb_build_object('key',key,'value',encode(value,'hex')) ORDER BY key),'[]'::jsonb) FROM t14_snapshot_data)
)::text`).Scan(&snapshot)
	return snapshot, err
}
