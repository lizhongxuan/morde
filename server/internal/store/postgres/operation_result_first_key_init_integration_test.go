package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
			// Version 310 is the boundary under test for bootstrap classification.
			// First-key verification runs against the current schema, whose source
			// lock includes task_assistant_output_records from migration 313.
			if _, err := provider.UpTo(ctx, 313); err != nil {
				t.Fatal(err)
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
	for _, name := range []string{"model-wrong-key", "invalid-oauth-flow"} {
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
				const flow = "o123456789012345678901234"
				aad := []byte("morde:mcp-connector-oauth-flow:v1\x00" + f.fence.OwnerID + "\x00" + connector + "\x00" + flow)
				cipher, err := f.sealer.SealWithAAD([]byte(`{"state":"synthetic"}`), aad)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_connectors
(id,owner_id,name,endpoint_url) VALUES($1,$2,'synthetic','https://example.test')`, connector, f.fence.OwnerID); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_connector_oauth_flows
(id,owner_id,connector_id,connector_revision,state_hash,payload_cipher,expires_at)
VALUES($1,$2,$3,1,decode(repeat('01',32),'hex'),$4,clock_timestamp()+interval '1 hour')`, flow, f.fence.OwnerID, connector, cipher); err != nil {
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

func TestFirstKeyHostCredentialsOnlyDenyInconsistentKeys(t *testing.T) {
	for _, name := range []string{"valid", "legacy-null-runtime", "wrong-aio", "wrong-runtime", "host-is-not-identity-anchor"} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			resetFirstKeyFixture(t, f, name != "host-is-not-identity-anchor")
			ctx := context.Background()
			wrong := firstKeyWrongStore(t, f)
			aioSealer, runtimeSealer := f.sealer, f.sealer
			if name == "wrong-aio" {
				aioSealer = wrong.operationResultSealer.Load()
			}
			if name == "wrong-runtime" {
				runtimeSealer = wrong.operationResultSealer.Load()
			}
			aio, err := aioSealer.Seal([]byte("synthetic aio credential"))
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := runtimeSealer.Seal([]byte("synthetic runtime credential"))
			if err != nil {
				t.Fatal(err)
			}
			params := testCreateHostParams(t, f.store, f.fence.OwnerID, app.Capacity{CPUMilli: 100_000, MemMiB: 200_000}, nil)
			params.Host.AIOKeyEnc, params.Host.RuntimeCredentialEnc = aio, runtime
			host, _, err := f.store.CreateHost(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			if name == "legacy-null-runtime" {
				if _, err := f.store.pool.Exec(ctx, `UPDATE hosts SET runtime_credential_enc=NULL WHERE id=$1`, host.ID); err != nil {
					t.Fatal(err)
				}
				runtime = nil
			}
			err = f.store.EnsureOperationResultSealerIdentity(ctx)
			valid := name == "valid" || name == "legacy-null-runtime"
			if valid && err != nil || !valid && domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("host case %s: %v", name, err)
			}
			var storedAIO, storedRuntime []byte
			if err := f.store.pool.QueryRow(ctx, `SELECT aio_key_enc,runtime_credential_enc FROM hosts WHERE id=$1`, host.ID).Scan(&storedAIO, &storedRuntime); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(aio, storedAIO) || !bytes.Equal(runtime, storedRuntime) {
				t.Fatal("historical host credential was modified")
			}
			if !valid {
				if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
					t.Fatalf("unverified host case %s allowed backfill: %d %v", name, n, err)
				}
				checkFirstKeyPreserved(t, f, 0)
			}
		})
	}
}

