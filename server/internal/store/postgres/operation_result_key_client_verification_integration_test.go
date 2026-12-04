package postgres

import (
	"context"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/workspace"
)

func clientKeyIOSFixture(t *testing.T) *Store {
	t.Helper()
	store, pool := newTemporaryStore(t)
	owner := createPreRetirementTestUser(t, store, 8, 20000, 40000)
	id := createTestClientInstallation(t, pool, owner.ID, nil)
	if _, err := pool.Exec(context.Background(), `UPDATE client_installations SET platform='ios' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := store.ServiceInstanceID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewIOSPushService(store, sealer, &testIOSPushProvider{}, app.IOSPushSandbox, instance)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{Kind: identity.KindClient, Role: identity.RoleUser, UserID: owner.ID, ClientInstallationID: id}
	if err := service.Register(context.Background(), principal, strings.Repeat("ab", 32), app.IOSPushSandbox); err != nil {
		t.Fatal(err)
	}
	return store
}

func clientKeySummaryFixture(t *testing.T) *Store {
	t.Helper()
	f := newRouteActionsTestFixture(t)
	createRouteTaskWithSummary(t, f, "synthetic summary", func(prior, _ app.ConversationRouteClaim) []app.ConversationSummarySource {
		return []app.ConversationSummarySource{conversationSummaryMessageSource(prior.Message.ID, prior.Message.Content, prior.Message.Sequence)}
	})
	return f.store
}

func clientKeyCaptureFixture(t *testing.T) *Store {
	t.Helper()
	f := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "client-key-output", true)
	ctx := context.Background()
	var wid string
	var version int64
	if err := f.route.store.pool.QueryRow(ctx, `SELECT workspace_id,binding_version FROM workspace_bindings WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, f.host.ID, f.task.OwnerID).Scan(&wid, &version); err != nil {
		t.Fatal(err)
	}
	w, err := f.route.store.GetWorkspace(ctx, wid)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.route.store.GetWorkspaceBinding(ctx, f.host.ID, wid)
	if err != nil {
		t.Fatal(err)
	}
	if b.State == workspace.BindingPreparing {
		b, err = f.route.store.TransitionWorkspaceBinding(ctx, f.host.ID, wid, b.BindingVersion, workspace.BindingPreparing, workspace.BindingActive, w.Revision, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5 WHERE id=$1`, f.task.ID, wid, f.task.OwnerID, w.Revision, hashBytes("client key fixture")); err != nil {
		t.Fatal(err)
	}
	loaded, err := f.route.store.GetTask(ctx, f.task.ID, f.task.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	current := loaded.Task
	step, operation := createTerminalShellOutputCaptureExecution(t, f, current, "call_client_key_capture", wid, b.BindingVersion, w.Revision)
	identityValue := app.TaskStepOutputCaptureIdentity{OwnerID: current.OwnerID, TaskID: current.ID, AuthorizationVersion: current.Authorization.Version,
		TaskRevision: *current.CurrentRevision, WorkspaceID: wid, WorkspaceBindingVersion: b.BindingVersion, WorkspaceViewID: "v" + strings.Repeat("a", 64),
		WorkspaceCheckpointRevision: w.Revision, StepID: step, CallID: "call_client_key_capture", OperationID: operation.ID}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	record, err := app.SealTaskStepOutputCapture(sealer, identityValue, []byte(strings.Repeat("x", app.TaskStepOutputCapturePageBytes+1)), []byte("stderr"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.route.store.SaveTaskStepOutputCapture(ctx, record); err != nil {
		t.Fatal(err)
	}
	return f.route.store
}

func TestClientHistoricalKeyVerification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture func(*testing.T) *Store
		expire  string
		tampers []string
	}{
		{name: "ios", fixture: clientKeyIOSFixture, tampers: []string{
			`UPDATE ios_push_devices SET environment='production'`,
			`UPDATE ios_push_devices SET token_sha256=set_byte(token_sha256,0,get_byte(token_sha256,0) # 1)`,
			`UPDATE ios_push_devices SET token_ciphertext=set_byte(token_ciphertext,12,get_byte(token_ciphertext,12) # 1)`,
		}},
		{name: "summary", fixture: clientKeySummaryFixture,
			expire: `UPDATE conversation_summary_versions SET state='invalid',invalid_reason='test',invalidated_at=clock_timestamp()`,
			tampers: []string{
				`UPDATE conversation_summary_versions SET authorization_version=authorization_version+1`,
				`UPDATE conversation_summary_versions SET summary_digest=set_byte(summary_digest,0,get_byte(summary_digest,0) # 1)`,
				`DELETE FROM conversation_summary_sources`,
			}},
		{name: "capture", fixture: clientKeyCaptureFixture,
			expire: `WITH stamp AS (SELECT clock_timestamp() AS now) UPDATE task_step_output_captures SET created_at=stamp.now-interval '25 hours',expires_at=stamp.now-interval '1 hour' FROM stamp`,
			tampers: []string{
				`UPDATE task_step_output_captures SET workspace_view_id='v'||repeat('b',64)`,
				`UPDATE task_step_output_capture_pages SET page_sha256=set_byte(page_sha256,0,get_byte(page_sha256,0) # 1)`,
				`DELETE FROM task_step_output_capture_pages WHERE page_index=1`,
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.fixture(t)
			ctx := context.Background()
			if tc.expire != "" {
				if _, err := store.pool.Exec(ctx, tc.expire); err != nil {
					t.Fatal(err)
				}
			}
			verify := func(target *Store, mutation string) (int, error) {
				t.Helper()
				tx, err := target.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if mutation != "" {
					if _, err := tx.Exec(ctx, mutation); err != nil {
						t.Fatal(err)
					}
				}
				return target.verifyHistoricalClientKey(ctx, tx)
			}
			count, err := verify(store, "")
			if err != nil || count < 1 {
				t.Fatalf("correct historical key anchors=%d err=%v", count, err)
			}
			wrongKey, err := app.NewSealer(bytesOf(32, 9))
			if err != nil {
				t.Fatal(err)
			}
			wrong := New(store.pool)
			if err := wrong.SetOperationResultSealer(wrongKey); err != nil {
				t.Fatal(err)
			}
			if _, err := verify(wrong, ""); err == nil {
				t.Fatal("wrong key accepted")
			}
			for _, mutation := range tc.tampers {
				if _, err := verify(store, mutation); err == nil {
					t.Fatalf("changed identity, digest, ciphertext or missing proof accepted: %s", mutation)
				}
			}
			if after, err := verify(store, ""); err != nil || after != count {
				t.Fatalf("verification changed retained data: count=%d err=%v", after, err)
			}
		})
	}
}
