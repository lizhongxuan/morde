import { createHash } from 'node:crypto'
import { spawn } from 'node:child_process'
import { fileURLToPath } from 'node:url'
import {
  ENGINE_VERSION, MAIN_CONVERSATION_IDENTITY_FIELDS, TASK_VALIDATION_REVIEW_IDENTITY_FIELDS, validChildSummary, validDelegateSelection,
  validDeferredToolResultFrame, validLateChildTools, validMessageDelivery, validStart, validToolGateResolutionFrame,
} from './engine.mjs'
import { decodeToolImages, MAX_FRAME_BYTES } from './ipc.mjs'

const ID = /^[A-Za-z0-9_-]{1,128}$/
// Independent of ENGINE_VERSION, which identifies checkpoint compatibility.
const ACCOUNT_RUNTIME_PROTOCOL_VERSION = 3
const MAX_CONCURRENT_TASKS = 16
const MAX_CONCURRENT_COORDINATORS = 16
const MAX_CONCURRENT_MAIN_CONVERSATIONS = 16
const MAX_CONCURRENT_TASK_VALIDATION_REVIEWS = 16
const MAX_COORDINATOR_MESSAGE_HISTORY = 4096
const MAX_MAIN_CONVERSATION_MESSAGE_HISTORY = 4096
// shortcut: retain at most 4096 outstanding tool identities from retired Tasks; raise only if measured Task churn needs a larger late-result window.
const MAX_LATE_TOOL_RESULTS = 4096
// shortcut: retain at most 4096 outstanding checkpoint/child replies from retired Tasks; older replies fail closed.
const MAX_LATE_TASK_RESPONSES = 4096
// shortcut: retain at most 4096 outstanding checkpoint replies from retired Coordinators; older replies fail closed.
const MAX_LATE_COORDINATOR_RESPONSES = 4096
const MAX_LATE_MAIN_CONVERSATION_RESPONSES = 4096
const MAX_DELEGATE_OBJECTIVE_BYTES = 32 * 1024
const MAX_TOOL_OUTPUT_BYTES = 1024 * 1024
const TOOL_NAME = /^[A-Za-z][A-Za-z0-9_.-]{0,127}$/
const TASK_TURN_MESSAGE_ID = /^m[a-z0-9]{7}$/
const GATE_METADATA_FIELDS = ['request_id', 'request_version', 'request_kind', 'task_revision', 'step_id', 'call_id', 'tool_name',
  'request_hash', 'operation_key', 'operation_id']
const GATE_RESOLUTION_FIELDS = ['task_id', 'owner_id', 'agent_id', 'generation', 'authorization_version', 'session_id',
  ...GATE_METADATA_FIELDS, 'decision', 'result_status', 'output', 'state_version']
const GATE_ACK_FIELDS = ['type', 'task_id', 'owner_id', 'agent_id', 'session_id', 'generation', 'authorization_version',
  'request_id', 'state_version', 'through_seq', 'checkpoint_digest']
const SHUTDOWN_TIMEOUT_MS = 5_000
const RUNTIME_CWD = fileURLToPath(new URL('..', import.meta.url))
const MORDE_WORKSPACE_DIR = '/workspace'
// Startup can be delayed by concurrent tasks or a busy host. Keep a firm
// upper bound, but avoid treating a healthy DSH child as unavailable after
// only five seconds.
const TASK_START_TIMEOUT_MS = 15_000
const TASK_STOP_TIMEOUT_MS = 2_000
const TASK_FENCE_FIELDS = ['task_id', 'owner_id', 'agent_id', 'session_id', 'generation', 'authorization_version']
const TASK_AGENT_ACTIVITY_PHASES = new Set(['model', 'tool', 'subagent', 'checkpoint'])
const TASK_AGENT_ACTIVITY_STATES = new Set(['started', 'waiting', 'completed', 'failed', 'cancelled'])
const COORDINATOR_FENCE_FIELDS = ['context_role', 'conversation_id', 'message_id', 'owner_id', 'actor_id', 'agent_id', 'generation', 'authorization_version', 'session_id', 'purpose', 'operation_id']
const MAIN_CONVERSATION_FENCE_FIELDS = MAIN_CONVERSATION_IDENTITY_FIELDS
const TASK_VALIDATION_REVIEW_FENCE_FIELDS = TASK_VALIDATION_REVIEW_IDENTITY_FIELDS
const RUNTIME_FIELDS = ['server_instance_id', 'owner_id', 'runtime_id', 'runtime_generation', 'max_concurrent_tasks']
const RUNTIME_START_KEYS = ['type', 'version', ...RUNTIME_FIELDS]
const RUNTIME_SHUTDOWN_KEYS = ['type', 'version', ...RUNTIME_FIELDS]
const TASK_PROCESS_ADMIT_KEYS = ['type', 'server_instance_id', 'runtime_id', 'runtime_generation', 'runtime_sequence', ...TASK_FENCE_FIELDS]
const ACCOUNT_START_KEYS = [
  'type', 'version', 'traceparent', ...TASK_FENCE_FIELDS, 'server_instance_id', 'runtime_id', 'runtime_generation',
  'runtime_sequence', 'task_revision', 'conversation_id', 'model', 'tools', 'prompt', 'initial_message', 'initial_context', 'revision_messages', 'resume', 'checkpoint_through_seq', 'checkpoint_sha256', 'max_tokens', 'context_window_tokens', 'background_jobs', 'step_retry', 'model_budget_admission',
  'model_recovery', 'agent_tool_profile', 'harness_binding', 'progress_contract_version',
]
const COORDINATOR_START_KEYS = [
  'type', 'version', ...COORDINATOR_FENCE_FIELDS, 'server_instance_id', 'runtime_id', 'runtime_generation',
  'runtime_sequence', 'model', 'tools', 'system_prompt', 'prompt', 'resume',
  'checkpoint_through_seq', 'checkpoint_sha256', 'max_tokens', 'context_window_tokens', 'source_messages', 'previous_summary', 'measure_only',
]
const MAIN_CONVERSATION_START_KEYS = [
  'type', 'version', ...MAIN_CONVERSATION_FENCE_FIELDS, 'message_id', 'authorization_version', 'server_instance_id', 'runtime_id',
  'runtime_generation', 'runtime_sequence', 'model', 'tools', 'system_prompt', 'initial_message', 'resume',
  'checkpoint_through_seq', 'checkpoint_sha256', 'max_tokens', 'context_window_tokens', 'progress_contract_version',
]
const MAIN_CONVERSATION_PROCESS_ADMIT_KEYS = [
  'type', 'server_instance_id', 'owner_id', 'runtime_id', 'runtime_generation', 'runtime_sequence',
  ...MAIN_CONVERSATION_FENCE_FIELDS.filter(key => key !== 'owner_id'),
]
const COORDINATOR_PROCESS_ADMIT_KEYS = [
  'type', 'server_instance_id', 'owner_id', 'runtime_id', 'runtime_generation', 'runtime_sequence',
  ...COORDINATOR_FENCE_FIELDS.filter(key => key !== 'owner_id'),
]
const TASK_VALIDATION_REVIEW_START_KEYS = [
  'type', 'version', ...TASK_VALIDATION_REVIEW_FENCE_FIELDS, 'server_instance_id', 'runtime_id', 'runtime_generation',
  'runtime_sequence', 'model', 'tools', 'system_prompt', 'prompt', 'max_tokens',
]
const TASK_VALIDATION_REVIEW_PROCESS_ADMIT_KEYS = [
  'type', 'server_instance_id', 'owner_id', 'runtime_id', 'runtime_generation', 'runtime_sequence',
  ...TASK_VALIDATION_REVIEW_FENCE_FIELDS.filter(key => key !== 'owner_id'),
]
const UTF8_DECODER = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true })

function deferred() {
  let resolve
  let reject
  const promise = new Promise((ok, fail) => { resolve = ok; reject = fail })
  void promise.catch(() => {})
  return { promise, resolve, reject }
}

function timeout(promise, ms) {
  let timer
  return Promise.race([
    promise,
    new Promise((_, reject) => { timer = setTimeout(() => reject(new Error('task process timed out')), ms) }),
  ]).finally(() => clearTimeout(timer))
}

function taskTerminationReason(task) {
  if (task.terminateReason !== undefined && task.terminateReason !== null) return task.terminateReason

  const reason = 'child_exited_without_result'
  const exit = task.exit
  const detail = Number.isInteger(exit?.code) && exit.code >= 0 && exit.code <= 255
    ? `exit_code=${exit.code}`
    : typeof exit?.signal === 'string' && /^SIG[A-Z0-9]{1,16}$/.test(exit.signal)
      ? `signal=${exit.signal}`
      : ''
  return detail ? `${reason}; ${detail}` : reason
}

function taskEnvironment() {
  const allowed = new Set(['PATH', 'LANG', 'LC_ALL', 'TZ', 'NODE_ENV', '__CF_USER_TEXT_ENCODING', 'UV_USE_IO_URING'])
  return Object.fromEntries(Object.entries(process.env).filter(([key]) => allowed.has(key)))
}

export function workspaceWorkingDirectory(workspaceDir) {
  if (workspaceDir === undefined) return RUNTIME_CWD
  if (workspaceDir !== MORDE_WORKSPACE_DIR) throw new Error('account Agent Runtime Workspace directory is invalid')
  return MORDE_WORKSPACE_DIR
}

function exactKeys(value, expected) {
  return Object.keys(value).sort().join(',') === [...expected].sort().join(',')
}

function validRuntimeStart(frame) {
  return exactKeys(frame, RUNTIME_START_KEYS) && frame.type === 'runtime_start' && frame.version === 1 &&
    RUNTIME_FIELDS.slice(0, 3).every(key => typeof frame[key] === 'string' && ID.test(frame[key])) &&
    Number.isSafeInteger(frame.runtime_generation) && frame.runtime_generation > 0 &&
    Number.isSafeInteger(frame.max_concurrent_tasks) && frame.max_concurrent_tasks > 0 &&
    frame.max_concurrent_tasks <= MAX_CONCURRENT_TASKS
}

function runtimeFields(runtime) {
  return {
    server_instance_id: runtime.server_instance_id,
    owner_id: runtime.owner_id,
    runtime_id: runtime.runtime_id,
    runtime_generation: runtime.runtime_generation,
  }
}

function taskFence(frame) {
  return Object.fromEntries(TASK_FENCE_FIELDS.map(key => [key, frame[key]]))
}

function validTaskFence(fence) {
  return ['task_id', 'owner_id', 'agent_id', 'session_id'].every(key => typeof fence[key] === 'string' && ID.test(fence[key])) &&
    ['generation', 'authorization_version'].every(key => Number.isSafeInteger(fence[key]) && fence[key] > 0)
}

function taskKey(fence) {
  return JSON.stringify(TASK_FENCE_FIELDS.map(key => fence[key]))
}

function gateMetadataSignature(frame) {
  return JSON.stringify(GATE_METADATA_FIELDS.map(key => frame[key]))
}

function gateResolutionSignature(frame) {
  return JSON.stringify(['type', ...GATE_RESOLUTION_FIELDS].map(key => frame[key]))
}

function taskIdentityWithoutSession(fence) {
  return Object.fromEntries(TASK_FENCE_FIELDS.filter(key => key !== 'session_id').map(key => [key, fence[key]]))
}

function validToolGateResolutionAck(frame, task, pending) {
  const identity = pending?.identity
  const receiptDigest = task.checkpointReceipts?.get(identity?.session_id)?.get(frame.through_seq)
  return exactKeys(frame, GATE_ACK_FIELDS) && frame.type === 'tool_gate_resolution_ack' && identity &&
    TASK_FENCE_FIELDS.every(key => frame[key] === identity[key]) &&
    frame.request_id === pending.requestID && frame.state_version === pending.stateVersion &&
    Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 &&
    typeof frame.checkpoint_digest === 'string' && /^[a-f0-9]{64}$/.test(frame.checkpoint_digest) &&
    receiptDigest === frame.checkpoint_digest && task.runtimeSequence > 0
}

function rememberCheckpointReceipt(task, sessionID, through, digest) {
  task.checkpointReceipts ??= new Map()
  const receipts = task.checkpointReceipts.get(sessionID) ?? new Map()
  const previous = receipts.get(through)
  if (previous !== undefined && previous !== digest) throw new Error('checkpoint receipt changed')
  receipts.set(through, digest)
  task.checkpointReceipts.set(sessionID, receipts)
}

function matchesLateToolResult(frame, late) {
  let images
  try { images = decodeToolImages(frame.images, late.name) } catch {}
  return images !== undefined && exactKeys(frame, ['type', ...TASK_FENCE_FIELDS, 'id', 'call_id', 'status', 'output', 'images',
    'server_instance_id', 'runtime_id', 'runtime_generation', 'runtime_sequence']) &&
    frame.type === 'tool_result' && ID.test(frame.id) && ID.test(frame.call_id) && late.id === frame.id &&
    late.callID === frame.call_id && late.runtimeSequence === frame.runtime_sequence && late.sessionID === frame.session_id &&
    TASK_FENCE_FIELDS.filter(key => key !== 'session_id').every(key => frame[key] === late.fence[key]) &&
    ['succeeded', 'failed'].includes(frame.status) && typeof frame.output === 'string' &&
    Buffer.byteLength(frame.output) <= MAX_TOOL_OUTPUT_BYTES && Array.isArray(frame.images) && frame.images.length <= 4
}

function taskResponseKey(type, correlationID, runtimeSequence, sessionID) {
  return JSON.stringify([runtimeSequence, type, sessionID, correlationID])
}

function taskResponseCorrelation(frame) {
  if (frame.type === 'checkpoint_ack' || frame.type === 'checkpoint_page') return frame.id
  if (frame.type === 'child_session' || frame.type === 'child_settle_ack') return frame.call_id
  return undefined
}

function digestNames(names) {
  return createHash('sha256').update(JSON.stringify([...names].sort())).digest('hex')
}

function pendingTaskResponse(frame, task) {
  const responseType = ({ checkpoint: 'checkpoint_ack', checkpoint_read: 'checkpoint_page',
    child_create: 'child_session', child_settle: 'child_settle_ack' })[frame.type]
  if (!responseType) return undefined
  if (!Number.isSafeInteger(task.runtimeSequence) || task.runtimeSequence < 1) return undefined
  const correlationID = frame.id ?? frame.call_id
  if (typeof correlationID !== 'string' || !ID.test(correlationID) || typeof frame.session_id !== 'string' || !ID.test(frame.session_id)) {
    throw new Error('invalid task response identity')
  }
  const pending = { responseType, correlationID, runtimeSequence: task.runtimeSequence,
    identity: { ...task.fence, session_id: frame.session_id } }
  if (frame.type === 'checkpoint') {
    if (!Number.isSafeInteger(frame.through_seq) || frame.through_seq < 0 || typeof frame.sha256 !== 'string' || !/^[a-f0-9]{64}$/.test(frame.sha256)) {
      throw new Error('invalid task checkpoint response identity')
    }
    pending.through = frame.through_seq
    pending.digest = frame.sha256
  } else if (frame.type === 'checkpoint_read') {
    if (!Number.isSafeInteger(frame.from_seq) || frame.from_seq < 0) throw new Error('invalid task checkpoint read identity')
    pending.from = frame.from_seq
  } else if (frame.type === 'child_create') {
    const args = frame.arguments
    if (!validDelegateSelection(args) ||
        typeof args.title !== 'string' || !args.title.trim() || Buffer.byteLength(args.title) > 256 ||
        typeof args.objective !== 'string' || !args.objective.trim() || Buffer.byteLength(args.objective) > MAX_DELEGATE_OBJECTIVE_BYTES ||
        (Object.hasOwn(args, 'run_in_background') && typeof args.run_in_background !== 'boolean') ||
        !Array.isArray(args.tool_names) || args.tool_names.length > 64 ||
        args.tool_names.some(name => typeof name !== 'string' || !TOOL_NAME.test(name)) ||
        new Set(args.tool_names).size !== args.tool_names.length) throw new Error('invalid task child request identity')
    pending.objectiveDigest = createHash('sha256').update(args.objective).digest('hex')
    pending.toolNamesDigest = digestNames(args.tool_names)
    pending.runInBackground = args.run_in_background
    pending.allowControls = frame.session_id === task.fence.session_id &&
      task.startFrame?.tools?.some(tool => tool.name === 'dsh_delegate') === true
  } else {
    pending.status = frame.status
  }
  pending.key = taskResponseKey(responseType, correlationID, task.runtimeSequence, frame.session_id)
  return pending
}

