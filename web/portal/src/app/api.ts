import { api, requestFetch, unwrapApiResponse } from '../api/client';
import { errorMessage } from '../api/errors';
import type { components, operations } from '../api/schema';

type AuditQuery = NonNullable<operations['listAuditLogs']['parameters']['query']>;

const taskMediaPreviewTypes = new Set([
  'image/png', 'image/jpeg', 'image/webp',
  'video/mp4',
  'audio/mpeg', 'audio/ogg', 'audio/opus', 'audio/wav', 'audio/aac',
]);
const maxTaskMediaPreviewBytes = 300 * 1024 * 1024;

function readTaskCandidateObservation(value: unknown, taskID: string, taskRevision: number, planRevision: number): TaskCandidateObservation {
  if (!value || typeof value !== 'object') throw new Error('候选观察记录格式无效。');
  const item = value as Record<string, unknown>;
  const evidence = item.evidence_ref as Record<string, unknown> | undefined;
  const observedAt = item.observed_at;
  if (!Number.isSafeInteger(item.id) || (item.id as number) < 1 || item.task_id !== taskID ||
    typeof item.owner_id !== 'string' || !item.owner_id || typeof item.observer_id !== 'string' || !item.observer_id ||
    typeof item.client_installation_id !== 'string' || !item.client_installation_id || item.client_platform !== 'desktop' ||
    item.task_revision !== taskRevision || item.plan_revision !== planRevision || typeof item.requirement_id !== 'string' || !item.requirement_id ||
    typeof item.requirement_manifest_sha256 !== 'string' || !/^[0-9a-f]{64}$/u.test(item.requirement_manifest_sha256) ||
    typeof item.workspace_id !== 'string' || !item.workspace_id || !Number.isSafeInteger(item.workspace_revision) || (item.workspace_revision as number) < 0 ||
    typeof item.workspace_manifest_sha256 !== 'string' || !/^[0-9a-f]{64}$/u.test(item.workspace_manifest_sha256) ||
    typeof item.client_event_id !== 'string' || item.client_event_id.length < 1 || item.client_event_id.length > 128 ||
    typeof item.client_build_identity !== 'string' || item.client_build_identity.length < 1 || item.client_build_identity.length > 128 ||
    item.client_build_identity_status !== 'client_reported_unverified' || typeof item.surface !== 'string' ||
    item.surface.length < 1 || item.surface.length > 128 || typeof item.input_action !== 'string' ||
    item.input_action.length < 1 || item.input_action.length > 2048 || typeof item.expected_postcondition !== 'string' ||
    item.expected_postcondition.length < 1 || item.expected_postcondition.length > 2048 ||
    (item.observed_result !== 'pass' && item.observed_result !== 'fail' && item.observed_result !== 'inconclusive') ||
    !evidence || (evidence.kind !== 'artifact' && evidence.kind !== 'step') || typeof evidence.id !== 'string' || !evidence.id ||
    item.source !== 'user_client_observation' || typeof observedAt !== 'string' || !Number.isFinite(Date.parse(observedAt))) {
    throw new Error('候选观察记录与请求的 Task、计划或客户端观察契约不一致。');
  }
  return value as TaskCandidateObservation;
}

function personalIdentityHeaders(serviceInstanceID?: string, actorID?: string) {
  if (Boolean(serviceInstanceID) !== Boolean(actorID)) throw new Error('个人数据操作必须同时提供服务实例和账号身份。');
  return serviceInstanceID && actorID ? {
    'X-Morde-Service-Instance-ID': serviceInstanceID,
    'X-Morde-Actor-ID': actorID,
  } : {};
}

export type HostMemberPermission = components['schemas']['HostMemberPermission'];
export type HostMember = components['schemas']['HostMember'];
export type SharedHost = components['schemas']['SharedHost'];
export type HostEmbedTicketRequest = operations['issueHostEmbedTicket']['requestBody']['content']['application/json'];
export type HostEmbedTicket = operations['issueHostEmbedTicket']['responses'][201]['content']['application/json'];
export type MainConversation = {
  status: 'ready' | 'uninitialized' | 'selection_required';
  conversation_id: string | null;
  version: number;
};
export type ConversationDeliveryStatus = components['schemas']['ConversationMessage']['delivery_status'];
export type ConversationTurnGate = {
  gate_id: string;
  version: number;
  kind: 'clarification' | 'approval';
  status: 'pending';
  question?: string;
  expires_at?: string;
  responded_at?: string;
};
export type ConversationTurnGatePage = { items: ConversationTurnGate[] };
export type ConversationTurnGateResponse = {
  gate_id: string;
  version: number;
  kind: 'clarification';
  status: 'answered';
  replayed: boolean;
};
export type TaskWorkbenchObservationTicket = components['schemas']['TaskWorkbenchObservationTicket'];
export type TaskCandidateObservationResult = components['schemas']['TaskCandidateObservation']['observed_result'];
export type TaskCandidateObservationEvidenceRef = components['schemas']['TaskCandidateObservationEvidenceRef'];
export type TaskCandidateObservationRequest = components['schemas']['TaskCandidateObservationRequest'];
export type TaskCandidateObservation = components['schemas']['TaskCandidateObservation'];
export type TaskCandidateObservationList = components['schemas']['TaskCandidateObservationListResponse'];
export type TaskCandidateObservationReceipt = components['schemas']['TaskCandidateObservationPostResponse'];
export type TaskStepOutputStream = 'stdout' | 'stderr';
export type TaskStepOutputPage = {
  state: 'complete';
  complete: true;
  stream: TaskStepOutputStream;
  offset: number;
  next_offset: number;
  total_bytes: number;
  source_bytes: number;
  data: string;
  eof: boolean;
};
export type TaskStepOutputUnavailableState = 'source_truncated' | 'capacity_truncated' | 'not_recorded' | 'failed';
export type TaskStepOutputReadResult = TaskStepOutputPage | {
  state: TaskStepOutputUnavailableState;
  stream: TaskStepOutputStream;
  complete: false;
};

export type TaskActivityRecord = {
  id: string;
  agent_id: string | null;
  display_name: string | null;
  task_version: number | null;
  type: string;
  title: string;
  preview: string | null;
  status: string;
  content_state: string;
  created_at: string | null;
  step_id?: string | null;
  call_id?: string | null;
  event_sequence?: number | null;
  event_index?: number | null;
};

export type TaskActivityWatermark = { source: string; sequence: number };
export type TaskActivityScope = { agentID: string } | { scope: 'unassigned' };
export type TaskActivityPage = {
  task_id: string;
  agent_id: string | null;
  scope: 'agent' | 'unassigned';
  items: TaskActivityRecord[];
  watermarks: TaskActivityWatermark[];
  watermark_cursor: string | null;
  next_after_cursor: string | null;
  has_more_after: boolean;
  next_cursor: string | null;
};
export type TaskActivityContentPage = {
  id: string;
  source: string;
  completeness: string;
  content: string | null;
  next_cursor: string | null;
};

const taskActivityMaxPageBytes = 32 * 1024;
const taskActivityMaxItems = 500;
const taskActivityMaxCursorChars = 8192;

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function isNullableBoundedString(value: unknown, maximumLength: number): value is string | null {
  return value === null || (typeof value === 'string' && value.length <= maximumLength);
}

function isActivitySequence(value: unknown): value is number | null {
  return value === null || (typeof value === 'number' && Number.isSafeInteger(value) && value >= 0);
}

function isActivityWatermarkSequence(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= -1;
}

async function readTaskActivityPage(response: Response, taskID: string, requestedScope: TaskActivityScope): Promise<TaskActivityPage> {
  if (!response.ok) await throwResponseError(response);
  const value: unknown = await response.json();
  const expectedScope = 'agentID' in requestedScope ? 'agent' : 'unassigned';
  const expectedAgentID = 'agentID' in requestedScope ? requestedScope.agentID : null;
  if (!isRecord(value) || value.task_id !== taskID || value.scope !== expectedScope ||
    value.agent_id !== expectedAgentID || !Array.isArray(value.items) || value.items.length > taskActivityMaxItems ||
    !Array.isArray(value.watermarks) || value.watermarks.length > 32 ||
    !(value.next_cursor === null || (typeof value.next_cursor === 'string' && value.next_cursor.length > 0 && value.next_cursor.length <= taskActivityMaxCursorChars)) ||
    !(value.watermark_cursor === null || (typeof value.watermark_cursor === 'string' && value.watermark_cursor.length > 0 && value.watermark_cursor.length <= taskActivityMaxCursorChars)) ||
    !(value.next_after_cursor === null || (typeof value.next_after_cursor === 'string' && value.next_after_cursor.length > 0 && value.next_after_cursor.length <= taskActivityMaxCursorChars)) ||
    typeof value.has_more_after !== 'boolean' || (value.has_more_after && value.next_after_cursor === null)) {
    throw new Error('任务活动分页响应格式无效。');
  }
  const items = value.items.map((raw): TaskActivityRecord => {
    if (!isRecord(raw) || typeof raw.id !== 'string' || !raw.id || raw.id.length > 256 ||
      !isNullableBoundedString(raw.agent_id, 256) || !isNullableBoundedString(raw.display_name, 120) ||
      !isActivitySequence(raw.task_version) || typeof raw.type !== 'string' || !raw.type || raw.type.length > 80 ||
      typeof raw.title !== 'string' || raw.title.length > 500 || !isNullableBoundedString(raw.preview, 8192) ||
      typeof raw.status !== 'string' || !raw.status || raw.status.length > 80 ||
      typeof raw.content_state !== 'string' || !raw.content_state || raw.content_state.length > 80 ||
      !isNullableBoundedString(raw.created_at, 80) ||
      (raw.step_id !== undefined && !isNullableBoundedString(raw.step_id, 256)) ||
      (raw.call_id !== undefined && !isNullableBoundedString(raw.call_id, 256)) ||
      (raw.event_sequence !== undefined && !isActivitySequence(raw.event_sequence)) ||
      (raw.event_index !== undefined && !isActivitySequence(raw.event_index))) {
      throw new Error('任务活动记录格式无效。');
    }
    return {
      id: raw.id,
      agent_id: raw.agent_id,
      display_name: raw.display_name,
      task_version: raw.task_version,
      type: raw.type,
      title: raw.title,
      preview: raw.preview,
      status: raw.status,
      content_state: raw.content_state,
      created_at: raw.created_at,
      ...(raw.step_id !== undefined ? { step_id: raw.step_id } : {}),
      ...(raw.call_id !== undefined ? { call_id: raw.call_id } : {}),
      ...(raw.event_sequence !== undefined ? { event_sequence: raw.event_sequence } : {}),
      ...(raw.event_index !== undefined ? { event_index: raw.event_index } : {}),
    };
  });
  const watermarks = value.watermarks.map((raw): TaskActivityWatermark => {
    if (!isRecord(raw) || typeof raw.source !== 'string' || !raw.source || raw.source.length > 80 ||
      !isActivityWatermarkSequence(raw.sequence)) {
      throw new Error('任务活动水位格式无效。');
    }
    return { source: raw.source, sequence: raw.sequence };
  });
  return { task_id: taskID, agent_id: expectedAgentID, scope: expectedScope, items, watermarks,
    watermark_cursor: value.watermark_cursor, next_after_cursor: value.next_after_cursor,
    has_more_after: value.has_more_after, next_cursor: value.next_cursor };
}

