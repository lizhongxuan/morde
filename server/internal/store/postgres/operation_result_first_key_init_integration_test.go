package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const firstKeyLegacy = `{"text":["synthetic first-key result"]}`

// resetFirstKeyFixture models a database upgraded from 309 or earlier. The
// former guard and verification state were absent before the first upgrade.
func resetFirstKeyFixture(t *testing.T, f retentionFixture, keepDetail bool) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `DELETE FROM task_agent_checkpoints WHERE task_id=$1`, f.fence.TaskID); err != nil {
		t.Fatal(err)
	}
	if !keepDetail {
		if _, err := f.store.pool.Exec(ctx, `DELETE FROM task_step_details WHERE task_id=$1`, f.fence.TaskID); err != nil {
			t.Fatal(err)
		}
	}
	cipher, err := f.sealer.Seal([]byte("synthetic model credential"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE model_connections SET api_key_cipher=$1 WHERE id='p1234567'`, cipher); err != nil {
		t.Fatal(err)
	}
	_, err = f.store.pool.Exec(ctx, `INSERT INTO task_mcp_connector_operations
(id,task_id,owner_id,connector_id,builtin_service,connector_revision,credential_version,grant_version,lease_version,
 operation_key,tool_name,request_hash,status,result,task_revision,call_id)
VALUES ('o1234567',$1,$2,NULL,'searxng-v2.10.0',1,0,1,1,$3,$4,$5,'succeeded',$6,$7,$8)`,
		f.fence.TaskID, f.fence.OwnerID, app.AgentOperationKey(f.call.CallID), f.call.Name, f.request[:], firstKeyLegacy, f.fence.TaskRevision, f.call.CallID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	resetFirstKeyState(t, f.store, "unverified")
}

func resetFirstKeyState(t *testing.T, store *Store, state string) {
	t.Helper()
	var exists bool
	if err := store.pool.QueryRow(context.Background(), `SELECT to_regclass('task_operation_result_key_bootstrap') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		if _, err := store.pool.Exec(context.Background(), `UPDATE task_operation_result_key_bootstrap SET state=$1,verification_ciphertext=NULL WHERE singleton=true`, state); err != nil {
			t.Fatal(err)
		}
	}
}

func firstKeyWrongStore(t *testing.T, f retentionFixture) *Store {
	t.Helper()
	key, err := app.NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	value := New(f.store.pool)
	if err := value.SetOperationResultSealer(key); err != nil {
		t.Fatal(err)
	}
	return value
}

