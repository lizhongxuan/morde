package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/execution"
	"morde/server/internal/domain/task"
	"morde/server/internal/dshguardian"
)

type CloudDSHAccountRuntimeControl interface {
	Start(context.Context, app.AccountAgentRuntimeStart) (app.AccountAgentRuntime, bool, error)
	Ready(context.Context, app.AccountAgentRuntimeFence) (app.AccountAgentRuntime, error)
	Fail(context.Context, app.AccountAgentRuntimeFence, execution.RuntimeFailureReason) error
	Renew(context.Context, app.AccountAgentRuntimeFence, time.Duration) (app.AccountAgentRuntime, error)
	Get(context.Context, string) (app.AccountAgentRuntime, bool, error)
	StopIdentity(context.Context, string) (app.AccountAgentRuntimeStopIdentity, error)
	ListAccountAgentRuntimeStopCandidates(context.Context, int) ([]app.AccountAgentRuntimeStopIdentity, error)
	ListPendingAccountAgentRuntimeStopAttestations(context.Context, int, app.AccountAgentRuntimeStopVerifier) ([]app.AccountAgentRuntimeStopAttestation, error)
	MarkAccountAgentRuntimeStopAttestationAcknowledged(context.Context, app.AccountAgentRuntimeStopAttestation,
		app.AccountAgentRuntimeStopVerifier) (bool, error)
	RequestStop(context.Context, app.AccountAgentRuntimeFence) (app.AccountAgentRuntime, error)
	ConfirmGuardianStopped(context.Context, app.AccountAgentRuntimeStopAttestation, app.AccountAgentRuntimeStopVerifier) (bool, error)
}

type CloudDSHAccountRuntimeProcess struct {
	ContainerID   string
	ContainerName string
	Input         io.WriteCloser
	Output        io.ReadCloser
}

type CloudDSHAccountRuntimeSupervisor interface {
	StartAccountRuntime(context.Context, app.AccountAgentRuntimeFence, []byte, time.Time) (CloudDSHAccountRuntimeProcess, error)
	RenewAccountRuntime(context.Context, app.AccountAgentRuntimeFence, string, time.Time) error
	StopAccountRuntime(context.Context, app.AccountAgentRuntimeFence, string) (app.AccountAgentRuntimeStopAttestation, error)
	RecoverAccountRuntimeStopped(context.Context, app.AccountAgentRuntimeFence, string) (app.AccountAgentRuntimeStopAttestation, error)
}

type CloudDSHAccountRuntimeTaskGuardian interface {
	ArmTaskProcess(context.Context, dshguardian.TaskProcessGuard) error
	StartedTaskProcess(context.Context, dshguardian.TaskProcessGuard) error
	RenewTaskProcess(context.Context, dshguardian.TaskProcessGuard) error
	StopTaskProcess(context.Context, dshguardian.TaskProcessGuard) (app.AccountAgentTaskStopAttestation, error)
	RecoverTaskProcessStopped(context.Context, app.AccountAgentRuntimeFence, app.AgentInstanceFence, string) (app.AccountAgentTaskStopAttestation, error)
	AcknowledgeTaskProcessStopped(context.Context, app.AccountAgentRuntimeFence, app.AgentInstanceFence, string, string) error
	AcknowledgeAccountRuntimeStopped(context.Context, app.AccountAgentRuntimeFence, string, string) error
}

type CloudDSHTaskStopConfirmer interface {
	ConfirmTaskStopped(context.Context, app.AccountAgentTaskStopAttestation) (bool, error)
	ListPendingAccountAgentTaskStopAttestations(context.Context, int) ([]app.AccountAgentTaskStopAttestation, error)
	MarkAccountAgentTaskStopAttestationAcknowledged(context.Context, app.AccountAgentTaskStopAttestation) (bool, error)
}

type CloudDSHTaskStopRecoveryIdentityProvider interface {
	ExpiredAccountAgentTaskStopRecoveryIdentity(context.Context, app.TaskStopClaim) (app.AccountAgentTaskStopRecoveryIdentity, bool, error)
}

type CloudDSHAccountRuntimeManagerOptions struct {
	Control      CloudDSHAccountRuntimeControl
	Supervisor   CloudDSHAccountRuntimeSupervisor
	Guardian     CloudDSHAccountRuntimeTaskGuardian
	StopVerifier app.AccountAgentRuntimeStopVerifier
	TaskStopper  CloudDSHTaskStopConfirmer
	LeaseOwner   string
	MaxTasks     int
}

type CloudDSHAccountRuntimeManager struct {
	options  CloudDSHAccountRuntimeManagerOptions
	mu       sync.Mutex
	sessions map[string]*cloudDSHAccountRuntimeSession
	keys     map[string]*cloudDSHAccountRuntimeKeyLock
}

type cloudDSHAccountRuntimeKeyLock struct {
	mu   sync.Mutex
	refs int
}

type cloudDSHRuntimeStartupError struct {
	stage   string
	message string
	err     error
}

// This is the account Runtime wire contract, independent of checkpoint engine version.
const cloudDSHAccountRuntimeProtocolVersion = 3

func (e *cloudDSHRuntimeStartupError) Error() string               { return e.message }
func (e *cloudDSHRuntimeStartupError) Unwrap() error               { return e.err }
func (e *cloudDSHRuntimeStartupError) RuntimeStartupStage() string { return e.stage }

func cloudDSHStartupFailure(stage, message string, err error) error {
	return &cloudDSHRuntimeStartupError{stage: stage, message: message, err: err}
}

func NewCloudDSHAccountRuntimeManager(options CloudDSHAccountRuntimeManagerOptions) (*CloudDSHAccountRuntimeManager, error) {
	if options.Control == nil || options.Supervisor == nil || options.Guardian == nil || options.StopVerifier == nil ||
		options.TaskStopper == nil || options.LeaseOwner == "" || options.MaxTasks < 1 || options.MaxTasks > 16 {
		return nil, errors.New("account Agent Runtime dependencies and quota are required")
	}
	return &CloudDSHAccountRuntimeManager{options: options, sessions: make(map[string]*cloudDSHAccountRuntimeSession),
		keys: make(map[string]*cloudDSHAccountRuntimeKeyLock)}, nil
}

func (m *CloudDSHAccountRuntimeManager) lockConversation(conversationID string) func() {
	m.mu.Lock()
	key := m.keys[conversationID]
	if key == nil {
		key = &cloudDSHAccountRuntimeKeyLock{}
		m.keys[conversationID] = key
	}
	key.refs++
	m.mu.Unlock()

	key.mu.Lock()
	return func() {
		key.mu.Unlock()
		m.mu.Lock()
		key.refs--
		if key.refs == 0 {
			delete(m.keys, conversationID)
		}
		m.mu.Unlock()
	}
}

func (m *CloudDSHAccountRuntimeManager) markRuntimeFailed(ctx context.Context, fence app.AccountAgentRuntimeFence, reason execution.RuntimeFailureReason) error {
	if ctx == nil {
		ctx = context.Background()
	}
	failedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return m.options.Control.Fail(failedCtx, fence, reason)
}

