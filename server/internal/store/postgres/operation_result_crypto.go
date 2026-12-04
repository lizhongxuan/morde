package postgres

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"

	"github.com/jackc/pgx/v5"
)

const (
	operationResultFormatLegacy    = "legacy"
	operationResultFormatSealedV1  = "sealed_v1"
	operationResultFormatExpiredV1 = "expired_v1"
	operationResultKindHost        = "host"
	operationResultKindMCP         = "mcp"
	operationResultBackfillLimit   = 128
)

type operationResultIdentity struct {
	Kind         string
	OwnerID      string
	TaskID       string
	OperationID  string
	OperationKey string
	RequestHash  []byte
}

type operationResultEnvelope struct {
	Format     string
	Legacy     string
	Ciphertext []byte
	SHA256     []byte
}

func mcpOperationResultIdentity(value app.MCPConnectorOperation) operationResultIdentity {
	return operationResultIdentity{Kind: operationResultKindMCP, OwnerID: value.OwnerID, TaskID: value.TaskID,
		OperationID: value.ID, OperationKey: value.Key, RequestHash: value.RequestHash}
}

// SetOperationResultSealer must be called during Store construction, before serving requests.
func (s *Store) SetOperationResultSealer(sealer *app.Sealer) error {
	if s == nil || sealer == nil {
		return domain.InvalidArgument("sealer", "task operation result sealer is required")
	}
	if s.operationResultSealer.CompareAndSwap(nil, sealer) || s.operationResultSealer.Load() == sealer {
		return nil
	}
	return domain.NewError(domain.CodeInvalidState, "task operation result sealer cannot be replaced")
}

