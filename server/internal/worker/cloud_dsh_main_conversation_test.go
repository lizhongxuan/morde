package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type mainConversationCheckpointStoreStub struct {
	head      app.ConversationMainAgentCheckpointHead
	page      app.StoredConversationMainAgentCheckpoint
	claim     app.ConversationRouteClaim
	turnInput *app.StoredConversationMainAgentTurnInput
}

func (s *mainConversationCheckpointStoreStub) BindConversationMainAgentTurnInput(_ context.Context,
	_ app.ConversationRouteClaim, candidate app.StoredConversationMainAgentTurnInput) (app.StoredConversationMainAgentTurnInput, error) {
	if s.turnInput == nil {
		stored := candidate
		s.turnInput = &stored
	}
	return *s.turnInput, nil
}

func (s *mainConversationCheckpointStoreStub) SaveConversationMainAgentCheckpoint(_ context.Context,
	claim app.ConversationRouteClaim, page app.StoredConversationMainAgentCheckpoint) (bool, error) {
	if s.claim.Message.ID != "" && s.claim.Message.ID != claim.Message.ID {
		return false, errors.New("main Agent checkpoint claim changed")
	}
	s.claim, s.page = claim, page
	s.head = app.ConversationMainAgentCheckpointHead{Through: page.Through, Digest: append([]byte(nil), page.Digest...)}
	return false, nil
}

func (s *mainConversationCheckpointStoreStub) ReadConversationMainAgentCheckpointHead(context.Context,
	app.ConversationRouteClaim, app.ConversationMainAgentIdentity) (app.ConversationMainAgentCheckpointHead, error) {
	if len(s.head.Digest) != 0 {
		return s.head, nil
	}
	return app.ConversationMainAgentCheckpointHead{Through: -1}, nil
}

func (s *mainConversationCheckpointStoreStub) ReadConversationMainAgentCheckpointPage(context.Context,
	app.ConversationRouteClaim, app.ConversationMainAgentIdentity, int64, int64, []byte) (app.StoredConversationMainAgentCheckpoint, error) {
	return s.page, nil
}

type mainAgentCompactionStoreStub struct {
	app.ConversationSummaryStore
	head        app.ConversationSummaryHead
	operation   app.ConversationSummaryOperation
	checkpoints []app.ConversationSummaryCheckpoint
	finalized   []int64
}

func (s *mainAgentCompactionStoreStub) ReadConversationSummaryHeadForIdentity(_ context.Context,
	_ app.ConversationRouteClaim, identity app.ConversationSummaryIdentity) (app.ConversationSummaryHead, error) {
	return app.ConversationSummaryHead{Identity: identity, Version: s.head.Version}, nil
}

func (s *mainAgentCompactionStoreStub) ClaimConversationSummaryOperation(_ context.Context,
	command app.ClaimConversationSummaryOperation) (app.ConversationSummaryOperation, bool, error) {
	s.operation = app.ConversationSummaryOperation{Identity: command.Identity, OperationID: command.OperationID,
		InputSHA256: append([]byte(nil), command.InputSHA256...), BaselineVersion: command.BaselineVersion,
		State: "claimed", LeaseOwner: command.LeaseOwner, LeaseVersion: 1, CheckpointThrough: -1}
	return s.operation, false, nil
}

func (s *mainAgentCompactionStoreStub) SaveConversationSummaryCheckpoint(_ context.Context,
	checkpoint app.ConversationSummaryCheckpoint) (bool, error) {
	s.checkpoints = append(s.checkpoints, checkpoint)
	s.operation.State, s.operation.CheckpointSessionID = "checkpointed", checkpoint.SessionID
	s.operation.CheckpointThrough = checkpoint.Through
	s.operation.CheckpointSHA256 = append([]byte(nil), checkpoint.SHA256...)
	return false, nil
}

func (s *mainAgentCompactionStoreStub) FinalizeAppliedConversationMainAgentCompaction(_ context.Context,
	_ app.ConversationRouteClaim, _ app.ConversationSummaryIdentity, _ string, through int64) (bool, error) {
	s.finalized = append(s.finalized, through)
	return s.operation.State == "checkpointed" && through > s.operation.CheckpointThrough, nil
}

type mainConversationRuntimeStub struct {
	frames     []cloudDSHMainConversationFrame
	start      map[string]any
	identity   app.ConversationMainAgentIdentity
	writeCalls int
	writes     []map[string]any
	stopCalls  int
	throughSeq int64
}