func (m *CloudDSHAccountRuntimeManager) Acquire(ctx context.Context, ownerID, conversationID string) (*cloudDSHAccountRuntimeSession, error) {
	if ctx == nil || !app.ValidAccountAgentRuntimeOwnerID(ownerID) || !domain.ValidConversationID(conversationID) {
		return nil, errors.New("conversation Agent Runtime identity is invalid")
	}
	unlock := m.lockConversation(conversationID)
	defer unlock()
	m.mu.Lock()
	session := m.sessions[conversationID]
	m.mu.Unlock()
	if session != nil && !session.closed() {
		if session.runtime.Fence.OwnerID != ownerID {
			return nil, errors.New("conversation Agent Runtime owner does not match")
		}
		if err := m.renewAccountRuntime(ctx, session); err != nil {
			session.fail(err)
			return nil, err
		}
		return session, nil
	}
	m.mu.Lock()
	if m.sessions[conversationID] == session {
		delete(m.sessions, conversationID)
	}
	m.mu.Unlock()
	current, found, err := m.options.Control.Get(ctx, conversationID)
	if err != nil {
		return nil, cloudDSHStartupFailure("runtime_control_read", "account Agent Runtime state is unavailable", err)
	}
	if found && current.Fence.OwnerID != ownerID {
		return nil, errors.New("conversation Agent Runtime owner does not match")
	}
	if found && current.State != app.AccountAgentRuntimeStopped {
		if current.State != app.AccountAgentRuntimeStopping && time.Until(current.LeaseExpiresAt) > 0 {
			// A failed start keeps its lease until Guardian can attest the stop.
			// A subsequent coordinator can still use the text-only fallback.
			if current.State == app.AccountAgentRuntimeFailed && current.FailureReason == execution.RuntimeFailureStartup {
				return nil, cloudDSHStartupFailure("stale_runtime_recovery", "previous account Agent Runtime startup failed and is awaiting recovery", nil)
			}
			return nil, errors.New("account Agent Runtime lease is active in another worker")
		}
		if err := m.stopUnattachedRuntime(ctx, current.Fence); err != nil {
			return nil, cloudDSHStartupFailure("stale_runtime_recovery", "stale account Agent Runtime could not be recovered", err)
		}
	}
	runtimeID, err := randomCloudDSHID("runtime_")
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, 32)
	if _, err := randRead(nonce); err != nil {
		return nil, err
	}
	runtime, replayed, err := m.options.Control.Start(ctx, app.AccountAgentRuntimeStart{OwnerID: ownerID, ConversationID: conversationID, RuntimeID: runtimeID,
		LeaseOwner: m.options.LeaseOwner, SupervisorNonce: nonce, MaxConcurrentTasks: m.options.MaxTasks, LeaseDuration: app.MaxAgentLease})
	if err != nil {
		return nil, cloudDSHStartupFailure("runtime_control_start", "account Agent Runtime start was not confirmed", err)
	}
	if replayed || runtime.State != app.AccountAgentRuntimeStarting || !validCloudDSHLease(runtime.LeaseExpiresAt) {
		return nil, cloudDSHStartupFailure("runtime_control_start_validation", "account Agent Runtime start was not newly confirmed", nil)
	}
	failStartup := func(cause error) error {
		if err := m.markRuntimeFailed(ctx, runtime.Fence, execution.RuntimeFailureStartup); err != nil {
			return errors.Join(cause, fmt.Errorf("persist failed account Agent Runtime state: %w", err))
		}
		return cause
	}
	process, err := m.options.Supervisor.StartAccountRuntime(ctx, runtime.Fence, nonce, runtime.LeaseExpiresAt)
	if err != nil {
		var staged interface{ RuntimeStartupStage() string }
		if errors.As(err, &staged) {
			return nil, failStartup(err)
		}
		return nil, failStartup(cloudDSHStartupFailure("runtime_supervisor_start", "account Agent Runtime container could not start", err))
	}
	if process.Input == nil || process.Output == nil || process.ContainerID == "" || process.ContainerName == "" {
		if process.Input != nil {
			_ = process.Input.Close()
		}
		if process.Output != nil {
			_ = process.Output.Close()
		}
		return nil, failStartup(cloudDSHStartupFailure("runtime_process_pipes", "account Agent Runtime supervisor returned incomplete pipes", nil))
	}
	frames := make(chan cloudDSHRead, 32)
	// The account Runtime outlives the Task that first acquires it.
	go readCloudDSHFrames(context.Background(), process.Output, frames)
	start := map[string]any{"type": "runtime_start", "version": 1, "server_instance_id": runtime.Fence.ServiceInstanceID,
		"owner_id": runtime.Fence.OwnerID, "runtime_id": runtime.Fence.RuntimeID,
		"runtime_generation": runtime.Fence.RuntimeGeneration, "max_concurrent_tasks": runtime.MaxConcurrentTasks}
	if err := writeCloudDSHFrame(ctx, process.Input, start); err != nil {
		_ = process.Input.Close()
		_ = process.Output.Close()
		return nil, failStartup(cloudDSHStartupFailure("runtime_handshake_write", "account Agent Runtime handshake could not start", err))
	}
	select {
	case <-ctx.Done():
		_ = process.Input.Close()
		_ = process.Output.Close()
		return nil, failStartup(cloudDSHStartupFailure("runtime_handshake_timeout", "account Agent Runtime handshake did not complete", ctx.Err()))
	case item := <-frames:
		stage := "runtime_handshake_response"
		if item.err == nil {
			stage = accountRuntimeReadyFailureStage(item.frame, runtime)
		}
		if stage != "" {
			_ = process.Input.Close()
			_ = process.Output.Close()
			return nil, failStartup(cloudDSHStartupFailure(stage, "account Agent Runtime handshake is invalid or incompatible", item.err))
		}
	}
	ready, err := m.options.Control.Ready(ctx, runtime.Fence)
	if err != nil || ready.Fence != runtime.Fence || ready.State != app.AccountAgentRuntimeRunning {
		_ = process.Input.Close()
		_ = process.Output.Close()
		return nil, failStartup(cloudDSHStartupFailure("runtime_control_ready", "account Agent Runtime ready state was not persisted", err))
	}
	session = &cloudDSHAccountRuntimeSession{manager: m, runtime: ready, process: process, frames: frames,
		leaseExpiresAt: ready.LeaseExpiresAt, tasks: make(map[app.AgentInstanceFence]*cloudDSHAccountTask),
		coordinators: make(map[string]*cloudDSHAccountCoordinator), coordinatorSlots: make(chan struct{}, max(1, ready.MaxConcurrentTasks)),
		mainConversations:     make(map[string]*cloudDSHAccountMainConversation),
		mainConversationSlots: make(chan struct{}, max(1, ready.MaxConcurrentTasks)),
		reviews:               make(map[string]*cloudDSHTaskValidationReview), reviewSlots: make(chan struct{}, max(1, ready.MaxConcurrentTasks)),
		stopped: make(map[cloudDSHTaskRuntimeIdentity]struct{}),
		input:   &cloudDSHRuntimeInput{target: process.Input}}
	go session.route()
	m.mu.Lock()
	m.sessions[conversationID] = session
	m.mu.Unlock()
	return session, nil
}

func validAccountRuntimeReady(raw []byte, runtime app.AccountAgentRuntime) bool {
	return accountRuntimeReadyFailureStage(raw, runtime) == ""
}

func accountRuntimeReadyFailureStage(raw []byte, runtime app.AccountAgentRuntime) string {
	const invalid = "runtime_handshake_response"
	const mismatch = "runtime_protocol_mismatch"
	if !uniqueCloudDSHJSON(raw) {
		return invalid
	}
	var frame struct {
		Type       string          `json:"type"`
		Version    int             `json:"version"`
		ServerID   string          `json:"server_instance_id"`
		OwnerID    string          `json:"owner_id"`
		RuntimeID  string          `json:"runtime_id"`
		Generation int64           `json:"runtime_generation"`
		MaxTasks   int             `json:"max_concurrent_tasks"`
		Engine     string          `json:"engine_version"`
		Protocol   json.RawMessage `json:"runtime_protocol_version"`
	}
	var keys map[string]json.RawMessage
	expectedKeys := []string{"type", "version", "server_instance_id", "owner_id", "runtime_id", "runtime_generation",
		"max_concurrent_tasks", "engine_version"}
	if json.Unmarshal(raw, &keys) != nil || (len(keys) != len(expectedKeys) && len(keys) != len(expectedKeys)+1) {
		return invalid
	}
	for _, key := range expectedKeys {
		if _, ok := keys[key]; !ok {
			return invalid
		}
	}
	_, hasProtocol := keys["runtime_protocol_version"]
	if len(keys) == len(expectedKeys)+1 && !hasProtocol {
		return invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&frame) != nil {
		return invalid
	}
	if frame.Type != "runtime_ready" || frame.Version != 1 || frame.ServerID != runtime.Fence.ServiceInstanceID ||
		frame.OwnerID != runtime.Fence.OwnerID || frame.RuntimeID != runtime.Fence.RuntimeID ||
		frame.Generation != runtime.Fence.RuntimeGeneration || frame.MaxTasks != runtime.MaxConcurrentTasks ||
		frame.Engine != cloudDSHEngineVersion {
		return invalid
	}
	if !hasProtocol {
		return mismatch
	}
	var protocol int
	if json.Unmarshal(frame.Protocol, &protocol) != nil || protocol < 1 {
		return invalid
	}
	if protocol != cloudDSHAccountRuntimeProtocolVersion {
		return mismatch
	}
	return ""
}