function matchesLateTaskResponse(frame, pending, runtime) {
  const accountKeys = ['server_instance_id', 'runtime_id', 'runtime_generation', 'runtime_sequence']
  const common = frame.type === pending.responseType && frame.runtime_sequence === pending.runtimeSequence &&
    frame.server_instance_id === runtime.server_instance_id && frame.runtime_id === runtime.runtime_id &&
    frame.runtime_generation === runtime.runtime_generation &&
    frame.task_id === pending.identity.task_id && frame.owner_id === pending.identity.owner_id &&
    frame.agent_id === pending.identity.agent_id && frame.generation === pending.identity.generation &&
    frame.authorization_version === pending.identity.authorization_version
  if (!common) return false
  if (frame.type === 'checkpoint_ack') {
    return exactKeys(frame, ['type', ...TASK_FENCE_FIELDS, 'id', 'ok', 'through_seq', 'sha256', ...accountKeys]) &&
      frame.session_id === pending.identity.session_id && frame.id === pending.correlationID && typeof frame.ok === 'boolean' &&
      frame.through_seq === pending.through && frame.sha256 === pending.digest
  }
  if (frame.type === 'checkpoint_page') {
    return exactKeys(frame, ['type', ...TASK_FENCE_FIELDS, 'id', 'ok', 'from_seq', 'through_seq', 'payload', 'sha256', ...accountKeys]) &&
      frame.session_id === pending.identity.session_id && frame.id === pending.correlationID && typeof frame.ok === 'boolean' &&
      frame.from_seq === pending.from && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= frame.from_seq &&
      typeof frame.payload === 'string' && Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 &&
      /^[a-f0-9]{64}$/.test(frame.sha256) && createHash('sha256').update(frame.payload).digest('hex') === frame.sha256
  }
  if (frame.type === 'child_session') {
    const keys = ['type', ...TASK_FENCE_FIELDS, 'call_id', 'parent_session_id', 'objective', 'tools', 'checkpoint_through_seq',
      'checkpoint_sha256', 'step_status', 'summary', ...accountKeys]
    const hasSettledOutput = Object.hasOwn(frame, 'settled_output')
    return exactKeys(frame, hasSettledOutput ? [...keys, 'settled_output'] : keys) && frame.call_id === pending.correlationID &&
      frame.parent_session_id === pending.identity.session_id && typeof frame.objective === 'string' &&
      createHash('sha256').update(frame.objective).digest('hex') === pending.objectiveDigest &&
      typeof frame.session_id === 'string' && ID.test(frame.session_id) && frame.session_id !== pending.identity.session_id &&
      validLateChildTools(frame.tools, pending.toolNamesDigest, pending.allowControls) && Number.isSafeInteger(frame.checkpoint_through_seq) && frame.checkpoint_through_seq >= -1 &&
      (frame.checkpoint_through_seq === -1 ? frame.checkpoint_sha256 === '' :
        typeof frame.checkpoint_sha256 === 'string' && /^[a-f0-9]{64}$/.test(frame.checkpoint_sha256)) &&
      ['running', 'succeeded', 'failed', 'unknown'].includes(frame.step_status) &&
      validChildSummary(frame.summary) &&
      (!hasSettledOutput || pending.runInBackground !== true && ['succeeded', 'failed'].includes(frame.step_status) && typeof frame.settled_output === 'string' &&
        Buffer.byteLength(frame.settled_output) <= MAX_TOOL_OUTPUT_BYTES)
  }
  if (frame.type === 'child_settle_ack') {
    const keys = ['type', ...TASK_FENCE_FIELDS, 'call_id', 'ok', 'status', 'summary', 'output', ...accountKeys]
    const hasOutput = Object.hasOwn(frame, 'output')
    return exactKeys(frame, hasOutput ? keys : keys.filter(key => key !== 'output')) &&
      frame.call_id === pending.correlationID && frame.session_id === pending.identity.session_id &&
      frame.ok === true && ['succeeded', 'failed'].includes(frame.status) && frame.status === pending.status &&
      validChildSummary(frame.summary) &&
      (!hasOutput || typeof frame.output === 'string' && Buffer.byteLength(frame.output) <= MAX_TOOL_OUTPUT_BYTES)
  }
  return false
}

function coordinatorResponseKey(type, id, runtimeSequence) {
  return JSON.stringify([runtimeSequence, type, id])
}

function pendingCoordinatorResponse(frame, coordinator) {
  const responseType = ({ checkpoint: 'checkpoint_ack', checkpoint_read: 'checkpoint_page' })[frame.type]
  if (!responseType) return undefined
  if (!ID.test(frame.id ?? '') || !Number.isSafeInteger(coordinator.runtimeSequence) || coordinator.runtimeSequence < 1) {
    throw new Error('invalid coordinator response identity')
  }
  const pending = { responseType, id: frame.id, runtimeSequence: coordinator.runtimeSequence, fence: coordinator.fence }
  if (frame.type === 'checkpoint') {
    pending.through = frame.through_seq
    pending.digest = frame.sha256
  } else {
    pending.from = frame.from_seq
  }
  pending.key = coordinatorResponseKey(responseType, frame.id, coordinator.runtimeSequence)
  return pending
}

function matchesLateCoordinatorResponse(frame, pending, runtime) {
  const accountKeys = ['server_instance_id', 'runtime_id', 'runtime_generation', 'runtime_sequence']
  if (frame.type !== pending.responseType || frame.id !== pending.id || frame.runtime_sequence !== pending.runtimeSequence ||
      frame.server_instance_id !== runtime.server_instance_id || frame.runtime_id !== runtime.runtime_id ||
      frame.runtime_generation !== runtime.runtime_generation ||
      COORDINATOR_FENCE_FIELDS.some(key => frame[key] !== pending.fence[key])) return false
  const base = ['type', ...COORDINATOR_FENCE_FIELDS, 'id', 'ok', ...accountKeys]
  if (frame.type === 'checkpoint_ack') {
    return exactKeys(frame, [...base, 'through_seq', 'sha256']) && typeof frame.ok === 'boolean' &&
      frame.through_seq === pending.through && frame.sha256 === pending.digest
  }
  return exactKeys(frame, [...base, 'from_seq', 'through_seq', 'payload', 'sha256']) && typeof frame.ok === 'boolean' &&
    frame.from_seq === pending.from && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= frame.from_seq &&
    typeof frame.payload === 'string' && Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 &&
    /^[a-f0-9]{64}$/.test(frame.sha256) && createHash('sha256').update(frame.payload).digest('hex') === frame.sha256
}

function mainConversationResponseKey(type, id, runtimeSequence) {
  return JSON.stringify([runtimeSequence, type, id])
}

function pendingMainConversationResponse(frame, mainConversation) {
  const responseType = ({ checkpoint: 'checkpoint_ack', checkpoint_read: 'checkpoint_page', tool_call: 'tool_result' })[frame.type]
  if (!responseType) return undefined
  if (!ID.test(frame.id ?? '') || !Number.isSafeInteger(mainConversation.runtimeSequence) || mainConversation.runtimeSequence < 1) {
    throw new Error('invalid main conversation response identity')
  }
  const pending = { responseType, id: frame.id, runtimeSequence: mainConversation.runtimeSequence, fence: mainConversation.fence }
  if (frame.type === 'checkpoint') {
    pending.through = frame.through_seq
    pending.digest = frame.sha256
  } else if (frame.type === 'checkpoint_read') {
    pending.from = frame.from_seq
  } else {
    pending.callID = frame.call_id
    pending.name = frame.name
  }
  pending.key = mainConversationResponseKey(responseType, frame.id, mainConversation.runtimeSequence)
  return pending
}

function matchesLateMainConversationResponse(frame, pending, runtime) {
  const accountKeys = ['server_instance_id', 'runtime_id', 'runtime_generation', 'runtime_sequence']
  if (frame.type !== pending.responseType || frame.id !== pending.id || frame.runtime_sequence !== pending.runtimeSequence ||
      frame.server_instance_id !== runtime.server_instance_id || frame.runtime_id !== runtime.runtime_id ||
      frame.runtime_generation !== runtime.runtime_generation ||
      MAIN_CONVERSATION_FENCE_FIELDS.some(key => frame[key] !== pending.fence[key])) return false
  if (frame.type === 'tool_result') {
    const base = ['type', ...MAIN_CONVERSATION_FENCE_FIELDS, 'id', 'call_id', 'status', 'output', ...accountKeys]
    if (frame.status === 'deferred') {
      if (frame.call_id !== pending.callID || frame.tool_name !== pending.name) return false
      const withoutAccountFields = Object.fromEntries(Object.entries(frame).filter(([key]) => !accountKeys.includes(key)))
      return validDeferredToolResultFrame(withoutAccountFields, pending.fence, 0, pending.callID, pending.name)
    }
    return (exactKeys(frame, base) || exactKeys(frame, [...base, 'images'])) && frame.call_id === pending.callID &&
      ['succeeded', 'failed'].includes(frame.status) && typeof frame.output === 'string' && frame.output.isWellFormed() &&
      !frame.output.includes('\0') && Buffer.byteLength(frame.output, 'utf8') <= MAX_TOOL_OUTPUT_BYTES &&
      (!Object.hasOwn(frame, 'images') || Array.isArray(frame.images) && frame.images.length === 0)
  }
  const base = ['type', ...MAIN_CONVERSATION_FENCE_FIELDS, 'id', 'ok', ...accountKeys]
  if (frame.type === 'checkpoint_ack') {
    return exactKeys(frame, [...base, 'through_seq', 'sha256']) && typeof frame.ok === 'boolean' &&
      frame.through_seq === pending.through && frame.sha256 === pending.digest
  }
  return exactKeys(frame, [...base, 'from_seq', 'through_seq', 'payload', 'sha256']) && typeof frame.ok === 'boolean' &&
    frame.from_seq === pending.from && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= frame.from_seq &&
    typeof frame.payload === 'string' && Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 &&
    /^[a-f0-9]{64}$/.test(frame.sha256) && createHash('sha256').update(frame.payload).digest('hex') === frame.sha256
}

function coordinatorFence(frame) {
  return Object.fromEntries(COORDINATOR_FENCE_FIELDS.map(key => [key, frame[key]]))
}

function mainConversationFence(frame) {
  return Object.fromEntries(MAIN_CONVERSATION_FENCE_FIELDS.map(key => [key, frame[key]]))
}

function validMainConversationFence(fence) {
  return fence.context_role === 'main_conversation' &&
    MAIN_CONVERSATION_FENCE_FIELDS.filter(key => !['context_role', 'generation'].includes(key)).every(key =>
      typeof fence[key] === 'string' && ID.test(fence[key])) &&
    Number.isSafeInteger(fence.generation) && fence.generation > 0
}

function validCoordinatorFence(fence) {
  return fence.context_role === 'coordinator' &&
    ['conversation_id', 'message_id', 'owner_id', 'actor_id', 'agent_id', 'session_id'].every(key => typeof fence[key] === 'string' && ID.test(fence[key])) &&
    ['conversation', 'compaction'].includes(fence.purpose) &&
    (fence.purpose === 'conversation' ? fence.operation_id === '' : typeof fence.operation_id === 'string' && ID.test(fence.operation_id)) &&
    /^[a-z0-9]{1,128}$/.test(fence.message_id) &&
    ['generation', 'authorization_version'].every(key => Number.isSafeInteger(fence[key]) && fence[key] > 0)
}

function taskValidationReviewFence(frame) {
  return Object.fromEntries(TASK_VALIDATION_REVIEW_FENCE_FIELDS.map(key => [key, frame[key]]))
}

function validTaskValidationReviewFence(fence) {
  return fence.context_role === 'task_validation_review' && fence.purpose === 'task_validation_review' &&
    ['owner_id', 'actor_id', 'task_id', 'session_id'].every(key => typeof fence[key] === 'string' && ID.test(fence[key])) &&
    Number.isSafeInteger(fence.task_revision) && fence.task_revision >= 0 &&
    Number.isSafeInteger(fence.result_event_sequence) && fence.result_event_sequence > 0 &&
    typeof fence.result_sha256 === 'string' && /^[a-f0-9]{64}$/.test(fence.result_sha256) &&
    Number.isSafeInteger(fence.claim_generation) && fence.claim_generation > 0 &&
    typeof fence.lease_owner === 'string' && fence.lease_owner.length > 0 && fence.lease_owner.trim() === fence.lease_owner &&
    Buffer.byteLength(fence.lease_owner, 'utf8') <= 128
}

function coordinatorMessageKey(fence) {
  return JSON.stringify([fence.conversation_id, fence.session_id, fence.message_id])
}

function mainConversationMessageKey(fence, messageID = '') {
  return JSON.stringify([fence.conversation_id, fence.session_id, messageID])
}

function mainConversationStartContentDigest(frame) {
  const content = { ...frame }
  for (const field of ['runtime_sequence', 'resume', 'checkpoint_through_seq', 'checkpoint_sha256']) delete content[field]
  return startDigest(content)
}

function coordinatorStartContentDigest(frame) {
  const content = { ...frame }
  for (const field of ['runtime_sequence', 'resume', 'checkpoint_through_seq', 'checkpoint_sha256', 'prompt']) delete content[field]
  return startDigest(content)
}

function validAccountStart(frame, runtime) {
  const start = { ...frame, type: 'start' }
  const validAgentToolProfile = !Object.hasOwn(frame, 'agent_tool_profile') ||
    ['web_research', 'web_research_parallel'].includes(frame.agent_tool_profile)
  const validFrame = validStart(start)
  return frame.type === 'task_start' && Object.keys(frame).every(key => ACCOUNT_START_KEYS.includes(key)) && validAgentToolProfile && validFrame &&
    Number.isSafeInteger(frame.runtime_sequence) && frame.runtime_sequence > 0 &&
    frame.owner_id === runtime.owner_id && frame.server_instance_id === runtime.server_instance_id &&
    frame.runtime_id === runtime.runtime_id && frame.runtime_generation === runtime.runtime_generation
}

function validTaskAgentObservation(frame, task) {
  const common = [...TASK_FENCE_FIELDS, 'task_revision', 'observation_sequence']
  if (!Number.isSafeInteger(frame.task_revision) || frame.task_revision !== task.startFrame.task_revision ||
      !Number.isSafeInteger(frame.observation_sequence) || frame.observation_sequence < 1 ||
      frame.observation_sequence <= (task.observationSequences.get(frame.session_id) ?? 0)) return false
  let expected
  if (frame.type === 'agent_status') {
    expected = ['type', ...common, 'status']
    if (!['idle', 'running'].includes(frame.status)) return false
  } else if (frame.type === 'agent_activity') {
    expected = ['type', ...common, 'phase', 'state', 'activity_id']
    if (!TASK_AGENT_ACTIVITY_PHASES.has(frame.phase) || !TASK_AGENT_ACTIVITY_STATES.has(frame.state) || !ID.test(frame.activity_id ?? '')) return false
  } else if (frame.type === 'agent_heartbeat') {
    expected = ['type', ...common, 'phase', 'activity_id']
    if (!((frame.phase === '' && frame.activity_id === '') ||
        (TASK_AGENT_ACTIVITY_PHASES.has(frame.phase) && ID.test(frame.activity_id ?? '')))) return false
  } else {
    return false
  }
  if (Object.keys(frame).sort().join(',') !== expected.sort().join(',')) return false
  task.observationSequences.set(frame.session_id, frame.observation_sequence)
  return true
}

function validAccountCoordinatorStart(frame, runtime) {
  const start = { ...frame, type: 'start' }
  return Object.keys(frame).every(key => COORDINATOR_START_KEYS.includes(key)) && frame.type === 'coordinator_start' && frame.version === 1 &&
    validCoordinatorFence(coordinatorFence(frame)) && Array.isArray(frame.tools) && frame.tools.length === 0 &&
    validStart(start) && Number.isSafeInteger(frame.runtime_sequence) && frame.runtime_sequence > 0 &&
    frame.owner_id === runtime.owner_id && frame.server_instance_id === runtime.server_instance_id &&
    frame.runtime_id === runtime.runtime_id && frame.runtime_generation === runtime.runtime_generation
}

function validAccountMainConversationStart(frame, runtime) {
  const { server_instance_id: _serverInstanceID, runtime_id: _runtimeID,
    runtime_generation: _runtimeGeneration, runtime_sequence: _runtimeSequence, ...start } = frame
  start.type = 'start'
  return Object.keys(frame).every(key => MAIN_CONVERSATION_START_KEYS.includes(key)) &&
    MAIN_CONVERSATION_START_KEYS.filter(key => !['max_tokens', 'context_window_tokens', 'checkpoint_through_seq', 'checkpoint_sha256', 'progress_contract_version'].includes(key))
      .every(key => Object.hasOwn(frame, key)) &&
    frame.type === 'main_conversation_start' && frame.version === 1 && validMainConversationFence(mainConversationFence(frame)) &&
    /^m[a-z0-9]{7}$/.test(frame.message_id ?? '') && Number.isSafeInteger(frame.authorization_version) && frame.authorization_version > 0 &&
    Array.isArray(frame.tools) && validStart(start) &&
    Number.isSafeInteger(frame.runtime_sequence) && frame.runtime_sequence > 0 &&
    frame.owner_id === runtime.owner_id && frame.server_instance_id === runtime.server_instance_id &&
    frame.runtime_id === runtime.runtime_id && frame.runtime_generation === runtime.runtime_generation
}

function validAccountTaskValidationReviewStart(frame, runtime) {
  const { server_instance_id: _serverInstanceID, runtime_id: _runtimeID, runtime_generation: _runtimeGeneration,
    runtime_sequence: _runtimeSequence, ...start } = frame
  start.type = 'start'
  return Object.keys(frame).every(key => TASK_VALIDATION_REVIEW_START_KEYS.includes(key)) &&
    TASK_VALIDATION_REVIEW_START_KEYS.filter(key => key !== 'max_tokens').every(key => Object.hasOwn(frame, key)) &&
    frame.type === 'task_validation_review_start' &&
    frame.version === 1 && validTaskValidationReviewFence(taskValidationReviewFence(frame)) && validStart(start) &&
    Number.isSafeInteger(frame.runtime_sequence) && frame.runtime_sequence > 0 &&
    frame.owner_id === runtime.owner_id && frame.server_instance_id === runtime.server_instance_id &&
    frame.runtime_id === runtime.runtime_id && frame.runtime_generation === runtime.runtime_generation
}