func checkFirstKeyPreserved(t *testing.T, f retentionFixture, expectedGuards int) {
	t.Helper()
	ctx := context.Background()
	var guards int
	var format, body string
	var encrypted bool
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&guards); err != nil {
		t.Fatal(err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT result_format,result,result_ciphertext IS NOT NULL FROM task_mcp_connector_operations WHERE id='o1234567'`).Scan(&format, &body, &encrypted); err != nil {
		t.Fatal(err)
	}
	if guards != expectedGuards || format != "legacy" || body != firstKeyLegacy || encrypted {
		t.Fatalf("unverified legacy data changed: guards=%d format=%s encrypted=%t", guards, format, encrypted)
	}
}

func TestFirstKeyUpgradeCorrectAnchorAndModel(t *testing.T) {
	f := newRetentionFixture(t)
	resetFirstKeyFixture(t, f, true)
	ctx := context.Background()
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("valid old key: %v", err)
	}
	if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); err != nil || n != 1 {
		t.Fatalf("valid key backfill n=%d err=%v", n, err)
	}
	var format, body string
	if err := f.store.pool.QueryRow(ctx, `SELECT result_format,result FROM task_mcp_connector_operations WHERE id='o1234567'`).Scan(&format, &body); err != nil {
		t.Fatal(err)
	}
	if format != "sealed_v1" || body != "" {
		t.Fatal("validated backfill must encrypt the body")
	}
}

func TestFirstKeyUpgradeRejectsWrongAndUnanchoredKeys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		detail bool
		wrong  bool
	}{{"wrong-key", true, true}, {"no-identity-anchor", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetentionFixture(t)
			resetFirstKeyFixture(t, f, tc.detail)
			store := f.store
			if tc.wrong {
				store = firstKeyWrongStore(t, f)
			}
			ctx := context.Background()
			err := store.EnsureOperationResultSealerIdentity(ctx)
			n, backfillErr := store.BackfillLegacyMCPOperationResults(ctx, 1)
			var guards int
			if e := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&guards); e != nil {
				t.Fatal(e)
			}
			t.Logf("ensure_rejected=%t backfill_rejected=%t backfilled=%d guard_count=%d", err != nil, backfillErr != nil, n, guards)
			if domain.CodeOf(err) != domain.CodeInvalidState || n != 0 || domain.CodeOf(backfillErr) != domain.CodeInvalidState {
				t.Fatalf("unverified key accepted: ensure=%v backfill=%v count=%d", err, backfillErr, n)
			}
			checkFirstKeyPreserved(t, f, 0)
		})
	}
}

func TestFirstKeyUpgradeRejectsWrongExistingGuard(t *testing.T) {
	f := newRetentionFixture(t)
	resetFirstKeyFixture(t, f, true)
	wrong := firstKeyWrongStore(t, f)
	ctx := context.Background()
	proof, err := wrong.operationResultSealer.Load().SealWithAAD(nil, []byte("morde/task-operation-result-key-guard/v1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_operation_result_key_guard(singleton,ciphertext) VALUES(true,$1)`, proof); err != nil {
		t.Fatal(err)
	}
	ensureErr := wrong.EnsureOperationResultSealerIdentity(ctx)
	n, backfillErr := wrong.BackfillLegacyMCPOperationResults(ctx, 1)
	t.Logf("existing_wrong_guard_rejected=%t backfill_rejected=%t backfilled=%d", ensureErr != nil, backfillErr != nil, n)
	if domain.CodeOf(ensureErr) != domain.CodeInvalidState || n != 0 || domain.CodeOf(backfillErr) != domain.CodeInvalidState {
		t.Fatalf("wrong existing guard accepted: %v / %v / %d", ensureErr, backfillErr, n)
	}
	checkFirstKeyPreserved(t, f, 1)
	var after []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT ciphertext FROM task_operation_result_key_guard`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, proof) {
		t.Fatal("existing guard changed")
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("correct key must not replace wrong existing guard: %v", err)
	}
}

func TestFirstKeyUpgradeRejectsDamagedAndMixedAnchors(t *testing.T) {
	for _, name := range []string{"digest-damaged", "mixed-key"} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			resetFirstKeyFixture(t, f, true)
			ctx := context.Background()
			if name == "digest-damaged" {
				if _, err := f.store.pool.Exec(ctx, `UPDATE task_step_details SET payload_sha256=set_byte(payload_sha256,0,get_byte(payload_sha256,0) # 1) WHERE task_id=$1`, f.fence.TaskID); err != nil {
					t.Fatal(err)
				}
			} else {
				id := mustID(t, domain.NewStepID)
				var sequence int64
				if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, f.fence.TaskID).Scan(&sequence); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_steps(id,task_id,sequence,kind,status,title,detail_state) VALUES($1,$2,$3,'tool','succeeded','second','available')`, id, f.fence.TaskID, sequence); err != nil {
					t.Fatal(err)
				}
				plain := []byte(`{"object":"synthetic second"}`)
				digest := sha256.Sum256(plain)
				wrong := firstKeyWrongStore(t, f)
				cipher, err := wrong.operationResultSealer.Load().SealWithAAD(plain, aadForTaskStepDetail(f.fence.OwnerID, f.fence.TaskID, id, f.fence.TaskRevision))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_step_details(task_id,owner_id,step_id,task_revision,payload_ciphertext,payload_sha256,payload_size_bytes) VALUES($1,$2,$3,$4,$5,$6,$7)`, f.fence.TaskID, f.fence.OwnerID, id, f.fence.TaskRevision, cipher, digest[:], len(plain)); err != nil {
					t.Fatal(err)
				}
			}
			err := f.store.EnsureOperationResultSealerIdentity(ctx)
			n, e := f.store.BackfillLegacyMCPOperationResults(ctx, 1)
			t.Logf("invalid_sample_rejected=%t backfill_rejected=%t converted=%d", err != nil, e != nil, n)
			if domain.CodeOf(err) != domain.CodeInvalidState || domain.CodeOf(e) != domain.CodeInvalidState || n != 0 {
				t.Fatalf("invalid old data accepted: %v / %v / %d", err, e, n)
			}
			checkFirstKeyPreserved(t, f, 0)
		})
	}
}

