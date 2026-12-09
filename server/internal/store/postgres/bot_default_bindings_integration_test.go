package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

func TestDefaultBotConcurrentConversationsShareOneIdentity(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	owner := createPreRetirementTestUser(t, store, 2, 2000, 4096)
	const count = 8
	ids := make([]string, count)
	for i := range ids {
		ids[i] = mustID(t, domain.NewConversationID)
	}
	start := make(chan struct{})
	errors := make(chan error, count)
	var group sync.WaitGroup
	for _, id := range ids {
		id := id
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			digest := sha256.Sum256([]byte(id))
			_, _, err := store.CreateConversation(ctx, conversation.Conversation{ID: id, OwnerID: owner.ID},
				app.IdempotencyRecord{OwnerID: owner.ID, Operation: "conversation.create", Key: "bot-concurrent-" + id,
					RequestHash: digest[:], ResourceID: id})
			errors <- err
		}()
	}
	close(start)
	group.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatalf("concurrent conversation creation: %v", err)
		}
	}
	var defaults, bindings, distinctBots int
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM bot_profiles WHERE owner_id=$1 AND scope_key='' AND is_default),
(SELECT count(*) FROM conversation_bot_bindings WHERE owner_id=$1),
(SELECT count(DISTINCT bot_id) FROM conversation_bot_bindings WHERE owner_id=$1)`, owner.ID).
		Scan(&defaults, &bindings, &distinctBots); err != nil || defaults != 1 || bindings != count || distinctBots != 1 {
		t.Fatalf("concurrent defaults=%d bindings=%d bots=%d err=%v", defaults, bindings, distinctBots, err)
	}
}

func TestDefaultBotConcurrentPersonalAndProjectConversations(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	owner := createPreRetirementTestUser(t, store, 2, 2000, 4096)
	projectValue := createProjectStoreFixture(t, ctx, store, owner.ID, "Parallel project", "Concurrent conversation creation", "parallel-bot-scope-001")
	const count = 12
	start := make(chan struct{})
	errs := make(chan error, count)
	var group sync.WaitGroup
	for i := 0; i < count; i++ {
		id := mustID(t, domain.NewConversationID)
		isProject := i%2 == 0
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			digest := sha256.Sum256([]byte(id))
			value := conversation.Conversation{ID: id, OwnerID: owner.ID}
			key := app.IdempotencyRecord{OwnerID: owner.ID, Operation: "conversation.create", Key: "bot-mixed-" + id,
				RequestHash: digest[:], ResourceID: id}
			var err error
			if isProject {
				value.ProjectID = projectValue.ID
				key.Operation = "project_conversation.create"
				_, _, err = store.CreateProjectConversation(ctx, owner.ID, value, key)
			} else {
				_, _, err = store.CreateConversation(ctx, value, key)
			}
			errs <- err
		}()
	}
	close(start)
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("mixed conversation creation: %v", err)
		}
	}
	var personal, project, bots int
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM conversation_bot_bindings WHERE owner_id=$1 AND scope_key=''),
(SELECT count(*) FROM conversation_bot_bindings WHERE owner_id=$1 AND scope_key=$2),
(SELECT count(*) FROM bot_profiles WHERE owner_id=$1 AND scope_key IN ('',$2) AND is_default)`, owner.ID, projectValue.ID).
		Scan(&personal, &project, &bots); err != nil || personal != count/2 || project != count/2 || bots != 2 {
		t.Fatalf("mixed defaults: personal=%d project=%d bots=%d err=%v", personal, project, bots, err)
	}
}