func (r *mainConversationRuntimeStub) StartMainConversation(_ context.Context, _ app.ConversationRouteClaim,
	identity app.ConversationMainAgentIdentity, start map[string]any) (cloudDSHMainConversationStream, error) {
	r.identity, r.start = identity, start
	return &mainConversationStreamStub{frames: r.frames, through: r.throughSeq}, nil
}

func (r *mainConversationRuntimeStub) WriteMainConversationFrame(_ context.Context, _ app.ConversationMainAgentIdentity,
	_ int64, frame map[string]any) error {
	r.writeCalls++
	r.writes = append(r.writes, frame)
	return nil
}

func (r *mainConversationRuntimeStub) StopMainConversation(context.Context, app.ConversationMainAgentIdentity, int64) error {
	r.stopCalls++
	return nil
}

type mainConversationStreamStub struct {
	frames  []cloudDSHMainConversationFrame
	index   int
	through int64
}

func (s *mainConversationStreamStub) read(context.Context) (cloudDSHMainConversationFrame, error) {
	if s.index >= len(s.frames) {
		return cloudDSHMainConversationFrame{}, errors.New("main Agent stream ended")
	}
	frame := s.frames[s.index]
	s.index++
	return frame, nil
}

func (s *mainConversationStreamStub) runtimeSequence() int64 { return 1 }

type mainConversationRuntimeManagerStub struct {
	runtime *mainConversationRuntimeStub
	calls   int
}

func (m *mainConversationRuntimeManagerStub) Acquire(context.Context, string, string) (cloudDSHMainConversationRuntime, error) {
	m.calls++
	return m.runtime, nil
}

func TestCloudDSHMainAgentCompactionOperationIDUsesFullBase36Suffix(t *testing.T) {
	claim, _ := coordinatorTestClaimAndContext()
	claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	claim.MainAgentSessionLeaseVersion = 1
	identity := cloudDSHMainAgentIdentityForClaim(claim)
	seen := make(map[string]struct{}, 512)
	containsLetter := false
	for index := 0; index < 512; index++ {
		claim.Message.ID = "m" + strings.Repeat("0", 6) + string(rune('0'+index%10))
		claim.Authorization.Version = int64(index + 1)
		operationID, inputDigest, err := cloudDSHMainAgentCompactionOperation(claim, identity, "p1234567", int64(index), json.RawMessage(`{"messages":[]}`))
		if err != nil || !domain.ValidOperationID(operationID) || len(inputDigest) != sha256.Size {
			t.Fatalf("compaction operation %d = %q digest=%d err=%v", index, operationID, len(inputDigest), err)
		}
		if _, exists := seen[operationID]; exists {
			t.Fatalf("distinct compaction identities produced duplicate operation ID %q", operationID)
		}
		seen[operationID] = struct{}{}
		for _, character := range operationID[1:] {
			if character >= 'a' && character <= 'z' {
				containsLetter = true
			}
		}
	}
	if !containsLetter {
		t.Fatal("operation ID suffix did not use the full base36 alphabet")
	}
}