func TestFirstKeyMCPConnectorCredentialAnchor(t *testing.T) {
	for _, name := range []string{"valid-only-anchor", "wrong-key", "changed-version", "changed-owner", "damaged"} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			resetFirstKeyFixture(t, f, name != "valid-only-anchor")
			ctx := context.Background()
			const connector = "k1234567"
			ownerForAAD := f.fence.OwnerID
			if name == "changed-owner" {
				ownerForAAD = "u1234567"
			}
			aad := []byte("morde:mcp-connector-credential:v1\x00" + ownerForAAD + "\x00" + connector + "\x001")
			sealer := f.sealer
			if name == "wrong-key" {
				sealer = firstKeyWrongStore(t, f).operationResultSealer.Load()
			}
			cipher, err := sealer.SealWithAAD([]byte(`{"Authorization":"synthetic"}`), aad)
			if err != nil {
				t.Fatal(err)
			}
			if name == "damaged" {
				cipher[0] ^= 1
			}
			version := int64(1)
			if name == "changed-version" {
				version = 2
			}
			if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_connectors
(id,owner_id,name,endpoint_url,credential_cipher,credential_version)
VALUES($1,$2,'synthetic','https://example.test',$3,$4)`, connector, f.fence.OwnerID, cipher, version); err != nil {
				t.Fatal(err)
			}
			err = f.store.EnsureOperationResultSealerIdentity(ctx)
			if name == "valid-only-anchor" {
				if err != nil {
					t.Fatalf("valid credential anchor rejected: %v", err)
				}
				if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 1 || err != nil {
					t.Fatalf("valid credential anchor did not permit backfill: %d %v", n, err)
				}
				return
			}
			if domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("MCP credential case %s accepted: %v", name, err)
			}
			if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("invalid MCP credential case %s allowed backfill: %d %v", name, n, err)
			}
			checkFirstKeyPreserved(t, f, 0)
			var stored []byte
			if err := f.store.pool.QueryRow(ctx, `SELECT credential_cipher FROM mcp_connectors WHERE id=$1`, connector).Scan(&stored); err != nil || !bytes.Equal(stored, cipher) {
				t.Fatalf("MCP credential changed: %v", err)
			}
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

func TestFirstKeyPreservesOneUnverifiableHistoricalModelResponse(t *testing.T) {
	f, gateway, provider, fence, modelCall := revisionGatewayFixture(t)
	provider.response = &app.ModelResponse{Text: "synthetic model result", StopReason: "stop",
		ProviderReportedModel: "provider-snapshot-3", Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
	if _, err := gateway.Complete(context.Background(), modelCall); err != nil {
		t.Fatalf("create a real settled encrypted DSH model response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: "first-key-unsupported-model", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	stepID, request := commitToolEvidenceReadFixture(t, f.store, sealer, fence, call,
		app.TaskStepDetailDocument{Object: "synthetic source", Result: "synthetic result"})
	fixture := retentionFixture{store: f.store, sealer: sealer, fence: fence, stepID: stepID, call: call, request: request}
	resetFirstKeyFixture(t, fixture, true)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_model_call_responses SET provider_endpoint='https://changed.example/v1' WHERE owner_id=$1 AND call_id=$2`, f.ownerID, modelCall.CallID); err != nil {
		t.Fatal(err)
	}
	var before []byte
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_model_call_responses`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected exactly one settled encrypted model response, got %d", count)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext FROM task_model_call_responses`).Scan(&before); err != nil || len(before) == 0 {
		t.Fatalf("settled encrypted model response is unavailable: %v", err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("unsupported historical model response was accepted: %v", err)
	}
	if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("unsupported historical model response allowed backfill: %d %v", n, err)
	}
	checkFirstKeyPreserved(t, fixture, 0)
	var after []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext FROM task_model_call_responses`).Scan(&after); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("historical model response changed: %v", err)
	}
}

func TestFirstKeyAcceptsRealHistoricalModelResponse(t *testing.T) {
	f, gateway, provider, fence, modelCall := revisionGatewayFixture(t)
	provider.response = &app.ModelResponse{Text: "synthetic result", StopReason: "stop", ProviderReportedModel: "provider-snapshot-3", Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
	if _, err := gateway.Complete(context.Background(), modelCall); err != nil {
		t.Fatalf("produce real model response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: "first-key-verify-model", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	stepID, digest := commitToolEvidenceReadFixture(t, f.store, sealer, fence, call, app.TaskStepDetailDocument{Object: "synthetic", Result: "synthetic"})
	fixture := retentionFixture{store: f.store, sealer: sealer, fence: fence, stepID: stepID, call: call, request: digest}
	resetFirstKeyFixture(t, fixture, true)
	var before []byte
	if err := f.store.pool.QueryRow(context.Background(), `SELECT response_ciphertext FROM task_model_call_responses`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	wrong := firstKeyWrongStore(t, fixture)
	if err := wrong.EnsureOperationResultSealerIdentity(context.Background()); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("wrong key accepted: %v", err)
	}
	checkFirstKeyPreserved(t, fixture, 0)
	err = f.store.EnsureOperationResultSealerIdentity(context.Background())
	t.Logf("correct_key_with_authenticated_model_accepted=%t", err == nil)
	if err != nil {
		t.Fatalf("real historical model response with correct key blocked: %v", err)
	}
	if n, err := f.store.BackfillLegacyMCPOperationResults(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("backfill after authenticated model response: %d %v", n, err)
	}
	var after []byte
	if err := f.store.pool.QueryRow(context.Background(), `SELECT response_ciphertext FROM task_model_call_responses`).Scan(&after); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("historical model response changed: %v", err)
	}
}

func firstKeyHistoricalModelFixture(t *testing.T) (retentionFixture, app.ModelCall) {
	t.Helper()
	f, gateway, provider, fence, modelCall := revisionGatewayFixture(t)
	provider.response = &app.ModelResponse{Text: "synthetic result", StopReason: "stop", ProviderReportedModel: "provider-snapshot-3",
		Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
	if _, err := gateway.Complete(context.Background(), modelCall); err != nil {
		t.Fatalf("produce historical model response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: "first-key-model-regression", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	stepID, request := commitToolEvidenceReadFixture(t, f.store, sealer, fence, call,
		app.TaskStepDetailDocument{Object: "synthetic source", Result: "synthetic result"})
	fixture := retentionFixture{store: f.store, sealer: sealer, fence: fence, stepID: stepID, call: call, request: request}
	resetFirstKeyFixture(t, fixture, true)
	return fixture, modelCall
}

func TestFirstKeyRejectsHistoricalModelIdentityCorruption(t *testing.T) {
	for _, name := range []string{"ledger-digest", "ledger-usage", "response-digest", "response-ciphertext", "response-instance", "missing-ledger"} {
		t.Run(name, func(t *testing.T) {
			f, call := firstKeyHistoricalModelFixture(t)
			ctx := context.Background()
			var query string
			switch name {
			case "ledger-digest":
				query = `UPDATE model_call_ledger SET request_digest=set_byte(request_digest,0,get_byte(request_digest,0) # 1) WHERE owner_id=$1 AND call_id=$2`
			case "ledger-usage":
				query = `UPDATE model_call_ledger SET input_tokens=input_tokens+1 WHERE owner_id=$1 AND call_id=$2`
			case "response-digest":
				query = `UPDATE task_model_call_responses SET response_digest=set_byte(response_digest,0,get_byte(response_digest,0) # 1) WHERE owner_id=$1 AND call_id=$2`
			case "response-ciphertext":
				query = `UPDATE task_model_call_responses SET response_ciphertext=set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1) WHERE owner_id=$1 AND call_id=$2`
			case "response-instance":
				query = `UPDATE task_model_call_responses SET agent_instance_id='other-agent' WHERE owner_id=$1 AND call_id=$2`
			case "missing-ledger":
				var constraint string
				if err := f.store.pool.QueryRow(ctx, `SELECT conname FROM pg_constraint
WHERE conrelid='task_model_call_responses'::regclass AND confrelid='model_call_ledger'::regclass AND contype='f'`).Scan(&constraint); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `ALTER TABLE task_model_call_responses DROP CONSTRAINT `+pgx.Identifier{constraint}.Sanitize()); err != nil {
					t.Fatal(err)
				}
				query = `DELETE FROM model_call_ledger WHERE owner_id=$1 AND call_id=$2`
			}
			if _, err := f.store.pool.Exec(ctx, query, f.fence.InitiatorID, call.CallID); err != nil {
				t.Fatal(err)
			}
			var before []byte
			if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext FROM task_model_call_responses WHERE owner_id=$1 AND call_id=$2`, f.fence.InitiatorID, call.CallID).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := f.store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("corrupted model case %s accepted: %v", name, err)
			}
			if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("corrupted model case %s allowed backfill: %d %v", name, n, err)
			}
			checkFirstKeyPreserved(t, f, 0)
			var after []byte
			if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext FROM task_model_call_responses WHERE owner_id=$1 AND call_id=$2`, f.fence.InitiatorID, call.CallID).Scan(&after); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("corrupted model case %s changed ciphertext: %v", name, err)
			}
		})
	}
}

