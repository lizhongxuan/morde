package worker

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const cloudDSHMainConversationRole = "main_conversation"

func validCloudDSHMainConversationModelCallID(value string) bool {
	if len(value) != 68 || value[:4] != "mdl_" {
		return false
	}
	_, err := hex.DecodeString(value[4:])
	return err == nil
}

type cloudDSHMainConversationIdentity struct {
	ContextRole    string `json:"context_role"`
	ConversationID string `json:"conversation_id"`
	OwnerID        string `json:"owner_id"`
	ActorID        string `json:"actor_id"`
	AgentID        string `json:"agent_id"`
	Generation     int64  `json:"generation"`
	SessionID      string `json:"session_id"`
}

type cloudDSHMainConversationFrame struct {
	Type                 string          `json:"type"`
	ContextRole          string          `json:"context_role"`
	ConversationID       string          `json:"conversation_id"`
	OwnerID              string          `json:"owner_id"`
	ActorID              string          `json:"actor_id"`
	AgentID              string          `json:"agent_id"`
	Generation           int64           `json:"generation"`
	SessionID            string          `json:"session_id"`
	MessageID            string          `json:"message_id,omitempty"`
	AuthorizationVersion int64           `json:"authorization_version,omitempty"`
	ID                   string          `json:"id,omitempty"`
	From                 *int64          `json:"from_seq,omitempty"`
	Through              *int64          `json:"through_seq,omitempty"`
	Payload              string          `json:"payload,omitempty"`
	SHA256               string          `json:"sha256,omitempty"`
	Request              json.RawMessage `json:"request,omitempty"`
	CallID               string          `json:"call_id,omitempty"`
	Name                 string          `json:"name,omitempty"`
	RequestID            string          `json:"request_id,omitempty"`
	StateVersion         int64           `json:"state_version,omitempty"`
	CheckpointDigest     string          `json:"checkpoint_digest,omitempty"`
	Arguments            json.RawMessage `json:"arguments,omitempty"`
	Purpose              string          `json:"purpose,omitempty"`
	State                string          `json:"state,omitempty"`
	Result               string          `json:"result,omitempty"`
	ResultBytes          *int64          `json:"result_bytes,omitempty"`
	ResultSHA256         string          `json:"result_sha256,omitempty"`
	Code                 string          `json:"code,omitempty"`
	Reason               string          `json:"reason,omitempty"`
	ProcessExited        bool            `json:"process_exited,omitempty"`
}

type cloudDSHMainConversationStream interface {
	read(context.Context) (cloudDSHMainConversationFrame, error)
	runtimeSequence() int64
}

type cloudDSHMainConversationRuntime interface {
	StartMainConversation(context.Context, app.ConversationRouteClaim, app.ConversationMainAgentIdentity,
		map[string]any) (cloudDSHMainConversationStream, error)
	WriteMainConversationFrame(context.Context, app.ConversationMainAgentIdentity, int64, map[string]any) error
	StopMainConversation(context.Context, app.ConversationMainAgentIdentity, int64) error
}

type cloudDSHMainConversationRuntimeManager interface {
	Acquire(context.Context, string, string) (cloudDSHMainConversationRuntime, error)
}

type cloudDSHMainConversationAccountRuntimeManager struct {
	manager *CloudDSHAccountRuntimeManager
}

type cloudDSHMainConversationAccountRuntime struct {
	manager *CloudDSHAccountRuntimeManager
	session *cloudDSHAccountRuntimeSession
	main    *cloudDSHAccountMainConversation
}

type cloudDSHMainConversationAccountStream struct {
	main *cloudDSHAccountMainConversation
}

func (m cloudDSHMainConversationAccountRuntimeManager) Acquire(ctx context.Context, ownerID, conversationID string) (cloudDSHMainConversationRuntime, error) {
	session, err := m.manager.Acquire(ctx, ownerID, conversationID)
	if err != nil {
		return nil, err
	}
	return &cloudDSHMainConversationAccountRuntime{manager: m.manager, session: session}, nil
}