func (m *CloudDSHAccountRuntimeManager) stopUnattachedRuntime(ctx context.Context, fence app.AccountAgentRuntimeFence) error {
	current, found, err := m.options.Control.Get(ctx, fence.ConversationID)
	if err != nil || !found || current.Fence != fence {
		return errors.New("account Agent Runtime stop state is unavailable")
	}
	if current.State == app.AccountAgentRuntimeStopped {
		return nil
	}
	identity, err := m.options.Control.StopIdentity(ctx, fence.ConversationID)
	if err != nil || identity.Fence != fence || identity.NonceSHA256 == "" {
		return errors.New("stale account Agent Runtime stop identity is unavailable")
	}
	if current.State != app.AccountAgentRuntimeStopping && current.State != app.AccountAgentRuntimeFailed &&
		time.Until(current.LeaseExpiresAt) > 0 {
		return errors.New("account Agent Runtime lease is still active")
	}
	attestation, err := m.options.Supervisor.RecoverAccountRuntimeStopped(ctx, fence, identity.NonceSHA256)
	if err != nil {
		if current.State != app.AccountAgentRuntimeStopping && current.State != app.AccountAgentRuntimeFailed {
			if _, err = m.options.Control.RequestStop(ctx, fence); err != nil {
				return errors.New("stale account Agent Runtime stop intent could not be persisted")
			}
		}
		attestation, err = m.options.Supervisor.StopAccountRuntime(ctx, fence, identity.NonceSHA256)
	}
	if err != nil {
		return errors.New("stale account Agent Runtime destruction is unconfirmed")
	}
	if _, err := m.options.Control.ConfirmGuardianStopped(ctx, attestation, m.options.StopVerifier); err != nil {
		return fmt.Errorf("persist Guardian stop proof for account Agent Runtime: %w", err)
	}
	if err := m.acknowledgeAccountRuntimeStopProof(ctx, attestation); err != nil {
		return err
	}
	return nil
}