function validTaskValidationReviewChildFrame(frame, identity) {
  const base = ['type', ...TASK_VALIDATION_REVIEW_FENCE_FIELDS]
  if (!validTaskValidationReviewFence(taskValidationReviewFence(frame)) ||
      TASK_VALIDATION_REVIEW_FENCE_FIELDS.some(key => frame[key] !== identity[key])) return false
  if (frame.type === 'checkpoint') {
    return exactKeys(frame, [...base, 'id', 'from_seq', 'through_seq', 'payload', 'sha256']) &&
      typeof frame.id === 'string' && frame.id.length > 0 && Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0 &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= frame.from_seq && typeof frame.payload === 'string' &&
      Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'checkpoint_read') {
    return exactKeys(frame, [...base, 'id', 'from_seq']) && typeof frame.id === 'string' && frame.id.length > 0 &&
      Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0
  }
  if (frame.type === 'model') {
    return exactKeys(frame, [...base, 'id', 'through_seq', 'request', 'sha256']) && typeof frame.id === 'string' && frame.id.length > 0 &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 && frame.request && typeof frame.request === 'object' &&
      !Array.isArray(frame.request) && Array.isArray(frame.request.tools) && frame.request.tools.length === 0 &&
      /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'model_cancel') return exactKeys(frame, [...base, 'id']) && typeof frame.id === 'string' && frame.id.length > 0
  if (frame.type === 'task_validation_review_settled') {
    return exactKeys(frame, [...base, 'through_seq', 'result']) && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 &&
      typeof frame.result === 'string' && frame.result.isWellFormed() && frame.result.trim() !== '' &&
      Buffer.byteLength(frame.result, 'utf8') <= 16 * 1024
  }
  if (frame.type === 'task_validation_review_cancelled') {
    return exactKeys(frame, [...base, 'through_seq']) && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= -1
  }
  return false
}

function validTaskValidationReviewResponseFrame(frame, identity) {
  const base = ['type', ...TASK_VALIDATION_REVIEW_FENCE_FIELDS]
  if (!validTaskValidationReviewFence(taskValidationReviewFence(frame)) ||
      TASK_VALIDATION_REVIEW_FENCE_FIELDS.some(key => frame[key] !== identity[key])) return false
  if (frame.type === 'checkpoint_ack') {
    return exactKeys(frame, [...base, 'id', 'ok', 'through_seq', 'sha256']) && typeof frame.id === 'string' &&
      typeof frame.ok === 'boolean' && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'checkpoint_page') {
    return exactKeys(frame, [...base, 'id', 'ok', 'from_seq', 'through_seq', 'payload', 'sha256']) && typeof frame.id === 'string' &&
      typeof frame.ok === 'boolean' && Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0 &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= frame.from_seq && typeof frame.payload === 'string' &&
      Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'model_chunk') {
    return exactKeys(frame, [...base, 'id', 'index', 'chunk']) && typeof frame.id === 'string' &&
      Number.isSafeInteger(frame.index) && frame.index >= 0 && frame.chunk && typeof frame.chunk === 'object' && !Array.isArray(frame.chunk)
  }
  if (frame.type === 'model_end') {
    if (exactKeys(frame, [...base, 'id', 'ok'])) return typeof frame.id === 'string' && typeof frame.ok === 'boolean'
    return exactKeys(frame, [...base, 'id', 'ok', 'failure_code']) && typeof frame.id === 'string' && frame.ok === false &&
      frame.failure_code === 'CONTEXT_WINDOW_EXCEEDED'
  }
  return false
}

function validCoordinatorChildFrame(frame, identity) {
  const base = ['type', ...COORDINATOR_FENCE_FIELDS]
  if (!validCoordinatorFence(coordinatorFence(frame)) || COORDINATOR_FENCE_FIELDS.some(key => frame[key] !== identity[key])) return false
  if (frame.type === 'checkpoint') {
    return exactKeys(frame, [...base, 'id', 'from_seq', 'through_seq', 'payload', 'sha256']) &&
      typeof frame.id === 'string' && frame.id.length > 0 && Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0 &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= frame.from_seq && typeof frame.payload === 'string' &&
      Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'checkpoint_read') {
    return exactKeys(frame, [...base, 'id', 'from_seq']) && typeof frame.id === 'string' && frame.id.length > 0 &&
      Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0
  }
  if (frame.type === 'model') {
    return exactKeys(frame, [...base, 'id', 'through_seq', 'request', 'sha256']) && typeof frame.id === 'string' && frame.id.length > 0 &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 && frame.request && typeof frame.request === 'object' &&
      !Array.isArray(frame.request) && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'model_cancel') return exactKeys(frame, [...base, 'id']) && typeof frame.id === 'string' && frame.id.length > 0
  if (frame.type === 'coordinator_settled') {
    return exactKeys(frame, [...base, 'through_seq', 'result']) && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 &&
      typeof frame.result === 'string' && frame.result.isWellFormed() &&
      Buffer.byteLength(frame.result, 'utf8') <= (identity.purpose === 'compaction' ? 256 * 1024 : 4096)
  }
  if (frame.type === 'coordinator_cancelled') {
    return exactKeys(frame, [...base, 'through_seq']) && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= -1
  }
  return false
}

function validCoordinatorResponseFrame(frame, identity) {
  const base = ['type', ...COORDINATOR_FENCE_FIELDS]
  if (!validCoordinatorFence(coordinatorFence(frame)) || COORDINATOR_FENCE_FIELDS.some(key => frame[key] !== identity[key])) return false
  if (frame.type === 'checkpoint_ack') {
    return exactKeys(frame, [...base, 'id', 'ok', 'through_seq', 'sha256']) && typeof frame.id === 'string' &&
      typeof frame.ok === 'boolean' && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'checkpoint_page') {
    return exactKeys(frame, [...base, 'id', 'ok', 'from_seq', 'through_seq', 'payload', 'sha256']) && typeof frame.id === 'string' &&
      typeof frame.ok === 'boolean' && Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0 && Number.isSafeInteger(frame.through_seq) &&
      frame.through_seq >= frame.from_seq && typeof frame.payload === 'string' && Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 &&
      /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'model_chunk') {
    return exactKeys(frame, [...base, 'id', 'index', 'chunk']) && typeof frame.id === 'string' && Number.isSafeInteger(frame.index) &&
      frame.index >= 0 && frame.chunk && typeof frame.chunk === 'object' && !Array.isArray(frame.chunk)
  }
  if (frame.type === 'model_end') {
    if (exactKeys(frame, [...base, 'id', 'ok'])) return typeof frame.id === 'string' && typeof frame.ok === 'boolean'
    return exactKeys(frame, [...base, 'id', 'ok', 'failure_code']) && typeof frame.id === 'string' && frame.ok === false &&
      frame.failure_code === 'CONTEXT_WINDOW_EXCEEDED'
  }
  return false
}

function validMainConversationChildFrame(frame, mainConversation) {
  const base = ['type', ...MAIN_CONVERSATION_FENCE_FIELDS]
  const identity = mainConversation.fence
  if (!validMainConversationFence(mainConversationFence(frame)) ||
      MAIN_CONVERSATION_FENCE_FIELDS.some(key => frame[key] !== identity[key])) return false
  if (frame.type === 'checkpoint') {
    return exactKeys(frame, [...base, 'id', 'from_seq', 'through_seq', 'payload', 'sha256']) && ID.test(frame.id ?? '') &&
      Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0 && Number.isSafeInteger(frame.through_seq) &&
      frame.through_seq >= frame.from_seq && typeof frame.payload === 'string' &&
      Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'checkpoint_read') {
    return exactKeys(frame, [...base, 'id', 'from_seq']) && ID.test(frame.id ?? '') &&
      Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0
  }
  if (frame.type === 'model') {
    const fields = ['id', 'through_seq', 'request', 'sha256']
    if (Object.hasOwn(frame, 'purpose')) fields.push('purpose')
    return exactKeys(frame, [...base, ...fields]) && (!Object.hasOwn(frame, 'purpose') || frame.purpose === 'compaction') &&
      ID.test(frame.id ?? '') &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 && frame.request && typeof frame.request === 'object' &&
      !Array.isArray(frame.request) && Array.isArray(frame.request.tools) &&
      (frame.purpose === 'compaction' ? frame.request.tools.length === 0 :
        frame.request.tools.length === mainConversation.startFrame.tools.length &&
        new Set(frame.request.tools.map(tool => tool?.name)).size === frame.request.tools.length &&
        frame.request.tools.every(tool => mainConversation.startFrame.tools.some(allowed => allowed.name === tool?.name))) &&
      /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'tool_call') {
    return exactKeys(frame, [...base, 'id', 'through_seq', 'call_id', 'name', 'arguments']) &&
      ID.test(frame.id ?? '') && ID.test(frame.call_id ?? '') &&
      mainConversation.startFrame.tools.some(tool => tool.name === frame.name) &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 &&
      frame.arguments && typeof frame.arguments === 'object' && !Array.isArray(frame.arguments)
  }
  if (frame.type === 'tool_gate_resolution_ack') {
    return exactKeys(frame, [...base, 'message_id', 'authorization_version', 'request_id', 'state_version', 'through_seq', 'checkpoint_digest']) &&
      frame.message_id === mainConversation.messageID && frame.authorization_version === mainConversation.authorizationVersion &&
      ID.test(frame.request_id ?? '') && Number.isSafeInteger(frame.state_version) && frame.state_version > 0 &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 && /^[a-f0-9]{64}$/.test(frame.checkpoint_digest ?? '')
  }
  if (frame.type === 'model_cancel') return exactKeys(frame, [...base, 'id']) && ID.test(frame.id ?? '')
  if (frame.type === 'main_conversation_settled') {
    const common = frame.message_id === mainConversation.messageID &&
      frame.authorization_version === mainConversation.authorizationVersion && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0
    const inline = exactKeys(frame, [...base, 'message_id', 'authorization_version', 'through_seq', 'result']) &&
      typeof frame.result === 'string' && frame.result.isWellFormed() && frame.result.trim() !== '' &&
      Buffer.byteLength(frame.result, 'utf8') <= MAX_TOOL_OUTPUT_BYTES
    const described = mainConversation.startFrame.progress_contract_version === 1 &&
      exactKeys(frame, [...base, 'message_id', 'authorization_version', 'through_seq', 'result_bytes', 'result_sha256']) &&
      Number.isSafeInteger(frame.result_bytes) && frame.result_bytes > 16 * 1024 && /^[a-f0-9]{64}$/.test(frame.result_sha256 ?? '')
    return common && (inline || described)
  }
  if (frame.type === 'main_conversation_terminated') {
    return exactKeys(frame, [...base, 'message_id', 'authorization_version', 'through_seq', 'reason']) &&
      frame.message_id === mainConversation.messageID && frame.authorization_version === mainConversation.authorizationVersion &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= -1 &&
      typeof frame.reason === 'string' && frame.reason.length > 0 && frame.reason.length <= 128
  }
  return false
}

function validMainConversationResponseFrame(frame, mainConversation) {
  const identity = mainConversation.fence
  const base = ['type', ...MAIN_CONVERSATION_FENCE_FIELDS]
  if (!validMainConversationFence(mainConversationFence(frame)) ||
      MAIN_CONVERSATION_FENCE_FIELDS.some(key => frame[key] !== identity[key])) return false
  if (frame.type === 'tool_result') {
    if (frame.status === 'deferred') {
      return validDeferredToolResultFrame(frame, identity, 0, frame.call_id, frame.tool_name)
    }
    const keys = [...base, 'id', 'call_id', 'status', 'output']
    return (exactKeys(frame, keys) || exactKeys(frame, [...keys, 'images'])) && ID.test(frame.id ?? '') &&
      ID.test(frame.call_id ?? '') && ['succeeded', 'failed'].includes(frame.status) &&
      typeof frame.output === 'string' && frame.output.isWellFormed() && !frame.output.includes('\0') &&
      Buffer.byteLength(frame.output, 'utf8') <= MAX_TOOL_OUTPUT_BYTES &&
      (!Object.hasOwn(frame, 'images') || Array.isArray(frame.images) && frame.images.length === 0)
  }
  if (frame.type === 'tool_gate_resolution') {
    return validToolGateResolutionFrame(frame, identity, 0, mainConversation.messageID, mainConversation.authorizationVersion)
  }
  if (frame.type === 'checkpoint_ack') {
    return exactKeys(frame, [...base, 'id', 'ok', 'through_seq', 'sha256']) && ID.test(frame.id ?? '') &&
      typeof frame.ok === 'boolean' && Number.isSafeInteger(frame.through_seq) && frame.through_seq >= 0 && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'checkpoint_page') {
    return exactKeys(frame, [...base, 'id', 'ok', 'from_seq', 'through_seq', 'payload', 'sha256']) && ID.test(frame.id ?? '') &&
      typeof frame.ok === 'boolean' && Number.isSafeInteger(frame.from_seq) && frame.from_seq >= 0 &&
      Number.isSafeInteger(frame.through_seq) && frame.through_seq >= frame.from_seq && typeof frame.payload === 'string' &&
      Buffer.byteLength(frame.payload) <= MAX_FRAME_BYTES / 2 && /^[a-f0-9]{64}$/.test(frame.sha256)
  }
  if (frame.type === 'model_chunk') {
    return exactKeys(frame, [...base, 'id', 'index', 'chunk']) && ID.test(frame.id ?? '') &&
      Number.isSafeInteger(frame.index) && frame.index >= 0 && frame.chunk && typeof frame.chunk === 'object' && !Array.isArray(frame.chunk)
  }
  if (frame.type === 'model_end') {
    if (exactKeys(frame, [...base, 'id', 'ok'])) return ID.test(frame.id ?? '') && typeof frame.ok === 'boolean'
    return exactKeys(frame, [...base, 'id', 'ok', 'failure_code']) && ID.test(frame.id ?? '') && frame.ok === false &&
      frame.failure_code === 'CONTEXT_WINDOW_EXCEEDED'
  }
  return false
}

function frameBytes(frame) {
  const bytes = Buffer.from(`${JSON.stringify(frame)}\n`)
  if (bytes.length > MAX_FRAME_BYTES) throw new Error('runtime frame exceeds limit')
  return bytes
}

function canonicalJSON(value) {
  if (Array.isArray(value)) return `[${value.map(canonicalJSON).join(',')}]`
  if (value && typeof value === 'object') {
    return `{${Object.keys(value).sort().map(key => `${JSON.stringify(key)}:${canonicalJSON(value[key])}`).join(',')}}`
  }
  return JSON.stringify(value)
}

function startDigest(frame) {
  return createHash('sha256').update(canonicalJSON(frame)).digest('hex')
}

export class AccountRuntime {
  constructor(input, output) {
    this.input = input
    this.output = output
    this.workspaceCwd = workspaceWorkingDirectory(process.env.MORDE_WORKSPACE_DIR)
    this.runtime = undefined
    this.tasks = new Map()
    this.lateToolResults = new Map()
    this.lateTaskResponses = new Map()
    this.lateCoordinatorResponses = new Map()
    this.lateMainConversationResponses = new Map()
    this.coordinators = new Map()
    this.mainConversations = new Map()
    this.taskValidationReviews = new Map()
    this.coordinatorMessages = new Map()
    this.mainConversationMessages = new Map()
    this.activeTaskIDs = new Set()
    this.lastRuntimeSequence = 0
    this.lastAcceptedStart = undefined
    this.lastCoordinatorSequence = 0
    this.lastAcceptedCoordinatorStart = undefined
    this.lastMainConversationSequence = 0
    this.lastAcceptedMainConversationStart = undefined
    this.lastTaskValidationReviewSequence = 0
    this.lastAcceptedTaskValidationReviewStart = undefined
    this.buffer = Buffer.alloc(0)
    this.discardingOversizedFrame = false
    this.writes = Promise.resolve()
    this.frames = Promise.resolve()
    this.stopping = false
    this.stopReason = undefined
    this.stopTimer = undefined
    this.stopSent = false
    this.resolveRun = undefined
    this.rejectRun = undefined
  }

  run() {
    return new Promise((resolve, reject) => {
      this.resolveRun = resolve
      this.rejectRun = reject
      this.input.on('data', chunk => this.receive(chunk))
      this.input.once('end', () => this.shutdown('input_closed'))
      this.input.once('error', () => this.shutdown('input_failed'))
    })
  }