func TestCloudDSHMainConversationUsesStableSessionAndFencedCurrentMessage(t *testing.T) {
	claim, value := coordinatorTestClaimAndContext()
	claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	claim.MainAgentSessionLeaseVersion = 1
	identity := cloudDSHMainAgentIdentityForClaim(claim)
	secondClaim := claim
	secondClaim.Message.ID = "m2345678"
	secondClaim.Authorization.Version++
	secondIdentity := cloudDSHMainAgentIdentityForClaim(secondClaim)
	if identity != secondIdentity {
		t.Fatalf("main Agent identity changed with a new message/auth version: first=%+v second=%+v", identity, secondIdentity)
	}

	output := `{"action":"reply","task_id":"","question":"","reply":"你好。"}`
	checkpointPayload := []byte(`{"turns":[]}`)
	checkpointDigest := sha256.Sum256(checkpointPayload)
	modelRequest, err := json.Marshal(map[string]any{"provider": "morde", "model": value.ModelID,
		"messages": []any{map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": cloudDSHMainConversationSystemPrompt}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "{}"}}}}, "tools": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	modelDigest := sha256.Sum256(modelRequest)
	callID, err := app.DSHConversationCoordinatorModelCallID(identity.ConversationID, claim.Message.ID, identity.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	base := cloudDSHMainConversationFrame{ContextRole: cloudDSHMainConversationRole, ConversationID: identity.ConversationID,
		OwnerID: identity.OwnerID, ActorID: identity.ActorID, AgentID: identity.AgentID, Generation: identity.Generation, SessionID: identity.SessionID}
	checkpoint := base
	checkpoint.Type, checkpoint.ID, checkpoint.From, checkpoint.Through = "checkpoint", "checkpoint-0", &zero, &zero
	checkpoint.Payload, checkpoint.SHA256 = string(checkpointPayload), hex.EncodeToString(checkpointDigest[:])
	model := base
	model.Type, model.ID, model.Through = "model", callID, &zero
	model.Request, model.SHA256 = modelRequest, hex.EncodeToString(modelDigest[:])
	settled := base
	settled.Type, settled.MessageID, settled.AuthorizationVersion, settled.Through, settled.Result =
		"main_conversation_settled", claim.Message.ID, claim.Authorization.Version, &zero, output
	stream := &mainConversationRuntimeStub{frames: []cloudDSHMainConversationFrame{checkpoint, model, settled}}
	models := &coordinatorTestModels{response: app.ModelResponse{Text: output, StopReason: "stop",
		Usage: app.ModelUsage{Known: true, InputTokens: 12, OutputTokens: 8}}}
	checkpointStore := &mainConversationCheckpointStoreStub{head: app.ConversationMainAgentCheckpointHead{Through: -1}}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewConversationMainAgentCheckpointService(checkpointStore, sealer)
	if err != nil {
		t.Fatal(err)
	}
	manager := &mainConversationRuntimeManagerStub{runtime: stream}
	coordinator := &CloudDSHConversationCoordinator{options: CloudDSHConversationCoordinatorOptions{
		Models: models, MainAgentCheckpoints: checkpoints,
	}, mainRuntimes: manager}

	decision, err := coordinator.ClassifyConversationRoute(context.Background(), claim, value)
	if err != nil || decision.Action != app.ConversationRouteReply || decision.Reply != "你好。" || decision.ModelOutput != output {
		t.Fatalf("main Agent route = %+v err=%v", decision, err)
	}
	if manager.calls != 1 || stream.stopCalls != 1 || stream.writeCalls != 7 || models.completeCalls != 1 ||
		stream.start["context_role"] != cloudDSHMainConversationRole || len(stream.start["tools"].([]any)) != 0 ||
		stream.start["message_id"] != claim.Message.ID || stream.start["authorization_version"] != claim.Authorization.Version {
		t.Fatalf("main Agent runtime did not preserve tool-free session fences: manager=%d stop=%d writes=%d models=%d start=%+v",
			manager.calls, stream.stopCalls, stream.writeCalls, models.completeCalls, stream.start)
	}
	if checkpointStore.claim.Message.ID != claim.Message.ID || checkpointStore.page.Identity != identity {
		t.Fatalf("checkpoint was not bound to stable session/current route lease: claim=%+v page=%+v", checkpointStore.claim, checkpointStore.page)
	}
}

func TestCloudDSHMainConversationFrameFencesAndRejectsPerMessageIdentityOnCheckpoint(t *testing.T) {
	identity := cloudDSHMainConversationIdentity{ContextRole: cloudDSHMainConversationRole,
		ConversationID: "c1234567", OwnerID: "u1234567", ActorID: "u1234567", AgentID: "main_agent_123456",
		Generation: 1, SessionID: "main_session_123456"}
	payload := []byte(`{"turns":[]}`)
	digest := sha256.Sum256(payload)
	frame := map[string]any{"type": "checkpoint", "context_role": identity.ContextRole, "conversation_id": identity.ConversationID,
		"owner_id": identity.OwnerID, "actor_id": identity.ActorID, "agent_id": identity.AgentID,
		"generation": identity.Generation, "session_id": identity.SessionID, "id": "checkpoint-0",
		"from_seq": 0, "through_seq": 0, "payload": string(payload), "sha256": hex.EncodeToString(digest[:])}
	encoded, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := decodeCloudDSHMainConversationFrame(encoded); err != nil || decoded.identity() != identity {
		t.Fatalf("decode valid stable main Agent checkpoint: %+v err=%v", decoded, err)
	}
	frame["message_id"] = "m1234567"
	encoded, _ = json.Marshal(frame)
	if _, err := decodeCloudDSHMainConversationFrame(encoded); err == nil {
		t.Fatal("main Agent checkpoint accepted a message-specific identity field")
	}
	request := json.RawMessage(`{"provider":"morde"}`)
	requestDigest := sha256.Sum256(request)
	modelFrame := map[string]any{"type": "model", "context_role": identity.ContextRole, "conversation_id": identity.ConversationID,
		"owner_id": identity.OwnerID, "actor_id": identity.ActorID, "agent_id": identity.AgentID,
		"generation": identity.Generation, "session_id": identity.SessionID, "id": "mdl_12345678", "through_seq": 0,
		"request": request, "sha256": hex.EncodeToString(requestDigest[:]), "purpose": "compaction"}
	encoded, _ = json.Marshal(modelFrame)
	if decoded, err := decodeCloudDSHMainConversationFrame(encoded); err != nil || decoded.Purpose != "compaction" {
		t.Fatalf("decode DSH main Agent compaction model frame: %+v err=%v", decoded, err)
	}
	modelFrame["purpose"] = "route"
	encoded, _ = json.Marshal(modelFrame)
	if _, err := decodeCloudDSHMainConversationFrame(encoded); err == nil {
		t.Fatal("main Agent model accepted an unsupported purpose")
	}
	cancelFrame := map[string]any{"type": "model_cancel", "context_role": identity.ContextRole,
		"conversation_id": identity.ConversationID, "owner_id": identity.OwnerID, "actor_id": identity.ActorID,
		"agent_id": identity.AgentID, "generation": identity.Generation, "session_id": identity.SessionID,
		"id": "mdl_" + strings.Repeat("a", 64)}
	encoded, _ = json.Marshal(cancelFrame)
	if _, err := decodeCloudDSHMainConversationFrame(encoded); err != nil {
		t.Fatalf("decode valid delayed model cancellation acknowledgement: %v", err)
	}
	cancelFrame["id"] = "mdl_invalid"
	encoded, _ = json.Marshal(cancelFrame)
	if _, err := decodeCloudDSHMainConversationFrame(encoded); err == nil {
		t.Fatal("main Agent model cancellation accepted an invalid call identity")
	}

	outer := map[string]any{"type": "main_conversation_started", "server_instance_id": "00000000-0000-4000-8000-000000000001",
		"runtime_id": "runtime_123456", "runtime_generation": 1, "runtime_sequence": 1,
		"context_role": identity.ContextRole, "conversation_id": identity.ConversationID, "owner_id": identity.OwnerID,
		"actor_id": identity.ActorID, "agent_id": identity.AgentID, "generation": identity.Generation,
		"session_id": identity.SessionID, "message_id": "m1234567", "authorization_version": 1}
	outerRaw := make(map[string]json.RawMessage)
	outerJSON, _ := json.Marshal(outer)
	if err := json.Unmarshal(outerJSON, &outerRaw); err != nil || !validCloudDSHMainConversationRuntimeFrame("main_conversation_started", outerRaw) {
		t.Fatalf("main Agent started frame was rejected: %v", err)
	}
	outer = map[string]any{"type": "model", "server_instance_id": "00000000-0000-4000-8000-000000000001",
		"runtime_id": "runtime_123456", "runtime_generation": 1, "runtime_sequence": 1,
		"context_role": identity.ContextRole, "conversation_id": identity.ConversationID, "owner_id": identity.OwnerID,
		"actor_id": identity.ActorID, "agent_id": identity.AgentID, "generation": identity.Generation,
		"session_id": identity.SessionID, "id": "mdl_" + strings.Repeat("a", 64), "through_seq": 0,
		"request": map[string]any{"tools": []any{}}, "sha256": strings.Repeat("b", 64), "purpose": "compaction"}
	outerJSON, _ = json.Marshal(outer)
	outerRaw = make(map[string]json.RawMessage)
	if err := json.Unmarshal(outerJSON, &outerRaw); err != nil || !validCloudDSHMainConversationRuntimeFrame("model", outerRaw) {
		t.Fatalf("main Agent compaction model frame was rejected: err=%v frame=%s", err, outerJSON)
	}
	outer["purpose"] = "route"
	outerJSON, _ = json.Marshal(outer)
	_ = json.Unmarshal(outerJSON, &outerRaw)
	if validCloudDSHMainConversationRuntimeFrame("model", outerRaw) {
		t.Fatal("main Agent model frame accepted an unsupported purpose")
	}
}

func TestCloudDSHMainConversationSeparatesInternalCompactionFromUserReply(t *testing.T) {
	claim, value := coordinatorTestClaimAndContext()
	claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	claim.MainAgentSessionLeaseVersion = 1
	identity := cloudDSHMainAgentIdentityForClaim(claim)
	compactPayload := []byte(`{"turns":[{"type":"assistant/message","text":"summary"}]}`)
	compactDigest := sha256.Sum256(compactPayload)
	userPayload := []byte(`{"turns":[{"type":"assistant/message","text":"reply"}]}`)
	userDigest := sha256.Sum256(userPayload)
	compactRequest, err := json.Marshal(map[string]any{"provider": "morde", "model": value.ModelID, "messages": []any{
		map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": "summarize"}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "old context"}}},
	}, "tools": []any{}, "max_tokens": 256})
	if err != nil {
		t.Fatal(err)
	}
	userRequest, err := json.Marshal(map[string]any{"provider": "morde", "model": value.ModelID, "messages": []any{
		map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": cloudDSHMainConversationSystemPrompt}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "{}"}}},
	}, "tools": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	callID, err := app.DSHConversationCoordinatorModelCallID(identity.ConversationID, claim.Message.ID, identity.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	userCallID, err := app.DSHConversationCoordinatorModelCallID(identity.ConversationID, claim.Message.ID, identity.SessionID, 1)
	if err != nil {
		t.Fatal(err)
	}
	zero, one := int64(0), int64(1)
	base := cloudDSHMainConversationFrame{ContextRole: cloudDSHMainConversationRole, ConversationID: identity.ConversationID,
		OwnerID: identity.OwnerID, ActorID: identity.ActorID, AgentID: identity.AgentID, Generation: identity.Generation, SessionID: identity.SessionID}
	firstCheckpoint := base
	firstCheckpoint.Type, firstCheckpoint.ID, firstCheckpoint.From, firstCheckpoint.Through = "checkpoint", "checkpoint-0", &zero, &zero
	firstCheckpoint.Payload, firstCheckpoint.SHA256 = string(compactPayload), hex.EncodeToString(compactDigest[:])
	compactFrame := base
	compactFrame.Type, compactFrame.ID, compactFrame.Through, compactFrame.Purpose = "model", callID, &zero, "compaction"
	compactFrame.Request = compactRequest
	compactHash := sha256.Sum256(compactRequest)
	compactFrame.SHA256 = hex.EncodeToString(compactHash[:])
	secondCheckpoint := base
	secondCheckpoint.Type, secondCheckpoint.ID, secondCheckpoint.From, secondCheckpoint.Through = "checkpoint", "checkpoint-1", &one, &one
	secondCheckpoint.Payload, secondCheckpoint.SHA256 = string(userPayload), hex.EncodeToString(userDigest[:])
	userFrame := base
	userFrame.Type, userFrame.ID, userFrame.Through = "model", userCallID, &one
	userFrame.Request = userRequest
	userHash := sha256.Sum256(userRequest)
	userFrame.SHA256 = hex.EncodeToString(userHash[:])
	output := `{"action":"reply","task_id":"","question":"","reply":"你好。"}`
	settled := base
	settled.Type, settled.MessageID, settled.AuthorizationVersion, settled.Through, settled.Result =
		"main_conversation_settled", claim.Message.ID, claim.Authorization.Version, &one, output
	stream := &mainConversationRuntimeStub{frames: []cloudDSHMainConversationFrame{firstCheckpoint, compactFrame, secondCheckpoint, userFrame, settled}}
	models := &coordinatorTestModels{response: app.ModelResponse{Text: output, StopReason: "stop",
		Usage: app.ModelUsage{Known: true, InputTokens: 12, OutputTokens: 8}}, summaryModelID: value.ModelID,
		summaryWindow: 8192, summaryResponse: app.ModelResponse{Text: "compact summary", StopReason: "stop",
			Usage: app.ModelUsage{Known: true, InputTokens: 128, OutputTokens: 16}}}
	checkpointStore := &mainConversationCheckpointStoreStub{head: app.ConversationMainAgentCheckpointHead{Through: -1}}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewConversationMainAgentCheckpointService(checkpointStore, sealer)
	if err != nil {
		t.Fatal(err)
	}
	compactions := &mainAgentCompactionStoreStub{}
	coordinator := &CloudDSHConversationCoordinator{options: CloudDSHConversationCoordinatorOptions{
		Models: models, MainAgentCheckpoints: checkpoints, SummaryStore: compactions,
	}, mainRuntimes: &mainConversationRuntimeManagerStub{runtime: stream}}
	decision, err := coordinator.ClassifyConversationRoute(context.Background(), claim, value)
	if err != nil || decision.Action != app.ConversationRouteReply || decision.Reply != "你好。" || decision.ModelOutput != output {
		t.Fatalf("main Agent route after internal compaction = %+v, %v", decision, err)
	}
	if models.completeCalls != 1 || models.summaryCalls != 1 || len(compactions.checkpoints) != 1 ||
		compactions.operation.Identity.ScopeKind != app.ConversationSummaryMainAgentScope ||
		compactions.operation.CheckpointSessionID != identity.SessionID || len(compactions.finalized) != 2 {
		t.Fatalf("main Agent compaction was not isolated from user reply: complete=%d summary=%d checkpoints=%+v operation=%+v finalized=%v",
			models.completeCalls, models.summaryCalls, compactions.checkpoints, compactions.operation, compactions.finalized)
	}
}