func (r *cloudDSHMainConversationAccountRuntime) StartMainConversation(ctx context.Context, claim app.ConversationRouteClaim,
	identity app.ConversationMainAgentIdentity, start map[string]any) (cloudDSHMainConversationStream, error) {
	main, err := r.session.StartMainConversation(ctx, claim, identity, start)
	if err != nil {
		return nil, err
	}
	r.main = main
	return cloudDSHMainConversationAccountStream{main: main}, nil
}

func (r *cloudDSHMainConversationAccountRuntime) WriteMainConversationFrame(ctx context.Context,
	identity app.ConversationMainAgentIdentity, sequence int64, frame map[string]any) error {
	return r.session.writeMainConversationFrame(ctx, r.main, identity, sequence, frame)
}

func (r *cloudDSHMainConversationAccountRuntime) StopMainConversation(ctx context.Context,
	identity app.ConversationMainAgentIdentity, sequence int64) error {
	return r.manager.StopMainConversation(ctx, r.session, r.main, identity, sequence)
}

func (s cloudDSHMainConversationAccountStream) read(ctx context.Context) (cloudDSHMainConversationFrame, error) {
	return s.main.read(ctx)
}

func (s cloudDSHMainConversationAccountStream) runtimeSequence() int64 { return s.main.sequence }

type cloudDSHAccountMainConversation struct {
	ctx                  context.Context
	session              *cloudDSHAccountRuntimeSession
	identity             cloudDSHMainConversationIdentity
	messageID            string
	authorizationVersion int64
	sequence             int64
	events               chan cloudDSHRead
	startedResult        chan error
	finished             chan struct{}
	slots                chan struct{}
	mu                   sync.Mutex
	startOnce            sync.Once
	finishOnce           sync.Once
	slotOnce             sync.Once
	admitted             bool
	started              bool
	terminal             bool
	failure              error
}

func (m *cloudDSHAccountMainConversation) releaseSlot() {
	m.slotOnce.Do(func() {
		if m.slots != nil {
			select {
			case <-m.slots:
			default:
			}
		}
	})
}

func (m *cloudDSHAccountMainConversation) markTerminal() {
	m.mu.Lock()
	if m.terminal {
		m.mu.Unlock()
		return
	}
	m.terminal = true
	m.mu.Unlock()
	m.finishOnce.Do(func() { close(m.finished) })
	m.releaseSlot()
}

func (m *cloudDSHAccountMainConversation) fail(err error) {
	if err == nil {
		err = errors.New("DSH main conversation runtime failed")
	}
	m.mu.Lock()
	if m.failure == nil {
		m.failure = err
	}
	m.mu.Unlock()
	m.startOnce.Do(func() { m.startedResult <- err })
	m.markTerminal()
	select {
	case m.events <- cloudDSHRead{err: err}:
	default:
	}
}

func (m *cloudDSHAccountMainConversation) read(ctx context.Context) (cloudDSHMainConversationFrame, error) {
	if ctx == nil {
		return cloudDSHMainConversationFrame{}, errors.New("main conversation read context is required")
	}
	select {
	case <-ctx.Done():
		return cloudDSHMainConversationFrame{}, ctx.Err()
	case <-m.ctx.Done():
		return cloudDSHMainConversationFrame{}, m.ctx.Err()
	case item := <-m.events:
		if item.err != nil {
			return cloudDSHMainConversationFrame{}, item.err
		}
		frame, err := decodeCloudDSHMainConversationFrame(item.frame)
		if err != nil || frame.identity() != m.identity {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation frame identity is invalid")
		}
		if frame.MessageID != "" && (frame.MessageID != m.messageID || frame.AuthorizationVersion != m.authorizationVersion) {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation turn identity is invalid")
		}
		return frame, nil
	}
}

func (f cloudDSHMainConversationFrame) identity() cloudDSHMainConversationIdentity {
	return cloudDSHMainConversationIdentity{ContextRole: f.ContextRole, ConversationID: f.ConversationID,
		OwnerID: f.OwnerID, ActorID: f.ActorID, AgentID: f.AgentID, Generation: f.Generation, SessionID: f.SessionID}
}

func cloudDSHMainConversationIdentityFields() []string {
	return []string{"context_role", "conversation_id", "owner_id", "actor_id", "agent_id", "generation", "session_id"}
}