func TestFirstKeyLegacyModelResponseWithoutEndpoint(t *testing.T) {
	f, call := firstKeyHistoricalModelFixture(t)
	ctx := context.Background()
	// This is the pre-00217 envelope and AAD from model_task_response.go at
	// 2820923bf^; neither stores a provider endpoint or reported model.
	legacyIdentity := struct {
		Version              int    `json:"version"`
		OwnerID              string `json:"owner_id"`
		TaskOwnerID          string `json:"task_owner_id"`
		TaskID               string `json:"task_id"`
		CallID               string `json:"call_id"`
		RequestDigest        string `json:"request_digest"`
		ModelID              string `json:"model_id"`
		ProviderModel        string `json:"provider_model"`
		ConnectionVersion    string `json:"connection_version"`
		ProjectID            string `json:"project_id"`
		PersonalModel        bool   `json:"personal_model"`
		AgentSessionID       string `json:"agent_session_id"`
		AgentRootSessionID   string `json:"agent_root_session_id"`
		AuthorizationVersion int64  `json:"authorization_version"`
		ThroughSequence      int64  `json:"through_sequence"`
		EngineVersion        string `json:"engine_version"`
		ProfileVersion       string `json:"profile_version"`
	}{Version: 1}
	var connectionVersion time.Time
	var requestDigest []byte
	var instance string
	var generation, input, output int64
	if err := f.store.pool.QueryRow(ctx, `SELECT r.owner_id,r.task_owner_id,r.task_id,r.call_id,r.request_digest,
r.model_id,r.provider_model,r.connection_version,r.project_id,r.personal_model,r.agent_session_id,r.agent_root_session_id,
r.authorization_version,r.through_sequence,r.engine_version,r.profile_version,r.agent_instance_id,r.agent_generation,
l.input_tokens,l.output_tokens FROM task_model_call_responses r JOIN model_call_ledger l
ON l.owner_id=r.owner_id AND l.source=r.source AND l.call_id=r.call_id WHERE r.owner_id=$1 AND r.call_id=$2`,
		f.fence.InitiatorID, call.CallID).Scan(&legacyIdentity.OwnerID, &legacyIdentity.TaskOwnerID, &legacyIdentity.TaskID,
		&legacyIdentity.CallID, &requestDigest, &legacyIdentity.ModelID, &legacyIdentity.ProviderModel, &connectionVersion,
		&legacyIdentity.ProjectID, &legacyIdentity.PersonalModel, &legacyIdentity.AgentSessionID, &legacyIdentity.AgentRootSessionID,
		&legacyIdentity.AuthorizationVersion, &legacyIdentity.ThroughSequence, &legacyIdentity.EngineVersion,
		&legacyIdentity.ProfileVersion, &instance, &generation, &input, &output); err != nil {
		t.Fatal(err)
	}
	legacyIdentity.RequestDigest = hex.EncodeToString(requestDigest)
	legacyIdentity.ConnectionVersion = connectionVersion.UTC().Format(time.RFC3339Nano)
	identityJSON, err := json.Marshal(legacyIdentity)
	if err != nil {
		t.Fatal(err)
	}
	legacyEnvelope := struct {
		Identity        any    `json:"identity"`
		AgentInstanceID string `json:"agent_instance_id"`
		AgentGeneration int64  `json:"agent_generation"`
		Response        struct {
			Reasoning  string         `json:"reasoning"`
			Text       string         `json:"text"`
			ToolCalls  []any          `json:"tool_calls"`
			Usage      app.ModelUsage `json:"usage"`
			StopReason string         `json:"stop_reason"`
		} `json:"response"`
	}{Identity: legacyIdentity, AgentInstanceID: instance, AgentGeneration: generation}
	legacyEnvelope.Response.Text, legacyEnvelope.Response.StopReason = "synthetic old model response", "stop"
	legacyEnvelope.Response.Usage = app.ModelUsage{Known: true, InputTokens: input, OutputTokens: output}
	plain, err := json.Marshal(legacyEnvelope)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := f.sealer.SealWithAAD(plain, append([]byte("morde-task-model-response-v1\n"), identityJSON...))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(plain)
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_model_call_responses SET provider_endpoint=NULL,
provider_reported_model=NULL,response_ciphertext=$3,response_digest=$4 WHERE owner_id=$1 AND call_id=$2`,
		f.fence.InitiatorID, call.CallID, cipher, digest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `DELETE FROM task_step_details WHERE task_id=$1`, f.fence.TaskID); err != nil {
		t.Fatal(err)
	}
	wrong := firstKeyWrongStore(t, f)
	if err := wrong.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("wrong key authenticated an old model response: %v", err)
	}
	checkFirstKeyPreserved(t, f, 0)
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("correct key rejected the pre-00217 response: %v", err)
	}
	if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 1 || err != nil {
		t.Fatalf("authenticated pre-00217 response did not permit backfill: %d %v", n, err)
	}
	var after []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext FROM task_model_call_responses WHERE owner_id=$1 AND call_id=$2`,
		f.fence.InitiatorID, call.CallID).Scan(&after); err != nil || !bytes.Equal(cipher, after) {
		t.Fatalf("pre-00217 ciphertext changed: %v", err)
	}
}