func TestDefaultBotConcurrentPersonalHistoryImports(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	owner := createTestUser(t, store, 2, 2000, 4096)
	principal := createPersonalReadSessionPrincipal(t, store, owner.ID)
	const count = 8
	start := make(chan struct{})
	errs := make(chan error, count)
	var group sync.WaitGroup
	for i := 0; i < count; i++ {
		i := i
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			input := conversation.HistoryImport{SourceID: "test-export", DeviceAccountID: "device-account-1",
				SourceConversationID: fmt.Sprintf("source-chat-%d", i), Title: "Imported",
				Messages: []conversation.HistoryMessage{{SourceMessageID: "source-message-1", Role: conversation.RoleUser, Content: "question"}}}
			_, err := store.ImportPersonalHistory(ctx, principal, input)
			errs <- err
		}()
	}
	close(start)
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent history import: %v", err)
		}
	}
	var conversations, defaults, bindings int
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM conversations WHERE owner_id=$1 AND source_kind='history_import'),
(SELECT count(*) FROM bot_profiles WHERE owner_id=$1 AND scope_key='' AND is_default),
(SELECT count(*) FROM conversation_bot_bindings WHERE owner_id=$1)`, owner.ID).
		Scan(&conversations, &defaults, &bindings); err != nil || conversations != count || defaults != 1 || bindings != count {
		t.Fatalf("history defaults: conversations=%d defaults=%d bindings=%d err=%v", conversations, defaults, bindings, err)
	}
}

func TestDefaultBotMixedScheduleHistoryAndConversationCreation(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	principal := identity.Principal{UserID: owner.ID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: testSessionTokenID(owner.ID)}
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	timing := schedule.Timing{Kind: schedule.TimingOnce, RunAt: time.Now().UTC().Add(-2 * time.Second).Truncate(time.Second).Format(time.RFC3339), TimeZone: "UTC"}
	const perKind = 4
	commits := make([]app.ScheduleOccurrenceCommit, perKind)
	for i := range commits {
		value, _ := createPostgresSchedule(t, ctx, store, owner.ID, hostValue.ID, timing, schedule.MisfireRunOnce, nil)
		next, err := schedule.FirstOccurrence(timing, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		commits[i] = app.ScheduleOccurrenceCommit{ScheduleID: value.ID, OwnerID: owner.ID,
			ExpectedVersion: value.Version, ExpectedEpoch: value.ExecutionEpoch,
			Occurrence: schedule.Occurrence{Key: next.Key, ScheduledAt: next.ScheduledAt, CheckAt: next.CheckAt, Status: schedule.RunQueued}}
	}
	start := make(chan struct{})
	errs := make(chan error, perKind*3)
	var group sync.WaitGroup
	for i := 0; i < perKind; i++ {
		i := i
		id := mustID(t, domain.NewConversationID)
		for kind := 0; kind < 3; kind++ {
			kind := kind
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				var err error
				switch kind {
				case 0:
					_, committed, commitErr := store.CommitScheduleOccurrence(ctx, commits[i])
					if commitErr == nil && !committed {
						commitErr = fmt.Errorf("schedule was not committed")
					}
					err = commitErr
				case 1:
					input := conversation.HistoryImport{SourceID: "test-export", DeviceAccountID: "device-account-1",
						SourceConversationID: fmt.Sprintf("mixed-source-%d", i), Title: "Imported",
						Messages: []conversation.HistoryMessage{{SourceMessageID: "source-message-1", Role: conversation.RoleUser, Content: "question"}}}
					_, err = store.ImportPersonalHistory(ctx, principal, input)
				default:
					digest := sha256.Sum256([]byte(id))
					_, _, err = store.CreateConversation(ctx, conversation.Conversation{ID: id, OwnerID: owner.ID},
						app.IdempotencyRecord{OwnerID: owner.ID, Operation: "conversation.create", Key: "bot-mixed-" + id,
							RequestHash: digest[:], ResourceID: id})
				}
				errs <- err
			}()
		}
	}
	close(start)
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("mixed schedule/import/conversation creation: %v", err)
		}
	}
	var conversations, defaults, bindings int
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM conversations WHERE owner_id=$1),
(SELECT count(*) FROM bot_profiles WHERE owner_id=$1 AND scope_key='' AND is_default),
(SELECT count(*) FROM conversation_bot_bindings WHERE owner_id=$1)`, owner.ID).
		Scan(&conversations, &defaults, &bindings); err != nil || conversations != perKind*3 || defaults != 1 || bindings != perKind*3 {
		t.Fatalf("mixed creation: conversations=%d defaults=%d bindings=%d err=%v", conversations, defaults, bindings, err)
	}
}