func TestFirstKeyMissingVerifiedGuardIsNotFresh(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	err := store.EnsureOperationResultSealerIdentity(ctx)
	if domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("missing verified guard was recreated: %v", err)
	}
	var guards int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&guards); err != nil || guards != 0 {
		t.Fatalf("guard count=%d err=%v", guards, err)
	}
}

func TestFirstKeyFreshConcurrentStarts(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	resetFirstKeyState(t, store, "fresh")
	key, err := app.NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	other := New(pool)
	if err := other.SetOperationResultSealer(key); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, v := range []*Store{store, other} {
		go func(s *Store) { <-start; results <- s.EnsureOperationResultSealerIdentity(ctx) }(v)
	}
	close(start)
	success := 0
	for range 2 {
		err := <-results
		if err == nil {
			success++
		} else if domain.CodeOf(err) != domain.CodeInvalidState {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatalf("concurrent accepted %d", success)
	}
}

func TestFirstKeyRealCheckpointIdentityAnchor(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrong_%t", wrong), func(t *testing.T) {
			f := newRetentionFixture(t)
			resetFirstKeyFixture(t, f, false)
			ctx := context.Background()
			plain := []byte(`{"header":{"id":"session-1"},"from_seq":0,"events":[{"seq":0}]}`)
			digest := sha256.Sum256(plain)
			aad, err := json.Marshal(struct {
				TaskID    string `json:"task_id"`
				OwnerID   string `json:"owner_id"`
				SessionID string `json:"session_id"`
				From      int64  `json:"from"`
				Through   int64  `json:"through"`
			}{f.fence.TaskID, f.fence.OwnerID, "session-1", 0, 0})
			if err != nil {
				t.Fatal(err)
			}
			cipher, err := f.sealer.SealWithAAD(plain, aad)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.store.pool.Exec(ctx, `INSERT INTO task_agent_checkpoints(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,from_seq,through_seq,digest,ciphertext,engine_version,profile_version,auth_version,lease_version) VALUES ($1,$2,'agent-1',1,'session-1','session-1',0,0,$3,$4,'engine','profile',1,$5)`, f.fence.TaskID, f.fence.OwnerID, digest[:], cipher, f.fence.LeaseVersion)
			if err != nil {
				t.Fatal(err)
			}
			store := f.store
			if wrong {
				store = firstKeyWrongStore(t, f)
			}
			err = store.EnsureOperationResultSealerIdentity(ctx)
			if wrong {
				n, e := store.BackfillLegacyMCPOperationResults(ctx, 1)
				if domain.CodeOf(err) != domain.CodeInvalidState || domain.CodeOf(e) != domain.CodeInvalidState || n != 0 {
					t.Fatalf("wrong checkpoint key accepted: %v / %v / %d", err, e, n)
				}
				checkFirstKeyPreserved(t, f, 0)
			} else if err != nil {
				t.Fatalf("valid checkpoint key rejected: %v", err)
			}
		})
	}
}