func (m *CloudDSHAccountRuntimeManager) Run(ctx context.Context) error {
	if ctx == nil {
		return errors.New("account Agent Runtime lifecycle context is required")
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := m.reapStopCandidates(ctx); err != nil {
			return err
		}
		if err := m.renewIdleSessions(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (m *CloudDSHAccountRuntimeManager) renewIdleSessions(ctx context.Context) error {
	m.mu.Lock()
	sessions := make(map[string]*cloudDSHAccountRuntimeSession, len(m.sessions))
	for conversationID, session := range m.sessions {
		sessions[conversationID] = session
	}
	m.mu.Unlock()
	for conversationID, session := range sessions {
		unlock := m.lockConversation(conversationID)
		m.mu.Lock()
		current := m.sessions[conversationID]
		m.mu.Unlock()
		if current != session {
			unlock()
			continue
		}
		session.mu.Lock()
		idle := session.failed == nil && !session.hasActiveWorkLocked(nil)
		session.mu.Unlock()
		if !idle {
			unlock()
			continue
		}
		session.renewMu.Lock()
		expiresAt := session.leaseExpiresAt
		session.renewMu.Unlock()
		if time.Until(expiresAt) > app.MaxAgentLease/3 {
			unlock()
			continue
		}
		if err := m.renewAccountRuntime(ctx, session); err != nil {
			session.fail(err)
			unlock()
			return fmt.Errorf("renew idle conversation Agent Runtime %s: %w", conversationID, err)
		}
		unlock()
	}
	return nil
}

func (m *CloudDSHAccountRuntimeManager) reapStopCandidates(ctx context.Context) error {
	if err := m.reapTaskStopProofAcknowledgements(ctx); err != nil {
		return err
	}
	if err := m.reapAccountRuntimeStopProofAcknowledgements(ctx); err != nil {
		return err
	}
	candidates, err := m.options.Control.ListAccountAgentRuntimeStopCandidates(ctx, app.MaxAccountAgentRuntimeStopCandidates)
	if err != nil {
		return fmt.Errorf("list account Agent Runtime stop candidates: %w", err)
	}
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		unlock := m.lockConversation(candidate.Fence.ConversationID)
		m.mu.Lock()
		session := m.sessions[candidate.Fence.ConversationID]
		m.mu.Unlock()
		if session != nil {
			session.mu.Lock()
			activeWork := session.hasActiveWorkLocked(nil)
			if !activeWork {
				session.stopping = true
			}
			session.mu.Unlock()
			if activeWork {
				unlock()
				continue
			}
		}
		if err := m.stopUnattachedRuntime(ctx, candidate.Fence); err != nil {
			unlock()
			return fmt.Errorf("stop account Agent Runtime %s: %w", candidate.Fence.OwnerID, err)
		}
		m.mu.Lock()
		if m.sessions[candidate.Fence.ConversationID] == session {
			delete(m.sessions, candidate.Fence.ConversationID)
		}
		m.mu.Unlock()
		if session != nil {
			session.fail(errors.New("account Agent Runtime was stopped by lifecycle recovery"))
			_ = session.process.Input.Close()
			_ = session.process.Output.Close()
		}
		unlock()
	}
	return nil
}

func (m *CloudDSHAccountRuntimeManager) reapTaskStopProofAcknowledgements(ctx context.Context) error {
	attestations, err := m.options.TaskStopper.ListPendingAccountAgentTaskStopAttestations(ctx, app.MaxAccountAgentRuntimeStopCandidates)
	if err != nil {
		return fmt.Errorf("list pending Guardian Task proof acknowledgements: %w", err)
	}
	for _, attestation := range attestations {
		if err := m.acknowledgeTaskStopProof(ctx, attestation); err != nil {
			return err
		}
	}
	return nil
}

func (m *CloudDSHAccountRuntimeManager) acknowledgeTaskStopProof(ctx context.Context, attestation app.AccountAgentTaskStopAttestation) error {
	if err := m.options.Guardian.AcknowledgeTaskProcessStopped(ctx, attestation.RuntimeFence,
		attestation.TaskFence, attestation.NonceSHA256, attestation.ProofSHA256); err != nil {
		return fmt.Errorf("acknowledge Guardian Task stop proof for task %s: %w", attestation.TaskFence.TaskID, err)
	}
	if _, err := m.options.TaskStopper.MarkAccountAgentTaskStopAttestationAcknowledged(ctx, attestation); err != nil {
		return fmt.Errorf("persist Guardian Task stop proof acknowledgement for task %s: %w", attestation.TaskFence.TaskID, err)
	}
	return nil
}

// ReconcileExpiredTaskAgentStop recovers only the current pending stop claim's
// expired Agent generation. Guardian destroys that exact Task cgroup, then the
// existing app verifier, DB proof write and Guardian/DB acknowledgement path
// durably converge it. The shared Runtime and sibling Task processes are never
// stopped by this path.
func (m *CloudDSHAccountRuntimeManager) ReconcileExpiredTaskAgentStop(ctx context.Context, claim app.TaskStopClaim) error {
	if ctx == nil || ctx.Err() != nil {
		return errors.New("guardian Task stop recovery context is unavailable")
	}
	provider, ok := m.options.TaskStopper.(CloudDSHTaskStopRecoveryIdentityProvider)
	if !ok {
		return errors.New("account Task Guardian recovery identity provider is unavailable")
	}
	identity, ready, err := provider.ExpiredAccountAgentTaskStopRecoveryIdentity(ctx, claim)
	if err != nil {
		return fmt.Errorf("load exact expired Task Guardian recovery identity: %w", err)
	}
	if !ready {
		return m.reapTaskStopProofAcknowledgements(ctx)
	}
	attestation, err := m.options.Guardian.RecoverTaskProcessStopped(ctx, identity.RuntimeFence, identity.TaskFence, identity.NonceSHA256)
	if err != nil {
		return fmt.Errorf("guardian could not recover exact expired Task process: %w", err)
	}
	if attestation.RuntimeFence != identity.RuntimeFence || attestation.TaskFence != identity.TaskFence ||
		attestation.NonceSHA256 != identity.NonceSHA256 || attestation.ExpiresAt.IsZero() ||
		attestation.ExpiresAt.After(time.Now()) || !attestation.Destroyed || attestation.ProofSHA256 == "" {
		return errors.New("guardian Task stop proof did not match the exact expired recovery identity")
	}
	if _, err := m.options.TaskStopper.ConfirmTaskStopped(ctx, attestation); err != nil {
		return fmt.Errorf("persist verified Guardian Task process stop proof: %w", err)
	}
	return m.acknowledgeTaskStopProof(ctx, attestation)
}

func (m *CloudDSHAccountRuntimeManager) reapAccountRuntimeStopProofAcknowledgements(ctx context.Context) error {
	attestations, err := m.options.Control.ListPendingAccountAgentRuntimeStopAttestations(ctx,
		app.MaxAccountAgentRuntimeStopCandidates, m.options.StopVerifier)
	if err != nil {
		return fmt.Errorf("list pending Guardian account Runtime proof acknowledgements: %w", err)
	}
	for _, attestation := range attestations {
		if err := m.acknowledgeAccountRuntimeStopProof(ctx, attestation); err != nil {
			return err
		}
	}
	return nil
}

func (m *CloudDSHAccountRuntimeManager) acknowledgeAccountRuntimeStopProof(ctx context.Context,
	attestation app.AccountAgentRuntimeStopAttestation) error {
	if attestation.StartAborted {
		return nil
	}
	if err := m.options.Guardian.AcknowledgeAccountRuntimeStopped(ctx, attestation.Fence,
		attestation.NonceSHA256, attestation.ProofSHA256); err != nil {
		return fmt.Errorf("acknowledge Guardian account Runtime proof for owner %s: %w", attestation.Fence.OwnerID, err)
	}
	if _, err := m.options.Control.MarkAccountAgentRuntimeStopAttestationAcknowledged(ctx, attestation,
		m.options.StopVerifier); err != nil {
		return fmt.Errorf("persist Guardian account Runtime proof acknowledgement for owner %s: %w", attestation.Fence.OwnerID, err)
	}
	return nil
}

func (m *CloudDSHAccountRuntimeManager) renewAccountRuntime(ctx context.Context, session *cloudDSHAccountRuntimeSession) error {
	session.renewMu.Lock()
	defer session.renewMu.Unlock()
	lease, err := m.options.Control.Renew(ctx, session.runtime.Fence, app.MaxAgentLease)
	if err != nil || lease.Fence != session.runtime.Fence || !validCloudDSHLease(lease.LeaseExpiresAt) {
		return errors.New("account Agent Runtime lease renewal failed")
	}
	if err := m.options.Supervisor.RenewAccountRuntime(ctx, lease.Fence, session.runtime.NonceSHA256, lease.LeaseExpiresAt); err != nil {
		return errors.New("account Agent Runtime Guardian renewal failed")
	}
	session.leaseExpiresAt = lease.LeaseExpiresAt
	return nil
}

type cloudDSHAccountRuntimeSession struct {
	manager                  *CloudDSHAccountRuntimeManager
	runtime                  app.AccountAgentRuntime
	leaseExpiresAt           time.Time
	process                  CloudDSHAccountRuntimeProcess
	frames                   <-chan cloudDSHRead
	input                    *cloudDSHRuntimeInput
	mu                       sync.Mutex
	startMu                  sync.Mutex
	coordinatorStartMu       sync.Mutex
	reviewStartMu            sync.Mutex
	renewMu                  sync.Mutex
	tasks                    map[app.AgentInstanceFence]*cloudDSHAccountTask
	coordinators             map[string]*cloudDSHAccountCoordinator
	mainConversations        map[string]*cloudDSHAccountMainConversation
	reviews                  map[string]*cloudDSHTaskValidationReview
	coordinatorSlots         chan struct{}
	coordinatorSequence      int64
	mainConversationSlots    chan struct{}
	mainConversationSequence int64
	reviewSlots              chan struct{}
	reviewSequence           int64
	stopped                  map[cloudDSHTaskRuntimeIdentity]struct{}
	failed                   error
	stopping                 bool
}

type cloudDSHTaskRuntimeIdentity struct {
	cloudDSHIdentity
	RuntimeSequence int64 `json:"runtime_sequence"`
}

func (s *cloudDSHAccountRuntimeSession) closed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed != nil || s.stopping
}

// hasActiveWorkLocked must be called with s.mu held. A shared Runtime remains
// in use while either a Task process or a conversation coordinator is active.
func (s *cloudDSHAccountRuntimeSession) hasActiveWorkLocked(exceptTask *cloudDSHAccountTask) bool {
	for _, task := range s.tasks {
		if task != exceptTask {
			return true
		}
	}
	for _, coordinator := range s.coordinators {
		if coordinator != nil {
			return true
		}
	}
	for _, mainConversation := range s.mainConversations {
		if mainConversation != nil {
			return true
		}
	}
	for _, review := range s.reviews {
		if review != nil {
			return true
		}
	}
	return false
}

func (s *cloudDSHAccountRuntimeSession) fail(err error) {
	if err == nil {
		err = errors.New("account Agent Runtime stream ended")
	}
	s.mu.Lock()
	markFailed := false
	if s.failed == nil {
		s.failed = err
		markFailed = true
	}
	tasks := make([]*cloudDSHAccountTask, 0, len(s.tasks))
	for _, task := range s.tasks {
		tasks = append(tasks, task)
	}
	coordinators := make([]*cloudDSHAccountCoordinator, 0, len(s.coordinators))
	for _, coordinator := range s.coordinators {
		coordinators = append(coordinators, coordinator)
	}
	mainConversations := make([]*cloudDSHAccountMainConversation, 0, len(s.mainConversations))
	for _, mainConversation := range s.mainConversations {
		mainConversations = append(mainConversations, mainConversation)
	}
	reviews := make([]*cloudDSHTaskValidationReview, 0, len(s.reviews))
	for _, review := range s.reviews {
		reviews = append(reviews, review)
	}
	s.mu.Unlock()
	for _, task := range tasks {
		task.fail(err)
	}
	for _, coordinator := range coordinators {
		coordinator.fail(err)
	}
	for _, mainConversation := range mainConversations {
		mainConversation.fail(err)
	}
	for _, review := range reviews {
		review.fail(err)
	}
	if markFailed {
		_ = s.manager.markRuntimeFailed(context.Background(), s.runtime.Fence, execution.RuntimeFailureRuntime)
	}
}

func (s *cloudDSHAccountRuntimeSession) route() {
	for item := range s.frames {
		if item.err != nil {
			s.fail(item.err)
			return
		}
		if err := s.routeFrame(item.frame); err != nil {
			s.fail(err)
			return
		}
	}
	s.fail(errors.New("account Agent Runtime output closed"))
}

// Request and tool argument digests cover their original JSON bytes, not a re-encoding.
func marshalCloudDSHRawFrame(frame map[string]json.RawMessage) ([]byte, error) {
	var output bytes.Buffer
	output.WriteByte('{')
	for key, value := range frame {
		if !utf8.Valid(value) || !json.Valid(value) {
			return nil, errors.New("account Agent Runtime frame contains invalid JSON")
		}
		if output.Len() > 1 {
			output.WriteByte(',')
		}
		name, _ := json.Marshal(key)
		output.Write(name)
		output.WriteByte(':')
		output.Write(value)
	}
	output.WriteByte('}')
	return output.Bytes(), nil
}

func (s *cloudDSHAccountRuntimeSession) routeFrame(raw []byte) error {
	var frame map[string]json.RawMessage
	if !uniqueCloudDSHJSON(raw) || json.Unmarshal(raw, &frame) != nil || frame == nil {
		return errors.New("account Agent Runtime frame is invalid")
	}
	var kind string
	if json.Unmarshal(frame["type"], &kind) != nil {
		return errors.New("account Agent Runtime frame type is missing")
	}
	if kind == "runtime_stopped" || kind == "protocol_error" {
		var code string
		if len(frame["code"]) <= 64 {
			_ = json.Unmarshal(frame["code"], &code)
		}
		// Do not persist arbitrary Runtime text. A fenced protocol rejection
		// carries a bounded diagnostic; the normal stop behavior is unchanged.
		if kind == "protocol_error" && s.validateRuntimeIdentity(frame) == nil {
			switch code {
			case "invalid_task_start":
				return cloudDSHStartupFailure("task_protocol_start_invalid", "account Agent Runtime rejected the Task start frame", nil)
			case "task_capacity_exceeded", "duplicate_task", "stale_runtime_sequence", "runtime_sequence_conflict", "task_start_already_settled":
				return cloudDSHStartupFailure("task_protocol_admission_rejected", "account Agent Runtime rejected Task admission", nil)
			case "invalid_task_process_admission", "task_process_admission_mismatch":
				return cloudDSHStartupFailure("task_process_admission_rejected", "account Agent Runtime rejected isolated Task admission", nil)
			}
		}
		if code != "" {
			return fmt.Errorf("account Agent Runtime stopped: %s (%s)", kind, code)
		}
		return fmt.Errorf("account Agent Runtime stopped: %s", kind)
	}
	if err := s.validateRuntimeIdentity(frame); err != nil {
		return err
	}
	var role string
	_ = json.Unmarshal(frame["context_role"], &role)
	if role == cloudDSHTaskValidationReviewRole || kind == "task_validation_review_process_ready" ||
		kind == "task_validation_review_started" || kind == "task_validation_review_settled" ||
		kind == "task_validation_review_cancelled" || kind == "task_validation_review_failed" ||
		kind == "task_validation_review_terminated" {
		return s.routeTaskValidationReviewFrame(kind, frame)
	}
	if role == cloudDSHMainConversationRole || kind == "main_conversation_process_ready" || kind == "main_conversation_started" ||
		kind == "main_conversation_settled" || kind == "main_conversation_failed" || kind == "main_conversation_terminated" {
		return s.routeMainConversationFrame(kind, frame)
	}
	if role == "coordinator" || kind == "coordinator_process_ready" || kind == "coordinator_started" ||
		kind == "coordinator_settled" || kind == "coordinator_failed" || kind == "coordinator_terminated" {
		return s.routeCoordinatorFrame(kind, frame)
	}
	var taskIdentity cloudDSHTaskRuntimeIdentity
	if json.Unmarshal(raw, &taskIdentity) != nil || !cloudDSHIdentityValid(taskIdentity.cloudDSHIdentity) || taskIdentity.RuntimeSequence < 1 {
		return errors.New("account Agent Runtime Task fence is invalid")
	}
	identity := taskIdentity.cloudDSHIdentity
	s.mu.Lock()
	var task *cloudDSHAccountTask
	var taskWithSameID *cloudDSHAccountTask
	for fence, candidate := range s.tasks {
		if fence.TaskID == identity.TaskID {
			taskWithSameID = candidate
			if candidate.sequence == taskIdentity.RuntimeSequence {
				task = candidate
				break
			}
		}
	}
	if _, stopped := s.stopped[taskIdentity]; stopped {
		if kind == "settled" || kind == "failed" || kind == "task_terminated" {
			delete(s.stopped, taskIdentity)
		}
		s.mu.Unlock()
		return nil
	}
	if task == nil && taskWithSameID != nil {
		s.mu.Unlock()
		return fmt.Errorf("account Agent Runtime %s frame does not match the registered Task", kind)
	}
	if task != nil && (task.fence.OwnerID != identity.OwnerID || task.fence.AgentInstanceID != identity.AgentID ||
		task.fence.AgentGeneration != identity.Generation || task.fence.AuthorizationVersion != identity.AuthorizationVersion ||
		((kind == "task_process_ready" || kind == "task_started" || kind == "task_terminated" || kind == "settled" || kind == "failed") &&
			task.fence.AgentSessionID != identity.SessionID)) {
		s.mu.Unlock()
		return fmt.Errorf("account Agent Runtime %s frame does not match the registered Task", kind)
	}
	if task != nil && (kind == "settled" || kind == "failed" || kind == "task_terminated") {
		task.terminal = true
	}
	s.mu.Unlock()
	if task == nil {
		return fmt.Errorf("account Agent Runtime %s frame names an unknown Task", kind)
	}
	switch kind {
	case "task_process_ready":
		return s.admitTaskProcess(task, frame)
	case "task_started":
		select {
		case task.started <- nil:
		default:
		}
		return nil
	case "task_terminated":
		var reason string
		if len(frame["reason"]) <= 128 {
			_ = json.Unmarshal(frame["reason"], &reason)
		}
		if reason == "task_start_failed" {
			task.fail(cloudDSHStartupFailure("task_child_start_failed", "isolated Task exited before confirming start", nil))
		} else if reason != "" {
			task.fail(errors.New("account Agent Runtime Task process exited without a result: " + reason))
		} else {
			task.fail(errors.New("account Agent Runtime Task process exited without a result"))
		}
		return nil
	}
	for _, key := range []string{"server_instance_id", "runtime_id", "runtime_generation", "runtime_sequence"} {
		delete(frame, key)
	}
	encoded, err := marshalCloudDSHRawFrame(frame)
	if err != nil {
		return errors.New("account Agent Runtime Task frame could not be decoded")
	}
	select {
	case task.events <- cloudDSHRead{frame: encoded}:
		return nil
	case <-task.ctx.Done():
		task.fail(task.ctx.Err())
		return nil
	case <-task.failed:
		return nil
	default:
		task.fail(errors.New("account Agent Runtime Task event queue is full"))
		return nil
	}
}

func (s *cloudDSHAccountRuntimeSession) validateRuntimeIdentity(frame map[string]json.RawMessage) error {
	var serverID, ownerID, runtimeID string
	var generation int64
	if json.Unmarshal(frame["server_instance_id"], &serverID) != nil || json.Unmarshal(frame["owner_id"], &ownerID) != nil ||
		json.Unmarshal(frame["runtime_id"], &runtimeID) != nil || json.Unmarshal(frame["runtime_generation"], &generation) != nil ||
		serverID != s.runtime.Fence.ServiceInstanceID || ownerID != s.runtime.Fence.OwnerID || runtimeID != s.runtime.Fence.RuntimeID || generation != s.runtime.Fence.RuntimeGeneration {
		return errors.New("account Agent Runtime frame identity does not match")
	}
	return nil
}

func (s *cloudDSHAccountRuntimeSession) routeCoordinatorFrame(kind string, frame map[string]json.RawMessage) error {
	if !validCloudDSHCoordinatorRuntimeFrame(kind, frame) {
		return errors.New("account Agent Runtime coordinator frame fields are invalid")
	}
	var sequence int64
	if json.Unmarshal(frame["runtime_sequence"], &sequence) != nil || sequence < 1 {
		return errors.New("account Agent Runtime coordinator sequence is invalid")
	}
	identity, err := decodeCloudDSHCoordinatorIdentity(frame)
	if err != nil {
		return err
	}
	identity.ServiceInstanceID = s.runtime.Fence.ServiceInstanceID
	s.mu.Lock()
	coordinator := s.coordinators[identity.SessionID]
	if coordinator == nil || coordinator.identity != identity || coordinator.sequence != sequence {
		s.mu.Unlock()
		return errors.New("account Agent Runtime coordinator attempt does not match")
	}
	if coordinator.terminal {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	switch kind {
	case "coordinator_process_ready":
		var pid int
		if json.Unmarshal(frame["container_pid"], &pid) != nil || pid < 1 {
			return errors.New("account Agent Runtime coordinator process identity is invalid")
		}
		coordinator.mu.Lock()
		if coordinator.admitted || coordinator.started {
			coordinator.mu.Unlock()
			return errors.New("account Agent Runtime coordinator process was admitted twice")
		}
		coordinator.admitted = true
		coordinator.mu.Unlock()
		return s.input.WriteFrame(coordinator.ctx, map[string]any{"type": "coordinator_process_admit",
			"server_instance_id": s.runtime.Fence.ServiceInstanceID, "owner_id": s.runtime.Fence.OwnerID,
			"runtime_id": s.runtime.Fence.RuntimeID, "runtime_generation": s.runtime.Fence.RuntimeGeneration,
			"runtime_sequence": coordinator.sequence, "context_role": "coordinator",
			"conversation_id": identity.ConversationID, "message_id": identity.MessageID, "actor_id": identity.ActorID, "agent_id": identity.AgentID,
			"generation": identity.Generation, "authorization_version": identity.AuthorizationVersion, "session_id": identity.SessionID,
			"purpose": identity.Purpose, "operation_id": identity.OperationID})
	case "coordinator_started":
		coordinator.mu.Lock()
		if !coordinator.admitted || coordinator.started {
			coordinator.mu.Unlock()
			return errors.New("account Agent Runtime coordinator start response is invalid")
		}
		coordinator.started = true
		coordinator.mu.Unlock()
		coordinator.startOnce.Do(func() { coordinator.startedResult <- nil })
		return nil
	case "coordinator_settled", "coordinator_failed", "coordinator_terminated":
		coordinator.markTerminal()
	}
	for _, key := range []string{"server_instance_id", "runtime_id", "runtime_generation", "runtime_sequence", "container_pid"} {
		delete(frame, key)
	}
	encoded, err := marshalCloudDSHRawFrame(frame)
	if err != nil {
		return errors.New("account Agent Runtime coordinator frame could not be decoded")
	}
	select {
	case coordinator.events <- cloudDSHRead{frame: encoded}:
		return nil
	case <-coordinator.ctx.Done():
		return nil
	default:
		coordinator.fail(errors.New("account Agent Runtime coordinator event queue is full"))
		return nil
	}
}

func cloudDSHIdentityValid(identity cloudDSHIdentity) bool {
	return cloudDSHID.MatchString(identity.TaskID) && cloudDSHID.MatchString(identity.OwnerID) &&
		cloudDSHID.MatchString(identity.AgentID) && cloudDSHID.MatchString(identity.SessionID) &&
		identity.Generation > 0 && identity.AuthorizationVersion > 0
}

func (s *cloudDSHAccountRuntimeSession) admitTaskProcess(task *cloudDSHAccountTask, frame map[string]json.RawMessage) error {
	var pid int
	var sequence int64
	if json.Unmarshal(frame["container_pid"], &pid) != nil || pid < 1 || json.Unmarshal(frame["runtime_sequence"], &sequence) != nil || sequence != task.sequence {
		return errors.New("account Agent Runtime Task process identity is invalid")
	}
	// Serialize Guardian operations for this task without blocking failure notifications.
	if err := task.lockGuardian(task.ctx); err != nil {
		task.fail(cloudDSHStartupFailure("task_guardian_stopping", "task process admission was stopped", err))
		return nil
	}
	task.mu.Lock()
	if task.guardianStopping || task.ctx.Err() != nil {
		task.mu.Unlock()
		task.unlockGuardian()
		task.fail(cloudDSHStartupFailure("task_guardian_stopping", "task process admission was stopped", nil))
		return nil
	}
	guard := dshguardian.TaskProcessGuard{RuntimeFence: s.runtime.Fence, TaskFence: task.fence,
		RuntimeContainerID: s.process.ContainerID, ContainerPID: pid, NonceSHA256: task.nonceSHA256, ExpiresAt: task.expiresAt}
	task.mu.Unlock()
	if err := s.manager.options.Guardian.ArmTaskProcess(task.ctx, guard); err != nil {
		task.unlockGuardian()
		task.fail(cloudDSHStartupFailure("task_guardian_arm", "guardian could not isolate the task process", err))
		return nil
	}
	task.mu.Lock()
	stopping := task.guardianStopping || task.ctx.Err() != nil
	if stopping {
		task.guard = &guard
	}
	task.mu.Unlock()
	if stopping {
		task.unlockGuardian()
		task.fail(cloudDSHStartupFailure("task_guardian_stopping", "task process admission was stopped", nil))
		return nil
	}
	if err := s.manager.options.Guardian.StartedTaskProcess(task.ctx, guard); err != nil {
		task.mu.Lock()
		task.guard = &guard
		task.mu.Unlock()
		task.unlockGuardian()
		task.fail(cloudDSHStartupFailure("task_guardian_started", "guardian could not verify the isolated task process", err))
		return nil
	}
	task.mu.Lock()
	task.guard = &guard
	stopping = task.guardianStopping || task.ctx.Err() != nil
	task.mu.Unlock()
	if stopping {
		task.unlockGuardian()
		task.fail(cloudDSHStartupFailure("task_guardian_stopping", "task process admission was stopped", nil))
		return nil
	}
	admit := map[string]any{"type": "task_process_admit", "server_instance_id": s.runtime.Fence.ServiceInstanceID,
		"runtime_id": s.runtime.Fence.RuntimeID, "runtime_generation": s.runtime.Fence.RuntimeGeneration,
		"runtime_sequence": task.sequence, "task_id": task.fence.TaskID, "owner_id": task.fence.OwnerID,
		"agent_id": task.fence.AgentInstanceID, "session_id": task.fence.AgentSessionID,
		"generation": task.fence.AgentGeneration, "authorization_version": task.fence.AuthorizationVersion}
	done, err := s.input.writeTaskAdmission(task.ctx, task, admit)
	if err != nil {
		task.unlockGuardian()
	} else {
		select {
		case err = <-done:
		case <-task.ctx.Done():
			err = context.Cause(task.ctx)
		}
	}
	if err != nil {
		task.fail(cloudDSHStartupFailure("task_process_admission_send", "account Agent Runtime could not admit the isolated Task process", err))
	}
	return nil
}

func (s *cloudDSHAccountRuntimeSession) StartTask(ctx context.Context, fence app.AgentInstanceFence, nonce []byte, lease app.AgentInstanceLease) (io.WriteCloser, io.ReadCloser, error) {
	if ctx == nil || fence.Validate() != nil || len(nonce) != 32 || lease.Fence != fence || lease.RuntimeFence == nil ||
		*lease.RuntimeFence != s.runtime.Fence || lease.RuntimeSequence < 1 || !validCloudDSHLease(lease.ExpiresAt) {
		return nil, nil, errors.New("account Agent Runtime Task lease is invalid")
	}
	if fence.OwnerID != s.runtime.Fence.OwnerID {
		return nil, nil, errors.New("account Agent Runtime Task owner does not match")
	}
	if s.runtime.MaxConcurrentTasks < 1 {
		return nil, nil, errors.New("account Agent Runtime concurrency limit is invalid")
	}
	nonceHash := sha256.Sum256(nonce)
	task := &cloudDSHAccountTask{ctx: ctx, fence: fence, sequence: lease.RuntimeSequence,
		nonceSHA256: hex.EncodeToString(nonceHash[:]), expiresAt: lease.ExpiresAt,
		events: make(chan cloudDSHRead, 32), started: make(chan error, 1), failed: make(chan struct{})}
	s.mu.Lock()
	if s.failed != nil || s.stopping || s.tasks[fence] != nil {
		s.mu.Unlock()
		return nil, nil, errors.New("account Agent Runtime is unavailable for this Task")
	}
	if len(s.tasks) >= s.runtime.MaxConcurrentTasks {
		s.mu.Unlock()
		return nil, nil, errors.New("account Agent Runtime Task concurrency limit is reached")
	}
	s.tasks[fence] = task
	s.mu.Unlock()
	ready, _ := json.Marshal(map[string]any{"type": "ready", "version": 1, "engine": "dsh", "engine_version": cloudDSHEngineVersion})
	task.events <- cloudDSHRead{frame: ready}
	pipes := &cloudDSHAccountTaskPipes{session: s, task: task, ctx: ctx}
	return pipes, pipes, nil
}

func (s *cloudDSHAccountRuntimeSession) StartCoordinator(ctx context.Context, claim app.ConversationRouteClaim,
	identity app.ConversationCoordinatorIdentity, start map[string]any) (*cloudDSHAccountCoordinator, error) {
	runtimeFence := s.runtime.Fence
	if ctx == nil || app.ValidateConversationCoordinatorIdentity(claim, identity) != nil || start == nil ||
		identity.ServiceInstanceID != runtimeFence.ServiceInstanceID || identity.OwnerID != runtimeFence.OwnerID ||
		identity.ConversationID != runtimeFence.ConversationID || s.closed() {
		return nil, errors.New("account Agent Runtime coordinator identity is invalid")
	}
	s.mu.Lock()
	if s.coordinatorSlots == nil {
		s.coordinatorSlots = make(chan struct{}, max(1, s.runtime.MaxConcurrentTasks))
	}
	slots := s.coordinatorSlots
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
	coordinator := &cloudDSHAccountCoordinator{ctx: ctx, session: s, identity: identity, events: make(chan cloudDSHRead, 32),
		startedResult: make(chan error, 1), finished: make(chan struct{}), checkpointIDs: make(map[string]struct{}),
		pageReadIDs: make(map[string]struct{}), through: -1, readThrough: -1, slots: slots}
	s.mu.Lock()
	if s.failed != nil || s.stopping || s.coordinators[identity.SessionID] != nil {
		s.mu.Unlock()
		coordinator.releaseSlot()
		return nil, errors.New("account Agent Runtime coordinator is already active")
	}
	if s.coordinatorSequence == 1<<53-1 {
		s.mu.Unlock()
		coordinator.releaseSlot()
		return nil, errors.New("account Agent Runtime coordinator sequence is exhausted")
	}
	s.coordinatorSequence++
	coordinator.sequence = s.coordinatorSequence
	s.coordinators[identity.SessionID] = coordinator
	s.mu.Unlock()

	for key, value := range map[string]any{"server_instance_id": s.runtime.Fence.ServiceInstanceID,
		"owner_id": s.runtime.Fence.OwnerID, "runtime_id": s.runtime.Fence.RuntimeID,
		"runtime_generation": s.runtime.Fence.RuntimeGeneration, "runtime_sequence": coordinator.sequence} {
		start[key] = value
	}
	if err := s.input.WriteFrame(ctx, start); err != nil {
		coordinator.fail(err)
		_ = s.removeCoordinator(identity, coordinator)
		return nil, errors.New("account Agent Runtime could not start the coordinator")
	}
	s.coordinatorStartMu.Unlock()
	sequenceLocked = false
	select {
	case err := <-coordinator.startedResult:
		if err != nil {
			_ = s.removeCoordinator(identity, coordinator)
			return nil, err
		}
		return coordinator, nil
	case <-coordinator.finished:
		_ = s.removeCoordinator(identity, coordinator)
		return nil, errors.New("account Agent Runtime coordinator ended before readiness")
	case <-ctx.Done():
		cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		_ = s.writeCoordinatorFrameForAttempt(cancelCtx, coordinator, identity, coordinator.sequence, map[string]any{"type": "coordinator_cancel",
			"context_role": "coordinator", "conversation_id": identity.ConversationID, "message_id": identity.MessageID,
			"owner_id": identity.OwnerID, "actor_id": identity.ActorID, "agent_id": identity.AgentID,
			"generation": identity.Generation, "authorization_version": identity.AuthorizationVersion, "session_id": identity.SessionID,
			"purpose": identity.Purpose, "operation_id": identity.OperationID})
		cancel()
		_ = s.removeCoordinator(identity, coordinator)
		return nil, ctx.Err()
	}
}

func (s *cloudDSHAccountRuntimeSession) writeCoordinatorFrameForAttempt(ctx context.Context, coordinator *cloudDSHAccountCoordinator,
	identity app.ConversationCoordinatorIdentity, sequence int64, frame map[string]any) error {
	if ctx == nil || coordinator == nil || sequence < 1 || coordinator.sequence != sequence || coordinator.identity != identity {
		return errors.New("coordinator runtime frame identity is invalid")
	}
	s.mu.Lock()
	valid := s.coordinators[identity.SessionID] == coordinator
	s.mu.Unlock()
	if !valid || frame["context_role"] != "coordinator" || frame["conversation_id"] != identity.ConversationID ||
		frame["message_id"] != identity.MessageID || frame["owner_id"] != identity.OwnerID || frame["actor_id"] != identity.ActorID ||
		frame["agent_id"] != identity.AgentID || frame["generation"] != identity.Generation || frame["authorization_version"] != identity.AuthorizationVersion ||
		frame["session_id"] != identity.SessionID || frame["purpose"] != identity.Purpose || frame["operation_id"] != identity.OperationID {
		return errors.New("coordinator runtime frame identity is invalid")
	}
	for key, value := range map[string]any{"server_instance_id": s.runtime.Fence.ServiceInstanceID,
		"owner_id": s.runtime.Fence.OwnerID, "runtime_id": s.runtime.Fence.RuntimeID,
		"runtime_generation": s.runtime.Fence.RuntimeGeneration, "runtime_sequence": sequence} {
		frame[key] = value
	}
	return s.input.WriteFrame(ctx, frame)
}

func (s *cloudDSHAccountRuntimeSession) renewTask(ctx context.Context, task *cloudDSHAccountTask, expires time.Time) error {
	if err := s.manager.renewAccountRuntime(ctx, s); err != nil {
		return err
	}
	if err := task.lockGuardian(ctx); err != nil {
		return fmt.Errorf("guardian task process renewal unavailable: %w", err)
	}
	defer task.unlockGuardian()
	task.mu.Lock()
	if task.guardianStopping {
		task.mu.Unlock()
		return errors.New("guardian task process is stopping")
	}
	guard := task.guard
	if guard != nil {
		updated := *guard
		updated.ExpiresAt = expires
		guard = &updated
		task.guard = guard
	}
	task.expiresAt = expires
	task.mu.Unlock()
	if guard != nil {
		if err := s.manager.options.Guardian.RenewTaskProcess(ctx, *guard); err != nil {
			return errors.New("guardian task process lease renewal failed")
		}
	}
	return nil
}

func (s *cloudDSHAccountRuntimeSession) stopTask(ctx context.Context, task *cloudDSHAccountTask) error {
	task.mu.Lock()
	task.guardianStopping = true
	task.mu.Unlock()
	if err := task.lockGuardian(ctx); err != nil {
		return fmt.Errorf("guardian task process stop unavailable: %w", err)
	}
	defer task.unlockGuardian()
	task.mu.Lock()
	guard := task.guard
	task.mu.Unlock()
	if guard == nil {
		s.mu.Lock()
		if s.hasActiveWorkLocked(task) {
			s.mu.Unlock()
			return errors.New("unarmed Task stop is unconfirmed while shared Runtime work is active")
		}
		s.stopping = true
		s.mu.Unlock()
		// Retire an unguarded Task by stopping its exact Guardian-bound Runtime
		// only when no other Task or coordinator is active.
		if err := s.manager.markRuntimeFailed(ctx, s.runtime.Fence, execution.RuntimeFailureRuntime); err != nil {
			return errors.New("unarmed account Agent Runtime failure could not be persisted")
		}
		if err := s.manager.stopUnattachedRuntime(ctx, s.runtime.Fence); err != nil {
			return errors.New("unarmed account Task could not be safely retired")
		}
		s.mu.Lock()
		delete(s.tasks, task.fence)
		s.mu.Unlock()
		s.fail(errors.New("account Agent Runtime was stopped after an unarmed Task failed to start"))
		return nil
	}
	attestation, err := s.manager.options.Guardian.StopTaskProcess(ctx, *guard)
	if err != nil {
		attestation, err = s.manager.options.Guardian.RecoverTaskProcessStopped(ctx, guard.RuntimeFence, guard.TaskFence, guard.NonceSHA256)
	}
	if err != nil {
		return errors.New("guardian task process stop is unconfirmed")
	}
	if _, err := s.manager.options.TaskStopper.ConfirmTaskStopped(ctx, attestation); err != nil {
		return errors.New("guardian task process stop proof was not persisted")
	}
	if err := s.manager.acknowledgeTaskStopProof(ctx, attestation); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.tasks, task.fence)
	if !task.terminal {
		s.stopped[cloudDSHTaskRuntimeIdentity{cloudDSHIdentity: cloudDSHIdentity{TaskID: task.fence.TaskID, OwnerID: task.fence.OwnerID,
			AgentID: task.fence.AgentInstanceID, SessionID: task.fence.AgentSessionID,
			Generation: task.fence.AgentGeneration, AuthorizationVersion: task.fence.AuthorizationVersion}, RuntimeSequence: task.sequence}] = struct{}{}
	}
	stopRequested := !s.hasActiveWorkLocked(nil)
	if stopRequested {
		s.stopping = true
	}
	s.mu.Unlock()
	if stopRequested || s.closed() {
		// A crashed shared Runtime recovers after its lease expires.
		current, found, getErr := s.manager.options.Control.Get(ctx, s.runtime.Fence.ConversationID)
		if getErr == nil && found && current.State != app.AccountAgentRuntimeStopped && current.State == app.AccountAgentRuntimeStopping {
			return s.manager.stopUnattachedRuntime(ctx, s.runtime.Fence)
		}
		if stopRequested && getErr == nil && found && current.Fence == s.runtime.Fence && current.State == app.AccountAgentRuntimeRunning {
			s.mu.Lock()
			s.stopping = false
			s.mu.Unlock()
		}
	}
	return nil
}

type cloudDSHAccountTask struct {
	ctx              context.Context
	fence            app.AgentInstanceFence
	sequence         int64
	nonceSHA256      string
	expiresAt        time.Time
	guardianOnce     sync.Once
	guardianLock     chan struct{}
	guardianStopping bool // Protected by mu.
	mu               sync.Mutex
	guard            *dshguardian.TaskProcessGuard
	events           chan cloudDSHRead
	started          chan error
	failed           chan struct{}
	terminal         bool // Protected by the account Runtime session mutex.
	failure          error
}

func (t *cloudDSHAccountTask) lockGuardian(ctx context.Context) error {
	if ctx == nil {
		return errors.New("guardian task process context is unavailable")
	}
	t.guardianOnce.Do(func() {
		t.guardianLock = make(chan struct{}, 1)
		t.guardianLock <- struct{}{}
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.guardianLock:
		if err := ctx.Err(); err != nil {
			t.unlockGuardian()
			return err
		}
		return nil
	}
}

func (t *cloudDSHAccountTask) unlockGuardian() { t.guardianLock <- struct{}{} }

func (t *cloudDSHAccountTask) fail(err error) {
	t.mu.Lock()
	if t.failure == nil {
		t.failure = err
		if t.failed != nil {
			close(t.failed)
		}
		select {
		case t.started <- err:
		default:
		}
	}
	t.mu.Unlock()
}

func (t *cloudDSHAccountTask) failureError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failure
}

type cloudDSHAccountTaskPipes struct {
	session *cloudDSHAccountRuntimeSession
	task    *cloudDSHAccountTask
	ctx     context.Context
	mu      sync.Mutex
	buffer  []byte
	readMu  sync.Mutex
	pending []byte
}

var cloudDSHAccountTaskStartKeys = map[string]struct{}{
	"type": {}, "version": {}, "traceparent": {}, "task_id": {}, "owner_id": {}, "agent_id": {}, "session_id": {},
	"generation": {}, "authorization_version": {}, "task_revision": {}, "conversation_id": {}, "model": {}, "tools": {},
	"prompt": {}, "initial_message": {}, "initial_context": {}, "revision_messages": {}, "resume": {},
	"checkpoint_through_seq": {}, "checkpoint_sha256": {}, "max_tokens": {}, "context_window_tokens": {},
	"background_jobs": {}, "step_retry": {}, "model_budget_admission": {}, "model_recovery": {}, "agent_tool_profile": {},
	"harness_binding": {},
}

func validCloudDSHAccountTaskStartFrame(frame map[string]any) bool {
	if frame["type"] != "start" {
		return false
	}
	for key := range frame {
		if _, ok := cloudDSHAccountTaskStartKeys[key]; !ok {
			return false
		}
	}
	if profile, ok := frame["agent_tool_profile"]; ok {
		profileValue, isString := profile.(string)
		if !isString || (profileValue != string(task.AgentToolProfileWebResearch) &&
			profileValue != string(task.AgentToolProfileWebResearchParallel)) {
			return false
		}
	}
	return true
}

func (p *cloudDSHAccountTaskPipes) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buffer = append(p.buffer, data...)
	for index := bytes.IndexByte(p.buffer, '\n'); index >= 0; index = bytes.IndexByte(p.buffer, '\n') {
		frame := append([]byte(nil), p.buffer[:index]...)
		p.buffer = p.buffer[index+1:]
		if err := p.send(frame); err != nil {
			return len(data), err
		}
	}
	return len(data), nil
}