  receive(chunk) {
    const incoming = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)
    this.buffer = Buffer.concat([this.buffer, incoming])
    for (;;) {
      const end = this.buffer.indexOf(10)
      if (this.discardingOversizedFrame) {
        if (end < 0) {
          this.buffer = Buffer.alloc(0)
          return
        }
        this.buffer = this.buffer.subarray(end + 1)
        this.discardingOversizedFrame = false
        continue
      }
      if (end < 0) {
        if (this.buffer.length >= MAX_FRAME_BYTES) {
          this.buffer = Buffer.alloc(0)
          this.discardingOversizedFrame = true
          this.queueProtocolError('frame_too_large')
        }
        return
      }
      const line = this.buffer.subarray(0, end)
      this.buffer = this.buffer.subarray(end + 1)
      if (end >= MAX_FRAME_BYTES) {
        this.queueProtocolError('frame_too_large')
        continue
      }
      this.frames = this.frames.then(() => this.handleLine(line)).catch(() => {
        if (!this.runtime) this.failStartup()
        else this.queueProtocolError('invalid_frame')
      })
    }
  }

  async handleLine(line) {
    let frame
    try {
      frame = JSON.parse(UTF8_DECODER.decode(line))
    } catch {
      if (!this.runtime) return this.failStartup()
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'invalid_frame' })
      return
    }
    if (!frame || typeof frame !== 'object' || Array.isArray(frame) || typeof frame.type !== 'string') {
      if (!this.runtime) return this.failStartup()
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'invalid_frame' })
      return
    }
    if (!this.runtime) {
      if (!validRuntimeStart(frame)) return this.failStartup()
      this.runtime = frame
      await this.send({ ...frame, type: 'runtime_ready', engine_version: ENGINE_VERSION,
        runtime_protocol_version: ACCOUNT_RUNTIME_PROTOCOL_VERSION })
      return
    }
    if (frame.type === 'runtime_start') {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'duplicate_runtime_start' })
      return
    }
    if (frame.type === 'runtime_shutdown') {
      if (!exactKeys(frame, RUNTIME_SHUTDOWN_KEYS) || frame.version !== 1 ||
          !RUNTIME_FIELDS.every(key => frame[key] === this.runtime[key])) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'runtime_fence_mismatch' })
        return
      }
      this.shutdown('requested')
      return
    }
    if (frame.type === 'task_process_admit') {
      await this.admitTaskProcess(frame)
      return
    }
    if (frame.type === 'task_start') {
      await this.startTask(frame)
      return
    }
    if (frame.type === 'coordinator_process_admit') {
      await this.admitCoordinatorProcess(frame)
      return
    }
    if (frame.type === 'coordinator_start') {
      await this.startCoordinator(frame)
      return
    }
    if (frame.type === 'main_conversation_process_admit') {
      await this.admitMainConversationProcess(frame)
      return
    }
    if (frame.type === 'main_conversation_start') {
      await this.startMainConversation(frame)
      return
    }
    if (frame.type === 'task_validation_review_process_admit') {
      await this.admitTaskValidationReviewProcess(frame)
      return
    }
    if (frame.type === 'task_validation_review_start') {
      await this.startTaskValidationReview(frame)
      return
    }
    if (frame.type === 'task_validation_review_cancel') {
      await this.routeTaskValidationReviewFrame(frame)
      return
    }
    if (frame.context_role === 'task_validation_review') {
      await this.routeTaskValidationReviewFrame(frame)
      return
    }
    if (frame.type === 'coordinator_cancel') {
      await this.routeCoordinatorFrame(frame)
      return
    }
    if (frame.type === 'main_conversation_cancel') {
      await this.routeMainConversationFrame(frame)
      return
    }
    if (frame.context_role === 'coordinator') {
      await this.routeCoordinatorFrame(frame)
      return
    }
    if (frame.context_role === 'main_conversation') {
      await this.routeMainConversationFrame(frame)
      return
    }
    await this.routeTaskFrame(frame)
  }

  async startTask(frame) {
    if (this.stopping) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'runtime_stopping' })
      return
    }
    const fence = taskFence(frame)
    if (!validTaskFence(fence) || !validAccountStart(frame, this.runtime)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: frame.owner_id !== this.runtime.owner_id ? 'owner_mismatch' : 'invalid_task_start' })
      return
    }
    const key = taskKey(fence)
    const digest = startDigest(frame)
    if (frame.runtime_sequence <= this.lastRuntimeSequence) {
      if (frame.runtime_sequence < this.lastRuntimeSequence) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'stale_runtime_sequence' })
        return
      }
      const previous = this.lastAcceptedStart
      if (!previous || previous.digest !== digest) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'runtime_sequence_conflict' })
        return
      }
      if (!this.tasks.has(previous.key)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'task_start_already_settled' })
        return
      }
      await this.send({ type: 'task_started', ...runtimeFields(this.runtime), runtime_sequence: frame.runtime_sequence, ...fence })
      return
    }
    if (this.activeTaskIDs.has(fence.task_id)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'duplicate_task' })
      return
    }
    if (this.tasks.size >= this.runtime.max_concurrent_tasks) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'task_capacity_exceeded' })
      return
    }

    const task = {
      fence, key, runtimeSequence: frame.runtime_sequence, outputBuffer: Buffer.alloc(0),
      outputFrames: Promise.resolve(), ready: deferred(), started: deferred(), spawned: deferred(),
      closed: deferred(), finished: deferred(), accepted: false, terminal: false, terminating: false,
      terminated: false, startFrame: frame, admitted: false, observationSequences: new Map(), pendingToolCalls: new Map(), pendingResponses: new Map(),
      pendingGateRequests: new Map(), pendingGateResolutions: new Map(),
      acknowledgedGateResolutions: new Map(), checkpointReceipts: new Map(),
    }
    this.tasks.set(key, task)
    this.activeTaskIDs.add(fence.task_id)
    try {
      task.child = spawn(process.execPath, [fileURLToPath(new URL('../bin.mjs', import.meta.url))], {
        cwd: this.workspaceCwd,
        env: taskEnvironment(),
        detached: process.platform !== 'win32',
        stdio: ['pipe', 'pipe', 'ignore'],
      })
      task.child.once('spawn', () => task.spawned.resolve())
      task.child.once('error', error => task.spawned.reject(error))
      task.child.stdout.on('data', chunk => this.receiveTaskOutput(task, chunk))
      task.child.once('close', (code, signal) => {
        task.exit = { code, signal }
        if (!task.readyReceived && !task.accepted) task.startFailed = true
        task.closed.resolve(task.exit)
        task.ready.reject(new Error('task process closed before ready'))
        void this.finishClosedTask(task)
      })
      task.child.stdin.on('error', () => {})
      await timeout(task.spawned.promise, TASK_START_TIMEOUT_MS)
      this.lastRuntimeSequence = frame.runtime_sequence
      task.startDigest = digest
      await this.send({ type: 'task_process_ready', ...runtimeFields(this.runtime), runtime_sequence: frame.runtime_sequence,
        ...fence, container_pid: task.child.pid })
    } catch {
      task.startFailed = !task.accepted
      task.startDispatchFailed = task.accepted
      if (task.startDispatchFailed) {
        task.terminating = true
        task.terminateReason = 'task_start_dispatch_failed'
      }
      task.started.resolve()
      await this.stopTaskProcess(task).catch(() => {})
      await timeout(task.finished.promise, TASK_STOP_TIMEOUT_MS).catch(() => {})
    }
  }

  async startCoordinator(frame) {
    if (this.stopping) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'runtime_stopping' })
      return
    }
    const fence = coordinatorFence(frame)
    if (!validCoordinatorFence(fence) || !validAccountCoordinatorStart(frame, this.runtime)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: frame.owner_id !== this.runtime.owner_id ? 'owner_mismatch' : 'invalid_coordinator_start' })
      return
    }
    const key = fence.session_id
    const messageKey = coordinatorMessageKey(fence)
    const digest = startDigest(frame)
    const contentDigest = coordinatorStartContentDigest(frame)
    if (frame.runtime_sequence <= this.lastCoordinatorSequence) {
      if (frame.runtime_sequence < this.lastCoordinatorSequence) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'stale_runtime_sequence' })
        return
      }
      const previous = this.lastAcceptedCoordinatorStart
      if (!previous || previous.digest !== digest) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'runtime_sequence_conflict' })
        return
      }
      if (!this.coordinators.has(key)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_start_already_settled' })
        return
      }
      await this.send({ type: 'coordinator_started', ...runtimeFields(this.runtime), runtime_sequence: frame.runtime_sequence, ...fence })
      return
    }
    const active = this.coordinators.get(key)
    if (active) {
      if (active.messageKey === messageKey && active.contentDigest === contentDigest) {
        this.lastCoordinatorSequence = frame.runtime_sequence
        active.runtimeSequence = frame.runtime_sequence
        this.lastAcceptedCoordinatorStart = { digest, key, messageKey, runtimeSequence: frame.runtime_sequence }
        await this.send({ type: 'coordinator_started', ...runtimeFields(this.runtime), runtime_sequence: frame.runtime_sequence, ...fence })
      } else {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_session_busy' })
      }
      return
    }
    const previousMessage = this.coordinatorMessages.get(messageKey)
    if (previousMessage) {
      if (previousMessage.contentDigest !== contentDigest) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_message_conflict' })
        return
      }
      if (previousMessage.state === 'starting' || previousMessage.state === 'active') {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_session_busy' })
        return
      }
    }
    if (this.coordinators.size >= MAX_CONCURRENT_COORDINATORS) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_capacity_exceeded' })
      return
    }

    const coordinator = {
      fence, key, messageKey, contentDigest, runtimeSequence: frame.runtime_sequence,
      outputBuffer: Buffer.alloc(0), outputFrames: Promise.resolve(), ready: deferred(), started: deferred(),
      spawned: deferred(), closed: deferred(), finished: deferred(), accepted: false, terminal: false,
      terminating: false, terminated: false, startFrame: frame, admitted: false, pendingResponses: new Map(),
    }
    this.coordinators.set(key, coordinator)
    this.rememberCoordinatorMessage(messageKey, { contentDigest, state: 'starting' })
    try {
      coordinator.child = spawn(process.execPath, [fileURLToPath(new URL('../bin.mjs', import.meta.url))], {
        cwd: this.workspaceCwd,
        env: taskEnvironment(),
        detached: process.platform !== 'win32',
        stdio: ['pipe', 'pipe', 'ignore'],
      })
      coordinator.child.once('spawn', () => coordinator.spawned.resolve())
      coordinator.child.once('error', error => coordinator.spawned.reject(error))
      coordinator.child.stdout.on('data', chunk => this.receiveCoordinatorOutput(coordinator, chunk))
      coordinator.child.once('close', (code, signal) => {
        coordinator.exit = { code, signal }
        if (!coordinator.readyReceived && !coordinator.accepted) coordinator.startFailed = true
        coordinator.closed.resolve(coordinator.exit)
        coordinator.ready.reject(new Error('coordinator process closed before ready'))
        void this.finishClosedCoordinator(coordinator)
      })
      coordinator.child.stdin.on('error', () => {})
      await timeout(coordinator.spawned.promise, TASK_START_TIMEOUT_MS)
      this.lastCoordinatorSequence = frame.runtime_sequence
      coordinator.startDigest = digest
      await this.send({ type: 'coordinator_process_ready', ...runtimeFields(this.runtime), runtime_sequence: frame.runtime_sequence,
        ...fence, container_pid: coordinator.child.pid })
    } catch {
      coordinator.startFailed = !coordinator.accepted
      coordinator.startDispatchFailed = coordinator.accepted
      if (coordinator.startDispatchFailed) {
        coordinator.terminating = true
        coordinator.terminateReason = 'coordinator_start_dispatch_failed'
      }
      coordinator.started.resolve()
      await this.stopCoordinatorProcess(coordinator).catch(() => {})
      await timeout(coordinator.finished.promise, TASK_STOP_TIMEOUT_MS).catch(() => {})
    }
  }

  async startMainConversation(frame) {
    if (this.stopping) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'runtime_stopping' })
      return
    }
    const fence = mainConversationFence(frame)
    if (!validMainConversationFence(fence) || !validAccountMainConversationStart(frame, this.runtime)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: frame.owner_id !== this.runtime.owner_id ? 'owner_mismatch' : 'invalid_main_conversation_start' })
      return
    }
    const key = fence.session_id
    const messageKey = mainConversationMessageKey(fence, frame.message_id)
    const digest = startDigest(frame)
    const contentDigest = mainConversationStartContentDigest(frame)
    if (frame.runtime_sequence <= this.lastMainConversationSequence) {
      if (frame.runtime_sequence < this.lastMainConversationSequence) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'stale_runtime_sequence' })
        return
      }
      const previous = this.lastAcceptedMainConversationStart
      if (!previous || previous.digest !== digest) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'runtime_sequence_conflict' })
        return
      }
      if (!this.mainConversations.has(key)) {
        const settled = this.mainConversationMessages.get(messageKey)?.terminal
        if (settled && settled.message_id === frame.message_id && settled.authorization_version === frame.authorization_version) {
          await this.send({ ...settled, ...runtimeFields(this.runtime), runtime_sequence: frame.runtime_sequence, ...fence })
        } else {
          await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, message_id: frame.message_id,
            authorization_version: frame.authorization_version, code: 'main_conversation_start_already_settled' })
        }
        return
      }
      await this.send({ type: 'main_conversation_started', ...runtimeFields(this.runtime),
        runtime_sequence: frame.runtime_sequence, ...fence, message_id: frame.message_id,
        authorization_version: frame.authorization_version })
      return
    }
    const active = this.mainConversations.get(key)
    if (active) {
      if (active.messageKey === messageKey && active.contentDigest === contentDigest) {
        this.lastMainConversationSequence = frame.runtime_sequence
        active.runtimeSequence = frame.runtime_sequence
        this.lastAcceptedMainConversationStart = { digest, key, messageKey, runtimeSequence: frame.runtime_sequence }
        await this.send({ type: 'main_conversation_started', ...runtimeFields(this.runtime),
          runtime_sequence: frame.runtime_sequence, ...active.fence, message_id: active.startFrame.message_id,
          authorization_version: active.startFrame.authorization_version })
      } else {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence,
          message_id: frame.message_id, authorization_version: frame.authorization_version, code: 'main_conversation_session_busy' })
      }
      return
    }
    const previousMessage = this.mainConversationMessages.get(messageKey)
    if (previousMessage) {
      if (previousMessage.contentDigest !== contentDigest) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence,
          message_id: frame.message_id, authorization_version: frame.authorization_version, code: 'main_conversation_message_conflict' })
        return
      }
      if (previousMessage.state === 'starting' || previousMessage.state === 'active') {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence,
          message_id: frame.message_id, authorization_version: frame.authorization_version, code: 'main_conversation_session_busy' })
        return
      }
    }
    if (this.mainConversations.size >= MAX_CONCURRENT_MAIN_CONVERSATIONS) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence,
        message_id: frame.message_id, authorization_version: frame.authorization_version, code: 'main_conversation_capacity_exceeded' })
      return
    }

    const mainConversation = {
      fence, key, messageKey, contentDigest, runtimeSequence: frame.runtime_sequence,
      messageID: frame.message_id, authorizationVersion: frame.authorization_version,
      outputBuffer: Buffer.alloc(0), outputFrames: Promise.resolve(), ready: deferred(), started: deferred(),
      spawned: deferred(), closed: deferred(), finished: deferred(), accepted: false, terminal: false,
      terminating: false, terminated: false, startFrame: frame, admitted: false, pendingResponses: new Map(),
    }
    this.mainConversations.set(key, mainConversation)
    this.rememberMainConversationMessage(messageKey, { contentDigest, state: 'starting' })
    try {
      mainConversation.child = spawn(process.execPath, [fileURLToPath(new URL('../bin.mjs', import.meta.url))], {
        cwd: this.workspaceCwd,
        env: taskEnvironment(),
        detached: process.platform !== 'win32',
        stdio: ['pipe', 'pipe', 'ignore'],
      })
      mainConversation.child.once('spawn', () => mainConversation.spawned.resolve())
      mainConversation.child.once('error', error => mainConversation.spawned.reject(error))
      mainConversation.child.stdout.on('data', chunk => this.receiveMainConversationOutput(mainConversation, chunk))
      mainConversation.child.once('close', (code, signal) => {
        mainConversation.exit = { code, signal }
        if (!mainConversation.readyReceived && !mainConversation.accepted) mainConversation.startFailed = true
        mainConversation.closed.resolve(mainConversation.exit)
        mainConversation.ready.reject(new Error('main conversation process closed before ready'))
        void this.finishClosedMainConversation(mainConversation)
      })
      mainConversation.child.stdin.on('error', () => {})
      await timeout(mainConversation.spawned.promise, TASK_START_TIMEOUT_MS)
      this.lastMainConversationSequence = frame.runtime_sequence
      mainConversation.startDigest = digest
      await this.send({ type: 'main_conversation_process_ready', ...runtimeFields(this.runtime),
        runtime_sequence: frame.runtime_sequence, ...fence, message_id: frame.message_id,
        authorization_version: frame.authorization_version, container_pid: mainConversation.child.pid })
    } catch {
      mainConversation.startFailed = !mainConversation.accepted
      mainConversation.startDispatchFailed = mainConversation.accepted
      if (mainConversation.startDispatchFailed) {
        mainConversation.terminating = true
        mainConversation.terminateReason = 'main_conversation_start_dispatch_failed'
      }
      mainConversation.started.resolve()
      await this.stopMainConversationProcess(mainConversation).catch(() => {})
      await timeout(mainConversation.finished.promise, TASK_STOP_TIMEOUT_MS).catch(() => {})
    }
  }

  async startTaskValidationReview(frame) {
    if (this.stopping) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'runtime_stopping' })
      return
    }
    const fence = taskValidationReviewFence(frame)
    if (!validTaskValidationReviewFence(fence) || !validAccountTaskValidationReviewStart(frame, this.runtime)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: frame.owner_id !== this.runtime.owner_id ? 'owner_mismatch' : 'invalid_task_validation_review_start' })
      return
    }
    const key = fence.session_id
    const digest = startDigest(frame)
    if (frame.runtime_sequence <= this.lastTaskValidationReviewSequence) {
      if (frame.runtime_sequence < this.lastTaskValidationReviewSequence) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'stale_runtime_sequence' })
        return
      }
      const previous = this.lastAcceptedTaskValidationReviewStart
      if (!previous || previous.digest !== digest) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'runtime_sequence_conflict' })
        return
      }
      if (!this.taskValidationReviews.has(key)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_validation_review_start_already_settled' })
        return
      }
      await this.send({ type: 'task_validation_review_started', ...runtimeFields(this.runtime), runtime_sequence: frame.runtime_sequence, ...fence })
      return
    }
    if (this.taskValidationReviews.has(key)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_validation_review_session_busy' })
      return
    }
    if (this.taskValidationReviews.size >= MAX_CONCURRENT_TASK_VALIDATION_REVIEWS) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_validation_review_capacity_exceeded' })
      return
    }
    const review = {
      fence, key, runtimeSequence: frame.runtime_sequence, outputBuffer: Buffer.alloc(0), outputFrames: Promise.resolve(),
      ready: deferred(), started: deferred(), spawned: deferred(), closed: deferred(), finished: deferred(),
      accepted: false, terminal: false, terminating: false, terminated: false, startFrame: frame, admitted: false,
    }
    this.taskValidationReviews.set(key, review)
    try {
      review.child = spawn(process.execPath, [fileURLToPath(new URL('../bin.mjs', import.meta.url))], {
        cwd: this.workspaceCwd,
        env: taskEnvironment(),
        detached: process.platform !== 'win32',
        stdio: ['pipe', 'pipe', 'ignore'],
      })
      review.child.once('spawn', () => review.spawned.resolve())
      review.child.once('error', error => review.spawned.reject(error))
      review.child.stdout.on('data', chunk => this.receiveTaskValidationReviewOutput(review, chunk))
      review.child.once('close', (code, signal) => {
        review.exit = { code, signal }
        if (!review.readyReceived && !review.accepted) review.startFailed = true
        review.closed.resolve(review.exit)
        review.ready.reject(new Error('Task validation review process closed before ready'))
        void this.finishClosedTaskValidationReview(review)
      })
      review.child.stdin.on('error', () => {})
      await timeout(review.spawned.promise, TASK_START_TIMEOUT_MS)
      this.lastTaskValidationReviewSequence = frame.runtime_sequence
      review.startDigest = digest
      await this.send({ type: 'task_validation_review_process_ready', ...runtimeFields(this.runtime), runtime_sequence: frame.runtime_sequence,
        ...fence, container_pid: review.child.pid })
    } catch {
      review.startFailed = !review.accepted
      review.startDispatchFailed = review.accepted
      if (review.startDispatchFailed) {
        review.terminating = true
        review.terminateReason = 'task_validation_review_start_dispatch_failed'
      }
      review.started.resolve()
      await this.stopTaskValidationReviewProcess(review).catch(() => {})
      await timeout(review.finished.promise, TASK_STOP_TIMEOUT_MS).catch(() => {})
    }
  }

  async admitTaskValidationReviewProcess(frame) {
    const fence = taskValidationReviewFence(frame)
    if (!exactKeys(frame, TASK_VALIDATION_REVIEW_PROCESS_ADMIT_KEYS) || !validTaskValidationReviewFence(fence) ||
        frame.server_instance_id !== this.runtime.server_instance_id || frame.owner_id !== this.runtime.owner_id ||
        frame.runtime_id !== this.runtime.runtime_id || frame.runtime_generation !== this.runtime.runtime_generation) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'invalid_task_validation_review_process_admission' })
      return
    }
    const review = this.taskValidationReviews.get(fence.session_id)
    if (!review || TASK_VALIDATION_REVIEW_FENCE_FIELDS.some(key => review.fence[key] !== fence[key]) ||
        review.runtimeSequence !== frame.runtime_sequence || review.admitted || review.accepted) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_validation_review_process_admission_mismatch' })
      return
    }
    review.admitted = true
    void this.finishTaskValidationReviewStart(review).catch(() => this.terminateTaskValidationReview(review, 'task_validation_review_start_dispatch_failed'))
  }

  async finishTaskValidationReviewStart(review) {
    try {
      await review.spawned.promise
      const { server_instance_id: _serverInstanceID, runtime_id: _runtimeID, runtime_generation: _runtimeGeneration,
        runtime_sequence: _runtimeSequence, ...startFrame } = review.startFrame
      await this.writeTaskValidationReviewInput(review, { ...startFrame, type: 'start' })
      await timeout(review.ready.promise, TASK_START_TIMEOUT_MS)
      if (review.exit) throw new Error('Task validation review process exited before readiness')
      if (!this.lastAcceptedTaskValidationReviewStart || review.runtimeSequence >= this.lastAcceptedTaskValidationReviewStart.runtimeSequence) {
        this.lastAcceptedTaskValidationReviewStart = { digest: review.startDigest, key: review.key, runtimeSequence: review.runtimeSequence }
      }
      review.accepted = true
      await this.send({ type: 'task_validation_review_started', ...runtimeFields(this.runtime), runtime_sequence: review.runtimeSequence, ...review.fence })
      review.started.resolve()
    } catch {
      review.startFailed = !review.accepted
      review.startDispatchFailed = review.accepted
      if (review.startDispatchFailed) {
        review.terminating = true
        review.terminateReason = 'task_validation_review_start_dispatch_failed'
      }
      review.started.resolve()
      await this.stopTaskValidationReviewProcess(review).catch(() => {})
      await timeout(review.finished.promise, TASK_STOP_TIMEOUT_MS).catch(() => {})
    }
  }

  rememberCoordinatorMessage(key, value) {
    this.coordinatorMessages.set(key, value)
    while (this.coordinatorMessages.size > MAX_COORDINATOR_MESSAGE_HISTORY) {
      let removed = false
      for (const [candidate, message] of this.coordinatorMessages) {
        if (message.state === 'starting' || message.state === 'active') continue
        this.coordinatorMessages.delete(candidate)
        removed = true
        break
      }
      if (!removed) break
    }
  }

  async admitCoordinatorProcess(frame) {
    const fence = coordinatorFence(frame)
    if (!exactKeys(frame, COORDINATOR_PROCESS_ADMIT_KEYS) || !validCoordinatorFence(fence) ||
        frame.server_instance_id !== this.runtime.server_instance_id || frame.owner_id !== this.runtime.owner_id ||
        frame.runtime_id !== this.runtime.runtime_id || frame.runtime_generation !== this.runtime.runtime_generation) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'invalid_coordinator_process_admission' })
      return
    }
    const coordinator = this.coordinators.get(fence.session_id)
    if (!coordinator || COORDINATOR_FENCE_FIELDS.some(key => coordinator.fence[key] !== fence[key]) ||
        coordinator.runtimeSequence !== frame.runtime_sequence || coordinator.admitted || coordinator.accepted) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_process_admission_mismatch' })
      return
    }
    coordinator.admitted = true
    void this.finishCoordinatorStart(coordinator).catch(() => this.terminateCoordinator(coordinator, 'coordinator_start_dispatch_failed'))
  }

  async finishCoordinatorStart(coordinator) {
    try {
      await coordinator.spawned.promise
      const { server_instance_id, runtime_id, runtime_generation, runtime_sequence, ...startFrame } = coordinator.startFrame
      await this.writeCoordinatorInput(coordinator, { ...startFrame, type: 'start' })
      await timeout(coordinator.ready.promise, TASK_START_TIMEOUT_MS)
      if (coordinator.exit) throw new Error('coordinator process exited before readiness')
      if (!this.lastAcceptedCoordinatorStart || coordinator.runtimeSequence >= this.lastAcceptedCoordinatorStart.runtimeSequence) {
        this.lastAcceptedCoordinatorStart = { digest: coordinator.startDigest, key: coordinator.key,
          messageKey: coordinator.messageKey, runtimeSequence: coordinator.runtimeSequence }
      }
      coordinator.accepted = true
      this.coordinatorMessages.get(coordinator.messageKey).state = 'active'
      await this.send({ type: 'coordinator_started', ...runtimeFields(this.runtime), runtime_sequence: coordinator.runtimeSequence, ...coordinator.fence })
      coordinator.started.resolve()
    } catch {
      coordinator.startFailed = !coordinator.accepted
      coordinator.startDispatchFailed = coordinator.accepted
      if (coordinator.startDispatchFailed) {
        coordinator.terminating = true
        coordinator.terminateReason = 'coordinator_start_dispatch_failed'
      }
      coordinator.started.resolve()
      await this.stopCoordinatorProcess(coordinator).catch(() => {})
      await timeout(coordinator.finished.promise, TASK_STOP_TIMEOUT_MS).catch(() => {})
    }
  }

  rememberMainConversationMessage(key, value) {
    this.mainConversationMessages.set(key, value)
    while (this.mainConversationMessages.size > MAX_MAIN_CONVERSATION_MESSAGE_HISTORY) {
      let removed = false
      for (const [candidate, message] of this.mainConversationMessages) {
        if (message.state === 'starting' || message.state === 'active') continue
        this.mainConversationMessages.delete(candidate)
        removed = true
        break
      }
      if (!removed) break
    }
  }

  async admitMainConversationProcess(frame) {
    const fence = mainConversationFence(frame)
    if (!exactKeys(frame, MAIN_CONVERSATION_PROCESS_ADMIT_KEYS) || !validMainConversationFence(fence) ||
        frame.server_instance_id !== this.runtime.server_instance_id || frame.owner_id !== this.runtime.owner_id ||
        frame.runtime_id !== this.runtime.runtime_id || frame.runtime_generation !== this.runtime.runtime_generation) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'invalid_main_conversation_process_admission' })
      return
    }
    const mainConversation = this.mainConversations.get(fence.session_id)
    if (!mainConversation || MAIN_CONVERSATION_FENCE_FIELDS.some(key => mainConversation.fence[key] !== fence[key]) ||
        mainConversation.runtimeSequence !== frame.runtime_sequence || mainConversation.admitted || mainConversation.accepted) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'main_conversation_process_admission_mismatch' })
      return
    }
    mainConversation.admitted = true
    void this.finishMainConversationStart(mainConversation)
      .catch(() => this.terminateMainConversation(mainConversation, 'main_conversation_start_dispatch_failed'))
  }

  async finishMainConversationStart(mainConversation) {
    try {
      await mainConversation.spawned.promise
      const { server_instance_id: _serverInstanceID, runtime_id: _runtimeID,
        runtime_generation: _runtimeGeneration, runtime_sequence: _runtimeSequence, ...startFrame } = mainConversation.startFrame
      await this.writeMainConversationInput(mainConversation, { ...startFrame, type: 'start' })
      await timeout(mainConversation.ready.promise, TASK_START_TIMEOUT_MS)
      if (mainConversation.exit) throw new Error('main conversation process exited before readiness')
      if (!this.lastAcceptedMainConversationStart || mainConversation.runtimeSequence >= this.lastAcceptedMainConversationStart.runtimeSequence) {
        this.lastAcceptedMainConversationStart = { digest: mainConversation.startDigest, key: mainConversation.key,
          messageKey: mainConversation.messageKey, runtimeSequence: mainConversation.runtimeSequence }
      }
      mainConversation.accepted = true
      this.mainConversationMessages.get(mainConversation.messageKey).state = 'active'
      await this.send({ type: 'main_conversation_started', ...runtimeFields(this.runtime),
        runtime_sequence: mainConversation.runtimeSequence, ...mainConversation.fence,
        message_id: mainConversation.messageID, authorization_version: mainConversation.authorizationVersion })
      mainConversation.started.resolve()
    } catch {
      mainConversation.startFailed = !mainConversation.accepted
      mainConversation.startDispatchFailed = mainConversation.accepted
      if (mainConversation.startDispatchFailed) {
        mainConversation.terminating = true
        mainConversation.terminateReason = 'main_conversation_start_dispatch_failed'
      }
      mainConversation.started.resolve()
      await this.stopMainConversationProcess(mainConversation).catch(() => {})
      await timeout(mainConversation.finished.promise, TASK_STOP_TIMEOUT_MS).catch(() => {})
    }
  }

  async admitTaskProcess(frame) {
    const fence = taskFence(frame)
    if (!exactKeys(frame, TASK_PROCESS_ADMIT_KEYS) || !validTaskFence(fence) ||
        frame.server_instance_id !== this.runtime.server_instance_id || frame.owner_id !== this.runtime.owner_id ||
        frame.runtime_id !== this.runtime.runtime_id || frame.runtime_generation !== this.runtime.runtime_generation) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'invalid_task_process_admission' })
      return
    }
    const task = this.tasks.get(taskKey(fence))
    if (!task || task.runtimeSequence !== frame.runtime_sequence || task.admitted || task.accepted) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_process_admission_mismatch' })
      return
    }
    task.admitted = true
    void this.finishTaskStart(task).catch(() => this.terminateTask(task, 'task_start_dispatch_failed'))
  }

  async finishTaskStart(task) {
    try {
      await task.spawned.promise
      const { server_instance_id, runtime_id, runtime_generation, runtime_sequence, ...startFrame } = task.startFrame
      await this.writeTaskInput(task, { ...startFrame, type: 'start' })
      await timeout(task.ready.promise, TASK_START_TIMEOUT_MS)
      if (task.exit) throw new Error('task process exited before readiness')
      if (!this.lastAcceptedStart || task.runtimeSequence >= this.lastAcceptedStart.runtimeSequence) {
        this.lastAcceptedStart = { kind: 'task', digest: task.startDigest, key: task.key, runtimeSequence: task.runtimeSequence }
      }
      task.accepted = true
      await this.send({ type: 'task_started', ...runtimeFields(this.runtime), runtime_sequence: task.runtimeSequence, ...task.fence })
      task.started.resolve()
    } catch {
      task.startFailed = !task.accepted
      task.startDispatchFailed = task.accepted
      if (task.startDispatchFailed) {
        task.terminating = true
        task.terminateReason = 'task_start_dispatch_failed'
      }
      task.started.resolve()
      await this.stopTaskProcess(task).catch(() => {})
      await timeout(task.finished.promise, TASK_STOP_TIMEOUT_MS).catch(() => {})
    }
  }

  async routeTaskFrame(frame) {
    const fence = taskFence(frame)
    if (!validTaskFence(fence)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'task_fence_required' })
      return
    }
    if (frame.owner_id !== this.runtime.owner_id) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'owner_mismatch' })
      return
    }
    const accountScope = ['server_instance_id', 'runtime_id', 'runtime_generation']
    if (accountScope.some(key => Object.hasOwn(frame, key)) &&
        (frame.server_instance_id !== this.runtime.server_instance_id || frame.runtime_id !== this.runtime.runtime_id ||
          frame.runtime_generation !== this.runtime.runtime_generation)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'runtime_fence_mismatch' })
      return
    }
    if (Object.hasOwn(frame, 'runtime_sequence') &&
        (!Number.isSafeInteger(frame.runtime_sequence) || frame.runtime_sequence < 1)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'invalid_task_runtime_sequence' })
      return
    }
    const correlationID = taskResponseCorrelation(frame)
    const responseSessionID = frame.type === 'child_session' ? frame.parent_session_id : frame.session_id
    const responseKey = typeof correlationID === 'string' && Number.isSafeInteger(frame.runtime_sequence) && typeof responseSessionID === 'string'
      ? taskResponseKey(frame.type, correlationID, frame.runtime_sequence, responseSessionID) : undefined
    if (responseKey && this.lateTaskResponses.has(responseKey)) {
      const late = this.lateTaskResponses.get(responseKey)
      if (!matchesLateTaskResponse(frame, late, this.runtime)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'late_task_response_mismatch' })
        return
      }
      this.lateTaskResponses.delete(responseKey)
      return
    }
    if (frame.type === 'tool_result' && this.lateToolResults.has(frame.id)) {
      const late = this.lateToolResults.get(frame.id)
      if (!matchesLateToolResult(frame, late)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'late_tool_result_mismatch' })
        return
      }
      this.lateToolResults.delete(frame.id)
      return
    }
    const task = [...this.tasks.values()].find(item => item.fence.task_id === fence.task_id)
    if (task && (task.fence.owner_id !== fence.owner_id || task.fence.agent_id !== fence.agent_id ||
        task.fence.generation !== fence.generation || task.fence.authorization_version !== fence.authorization_version)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_fence_mismatch' })
      return
    }
    if (!task) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'unknown_task' })
      return
    }
    if (Object.hasOwn(frame, 'runtime_sequence') && frame.runtime_sequence !== task.runtimeSequence) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_runtime_sequence_mismatch' })
      return
    }
    if (frame.type === 'tool_result' && task.exit) {
      const pending = task.pendingToolCalls?.get(frame.id)
      if (pending && matchesLateToolResult(frame, {
        id: frame.id, callID: pending.callID, sessionID: pending.sessionID, fence: task.fence,
        runtimeSequence: task.runtimeSequence,
      })) {
        task.pendingToolCalls.delete(frame.id)
        return
      }
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'late_tool_result_mismatch' })
      return
    }
    if (frame.type === 'tool_gate_resolution') {
      const forwarded = { ...frame }
      for (const key of [...accountScope, 'runtime_sequence']) delete forwarded[key]
      const pendingGate = task.pendingGateRequests?.get(frame.request_id)
      const pendingResolution = task.pendingGateResolutions?.get(frame.request_id)
      const acknowledged = task.acknowledgedGateResolutions?.get(frame.request_id)
      const signature = gateResolutionSignature(forwarded)
      if (task.terminal || task.exit || !Number.isSafeInteger(task.startFrame?.task_revision) ||
          !['server_instance_id', 'runtime_id', 'runtime_generation', 'runtime_sequence'].every(key => Object.hasOwn(frame, key)) ||
          !validToolGateResolutionFrame(forwarded, taskIdentityWithoutSession(task.fence), task.startFrame.task_revision) ||
          pendingGate && (pendingGate.sessionID !== frame.session_id ||
            pendingGate.metadataSignature !== gateMetadataSignature(frame)) ||
          pendingResolution && (pendingResolution.signature !== signature || pendingResolution.stateVersion !== frame.state_version) ||
          acknowledged && (acknowledged.signature !== signature || acknowledged.stateVersion !== frame.state_version)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'invalid_tool_gate_resolution' })
        return
      }
      task.pendingGateResolutions ??= new Map()
      task.pendingGateResolutions.set(frame.request_id, {
        requestID: frame.request_id, stateVersion: frame.state_version, signature,
        identity: { ...task.fence, session_id: frame.session_id },
      })
      await this.writeTaskInput(task, forwarded)
      return
    }
    if (task.exit && responseKey) {
      const pending = task.pendingResponses?.get(responseKey)
      if (pending && matchesLateTaskResponse(frame, pending, this.runtime)) {
        task.pendingResponses.delete(responseKey)
        return
      }
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'late_task_response_mismatch' })
      return
    }
    if (frame.type === 'message_delivery' && fence.session_id !== task.fence.session_id) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_fence_mismatch' })
      return
    }
    const pendingResponse = responseKey ? task.pendingResponses?.get(responseKey) : undefined
    const matchesPendingResponse = pendingResponse && matchesLateTaskResponse(frame, pendingResponse, this.runtime)
    if (frame.type === 'tool_wait_registered') {
      const pending = task.pendingToolCalls?.get(frame.id)
      const forwarded = { ...frame }
      for (const key of [...accountScope, 'runtime_sequence']) delete forwarded[key]
      const keys = ['type', ...TASK_FENCE_FIELDS, 'id', 'call_id', 'attempt_id', 'wait_seq']
      if (task.exit || task.terminal || !['server_instance_id', 'runtime_id', 'runtime_generation', 'runtime_sequence'].every(key => Object.hasOwn(frame, key)) ||
          !pending || pending.name !== 'morde_task_wait' ||
          pending.callID !== frame.call_id || pending.sessionID !== frame.session_id || frame.session_id === task.fence.session_id ||
          !exactKeys(forwarded, keys) || !/^pa_[a-f0-9]{32}$/.test(frame.attempt_id ?? '') ||
          !Number.isSafeInteger(frame.wait_seq) || frame.wait_seq < 1 ||
          pending.waitRegistration && (pending.waitRegistration.attemptID !== frame.attempt_id || pending.waitRegistration.waitSeq !== frame.wait_seq)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'invalid_child_wait_registration' })
        return
      }
      pending.waitRegistration = { attemptID: frame.attempt_id, waitSeq: frame.wait_seq }
      await this.writeTaskInput(task, forwarded)
      return
    }
    let deferredGate
    if (frame.type === 'tool_result' && frame.status === 'deferred') {
      const pending = task.pendingToolCalls?.get(frame.id)
      const forwarded = { ...frame }
      for (const key of [...accountScope, 'runtime_sequence']) delete forwarded[key]
      if (!pending || pending.callID !== frame.call_id || pending.sessionID !== frame.session_id ||
          !Number.isSafeInteger(task.startFrame?.task_revision) ||
          !validDeferredToolResultFrame(forwarded, { ...task.fence, session_id: pending.sessionID },
            task.startFrame.task_revision, pending.callID, pending.name)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'invalid_deferred_tool_result' })
        return
      }
      const metadataSignature = gateMetadataSignature(frame)
      const previous = task.pendingGateRequests?.get(frame.request_id)
      if (previous && (previous.sessionID !== frame.session_id || previous.metadataSignature !== metadataSignature)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'deferred_gate_identity_conflict' })
        return
      }
      deferredGate = { metadataSignature, sessionID: frame.session_id }
    }
    for (const key of [...accountScope, 'runtime_sequence']) delete frame[key]
    if (frame.type === 'message_delivery' && !validMessageDelivery(frame, fence)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'invalid_message_delivery' })
      return
    }
    if (frame.type === 'cancel' && !exactKeys(frame, ['type', ...TASK_FENCE_FIELDS])) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'invalid_cancel' })
      return
    }
    if (frame.type === 'cancel' && task.fence.session_id !== fence.session_id) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_fence_mismatch' })
      return
    }
    await this.writeTaskInput(task, frame)
    if (matchesPendingResponse && task.pendingResponses?.get(responseKey) === pendingResponse) task.pendingResponses.delete(responseKey)
    if (matchesPendingResponse && frame.type === 'checkpoint_ack') {
      rememberCheckpointReceipt(task, frame.session_id, pendingResponse.through, pendingResponse.digest)
    }
    if (matchesPendingResponse && frame.type === 'checkpoint_page') {
      rememberCheckpointReceipt(task, frame.session_id, frame.through_seq, frame.sha256)
    }
    if (frame.type === 'tool_result') {
      const pending = task.pendingToolCalls?.get(frame.id)
      if (pending && pending.callID === frame.call_id && pending.sessionID === frame.session_id) task.pendingToolCalls.delete(frame.id)
      if (deferredGate) {
        task.pendingGateRequests ??= new Map()
        task.pendingGateRequests.set(frame.request_id, deferredGate)
      }
    }
  }

  async routeCoordinatorFrame(frame) {
    const fence = coordinatorFence(frame)
    const accountScope = ['server_instance_id', 'runtime_id', 'runtime_generation']
    if (!validCoordinatorFence(fence)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'coordinator_fence_required' })
      return
    }
    if (frame.owner_id !== this.runtime.owner_id) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'owner_mismatch' })
      return
    }
    if (accountScope.some(key => Object.hasOwn(frame, key)) &&
        (frame.server_instance_id !== this.runtime.server_instance_id || frame.runtime_id !== this.runtime.runtime_id ||
          frame.runtime_generation !== this.runtime.runtime_generation)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'runtime_fence_mismatch' })
      return
    }
    if (!Number.isSafeInteger(frame.runtime_sequence) || frame.runtime_sequence < 1) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_runtime_sequence_required' })
      return
    }
    const accountKeysPresent = accountScope.filter(key => Object.hasOwn(frame, key))
    const cleanFrame = { ...frame }
    for (const key of [...accountScope, 'runtime_sequence']) delete cleanFrame[key]
    const expectedResponse = ['checkpoint_ack', 'checkpoint_page', 'model_chunk', 'model_end'].includes(frame.type)
    const validShape = accountKeysPresent.length === 0 || accountKeysPresent.length === accountScope.length
    const validFrame = frame.type === 'coordinator_cancel'
      ? exactKeys(cleanFrame, ['type', ...COORDINATOR_FENCE_FIELDS])
      : expectedResponse && validCoordinatorResponseFrame(cleanFrame, fence)
    if (!validShape || !validFrame) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'invalid_coordinator_frame' })
      return
    }
    const responseKey = ['checkpoint_ack', 'checkpoint_page'].includes(frame.type)
      ? coordinatorResponseKey(frame.type, frame.id, frame.runtime_sequence) : undefined
    if (responseKey && this.lateCoordinatorResponses.has(responseKey)) {
      const late = this.lateCoordinatorResponses.get(responseKey)
      if (!matchesLateCoordinatorResponse(frame, late, this.runtime)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'late_coordinator_response_mismatch' })
        return
      }
      this.lateCoordinatorResponses.delete(responseKey)
      return
    }
    const coordinator = this.coordinators.get(fence.session_id)
    if (!coordinator) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'unknown_coordinator' })
      return
    }
    if (COORDINATOR_FENCE_FIELDS.some(key => coordinator.fence[key] !== fence[key])) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_fence_mismatch' })
      return
    }
    if (frame.runtime_sequence !== coordinator.runtimeSequence) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_runtime_sequence_mismatch' })
      return
    }
    const pending = responseKey ? coordinator.pendingResponses.get(responseKey) : undefined
    if (coordinator.exit) {
      if (pending && matchesLateCoordinatorResponse(frame, pending, this.runtime)) {
        coordinator.pendingResponses.delete(responseKey)
        return
      }
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence,
        code: pending ? 'late_coordinator_response_mismatch' : 'coordinator_process_exited' })
      return
    }
    if (responseKey && (!pending || !matchesLateCoordinatorResponse(frame, pending, this.runtime))) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_response_mismatch' })
      return
    }
    if (frame.type === 'coordinator_cancel') {
      if (coordinator.terminating) return
      coordinator.terminating = true
      coordinator.terminateReason = 'cancelled'
      if (!coordinator.accepted) {
        void this.terminateCoordinator(coordinator, 'cancelled')
        return
      }
      await this.writeCoordinatorInput(coordinator, { type: 'cancel', ...coordinator.fence }).catch(() => {
        void this.terminateCoordinator(coordinator, 'cancel_failed')
      })
      coordinator.cancelTimer = setTimeout(() => void this.terminateCoordinator(coordinator, 'cancel_timeout'), TASK_STOP_TIMEOUT_MS)
      coordinator.cancelTimer.unref?.()
      return
    }
    if (!coordinator.accepted) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'coordinator_not_running' })
      return
    }
    try {
      await this.writeCoordinatorInput(coordinator, cleanFrame)
    } catch (error) {
      if (coordinator.exit && pending && matchesLateCoordinatorResponse(frame, pending, this.runtime)) {
        coordinator.pendingResponses.delete(responseKey)
        return
      }
      throw error
    }
    if (pending) coordinator.pendingResponses.delete(responseKey)
  }

  async routeMainConversationFrame(frame) {
    const fence = mainConversationFence(frame)
    const accountScope = ['server_instance_id', 'runtime_id', 'runtime_generation']
    if (!validMainConversationFence(fence)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'main_conversation_fence_required' })
      return
    }
    if (frame.owner_id !== this.runtime.owner_id) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'owner_mismatch' })
      return
    }
    if (!Number.isSafeInteger(frame.runtime_sequence) || frame.runtime_sequence < 1 ||
        accountScope.some(key => !Object.hasOwn(frame, key)) ||
        accountScope.some(key => frame[key] !== this.runtime[key])) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'main_conversation_runtime_fence_mismatch' })
      return
    }
    const cleanFrame = { ...frame }
    for (const key of [...accountScope, 'runtime_sequence']) delete cleanFrame[key]
    const mainConversation = this.mainConversations.get(fence.session_id)
    const validFrame = frame.type === 'main_conversation_cancel'
      ? exactKeys(cleanFrame, ['type', ...MAIN_CONVERSATION_FENCE_FIELDS, 'message_id', 'authorization_version']) &&
        frame.message_id === mainConversation?.messageID && frame.authorization_version === mainConversation?.authorizationVersion
      : ['checkpoint_ack', 'checkpoint_page', 'model_chunk', 'model_end', 'tool_result', 'tool_gate_resolution'].includes(frame.type) &&
        mainConversation && validMainConversationResponseFrame(cleanFrame, mainConversation)
    if (!validFrame) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'invalid_main_conversation_frame' })
      return
    }
    const responseKey = ['checkpoint_ack', 'checkpoint_page', 'tool_result'].includes(frame.type)
      ? mainConversationResponseKey(frame.type, frame.id, frame.runtime_sequence) : undefined
    if (responseKey && this.lateMainConversationResponses.has(responseKey)) {
      const late = this.lateMainConversationResponses.get(responseKey)
      if (!matchesLateMainConversationResponse(frame, late, this.runtime)) {
        await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'late_main_conversation_response_mismatch' })
        return
      }
      this.lateMainConversationResponses.delete(responseKey)
      return
    }
    if (!mainConversation) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'unknown_main_conversation' })
      return
    }
    if (MAIN_CONVERSATION_FENCE_FIELDS.some(key => mainConversation.fence[key] !== fence[key])) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'main_conversation_fence_mismatch' })
      return
    }
    if (frame.runtime_sequence !== mainConversation.runtimeSequence) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'main_conversation_runtime_sequence_mismatch' })
      return
    }
    const pending = responseKey ? mainConversation.pendingResponses.get(responseKey) : undefined
    if (mainConversation.exit) {
      if (pending && matchesLateMainConversationResponse(frame, pending, this.runtime)) {
        mainConversation.pendingResponses.delete(responseKey)
        return
      }
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence,
        code: pending ? 'late_main_conversation_response_mismatch' : 'main_conversation_process_exited' })
      return
    }
    if (responseKey && (!pending || !matchesLateMainConversationResponse(frame, pending, this.runtime))) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'main_conversation_response_mismatch' })
      return
    }
    if (frame.type === 'main_conversation_cancel') {
      if (mainConversation.terminating) return
      mainConversation.terminating = true
      mainConversation.terminateReason = 'cancelled'
      if (!mainConversation.accepted) {
        void this.terminateMainConversation(mainConversation, 'cancelled')
        return
      }
      await this.writeMainConversationInput(mainConversation, {
        type: 'cancel', ...mainConversation.fence, message_id: mainConversation.messageID,
        authorization_version: mainConversation.authorizationVersion,
      }).catch(() => this.terminateMainConversation(mainConversation, 'cancel_failed'))
      mainConversation.cancelTimer = setTimeout(() => void this.terminateMainConversation(mainConversation, 'cancel_timeout'), TASK_STOP_TIMEOUT_MS)
      mainConversation.cancelTimer.unref?.()
      return
    }
    if (!mainConversation.accepted) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'main_conversation_not_running' })
      return
    }
    try {
      await this.writeMainConversationInput(mainConversation, cleanFrame)
    } catch {
      if (mainConversation.exit && pending && matchesLateMainConversationResponse(frame, pending, this.runtime)) {
        mainConversation.pendingResponses.delete(responseKey)
        return
      }
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'main_conversation_response_dispatch_failed' })
      return
    }
    if (pending) mainConversation.pendingResponses.delete(responseKey)
  }

  async writeMainConversationInput(mainConversation, frame) {
    if (!mainConversation.child?.stdin || mainConversation.child.stdin.destroyed || mainConversation.exit) {
      throw new Error('main conversation process input is unavailable')
    }
    await new Promise((resolve, reject) => {
      mainConversation.child.stdin.write(frameBytes(frame), error => error ? reject(error) : resolve())
    })
  }

  async routeTaskValidationReviewFrame(frame) {
    const fence = taskValidationReviewFence(frame)
    const accountScope = ['server_instance_id', 'runtime_id', 'runtime_generation', 'runtime_sequence']
    if (!validTaskValidationReviewFence(fence)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'task_validation_review_fence_required' })
      return
    }
    if (frame.owner_id !== this.runtime.owner_id) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'owner_mismatch' })
      return
    }
    if (accountScope.some(key => Object.hasOwn(frame, key)) &&
        (frame.server_instance_id !== this.runtime.server_instance_id || frame.runtime_id !== this.runtime.runtime_id ||
          frame.runtime_generation !== this.runtime.runtime_generation)) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'runtime_fence_mismatch' })
      return
    }
    const accountKeysPresent = accountScope.filter(key => Object.hasOwn(frame, key))
    const cleanFrame = { ...frame }
    for (const key of accountScope) delete cleanFrame[key]
    const validShape = accountKeysPresent.length === 0 || accountKeysPresent.length === accountScope.length
    const review = this.taskValidationReviews.get(fence.session_id)
    const validRuntimeSequence = accountKeysPresent.length === 0 ||
      Number.isSafeInteger(frame.runtime_sequence) && review?.runtimeSequence === frame.runtime_sequence
    const validFrame = frame.type === 'task_validation_review_cancel'
      ? exactKeys(cleanFrame, ['type', ...TASK_VALIDATION_REVIEW_FENCE_FIELDS])
      : ['checkpoint_ack', 'checkpoint_page', 'model_chunk', 'model_end'].includes(frame.type) &&
        validTaskValidationReviewResponseFrame(cleanFrame, fence)
    if (!validShape || !validRuntimeSequence || !validFrame) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'invalid_task_validation_review_frame' })
      return
    }
    if (!review) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'unknown_task_validation_review' })
      return
    }
    if (TASK_VALIDATION_REVIEW_FENCE_FIELDS.some(key => review.fence[key] !== fence[key])) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_validation_review_fence_mismatch' })
      return
    }
    if (frame.type === 'task_validation_review_cancel') {
      if (review.terminating) return
      review.terminating = true
      review.terminateReason = 'cancelled'
      if (!review.accepted) {
        void this.terminateTaskValidationReview(review, 'cancelled')
        return
      }
      await this.writeTaskValidationReviewInput(review, { type: 'cancel', ...review.fence }).catch(() => {
        void this.terminateTaskValidationReview(review, 'cancel_failed')
      })
      review.cancelTimer = setTimeout(() => void this.terminateTaskValidationReview(review, 'cancel_timeout'), TASK_STOP_TIMEOUT_MS)
      review.cancelTimer.unref?.()
      return
    }
    if (!review.accepted) {
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...fence, code: 'task_validation_review_not_running' })
      return
    }
    await this.writeTaskValidationReviewInput(review, cleanFrame)
  }

  async writeTaskValidationReviewInput(review, frame) {
    if (!review.child?.stdin || review.child.stdin.destroyed || review.exit) throw new Error('Task validation review process input is unavailable')
    await new Promise((resolve, reject) => {
      review.child.stdin.write(frameBytes(frame), error => error ? reject(error) : resolve())
    })
  }

  receiveTaskValidationReviewOutput(review, chunk) {
    if (review.terminated) return
    review.outputBuffer = Buffer.concat([review.outputBuffer, Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)])
    for (;;) {
      const end = review.outputBuffer.indexOf(10)
      if (end < 0) {
        if (review.outputBuffer.length >= MAX_FRAME_BYTES) this.terminateTaskValidationReview(review, 'internal_frame_too_large')
        return
      }
      const line = review.outputBuffer.subarray(0, end)
      review.outputBuffer = review.outputBuffer.subarray(end + 1)
      if (end >= MAX_FRAME_BYTES) {
        this.terminateTaskValidationReview(review, 'internal_frame_too_large')
        return
      }
      review.outputFrames = review.outputFrames.then(async () => {
        let frame
        try {
          frame = JSON.parse(UTF8_DECODER.decode(line))
        } catch {
          return this.terminateTaskValidationReview(review, 'invalid_internal_frame')
        }
        if (!frame || typeof frame !== 'object' || Array.isArray(frame) || typeof frame.type !== 'string') {
          throw new Error('invalid internal Task validation review frame')
        }
        if (!review.readyReceived) {
          if (Object.keys(frame).sort().join(',') !== 'engine,engine_version,type,version' || frame.type !== 'ready' ||
              frame.version !== 1 || frame.engine !== 'dsh' || frame.engine_version !== ENGINE_VERSION) {
            throw new Error('invalid Task validation review readiness frame')
          }
          review.readyReceived = true
          review.ready.resolve()
          return
        }
        if (frame.type === 'ready') throw new Error('duplicate Task validation review readiness frame')
        await review.started.promise
        if (review.startDispatchFailed) return
        if (frame.type === 'failed') {
          if (!exactKeys(frame, ['type', 'code']) || typeof frame.code !== 'string') throw new Error('invalid review failure frame')
          review.terminalFrame = { type: 'task_validation_review_failed', code: frame.code }
          review.terminal = true
          return
        }
        if (!validTaskValidationReviewChildFrame(frame, review.fence)) throw new Error('invalid Task validation review output fence')
        if (['task_validation_review_settled', 'task_validation_review_cancelled'].includes(frame.type)) {
          if (review.terminalFrame) throw new Error('duplicate Task validation review terminal frame')
          review.terminalFrame = frame
          review.terminal = true
          return
        }
        await this.send({ ...frame, ...runtimeFields(this.runtime), runtime_sequence: review.runtimeSequence, ...review.fence })
      }).catch(() => this.terminateTaskValidationReview(review, 'output_failed'))
    }
  }

  async finishClosedTaskValidationReview(review) {
    if (review.finishing) return review.finished.promise
    review.finishing = true
    await review.outputFrames
    clearTimeout(review.cancelTimer)
    if (review.startFailed) {
      await this.send({ type: 'task_validation_review_failed', ...runtimeFields(this.runtime), runtime_sequence: review.runtimeSequence,
        ...review.fence, code: 'runtime_unavailable' }).catch(() => {})
    } else if (review.terminalFrame?.type === 'task_validation_review_settled') {
      await this.send({ ...review.terminalFrame, state: 'completed', ...runtimeFields(this.runtime), runtime_sequence: review.runtimeSequence,
        ...review.fence }).catch(() => {})
    } else if (review.terminalFrame?.type === 'task_validation_review_failed') {
      await this.send({ ...review.terminalFrame, ...runtimeFields(this.runtime), runtime_sequence: review.runtimeSequence,
        ...review.fence }).catch(() => {})
    } else if (review.terminalFrame?.type === 'task_validation_review_cancelled' || review.terminating) {
      await this.send({ type: 'task_validation_review_terminated', ...runtimeFields(this.runtime), runtime_sequence: review.runtimeSequence,
        ...review.fence, reason: review.terminateReason ?? 'cancelled', state: 'cancelled', process_exited: true }).catch(() => {})
    } else {
      await this.send({ type: 'task_validation_review_failed', ...runtimeFields(this.runtime), runtime_sequence: review.runtimeSequence,
        ...review.fence, code: 'runtime_unavailable', reason: 'child_exited_without_result', process_exited: true }).catch(() => {})
    }
    if (this.taskValidationReviews.get(review.key) === review) this.taskValidationReviews.delete(review.key)
    review.terminated = true
    review.finished.resolve()
    this.finishShutdownIfIdle()
  }

  terminateTaskValidationReview(review, reason) {
    if (review.terminated || review.terminating && review.stopPromise) return review.finished.promise
    review.terminating = true
    review.terminateReason ??= reason
    review.stopPromise = this.stopTaskValidationReviewProcess(review).catch(() => {
      void this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...review.fence, code: 'task_validation_review_stop_unconfirmed' }).catch(() => {})
    })
    return review.stopPromise
  }

  async stopTaskValidationReviewProcess(review) {
    if (review.exit) return review.exit
    const spawned = await Promise.race([review.spawned.promise.then(() => true), review.closed.promise.then(() => false)])
    if (!spawned || review.exit) return review.exit
    const signalGroup = signal => {
      if (process.platform === 'win32') {
        if (!review.child.kill(signal) && !review.exit) throw new Error('Task validation review process could not be signalled')
        return
      }
      try {
        process.kill(-review.child.pid, signal)
      } catch (error) {
        if (error.code !== 'ESRCH') throw error
      }
    }
    signalGroup('SIGTERM')
    try {
      return await timeout(review.closed.promise, 250)
    } catch {
      signalGroup('SIGKILL')
      return timeout(review.closed.promise, TASK_STOP_TIMEOUT_MS)
    }
  }

  async writeCoordinatorInput(coordinator, frame) {
    if (!coordinator.child?.stdin || coordinator.child.stdin.destroyed || coordinator.exit) throw new Error('coordinator process input is unavailable')
    await new Promise((resolve, reject) => {
      coordinator.child.stdin.write(frameBytes(frame), error => error ? reject(error) : resolve())
    })
  }

  receiveCoordinatorOutput(coordinator, chunk) {
    if (coordinator.terminated) return
    coordinator.outputBuffer = Buffer.concat([coordinator.outputBuffer, Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)])
    for (;;) {
      const end = coordinator.outputBuffer.indexOf(10)
      if (end < 0) {
        if (coordinator.outputBuffer.length >= MAX_FRAME_BYTES) this.terminateCoordinator(coordinator, 'internal_frame_too_large')
        return
      }
      const line = coordinator.outputBuffer.subarray(0, end)
      coordinator.outputBuffer = coordinator.outputBuffer.subarray(end + 1)
      if (end >= MAX_FRAME_BYTES) {
        this.terminateCoordinator(coordinator, 'internal_frame_too_large')
        return
      }
      coordinator.outputFrames = coordinator.outputFrames.then(async () => {
        let frame
        try {
          frame = JSON.parse(UTF8_DECODER.decode(line))
        } catch {
          return this.terminateCoordinator(coordinator, 'invalid_internal_frame')
        }
        if (!frame || typeof frame !== 'object' || Array.isArray(frame) || typeof frame.type !== 'string') {
          throw new Error('invalid internal coordinator frame')
        }
        if (!coordinator.readyReceived) {
          if (Object.keys(frame).sort().join(',') !== 'engine,engine_version,type,version' || frame.type !== 'ready' ||
              frame.version !== 1 || frame.engine !== 'dsh' || frame.engine_version !== ENGINE_VERSION) {
            throw new Error('invalid coordinator readiness frame')
          }
          coordinator.readyReceived = true
          coordinator.ready.resolve()
          return
        }
        if (frame.type === 'ready') throw new Error('duplicate coordinator readiness frame')
        await coordinator.started.promise
        if (coordinator.startDispatchFailed) return
        if (frame.type === 'failed') {
          if (!exactKeys(frame, ['type', 'code']) || typeof frame.code !== 'string') throw new Error('invalid coordinator failure frame')
          coordinator.terminalFrame = { type: 'coordinator_failed', code: frame.code }
          coordinator.terminal = true
          return
        }
        if (!validCoordinatorChildFrame(frame, coordinator.fence)) throw new Error('invalid coordinator output fence')
        if (['coordinator_settled', 'coordinator_cancelled'].includes(frame.type)) {
          if (coordinator.terminalFrame) throw new Error('duplicate coordinator terminal frame')
          coordinator.terminalFrame = frame
          coordinator.terminal = true
          return
        }
        const pending = pendingCoordinatorResponse(frame, coordinator)
        if (pending) {
          if (coordinator.pendingResponses.has(pending.key) || this.lateCoordinatorResponses.has(pending.key) ||
              coordinator.pendingResponses.size >= MAX_LATE_COORDINATOR_RESPONSES) {
            throw new Error('duplicate or excessive coordinator response identity')
          }
          coordinator.pendingResponses.set(pending.key, pending)
        }
        await this.send({ ...frame, ...runtimeFields(this.runtime), runtime_sequence: coordinator.runtimeSequence, ...coordinator.fence })
      }).catch(() => this.terminateCoordinator(coordinator, 'output_failed'))
    }
  }

  async finishClosedCoordinator(coordinator) {
    if (coordinator.finishing) return coordinator.finished.promise
    coordinator.finishing = true
    await coordinator.outputFrames
    for (const [key, pending] of coordinator.pendingResponses) {
      this.lateCoordinatorResponses.set(key, pending)
      while (this.lateCoordinatorResponses.size > MAX_LATE_COORDINATOR_RESPONSES) {
        this.lateCoordinatorResponses.delete(this.lateCoordinatorResponses.keys().next().value)
      }
    }
    coordinator.pendingResponses.clear()
    clearTimeout(coordinator.cancelTimer)
    const message = this.coordinatorMessages.get(coordinator.messageKey)
    if (coordinator.startFailed) {
      await this.send({ type: 'coordinator_failed', ...runtimeFields(this.runtime), runtime_sequence: coordinator.runtimeSequence,
        ...coordinator.fence, code: 'runtime_unavailable' }).catch(() => {})
      if (message) message.state = 'failed'
    } else if (coordinator.terminalFrame?.type === 'coordinator_settled') {
      await this.send({ ...coordinator.terminalFrame, state: 'completed', ...runtimeFields(this.runtime),
        runtime_sequence: coordinator.runtimeSequence, ...coordinator.fence }).catch(() => {})
      if (message) { message.state = 'settled'; message.terminal = coordinator.terminalFrame }
    } else if (coordinator.terminalFrame?.type === 'coordinator_cancelled' || coordinator.terminating) {
      await this.send({ type: 'coordinator_terminated', ...runtimeFields(this.runtime), runtime_sequence: coordinator.runtimeSequence, ...coordinator.fence,
        reason: coordinator.terminateReason ?? 'cancelled', state: 'cancelled', process_exited: true }).catch(() => {})
      if (message) message.state = 'settled'
    } else if (coordinator.terminalFrame?.type === 'coordinator_failed') {
      await this.send({ type: 'coordinator_failed', ...runtimeFields(this.runtime), runtime_sequence: coordinator.runtimeSequence, ...coordinator.fence,
        code: coordinator.terminalFrame.code }).catch(() => {})
      if (message) message.state = 'failed'
    } else {
      await this.send({ type: 'coordinator_failed', ...runtimeFields(this.runtime), runtime_sequence: coordinator.runtimeSequence, ...coordinator.fence,
        code: 'runtime_unavailable', reason: 'child_exited_without_result', process_exited: true }).catch(() => {})
      if (message) message.state = 'failed'
    }
    if (this.coordinators.get(coordinator.key) === coordinator) this.coordinators.delete(coordinator.key)
    coordinator.terminated = true
    coordinator.finished.resolve()
    this.finishShutdownIfIdle()
  }

  terminateCoordinator(coordinator, reason) {
    if (coordinator.terminated || coordinator.terminating && coordinator.stopPromise) return coordinator.finished.promise
    coordinator.terminating = true
    coordinator.terminateReason ??= reason
    coordinator.stopPromise = this.stopCoordinatorProcess(coordinator).catch(() => {
      void this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...coordinator.fence, code: 'coordinator_stop_unconfirmed' }).catch(() => {})
    })
    return coordinator.stopPromise
  }

  async stopCoordinatorProcess(coordinator) {
    if (coordinator.exit) return coordinator.exit
    const spawned = await Promise.race([coordinator.spawned.promise.then(() => true), coordinator.closed.promise.then(() => false)])
    if (!spawned || coordinator.exit) return coordinator.exit
    const signalGroup = signal => {
      if (process.platform === 'win32') {
        if (!coordinator.child.kill(signal) && !coordinator.exit) throw new Error('coordinator process could not be signalled')
        return
      }
      try {
        process.kill(-coordinator.child.pid, signal)
      } catch (error) {
        if (error.code !== 'ESRCH') throw error
      }
    }
    signalGroup('SIGTERM')
    try {
      return await timeout(coordinator.closed.promise, 250)
    } catch {
      signalGroup('SIGKILL')
      return timeout(coordinator.closed.promise, TASK_STOP_TIMEOUT_MS)
    }
  }

  receiveMainConversationOutput(mainConversation, chunk) {
    if (mainConversation.terminated) return
    mainConversation.outputBuffer = Buffer.concat([mainConversation.outputBuffer,
      Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)])
    for (;;) {
      const end = mainConversation.outputBuffer.indexOf(10)
      if (end < 0) {
        if (mainConversation.outputBuffer.length >= MAX_FRAME_BYTES) this.terminateMainConversation(mainConversation, 'internal_frame_too_large')
        return
      }
      const line = mainConversation.outputBuffer.subarray(0, end)
      mainConversation.outputBuffer = mainConversation.outputBuffer.subarray(end + 1)
      if (end >= MAX_FRAME_BYTES) {
        this.terminateMainConversation(mainConversation, 'internal_frame_too_large')
        return
      }
      mainConversation.outputFrames = mainConversation.outputFrames.then(async () => {
        let frame
        try {
          frame = JSON.parse(UTF8_DECODER.decode(line))
        } catch {
          return this.terminateMainConversation(mainConversation, 'invalid_internal_frame')
        }
        if (!frame || typeof frame !== 'object' || Array.isArray(frame) || typeof frame.type !== 'string') {
          throw new Error('invalid internal main conversation frame')
        }
        if (!mainConversation.readyReceived) {
          if (Object.keys(frame).sort().join(',') !== 'engine,engine_version,type,version' || frame.type !== 'ready' ||
              frame.version !== 1 || frame.engine !== 'dsh' || frame.engine_version !== ENGINE_VERSION) {
            throw new Error('invalid main conversation readiness frame')
          }
          mainConversation.readyReceived = true
          mainConversation.ready.resolve()
          return
        }
        if (frame.type === 'ready') throw new Error('duplicate main conversation readiness frame')
        await mainConversation.started.promise
        if (mainConversation.startDispatchFailed) return
        if (frame.type === 'failed') {
          const valid = exactKeys(frame, ['type', 'code']) || exactKeys(frame, ['type', 'code', 'reason'])
          if (!valid || typeof frame.code !== 'string' || frame.code.length < 1 || frame.code.length > 128 ||
              Object.hasOwn(frame, 'reason') && (typeof frame.reason !== 'string' || frame.reason.length > 1024)) {
            throw new Error('invalid main conversation failure frame')
          }
          if (mainConversation.terminalFrame) throw new Error('duplicate main conversation terminal frame')
          mainConversation.terminalFrame = { type: 'main_conversation_failed', code: frame.code,
            ...(typeof frame.reason === 'string' ? { reason: frame.reason.slice(0, 1024) } : {}) }
          mainConversation.terminal = true
          return
        }
        if (!validMainConversationChildFrame(frame, mainConversation)) throw new Error('invalid main conversation output fence')
        if (['main_conversation_settled', 'main_conversation_terminated'].includes(frame.type)) {
          if (mainConversation.terminalFrame) throw new Error('duplicate main conversation terminal frame')
          mainConversation.terminalFrame = frame
          mainConversation.terminal = true
          return
        }
        const pending = pendingMainConversationResponse(frame, mainConversation)
        if (pending) {
          if (mainConversation.pendingResponses.has(pending.key) || this.lateMainConversationResponses.has(pending.key) ||
              mainConversation.pendingResponses.size >= MAX_LATE_MAIN_CONVERSATION_RESPONSES) {
            throw new Error('duplicate or excessive main conversation response identity')
          }
          mainConversation.pendingResponses.set(pending.key, pending)
        }
        await this.send({ ...frame, ...runtimeFields(this.runtime), runtime_sequence: mainConversation.runtimeSequence,
          ...mainConversation.fence })
      }).catch(() => this.terminateMainConversation(mainConversation, 'output_failed'))
    }
  }

  async finishClosedMainConversation(mainConversation) {
    if (mainConversation.finishing) return mainConversation.finished.promise
    mainConversation.finishing = true
    await mainConversation.outputFrames
    for (const [key, pending] of mainConversation.pendingResponses) {
      this.lateMainConversationResponses.set(key, pending)
      while (this.lateMainConversationResponses.size > MAX_LATE_MAIN_CONVERSATION_RESPONSES) {
        this.lateMainConversationResponses.delete(this.lateMainConversationResponses.keys().next().value)
      }
    }
    mainConversation.pendingResponses.clear()
    clearTimeout(mainConversation.cancelTimer)
    const message = this.mainConversationMessages.get(mainConversation.messageKey)
    if (mainConversation.startFailed || !mainConversation.accepted || mainConversation.startDispatchFailed) {
      const frame = { type: 'main_conversation_failed', ...runtimeFields(this.runtime),
        runtime_sequence: mainConversation.runtimeSequence, ...mainConversation.fence,
        message_id: mainConversation.messageID, authorization_version: mainConversation.authorizationVersion,
        code: mainConversation.startDispatchFailed ? 'start_dispatch_failed' : 'runtime_unavailable', process_exited: true }
      await this.send(frame).catch(() => {})
      if (message) message.state = 'failed'
    } else if (mainConversation.terminalFrame?.type === 'main_conversation_settled') {
      const terminal = mainConversation.terminalFrame
      const result = Object.hasOwn(terminal, 'result') ? { result: terminal.result }
        : { result_bytes: terminal.result_bytes, result_sha256: terminal.result_sha256 }
      const frame = { type: 'main_conversation_settled', ...runtimeFields(this.runtime),
        runtime_sequence: mainConversation.runtimeSequence, ...mainConversation.fence,
        message_id: mainConversation.messageID, authorization_version: mainConversation.authorizationVersion,
        through_seq: terminal.through_seq, ...result }
      await this.send(frame).catch(() => {})
      if (message) {
        message.state = 'settled'
        message.terminal = { type: frame.type, ...mainConversation.fence, message_id: frame.message_id,
          authorization_version: frame.authorization_version, through_seq: frame.through_seq, ...result }
      }
    } else if (mainConversation.terminalFrame?.type === 'main_conversation_terminated' || mainConversation.terminating) {
      const terminal = mainConversation.terminalFrame
      const reason = terminal?.reason ?? mainConversation.terminateReason ?? 'cancelled'
      const frame = { type: 'main_conversation_terminated', ...runtimeFields(this.runtime),
        runtime_sequence: mainConversation.runtimeSequence, ...mainConversation.fence,
        message_id: mainConversation.messageID, authorization_version: mainConversation.authorizationVersion,
        reason, state: ['cancelled', 'cancel_timeout', 'runtime_shutdown'].includes(reason) ? 'cancelled' : 'unknown',
        process_exited: true }
      await this.send(frame).catch(() => {})
      if (message) message.state = 'settled'
    } else if (mainConversation.terminalFrame?.type === 'main_conversation_failed') {
      await this.send({ type: 'main_conversation_failed', ...runtimeFields(this.runtime),
        runtime_sequence: mainConversation.runtimeSequence, ...mainConversation.fence,
        message_id: mainConversation.messageID, authorization_version: mainConversation.authorizationVersion,
        code: mainConversation.terminalFrame.code,
        ...(mainConversation.terminalFrame.reason ? { reason: mainConversation.terminalFrame.reason } : {}), process_exited: true }).catch(() => {})
      if (message) message.state = 'failed'
    } else {
      await this.send({ type: 'main_conversation_failed', ...runtimeFields(this.runtime),
        runtime_sequence: mainConversation.runtimeSequence, ...mainConversation.fence,
        message_id: mainConversation.messageID, authorization_version: mainConversation.authorizationVersion,
        code: 'runtime_unavailable', reason: 'child_exited_without_result', process_exited: true }).catch(() => {})
      if (message) message.state = 'failed'
    }
    if (this.mainConversations.get(mainConversation.key) === mainConversation) this.mainConversations.delete(mainConversation.key)
    mainConversation.terminated = true
    mainConversation.finished.resolve()
    this.finishShutdownIfIdle()
  }

  terminateMainConversation(mainConversation, reason) {
    if (mainConversation.terminated || mainConversation.terminating && mainConversation.stopPromise) return mainConversation.finished.promise
    mainConversation.terminating = true
    mainConversation.terminateReason ??= reason
    mainConversation.stopPromise = this.stopMainConversationProcess(mainConversation).catch(() => {
      void this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), ...mainConversation.fence,
        code: 'main_conversation_stop_unconfirmed' }).catch(() => {})
    })
    return mainConversation.stopPromise
  }

  async stopMainConversationProcess(mainConversation) {
    if (mainConversation.exit) return mainConversation.exit
    const spawned = await Promise.race([mainConversation.spawned.promise.then(() => true),
      mainConversation.closed.promise.then(() => false)])
    if (!spawned || mainConversation.exit) return mainConversation.exit
    const signalGroup = signal => {
      if (process.platform === 'win32') {
        if (!mainConversation.child.kill(signal) && !mainConversation.exit) throw new Error('main conversation process could not be signalled')
        return
      }
      try {
        process.kill(-mainConversation.child.pid, signal)
      } catch (error) {
        if (error.code !== 'ESRCH') throw error
      }
    }
    signalGroup('SIGTERM')
    try {
      return await timeout(mainConversation.closed.promise, 250)
    } catch {
      signalGroup('SIGKILL')
      return timeout(mainConversation.closed.promise, TASK_STOP_TIMEOUT_MS)
    }
  }

  async writeTaskInput(task, frame) {
    if (!task.child?.stdin || task.child.stdin.destroyed || task.exit) throw new Error('task process input is unavailable')
    await new Promise((resolve, reject) => {
      task.child.stdin.write(frameBytes(frame), error => error ? reject(error) : resolve())
    })
  }

  receiveTaskOutput(task, chunk) {
    if (task.terminated) return
    task.outputBuffer = Buffer.concat([task.outputBuffer, Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)])
    for (;;) {
      const end = task.outputBuffer.indexOf(10)
      if (end < 0) {
        if (task.outputBuffer.length >= MAX_FRAME_BYTES) this.terminateTask(task, 'internal_frame_too_large')
        return
      }
      const line = task.outputBuffer.subarray(0, end)
      task.outputBuffer = task.outputBuffer.subarray(end + 1)
      if (end >= MAX_FRAME_BYTES) {
        this.terminateTask(task, 'internal_frame_too_large')
        return
      }
      task.outputFrames = task.outputFrames.then(async () => {
        let frame
        try {
          frame = JSON.parse(UTF8_DECODER.decode(line))
        } catch {
          return this.terminateTask(task, 'invalid_internal_frame')
        }
        if (!frame || typeof frame !== 'object' || Array.isArray(frame) || typeof frame.type !== 'string') {
          throw new Error('invalid internal task frame')
        }
        if (!task.readyReceived) {
          if (Object.keys(frame).sort().join(',') !== 'engine,engine_version,type,version' || frame.type !== 'ready' ||
              frame.version !== 1 || frame.engine !== 'dsh' || frame.engine_version !== ENGINE_VERSION) {
            throw new Error('invalid task readiness frame')
          }
          task.readyReceived = true
          task.ready.resolve()
          return
        }
        if (frame.type === 'ready') throw new Error('duplicate task readiness frame')
        await task.started.promise
        if (task.startDispatchFailed) return
        if (frame.type !== 'failed' && (!validTaskFence({ ...task.fence, session_id: frame.session_id }) ||
            TASK_FENCE_FIELDS.some(key => key !== 'session_id' && frame[key] !== task.fence[key]) ||
            (frame.type === 'settled' && frame.session_id !== task.fence.session_id))) {
          throw new Error('invalid task output fence')
        }
        if (frame.type === 'settled' || frame.type === 'failed') {
          if (task.terminalFrame) throw new Error('duplicate task terminal frame')
          task.terminalFrame = frame
          task.terminal = true
          return
        }
        if (['agent_status', 'agent_activity', 'agent_heartbeat'].includes(frame.type) &&
            !validTaskAgentObservation(frame, task)) throw new Error('invalid task agent activity observation')
        if (frame.type === 'tool_gate_resolution_ack') {
          const pending = task.pendingGateResolutions?.get(frame.request_id)
          const previous = task.acknowledgedGateResolutions?.get(frame.request_id)
          const candidate = pending ?? previous
          if (!candidate || !validToolGateResolutionAck(frame, task, candidate) ||
              previous && (previous.through_seq !== frame.through_seq || previous.checkpoint_digest !== frame.checkpoint_digest)) {
            throw new Error('invalid task gate resolution acknowledgment')
          }
          await this.send({ ...frame, ...runtimeFields(this.runtime), runtime_sequence: task.runtimeSequence,
            ...task.fence, session_id: frame.session_id })
          task.pendingGateResolutions?.delete(frame.request_id)
          task.acknowledgedGateResolutions ??= new Map()
          task.acknowledgedGateResolutions.set(frame.request_id, {
            ...candidate, through_seq: frame.through_seq, checkpoint_digest: frame.checkpoint_digest,
          })
          return
        }
        if (frame.type === 'tool_call') {
          if (!ID.test(frame.id) || !ID.test(frame.call_id) || typeof frame.name !== 'string' ||
              !TOOL_NAME.test(frame.name) ||
              Object.hasOwn(frame, 'current_task_turn_message_id') && !TASK_TURN_MESSAGE_ID.test(frame.current_task_turn_message_id ?? '') ||
              task.pendingToolCalls.has(frame.id) || this.lateToolResults.has(frame.id)) {
            throw new Error('invalid task tool call identity')
          }
          task.pendingToolCalls.set(frame.id, { callID: frame.call_id, sessionID: frame.session_id, name: frame.name,
            currentTaskTurnMessageID: frame.current_task_turn_message_id ?? '' })
        }
        const pendingResponse = pendingTaskResponse(frame, task)
        if (pendingResponse) {
          task.pendingResponses ??= new Map()
          if (task.pendingResponses.has(pendingResponse.key) || this.lateTaskResponses.has(pendingResponse.key) ||
              task.pendingResponses.size >= MAX_LATE_TASK_RESPONSES) throw new Error('duplicate or excessive task response identity')
          task.pendingResponses.set(pendingResponse.key, pendingResponse)
        }
        await this.send({ ...frame, ...runtimeFields(this.runtime), runtime_sequence: task.runtimeSequence, ...task.fence, session_id: frame.session_id })
      }).catch(() => this.terminateTask(task, 'output_failed'))
    }
  }

  async finishClosedTask(task) {
    if (task.finishing) return task.finished.promise
    task.finishing = true
    await task.outputFrames
    if (task.startFailed) {
      this.finishTask(task, false)
      await this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'task_runtime_unavailable' }).catch(() => {})
      this.finishShutdownIfIdle()
    } else if (task.terminalFrame) {
      this.finishTask(task, false)
      await this.send({ ...task.terminalFrame, ...runtimeFields(this.runtime), runtime_sequence: task.runtimeSequence, ...task.fence }).catch(() => {})
      this.finishShutdownIfIdle()
    } else if (task.terminating || !task.terminal) {
      this.finishTask(task, false)
      // shortcut: direct child exit is not cgroup proof; Guardian must verify all descendants before production stop claims.
      await this.send({
        type: 'task_terminated', ...runtimeFields(this.runtime), runtime_sequence: task.runtimeSequence, ...task.fence, state: 'unknown',
        reason: taskTerminationReason(task), process_exited: true,
      }).catch(() => {})
      this.finishShutdownIfIdle()
    } else {
      this.finishTask(task)
    }
    task.terminated = true
    task.finished.resolve()
  }

  terminateTask(task, reason) {
    if (task.terminated || task.terminating) return task.finished.promise
    task.terminating = true
    task.terminateReason = reason
    task.stopPromise = this.stopTaskProcess(task).catch(() => {
      void this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code: 'task_stop_unconfirmed' }).catch(() => {})
    })
    return task.stopPromise
  }

  async stopTaskProcess(task) {
    if (task.exit) return task.exit
    const spawned = await Promise.race([task.spawned.promise.then(() => true), task.closed.promise.then(() => false)])
    if (!spawned || task.exit) return task.exit
    const signalGroup = signal => {
      if (process.platform === 'win32') {
        if (!task.child.kill(signal) && !task.exit) throw new Error('task process could not be signalled')
        return
      }
      try {
        process.kill(-task.child.pid, signal)
      } catch (error) {
        if (error.code !== 'ESRCH') throw error
      }
    }
    signalGroup('SIGTERM')
    try {
      return await timeout(task.closed.promise, 250)
    } catch {
      signalGroup('SIGKILL')
      return timeout(task.closed.promise, TASK_STOP_TIMEOUT_MS)
    }
  }

  finishTask(task, checkShutdown = true) {
    if (this.tasks.get(task.key) !== task) return
    for (const [id, pending] of task.pendingToolCalls ?? []) {
      this.lateToolResults.set(id, { id, callID: pending.callID, sessionID: pending.sessionID,
        name: pending.name, fence: task.fence, runtimeSequence: task.runtimeSequence })
      while (this.lateToolResults.size > MAX_LATE_TOOL_RESULTS) {
        this.lateToolResults.delete(this.lateToolResults.keys().next().value)
      }
    }
    for (const [key, pending] of task.pendingResponses ?? []) {
      this.lateTaskResponses.set(key, pending)
      while (this.lateTaskResponses.size > MAX_LATE_TASK_RESPONSES) {
        this.lateTaskResponses.delete(this.lateTaskResponses.keys().next().value)
      }
    }
    task.pendingResponses?.clear()
    this.tasks.delete(task.key)
    this.activeTaskIDs.delete(task.fence.task_id)
    if (checkShutdown) this.finishShutdownIfIdle()
  }

  queueProtocolError(code) {
    if (!this.runtime) {
      this.failStartup()
      return
    }
    this.frames = this.frames.then(() => this.send({ type: 'protocol_error', ...runtimeFields(this.runtime), code })).catch(() => {})
  }

  shutdown(reason) {
    if (!this.runtime) {
      this.failStartup()
      return
    }
    if (this.stopping) return
    this.stopping = true
    this.stopReason = reason
    for (const task of this.tasks.values()) {
      void this.writeTaskInput(task, { type: 'cancel', ...task.fence }).catch(() => this.terminateTask(task, 'cancel_failed'))
    }
    for (const coordinator of this.coordinators.values()) {
      coordinator.terminating = true
      coordinator.terminateReason = 'runtime_shutdown'
      if (coordinator.accepted) {
        void this.writeCoordinatorInput(coordinator, { type: 'cancel', ...coordinator.fence }).catch(() => this.terminateCoordinator(coordinator, 'cancel_failed'))
      } else {
        void this.terminateCoordinator(coordinator, 'runtime_shutdown')
      }
    }
    for (const mainConversation of this.mainConversations.values()) {
      mainConversation.terminating = true
      mainConversation.terminateReason = 'runtime_shutdown'
      if (mainConversation.accepted) {
        void this.writeMainConversationInput(mainConversation, {
          type: 'cancel', ...mainConversation.fence, message_id: mainConversation.messageID,
          authorization_version: mainConversation.authorizationVersion,
        }).catch(() => this.terminateMainConversation(mainConversation, 'cancel_failed'))
      } else {
        void this.terminateMainConversation(mainConversation, 'runtime_shutdown')
      }
    }
    for (const review of this.taskValidationReviews.values()) {
      review.terminating = true
      review.terminateReason = 'runtime_shutdown'
      if (review.accepted) {
        void this.writeTaskValidationReviewInput(review, { type: 'cancel', ...review.fence }).catch(() => this.terminateTaskValidationReview(review, 'cancel_failed'))
      } else {
        void this.terminateTaskValidationReview(review, 'runtime_shutdown')
      }
    }
    this.stopTimer = setTimeout(() => {
      for (const task of this.tasks.values()) void this.terminateTask(task, 'runtime_shutdown_timeout')
      for (const coordinator of this.coordinators.values()) void this.terminateCoordinator(coordinator, 'runtime_shutdown_timeout')
      for (const mainConversation of this.mainConversations.values()) void this.terminateMainConversation(mainConversation, 'runtime_shutdown_timeout')
      for (const review of this.taskValidationReviews.values()) void this.terminateTaskValidationReview(review, 'runtime_shutdown_timeout')
    }, SHUTDOWN_TIMEOUT_MS)
    this.stopTimer.unref?.()
    this.finishShutdownIfIdle()
  }

  finishShutdownIfIdle() {
    if (!this.stopping || this.tasks.size !== 0 || this.coordinators.size !== 0 || this.mainConversations.size !== 0 ||
        this.taskValidationReviews.size !== 0 || this.stopSent) return
    this.stopSent = true
    clearTimeout(this.stopTimer)
    void this.send({ type: 'runtime_stopped', ...runtimeFields(this.runtime), reason: this.stopReason })
      .then(() => this.resolveRun?.())
      .catch(error => this.rejectRun?.(error))
  }

  async send(frame) {
    const encoded = frameBytes(frame)
    const writing = this.writes.then(async () => {
      if (!this.output.write(encoded)) await new Promise(resolve => this.output.once('drain', resolve))
    })
    this.writes = writing.catch(() => {})
    return writing
  }

  failStartup() {
    if (!this.rejectRun) return
    const reject = this.rejectRun
    this.rejectRun = undefined
    reject(new Error('invalid account runtime protocol'))
  }
}

export async function runAccountRuntime(input, output) {
  return new AccountRuntime(input, output).run()
}