func TestFirstKeyChecksEveryHistoricalModelResponse(t *testing.T) {
	for _, damageSecond := range []bool{false, true} {
		t.Run(fmt.Sprintf("damage_second_%t", damageSecond), func(t *testing.T) {
			f, firstCall := firstKeyHistoricalModelFixture(t)
			ctx := context.Background()
			var modelID, providerModel, endpoint, projectID string
			var personal bool
			var connectionVersion time.Time
			if err := f.store.pool.QueryRow(ctx, `SELECT model_id,provider_model,provider_endpoint,connection_version,project_id,personal_model
FROM task_model_call_responses WHERE owner_id=$1 AND call_id=$2`, f.fence.InitiatorID, firstCall.CallID).
				Scan(&modelID, &providerModel, &endpoint, &connectionVersion, &projectID, &personal); err != nil {
				t.Fatal(err)
			}
			fence := f.fence
			fence.AgentRootSessionID = fence.AgentSessionID
			fence.ThroughSequence++
			callID, err := app.DSHModelCallID(fence.TaskID, fence.AgentSessionID, fence.ThroughSequence)
			if err != nil {
				t.Fatal(err)
			}
			requestDigest := sha256.Sum256([]byte("synthetic second model request"))
			reservation := app.ModelCallReservation{Source: app.ModelCallTask, Task: &fence, OwnerID: fence.InitiatorID,
				ProjectID: projectID, PersonalModel: personal, ModelID: modelID, ProviderEndpoint: endpoint,
				ProviderModel: providerModel, ConnectionVersion: connectionVersion, CallID: callID, RequestDigest: requestDigest[:]}
			response := app.ModelResponse{Text: "synthetic second result", StopReason: "stop", ProviderReportedModel: "provider-snapshot-3",
				Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
			record, err := app.SealTaskModelResponse(f.sealer, reservation, response)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_call_ledger
(owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state,input_tokens,output_tokens,settled_at,personal_model)
VALUES($1,'task',$2,$3,$4,$5,$6,12,'settled',8,4,clock_timestamp(),$7)`,
				fence.InitiatorID, callID, requestDigest[:], modelID, providerModel, fence.TaskID, personal); err != nil {
				t.Fatal(err)
			}
			if damageSecond {
				record.Digest[0] ^= 1
			}
			if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_model_call_responses
(owner_id,source,call_id,task_id,task_owner_id,initiator_id,project_id,personal_model,agent_instance_id,agent_generation,
 agent_session_id,agent_root_session_id,lease_owner,lease_version,authorization_version,through_sequence,engine_version,
 profile_version,model_id,provider_endpoint,provider_model,provider_reported_model,connection_version,request_digest,response_ciphertext,response_digest)
SELECT owner_id,source,$3,task_id,task_owner_id,initiator_id,project_id,personal_model,agent_instance_id,agent_generation,
 agent_session_id,agent_root_session_id,lease_owner,lease_version,authorization_version,$4,engine_version,
 profile_version,model_id,provider_endpoint,provider_model,provider_reported_model,connection_version,$5,$6,$7
FROM task_model_call_responses WHERE owner_id=$1 AND call_id=$2`, fence.InitiatorID, firstCall.CallID,
				callID, fence.ThroughSequence, requestDigest[:], record.Ciphertext, record.Digest); err != nil {
				t.Fatal(err)
			}
			err = f.store.EnsureOperationResultSealerIdentity(ctx)
			if damageSecond {
				if domain.CodeOf(err) != domain.CodeInvalidState {
					t.Fatalf("damaged second response was ignored: %v", err)
				}
				checkFirstKeyPreserved(t, f, 0)
			} else if err != nil {
				t.Fatalf("two valid historical responses rejected: %v", err)
			}
		})
	}
}