func cloudDSHMainConversationIdentityForApp(identity app.ConversationMainAgentIdentity) cloudDSHMainConversationIdentity {
	return cloudDSHMainConversationIdentity{ContextRole: cloudDSHMainConversationRole, ConversationID: identity.ConversationID,
		OwnerID: identity.OwnerID, ActorID: identity.ActorID, AgentID: identity.AgentID, Generation: identity.Generation,
		SessionID: identity.SessionID}
}

func (identity cloudDSHMainConversationIdentity) valid() bool {
	return identity.ContextRole == cloudDSHMainConversationRole && domain.ValidConversationID(identity.ConversationID) &&
		domain.ValidUserID(identity.OwnerID) && domain.ValidUserID(identity.ActorID) && cloudDSHID.MatchString(identity.AgentID) &&
		identity.Generation > 0 && identity.Generation <= 1<<53-1 && cloudDSHID.MatchString(identity.SessionID)
}

func decodeCloudDSHMainConversationFrame(raw []byte) (cloudDSHMainConversationFrame, error) {
	var frame cloudDSHMainConversationFrame
	if !uniqueCloudDSHJSON(raw) || !utf8.Valid(raw) {
		return frame, errors.New("DSH main conversation frame JSON is invalid")
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) != nil || keys == nil {
		return frame, errors.New("DSH main conversation frame is not an object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&frame) != nil || decoder.Decode(new(any)) != io.EOF || !frame.identity().valid() {
		return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation frame identity is invalid")
	}
	base := append([]string{"type"}, cloudDSHMainConversationIdentityFields()...)
	turn := append(append([]string(nil), base...), "message_id", "authorization_version")
	var expected []string
	switch frame.Type {
	case "checkpoint":
		expected = append(append([]string(nil), base...), "id", "from_seq", "through_seq", "payload", "sha256")
	case "checkpoint_read":
		expected = append(append([]string(nil), base...), "id", "from_seq")
	case "model":
		expected = append(append([]string(nil), base...), "id", "through_seq", "request", "sha256")
		if _, exists := keys["purpose"]; exists {
			expected = append(expected, "purpose")
		}
	case "model_cancel":
		expected = append(append([]string(nil), base...), "id")
	case "tool_call":
		expected = append(append([]string(nil), base...), "id", "through_seq", "call_id", "name", "arguments")
	case "tool_gate_resolution_ack":
		expected = append(append([]string(nil), turn...), "request_id", "state_version", "through_seq", "checkpoint_digest")
	case "main_conversation_settled":
		if _, described := keys["result_bytes"]; described {
			expected = append(append([]string(nil), turn...), "through_seq", "result_bytes", "result_sha256")
		} else {
			expected = append(append([]string(nil), turn...), "through_seq", "result")
		}
	case "main_conversation_failed":
		expected = append(append([]string(nil), turn...), "code")
		if !cloudDSHExactFrameKeys(keys, expected) {
			expected = append(append([]string(nil), turn...), "code", "reason", "process_exited")
		}
	case "main_conversation_terminated":
		expected = append(append([]string(nil), turn...), "reason", "state", "process_exited")
	default:
		return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation frame type is unsupported")
	}
	if !cloudDSHExactFrameKeys(keys, expected) {
		return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation frame fields are unsupported")
	}
	if frame.Type == "model" {
		if _, exists := keys["purpose"]; exists && frame.Purpose != "compaction" {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation model purpose is unsupported")
		}
	}
	if frame.Type == "model_cancel" && !validCloudDSHMainConversationModelCallID(frame.ID) {
		return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation model cancellation identity is invalid")
	}
	if stringsHasTurnFields(keys) {
		if !domain.ValidMessageID(frame.MessageID) || frame.AuthorizationVersion < 1 || frame.AuthorizationVersion > 1<<53-1 {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation turn fence is invalid")
		}
	}
	switch frame.Type {
	case "tool_call":
		if !validCloudDSHMainConversationToolFrame(frame.ID, frame.CallID, frame.Name, frame.Through, frame.Arguments) {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation tool call is invalid")
		}
	case "tool_gate_resolution_ack":
		if !domain.ValidPendingRequestID(frame.RequestID) || frame.StateVersion < 1 || frame.StateVersion > 1<<53-1 ||
			frame.Through == nil || *frame.Through < 0 || *frame.Through > 1<<53-1 ||
			!domain.ValidMessageID(frame.MessageID) || frame.AuthorizationVersion < 1 || frame.AuthorizationVersion > 1<<53-1 {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation gate acknowledgment is invalid")
		}
		if _, valid := cloudDSHDigestBytes(frame.CheckpointDigest); !valid {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation gate checkpoint digest is invalid")
		}
	case "main_conversation_settled":
		_, digestValid := cloudDSHDigestBytes(frame.ResultSHA256)
		inline := frame.ResultBytes == nil && frame.ResultSHA256 == "" &&
			app.ValidConversationRouteModelOutput(frame.Result) && frame.Result != ""
		described := frame.Result == "" && frame.ResultBytes != nil &&
			*frame.ResultBytes > app.MaxConversationRouteModelOutputBytes && *frame.ResultBytes <= 1<<53-1 && digestValid
		if frame.Through == nil || *frame.Through < 0 || *frame.Through > 1<<53-1 || frame.State != "" || !inline && !described {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation settlement is invalid")
		}
	case "main_conversation_failed":
		if frame.Code == "" || len(frame.Code) > 128 || frame.ProcessExited != (frame.Reason != "") {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation failure is invalid")
		}
	case "main_conversation_terminated":
		if frame.Reason == "" || len(frame.Reason) > 128 || frame.State != "cancelled" || !frame.ProcessExited {
			return cloudDSHMainConversationFrame{}, errors.New("DSH main conversation termination is invalid")
		}
	}
	return frame, nil
}

func validCloudDSHMainConversationToolFrame(id, callID, name string, through *int64, arguments json.RawMessage) bool {
	if !app.ValidDSHModelToolCallID(id) || through == nil || *through < 0 || *through > 1<<53-1 {
		return false
	}
	_, err := app.MainConversationToolRequestDigest(app.ModelToolCall{CallID: callID, Name: name, Arguments: string(arguments)})
	return err == nil
}

func stringsHasTurnFields(keys map[string]json.RawMessage) bool {
	_, message := keys["message_id"]
	_, authorization := keys["authorization_version"]
	return message || authorization
}

func decodeCloudDSHMainConversationIdentity(frame map[string]json.RawMessage) (cloudDSHMainConversationIdentity, error) {
	identityFrame := make(map[string]json.RawMessage, len(cloudDSHMainConversationIdentityFields()))
	for _, key := range cloudDSHMainConversationIdentityFields() {
		if value, ok := frame[key]; ok {
			identityFrame[key] = value
		}
	}
	encoded, err := json.Marshal(identityFrame)
	if err != nil {
		return cloudDSHMainConversationIdentity{}, errors.New("account Agent Runtime main conversation identity is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var identity cloudDSHMainConversationIdentity
	if decoder.Decode(&identity) != nil || decoder.Decode(new(any)) != io.EOF || !identity.valid() {
		return cloudDSHMainConversationIdentity{}, errors.New("account Agent Runtime main conversation identity is invalid")
	}
	return identity, nil
}

func (s *cloudDSHAccountRuntimeSession) StartMainConversation(ctx context.Context, claim app.ConversationRouteClaim,
	identity app.ConversationMainAgentIdentity, start map[string]any) (*cloudDSHAccountMainConversation, error) {
	runtimeFence := s.runtime.Fence
	stableIdentity := cloudDSHMainConversationIdentityForApp(identity)
	if ctx == nil || app.ValidateConversationMainAgentIdentity(claim, identity) != nil || start == nil ||
		identity.ServiceInstanceID != runtimeFence.ServiceInstanceID || identity.OwnerID != runtimeFence.OwnerID ||
		identity.ConversationID != runtimeFence.ConversationID || s.closed() {
		return nil, errors.New("account Agent Runtime main conversation identity is invalid")
	}
	s.mu.Lock()
	if s.mainConversationSlots == nil {
		s.mainConversationSlots = make(chan struct{}, max(1, s.runtime.MaxConcurrentTasks))
	}
	slots := s.mainConversationSlots
	s.mu.Unlock()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.coordinatorStartMu.Lock()
	sequenceLocked := true
	defer func() {
		if sequenceLocked {
			s.coordinatorStartMu.Unlock()
		}
	}()
	mainConversation := &cloudDSHAccountMainConversation{ctx: ctx, session: s, identity: stableIdentity,
		messageID: claim.Message.ID, authorizationVersion: claim.Authorization.Version, events: make(chan cloudDSHRead, 32),
		startedResult: make(chan error, 1), finished: make(chan struct{}), slots: slots}
	s.mu.Lock()
	if s.failed != nil || s.stopping || s.mainConversations[identity.SessionID] != nil {
		s.mu.Unlock()
		mainConversation.releaseSlot()
		return nil, errors.New("account Agent Runtime main conversation is already active")
	}
	if s.mainConversationSequence == 1<<53-1 {
		s.mu.Unlock()
		mainConversation.releaseSlot()
		return nil, errors.New("account Agent Runtime main conversation sequence is exhausted")
	}
	s.mainConversationSequence++
	mainConversation.sequence = s.mainConversationSequence
	s.mainConversations[identity.SessionID] = mainConversation
	s.mu.Unlock()
	for key, value := range map[string]any{"server_instance_id": runtimeFence.ServiceInstanceID, "owner_id": runtimeFence.OwnerID,
		"runtime_id": runtimeFence.RuntimeID, "runtime_generation": runtimeFence.RuntimeGeneration,
		"runtime_sequence": mainConversation.sequence} {
		start[key] = value
	}
	if err := s.input.WriteFrame(ctx, start); err != nil {
		mainConversation.fail(err)
		_ = s.removeMainConversation(identity.SessionID, mainConversation)
		return nil, errors.New("account Agent Runtime could not start the main conversation")
	}
	s.coordinatorStartMu.Unlock()
	sequenceLocked = false
	select {
	case err := <-mainConversation.startedResult:
		if err != nil {
			_ = s.removeMainConversation(identity.SessionID, mainConversation)
			return nil, err
		}
		return mainConversation, nil
	case <-mainConversation.finished:
		_ = s.removeMainConversation(identity.SessionID, mainConversation)
		return nil, errors.New("account Agent Runtime main conversation ended before readiness")
	case <-ctx.Done():
		cancelCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		_ = s.writeMainConversationFrame(cancelCtx, mainConversation, identity, mainConversation.sequence,
			map[string]any{"type": "main_conversation_cancel", "context_role": cloudDSHMainConversationRole,
				"conversation_id": identity.ConversationID, "owner_id": identity.OwnerID, "actor_id": identity.ActorID,
				"agent_id": identity.AgentID, "generation": identity.Generation, "session_id": identity.SessionID,
				"message_id": claim.Message.ID, "authorization_version": claim.Authorization.Version})
		cancel()
		_ = s.removeMainConversation(identity.SessionID, mainConversation)
		return nil, ctx.Err()
	}
}

func (s *cloudDSHAccountRuntimeSession) writeMainConversationFrame(ctx context.Context,
	mainConversation *cloudDSHAccountMainConversation, identity app.ConversationMainAgentIdentity, sequence int64,
	frame map[string]any) error {
	stableIdentity := cloudDSHMainConversationIdentityForApp(identity)
	if ctx == nil || mainConversation == nil || sequence < 1 || mainConversation.sequence != sequence || mainConversation.identity != stableIdentity {
		return errors.New("main conversation runtime frame identity is invalid")
	}
	s.mu.Lock()
	valid := s.mainConversations[identity.SessionID] == mainConversation
	s.mu.Unlock()
	if !valid || frame["context_role"] != cloudDSHMainConversationRole || frame["conversation_id"] != identity.ConversationID ||
		frame["owner_id"] != identity.OwnerID || frame["actor_id"] != identity.ActorID || frame["agent_id"] != identity.AgentID ||
		frame["generation"] != identity.Generation || frame["session_id"] != identity.SessionID {
		return errors.New("main conversation runtime frame identity is invalid")
	}
	for key, value := range map[string]any{"server_instance_id": s.runtime.Fence.ServiceInstanceID,
		"owner_id": s.runtime.Fence.OwnerID, "runtime_id": s.runtime.Fence.RuntimeID,
		"runtime_generation": s.runtime.Fence.RuntimeGeneration, "runtime_sequence": sequence} {
		frame[key] = value
	}
	return s.input.WriteFrame(ctx, frame)
}

func (s *cloudDSHAccountRuntimeSession) routeMainConversationFrame(kind string, frame map[string]json.RawMessage) error {
	if !validCloudDSHMainConversationRuntimeFrame(kind, frame) {
		keys := make([]string, 0, len(frame))
		for key := range frame {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return fmt.Errorf("account Agent Runtime main conversation frame fields are invalid for %q: %v", kind, keys)
	}
	var sequence int64
	if json.Unmarshal(frame["runtime_sequence"], &sequence) != nil || sequence < 1 {
		return errors.New("account Agent Runtime main conversation sequence is invalid")
	}
	identity, err := decodeCloudDSHMainConversationIdentity(frame)
	if err != nil {
		return err
	}
	s.mu.Lock()
	mainConversation := s.mainConversations[identity.SessionID]
	if mainConversation == nil || mainConversation.identity != identity || mainConversation.sequence != sequence {
		s.mu.Unlock()
		return errors.New("account Agent Runtime main conversation attempt does not match")
	}
	var messageID string
	var authorizationVersion int64
	if _, hasTurnFence := frame["message_id"]; hasTurnFence {
		if json.Unmarshal(frame["message_id"], &messageID) != nil || json.Unmarshal(frame["authorization_version"], &authorizationVersion) != nil ||
			messageID != mainConversation.messageID || authorizationVersion != mainConversation.authorizationVersion {
			s.mu.Unlock()
			return errors.New("account Agent Runtime main conversation turn fence does not match")
		}
	}
	if mainConversation.terminal {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	switch kind {
	case "main_conversation_process_ready":
		var pid int
		if json.Unmarshal(frame["container_pid"], &pid) != nil || pid < 1 {
			return errors.New("account Agent Runtime main conversation process identity is invalid")
		}
		mainConversation.mu.Lock()
		if mainConversation.admitted || mainConversation.started {
			mainConversation.mu.Unlock()
			return errors.New("account Agent Runtime main conversation process was admitted twice")
		}
		mainConversation.admitted = true
		mainConversation.mu.Unlock()
		return s.input.WriteFrame(mainConversation.ctx, map[string]any{"type": "main_conversation_process_admit",
			"server_instance_id": s.runtime.Fence.ServiceInstanceID,
			"runtime_id":         s.runtime.Fence.RuntimeID, "runtime_generation": s.runtime.Fence.RuntimeGeneration,
			"runtime_sequence": mainConversation.sequence, "context_role": cloudDSHMainConversationRole,
			"conversation_id": identity.ConversationID, "owner_id": identity.OwnerID, "actor_id": identity.ActorID,
			"agent_id": identity.AgentID, "generation": identity.Generation, "session_id": identity.SessionID})
	case "main_conversation_started":
		mainConversation.mu.Lock()
		if !mainConversation.admitted || mainConversation.started {
			mainConversation.mu.Unlock()
			return errors.New("account Agent Runtime main conversation start response is invalid")
		}
		mainConversation.started = true
		mainConversation.mu.Unlock()
		mainConversation.startOnce.Do(func() { mainConversation.startedResult <- nil })
		return nil
	case "main_conversation_settled", "main_conversation_failed", "main_conversation_terminated":
		mainConversation.markTerminal()
	}
	for _, key := range []string{"server_instance_id", "runtime_id", "runtime_generation", "runtime_sequence", "container_pid"} {
		delete(frame, key)
	}
	encoded, err := marshalCloudDSHRawFrame(frame)
	if err != nil {
		return errors.New("account Agent Runtime main conversation frame could not be decoded")
	}
	select {
	case mainConversation.events <- cloudDSHRead{frame: encoded}:
		return nil
	case <-mainConversation.ctx.Done():
		return nil
	default:
		mainConversation.fail(errors.New("account Agent Runtime main conversation event queue is full"))
		return nil
	}
}

func validCloudDSHMainConversationRuntimeFrame(kind string, frame map[string]json.RawMessage) bool {
	base := append([]string{"type", "server_instance_id", "runtime_id", "runtime_generation", "runtime_sequence"},
		cloudDSHMainConversationIdentityFields()...)
	turn := append(append([]string(nil), base...), "message_id", "authorization_version")
	var expected []string
	switch kind {
	case "checkpoint":
		expected = append(append([]string(nil), base...), "id", "from_seq", "through_seq", "payload", "sha256")
	case "checkpoint_read":
		expected = append(append([]string(nil), base...), "id", "from_seq")
	case "model":
		expected = append(append([]string(nil), base...), "id", "through_seq", "request", "sha256")
		if _, exists := frame["purpose"]; exists {
			expected = append(expected, "purpose")
		}
	case "model_cancel":
		expected = append(append([]string(nil), base...), "id")
	case "tool_call":
		expected = append(append([]string(nil), base...), "id", "through_seq", "call_id", "name", "arguments")
	case "tool_gate_resolution_ack":
		expected = append(append([]string(nil), turn...), "request_id", "state_version", "through_seq", "checkpoint_digest")
	case "main_conversation_process_ready":
		expected = append(append([]string(nil), turn...), "container_pid")
	case "main_conversation_started":
		expected = append([]string(nil), turn...)
	case "main_conversation_settled":
		if _, described := frame["result_bytes"]; described {
			expected = append(append([]string(nil), turn...), "through_seq", "result_bytes", "result_sha256")
		} else {
			expected = append(append([]string(nil), turn...), "through_seq", "result")
		}
	case "main_conversation_failed":
		expected = append(append([]string(nil), turn...), "code")
		if !cloudDSHExactFrameKeys(frame, expected) {
			expected = append(append([]string(nil), turn...), "code", "reason", "process_exited")
		}
	case "main_conversation_terminated":
		expected = append(append([]string(nil), turn...), "reason", "state", "process_exited")
	default:
		return false
	}
	if !cloudDSHExactFrameKeys(frame, expected) {
		return false
	}
	if kind == "model" {
		if raw, exists := frame["purpose"]; exists {
			var purpose string
			if json.Unmarshal(raw, &purpose) != nil || purpose != "compaction" {
				return false
			}
		}
	}
	var identity cloudDSHMainConversationIdentity
	encoded, err := json.Marshal(func() map[string]json.RawMessage {
		values := make(map[string]json.RawMessage, len(cloudDSHMainConversationIdentityFields()))
		for _, key := range cloudDSHMainConversationIdentityFields() {
			values[key] = frame[key]
		}
		return values
	}())
	if err != nil || json.Unmarshal(encoded, &identity) != nil || !identity.valid() {
		return false
	}
	var serverID, ownerID, runtimeID, messageID string
	var generation, sequence, authorizationVersion int64
	if json.Unmarshal(frame["server_instance_id"], &serverID) != nil || json.Unmarshal(frame["owner_id"], &ownerID) != nil ||
		json.Unmarshal(frame["runtime_id"], &runtimeID) != nil || json.Unmarshal(frame["runtime_generation"], &generation) != nil ||
		json.Unmarshal(frame["runtime_sequence"], &sequence) != nil || !domain.ValidServiceInstanceID(serverID) ||
		ownerID != identity.OwnerID || !cloudDSHID.MatchString(runtimeID) || generation < 1 || sequence < 1 {
		return false
	}
	if _, hasTurnFence := frame["message_id"]; hasTurnFence {
		if json.Unmarshal(frame["message_id"], &messageID) != nil ||
			json.Unmarshal(frame["authorization_version"], &authorizationVersion) != nil ||
			!domain.ValidMessageID(messageID) || authorizationVersion < 1 {
			return false
		}
	}
	switch kind {
	case "tool_call":
		var id, callID, name string
		var through int64
		if json.Unmarshal(frame["id"], &id) != nil || json.Unmarshal(frame["call_id"], &callID) != nil ||
			json.Unmarshal(frame["name"], &name) != nil || json.Unmarshal(frame["through_seq"], &through) != nil ||
			!validCloudDSHMainConversationToolFrame(id, callID, name, &through, frame["arguments"]) {
			return false
		}
	case "tool_gate_resolution_ack":
		var requestID, checkpointDigest string
		var stateVersion, through int64
		if json.Unmarshal(frame["request_id"], &requestID) != nil || !domain.ValidPendingRequestID(requestID) ||
			json.Unmarshal(frame["state_version"], &stateVersion) != nil || stateVersion < 1 || stateVersion > 1<<53-1 ||
			json.Unmarshal(frame["through_seq"], &through) != nil || through < 0 || through > 1<<53-1 ||
			json.Unmarshal(frame["checkpoint_digest"], &checkpointDigest) != nil {
			return false
		}
		if _, valid := cloudDSHDigestBytes(checkpointDigest); !valid {
			return false
		}
	case "main_conversation_process_ready":
		var pid int
		if json.Unmarshal(frame["container_pid"], &pid) != nil || pid < 1 {
			return false
		}
	case "main_conversation_settled":
		var through int64
		if json.Unmarshal(frame["through_seq"], &through) != nil || through < 0 || through > 1<<53-1 {
			return false
		}
		if _, described := frame["result_bytes"]; described {
			var size int64
			var digest string
			if json.Unmarshal(frame["result_bytes"], &size) != nil || size <= app.MaxConversationRouteModelOutputBytes ||
				size > 1<<53-1 || json.Unmarshal(frame["result_sha256"], &digest) != nil {
				return false
			}
			if _, valid := cloudDSHDigestBytes(digest); !valid {
				return false
			}
		} else {
			var result string
			if json.Unmarshal(frame["result"], &result) != nil || !app.ValidConversationRouteModelOutput(result) || result == "" {
				return false
			}
		}
	case "main_conversation_failed":
		var code, reason string
		var exited bool
		_ = json.Unmarshal(frame["code"], &code)
		_ = json.Unmarshal(frame["reason"], &reason)
		_ = json.Unmarshal(frame["process_exited"], &exited)
		if code == "" || len(code) > 128 || exited != (reason != "") {
			return false
		}
	case "main_conversation_terminated":
		var reason, state string
		var exited bool
		_ = json.Unmarshal(frame["reason"], &reason)
		_ = json.Unmarshal(frame["state"], &state)
		_ = json.Unmarshal(frame["process_exited"], &exited)
		if reason == "" || len(reason) > 128 || state != "cancelled" || !exited {
			return false
		}
	}
	return true
}

func (s *cloudDSHAccountRuntimeSession) removeMainConversation(sessionID string, mainConversation *cloudDSHAccountMainConversation) error {
	s.mu.Lock()
	if current := s.mainConversations[sessionID]; current == mainConversation {
		delete(s.mainConversations, sessionID)
	}
	s.mu.Unlock()
	mainConversation.releaseSlot()
	return nil
}

func (m *CloudDSHAccountRuntimeManager) StopMainConversation(ctx context.Context, session *cloudDSHAccountRuntimeSession,
	mainConversation *cloudDSHAccountMainConversation, identity app.ConversationMainAgentIdentity, sequence int64) error {
	stableIdentity := cloudDSHMainConversationIdentityForApp(identity)
	if ctx == nil || session == nil || mainConversation == nil || sequence < 1 || mainConversation.sequence != sequence ||
		mainConversation.identity != stableIdentity {
		return errors.New("main conversation stop context and runtime are required")
	}
	session.mu.Lock()
	current := session.mainConversations[identity.SessionID] == mainConversation
	session.mu.Unlock()
	if !current {
		return nil
	}
	mainConversation.mu.Lock()
	terminal := mainConversation.terminal
	mainConversation.mu.Unlock()
	if !terminal {
		if err := session.writeMainConversationFrame(ctx, mainConversation, identity, sequence,
			map[string]any{"type": "main_conversation_cancel", "context_role": cloudDSHMainConversationRole,
				"conversation_id": identity.ConversationID, "owner_id": identity.OwnerID, "actor_id": identity.ActorID,
				"agent_id": identity.AgentID, "generation": identity.Generation, "session_id": identity.SessionID,
				"message_id": mainConversation.messageID, "authorization_version": mainConversation.authorizationVersion}); err != nil {
			return err
		}
		select {
		case <-mainConversation.finished:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return session.removeMainConversation(identity.SessionID, mainConversation)
}