// EnsureOperationResultSealerIdentity pins the result encryption key across
// new server instances. Call before starting workers or serving requests.
// The guard does not fence old binaries; those must be stopped before upgrade.
func (s *Store) EnsureOperationResultSealerIdentity(ctx context.Context) error {
	if s == nil || s.pool == nil || ctx == nil {
		return domain.InvalidArgument("task_operation_result_key_guard", "task operation result key guard is invalid")
	}
	sealer := s.operationResultSealer.Load()
	if sealer == nil {
		return domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('morde-task-operation-result-key-guard-v1',0))`); err != nil {
			return fmt.Errorf("lock task operation result key guard: %w", err)
		}
		var state string
		var verifiedProof []byte
		if err := tx.QueryRow(ctx, `SELECT state,verification_ciphertext FROM task_operation_result_key_bootstrap
WHERE singleton=true FOR UPDATE`).Scan(&state, &verifiedProof); err != nil {
			return fmt.Errorf("read task operation result key bootstrap: %w", err)
		}
		var guard []byte
		err := tx.QueryRow(ctx, `SELECT ciphertext FROM task_operation_result_key_guard WHERE singleton=true FOR UPDATE`).Scan(&guard)
		guardMissing := errors.Is(err, pgx.ErrNoRows)
		if err != nil && !guardMissing {
			return fmt.Errorf("read task operation result key guard: %w", err)
		}
		if state == "verified" {
			if guardMissing || !operationResultKeyProofValid(sealer, verifiedProof, "morde/task-operation-result-key-bootstrap/v1") ||
				!operationResultKeyProofValid(sealer, guard, "morde/task-operation-result-key-guard/v1") {
				return operationResultKeyUnverified()
			}
			return nil
		}
		if state != "fresh" && state != "unverified" {
			return operationResultKeyUnverified()
		}
		// First verification serializes with old in-flight writers; old binaries
		// must still be stopped because they do not honor this guard after commit.
		if _, err := tx.Exec(ctx, operationResultKeySourceLock); err != nil {
			return fmt.Errorf("lock historical operation result key sources: %w", err)
		}
		if state == "fresh" {
			var fresh bool
			if err := tx.QueryRow(ctx, operationResultKeyFreshQuery).Scan(&fresh); err != nil {
				return fmt.Errorf("check fresh operation result key installation: %w", err)
			}
			if !fresh || !guardMissing {
				return operationResultKeyUnverified()
			}
		} else {
			if !guardMissing && !operationResultKeyProofValid(sealer, guard, "morde/task-operation-result-key-guard/v1") {
				return operationResultKeyUnverified()
			}
			if err := s.verifyHistoricalOperationResultKey(ctx, tx); err != nil {
				return err
			}
		}
		if guardMissing {
			guard, err = sealer.SealWithAAD(nil, []byte("morde/task-operation-result-key-guard/v1"))
			if err != nil {
				return fmt.Errorf("create task operation result key guard: %w", err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO task_operation_result_key_guard(singleton,ciphertext) VALUES(true,$1)`, guard); err != nil {
				return fmt.Errorf("persist task operation result key guard: %w", err)
			}
		}
		verifiedProof, err = sealer.SealWithAAD(nil, []byte("morde/task-operation-result-key-bootstrap/v1"))
		if err != nil {
			return fmt.Errorf("create task operation result key verification: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_operation_result_key_bootstrap
SET state='verified',verification_ciphertext=$1 WHERE singleton=true`, verifiedProof); err != nil {
			return fmt.Errorf("persist task operation result key verification: %w", err)
		}
		return nil
	})
}

const operationResultKeySourceLock = `LOCK TABLE users, tasks, task_events, hosts, model_connections, mcp_connectors,
mcp_connector_oauth_flows, task_agent_instances, task_agent_checkpoints, task_step_details, task_model_call_responses,
model_call_ledger, model_budget_preparations, task_model_recovery_schedules,
task_validation_reviews, task_validation_review_model_responses, task_terminal_delivery_outbox, task_step_output_captures, task_step_output_capture_pages,
ios_push_devices, conversation_coordinator_checkpoint_heads, conversation_coordinator_checkpoint_pages, conversation_summary_versions,
conversation_summary_sources, conversation_compaction_operations, task_operations, task_mcp_connector_operations,
task_assistant_output_records IN SHARE MODE`

const operationResultKeyFreshQuery = `SELECT
NOT EXISTS (SELECT 1 FROM users) AND NOT EXISTS (SELECT 1 FROM tasks)
AND NOT EXISTS (SELECT 1 FROM hosts) AND NOT EXISTS (SELECT 1 FROM model_connections)
AND NOT EXISTS (SELECT 1 FROM mcp_connectors WHERE credential_cipher IS NOT NULL)
AND NOT EXISTS (SELECT 1 FROM mcp_connector_oauth_flows)
AND NOT EXISTS (SELECT 1 FROM task_agent_checkpoints) AND NOT EXISTS (SELECT 1 FROM task_step_details)
AND NOT EXISTS (SELECT 1 FROM task_model_call_responses) AND NOT EXISTS (SELECT 1 FROM task_validation_review_model_responses)
AND NOT EXISTS (SELECT 1 FROM task_terminal_delivery_outbox WHERE response_ciphertext IS NOT NULL)
AND NOT EXISTS (SELECT 1 FROM task_step_output_capture_pages) AND NOT EXISTS (SELECT 1 FROM ios_push_devices)
AND NOT EXISTS (SELECT 1 FROM conversation_coordinator_checkpoint_pages)
AND NOT EXISTS (SELECT 1 FROM conversation_summary_versions)
AND NOT EXISTS (SELECT 1 FROM conversation_compaction_operations WHERE octet_length(response_ciphertext)>0)
AND NOT EXISTS (SELECT 1 FROM task_operations) AND NOT EXISTS (SELECT 1 FROM task_mcp_connector_operations)
AND NOT EXISTS (SELECT 1 FROM task_assistant_output_records)`

func operationResultKeyProofValid(sealer *app.Sealer, ciphertext []byte, aad string) bool {
	plaintext, err := sealer.OpenWithAAD(ciphertext, []byte(aad))
	return err == nil && len(plaintext) == 0
}

func operationResultKeyUnverified() error {
	err := domain.NewError(domain.CodeInvalidState, "historical task operation encryption key cannot be verified")
	err.Details["reason"] = "operation_result_key_unverified"
	return err
}

func (s *Store) verifyHistoricalOperationResultKey(ctx context.Context, tx pgx.Tx) error {
	sealer := s.operationResultSealer.Load()
	rows, err := tx.Query(ctx, `SELECT api_key_cipher FROM model_connections ORDER BY id`)
	if err != nil {
		return fmt.Errorf("inspect historical model connection encryption: %w", err)
	}
	for rows.Next() {
		var ciphertext []byte
		if err := rows.Scan(&ciphertext); err != nil {
			rows.Close()
			return fmt.Errorf("read historical model connection encryption: %w", err)
		}
		if _, err := sealer.Open(ciphertext); err != nil {
			rows.Close()
			return operationResultKeyUnverified()
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("iterate historical model connection encryption: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT aio_key_enc,runtime_credential_enc,runtime_credential_enc IS NOT NULL FROM hosts ORDER BY id`)
	if err != nil {
		return fmt.Errorf("inspect historical host encryption: %w", err)
	}
	for rows.Next() {
		var aio, runtime []byte
		var hasRuntime bool
		if err := rows.Scan(&aio, &runtime, &hasRuntime); err != nil {
			rows.Close()
			return fmt.Errorf("read historical host encryption: %w", err)
		}
		if _, err := sealer.Open(aio); err != nil {
			rows.Close()
			return operationResultKeyUnverified()
		}
		if hasRuntime {
			if _, err := sealer.Open(runtime); err != nil {
				rows.Close()
				return operationResultKeyUnverified()
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("iterate historical host encryption: %w", err)
	}

	anchors := 0
	rows, err = tx.Query(ctx, `SELECT owner_id,id,credential_version,credential_cipher FROM mcp_connectors
WHERE credential_cipher IS NOT NULL ORDER BY id`)
	if err != nil {
		return fmt.Errorf("inspect historical MCP credential encryption: %w", err)
	}
	for rows.Next() {
		var record app.MCPConnectorRecord
		if err := rows.Scan(&record.OwnerID, &record.ID, &record.CredentialVersion, &record.CredentialCipher); err != nil {
			rows.Close()
			return fmt.Errorf("read historical MCP credential encryption: %w", err)
		}
		if err := app.VerifyMCPConnectorCredentialKey(sealer, record); err != nil {
			rows.Close()
			return operationResultKeyUnverified()
		}
		anchors++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("iterate historical MCP credential encryption: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT owner_id,task_id,step_id,task_revision,payload_ciphertext,payload_sha256,payload_size_bytes
FROM task_step_details ORDER BY task_id,step_id`)
	if err != nil {
		return fmt.Errorf("inspect historical task step encryption: %w", err)
	}
	for rows.Next() {
		var record app.TaskStepDetailRecord
		if err := rows.Scan(&record.OwnerID, &record.TaskID, &record.StepID, &record.TaskRevision,
			&record.Ciphertext, &record.SHA256, &record.SizeBytes); err != nil {
			rows.Close()
			return fmt.Errorf("read historical task step encryption: %w", err)
		}
		if err := app.VerifyTaskStepDetailKey(sealer, record); err != nil {
			rows.Close()
			return operationResultKeyUnverified()
		}
		anchors++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("iterate historical task step encryption: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT c.task_id,c.owner_id,t.initiator_id,c.agent_instance_id,c.agent_generation,
c.agent_session_id,c.agent_root_session_id,c.auth_version,COALESCE(i.lease_owner,''),c.lease_version,
c.engine_version,c.profile_version,c.from_seq,c.through_seq,c.digest,c.ciphertext
FROM task_agent_checkpoints c JOIN tasks t ON t.id=c.task_id AND t.owner_id=c.owner_id
LEFT JOIN task_agent_instances i ON i.task_id=c.task_id AND i.owner_id=c.owner_id
 AND i.agent_generation=c.agent_generation AND i.agent_instance_id=c.agent_instance_id
ORDER BY c.task_id,c.agent_session_id,c.through_seq`)
	if err != nil {
		return fmt.Errorf("inspect historical checkpoint encryption: %w", err)
	}
	for rows.Next() {
		var record app.StoredAgentCheckpoint
		fence := &record.Fence
		if err := rows.Scan(&fence.TaskID, &fence.OwnerID, &fence.InitiatorID, &fence.AgentInstanceID, &fence.AgentGeneration,
			&fence.AgentSessionID, &fence.AgentRootSessionID, &fence.AuthorizationVersion, &fence.LeaseOwner,
			&fence.LeaseVersion, &fence.EngineVersion, &fence.ProfileVersion, &record.From, &record.Through,
			&record.Digest, &record.Ciphertext); err != nil {
			rows.Close()
			return fmt.Errorf("read historical checkpoint encryption: %w", err)
		}
		if err := app.VerifyAgentCheckpointKey(sealer, record); err != nil {
			rows.Close()
			return operationResultKeyUnverified()
		}
		anchors++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("iterate historical checkpoint encryption: %w", err)
	}
	modelAnchors, err := s.verifyHistoricalTaskModelResponseKeys(ctx, tx)
	if err != nil {
		return err
	}
	anchors += modelAnchors
	oauthAnchors, err := s.verifyHistoricalMCPConnectorOAuthFlowKeys(ctx, tx)
	if err != nil {
		return err
	}
	anchors += oauthAnchors
	clientAnchors, err := s.verifyHistoricalClientKey(ctx, tx)
	if err != nil {
		return err
	}
	anchors += clientAnchors
	reviewAnchors, err := s.verifyHistoricalReviewModelResponseKeys(ctx, tx)
	if err != nil {
		return err
	}
	anchors += reviewAnchors
	terminalAnchors, err := s.verifyHistoricalTerminalDeliveryKeys(ctx, tx)
	if err != nil {
		return err
	}
	anchors += terminalAnchors
	coordinatorAnchors, err := s.verifyHistoricalConversationCoordinatorKeys(ctx, tx)
	if err != nil {
		return err
	}
	anchors += coordinatorAnchors
	compactionAnchors, err := s.verifyHistoricalConversationCompactionKeys(ctx, tx)
	if err != nil {
		return err
	}
	anchors += compactionAnchors
	outputAnchors, err := s.verifyHistoricalTaskAssistantOutputKeys(ctx, tx)
	if err != nil {
		return err
	}
	anchors += outputAnchors
	if anchors == 0 {
		return operationResultKeyUnverified()
	}
	return s.verifyHistoricalOperationResultEnvelopes(ctx, tx)
}

func (s *Store) verifyHistoricalTaskAssistantOutputKeys(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `SELECT owner_id,task_id,conversation_id,output_kind,object_id,turn_id,
task_revision,state,output_ciphertext,output_sha256,projection_sha256 FROM task_assistant_output_records
ORDER BY task_id,output_kind,object_id,task_revision`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical Task assistant output encryption: %w", err)
	}
	verified := 0
	for rows.Next() {
		var identity app.TaskAssistantOutputIdentity
		var objectID, state string
		var ciphertext, digest, projectionDigest []byte
		if err := rows.Scan(&identity.OwnerID, &identity.TaskID, &identity.ConversationID, &identity.Kind,
			&objectID, &identity.TurnID, &identity.TaskRevision, &state, &ciphertext, &digest, &projectionDigest); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read historical Task assistant output encryption: %w", err)
		}
		if identity.Kind != appTaskAssistantOutputKindResult {
			identity.MessageID = objectID
		}
		if state == "expired_v1" {
			if err := app.VerifyTaskAssistantOutputExpiryProof(s.operationResultSealer.Load(), identity,
				ciphertext, digest, projectionDigest); err != nil {
				rows.Close()
				return 0, operationResultKeyUnverified()
			}
			verified++
			continue
		}
		if state != taskAssistantOutputStateSealed {
			rows.Close()
			return 0, operationResultKeyUnverified()
		}
		if err := app.VerifyTaskAssistantOutputCiphertext(s.operationResultSealer.Load(), identity,
			ciphertext, digest, projectionDigest); err != nil {
			rows.Close()
			return 0, operationResultKeyUnverified()
		}
		verified++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, fmt.Errorf("iterate historical Task assistant output encryption: %w", err)
	}
	return verified, nil
}

// verifyHistoricalTaskModelResponseKeys holds the first-key source locks and
// authenticates every response against its own durable model identities.
func (s *Store) verifyHistoricalTaskModelResponseKeys(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `SELECT
r.owner_id,r.source,r.call_id,r.task_id,r.task_owner_id,r.initiator_id,r.project_id,r.personal_model,
r.agent_instance_id,r.agent_generation,r.agent_session_id,r.agent_root_session_id,r.lease_owner,r.lease_version,
r.authorization_version,r.through_sequence,r.engine_version,r.profile_version,r.model_id,
COALESCE(r.provider_endpoint,''),r.provider_model,COALESCE(r.provider_reported_model,''),r.connection_version,
r.request_digest,r.response_ciphertext,r.response_digest,
t.id IS NOT NULL,COALESCE(t.owner_id,''),COALESCE(t.initiator_id,''),COALESCE(t.project_id,''),
i.task_id IS NOT NULL,COALESCE(i.owner_id,''),COALESCE(i.agent_instance_id,''),COALESCE(i.agent_session_id,''),
COALESCE(i.lease_owner,''),COALESCE(i.lease_version,-1),COALESCE(i.auth_version,-1),
COALESCE(i.engine_version,''),COALESCE(i.profile_version,''),
l.owner_id IS NOT NULL,COALESCE(l.state,''),COALESCE(l.task_id,''),COALESCE(l.model_id,''),
COALESCE(l.provider_model,''),COALESCE(l.personal_model,false),l.request_digest,
COALESCE(l.reserved_tokens,-1),COALESCE(l.input_tokens,-1),COALESCE(l.output_tokens,-1),
p.owner_id IS NOT NULL,COALESCE(p.task_id,''),COALESCE(p.task_revision,-1),COALESCE(p.lease_owner,''),
COALESCE(p.lease_version,-1),COALESCE(p.agent_instance_id,''),COALESCE(p.agent_generation,-1),
COALESCE(p.agent_session_id,''),COALESCE(p.agent_root_session_id,''),COALESCE(p.authorization_version,-1),
COALESCE(p.engine_version,''),COALESCE(p.profile_version,''),COALESCE(p.through_sequence,-1),
COALESCE(p.plan_id,''),COALESCE(p.budget_call_id,''),COALESCE(p.dsh_call_id,''),p.request_digest,
COALESCE(p.model_id,''),COALESCE(p.provider_model,''),COALESCE(p.endpoint,''),
COALESCE(p.connection_version,'epoch'::timestamptz),COALESCE(p.input_reserved_tokens,-1),
COALESCE(p.send_tokens,-1),p.consumed_at IS NOT NULL,
v.task_id IS NOT NULL,COALESCE(v.task_id,''),COALESCE(v.owner_id,''),COALESCE(v.initiator_id,''),
COALESCE(v.task_revision,-1),COALESCE(v.authorization_version,-1),COALESCE(v.agent_instance_id,''),
COALESCE(v.agent_generation,-1),COALESCE(v.agent_session_id,''),COALESCE(v.failed_call_id,''),
COALESCE(v.failed_model_id,''),COALESCE(v.failed_through_seq,-1),COALESCE(v.engine_version,''),
COALESCE(v.profile_version,''),COALESCE(v.recovery_call_id,''),COALESCE(v.recovery_dsh_call_id,''),
COALESCE(v.attempt,0),COALESCE(v.state,''),COALESCE(v.failed_lease_owner,''),COALESCE(v.failed_lease_version,-1),
old_i.task_id IS NOT NULL,COALESCE(old_i.owner_id,''),COALESCE(old_i.agent_instance_id,''),
COALESCE(old_i.agent_session_id,''),COALESCE(old_i.lease_owner,''),COALESCE(old_i.lease_version,-1),
COALESCE(old_i.auth_version,-1),COALESCE(old_i.engine_version,''),COALESCE(old_i.profile_version,'')
FROM task_model_call_responses r
LEFT JOIN tasks t ON t.id=r.task_id
LEFT JOIN task_agent_instances i ON i.task_id=r.task_id AND i.agent_generation=r.agent_generation
LEFT JOIN model_call_ledger l ON l.owner_id=r.owner_id AND l.source=r.source AND l.call_id=r.call_id
LEFT JOIN model_budget_preparations p ON p.owner_id=r.owner_id AND p.source=r.source AND p.call_id=r.call_id
LEFT JOIN task_model_recovery_schedules v ON v.owner_id=r.task_owner_id AND v.recovery_call_id=r.call_id
LEFT JOIN task_agent_instances old_i ON old_i.task_id=v.task_id AND old_i.agent_generation=v.agent_generation
ORDER BY r.owner_id,r.source,r.call_id`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical task model response encryption: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var identity app.HistoricalTaskModelResponseIdentity
		var record app.TaskModelResponseRecord
		fence := &identity.Fence
		var source, taskOwner, taskInitiator string
		var hasTask bool
		var currentOwner, currentInitiator, currentProject string
		var hasInstance bool
		var instanceOwner, instanceID, instanceSession, instanceLease, instanceEngine, instanceProfile string
		var instanceLeaseVersion, instanceAuthorization int64
		var hasLedger bool
		var ledgerState, ledgerTask, ledgerModel, ledgerProvider string
		var ledgerPersonal bool
		var ledgerDigest []byte
		var reserved, input, output int64
		var hasBudget bool
		var budgetTask, budgetLeaseOwner, budgetInstance, budgetSession, budgetRoot string
		var budgetRevision, budgetLeaseVersion, budgetGeneration, budgetAuthorization, budgetThrough int64
		var budgetEngine, budgetProfile, budgetModel, budgetProvider, budgetEndpoint string
		var budgetConnection time.Time
		var budgetInput, budgetSend int64
		var budgetConsumed bool
		budget := &app.HistoricalTaskModelBudgetIdentity{}
		var hasRecovery bool
		var recoveryTask, recoveryOwner, recoveryInitiator, recoveryInstance, recoverySession string
		var recoveryAuthorization, recoveryGeneration, recoveryThrough int64
		var recoveryFailedCall, recoveryFailedModel, recoveryEngine, recoveryProfile, recoveryCall, recoveryState string
		var recoveryLease string
		var recoveryLeaseVersion int64
		var hasOldInstance bool
		var oldOwner, oldID, oldSession, oldLease, oldEngine, oldProfile string
		var oldLeaseVersion, oldAuthorization int64
		recovery := &app.HistoricalTaskModelRecoveryIdentity{}
		if err := rows.Scan(&identity.OwnerID, &source, &identity.CallID, &fence.TaskID, &taskOwner, &taskInitiator,
			&identity.ProjectID, &identity.PersonalModel, &fence.AgentInstanceID, &fence.AgentGeneration,
			&fence.AgentSessionID, &fence.AgentRootSessionID, &fence.LeaseOwner, &fence.LeaseVersion,
			&fence.AuthorizationVersion, &fence.ThroughSequence, &fence.EngineVersion, &fence.ProfileVersion,
			&identity.ModelID, &record.ProviderEndpoint, &identity.ProviderModel, &record.ProviderReportedModel,
			&identity.ConnectionVersion, &identity.RequestDigest, &record.Ciphertext, &record.Digest,
			&hasTask, &currentOwner, &currentInitiator, &currentProject,
			&hasInstance, &instanceOwner, &instanceID, &instanceSession, &instanceLease, &instanceLeaseVersion,
			&instanceAuthorization, &instanceEngine, &instanceProfile,
			&hasLedger, &ledgerState, &ledgerTask, &ledgerModel, &ledgerProvider, &ledgerPersonal, &ledgerDigest,
			&reserved, &input, &output,
			&hasBudget, &budgetTask, &budgetRevision, &budgetLeaseOwner, &budgetLeaseVersion, &budgetInstance,
			&budgetGeneration, &budgetSession, &budgetRoot, &budgetAuthorization, &budgetEngine, &budgetProfile,
			&budgetThrough, &budget.PlanID, &budget.BudgetCallID, &budget.DSHCallID, &budget.RequestDigest,
			&budgetModel, &budgetProvider, &budgetEndpoint, &budgetConnection, &budgetInput, &budgetSend, &budgetConsumed,
			&hasRecovery, &recoveryTask, &recoveryOwner, &recoveryInitiator, &recovery.TaskRevision,
			&recoveryAuthorization, &recoveryInstance, &recoveryGeneration, &recoverySession, &recoveryFailedCall,
			&recoveryFailedModel, &recoveryThrough, &recoveryEngine, &recoveryProfile, &recoveryCall,
			&recovery.DSHCallID, &recovery.Attempt, &recoveryState, &recoveryLease, &recoveryLeaseVersion,
			&hasOldInstance, &oldOwner, &oldID, &oldSession, &oldLease, &oldLeaseVersion,
			&oldAuthorization, &oldEngine, &oldProfile); err != nil {
			return 0, fmt.Errorf("read historical task model response identity: %w", err)
		}
		fence.OwnerID, fence.InitiatorID = taskOwner, taskInitiator
		record.AgentInstanceID, record.AgentGeneration = fence.AgentInstanceID, fence.AgentGeneration
		identity.Usage = app.ModelUsage{Known: true, InputTokens: input, OutputTokens: output}
		if source != string(app.ModelCallTask) || !hasTask || !hasInstance || !hasLedger ||
			identity.OwnerID != taskInitiator || currentOwner != taskOwner || currentInitiator != taskInitiator ||
			instanceOwner != taskOwner || instanceID != fence.AgentInstanceID || instanceSession != fence.AgentRootSessionID ||
			instanceLease != fence.LeaseOwner || instanceLeaseVersion != fence.LeaseVersion ||
			instanceAuthorization != fence.AuthorizationVersion || instanceEngine != fence.EngineVersion || instanceProfile != fence.ProfileVersion ||
			currentProject != identity.ProjectID || ledgerState != "settled" || ledgerTask != fence.TaskID ||
			ledgerModel != identity.ModelID || ledgerProvider != identity.ProviderModel ||
			ledgerPersonal != identity.PersonalModel || !bytesEqual(ledgerDigest, identity.RequestDigest) ||
			input < 0 || output < 0 || reserved < 1 {
			return 0, operationResultKeyUnverified()
		}
		if hasBudget {
			// A pre-provenance response can lack an endpoint. Compare only values
			// actually recorded in both rows; key authentication makes no claim
			// about an omitted endpoint.
			if budgetTask != fence.TaskID || budgetLeaseOwner != fence.LeaseOwner || budgetLeaseVersion != fence.LeaseVersion ||
				budgetInstance != fence.AgentInstanceID || budgetGeneration != fence.AgentGeneration ||
				budgetSession != fence.AgentSessionID || budgetRoot != fence.AgentRootSessionID ||
				budgetAuthorization != fence.AuthorizationVersion || budgetEngine != fence.EngineVersion ||
				budgetProfile != fence.ProfileVersion || budgetModel != identity.ModelID ||
				budgetProvider != identity.ProviderModel || record.ProviderEndpoint != "" && budgetEndpoint != record.ProviderEndpoint ||
				!budgetConnection.Equal(identity.ConnectionVersion) || !budgetConsumed || budgetInput < 0 ||
				budgetSend < 1 || budgetInput > reserved || budgetSend != reserved-budgetInput {
				return 0, operationResultKeyUnverified()
			}
			budget.ThroughSequence = budgetThrough
			identity.Budget = budget
			fence.TaskRevision = budgetRevision
		}
		if hasRecovery {
			failedCall, err := app.DSHModelCallID(fence.TaskID, fence.AgentSessionID, fence.ThroughSequence)
			if err != nil || recoveryTask != fence.TaskID || recoveryOwner != taskOwner || recoveryInitiator != taskInitiator ||
				!hasOldInstance || oldOwner != recoveryOwner || oldID != recoveryInstance || oldSession != recoverySession ||
				oldLease != recoveryLease || oldLeaseVersion != recoveryLeaseVersion || oldAuthorization != recoveryAuthorization ||
				oldEngine != recoveryEngine || oldProfile != recoveryProfile ||
				recoveryAuthorization != fence.AuthorizationVersion || recoverySession != fence.AgentSessionID ||
				recoveryFailedCall != failedCall || recoveryFailedModel != identity.ModelID || recoveryThrough != fence.ThroughSequence ||
				recoveryEngine != fence.EngineVersion || recoveryProfile != fence.ProfileVersion ||
				recoveryGeneration >= fence.AgentGeneration || recoveryInstance == fence.AgentInstanceID || recoveryCall != identity.CallID ||
				(recoveryState != "attempting" && recoveryState != "spent" && recoveryState != "completed" && recoveryState != "superseded") ||
				hasBudget && recovery.TaskRevision != budgetRevision {
				return 0, operationResultKeyUnverified()
			}
			fence.TaskRevision = recovery.TaskRevision
			fence.RecoveryCallID, fence.RecoveryDSHCallID = recoveryCall, recovery.DSHCallID
			identity.Recovery = recovery
		}
		if err := app.VerifyHistoricalTaskModelResponseKey(s.operationResultSealer.Load(), record, identity); err != nil {
			return 0, operationResultKeyUnverified()
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical task model response encryption: %w", err)
	}
	return count, nil
}

func (s *Store) verifyHistoricalOperationResultEnvelopes(ctx context.Context, tx pgx.Tx) error {
	for _, source := range []struct{ kind, query string }{
		{operationResultKindHost, `SELECT t.owner_id,o.task_id,o.id,o.operation_key,o.request_hash,o.result,o.result_format,o.result_ciphertext,o.result_sha256
FROM task_operations o JOIN tasks t ON t.id=o.task_id WHERE o.result_format<>'legacy' ORDER BY o.id`},
		{operationResultKindMCP, `SELECT owner_id,task_id,id,operation_key,request_hash,result,result_format,result_ciphertext,result_sha256
FROM task_mcp_connector_operations WHERE result_format<>'legacy' ORDER BY id`},
	} {
		rows, err := tx.Query(ctx, source.query)
		if err != nil {
			return fmt.Errorf("inspect historical protected operation results: %w", err)
		}
		for rows.Next() {
			identity := operationResultIdentity{Kind: source.kind}
			var envelope operationResultEnvelope
			if err := rows.Scan(&identity.OwnerID, &identity.TaskID, &identity.OperationID, &identity.OperationKey,
				&identity.RequestHash, &envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256); err != nil {
				rows.Close()
				return fmt.Errorf("read historical protected operation result: %w", err)
			}
			if _, err := s.operationResultReceiptSHA256(identity, envelope); err != nil {
				rows.Close()
				return operationResultKeyUnverified()
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fmt.Errorf("iterate historical protected operation results: %w", err)
		}
	}
	return nil
}

func operationResultAAD(id operationResultIdentity, digest []byte) ([]byte, error) {
	return operationResultAADForFormat(id, digest, operationResultFormatSealedV1)
}

func operationResultAADForFormat(id operationResultIdentity, digest []byte, format string) ([]byte, error) {
	if format != operationResultFormatSealedV1 && format != operationResultFormatExpiredV1 {
		return nil, domain.NewError(domain.CodeInvalidState, "task operation result format is invalid")
	}
	if (id.Kind != operationResultKindHost && id.Kind != operationResultKindMCP) || id.OwnerID == "" ||
		id.TaskID == "" || id.OperationID == "" || id.OperationKey == "" || len(id.RequestHash) != sha256.Size ||
		len(digest) != sha256.Size {
		return nil, domain.NewError(domain.CodeInvalidState, "task operation result identity is invalid")
	}
	value := struct {
		Version      string `json:"version"`
		Kind         string `json:"kind"`
		OwnerID      string `json:"owner_id"`
		TaskID       string `json:"task_id"`
		OperationID  string `json:"operation_id"`
		OperationKey string `json:"operation_key"`
		RequestHash  string `json:"request_sha256"`
		ResultHash   string `json:"result_sha256"`
	}{
		Version: format, Kind: id.Kind, OwnerID: id.OwnerID, TaskID: id.TaskID,
		OperationID: id.OperationID, OperationKey: id.OperationKey,
		RequestHash: hex.EncodeToString(id.RequestHash), ResultHash: hex.EncodeToString(digest),
	}
	return json.Marshal(value)
}

func (s *Store) encodeOperationResult(id operationResultIdentity, plaintext string) (operationResultEnvelope, error) {
	if s == nil || s.operationResultSealer.Load() == nil {
		return operationResultEnvelope{}, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if !utf8.ValidString(plaintext) || strings.ContainsRune(plaintext, '\x00') {
		return operationResultEnvelope{}, domain.InvalidArgument("result", "task operation result is not valid text")
	}
	digest := sha256.Sum256([]byte(plaintext))
	aad, err := operationResultAAD(id, digest[:])
	if err != nil {
		return operationResultEnvelope{}, err
	}
	ciphertext, err := s.operationResultSealer.Load().SealWithAAD([]byte(plaintext), aad)
	if err != nil {
		return operationResultEnvelope{}, fmt.Errorf("seal task operation result: %w", err)
	}
	return operationResultEnvelope{Format: operationResultFormatSealedV1, Ciphertext: ciphertext,
		SHA256: append([]byte(nil), digest[:]...)}, nil
}

func operationResultAuthenticationError(message string) error {
	err := domain.NewError(domain.CodeInvalidState, message)
	err.Details["reason"] = "operation_result_authentication_failed"
	return err
}

func (s *Store) decodeOperationResult(id operationResultIdentity, envelope operationResultEnvelope) (string, error) {
	if s == nil || s.operationResultSealer.Load() == nil {
		return "", domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	switch envelope.Format {
	case operationResultFormatLegacy:
		if envelope.Ciphertext != nil || envelope.SHA256 != nil {
			return "", domain.NewError(domain.CodeInvalidState, "legacy task operation result envelope is invalid")
		}
		return envelope.Legacy, nil
	case operationResultFormatSealedV1:
		if envelope.Legacy != "" || len(envelope.Ciphertext) < 28 || len(envelope.SHA256) != sha256.Size {
			return "", domain.NewError(domain.CodeInvalidState, "encrypted task operation result envelope is invalid")
		}
		aad, err := operationResultAAD(id, envelope.SHA256)
		if err != nil {
			return "", err
		}
		plaintext, err := s.operationResultSealer.Load().OpenWithAAD(envelope.Ciphertext, aad)
		if err != nil {
			return "", operationResultAuthenticationError("task operation result authentication failed")
		}
		digest := sha256.Sum256(plaintext)
		if subtle.ConstantTimeCompare(digest[:], envelope.SHA256) != 1 {
			return "", operationResultAuthenticationError("task operation result digest is invalid")
		}
		return string(plaintext), nil
	case operationResultFormatExpiredV1:
		if _, err := s.operationResultReceiptSHA256(id, envelope); err != nil {
			return "", err
		}
		err := domain.NewError(domain.CodeInvalidState, "task operation result has expired")
		err.Details["reason"] = "operation_result_expired"
		return "", err
	default:
		return "", domain.NewError(domain.CodeInvalidState, "task operation result format is invalid")
	}
}

// operationResultReceiptSHA256 returns a digest only after authenticating its
// envelope. The empty expired proof authenticates the retained identity and
// original digest without retaining the result body.
func (s *Store) operationResultReceiptSHA256(id operationResultIdentity, envelope operationResultEnvelope) ([]byte, error) {
	if s == nil || s.operationResultSealer.Load() == nil {
		return nil, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if envelope.Format == operationResultFormatExpiredV1 {
		if envelope.Legacy != "" || len(envelope.Ciphertext) != 28 || len(envelope.SHA256) != sha256.Size {
			return nil, domain.NewError(domain.CodeInvalidState, "expired task operation result proof is invalid")
		}
		aad, err := operationResultAADForFormat(id, envelope.SHA256, operationResultFormatExpiredV1)
		if err != nil {
			return nil, err
		}
		proof, err := s.operationResultSealer.Load().OpenWithAAD(envelope.Ciphertext, aad)
		if err != nil || len(proof) != 0 {
			return nil, domain.NewError(domain.CodeInvalidState, "expired task operation result authentication failed")
		}
		return append([]byte(nil), envelope.SHA256...), nil
	}
	if envelope.Format == operationResultFormatLegacy {
		err := domain.NewError(domain.CodeInvalidState, "task operation result digest is not authenticated")
		err.Details["reason"] = "operation_result_unverified"
		return nil, err
	}
	if envelope.Format != operationResultFormatSealedV1 {
		return nil, domain.NewError(domain.CodeInvalidState, "task operation result format is invalid")
	}
	plaintext, err := s.decodeOperationResult(id, envelope)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(plaintext))
	return append([]byte(nil), digest[:]...), nil
}

func (s *Store) expireOperationResult(id operationResultIdentity, envelope operationResultEnvelope) (operationResultEnvelope, error) {
	if envelope.Format != operationResultFormatSealedV1 {
		return operationResultEnvelope{}, domain.NewError(domain.CodeInvalidState, "task operation result is not eligible for expiry")
	}
	digest, err := s.operationResultReceiptSHA256(id, envelope)
	if err != nil {
		return operationResultEnvelope{}, err
	}
	aad, err := operationResultAADForFormat(id, digest, operationResultFormatExpiredV1)
	if err != nil {
		return operationResultEnvelope{}, err
	}
	proof, err := s.operationResultSealer.Load().SealWithAAD(nil, aad)
	if err != nil {
		return operationResultEnvelope{}, fmt.Errorf("seal expired task operation result proof: %w", err)
	}
	return operationResultEnvelope{Format: operationResultFormatExpiredV1, Ciphertext: proof, SHA256: digest}, nil
}

// BackfillLegacyMCPOperationResults seals one bounded batch without changing operation state or timestamps.
func (s *Store) BackfillLegacyMCPOperationResults(ctx context.Context, limit int32) (int32, error) {
	if s == nil || s.pool == nil || ctx == nil || limit < 1 || limit > operationResultBackfillLimit {
		return 0, domain.InvalidArgument("limit", "MCP operation result backfill limit is invalid")
	}
	if s.operationResultSealer.Load() == nil {
		return 0, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if err := s.EnsureOperationResultSealerIdentity(ctx); err != nil {
		return 0, err
	}
	type legacyResult struct {
		identity operationResultIdentity
		result   string
	}
	var count int32
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id,owner_id,task_id,operation_key,request_hash,result
FROM task_mcp_connector_operations WHERE result_format='legacy' ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return fmt.Errorf("select legacy MCP operation results: %w", err)
		}
		values := make([]legacyResult, 0, limit)
		for rows.Next() {
			var value legacyResult
			value.identity.Kind = operationResultKindMCP
			if err := rows.Scan(&value.identity.OperationID, &value.identity.OwnerID, &value.identity.TaskID,
				&value.identity.OperationKey, &value.identity.RequestHash, &value.result); err != nil {
				rows.Close()
				return fmt.Errorf("read legacy MCP operation result: %w", err)
			}
			values = append(values, value)
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return fmt.Errorf("iterate legacy MCP operation results: %w", rowsErr)
		}
		for _, value := range values {
			envelope, err := s.encodeOperationResult(value.identity, value.result)
			if err != nil {
				return err
			}
			command, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1 AND result_format='legacy'`,
				value.identity.OperationID, envelope.Format, envelope.Ciphertext, envelope.SHA256)
			if err != nil {
				return fmt.Errorf("seal legacy MCP operation result: %w", err)
			}
			if command.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "legacy MCP operation changed during backfill")
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// BackfillLegacyHostOperationResults seals one bounded batch without changing
// operation state or timestamps. Owner identity comes from the owning Task.
func (s *Store) BackfillLegacyHostOperationResults(ctx context.Context, limit int32) (int32, error) {
	if s == nil || s.pool == nil || ctx == nil || limit < 1 || limit > operationResultBackfillLimit {
		return 0, domain.InvalidArgument("limit", "Host operation result backfill limit is invalid")
	}
	if s.operationResultSealer.Load() == nil {
		return 0, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if err := s.EnsureOperationResultSealerIdentity(ctx); err != nil {
		return 0, err
	}
	type legacyResult struct {
		identity operationResultIdentity
		result   string
	}
	var count int32
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT o.id,t.owner_id,o.task_id,o.operation_key,o.request_hash,o.result
FROM task_operations o JOIN tasks t ON t.id=o.task_id
WHERE o.result_format='legacy' ORDER BY o.id LIMIT $1 FOR UPDATE OF o SKIP LOCKED`, limit)
		if err != nil {
			return fmt.Errorf("select legacy Host operation results: %w", err)
		}
		values := make([]legacyResult, 0, limit)
		for rows.Next() {
			var value legacyResult
			value.identity.Kind = operationResultKindHost
			if err := rows.Scan(&value.identity.OperationID, &value.identity.OwnerID, &value.identity.TaskID,
				&value.identity.OperationKey, &value.identity.RequestHash, &value.result); err != nil {
				rows.Close()
				return fmt.Errorf("read legacy Host operation result: %w", err)
			}
			values = append(values, value)
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return fmt.Errorf("iterate legacy Host operation results: %w", rowsErr)
		}
		for _, value := range values {
			envelope, err := s.encodeOperationResult(value.identity, value.result)
			if err != nil {
				return err
			}
			command, err := tx.Exec(ctx, `UPDATE task_operations
SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1 AND result_format='legacy'`,
				value.identity.OperationID, envelope.Format, envelope.Ciphertext, envelope.SHA256)
			if err != nil {
				return fmt.Errorf("seal legacy Host operation result: %w", err)
			}
			if command.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "legacy Host operation changed during backfill")
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// Tasks with durable references whose release cannot be proven are pinned.
// In particular, checkpoint ciphertext is opaque and has no per-operation
// reference index. A future release protocol must prove those pins are gone.
const expiredOperationResultPredicate = `
t.status IN ('completed','failed','cancelled') AND t.finished_at IS NOT NULL
AND t.current_revision=t.desired_revision
AND t.finished_at < clock_timestamp()-interval '90 days'
AND t.updated_at < clock_timestamp()-interval '90 days'
AND o.result_format='sealed_v1' AND NOT o.result_cleanup_deferred AND o.status IN ('succeeded','failed')
AND o.updated_at < clock_timestamp()-interval '90 days'
AND NOT EXISTS (SELECT 1 FROM audit_logs x WHERE x.target=t.id AND x.at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_events x WHERE x.task_id=t.id AND x.created_at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_events x WHERE x.task_id=t.id AND x.event_type='task.result' AND x.payload ? 'validation_evidence')
AND NOT EXISTS (SELECT 1 FROM task_agent_checkpoints x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_batch_items x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_validation_reviews x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_candidate_observations x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_plan_step_execution_bindings x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_github_issue_baselines x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_dependencies x WHERE x.task_id=t.id OR x.dependency_task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_followup_links x WHERE x.previous_task_id=t.id OR x.followup_task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM conversation_result_sources x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_media_staged_objects x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_step_output_captures x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_step_output_capture_statuses x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_model_recovery_schedules x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_step_retry_intents x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_agent_request_reconciliations x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_pending_requests x WHERE x.task_id=t.id AND x.status='pending')
AND NOT EXISTS (SELECT 1 FROM task_steps x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.retryable OR x.detail_state='available'))
AND NOT EXISTS (SELECT 1 FROM task_agent_instances x WHERE x.task_id=t.id
  AND (x.state='active' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_mcp_connector_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_hub_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed','cancelled') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_sandbox_call_receipts x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed','cancelled') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_sandbox_lifecycles x WHERE x.task_id=t.id
  AND (x.status<>'terminated' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_workspace_publish_receipts x WHERE x.task_id=t.id
  AND (x.state='pending' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM model_call_ledger x WHERE x.task_id=t.id
  AND (x.state IN ('prepared','dispatched','unknown') OR COALESCE(x.settled_at,x.created_at) >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_terminal_delivery_outbox x WHERE x.task_id=t.id
  AND (x.state IN ('pending','claimed','reply_ready','unknown') OR x.updated_at >= clock_timestamp()-interval '90 days'))`

type operationResultCleanupCandidate struct{ kind, taskID, operationID string }

// ExpireOperationResults preserves operation identity, idempotency key and a
// separately authenticated original digest. It never treats unreadable data
// or an unproven reference as permission to erase the body.
func (s *Store) ExpireOperationResults(ctx context.Context, limit int32) (int32, error) {
	if s == nil || s.pool == nil || ctx == nil || limit < 1 || limit > operationResultBackfillLimit {
		return 0, domain.InvalidArgument("limit", "task operation result cleanup limit is invalid")
	}
	if s.operationResultSealer.Load() == nil {
		return 0, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if err := s.EnsureOperationResultSealerIdentity(ctx); err != nil {
		return 0, err
	}
	query := `SELECT kind,task_id,id FROM (
SELECT 'host' AS kind,t.id AS task_id,o.id,o.updated_at FROM tasks t JOIN task_operations o ON o.task_id=t.id
WHERE ` + expiredOperationResultPredicate + `
UNION ALL
SELECT 'mcp' AS kind,t.id AS task_id,o.id,o.updated_at FROM tasks t JOIN task_mcp_connector_operations o ON o.task_id=t.id
WHERE ` + expiredOperationResultPredicate + `
) candidates ORDER BY updated_at,task_id,id,kind LIMIT $1`
	rows, err := s.pool.Query(ctx, query, limit)
	if err != nil {
		return 0, fmt.Errorf("find expired task operation results: %w", err)
	}
	var candidates []operationResultCleanupCandidate
	for rows.Next() {
		var value operationResultCleanupCandidate
		if err := rows.Scan(&value.kind, &value.taskID, &value.operationID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read expired task operation identity: %w", err)
		}
		candidates = append(candidates, value)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return 0, fmt.Errorf("iterate expired task operation results: %w", rowsErr)
	}
	var count, deferredCount int32
	for _, candidate := range candidates {
		var expired, deferred bool
		err := s.WithTx(ctx, func(tx pgx.Tx) error {
			var taskID string
			err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE SKIP LOCKED`, candidate.taskID).Scan(&taskID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock task for operation result cleanup: %w", err)
			}
			table := "task_operations"
			if candidate.kind == operationResultKindMCP {
				table = "task_mcp_connector_operations"
			}
			var identity operationResultIdentity
			var envelope operationResultEnvelope
			identity.Kind = candidate.kind
			err = tx.QueryRow(ctx, `SELECT t.owner_id,t.id,o.id,o.operation_key,o.request_hash,
o.result,o.result_format,o.result_ciphertext,o.result_sha256 FROM tasks t JOIN `+table+` o ON o.task_id=t.id
WHERE t.id=$1 AND o.id=$2 AND `+expiredOperationResultPredicate+` FOR UPDATE OF o SKIP LOCKED`,
				candidate.taskID, candidate.operationID).Scan(&identity.OwnerID, &identity.TaskID, &identity.OperationID,
				&identity.OperationKey, &identity.RequestHash, &envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock expired task operation result: %w", err)
			}
			proof, err := s.expireOperationResult(identity, envelope)
			if err != nil {
				var authenticationError *domain.Error
				if !errors.As(err, &authenticationError) || authenticationError.Code != domain.CodeInvalidState ||
					authenticationError.Details["reason"] != "operation_result_authentication_failed" {
					return err
				}
				// Preserve the unreadable evidence, but prevent it from occupying
				// every future batch. Recovery must repair the evidence and clear
				// this marker in the same administrative transaction.
				marked, markErr := tx.Exec(ctx, `UPDATE `+table+` SET result_cleanup_deferred=true
WHERE id=$1 AND result_format='sealed_v1' AND NOT result_cleanup_deferred`, identity.OperationID)
				if markErr != nil {
					return fmt.Errorf("defer unreadable task operation result cleanup: %w", markErr)
				}
				if marked.RowsAffected() != 1 {
					return domain.NewError(domain.CodeConflict, "task operation result changed before cleanup deferral")
				}
				deferred = true
				return nil
			}
			updated, err := tx.Exec(ctx, `UPDATE `+table+` SET result_format=$2,result_ciphertext=$3,result_sha256=$4
WHERE id=$1 AND result_format='sealed_v1'`, identity.OperationID, proof.Format, proof.Ciphertext, proof.SHA256)
			if err != nil {
				return fmt.Errorf("expire task operation result: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "task operation result changed during cleanup")
			}
			expired = true
			return nil
		})
		if err != nil {
			return count, err
		}
		if expired {
			count++
		}
		if deferred {
			deferredCount++
		}
	}
	if deferredCount > 0 {
		err := domain.NewError(domain.CodeInvalidState, "unreadable task operation results were deferred during cleanup")
		err.Details["reason"] = "operation_result_cleanup_deferred"
		err.Details["records"] = deferredCount
		return count, err
	}
	return count, nil
}