func TestConversationOwnerLockMigrationUpAndDown(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	assertLock := func(want string) {
		t.Helper()
		var definition string
		if err := pool.QueryRow(ctx, `SELECT pg_get_functiondef('lock_conversation_owner_before_insert()'::regprocedure)`).Scan(&definition); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(definition, want) {
			t.Fatalf("owner trigger does not contain %q", want)
		}
	}
	assertLock("FOR NO KEY UPDATE")
	provider, closeProvider, err := newMigrationProvider(store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 349); err != nil {
		t.Fatalf("roll back conversation owner lock migration: %v", err)
	}
	assertLock("FOR UPDATE")
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("reapply conversation owner lock migration: %v", err)
	}
	assertLock("FOR NO KEY UPDATE")
}

func TestDefaultBotBindingsKeepTaskConfigAndRejectDisabledBot(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	var defaultBot, approval string
	err := f.store.pool.QueryRow(ctx, `SELECT b.id,v.approval_mode FROM conversation_bot_bindings binding
JOIN bot_profiles b ON b.id=binding.bot_id JOIN bot_profile_versions v ON v.bot_id=b.id AND v.version=b.current_version
WHERE binding.conversation_id=$1 AND binding.owner_id=$2 AND b.is_default`, f.conversation.ID, f.ownerID).
		Scan(&defaultBot, &approval)
	if err != nil || approval != "ask" {
		t.Fatalf("default conversation Bot or ask configuration is missing: %q, %v", approval, err)
	}
	otherConversation := createMainConversationForTest(t, f.store, f.ownerID)
	var sameBot string
	if err := f.store.pool.QueryRow(ctx, `SELECT bot_id FROM conversation_bot_bindings WHERE conversation_id=$1`,
		otherConversation.ID).Scan(&sameBot); err != nil || sameBot != defaultBot {
		t.Fatalf("same owner received a different default Bot: %q, %v", sameBot, err)
	}
	otherOwner := createPreRetirementTestUser(t, f.store, 2, 2000, 4096)
	otherUserConversation := createMainConversationForTest(t, f.store, otherOwner.ID)
	var otherBot string
	if err := f.store.pool.QueryRow(ctx, `SELECT bot_id FROM conversation_bot_bindings WHERE conversation_id=$1`,
		otherUserConversation.ID).Scan(&otherBot); err != nil || otherBot == defaultBot {
		t.Fatalf("different owner shared a default Bot: %q, %v", otherBot, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_bot_bindings SET bot_id=$2 WHERE conversation_id=$1`,
		otherUserConversation.ID, defaultBot); err == nil {
		t.Fatal("database accepted a cross-account Bot binding")
	}
	projectValue := createProjectStoreFixture(t, ctx, f.store, f.ownerID, "Bot scope", "Scoped Bot test", "bot-scope-project-001")
	projectConversationID := mustID(t, domain.NewConversationID)
	hash := sha256.Sum256([]byte("bot-scope-conversation-001"))
	projectConversation, _, err := f.store.CreateProjectConversation(ctx, f.ownerID,
		conversation.Conversation{ID: projectConversationID, OwnerID: f.ownerID, ProjectID: projectValue.ID},
		app.IdempotencyRecord{OwnerID: f.ownerID, Operation: "project_conversation.create",
			Key: "bot-scope-conversation-001", RequestHash: hash[:], ResourceID: projectConversationID})
	if err != nil {
		t.Fatal(err)
	}
	var projectBot string
	if err := f.store.pool.QueryRow(ctx, `SELECT bot_id FROM conversation_bot_bindings WHERE conversation_id=$1`,
		projectConversation.ID).Scan(&projectBot); err != nil || projectBot == defaultBot {
		t.Fatalf("project conversation shared the personal Bot: %q, %v", projectBot, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_bot_bindings SET bot_id=$2 WHERE conversation_id=$1`,
		projectConversation.ID, defaultBot); err == nil {
		t.Fatal("database accepted a cross-project Bot binding")
	}
	first := createConversationRouteActionTask(t, f, "bot-version-task-001", "first independent task")
	var firstVersion int64
	if err := f.store.pool.QueryRow(ctx, `SELECT profile_version FROM task_bot_bindings WHERE task_id=$1 AND bot_id=$2`,
		first, defaultBot).Scan(&firstVersion); err != nil || firstVersion != 1 {
		t.Fatalf("first Task Bot version = %d, %v", firstVersion, err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO bot_profile_versions(bot_id,version,display_name,created_by)
VALUES ($1,2,'Test configuration',$2)`, defaultBot, f.ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE bot_profiles SET current_version=2 WHERE id=$1`, defaultBot); err != nil {
		t.Fatal(err)
	}
	second := createConversationRouteActionTask(t, f, "bot-version-task-002", "second independent task")
	var secondVersion int64
	if err := f.store.pool.QueryRow(ctx, `SELECT profile_version FROM task_bot_bindings WHERE task_id=$1 AND bot_id=$2`,
		second, defaultBot).Scan(&secondVersion); err != nil || secondVersion != 2 {
		t.Fatalf("second Task Bot version = %d, %v", secondVersion, err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT profile_version FROM task_bot_bindings WHERE task_id=$1`, first).Scan(&firstVersion); err != nil || firstVersion != 1 {
		t.Fatalf("existing Task configuration was overwritten: %d, %v", firstVersion, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE bot_profiles SET state='disabled' WHERE id=$1`, defaultBot); err != nil {
		t.Fatal(err)
	}
	claim := f.receive(t, "bot-disabled-task-003", "third independent task", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("disabled Bot accepted a new Task: %v", err)
	}
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_bot_bindings WHERE conversation_id=$1`, f.conversation.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("disabled Task creation changed prior bindings: count=%d, err=%v", count, err)
	}
	claimed, found, err := f.store.ClaimNextTask(ctx, "bot-disabled-existing-worker", time.Minute)
	if err != nil || !found || (claimed.ID != first && claimed.ID != second) {
		t.Fatalf("disabled Bot prevented a previously accepted Task from continuing: id=%s found=%t err=%v", claimed.ID, found, err)
	}
}

func TestDefaultBotMigrationBackfillsExistingTaskStates(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	running := createConversationRouteActionTask(t, f, "bot-migration-running-001", "running task")
	claimed, found, err := f.store.ClaimNextTask(ctx, "bot-migration-worker", time.Minute)
	if err != nil || !found || claimed.ID != running {
		t.Fatalf("prepare running Task: found=%t, err=%v", found, err)
	}
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	queued := creator.createTask(t, f.ownerID, "queued task")
	waiting := creator.createTask(t, f.ownerID, "waiting task")
	completed := creator.createTask(t, f.ownerID, "completed task")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='waiting_user',waiting_reason='clarification_required' WHERE id=$1`, waiting.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='completed',result='saved result',finished_at=clock_timestamp() WHERE id=$1`, completed.ID); err != nil {
		t.Fatal(err)
	}
	provider, closeProvider, err := newMigrationProvider(f.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 347); err != nil {
		t.Fatalf("restore schema before default Bot migration: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("backfill default Bot identities: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("replaying migrations is not idempotent: %v", err)
	}
	for id, expected := range map[string]task.Status{
		running: task.StatusRunning, queued.ID: task.StatusQueued, waiting.ID: task.StatusWaitingUser, completed.ID: task.StatusCompleted,
	} {
		var status, contract string
		var version int64
		err := f.store.pool.QueryRow(ctx, `SELECT t.status,b.execution_contract,b.profile_version FROM tasks t
JOIN task_bot_bindings b ON b.task_id=t.id AND b.owner_id=t.owner_id AND b.conversation_id=t.conversation_id
WHERE t.id=$1`, id).Scan(&status, &contract, &version)
		if err != nil || status != string(expected) || contract != "legacy" || version != 1 {
			t.Fatalf("Task %s changed during Bot backfill: status=%s contract=%s version=%d err=%v", id, status, contract, version, err)
		}
	}
	var defaultCount, bindingCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM bot_profiles WHERE owner_id=$1 AND scope_key='' AND is_default),
(SELECT count(*) FROM conversation_bot_bindings WHERE conversation_id=$2 AND owner_id=$1)`,
		f.ownerID, f.conversation.ID).Scan(&defaultCount, &bindingCount); err != nil || defaultCount != 1 || bindingCount != 1 {
		t.Fatalf("backfill duplicated or omitted the default binding: defaults=%d bindings=%d err=%v", defaultCount, bindingCount, err)
	}
	_, err = f.store.GetConversation(ctx, f.conversation.ID, f.ownerID)
	if err != nil {
		t.Fatalf("existing conversation became inaccessible: %v", err)
	}
}