func (p *cloudDSHAccountTaskPipes) send(raw []byte) error {
	if !uniqueCloudDSHJSON(raw) {
		return errors.New("account Task frame is invalid")
	}
	var frame map[string]any
	if json.Unmarshal(raw, &frame) != nil || frame == nil {
		return errors.New("account Task frame is invalid")
	}
	var identity cloudDSHIdentity
	if json.Unmarshal(raw, &identity) != nil || !cloudDSHIdentityValid(identity) ||
		identity.TaskID != p.task.fence.TaskID || identity.OwnerID != p.task.fence.OwnerID ||
		identity.AgentID != p.task.fence.AgentInstanceID || identity.Generation != p.task.fence.AgentGeneration ||
		identity.AuthorizationVersion != p.task.fence.AuthorizationVersion {
		return errors.New("account Task frame fence is invalid")
	}
	if frame["type"] == "tool_result" {
		p.session.mu.Lock()
		terminal := p.task.terminal
		p.session.mu.Unlock()
		if terminal {
			return nil
		}
	}
	if identity.SessionID == p.task.fence.AgentSessionID && frame["type"] == "start" {
		if !validCloudDSHAccountTaskStartFrame(frame) {
			return cloudDSHStartupFailure("task_start_frame_invalid", "account Task start frame is invalid", nil)
		}
		frame["type"] = "task_start"
		frame["server_instance_id"] = p.session.runtime.Fence.ServiceInstanceID
		frame["runtime_id"] = p.session.runtime.Fence.RuntimeID
		frame["runtime_generation"] = p.session.runtime.Fence.RuntimeGeneration
		frame["runtime_sequence"] = p.task.sequence
		if err := p.session.input.WriteFrame(p.ctx, frame); err != nil {
			return cloudDSHStartupFailure("task_start_frame_send", "account Agent Runtime could not receive the Task start request", err)
		}
		select {
		case <-p.ctx.Done():
			return p.ctx.Err()
		case err := <-p.task.started:
			return err
		}
	}
	frame["server_instance_id"] = p.session.runtime.Fence.ServiceInstanceID
	frame["runtime_id"] = p.session.runtime.Fence.RuntimeID
	frame["runtime_generation"] = p.session.runtime.Fence.RuntimeGeneration
	frame["runtime_sequence"] = p.task.sequence
	return p.session.input.WriteFrame(p.ctx, frame)
}