async function readTaskActivityContentPage(response: Response, recordID: string): Promise<TaskActivityContentPage> {
  if (!response.ok) await throwResponseError(response);
  const value: unknown = await response.json();
  if (!isRecord(value) || value.id !== recordID || typeof value.source !== 'string' || !value.source || value.source.length > 80 ||
    typeof value.completeness !== 'string' || !value.completeness || value.completeness.length > 80 ||
    !(value.content === null || typeof value.content === 'string') ||
    !(value.next_cursor === null || (typeof value.next_cursor === 'string' && value.next_cursor.length > 0 && value.next_cursor.length <= taskActivityMaxCursorChars))) {
    throw new Error('任务活动详情响应格式无效。');
  }
  if (typeof value.content === 'string' && new TextEncoder().encode(value.content).byteLength > taskActivityMaxPageBytes) {
    throw new Error('任务活动详情分页超过大小上限。');
  }
  return { id: recordID, source: value.source, completeness: value.completeness, content: value.content, next_cursor: value.next_cursor };
}

const taskStepOutputPageBytes = 16 * 1024;
const taskStepOutputMaxBytes = 2 * 1024 * 1024;

async function readMainConversation(response: Response): Promise<MainConversation> {
  if (!response.ok) await throwResponseError(response);
  const value: unknown = await response.json();
  if (!value || typeof value !== 'object' || !('status' in value) || !('conversation_id' in value) || !('version' in value)
    || !['ready', 'uninitialized', 'selection_required'].includes(String(value.status))
    || !(value.conversation_id === null || typeof value.conversation_id === 'string')
    || typeof value.version !== 'number' || !Number.isSafeInteger(value.version) || value.version < 0
    || (value.status === 'ready' && (typeof value.conversation_id !== 'string' || !value.conversation_id))
    || (value.status !== 'ready' && value.conversation_id !== null && value.conversation_id !== '')) {
    throw new Error('主会话响应格式无效');
  }
  return { ...value, conversation_id: value.conversation_id || null } as MainConversation;
}

async function readTaskWorkbenchObservationTicket(response: Response, taskID: string): Promise<TaskWorkbenchObservationTicket> {
  if (!response.ok) await throwResponseError(response);
  const value: unknown = await response.json();
  if (!value || typeof value !== 'object' || !('ticket' in value) || !('task_id' in value) || !('host_id' in value) || !('expires_at' in value)
    || typeof value.ticket !== 'string' || value.ticket.length < 16 || value.ticket.length > 4096
    || typeof value.task_id !== 'string' || value.task_id !== taskID
    || typeof value.host_id !== 'string' || !/^h[a-z0-9]{7}$/.test(value.host_id)
    || typeof value.expires_at !== 'string' || !Number.isFinite(Date.parse(value.expires_at)) || Date.parse(value.expires_at) <= Date.now()) {
    throw new Error('Task 观察票据响应无效');
  }
  return { ticket: value.ticket, task_id: value.task_id, host_id: value.host_id, expires_at: value.expires_at };
}

async function readTaskStepOutputPage(response: Response, stream: TaskStepOutputStream, offset: number): Promise<TaskStepOutputReadResult> {
  if (!response.ok) await throwResponseError(response);
  const value: unknown = await response.json();
  if (!value || typeof value !== 'object' || !('state' in value) || typeof value.state !== 'string') {
    throw new Error('完整输出响应状态无效。');
  }
  if (value.state !== 'complete') {
    if (['source_truncated', 'capacity_truncated', 'not_recorded', 'failed'].includes(value.state) &&
      'stream' in value && value.stream === stream && 'complete' in value && value.complete === false &&
      Object.keys(value).length === 3) return { state: value.state as TaskStepOutputUnavailableState, stream, complete: false };
    throw new Error('完整输出状态响应格式无效。');
  }
  if (!('stream' in value) || value.stream !== stream ||
    !('offset' in value) || value.offset !== offset || !('next_offset' in value) ||
    !('total_bytes' in value) || !('source_bytes' in value) || !('data' in value) ||
    !('eof' in value) || !('complete' in value) || typeof value.data !== 'string' ||
    typeof value.offset !== 'number' || !Number.isSafeInteger(value.offset) || value.offset < 0 ||
    typeof value.next_offset !== 'number' || !Number.isSafeInteger(value.next_offset) || value.next_offset < value.offset ||
    typeof value.total_bytes !== 'number' || !Number.isSafeInteger(value.total_bytes) || value.total_bytes < 0 ||
    value.total_bytes > taskStepOutputMaxBytes || typeof value.source_bytes !== 'number' ||
    !Number.isSafeInteger(value.source_bytes) || value.source_bytes < 0 ||
    value.source_bytes > taskStepOutputMaxBytes ||
    typeof value.eof !== 'boolean' || value.complete !== true) {
    throw new Error('完整输出分页响应格式无效。');
  }
  if (Object.keys(value).length !== 9) throw new Error('完整输出分页响应字段无效。');
  const dataBytes = new TextEncoder().encode(value.data);
  let decoded: string;
  try { decoded = new TextDecoder('utf-8', { fatal: true }).decode(dataBytes); }
  catch { throw new Error('完整输出分页不是有效 UTF-8。'); }
  if (decoded !== value.data || dataBytes.byteLength > taskStepOutputPageBytes ||
    value.next_offset !== value.offset + dataBytes.byteLength || value.next_offset > value.total_bytes ||
    value.eof !== (value.next_offset === value.total_bytes) || !value.complete ||
    (!value.eof && dataBytes.byteLength === 0)) {
    throw new Error('完整输出分页边界无效。');
  }
  return value as TaskStepOutputPage;
}

