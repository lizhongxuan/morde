package postgres

import (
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

func TestTaskBudgetExecutionSafetyLimitsMigrationAndRollbackGuard(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("CH_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("CH_TEST_DATABASE_URL is unset; Task execution safety limits migration test was not run")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	baseConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	adminPool, err := pgxpool.NewWithConfig(ctx, baseConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		adminPool.Close()
		t.Fatal(err)
	}
	databaseName := "morde_task_limits_" + hex.EncodeToString(random[:])
	if _, err := adminPool.Exec(ctx, fmt.Sprintf(`CREATE DATABASE "%s"`, databaseName)); err != nil {
		adminPool.Close()
		t.Fatal(err)
	}
	config := baseConfig.Copy()
	config.ConnConfig.Database = databaseName
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		_, _ = adminPool.Exec(context.Background(), fmt.Sprintf(`DROP DATABASE "%s" WITH (FORCE)`, databaseName))
		adminPool.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if _, err := adminPool.Exec(cleanupCtx, fmt.Sprintf(`DROP DATABASE "%s" WITH (FORCE)`, databaseName)); err != nil {
			t.Errorf("drop Task limits migration database: %v", err)
		}
		adminPool.Close()
	})

	provider, closeProvider, err := newMigrationProvider(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 320); err != nil {
		closeProvider()
		t.Fatalf("prepare schema before Task execution safety limits migration: %v", err)
	}
	closeProvider()

	const ownerID = "u_task_limits"
	if _, err := pool.Exec(ctx, `INSERT INTO users(id,name,password_hash,role,status,quota_hosts,quota_cpu_milli,quota_mem_mib)
VALUES ($1,'task-limits','test','user','approved',3,4000,8192)`, ownerID); err != nil {
		t.Fatalf("insert migration test user: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO conversations(id,owner_id,title) VALUES ('c1234567',$1,'Task limits')`, ownerID); err != nil {
		t.Fatalf("insert migration test conversation: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tasks(id,owner_id,initiator_id,conversation_id,model_id,objective,status,auth_kind,auth_token_id,
 budget_active_seconds,budget_tool_calls,budget_model_tokens,usage_model_tokens)
VALUES ('q1234567',$1,$1,'c1234567','p1234567','Task limits','queued','session','',1800,100,50000,0)`, ownerID); err != nil {
		t.Fatalf("insert legacy-budget Task: %v", err)
	}

	provider, closeProvider, err = newMigrationProvider(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 321); err != nil {
		closeProvider()
		t.Fatalf("apply Task execution safety limits migration: %v", err)
	}
	closeProvider()
	if _, err := pool.Exec(ctx, `UPDATE tasks SET budget_active_seconds=31536000,budget_tool_calls=1000000,
usage_active_seconds=31536001,usage_tool_calls=1000001 WHERE id='q1234567'`); err != nil {
		t.Fatalf("store renewed Task allocation and uncapped actual usage: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET budget_active_seconds=31536001 WHERE id='q1234567'`); err == nil {
		t.Fatal("Task allocation above the execution safety ceiling was accepted")
	}

	provider, closeProvider, err = newMigrationProvider(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 320); err == nil || !strings.Contains(strings.ToLower(err.Error()), "cannot roll back task budget ceilings") {
		closeProvider()
		t.Fatalf("rollback with renewed allocation error = %v; expected rollback guard", err)
	}
	closeProvider()
	if _, err := pool.Exec(ctx, `UPDATE tasks SET budget_active_seconds=1800,budget_tool_calls=100 WHERE id='q1234567'`); err != nil {
		t.Fatal(err)
	}
	provider, closeProvider, err = newMigrationProvider(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 320); err != nil {
		closeProvider()
		t.Fatalf("rollback after restoring legacy allocation: %v", err)
	}
	closeProvider()
}