func (p *cloudDSHAccountTaskPipes) Read(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	p.readMu.Lock()
	defer p.readMu.Unlock()
	for len(p.pending) == 0 {
		if err := p.task.failureError(); err != nil {
			return 0, err
		}
		select {
		case <-p.ctx.Done():
			return 0, p.ctx.Err()
		case <-p.task.failed:
			return 0, p.task.failureError()
		case item := <-p.task.events:
			if item.err != nil {
				return 0, item.err
			}
			p.pending = append(append(p.pending[:0], item.frame...), '\n')
		}
	}
	n := copy(data, p.pending)
	p.pending = p.pending[n:]
	return n, nil
}

func (p *cloudDSHAccountTaskPipes) Close() error { return nil }

type cloudDSHRuntimeInput struct {
	mu     sync.Mutex
	target io.WriteCloser
}

// writeTaskAdmission transfers the task's Guardian operation lock to the
// writer until it actually finishes, even when the caller's context ends.
func (w *cloudDSHRuntimeInput) writeTaskAdmission(ctx context.Context, task *cloudDSHAccountTask, frame any) (<-chan error, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(frame); err != nil || buffer.Len() > cloudDSHMaxFrame {
		return nil, errors.New("dsh output frame is invalid")
	}
	encoded := buffer.Bytes()
	done := make(chan error, 1)
	go func() {
		defer task.unlockGuardian()
		w.mu.Lock()
		defer w.mu.Unlock()
		task.mu.Lock()
		stopping := task.guardianStopping
		task.mu.Unlock()
		if err := context.Cause(ctx); err != nil {
			done <- err
			return
		}
		if stopping {
			done <- errors.New("guardian task process is stopping")
			return
		}
		for len(encoded) > 0 {
			n, err := w.target.Write(encoded)
			if err != nil {
				done <- fmt.Errorf("dsh output connection failed: %w", err)
				return
			}
			if n < 1 || n > len(encoded) {
				done <- io.ErrShortWrite
				return
			}
			encoded = encoded[n:]
		}
		done <- nil
	}()
	return done, nil
}

func (w *cloudDSHRuntimeInput) WriteFrame(ctx context.Context, frame any) error {
	return writeCloudDSHFrame(ctx, w, frame)
}

func (w *cloudDSHRuntimeInput) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.target.Write(data)
}

func (w *cloudDSHRuntimeInput) Close() error { return nil }

func (m *CloudDSHAccountRuntimeManager) RenewTask(ctx context.Context, session *cloudDSHAccountRuntimeSession, fence app.AgentInstanceFence, expires time.Time) error {
	session.mu.Lock()
	task := session.tasks[fence]
	session.mu.Unlock()
	if task == nil {
		return errors.New("account Agent Runtime Task is not active")
	}
	return session.renewTask(ctx, task, expires)
}

func (m *CloudDSHAccountRuntimeManager) StopTask(ctx context.Context, session *cloudDSHAccountRuntimeSession, fence app.AgentInstanceFence) error {
	unlock := m.lockConversation(session.runtime.Fence.ConversationID)
	defer unlock()
	session.mu.Lock()
	task := session.tasks[fence]
	session.mu.Unlock()
	if task == nil {
		return nil
	}
	return session.stopTask(ctx, task)
}

func randRead(value []byte) (int, error) { return rand.Read(value) }