func TestFirstKeyMigrationClassifiesPriorData(t *testing.T) {
	for _, name := range []string{"fresh", "existing-user", "global-model"} {
		t.Run(name, func(t *testing.T) {
			store, pool := newTemporaryStore(t)
			ctx := context.Background()
			provider, closeProvider, err := newMigrationProvider(pool)
			if err != nil {
				t.Fatal(err)
			}
			defer closeProvider()
			if _, err := provider.DownTo(ctx, 309); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "existing-user":
				createTestUser(t, store, 1, 1000, 1024)
			case "global-model":
				cipher, err := store.operationResultSealer.Load().Seal([]byte("synthetic global model key"))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, `INSERT INTO model_connections
(id,owner_id,name,base_url,model_name,api_key_cipher) VALUES('p1234567',NULL,'test','https://example.test','test',$1)`, cipher); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := provider.UpTo(ctx, 310); err != nil {
				t.Fatal(err)
			}
			var state string
			if err := pool.QueryRow(ctx, `SELECT state FROM task_operation_result_key_bootstrap`).Scan(&state); err != nil {
				t.Fatal(err)
			}
			want := "unverified"
			if name == "fresh" {
				want = "fresh"
			}
			if state != want {
				t.Fatalf("migration classified %s as %s, want %s", name, state, want)
			}
			err = store.EnsureOperationResultSealerIdentity(ctx)
			if name == "fresh" && err != nil || name != "fresh" && domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("initialization for %s: %v", name, err)
			}
		})
	}
}

func TestFirstKeyExistingValidGuardNeedsAndKeepsVerification(t *testing.T) {
	f := newRetentionFixture(t)
	resetFirstKeyFixture(t, f, true)
	ctx := context.Background()
	guard, err := f.sealer.SealWithAAD(nil, []byte("morde/task-operation-result-key-guard/v1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_operation_result_key_guard(singleton,ciphertext) VALUES(true,$1)`, guard); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("valid historical identity and guard rejected: %v", err)
	}
	var state string
	var proof, actualGuard []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT b.state,b.verification_ciphertext,g.ciphertext
FROM task_operation_result_key_bootstrap b JOIN task_operation_result_key_guard g ON g.singleton=b.singleton`).Scan(&state, &proof, &actualGuard); err != nil {
		t.Fatal(err)
	}
	if state != "verified" || !bytes.Equal(actualGuard, guard) || bytes.Equal(proof, guard) {
		t.Fatal("existing guard or independent verification proof changed unexpectedly")
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_operation_result_key_bootstrap SET verification_ciphertext=$1`, guard); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("guard substituted for independent bootstrap proof: %v", err)
	}
	if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("substituted verification allowed backfill: %d %v", n, err)
	}
	checkFirstKeyPreserved(t, f, 1)
}