export const portalApi = {
  me: async () => unwrapApiResponse(await api.GET('/api/me')),
  preferences: async () => unwrapApiResponse(await api.GET('/api/me/preferences')),
  savePreferences: async (body: components['schemas']['SaveUserPreferencesRequest']) => unwrapApiResponse(await api.PUT('/api/me/preferences', { body })),
  execution: async () => unwrapApiResponse(await api.GET('/api/execution')),
  enableExecution: async (epoch: number, idempotencyKey: string) => unwrapApiResponse(await api.POST('/api/execution/enable', {
    params: { header: { 'Idempotency-Key': idempotencyKey } }, body: { expected_epoch: epoch },
  })),
  onboardingStatus: async () => unwrapApiResponse(await api.GET('/api/onboarding/status')),
  availableModels: async () => unwrapApiResponse(await api.GET('/api/available-models')),
  ensureDefaultHost: async (body: components['schemas']['EnsureDefaultHostRequest'] = {}) => unwrapApiResponse(await api.POST('/api/me/default-host', { body })),
  login: async (name: string, password: string) => unwrapApiResponse(await api.POST('/api/auth/login', { body: { name, password } })),
  register: async (name: string, password: string) => unwrapApiResponse(await api.POST('/api/auth/register', { body: { name, password } })),
  logout: async () => unwrapApiResponse(await api.POST('/api/auth/logout')),
  changePassword: async (body: components['schemas']['ChangePasswordRequest']) => unwrapApiResponse(await api.POST('/api/me/password', { body })),
  hosts: async () => unwrapApiResponse(await api.GET('/api/hosts')),
  sharedHosts: async () => unwrapApiResponse(await api.GET('/api/shared-hosts')),
  hostMembers: async (id: string) => unwrapApiResponse(await api.GET('/api/hosts/{id}/members', { params: { path: { id } } })),
  inviteHostMember: async (id: string, body: components['schemas']['HostMemberInviteRequest']) => unwrapApiResponse(await api.POST('/api/hosts/{id}/members', { params: { path: { id } }, body })),
  revokeHostMember: async (id: string, userID: string) => {
    unwrapApiResponse(await api.DELETE('/api/hosts/{id}/members/{user_id}', { params: { path: { id, user_id: userID } } }));
  },
  issueObservationTicket: async (id: string, target: 'desktop' | 'terminal' | 'workspace' = 'desktop') => unwrapApiResponse(await api.POST('/api/hosts/{id}/observation-ticket', {
    params: { path: { id }, ...(target !== 'desktop' ? { query: { target } } : {}) },
  })),
  host: async (id: string) => unwrapApiResponse(await api.GET('/api/hosts/{id}', { params: { path: { id } } })),
  templates: async () => unwrapApiResponse(await api.GET('/api/templates')),
  createHost: async (body: components['schemas']['CreateHostRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/hosts', {
    params: { header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  enterHost: async (id: string) => unwrapApiResponse(await api.POST('/api/hosts/{id}/enter', { params: { path: { id } } })),
  issueHostEmbedTicket: async (id: string, body: HostEmbedTicketRequest): Promise<HostEmbedTicket> =>
    unwrapApiResponse(await api.POST('/api/hosts/{id}/embed-tickets', { params: { path: { id } }, body })),
  hostControl: async (id: string) => unwrapApiResponse(await api.GET('/api/hosts/{id}/control', { params: { path: { id } } })),
  hostControlAction: async (id: string, body: components['schemas']['ControlActionRequest']) => unwrapApiResponse(await api.POST('/api/hosts/{id}/control/actions', { params: { path: { id } }, body })),
  renewHostControlLease: async (id: string, expectedControlVersion: number) => unwrapApiResponse(await api.POST('/api/hosts/{id}/control/lease/renew', {
    params: { path: { id } }, body: { expected_control_version: expectedControlVersion },
  })),
  renewHost: async (id: string) => unwrapApiResponse(await api.POST('/api/hosts/{id}/renew', { params: { path: { id } } })),
  releaseHost: async (id: string, confirmProcessTermination: boolean) => unwrapApiResponse(await api.POST('/api/hosts/{id}/release', { params: { path: { id } }, body: { confirm_process_termination: confirmProcessTermination } })),
  restoreHost: async (id: string) => unwrapApiResponse(await api.POST('/api/hosts/{id}/restore', { params: { path: { id } } })),
  deleteHost: async (id: string, confirmDeleteHost: true) => unwrapApiResponse(await api.DELETE('/api/hosts/{id}', {
    params: { path: { id }, query: { confirm_delete_workspace: confirmDeleteHost } },
  })),
  workspaces: async () => unwrapApiResponse(await api.GET('/api/workspaces')),
  myAgentWorkspace: async () => unwrapApiResponse(await api.GET('/api/me/agent-workspace')),
  agentWorkspaceEntries: async (id: string, query: NonNullable<operations['listAgentWorkspaceEntries']['parameters']['query']> = {}) =>
    unwrapApiResponse(await api.GET('/api/workspaces/{id}/entries', { params: { path: { id }, query } })),
  codexSessionEvents: async (id: string, afterSequence = 0, limit = 100) => unwrapApiResponse(await api.GET('/api/codex/sessions/{id}/events', {
    params: { path: { id }, query: { after_sequence: afterSequence, limit } },
  })),
  sites: async (cursor?: string) => unwrapApiResponse(await api.GET('/api/sites', {
    params: { query: { limit: 100, ...(cursor ? { cursor } : {}) } },
  })),
  siteReleases: async (id: string, cursor?: string) => unwrapApiResponse(await api.GET('/api/sites/{id}/releases', {
    params: { path: { id }, query: { limit: 100, ...(cursor ? { cursor } : {}) } },
  })),
  createSite: async (body: components['schemas']['CreateSiteRequest'], idempotencyKey: string) => unwrapApiResponse(await api.POST('/api/sites', {
    params: { header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  createSiteCandidate: async (id: string, body: components['schemas']['CreateSiteCandidateRequest'], idempotencyKey: string) => unwrapApiResponse(await api.POST('/api/sites/{id}/releases', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  materializeSiteRelease: async (id: string, releaseId: string) => unwrapApiResponse(await api.POST('/api/sites/{id}/releases/{release_id}/materialize', {
    params: { path: { id, release_id: releaseId } },
  })),
  retryHostWorkspaceSync: async (hostID: string, workspaceID: string, expectedBindingVersion: number) => {
    const response = await requestFetch(`/api/hosts/${encodeURIComponent(hostID)}/workspace-bindings/${encodeURIComponent(workspaceID)}/retry-sync`, {
      method: 'POST', body: JSON.stringify({ expected_binding_version: expectedBindingVersion }),
    });
    if (!response.ok) await throwResponseError(response);
  },
  deleteWorkspace: async (id: string) => unwrapApiResponse(await api.DELETE('/api/workspaces/{id}', { params: { path: { id } } })),
  workspaceManifest: async (id: string, query: NonNullable<operations['getWorkspaceManifest']['parameters']['query']> = {}) =>
    unwrapApiResponse(await api.GET('/api/workspaces/{id}/manifest', { params: { path: { id }, query } })),
  workspaceDiff: async (id: string, fromRevision: number, toRevision: number) => unwrapApiResponse(await api.GET('/api/workspaces/{id}/diff', {
    params: { path: { id }, query: { from_revision: fromRevision, to_revision: toRevision } },
  })),
  restoreWorkspacePaths: async (id: string, body: components['schemas']['WorkspaceRestoreRequest'], idempotencyKey: string) => unwrapApiResponse(await api.POST('/api/workspaces/{id}/restore', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  workspaceChanges: async (id: string, after: string, options: Partial<Omit<NonNullable<operations['getWorkspaceChanges']['parameters']['query']>, 'after'>> = {}) =>
    unwrapApiResponse(await api.GET('/api/workspaces/{id}/changes', { params: { path: { id }, query: { after, ...options } } })),
  createWorkspaceSyncSession: async (id: string, body: components['schemas']['CreateSyncSessionRequest']) => unwrapApiResponse(await api.POST('/api/workspaces/{id}/sync-sessions', {
    params: { path: { id }, header: { 'Idempotency-Key': newIdempotencyKey() } }, body,
  })),
  workspaceSyncSession: async (id: string, sessionId: string) => unwrapApiResponse(await api.GET('/api/workspaces/{id}/sync-sessions/{session_id}', {
    params: { path: { id, session_id: sessionId } },
  })),
  workspaceDeviceSyncProgress: async (id: string) => unwrapApiResponse(await api.GET('/api/workspaces/{id}/sync-progress', {
    params: { path: { id } },
  })),
  commitWorkspaceSyncSession: async (id: string, sessionId: string) => unwrapApiResponse(await api.POST('/api/workspaces/{id}/sync-sessions/{session_id}/commit', {
    params: { path: { id, session_id: sessionId }, header: { 'Idempotency-Key': newIdempotencyKey() } },
  })),
  cancelWorkspaceSyncSession: async (id: string, sessionId: string) => unwrapApiResponse(await api.POST('/api/workspaces/{id}/sync-sessions/{session_id}/cancel', {
    params: { path: { id, session_id: sessionId }, header: { 'Idempotency-Key': newIdempotencyKey() } },
  })),
  putWorkspaceSyncBlock: async (id: string, sessionId: string, digest: string, block: BodyInit) => {
    const path = syncBlockPath(id, sessionId, digest);
    const response = await requestFetch(path, {
      method: 'PUT', headers: { 'Content-Type': 'application/octet-stream' }, body: block,
    });
    if (!response.ok) await throwResponseError(response);
  },
  getWorkspaceSyncBlock: async (id: string, sessionId: string, digest: string): Promise<Blob> => {
    const response = await requestFetch(syncBlockPath(id, sessionId, digest));
    if (!response.ok) await throwResponseError(response);
    return response.blob();
  },
  ackWorkspaceSyncBlock: async (id: string, sessionId: string, digest: string) => {
    unwrapApiResponse(await api.POST('/api/workspaces/{id}/sync-sessions/{session_id}/blocks/{digest}/ack', {
      params: { path: { id, session_id: sessionId, digest } },
    }));
  },
  clients: async () => unwrapApiResponse(await api.GET('/api/clients')),
  revokeClient: async (id: string) => unwrapApiResponse(await api.DELETE('/api/clients/{id}', { params: { path: { id } } })),
  capabilities: async () => unwrapApiResponse(await api.GET('/api/capabilities')),
  conversations: async (cursor?: string, limit = 100, q?: string) => unwrapApiResponse(await api.GET('/api/conversations', { params: { query: { limit, ...(q ? { q } : {}), ...(cursor ? { cursor } : {}) } } })),
  createConversation: async (body: components['schemas']['CreateConversationRequest'], idempotencyKey: string, serviceInstanceID: string, actorID: string) => {
    if (!serviceInstanceID || !actorID) throw new Error('服务或账号身份尚未确认。');
    return unwrapApiResponse(await api.POST('/api/conversations', {
      params: { header: { 'Idempotency-Key': idempotencyKey, 'X-Morde-Service-Instance-ID': serviceInstanceID, 'X-Morde-Actor-ID': actorID } }, body,
    }));
  },
  conversation: async (id: string) => unwrapApiResponse(await api.GET('/api/conversations/{id}', { params: { path: { id } } })),
  mainConversation: async (): Promise<MainConversation> => {
    const response = await requestFetch('/api/me/main-conversation');
    return readMainConversation(response);
  },
  ensureMainConversation: async (idempotencyKey: string): Promise<MainConversation> => {
    const response = await requestFetch('/api/me/main-conversation/ensure', {
      method: 'POST', headers: { 'Idempotency-Key': idempotencyKey },
    });
    return readMainConversation(response);
  },
  setMainConversation: async (conversationID: string, expectedVersion: number, idempotencyKey: string): Promise<MainConversation> => {
    const response = await requestFetch('/api/me/main-conversation', {
      method: 'PUT', headers: { 'Idempotency-Key': idempotencyKey },
      body: JSON.stringify({ conversation_id: conversationID, expected_version: expectedVersion }),
    });
    return readMainConversation(response);
  },
  conversationMessages: async (id: string, cursor?: string, clientMessageID?: string, serviceInstanceID?: string, actorID?: string) => {
    if (clientMessageID && (!serviceInstanceID || !actorID)) throw new Error('服务或账号身份尚未确认。');
    return unwrapApiResponse(await api.GET('/api/conversations/{id}/messages', {
      params: { path: { id }, query: { limit: 100, ...(cursor ? { cursor } : {}), ...(clientMessageID ? { client_message_id: clientMessageID } : {}) },
        header: { 'X-Morde-Conversation-Message-Kinds': 'task_start_plan,task_progress',
          ...(serviceInstanceID ? { 'X-Morde-Service-Instance-ID': serviceInstanceID } : {}),
          ...(actorID ? { 'X-Morde-Actor-ID': actorID } : {}) } },
    }));
  },
  conversationTurnGates: async (conversationID: string, messageID: string, projectID?: string): Promise<ConversationTurnGatePage> => {
    const path = projectID
      ? `/api/projects/${encodeURIComponent(projectID)}/conversations/${encodeURIComponent(conversationID)}/messages/${encodeURIComponent(messageID)}/turn-gates`
      : `/api/conversations/${encodeURIComponent(conversationID)}/messages/${encodeURIComponent(messageID)}/turn-gates`;
    const response = await requestFetch(path, { cache: 'no-store', headers: { Accept: 'application/json' } });
    if (!response.ok) await throwResponseError(response);
    const value: unknown = await response.json();
    if (!isRecord(value) || !Array.isArray(value.items) || value.items.length > 128) {
      throw new Error('对话补充请求格式无效。');
    }
    const items = value.items.map((item): ConversationTurnGate => {
      if (!isRecord(item) || typeof item.gate_id !== 'string' || !/^r[a-z0-9]{7}$/u.test(item.gate_id) ||
        !Number.isSafeInteger(item.version) || (item.version as number) < 1 ||
        (item.kind !== 'clarification' && item.kind !== 'approval') || item.status !== 'pending' ||
        (item.expires_at !== undefined && (typeof item.expires_at !== 'string' || !Number.isFinite(Date.parse(item.expires_at)))) ||
        (item.responded_at !== undefined && (typeof item.responded_at !== 'string' || !Number.isFinite(Date.parse(item.responded_at)))) ||
        (item.kind === 'clarification' && (typeof item.question !== 'string' || item.question.trim() === '' ||
          Array.from(item.question).length > 4_096 || item.question.includes('\0'))) ||
        (item.kind === 'approval' && item.question !== undefined)) {
        throw new Error('对话补充请求与服务端响应契约不一致。');
      }
      return {
        gate_id: item.gate_id,
        version: item.version as number,
        kind: item.kind,
        status: 'pending',
        ...(item.kind === 'clarification' ? { question: item.question as string } : {}),
        ...(typeof item.expires_at === 'string' ? { expires_at: item.expires_at } : {}),
        ...(typeof item.responded_at === 'string' ? { responded_at: item.responded_at } : {}),
      };
    });
    return { items };
  },
  respondToConversationTurnGate: async (conversationID: string, messageID: string, gateID: string,
    version: number, answer: string, idempotencyKey: string, projectID?: string): Promise<ConversationTurnGateResponse> => {
    if (!Number.isSafeInteger(version) || version < 1 || !idempotencyKey) throw new Error('补充信息请求编号无效。');
    const path = projectID
      ? `/api/projects/${encodeURIComponent(projectID)}/conversations/${encodeURIComponent(conversationID)}/messages/${encodeURIComponent(messageID)}/turn-gates/${encodeURIComponent(gateID)}/responses`
      : `/api/conversations/${encodeURIComponent(conversationID)}/messages/${encodeURIComponent(messageID)}/turn-gates/${encodeURIComponent(gateID)}/responses`;
    const response = await requestFetch(path, {
      method: 'POST', headers: { 'Idempotency-Key': idempotencyKey },
      body: JSON.stringify({ version, answer }),
    });
    if (!response.ok) await throwResponseError(response);
    const value: unknown = await response.json();
    if (!isRecord(value) || value.gate_id !== gateID || value.version !== version || value.kind !== 'clarification' ||
      value.status !== 'answered' || typeof value.replayed !== 'boolean') {
      throw new Error('补充信息提交结果与请求不一致。');
    }
    return value as ConversationTurnGateResponse;
  },
  observeTaskReplyInPC: async (taskID: string, messageID: string, taskRevision: number) => {
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(taskID)}/pc-delivery-observations`, {
      method: 'POST', body: JSON.stringify({ message_id: messageID, task_revision: taskRevision }),
    });
    if (!response.ok) await throwResponseError(response);
  },
  recordConversationResultReadReceipt: async (receipt: {
    conversation_id: string; task_id: string; task_revision: number; message_id: string;
  }) => {
    const response = await requestFetch('/api/conversation-result-read-receipts', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(receipt),
    });
    if (!response.ok) await throwResponseError(response);
  },
  confirmConversationResult: async (confirmation: {
    conversation_id: string; task_id: string; task_revision: number; message_id: string;
  }) => {
    const response = await requestFetch('/api/conversation-result-confirmations', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(confirmation),
    });
    if (!response.ok) await throwResponseError(response);
  },
  conversationMessageRetryEligibility: async (conversationID: string, messageID: string, serviceInstanceID: string, actorID: string) => {
    if (!serviceInstanceID || !actorID) throw new Error('服务或账号身份尚未确认。');
    return unwrapApiResponse(await api.GET('/api/conversations/{id}/messages/{message_id}/retry-eligibility', {
      params: { path: { id: conversationID, message_id: messageID },
        header: { 'X-Morde-Service-Instance-ID': serviceInstanceID, 'X-Morde-Actor-ID': actorID } },
    }));
  },
  conversationPreview: async (id: string) => unwrapApiResponse(await api.GET('/api/conversations/{id}/messages', {
    params: { path: { id }, query: { limit: 5 }, header: { 'X-Morde-Conversation-Message-Kinds': 'task_start_plan,task_progress' } },
  })),
  conversationTasks: async (id: string, options: { view?: 'active' | 'recent' } = {}): Promise<components['schemas']['ConversationActiveTaskPage']> => {
    const items: components['schemas']['ConversationActiveTask'][] = [];
    const seen = new Set<string>();
    let cursor: string | undefined;
    for (let page = 0; page < 1000; page += 1) {
      const result = unwrapApiResponse(await api.GET('/api/conversations/{id}/tasks', {
        params: { path: { id }, query: { limit: 100, ...(options.view ? { view: options.view } : {}), ...(cursor ? { cursor } : {}) } },
      }));
      items.push(...result.items);
      if (!result.next_cursor) return { items, next_cursor: null, pending_count: result.pending_count };
      if (seen.has(result.next_cursor)) throw new Error('任务分页游标重复，无法继续读取');
      seen.add(result.next_cursor);
      cursor = result.next_cursor;
    }
    throw new Error('任务页数超过读取上限');
  },
  tasks: async (options: { status?: components['schemas']['TaskStatus'] } = {}): Promise<components['schemas']['TaskPage']> => {
    const items: components['schemas']['TaskSummary'][] = [];
    const seen = new Set<string>();
    let cursor: string | undefined;
    for (let page = 0; page < 1000; page += 1) {
      const result = unwrapApiResponse(await api.GET('/api/tasks', { params: { query: {
        limit: 100, ...(options.status ? { status: options.status } : {}), ...(cursor ? { cursor } : {}),
      } } }));
      items.push(...result.items);
      if (!result.next_cursor) return { items, next_cursor: null };
      if (seen.has(result.next_cursor)) throw new Error('任务分页游标重复，无法继续读取');
      seen.add(result.next_cursor);
      cursor = result.next_cursor;
    }
    throw new Error('任务页数超过读取上限');
  },
  task: async (id: string) => unwrapApiResponse(await api.GET('/api/tasks/{id}', { params: { path: { id } } })),
  createTaskExperienceSkillCandidate: async (id: string, claimID: string, idempotencyKey = newIdempotencyKey()) =>
    unwrapApiResponse(await api.POST('/api/tasks/{id}/skill-candidates', {
      params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body: { claim_id: claimID },
    })),
  taskCandidateObservations: async (id: string, taskRevision: number, planRevision: number): Promise<TaskCandidateObservationList> => {
    const query = new URLSearchParams({ task_revision: String(taskRevision), plan_revision: String(planRevision) });
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(id)}/candidate-observations?${query}`, {
      cache: 'no-store', headers: { accept: 'application/json' },
    });
    if (!response.ok) await throwResponseError(response);
    const value = await response.json() as unknown;
    if (!value || typeof value !== 'object' || !Array.isArray((value as { items?: unknown }).items) ||
      typeof (value as { truncated?: unknown }).truncated !== 'boolean') {
      throw new Error('候选观察列表格式无效。');
    }
    const items = (value as { items: unknown[] }).items.map((item) => readTaskCandidateObservation(item, id, taskRevision, planRevision));
    return { items, truncated: (value as { truncated: boolean }).truncated };
  },
  recordTaskCandidateObservation: async (id: string,
    request: TaskCandidateObservationRequest): Promise<TaskCandidateObservationReceipt> => {
    if (request.task_id !== id) throw new Error('候选观察的任务身份与请求路径不一致。');
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(id)}/candidate-observations`, {
      method: 'POST', body: JSON.stringify(request),
    });
    if (!response.ok) await throwResponseError(response);
    const value = await response.json() as unknown;
    if (!value || typeof value !== 'object' || typeof (value as { replayed?: unknown }).replayed !== 'boolean') {
      throw new Error('候选观察回执格式无效。');
    }
    const receipt = value as { item?: unknown; replayed: boolean };
    return { item: readTaskCandidateObservation(receipt.item, id, request.task_revision, request.plan_revision), replayed: receipt.replayed };
  },
  taskActivityPage: async (id: string, scope: TaskActivityScope, options: { cursor?: string; afterCursor?: string } = {}, signal?: AbortSignal) => {
    if (Boolean(options.cursor) && Boolean(options.afterCursor)) throw new Error('任务活动分页游标不能同时使用。');
    const query = new URLSearchParams('agentID' in scope ? { agent_id: scope.agentID } : { scope: 'unassigned' });
    if (options.cursor) query.set('cursor', options.cursor);
    if (options.afterCursor) query.set('after_cursor', options.afterCursor);
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(id)}/activity?${query}`, {
      cache: 'no-store', signal, headers: { accept: 'application/json' },
    });
    return readTaskActivityPage(response, id, scope);
  },
  taskActivityContentPage: async (id: string, recordID: string, cursor?: string, signal?: AbortSignal) => {
    const query = cursor ? `?${new URLSearchParams({ cursor })}` : '';
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(id)}/activity/${encodeURIComponent(recordID)}${query}`, {
      cache: 'no-store', signal, headers: { accept: 'application/json' },
    });
    return readTaskActivityContentPage(response, recordID);
  },
  confirmTaskRequirementRebase: async (id: string,
    body: components['schemas']['TaskRequirementRebaseConfirmationRequest'], dispositionDigest: string, idempotencyKey: string): Promise<void> => {
    if (!/^[0-9a-f]{64}$/u.test(dispositionDigest)) throw new Error('要求修订确认摘要无效。');
    if (!idempotencyKey.trim()) throw new Error('要求修订确认缺少幂等键。');
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(id)}/requirement-rebase/confirm`, {
      method: 'POST',
      headers: { 'Idempotency-Key': idempotencyKey, 'If-Match': `"${dispositionDigest}"` },
      body: JSON.stringify(body),
    });
    if (!response.ok) await throwResponseError(response);
    await response.arrayBuffer();
  },
  taskApprovals: async (options: { conversationID?: string; cursor?: string } = {}): Promise<components['schemas']['TaskApprovalPage']> =>
    unwrapApiResponse(await api.GET('/api/me/task-approvals', { params: { query: {
      limit: 100, ...(options.conversationID ? { conversation_id: options.conversationID } : {}),
      ...(options.cursor ? { cursor: options.cursor } : {}),
    } } })),
  taskArtifactContentURL: (id: string, artifactID: string) => `/api/tasks/${encodeURIComponent(id)}/artifacts/${encodeURIComponent(artifactID)}/content`,
  taskMediaPreview: async (id: string, operationID: string): Promise<Blob> => {
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(id)}/media/${encodeURIComponent(operationID)}/preview`, {
      redirect: 'manual',
    });
    const responseURL = response.url ? new URL(response.url, window.location.origin) : null;
    if (response.type === 'opaqueredirect' || (response.status >= 300 && response.status < 400) || response.redirected ||
      (responseURL && responseURL.origin !== window.location.origin)) {
      throw new Error('媒体预览请求发生重定向，已拒绝显示。');
    }
    if (!response.ok) await throwResponseError(response);
    const mediaType = response.headers.get('Content-Type') ?? '';
    const contentLength = response.headers.get('Content-Length');
    const declaredSize = contentLength === null ? null : Number(contentLength);
    if (!taskMediaPreviewTypes.has(mediaType) ||
      (declaredSize !== null && (!Number.isSafeInteger(declaredSize) || declaredSize < 1 || declaredSize > maxTaskMediaPreviewBytes))) {
      throw new Error('媒体预览类型或大小无效，无法安全显示。');
    }
    const body = await response.blob();
    if (body.size < 1 || body.size > maxTaskMediaPreviewBytes) throw new Error('媒体预览大小无效，无法安全显示。');
    return new Blob([body], { type: mediaType });
  },
  agentWorkspaceFileURL: (id: string, path: string) => `/api/workspaces/${encodeURIComponent(id)}/files/${path.split('/').map(encodeURIComponent).join('/')}`,
  taskStepDetail: async (id: string, stepID: string, signal?: AbortSignal) => unwrapApiResponse(await api.GET('/api/tasks/{id}/steps/{step_id}', {
    params: { path: { id, step_id: stepID } }, signal, cache: 'no-store',
  })),
  taskStepOutputPage: async (id: string, stepID: string, stream: TaskStepOutputStream, offset: number,
    actorID: string, serviceInstanceID: string, signal?: AbortSignal) => {
    if (!actorID || !serviceInstanceID) throw new Error('账号或服务身份尚未确认。');
    if (!Number.isSafeInteger(offset) || offset < 0) throw new Error('完整输出分页位置无效。');
    const query = new URLSearchParams({ stream, offset: String(offset) });
    const headers = new Headers();
    headers.set('X-Morde-Service-Instance-ID', serviceInstanceID);
    headers.set('X-Morde-Actor-ID', actorID);
    headers.set('accept', 'application/json');
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(id)}/steps/${encodeURIComponent(stepID)}/output?${query}`, {
      cache: 'no-store',
      signal,
      headers,
    });
    return readTaskStepOutputPage(response, stream, offset);
  },
  retryTaskModelRecovery: async (id: string, body: { expected_revision: number; expected_event_sequence: number }, idempotencyKey: string) => {
    const response = await requestFetch(`/api/tasks/${encodeURIComponent(id)}/model-recovery-retries`, {
      method: 'POST', headers: { 'Idempotency-Key': idempotencyKey }, body: JSON.stringify(body),
    });
    if (!response.ok) await throwResponseError(response);
    if (response.status !== 202) throw new Error('服务端未确认任务模型恢复请求，请核对任务状态。');
    const value: unknown = await response.json();
    if (!value || typeof value !== 'object' || !('id' in value) || value.id !== id ||
      !('current_revision' in value) || value.current_revision !== body.expected_revision ||
      !('event_sequence' in value) || typeof value.event_sequence !== 'number' ||
      !Number.isSafeInteger(value.event_sequence) || value.event_sequence <= body.expected_event_sequence) {
      throw new Error('服务端返回的任务模型恢复状态无效，请刷新任务核对。');
    }
    return value as components['schemas']['Task'];
  },
  retryTaskStep: async (id: string, stepID: string, body: components['schemas']['TaskStepRetryRequest'], idempotencyKey: string) => {
    const result = await api.POST('/api/tasks/{id}/steps/{step_id}/retries', {
      params: { path: { id, step_id: stepID }, header: { 'Idempotency-Key': idempotencyKey } }, body,
    });
    const retry = unwrapApiResponse(result);
    if (result.response.status !== 202 || retry.task_id !== id || retry.source_step_id !== stepID || retry.status !== 'queued' ||
      !/^s[a-z0-9]{7}$/u.test(retry.attempt_step_id) || !Number.isSafeInteger(retry.attempt) || retry.attempt <= body.expected_attempt ||
      typeof retry.replayed !== 'boolean') {
      throw new Error('服务端未确认步骤重试，请核对任务状态。');
    }
    return retry;
  },
  taskFileFetches: async (id: string) => unwrapApiResponse(await api.GET('/api/tasks/{id}/file-fetches', { params: { path: { id } } })),
  deleteTaskFileFetchContent: async (id: string, fetchID: string): Promise<void> => {
    unwrapApiResponse(await api.DELETE('/api/tasks/{id}/file-fetches/{fetch_id}/content', { params: { path: { id, fetch_id: fetchID } } }));
  },
  taskWorkbenchObservationTicket: async (id: string): Promise<TaskWorkbenchObservationTicket> => readTaskWorkbenchObservationTicket(
    await requestFetch(`/api/tasks/${encodeURIComponent(id)}/workbench-observation-ticket`, { method: 'POST' }), id,
  ),
  taskAction: async (id: string, body: components['schemas']['TaskActionRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/tasks/{id}/actions', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  submitTask: async (body: components['schemas']['SubmitTaskRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/tasks', {
    params: { header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  acceptConversationMessage: async (id: string, body: components['schemas']['AcceptConversationMessageRequest'], idempotencyKey: string, serviceInstanceID: string, actorID: string) => {
    if (idempotencyKey !== body.client_message_id) throw new Error('消息编号与请求编号不一致。');
    if (!serviceInstanceID || !actorID) throw new Error('服务或账号身份尚未确认。');
    const result = await api.POST('/api/conversations/{id}/messages', {
      params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey, 'X-Morde-Service-Instance-ID': serviceInstanceID, 'X-Morde-Actor-ID': actorID } }, body,
    });
    const submission = unwrapApiResponse(result);
    const { message } = submission;
    if (result.response.status !== 202 || message.role !== 'user' || message.conversation_id !== id ||
      message.client_message_id !== body.client_message_id || message.content !== body.content) {
      throw new Error('服务端未确认消息已接收，请核对后重试。');
    }
    return submission;
  },
  associateConversationAttachment: async (conversationID: string, messageID: string, clientAttachmentID: string, attachmentID: string, serviceInstanceID: string, actorID: string) => {
    if (!serviceInstanceID || !actorID) throw new Error('服务或账号身份尚未确认。');
    unwrapApiResponse(await api.PUT('/api/conversations/{id}/messages/{message_id}/attachments/{client_attachment_id}', {
      params: { path: { id: conversationID, message_id: messageID, client_attachment_id: clientAttachmentID },
        header: { 'X-Morde-Service-Instance-ID': serviceInstanceID, 'X-Morde-Actor-ID': actorID } }, body: { attachment_id: attachmentID },
    }));
  },
  retryConversationMessageProcessing: async (conversationID: string, messageID: string, idempotencyKey: string, serviceInstanceID: string, actorID: string) => {
    const result = await api.POST('/api/conversations/{id}/messages/{message_id}/retry-processing', {
      parseAs: 'text',
      params: { path: { id: conversationID, message_id: messageID },
        header: { 'Idempotency-Key': idempotencyKey, 'X-Morde-Service-Instance-ID': serviceInstanceID, 'X-Morde-Actor-ID': actorID } },
    });
    if (result.error !== undefined) unwrapApiResponse(result);
    if (result.response.status !== 202) throw new Error('服务端未确认消息重试。');
  },
  cancelConversationMessage: async (conversationID: string, messageID: string, serviceInstanceID: string, actorID: string) => {
    if (!serviceInstanceID || !actorID) throw new Error('服务或账号身份尚未确认。');
    const response = await requestFetch(`/api/conversations/${encodeURIComponent(conversationID)}/messages/${encodeURIComponent(messageID)}/cancel`, {
      method: 'POST', headers: {
        'X-Morde-Service-Instance-ID': serviceInstanceID,
        'X-Morde-Actor-ID': actorID,
      },
    });
    if (!response.ok) await throwResponseError(response);
    if (response.status !== 202) throw new Error('服务端未确认取消长回复。');
    const value: unknown = await response.json();
    if (!value || typeof value !== 'object' || !('message' in value) || !('replayed' in value) || typeof value.replayed !== 'boolean' ||
      !value.message || typeof value.message !== 'object' || !('id' in value.message) || value.message.id !== messageID ||
      !('conversation_id' in value.message) || value.message.conversation_id !== conversationID) {
      throw new Error('取消消息响应与当前会话不匹配。');
    }
    return value as { message: components['schemas']['ConversationMessage']; replayed: boolean };
  },
  answerTaskInput: async (id: string, body: components['schemas']['TaskInputRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/tasks/{id}/inputs', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  answerStructuredTaskClarification: async (id: string, clarificationID: string, body: components['schemas']['TaskStructuredInputRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/v2/tasks/{id}/clarifications/{clarification_id}/responses', {
    params: { path: { id, clarification_id: clarificationID }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  respondToTaskApproval: async (id: string, approvalID: string, body: components['schemas']['TaskApprovalResponseRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/tasks/{id}/approvals/{approval_id}/responses', {
    params: { path: { id, approval_id: approvalID }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  notifications: async (cursor?: string, unreadOnly = false) => unwrapApiResponse(await api.GET('/api/notifications', { params: { query: { limit: 100, unread_only: unreadOnly, ...(cursor ? { cursor } : {}) } } })),
  markNotificationRead: async (id: string) => unwrapApiResponse(await api.POST('/api/notifications/{id}/read', { params: { path: { id } } })),
  apiKeys: async () => unwrapApiResponse(await api.GET('/api/apikeys')),
  createApiKey: async (body: components['schemas']['CreateAPIKeyRequest']) => unwrapApiResponse(await api.POST('/api/apikeys', { body })),
  deleteApiKey: async (id: string) => unwrapApiResponse(await api.DELETE('/api/apikeys/{id}', { params: { path: { id } } })),
  personalDataSnapshot: async (cursor?: string, limit = 100) => unwrapApiResponse(await api.GET('/api/sync/snapshot', {
    params: { query: { limit, ...(cursor ? { cursor } : {}) } },
  })),
  personalDataChanges: async (afterSequence: number, throughSequence?: number, limit = 100) => unwrapApiResponse(await api.GET('/api/sync/changes', {
    params: { query: { after_sequence: afterSequence, limit, ...(throughSequence === undefined ? {} : { through_sequence: throughSequence }) } },
  })),
  getPersonalObject: async (type: components['schemas']['PersonalMutationObjectType'], id: string) => unwrapApiResponse(await api.GET('/api/personal-data/{type}/{id}', { params: { path: { type, id } } })),
  personalMemoryHistory: async (id: string, cursor?: string, limit = 50) => unwrapApiResponse(await api.GET('/api/personal-data/{type}/{id}/history', {
    params: { path: { type: 'memory', id }, query: { limit, ...(cursor ? { cursor } : {}) } },
  })),
  replacePersonalObject: async (
    type: components['schemas']['PersonalMutationObjectType'], id: string, baseRevision: number,
    body: components['schemas']['PersonalObjectPutRequest']['body'], idempotencyKey = newIdempotencyKey(), actorID?: string, serviceInstanceID?: string,
  ) => unwrapApiResponse(await api.PUT('/api/personal-data/{type}/{id}', {
    params: { path: { type, id }, header: { 'Idempotency-Key': idempotencyKey } }, body: { base_revision: baseRevision, body },
    headers: { ...(actorID ? { 'X-Morde-Actor-ID': actorID } : {}), ...(serviceInstanceID ? { 'X-Morde-Service-Instance-ID': serviceInstanceID } : {}) },
  })),
  deletePersonalObject: async (
    type: components['schemas']['PersonalMutationObjectType'], id: string, baseRevision: number,
    idempotencyKey = newIdempotencyKey(), serviceInstanceID?: string, actorID?: string,
  ) => {
    const identity = personalIdentityHeaders(serviceInstanceID, actorID);
    return unwrapApiResponse(await api.DELETE('/api/personal-data/{type}/{id}', {
      params: { path: { type, id }, header: { 'Idempotency-Key': idempotencyKey, ...identity } }, body: { base_revision: baseRevision },
    }));
  },
  personalDataQuota: async () => unwrapApiResponse(await api.GET('/api/personal-data/quota')),
  personalSkillShares: async (skillID: string) => unwrapApiResponse(await api.GET('/api/skills/{id}/shares', {
    params: { path: { id: skillID } }, cache: 'no-store',
  })),
  sharePersonalSkill: async (skillID: string, body: components['schemas']['PersonalSkillShareCreateRequest'], idempotencyKey: string) =>
    unwrapApiResponse(await api.POST('/api/skills/{id}/shares', {
      params: { path: { id: skillID }, header: { 'Idempotency-Key': idempotencyKey } }, body,
    })),
  revokePersonalSkillShare: async (skillID: string, shareID: string, expectedRevision: number) =>
    unwrapApiResponse(await api.DELETE('/api/skills/{id}/shares/{share_id}', {
      params: { path: { id: skillID, share_id: shareID } },
      body: { expected_revision: expectedRevision },
    })),
  createPersonalAttachmentUpload: async (
    body: components['schemas']['PersonalAttachmentUploadRequest'], idempotencyKey = newIdempotencyKey(), serviceInstanceID?: string, actorID?: string,
  ) => unwrapApiResponse(await api.POST('/api/personal-data/uploads', {
    params: { header: { 'Idempotency-Key': idempotencyKey } }, body,
    headers: { ...(serviceInstanceID ? { 'X-Morde-Service-Instance-ID': serviceInstanceID } : {}), ...(actorID ? { 'X-Morde-Actor-ID': actorID } : {}) },
  })),
  putPersonalAttachmentChunk: async (uploadID: string, sequence: number, body: BodyInit, sha256: string, serviceInstanceID?: string, actorID?: string) => {
    const response = await requestFetch(`/api/personal-data/uploads/${encodeURIComponent(uploadID)}/chunks/${sequence}`, {
      method: 'PUT', headers: { 'Content-Type': 'application/octet-stream', 'X-Chunk-SHA256': sha256,
        ...(serviceInstanceID ? { 'X-Morde-Service-Instance-ID': serviceInstanceID } : {}), ...(actorID ? { 'X-Morde-Actor-ID': actorID } : {}) }, body,
    });
    if (!response.ok) await throwResponseError(response);
    return unwrapApiResponse(await response.json().then((data) => ({ data, response })));
  },
  commitPersonalAttachment: async (uploadID: string, idempotencyKey = newIdempotencyKey(), serviceInstanceID?: string, actorID?: string) => unwrapApiResponse(await api.POST('/api/personal-data/uploads/{upload_id}/commit', {
    params: { path: { upload_id: uploadID }, header: { 'Idempotency-Key': idempotencyKey } },
    headers: { ...(serviceInstanceID ? { 'X-Morde-Service-Instance-ID': serviceInstanceID } : {}), ...(actorID ? { 'X-Morde-Actor-ID': actorID } : {}) },
  })),
  cancelPersonalAttachmentUpload: async (uploadID: string, serviceInstanceID?: string, actorID?: string) => {
    const identity = personalIdentityHeaders(serviceInstanceID, actorID);
    return unwrapApiResponse(await api.DELETE('/api/personal-data/uploads/{upload_id}', {
      params: { path: { upload_id: uploadID }, ...(Object.keys(identity).length ? { header: identity } : {}) },
    }));
  },
  personalAttachment: async (attachmentID: string): Promise<Blob> => {
    const response = await requestFetch(`/api/personal-data/attachments/${encodeURIComponent(attachmentID)}`);
    if (!response.ok) await throwResponseError(response);
    return response.blob();
  },
  previewPersonalOfficeText: async (file: Blob, mediaType: string): Promise<string> => {
    const supported = new Set([
      'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
      'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
      'application/vnd.openxmlformats-officedocument.presentationml.presentation',
    ]);
    if (!supported.has(mediaType)) throw new Error('仅支持预览 DOCX、XLSX 或 PPTX 文档。');
    const response = await requestFetch('/api/personal-data/office-preview', {
      method: 'POST', headers: { 'Content-Type': mediaType }, body: file,
    });
    if (!response.ok) await throwResponseError(response);
    const value: unknown = await response.json();
    if (!value || typeof value !== 'object' || !('text' in value) || typeof value.text !== 'string') {
      throw new Error('Office 文本预览响应格式无效。');
    }
    return value.text;
  },
  goals: async (cursor?: string) => unwrapApiResponse(await api.GET('/api/goals', {
    params: { query: { limit: 100, ...(cursor ? { cursor } : {}) } },
  })),
  createGoal: async (body: components['schemas']['GoalCreateRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/goals', {
    params: { header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  getGoal: async (id: string) => unwrapApiResponse(await api.GET('/api/goals/{id}', { params: { path: { id } } })),
  updateGoal: async (id: string, body: components['schemas']['GoalMutationRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.PATCH('/api/goals/{id}', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  deleteGoal: async (id: string, body: components['schemas']['GoalDeleteRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.DELETE('/api/goals/{id}', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  schedules: async (query: NonNullable<operations['listSchedules']['parameters']['query']> = {}) => unwrapApiResponse(await api.GET('/api/schedules', {
    params: { query: { limit: 100, ...query } },
  })),
  createSchedule: async (body: components['schemas']['ScheduleCreateRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/schedules', {
    params: { header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  getSchedule: async (id: string) => unwrapApiResponse(await api.GET('/api/schedules/{id}', { params: { path: { id } } })),
  updateSchedule: async (id: string, body: components['schemas']['ScheduleUpdateRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.PUT('/api/schedules/{id}', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  scheduleAction: async (id: string, body: components['schemas']['ScheduleActionRequest'], idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/schedules/{id}/actions', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body,
  })),
  scheduleRuns: async (id: string, query: NonNullable<operations['listScheduleRuns']['parameters']['query']> = {}) => unwrapApiResponse(await api.GET('/api/schedules/{id}/runs', {
    params: { path: { id }, query: { limit: 100, ...query } },
  })),
  eventTriggers: async () => unwrapApiResponse(await api.GET('/api/event-triggers')),
  createEventTrigger: async (body: components['schemas']['CreateEventTriggerRequest'], idempotencyKey = newIdempotencyKey()) =>
    unwrapApiResponse(await api.POST('/api/event-triggers', { params: { header: { 'Idempotency-Key': idempotencyKey } }, body })),
  updateEventTrigger: async (id: string, body: components['schemas']['UpdateEventTriggerRequest']) =>
    unwrapApiResponse(await api.PATCH('/api/event-triggers/{id}', { params: { path: { id } }, body })),
  eventTriggerAction: async (id: string, body: components['schemas']['EventTriggerActionRequest']) =>
    unwrapApiResponse(await api.POST('/api/event-triggers/{id}/actions', { params: { path: { id } }, body })),
  eventTriggerDeliveries: async (id: string, limit = 50) => unwrapApiResponse(await api.GET('/api/event-triggers/{id}/deliveries', {
    params: { path: { id }, query: { limit } },
  })),
  monitors: async (query: NonNullable<operations['listMonitors']['parameters']['query']> = {}) =>
    unwrapApiResponse(await api.GET('/api/monitors', { params: { query: { limit: 100, ...query } } })),
  createMonitor: async (body: components['schemas']['CreateMonitorRequest'], idempotencyKey = newIdempotencyKey()) =>
    unwrapApiResponse(await api.POST('/api/monitors', { params: { header: { 'Idempotency-Key': idempotencyKey } }, body })),
  monitorAction: async (id: string, body: components['schemas']['MonitorControlRequest'], idempotencyKey = newIdempotencyKey()) =>
    unwrapApiResponse(await api.POST('/api/monitors/{id}/actions', { params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body })),
  monitorObservations: async (id: string, limit = 50) => unwrapApiResponse(await api.GET('/api/monitors/{id}/observations', {
    params: { path: { id }, query: { limit } },
  })),
  modelConnections: async () => unwrapApiResponse(await api.GET('/api/model-connections')),
  createModelConnection: async (body: components['schemas']['CreateModelConnectionRequest']) => unwrapApiResponse(await api.POST('/api/model-connections', { body })),
  updateModelConnection: async (id: string, body: operations['updateModelConnection']['requestBody']['content']['application/json']) => unwrapApiResponse(await api.PUT('/api/model-connections/{id}', { params: { path: { id } }, body })),
  deleteModelConnection: async (id: string) => unwrapApiResponse(await api.DELETE('/api/model-connections/{id}', { params: { path: { id } } })),
  mcpConnectors: async () => unwrapApiResponse(await api.GET('/api/mcp/connectors')),
  createMCPConnector: async (body: components['schemas']['CreateMCPConnectorRequest']) => unwrapApiResponse(await api.POST('/api/mcp/connectors', { body })),
  beginMCPConnectorOAuth: async (id: string, body: components['schemas']['BeginMCPConnectorOAuthRequest']) => unwrapApiResponse(await api.POST('/api/mcp/connectors/{id}/oauth/authorize', { params: { path: { id } }, body })),
  updateMCPConnector: async (id: string, body: components['schemas']['UpdateMCPConnectorRequest']) => unwrapApiResponse(await api.PUT('/api/mcp/connectors/{id}', { params: { path: { id } }, body })),
  rotateMCPConnectorCredential: async (id: string, body: components['schemas']['RotateMCPConnectorCredentialRequest']) => unwrapApiResponse(await api.PUT('/api/mcp/connectors/{id}/credential', { params: { path: { id } }, body })),
  setMCPConnectorEnabled: async (id: string, body: operations['setMCPConnectorEnabled']['requestBody']['content']['application/json']) => unwrapApiResponse(await api.PUT('/api/mcp/connectors/{id}/enabled', { params: { path: { id } }, body })),
  deleteMCPConnector: async (id: string, expectedRevision: number) => unwrapApiResponse(await api.DELETE('/api/mcp/connectors/{id}', { params: { path: { id }, query: { expected_revision: expectedRevision } } })),
  checkModelConnection: async (id: string, idempotencyKey = newIdempotencyKey()) => {
    const text = unwrapApiResponse(await api.POST('/api/model-connections/{id}/check', {
      params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body: { capability: 'text' },
    }));
    try {
      const tools = unwrapApiResponse(await api.POST('/api/model-connections/{id}/check', {
        params: { path: { id }, header: { 'Idempotency-Key': newIdempotencyKey() } }, body: { capability: 'tools' },
      }));
      return { ...tools, text: text.text };
    } catch {
      return { ...text, tools: false };
    }
  },
  checkModelTextStreaming: async (id: string, idempotencyKey = newIdempotencyKey()) => unwrapApiResponse(await api.POST('/api/model-connections/{id}/check', {
    params: { path: { id }, header: { 'Idempotency-Key': idempotencyKey } }, body: { capability: 'text_stream' },
  })),
  adminOverview: async () => unwrapApiResponse(await api.GET('/api/admin/overview')),
  adminModelConnections: async () => unwrapApiResponse(await api.GET('/api/admin/model-connections')),
  adminUsage: async (days: 7 | 30 | 90) => unwrapApiResponse(await api.GET('/api/admin/usage', { params: { query: { days } } })),
  adminObservabilityOverview: async () => unwrapApiResponse(await api.GET('/api/admin/observability/overview', { cache: 'no-store' })),
  adminObservabilityTraces: async (query: NonNullable<operations['listAdminObservabilityTraces']['parameters']['query']>) =>
    unwrapApiResponse(await api.GET('/api/admin/observability/traces', { params: { query }, cache: 'no-store' })),
  adminObservabilityTrace: async (traceID: string) => unwrapApiResponse(await api.GET('/api/admin/observability/traces/{trace_id}', { params: { path: { trace_id: traceID } }, cache: 'no-store' })),
  adminObservabilityEvents: async (traceID: string, query: NonNullable<operations['listAdminObservabilityTraceEvents']['parameters']['query']>) =>
    unwrapApiResponse(await api.GET('/api/admin/observability/traces/{trace_id}/events', { params: { path: { trace_id: traceID }, query }, cache: 'no-store' })),
  adminObservabilityLogs: async (traceID: string, query: NonNullable<operations['listAdminObservabilityTraceLogs']['parameters']['query']>) =>
    unwrapApiResponse(await api.GET('/api/admin/observability/traces/{trace_id}/logs', { params: { path: { trace_id: traceID }, query }, cache: 'no-store' })),
  adminQuality: async (days: 7 | 30 | 90 = 7) => unwrapApiResponse(await api.GET('/api/admin/quality', { params: { query: { days } } })),
  createBlindEvaluationBatch: async (body: operations['createBlindEvaluationBatch']['requestBody']['content']['application/json']) =>
    unwrapApiResponse(await api.POST('/api/admin/evaluation-batches', { body })),
  blindEvaluationPanel: async (packID: string) => unwrapApiResponse(await api.GET('/api/admin/evaluation-batches/{pack_id}', { params: { path: { pack_id: packID } } })),
  blindEvaluationMapping: async (packID: string) => unwrapApiResponse(await api.GET('/api/admin/evaluation-batches/{pack_id}/mapping', { params: { path: { pack_id: packID } } })),
  blindEvaluationManifests: async (packID: string) => unwrapApiResponse(await api.GET('/api/admin/evaluation-batches/{pack_id}/manifests', { params: { path: { pack_id: packID } } })),
  blindReviewBundle: async (packID: string) => unwrapApiResponse(await api.GET('/api/evaluation-batches/{pack_id}/review', { params: { path: { pack_id: packID } } })),
  submitBlindReview: async (packID: string, body: operations['submitBlindReview']['requestBody']['content']['application/json']) =>
    unwrapApiResponse(await api.POST('/api/evaluation-batches/{pack_id}/reviews', { params: { path: { pack_id: packID } }, body })),
  blindArbitrationBundle: async (packID: string) => unwrapApiResponse(await api.GET('/api/evaluation-batches/{pack_id}/arbitration', { params: { path: { pack_id: packID } } })),
  submitBlindArbitration: async (packID: string, body: operations['submitBlindArbitration']['requestBody']['content']['application/json']) =>
    unwrapApiResponse(await api.POST('/api/evaluation-batches/{pack_id}/arbitrations', { params: { path: { pack_id: packID } }, body })),
  adminControls: async () => unwrapApiResponse(await api.GET('/api/admin/controls')),
  adminSettings: async () => unwrapApiResponse(await api.GET('/api/admin/settings')),
  updateAdminModelBudgetDefault: async (body: components['schemas']['UpdateAdminModelBudgetDefaultRequest']) => unwrapApiResponse(await api.PUT('/api/admin/settings/model-budget-default', { body })),
  updateAdminModelDefault: async (body: components['schemas']['UpdateAdminModelDefaultRequest']) => unwrapApiResponse(await api.PUT('/api/admin/settings/model-default', { body })),
  publicNudges: async () => unwrapApiResponse(await api.GET('/api/nudges')),
  createAdminControlRule: async (body: components['schemas']['CreateAdminControlRuleRequest']) => unwrapApiResponse(await api.POST('/api/admin/controls/rules', { body })),
  updateAdminControlRule: async (id: number, body: operations['updateAdminControlRule']['requestBody']['content']['application/json']) => unwrapApiResponse(await api.PUT('/api/admin/controls/rules/{id}', { params: { path: { id } }, body })),
  deleteAdminControlRule: async (id: number, expectedVersion: number) => unwrapApiResponse(await api.DELETE('/api/admin/controls/rules/{id}', { params: { path: { id }, query: { expected_version: expectedVersion } } })),
  evaluateAdminControls: async () => unwrapApiResponse(await api.POST('/api/admin/controls/evaluate')),
  adminControlNotifyTest: async () => unwrapApiResponse(await api.POST('/api/admin/controls/notify-test')),
  adminRecordSettings: async (id: string) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/record-settings', { params: { path: { id } } })),
  adminRecordAccess: async (id: string) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/record-access', { params: { path: { id } } })),
  updateRecordQuota: async (id: string, body: components['schemas']['SetAdminRecordQuotaRequest']) => unwrapApiResponse(await api.PUT('/api/admin/users/{id}/record-quota', { params: { path: { id } }, body })),
  updateRecordGrant: async (id: string, body: components['schemas']['SetAdminRecordGrantRequest']) => unwrapApiResponse(await api.PUT('/api/admin/users/{id}/record-grants', { params: { path: { id } }, body })),
  adminRecords: async (id: string, query: NonNullable<operations['listAdminUserRecords']['parameters']['query']> = {}) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/records', { params: { path: { id }, query } })),
  adminRecord: async (id: string, recordID: string) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/records/{record_id}', { params: { path: { id, record_id: recordID } } })),
  adminRecordAttachments: async (id: string, recordID: string) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/records/{record_id}/attachments', { params: { path: { id, record_id: recordID } } })),
  adminRecordAttachment: async (id: string, recordID: string, attachmentID: string): Promise<Blob> => {
    const path = `/api/admin/users/${encodeURIComponent(id)}/records/${encodeURIComponent(recordID)}/attachments/${encodeURIComponent(attachmentID)}`;
    const response = await requestFetch(path);
    if (!response.ok) await throwResponseError(response);
    return response.blob();
  },
  adminRecordExport: async (id: string, recordID: string): Promise<Blob> => {
    const path = `/api/admin/users/${encodeURIComponent(id)}/records/${encodeURIComponent(recordID)}/export`;
    const response = await requestFetch(path);
    if (!response.ok) await throwResponseError(response);
    return response.blob();
  },
  deleteAdminRecord: async (id: string, recordID: string) => unwrapApiResponse(await api.DELETE('/api/admin/users/{id}/records/{record_id}', { params: { path: { id, record_id: recordID } } })),
  adminStats: async () => unwrapApiResponse(await api.GET('/api/admin/stats')),
  adminHosts: async () => unwrapApiResponse(await api.GET('/api/admin/hosts')),
  adminHostResources: async (id: string) => unwrapApiResponse(await api.GET('/api/admin/hosts/{id}/resources', { params: { path: { id } } })),
  updateAdminHostResources: async (id: string, body: components['schemas']['UpdateAdminHostResourcesRequest']) => unwrapApiResponse(await api.PATCH('/api/admin/hosts/{id}/resources', { params: { path: { id } }, body })),
  adminRecoverHost: async (id: string, body: components['schemas']['AdminHostRecoveryRequest']) => unwrapApiResponse(await api.POST('/api/admin/hosts/{id}/recovery', { params: { path: { id } }, body })),
  adminWorkspaces: async (cursor?: string) => unwrapApiResponse(await api.GET('/api/admin/workspaces', {
    params: { query: { limit: 50, ...(cursor ? { cursor } : {}) } },
  })),
  adminWorkspace: async (id: string) => unwrapApiResponse(await api.GET('/api/admin/workspaces/{id}', { params: { path: { id } } })),
  adminUsers: async (status?: components['schemas']['AccountStatus'], offset = 0) => unwrapApiResponse(await api.GET('/api/admin/users', {
    params: { query: { limit: 50, offset, ...(status ? { status } : {}) } },
  })),
  adminUser: async (id: string) => unwrapApiResponse(await api.GET('/api/admin/users/{id}', { params: { path: { id } } })),
  adminUserInstallations: async (id: string, offset = 0) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/installations', { params: { path: { id }, query: { limit: 25, offset } } })),
  adminUserAuthorizations: async (id: string, offset = 0) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/authorizations', { params: { path: { id }, query: { limit: 25, offset } } })),
  adminUserModelCalls: async (id: string, offset = 0) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/model-usage/ledger', { params: { path: { id }, query: { limit: 25, offset } } })),
  updateUser: async (id: string, body: components['schemas']['UpdateUserRequest']) => unwrapApiResponse(await api.PATCH('/api/admin/users/{id}', { params: { path: { id } }, body })),
  resetAdminUserPassword: async (id: string, body: components['schemas']['AdminResetUserPasswordRequest']) => unwrapApiResponse(await api.POST('/api/admin/users/{id}/password', { params: { path: { id } }, body })),
  adminUnknownModelUsage: async (ownerID: string) => unwrapApiResponse(await api.GET('/api/admin/model-usage/unknown', {
    params: { query: { owner_id: ownerID, limit: 100 } },
  })),
  reconcileModelUsage: async (body: operations['reconcileUnknownModelUsage']['requestBody']['content']['application/json']) => unwrapApiResponse(await api.POST('/api/admin/model-usage/reconcile', { body })),
  adminModelAccountBudget: async (id: string) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/model-usage-budget', { params: { path: { id } } })),
  setAdminModelAccountBudget: async (id: string, body: operations['setModelAccountBudget']['requestBody']['content']['application/json']) => unwrapApiResponse(await api.PUT('/api/admin/users/{id}/model-usage-budget', { params: { path: { id } }, body })),
  adminPersonalDataQuota: async (id: string) => unwrapApiResponse(await api.GET('/api/admin/users/{id}/personal-data-quota', { params: { path: { id } } })),
  setAdminPersonalDataQuota: async (id: string, body: operations['setAdminPersonalDataQuota']['requestBody']['content']['application/json']) => unwrapApiResponse(await api.PATCH('/api/admin/users/{id}/personal-data-quota', { params: { path: { id } }, body })),
  capacity: async () => unwrapApiResponse(await api.GET('/api/admin/capacity')),
  audit: async (params: URLSearchParams) => {
    const query: AuditQuery = {};
    for (const name of ['actor', 'action', 'target', 'since'] as const) {
      const value = params.get(name);
      if (value !== null) query[name] = value;
    }
    const limit = params.get('limit');
    if (limit !== null) query.limit = Number(limit);
    return unwrapApiResponse(await api.GET('/api/admin/audit', { params: { query } }));
  },
};

export function newIdempotencyKey(): string {
  return globalThis.crypto?.randomUUID?.() ?? `${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

function syncBlockPath(id: string, sessionId: string, digest: string): string {
  return `/api/workspaces/${encodeURIComponent(id)}/sync-sessions/${encodeURIComponent(sessionId)}/blocks/${encodeURIComponent(digest)}`;
}

async function throwResponseError(response: Response): Promise<never> {
  const error = await response.json().catch(() => ({}));
  unwrapApiResponse({ response, error });
  throw new Error('unreachable API error handling');
}

export function errorDetails(error: unknown): { code?: string; message: string; retryAfter?: string } {
  const value = error instanceof Error ? error as Error & { code?: string; retryAfter?: string | number } : undefined;
  const retryAfter = value?.retryAfter === undefined ? undefined : String(value.retryAfter);
  return { code: value?.code, message: errorMessage(error), retryAfter };
}

export function enterHostInNewTab(id: string, target?: 'desktop' | 'terminal' | 'workspace'): void {
  const destination = new URL(`/host-entry/${encodeURIComponent(id)}`, window.location.origin);
  if (target) destination.searchParams.set('target', target);
  const tab = window.open(destination.href, '_blank');
  if (!tab) throw new Error('浏览器阻止了新窗口，请允许弹窗后重试。');
  tab.opener = null;
}