func TestFirstKeyHistoricalModelIdentityLocksSourceRows(t *testing.T) {
	f, call := firstKeyHistoricalModelFixture(t)
	ctx := context.Background()
	blocker, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `UPDATE model_call_ledger SET input_tokens=input_tokens WHERE owner_id=$1 AND call_id=$2`,
		f.fence.InitiatorID, call.CallID); err != nil {
		t.Fatal(err)
	}
	blockedCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := f.store.EnsureOperationResultSealerIdentity(blockedCtx); err == nil {
		t.Fatal("first-key verification crossed a concurrent model ledger writer")
	}
	checkFirstKeyPreserved(t, f, 0)
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("verification did not resume after the writer finished: %v", err)
	}
}

func TestFirstKeyHistoricalProjectModelUsesTaskOwnerAndInitiator(t *testing.T) {
	f := newProjectWorkspaceModelFixture(t, false)
	if f.fence.OwnerID == f.fence.InitiatorID {
		t.Fatal("project fixture does not distinguish Task owner and model caller")
	}
	f.provider.response = &app.ModelResponse{Text: "synthetic project result", StopReason: "stop",
		ProviderReportedModel: "provider-snapshot-3", Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
	ctx := context.Background()
	if _, err := f.gateway.Complete(ctx, f.call); err != nil {
		t.Fatalf("settle shared-project model response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	aio, err := sealer.Seal([]byte("synthetic aio"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := sealer.Seal([]byte("synthetic runtime"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.project.store.pool.Exec(ctx, `UPDATE hosts SET aio_key_enc=$2,runtime_credential_enc=$3 WHERE id=$1`, f.hostID, aio, runtime); err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: "first-key-project-model", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	request, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	fixture := retentionFixture{store: f.project.store, sealer: sealer, fence: f.fence, call: call, request: request}
	resetFirstKeyFixture(t, fixture, false)
	if err := f.project.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("shared-project model identity rejected: %v", err)
	}
	if n, err := f.project.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 1 || err != nil {
		t.Fatalf("shared-project identity did not permit backfill: %d %v", n, err)
	}
}

func firstKeyHistoricalBudgetModelFixture(t *testing.T, through int64) (retentionFixture, app.ModelCallReservation) {
	t.Helper()
	f, preparation := taskModelBudgetPreparationFixture(t)
	ctx := context.Background()
	plan, err := f.store.PrepareTaskModelBudget(ctx, preparation)
	if err != nil {
		t.Fatalf("prepare real historical model budget: %v", err)
	}
	reservation := finalizeTestModelBudgetReservation(t, preparation, plan)
	if through > reservation.Task.ThroughSequence {
		advanceTaskModelResponseCheckpointForTest(t, f, *reservation.Task, through)
		fence := *reservation.Task
		fence.ThroughSequence = through
		reservation.Task = &fence
		reservation.DSHCallID, err = app.DSHModelCallID(fence.TaskID, fence.AgentSessionID, through)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.BeginModelCallDispatch(ctx, reservation); err != nil {
		t.Fatalf("dispatch real historical budgeted response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	response := app.ModelResponse{Text: "synthetic budgeted result", StopReason: "stop", ProviderReportedModel: "provider-snapshot-3",
		Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
	record, err := app.SealTaskModelResponse(sealer, reservation, response)
	if err != nil {
		t.Fatalf("seal real historical budgeted response: %v", err)
	}
	if err := f.store.SettleModelCall(ctx, app.ModelCallSettlement{Source: app.ModelCallTask,
		OwnerID: reservation.OwnerID, CallID: reservation.CallID, Usage: response.Usage,
		ProviderReportedModel: response.ProviderReportedModel, TaskCall: &reservation,
		ResponseCiphertext: record.Ciphertext, ResponseDigest: record.Digest}); err != nil {
		t.Fatalf("settle real historical budgeted response: %v", err)
	}
	call := app.ModelToolCall{CallID: "first-key-budgeted-model", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	stepID, request := commitToolEvidenceReadFixture(t, f.store, sealer, *reservation.Task, call,
		app.TaskStepDetailDocument{Object: "synthetic source", Result: "synthetic result"})
	fixture := retentionFixture{store: f.store, sealer: sealer, fence: *reservation.Task, stepID: stepID, call: call, request: request}
	resetFirstKeyFixture(t, fixture, true)
	return fixture, reservation
}

func TestFirstKeyHistoricalBudgetedModelIdentity(t *testing.T) {
	for _, name := range []string{"same-through", "different-through", "missing-budget-same-aad", "missing-budget-different-aad", "missing-response-endpoint",
		"changed-budget-digest", "changed-budget-endpoint", "changed-budget-usage", "unconsumed-budget"} {
		t.Run(name, func(t *testing.T) {
			through := int64(0)
			if name == "different-through" || name == "missing-budget-different-aad" {
				through = 7
			}
			f, reservation := firstKeyHistoricalBudgetModelFixture(t, through)
			ctx := context.Background()
			var query string
			switch name {
			case "missing-budget-same-aad", "missing-budget-different-aad":
				query = `DELETE FROM model_budget_preparations WHERE owner_id=$1 AND call_id=$2`
			case "missing-response-endpoint":
				query = `UPDATE task_model_call_responses SET provider_endpoint=NULL WHERE owner_id=$1 AND call_id=$2`
			case "changed-budget-digest":
				query = `UPDATE model_budget_preparations SET request_digest=set_byte(request_digest,0,get_byte(request_digest,0) # 1) WHERE owner_id=$1 AND call_id=$2`
			case "changed-budget-endpoint":
				query = `UPDATE model_budget_preparations SET endpoint='https://other.example/v1' WHERE owner_id=$1 AND call_id=$2`
			case "changed-budget-usage":
				query = `UPDATE model_call_ledger SET reserved_tokens=reserved_tokens+1 WHERE owner_id=$1 AND call_id=$2`
			case "unconsumed-budget":
				query = `UPDATE model_budget_preparations SET consumed_at=NULL WHERE owner_id=$1 AND call_id=$2`
			}
			if query != "" {
				if _, err := f.store.pool.Exec(ctx, query, reservation.OwnerID, reservation.CallID); err != nil {
					t.Fatal(err)
				}
			}
			err := f.store.EnsureOperationResultSealerIdentity(ctx)
			valid := name == "same-through" || name == "different-through" || name == "missing-budget-same-aad" || name == "missing-response-endpoint"
			if valid && err != nil || !valid && domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("budgeted model case %s: %v", name, err)
			}
			if valid {
				if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 1 || err != nil {
					t.Fatalf("valid budgeted model case %s could not backfill: %d %v", name, n, err)
				}
			} else {
				if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
					t.Fatalf("invalid budgeted model case %s allowed backfill: %d %v", name, n, err)
				}
				checkFirstKeyPreserved(t, f, 0)
			}
		})
	}
}

func firstKeyHistoricalRecoveryModelFixture(t *testing.T) (retentionFixture, app.ModelTaskFence) {
	t.Helper()
	f, failure, failedCall, failedFence := createTaskModelRecoveryNoDispatch(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `DROP TRIGGER test_recovery_reject_model_dispatch ON model_call_ledger`); err != nil {
		t.Fatal(err)
	}
	details, err := f.store.GetTask(ctx, failedFence.TaskID, f.ownerID)
	if err != nil {
		t.Fatal(err)
	}
	toolset := sha256.Sum256([]byte("synthetic recovery toolset"))
	intent, accepted, err := f.store.ScheduleTaskModelRecovery(ctx, app.TaskModelRecoveryCommand{
		Task: details.Task, Failure: failure, CheckpointThroughSequence: details.Task.CheckpointThroughSequence,
		CheckpointDigest: append([]byte(nil), details.Task.CheckpointDigest...), ToolsetDigest: toolset[:], Auto: true,
	})
	if err != nil || !accepted {
		t.Fatalf("schedule historical recovery: accepted=%t err=%v", accepted, err)
	}
	claimed, found, err := f.store.ClaimNextTask(ctx, "first-key-recovery", time.Minute)
	if err != nil || !found || claimed.ModelRecovery == nil {
		t.Fatalf("claim historical recovery: found=%t err=%v", found, err)
	}
	key, nonce := make([]byte, 32), make([]byte, 32)
	key[0], nonce[0] = 101, 102
	authenticator, err := app.NewAgentStopAuthenticator("revision-supervisor", key)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(f.store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	lease, replayed, err := instances.Start(ctx, app.AgentInstanceStart{Fence: app.AgentInstanceFence{
		TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID, AgentInstanceID: "first-key-recovery-agent",
		AgentSessionID: claimed.AgentSessionID, SupervisorID: "revision-supervisor", LeaseOwner: claimed.Lease.Owner,
		LeaseVersion: claimed.Lease.Version, AuthorizationVersion: claimed.Authorization.Version,
		EngineVersion: claimed.AgentEngineVersion, ProfileVersion: claimed.AgentProfileVersion,
	}, SupervisorNonce: nonce, LeaseDuration: 20 * time.Second})
	if err != nil || replayed {
		t.Fatalf("start historical recovery agent: replayed=%t err=%v", replayed, err)
	}
	if err := f.store.BeginTaskModelRecoveryAttempt(ctx, *claimed.ModelRecovery, lease.Fence); err != nil {
		t.Fatalf("start historical recovery attempt: %v", err)
	}
	fence := failedFence
	fence.AgentInstanceID, fence.AgentGeneration = lease.Fence.AgentInstanceID, lease.Fence.AgentGeneration
	fence.LeaseOwner, fence.LeaseVersion = lease.Fence.LeaseOwner, lease.Fence.LeaseVersion
	fence.AgentRootSessionID = fence.AgentSessionID
	fence.RecoveryCallID, fence.RecoveryDSHCallID = intent.RecoveryCallID, intent.RecoveryDSHCallID
	response := app.ModelResponse{Text: "synthetic recovered result", StopReason: "stop", ProviderReportedModel: "provider-snapshot-3",
		Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
	provider := &revisionProviderTest{response: &response}
	var connectionVersion time.Time
	if err := f.store.pool.QueryRow(ctx, `SELECT updated_at FROM model_connections WHERE id=$1`, failedCall.ModelID).Scan(&connectionVersion); err != nil {
		t.Fatal(err)
	}
	gateway, err := app.NewModelGatewayService(f.store, revisionModelResolverTest{version: connectionVersion}, provider)
	if err != nil {
		t.Fatal(err)
	}
	setTaskModelResponseSealer(t, gateway)
	recoveryCall := app.ModelCall{Source: app.ModelCallTask, Task: &fence, ModelID: failedCall.ModelID,
		CallID: intent.RecoveryDSHCallID, RawRequest: append([]byte(nil), failedCall.RawRequest...)}
	if _, err := gateway.Complete(ctx, recoveryCall); err != nil {
		t.Fatalf("settle real historical recovery response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: "first-key-recovered-model", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	stepID, request := commitToolEvidenceReadFixture(t, f.store, sealer, fence, call,
		app.TaskStepDetailDocument{Object: "synthetic source", Result: "synthetic result"})
	fixture := retentionFixture{store: f.store, sealer: sealer, fence: fence, stepID: stepID, call: call, request: request}
	resetFirstKeyFixture(t, fixture, true)
	return fixture, fence
}

func TestFirstKeyHistoricalRecoveryModelIdentity(t *testing.T) {
	for _, name := range []string{"valid", "missing-schedule", "changed-frame", "changed-revision", "changed-generation"} {
		t.Run(name, func(t *testing.T) {
			f, fence := firstKeyHistoricalRecoveryModelFixture(t)
			ctx := context.Background()
			var query string
			switch name {
			case "missing-schedule":
				query = `DELETE FROM task_model_recovery_schedules WHERE owner_id=$1 AND recovery_call_id=$2`
			case "changed-frame":
				query = `UPDATE task_model_recovery_schedules SET recovery_dsh_call_id='mdr_'||repeat('a',64) WHERE owner_id=$1 AND recovery_call_id=$2`
			case "changed-revision":
				query = `UPDATE task_model_recovery_schedules SET task_revision=task_revision+1 WHERE owner_id=$1 AND recovery_call_id=$2`
			case "changed-generation":
				query = `UPDATE task_model_recovery_schedules SET agent_generation=agent_generation+1 WHERE owner_id=$1 AND recovery_call_id=$2`
			}
			if query != "" {
				if _, err := f.store.pool.Exec(ctx, query, fence.OwnerID, fence.RecoveryCallID); err != nil {
					t.Fatal(err)
				}
			}
			err := f.store.EnsureOperationResultSealerIdentity(ctx)
			if name == "valid" {
				if err != nil {
					t.Fatalf("real recovery response rejected: %v", err)
				}
				if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 1 || err != nil {
					t.Fatalf("real recovery did not permit backfill: %d %v", n, err)
				}
				return
			}
			if domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("recovery case %s accepted: %v", name, err)
			}
			if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("invalid recovery case %s allowed backfill: %d %v", name, n, err)
			}
			checkFirstKeyPreserved(t, f, 0)
		})
	}
}

func TestFirstKeyHistoricalSecondRecoveryAttempt(t *testing.T) {
	for _, withBudget := range []bool{false, true} {
		t.Run(fmt.Sprintf("budget_%t", withBudget), func(t *testing.T) {
			f, fence := firstKeyHistoricalRecoveryModelFixture(t)
			ctx := context.Background()
			failedCall, err := app.DSHModelCallID(fence.TaskID, fence.AgentSessionID, fence.ThroughSequence)
			if err != nil {
				t.Fatal(err)
			}
			ledgerID, frameID, err := app.TaskModelRecoveryAttemptIDs(fence.TaskID, fence.TaskRevision, failedCall, fence.ThroughSequence, 2)
			if err != nil {
				t.Fatal(err)
			}
			var modelID, providerModel, endpoint, projectID string
			var personal bool
			var connectionVersion time.Time
			var oldDigest []byte
			if err := f.store.pool.QueryRow(ctx, `SELECT model_id,provider_model,provider_endpoint,connection_version,project_id,personal_model,request_digest
FROM task_model_call_responses WHERE owner_id=$1 AND call_id=$2`, fence.InitiatorID, fence.RecoveryCallID).
				Scan(&modelID, &providerModel, &endpoint, &connectionVersion, &projectID, &personal, &oldDigest); err != nil {
				t.Fatal(err)
			}
			oldCall := fence.RecoveryCallID
			fence.RecoveryCallID, fence.RecoveryDSHCallID = ledgerID, frameID
			reservation := app.ModelCallReservation{Source: app.ModelCallTask, Task: &fence, OwnerID: fence.InitiatorID,
				ProjectID: projectID, PersonalModel: personal, ModelID: modelID, ProviderEndpoint: endpoint,
				ProviderModel: providerModel, ConnectionVersion: connectionVersion, CallID: ledgerID, DSHCallID: frameID,
				RequestDigest: append([]byte(nil), oldDigest...)}
			reserved := int64(12)
			if withBudget {
				projection := sha256.Sum256([]byte("synthetic recovery budget projection"))
				reservation.BudgetPlanID, reservation.BudgetCallID = "plan-budget-recovery-2", "budget-call-recovery-2"
				reservation.BudgetRequestDigest = hex.EncodeToString(projection[:])
				reservation.RequestDigest, err = app.ModelBudgetFinalRequestDigest(reservation.BudgetRequestDigest, 256)
				if err != nil {
					t.Fatal(err)
				}
				reserved = 306
			}
			response := app.ModelResponse{Text: "synthetic second recovery", StopReason: "stop", ProviderReportedModel: "provider-snapshot-3",
				Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
			record, err := app.SealTaskModelResponse(f.sealer, reservation, response)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_call_ledger
(owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state,input_tokens,output_tokens,settled_at,personal_model)
VALUES($1,'task',$2,$3,$4,$5,$6,$7,'settled',8,4,clock_timestamp(),$8)`, fence.InitiatorID, ledgerID,
				reservation.RequestDigest, modelID, providerModel, fence.TaskID, reserved, personal); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_model_call_responses
(owner_id,source,call_id,task_id,task_owner_id,initiator_id,project_id,personal_model,agent_instance_id,agent_generation,
 agent_session_id,agent_root_session_id,lease_owner,lease_version,authorization_version,through_sequence,engine_version,
 profile_version,model_id,provider_endpoint,provider_model,provider_reported_model,connection_version,request_digest,response_ciphertext,response_digest)
SELECT owner_id,source,$3,task_id,task_owner_id,initiator_id,project_id,personal_model,agent_instance_id,agent_generation,
 agent_session_id,agent_root_session_id,lease_owner,lease_version,authorization_version,through_sequence,engine_version,
 profile_version,model_id,provider_endpoint,provider_model,provider_reported_model,connection_version,$4,$5,$6
FROM task_model_call_responses WHERE owner_id=$1 AND call_id=$2`, fence.InitiatorID, oldCall, ledgerID,
				reservation.RequestDigest, record.Ciphertext, record.Digest); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.pool.Exec(ctx, `UPDATE task_model_recovery_schedules SET attempt=2,recovery_call_id=$3,recovery_dsh_call_id=$4
WHERE owner_id=$1 AND recovery_call_id=$2`, fence.OwnerID, oldCall, ledgerID, frameID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.pool.Exec(ctx, `DELETE FROM task_model_call_responses WHERE owner_id=$1 AND call_id=$2`, fence.InitiatorID, oldCall); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.pool.Exec(ctx, `DELETE FROM model_call_ledger WHERE owner_id=$1 AND call_id=$2`, fence.InitiatorID, oldCall); err != nil {
				t.Fatal(err)
			}
			if withBudget {
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_budget_preparations
(owner_id,source,call_id,task_id,task_revision,lease_owner,lease_version,agent_instance_id,agent_generation,
 agent_session_id,agent_root_session_id,authorization_version,engine_version,profile_version,through_sequence,turn,step,
 plan_id,budget_call_id,dsh_call_id,request_digest,model_id,provider,provider_model,endpoint,connection_version,
 capability_version,stage,strategy_version,model_max_output_tokens,context_window_tokens,context_input_upper_bound_tokens,
 context_safety_margin_tokens,goal_tokens,minimum_tokens,safe_tokens,send_tokens,input_reserved_tokens,prepared_at,expires_at,consumed_at)
VALUES($1,'task',$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,0,0,$15,$16,$17,$18,$19,'synthetic',$20,$21,$22,
 'catalog-test-v1','short_answer','test-v1',8192,32768,50,0,256,16,512,256,50,statement_timestamp(),
 statement_timestamp()+interval '5 minutes',statement_timestamp())`, fence.InitiatorID, ledgerID, fence.TaskID,
					fence.TaskRevision, fence.LeaseOwner, fence.LeaseVersion, fence.AgentInstanceID, fence.AgentGeneration,
					fence.AgentSessionID, fence.AgentRootSessionID, fence.AuthorizationVersion, fence.EngineVersion, fence.ProfileVersion,
					fence.ThroughSequence, reservation.BudgetPlanID, reservation.BudgetCallID, frameID, reservation.RequestDigest,
					modelID, providerModel, endpoint, connectionVersion); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
				t.Fatalf("authenticated second recovery attempt rejected: %v", err)
			}
			if n, err := f.store.BackfillLegacyMCPOperationResults(ctx, 1); n != 1 || err != nil {
				t.Fatalf("authenticated second recovery did not permit backfill: %d %v", n, err)
			}
		})
	}
}

func TestFirstKeyRejectsTamperedHistoricalModelLease(t *testing.T) {
	f, call := firstKeyHistoricalModelFixture(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_model_call_responses SET lease_owner='forged-lease' WHERE owner_id=$1 AND call_id=$2`, f.fence.InitiatorID, call.CallID); err != nil {
		t.Fatal(err)
	}
	err := f.store.EnsureOperationResultSealerIdentity(ctx)
	t.Logf("tampered_model_lease_rejected=%t", err != nil)
	if domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("historical response with tampered lease accepted: %v", err)
	}
	checkFirstKeyPreserved(t, f, 0)
}