func TestFirstKeyRejectsUnsupportedAndInconsistentCiphertext(t *testing.T) {
	for _, name := range []string{"model-wrong-key", "unsupported-mcp-credential"} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			resetFirstKeyFixture(t, f, true)
			ctx := context.Background()
			if name == "model-wrong-key" {
				wrong := firstKeyWrongStore(t, f)
				cipher, err := wrong.operationResultSealer.Load().Seal([]byte("synthetic model credential"))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `UPDATE model_connections SET api_key_cipher=$1 WHERE id='p1234567'`, cipher); err != nil {
					t.Fatal(err)
				}
			} else {
				const connector = "k1234567"
				aad := []byte("morde:mcp-connector-credential:v1\x00" + f.fence.OwnerID + "\x00" + connector + "\x001")
				cipher, err := f.sealer.SealWithAAD([]byte(`{"header":"synthetic"}`), aad)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_connectors
(id,owner_id,name,endpoint_url,credential_cipher,credential_version)
VALUES($1,$2,'synthetic','https://example.test',$3,1)`, connector, f.fence.OwnerID, cipher); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("%s was accepted: %v", name, err)
			}
			if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("%s allowed backfill: %d %v", name, n, err)
			}
			checkFirstKeyPreserved(t, f, 0)
		})
	}
}

func TestFirstKeyOldDatabaseConcurrentDifferentKeys(t *testing.T) {
	f := newRetentionFixture(t)
	resetFirstKeyFixture(t, f, true)
	wrong := firstKeyWrongStore(t, f)
	start := make(chan struct{})
	correctResult, wrongResult := make(chan error, 1), make(chan error, 1)
	go func() { <-start; correctResult <- f.store.EnsureOperationResultSealerIdentity(context.Background()) }()
	go func() { <-start; wrongResult <- wrong.EnsureOperationResultSealerIdentity(context.Background()) }()
	close(start)
	if err := <-correctResult; err != nil {
		t.Fatalf("correct key failed concurrent initialization: %v", err)
	}
	if err := <-wrongResult; domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("wrong key succeeded in concurrent initialization: %v", err)
	}
	if n, err := f.store.BackfillLegacyMCPOperationResults(context.Background(), 1); n != 1 || err != nil {
		t.Fatalf("correct key could not backfill after concurrent initialization: %d %v", n, err)
	}
}

func TestFirstKeyFreshMarkerIsRecheckedBeforeUse(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	resetFirstKeyState(t, store, "fresh")
	createTestUser(t, store, 1, 1000, 1024)
	if err := store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("new data after the migration snapshot was treated as an empty installation: %v", err)
	}
	var guards int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&guards); err != nil || guards != 0 {
		t.Fatalf("changed fresh snapshot created a guard: count=%d err=%v", guards, err)
	}
}

func TestFirstKeyExistingProtectedResultsMatchHistoricalAnchor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expired bool
		wrong   bool
	}{{"sealed", false, false}, {"expired", true, false}, {"sealed-wrong-key", false, true}, {"expired-wrong-key", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetentionFixture(t)
			resetFirstKeyFixture(t, f, true)
			ctx := context.Background()
			const operationID, callID = "o8765432", "historical-protected-call"
			identity := operationResultIdentity{Kind: operationResultKindMCP, OwnerID: f.fence.OwnerID,
				TaskID: f.fence.TaskID, OperationID: operationID, OperationKey: app.AgentOperationKey(callID), RequestHash: f.request[:]}
			encrypting := f.store
			if tc.wrong {
				encrypting = firstKeyWrongStore(t, f)
			}
			envelope, err := encrypting.encodeOperationResult(identity, "synthetic protected result")
			if err != nil {
				t.Fatal(err)
			}
			if tc.expired {
				envelope, err = encrypting.expireOperationResult(identity, envelope)
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err = f.store.pool.Exec(ctx, `INSERT INTO task_mcp_connector_operations
(id,task_id,owner_id,connector_id,builtin_service,connector_revision,credential_version,grant_version,lease_version,
 operation_key,tool_name,request_hash,status,result,result_format,result_ciphertext,result_sha256,task_revision,call_id)
VALUES ($1,$2,$3,NULL,'searxng-v2.10.0',1,0,1,1,$4,$5,$6,'succeeded','',$7,$8,$9,$10,$11)`,
				operationID, f.fence.TaskID, f.fence.OwnerID, identity.OperationKey, f.call.Name, f.request[:],
				envelope.Format, envelope.Ciphertext, envelope.SHA256, f.fence.TaskRevision, callID)
			if err != nil {
				t.Fatal(err)
			}
			err = f.store.EnsureOperationResultSealerIdentity(ctx)
			if tc.wrong {
				if domain.CodeOf(err) != domain.CodeInvalidState {
					t.Fatalf("different protected result key was accepted: %v", err)
				}
				checkFirstKeyPreserved(t, f, 0)
			} else if err != nil {
				t.Fatalf("matching protected result rejected: %v", err)
			}
		})
	}
}
