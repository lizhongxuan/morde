import { onlineManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { StrictMode } from 'react';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { http, HttpResponse } from 'msw';
import { setupServer } from 'msw/node';
import userEvent from '@testing-library/user-event';
import { readFileSync } from 'node:fs';
import { webcrypto } from 'node:crypto';
import { resolve } from 'node:path';
import { MemoryRouter, useNavigate } from 'react-router';
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '../api/client';
import { portalApi } from '../app/api';
import type { components } from '../api/schema';
import { processingRetryKey } from '../app/message-processing-retry';
import { messageOutbox, messageOutboxScope } from '../app/message-outbox';
import type { PendingConversationMessage } from '../app/message-outbox';
import { messageVariantOutbox } from '../app/message-variant-outbox';
import type { PendingMessageVariantOperation } from '../app/message-variant-outbox';
import { submitTaskApprovalMcpAppDecision, taskApprovalMcpAppDriver } from '../components/TaskApprovalMcpApp.test-utils';
import * as messageVariantAPI from '../app/message-variants';
import type { ConversationTurnGate, MainConversation, TaskActivityRecord } from '../app/api';
import { ToastNoticeCenter, ToastProvider } from '../app/toast';
import { Assistant, assistantMainConversationCacheKey, assistantRecentConversationKey, mergeTaskAssistantMessage, resolveTaskObservationURL } from './Assistant';
import { assistantComposerDraftScope, assistantDraftStorage } from './assistant-drafts';
import type { AssistantComposerDraft } from './assistant-drafts';

const authUser = vi.hoisted(() => ({ id: 'u1234567', name: 'Alice', role: 'user' }));
vi.mock('../app/auth', () => ({ useAuth: () => ({ user: authUser }) }));
const pdfMock = vi.hoisted(() => ({ getDocument: vi.fn() }));
vi.mock('pdfjs-dist', () => ({ GlobalWorkerOptions: { workerSrc: '' }, getDocument: pdfMock.getDocument }));
const tesseractMock = vi.hoisted(() => ({ createWorker: vi.fn() }));
vi.mock('tesseract.js', () => ({ createWorker: tesseractMock.createWorker, OEM: { LSTM_ONLY: 1 } }));

const timestamp = '2026-10-22T08:00:00.000Z';
type ConversationMessage = Awaited<ReturnType<typeof portalApi.conversationMessages>>['items'][number];
type Conversation = Awaited<ReturnType<typeof portalApi.conversations>>['items'][number];
type Task = Awaited<ReturnType<typeof portalApi.task>>;
type TaskSummary = components['schemas']['TaskSummary'];
type AcceptConversationMessageRequest = components['schemas']['AcceptConversationMessageRequest'];
const unknownApprovalDisclosures: components['schemas']['TaskApprovalDisclosures'] = {
  risk: { state: 'unknown', summary: null },
  this_cost: { state: 'unknown', basis: null, amount_micros: null, currency: null },
  cumulative_cost: { state: 'unknown', basis: null, amount_micros: null, currency: null },
  alternatives: { state: 'unknown', options: [] },
  revocation: { state: 'unknown', summary: null },
};
const clientContract = JSON.parse(readFileSync(
  resolve(process.cwd(), '../../server/openapi/fixtures/morde-client-v1.json'), 'utf8',
)) as {
  capabilities: Record<'unsupported' | 'queued_task_api' | 'cloud_execution' | 'unsupported_version',
    Awaited<ReturnType<typeof portalApi.capabilities>>>;
};
const model = {
  id: 'p1234567', name: '团队模型', base_url: 'https://models.example.test/v1', model_name: 'morde-test', context_window_tokens: null,
  context_window_override_tokens: null, context_window_source: 'unknown', context_window_resolved_at: null, context_window_catalog_version: null,
  shared: true, has_api_key: true,
  capabilities: { text: true, tools: true, vision: false, text_stream: false }, checked_at: timestamp, created_at: timestamp, updated_at: timestamp,
} satisfies Awaited<ReturnType<typeof portalApi.modelConnections>>['items'][number];
const mcpConnector = {
  id: 'k1234567', name: '日历工具', endpoint_url: 'https://mcp.example.test/mcp', enabled: true,
  has_credential: true, credential_version: 1, revision: 2, created_at: timestamp, updated_at: timestamp,
} satisfies Awaited<ReturnType<typeof portalApi.mcpConnectors>>['items'][number];
type AvailableModels = Awaited<ReturnType<typeof portalApi.availableModels>>;
const defaultAvailableModels: AvailableModels = {
  items: [{ id: model.id, name: model.name, model_name: model.model_name, capabilities: model.capabilities }],
  configuration_status: 'configured',
  default_model_configured: true,
  default_model_id: model.id,
};
let availableModelsResponse = defaultAvailableModels;
const server = setupServer(http.get('*/api/available-models', () => HttpResponse.json(availableModelsResponse)));
type TaskEventStreamMock = {
  url: string;
  request: Request;
  closed: boolean;
  send: (type: string, value: unknown) => void;
  finish: () => void;
};
let taskEventStreams: TaskEventStreamMock[] = [];
function installTaskEventStreamFetch() {
  const fallbackFetch = globalThis.fetch;
  const encoder = new TextEncoder();
  vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => {
    const rawURL = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    const parsedURL = new URL(rawURL, window.location.origin);
    if (parsedURL.pathname !== '/api/tasks/events/stream' && !/^\/api\/tasks\/[^/]+\/events$/.test(parsedURL.pathname)) {
      return fallbackFetch(input, init);
    }
    const request = new Request(parsedURL, init);
    let streamController: ReadableStreamDefaultController<Uint8Array> | undefined;
    const stream: TaskEventStreamMock = {
      url: `${parsedURL.pathname}${parsedURL.search}`, request, closed: false,
      send(type, value) {
        if (!stream.closed) streamController?.enqueue(encoder.encode(`event: ${type}\ndata: ${JSON.stringify(value)}\n\n`));
      },
      finish() {
        if (stream.closed) return;
        stream.closed = true;
        streamController?.close();
      },
    };
    taskEventStreams.push(stream);
    return Promise.resolve(new Response(new ReadableStream<Uint8Array>({
      start(controller) { streamController = controller; },
      cancel() { stream.closed = true; },
    }), { headers: { 'Content-Type': 'text/event-stream', 'X-Trace-Id': 'e'.repeat(32) } }));
  });
}
function taskEventStreamURL(stream: TaskEventStreamMock): URL {
  return new URL(stream.url, window.location.origin);
}
function taskEventStreamIDs(stream: TaskEventStreamMock): string[] {
  return (taskEventStreamURL(stream).searchParams.get('ids') ?? '').split(',').filter(Boolean);
}
function taskEventStreamAfter(stream: TaskEventStreamMock): Record<string, number> {
  return JSON.parse(taskEventStreamURL(stream).searchParams.get('after') ?? '{}') as Record<string, number>;
}
const otherModel = { ...model, id: 'p7654321', name: '备用模型' };
const targetHost: Awaited<ReturnType<typeof portalApi.hosts>>['items'][number] = {
  id: 'h1234567', name: '测试电脑', owner_id: 'u1234567', template_id: 'std', isolation: 'container', state: 'running', state_reason: '',
  runtime_generation: 1, control_version: 2, control_state: 'ai', url: 'https://h1234567.hosts.test',
  workspaces: [{ workspace: { id: 'w1234567', name: '项目工作区', revision: 5, used_bytes: 20, state: 'ready' },
    directory: 'projects/w1234567', state: 'active', binding_version: 1, desired_revision: 5, applied_revision: 5, sync_state: 'healthy', sync_conflicts: [] }],
  resources: { cpu_milli: 500, mem_mib: 1024, cpu_limit_milli: 1000, mem_limit_mib: 2048 },
  expires_at: null, last_active_at: null, created_at: timestamp,
};
const conversation = { id: 'c1234567', scope: 'personal' as const, is_main: true, title: '你好', created_at: timestamp, updated_at: timestamp };
const message = { id: 'm1234567', conversation_id: conversation.id, sequence: 1, role: 'user' as const, content: '你好', task_id: 'q1234567', delivery_status: 'applied' as const, agent_acknowledged: false, created_at: timestamp };
const reply = { id: 'm7654321', conversation_id: conversation.id, sequence: 2, role: 'assistant' as const, content: '你好！', task_id: 'q1234567', delivery_status: 'applied' as const, agent_acknowledged: false, created_at: timestamp };
const task = {
  id: 'q1234567', owner_id: 'u1234567', initiator_id: 'u1234567', execution_location: 'server' as const, conversation_id: conversation.id,
  model_id: model.id, objective: message.content, status: 'completed' as const, queue_priority: 'normal' as const, event_sequence: 0, current_step: null,
  step_count: 0, completed_step_count: 0,
  budget: { active_seconds: 600, tool_calls: 10, model_tokens: 1000 }, usage: { active_seconds: 2, tool_calls: 0, model_tokens: 12 },
  dependencies: [], child_jobs: [], result_review: null, attention: null,
  created_at: timestamp, updated_at: timestamp, result: reply.content, waiting_reason: null, steps: [], batch_items: [],
  artifacts: [], pending_request: null, clarification_request: null, stop_request: null, assistant_message: null, finished_at: timestamp,
} satisfies Awaited<ReturnType<typeof portalApi.task>>;
// Older server snapshots predate the required K2 projection fields.
function asLegacyTask(value: Task): Task {
  const legacy: Record<string, unknown> = { ...value };
  delete legacy.dependencies;
  delete legacy.child_jobs;
  delete legacy.result_review;
  delete legacy.attention;
  return legacy as unknown as Task;
}
let acceptedMessageSequence = 0;
let assistantDraftRecords = new Map<string, AssistantComposerDraft>();

function acceptedReceipt(conversationID: string, body: AcceptConversationMessageRequest): Awaited<ReturnType<typeof portalApi.acceptConversationMessage>> {
  const sequence = ++acceptedMessageSequence;
  const submitted: ConversationMessage = {
    id: `m${String(sequence).padStart(7, '0')}`, conversation_id: conversationID,
    sequence: message.sequence + sequence, role: 'user', content: body.content,
    client_message_id: body.client_message_id, attachment_ids: [], routing_status: 'pending',
    delivery_status: 'pending', agent_acknowledged: false, created_at: timestamp,
  };
  return { message: submitted, replayed: false };
}

function renderPage(initialState: unknown = null, autoOpenErrors = true) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const view = render(<QueryClientProvider client={client}><ToastProvider><ToastNoticeCenter autoOpenErrors={autoOpenErrors} /><MemoryRouter initialEntries={[{ pathname: '/assistant', state: initialState }]}><Assistant /></MemoryRouter></ToastProvider></QueryClientProvider>);
  return { ...view, client };
}

function NavigateToIdea() {
  const navigate = useNavigate();
  return <button type="button" onClick={() => navigate('/assistant', { state: { ideaID: 'idea-1', ideaPrompt: 'Draft a project outline' } })}>带入灵感</button>;
}

async function findReadyComposer() {
  const composer = await screen.findByRole('textbox', { name: '消息内容' });
  await waitFor(() => expect(composer).toBeEnabled());
  return composer;
}

async function openTaskDynamics() {
  if (!document.querySelector('#assistant-task-panel')) {
    await userEvent.setup().click(await screen.findByRole('button', { name: '打开侧边栏' }));
  }
}

async function findTaskActivity(taskID: string) {
  await openTaskDynamics();
  const user = userEvent.setup();
  let card = document.querySelector<HTMLElement>(`#assistant-task-panel .task-panel-list:not([hidden]) .task-activity-card[data-task-id="${taskID}"]`);
  while (!card && document.querySelector<HTMLButtonElement>('.task-panel-detail-nav button')) {
    await user.click(document.querySelector<HTMLButtonElement>('.task-panel-detail-nav button')!);
    card = document.querySelector<HTMLElement>(`#assistant-task-panel .task-panel-list:not([hidden]) .task-activity-card[data-task-id="${taskID}"]`);
  }
  while (!card && document.querySelector<HTMLButtonElement>('#assistant-task-panel .task-panel-load-more')) {
    await user.click(document.querySelector<HTMLButtonElement>('#assistant-task-panel .task-panel-load-more')!);
    card = document.querySelector<HTMLElement>(`#assistant-task-panel .task-panel-list:not([hidden]) .task-activity-card[data-task-id="${taskID}"]`);
  }
  if (!card) throw new Error(`Task ${taskID} is not visible in Task Dynamics.`);
  await user.click(within(card).getByRole('button', { name: /查看任务：/ }));
  await waitFor(() => expect(document.querySelector('#assistant-task-panel .task-panel-detail')).not.toBeNull());
  return document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-detail')!;
}

function installTaskWorkEmptyStyle(): () => void {
  const stylesheet = readFileSync(resolve(process.cwd(), 'src/styles.css'), 'utf8');
  const rule = stylesheet.match(/\.assistant-page \.task-detail-work > \.task-work-empty:not\(:only-child\)\s*\{[^}]+\}/u)?.[0];
  if (!rule) throw new Error('task work empty-state rule not found');
  const style = document.createElement('style');
  style.textContent = rule;
  document.head.append(style);
  return () => style.remove();
}

function taskWithStepEvidence(value: Task): Task {
  const step = value.steps[0]!;
  const revision = value.current_revision ?? 1;
  return { ...value, current_revision: revision, desired_revision: revision,
    validation_detail: { task_revision: revision, event_sequence: value.event_sequence, result_sha256: 'd'.repeat(64),
      claims: [{ claim_id: 'claim-step', start_byte: 0, end_byte: 1,
        evidence_refs: [{ kind: 'action', id: step.id, task_revision: revision, sequence: step.sequence }] }] } };
}

type TaskRequirementRebaseDisposition = NonNullable<Task['requirement_rebase_review']>['dispositions'][number];
function taskWithRequirementRebase(dispositions: TaskRequirementRebaseDisposition[]): Task {
  const currentManifestDigest = 'b'.repeat(64);
  const plan: NonNullable<Task['plan']> = {
    task_revision: 4, revision: 3, goal: '按当前需求更新计划', cost_estimate_state: 'unknown', steps: [],
    requirement_manifest: { version: 1, obligations: [], digest: currentManifestDigest },
  };
  return { ...task, status: 'running', finished_at: null, result: null,
    current_revision: 4, desired_revision: 4, plan_event_sequence: 10, plan,
    requirement_rebase_review: { version: 1, current_task_revision: 4, current_plan_revision: 3, plan_event_sequence: 10,
      prior_task_revision: 3, prior_plan_revision: 2, prior_manifest_digest: 'a'.repeat(64),
      current_manifest_digest: currentManifestDigest, dispositions } };
}

function taskToolStep(id: string, sequence: number, overrides: Partial<Task['steps'][number]> = {}): Task['steps'][number] {
  return { summary_truncated: false, id, sequence, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
    title: 'Run cloud dsh MCP tool: morde_web_search',
    summary: 'The cloud dsh MCP tool completed and its result was saved.', created_at: timestamp,
    agent_id: 'main-agent', task_revision: 1, ...overrides };
}

function taskActivityRecord(id: string, overrides: Partial<TaskActivityRecord> = {}): TaskActivityRecord {
  return { id, agent_id: 'main-agent', display_name: 'MAIN', task_version: 1, type: 'reasoning',
    title: '模型判断', preview: '先核对任务要求。', status: 'recorded', content_state: 'available', created_at: timestamp,
    event_sequence: 1, event_index: 0, ...overrides };
}

function fileDragDataTransfer(files: File[], types = files.length ? ['Files'] : [], items: DataTransferItem[] = []): DataTransfer {
  return { files: files as unknown as FileList, types, items } as unknown as DataTransfer;
}

type CompleteTaskStepOutputPage = Extract<Awaited<ReturnType<typeof portalApi.taskStepOutputPage>>, { state: 'complete' }>;

function taskStepOutputPages(text: string, stream: 'stdout' | 'stderr' = 'stdout'): CompleteTaskStepOutputPage[] {
  const bytes = new TextEncoder().encode(text);
  if (!bytes.length) return [{ state: 'complete', stream, offset: 0, next_offset: 0, total_bytes: 0,
    source_bytes: 0, data: '', eof: true, complete: true }];
  const pages: CompleteTaskStepOutputPage[] = [];
  let offset = 0;
  while (offset < bytes.length) {
    let end = Math.min(bytes.length, offset + 16 * 1024);
    while (end > offset) {
      try { new TextDecoder('utf-8', { fatal: true }).decode(bytes.slice(offset, end)); break; }
      catch { end -= 1; }
    }
    if (end <= offset) throw new Error('Unable to split synthetic output at a UTF-8 boundary.');
    const data = new TextDecoder('utf-8', { fatal: true }).decode(bytes.slice(offset, end));
    pages.push({ state: 'complete', stream, offset, next_offset: end, total_bytes: bytes.byteLength,
      source_bytes: bytes.byteLength, data, eof: end === bytes.byteLength, complete: true });
    offset = end;
  }
  return pages;
}

function mockCommon(options: { conversations?: Conversation[]; messages?: ConversationMessage[]; mainConversation?: MainConversation; cloudTasks?: boolean; capabilities?: Awaited<ReturnType<typeof portalApi.capabilities>>; hosts?: typeof targetHost[]; tasks?: TaskSummary[]; defaultHostID?: string | null } = {}) {
  const standard = options.cloudTasks === false ? clientContract.capabilities.queued_task_api : clientContract.capabilities.cloud_execution;
  vi.spyOn(portalApi, 'capabilities').mockResolvedValue(options.capabilities ??
    { ...standard, supported_features: [...standard.supported_features, 'conversation_auto_routing_v1'] });
  vi.spyOn(portalApi, 'conversations').mockResolvedValue({ items: options.conversations ?? [], next_cursor: null });
  vi.spyOn(portalApi, 'conversation').mockResolvedValue(conversation);
  vi.spyOn(portalApi, 'mainConversation').mockResolvedValue(options.mainConversation ?? (options.conversations?.[0]
    ? { status: 'ready', conversation_id: options.conversations[0].id, version: 1 }
    : { status: 'selection_required', conversation_id: null, version: 0 }));
  vi.spyOn(portalApi, 'ensureMainConversation').mockResolvedValue({ status: 'ready', conversation_id: conversation.id, version: 1 });
  vi.spyOn(portalApi, 'setMainConversation').mockImplementation(async (conversationID) => ({ status: 'ready', conversation_id: conversationID, version: 2 }));
  vi.spyOn(portalApi, 'conversationMessages').mockResolvedValue({ items: options.messages ?? [], next_cursor: null });
  vi.spyOn(portalApi, 'conversationTurnGates').mockResolvedValue({ items: [] });
  vi.spyOn(portalApi, 'respondToConversationTurnGate').mockResolvedValue({
    gate_id: 'r1234567', version: 1, kind: 'clarification', status: 'answered', replayed: false,
  });
  vi.spyOn(portalApi, 'conversationMessageRetryEligibility').mockImplementation(async (_conversationID, messageID) => {
    const failed = options.messages?.find((item) => item.id === messageID);
    return failed?.routing_failure_reason === 'message_too_long'
      ? { retry_eligible: false, retry_reason: 'message_too_long' }
      : { retry_eligible: true, retry_reason: 'retry_available' };
  });
  vi.spyOn(portalApi, 'conversationPreview').mockResolvedValue({ items: [], next_cursor: null });
  vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
  vi.spyOn(portalApi, 'conversationTasks').mockResolvedValue({ items: [], next_cursor: null, pending_count: 0 });
  vi.spyOn(portalApi, 'taskApprovals').mockResolvedValue({ items: [], next_cursor: null, pending_count: 0 });
  vi.spyOn(portalApi, 'tasks').mockResolvedValue({ items: options.tasks ?? [], next_cursor: null });
  vi.spyOn(portalApi, 'task').mockImplementation(async (id) => ({ ...task, id }));
  vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (id, scope) => ({
    task_id: id, agent_id: 'agentID' in scope ? scope.agentID : null, scope: 'agentID' in scope ? 'agent' : 'unassigned',
    items: [], watermarks: [], watermark_cursor: 'synthetic-watermark', next_after_cursor: null,
    has_more_after: false, next_cursor: null,
  }));
  vi.spyOn(portalApi, 'taskActivityContentPage').mockRejectedValue(new ApiError({
    message: 'Activity content is unavailable', code: 'not_found', status: 404,
  }));
  vi.spyOn(portalApi, 'taskStepOutputPage').mockRejectedValue(new ApiError({
    message: 'Output is unavailable', code: 'not_found', status: 404,
  }));
  vi.spyOn(portalApi, 'modelConnections').mockResolvedValue({ items: [model, otherModel], configuration_status: 'configured' });
  vi.spyOn(portalApi, 'mcpConnectors').mockResolvedValue({ items: [] });
  vi.spyOn(portalApi, 'preferences').mockResolvedValue({ assistant_name: 'Morde', selected_model_id: model.id, default_host_id: options.defaultHostID ?? null, updated_at: timestamp });
  vi.spyOn(portalApi, 'hosts').mockResolvedValue({ items: options.hosts ?? [] });
  vi.spyOn(portalApi, 'hostControl').mockResolvedValue({ host_id: targetHost.id, control_state: 'ai', control_version: 2,
    control_actor_user_id: '', control_lease_expires_at: null, control_lease_active: false, control_lease_held_by_me: false, active_transition: null });
  vi.spyOn(portalApi, 'workspaces').mockResolvedValue({ items: [] });
  vi.spyOn(portalApi, 'sharedHosts').mockResolvedValue({ items: [] });
  vi.spyOn(portalApi, 'execution').mockResolvedValue({ owner_id: 'u1234567', state: 'enabled', epoch: 1, pending_task_count: 0,
    runtime: { state: 'running', runtime_id: 'rt1234567', runtime_generation: 1, max_concurrent_tasks: 4, active_task_count: 0 }, updated_at: timestamp });
}

function failedConversationMessage(overrides: Record<string, unknown> = {}): ConversationMessage {
  return { ...message, id: 'm2345678', sequence: 2, task_id: undefined, related_task_id: undefined, duplicate_of_message_id: undefined,
    actor_id: authUser.id, routing_status: 'failed', routing_failure_reason: 'model_unavailable', delivery_status: 'pending', ...overrides } as ConversationMessage;
}

describe('Assistant durable tasks', () => {
  beforeAll(() => {
    Object.defineProperty(Element.prototype, 'scrollIntoView', { configurable: true, value: vi.fn() });
    server.listen();
  });
  beforeEach(() => {
    taskEventStreams = [];
    installTaskEventStreamFetch();
    availableModelsResponse = defaultAvailableModels;
    acceptedMessageSequence = 0;
    tesseractMock.createWorker.mockReset();
    const values = new Map<string, PendingConversationMessage[]>();
    const variantValues = new Map<string, PendingMessageVariantOperation[]>();
    assistantDraftRecords = new Map();
    vi.spyOn(assistantDraftStorage, 'get').mockImplementation(async (scope, id) => assistantDraftRecords.get(`${scope}\u0000${id}`) ?? null);
    vi.spyOn(assistantDraftStorage, 'list').mockImplementation(async (scope) => [...assistantDraftRecords.entries()]
      .filter(([key]) => key.startsWith(`${scope}\u0000`)).map(([, draft]) => draft));
    vi.spyOn(assistantDraftStorage, 'put').mockImplementation(async (scope, draft) => { assistantDraftRecords.set(`${scope}\u0000${draft.id}`, draft); });
    vi.spyOn(assistantDraftStorage, 'remove').mockImplementation(async (scope, id) => { assistantDraftRecords.delete(`${scope}\u0000${id}`); });
    const orderings = new Map<string, { heads: Record<string, string>; aliases: Record<string, string> }>();
    vi.spyOn(messageOutbox, 'read').mockImplementation(async (scope) => values.get(scope) ?? []);
    vi.spyOn(messageOutbox, 'update').mockImplementation(async (scope, change) => {
      const ordering = orderings.get(scope) ?? { heads: {}, aliases: {} };
      const result = change(values.get(scope) ?? [], ordering);
      orderings.set(scope, ordering);
      values.set(scope, result);
      return result;
    });
    vi.spyOn(messageVariantOutbox, 'read').mockImplementation(async (scope) => variantValues.get(scope) ?? []);
    vi.spyOn(messageVariantOutbox, 'update').mockImplementation(async (scope, change) => {
      const result = change(variantValues.get(scope) ?? []);
      variantValues.set(scope, result);
      return result;
    });
  });
  afterEach(() => { cleanup(); server.resetHandlers(); localStorage.clear(); authUser.id = 'u1234567'; Reflect.deleteProperty(window, 'morde'); vi.restoreAllMocks(); vi.unstubAllGlobals(); });
  afterAll(() => server.close());

  it('binds personal and project turn-gate requests to the exact message and idempotency key', async () => {
    const requests: Request[] = [];
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = new Request(new URL(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url,
        window.location.origin), init);
      requests.push(request);
      if (request.method === 'GET') return Response.json({ items: [{ gate_id: 'r1234567', version: 2,
        kind: 'clarification', status: 'pending', question: '要使用哪个项目？' }] });
      return Response.json({ gate_id: 'r1234567', version: 2, kind: 'clarification', status: 'answered', replayed: false });
    });
    vi.stubGlobal('fetch', fetchMock);

    await expect(portalApi.conversationTurnGates('c1234567', 'm1234567')).resolves.toMatchObject({
      items: [{ gate_id: 'r1234567', version: 2, kind: 'clarification', status: 'pending', question: '要使用哪个项目？' }],
    });
    await portalApi.conversationTurnGates('c1234567', 'm1234567', 'j1234567');
    await expect(portalApi.respondToConversationTurnGate('c1234567', 'm1234567', 'r1234567', 2,
      '项目 A', 'turn-gate-answer-key', 'j1234567')).resolves.toMatchObject({ status: 'answered', replayed: false });

    expect(requests.map((request) => new URL(request.url).pathname)).toEqual([
      '/api/conversations/c1234567/messages/m1234567/turn-gates',
      '/api/projects/j1234567/conversations/c1234567/messages/m1234567/turn-gates',
      '/api/projects/j1234567/conversations/c1234567/messages/m1234567/turn-gates/r1234567/responses',
    ]);
    expect(requests[0]?.cache).toBe('no-store');
    expect(requests[2]?.headers.get('Idempotency-Key')).toBe('turn-gate-answer-key');
    expect(await requests[2]?.json()).toEqual({ version: 2, answer: '项目 A' });
  });

  it('requests identity-bound output pages with no-store caching and validates byte offsets', async () => {
    let request: Request | undefined;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      request = new Request(new URL(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url,
        window.location.origin), init);
      return Response.json({ state: 'complete', stream: 'stdout', offset: 3, next_offset: 6, total_bytes: 6,
        source_bytes: 6, data: '界', eof: true, complete: true });
    }));
    const controller = new AbortController();

    const page = await portalApi.taskStepOutputPage(task.id, 's1234567', 'stdout', 3, 'u1234567', 'service-test', controller.signal);

    expect(new URL(request!.url).pathname).toBe(`/api/tasks/${task.id}/steps/s1234567/output`);
    expect(new URL(request!.url).searchParams.get('stream')).toBe('stdout');
    expect(new URL(request!.url).searchParams.get('offset')).toBe('3');
    expect(request!.headers.get('X-Morde-Actor-ID')).toBe('u1234567');
    expect(request!.headers.get('X-Morde-Service-Instance-ID')).toBe('service-test');
    expect(request!.cache).toBe('no-store');
    expect(page).toMatchObject({ state: 'complete', offset: 3, next_offset: 6, data: '界', eof: true });
  });

  it('accepts data-free truncation states and rejects output data attached to them', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(Response.json({ stream: 'stdout', state: 'capacity_truncated', complete: false }))
      .mockResolvedValueOnce(Response.json({ stream: 'stdout', state: 'capacity_truncated', complete: false, data: 'must-not-escape' }));
    vi.stubGlobal('fetch', fetchMock);

    await expect(portalApi.taskStepOutputPage(task.id, 's1234567', 'stdout', 0, 'u1234567', 'service-test'))
      .resolves.toEqual({ stream: 'stdout', state: 'capacity_truncated', complete: false });
    await expect(portalApi.taskStepOutputPage(task.id, 's1234567', 'stdout', 0, 'u1234567', 'service-test'))
      .rejects.toThrow('完整输出状态响应格式无效');
  });

  it('sends the manual model recovery request with its revision fence and idempotency key', async () => {
    const requestBody = { expected_revision: 4, expected_event_sequence: 8 };
    let received: { id: string; key: string | null; body: unknown } | undefined;
    server.use(http.post('*/api/tasks/:id/model-recovery-retries', async ({ request, params }) => {
      received = { id: String(params.id), key: request.headers.get('Idempotency-Key'), body: await request.json() };
      return HttpResponse.json({ ...task, status: 'queued', current_revision: 4, event_sequence: 9 }, { status: 202 });
    }));

    const result = await portalApi.retryTaskModelRecovery(task.id, requestBody, 'manual-recovery-key');

    expect(received).toEqual({ id: task.id, key: 'manual-recovery-key', body: requestBody });
    expect(result).toMatchObject({ id: task.id, current_revision: 4, event_sequence: 9 });
  });

  it.each([
    ['web_search', 'running', '网页搜索 · 进行中'],
    ['web_read', 'succeeded', '网页读取 · 已完成'],
    ['web_search', 'failed', '网页搜索 · 失败'],
    ['web_read', 'unknown', '网页读取 · 状态待确认'],
    ['web_search', 'cancelled', '网页搜索 · 已取消'],
  ])('keeps %s tool activity with %s out of the message bubble', async (tool, status) => {
    const withActivity = { ...message, task_id: undefined, routing_status: 'routed',
      tool_activity: { tool, status, task_id: 'qhidden01' } } as unknown as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [withActivity] });
    renderPage();

    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(within(article!).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article!).queryByRole('button')).not.toBeInTheDocument();
    expect(article.closest('.chat-message-body')).not.toHaveTextContent(/网页搜索|网页读取/u);
    expect(document.querySelector('.task-activity-card[data-task-id="qhidden01"]')).toBeNull();
  });

  it('ignores unsupported tool activity and activity on assistant messages', async () => {
    const unsupported = { ...message, task_id: undefined, tool_activity: { tool: 'shell_exec', status: 'running' } } as unknown as ConversationMessage;
    const assistantActivity = { ...reply, tool_activity: { tool: 'web_search', status: 'running' } } as const;
    const invalidStatus = { ...message, id: 'm7654322', sequence: 3, task_id: undefined,
      tool_activity: { tool: 'web_search', status: 'future_status' } } as unknown as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [unsupported, assistantActivity, invalidStatus] });
    renderPage();

    await screen.findByRole('article', { name: 'Morde 的回复' });
    expect(screen.queryByText(/网页搜索|网页读取/)).not.toBeInTheDocument();
  });

  it('does not add transient web activity footnotes to a message when routing completes', async () => {
    const running = { ...message, task_id: undefined, routing_status: 'routed' as const,
      tool_activity: { tool: 'web_search', status: 'running' } } as const;
    const completed = { ...running, tool_activity: { tool: 'web_search', status: 'succeeded' } } as const;
    const standard = clientContract.capabilities.cloud_execution;
    mockCommon({ conversations: [conversation], messages: [running], capabilities: {
      ...standard, supported_features: [...standard.supported_features, 'conversation_auto_routing_v1', 'conversation_change_stream_v1'],
    } });
    const readMessages = vi.mocked(portalApi.conversationMessages).mockResolvedValueOnce({ items: [running], next_cursor: null })
      .mockResolvedValue({ items: [completed], next_cursor: null });
    renderPage();

    const article = await screen.findByRole('article', { name: '你的消息' });
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    await act(async () => { taskEventStreams[0]!.send('conversation.changed', {}); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await waitFor(() => expect(readMessages).toHaveBeenCalledTimes(2));
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
    expect(article.closest('.chat-message-body')).not.toHaveTextContent(/网页搜索/u);
  });

  it('grows the composer to six lines and scrolls longer drafts', async () => {
    vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} });
    vi.spyOn(HTMLTextAreaElement.prototype, 'scrollHeight', 'get').mockImplementation(function (this: HTMLTextAreaElement) {
      return Math.max(48, this.value.split('\n').length * 24);
    });
    mockCommon({ conversations: [conversation] });
    renderPage();

    const composer = await screen.findByRole('textbox', { name: '消息内容' });
    expect(composer).toHaveStyle({ height: '48px' });
    fireEvent.change(composer, { target: { value: '第一行\n第二行\n第三行' } });
    expect(composer).toHaveStyle({ height: '72px', overflowY: 'hidden' });
    fireEvent.change(composer, { target: { value: Array.from({ length: 8 }, (_, index) => `第${index + 1}行`).join('\n') } });
    expect(composer).toHaveStyle({ height: '144px', overflowY: 'auto' });
    fireEvent.change(composer, { target: { value: '' } });
    expect(composer).toHaveStyle({ height: '48px', overflowY: 'hidden' });
  });

  it('keeps conversation and model actions in their respective chat panels', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    renderPage();

    expect(await screen.findByRole('button', { name: '打开侧边栏' })).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('任务动态')).not.toBeInTheDocument();
    expect(document.querySelector(`#assistant-task-panel .task-activity[data-task-id="${task.id}"]`)).not.toBeInTheDocument();
    const sidebar = await screen.findByRole('complementary', { name: '对话' });
    expect(within(sidebar).getByRole('button', { name: '新建旁聊' })).toBeEnabled();
    expect(within(sidebar).queryByRole('button', { name: '＋ 新对话' })).not.toBeInTheDocument();
    const composer = screen.getByRole('region', { name: '发送对话消息' });
    expect(within(composer).queryByLabelText('选择目标电脑')).not.toBeInTheDocument();
    expect(within(composer).queryByLabelText('选择目标 Workspace')).not.toBeInTheDocument();
    expect(within(composer).getByLabelText('选择 AI 模型')).toBeInTheDocument();
    expect(within(composer).getByLabelText('消息内容')).toBeInTheDocument();
    expect(composer.querySelector('form')).toBeInTheDocument();
  });

  it('keeps queued task dynamics free of task-level controls', async () => {
    const queuedTask = { ...task, status: 'queued' as const, queue_priority: 'normal' as const,
      event_sequence: 4, result: null, finished_at: null };
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [queuedTask], next_cursor: null, pending_count: 0 });
    vi.spyOn(portalApi, 'task').mockResolvedValue(queuedTask);
    const action = vi.spyOn(portalApi, 'taskAction');
    renderPage();

    const detail = await findTaskActivity(queuedTask.id);
    expect(within(detail).queryByLabelText('任务优先级')).not.toBeInTheDocument();
    expect(within(detail).queryByRole('button', { name: /置顶|普通|后台/u })).not.toBeInTheDocument();
    expect(action).not.toHaveBeenCalled();
  });

  it('shows the welcome state when the persisted main conversation has no messages', async () => {
    mockCommon({ conversations: [conversation], mainConversation: { status: 'ready', conversation_id: conversation.id, version: 1 } });
    renderPage();

    await screen.findByRole('heading', { name: '主会话' });
    expect(await screen.findByRole('heading', { name: '今天想聊些什么？' })).toBeInTheDocument();
    expect(document.querySelector('.conversation-view')).toHaveClass('conversation-view-welcome');
    expect(screen.getByRole('textbox', { name: '消息内容' })).toBeEnabled();
  });

  it('switches immutable message versions while retaining later turns, draft text, and scroll position', async () => {
    const originalUser = { ...message, id: 'mroot001', sequence: 1, content: '原始提示' } as ConversationMessage;
    const originalReply = { ...reply, id: 'mreply01', sequence: 2, content: '原回复', sources: [
      { user_message_id: originalUser.id, task_id: task.id, task_revision: 1, event_sequence: 1, content: '原回复' },
    ] } as ConversationMessage;
    const followup = { ...message, id: 'mfollow1', sequence: 3, task_id: 'qfollow1', content: '后续提示' } as ConversationMessage;
    const editedUser = { ...originalUser, id: 'medit001', sequence: 4, content: '二版提示', variant_group_id: originalUser.id,
      variant_version: 2, variant_action: 'edit_resend' } as ConversationMessage;
    const editedReply = { ...originalReply, id: 'mreply02', sequence: 5, content: '二版回复', variant_group_id: originalUser.id,
      variant_version: 2, variant_action: 'edit_resend' } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [originalUser, originalReply, followup, editedUser, editedReply] });
    const user = userEvent.setup();
    renderPage();

    const composer = screen.getByRole('textbox', { name: '消息内容' });
    await user.type(composer, '保留的草稿');
    const view = document.querySelector<HTMLElement>('.conversation-view')!;
    Object.defineProperty(view, 'scrollTop', { configurable: true, writable: true, value: 140 });
    const readContents = () => Array.from(document.querySelectorAll('.message-list .chat-message')).map((item) =>
      item.querySelector('.chat-markdown')?.textContent ?? item.querySelector('p')?.textContent ?? '');
    await waitFor(() => expect(readContents()).toEqual(['二版提示', '二版回复', '后续提示']));
    expect(view.scrollTop).toBe(140);
    expect(composer).toHaveValue('保留的草稿');
    expect(screen.getByText('消息版本与恢复').closest('details')).not.toHaveAttribute('open');
    await user.click(screen.getByText('消息版本与恢复'));
    await user.selectOptions(screen.getByRole('combobox', { name: /选择消息版本/u }), '1');
    await waitFor(() => expect(readContents()).toEqual(['原始提示', '原回复', '后续提示']));
    expect(view.scrollTop).toBe(140);
    expect(composer).toHaveValue('保留的草稿');
    await user.selectOptions(screen.getByRole('combobox', { name: /选择消息版本/u }), '2');
    await waitFor(() => expect(readContents()).toEqual(['二版提示', '二版回复', '后续提示']));
  });

  it('creates a branch from the exact visible message version and retries an uncertain result with the same key', async () => {
    const originalUser = { ...message, id: 'mroot001', sequence: 1, content: '原始提示' } as ConversationMessage;
    const originalReply = { ...reply, id: 'mreply01', sequence: 2, content: '原回复', sources: [
      { user_message_id: originalUser.id, task_id: task.id, task_revision: 1, event_sequence: 1, content: '原回复' },
    ] } as ConversationMessage;
    const editedUser = { ...originalUser, id: 'medit001', sequence: 3, content: '选中的第二版', variant_group_id: originalUser.id,
      variant_version: 2, variant_action: 'edit_resend' } as ConversationMessage;
    const editedReply = { ...originalReply, id: 'mreply02', sequence: 4, content: '第二版回复', variant_group_id: originalUser.id,
      variant_version: 2, variant_action: 'edit_resend' } as ConversationMessage;
    const branchConversation = { ...conversation, id: 'cbranch1', is_main: false, title: '会话分支' };
    const branchMessage = { ...message, id: 'mbranch1', conversation_id: branchConversation.id, sequence: 1,
      content: '分支中的历史消息', task_id: undefined } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [originalUser, originalReply, editedUser, editedReply] });
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (id) => ({
      items: id === branchConversation.id ? [branchMessage] : [originalUser, originalReply, editedUser, editedReply], next_cursor: null,
    }));
    const requests: Array<{ path: string; key: string | null; actorID: string | null; serviceID: string | null; body: unknown }> = [];
    let attempts = 0;
    server.use(http.post('*/api/conversations/:id/forks', async ({ request, params }) => {
      requests.push({ path: `/api/conversations/${String(params.id)}/forks`, key: request.headers.get('Idempotency-Key'),
        actorID: request.headers.get('X-Morde-Actor-ID'), serviceID: request.headers.get('X-Morde-Service-Instance-ID'),
        body: await request.json() });
      attempts += 1;
      if (attempts === 1) return HttpResponse.json({ error: { code: 'internal', message: 'temporary failure', details: {} } }, { status: 500 });
      return HttpResponse.json({ conversation: branchConversation,
        source: { conversation_id: conversation.id, message_id: editedUser.id, variant_group_id: originalUser.id, variant_version: 2, sequence: 3 },
        copied_message_count: 3, context_truncated: false, replayed: false }, { status: 201 });
    }));
    const user = userEvent.setup();
    renderPage();

    const selectedMessage = await screen.findByRole('article', { name: '你的消息' });
    await waitFor(() => expect(selectedMessage).toHaveTextContent('选中的第二版'));
    const selectedBody = selectedMessage.parentElement!;
    await user.click(within(selectedBody).getByRole('button', { name: '从此处创建分支' }));
    expect(screen.getByRole('dialog')).toHaveTextContent('稳定文字历史');
    expect(screen.getByRole('dialog')).toHaveTextContent('附件、审批、等待和正在执行的任务不会复制');
    await user.click(screen.getByRole('button', { name: '创建分支' }));
    expect(await screen.findByText('服务端尚未确认创建结果。再次点击“核对并重试”会复用同一请求编号。')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '核对并重试' }));

    expect(await screen.findByText('分支中的历史消息')).toBeInTheDocument();
    expect(requests).toHaveLength(2);
    expect(requests[0]).toEqual(expect.objectContaining({
      path: `/api/conversations/${conversation.id}/forks`, actorID: authUser.id,
      serviceID: clientContract.capabilities.cloud_execution.service_instance_id,
      body: { anchor_message_id: editedUser.id, anchor_variant_group_id: originalUser.id, anchor_variant_version: 2 },
    }));
    expect(requests[1]?.key).toBe(requests[0]?.key);
    expect(requests[0]?.key).toMatch(/^[A-Za-z0-9._~-]{8,128}$/u);
    expect(vi.mocked(portalApi.conversationMessages).mock.calls.some(([id]) => id === branchConversation.id)).toBe(true);
  });

  it('does not offer a branch action for progress, streaming, interrupted, or unapplied messages', async () => {
    const progress = { ...reply, id: 'mprogress', sequence: 2, content: '进展消息', message_kind: 'task_progress' } as ConversationMessage;
    const streaming = { ...reply, id: 'mstream01', sequence: 3, content: '生成中', output_status: 'streaming' } as ConversationMessage;
    const interrupted = { ...reply, id: 'minterrupt', sequence: 4, content: '中断内容', output_status: 'interrupted' } as ConversationMessage;
    const unapplied = { ...message, id: 'munapply', sequence: 5, delivery_status: 'pending', task_id: undefined } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [message, progress, streaming, interrupted, unapplied] });
    renderPage();

    const rows = await screen.findAllByRole('article');
    expect(rows.length).toBeGreaterThanOrEqual(5);
    const branchActions = screen.getAllByRole('button', { name: '从此处创建分支' });
    expect(branchActions).toHaveLength(1);
    expect(within(document.querySelector('#conversation-message-mprogress')!.parentElement!).queryByRole('button', { name: '从此处创建分支' })).not.toBeInTheDocument();
    expect(within(document.querySelector('#conversation-message-mstream01')!.parentElement!).queryByRole('button', { name: '从此处创建分支' })).not.toBeInTheDocument();
    expect(within(document.querySelector('#conversation-message-minterrupt')!.parentElement!).queryByRole('button', { name: '从此处创建分支' })).not.toBeInTheDocument();
    expect(within(document.querySelector('#conversation-message-munapply')!.parentElement!).queryByRole('button', { name: '从此处创建分支' })).not.toBeInTheDocument();
  });

  it('shows a conflict when the source version is no longer current', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    server.use(http.post('*/api/conversations/:id/forks', () => HttpResponse.json({
      error: { code: 'conflict', message: 'source version changed', details: {} },
    }, { status: 409 })));
    const user = userEvent.setup();
    renderPage();

    const source = await screen.findByRole('article', { name: '你的消息' });
    await user.click(within(source.parentElement!).getByRole('button', { name: '从此处创建分支' }));
    await user.click(screen.getByRole('button', { name: '创建分支' }));

    expect(await screen.findByRole('alert')).toHaveTextContent('原会话权限或所选消息版本已变化');
  });

  it('keeps message bubbles free of edit and interrupted-continuation controls', async () => {
    const source = { ...message, id: 'mroot003', sequence: 1, content: '源消息' } as ConversationMessage;
    const sourceRow = { user_message_id: source.id, task_id: task.id, task_revision: 1, event_sequence: 1, content: '结果' };
    const complete = { ...reply, id: 'mcomplete', sequence: 2, content: '完整结果', output_status: 'completed', sources: [sourceRow] } as ConversationMessage;
    const interrupted = { ...reply, id: 'minterrupt', sequence: 3, content: '中断结果', output_status: 'interrupted', sources: [sourceRow] } as ConversationMessage;
    const streaming = { ...reply, id: 'mstream01', sequence: 4, content: '生成中', output_status: 'streaming', sources: [sourceRow] } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [source, complete, interrupted, streaming] });
    const createVariant = vi.spyOn(messageVariantAPI, 'createMessageVariant').mockResolvedValue({
      operation_id: 'opcontinue01', variant_group_id: source.id, variant_version: 2, action: 'continue_generation', state: 'accepted', assistant_message_id: 'mcontinue1',
    });
    const user = userEvent.setup();
    renderPage();

    const userArticle = await screen.findByRole('article', { name: '你的消息' });
    expect(within(userArticle).queryByRole('button', { name: '编辑并重发' })).not.toBeInTheDocument();
    expect(within(userArticle).queryByRole('button', { name: '重新生成文字' })).not.toBeInTheDocument();
    const completeArticle = document.querySelector<HTMLElement>('#conversation-message-mcomplete')!;
    const interruptedArticle = document.querySelector<HTMLElement>('#conversation-message-minterrupt')!;
    const streamingArticle = document.querySelector<HTMLElement>('#conversation-message-mstream01')!;
    expect(within(completeArticle).queryByRole('button', { name: '重新生成文字' })).not.toBeInTheDocument();
    expect(within(completeArticle).queryByRole('button', { name: '继续生成' })).not.toBeInTheDocument();
    expect(within(interruptedArticle).queryByRole('button')).not.toBeInTheDocument();
    expect(within(streamingArticle).queryByRole('button', { name: '继续生成' })).not.toBeInTheDocument();
    expect(within(streamingArticle).queryByRole('button', { name: '重新生成文字' })).not.toBeInTheDocument();
    for (const body of document.querySelectorAll<HTMLElement>('.message-list .chat-message-body')) {
      const article = body.querySelector<HTMLElement>(':scope > .chat-message');
      expect(article).not.toBeNull();
      expect(body.querySelector(':scope > .message-variant-controls, :scope > .message-variant-operation, :scope > .chat-message-attachments')).toBeNull();
    }
    expect(screen.queryByRole('button', { name: /停止此任务|停止任务|停止全部任务/u })).not.toBeInTheDocument();
    expect(screen.getByText('消息版本与恢复').closest('details')).not.toHaveAttribute('open');
    await user.click(screen.getByText('消息版本与恢复'));
    const continueButton = screen.getByRole('button', { name: '继续生成' });
    expect(continueButton.closest('.chat-message')).toBeNull();
    await user.click(continueButton);
    await waitFor(() => expect(createVariant).toHaveBeenCalledWith(expect.objectContaining({
      messageID: interrupted.id, action: 'continue_generation', expectedVersion: 1, conversationID: conversation.id,
    })));
  });

  it('searches conversation titles without letting an older query replace results or the composer draft', async () => {
    const matching = { ...conversation, id: 'c7654321', is_main: false, title: '项目计划' };
    const unrelated = { ...conversation, id: 'c2345678', is_main: false, title: '读书笔记' };
    let finishOlderSearch: ((page: { items: Conversation[]; next_cursor: null }) => void) | undefined;
    mockCommon({ conversations: [conversation, matching, unrelated], messages: [message],
      mainConversation: { status: 'ready', conversation_id: conversation.id, version: 1 } });
    vi.mocked(portalApi.conversations).mockImplementation(async (_cursor, _limit, q) => {
      if (q === '旧') return new Promise((resolve) => { finishOlderSearch = resolve; });
      if (q === '新') return { items: [unrelated], next_cursor: null };
      return { items: [conversation, matching, unrelated], next_cursor: null };
    });
    const user = userEvent.setup();
    renderPage();

    const sidebar = await screen.findByRole('complementary', { name: '对话' });
    const composer = await findReadyComposer();
    await user.type(composer, '保留中的草稿');
    await user.click(within(sidebar).getByRole('button', { name: '搜索会话' }));
    const search = within(sidebar).getByRole('searchbox', { name: '搜索旁聊标题' });
    await user.type(search, '旧');
    await waitFor(() => expect(finishOlderSearch).toBeDefined());
    await user.clear(search);
    await user.type(search, '新');

    expect(await within(sidebar).findByRole('button', { name: /读书笔记/ })).toBeInTheDocument();
    expect(within(sidebar).queryByRole('button', { name: /项目计划/ })).not.toBeInTheDocument();
    expect(composer).toHaveValue('保留中的草稿');
    finishOlderSearch?.({ items: [matching], next_cursor: null });
    await waitFor(() => expect(within(sidebar).queryByRole('button', { name: /项目计划/ })).not.toBeInTheDocument());

    await user.clear(search);
    await user.type(search, '项目');
    const matchingRow = await within(sidebar).findByRole('button', { name: /项目计划/ });
    await user.click(matchingRow);
    await user.click(within(sidebar).getByRole('button', { name: /主会话/ }));
    await waitFor(() => expect(composer).toHaveValue('保留中的草稿'));
  });

  it('paginates title-search results and shows empty and unavailable states', async () => {
    const firstPage = Array.from({ length: 5 }, (_, index) => ({ ...conversation,
      id: `c${String(index + 1).padStart(7, '0')}`, is_main: false, title: `分页项目 ${index + 1}` }));
    const finalPage = { ...conversation, id: 'c7654321', is_main: false, title: '分页项目 6' };
    mockCommon({ conversations: [conversation], mainConversation: { status: 'ready', conversation_id: conversation.id, version: 1 } });
    vi.mocked(portalApi.conversations).mockImplementation(async (cursor, _limit, q) => {
      if (q === '分页') return cursor
        ? { items: [finalPage], next_cursor: null }
        : { items: firstPage, next_cursor: 'search-next-001' };
      if (q === '无匹配') return { items: [], next_cursor: null };
      if (q === '网络错误') throw new Error('network unavailable');
      return { items: [conversation], next_cursor: null };
    });
    const user = userEvent.setup();
    renderPage();

    const sidebar = await screen.findByRole('complementary', { name: '对话' });
    await user.click(within(sidebar).getByRole('button', { name: '搜索会话' }));
    const search = within(sidebar).getByRole('searchbox', { name: '搜索旁聊标题' });
    await user.type(search, '分页');
    expect(await within(sidebar).findByRole('button', { name: /分页项目 5/ })).toBeInTheDocument();
    await user.click(within(sidebar).getByRole('button', { name: '更多' }));
    expect(await within(sidebar).findByRole('button', { name: /分页项目 6/ })).toBeInTheDocument();
    expect(portalApi.conversations).toHaveBeenCalledWith('search-next-001', 5, '分页');

    await user.clear(search);
    await user.type(search, '无匹配');
    expect(await within(sidebar).findByText('没有找到匹配标题的旁聊。')).toBeInTheDocument();
    await user.clear(search);
    await user.type(search, '网络错误');
    expect(await within(sidebar).findByText('旁聊历史暂不可用')).toBeInTheDocument();
  });

  it('automatically connects the selected conversation through a one-time read-only desktop ticket', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost] });
    vi.spyOn(portalApi, 'hostControl').mockResolvedValue({ host_id: targetHost.id, control_state: 'user', control_version: 2,
      control_actor_user_id: authUser.id, control_lease_expires_at: timestamp, control_lease_active: true,
      control_lease_held_by_me: true, active_transition: null });
    vi.spyOn(portalApi, 'issueHostEmbedTicket').mockResolvedValue({
      exchange_url: `${targetHost.url}/__ch/embed-auth`, ticket: 'A'.repeat(43), embed_nonce: 'B'.repeat(32),
      targets: ['browser', 'terminal', 'workspace', 'files', 'vscode'], expires_at: '2026-11-12T03:00:00.000Z',
    });
    const submissions: Array<{ action: string; target: string; fields: Record<string, string> }> = [];
    const submit = vi.spyOn(HTMLFormElement.prototype, 'submit').mockImplementation(function(this: HTMLFormElement) {
      submissions.push({ action: this.action, target: this.target,
        fields: Object.fromEntries(Array.from(new FormData(this).entries()).map(([key, value]) => [key, String(value)])) });
    });
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const sidebar = await screen.findByRole('complementary', { name: '用户任务与文件侧边栏' });
    await user.click(within(sidebar).getByRole('button', { name: '云端电脑' }));
    expect(document.querySelector('.assistant-layout')).toHaveClass('assistant-layout-with-computer-panel');
    expect(document.querySelector('.assistant-layout')).not.toHaveClass('assistant-layout-computer-focused');

    await waitFor(() => expect(submit).toHaveBeenCalledOnce());
    expect(portalApi.issueHostEmbedTicket).toHaveBeenCalledWith(targetHost.id, {
      conversation_id: conversation.id, target: 'browser', targets: ['browser', 'terminal', 'workspace', 'files', 'vscode'],
    });
    expect(submissions).toEqual([{
      action: `${targetHost.url}/__ch/embed-auth`, target: `morde-cloud-${'B'.repeat(32)}`,
      fields: { ticket: 'A'.repeat(43), embed_nonce: 'B'.repeat(32) },
    }]);
    expect(new URL(submissions[0]!.action).search).toBe('');
    expect(screen.queryByLabelText('选择目标电脑')).not.toBeInTheDocument();

    const frame = within(sidebar).getByTitle('当前会话云端电脑工作台') as HTMLIFrameElement;
    const postMessage = vi.spyOn(frame.contentWindow!, 'postMessage');
    const handshake = { channel: 'morde.workbench.embed', version: 1, nonce: 'B'.repeat(32) };
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'ready' },
    })));
    expect(postMessage).toHaveBeenCalledWith({ ...handshake, type: 'init', conversation_id: conversation.id, visible: true }, new URL(targetHost.url).origin);
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'state', conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
        active_target: 'browser', remote_desktop: 'connected', control_state: 'user', control_lease_active: true,
        control_lease_held_by_me: true, control_version: 2, control_locked: true, lock_seq: 0, selection_seq: 0 },
    })));
    expect(within(sidebar).getByTitle('当前会话云端电脑工作台')).toBeInTheDocument();
    expect(document.querySelector('.assistant-layout')).toHaveClass('assistant-layout-computer-expanded');

    await waitFor(() => expect(postMessage).toHaveBeenCalledWith(expect.objectContaining({ type: 'control_lock', locked: false }), new URL(targetHost.url).origin));
    const unlock = postMessage.mock.calls.map(([message]) => message as Record<string, unknown>).reverse()
      .find((message) => message.type === 'control_lock' && message.locked === false)!;
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'state', conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
        active_target: 'browser', remote_desktop: 'connected', control_state: 'user', control_lease_active: true,
        control_lease_held_by_me: true, control_version: 2, control_locked: false, lock_seq: unlock.seq, selection_seq: 0 },
    })));
    const dock = within(sidebar).getByRole('group', { name: '云端电脑功能' });
    await waitFor(() => expect(within(dock).getByRole('button', { name: '终端' })).toBeEnabled());
    await user.click(within(dock).getByRole('button', { name: '终端' }));
    expect(postMessage).toHaveBeenLastCalledWith({ ...handshake, type: 'select_target', target: 'terminal', seq: 1 }, new URL(targetHost.url).origin);
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'state', conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
        active_target: 'terminal', selection_seq: 1, remote_desktop: 'connected', control_state: 'user', control_lease_active: true,
        control_lease_held_by_me: true, control_version: 2, control_locked: false, lock_seq: unlock.seq },
    })));
    await waitFor(() => expect(within(dock).getByRole('button', { name: '终端' })).toHaveAttribute('aria-pressed', 'true'));

    const sidebarTabs = within(sidebar).getByRole('navigation', { name: '侧边栏内容' });
    await user.click(within(sidebarTabs).getByRole('button', { name: '文件' }));
    expect(postMessage).toHaveBeenLastCalledWith({ ...handshake, type: 'visibility', conversation_id: conversation.id, visible: false }, new URL(targetHost.url).origin);
    expect(document.querySelector('.assistant-layout')).not.toHaveClass('assistant-layout-computer-expanded');
    await user.click(within(sidebarTabs).getByRole('button', { name: '云端电脑' }));
    expect(postMessage).toHaveBeenLastCalledWith({ ...handshake, type: 'visibility', conversation_id: conversation.id, visible: true }, new URL(targetHost.url).origin);
    expect(document.querySelector('.assistant-layout')).toHaveClass('assistant-layout-computer-expanded');
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'state', conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
        control_state: 'ai', control_lease_active: false, control_lease_held_by_me: false },
    })));
    expect(document.querySelector('.assistant-layout')).not.toHaveClass('assistant-layout-computer-expanded');
  });

  it('locks the workbench before takeover and enables its four functions only after the current lease is confirmed', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost] });
    vi.spyOn(portalApi, 'issueHostEmbedTicket').mockResolvedValue({
      exchange_url: `${targetHost.url}/__ch/embed-auth`, ticket: 'A'.repeat(43), embed_nonce: 'B'.repeat(32),
      targets: ['browser', 'terminal', 'workspace', 'files', 'vscode'], expires_at: '2026-11-12T03:00:00.000Z',
    });
    vi.spyOn(HTMLFormElement.prototype, 'submit').mockImplementation(() => undefined);
    let controlStatus: Awaited<ReturnType<typeof portalApi.hostControl>> = {
      host_id: targetHost.id, control_state: 'ai', control_version: 2, control_actor_user_id: '',
      control_lease_expires_at: null, control_lease_active: false, control_lease_held_by_me: false, active_transition: null,
    };
    vi.spyOn(portalApi, 'hostControl').mockImplementation(async () => controlStatus);
    const controlAction = vi.spyOn(portalApi, 'hostControlAction').mockImplementation(async (hostID) => {
      controlStatus = { ...controlStatus, host_id: hostID, control_state: 'user', control_actor_user_id: authUser.id,
        control_lease_expires_at: timestamp, control_lease_active: true, control_lease_held_by_me: true };
      return { ...controlStatus, pending_operation_ids: [], active_transition: null };
    });
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const sidebar = await screen.findByRole('complementary', { name: '用户任务与文件侧边栏' });
    await user.click(within(sidebar).getByRole('button', { name: '云端电脑' }));
    expect(portalApi.issueHostEmbedTicket).toHaveBeenCalledWith(targetHost.id, expect.objectContaining({ target: 'browser' }));
    const frame = await within(sidebar).findByTitle('当前会话云端电脑工作台') as HTMLIFrameElement;
    const dock = within(sidebar).getByRole('group', { name: '云端电脑功能' });
    for (const label of ['桌面', '终端', '文件', 'VS Code']) expect(within(dock).getByRole('button', { name: label })).toBeDisabled();
    const takeOver = await within(sidebar).findByRole('button', { name: '接管控制权' });
    expect(takeOver).toBeDisabled();
    const postMessage = vi.spyOn(frame.contentWindow!, 'postMessage');
    const handshake = { channel: 'morde.workbench.embed', version: 1, nonce: 'B'.repeat(32) };
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'ready' },
    })));
    expect(dock).toBeInTheDocument();
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'state', conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
        active_target: 'browser', remote_desktop: 'disconnected', control_state: 'ai', control_version: 2,
        control_lease_active: false, control_lease_held_by_me: false, control_locked: true, lock_seq: 0, selection_seq: 0 },
    })));
    expect(dock).toBeInTheDocument();
    expect(takeOver).toBeDisabled();
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'state', conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
        active_target: 'browser', remote_desktop: 'connected', control_state: 'ai', control_version: 2,
        control_lease_active: false, control_lease_held_by_me: false, control_locked: true, lock_seq: 0, selection_seq: 0 },
    })));
    for (const label of ['桌面', '终端', '文件', 'VS Code']) expect(within(dock).getByRole('button', { name: label })).toBeDisabled();
    await waitFor(() => expect(postMessage).toHaveBeenCalledWith(expect.objectContaining({ type: 'control_lock', locked: true }), new URL(targetHost.url).origin));
    const lock = postMessage.mock.calls.map(([message]) => message as Record<string, unknown>).reverse()
      .find((message) => message.type === 'control_lock' && message.locked === true)!;
    await waitFor(() => expect(takeOver).toBeEnabled());
    await user.dblClick(takeOver);
    expect(takeOver).toBeDisabled();
    expect(controlAction).not.toHaveBeenCalled();
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'state', conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
        active_target: 'browser', remote_desktop: 'connected', control_state: 'ai', control_version: 2,
        control_lease_active: false, control_lease_held_by_me: false, control_locked: true, lock_seq: lock.seq, selection_seq: 0 },
    })));
    await waitFor(() => expect(controlAction).toHaveBeenCalledWith(targetHost.id, expect.objectContaining({ action: 'take_over', expected_control_version: 2 })));
    expect(controlAction).toHaveBeenCalledOnce();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(await screen.findByText('接管已完成，现在可以操作电脑。')).toBeInTheDocument();
    const release = within(sidebar).getByRole('button', { name: '归还控制权' });
    expect(release).toBeEnabled();
    await waitFor(() => expect(postMessage).toHaveBeenCalledWith(expect.objectContaining({ type: 'control_lock', locked: false }), new URL(targetHost.url).origin));
    const unlock = postMessage.mock.calls.map(([message]) => message as Record<string, unknown>).reverse()
      .find((message) => message.type === 'control_lock' && message.locked === false)!;
    act(() => window.dispatchEvent(new MessageEvent('message', {
      origin: new URL(targetHost.url).origin, source: frame.contentWindow,
      data: { ...handshake, type: 'state', conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
        active_target: 'browser', remote_desktop: 'connected', control_state: 'user', control_version: 2,
        control_lease_active: true, control_lease_held_by_me: true, control_locked: false, lock_seq: unlock.seq, selection_seq: 0 },
    })));
    await waitFor(() => {
      for (const label of ['桌面', '终端', '文件', 'VS Code']) expect(within(dock).getByRole('button', { name: label })).toBeEnabled();
    });
  });

  it('keeps the app entries visible on a connection error without a separate retry button', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost] });
    const openHostWorkbenchEmbed = vi.fn().mockRejectedValue(new Error('无法连接指定云端电脑，请重试。'));
    Object.defineProperty(window, 'morde', { configurable: true, value: { openHostWorkbenchEmbed } });
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const sidebar = await screen.findByRole('complementary', { name: '用户任务与文件侧边栏' });
    await user.click(within(sidebar).getByRole('button', { name: '云端电脑' }));

    const error = await within(sidebar).findByRole('alert');
    expect(within(error).queryByRole('button')).not.toBeInTheDocument();
    const dock = within(sidebar).getByRole('group', { name: '云端电脑功能' });
    for (const label of ['桌面', '终端', '文件', 'VS Code']) expect(within(dock).getByRole('button', { name: label })).toBeDisabled();
    expect(within(sidebar).getByRole('button', { name: '接管控制权' })).toBeDisabled();
    const tabs = within(sidebar).getByRole('navigation', { name: '侧边栏内容' });
    await user.click(within(tabs).getByRole('button', { name: '文件' }));
    await user.click(within(tabs).getByRole('button', { name: '云端电脑' }));
    await waitFor(() => expect(openHostWorkbenchEmbed).toHaveBeenCalledTimes(2));
  });

  it('does not let the cloud sidebar release another member’s control lease', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost] });
    vi.spyOn(portalApi, 'hostControl').mockResolvedValue({ host_id: targetHost.id, control_state: 'user', control_version: 2,
      control_actor_user_id: 'u7654321', control_lease_expires_at: timestamp, control_lease_active: true,
      control_lease_held_by_me: false, active_transition: null });
    const controlAction = vi.spyOn(portalApi, 'hostControlAction');
    vi.stubGlobal('ResizeObserver', class {
      constructor(private readonly callback: () => void) {}
      observe() { this.callback(); }
      disconnect() {}
    });
    const nonce = 'N'.repeat(32);
    let receive: ((value: unknown) => void) | undefined;
    Object.defineProperty(window, 'morde', { configurable: true, value: {
      openHostWorkbenchEmbed: vi.fn().mockResolvedValue({ hostID: targetHost.id, hostOrigin: targetHost.url,
        conversationID: conversation.id, nonce, targets: ['browser', 'terminal', 'workspace', 'files', 'vscode'] }),
      setHostWorkbenchBounds: vi.fn().mockResolvedValue({ updated: true }),
      sendHostWorkbenchCommand: vi.fn().mockResolvedValue({ sent: true }),
      onHostWorkbenchMessage: (listener: (value: unknown) => void) => { receive = listener; return () => { receive = undefined; }; },
    } });
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const sidebar = await screen.findByRole('complementary', { name: '用户任务与文件侧边栏' });
    await user.click(within(sidebar).getByRole('button', { name: '云端电脑' }));
    act(() => receive?.({ type: 'state', nonce, conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
      active_target: 'browser', remote_desktop: 'connected', control_state: 'user', control_lease_active: true,
      control_lease_held_by_me: false, control_version: 2, control_locked: true, lock_seq: 0, selection_seq: 0 }));

    const dock = within(sidebar).getByRole('group', { name: '云端电脑功能' });
    for (const label of ['桌面', '终端', '文件', 'VS Code']) expect(within(dock).getByRole('button', { name: label })).toBeDisabled();
    const controlButton = await within(sidebar).findByRole('button', { name: '接管控制权' });
    expect(controlButton).toBeDisabled();
    expect(within(sidebar).getByText('其他成员正在控制电脑')).toBeInTheDocument();
    expect(controlAction).not.toHaveBeenCalled();
  });

  it('opens the Host Workbench in a top-level native view with a nonce-scoped state bridge', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost] });
    vi.stubGlobal('ResizeObserver', class {
      constructor(private readonly callback: () => void) {}
      observe() { this.callback(); }
      disconnect() {}
    });
    const nonce = 'N'.repeat(32);
    const openHostWorkbenchEmbed = vi.fn().mockResolvedValue({ hostID: targetHost.id, hostOrigin: targetHost.url,
      conversationID: conversation.id, nonce, targets: ['browser', 'terminal', 'workspace', 'files', 'vscode'] });
    const setHostWorkbenchBounds = vi.fn().mockResolvedValue({ updated: true });
    const sendHostWorkbenchCommand = vi.fn().mockResolvedValue({ sent: true });
    const closeHostWorkbenchEmbed = vi.fn().mockResolvedValue({ closed: true });
    let receive: ((value: unknown) => void) | undefined;
    Object.defineProperty(window, 'morde', { configurable: true, value: {
      openHostWorkbenchEmbed, setHostWorkbenchBounds, sendHostWorkbenchCommand, closeHostWorkbenchEmbed,
      onHostWorkbenchMessage: (listener: (value: unknown) => void) => { receive = listener; return () => { receive = undefined; }; },
    } });
    const user = userEvent.setup();
    const { unmount } = renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const sidebar = await screen.findByRole('complementary', { name: '用户任务与文件侧边栏' });
    await user.click(within(sidebar).getByRole('button', { name: '云端电脑' }));

    await waitFor(() => expect(openHostWorkbenchEmbed).toHaveBeenCalledWith({ hostID: targetHost.id, conversationID: conversation.id,
      initialTarget: 'browser', targets: ['browser', 'terminal', 'workspace', 'files', 'vscode'], shared: false }));
    expect(within(sidebar).queryByText('正在等待工作台就绪…')).not.toBeInTheDocument();
    expect(sidebar.querySelector('.computer-panel-frame')).not.toBeNull();
    expect(within(sidebar).queryByTitle('当前会话云端电脑工作台')).not.toBeInTheDocument();
    await waitFor(() => expect(setHostWorkbenchBounds).toHaveBeenCalledWith(nonce, expect.objectContaining({
      x: expect.any(Number), y: expect.any(Number), width: expect.any(Number), height: expect.any(Number),
    })));
    expect(sendHostWorkbenchCommand).toHaveBeenCalledWith(nonce, { type: 'init', conversation_id: conversation.id, visible: true });

    act(() => receive?.({ type: 'state', nonce, conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
      active_target: 'browser', remote_desktop: 'connected', control_state: 'ai', control_lease_active: false,
      control_lease_held_by_me: false, control_version: 2, control_locked: true, lock_seq: 0, selection_seq: 0 }));
    await waitFor(() => expect(sendHostWorkbenchCommand).toHaveBeenCalledWith(nonce, { type: 'control_lock', locked: true, seq: 1 }));
    act(() => receive?.({ type: 'state', nonce, conversation_id: conversation.id, host_id: targetHost.id, workbench_ready: true,
      active_target: 'browser', remote_desktop: 'connected', control_state: 'ai', control_lease_active: false,
      control_lease_held_by_me: false, control_version: 2, control_locked: true, lock_seq: 1, selection_seq: 0 }));
    const sidebarTabs = within(sidebar).getByRole('navigation', { name: '侧边栏内容' });
    await user.click(within(sidebarTabs).getByRole('button', { name: '文件' }));
    expect(sendHostWorkbenchCommand).toHaveBeenLastCalledWith(nonce, { type: 'visibility', conversation_id: conversation.id, visible: false });
    await waitFor(() => expect(setHostWorkbenchBounds).toHaveBeenLastCalledWith(nonce, { x: 0, y: 0, width: 0, height: 0 }));
    await user.click(within(sidebarTabs).getByRole('button', { name: '云端电脑' }));
    expect(sendHostWorkbenchCommand).toHaveBeenLastCalledWith(nonce, { type: 'visibility', conversation_id: conversation.id, visible: true });
    unmount();
    expect(closeHostWorkbenchEmbed).toHaveBeenCalledWith(nonce);
  });

  it('reports and closes a native embed when window bounds cannot be applied', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost] });
    vi.stubGlobal('ResizeObserver', class {
      constructor(private readonly callback: () => void) {}
      observe() { this.callback(); }
      disconnect() {}
    });
    const nonce = 'N'.repeat(32);
    const openHostWorkbenchEmbed = vi.fn().mockResolvedValue({ hostID: targetHost.id, hostOrigin: targetHost.url,
      conversationID: conversation.id, nonce, targets: ['browser', 'terminal', 'workspace', 'files', 'vscode'] });
    const setHostWorkbenchBounds = vi.fn().mockRejectedValue(new Error('native view unavailable'));
    const closeHostWorkbenchEmbed = vi.fn().mockResolvedValue({ closed: true });
    Object.defineProperty(window, 'morde', { configurable: true, value: {
      openHostWorkbenchEmbed, setHostWorkbenchBounds, sendHostWorkbenchCommand: vi.fn().mockResolvedValue({ sent: true }),
      closeHostWorkbenchEmbed, onHostWorkbenchMessage: () => () => undefined,
    } });
    const user = userEvent.setup();
    const { unmount } = renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const sidebar = await screen.findByRole('complementary', { name: '用户任务与文件侧边栏' });
    await user.click(within(sidebar).getByRole('button', { name: '云端电脑' }));

    expect(await within(sidebar).findByText('云端电脑窗口布局失败，请关闭并重新打开云端电脑面板。')).toBeInTheDocument();
    expect(openHostWorkbenchEmbed).toHaveBeenCalledOnce();
    await waitFor(() => expect(closeHostWorkbenchEmbed).toHaveBeenCalledWith(nonce));
    unmount();
  });

  it('shows availability for the configured default without a computer selector', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost], defaultHostID: targetHost.id });
    vi.spyOn(portalApi, 'issueHostEmbedTicket').mockResolvedValue({
      exchange_url: `${targetHost.url}/__ch/embed-auth`, ticket: 'A'.repeat(43), embed_nonce: 'B'.repeat(32),
      targets: ['browser', 'terminal', 'workspace', 'files', 'vscode'], expires_at: '2026-11-12T03:00:00.000Z',
    });
    vi.spyOn(HTMLFormElement.prototype, 'submit').mockImplementation(() => undefined);
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const sidebar = await screen.findByRole('complementary', { name: '用户任务与文件侧边栏' });
    await user.click(within(sidebar).getByRole('button', { name: '云端电脑' }));

    expect(await within(sidebar).findByText(/正在(连接|加载)云端电脑/)).toBeInTheDocument();
    expect(within(sidebar).queryByRole('combobox')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('选择目标电脑')).not.toBeInTheDocument();
  });

  it('does not silently select a shared computer when no default computer is configured', async () => {
    const sharedHost = {
      id: 'h7654321', name: '共享电脑', state: 'running', url: 'https://h7654321.hosts.test',
      permissions: ['desktop:view', 'terminal:control', 'workspace:file:read'],
    } satisfies Awaited<ReturnType<typeof portalApi.sharedHosts>>['items'][number];
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.sharedHosts).mockResolvedValue({ items: [sharedHost] });
    const issueTicket = vi.spyOn(portalApi, 'issueHostEmbedTicket');
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const sidebar = await screen.findByRole('complementary', { name: '用户任务与文件侧边栏' });
    await user.click(within(sidebar).getByRole('button', { name: '云端电脑' }));

    expect(within(sidebar).getByRole('status')).toHaveTextContent('尚未配置默认云端电脑');
    expect(within(sidebar).queryByRole('link', { name: '设置默认电脑' })).not.toBeInTheDocument();
    expect(within(sidebar).queryByRole('combobox')).not.toBeInTheDocument();
    expect(issueTicket).not.toHaveBeenCalled();
  });

  it('renders newest-first API pages chronologically and keeps task activity out of the chat', async () => {
    mockCommon({ conversations: [conversation], messages: [reply, message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'running', result: null, finished_at: null });
    renderPage();

    await screen.findByText('你好！', { exact: true });
    const messageList = (await screen.findByText('你好！', { exact: true })).closest<HTMLElement>('.message-list');
    expect(messageList).not.toBeNull();
    const articles = within(messageList!).getAllByRole('article');
    expect(articles.map((article) => article.textContent)).toEqual(expect.arrayContaining([
      expect.stringContaining('你好'), expect.stringContaining('你好！'),
    ]));
    expect(articles[0]?.querySelector('p')).toHaveTextContent(/^你好$/);
    expect(articles[1]?.querySelector('.chat-markdown')).toHaveTextContent(/^你好！$/);
    const activity = await findTaskActivity(task.id);
    expect(messageList!.querySelector('.task-activity')).not.toBeInTheDocument();
    expect(activity).toHaveTextContent('执行中');
  });

  it('keeps validation internal and removes the legacy Task Dynamics controls', async () => {
    const currentTask: Task = { ...task, status: 'running', result: null, finished_at: null, host_id: targetHost.id,
      validation: { state: 'pending' } };
    mockCommon({ conversations: [conversation], messages: [message], hosts: [targetHost] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '任务验证' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('region', { name: '结果与证据对应关系' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: '停止此任务' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /Workbench/ })).not.toBeInTheDocument();
  });

  it('shows the task reply without exposing its internal verification checklist', async () => {
    const plannedTask: Task = { ...taskWithRequirementRebase([]), status: task.status, result: task.result,
      finished_at: task.finished_at, requirement_rebase_review: undefined };
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(plannedTask);
    renderPage();

    await findTaskActivity(task.id);
    expect(screen.getByRole('article', { name: 'Morde 的回复' })).toHaveTextContent(reply.content);
    expect(screen.queryByText('查看任务验证要求')).not.toBeInTheDocument();
    expect(screen.queryByText('确认要求完整且准确')).not.toBeInTheDocument();
  });

  it('confirms one proposed change in the original conversation against its exact plan fence', async () => {
    const redo: TaskRequirementRebaseDisposition = {
      prior_requirement_id: 'req-old-redo', prior_statement: '保留导出文件名。', action: 'redo',
      current_requirements: [{ id: 'req-current-redo', statement: '在导出文件名中加上日期。' }],
      requires_confirmation: true, confirmed: false, disposition_digest: 'c'.repeat(64),
    };
    const unchanged: TaskRequirementRebaseDisposition = {
      prior_requirement_id: 'req-old-keep', prior_statement: '旧要求：保留配置入口。', action: 'preserve',
      current_requirements: [{ id: 'req-current-keep', statement: '当前要求：保留配置入口。' }],
      requires_confirmation: false, confirmed: false, disposition_digest: 'd'.repeat(64),
    };
    let snapshot = taskWithRequirementRebase([redo, unchanged]);
    let request: { id: string; idempotencyKey: string | null; ifMatch: string | null; body: unknown } | undefined;
    server.use(http.post('*/api/tasks/:id/requirement-rebase/confirm', async ({ request: incoming, params }) => {
      request = { id: String(params.id), idempotencyKey: incoming.headers.get('Idempotency-Key'),
        ifMatch: incoming.headers.get('If-Match'), body: await incoming.json() };
      const review = snapshot.requirement_rebase_review!;
      snapshot = { ...snapshot, requirement_rebase_review: { ...review, dispositions: review.dispositions.map((item) =>
        item.prior_requirement_id === redo.prior_requirement_id ? { ...item, confirmed: true, confirmed_at: timestamp } : item) } };
      return new HttpResponse(null, { status: 204 });
    }));
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockImplementation(async () => snapshot);
    const user = userEvent.setup();
    renderPage();

    const decision = await screen.findByRole('region', { name: '确认任务变更' });
    expect(decision.closest('.message-list')).not.toBeNull();
    expect(decision).toHaveTextContent('保留导出文件名。');
    expect(decision).toHaveTextContent('在导出文件名中加上日期。');
    expect(decision).not.toHaveTextContent(/req-old|req-current|计划修订|保留配置入口/);
    expect(within(decision).queryByRole('checkbox')).not.toBeInTheDocument();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByText('保留导出文件名。')).not.toBeInTheDocument();
    await user.click(within(decision).getByRole('button', { name: '确认按新要求重做' }));

    await waitFor(() => expect(decision).not.toBeInTheDocument());
    expect(request).toEqual({
      id: task.id,
      idempotencyKey: expect.any(String),
      ifMatch: `"${redo.disposition_digest}"`,
      body: { expected_task_revision: 4, expected_plan_revision: 3, expected_plan_event_sequence: 10,
        prior_requirement_id: redo.prior_requirement_id },
    });
  });

  it('requires an explicit withdrawal confirmation for a removed requirement', async () => {
    const removed: TaskRequirementRebaseDisposition = {
      prior_requirement_id: 'req-old-remove', prior_statement: '旧要求：移除临时调试开关。', action: 'remove',
      current_requirements: [], requires_confirmation: true, confirmed: false, disposition_digest: 'e'.repeat(64),
    };
    let snapshot = taskWithRequirementRebase([removed]);
    const confirm = vi.spyOn(portalApi, 'confirmTaskRequirementRebase').mockImplementation(async () => {
      const review = snapshot.requirement_rebase_review!;
      snapshot = { ...snapshot, requirement_rebase_review: { ...review, dispositions: review.dispositions.map((item) =>
        item.prior_requirement_id === removed.prior_requirement_id ? { ...item, confirmed: true, confirmed_at: timestamp } : item) } };
    });
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockImplementation(async () => snapshot);
    const user = userEvent.setup();
    renderPage();

    const decision = await screen.findByRole('region', { name: '确认任务变更' });
    expect(decision).toHaveTextContent('移除临时调试开关。');
    await user.click(within(decision).getByRole('button', { name: '确认撤回这项要求' }));

    await waitFor(() => expect(decision).not.toBeInTheDocument());
    expect(confirm).toHaveBeenCalledWith(task.id, { expected_task_revision: 4, expected_plan_revision: 3,
      expected_plan_event_sequence: 10, prior_requirement_id: removed.prior_requirement_id }, removed.disposition_digest, expect.any(String));
  });

  it('hides a rebase review after its plan event fence changes', async () => {
    const staleTask = taskWithRequirementRebase([{
      prior_requirement_id: 'req-old-stale', prior_statement: '不能在新计划中确认的旧要求。', action: 'redo',
      current_requirements: [{ id: 'req-current-stale', statement: '新计划要求。' }],
      requires_confirmation: true, confirmed: false, disposition_digest: 'f'.repeat(64),
    }]);
    const updatedTask: Task = { ...staleTask, plan_event_sequence: 11,
      plan: { ...staleTask.plan!, revision: staleTask.plan!.revision + 1 } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(updatedTask);
    renderPage();

    await findTaskActivity(task.id);
    expect(screen.queryByRole('region', { name: '确认任务变更' })).not.toBeInTheDocument();
    expect(screen.queryByText('不能在新计划中确认的旧要求。')).not.toBeInTheDocument();
  });

  it('keeps technical-only and settled task changes out of the conversation and sidebar', async () => {
    const snapshot = taskWithRequirementRebase([{
      prior_requirement_id: 'req-old-verify', prior_statement: '已有记录的技术检查。', action: 'reverify',
      current_requirements: [{ id: 'req-current-verify', statement: '采用新的检查命令。' }],
      requires_confirmation: false, confirmed: false,
    }, {
      prior_requirement_id: 'req-old-confirmed', prior_statement: '已处理的要求。', action: 'remove',
      current_requirements: [], requires_confirmation: true, confirmed: true,
      disposition_digest: 'a'.repeat(64), confirmed_at: timestamp,
    }]);
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(snapshot);
    renderPage();

    await findTaskActivity(task.id);
    expect(screen.queryByRole('region', { name: '确认任务变更' })).not.toBeInTheDocument();
    expect(screen.queryAllByText(/已有记录的技术检查|已处理的要求/)).toHaveLength(0);
  });

  it('shows current model and tool activity for agents that have no recorded work items yet', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const currentTask: Task = { ...task, status: 'running', result: null, finished_at: null, steps: [], agents: [
      { display_name: 'MAIN', id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'running', observed_at: timestamp,
        activity_phase: 'model', activity_state: 'started' },
      { display_name: 'SUBAGENT 01', id: 'dsh-subagent-session-private', parent_id: mainAgentID, step_id: null, task_revision: 1, role: 'subagent', status: 'running', observed_at: timestamp,
        activity_phase: 'tool', activity_state: 'waiting' },
    ] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(activity).toHaveTextContent('主助手');
    expect(activity).toHaveTextContent('正在思考');
    expect(activity).toHaveTextContent('协作助手 01');
    expect(activity).toHaveTextContent('正在等待工具结果');
    expect(activity).not.toHaveTextContent(/dsh-(?:main|subagent)-session-private/);
    expect(activity).not.toHaveTextContent('暂无已记录的工作项。');
  });

  it('shows saved Agent records in existing groups, pages their contents, and returns to the same work list position', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const subagentID = 'dsh-subagent-session-private';
    const currentTask: Task = { ...task, status: 'completed', finished_at: timestamp,
      steps: [taskToolStep('s0000001', 1, { agent_id: mainAgentID, title: '读取项目文件' })],
      agents: [
        { id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'idle', observed_at: timestamp,
          display_name: 'MAIN' } as NonNullable<Task['agents']>[number],
        { id: subagentID, parent_id: mainAgentID, step_id: null, task_revision: 1, role: 'subagent', status: 'idle', observed_at: timestamp,
          display_name: 'SUBAGENT 01' } as NonNullable<Task['agents']>[number],
      ] };
    const thought = taskActivityRecord('activity-thought', { type: 'assistant_message', title: '核对用户目标', preview: '先确认目标和限制。' });
    const delegation = taskActivityRecord('activity-delegation', { type: 'delegation', title: '委派页面核对', status: 'delegated',
      event_sequence: 2 });
    const linkedTool = taskActivityRecord('activity-linked-tool', { type: 'tool_call', title: '读取文件', step_id: 's0000001',
      event_sequence: 3 });
    const childWork = taskActivityRecord('activity-child', { agent_id: subagentID, display_name: 'SUBAGENT 01',
      type: 'assistant_message', title: '核对页面入口', event_sequence: 1 });
    const unassignedWork = taskActivityRecord('activity-unassigned', { agent_id: null, display_name: null, task_version: null,
      type: 'reasoning_summary', title: '历史归属待确认', content_state: 'partial', event_sequence: null });
    mockCommon({ conversations: [conversation], messages: [message], tasks: [currentTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    const pageRead = vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (taskID, scope, options = {}) => {
      if ('agentID' in scope && scope.agentID === mainAgentID) {
        if (options.afterCursor) return { task_id: taskID, agent_id: mainAgentID, scope: 'agent', items: [], watermarks: [],
          watermark_cursor: 'main-watermark-2', next_after_cursor: null, has_more_after: false, next_cursor: null };
        if (options.cursor === 'main-older') return { task_id: taskID, agent_id: mainAgentID, scope: 'agent',
          items: [taskActivityRecord('activity-older', { title: '较早记录', event_sequence: 0 })], watermarks: [],
          watermark_cursor: 'main-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null };
        return { task_id: taskID, agent_id: mainAgentID, scope: 'agent', items: [thought, delegation, linkedTool], watermarks: [],
          watermark_cursor: 'main-watermark', next_after_cursor: null, has_more_after: false, next_cursor: 'main-older' };
      }
      if ('agentID' in scope && scope.agentID === subagentID) return { task_id: taskID, agent_id: subagentID, scope: 'agent',
        items: [childWork], watermarks: [], watermark_cursor: 'child-watermark', next_after_cursor: null,
        has_more_after: false, next_cursor: null };
      const older = options.cursor === 'unassigned-older';
      const fallbackRecord = older ? { ...unassignedWork, id: 'unassigned-history' } : unassignedWork;
      return { task_id: taskID, agent_id: null, scope: 'unassigned', items: [fallbackRecord], watermarks: [],
        watermark_cursor: 'unassigned-watermark', next_after_cursor: null, has_more_after: false,
        next_cursor: older || options.afterCursor ? null : 'unassigned-older' };
    });
    vi.spyOn(portalApi, 'taskActivityContentPage').mockImplementation(async (_taskID, recordID, cursor) => cursor
      ? { id: recordID, source: 'dsh_checkpoint', completeness: 'complete', content: '服务端记录可见。', next_cursor: null }
      : { id: recordID, source: 'dsh_checkpoint', completeness: 'partial', content: '先确认目标。', next_cursor: 'content-2' });
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    await waitFor(() => expect(activity.querySelector('[data-task-activity-id="activity-thought"]')).not.toBeNull());
    expect(activity.querySelector('[data-task-activity-id="activity-delegation"]')).toHaveTextContent('已委派');
    expect(activity.querySelector('[data-task-activity-id="activity-child"]')).toHaveAccessibleName('查看对话工作项');
    const mainTimeline = within(activity).getByRole('list', { name: '主助手的工作项' });
    expect(mainTimeline.querySelector('[data-task-activity-id="activity-unassigned"]')).toHaveTextContent('分析任务');
    expect(mainTimeline.querySelector('[data-task-activity-id="activity-thought"]')).not.toBeNull();
    expect(mainTimeline.querySelector('[data-task-activity-id="activity-child"]')).toBeNull();
    expect(activity.querySelector('[data-task-activity-id="activity-linked-tool"]')).toBeNull();
    expect(activity.querySelector('summary')?.textContent).not.toBe('工作记录');
    expect(activity).not.toHaveTextContent(mainAgentID);
    expect(activity).not.toHaveTextContent(subagentID);
    expect(pageRead).toHaveBeenCalledWith(task.id, { agentID: mainAgentID }, {}, expect.anything());
    await user.click(within(activity).getByRole('button', { name: '读取更早记录' }));
    await waitFor(() => {
      expect(mainTimeline.querySelector('[data-task-activity-id="activity-older"]')).not.toBeNull();
      expect(mainTimeline.querySelector('[data-task-activity-id="unassigned-history"]')).not.toBeNull();
    });

    const panel = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-detail')!;
    panel.scrollTop = 123;
    await user.click(activity.querySelector<HTMLElement>('[data-task-activity-id="activity-thought"]')!);
    const recordDetail = await screen.findByRole('region', { name: 'Agent 记录详情' });
    await screen.findByText('先确认目标。');
    await user.click(within(recordDetail).getByRole('button', { name: '读取更多内容' }));
    expect(await within(recordDetail).findByText('先确认目标。服务端记录可见。')).toBeInTheDocument();
    expect(within(recordDetail).getByText('已保存部分内容')).toBeInTheDocument();
    expect(portalApi.taskActivityContentPage).toHaveBeenNthCalledWith(2, task.id, thought.id, 'content-2', expect.anything());

    await user.click(within(panel).getByRole('button', { name: /返回工作项/ }));
    await waitFor(() => expect(activity.querySelector('[data-task-activity-id="activity-thought"]')).not.toBeNull());
    expect(activity.querySelector('[data-task-activity-id="activity-older"]')).not.toBeNull();
    await waitFor(() => expect(panel.scrollTop).toBe(123));
    expect(document.activeElement?.getAttribute('data-task-activity-id')).toBeTruthy();
  });

  it('keeps the source request and same-named work records bound to the selected task', async () => {
    const main = { id: 'main-agent', display_name: 'MAIN', role: 'main', parent_id: null, step_id: null,
      task_revision: 1, status: 'idle', observed_at: timestamp } as const;
    const first: Task = { ...task, objective: '后台任务', display_title: '后台任务', agents: [main] };
    const second: Task = { ...first, id: 'q7654321', objective: '请读取 https://example.org/ 的页面标题，只返回标题。' };
    const requests = [
      { ...message, task_id: first.id, content: '核对仓库目录' },
      { ...message, sequence: 2, id: 'm2345678', task_id: second.id, content: second.objective },
    ];
    mockCommon({ conversations: [conversation], messages: requests, tasks: [first, second] });
    vi.mocked(portalApi.task).mockImplementation(async id => id === first.id ? first : second);
    vi.mocked(portalApi.taskActivityPage).mockImplementation(async (id, scope) => ({
      task_id: id, agent_id: 'agentID' in scope ? scope.agentID : null, scope: 'agentID' in scope ? 'agent' : 'unassigned',
      items: 'agentID' in scope ? [taskActivityRecord('shared-record', { type: 'assistant_message',
        preview: id === first.id ? '已读取仓库目录。' : '已读取网页标题。' })] : [],
      watermarks: [], watermark_cursor: null, next_after_cursor: null, has_more_after: false, next_cursor: null,
    }));
    const readBody = vi.mocked(portalApi.taskActivityContentPage).mockImplementation(async (id, recordID) => ({
      id: recordID, source: 'dsh_checkpoint', completeness: 'complete', next_cursor: null,
      content: id === first.id ? '仓库中记录了三个目录。' : '网页标题为 Example Domain。',
    }));
    const user = userEvent.setup();
    renderPage();

    for (const [selected, title, preview, body, otherBody] of [
      [first.id, requests[0]!.content, '已读取仓库目录。', '仓库中记录了三个目录。', '网页标题为 Example Domain。'],
      [second.id, '读取 https://example.org/ 的页面标题', '已读取网页标题。', '网页标题为 Example Domain。', '仓库中记录了三个目录。'],
    ] as const) {
      const panel = await findTaskActivity(selected);
      expect(await within(panel).findByRole('heading', { name: title })).toBeInTheDocument();
      const row = await within(panel).findByRole('button', { name: '查看对话工作项' });
      expect(row).toHaveTextContent(preview);
      await user.click(row);
      expect(await within(panel).findByText(body)).toBeInTheDocument();
      expect(panel).not.toHaveTextContent(otherBody);
      expect(readBody).toHaveBeenCalledWith(selected, 'shared-record', undefined, expect.anything());
      await user.click(within(panel).getByRole('button', { name: '返回工作项' }));
      await waitFor(() => expect(within(panel).getByRole('button', { name: '查看对话工作项' })).toHaveFocus());
    }
  });

  it('places MAIN conversations among work items and opens their full scrollable details', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const objective = '请检查仓库结构，并说明当前能确认的结论。';
    const firstReply = taskActivityRecord('main-reply-first', { agent_id: mainAgentID, display_name: 'MAIN',
      type: 'assistant_message', title: 'Assistant message', preview: '我先检查仓库结构。', event_sequence: 1,
      created_at: '2026-10-22T08:00:01.000Z' });
    const secondReply = taskActivityRecord('main-reply-second', { agent_id: null, display_name: null,
      type: 'assistant_message', title: 'Assistant message', preview: '目前只能确认仓库首页可读。', event_sequence: 2,
      created_at: '2026-10-22T08:00:03.000Z' });
    const currentTask: Task = { ...task, objective, status: 'completed', finished_at: timestamp,
      steps: [taskToolStep('s0000001', 1, { agent_id: mainAgentID, title: '读取项目文件', created_at: '2026-10-22T08:00:02.000Z' })], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'idle', observed_at: timestamp,
        display_name: 'MAIN' },
    ] };
    const fullReply = `已核对到完整结果：\n${'仓库路径可见。'.repeat(40)}\nThe repository is ready to review.`;
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (taskID, scope) => ({
      task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
      scope: 'agentID' in scope ? 'agent' : 'unassigned',
      items: 'agentID' in scope ? [firstReply] : [secondReply], watermarks: [],
      watermark_cursor: 'main-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null,
    }));
    vi.spyOn(portalApi, 'taskActivityContentPage').mockResolvedValue({ id: secondReply.id, source: 'dsh_checkpoint',
      completeness: 'complete', content: fullReply, next_cursor: null });
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const work = within(activity).getByRole('region', { name: '任务工作项' });
    const mainTimeline = within(work).getByRole('list', { name: '主助手的工作项' });
    await waitFor(() => expect(within(mainTimeline).getAllByRole('button', { name: '查看对话工作项' })).toHaveLength(2));
    const conversations = within(mainTimeline).getAllByRole('button', { name: '查看对话工作项' });
    const recordedRow = conversations[1]!;
    expect(within(recordedRow).getByRole('img', { name: '已记录' })).toHaveAttribute('title', '已记录');
    expect(recordedRow).toHaveAccessibleDescription('已记录');
    expect(within(recordedRow).queryByText('已记录')).not.toBeInTheDocument();
    expect(work).not.toHaveTextContent(objective);
    expect(work).toHaveTextContent('我先检查仓库结构。');
    expect(Array.from(work.querySelectorAll('[data-task-activity-id], [data-task-step-id]')).map((item) =>
      item.getAttribute('data-task-activity-id') ?? item.getAttribute('data-task-step-id')))
      .toEqual([firstReply.id, 's0000001', secondReply.id]);
    expect(within(activity).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('region', { name: '验证依据与候选' })).not.toBeInTheDocument();

    const panel = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-detail')!;
    panel.scrollTop = 123;
    await user.click(recordedRow);
    const detail = await screen.findByRole('region', { name: 'Agent 记录详情' });
    const heading = within(detail).getByRole('heading', { name: '对话' });
    expect(within(heading.closest('header')!).queryByRole('img')).not.toBeInTheDocument();
    expect(heading).toHaveAccessibleDescription('已记录');
    expect(within(detail).queryByText('已记录')).not.toBeInTheDocument();
    await waitFor(() => expect(panel.scrollTop).toBe(0));
    expect(detail).not.toHaveTextContent(objective);
    await waitFor(() => expect(detail.querySelector('.chat-markdown')).toHaveTextContent(fullReply.replace(/\s+/gu, ' ').trim()));
    expect(detail.querySelector('pre')).toBeNull();
    expect(portalApi.taskActivityContentPage).toHaveBeenCalledWith(task.id, secondReply.id, undefined, expect.anything());
    await user.click(within(panel).getByRole('button', { name: /返回工作项/ }));
    await waitFor(() => expect(panel.scrollTop).toBe(123));
    expect(document.activeElement?.getAttribute('data-task-activity-id')).toBeTruthy();
  });

  it('keeps checkpoint order when different sources have unrelated sequences and save times', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const first = taskActivityRecord('checkpoint-first', { agent_id: mainAgentID, type: 'assistant_message', event_sequence: 1,
      created_at: '2026-10-22T08:00:03.000Z' });
    const second = taskActivityRecord('checkpoint-second', { agent_id: mainAgentID, type: 'assistant_message', event_sequence: 2,
      created_at: '2026-10-22T08:00:01.000Z' });
    const plan = taskActivityRecord('task-plan', { agent_id: mainAgentID, type: 'plan', event_sequence: 99,
      created_at: '2026-10-22T08:00:02.000Z' });
    const currentTask: Task = { ...task, status: 'completed', finished_at: timestamp, steps: [], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'idle', observed_at: timestamp,
        display_name: 'MAIN' },
    ] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (taskID, scope) => ({
      task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
      scope: 'agentID' in scope ? 'agent' : 'unassigned',
      items: 'agentID' in scope && scope.agentID === mainAgentID ? [second, plan, first] : [], watermarks: [],
      watermark_cursor: 'main-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null,
    }));
    renderPage();
    const activity = await findTaskActivity(task.id);
    await within(activity).findAllByRole('button', { name: '查看对话工作项' });
    expect(Array.from(activity.querySelectorAll('[data-task-activity-id]')).map((item) => item.getAttribute('data-task-activity-id')))
      .toEqual([plan.id, first.id, second.id]);
  });

  it('keeps plan records separate without exposing internal plan text', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const currentTask: Task = { ...task, status: 'completed', finished_at: timestamp, steps: [], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 2, role: 'main', status: 'idle', observed_at: timestamp,
        display_name: 'MAIN' },
    ] };
    const firstPlan = taskActivityRecord('main-plan-version-1', { agent_id: mainAgentID, display_name: 'MAIN', task_version: 1,
      type: 'plan', title: '执行计划 · 版本 1', preview: '先确认交付范围。', event_sequence: 1 });
    const secondPlan = taskActivityRecord('main-plan-version-2', { agent_id: mainAgentID, display_name: 'MAIN', task_version: 2,
      type: 'plan', title: '执行计划 · 版本 2', preview: '补充验证步骤。', event_sequence: 3 });
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (taskID, scope) => ({
      task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
      scope: 'agentID' in scope ? 'agent' : 'unassigned',
      items: 'agentID' in scope && scope.agentID === mainAgentID ? [firstPlan, secondPlan] : [], watermarks: [],
      watermark_cursor: 'synthetic-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null,
    }));
    vi.spyOn(portalApi, 'taskActivityContentPage').mockImplementation(async (_taskID, recordID) => ({
      id: recordID, source: 'task_plan', completeness: 'complete',
      content: recordID === firstPlan.id ? '计划版本一正文。' : '计划版本二正文。', next_cursor: null,
    }));
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    await waitFor(() => expect(activity.querySelector('[data-task-activity-id="main-plan-version-1"]')).not.toBeNull());
    const versionOne = activity.querySelector<HTMLElement>('[data-task-activity-id="main-plan-version-1"]')!;
    expect(activity.querySelector('[data-task-activity-id="main-plan-version-2"]')).not.toBeNull();
    expect(versionOne.closest('.task-agent-group')?.querySelector('h4')).toHaveTextContent('主助手');
    expect(activity.querySelectorAll('[data-task-activity-id^="main-plan-version-"]')).toHaveLength(2);

    await user.click(versionOne);
    await user.click(activity.querySelector<HTMLElement>('[data-task-activity-id="main-plan-version-2"]')!);
    expect(screen.queryByRole('region', { name: 'Agent 记录详情' })).not.toBeInTheDocument();
    expect(activity).not.toHaveTextContent(/计划版本[一二]正文/u);
    expect(portalApi.taskActivityContentPage).not.toHaveBeenCalled();
  });

  it('shows a child Agent return record inside its SUBAGENT group', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const subagentID = 'dsh-subagent-session-private';
    const currentTask: Task = { ...task, status: 'completed', finished_at: timestamp, steps: [], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'idle', observed_at: timestamp,
        display_name: 'MAIN' },
      { id: subagentID, parent_id: mainAgentID, step_id: null, task_revision: 1, role: 'subagent', status: 'idle', observed_at: timestamp,
        display_name: 'SUBAGENT 01' },
    ] };
    const returned = taskActivityRecord('subagent-return-record', { agent_id: subagentID, display_name: 'SUBAGENT 01',
      type: 'return', title: '页面核对结果', preview: '已完成页面入口核对。', status: 'recorded' });
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (taskID, scope) => ({
      task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
      scope: 'agentID' in scope ? 'agent' : 'unassigned',
      items: 'agentID' in scope && scope.agentID === subagentID ? [returned] : [], watermarks: [],
      watermark_cursor: 'synthetic-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null,
    }));
    vi.spyOn(portalApi, 'taskActivityContentPage').mockResolvedValue({
      id: returned.id, source: 'dsh_checkpoint', completeness: 'complete', content: '子 Agent 回传的核对结果。', next_cursor: null,
    });
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const returnItem = await within(activity).findByRole('button', { name: '查看对话工作项：协作结果' });
    expect(returnItem.closest('.task-agent-group')?.querySelector('h4')).toHaveTextContent('协作助手 01');
    expect(returnItem).toHaveAttribute('data-task-activity-id', returned.id);
    await user.click(returnItem);
    const detail = await screen.findByRole('region', { name: 'Agent 记录详情' });
    expect(await within(detail).findByText('子 Agent 回传的核对结果。')).toBeInTheDocument();
    expect(detail).not.toHaveTextContent('Agent SUBAGENT 01');
  });

  it('deduplicates an activity record repeated by incremental refresh using its stable ID', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const currentTask: Task = { ...task, status: 'completed', finished_at: timestamp, steps: [], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'idle', observed_at: timestamp,
        display_name: 'MAIN' },
    ] };
    const record = taskActivityRecord('stable-refreshed-activity', { agent_id: mainAgentID, display_name: 'MAIN',
      title: '持续记录的工作项', task_version: 1 });
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    let incrementalReads = 0;
    const pageRead = vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (taskID, scope, options = {}) => {
      const isMainAgent = 'agentID' in scope && scope.agentID === mainAgentID;
      if (isMainAgent && options.afterCursor) incrementalReads += 1;
      return {
        task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
        scope: 'agentID' in scope ? 'agent' : 'unassigned',
        items: isMainAgent ? [record] : [], watermarks: [],
        watermark_cursor: isMainAgent && options.afterCursor ? `main-watermark-${incrementalReads + 1}`
          : isMainAgent ? 'main-watermark-1' : 'unassigned-watermark',
        next_after_cursor: null, has_more_after: false, next_cursor: null,
      };
    });
    const view = renderPage();

    const activity = await findTaskActivity(task.id);
    await waitFor(() => expect(incrementalReads).toBe(1));
    expect(activity.querySelectorAll(`[data-task-activity-id="${record.id}"]`)).toHaveLength(1);

    await act(async () => { await view.client.invalidateQueries({ queryKey: ['task-activity-after'] }); });
    await waitFor(() => expect(incrementalReads).toBe(2));
    expect(pageRead).toHaveBeenCalledWith(task.id, { agentID: mainAgentID },
      { afterCursor: 'main-watermark-2' }, expect.anything());
    expect(activity.querySelectorAll(`[data-task-activity-id="${record.id}"]`)).toHaveLength(1);
  });

  it('does not let an older Task version replace a newer activity record during incremental refresh', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const currentTask: Task = { ...task, status: 'running', result: null, finished_at: null, steps: [], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 3, role: 'main', status: 'running', observed_at: timestamp,
        display_name: 'MAIN' },
    ] };
    const historical = taskActivityRecord('stable-activity-record', { agent_id: mainAgentID, display_name: 'MAIN', task_version: 1,
      title: '历史工作状态', status: 'recorded' });
    const newest = taskActivityRecord('stable-activity-record', { agent_id: mainAgentID, display_name: 'MAIN', task_version: 3,
      title: '新版工作状态', status: 'recorded' });
    const stale = taskActivityRecord('stable-activity-record', { agent_id: mainAgentID, display_name: 'MAIN', task_version: 2,
      title: '旧版工作状态', status: 'failed',
      content_state: 'unavailable' });
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    let incrementReads = 0;
    const pageRead = vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (taskID, scope, options = {}) => {
      const isMainAgent = 'agentID' in scope && scope.agentID === mainAgentID;
      if (isMainAgent && options.afterCursor) incrementReads += 1;
      let items: TaskActivityRecord[] = [];
      if (isMainAgent) {
        if (!options.afterCursor) items = [historical];
        else items = incrementReads === 1 ? [newest] : [stale];
      }
      return {
        task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
        scope: 'agentID' in scope ? 'agent' : 'unassigned',
        items, watermarks: [],
        watermark_cursor: options.afterCursor ? `watermark-${incrementReads + 1}` : 'watermark-1', next_after_cursor: null,
        has_more_after: false, next_cursor: null,
      };
    });
    const view = renderPage();

    const activity = await findTaskActivity(task.id);
    await waitFor(() => expect(activity.querySelector('[data-task-activity-id="stable-activity-record"]')).not.toBeNull());
    const latestRecord = activity.querySelector<HTMLElement>('[data-task-activity-id="stable-activity-record"]')!;
    await waitFor(() => expect(pageRead).toHaveBeenCalledWith(task.id, { agentID: mainAgentID },
      { afterCursor: 'watermark-1' }, expect.anything()));
    await act(async () => {
      await view.client.invalidateQueries({ queryKey: ['task-activity-after'] });
    });
    await waitFor(() => expect(incrementReads).toBeGreaterThanOrEqual(2));
    expect(within(latestRecord).getByRole('img', { name: '已记录' })).toBeInTheDocument();
    expect(activity.querySelectorAll('[data-task-activity-id="stable-activity-record"]')).toHaveLength(1);
    expect(within(activity).queryByText('读取失败')).not.toBeInTheDocument();
  });

  it('shows an explicit status when an activity record has no saved content', async () => {
    const mainAgentID = 'dsh-main-session-private';
    const currentTask: Task = { ...task, status: 'completed', steps: [], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'idle', observed_at: timestamp,
        display_name: 'MAIN' },
    ] };
    const unrecorded = taskActivityRecord('unrecorded-activity-record', { agent_id: mainAgentID, display_name: 'MAIN',
      title: '未保存的工作项', content_state: 'not_recorded', preview: null });
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    vi.spyOn(portalApi, 'taskActivityPage').mockImplementation(async (taskID, scope) => ({
      task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
      scope: 'agentID' in scope ? 'agent' : 'unassigned',
      items: 'agentID' in scope && scope.agentID === mainAgentID ? [unrecorded] : [], watermarks: [],
      watermark_cursor: 'synthetic-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null,
    }));
    vi.spyOn(portalApi, 'taskActivityContentPage').mockResolvedValue({
      id: unrecorded.id, source: 'dsh_checkpoint', completeness: 'not_recorded', content: null, next_cursor: null,
    });
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    await waitFor(() => expect(activity.querySelector('[data-task-activity-id="unrecorded-activity-record"]')).toHaveTextContent('未记录'));
    const row = activity.querySelector<HTMLElement>('[data-task-activity-id="unrecorded-activity-record"]')!;
    expect(within(row).queryByRole('img', { name: '已记录' })).not.toBeInTheDocument();
    expect(row).not.toHaveRole('button');
    await user.click(row);
    expect(screen.queryByRole('region', { name: 'Agent 记录详情' })).not.toBeInTheDocument();
    expect(portalApi.taskActivityContentPage).not.toHaveBeenCalled();
  });

  it.each(['unavailable', 'plan', 'reasoning', 'reasoning_summary', 'delegation'])(
    'does not expose internal %s activity title, preview or content', async (type) => {
    const mainAgentID = 'dsh-main-session-private';
    const currentTask: Task = { ...task, status: 'completed', steps: [], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'idle', observed_at: timestamp,
        display_name: 'MAIN' },
    ] };
    const diagnostic = taskActivityRecord('private-diagnostic', { agent_id: mainAgentID, type,
      title: 'Internal dispatch failure', preview: 'diagnostic_reason: probe_failure', status: 'completed' });
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue(currentTask);
    vi.mocked(portalApi.taskActivityPage).mockImplementation(async (taskID, scope) => ({
      task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
      scope: 'agentID' in scope ? 'agent' : 'unassigned',
      items: 'agentID' in scope && scope.agentID === mainAgentID ? [diagnostic] : [], watermarks: [],
      watermark_cursor: 'synthetic-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null,
    }));
    const read = vi.mocked(portalApi.taskActivityContentPage);
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    await waitFor(() => expect(activity.querySelector('[data-task-activity-id="private-diagnostic"]')).not.toBeNull());
    const item = activity.querySelector<HTMLElement>('[data-task-activity-id="private-diagnostic"]')!;
    expect(activity).not.toHaveTextContent(/Internal dispatch|diagnostic_reason/u);
    await user.click(item);
    expect(item).not.toHaveRole('button');
    expect(screen.queryByRole('region', { name: 'Agent 记录详情' })).not.toBeInTheDocument();
    expect(read).not.toHaveBeenCalled();
    });

  it.each(['wrong source', 'wrong id'] as const)('does not show conversation content from a %s', async (mismatch) => {
    const mainAgentID = 'dsh-main-session-private';
    const currentTask: Task = { ...task, status: 'completed', steps: [], agents: [
      { id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'idle', observed_at: timestamp,
        display_name: 'MAIN' },
    ] };
    const conversationRecord = taskActivityRecord('reply-record', { agent_id: mainAgentID, type: 'assistant_message', status: 'completed' });
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue(currentTask);
    vi.mocked(portalApi.taskActivityPage).mockImplementation(async (taskID, scope) => ({
      task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
      scope: 'agentID' in scope ? 'agent' : 'unassigned',
      items: 'agentID' in scope && scope.agentID === mainAgentID ? [conversationRecord] : [], watermarks: [],
      watermark_cursor: 'synthetic-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null,
    }));
    vi.mocked(portalApi.taskActivityContentPage).mockResolvedValue({
      id: mismatch === 'wrong id' ? 'wrong-record' : conversationRecord.id,
      source: mismatch === 'wrong source' ? 'task_events' : 'agent_checkpoint', completeness: 'complete',
      content: 'untrusted internal content', next_cursor: null,
    });
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    await user.click(await within(activity).findByRole('button', { name: '查看对话工作项' }));
    expect(await within(activity).findByText('记录来源暂无法确认。')).toBeInTheDocument();
    expect(activity).not.toHaveTextContent('untrusted internal content');
  });

  it('keeps a waiting tool activity separate from the task approval state', async () => {
    const approval = { id: 'k1234567', version: 1, kind: 'approval' as const, status: 'pending' as const,
      title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件',
      disclosures: unknownApprovalDisclosures, expires_at: null };
    const currentTask: Task = { ...task, status: 'waiting_user', result: null, finished_at: null, waiting_reason: 'approval',
      pending_request: approval, steps: [], agents: [{ display_name: 'MAIN', id: 'dsh-main-session-private', parent_id: null, step_id: null,
        task_revision: 1, role: 'main', status: 'running', observed_at: timestamp, activity_phase: 'tool', activity_state: 'waiting' }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();
    const approvalCard = await screen.findByRole('region', { name: '需要批准的操作' });
    expect(approvalCard.closest('.message-list')).not.toBeNull();
    const iframe = within(approvalCard).getByTitle('MCP App 操作审批');
    expect(iframe).toHaveAttribute('sandbox', 'allow-scripts');
    expect(iframe.getAttribute('srcdoc')).toContain('Morde 操作审批');
    expect(within(activity).queryByRole('region', { name: '当前进展' })).not.toBeInTheDocument();
    expect(within(activity).getByText('正在等待工具结果')).toBeInTheDocument();
    expect(activity).not.toHaveTextContent('工具：等待审批');
  });

  it('groups work items under the main assistant when the agent tree is invalid', async () => {
    const currentTask: Task = { ...task, status: 'running', result: null, finished_at: null,
      steps: [{ summary_truncated: false, id: 's1111111', sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'running',
        title: '运行工具', summary: '', created_at: timestamp, agent_id: 'unknown-agent' }],
      agents: [{ display_name: 'SUBAGENT 01', id: 'dsh-subagent-session-private', parent_id: 'missing-parent', step_id: null, task_revision: 1,
        role: 'subagent', status: 'running', observed_at: timestamp, activity_phase: 'tool', activity_state: 'waiting' }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(currentTask);
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).getByRole('list', { name: '主助手的工作项' })).toHaveTextContent('使用工具');
    expect(activity).not.toHaveTextContent('归属未确认');
    expect(activity).not.toHaveTextContent('工具：等待结果');
    expect(activity).not.toHaveTextContent('dsh-subagent-session-private');
  });

  it('associates user and assistant messages with hover metadata and keyboard access', async () => {
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    renderPage();

    const userMessage = await screen.findByRole('article', { name: '你的消息' });
    expect(userMessage).toHaveAttribute('tabindex', '0');
    expect(userMessage.querySelector('.chat-message-meta')).toBeNull();
    expect(userMessage.querySelector('button, [role="status"]')).toBeNull();
    const userMeta = userMessage.parentElement?.querySelector('.chat-message-meta');
    expect(userMeta).not.toBeNull();
    expect(within(userMeta as HTMLElement).getByLabelText(/消息时间：/)).toHaveAttribute('datetime', message.created_at);
    expect(within(userMeta as HTMLElement).getByRole('button', { name: '复制你的消息' })).toHaveClass('chat-message-copy');

    const response = await screen.findByRole('article', { name: 'Morde 的回复' });
    expect(response).toHaveAttribute('tabindex', '0');
    expect(response.querySelector('.chat-message-meta')).toBeNull();
    expect(response.querySelector('button, [role="status"]')).toBeNull();
    const responseMeta = response.parentElement?.querySelector('.chat-message-meta');
    expect(responseMeta).not.toBeNull();
    const time = within(responseMeta as HTMLElement).getByLabelText(/回复时间：/);
    expect(time).toHaveAttribute('datetime', reply.created_at);
    expect(time).toHaveClass('chat-message-time');
    expect(within(responseMeta as HTMLElement).getByRole('button', { name: '复制 Morde 回复' })).toHaveClass('chat-message-copy');
    const styles = readFileSync(resolve(process.cwd(), 'src/styles.css'), 'utf8');
    expect(styles).toMatch(/\.chat-message-meta\s*\{[^}]*opacity:\s*0;[^}]*visibility:\s*hidden/su);
    expect(styles).toMatch(/\.chat-message-row:hover\s+\.chat-message-meta,\s*\.chat-message-row:focus-within\s+\.chat-message-meta\s*\{\s*opacity:\s*1;\s*visibility:\s*visible;/u);
  });

  it('sends with Enter, keeps Shift+Enter as a newline, and keeps user metadata outside the bubble', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const accept = vi.mocked(portalApi.acceptConversationMessage);
    const user = userEvent.setup();
    renderPage();

    const userArticle = await screen.findByRole('article', { name: '你的消息' });
    expect(within(userArticle).queryByRole('time')).not.toBeInTheDocument();
    expect(userArticle.parentElement?.querySelector('.chat-message-meta')).not.toBeNull();
    const composer = await findReadyComposer();
    expect(composer).toHaveStyle({ resize: 'none' });
    await user.type(composer, '第一行');
    await user.keyboard('{Shift>}{Enter}{/Shift}');
    expect(composer).toHaveValue('第一行\n');
    expect(accept).not.toHaveBeenCalled();
    await user.type(composer, '第二行');
    await user.keyboard('{Enter}');

    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]?.[1].content).toBe('第一行\n第二行');
  });

  it('renders assistant Markdown while keeping user message text literal', async () => {
    mockCommon({ conversations: [conversation], messages: [
      { ...message, content: '**literal user text**' },
      { ...reply, content: '**已完成**\n\n- 搜索\n- 汇总' },
    ] });
    renderPage();

    await screen.findByText('已完成', {}, { timeout: 5000 });
    const articles = await screen.findAllByRole('article');
    expect(within(articles[0]!).getByText('**literal user text**')).toBeInTheDocument();
    expect(within(articles[0]!).queryByText('literal user text', { selector: 'strong' })).not.toBeInTheDocument();
    expect(within(articles[1]!).getByText('已完成').tagName).toBe('STRONG');
    expect(within(articles[1]!).getByRole('list').querySelectorAll('li')).toHaveLength(2);
  });

  it('collapses long user messages and lets the user expand and collapse them', async () => {
    const content = '长消息内容'.repeat(150);
    mockCommon({ conversations: [conversation], messages: [{ ...message, content }] });
    renderPage();

    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(within(article).getByText(content)).toBeInTheDocument();
    expect(within(article).getByText(content)).toHaveClass('chat-message-user-collapsed');
    const user = userEvent.setup();
    const expand = within(article).getByRole('button', { name: '显示更多' });
    expect(expand).toHaveAttribute('aria-expanded', 'false');
    await user.click(expand);
    expect(within(article).getByText(content)).not.toHaveClass('chat-message-user-collapsed');
    const collapse = within(article).getByRole('button', { name: '收起' });
    expect(collapse).toHaveAttribute('aria-expanded', 'true');
    await user.click(collapse);
    expect(within(article).getByText(content)).toHaveClass('chat-message-user-collapsed');
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
  });

  it('shows a download link for a personal attachment restored from the conversation', async () => {
    const attachmentID = 'pa_0123456789abcdef0123456789abcdef';
    mockCommon({ conversations: [conversation], messages: [{ ...message, task_id: undefined, attachment_ids: [attachmentID] }] });
    renderPage();
    const link = await screen.findByRole('link', { name: '下载附件 1' });
    expect(link).toHaveAttribute('href', `/api/personal-data/attachments/${attachmentID}`);
    expect(link).toHaveAttribute('download');
    expect(link.closest('article')).toBeInTheDocument();
    expect(link.closest('article')?.nextElementSibling).toHaveClass('chat-message-meta');
  });

  it('loads older history when scrolled to the top, deduplicates pages, and preserves the scroll anchor', async () => {
    mockCommon({ conversations: [conversation] });
    const older = { ...message, task_id: undefined };
    const newer = { ...reply, task_id: undefined };
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (_id, cursor) => cursor
      ? { items: [older, newer], next_cursor: null }
      : { items: [newer], next_cursor: 'older-page' });
    renderPage();
    expect(await screen.findByText('你好！')).toBeInTheDocument();
    expect(screen.getAllByText('你好！')).toHaveLength(1);
    expect(screen.queryByText('你好', { selector: 'p' })).not.toBeInTheDocument();
    expect(portalApi.conversationMessages).toHaveBeenCalledTimes(1);
    const view = document.querySelector<HTMLElement>('.conversation-view')!;
    Object.defineProperty(view, 'scrollHeight', { configurable: true, get: () => document.querySelectorAll('.chat-message-row').length * 100 });
    Object.defineProperty(view, 'clientHeight', { configurable: true, value: 50 });
    view.scrollTop = 0;
    fireEvent.scroll(view);
    expect(await screen.findByText('你好', { selector: 'p' })).toBeInTheDocument();
    expect(screen.getAllByText('你好！')).toHaveLength(1);
    expect(portalApi.conversationMessages).toHaveBeenCalledWith(conversation.id, 'older-page');
    await waitFor(() => expect(view.scrollTop).toBe(100));
  });

  it('keeps sending available when only older conversation history fails to load', async () => {
    const newest = { ...message, task_id: undefined, content: '当前对话可读取' };
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (_id, cursor) => {
      if (cursor) throw new ApiError({ message: 'older history unavailable', code: 'invalid_state', status: 409 });
      return { items: [newest], next_cursor: 'older-page' };
    });
    const user = userEvent.setup();
    renderPage();
    expect(await screen.findByText(newest.content)).toBeInTheDocument();
    const composer = await findReadyComposer();
    await user.type(composer, '继续当前对话');
    await user.click(screen.getByRole('button', { name: '加载更早消息' }));
    expect(await screen.findByRole('button', { name: '重试加载更早消息' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled();
  });

  it('opens the latest messages when switching conversations, even after reading history', async () => {
    const side = { ...conversation, id: 'c7654321', is_main: false, title: '另一个会话' };
    const mainReply = { ...reply, task_id: undefined };
    const sideUser = { ...message, id: 'm2345678', conversation_id: side.id, task_id: undefined, content: '旁聊内容' };
    const sideReply = { ...reply, id: 'm3456789', conversation_id: side.id, task_id: undefined, content: '旁聊回复' };
    mockCommon({ conversations: [conversation, side], messages: [message, mainReply], mainConversation: {
      status: 'ready', conversation_id: conversation.id, version: 1,
    } });
    let releaseSideMessages: (result: Awaited<ReturnType<typeof portalApi.conversationMessages>>) => void = () => {};
    const sideMessages = new Promise<Awaited<ReturnType<typeof portalApi.conversationMessages>>>((resolve) => { releaseSideMessages = resolve; });
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (conversationID) => conversationID === side.id
      ? sideMessages : { items: [message, mainReply], next_cursor: null });
    const user = userEvent.setup();
    renderPage();
    expect(await screen.findByText('你好！')).toBeInTheDocument();
    const view = document.querySelector<HTMLElement>('.conversation-view')!;
    Object.defineProperty(view, 'scrollHeight', { configurable: true, get: () => document.querySelectorAll('.chat-message-row').length * 100 });
    Object.defineProperty(view, 'clientHeight', { configurable: true, value: 50 });
    view.scrollTop = 70;
    fireEvent.scroll(view);

    await user.click(await screen.findByRole('button', { name: /另一个会话/ }));
    expect(await screen.findByRole('heading', { name: '另一个会话' })).toBeInTheDocument();
    await act(async () => releaseSideMessages({ items: [sideUser, sideReply], next_cursor: null }));
    expect(await screen.findByText(sideReply.content)).toBeInTheDocument();
    await waitFor(() => expect(view.scrollTop).toBe(200));
    view.scrollTop = 30;
    fireEvent.scroll(view);
    await user.click(screen.getByRole('button', { name: /主会话/ }));
    expect(await screen.findByRole('heading', { name: '主会话' })).toBeInTheDocument();
    await waitFor(() => expect(view.scrollTop).toBe(200));
    expect(screen.queryByRole('button', { name: /回到最新消息/ })).not.toBeInTheDocument();
  });

  it('follows late message layout changes only while the reader is at the latest messages', async () => {
    const observers = new Map<Element, () => void>();
    vi.stubGlobal('ResizeObserver', class {
      private readonly observed = new Set<Element>();
      constructor(private readonly callback: () => void) {}
      observe(element: Element) { this.observed.add(element); observers.set(element, this.callback); }
      disconnect() { for (const element of this.observed) observers.delete(element); }
    });
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    renderPage();
    await screen.findByText(reply.content);

    const view = document.querySelector<HTMLElement>('.conversation-view')!;
    const list = view.querySelector<HTMLElement>('.message-list')!;
    let height = 1000;
    Object.defineProperties(view, {
      scrollHeight: { configurable: true, get: () => height },
      clientHeight: { configurable: true, value: 200 },
    });
    view.scrollTop = 800;
    fireEvent.scroll(view);
    await waitFor(() => expect(observers.has(list)).toBe(true));
    height = 1200;
    act(() => observers.get(list)?.());
    expect(view.scrollTop).toBe(1200);

    view.scrollTop = 300;
    fireEvent.scroll(view);
    height = 1500;
    act(() => observers.get(list)?.());
    expect(view.scrollTop).toBe(300);
  });

  it('keeps the jump-to-latest control outside the scrollable message area', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    renderPage();
    await screen.findByText(message.content);

    const view = document.querySelector<HTMLElement>('.conversation-view')!;
    Object.defineProperty(view, 'scrollHeight', { configurable: true, value: 2000 });
    Object.defineProperty(view, 'clientHeight', { configurable: true, value: 400 });
    view.scrollTop = 0;
    fireEvent.scroll(view);

    const jump = await screen.findByRole('button', { name: /回到最新消息/ });
    const jumpRow = jump.closest<HTMLElement>('.assistant-jump-latest');
    expect(jumpRow).not.toBeNull();
    expect(view).not.toContainElement(jumpRow);
    expect(view.parentElement).toContainElement(jumpRow);
  });

  it('isolates composer text and model across side conversations', async () => {
    mockCommon({ hosts: [targetHost] });
    const user = userEvent.setup();
    renderPage();

    const composer = await findReadyComposer();
    await user.click(screen.getByRole('button', { name: '新建旁聊' }));
    await user.type(composer, '甲会话草稿');
    await user.selectOptions(screen.getByRole('combobox', { name: '选择 AI 模型' }), otherModel.id);
    await waitFor(() => expect([...assistantDraftRecords.values()].some((draft) => draft.content === '甲会话草稿')).toBe(true));

    await user.click(screen.getByRole('button', { name: '新建旁聊' }));
    await waitFor(() => expect(composer).toHaveValue(''));
    await user.type(composer, '乙会话草稿');
    await user.selectOptions(screen.getByRole('combobox', { name: '选择 AI 模型' }), model.id);
    await waitFor(() => expect([...assistantDraftRecords.values()].some((draft) => draft.content === '乙会话草稿')).toBe(true));

    const sidebar = await screen.findByRole('complementary', { name: '对话' });
    await user.click(within(sidebar).getByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: '恢复草稿：甲会话草稿' }));
    await waitFor(() => expect(composer).toHaveValue('甲会话草稿'));
    expect(screen.getByRole('combobox', { name: '选择 AI 模型' })).toHaveValue(otherModel.id);
    expect(screen.queryByRole('combobox', { name: '选择目标电脑' })).not.toBeInTheDocument();

    await user.click(await screen.findByRole('button', { name: '恢复草稿：乙会话草稿' }));
    await waitFor(() => expect(composer).toHaveValue('乙会话草稿'));
    expect(screen.getByRole('combobox', { name: '选择 AI 模型' })).toHaveValue(model.id);
    expect(screen.queryByRole('combobox', { name: '选择目标电脑' })).not.toBeInTheDocument();
  });

  it('keeps the latest draft when switching conversations while its save is still pending', async () => {
    const main = { ...conversation, id: 'c0000001', title: '主会话' };
    const side = { ...conversation, id: 'c0000002', is_main: false, title: '旁聊二' };
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    let releaseSave!: () => void;
    let saveStarted = false;
    const saveGate = new Promise<void>((resolve) => { releaseSave = resolve; });
    vi.mocked(assistantDraftStorage.put).mockImplementation(async (scope, draft) => {
      if (draft.id === side.id && draft.content === '旁聊最新输入') { saveStarted = true; await saveGate; }
      assistantDraftRecords.set(`${scope}\u0000${draft.id}`, draft);
    });
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.type(composer, '主会话草稿');
    await user.click(screen.getByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: /旁聊二/ }));
    await waitFor(() => expect(composer).toHaveValue(''));
    await user.type(composer, '旁聊旧内容');
    await waitFor(() => expect([...assistantDraftRecords.values()].some((draft) => draft.content === '旁聊旧内容')).toBe(true));

    act(() => {
      fireEvent.change(composer, { target: { value: '旁聊最新输入' } });
      fireEvent.click(screen.getByRole('button', { name: /主会话.*最近更新/ }));
    });
    await waitFor(() => expect(saveStarted).toBe(true));
    expect(screen.getByRole('heading', { name: '旁聊二' })).toBeInTheDocument();
    releaseSave();
    await waitFor(() => expect(composer).toHaveValue('主会话草稿'));
    await user.click(screen.getByRole('button', { name: /旁聊二/ }));
    await waitFor(() => expect(composer).toHaveValue('旁聊最新输入'));
  });

  it('keeps the current conversation and input when its draft cannot be saved', async () => {
    const main = { ...conversation, id: 'c0000001', title: '主会话' };
    const side = { ...conversation, id: 'c0000002', is_main: false, title: '旁聊二' };
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.click(screen.getByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: /旁聊二/ }));
    await waitFor(() => expect(composer).toHaveValue(''));
    vi.mocked(assistantDraftStorage.put).mockImplementation(async (scope, draft) => {
      if (draft.id === side.id) throw new Error('storage full');
      assistantDraftRecords.set(`${scope}\u0000${draft.id}`, draft);
    });
    act(() => {
      fireEvent.change(composer, { target: { value: '不可丢失的输入' } });
      fireEvent.click(screen.getByRole('button', { name: /主会话.*最近更新/ }));
    });
    expect(await screen.findByText('当前草稿尚未可靠保存，已留在此会话，请重试。')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: '旁聊二' })).toBeInTheDocument();
    expect(composer).toHaveValue('不可丢失的输入');
  });

  it('keeps an attachment removed when switching conversations immediately', async () => {
    const main = { ...conversation, id: 'c0000001', title: '主会话' };
    const side = { ...conversation, id: 'c0000002', is_main: false, title: '旁聊二' };
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    const scope = assistantComposerDraftScope(clientContract.capabilities.cloud_execution.service_instance_id, authUser.id);
    assistantDraftRecords.set(`${scope}\u0000${side.id}`, {
      id: side.id, conversationID: side.id, content: '旁聊内容', modelID: '', hostID: '', mcpConnectorIDs: [], updatedAt: 1,
      attachments: [{ id: 'attachment-1', name: 'local.txt', mediaType: 'text/plain', blob: new Blob(['local']),
        objectID: 'object-1', objectKey: 'object-key', uploadKey: 'upload-key', commitKey: 'commit-key' }],
    });
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.click(screen.getByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: /旁聊二/ }));
    const remove = await screen.findByRole('button', { name: '移除附件 local.txt' });
    act(() => {
      fireEvent.click(remove);
      fireEvent.click(screen.getByRole('button', { name: /主会话.*最近更新/ }));
    });
    await waitFor(() => expect(screen.getByRole('heading', { name: '主会话' })).toBeInTheDocument());
    await user.click(screen.getByRole('button', { name: /旁聊二/ }));
    await waitFor(() => expect(composer).toHaveValue('旁聊内容'));
    expect(screen.queryByRole('button', { name: '移除附件 local.txt' })).not.toBeInTheDocument();
  });

  it('keeps a staged attachment in its original draft when switching during a slow save', async () => {
    const main = { ...conversation, id: 'c0000001', title: '主会话' };
    const side = { ...conversation, id: 'c0000002', is_main: false, title: '旁聊二' };
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    let releaseSave!: () => void;
    let saveStarted = false;
    const saveGate = new Promise<void>((resolve) => { releaseSave = resolve; });
    vi.mocked(assistantDraftStorage.put).mockImplementation(async (scope, draft) => {
      if (draft.id === side.id && draft.attachments.some((item) => item.name === 'local.txt') && !saveStarted) {
        saveStarted = true;
        await saveGate;
      }
      assistantDraftRecords.set(`${scope}\u0000${draft.id}`, draft);
    });
    const forbiddenTransfer = () => Promise.reject(new Error('attachment transfer must not run'));
    const putChunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockImplementation(forbiddenTransfer);
    const user = userEvent.setup();
    renderPage();
    await findReadyComposer();
    await user.click(screen.getByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: /旁聊二/ }));
    await waitFor(() => expect(screen.getByRole('heading', { name: '旁聊二' })).toBeInTheDocument());
    act(() => {
      fireEvent.change(screen.getByLabelText('添加附件'), { target: { files: [new File(['local'], 'local.txt', { type: 'text/plain' })] } });
      fireEvent.click(screen.getByRole('button', { name: /主会话.*最近更新/ }));
    });
    await waitFor(() => expect(saveStarted).toBe(true));
    releaseSave();
    await waitFor(() => expect(screen.getByRole('heading', { name: '主会话' })).toBeInTheDocument());
    expect(screen.queryByRole('button', { name: '移除附件 local.txt' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /旁聊二/ }));
    expect(await screen.findByRole('button', { name: '移除附件 local.txt' })).toBeInTheDocument();
    expect(putChunk).not.toHaveBeenCalled();
  });

  it('keeps a dropped file in its original draft when preparation finishes after switching conversations', async () => {
    vi.stubGlobal('crypto', webcrypto);
    const main = { ...conversation, id: 'c0000001', title: '主会话' };
    const side = { ...conversation, id: 'c0000002', is_main: false, title: '旁聊二' };
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    let finishDocument!: (value: unknown) => void;
    const documentReady = new Promise((resolve) => { finishDocument = resolve; });
    const destroyDocument = vi.fn().mockResolvedValue(undefined);
    pdfMock.getDocument.mockReturnValue({ promise: documentReady, destroy: destroyDocument });
    const createUpload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload');
    const user = userEvent.setup();
    renderPage();
    await findReadyComposer();
    await user.click(screen.getByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: /旁聊二/ }));
    await waitFor(() => expect(screen.getByRole('heading', { name: '旁聊二' })).toBeInTheDocument());
    const file = new File(['local PDF bytes'], 'slow.pdf', { type: 'application/pdf' });
    const form = (await findReadyComposer()).closest('form');
    expect(form).not.toBeNull();
    fireEvent.drop(form!, { dataTransfer: fileDragDataTransfer([file]) });
    await waitFor(() => expect(pdfMock.getDocument).toHaveBeenCalled());
    await user.click(screen.getByRole('button', { name: /主会话.*最近更新/ }));
    await waitFor(() => expect(screen.getByRole('heading', { name: '主会话' })).toBeInTheDocument());

    await act(async () => finishDocument({ numPages: 1, getPage: async () => ({
      getTextContent: async () => ({ items: [{ str: '拖放得到的本地合成内容' }] }), cleanup: vi.fn(),
    }) }));
    await waitFor(() => expect(assistantDraftRecords.get(`${assistantComposerDraftScope(
      clientContract.capabilities.cloud_execution.service_instance_id, authUser.id,
    )}\u0000${side.id}`)?.attachments[0]?.name).toBe('slow.pdf.txt'));

    await user.click(screen.getByRole('button', { name: /旁聊二/ }));
    expect(await screen.findByRole('button', { name: '移除附件 slow.pdf.txt' })).toBeInTheDocument();
    expect(screen.getByText('slow.pdf · 已提取文字')).toBeInTheDocument();
    expect(destroyDocument).toHaveBeenCalledOnce();
    expect(createUpload).not.toHaveBeenCalled();
  });

  it('does not restore a removed attachment when its local preparation finishes later', async () => {
    const main = { ...conversation, id: 'c0000001', title: '主会话' };
    const side = { ...conversation, id: 'c0000002', is_main: false, title: '旁聊二' };
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    let finishDocument!: (value: unknown) => void;
    const documentReady = new Promise((resolve) => { finishDocument = resolve; });
    const destroyDocument = vi.fn().mockResolvedValue(undefined);
    pdfMock.getDocument.mockReturnValue({ promise: documentReady, destroy: destroyDocument });
    const putChunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockRejectedValue(new Error('attachment transfer must not run'));
    const user = userEvent.setup();
    renderPage();
    await findReadyComposer();
    await user.click(screen.getByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: /旁聊二/ }));
    await waitFor(() => expect(screen.getByRole('heading', { name: '旁聊二' })).toBeInTheDocument());
    fireEvent.change(screen.getByLabelText('添加附件'), { target: { files: [new File(['local'], 'local.pdf', { type: 'application/pdf' })] } });
    await waitFor(() => expect(pdfMock.getDocument).toHaveBeenCalled());
    await user.click(await screen.findByRole('button', { name: '移除附件 local.pdf' }));
    await user.click(screen.getByRole('button', { name: /主会话.*最近更新/ }));
    await waitFor(() => expect(screen.getByRole('heading', { name: '主会话' })).toBeInTheDocument());
    finishDocument({ numPages: 1, getPage: async () => ({
      getTextContent: async () => ({ items: [{ str: '本地合成内容' }] }), cleanup: vi.fn(),
    }) });
    await waitFor(() => expect(destroyDocument).toHaveBeenCalled());
    await waitFor(() => expect([...assistantDraftRecords.values()].find((draft) => draft.id === side.id)?.attachments).toEqual([]));
    await user.click(screen.getByRole('button', { name: /旁聊二/ }));
    await waitFor(() => expect(screen.getByRole('heading', { name: '旁聊二' })).toBeInTheDocument());
    expect(screen.queryByRole('button', { name: /移除附件 local.pdf/ })).not.toBeInTheDocument();
    expect(putChunk).not.toHaveBeenCalled();
  });

  it('restores a saved local side-conversation draft after remounting the assistant page', async () => {
    mockCommon();
    const user = userEvent.setup();
    const first = renderPage();
    await user.type(await findReadyComposer(), '刷新后还要恢复');
    await waitFor(() => expect([...assistantDraftRecords.values()].some((draft) => draft.content === '刷新后还要恢复')).toBe(true));
    first.unmount();

    renderPage();
    await user.click(await screen.findByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: '恢复草稿：刷新后还要恢复' }));
    expect(await findReadyComposer()).toHaveValue('刷新后还要恢复');
  });

  it('hydrates an existing conversation draft when StrictMode replays effects', async () => {
    mockCommon({ conversations: [conversation] });
    const scope = assistantComposerDraftScope(clientContract.capabilities.cloud_execution.service_instance_id, authUser.id);
    assistantDraftRecords.set(`${scope}\u0000${conversation.id}`, {
      id: conversation.id, conversationID: conversation.id, content: '恢复之前的会话草稿', modelID: '', hostID: '',
      mcpConnectorIDs: [], attachments: [], updatedAt: Date.now(),
    });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });

    render(<StrictMode><QueryClientProvider client={client}><ToastProvider><ToastNoticeCenter /><MemoryRouter initialEntries={['/assistant']}><Assistant /></MemoryRouter></ToastProvider></QueryClientProvider></StrictMode>);

    expect(await findReadyComposer()).toHaveValue('恢复之前的会话草稿');
  });

  it('keeps a newer composer edit when a delayed draft read completes', async () => {
    mockCommon({ conversations: [conversation], mainConversation: { status: 'ready', conversation_id: conversation.id, version: 1 } });
    let finishDraft!: (draft: AssistantComposerDraft | null) => void;
    vi.spyOn(assistantDraftStorage, 'get').mockImplementation(() => new Promise((resolve) => { finishDraft = resolve; }));
    const user = userEvent.setup();
    renderPage();

    const composer = await screen.findByRole('textbox', { name: '消息内容' });
    await waitFor(() => expect(finishDraft).toBeTypeOf('function'));
    fireEvent.change(composer, { target: { value: '较新的输入' } });
    await act(async () => finishDraft({
      id: conversation.id, conversationID: conversation.id, content: '旧草稿', modelID: '', hostID: '',
      mcpConnectorIDs: [], attachments: [], updatedAt: Date.now(),
    }));

    await waitFor(() => expect(composer).toBeEnabled());
    expect(composer).toHaveValue('较新的输入');
    await user.type(composer, '仍可继续输入');
    expect(composer).toHaveValue('较新的输入仍可继续输入');
  });

  it('keeps a locally staged attachment in its draft across a page remount without uploading it', async () => {
    mockCommon();
    const forbiddenTransfer = () => Promise.reject(new Error('attachment upload must not run in this test'));
    const replaceObject = vi.spyOn(portalApi, 'replacePersonalObject').mockImplementation(forbiddenTransfer);
    const createUpload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload').mockImplementation(forbiddenTransfer);
    const putChunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockImplementation(forbiddenTransfer);
    const commitUpload = vi.spyOn(portalApi, 'commitPersonalAttachment').mockImplementation(forbiddenTransfer);
    const user = userEvent.setup();
    const first = renderPage();
    await findReadyComposer();
    await user.upload(screen.getByLabelText('添加附件'), new File(['local sample'], 'note.txt', { type: 'text/plain' }));
    await waitFor(() => expect([...assistantDraftRecords.values()].some((draft) => draft.attachments.some((attachment) => attachment.name === 'note.txt'))).toBe(true));
    first.unmount();

    renderPage();
    await user.click(await screen.findByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: '恢复草稿：新旁聊草稿' }));
    expect(await screen.findByText('note.txt')).toBeInTheDocument();
    expect(replaceObject).not.toHaveBeenCalled();
    expect(createUpload).not.toHaveBeenCalled();
    expect(putChunk).not.toHaveBeenCalled();
    expect(commitUpload).not.toHaveBeenCalled();
  });

  it('shows model errors in the top-left notice without retry controls', async () => {
    mockCommon();
    vi.mocked(portalApi.modelConnections).mockRejectedValueOnce(new Error('读取失败')).mockResolvedValue({ items: [model], configuration_status: 'configured' });
    const view = renderPage();

    const error = await screen.findByRole('alert');
    const composer = screen.getByRole('region', { name: '发送对话消息' });
    expect(error).toHaveTextContent(/无法读取模型：读取失败/);
    expect(error.closest('.error-notice-overlay')).toBeInTheDocument();
    expect(composer).not.toContainElement(error);
    expect(composer.querySelector('form')).toBeInTheDocument();
    expect(within(error).queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    await act(async () => { await view.client.invalidateQueries({ queryKey: ['model-connections'] }); });
    await waitFor(() => expect(screen.queryByText(/无法读取模型：读取失败/)).not.toBeInTheDocument());
  });

  it('shows one consolidated top-left error when several assistant reads fail with network errors', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const networkFailure = () => Promise.reject(new SyntaxError('服务器响应格式异常'));
    vi.spyOn(portalApi, 'capabilities').mockImplementation(networkFailure);
    vi.spyOn(portalApi, 'conversations').mockImplementation(networkFailure);
    vi.spyOn(portalApi, 'modelConnections').mockImplementation(networkFailure);
    vi.spyOn(portalApi, 'preferences').mockImplementation(networkFailure);
    vi.spyOn(portalApi, 'hosts').mockImplementation(networkFailure);
    renderPage();

    const error = await screen.findByRole('alert');
    expect(error).toHaveTextContent('网络异常，部分对话数据暂时无法读取。');
    expect(error.closest('.error-notice-overlay')).toBeInTheDocument();
    expect(error.closest('.assistant-page')).toBeNull();
    expect(within(error).queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    expect(screen.getAllByText('网络异常，部分对话数据暂时无法读取。')).toHaveLength(1);
    expect(screen.queryByText(/无法读取模型：/)).not.toBeInTheDocument();
  });

  it('only reports an unavailable tool list when the user tries to use tools', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const connectors = vi.spyOn(portalApi, 'mcpConnectors').mockRejectedValue(new TypeError('Failed to fetch'));
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (id, body) => acceptedReceipt(id, body));
    const user = userEvent.setup();
    renderPage(null, true);

    const composer = await findReadyComposer();
    const tools = await screen.findByRole('button', { name: '工具' });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    expect(screen.queryByText('网络异常，部分对话数据暂时无法读取。')).not.toBeInTheDocument();
    await user.type(composer, '普通聊天');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('mcp_connector_ids');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();

    await user.click(tools);
    const connectorError = await screen.findByRole('alert');
    expect(connectorError).toHaveTextContent('暂时无法读取工具连接，请稍后重试。');
    expect(connectorError.closest('.error-notice-overlay')).toBeInTheDocument();
    expect(composer.closest('form')).not.toContainElement(connectorError);
    expect(connectors).toHaveBeenCalledTimes(2);
  });

  it('keeps an already selected tool in the message when the connector list becomes unavailable', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const connectors = vi.mocked(portalApi.mcpConnectors).mockResolvedValue({ items: [mcpConnector] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (id, body) => acceptedReceipt(id, body));
    const user = userEvent.setup();
    const view = renderPage(null, true);

    const composer = await findReadyComposer();
    await user.click(await screen.findByText('工具', { selector: 'summary' }));
    await user.click(await screen.findByRole('checkbox', { name: '日历工具' }));
    connectors.mockRejectedValue(new TypeError('Failed to fetch'));
    await act(async () => { await view.client.invalidateQueries({ queryKey: ['mcp-connectors'] }); });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    await user.type(composer, '查询日历');
    await user.click(screen.getByRole('button', { name: '发送' }));

    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '查询日历', mcp_connector_ids: [mcpConnector.id] });
    const connectorError = await screen.findByRole('alert');
    expect(connectorError).toHaveTextContent('已选工具将由服务端核验');
    expect(composer.closest('form')).not.toContainElement(connectorError);
  });

  it('recovers the tool selection after the user retries an unavailable list', async () => {
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.mcpConnectors).mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockResolvedValue({ items: [mcpConnector] });
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: '工具' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('暂时无法读取工具连接');
    await user.click(screen.getByRole('button', { name: '工具' }));
    await user.click(await screen.findByText('工具', { selector: 'summary' }));
    expect(await screen.findByRole('checkbox', { name: '日历工具' })).toBeEnabled();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('allows a previously selected tool to be removed while the list cannot be refreshed', async () => {
    mockCommon({ conversations: [conversation] });
    const connectors = vi.mocked(portalApi.mcpConnectors).mockResolvedValue({ items: [mcpConnector] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (id, body) => acceptedReceipt(id, body));
    const user = userEvent.setup();
    const view = renderPage();
    const composer = await findReadyComposer();
    const tools = await screen.findByText('工具', { selector: 'summary' });
    await user.click(tools);
    await user.click(await screen.findByRole('checkbox', { name: '日历工具' }));
    await user.click(tools);

    connectors.mockRejectedValue(new TypeError('Failed to fetch'));
    await act(async () => { await view.client.invalidateQueries({ queryKey: ['mcp-connectors'] }); });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    await user.click(tools);
    expect(await screen.findByRole('alert')).toHaveTextContent('暂时无法读取工具连接');
    await user.click(screen.getByRole('checkbox', { name: '日历工具' }));
    await user.type(composer, '普通聊天');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('mcp_connector_ids');
  });

  it('lets the user remove a selected tool when it disappears from the list', async () => {
    mockCommon({ conversations: [conversation] });
    const connectors = vi.mocked(portalApi.mcpConnectors).mockResolvedValue({ items: [mcpConnector] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (id, body) => acceptedReceipt(id, body));
    const user = userEvent.setup();
    const view = renderPage();
    const composer = await findReadyComposer();
    await user.click(await screen.findByText('工具', { selector: 'summary' }));
    await user.click(await screen.findByRole('checkbox', { name: '日历工具' }));

    connectors.mockResolvedValue({ items: [] });
    await act(async () => { await view.client.invalidateQueries({ queryKey: ['mcp-connectors'] }); });
    const unavailable = await screen.findByRole('checkbox', { name: '已选工具 1（状态待核对）' });
    expect(unavailable).toBeChecked();
    await user.click(unavailable);
    await user.type(composer, '普通聊天');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('mcp_connector_ids');
  });

  it('shows main conversation initialization failures without a retry button', async () => {
    mockCommon({ mainConversation: { status: 'uninitialized', conversation_id: null, version: 0 } });
    const ensure = vi.mocked(portalApi.ensureMainConversation);
    ensure.mockRejectedValueOnce(new ApiError({ message: '服务暂不可用', code: 'service_unavailable', status: 503 }))
      .mockResolvedValue({ status: 'ready', conversation_id: conversation.id, version: 1 });
    renderPage(null, true);

    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('服务暂不可用');
    expect(alert.closest('.error-notice-overlay')).toBeInTheDocument();
    expect(screen.getByText('正在初始化主会话…')).toBeInTheDocument();
    expect(screen.queryByText('初始化失败 · 可重试')).not.toBeInTheDocument();
    expect(within(alert).queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    expect(ensure).toHaveBeenCalledOnce();
  });

  it('keeps a main-conversation API error in the welcome state without service-status UI', async () => {
    mockCommon();
    const mainConversation = vi.spyOn(portalApi, 'mainConversation')
      .mockRejectedValueOnce(new Error('主会话接口暂不可用'))
      .mockResolvedValue({ status: 'selection_required', conversation_id: null, version: 0 });
    const user = userEvent.setup();
    renderPage();

    expect(await screen.findByRole('heading', { name: '暂时无法连接' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /查看服务状态/ })).not.toBeInTheDocument();
    expect(document.querySelector('.assistant-service-status-panel')).toBeNull();
    await user.click(within(document.querySelector('.assistant-welcome')!).getByRole('button', { name: '重试读取主会话' }));
    await waitFor(() => expect(mainConversation).toHaveBeenCalledTimes(2));
    expect(await screen.findByRole('heading', { name: '选择主会话' })).toBeInTheDocument();
  });

  it('builds a same-Host task-auth URL and rejects unsafe Workbench origins', () => {
    const url = new URL(resolveTaskObservationURL('opaque-ticket-123456', targetHost.url, targetHost.id, 'portal.example.test'));
    expect(url.origin).toBe(new URL(targetHost.url).origin);
    expect(url.pathname).toBe('/__ch/task-auth');
    expect(url.searchParams.get('ticket')).toBe('opaque-ticket-123456');
    expect(() => resolveTaskObservationURL('opaque-ticket-123456', 'http://evil.example.test', targetHost.id, 'portal.example.test'))
      .toThrow('Workbench 地址不符合安全规则');
    expect(() => resolveTaskObservationURL('opaque-ticket-123456', `${targetHost.url}/other`, targetHost.id, 'portal.example.test'))
      .toThrow('Workbench 地址不符合安全规则');
    expect(() => resolveTaskObservationURL('short', targetHost.url, targetHost.id, 'portal.example.test'))
      .toThrow('Task 观察票据格式无效');
    const local = new URL(resolveTaskObservationURL('opaque-ticket-123456', `http://${targetHost.id}.hosts.localhost`, targetHost.id, '127.0.0.1'));
    expect(local.origin).toBe(`http://${targetHost.id}.hosts.localhost`);
    expect(local.pathname).toBe('/__ch/task-auth');
  });

  it('records PC delivery only after a completed reply stays visible for the full observation window', async () => {
    const observers: TestIntersectionObserver[] = [];
    class TestIntersectionObserver {
      private target: Element | null = null;
      constructor(private readonly callback: IntersectionObserverCallback) { observers.push(this); }
      observe(target: Element) { this.target = target; }
      disconnect() { this.target = null; }
      notify(ratio: number) {
        if (!this.target) throw new Error('no observed message target');
        this.callback([{ target: this.target, isIntersecting: ratio >= 0.25, intersectionRatio: ratio } as IntersectionObserverEntry],
          this as unknown as IntersectionObserver);
      }
    }
    vi.stubGlobal('IntersectionObserver', TestIntersectionObserver);
    const observeReply = vi.spyOn(portalApi, 'observeTaskReplyInPC').mockResolvedValue();
    const completedReply = { ...reply, task_id: task.id, output_status: 'completed' as const,
      output_task_revision: 4, output_result_event_sequence: 8 };
    mockCommon({ conversations: [conversation], messages: [message, completedReply] });
    renderPage();

    await screen.findByText('你好！');
    await waitFor(() => expect(observers.length).toBeGreaterThan(0));
    const observer = observers.at(-1);
    if (!observer) throw new Error('no intersection observer was created');
    act(() => observer.notify(0.5));
    await new Promise((resolve) => window.setTimeout(resolve, 350));
    act(() => observer.notify(0.1));
    await new Promise((resolve) => window.setTimeout(resolve, 400));
    expect(observeReply).not.toHaveBeenCalled();

    act(() => observer.notify(0.5));
    await waitFor(() => expect(observeReply).toHaveBeenCalledOnce(), { timeout: 1_500 });
    expect(observeReply).toHaveBeenCalledWith(task.id, completedReply.id, 4);
  });

  it('records a Task result read only after the exact published final message is visible', async () => {
    const observers: { notify: (visible: boolean) => void }[] = [];
    class ResultReadIntersectionObserver {
      private target: Element | null = null;
      constructor(private readonly callback: IntersectionObserverCallback) { observers.push(this); }
      observe(target: Element) { this.target = target; }
      disconnect() { this.target = null; }
      notify(visible: boolean) {
        if (!this.target) throw new Error('no observed message target');
        const box = { height: visible ? 80 : 0, width: visible ? 120 : 0 };
        this.callback([{ target: this.target, isIntersecting: visible, intersectionRatio: visible ? 0.5 : 0,
          intersectionRect: box, boundingClientRect: { height: 120, width: 180 } } as IntersectionObserverEntry],
          this as unknown as IntersectionObserver);
      }
    }
    vi.stubGlobal('IntersectionObserver', ResultReadIntersectionObserver);
    const finalTask: Task = {
      ...task, current_revision: 4, desired_revision: 4, result_message_pending: false, result_message_published: true,
      outcome: { version: 1, state: 'published', kind: 'final', task_revision: 4, message_id: reply.id },
    };
    const recordRead = vi.spyOn(portalApi, 'recordConversationResultReadReceipt').mockResolvedValue();
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(finalTask);
    renderPage();

    await screen.findByText(reply.content);
    await waitFor(() => expect(observers.length).toBeGreaterThan(0));
    const observer = observers.at(-1);
    if (!observer) throw new Error('no result visibility observer was created');
    act(() => observer.notify(false));
    await new Promise((resolve) => window.setTimeout(resolve, 750));
    expect(recordRead).not.toHaveBeenCalled();

    act(() => observer.notify(true));
    await waitFor(() => expect(recordRead).toHaveBeenCalledOnce(), { timeout: 1_500 });
    expect(recordRead).toHaveBeenCalledWith({
      conversation_id: conversation.id, task_id: task.id, task_revision: 4, message_id: reply.id,
    });
  });

  it('records result confirmation only after the user explicitly clicks the button', async () => {
    const finalTask: Task = {
      ...task, current_revision: 4, desired_revision: 4, result_message_pending: false, result_message_published: true,
      outcome: { version: 1, state: 'published', kind: 'final', task_revision: 4, message_id: reply.id,
        confirmation: { state: 'pending', confirmed_at: null } },
    };
    const capabilities = clientContract.capabilities.cloud_execution;
    const confirmResult = vi.spyOn(portalApi, 'confirmConversationResult').mockResolvedValue();
    const recordRead = vi.spyOn(portalApi, 'recordConversationResultReadReceipt').mockResolvedValue();
    mockCommon({ conversations: [conversation], messages: [message, reply], capabilities: {
      ...capabilities, supported_features: [...capabilities.supported_features, 'conversation_result_confirmations_v1'],
    } });
    vi.spyOn(portalApi, 'task').mockResolvedValue(finalTask);
    renderPage();

    await screen.findByText(reply.content);
    const confirmButton = await screen.findByRole('button', { name: '确认收到结果' });
    expect(confirmResult).not.toHaveBeenCalled();
    expect(recordRead).not.toHaveBeenCalled();
    fireEvent.click(confirmButton);
    await waitFor(() => expect(confirmResult).toHaveBeenCalledOnce());
    expect(confirmResult).toHaveBeenCalledWith({
      conversation_id: conversation.id, task_id: task.id, task_revision: 4, message_id: reply.id,
    });
    expect(await screen.findByText('已确认收到')).toBeInTheDocument();
  });

  it('does not treat a published stage reply as the final Task result read', async () => {
    const stageTask: Task = {
      ...task, current_revision: 4, desired_revision: 4, result_message_pending: false, result_message_published: true,
      outcome: { version: 1, state: 'published', kind: 'stage', task_revision: 4, message_id: reply.id },
    };
    const recordRead = vi.spyOn(portalApi, 'recordConversationResultReadReceipt').mockResolvedValue();
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(stageTask);
    renderPage();

    await screen.findByText(reply.content);
    expect(recordRead).not.toHaveBeenCalled();
  });

  it('does not offer a legacy Workbench observation action from Task Dynamics', async () => {
    const hostTask = { ...task, status: 'running' as const, result: null, host_id: targetHost.id, finished_at: null };
    mockCommon({ conversations: [conversation], messages: [message], hosts: [targetHost] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(hostTask);
    const observationTicket = vi.spyOn(portalApi, 'taskWorkbenchObservationTicket');
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('button', { name: /Workbench/ })).not.toBeInTheDocument();
    expect(observationTicket).not.toHaveBeenCalled();
  });

  it('uses the server main conversation while keeping the local recent conversation as a display hint', async () => {
    const recent = { ...conversation, id: 'c7654321', is_main: false, title: '本机最近会话' };
    mockCommon({ conversations: [conversation, recent], messages: [message, reply], mainConversation: { status: 'ready', conversation_id: conversation.id, version: 3 } });
    const serviceInstanceID = clientContract.capabilities.cloud_execution.service_instance_id;
    localStorage.setItem(assistantRecentConversationKey(serviceInstanceID, authUser.id), recent.id);
    const getTask = vi.spyOn(portalApi, 'task').mockResolvedValue(task);

    renderPage();

    expect(await screen.findByRole('heading', { name: '主会话' })).toBeInTheDocument();
    expect(await screen.findByText('本机最近查看')).toBeInTheDocument();
    await waitFor(() => expect(getTask).toHaveBeenCalledWith(task.id));
    expect(await screen.findByText('你好！')).toBeInTheDocument();
  });

  it('keeps the last known main conversation visible when conversation history cannot load', async () => {
    const serviceInstanceID = clientContract.capabilities.cloud_execution.service_instance_id;
    localStorage.setItem(assistantMainConversationCacheKey(authUser.id), JSON.stringify({ conversationID: conversation.id, serviceInstanceID }));
    mockCommon();
    vi.spyOn(portalApi, 'conversations').mockRejectedValue(new TypeError('Failed to fetch'));
    vi.spyOn(portalApi, 'mainConversation').mockRejectedValue(new TypeError('Failed to fetch'));
    vi.spyOn(portalApi, 'conversation').mockRejectedValue(new TypeError('Failed to fetch'));

    renderPage();

    const sidebar = screen.getByRole('complementary', { name: '对话' });
    const main = await within(sidebar).findByRole('button', { name: /^主会话/ });
    expect(main).toHaveClass('is-selected');
    expect(within(sidebar).getByText('正在读取旁聊…')).toBeInTheDocument();
    expect(await screen.findByText('网络异常，部分对话数据暂时无法读取。')).toBeInTheDocument();
    expect(within(sidebar).queryByText('对话列表暂不可用')).not.toBeInTheDocument();
    expect(within(sidebar).getByRole('button', { name: '新建旁聊' })).toBeEnabled();
  });

  it('does not use a cached main conversation from another service instance', async () => {
    localStorage.setItem(assistantMainConversationCacheKey(authUser.id), JSON.stringify({
      conversationID: conversation.id, serviceInstanceID: 'different-service',
    }));
    mockCommon();
    vi.spyOn(portalApi, 'conversations').mockRejectedValue(new TypeError('Failed to fetch'));
    vi.spyOn(portalApi, 'mainConversation').mockRejectedValue(new TypeError('Failed to fetch'));

    renderPage();

    const sidebar = screen.getByRole('complementary', { name: '对话' });
    expect(await within(sidebar).findByText('正在读取旁聊…')).toBeInTheDocument();
    expect(within(sidebar).getByText('正在读取主会话…')).toBeInTheDocument();
    expect(within(sidebar).queryByRole('button', { name: '重试读取主会话' })).not.toBeInTheDocument();
    expect(await screen.findByText('网络异常，部分对话数据暂时无法读取。')).toBeInTheDocument();
  });

  it('pins the main conversation and reveals side conversations five at a time in latest activity order', async () => {
    const main = { ...conversation, id: 'c0000001', title: '我的主会话', updated_at: '2026-10-22T07:00:00.000Z' };
    const side = Array.from({ length: 15 }, (_, index) => ({
      ...conversation,
      id: `c${String(index + 10).padStart(7, '0')}`,
      is_main: false,
      title: `旁路 ${index + 1}`,
      updated_at: new Date(Date.parse(timestamp) - index * 60_000).toISOString(),
    }));
    mockCommon({ mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    vi.spyOn(portalApi, 'conversation').mockResolvedValue(main);
    const list = vi.spyOn(portalApi, 'conversations').mockImplementation(async (cursor) => cursor === 'cursor-2'
      ? { items: side.slice(5, 10), next_cursor: 'cursor-3' }
      : cursor === 'cursor-3' ? { items: side.slice(10), next_cursor: null }
        : { items: [side[4]!, side[0]!, side[3]!, side[1]!, side[2]!], next_cursor: 'cursor-2' });
    const user = userEvent.setup();

    renderPage();

    const sidebar = screen.getByRole('complementary', { name: '对话' });
    await waitFor(() => expect(within(sidebar).getByRole('button', { name: /^主会话/ })).toBeInTheDocument());
    expect(sidebar.querySelector('.conversation-row')?.textContent).toContain('主会话');
    const sideGroup = within(sidebar).getByText('旁聊').closest('details')!;
    expect(sideGroup.open).toBe(false);
    expect(sideGroup).not.toHaveAttribute('open');
    await user.click(within(sideGroup).getByText('旁聊'));
    expect(sideGroup.open).toBe(true);
    expect(within(sideGroup).getAllByRole('button').filter((button) => button.classList.contains('conversation-item')))
      .toHaveLength(5);
    const sideTitles = () => within(sideGroup).getAllByRole('button').filter((button) => button.classList.contains('conversation-item'))
      .map((button) => button.querySelector('strong')?.textContent);
    expect(sideTitles()).toEqual(side.slice(0, 5).map((item) => item.title));
    expect(within(sideGroup).getByRole('button', { name: /旁路 1/ })).toBeInTheDocument();
    expect(within(sideGroup).queryByRole('button', { name: /旁路 6/ })).not.toBeInTheDocument();

    await user.click(within(sideGroup).getByRole('button', { name: '更多' }));

    expect(await within(sideGroup).findByRole('button', { name: /旁路 10/ })).toBeInTheDocument();
    expect(within(sideGroup).getAllByRole('button').filter((button) => button.classList.contains('conversation-item')))
      .toHaveLength(10);
    expect(sideTitles()).toEqual(side.slice(0, 10).map((item) => item.title));
    expect(within(sideGroup).queryByRole('button', { name: /旁路 11/ })).not.toBeInTheDocument();
    await user.click(within(sideGroup).getByRole('button', { name: '更多' }));
    expect(await within(sideGroup).findByRole('button', { name: /旁路 15/ })).toBeInTheDocument();
    expect(within(sideGroup).getAllByRole('button').filter((button) => button.classList.contains('conversation-item')))
      .toHaveLength(15);
    expect(sideTitles()).toEqual(side.map((item) => item.title));
    expect(within(sideGroup).queryByRole('button', { name: /旁路 16/ })).not.toBeInTheDocument();
    expect(list).toHaveBeenNthCalledWith(1, undefined, 5, undefined);
    expect(list).toHaveBeenNthCalledWith(2, 'cursor-2', 5, undefined);
    expect(list).toHaveBeenNthCalledWith(3, 'cursor-3', 5, undefined);

    const createConversation = vi.spyOn(portalApi, 'createConversation');
    await user.click(within(sidebar).getByRole('button', { name: '新建旁聊' }));
    expect(await screen.findByRole('heading', { name: '今天想聊些什么？' })).toBeInTheDocument();
    expect(createConversation).not.toHaveBeenCalled();
  });

  it('uses the latest user message as the title for an untitled side conversation', async () => {
    const main = { ...conversation, id: 'c0000001', title: '主会话' };
    const side = { ...conversation, id: 'c0000002', is_main: false, title: '新对话' };
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    vi.mocked(portalApi.conversationPreview).mockResolvedValue({
      items: [{ ...message, conversation_id: side.id, content: '旁聊里的真实问题' }], next_cursor: null,
    });
    const user = userEvent.setup();
    renderPage();

    const sidebar = await screen.findByRole('complementary', { name: '对话' });
    const sideGroup = within(sidebar).getByText('旁聊').closest('details')!;
    await user.click(within(sideGroup).getByText('旁聊'));

    expect(await within(sideGroup).findByRole('button', { name: /旁聊里的真实问题/ })).toBeInTheDocument();
    expect(portalApi.conversationPreview).toHaveBeenCalledWith(side.id);
  });

  it('does not restore another account’s recent conversation', async () => {
    const serviceInstanceID = clientContract.capabilities.cloud_execution.service_instance_id;
    localStorage.setItem(assistantRecentConversationKey(serviceInstanceID, 'u1234567'), conversation.id);
    authUser.id = 'u7654321';
    mockCommon({ conversations: [conversation], messages: [message], mainConversation: { status: 'selection_required', conversation_id: null, version: 0 } });

    renderPage();

    expect(await screen.findByRole('heading', { name: '选择一条旧对话' })).toBeInTheDocument();
    expect(portalApi.conversationMessages).not.toHaveBeenCalled();
  });

  it('prefills an explicitly selected Idea without putting its text in the URL or sending it', async () => {
    mockCommon({ conversations: [conversation], mainConversation: { status: 'ready', conversation_id: conversation.id, version: 1 } });
    const draftScope = assistantComposerDraftScope(clientContract.capabilities.cloud_execution.service_instance_id, authUser.id);
    assistantDraftRecords.set(`${draftScope}\u0000${conversation.id}`, {
      id: conversation.id, conversationID: conversation.id, content: '', modelID: '', hostID: '', mcpConnectorIDs: [], attachments: [], updatedAt: 1,
    });
    const submit = vi.spyOn(portalApi, 'submitTask');
    renderPage({ ideaID: 'idea-1', ideaPrompt: 'Draft a project outline' });

    expect(await findReadyComposer()).toHaveValue('Draft a project outline');
    expect(submit).not.toHaveBeenCalled();
  });

  it('prefills an Idea delivered after the assistant has mounted', async () => {
    mockCommon({ conversations: [conversation], mainConversation: { status: 'ready', conversation_id: conversation.id, version: 1 } });
    const submit = vi.spyOn(portalApi, 'submitTask');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const user = userEvent.setup();
    render(<QueryClientProvider client={client}><ToastProvider><ToastNoticeCenter /><MemoryRouter initialEntries={['/assistant']}><NavigateToIdea /><Assistant /></MemoryRouter></ToastProvider></QueryClientProvider>);

    await findReadyComposer();
    await user.click(screen.getByRole('button', { name: '带入灵感' }));

    expect(await findReadyComposer()).toHaveValue('Draft a project outline');
    expect(submit).not.toHaveBeenCalled();
  });

  it('keeps a non-empty saved draft when an Idea is selected', async () => {
    mockCommon({ conversations: [conversation], mainConversation: { status: 'ready', conversation_id: conversation.id, version: 1 } });
    const draftScope = assistantComposerDraftScope(clientContract.capabilities.cloud_execution.service_instance_id, authUser.id);
    assistantDraftRecords.set(`${draftScope}\u0000${conversation.id}`, {
      id: conversation.id, conversationID: conversation.id, content: 'My existing draft', modelID: '', hostID: '', mcpConnectorIDs: [], attachments: [], updatedAt: 1,
    });
    const submit = vi.spyOn(portalApi, 'submitTask');
    renderPage({ ideaID: 'idea-1', ideaPrompt: 'Draft a project outline' });

    expect(await findReadyComposer()).toHaveValue('My existing draft');
    expect(submit).not.toHaveBeenCalled();
  });

  it('does not restore a conversation from another service instance', async () => {
    const previousServiceID = clientContract.capabilities.cloud_execution.service_instance_id;
    const currentServiceID = '00000000-0000-4000-8000-000000000002';
    localStorage.setItem(assistantRecentConversationKey(previousServiceID, authUser.id), conversation.id);
    mockCommon({ conversations: [conversation], messages: [message], mainConversation: { status: 'selection_required', conversation_id: null, version: 0 }, capabilities: {
      ...clientContract.capabilities.cloud_execution, service_instance_id: currentServiceID,
    } });

    renderPage();

    expect(await screen.findByRole('heading', { name: '选择一条旧对话' })).toBeInTheDocument();
    expect(portalApi.conversationMessages).not.toHaveBeenCalled();
  });

  it('clears the recent conversation when the user starts a new one', async () => {
    const serviceInstanceID = clientContract.capabilities.cloud_execution.service_instance_id;
    const key = assistantRecentConversationKey(serviceInstanceID, authUser.id);
    localStorage.setItem(key, conversation.id);
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(task);
    const user = userEvent.setup();
    const view = renderPage();

    await screen.findByRole('heading', { name: '主会话' });
    await user.click(screen.getByRole('button', { name: '新建旁聊' }));
    expect(screen.getByRole('heading', { name: '今天想聊些什么？' })).toBeInTheDocument();
    const sidebar = within(screen.getByRole('complementary', { name: '对话' }));
    expect(sidebar.getByRole('button', { name: /主会话/ })).toBeInTheDocument();
    expect(sidebar.queryByRole('button', { name: /恢复草稿：新旁聊草稿/ })).not.toBeInTheDocument();
    expect(localStorage.getItem(key)).toBeNull();

    view.unmount();
    renderPage();
    expect(await screen.findByRole('heading', { name: '主会话' })).toBeInTheDocument();
  });

  it('initializes an empty main conversation with a stable ensure request', async () => {
    mockCommon({ mainConversation: { status: 'uninitialized', conversation_id: null, version: 0 } });
    const ensure = vi.mocked(portalApi.ensureMainConversation);
    renderPage();

    expect(await screen.findByRole('heading', { name: '主会话' })).toBeInTheDocument();
    await waitFor(() => expect(ensure).toHaveBeenCalledTimes(1));
    expect(ensure.mock.calls[0]?.[0]).toMatch(/[A-Za-z0-9._~-]{8,128}/);
  });

  it('keeps the main conversation placeholder and side chat available without a retry button', async () => {
    mockCommon({ mainConversation: { status: 'uninitialized', conversation_id: null, version: 0 } });
    const ensure = vi.mocked(portalApi.ensureMainConversation);
    ensure.mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValue({ status: 'ready', conversation_id: conversation.id, version: 1 });
    const user = userEvent.setup();
    renderPage();

    const sidebar = screen.getByRole('complementary', { name: '对话' });
    const error = await screen.findByRole('alert');
    expect(error.closest('.error-notice-overlay')).toBeInTheDocument();
    expect(within(sidebar).getByText('正在初始化…')).toBeInTheDocument();
    expect(within(sidebar).getByText('主会话')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '新建旁聊' }));
    expect(await screen.findByRole('heading', { name: '新旁聊' })).toBeInTheDocument();

    expect(within(error).queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    expect(within(sidebar).getByText('主会话')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: '新旁聊' })).toBeInTheDocument();
    expect(ensure).toHaveBeenCalledOnce();
  });

  it('keeps side conversations separate until the user explicitly chooses one as main', async () => {
    const second = { ...conversation, id: 'c7654321', is_main: false, title: '另一个会话' };
    mockCommon({ conversations: [conversation, second], messages: [message], mainConversation: { status: 'selection_required', conversation_id: null, version: 0 } });
    const setMain = vi.mocked(portalApi.setMainConversation);
    const submit = vi.spyOn(portalApi, 'submitTask');
    vi.spyOn(portalApi, 'task').mockResolvedValue(task);
    const user = userEvent.setup();
    renderPage();

    expect(await screen.findByRole('heading', { name: '选择主会话' })).toBeInTheDocument();
    const sidebar = screen.getByRole('complementary', { name: '对话' });
    await user.click(within(sidebar).getByText('旁聊'));
    expect(await within(sidebar).findByRole('button', { name: '将 另一个会话 设为主会话' })).toBeInTheDocument();
    await user.click(within(sidebar).getByRole('button', { name: /^你好/ }));
    expect(await screen.findByRole('heading', { name: '你好' })).toBeInTheDocument();
    expect(setMain).not.toHaveBeenCalled();
    expect(submit).not.toHaveBeenCalled();
  });

  it('lets the user explicitly restore one legacy personal conversation as main', async () => {
    const second = { ...conversation, id: 'c7654321', is_main: false, title: '另一个会话' };
    mockCommon({ conversations: [conversation, second], mainConversation: { status: 'selection_required', conversation_id: null, version: 0 } });
    const setMain = vi.mocked(portalApi.setMainConversation);
    const user = userEvent.setup();
    renderPage();

    const sidebar = screen.getByRole('complementary', { name: '对话' });
    await user.click(within(sidebar).getByText('旁聊'));
    await user.click(await within(sidebar).findByRole('button', { name: '将 另一个会话 设为主会话' }));
    await waitFor(() => expect(setMain).toHaveBeenCalledWith(second.id, 0, expect.any(String)));
    expect(await screen.findByRole('heading', { name: '主会话' })).toBeInTheDocument();
    expect(await screen.findByText('已恢复主会话；其他对话和消息未更改。')).toBeInTheDocument();
  });

  it('opens legacy conversations for recovery while a new side chat is selected', async () => {
    const second = { ...conversation, id: 'c7654321', is_main: false, title: '另一个会话' };
    mockCommon({ conversations: [conversation, second], mainConversation: { status: 'selection_required', conversation_id: null, version: 0 } });
    const submit = vi.spyOn(portalApi, 'submitTask');
    const user = userEvent.setup();
    renderPage();

    await user.click(screen.getByRole('button', { name: '新建旁聊' }));
    expect(await screen.findByRole('heading', { name: '新旁聊' })).toBeInTheDocument();
    expect(await screen.findByRole('heading', { name: '选择一条旧对话' })).toBeInTheDocument();
    await user.type(await findReadyComposer(), '暂未发送的旁聊草稿');
    const sidebar = screen.getByRole('complementary', { name: '对话' });

    const sideGroup = within(sidebar).getByText('旁聊').closest('details')!;
    expect(sideGroup).toHaveAttribute('open');
    expect(await within(sideGroup).findByRole('button', { name: '将 另一个会话 设为主会话' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: '新旁聊' })).toBeInTheDocument();
    expect(await findReadyComposer()).toHaveValue('暂未发送的旁聊草稿');
    expect(submit).not.toHaveBeenCalled();
  });

  it('creates a new conversation using the outbox account and service identities', async () => {
    mockCommon();
    const create = vi.spyOn(portalApi, 'createConversation').mockResolvedValue(conversation);
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '新会话');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(create).toHaveBeenCalledWith({ title: '新会话' }, expect.any(String), clientContract.capabilities.cloud_execution.service_instance_id, authUser.id);
    expect(accept.mock.calls[0]?.[1].time_zone).toBe(Intl.DateTimeFormat().resolvedOptions().timeZone);
  });

  it('uses one composer for short questions and detailed requests', async () => {
    mockCommon({ conversations: [conversation] });
    let acceptedShortReply: ConversationMessage | undefined;
    vi.spyOn(portalApi, 'conversationMessages').mockImplementation(async () => ({
      items: acceptedShortReply ? [acceptedShortReply] : [], next_cursor: null,
    }));
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => {
      const receipt = acceptedReceipt(conversationID, body);
      acceptedShortReply = receipt.message;
      return receipt;
    });
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    expect(screen.queryByRole('button', { name: '回复长度' })).not.toBeInTheDocument();

    await user.type(composer, '默认短答');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    const acceptedMessage = await screen.findByRole('article', { name: '你的消息' });
    expect(acceptedMessage).toHaveTextContent('默认短答');
    const acceptedMessageBody = acceptedMessage.closest('.chat-message-body');
    expect(acceptedMessageBody).not.toBeNull();
    expect(await within(acceptedMessageBody as HTMLElement).findByRole('status')).toHaveTextContent('已收到，正在等待处理');
    expect(accept.mock.calls[0]?.[1]).not.toHaveProperty('response_mode');
    expect(accept.mock.calls[0]?.[1]).not.toHaveProperty('budget');

    await user.type(composer, '请完整说明实现方案');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledTimes(2));
    expect(accept.mock.calls[1]?.[1]).toMatchObject({ content: '请完整说明实现方案' });
    expect(accept.mock.calls[1]?.[1]).not.toHaveProperty('response_mode');
    expect(accept.mock.calls[1]?.[1]).not.toHaveProperty('budget');
  });

  it('hides the old server receipt in linked assistant messages without touching user text', async () => {
    const answer = '我只打开了仓库首页，没能读取 README。';
    const envelope = `结果摘要（主助手整理，不代表独立验收）：\n${answer}\n\nTask 执行状态：completed\n服务端验收状态（当前修订）：\n- ${task.id} r0：pending\n- 内部操作账本`;
    const source = { user_message_id: message.id, task_id: task.id, task_revision: 0, event_sequence: 9, content: answer };
    mockCommon({ conversations: [conversation], messages: [
      { ...message, content: '我在文档中引用了 Task 执行状态：completed。' },
      { ...reply, content: envelope, delivery_status: 'applied', sources: [source] },
    ] });
    renderPage();

    const result = await screen.findByRole('article', { name: 'Morde 的回复' });
    expect(result).toHaveTextContent(answer);
    expect(result).not.toHaveTextContent('Task 执行状态');
    expect(result).not.toHaveTextContent('内部操作账本');
    expect(screen.getByRole('article', { name: '你的消息' })).toHaveTextContent('Task 执行状态：completed');
  });

  it('does not expose a Task budget control or send a budget override', async () => {
    mockCommon({ conversations: [conversation] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    expect(screen.queryByText('Task 预算')).not.toBeInTheDocument();
    expect(screen.queryByRole('spinbutton', { name: 'Task 累计模型 Token 上限' })).not.toBeInTheDocument();
    await user.type(composer, '分析这个较大的项目');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]?.[1]).toMatchObject({ content: '分析这个较大的项目' });
    expect(accept.mock.calls[0]?.[1]).not.toHaveProperty('budget');
  });

  it('reuses the first creation request while two messages in a new side conversation send independently', async () => {
    mockCommon({ conversations: [{ ...conversation, id: 'cmain001' }] });
    let finishCreate!: (value: Conversation) => void;
    const creation = new Promise<Conversation>((resolve) => { finishCreate = resolve; });
    const create = vi.spyOn(portalApi, 'createConversation').mockImplementation(() => creation);
    let finishFirstMessage!: () => void;
    const accept = vi.mocked(portalApi.acceptConversationMessage).mockImplementation(async (conversationID, body) => {
      if (body.content === '第一条消息') await new Promise<void>((resolve) => { finishFirstMessage = resolve; });
      return acceptedReceipt(conversationID, body);
    });
    const user = userEvent.setup();
    renderPage();
    await screen.findByRole('heading', { name: '主会话' });
    await user.click(screen.getByRole('button', { name: '新建旁聊' }));
    const composer = await findReadyComposer();
    await user.type(composer, '第一条消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    await waitFor(() => expect(composer).toHaveValue(''));
    await user.type(composer, '第二条消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(create).toHaveBeenCalledTimes(2));
    expect(create.mock.calls[0]?.[0]).toEqual({ title: '第一条消息' });
    expect(create.mock.calls[1]).toEqual(create.mock.calls[0]);
    expect(accept).not.toHaveBeenCalled();

    await act(async () => finishCreate(conversation));
    await waitFor(() => expect(accept).toHaveBeenCalledTimes(2));
    const first = accept.mock.calls.find(([, body]) => body.content === '第一条消息');
    const second = accept.mock.calls.find(([, body]) => body.content === '第二条消息');
    expect(first?.[0]).toBe(conversation.id);
    expect(second?.[0]).toBe(conversation.id);
    expect(second?.[1].previous_client_message_id).toBe(first?.[1].client_message_id);
    expect(second?.[1].client_message_id).not.toBe(first?.[1].client_message_id);
    await act(async () => finishFirstMessage());
  });

  it('recovers a pending side conversation without adding retry controls to its message bubble', async () => {
    mockCommon({ conversations: [{ ...conversation, id: 'cmain001' }] });
    const create = vi.spyOn(portalApi, 'createConversation')
      .mockRejectedValueOnce(new ApiError({ message: '连接中断', code: 'network_error', status: 503 }))
      .mockResolvedValue(conversation);
    const accept = vi.mocked(portalApi.acceptConversationMessage);
    const user = userEvent.setup();
    const view = renderPage();
    const service = clientContract.capabilities.cloud_execution.service_instance_id;
    const scope = messageOutboxScope(authUser.id, service);
    await screen.findByRole('heading', { name: '主会话' });
    await user.click(screen.getByRole('button', { name: '新建旁聊' }));
    await user.type(await findReadyComposer(), '刷新后要重试的消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(async () => expect((await messageOutbox.read(scope))[0]?.status).toBe('unknown'));
    const [pending] = await messageOutbox.read(scope);
    expect(pending?.conversationID).toBeNull();
    expect(pending?.conversationCreateKey).toBe(create.mock.calls[0]?.[1]);
    expect(await findReadyComposer()).toHaveValue('');
    view.unmount();

    renderPage();
    const sidebar = await screen.findByRole('complementary', { name: '对话' });
    await user.click(within(sidebar).getByText('旁聊'));
    await user.click(await within(sidebar).findByRole('button', { name: '恢复待发送消息：刷新后要重试的消息' }));
    expect(await findReadyComposer()).toHaveValue('');
    const article = within(screen.getByRole('article', { name: '你的消息' }));
    expect(article.getByText('刷新后要重试的消息')).toBeInTheDocument();
    expect(article.queryByRole('button')).not.toBeInTheDocument();
    expect(article.queryByRole('status')).not.toBeInTheDocument();
    const pendingArticle = screen.getByRole('article', { name: '你的消息' });
    const pendingMeta = pendingArticle.parentElement?.querySelector('.chat-message-meta');
    expect(pendingMeta).not.toBeNull();
    expect(within(pendingMeta as HTMLElement).getByLabelText(/消息时间：/)).toHaveAttribute('datetime');
    expect(within(pendingMeta as HTMLElement).getByRole('button', { name: '复制你的消息' })).toBeInTheDocument();
    expect(create).toHaveBeenCalledOnce();
    expect(accept).not.toHaveBeenCalled();
    expect(pending?.request.client_message_id).toBeTruthy();
  });

  it('does not recreate the local draft after it migrates to a new conversation', async () => {
    mockCommon();
    vi.spyOn(portalApi, 'createConversation').mockResolvedValue(conversation);
    const accept = vi.mocked(portalApi.acceptConversationMessage);
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '待处理的合成消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    await waitFor(() => expect([...assistantDraftRecords.values()].filter((draft) => draft.id.startsWith('local:'))).toEqual([]));
  });

  it('finishes pending local attachment preparation in the migrated conversation', async () => {
    mockCommon();
    let finishCreate!: (value: Conversation) => void;
    vi.spyOn(portalApi, 'createConversation').mockImplementation(() => new Promise((resolve) => { finishCreate = resolve; }));
    let finishDocument!: (value: unknown) => void;
    const documentReady = new Promise((resolve) => { finishDocument = resolve; });
    const destroyDocument = vi.fn().mockResolvedValue(undefined);
    pdfMock.getDocument.mockReturnValue({ promise: documentReady, destroy: destroyDocument });
    const putChunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockRejectedValue(new Error('attachment transfer must not run'));
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.type(composer, '待处理的合成消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(finishCreate).toBeDefined());
    fireEvent.change(screen.getByLabelText('添加附件'), { target: { files: [new File(['local'], 'local.pdf', { type: 'application/pdf' })] } });
    await waitFor(() => expect(pdfMock.getDocument).toHaveBeenCalled());
    finishCreate(conversation);
    await waitFor(() => expect(portalApi.acceptConversationMessage).toHaveBeenCalledOnce());
    expect(screen.getByRole('button', { name: '取消读取' })).toBeInTheDocument();
    finishDocument({ numPages: 1, getPage: async () => ({
      getTextContent: async () => ({ items: [{ str: '本地合成内容' }] }), cleanup: vi.fn(),
    }) });
    await waitFor(() => expect(destroyDocument).toHaveBeenCalled());
    await waitFor(() => expect([...assistantDraftRecords.values()].find((draft) => draft.id === conversation.id)?.attachments[0]?.name).toBe('local.pdf.txt'));
    expect([...assistantDraftRecords.values()].filter((draft) => draft.id.startsWith('local:'))).toEqual([]);
    expect(putChunk).not.toHaveBeenCalled();
  });

  it('keeps an attachment prepared while migration is still saving', async () => {
    mockCommon();
    let finishCreate!: (value: Conversation) => void;
    vi.spyOn(portalApi, 'createConversation').mockImplementation(() => new Promise((resolve) => { finishCreate = resolve; }));
    let releaseSave!: () => void;
    let targetSaveStarted = false;
    const saveGate = new Promise<void>((resolve) => { releaseSave = resolve; });
    vi.mocked(assistantDraftStorage.put).mockImplementation(async (scope, draft) => {
      if (draft.id === conversation.id && !targetSaveStarted) { targetSaveStarted = true; await saveGate; }
      assistantDraftRecords.set(`${scope}\u0000${draft.id}`, draft);
    });
    let finishDocument!: (value: unknown) => void;
    const documentReady = new Promise((resolve) => { finishDocument = resolve; });
    const destroyDocument = vi.fn().mockResolvedValue(undefined);
    pdfMock.getDocument.mockReturnValue({ promise: documentReady, destroy: destroyDocument });
    const putChunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockRejectedValue(new Error('attachment transfer must not run'));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '待处理的合成消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(finishCreate).toBeDefined());
    fireEvent.change(screen.getByLabelText('添加附件'), { target: { files: [new File(['local'], 'local.pdf', { type: 'application/pdf' })] } });
    await waitFor(() => expect(pdfMock.getDocument).toHaveBeenCalled());
    finishCreate(conversation);
    await waitFor(() => expect(targetSaveStarted).toBe(true));
    finishDocument({ numPages: 1, getPage: async () => ({
      getTextContent: async () => ({ items: [{ str: '本地合成内容' }] }), cleanup: vi.fn(),
    }) });
    await waitFor(() => expect(destroyDocument).toHaveBeenCalled());
    releaseSave();
    await waitFor(() => expect(portalApi.acceptConversationMessage).toHaveBeenCalledOnce());
    expect(await screen.findByText('local.pdf · 已提取文字')).toBeInTheDocument();
    await waitFor(() => expect([...assistantDraftRecords.values()].find((draft) => draft.id === conversation.id)?.attachments[0]?.name).toBe('local.pdf.txt'));
    expect([...assistantDraftRecords.values()].filter((draft) => draft.id.startsWith('local:'))).toEqual([]);
    expect(putChunk).not.toHaveBeenCalled();
  });

  it('can cancel attachment preparation after a local draft is migrated', async () => {
    mockCommon();
    let finishCreate!: (value: Conversation) => void;
    vi.spyOn(portalApi, 'createConversation').mockImplementation(() => new Promise((resolve) => { finishCreate = resolve; }));
    const destroyDocument = vi.fn().mockResolvedValue(undefined);
    pdfMock.getDocument.mockReturnValue({ promise: new Promise(() => {}), destroy: destroyDocument });
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '待处理的合成消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(finishCreate).toBeDefined());
    fireEvent.change(screen.getByLabelText('添加附件'), { target: { files: [new File(['local'], 'local.pdf', { type: 'application/pdf' })] } });
    await waitFor(() => expect(pdfMock.getDocument).toHaveBeenCalled());
    finishCreate(conversation);
    await waitFor(() => expect(portalApi.acceptConversationMessage).toHaveBeenCalledOnce());
    await user.click(screen.getByRole('button', { name: '取消读取' }));
    await waitFor(() => expect(destroyDocument).toHaveBeenCalledOnce());
    expect(await screen.findByRole('button', { name: '继续读取' })).toBeInTheDocument();
  });

  it('does not restore an attachment removed after migration when preparation finishes', async () => {
    mockCommon();
    let finishCreate!: (value: Conversation) => void;
    vi.spyOn(portalApi, 'createConversation').mockImplementation(() => new Promise((resolve) => { finishCreate = resolve; }));
    let finishDocument!: (value: unknown) => void;
    const documentReady = new Promise((resolve) => { finishDocument = resolve; });
    const destroyDocument = vi.fn().mockResolvedValue(undefined);
    pdfMock.getDocument.mockReturnValue({ promise: documentReady, destroy: destroyDocument });
    const putChunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockRejectedValue(new Error('attachment transfer must not run'));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '待处理的合成消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(finishCreate).toBeDefined());
    fireEvent.change(screen.getByLabelText('添加附件'), { target: { files: [new File(['local'], 'local.pdf', { type: 'application/pdf' })] } });
    await waitFor(() => expect(pdfMock.getDocument).toHaveBeenCalled());
    finishCreate(conversation);
    await waitFor(() => expect(portalApi.acceptConversationMessage).toHaveBeenCalledOnce());
    await user.click(screen.getByRole('button', { name: '移除附件 local.pdf' }));
    finishDocument({ numPages: 1, getPage: async () => ({
      getTextContent: async () => ({ items: [{ str: '本地合成内容' }] }), cleanup: vi.fn(),
    }) });
    await waitFor(() => expect(destroyDocument).toHaveBeenCalled());
    await waitFor(() => expect([...assistantDraftRecords.values()].find((draft) => draft.id === conversation.id)?.attachments).toEqual([]));
    expect(screen.queryByRole('button', { name: /移除附件 local.pdf/ })).not.toBeInTheDocument();
    expect([...assistantDraftRecords.values()].filter((draft) => draft.id.startsWith('local:'))).toEqual([]);
    expect(putChunk).not.toHaveBeenCalled();
  });

  it('keeps a local draft when its last save fails before migration', async () => {
    mockCommon();
    let finishCreate!: (value: Conversation) => void;
    vi.spyOn(portalApi, 'createConversation').mockImplementation(() => new Promise((resolve) => { finishCreate = resolve; }));
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.type(composer, '待处理的合成消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(finishCreate).toBeDefined());
    await waitFor(() => expect(composer).toHaveValue(''));
    await user.type(composer, '尚未保存的新输入');
    assistantDraftRecords.clear();
    vi.mocked(assistantDraftStorage.put).mockImplementation(async (scope, draft) => {
      if (draft.id.startsWith('local:')) throw new Error('本地草稿保存失败');
      assistantDraftRecords.set(`${scope}\u0000${draft.id}`, draft);
    });
    finishCreate(conversation);
    await waitFor(() => expect(portalApi.acceptConversationMessage).toHaveBeenCalledOnce());
    expect(screen.getByRole('heading', { name: '新旁聊' })).toBeInTheDocument();
    expect(composer).toHaveValue('尚未保存的新输入');
    expect(assistantDraftStorage.remove).not.toHaveBeenCalled();
  });

  it.each(['target write', 'source removal'] as const)('keeps the original draft when migration fails at %s', async (failure) => {
    mockCommon();
    let finishCreate!: (value: Conversation) => void;
    vi.spyOn(portalApi, 'createConversation').mockImplementation(() => new Promise((resolve) => { finishCreate = resolve; }));
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.type(composer, '待处理的合成消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(finishCreate).toBeDefined());
    await waitFor(() => expect(composer).toHaveValue(''));
    await user.type(composer, '迁移期间的新输入');
    if (failure === 'target write') {
      vi.mocked(assistantDraftStorage.put).mockImplementation(async (scope, draft) => {
        if (draft.id === conversation.id) throw new Error('目标草稿保存失败');
        assistantDraftRecords.set(`${scope}\u0000${draft.id}`, draft);
      });
    } else {
      vi.mocked(assistantDraftStorage.remove).mockRejectedValue(new Error('原草稿删除失败'));
    }
    finishCreate(conversation);
    await waitFor(() => expect(portalApi.acceptConversationMessage).toHaveBeenCalledOnce());
    expect(screen.getByRole('heading', { name: '新旁聊' })).toBeInTheDocument();
    expect(composer).toHaveValue('迁移期间的新输入');
    expect([...assistantDraftRecords.values()].find((draft) => draft.id.startsWith('local:'))?.content).toBe('迁移期间的新输入');
    if (failure === 'target write') expect(assistantDraftStorage.remove).not.toHaveBeenCalled();
  });

  it('does not accept the same draft twice while it is being saved locally', async () => {
    mockCommon({ conversations: [conversation] });
    const accept = vi.mocked(portalApi.acceptConversationMessage);
    const user = userEvent.setup();
    renderPage();

    await user.type(await findReadyComposer(), '快速重复提交');
    const composer = screen.getByRole('region', { name: '发送对话消息' });
    const form = composer.querySelector('form');
    expect(form).not.toBeNull();
    fireEvent.submit(form!);
    fireEvent.submit(form!);

    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]?.[1].content).toBe('快速重复提交');
  });

  it('accepts messages when cloud Task execution is not enabled', async () => {
    const legacy = clientContract.capabilities.cloud_execution;
    mockCommon({ conversations: [conversation], cloudTasks: false, capabilities: legacy });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '旧服务中的待发送消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(legacy.supported_features).not.toContain('conversation_auto_routing_v1');
    expect(screen.queryByRole('button', { name: /查看服务状态/ })).not.toBeInTheDocument();
    expect(screen.queryByText(/服务端尚未确认支持对话自动处理/)).not.toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole('textbox', { name: '消息内容' })).toHaveValue(''));
    await user.type(await findReadyComposer(), '第二条待发送消息');
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled();
    expect(accept.mock.calls[0]![1].content).toBe('旧服务中的待发送消息');
  });

  it('keeps text chat available and enables cloud execution only after confirmation', async () => {
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.execution).mockResolvedValue({ owner_id: authUser.id, state: 'disabled', epoch: 4, pending_task_count: 0,
      runtime: { state: 'stopped', runtime_generation: 1, max_concurrent_tasks: 4, active_task_count: 0 }, updated_at: timestamp });
    const enabled = { owner_id: authUser.id, state: 'enabled' as const, epoch: 5, pending_task_count: 0,
      runtime: { state: 'running' as const, runtime_id: 'rt1234567', runtime_generation: 1, max_concurrent_tasks: 4, active_task_count: 0 }, updated_at: timestamp };
    let resolveEnable!: (state: Awaited<ReturnType<typeof portalApi.enableExecution>>) => void;
    const enable = vi.spyOn(portalApi, 'enableExecution').mockImplementation(() => new Promise((resolve) => { resolveEnable = resolve; }));
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();

    expect(await screen.findByText(/云端任务尚未启用/)).toBeInTheDocument();
    await user.type(await findReadyComposer(), '权限关闭时仍可对话');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());

    await user.click(screen.getByRole('button', { name: '启用云端任务' }));
    expect(await screen.findByRole('dialog', { name: '启用云端任务' })).toBeInTheDocument();
    expect(enable).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: '确认启用' }));
    await waitFor(() => expect(enable).toHaveBeenCalledOnce());
    expect(enable).toHaveBeenCalledWith(4, expect.any(String));
    expect(screen.getByRole('button', { name: '处理中…' })).toBeDisabled();
    resolveEnable(enabled);
    await waitFor(() => expect(screen.queryByText(/云端任务尚未启用/)).not.toBeInTheDocument());
  });

  it('rechecks the epoch after a conflict and uses a new idempotency key', async () => {
    const disabledAtEpoch4 = { owner_id: authUser.id, state: 'disabled' as const, epoch: 4, pending_task_count: 0,
      runtime: { state: 'stopped' as const, runtime_generation: 1, max_concurrent_tasks: 4, active_task_count: 0 }, updated_at: timestamp };
    const disabledAtEpoch5 = { ...disabledAtEpoch4, epoch: 5 };
    const enabledAtEpoch6 = { ...disabledAtEpoch4, state: 'enabled' as const, epoch: 6,
      runtime: { state: 'running' as const, runtime_id: 'rt1234567', runtime_generation: 1, max_concurrent_tasks: 4, active_task_count: 0 } };
    mockCommon();
    vi.mocked(portalApi.execution).mockResolvedValueOnce(disabledAtEpoch4).mockResolvedValue(disabledAtEpoch5);
    const enable = vi.spyOn(portalApi, 'enableExecution')
      .mockRejectedValueOnce(new ApiError({ message: 'execution epoch conflict', code: 'execution_epoch_conflict', status: 409 }))
      .mockResolvedValue(enabledAtEpoch6);
    const user = userEvent.setup();
    renderPage();
    await user.click(await screen.findByRole('button', { name: '启用云端任务' }));
    await user.click(screen.getByRole('button', { name: '确认启用' }));
    await waitFor(() => expect(enable).toHaveBeenCalledOnce());
    expect(await screen.findByText(/execution epoch conflict/)).toBeInTheDocument();
    await waitFor(() => expect(portalApi.execution).toHaveBeenCalledTimes(2));

    await user.click(screen.getByRole('button', { name: '确认启用' }));
    await waitFor(() => expect(enable).toHaveBeenCalledTimes(2));
    expect(enable).toHaveBeenNthCalledWith(1, 4, expect.any(String));
    expect(enable).toHaveBeenNthCalledWith(2, 5, expect.any(String));
    expect(enable.mock.calls[0]?.[1]).not.toBe(enable.mock.calls[1]?.[1]);
    await waitFor(() => expect(screen.queryByText(/云端任务尚未启用/)).not.toBeInTheDocument());
  });

  it('refreshes execution status after an unknown enable response instead of blindly retrying', async () => {
    const disabled = { owner_id: authUser.id, state: 'disabled' as const, epoch: 4, pending_task_count: 0,
      runtime: { state: 'stopped' as const, runtime_generation: 1, max_concurrent_tasks: 4, active_task_count: 0 }, updated_at: timestamp };
    const enabled = { ...disabled, state: 'enabled' as const, epoch: 5,
      runtime: { state: 'running' as const, runtime_id: 'rt1234567', runtime_generation: 1, max_concurrent_tasks: 4, active_task_count: 0 } };
    mockCommon();
    vi.mocked(portalApi.execution).mockResolvedValueOnce(disabled).mockResolvedValueOnce(enabled);
    const enable = vi.spyOn(portalApi, 'enableExecution').mockRejectedValueOnce(new TypeError('connection lost'));
    const user = userEvent.setup();
    renderPage();
    await user.click(await screen.findByRole('button', { name: '启用云端任务' }));
    await user.click(screen.getByRole('button', { name: '确认启用' }));

    await waitFor(() => expect(portalApi.execution).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '启用云端任务' })).not.toBeInTheDocument());
    expect(enable).toHaveBeenCalledOnce();
    expect(screen.queryByText(/云端任务尚未启用/)).not.toBeInTheDocument();
  });

  it('keeps a locally saved message plain after a service capability failure', async () => {
    const ready = clientContract.capabilities.cloud_execution;
    const legacy = { ...ready, supported_features: ready.supported_features.filter((feature) => feature !== 'conversation_auto_routing_v1') };
    mockCommon({ conversations: [conversation], capabilities: legacy });
    vi.mocked(portalApi.capabilities).mockReset()
      .mockResolvedValueOnce(legacy)
      .mockResolvedValueOnce(legacy)
      .mockResolvedValue({ ...ready, supported_features: [...ready.supported_features, 'conversation_auto_routing_v1'] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockRejectedValueOnce(new ApiError({ message: '服务尚不支持自动分流，请升级后重试', code: 'conversation_auto_routing_unavailable', status: 404 }))
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '旧服务升级后恢复');
    await user.click(screen.getByRole('button', { name: '发送' }));
    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(within(article).getByText('旧服务升级后恢复')).toBeInTheDocument();
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article).queryByRole('button')).not.toBeInTheDocument();
    expect(screen.queryByText(/服务尚不支持自动分流，请升级后重试/)).not.toBeInTheDocument();
    expect(accept).toHaveBeenCalledOnce();
  });

  it('accepts a message with the configured default computer and stable identity', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost], defaultHostID: targetHost.id });
    vi.mocked(portalApi.mcpConnectors).mockResolvedValue({ items: [mcpConnector] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    expect(screen.queryByRole('combobox', { name: '选择目标电脑' })).not.toBeInTheDocument();
    expect(screen.queryByRole('combobox', { name: '选择目标 Workspace' })).not.toBeInTheDocument();
    await user.click(screen.getByText('工具', { selector: 'summary' }));
    await user.click(await screen.findByRole('checkbox', { name: '日历工具' }));
    await user.type(composer, '检查云端电脑文件');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    const [conversationID, body, key, serviceID, actorID] = accept.mock.calls[0]!;
    expect(conversationID).toBe(conversation.id);
    expect(body).toMatchObject({ content: '检查云端电脑文件', model_id: model.id, host_id: targetHost.id,
      mcp_connector_ids: [mcpConnector.id], client_message_id: key });
    expect(body).not.toHaveProperty('workspace_id');
    expect(body).not.toHaveProperty('mode');
    expect(serviceID).toBe(clientContract.capabilities.cloud_execution.service_instance_id);
    expect(actorID).toBe(authUser.id);
    await waitFor(() => expect(screen.getByRole('textbox', { name: '消息内容' })).toHaveValue(''));
  });

  it('does not require a Workspace target in the composer', async () => {
    mockCommon({ conversations: [conversation] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    expect(screen.queryByRole('combobox', { name: '选择目标 Workspace' })).not.toBeInTheDocument();
    await user.type(composer, '请生成设计方案文档');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '请生成设计方案文档' });
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('workspace_id');
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('change_task_target');
  });

  it('accepts a message when the configured default host is stopped', async () => {
    const stoppedHost = { ...targetHost, state: 'stopped' as const };
    mockCommon({ conversations: [conversation], hosts: [stoppedHost], defaultHostID: stoppedHost.id });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();

    await findReadyComposer();
    await user.type(await findReadyComposer(), '先受理这条对话');
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled();
    await user.click(screen.getByRole('button', { name: '发送' }));

    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '先受理这条对话', host_id: stoppedHost.id });
  });

  it('offers explicit voice input in the composer without starting recognition automatically', async () => {
    mockCommon({ conversations: [conversation] });
    renderPage();

    const voiceButton = await screen.findByRole('button', { name: '开始语音输入' });
    expect(voiceButton).toHaveAttribute('aria-pressed', 'false');
    expect(voiceButton).not.toHaveAttribute('title');
    expect(screen.getByLabelText('语音输入状态').textContent?.trim()).toBe('');
    expect(voiceButton).toBeEnabled();
  });

  it('keeps completed voice text in its draft and rejects a late result after switching conversations', async () => {
    type Result = { isFinal?: boolean; 0?: { transcript?: string } };
    class FakeSpeechRecognition {
      static latest: FakeSpeechRecognition | null = null;
      onresult: ((event: { resultIndex?: number; results: ArrayLike<Result> }) => void) | null = null;
      onerror: ((event: { error?: string }) => void) | null = null;
      onend: (() => void) | null = null;
      start = vi.fn();
      stop = vi.fn();
      abort = vi.fn();
      constructor() { FakeSpeechRecognition.latest = this; }
      emitFinal(transcript: string) {
        this.onresult?.({ resultIndex: 0, results: [{ isFinal: true, 0: { transcript } }] });
      }
    }
    vi.stubGlobal('SpeechRecognition', FakeSpeechRecognition);
    const main = { ...conversation, id: 'c0000001', title: '主会话' };
    const side = { ...conversation, id: 'c0000002', is_main: false, title: '旁聊二' };
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage');
    const user = userEvent.setup();
    renderPage();

    const mainComposer = await findReadyComposer();
    await user.type(mainComposer, '主会话草稿');
    await user.click(screen.getByRole('button', { name: '开始语音输入' }));
    const recognition = FakeSpeechRecognition.latest;
    expect(recognition).not.toBeNull();
    act(() => recognition?.emitFinal('已识别文字'));
    expect(mainComposer).toHaveValue('主会话草稿');
    await user.click(screen.getByRole('button', { name: '停止语音输入' }));
    act(() => recognition?.onend?.());
    await waitFor(() => expect(mainComposer).toHaveValue('主会话草稿 已识别文字'));

    expect(accept).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: '开始语音输入' }));
    const inFlight = FakeSpeechRecognition.latest;
    expect(inFlight).not.toBe(recognition);
    act(() => inFlight?.emitFinal('切换前仍未提交的文字'));
    await user.click(screen.getByText('旁聊'));
    await user.click(await screen.findByRole('button', { name: /旁聊二/ }));
    const sideComposer = await findReadyComposer();
    await waitFor(() => expect(sideComposer).toHaveValue(''));
    expect(inFlight?.abort).toHaveBeenCalledOnce();
    act(() => { inFlight?.emitFinal('迟到文字'); inFlight?.onend?.(); });
    expect(sideComposer).toHaveValue('');
    expect([...assistantDraftRecords.values()].some((draft) => draft.content.includes('迟到文字'))).toBe(false);

    await user.click(screen.getByRole('button', { name: /主会话.*最近更新/ }));
    await waitFor(() => expect(screen.getByRole('heading', { name: '主会话' })).toBeInTheDocument());
    await waitFor(async () => expect(await findReadyComposer()).toHaveValue('主会话草稿 已识别文字'));
  });

  it('uses the default computer without exposing computer or Workspace selectors', async () => {
    mockCommon({ conversations: [conversation], hosts: [targetHost], defaultHostID: targetHost.id });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await findReadyComposer();
    expect(screen.queryByRole('combobox', { name: '选择目标电脑' })).not.toBeInTheDocument();
    expect(screen.queryByRole('combobox', { name: '选择目标 Workspace' })).not.toBeInTheDocument();
    const composer = screen.getByRole('textbox', { name: '消息内容' });
    await user.type(composer, '查看项目文件');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '查看项目文件', host_id: targetHost.id });
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('workspace_id');
    await waitFor(() => expect(composer).toHaveValue(''));
  });

  it('allows a checked text-only model and preserves input when configuration is explicitly absent', async () => {
    const textOnly = { ...model, capabilities: { ...model.capabilities, tools: false }, name: '仅文本模型' };
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.modelConnections).mockResolvedValue({ items: [textOnly], configuration_status: 'configured' });
    availableModelsResponse = { ...defaultAvailableModels, items: [{ id: textOnly.id, name: textOnly.name,
      model_name: textOnly.model_name, capabilities: textOnly.capabilities }] };
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    const view = renderPage();
    const selector = await screen.findByRole('combobox', { name: '选择 AI 模型' });
    expect(await within(selector).findByRole('option', { name: /仅文本模型/ })).toBeInTheDocument();
    await user.type(await findReadyComposer(), '普通文字');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());

    availableModelsResponse = { ...defaultAvailableModels, items: [], configuration_status: 'not_configured', default_model_configured: false, default_model_id: null };
    await view.client.invalidateQueries({ queryKey: ['available-models'] });
    await waitFor(() => expect(view.client.getQueryData<AvailableModels>(['available-models'])?.configuration_status).toBe('not_configured'));
    vi.mocked(portalApi.modelConnections).mockResolvedValue({ items: [], configuration_status: 'not_configured' });
    await view.client.invalidateQueries({ queryKey: ['model-connections'] });
    await waitFor(() => expect(view.client.getQueryData<Awaited<ReturnType<typeof portalApi.modelConnections>>>(['model-connections'])?.configuration_status)
      .toBe('not_configured'));
    const composer = await findReadyComposer();
    await user.type(composer, '仍然保留');
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled();
    await user.click(screen.getByRole('button', { name: '发送' }));
    expect(screen.getByRole('status')).toHaveTextContent(/还没有配置云端模型/);
    expect(composer).toHaveValue('仍然保留');
    expect(accept).toHaveBeenCalledOnce();
  });

  it.each([false, true])('asks for a model before sending without a default, including stale model data: %s', async (stale) => {
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.modelConnections).mockResolvedValue({ items: [model, otherModel], configuration_status: 'configured' });
    vi.mocked(portalApi.preferences).mockResolvedValue({ assistant_name: 'Morde', selected_model_id: null, default_host_id: null, updated_at: timestamp });
    availableModelsResponse = { items: [model, otherModel], configuration_status: 'configured',
      default_model_configured: false, default_model_id: null };
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    const view = renderPage();

    const selector = await screen.findByRole('combobox', { name: '选择 AI 模型' });
    await within(selector).findByRole('option', { name: /备用模型/ });
    await waitFor(() => expect(selector).toHaveValue(''));
    expect(within(selector).getByRole('option', { name: '请选择模型' })).toBeInTheDocument();
    if (stale) await act(async () => { await view.client.invalidateQueries({ queryKey: ['model-connections'], refetchType: 'none' }); });
    const composer = await findReadyComposer();
    await user.type(composer, '查询最近的新闻');
    await user.click(screen.getByRole('button', { name: '发送' }));

    expect(await screen.findByText('请先选择 AI 模型，输入内容已保留。')).toBeInTheDocument();
    expect(composer).toHaveValue('查询最近的新闻');
    expect(accept).not.toHaveBeenCalled();

    await user.selectOptions(selector, model.id);
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '查询最近的新闻', model_id: model.id });
  });

  it('accepts a message when configuration exists but no checked text model is available', async () => {
    mockCommon({ conversations: [conversation] });
    vi.spyOn(portalApi, 'modelConnections').mockResolvedValue({ items: [], configuration_status: 'configured' });
    availableModelsResponse = { ...defaultAvailableModels, items: [], configuration_status: 'configured',
      default_model_configured: false, default_model_id: null };
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await screen.findByText(/当前没有通过检查的文字模型；消息仍可先发送/);
    const composer = await findReadyComposer();
    await user.type(composer, '先保存这条消息');
    await user.click(screen.getByRole('button', { name: '发送' }));

    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '先保存这条消息' });
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('model_id');
    await waitFor(() => expect(composer).toHaveValue(''));
  });

  it('keeps a selected model visible while its health check is pending and omits it from submission', async () => {
    const unchecked = { ...model, id: 'p1122334', name: '待核对模型', checked_at: null };
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.modelConnections).mockResolvedValue({ items: [unchecked, model], configuration_status: 'configured' });
    vi.mocked(portalApi.preferences).mockResolvedValue({ assistant_name: 'Morde', selected_model_id: unchecked.id,
      default_host_id: null, updated_at: timestamp });
    availableModelsResponse = { ...defaultAvailableModels,
      items: [{ id: model.id, name: model.name, model_name: model.model_name, capabilities: model.capabilities }] };
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();

    const selector = await screen.findByRole('combobox', { name: '选择 AI 模型' });
    await waitFor(() => expect(selector).toHaveValue(unchecked.id));
    expect(selector).toHaveValue(unchecked.id);
    expect(within(selector).getByRole('option', { name: '待核对模型 · 请先检查连接' })).toBeDisabled();
    expect(within(selector).getByRole('option', { name: /团队模型/ })).toBeInTheDocument();

    await user.type(await findReadyComposer(), '使用我选的模型');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('model_id');
  });

  it('does not report stale not-configured data after a model refresh fails', async () => {
    mockCommon({ conversations: [conversation] });
    vi.spyOn(portalApi, 'modelConnections')
      .mockResolvedValueOnce({ items: [], configuration_status: 'not_configured' })
      .mockRejectedValueOnce(new Error('模型状态刷新失败'));
    const view = renderPage();

    expect(await screen.findByText(/还没有配置云端模型/)).toBeInTheDocument();
    await act(async () => {
      await view.client.invalidateQueries({ queryKey: ['model-connections'] });
    });

    expect(await screen.findByText(/无法读取模型：模型状态刷新失败/)).toBeInTheDocument();
    expect(screen.queryByText(/还没有配置云端模型/)).not.toBeInTheDocument();
  });

  it('accepts a message while model configuration status is unknown', async () => {
    mockCommon({ conversations: [conversation] });
    vi.spyOn(portalApi, 'modelConnections').mockRejectedValue(new Error('模型检查暂不可用'));
    vi.spyOn(portalApi, 'preferences').mockResolvedValue({ assistant_name: 'Morde', selected_model_id: null, default_host_id: null, updated_at: timestamp });
    availableModelsResponse = { ...defaultAvailableModels, items: [], configuration_status: 'unknown', default_model_configured: false, default_model_id: null };
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage');
    const user = userEvent.setup();
    renderPage();
    await screen.findByText(/无法读取模型：模型检查暂不可用/);
    const composer = await findReadyComposer();
    await user.type(composer, '先保存这条消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '先保存这条消息' });
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('model_id');
    await waitFor(() => expect(composer).toHaveValue(''));
  });

  it('accepts another message while the previous Task is running without attaching it to that Task', async () => {
    const priorMessage = { ...message, client_message_id: 'prior-message-001', routing_status: 'routed' as const };
    const running = { ...task, status: 'running' as const, result: null, finished_at: null };
    mockCommon({ conversations: [conversation], messages: [priorMessage] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(running);
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '另一项工作');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '另一项工作', previous_client_message_id: 'prior-message-001' });
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('reference_task_id');
  });

  it('stops exposing Task Dynamics cancellation and keeps stop intent in the conversation', async () => {
    const first: Task = { ...task, id: 'qtask001', objective: '整理同一份报告摘要', status: 'running', result: null,
      current_revision: 2, desired_revision: 2, finished_at: null };
    const second: Task = { ...first, id: 'qtask002', current_revision: 3, desired_revision: 4 };
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [first, second], next_cursor: null, pending_count: 0 });
    vi.mocked(portalApi.tasks).mockResolvedValue({ items: [first, second], next_cursor: null });
    vi.mocked(portalApi.task).mockImplementation(async (id) => id === first.id ? first : second);
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const stop = vi.spyOn(portalApi, 'taskAction');
    const user = userEvent.setup();
    const view = renderPage();

    const firstDetail = await findTaskActivity(first.id);
    expect(within(firstDetail).queryByRole('button', { name: /停止此任务/ })).not.toBeInTheDocument();
    const secondDetail = await findTaskActivity(second.id);
    expect(within(secondDetail).queryByRole('button', { name: /停止此任务/ })).not.toBeInTheDocument();
    await user.type(await findReadyComposer(), '停止 qtask002');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({ content: '停止 qtask002' });
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('reference_task_id');
    expect(stop).not.toHaveBeenCalled();
    expect(view.client.getQueryData<Task>(['task', first.id])?.status).toBe('running');
    expect(view.client.getQueryData<Task>(['task', second.id])?.status).toBe('running');
  });

  it('shows tasks from other conversations in the global Task Dynamics panel', async () => {
    const other = { ...conversation, id: 'c7654321', is_main: false, title: '另一会话' };
    const globalTask: Task = { ...task, id: 'q7654321', conversation_id: other.id, objective: '另一会话里的任务',
      status: 'running', result: null, finished_at: null };
    mockCommon({ conversations: [conversation, other], messages: [message] });
    vi.mocked(portalApi.conversation).mockImplementation(async (id) => id === other.id ? other : conversation);
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (id) => ({
      items: id === conversation.id ? [message] : [], next_cursor: null,
    }));
    vi.mocked(portalApi.tasks).mockResolvedValue({ items: [globalTask], next_cursor: null });
    vi.mocked(portalApi.task).mockImplementation(async (id) => id === globalTask.id ? globalTask : { ...task, id });
    const user = userEvent.setup();
    renderPage();

    await openTaskDynamics();
    await waitFor(() => expect(portalApi.tasks).toHaveBeenCalledWith());
    const globalTaskCard = document.querySelector<HTMLElement>(`#assistant-task-panel [data-task-id="${globalTask.id}"]`);
    const pagination = globalTaskCard?.closest<HTMLElement>('.screen-pagination');
    for (const pageButton of pagination?.querySelectorAll<HTMLButtonElement>('.screen-pagination__controls button[aria-label^="第 "]') ?? []) {
      if (!globalTaskCard?.closest('.screen-pagination__item')?.hasAttribute('hidden')) break;
      await user.click(pageButton);
    }
    const card = await screen.findByRole('button', { name: /查看任务：另一会话里的任务，执行中/ });
    await user.click(card);

    await waitFor(() => expect(document.querySelector(
      `#assistant-task-panel .task-panel-detail .task-activity[data-task-id="${globalTask.id}"]`,
    )).not.toBeNull());
    expect(portalApi.task).toHaveBeenCalledWith(globalTask.id);
    expect(vi.mocked(portalApi.conversationMessages).mock.calls.some(([id]) => id === other.id)).toBe(false);
    expect(await findReadyComposer()).toBeEnabled();
  });

  it('keeps a paused project task in the details panel without opening a personal chat', async () => {
    const projectConversationID = 'c7654321';
    const pausedTask: Task = { ...task, id: 'q7654321', conversation_id: projectConversationID, objective: '核对固定区间',
      status: 'waiting_user', waiting_reason: 'workspace_range_repeat', result: null, finished_at: null,
      conversation_target: { kind: 'project', conversation_id: projectConversationID, project_id: 'j7654321' } };
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.tasks).mockResolvedValue({ items: [pausedTask], next_cursor: null });
    vi.mocked(portalApi.task).mockResolvedValue(pausedTask);
    const user = userEvent.setup();
    renderPage();

    await openTaskDynamics();
    await user.click(await screen.findByRole('button', { name: /查看任务：核对固定区间，重复读取已暂停/ }));
    expect(await screen.findByRole('region', { name: '工作项：核对固定区间' })).toBeInTheDocument();
    expect(vi.mocked(portalApi.conversationMessages).mock.calls.some(([id]) => id === projectConversationID)).toBe(false);
  });

  it('shows recent task network errors globally and retries from the sidebar', async () => {
    mockCommon({ conversations: [conversation] });
    let recentReads = 0;
    const readTasks = vi.mocked(portalApi.conversationTasks).mockImplementation(async (_id, options) => {
      if (options?.view === 'recent' && recentReads++ === 0) throw new TypeError('Failed to fetch');
      return { items: [], next_cursor: null, pending_count: 0 };
    });
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    const recentError = await screen.findByRole('alert');
    expect(recentError).toHaveTextContent('网络异常，部分对话数据暂时无法读取。');
    expect(recentError.closest('.error-notice-overlay')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '刷新任务与文件侧边栏' }));
    await waitFor(() => expect(screen.queryByText('网络异常，部分对话数据暂时无法读取。')).not.toBeInTheDocument());
    expect(readTasks).toHaveBeenCalledWith(conversation.id, { view: 'recent' });
    expect(readTasks.mock.calls.filter(([, options]) => options?.view === 'recent')).toHaveLength(2);
  });

  it('keeps task and file results scoped to the selected conversation when an older task request finishes late', async () => {
    const main = { ...conversation, title: '主会话' };
    const side = { ...conversation, id: 'c7654321', is_main: false, title: '旁聊文件会话' };
    const mainMessage = { ...message, conversation_id: main.id, task_id: 'q1234567', attachment_ids: ['a1234567'], content: '主会话附件' };
    const sideMessage = { ...message, conversation_id: side.id, id: 'm7654321', task_id: 'q7654321', attachment_ids: ['a7654321', 'a7654322'], content: '旁聊附件' };
    const mainTask = { ...task, conversation_id: main.id, objective: '主会话任务', status: 'running' as const, result: null, finished_at: null };
    const sideTask = { ...task, id: 'q7654321', conversation_id: side.id, objective: '旁聊任务', status: 'completed' as const,
      artifacts: [{ id: 'f7654321', step_id: 's7654321', label: '旁聊成果', path: 'reports/side.txt', media_type: 'text/plain',
        task_revision: 1, workspace_id: 'w7654321', workspace_revision: 5, size_bytes: 12, sha256: 'a'.repeat(64), verified: true,
        batch_item_id: null, batch_attempt: 1, created_at: timestamp }] };
    const sideTask2 = { ...sideTask, id: 'q8765432', objective: '旁聊第二任务', artifacts: [] };
    let resolveMainTasks!: (value: Awaited<ReturnType<typeof portalApi.conversationTasks>>) => void;
    const mainTaskResult = new Promise<Awaited<ReturnType<typeof portalApi.conversationTasks>>>((resolve) => { resolveMainTasks = resolve; });
    mockCommon({ conversations: [main, side], mainConversation: { status: 'ready', conversation_id: main.id, version: 1 } });
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (id) => ({
      items: id === main.id ? [mainMessage] : [sideMessage], next_cursor: null,
    }));
    vi.spyOn(portalApi, 'myAgentWorkspace').mockResolvedValue({ id: 'w1234567', root_path: '~/workspace', state: 'ready' });
    vi.spyOn(portalApi, 'agentWorkspaceEntries').mockResolvedValue({
      workspace_id: 'w1234567', path: '', entries: [{ name: '报告.md', path: '报告.md', kind: 'file', size_bytes: 12, modified_at: timestamp }],
    });
    const conversationTaskRead = vi.mocked(portalApi.conversationTasks).mockImplementation(async (id, options) => {
      if (id === main.id && options?.view !== 'recent') return mainTaskResult;
      if (id === side.id && options?.view === 'recent') return { items: [], next_cursor: null, pending_count: 0 };
      if (id === side.id) return { items: [sideTask, sideTask2], next_cursor: null, pending_count: 0 };
      return { items: [], next_cursor: null, pending_count: 0 };
    });
    vi.mocked(portalApi.task).mockImplementation(async (id) => id === sideTask.id ? sideTask : id === sideTask2.id ? sideTask2 : mainTask);
    const user = userEvent.setup();
    renderPage();

    const sidebar = await screen.findByRole('complementary', { name: '对话' });
    await user.click(within(sidebar).getByRole('button', { name: /旁聊文件会话/ }));
    await findTaskActivity(sideTask.id);
    expect(conversationTaskRead).toHaveBeenCalledWith(side.id, { view: 'recent' });
    expect(screen.queryByText('主会话任务')).not.toBeInTheDocument();
    resolveMainTasks({ items: [mainTask], next_cursor: null, pending_count: 0 });
    await waitFor(() => expect(screen.queryByText('主会话任务')).not.toBeInTheDocument());

    const taskPanel = document.querySelector<HTMLElement>('#assistant-task-panel')!;
    await user.click(within(taskPanel).getByRole('button', { name: /返回任务列表/ }));
    expect(within(taskPanel).getByText('旁聊任务')).toBeInTheDocument();
    expect(within(taskPanel).getByText('旁聊第二任务')).toBeInTheDocument();
    await user.click(within(taskPanel).getByRole('button', { name: '文件' }));
    const filesPanel = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-files')!;
    expect(within(filesPanel).getByRole('link', { name: '管理本机项目' })).toHaveAttribute('href', '/hosts?sync=1');
    expect(within(filesPanel).queryByRole('heading', { name: 'Agent Workspace' })).not.toBeInTheDocument();
    expect(within(filesPanel).getByRole('link', { name: '下载消息附件 1' })).toHaveAttribute(
      'href', '/api/personal-data/attachments/a7654321');
    expect(within(filesPanel).queryByRole('link', { name: /a1234567/ })).not.toBeInTheDocument();
    expect(within(filesPanel).queryByText('主会话任务')).not.toBeInTheDocument();
    expect(within(filesPanel).getByRole('button', { name: '下一页' })).toBeEnabled();
    await user.click(within(filesPanel).getByRole('button', { name: '下一页' }));
    expect(within(filesPanel).getByRole('link', { name: '下载消息附件 2' })).toHaveAttribute(
      'href', '/api/personal-data/attachments/a7654322');
    await user.click(within(filesPanel).getByRole('button', { name: '第 3 页' }));
    expect(within(filesPanel).getByText('旁聊成果')).toBeInTheDocument();
    expect(within(filesPanel).getByRole('button', { name: '查看任务工作项' })).toBeInTheDocument();

    await user.click(within(taskPanel).getByRole('button', { name: '任务' }));
    await findTaskActivity(sideTask.id);
    await user.click(within(sidebar).getByRole('button', { name: /主会话/ }));
    await waitFor(() => expect(within(taskPanel).getByText('主会话任务')).toBeInTheDocument());
    expect(within(taskPanel).queryByText('旁聊任务')).not.toBeInTheDocument();
    await user.click(within(taskPanel).getByRole('button', { name: '文件' }));
    const mainFilesPanel = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-files')!;
    expect(await within(mainFilesPanel).findByRole('heading', { name: 'Agent Workspace' })).toBeInTheDocument();
    expect(within(mainFilesPanel).getByRole('link', { name: '下载云端文件 报告.md' })).toHaveAttribute(
      'href', '/api/workspaces/w1234567/files/%E6%8A%A5%E5%91%8A.md');
    expect(portalApi.agentWorkspaceEntries).toHaveBeenCalledWith('w1234567', { limit: 100 });
    expect(within(mainFilesPanel).getByRole('link', { name: '下载消息附件 1' })).toHaveAttribute(
      'href', '/api/personal-data/attachments/a1234567');
    expect(within(mainFilesPanel).queryByRole('link', { name: /a7654321/ })).not.toBeInTheDocument();
    expect(within(mainFilesPanel).queryByText('旁聊成果')).not.toBeInTheDocument();
  });

  it('uses the newest server predecessor when history is returned newest first', async () => {
    const newest = { ...message, id: 'm7654321', sequence: 8, content: '近期上下文', client_message_id: 'recent-client-message' };
    const oldest = { ...message, id: 'm1234568', sequence: 2, content: '旧上下文', client_message_id: 'old-client-message' };
    mockCommon({ conversations: [conversation], messages: [newest, oldest] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '继续这次对话');
    await user.click(screen.getByRole('button', { name: '发送' }));

    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]![1]).toMatchObject({
      content: '继续这次对话', previous_client_message_id: 'recent-client-message',
    });
  });

  it('accepts long UTF-8 text within the character limit', async () => {
    mockCommon({ conversations: [conversation] });
    const submit = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await screen.findByRole('option', { name: /团队模型/ });
    const content = '中文a'.repeat(4000);
    fireEvent.change(await findReadyComposer(), { target: { value: content } });
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(submit).toHaveBeenCalledOnce());
    expect(submit.mock.calls[0]![1].content).toBe(content);
    expect(submit.mock.calls[0]![1]).not.toHaveProperty('previous_client_message_id');
  });

  it('keeps a lost message acceptance pending without message-level retry controls', async () => {
    mockCommon({ conversations: [conversation] });
    const submit = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockRejectedValueOnce(new ApiError({ message: '连接中断', code: 'network_error', status: 503 }))
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.type(composer, '保存后断线');
    await user.click(screen.getByRole('button', { name: '发送' }));
    expect(screen.queryByRole('img', { name: '主 Agent 已接下，正在处理' })).not.toBeInTheDocument();
    expect(composer).toBeEnabled();
    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(within(article).getByText('保存后断线')).toBeInTheDocument();
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article).queryByRole('button')).not.toBeInTheDocument();
    expect(submit).toHaveBeenCalledOnce();
  });

  it('reconciles a lost acceptance response by receipt without posting the message twice', async () => {
    mockCommon({ conversations: [conversation] });
    const submit = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockRejectedValueOnce(new ApiError({ message: '连接中断', code: 'network_error', status: 503 }));
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (id, _cursor, clientMessageID) => {
      const sent = submit.mock.calls[0];
      return sent && sent[0] === id && sent[1].client_message_id === clientMessageID
        ? { items: [acceptedReceipt(id, sent[1]).message], next_cursor: null }
        : { items: [], next_cursor: null };
    });
    const serviceInstanceID = clientContract.capabilities.cloud_execution.service_instance_id;
    const scope = messageOutboxScope(authUser.id, serviceInstanceID);
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '回执丢失后自动核对');
    await user.click(screen.getByRole('button', { name: '发送' }));

    await waitFor(() => expect(portalApi.conversationMessages).toHaveBeenCalledWith(
      conversation.id, undefined, expect.any(String), serviceInstanceID, authUser.id,
    ));
    await waitFor(async () => expect(await messageOutbox.read(scope)).toHaveLength(0));
    expect(submit).toHaveBeenCalledOnce();
    expect(screen.queryByRole('button', { name: '重新发送这条消息' })).not.toBeInTheDocument();
    expect(screen.queryByText('前一条消息尚未确认，请先核对后重试。')).not.toBeInTheDocument();
  });

  it('sends a later message while its predecessor receipt is unknown', async () => {
    mockCommon({ conversations: [conversation] });
    const submit = vi.spyOn(portalApi, 'acceptConversationMessage')
      .mockRejectedValueOnce(new ApiError({ message: '连接中断', code: 'network_error', status: 503 }))
      .mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '第一条待确认');
    await user.click(screen.getByRole('button', { name: '发送' }));
    const firstArticle = await screen.findByRole('article', { name: '你的消息' });
    expect(within(firstArticle).getByText('第一条待确认')).toBeInTheDocument();
    expect(within(firstArticle).queryByRole('status')).not.toBeInTheDocument();
    expect(within(firstArticle).queryByRole('button')).not.toBeInTheDocument();
    const firstCall = submit.mock.calls[0]!;
    await user.type(await findReadyComposer(), '后续消息');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(submit).toHaveBeenCalledTimes(2));
    expect(submit.mock.calls[0]).toEqual(firstCall);
    expect(submit.mock.calls[0]![1].content).toBe('第一条待确认');
    expect(submit.mock.calls[1]![1]).toMatchObject({
      content: '后续消息', previous_client_message_id: firstCall[1].client_message_id,
    });
    expect(screen.queryByText('前一条消息尚未确认，请先核对后重试。')).not.toBeInTheDocument();
  });

  it('clears the obsolete predecessor warning from messages already saved in the outbox', async () => {
    mockCommon({ conversations: [conversation] });
    const serviceInstanceID = clientContract.capabilities.cloud_execution.service_instance_id;
    const scope = messageOutboxScope(authUser.id, serviceInstanceID);
    const legacyError = '前一条消息尚未确认，请先核对后重试。';
    const legacyMessage: PendingConversationMessage = {
      actorID: authUser.id, serviceInstanceID, conversationID: conversation.id, attachments: [], status: 'sending',
      error: legacyError, createdAt: Date.now(),
      request: { client_message_id: 'legacy-msg-0001', content: '旧待发消息', previous_client_message_id: 'prior-msg-0001' },
    };
    await messageOutbox.update(scope, () => [legacyMessage]);
    renderPage();

    expect(await screen.findByText('旧待发消息')).toBeInTheDocument();
    await waitFor(async () => expect((await messageOutbox.read(scope))[0]?.error).toBeUndefined());
    expect((await messageOutbox.read(scope))[0]?.status).toBe('unknown');
    expect(screen.queryByText(legacyError)).not.toBeInTheDocument();
  });

  it('keeps a failed local message visible without a status or retry button inside its bubble', async () => {
    mockCommon({ conversations: [conversation] });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockRejectedValue(
      new ApiError({ message: '账号身份不匹配', code: 'conflict', status: 409 }),
    );
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '账号切换前的内容');
    await user.click(screen.getByRole('button', { name: '发送' }));
    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(within(article).getByText('账号切换前的内容')).toBeInTheDocument();
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article).queryByRole('button')).not.toBeInTheDocument();
    expect(accept.mock.calls[0]?.[4]).toBe(authUser.id);
  });

  it('keeps an interrupted attachment message bubble free of status and retry controls', async () => {
    vi.stubGlobal('crypto', webcrypto);
    mockCommon({ conversations: [conversation] });
    const submit = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const replace = vi.spyOn(portalApi, 'replacePersonalObject').mockResolvedValue({
      object_type: 'library_item', object_id: 'chat-upload', result_revision: 1, account_change_sequence: 1, replay: false,
    });
    const upload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload').mockRejectedValue(new Error('上传中断'));
    const chunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk');
    const commit = vi.spyOn(portalApi, 'commitPersonalAttachment');
    const associate = vi.spyOn(portalApi, 'associateConversationAttachment').mockResolvedValue(undefined);
    const user = userEvent.setup();
    renderPage();
    await user.upload(await screen.findByLabelText('添加附件'), new File(['hello'], 'brief.txt', { type: 'text/plain' }));
    await user.type(await findReadyComposer(), '请阅读附件');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(submit).toHaveBeenCalledOnce());
    const article = await screen.findByText('请阅读附件').then((node) => node.closest<HTMLElement>('.chat-message'));
    expect(article).not.toBeNull();
    expect(article).toHaveTextContent('请阅读附件');
    expect(within(article!).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article!).queryByRole('button')).not.toBeInTheDocument();
    expect(within(article!).queryByText(/上传中断/)).not.toBeInTheDocument();
    expect(submit).toHaveBeenCalledOnce();
    expect(screen.getByRole('textbox', { name: '消息内容' })).toBeEnabled();
    const body = submit.mock.calls[0]![1];
    expect(body.client_attachment_ids).toHaveLength(1);
    expect(body.content).toBe('请阅读附件');
    expect(replace).toHaveBeenCalledOnce();
    expect(upload).toHaveBeenCalledOnce();
    expect(chunk).not.toHaveBeenCalled();
    expect(commit).not.toHaveBeenCalled();
    expect(associate).not.toHaveBeenCalled();
  });

  it('keeps an interrupted large attachment message free of status and retry controls', async () => {
    vi.stubGlobal('crypto', webcrypto);
    mockCommon({ conversations: [conversation], messages: [message] });
    const submit = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const replace = vi.spyOn(portalApi, 'replacePersonalObject').mockResolvedValue({
      object_type: 'library_item', object_id: 'chat-large-upload', result_revision: 1, account_change_sequence: 1, replay: false,
    });
    const upload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload')
      .mockResolvedValueOnce({ upload_id: 'pu_0123456789abcdef0123456789abcdef', state: 'active', chunk_count: 2,
        received_sequences: [], replay: false })
      .mockResolvedValueOnce({ upload_id: 'pu_0123456789abcdef0123456789abcdef', state: 'active', chunk_count: 2,
        received_sequences: [0], replay: true });
    let interrupted = false;
    const chunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockImplementation(async (_uploadID, sequence) => {
      if (sequence === 1 && !interrupted) {
        interrupted = true;
        throw new Error('synthetic chunk interruption');
      }
      return { upload_id: 'pu_0123456789abcdef0123456789abcdef', sequence, replay: false };
    });
    vi.spyOn(portalApi, 'commitPersonalAttachment').mockResolvedValue({
      attachment_id: 'pa_0123456789abcdef0123456789abcdef', object_type: 'library_item', object_id: 'chat-large-upload',
      result_revision: 2, account_change_sequence: 2, replay: false,
    });
    const associate = vi.spyOn(portalApi, 'associateConversationAttachment').mockResolvedValue(undefined);
    const user = userEvent.setup();
    renderPage();

    const bytes = new Uint8Array(4 * 1024 * 1024 + 7);
    await user.upload(await screen.findByLabelText('添加附件'), new File([bytes], 'large.docx', {
      type: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
    }));
    await user.type(await findReadyComposer(), '读取大文件');
    await user.click(screen.getByRole('button', { name: '发送' }));
    const article = await screen.findByText('读取大文件').then((node) => node.closest<HTMLElement>('.chat-message'));
    expect(article).not.toBeNull();
    expect(article).toHaveTextContent('读取大文件');
    expect(within(article!).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article!).queryByRole('button')).not.toBeInTheDocument();
    expect(screen.queryByText(/synthetic chunk interruption/)).not.toBeInTheDocument();
    expect(submit).toHaveBeenCalledOnce();
    expect(associate).not.toHaveBeenCalled();
    expect(upload).toHaveBeenCalledOnce();
    await waitFor(() => expect(chunk.mock.calls.map((call) => call[1])).toEqual([0, 1]));
    expect(chunk.mock.calls.map((call) => call[1])).toEqual([0, 1]);
    expect(replace).toHaveBeenCalledOnce();
  });

  it('extracts PDF text locally and uploads only the bounded text derivative to the Task', async () => {
    vi.stubGlobal('crypto', webcrypto);
    mockCommon({ conversations: [conversation], messages: [message] });
    pdfMock.getDocument.mockReturnValue({
      promise: Promise.resolve({ numPages: 1, getPage: async () => ({
        getTextContent: async () => ({ items: [{ str: '仅派生文本进入任务附件' }] }),
        cleanup: vi.fn(),
      }) }),
      destroy: vi.fn().mockResolvedValue(undefined),
    });
    const submit = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const replace = vi.spyOn(portalApi, 'replacePersonalObject').mockResolvedValue({
      object_type: 'library_item', object_id: 'chat-pdf-text', result_revision: 1, account_change_sequence: 1, replay: false,
    });
    const upload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload').mockResolvedValue({
      upload_id: 'pu_0123456789abcdef0123456789abcdef', state: 'active', chunk_count: 1, received_sequences: [], replay: false,
    });
    const chunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockResolvedValue({
      upload_id: 'pu_0123456789abcdef0123456789abcdef', sequence: 0, replay: false,
    });
    vi.spyOn(portalApi, 'commitPersonalAttachment').mockResolvedValue({
      attachment_id: 'pa_0123456789abcdef0123456789abcdef', object_type: 'library_item', object_id: 'chat-pdf-text',
      result_revision: 2, account_change_sequence: 2, replay: false,
    });
    const associate = vi.spyOn(portalApi, 'associateConversationAttachment').mockResolvedValue(undefined);
    const user = userEvent.setup();
    renderPage();

    await user.upload(await screen.findByLabelText('添加附件'), new File(['synthetic PDF original'], 'brief.pdf', { type: 'application/pdf' }));
    expect(await screen.findByText('brief.pdf · 已提取文字')).toBeInTheDocument();
    await user.type(await findReadyComposer(), '总结这份 PDF');
    await user.click(screen.getByRole('button', { name: '发送' }));

    await waitFor(() => expect(associate).toHaveBeenCalledOnce());
    const body = submit.mock.calls[0]![1];
    expect(body.content).toBe('总结这份 PDF');
    expect(body.client_attachment_ids).toHaveLength(1);
    expect(replace.mock.calls[0]?.[3]).toEqual(expect.objectContaining({
      name: 'brief.pdf.txt', mime: 'text/plain',
    }));
    expect(upload.mock.calls[0]?.[0]).toEqual(expect.objectContaining({ media_type: 'text/plain' }));
    const uploaded = new TextDecoder().decode(chunk.mock.calls[0]?.[2] as ArrayBuffer);
    expect(uploaded).toMatch(/^MORDE_PDF_PAGES_V1\n/);
    expect(JSON.parse(uploaded.slice(uploaded.indexOf('\n') + 1))).toEqual({
      source_sha256: expect.stringMatching(/^[a-f0-9]{64}$/),
      total_pages: 1,
      pages: [{ page: 1, source: 'text', complete: true, text: '仅派生文本进入任务附件' }],
    });
    expect(uploaded).not.toContain('synthetic PDF original');
  });

  it('cancels local PDF OCR explicitly while keeping its preparation attached to the original conversation', async () => {
    vi.stubGlobal('crypto', webcrypto);
    const otherConversation = { ...conversation, id: 'c7654321', title: '另一个会话' };
    mockCommon({ conversations: [conversation, otherConversation] });
    const page = {
      getTextContent: vi.fn(async () => ({ items: [] })),
      getViewport: vi.fn(({ scale }: { scale: number }) => ({ width: 300 * scale, height: 150 * scale })),
      render: vi.fn(() => ({ promise: Promise.resolve(), cancel: vi.fn() })),
      cleanup: vi.fn(),
    };
    const destroy = vi.fn().mockResolvedValue(undefined);
    pdfMock.getDocument.mockReturnValue({
      promise: Promise.resolve({ numPages: 1, getPage: async () => page }),
      destroy,
    });
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockImplementation(() => ({}) as CanvasRenderingContext2D);
    const worker = {
      recognize: vi.fn(() => new Promise(() => undefined)),
      terminate: vi.fn().mockResolvedValue(undefined),
    };
    tesseractMock.createWorker.mockResolvedValue(worker);
    const user = userEvent.setup();
    renderPage();

    await user.upload(await screen.findByLabelText('添加附件'), new File(['synthetic PDF original'], 'scan.pdf', { type: 'application/pdf' }));
    await waitFor(() => expect(worker.recognize).toHaveBeenCalledOnce());
    await user.click(screen.getByRole('button', { name: '取消读取' }));
    await waitFor(() => expect(worker.terminate).toHaveBeenCalledOnce());
    expect(screen.getByText('scan.pdf · 已暂停读取')).toBeInTheDocument();

    await user.upload(screen.getByLabelText('添加附件'), new File(['synthetic PDF original'], 'scan-again.pdf', { type: 'application/pdf' }));
    await waitFor(() => expect(worker.recognize).toHaveBeenCalledTimes(2));
    expect(screen.getByText('scan.pdf · 已暂停读取')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /另一个会话/ }));
    await waitFor(() => expect(screen.getByRole('heading', { name: '另一个会话' })).toBeInTheDocument());
    expect(worker.terminate).toHaveBeenCalledOnce();
    await user.click(screen.getByRole('button', { name: /主会话/ }));
    expect(await screen.findByText('scan-again.pdf · 待读取')).toBeInTheDocument();
    expect(screen.getByText('scan.pdf · 已暂停读取')).toBeInTheDocument();
    expect(worker.terminate).toHaveBeenCalledOnce();
    expect(worker.recognize).toHaveBeenCalledTimes(2);
    await user.click(screen.getByRole('button', { name: '取消读取' }));
    await waitFor(() => expect(worker.terminate).toHaveBeenCalledTimes(2));

    expect(destroy).toHaveBeenCalledTimes(2);
    expect(screen.queryByText('scan.pdf · 已提取文字')).not.toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('previews Office text only after an explicit click and renders the result as plain text', async () => {
    mockCommon({ conversations: [conversation] });
    const previewRequests: { mediaType: string | null; bodySize: number }[] = [];
    server.use(http.post('*/api/personal-data/office-preview', async ({ request }) => {
      previewRequests.push({ mediaType: request.headers.get('content-type'), bodySize: (await request.arrayBuffer()).byteLength });
      return HttpResponse.json({ text: '<script>text only</script>\nA1=42' });
    }));
    const user = userEvent.setup();
    renderPage();

    const file = new File(['synthetic DOCX bytes'], 'synthetic.docx', {
      type: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
    });
    await user.upload(await screen.findByLabelText('添加附件'), file);
    expect(screen.getByText('synthetic.docx')).toBeInTheDocument();
    expect(previewRequests).toHaveLength(0);

    await user.click(screen.getByRole('button', { name: '预览附件 synthetic.docx' }));
    const result = await screen.findByRole('region', { name: '文本预览 synthetic.docx' });
    expect(result.textContent).toContain('<script>text only</script>\nA1=42');
    expect(result.querySelector('script')).toBeNull();
    expect(previewRequests).toEqual([{
      mediaType: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document', bodySize: file.size,
    }]);
    expect(screen.getByText('synthetic.docx')).toBeInTheDocument();
  });

  it('stages dropped Office files like file selection without sending or requesting a preview', async () => {
    vi.stubGlobal('crypto', webcrypto);
    mockCommon({ conversations: [conversation] });
    const preview = vi.spyOn(portalApi, 'previewPersonalOfficeText').mockResolvedValue('synthetic local preview');
    const send = vi.spyOn(portalApi, 'acceptConversationMessage');
    const createUpload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload');
    const file = new File(['synthetic DOCX bytes'], 'synthetic.docx', {
      type: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
    });
    const user = userEvent.setup();
    renderPage();

    const picker = await screen.findByLabelText('添加附件');
    await user.upload(picker, file);
    expect(await screen.findByText('synthetic.docx')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '移除附件 synthetic.docx' }));
    const composer = await findReadyComposer();
    const transfer = fileDragDataTransfer([], ['Files'], [{ kind: 'file', getAsFile: () => file } as DataTransferItem]);
    expect(fireEvent.dragOver(composer, { dataTransfer: transfer })).toBe(false);
    expect(transfer.dropEffect).toBe('copy');
    expect(fireEvent.drop(composer, { dataTransfer: transfer })).toBe(false);

    expect(await screen.findByText('synthetic.docx')).toBeInTheDocument();
    expect(preview).not.toHaveBeenCalled();
    expect(send).not.toHaveBeenCalled();
    expect(createUpload).not.toHaveBeenCalled();

    const textTransfer = fileDragDataTransfer([], ['text/plain']);
    expect(fireEvent.drop(composer, { dataTransfer: textTransfer })).toBe(true);
  });

  it('rejects the same oversized file from the picker and composer drop', async () => {
    vi.stubGlobal('crypto', webcrypto);
    mockCommon({ conversations: [conversation] });
    const send = vi.spyOn(portalApi, 'acceptConversationMessage');
    const createUpload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload');
    const file = new File(['x'.repeat(512 * 1024 + 1)], 'oversized.png', { type: 'image/png' });
    const user = userEvent.setup();
    renderPage();

    await user.upload(await screen.findByLabelText('添加附件'), file);
    const pickerError = await screen.findByRole('alert');
    expect(pickerError).toHaveTextContent('oversized.png：图片不能超过 512 KiB。');
    await waitFor(() => expect(screen.queryByText('oversized.png')).not.toBeInTheDocument());
    await user.click(screen.getByRole('button', { name: '关闭错误提示' }));

    const form = (await findReadyComposer()).closest('form');
    expect(form).not.toBeNull();
    const transfer = fileDragDataTransfer([file]);
    expect(fireEvent.drop(form!, { dataTransfer: transfer })).toBe(false);
    expect(await screen.findByRole('alert')).toHaveTextContent('oversized.png：图片不能超过 512 KiB。');
    expect(send).not.toHaveBeenCalled();
    expect(createUpload).not.toHaveBeenCalled();
  });

  it('applies the 16 attachment limit across picker selection and composer drop', async () => {
    vi.stubGlobal('crypto', webcrypto);
    mockCommon({ conversations: [conversation] });
    const send = vi.spyOn(portalApi, 'acceptConversationMessage');
    const createUpload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload');
    const user = userEvent.setup();
    renderPage();

    const selectedFiles = Array.from({ length: 16 }, (_, index) => new File([`local ${index}`], `picker-${index}.txt`, { type: 'text/plain' }));
    await user.upload(await screen.findByLabelText('添加附件'), selectedFiles);
    await waitFor(() => expect(screen.getAllByRole('button', { name: /移除附件/ })).toHaveLength(16));

    const composer = await findReadyComposer();
    const transfer = fileDragDataTransfer([new File(['extra'], 'drop-extra.txt', { type: 'text/plain' })]);
    expect(fireEvent.drop(composer, { dataTransfer: transfer })).toBe(false);
    expect(await screen.findByRole('alert')).toHaveTextContent('每条消息最多添加 16 个附件。');
    expect(screen.getAllByRole('button', { name: /移除附件/ })).toHaveLength(16);
    expect(send).not.toHaveBeenCalled();
    expect(createUpload).not.toHaveBeenCalled();
  });

  it('releases local image preview URLs when the attachment leaves its draft', async () => {
    vi.stubGlobal('crypto', webcrypto);
    mockCommon({ conversations: [conversation] });
    const createURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:synthetic-image-preview');
    const revokeURL = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    const user = userEvent.setup();
    renderPage();

    const image = new File(['synthetic image bytes'], 'preview.png', { type: 'image/png' });
    await user.upload(await screen.findByLabelText('添加附件'), image);
    expect(await screen.findByRole('img', { name: '图片预览：preview.png' })).toHaveAttribute('src', 'blob:synthetic-image-preview');
    expect(createURL).toHaveBeenCalledWith(image);
    await user.click(screen.getByRole('button', { name: '移除附件 preview.png' }));
    await waitFor(() => expect(revokeURL).toHaveBeenCalledWith('blob:synthetic-image-preview'));
    expect(screen.queryByRole('img', { name: '图片预览：preview.png' })).not.toBeInTheDocument();
  });

  it('keeps the attachment and message draft when Office text preview fails', async () => {
    mockCommon({ conversations: [conversation] });
    vi.spyOn(portalApi, 'previewPersonalOfficeText').mockRejectedValue(new Error('synthetic parse failure'));
    const user = userEvent.setup();
    renderPage();

    await user.upload(await screen.findByLabelText('添加附件'), new File(['synthetic malformed DOCX'], 'draft.docx', {
      type: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
    }));
    const message = await findReadyComposer();
    await user.type(message, '保留此草稿');
    await user.click(screen.getByRole('button', { name: '预览附件 draft.docx' }));

    const error = await screen.findByRole('alert');
    expect(error).toHaveTextContent('draft.docx 预览失败：synthetic parse failure');
    expect(error.closest('.assistant-composer')).toBeNull();
    expect(screen.getByText('draft.docx')).toBeInTheDocument();
    expect(message).toHaveValue('保留此草稿');
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled();
  });

  it('accepts PPTX and uploads it with the presentation MIME type for Task Reader extraction', async () => {
    vi.stubGlobal('crypto', webcrypto);
    mockCommon({ conversations: [conversation], messages: [message] });
    const submit = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const replace = vi.spyOn(portalApi, 'replacePersonalObject').mockResolvedValue({
      object_type: 'library_item', object_id: 'chat-pptx', result_revision: 1, account_change_sequence: 1, replay: false,
    });
    const upload = vi.spyOn(portalApi, 'createPersonalAttachmentUpload').mockResolvedValue({
      upload_id: 'pu_0123456789abcdef0123456789abcdef', state: 'active', chunk_count: 1, received_sequences: [], replay: false,
    });
    const chunk = vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockResolvedValue({
      upload_id: 'pu_0123456789abcdef0123456789abcdef', sequence: 0, replay: false,
    });
    vi.spyOn(portalApi, 'commitPersonalAttachment').mockResolvedValue({
      attachment_id: 'pa_0123456789abcdef0123456789abcdef', object_type: 'library_item', object_id: 'chat-pptx',
      result_revision: 2, account_change_sequence: 2, replay: false,
    });
    const associate = vi.spyOn(portalApi, 'associateConversationAttachment').mockResolvedValue(undefined);
    const user = userEvent.setup();
    renderPage();

    const picker = await screen.findByLabelText('添加附件');
    expect(picker).toHaveAttribute('accept', expect.stringContaining('.pptx'));
    await user.upload(picker, new File(['synthetic PPTX bytes'], 'brief.pptx', {
      type: 'application/vnd.openxmlformats-officedocument.presentationml.presentation',
    }));
    expect(await screen.findByText('brief.pptx')).toBeInTheDocument();
    await user.type(await findReadyComposer(), '总结演示文稿');
    await user.click(screen.getByRole('button', { name: '发送' }));

    await waitFor(() => expect(associate).toHaveBeenCalledOnce());
    expect(submit.mock.calls[0]?.[1].client_attachment_ids).toHaveLength(1);
    expect(replace.mock.calls[0]?.[3]).toEqual(expect.objectContaining({
      name: 'brief.pptx', mime: 'application/vnd.openxmlformats-officedocument.presentationml.presentation',
    }));
    expect(upload.mock.calls[0]?.[0].media_type).toBe('application/vnd.openxmlformats-officedocument.presentationml.presentation');
    expect(new TextDecoder().decode(chunk.mock.calls[0]?.[2] as ArrayBuffer)).toBe('synthetic PPTX bytes');
  });

  it('recovers a streaming assistant message from the Task snapshot after conversation history expires', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(asLegacyTask({
      ...task, status: 'running', result: null, finished_at: null,
      assistant_message: {
        id: 'm8765432', conversation_id: conversation.id, sequence: 2, task_id: task.id, role: 'assistant',
        content: 'A persisted partial answer', status: 'streaming', created_at: timestamp,
      },
    }));
    const user = userEvent.setup();
    renderPage();

    await user.click(await screen.findByRole('button', { name: /^主会话/ }));
    expect(await screen.findByText('A persisted partial answer')).toBeInTheDocument();
    expect(screen.getByRole('status', { name: 'Morde 正在思考' })).toBeInTheDocument();
    expect(document.querySelectorAll('.chat-thinking-row')).toHaveLength(1);
  });

  it('does not surface a legacy raw task result as an assistant reply when no assistant message was saved', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(asLegacyTask({ ...task, result: '已完成整理。' }));
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(activity).not.toHaveTextContent('已完成整理。');
    expect(document.querySelector('.chat-message-assistant')).toBeNull();
    expect(screen.queryByText('已接收')).not.toBeInTheDocument();
  });

  it('does not describe an undelivered message in a stopped task as still waiting', async () => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, delivery_status: 'pending' }] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'cancelled', result: null });
    renderPage();

    expect(screen.queryByText(/消息未处理，处理已结束/)).not.toBeInTheDocument();
    expect(screen.queryByText('已保存，等待接收')).not.toBeInTheDocument();
  });

  it.each([
    ['pending', '已收到，正在等待处理'],
    ['processing', 'Agent 正在理解你的请求'],
  ] as const)('shows an immediate user-visible status while routing is %s', async (routingStatus, expectedStatus) => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, task_id: undefined, routing_status: routingStatus,
      delivery_status: 'pending' }] });
    renderPage();
    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article).queryByRole('button')).not.toBeInTheDocument();
    const messageBody = article.closest('.chat-message-body');
    expect(messageBody).not.toBeNull();
    expect(await within(messageBody as HTMLElement).findByRole('status')).toHaveTextContent(expectedStatus);
  });

  it.each(['waiting_user', 'failed'] as const)('does not replace actionable %s routing states with a generic receipt', async (routingStatus) => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, task_id: undefined, routing_status: routingStatus,
      routing_failure_reason: routingStatus === 'failed' ? 'routing_context_unavailable' : undefined, delivery_status: 'pending' }] });
    renderPage();
    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(article.closest('.chat-message-body')).not.toHaveTextContent('Agent 正在理解你的请求');
    expect(article.closest('.chat-message-body')).not.toHaveTextContent('已收到，正在等待处理');
  });

  it.each([
    ['partial', '部分完成', '回复未完整生成', '已保存的部分内容仍保留在对话中。'],
    ['cancelled', '已取消', '回复已取消', '这条回复已停止。'],
  ] as const)('shows the saved long-reply %s outcome outside the user message', async (routingStatus, stateLabel, title, detail) => {
    const longReply = { ...message, task_id: undefined, actor_id: authUser.id, response_mode: 'long_form', routing_status: routingStatus } as unknown as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [longReply] });
    renderPage();

    const status = await screen.findByRole('group', { name: `回复状态：${stateLabel}` });
    expect(within(status).getByText(title)).toBeInTheDocument();
    expect(within(status).getByText(detail)).toBeInTheDocument();
    expect(within(status).queryByRole('button', { name: '取消回复' })).not.toBeInTheDocument();
  });

  it.each(['pending', 'processing'] as const)('cancels a long reply in %s state and reconciles the saved server status', async (initialStatus) => {
    let routingStatus: 'pending' | 'processing' | 'cancelled' = initialStatus;
    const activeLongReply = { ...message, task_id: undefined, actor_id: authUser.id,
      response_mode: 'long_form', routing_status: initialStatus } as unknown as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [activeLongReply] });
    vi.mocked(portalApi.conversationMessages).mockImplementation(async () => ({
      items: [{ ...activeLongReply, routing_status: routingStatus } as unknown as ConversationMessage], next_cursor: null,
    }));
    const cancel = vi.spyOn(portalApi, 'cancelConversationMessage').mockImplementation(async () => {
      routingStatus = 'cancelled';
      return { message: { ...activeLongReply, routing_status: 'cancelled' } as unknown as ConversationMessage, replayed: false };
    });
    const user = userEvent.setup();
    renderPage();

    const activeStatus = await screen.findByRole('group', {
      name: `回复状态：${initialStatus === 'pending' ? '等待处理' : '正在生成'}`,
    });
    await user.click(within(activeStatus).getByRole('button', { name: '取消回复' }));
    expect(cancel).toHaveBeenCalledWith(conversation.id, activeLongReply.id, clientContract.capabilities.cloud_execution.service_instance_id, authUser.id);
    expect(await screen.findByRole('group', { name: '回复状态：已取消' })).toBeInTheDocument();
  });

  it('does not render an acknowledgement badge beneath a user message bubble', async () => {
    const ordinary = { ...message, task_id: undefined, content: 'literal_under_score 保持原样', routing_status: 'routed' as const };
    const acknowledged = { ...message, id: 'm2345678', sequence: 2, task_id: undefined, content: '长任务已接下',
      routing_status: 'failed' as const, delivery_status: 'unknown' as const, agent_acknowledged: true };
    mockCommon({ conversations: [conversation], messages: [ordinary, acknowledged] });
    renderPage();

    const article = (await screen.findByText('长任务已接下')).closest('article');
    expect(article).not.toBeNull();
    expect(article).not.toHaveClass('chat-message-user-received');
    expect(article?.querySelector('.chat-message-received')).toBeNull();
    expect(screen.queryByRole('img', { name: '主 Agent 已接下，正在处理' })).not.toBeInTheDocument();
  });

  it('keeps the animated thinking bubble during active work after an assistant reply starts', async () => {
    const progress = { ...reply, id: 'm3456789', sequence: 2, content: '正在整理第一步', output_status: 'streaming' as const };
    mockCommon({ conversations: [conversation], messages: [{ ...message, routing_status: 'routed' }, progress] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'running', result: null, finished_at: null,
      current_revision: 1, desired_revision: 1, current_revision_started: true, assistant_message: {
        id: progress.id, conversation_id: conversation.id, sequence: progress.sequence, task_id: task.id,
        role: 'assistant', content: progress.content, status: 'streaming', task_revision: 1, created_at: timestamp,
      } });
    renderPage();

    const thinking = await screen.findByRole('status', { name: 'Morde 正在思考' });
    expect(thinking.querySelectorAll('.thinking-dots span')).toHaveLength(3);
    expect(thinking.querySelector('.thinking-mascot')).not.toBeInTheDocument();
    expect(thinking).not.toHaveTextContent('思考中…');
    const conversationView = thinking.closest('.conversation-view');
    expect(conversationView).not.toBeNull();
    expect(conversationView?.querySelectorAll('.chat-thinking-row')).toHaveLength(1);
    expect(conversationView?.querySelectorAll('.thinking-dots')).toHaveLength(1);
    expect(conversationView?.lastElementChild).toBe(thinking);
  });

  it('shows thinking while the server is actively routing a durably received message', async () => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, task_id: undefined, routing_status: 'processing' }] });
    renderPage();

    expect(await screen.findByRole('status', { name: 'Morde 正在思考' })).toBeInTheDocument();
  });

  it('replaces route thinking with the saved failure after a status refresh, without replaying an unknown call', async () => {
    const failed = failedConversationMessage({ content: '搜索今天的新闻' });
    const processing = { ...failed, routing_status: 'processing' as const, routing_failure_reason: undefined };
    const standard = clientContract.capabilities.cloud_execution;
    mockCommon({ conversations: [conversation], messages: [processing], capabilities: {
      ...standard, supported_features: [...standard.supported_features, 'conversation_auto_routing_v1', 'conversation_change_stream_v1'],
    } });
    const messageList = vi.mocked(portalApi.conversationMessages);
    messageList.mockReset().mockResolvedValueOnce({ items: [processing], next_cursor: null })
      .mockResolvedValue({ items: [failed], next_cursor: null });
    vi.mocked(portalApi.conversationMessageRetryEligibility).mockResolvedValue({
      retry_eligible: false, retry_reason: 'reconciliation_required',
    } as unknown as Awaited<ReturnType<typeof portalApi.conversationMessageRetryEligibility>>);
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    renderPage();

    expect(await screen.findByRole('status', { name: 'Morde 正在思考' })).toBeInTheDocument();
    const originalArticle = await screen.findByRole('article', { name: '你的消息' });
    expect(originalArticle).toHaveAttribute('id', `conversation-message-${encodeURIComponent(failed.id)}`);
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    await act(async () => { taskEventStreams[0]!.send('conversation.changed', {}); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await waitFor(() => expect(messageList).toHaveBeenCalledTimes(2), { timeout: 5_000 });

    const failureRow = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(within(failureRow).getByText('刚才没能处理你的消息')).toBeInTheDocument();
    expect(within(failureRow).getByText('暂时无法确定具体原因，原消息已保留。')).toBeInTheDocument();
    expect(failureRow).not.toHaveTextContent('model_unavailable');
    expect(within(failureRow).getByText('上次共享模型调用仍待对账；完成对账前不会重复处理。')).toBeInTheDocument();
    expect(within(failureRow).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
    expect(screen.queryByRole('status', { name: 'Morde 正在思考' })).not.toBeInTheDocument();
    expect(screen.getByRole('article', { name: '你的消息' })).toHaveAttribute('id', originalArticle.id);
    expect(retry).not.toHaveBeenCalled();
  });

  it.each([
    ['等待审核', { status: 'waiting_user' as const, waiting_reason: 'approval', pending_request: {
      id: 'k1234567', version: 1, kind: 'approval' as const, status: 'pending' as const, title: '确认操作', object: '工作区',
      content: '写入文件', impact: '会修改工作区文件', disclosures: unknownApprovalDisclosures, expires_at: null,
    } }],
    ['已完成', { status: 'completed' as const }],
    ['失败', { status: 'failed' as const }],
  ])('hides thinking dots when the Task is %s', async (_state, taskChange) => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, routing_status: 'routed' }] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, result: null, finished_at: null,
      current_revision: 1, desired_revision: 1, current_revision_started: true, ...taskChange });
    renderPage();

    await screen.findByText(message.content);
    expect(screen.queryByRole('status', { name: 'Morde 正在思考' })).not.toBeInTheDocument();
  });

  it('does not show an active thinking bubble when the Task state is unknown', async () => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, routing_status: 'routed' }] });
    vi.spyOn(portalApi, 'task').mockRejectedValue(new Error('Task state unavailable'));
    renderPage();

    expect(await screen.findByText(message.content)).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: 'Morde 正在思考' })).not.toBeInTheDocument();
  });

  it('hides the generic waiting-for-input label while keeping the task card available', async () => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, routing_status: 'waiting_user', delivery_status: 'pending' }] });
    renderPage();

    await screen.findByText(message.content);
    expect(screen.queryByText(/等待你补充任务信息/)).not.toBeInTheDocument();
  });

  it('hides duplicate association text without asking for confirmation', async () => {
    const duplicate = { ...message, id: 'm2345678', sequence: 2, task_id: undefined,
      duplicate_of_message_id: 'm7654321', related_task_id: 'q7654321',
      routing_status: 'waiting_user' as const, delivery_status: 'pending' as const };
    const relatedTask = { ...task, id: duplicate.related_task_id, status: 'running' as const, result: null, finished_at: null };
    mockCommon({ conversations: [conversation], messages: [duplicate] });
    vi.mocked(portalApi.task).mockResolvedValue(relatedTask);
    renderPage();

    await screen.findByText(message.content);
    expect(screen.queryByText(/重复请求 · 原消息 m7654321/)).not.toBeInTheDocument();
    expect(screen.queryByText(/等待你补充任务信息/)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
  });

  it('does not offer a route retry for a duplicate request with inherited failure state', async () => {
    const duplicate = { ...message, id: 'm2345678', sequence: 2, task_id: undefined,
      duplicate_of_message_id: 'm7654321', routing_status: 'failed' as const,
      routing_failure_reason: 'model_unavailable' as const, delivery_status: 'pending' as const };
    mockCommon({ conversations: [conversation], messages: [duplicate] });
    renderPage();

    expect(screen.queryByText('模型暂时不可用或用量待核对')).not.toBeInTheDocument();
    expect(screen.queryByText('消息处理失败，原消息已保留。')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
    expect(portalApi.conversationMessageRetryEligibility).not.toHaveBeenCalled();
  });

  it('does not offer a route retry when a failed message already belongs to a task', async () => {
    const taskLinked = { ...message, task_id: task.id, routing_status: 'failed' as const,
      routing_failure_reason: 'model_unavailable' as const, delivery_status: 'pending' as const };
    mockCommon({ conversations: [conversation], messages: [taskLinked], tasks: [task] });
    renderPage();

    await screen.findByText(taskLinked.content);
    expect(screen.queryByText('消息处理失败，原消息已保留。')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
    expect(portalApi.conversationMessageRetryEligibility).not.toHaveBeenCalled();
  });

  it('keeps a failed route bubble free of status and retry controls', async () => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    renderPage();
    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(within(article).getByText(message.content)).toBeInTheDocument();
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article).queryByRole('button')).not.toBeInTheDocument();
    const statusRow = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(within(statusRow).getByText('刚才没能处理你的消息')).toBeInTheDocument();
    expect(await within(statusRow).findByRole('button', { name: '重新处理这条消息' })).toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it.each([
    ['model_unavailable', '暂时无法确定具体原因，原消息已保留。', '', true],
    ['runtime_unavailable', '云端执行服务暂时不可用，原消息已保留。', '', true],
    ['routing_context_unavailable', '暂时无法获取完整的会话上下文，原消息已保留。', '', true],
    ['routing_action_unavailable', '暂时无法完成消息处理，原消息已保留。', '', true],
    ['message_too_long', '消息内容或上下文超过当前处理上限，原消息已保留。',
      '原文已保留；请缩短后重新发送，不能重试这条原文。', false],
  ] as const)('shows a separate Morde status row and truthful next step for %s', async (reason, mappedReason, nextStep, retryAllowed) => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage({ routing_failure_reason: reason })] });
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(within(row).getByText('刚才没能处理你的消息')).toBeInTheDocument();
    expect(within(row).getByText(mappedReason)).toBeInTheDocument();
    if (nextStep) expect(within(row).getByText(nextStep)).toBeInTheDocument();
    if (retryAllowed) expect(await within(row).findByRole('button', { name: '重新处理这条消息' })).toBeInTheDocument();
    else expect(within(row).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
    const article = await screen.findByRole('article', { name: '你的消息' });
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
    expect(within(article).queryByRole('button')).not.toBeInTheDocument();
  });

  it.each([
    ['actor does not match', { actor_id: 'u7654321' }, '只有发送这条消息的账号可以重新处理。'],
    ['actor is missing', { actor_id: undefined }, '只有发送这条消息的账号可以重新处理。'],
  ])('does not enable route retry when %s', async (_case, identity, nextStep) => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage(identity)] });
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(within(row).getByText(nextStep)).toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
    expect(portalApi.conversationMessageRetryEligibility).not.toHaveBeenCalled();
  });

  it('does not offer retry when the service has not confirmed automatic message routing', async () => {
    const baseCapabilities = clientContract.capabilities.cloud_execution;
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()],
      capabilities: { ...baseCapabilities,
        supported_features: baseCapabilities.supported_features.filter((feature) => feature !== 'conversation_auto_routing_v1') } });
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(within(row).getByText('当前服务未开放安全重试；消息已保留，请稍后检查服务功能。')).toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
  });

  it.each(['service instance changed', 'routing capability disappeared'] as const)(
    'rechecks %s before dispatching a failed-message retry', async (change) => {
      const baseCapabilities = clientContract.capabilities.cloud_execution;
      const confirmed = { ...baseCapabilities,
        supported_features: [...baseCapabilities.supported_features, 'conversation_auto_routing_v1'] };
      const changed = change === 'service instance changed'
        ? { ...confirmed, service_instance_id: 'a-different-service-instance' }
        : { ...confirmed, supported_features: confirmed.supported_features.filter((feature) => feature !== 'conversation_auto_routing_v1') };
      mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
      const capabilityCheck = vi.mocked(portalApi.capabilities);
      capabilityCheck.mockReset().mockResolvedValueOnce(confirmed).mockResolvedValueOnce(changed);
      const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
      const user = userEvent.setup();
      renderPage();

      const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
      await user.click(await within(row).findByRole('button', { name: '重新处理这条消息' }));
      await waitFor(() => expect(capabilityCheck).toHaveBeenCalledTimes(2));
      expect(retry).not.toHaveBeenCalled();
      expect(localStorage.getItem(`morde:message-processing-retry:${confirmed.service_instance_id}:${authUser.id}::${conversation.id}:m2345678`)).toBeNull();
    });

  it('fails closed if the service instance changes while retry capability is being checked', async () => {
      const failed = failedConversationMessage();
      const confirmed = { ...clientContract.capabilities.cloud_execution,
        supported_features: [...clientContract.capabilities.cloud_execution.supported_features, 'conversation_auto_routing_v1'] };
      let resolveCapabilityCheck: ((value: typeof confirmed) => void) | undefined;
      const capabilityCheckPromise = new Promise<typeof confirmed>((resolve) => { resolveCapabilityCheck = resolve; });
      mockCommon({ conversations: [conversation], messages: [failed] });
      const capabilityCheck = vi.mocked(portalApi.capabilities);
      capabilityCheck.mockReset().mockResolvedValueOnce(confirmed).mockImplementationOnce(() => capabilityCheckPromise);
      const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
      const user = userEvent.setup();
      const { client } = renderPage();

      const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
      await user.click(await within(row).findByRole('button', { name: '重新处理这条消息' }));
      await waitFor(() => expect(capabilityCheck).toHaveBeenCalledTimes(2));
      act(() => {
        client.setQueryData(['service-capabilities'], { ...confirmed, service_instance_id: 'a-different-service-instance',
          supported_features: confirmed.supported_features.filter((feature) => feature !== 'conversation_auto_routing_v1') });
      });
      await waitFor(() => expect(within(row).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument());
      resolveCapabilityCheck?.(confirmed);

      expect(await screen.findByText('账号或服务身份已变化；未发送重试请求。')).toBeInTheDocument();
      expect(retry).not.toHaveBeenCalled();
      expect(localStorage.getItem(`morde:message-processing-retry:${confirmed.service_instance_id}:u1234567::${conversation.id}:${failed.id}`)).toBeNull();
    });

  it('reuses the key after an uncertain retry but starts a fresh retry after confirmed acceptance', async () => {
    const failed = failedConversationMessage();
    const serviceInstanceID = clientContract.capabilities.cloud_execution.service_instance_id;
    let rejectFirstAttempt: ((reason?: unknown) => void) | undefined;
    const firstAttempt = new Promise<void>((_resolve, reject) => { rejectFirstAttempt = reject; });
    mockCommon({ conversations: [conversation], messages: [failed] });
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing')
      .mockImplementationOnce(() => firstAttempt).mockResolvedValue(undefined);
    const user = userEvent.setup();
    const { client } = renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    const retryButton = await within(row).findByRole('button', { name: '重新处理这条消息' });
    await user.click(retryButton);
    await waitFor(() => expect(retry).toHaveBeenCalledOnce());
    expect(retryButton).toBeDisabled();
    await user.click(retryButton);
    expect(retry).toHaveBeenCalledOnce();

    const key = retry.mock.calls[0]?.[2];
    expect(key).toBeTruthy();
    expect(retry).toHaveBeenNthCalledWith(1, conversation.id, failed.id, key, serviceInstanceID, authUser.id);
    const storageKey = `morde:message-processing-retry:${serviceInstanceID}:${authUser.id}::${conversation.id}:${failed.id}`;
    rejectFirstAttempt?.(new Error('connection dropped after request'));
    await waitFor(() => expect(retryButton).toBeEnabled());
    expect(processingRetryKey(serviceInstanceID, authUser.id, '', conversation.id, failed.id)).toBe(key);

    await user.click(retryButton);
    await waitFor(() => expect(retry).toHaveBeenCalledTimes(2));
    expect(retry).toHaveBeenNthCalledWith(2, conversation.id, failed.id, key, serviceInstanceID, authUser.id);
    await waitFor(() => expect(localStorage.getItem(storageKey)).toBeNull());

    // The accepted attempt may fail again before the UI observes pending.
    // A new click must not replay the previous 202 response forever.
    await user.click(await within(row).findByRole('button', { name: '重新处理这条消息' }));
    await waitFor(() => expect(retry).toHaveBeenCalledTimes(3));
    expect(retry.mock.calls[2]?.[2]).not.toBe(key);

    const queryKey = ['conversation-messages', conversation.id] as const;
    await waitFor(() => expect(client.getQueryData(queryKey)).toBeDefined());
    const current = client.getQueryData<{ pages: Array<{ items: ConversationMessage[] }>; pageParams: unknown[] }>(queryKey);
    expect(current).toBeDefined();
    act(() => client.setQueryData(queryKey, { ...current!, pages: current!.pages.map((page) => ({
      ...page, items: page.items.map((item) => item.id === failed.id ? { ...item, routing_status: 'pending' as const } : item),
    })) }));
    await waitFor(() => expect(localStorage.getItem(storageKey)).toBeNull());
  });

  it('does not offer retry for a failed message linked through related_task_id', async () => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage({ related_task_id: task.id })] });
    renderPage();

    await screen.findByText(message.content);
    expect(screen.queryByRole('group', { name: 'Morde 的消息处理状态' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
    expect(portalApi.conversationMessageRetryEligibility).not.toHaveBeenCalled();
  });

  it.each([
    ['route_not_failed', '服务端确认这条消息当前不再处于失败状态'],
    ['task_already_created', '服务端确认这条消息已关联任务'],
    ['message_too_long', '原文超过当前处理限制'],
    ['reconciliation_required', '上次共享模型调用仍待对账'],
    ['route_processing', '这条消息仍在处理中'],
    ['result_review_not_retryable', '这条结果复核不支持从原消息重试'],
    ['result_review_outcome_unknown', '结果复核调用状态仍未知'],
    ['retry_limit_reached', '这条消息已达到重试次数上限'],
    ['future_reason', '服务端暂时无法确认这条消息是否可以重试'],
  ])('fails closed for server ineligibility reason %s', async (reason, explanation) => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
    vi.mocked(portalApi.conversationMessageRetryEligibility).mockResolvedValue({ retry_eligible: false, retry_reason: reason } as unknown as Awaited<ReturnType<typeof portalApi.conversationMessageRetryEligibility>>);
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(await within(row).findByText(new RegExp(explanation))).toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
  });

  it('refreshes a stale retry check after an attempt fails again', async () => {
    const failed = failedConversationMessage();
    const standard = clientContract.capabilities.cloud_execution;
    mockCommon({ conversations: [conversation], messages: [failed], capabilities: {
      ...standard, supported_features: [...standard.supported_features, 'conversation_auto_routing_v1', 'conversation_change_stream_v1'],
    } });
    const eligibility = vi.mocked(portalApi.conversationMessageRetryEligibility);
    eligibility.mockResolvedValueOnce({ retry_eligible: false, retry_reason: 'route_not_failed' })
      .mockResolvedValue({ retry_eligible: true, retry_reason: 'retry_available' });
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(await within(row).findByText(/服务端确认这条消息当前不再处于失败状态/)).toBeInTheDocument();
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    await act(async () => { taskEventStreams[0]!.send('conversation.changed', {}); await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(await within(row).findByRole('button', { name: '重新处理这条消息' }, { timeout: 6000 })).toBeEnabled();
    expect(eligibility).toHaveBeenCalledTimes(2);
    expect(retry).not.toHaveBeenCalled();
  });

  it('refreshes the message when the retry check sees a newer routed state', async () => {
    const failed = failedConversationMessage();
    const standard = clientContract.capabilities.cloud_execution;
    mockCommon({ conversations: [conversation], messages: [failed], capabilities: {
      ...standard, supported_features: [...standard.supported_features, 'conversation_auto_routing_v1', 'conversation_change_stream_v1'],
    } });
    vi.mocked(portalApi.conversationMessages)
      .mockResolvedValueOnce({ items: [failed], next_cursor: null })
      // The retry-eligibility response can arrive before the change stream is
      // established. Keep one stale snapshot so the test can verify the stream
      // refresh, then return the newer routed state.
      .mockResolvedValueOnce({ items: [failed], next_cursor: null })
      .mockResolvedValue({ items: [{ ...failed, routing_status: 'routed', routing_failure_reason: undefined }], next_cursor: null });
    vi.mocked(portalApi.conversationMessageRetryEligibility)
      .mockResolvedValue({ retry_eligible: false, retry_reason: 'route_not_failed' });
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    renderPage();

    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    await act(async () => { taskEventStreams[0]!.send('conversation.changed', {}); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await waitFor(() => expect(screen.queryByRole('group', { name: 'Morde 的消息处理状态' })).not.toBeInTheDocument(), { timeout: 6000 });
    expect(portalApi.conversationMessages).toHaveBeenCalledTimes(3);
    expect(retry).not.toHaveBeenCalled();
  });

  it('keeps retry unavailable while eligibility is loading or its request fails', async () => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
    type RetryEligibility = Awaited<ReturnType<typeof portalApi.conversationMessageRetryEligibility>>;
    let resolveEligibility: ((value: RetryEligibility) => void) | undefined;
    vi.mocked(portalApi.conversationMessageRetryEligibility).mockImplementationOnce(() => new Promise((resolve) => { resolveEligibility = resolve; }));
    const { unmount } = renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(within(row).getByText('正在核对服务端重试条件；核对完成前不会发送重试。')).toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
    unmount();
    resolveEligibility?.({ retry_eligible: true, retry_reason: 'retry_available' });

    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
    vi.mocked(portalApi.conversationMessageRetryEligibility).mockRejectedValue(new Error('eligibility unavailable'));
    renderPage();
    const failedRow = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(await within(failedRow).findByText('暂时无法确认重试资格；原消息已保留，请稍后重新核对。')).toBeInTheDocument();
    expect(within(failedRow).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
  });

  it('lets the user recheck a temporary eligibility failure without sending a retry', async () => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
    const eligibility = vi.mocked(portalApi.conversationMessageRetryEligibility);
    eligibility.mockRejectedValueOnce(new Error('network unavailable'))
      .mockResolvedValue({ retry_eligible: true, retry_reason: 'retry_available' });
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    const user = userEvent.setup();
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    await user.click(await within(row).findByRole('button', { name: '重新检查' }));
    expect(await within(row).findByRole('button', { name: '重新处理这条消息' })).toBeEnabled();
    expect(eligibility).toHaveBeenCalledTimes(2);
    expect(retry).not.toHaveBeenCalled();
  });

  it('requires explicit confirmation for an unknown personal model-call outcome before a fresh eligibility check and retry', async () => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
    const eligibility = vi.mocked(portalApi.conversationMessageRetryEligibility);
    eligibility.mockResolvedValue({ retry_eligible: true, retry_reason: 'retry_available',
      retry_warning: 'previous_personal_model_call_outcome_unknown' });
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing').mockResolvedValue(undefined);
    const user = userEvent.setup();
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(await within(row).findByText(/上一次个人模型调用结果仍未知/)).toBeInTheDocument();
    await user.click(await within(row).findByRole('button', { name: '重新处理这条消息' }));
    expect(retry).not.toHaveBeenCalled();
    expect(await screen.findByRole('dialog', { name: '上一次模型调用结果未知' })).toHaveTextContent('可能产生重复调用');
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: '确认后重试' }));

    await waitFor(() => expect(retry).toHaveBeenCalledOnce());
    expect(eligibility.mock.calls.length).toBeGreaterThanOrEqual(2);
    expect(retry).toHaveBeenCalledWith(conversation.id, 'm2345678', expect.any(String),
      clientContract.capabilities.cloud_execution.service_instance_id, authUser.id);
  });

  it('rejects an unknown reason even when the server marks it eligible', async () => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
    vi.mocked(portalApi.conversationMessageRetryEligibility).mockResolvedValue({ retry_eligible: true, retry_reason: 'future_reason' } as unknown as Awaited<ReturnType<typeof portalApi.conversationMessageRetryEligibility>>);
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(await within(row).findByText('服务端暂时无法确认这条消息是否可以重试；原消息仍已保留。')).toBeInTheDocument();
    expect(within(row).queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
  });

  it('blocks a retry if the fresh eligibility check introduces an unknown warning', async () => {
    mockCommon({ conversations: [conversation], messages: [failedConversationMessage()] });
    const eligibility = vi.mocked(portalApi.conversationMessageRetryEligibility);
    eligibility.mockResolvedValueOnce({ retry_eligible: true, retry_reason: 'retry_available' });
    eligibility.mockResolvedValueOnce({ retry_eligible: true, retry_reason: 'retry_available', retry_warning: 'future_warning' } as unknown as Awaited<ReturnType<typeof portalApi.conversationMessageRetryEligibility>>);
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    const user = userEvent.setup();
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    await user.click(await within(row).findByRole('button', { name: '重新处理这条消息' }));
    expect(await screen.findByText('服务端返回尚未支持的重试警告；为避免重复操作，暂不重试。')).toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
    expect(screen.queryByRole('dialog', { name: '上一次模型调用结果未知' })).not.toBeInTheDocument();
  });

  it('shows failed result review status without a task-level retry action', async () => {
    const failedReviewTask: Task = { ...task, status: 'completed', result_review: {
      state: 'failed', source_task_id: task.id, source_task_revision: 1, source_event_sequence: 1,
      reply_message_id: null, trigger_message_id: message.id,
    } };
    mockCommon({ conversations: [conversation], messages: [{ ...message, routing_status: 'routed' }] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedReviewTask);
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    renderPage();
    const detail = await findTaskActivity(task.id);
    expect(detail.querySelector('.task-activity-status')).toHaveTextContent('未能回复');
    expect(within(detail).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
    expect(within(detail).queryByRole('button', { name: '重试结果整理' })).not.toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it('keeps an oversized message, explains the limit, and does not retry identical content', async () => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, task_id: undefined,
      routing_status: 'failed', routing_failure_reason: 'message_too_long', delivery_status: 'pending' }] });
    renderPage();
    await screen.findByText(message.content);
    const article = document.querySelector<HTMLElement>('.chat-message-row-user .chat-message')!;
    expect(within(article).getByText(message.content)).toBeInTheDocument();
    expect(within(article).queryByRole('status')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重新处理这条消息' })).not.toBeInTheDocument();
  });

  it.each([
    ['partial_reply_interrupted', '回复已中断', '已显示的内容可能不完整'],
    ['privacy_context_reset_required', '需要新建会话', '当前会话无法继续处理新消息'],
  ])('explains %s without retrying the old message or forking its history', async (reason, title, detail) => {
    const failed = failedConversationMessage({ routing_failure_reason: reason });
    const visiblePart = { ...reply, id: 'm3333333', sequence: 3, task_id: undefined,
      content: '已展示的部分内容', output_status: 'interrupted' } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [failed, visiblePart], tasks: [] });
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    renderPage();

    const row = await screen.findByRole('group', { name: 'Morde 的消息处理状态' });
    expect(row).toHaveTextContent(title);
    expect(row).toHaveTextContent(detail);
    expect(row).toHaveTextContent('新建');
    expect(within(row).queryByRole('button', { name: /重试|重新处理|重新检查/u })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '从此处创建分支' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '继续生成' })).not.toBeInTheDocument();
    expect(await screen.findByText('已展示的部分内容')).toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it('shows a blocked Task delivery without exposing its result or approval actions', async () => {
    const privateReply = { ...reply, content: '不应显示的任务结果' };
    const blockedSummary: TaskSummary = { ...task, conversation_delivery_blocked_reason: 'privacy_context_blocked' };
    mockCommon({ conversations: [conversation], messages: [message, privateReply], tasks: [blockedSummary] });
    // A stale detail cache must not override the newer blocked list projection.
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, result: '不应显示的任务结果' });
    renderPage();

    expect((await screen.findAllByText(/会话因隐私设置变化而中断/)).length).toBeGreaterThan(0);
    expect(screen.queryByText('不应显示的任务结果')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '复制 Morde 回复' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '从此处创建分支' })).not.toBeInTheDocument();

    const detail = await findTaskActivity(task.id);
    expect(within(detail).getByRole('status')).toHaveTextContent('任务结果未投递到聊天');
    expect(within(detail).getByRole('status')).toHaveTextContent('新建空白会话');
    expect(within(detail).queryByText('不应显示的任务结果')).not.toBeInTheDocument();
    expect(within(detail).queryByRole('button', { name: /允许|拒绝/u })).not.toBeInTheDocument();
  });

  it('refreshes an unlinked conversation result when a Task status event arrives', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3 };
    const unlinkedReply = { ...reply, task_id: undefined, related_task_id: undefined, content: '旧的敏感汇总' };
    mockCommon({ conversations: [conversation], messages: [message, unlinkedReply] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [running], next_cursor: null, pending_count: 0 });
    vi.mocked(portalApi.task).mockResolvedValue(running);
    renderPage();
    expect(await screen.findByText('旧的敏感汇总')).toBeInTheDocument();
    await waitFor(() => expect(taskEventStreams.some((stream) => taskEventStreamIDs(stream).includes(task.id))).toBe(true));

    const blocked = { ...running, event_sequence: 4, conversation_delivery_blocked_reason: 'privacy_context_blocked' as const };
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [blocked], next_cursor: null, pending_count: 0 });
    vi.mocked(portalApi.conversationMessages).mockResolvedValue({
      items: [message, { ...unlinkedReply, content: '部分任务内容暂不可查看。请新建空白会话。' }], next_cursor: null,
    });
    const stream = taskEventStreams.find((item) => taskEventStreamIDs(item).includes(task.id));
    await act(async () => { stream?.send('task.status', { task_id: task.id, sequence: 4, payload: {} }); });

    await waitFor(() => expect(screen.queryByText('旧的敏感汇总')).not.toBeInTheDocument(), { timeout: 3_000 });
    expect(await screen.findByText('部分任务内容暂不可查看。请新建空白会话。')).toBeInTheDocument();
  });

  it('keeps old replies hidden while a blocked Task waits for a safe conversation read', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3 };
    const oldReply = { ...reply, task_id: undefined, related_task_id: undefined, content: '延迟返回的敏感汇总' };
    mockCommon({ conversations: [conversation], messages: [message, oldReply] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [running], next_cursor: null, pending_count: 0 });
    vi.mocked(portalApi.task).mockResolvedValue(running);
    renderPage();
    expect(await screen.findByText('延迟返回的敏感汇总')).toBeInTheDocument();
    await waitFor(() => expect(taskEventStreams.some((stream) => taskEventStreamIDs(stream).includes(task.id))).toBe(true));

    let releaseOld!: (page: Awaited<ReturnType<typeof portalApi.conversationMessages>>) => void;
    const oldRead = new Promise<Awaited<ReturnType<typeof portalApi.conversationMessages>>>((resolve) => { releaseOld = resolve; });
    const safeReply = { ...oldReply, content: '安全快照已更新' };
    vi.mocked(portalApi.conversationMessages).mockImplementationOnce(() => oldRead)
      .mockResolvedValue({ items: [message, safeReply], next_cursor: null });
    const blocked = { ...running, event_sequence: 4, conversation_delivery_blocked_reason: 'privacy_context_blocked' as const };
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [blocked], next_cursor: null, pending_count: 0 });
    await act(async () => { taskEventStreams.find((item) => taskEventStreamIDs(item).includes(task.id))?.send(
      'task.status', { task_id: task.id, sequence: 4, payload: {} }); });
    await waitFor(() => expect(screen.queryByText('延迟返回的敏感汇总')).not.toBeInTheDocument());
    expect(screen.getAllByText(message.content).length).toBeGreaterThan(0);
    await act(async () => { releaseOld({ items: [message, oldReply], next_cursor: null }); });
    expect(screen.queryByText('延迟返回的敏感汇总')).not.toBeInTheDocument();
    expect(await screen.findByText('安全快照已更新')).toBeInTheDocument();
  });

  it('keeps old replies hidden when the blocked conversation refresh fails', async () => {
    const blocked = { ...task, status: 'running' as const, finished_at: null, event_sequence: 4,
      conversation_delivery_blocked_reason: 'privacy_context_blocked' as const };
    const oldReply = { ...reply, task_id: undefined, related_task_id: undefined, content: '不可重新显示的敏感汇总' };
    mockCommon({ conversations: [conversation], messages: [message, oldReply], tasks: [blocked] });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [blocked], next_cursor: null, pending_count: 0 });
    vi.mocked(portalApi.conversationMessages).mockResolvedValueOnce({ items: [message, oldReply], next_cursor: null })
      .mockRejectedValue(new Error('synthetic offline'));
    renderPage();
    expect((await screen.findAllByText(/会话因隐私设置变化而中断/)).length).toBeGreaterThan(0);
    expect(screen.queryByText('不可重新显示的敏感汇总')).not.toBeInTheDocument();
    expect(screen.getAllByText(message.content).length).toBeGreaterThan(0);
  });

  it('keeps a known privacy block when an older Task snapshot arrives later', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3 };
    const blocked = { ...running, event_sequence: 4, conversation_delivery_blocked_reason: 'privacy_context_blocked' as const };
    const privateReply = { ...reply, content: '旧任务内容不可恢复显示' };
    mockCommon({ conversations: [conversation], messages: [message, privateReply], tasks: [blocked] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [blocked], next_cursor: null, pending_count: 0 });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    renderPage();
    expect((await screen.findAllByText(/会话因隐私设置变化而中断/)).length).toBeGreaterThan(0);
    await waitFor(() => expect(taskEventStreams.some((stream) => taskEventStreamIDs(stream).includes(task.id))).toBe(true));
    vi.mocked(portalApi.task).mockResolvedValue({ ...running, event_sequence: 5 });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [running], next_cursor: null, pending_count: 0 });
    await act(async () => { taskEventStreams.find((stream) => taskEventStreamIDs(stream).includes(task.id))?.send(
      'task.status', { task_id: task.id, sequence: 5, payload: {} }); });
    await waitFor(() => expect(portalApi.task).toHaveBeenCalledTimes(2));
    expect(screen.queryByText('旧任务内容不可恢复显示')).not.toBeInTheDocument();
    expect((await screen.findAllByText(/会话因隐私设置变化而中断/)).length).toBeGreaterThan(0);
  });

  it('refreshes a completed Task and its conversation while the page stays open', async () => {
    const completed = { ...task, event_sequence: 3 };
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.mocked(portalApi.task).mockResolvedValue(completed);
    renderPage();
    expect(await screen.findByText(reply.content)).toBeInTheDocument();
    vi.mocked(portalApi.task).mockResolvedValue({ ...completed, event_sequence: 4,
      conversation_delivery_blocked_reason: 'privacy_context_blocked' });
    vi.mocked(portalApi.conversationMessages).mockResolvedValue({ items: [message,
      { ...reply, content: '已更新的安全回复' }], next_cursor: null });
    await waitFor(() => expect(screen.queryByText(reply.content)).not.toBeInTheDocument(), { timeout: 8_000 });
    expect((await screen.findAllByText(/会话因隐私设置变化而中断/)).length).toBeGreaterThan(0);
  }, 10_000);

  it('deduplicates a snapshot against the same committed conversation message', () => {
    const merged = mergeTaskAssistantMessage([reply], asLegacyTask({
      ...task, status: 'running', result: null, finished_at: null,
      assistant_message: {
        ...reply, status: 'streaming',
      },
    }));
    expect(merged).toHaveLength(1);
    expect(merged[0]?.content).toBe(reply.content);
    expect(merged[0]?.snapshotStatus).toBe('completed');
  });

  it('places an unsequenced streaming snapshot after accepted conversation messages', () => {
    const snapshot = { ...reply, id: 'msnapshot1', sequence: undefined, status: 'streaming' as const };
    const merged = mergeTaskAssistantMessage([message], asLegacyTask({ ...task, assistant_message: snapshot }));

    expect(merged).toHaveLength(2);
    expect(merged[1]).toMatchObject({ id: snapshot.id, sequence: 2, snapshotStatus: 'completed' });
  });

  it('deduplicates combined replies only for the matching task, revision and result event', () => {
    const combined = { ...reply, id: 'mcombined', sources: [
      { user_message_id: message.id, task_id: task.id, task_revision: 2, event_sequence: 5, content: reply.content },
    ] };
    const snapshot = { ...reply, id: 'msnapshot', status: 'completed' as const, task_revision: 2, result_event_sequence: 5 };
    expect(mergeTaskAssistantMessage([combined], asLegacyTask({ ...task, assistant_message: snapshot }))).toHaveLength(1);
    expect(mergeTaskAssistantMessage([combined], asLegacyTask({ ...task, assistant_message: { ...snapshot, task_revision: 3 } }))).toHaveLength(2);
    expect(mergeTaskAssistantMessage([combined], asLegacyTask({ ...task, assistant_message: { ...snapshot, result_event_sequence: 6 } }))).toHaveLength(2);
    expect(mergeTaskAssistantMessage([combined], asLegacyTask({ ...task, assistant_message: { ...snapshot, result_event_sequence: undefined } }))).toHaveLength(2);
  });

  it('renders combined assistant replies as natural language without exposing source metadata in chat', async () => {
    const secondUserMessage: ConversationMessage = {
      ...message, id: 'm2234567', sequence: 2, content: '再核对一下总价', task_id: 'q7654321',
    };
    const combined: ConversationMessage = {
      ...reply, id: 'm8877665', sequence: 3, task_id: undefined,
      content: '第一项的结果是 12。\n\n第二项的结果是 34。',
      sources: [
        { user_message_id: message.id, task_id: task.id, task_revision: 2, event_sequence: 5, content: '第一项的结果是 12。' },
        { user_message_id: secondUserMessage.id, task_id: 'q7654321', task_revision: 1, event_sequence: 8, content: '第二项的结果是 34。' },
      ],
    };
    mockCommon({ conversations: [conversation], messages: [message, secondUserMessage, combined] });
    renderPage();

    const assistantMessage = await screen.findByText('第一项的结果是 12。');
    expect(assistantMessage).toBeInTheDocument();
    expect(screen.getByText('第二项的结果是 34。')).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: /查看关联的用户消息/ })).not.toBeInTheDocument();
    expect(document.querySelector('.chat-message-source-meta')).not.toBeInTheDocument();
    expect(document.querySelector('.chat-message-source-task')).not.toBeInTheDocument();
  });

  it('merges persisted streaming messages without losing sequence or reverting interrupted content', () => {
    const saved = { ...reply, id: 'mstream01', content: '前缀', sequence: 4,
      output_status: 'streaming' as const, output_task_revision: 2 };
    const snapshot = { ...reply, id: saved.id, content: '前缀和后续', status: 'streaming' as const, task_revision: 2 };
    const merged = mergeTaskAssistantMessage([saved], asLegacyTask({ ...task, assistant_message: snapshot }));
    expect(merged).toHaveLength(1);
    expect(merged[0]).toMatchObject({ sequence: 4, content: '前缀和后续', snapshotStatus: 'completed' });

    const interrupted = { ...saved, output_status: 'interrupted' as const };
    expect(mergeTaskAssistantMessage([interrupted], asLegacyTask({ ...task, assistant_message: snapshot }))[0])
      .toMatchObject({ sequence: 4, content: '前缀', snapshotStatus: 'interrupted' });
    expect(mergeTaskAssistantMessage([interrupted], undefined)[0]?.snapshotStatus).toBe('interrupted');
    expect(mergeTaskAssistantMessage([saved], asLegacyTask({ ...task, assistant_message: { ...snapshot, task_revision: 3 } }))[0]?.content).toBe('前缀');
  });

  it('does not render a final Task result while its conversation reply is pending or already published', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, result_message_pending: true });
    renderPage();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '当前进展' })).not.toBeInTheDocument();
    expect(within(activity).queryByText('更多信息')).not.toBeInTheDocument();
    expect(activity).not.toHaveTextContent(reply.content);
    expect(Array.from(document.querySelectorAll('.chat-message-assistant')).map((element) => element.textContent))
      .not.toEqual(expect.arrayContaining([expect.stringContaining(reply.content)]));
    const snapshot = { ...reply, status: 'completed' as const, task_revision: 0, result_event_sequence: 5 };
    expect(mergeTaskAssistantMessage([], { ...task, current_revision: 0, assistant_message: snapshot, result_message_pending: true })).toHaveLength(0);
    expect(mergeTaskAssistantMessage([], { ...task, current_revision: 0, assistant_message: snapshot, result_message_published: true })).toHaveLength(0);
    expect(mergeTaskAssistantMessage([], asLegacyTask({ ...task, current_revision: 0,
      assistant_message: { ...snapshot, status: 'streaming' }, result_message_pending: true }))).toHaveLength(1);
    const oldInterrupted = { ...snapshot, id: 'moldreply', status: 'interrupted' as const, task_revision: 0, result_event_sequence: undefined };
    const newReply = { ...reply, id: 'mnewreply', sources: [{ user_message_id: message.id, task_id: task.id,
      task_revision: 1, event_sequence: 7, content: reply.content }] };
    expect(mergeTaskAssistantMessage([], asLegacyTask({ ...task, current_revision: 1, assistant_message: oldInterrupted, result_message_pending: true }))).toHaveLength(1);
    expect(mergeTaskAssistantMessage([newReply], asLegacyTask({ ...task, current_revision: 1, assistant_message: oldInterrupted, result_message_published: true }))).toHaveLength(2);
  });

  it('keeps task dependencies and unpublished results out of work-item views', async () => {
    const secondMessage = { ...message, id: 'm2345678', sequence: 3, task_id: 'q7654321', content: '并发任务 B' };
    const thirdMessage = { ...message, id: 'm3456789', sequence: 5, task_id: 'q8901234', content: '依赖任务 C' };
    const firstTask = {
      ...task, status: 'completed' as const, current_revision: 2, desired_revision: 2, result: 'Task A 原始结果',
      child_jobs: [
        { job_id: 'child-a-done', task_step_id: 's1234567', title: '整理来源 A', task_revision: 2, status: 'succeeded' },
        { job_id: 'child-a-failed', task_step_id: 's2345678', title: '校验来源 B', task_revision: 2, status: 'failed' },
      ],
      dependencies: [],
      result_review: { state: 'failed', source_task_id: task.id, source_task_revision: 2, source_event_sequence: 7,
        reply_message_id: null, trigger_message_id: 'mreview01' },
    } as unknown as Task;
    const secondTask = {
      ...task, id: secondMessage.task_id, status: 'completed' as const, current_revision: 2, desired_revision: 3,
      result: 'Task B 原始结果', child_jobs: [
        { job_id: 'child-b-done', task_step_id: 's3456789', title: '搜索资料', task_revision: 2, status: 'succeeded' },
      ],
      dependencies: [],
      result_review: { state: 'processing', source_task_id: secondMessage.task_id, source_task_revision: 2, source_event_sequence: 9, reply_message_id: null },
    } as unknown as Task;
    const thirdTask = {
      ...task, id: thirdMessage.task_id, status: 'queued' as const, current_revision: 0, desired_revision: 1, result: null,
      dependencies: [{ task_id: secondTask.id, required_revision: 3, task_status: 'completed', satisfied: false }],
      child_jobs: [], result_review: null,
    } as unknown as Task;
    const taskSnapshots = new Map([[firstTask.id, firstTask], [secondTask.id, secondTask], [thirdTask.id, thirdTask]]);
    mockCommon({ conversations: [conversation], messages: [message, secondMessage, thirdMessage] });
    const retryResultReview = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    const user = userEvent.setup();
    vi.mocked(portalApi.task).mockImplementation(async (id) => taskSnapshots.get(id) ?? task);
    renderPage();

    const firstPanel = await findTaskActivity(firstTask.id);
    expect(firstPanel.querySelector('.task-activity-status')).toHaveTextContent('未能回复');
    expect(within(firstPanel).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
    expect(within(firstPanel).queryByRole('button', { name: '重试结果整理' })).not.toBeInTheDocument();
    expect(retryResultReview).not.toHaveBeenCalled();
    const secondPanel = await findTaskActivity(secondTask.id);
    expect(within(secondPanel).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
    expect(within(secondPanel).queryByRole('button', { name: '重试结果整理' })).not.toBeInTheDocument();
    const thirdPanel = await findTaskActivity(thirdTask.id);
    expect(within(thirdPanel).getByRole('region', { name: '任务工作项' })).toBeInTheDocument();
    expect(thirdPanel).not.toHaveTextContent(secondTask.id);
    expect(firstPanel).not.toHaveTextContent('更多信息');
    expect(firstPanel).not.toHaveTextContent('Task A 原始结果');
    expect(Array.from(document.querySelectorAll('.chat-message-assistant')).map((element) => element.textContent))
      .not.toEqual(expect.arrayContaining([expect.stringContaining('Task A 原始结果'), expect.stringContaining('Task B 原始结果')]));

    const composer = await findReadyComposer();
    expect(composer).toBeEnabled();
    await user.type(composer, '继续处理另一项');
    expect(composer).toHaveValue('继续处理另一项');
  });

  it('restores one source-matched published reply after reload without promoting the raw Task result', async () => {
    const finalReply: ConversationMessage = {
      ...reply, id: 'mfinal001', sequence: 3, task_id: undefined, content: '主助手整理后的最终回复',
      sources: [{ user_message_id: message.id, task_id: task.id, task_revision: 2, event_sequence: 9, content: '主助手整理后的最终回复' }],
    };
    const publishedTask: Task = {
      ...task, status: 'completed', result: 'Task A 原始结果', current_revision: 2, desired_revision: 2,
      result_message_pending: false, result_message_published: true,
      result_review: { state: 'published', source_task_id: task.id, source_task_revision: 2,
        source_event_sequence: 9, reply_message_id: finalReply.id },
      assistant_message: { ...reply, id: 'msnapshot001', task_id: task.id, task_revision: 2,
        result_event_sequence: 9, status: 'completed' },
    };
    mockCommon({ conversations: [conversation], messages: [message, finalReply] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(publishedTask);

    const firstLoad = renderPage();
    await screen.findByText('主助手整理后的最终回复');
    firstLoad.unmount();

    renderPage();
    await openTaskDynamics();
    const finalMessages = await screen.findAllByText('主助手整理后的最终回复');
    expect(finalMessages).toHaveLength(1);
    expect(document.querySelectorAll('.chat-message-assistant')).toHaveLength(1);
    expect(document.querySelector('.chat-message-assistant')).toHaveTextContent('主助手整理后的最终回复');
    expect(document.querySelector('.chat-message-assistant')).not.toHaveTextContent('Task A 原始结果');
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
  });

  it('shows the second parallel Task result while the first Task is still being reviewed', async () => {
    const secondMessage = { ...message, id: 'm2345678', sequence: 2, task_id: 'q7654321', content: '并发任务 B' };
    const finalReply = { ...reply, id: 'm3456789', sequence: 3, task_id: undefined, content: '任务 B 的汇总回复', sources: [{
      user_message_id: secondMessage.id, task_id: secondMessage.task_id!, task_revision: 1, event_sequence: 9, content: '任务 B 的汇总回复',
    }] };
    const firstTask = {
      ...task, status: 'running' as const, result: '任务 A 的原始结果', current_revision: 1, desired_revision: 1,
      dependencies: [], child_jobs: [{ job_id: 'child-a', task_step_id: 's1234567', title: '任务 A 子工作', task_revision: 1, status: 'running' }],
      result_review: { state: 'processing', source_task_id: task.id, source_task_revision: 1, source_event_sequence: 7, reply_message_id: null },
    } as unknown as Task;
    const secondTask = {
      ...task, id: secondMessage.task_id, status: 'completed' as const, result: '任务 B 的原始结果', current_revision: 1, desired_revision: 1,
      dependencies: [], child_jobs: [{ job_id: 'child-b', task_step_id: 's2345678', title: '任务 B 子工作', task_revision: 1, status: 'succeeded' }],
      result_review: { state: 'published', source_task_id: secondMessage.task_id, source_task_revision: 1, source_event_sequence: 9, reply_message_id: finalReply.id },
      assistant_message: { ...finalReply, task_id: secondMessage.task_id, task_revision: 1, result_event_sequence: 9, status: 'completed' as const },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [message, secondMessage, finalReply] });
    vi.mocked(portalApi.task).mockImplementation(async (id) => id === secondTask.id ? secondTask : firstTask);
    renderPage();

    const firstPanel = await findTaskActivity(firstTask.id);
    expect(within(firstPanel).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
    const secondPanel = await findTaskActivity(secondTask.id);
    expect(within(secondPanel).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
    expect(await screen.findByText('任务 B 的汇总回复')).toBeInTheDocument();
    const assistantReplies = Array.from(document.querySelectorAll('.chat-message-assistant')).map((element) => element.textContent ?? '');
    expect(assistantReplies.some((content) => content.includes('任务 A 的原始结果') || content.includes('任务 B 的原始结果'))).toBe(false);
  });

  it('does not report a published reply as synced when its source revision does not match', async () => {
    const publishedTask = {
      ...task, current_revision: 1, desired_revision: 1, result: 'Task 原始结果',
      dependencies: [], child_jobs: [],
      result_review: { state: 'published', source_task_id: task.id, source_task_revision: 1,
        source_event_sequence: 4, reply_message_id: 'mfinal001' },
    } as unknown as Task;
    const staleReply = { ...reply, id: 'mfinal001', sequence: 3, task_id: undefined, content: '旧修订的消息',
      sources: [{ user_message_id: message.id, task_id: task.id, task_revision: 0, event_sequence: 3, content: '旧修订的消息' }] };
    mockCommon({ conversations: [conversation], messages: [message, staleReply] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(publishedTask);
    renderPage();

    const panel = await findTaskActivity(task.id);
    expect(within(panel).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
    expect(panel).not.toHaveTextContent('Task 原始结果');
  });

  it.each(['pending', 'published'] as const)('does not present a %s K2 review result as a final assistant reply', async (state) => {
    const reviewTask = {
      ...task, current_revision: 1, desired_revision: 1, result: '仅属于 Task 的原始结果',
      dependencies: [], child_jobs: [],
      result_review: {
        state, source_task_id: task.id, source_task_revision: 1, source_event_sequence: 4,
        reply_message_id: state === 'published' ? 'mfinal001' : null,
      },
      assistant_message: { ...reply, id: 'msnapshot1', task_revision: 1, result_event_sequence: 4, status: 'completed' as const },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue(reviewTask);
    renderPage();

    const panel = await findTaskActivity(task.id);
    expect(within(panel).queryByRole('region', { name: '结果整理' })).not.toBeInTheDocument();
    expect(mergeTaskAssistantMessage([], reviewTask)).toHaveLength(0);
    if (state === 'published') {
      const publishedReply = { ...reply, id: 'mfinal001', sources: [{ user_message_id: message.id, task_id: task.id,
        task_revision: 1, event_sequence: 4, content: reply.content }] };
      expect(mergeTaskAssistantMessage([publishedReply], reviewTask)).toHaveLength(1);
    }
    const assistantReplies = Array.from(document.querySelectorAll('.chat-message-assistant')).map((element) => element.textContent ?? '');
    expect(assistantReplies.some((content) => content.includes('仅属于 Task 的原始结果'))).toBe(false);
  });

  it('does not merge a completed Task snapshot when its K2 projection is malformed', () => {
    const invalidTask = { ...task, dependencies: [], assistant_message: {
      ...reply, id: 'msnapshot-invalid', task_revision: 1, result_event_sequence: 4, status: 'completed' as const,
    } } as unknown as Task;
    expect(mergeTaskAssistantMessage([], invalidTask)).toHaveLength(0);
  });

  it('does not merge a streaming K2 Task snapshot from an older revision', () => {
    const staleTask = {
      ...task, status: 'running' as const, current_revision: 3, desired_revision: 3,
      dependencies: [], child_jobs: [], result_review: null,
      assistant_message: { ...reply, id: 'msnapshot-old-revision', task_revision: 2,
        result_event_sequence: 6, status: 'streaming' as const },
    } as unknown as Task;
    const currentSnapshotTask = {
      ...staleTask, current_revision: 2, desired_revision: 3,
      assistant_message: { ...staleTask.assistant_message!, id: 'msnapshot-current-revision', task_revision: 2 },
    } as unknown as Task;

    expect(mergeTaskAssistantMessage([], staleTask)).toHaveLength(0);
    expect(mergeTaskAssistantMessage([], currentSnapshotTask)).toHaveLength(1);
  });

  it('does not show the removed More Info module or promote an unreviewed Task result', async () => {
    const unreviewedTask = {
      ...task, status: 'completed' as const, current_revision: 1, desired_revision: 1, result: '尚未整理的 Task 原始结果',
      dependencies: [], child_jobs: [], result_review: null,
      assistant_message: { ...reply, id: 'msnapshot-unreviewed', task_revision: 1, result_event_sequence: 4, status: 'completed' as const },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(unreviewedTask);
    renderPage();

    const panel = await findTaskActivity(task.id);
    expect(within(panel).queryByText('更多信息')).not.toBeInTheDocument();
    expect(panel).not.toHaveTextContent('尚未整理的 Task 原始结果');
    expect(mergeTaskAssistantMessage([], unreviewedTask)).toHaveLength(0);
    expect(Array.from(document.querySelectorAll('.chat-message-assistant')).map((element) => element.textContent))
      .not.toEqual(expect.arrayContaining([expect.stringContaining('尚未整理的 Task 原始结果')]));
  });

  it('shows a failed task snapshot as interrupted instead of still generating', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const failedTask = asLegacyTask({
      ...task,
      status: 'failed' as const,
      result: null,
      finished_at: timestamp,
      assistant_message: {
        id: 'm2345678', conversation_id: conversation.id, sequence: 2, task_id: task.id,
        role: 'assistant' as const, content: '部分回复', status: 'streaming' as const, created_at: timestamp,
      },
    });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    renderPage();

    const activity = await findTaskActivity(failedTask.id);
    const interruptedReply = await screen.findByText('部分回复');
    expect(interruptedReply.closest('.chat-message')).not.toBeNull();
    expect(interruptedReply.closest('.chat-message')).not.toHaveTextContent('回复已中断');
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent(/失败|中断/u);
    expect(screen.queryByRole('status', { name: 'Morde 正在思考' })).not.toBeInTheDocument();
    expect(screen.queryByText('AI 正在处理…')).not.toBeInTheDocument();
  });

  it('normalizes a persisted streaming reply when its Task is already terminal', () => {
    const streamedSnapshot = {
      id: 'm2345678', conversation_id: conversation.id, sequence: 2, task_id: task.id,
      task_revision: 0, role: 'assistant' as const, content: '部分回复补充', status: 'streaming' as const,
      created_at: timestamp,
    };
    const persistedPrefix = {
      ...message, id: streamedSnapshot.id, sequence: streamedSnapshot.sequence, role: 'assistant' as const,
      content: '部分回复', output_status: 'streaming' as const, output_task_revision: 0,
    };
    const failedTask = asLegacyTask({
      ...task, status: 'failed' as const, assistant_message: streamedSnapshot,
    });

    expect(mergeTaskAssistantMessage([persistedPrefix], failedTask)[0]?.snapshotStatus).toBe('interrupted');
  });

  it('reports unavailable task progress without exposing internal task ids', async () => {
    const secondMessage = { ...message, id: 'm2345678', task_id: 'q7654321', content: '另一项任务' };
    mockCommon({ conversations: [conversation], messages: [message, secondMessage] });
    vi.spyOn(portalApi, 'task').mockImplementation(async (id) => { throw new Error(`读取 ${id} 失败`); });
    renderPage();

    await openTaskDynamics();
    expect(await screen.findByText('部分任务进展暂不可用，显示最近一次已确认状态。')).toBeInTheDocument();
    expect(screen.queryByText(`读取 ${task.id} 失败`)).not.toBeInTheDocument();
  });

  it('hides cached task details and artifacts after task access is revoked', async () => {
    const restrictedTask = {
      ...task,
      result: '仅授权任务可见的原始结果',
      artifacts: [{ id: 'a1234567', step_id: 's1234567', label: '受限成果名称', path: 'private/report.md',
        media_type: 'text/markdown', task_revision: 1, workspace_id: 'w1234567', workspace_revision: 2, size_bytes: 12,
        sha256: 'a'.repeat(64), verified: true, batch_item_id: null, batch_attempt: 1, created_at: timestamp }],
    } satisfies Task;
    mockCommon({ conversations: [conversation], messages: [message] });
    const getTask = vi.spyOn(portalApi, 'task').mockResolvedValue(restrictedTask);
    const user = userEvent.setup();
    const { client } = renderPage();

    await findTaskActivity(task.id);
    await user.click(screen.getByRole('button', { name: '文件' }));
    expect(await screen.findByText('受限成果名称')).toBeInTheDocument();

    getTask.mockRejectedValueOnce(new ApiError({ message: 'Task access was revoked', code: 'not_found', status: 404 }));
    await act(async () => {
      await client.invalidateQueries({ queryKey: ['task', task.id], exact: true });
    });
    await waitFor(() => expect(client.getQueryState(['task', task.id])?.status).toBe('error'));
    expect(client.getQueryData<Task>(['task', task.id])?.result).toBe('仅授权任务可见的原始结果');
    expect(screen.queryByText('受限成果名称')).not.toBeInTheDocument();
    expect(screen.queryByText('private/report.md')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '任务' }));
    expect(await screen.findByText('任务不可访问或已删除。')).toBeInTheDocument();
    expect(screen.queryByText('仅授权任务可见的原始结果')).not.toBeInTheDocument();
  });

  it('downloads only verified task artifacts with complete Workspace proof', async () => {
    const verifiedArtifact = { id: 'a7654321', step_id: 's7654321', label: '设计方案.md', path: 'reports/design.md',
      media_type: 'text/markdown', task_revision: 1, workspace_id: 'w7654321', workspace_revision: 4, size_bytes: 28,
      sha256: 'a'.repeat(64), verified: true, batch_item_id: null, batch_attempt: 1, created_at: timestamp };
    const incompleteArtifact = { ...verifiedArtifact, id: 'a7654322', label: '证据不完整', sha256: null };
    const unverifiedArtifact = { ...verifiedArtifact, id: 'a7654323', label: '未核验文件', verified: false };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue({ ...task, current_revision: 1, desired_revision: 1,
      artifacts: [verifiedArtifact, incompleteArtifact, unverifiedArtifact] });
    const contentURL = vi.spyOn(portalApi, 'taskArtifactContentURL').mockReturnValue('/api/tasks/q1234567/artifacts/a7654321/content');
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('link')).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '文件' }));
    const files = await screen.findByText('设计方案.md');
    expect(files.closest('.task-file-card')?.querySelector('a')).toHaveAttribute('href', '/api/tasks/q1234567/artifacts/a7654321/content');
    expect(contentURL).toHaveBeenCalledWith(task.id, verifiedArtifact.id);
    expect(screen.queryByText('证据不完整')).not.toBeInTheDocument();
    expect(screen.queryByText('未核验文件')).not.toBeInTheDocument();
  });

  it('opens the exact Task candidate diff and exposes only verified artifacts from that candidate revision', async () => {
    const candidateArtifact = { id: 'a7654391', step_id: 's7654321', label: '候选报告.md', path: 'reports/candidate.md',
      media_type: 'text/markdown', task_revision: 1, workspace_id: 'w1234567', workspace_revision: 5, size_bytes: 24,
      sha256: 'b'.repeat(64), verified: true, batch_item_id: null, batch_attempt: 1, created_at: timestamp };
    const earlierArtifact = { ...candidateArtifact, id: 'a7654392', label: '旧版本报告.md', task_revision: 0, workspace_revision: 4 };
    const incompleteCandidateArtifact = { ...candidateArtifact, id: 'a7654393', label: '未核验候选报告.md', verified: false };
    const candidateTask = { ...task, workspace_id: 'w1234567', input_revision: 3, workspace_checkpoint_revision: 5,
      current_revision: 1, desired_revision: 1, validation: { state: 'PASS' as const },
      outcome: { version: 1 as const, state: 'published' as const, task_revision: 1, kind: 'final' as const, message_id: reply.id },
      artifacts: [candidateArtifact, earlierArtifact, incompleteCandidateArtifact] } satisfies Task;
    const candidateDiff = { workspace_id: 'w1234567', from_revision: 3, to_revision: 5, changes: [
      { path: 'src/report.md', action: 'changed' as const, display_status: 'text' as const,
        before: { kind: 'file' as const, path: 'src/report.md', size_bytes: 6, sha256: 'c'.repeat(64) },
        after: { kind: 'file' as const, path: 'src/report.md', size_bytes: 6, sha256: 'd'.repeat(64) },
        before_text: '原始内容', after_text: '候选内容' },
    ] };
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.mocked(portalApi.task).mockResolvedValue(candidateTask);
    const diffRequest = vi.spyOn(portalApi, 'workspaceDiff').mockResolvedValue(candidateDiff);
    const contentURL = vi.spyOn(portalApi, 'taskArtifactContentURL').mockImplementation((taskID, artifactID) =>
      `/api/tasks/${taskID}/artifacts/${artifactID}/content`);
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '验证依据与候选' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('region', { name: '客户端候选观察' })).not.toBeInTheDocument();
    expect(activity).not.toHaveTextContent('旧版本报告.md');
    await user.click(screen.getByRole('button', { name: '文件' }));
    const filePanel = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-files')!;
    const historical = within(filePanel).getByText('旧版本报告.md').closest('article');
    expect(historical).toHaveTextContent(/Task 修订 0 · 历史产物/u);
    expect(historical?.querySelector('a')).toHaveAttribute('href', '/api/tasks/q1234567/artifacts/a7654392/content');
    expect(contentURL).toHaveBeenCalledWith(task.id, earlierArtifact.id);
    await user.click(within(filePanel).getByText(/查看任务改动：/, { selector: 'summary' }));
    const candidate = within(filePanel).getByRole('region', { name: '候选差异与已核验产物' });
    expect(candidate).toHaveTextContent('任务核验摘要：通过');
    expect(candidate).toHaveTextContent('差异本身不代表检查通过');
    const candidateArtifacts = within(candidate).getByRole('region', { name: '当前候选的已核验产物' });
    expect(within(candidateArtifacts).getByText('候选报告.md')).toBeInTheDocument();
    expect(within(candidateArtifacts).queryByText('旧版本报告.md')).not.toBeInTheDocument();
    expect(within(candidateArtifacts).queryByText('未核验候选报告.md')).not.toBeInTheDocument();
    expect(within(candidateArtifacts).getByRole('link', { name: '下载当前候选成果 候选报告.md' })).toHaveAttribute(
      'href', '/api/tasks/q1234567/artifacts/a7654391/content');
    await user.click(within(candidate).getByRole('button', { name: '查看候选差异' }));
    expect(await within(candidate).findByText('候选内容')).toBeInTheDocument();
    expect(within(candidate).getByText('原始内容')).toBeInTheDocument();
    expect(diffRequest).toHaveBeenCalledWith('w1234567', 3, 5);
  });

  it('keeps an unpublished Task candidate diff available from the conversation files', async () => {
    const candidateTask = { ...task, status: 'running' as const, workspace_id: 'w1234567', input_revision: 3,
      workspace_checkpoint_revision: 5, current_revision: 1, desired_revision: 1, outcome: undefined } satisfies Task;
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue(candidateTask);
    const diffRequest = vi.spyOn(portalApi, 'workspaceDiff').mockResolvedValue({ workspace_id: 'w1234567',
      from_revision: 3, to_revision: 5, changes: [] });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '验证依据与候选' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '文件' }));
    const filePanel = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-files')!;
    await user.click(within(filePanel).getByText(/查看任务改动：/, { selector: 'summary' }));
    const candidate = within(filePanel).getByRole('region', { name: '候选差异与已核验产物' });
    expect(diffRequest).not.toHaveBeenCalled();
    await user.click(within(candidate).getByRole('button', { name: '查看候选差异' }));
    await waitFor(() => expect(diffRequest).toHaveBeenCalledWith('w1234567', 3, 5));
  });

  it('does not request a candidate diff for a non-owner or an unstable Task revision', async () => {
    const candidateTask = { ...task, workspace_id: 'w1234567', input_revision: 3, workspace_checkpoint_revision: 5,
      current_revision: 2, desired_revision: 3,
      outcome: { version: 1 as const, state: 'published' as const, task_revision: 2, kind: 'final' as const, message_id: reply.id } } satisfies Task;
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.mocked(portalApi.task).mockResolvedValue(candidateTask);
    const diffRequest = vi.spyOn(portalApi, 'workspaceDiff');
    renderPage();

    await findTaskActivity(task.id);
    expect(screen.queryByRole('region', { name: '当前修订正式交付摘要' })).not.toBeInTheDocument();
    expect(diffRequest).not.toHaveBeenCalled();

    cleanup();
    authUser.id = 'u7654321';
    const stableTask = { ...candidateTask, current_revision: 3, desired_revision: 3,
      outcome: { ...candidateTask.outcome, task_revision: 3 } } satisfies Task;
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.mocked(portalApi.task).mockResolvedValue(stableTask);
    renderPage();
    await openTaskDynamics();
    await userEvent.setup().click(screen.getByRole('button', { name: '文件' }));
    const filePanel = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-files')!;
    await userEvent.setup().click(within(filePanel).getByText(/查看任务改动：/, { selector: 'summary' }));
    const candidate = within(filePanel).getByRole('region', { name: '候选差异与已核验产物' });
    expect(candidate).toHaveTextContent('当前账号没有 Workspace 差异读取入口');
    expect(within(candidate).queryByRole('button', { name: '查看候选差异' })).not.toBeInTheDocument();
    expect(diffRequest).not.toHaveBeenCalled();
  });

  it('hides candidate diff content when the Workspace API responds for different revisions', async () => {
    const candidateTask = { ...task, workspace_id: 'w1234567', input_revision: 3, workspace_checkpoint_revision: 5,
      current_revision: 1, desired_revision: 1,
      outcome: { version: 1 as const, state: 'published' as const, task_revision: 1, kind: 'final' as const, message_id: reply.id } } satisfies Task;
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.mocked(portalApi.task).mockResolvedValue(candidateTask);
    const diffRequest = vi.spyOn(portalApi, 'workspaceDiff').mockResolvedValue({ workspace_id: 'w1234567',
      from_revision: 2, to_revision: 5, changes: [{ path: 'private.md', action: 'changed', display_status: 'text',
        before: null, after: null, before_text: '不应展示的内容', after_text: '不应展示的内容' }] });
    const user = userEvent.setup();
    renderPage();

    await openTaskDynamics();
    await user.click(screen.getByRole('button', { name: '文件' }));
    const filePanel = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-files')!;
    await user.click(within(filePanel).getByText(/查看任务改动：/, { selector: 'summary' }));
    const candidate = within(filePanel).getByRole('region', { name: '候选差异与已核验产物' });
    await user.click(within(candidate).getByRole('button', { name: '查看候选差异' }));
    expect(await within(candidate).findByText('差异响应与请求的 Workspace 修订不一致，已隐藏差异内容。')).toBeInTheDocument();
    expect(within(candidate).queryByText('不应展示的内容')).not.toBeInTheDocument();
    expect(diffRequest).toHaveBeenCalledWith('w1234567', 3, 5);
  });

  it('hides task artifacts without complete verification proof from work items and files', async () => {
    const artifacts = [
      { id: 'a7654322', step_id: 's7654321', label: '受限成果名称', path: 'private/secret.md',
        media_type: 'text/markdown', task_revision: 1, workspace_id: null, workspace_revision: null, size_bytes: null,
        sha256: null, verified: false, batch_item_id: null, batch_attempt: 1, created_at: timestamp },
    ];
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue({ ...task, artifacts });
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(activity).not.toHaveTextContent(/受限成果名称|private\/secret\.md/u);
    await userEvent.setup().click(screen.getByRole('button', { name: '文件' }));
    const files = document.querySelector<HTMLElement>('.task-panel-files')!;
    expect(files.querySelector('a[download]')).toBeNull();
    expect(files).not.toHaveTextContent(/受限成果名称|private\/secret\.md/u);
  });

  it('hides cached messages, attachments, and task artifacts after conversation access is revoked, then recovers on retry', async () => {
    const attachmentID = 'pa_0123456789abcdef0123456789abcdef';
    const privateMessage = { ...message, content: '受限会话消息正文', attachment_ids: [attachmentID] };
    const restrictedTask = {
      ...task, result: '受限任务结果',
      artifacts: [{ id: 'a1234567', step_id: 's1234567', label: '受限任务成果', path: 'private/report.md',
        media_type: 'text/markdown', task_revision: 1, workspace_id: 'w1234567', workspace_revision: 2, size_bytes: 12,
        sha256: 'a'.repeat(64), verified: true, batch_item_id: null, batch_attempt: 1, created_at: timestamp }],
    } satisfies Task;
    mockCommon({ conversations: [conversation], messages: [privateMessage] });
    vi.spyOn(portalApi, 'myAgentWorkspace').mockResolvedValue({ id: 'w1234567', root_path: '~/workspace', state: 'ready' });
    vi.spyOn(portalApi, 'agentWorkspaceEntries').mockResolvedValue({ workspace_id: 'w1234567', path: '', entries: [] });
    const readMessages = vi.mocked(portalApi.conversationMessages);
    vi.mocked(portalApi.task).mockResolvedValue(restrictedTask);
    const user = userEvent.setup();
    const { client } = renderPage();

    expect(await screen.findByText('受限会话消息正文')).toBeInTheDocument();
    await findTaskActivity(task.id);
    await user.click(screen.getByRole('button', { name: '文件' }));
    expect(await screen.findByRole('link', { name: '下载消息附件 1' })).toBeInTheDocument();
    expect(await screen.findByText('受限任务成果')).toBeInTheDocument();

    let finishRetry: ((page: Awaited<ReturnType<typeof portalApi.conversationMessages>>) => void) | undefined;
    readMessages.mockRejectedValueOnce(new ApiError({ message: 'Conversation access was revoked', code: 'not_found', status: 404 }))
      .mockImplementationOnce(() => new Promise((resolve) => { finishRetry = resolve; }));
    await act(async () => { await client.invalidateQueries({ queryKey: ['conversation-messages', conversation.id], exact: true }); });
    await waitFor(() => expect(client.getQueryState(['conversation-messages', conversation.id])?.status).toBe('error'));
    expect(within(document.querySelector('.conversation-view')!).getByRole('alert')).toHaveTextContent('当前对话内容暂不可访问。');
    expect(screen.queryByText('受限会话消息正文')).not.toBeInTheDocument();
    expect(screen.queryByRole('link', { name: '下载消息附件 1' })).not.toBeInTheDocument();
    expect(screen.queryByText('受限任务成果')).not.toBeInTheDocument();
    expect(screen.queryByText('private/report.md')).not.toBeInTheDocument();
    act(() => window.dispatchEvent(new CustomEvent('morde:api-network-recovered')));
    const composer = await findReadyComposer();
    await user.type(composer, '恢复访问后发送');
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled();
    expect(screen.getByText('当前对话暂不可访问，恢复后才能发送。输入内容会保留。')).toBeInTheDocument();
    fireEvent.submit(composer.closest('form')!);
    expect(portalApi.acceptConversationMessage).not.toHaveBeenCalled();
    expect(composer).toHaveValue('恢复访问后发送');

    await user.click(screen.getByRole('button', { name: '重试读取对话' }));
    await waitFor(() => expect(finishRetry).toBeTypeOf('function'));
    expect(screen.queryByText('受限会话消息正文')).not.toBeInTheDocument();
    await act(async () => { finishRetry!({ items: [privateMessage], next_cursor: null }); });
    expect(await screen.findByText('受限会话消息正文')).toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole('button', { name: '发送' })).toBeEnabled());
    expect(composer).toHaveValue('恢复访问后发送');
    await user.click(screen.getByRole('button', { name: '文件' }));
    expect(await screen.findByRole('link', { name: '下载消息附件 1' })).toBeInTheDocument();
  });

  it('keeps cached conversation content visible during a transient network error', async () => {
    const attachmentID = 'pa_0123456789abcdef0123456789abcdef';
    const cachedMessage = { ...message, content: '断网时仍可查看的会话', attachment_ids: [attachmentID] };
    mockCommon({ conversations: [conversation], messages: [cachedMessage] });
    const readMessages = vi.mocked(portalApi.conversationMessages);
    const user = userEvent.setup();
    const { client } = renderPage();

    expect(await screen.findByText('断网时仍可查看的会话')).toBeInTheDocument();
    await user.click(await screen.findByRole('button', { name: '打开侧边栏' }));
    await user.click(screen.getByRole('button', { name: '文件' }));
    expect(await screen.findByRole('link', { name: '下载消息附件 1' })).toBeInTheDocument();

    readMessages.mockRejectedValueOnce(new TypeError('Failed to fetch'));
    await act(async () => { await client.invalidateQueries({ queryKey: ['conversation-messages', conversation.id], exact: true }); });
    await waitFor(() => expect(client.getQueryState(['conversation-messages', conversation.id])?.status).toBe('error'));
    expect(screen.getByText('断网时仍可查看的会话')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '下载消息附件 1' })).toBeInTheDocument();
    expect(screen.queryByText('当前对话内容暂不可访问。')).not.toBeInTheDocument();
  });

  it.each([
    ['service error', new ApiError({ message: 'internal detail', code: 'invalid_state', status: 409 })],
    ['network failure', new TypeError('Failed to fetch')],
  ])('keeps the message error visible while retrying a %s', async (_label, failure) => {
    mockCommon({ conversations: [conversation] });
    let finishRetry: ((page: Awaited<ReturnType<typeof portalApi.conversationMessages>>) => void) | undefined;
    vi.mocked(portalApi.conversationMessages).mockRejectedValueOnce(failure)
      .mockImplementationOnce(() => new Promise((resolve) => { finishRetry = resolve; }));
    const user = userEvent.setup();
    renderPage();

    const failureCard = await screen.findByRole('alert', { name: '消息读取失败' });
    expect(failureCard).toHaveTextContent('暂时无法读取消息');
    expect(failureCard).not.toHaveTextContent('internal detail');
    await user.click(within(failureCard).getByRole('button', { name: '重试读取消息' }));
    expect(screen.getByRole('alert', { name: '消息读取失败' })).toBeInTheDocument();
    expect(screen.queryByText('正在加载消息…')).not.toBeInTheDocument();
    await waitFor(() => expect(finishRetry).toBeTypeOf('function'));
    await act(async () => { finishRetry!({ items: [{ ...message, task_id: undefined, content: '消息已恢复' }], next_cursor: null }); });
    expect(await screen.findByText('消息已恢复')).toBeInTheDocument();
    expect(screen.queryByRole('alert', { name: '消息读取失败' })).not.toBeInTheDocument();
  });

  it('keeps cached messages visible with a stable error during a failed refresh', async () => {
    const cached = { ...message, content: '先前已读取的消息' };
    mockCommon({ conversations: [conversation], messages: [cached] });
    const readMessages = vi.mocked(portalApi.conversationMessages);
    const { client } = renderPage();
    expect(await screen.findByText(cached.content)).toBeInTheDocument();
    readMessages.mockRejectedValueOnce(new ApiError({ message: 'internal detail', code: 'invalid_state', status: 409 }));
    await act(async () => { await client.invalidateQueries({ queryKey: ['conversation-messages', conversation.id], exact: true }); });
    expect(screen.getByText(cached.content)).toBeInTheDocument();
    expect(await screen.findByRole('alert', { name: '消息读取失败' })).toHaveTextContent('当前显示最近一次读取的消息。');
    expect(screen.queryByText('当前状态不允许此操作')).not.toBeInTheDocument();
  });

  it('blocks message submission while conversation reading fails and preserves the draft until recovery', async () => {
    const cached = { ...message, task_id: undefined, content: '先前已读取的消息' };
    mockCommon({ conversations: [conversation], messages: [cached] });
    const readMessages = vi.mocked(portalApi.conversationMessages);
    const accept = vi.mocked(portalApi.acceptConversationMessage);
    const user = userEvent.setup();
    const { client } = renderPage();
    expect(await screen.findByText(cached.content)).toBeInTheDocument();
    const composer = await findReadyComposer();
    await user.type(composer, '读取恢复后再发送');

    let finishRetry: ((page: Awaited<ReturnType<typeof portalApi.conversationMessages>>) => void) | undefined;
    readMessages.mockRejectedValueOnce(new ApiError({ message: 'read failed', code: 'invalid_state', status: 409 }))
      .mockImplementationOnce(() => new Promise((resolve) => { finishRetry = resolve; }));
    await act(async () => { await client.invalidateQueries({ queryKey: ['conversation-messages', conversation.id], exact: true }); });
    const notice = await screen.findByRole('alert', { name: '消息读取失败' });
    expect(screen.getByText(cached.content)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled();
    expect(screen.getByText('消息暂时无法读取，恢复后才能发送。输入内容会保留。')).toBeInTheDocument();
    await user.keyboard('{Enter}');
    fireEvent.submit(composer.closest('form')!);
    expect(accept).not.toHaveBeenCalled();
    expect(composer).toHaveValue('读取恢复后再发送');

    await user.click(within(notice).getByRole('button', { name: '重试读取消息' }));
    await waitFor(() => expect(finishRetry).toBeTypeOf('function'));
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled();
    expect(composer).toHaveValue('读取恢复后再发送');
    await act(async () => { finishRetry!({ items: [cached], next_cursor: null }); });
    await waitFor(() => expect(screen.getByRole('button', { name: '发送' })).toBeEnabled());
    expect(composer).toHaveValue('读取恢复后再发送');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
    expect(accept.mock.calls[0]?.[1].content).toBe('读取恢复后再发送');
  });

  it('blocks sending when the first conversation read fails without cached messages', async () => {
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.conversationMessages).mockRejectedValueOnce(new ApiError({ message: 'read failed', code: 'invalid_state', status: 409 }));
    const accept = vi.mocked(portalApi.acceptConversationMessage);
    const user = userEvent.setup();
    renderPage();
    await screen.findByRole('alert', { name: '消息读取失败' });
    const composer = await findReadyComposer();
    await user.type(composer, '需要保留的输入');
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled();
    fireEvent.submit(composer.closest('form')!);
    expect(accept).not.toHaveBeenCalled();
    expect(composer).toHaveValue('需要保留的输入');
  });

  it('only blocks sending in the conversation whose messages failed to load', async () => {
    const side = { ...conversation, id: 'c7654321', is_main: false, title: '可用的旁聊' };
    mockCommon({ conversations: [conversation, side] });
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (id) => {
      if (id === conversation.id) throw new ApiError({ message: 'read failed', code: 'invalid_state', status: 409 });
      return { items: [], next_cursor: null };
    });
    const user = userEvent.setup();
    renderPage();
    await screen.findByRole('alert', { name: '消息读取失败' });
    await user.click(await screen.findByRole('button', { name: /可用的旁聊/ }));
    await screen.findByRole('heading', { name: '可用的旁聊' });
    const composer = await findReadyComposer();
    await user.type(composer, '在旁聊继续');
    await waitFor(() => expect(screen.getByRole('button', { name: '发送' })).toBeEnabled());
  });

  it('does not treat a local message update as a successful server read', async () => {
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.conversationMessages).mockRejectedValueOnce(new ApiError({ message: 'read failed', code: 'invalid_state', status: 409 }));
    const user = userEvent.setup();
    const { client } = renderPage();
    expect(await screen.findByRole('alert', { name: '消息读取失败' })).toBeInTheDocument();
    act(() => client.setQueryData(['conversation-messages', conversation.id], {
      pages: [{ items: [{ ...message, task_id: undefined, content: '本机待确认的消息' }], next_cursor: null }], pageParams: [undefined],
    }));
    expect(await screen.findByText('本机待确认的消息')).toBeInTheDocument();
    expect(screen.getByRole('alert', { name: '消息读取失败' })).toBeInTheDocument();
    const composer = await findReadyComposer();
    await user.type(composer, '不应因为本机更新而发送');
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled();
  });

  it('refreshes a direct reply from the shared event stream without waiting for polling', async () => {
    const pending = { ...message, task_id: undefined, content: '123123', routing_status: 'processing' } as ConversationMessage;
    const directReply = { ...reply, task_id: undefined, content: '请说明你希望我做什么。' } as ConversationMessage;
    const standard = clientContract.capabilities.cloud_execution;
    mockCommon({ conversations: [conversation], messages: [pending], capabilities: {
      ...standard, supported_features: [...standard.supported_features, 'conversation_auto_routing_v1', 'conversation_change_stream_v1'],
    } });
    let ready = false;
    const readMessages = vi.mocked(portalApi.conversationMessages).mockImplementation(async () => ({
      items: ready ? [{ ...pending, routing_status: 'routed' }, directReply] : [pending], next_cursor: null,
    }));
    const fallbackFetch = globalThis.fetch;
    let stream: ReadableStreamDefaultController<Uint8Array> | undefined;
    let streamURL: URL | undefined;
    vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url, window.location.origin);
      if (url.pathname === '/api/tasks/events/stream') {
        streamURL = url;
        return Promise.resolve(new Response(new ReadableStream<Uint8Array>({ start(controller) { stream = controller; } }),
          { headers: { 'Content-Type': 'text/event-stream' } }));
      }
      return fallbackFetch(input, init);
    });
    renderPage();
    await screen.findByText('123123');
    await waitFor(() => expect(stream).toBeDefined());
    expect(streamURL?.searchParams.get('conversation_id')).toBe(conversation.id);
    expect(streamURL?.searchParams.get('ids')).toBe('');
    const previousReads = readMessages.mock.calls.length;
    ready = true;
    await act(async () => {
      stream?.enqueue(new TextEncoder().encode('event: conversation.changed\ndata: {}\n\n'));
    });
    expect(await screen.findByText(directReply.content, {}, { timeout: 3_000 })).toBeInTheDocument();
    expect(readMessages.mock.calls.length).toBeGreaterThan(previousReads);
  });

  it('refreshes again when a conversation change arrives during its initial read', async () => {
    const pending = { ...message, task_id: undefined, content: '123123', routing_status: 'processing' } as ConversationMessage;
    const directReply = { ...reply, task_id: undefined, content: '读取期间完成的回复' } as ConversationMessage;
    const standard = clientContract.capabilities.cloud_execution;
    mockCommon({ conversations: [conversation], messages: [pending], capabilities: {
      ...standard, supported_features: [...standard.supported_features, 'conversation_auto_routing_v1', 'conversation_change_stream_v1'],
    } });
    let finishInitialRead: ((value: { items: ConversationMessage[]; next_cursor: null }) => void) | undefined;
    const readMessages = vi.mocked(portalApi.conversationMessages)
      .mockImplementationOnce(() => new Promise((resolve) => { finishInitialRead = resolve; }))
      .mockResolvedValue({ items: [{ ...pending, routing_status: 'routed' }, directReply], next_cursor: null });
    const fallbackFetch = globalThis.fetch;
    let stream: ReadableStreamDefaultController<Uint8Array> | undefined;
    vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url, window.location.origin);
      if (url.pathname === '/api/tasks/events/stream') {
        return Promise.resolve(new Response(new ReadableStream<Uint8Array>({ start(controller) { stream = controller; } }),
          { headers: { 'Content-Type': 'text/event-stream' } }));
      }
      return fallbackFetch(input, init);
    });
    renderPage();
    await waitFor(() => expect(stream).toBeDefined());
    await waitFor(() => expect(finishInitialRead).toBeDefined());
    await act(async () => {
      stream?.enqueue(new TextEncoder().encode('event: conversation.changed\ndata: {}\n\n'));
      await new Promise((resolve) => setTimeout(resolve, 250));
      finishInitialRead?.({ items: [pending], next_cursor: null });
    });
    expect(await screen.findByText(directReply.content, {}, { timeout: 3_000 })).toBeInTheDocument();
    expect(readMessages.mock.calls.length).toBeGreaterThan(1);
  });

  it('stops reconnecting when the server does not support the task event stream', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [running], next_cursor: null, pending_count: 0 });
    vi.spyOn(portalApi, 'task').mockResolvedValue(running);
    const fallbackFetch = globalThis.fetch;
    let streamRequests = 0;
    vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url, window.location.origin);
      if (url.pathname === '/api/tasks/events/stream') {
        streamRequests++;
        return Promise.resolve(new Response(null, { status: 404 }));
      }
      return fallbackFetch(input, init);
    });
    renderPage();
    await waitFor(() => expect(streamRequests).toBe(1));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 3_500)); });
    expect(streamRequests).toBe(1);
  }, 8_000);

  it('reconnects after a temporary event stream failure and refreshes the conversation on a new event', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3 };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [running], next_cursor: null, pending_count: 0 });
    vi.spyOn(portalApi, 'task').mockResolvedValue(running);
    const readMessages = vi.mocked(portalApi.conversationMessages);
    const fallbackFetch = globalThis.fetch;
    let streamRequests = 0;
    let stream: ReadableStreamDefaultController<Uint8Array> | undefined;
    vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url, window.location.origin);
      if (url.pathname === '/api/tasks/events/stream') {
        streamRequests++;
        if (streamRequests === 1) return Promise.resolve(new Response(null, { status: 503 }));
        return Promise.resolve(new Response(new ReadableStream<Uint8Array>({ start(controller) { stream = controller; } }),
          { headers: { 'Content-Type': 'text/event-stream' } }));
      }
      return fallbackFetch(input, init);
    });
    renderPage();
    await waitFor(() => expect(streamRequests).toBe(2), { timeout: 6_000 });
    const previousReads = readMessages.mock.calls.length;
    await act(async () => {
      stream?.enqueue(new TextEncoder().encode(`event: task.message\ndata: ${JSON.stringify({ task_id: running.id, sequence: 4 })}\n\n`));
    });
    await waitFor(() => expect(readMessages.mock.calls.length).toBeGreaterThan(previousReads), { timeout: 3_000 });
  }, 10_000);

  it('refreshes the task snapshot when the event cursor has expired', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3 };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [running], next_cursor: null, pending_count: 0 });
    const readTask = vi.spyOn(portalApi, 'task').mockResolvedValue(running);
    const fallbackFetch = globalThis.fetch;
    let streamRequests = 0;
    vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url, window.location.origin);
      if (url.pathname === '/api/tasks/events/stream') {
        streamRequests++;
        if (streamRequests === 1) return Promise.resolve(new Response(null, { status: 410 }));
        return Promise.resolve(new Response(new ReadableStream<Uint8Array>({ start() {} }),
          { headers: { 'Content-Type': 'text/event-stream' } }));
      }
      return fallbackFetch(input, init);
    });
    renderPage();
    await waitFor(() => expect(streamRequests).toBe(2), { timeout: 6_000 });
    expect(readTask.mock.calls.length).toBeGreaterThanOrEqual(2);
  }, 10_000);

  it('accepts a message even when the runtime is stopping', async () => {
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.execution).mockResolvedValue({ owner_id: 'u1234567', state: 'stopping', epoch: 3, pending_task_count: 1,
      runtime: { state: 'stopping', runtime_id: 'rt1234567', runtime_generation: 1, max_concurrent_tasks: 4, active_task_count: 1 }, updated_at: timestamp });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await user.type(await findReadyComposer(), '继续提问');
    expect(await screen.findByText(/AI 服务正在停止；消息仍可先发送/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledOnce());
  });

  it('keeps normal conversation submission independent of the active task', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(running);
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockImplementation(async (conversationID, body) => acceptedReceipt(conversationID, body));
    const user = userEvent.setup();
    renderPage();
    await findTaskActivity(running.id);
    await user.type(await findReadyComposer(), '追加说明');
    await user.click(screen.getByRole('button', { name: '发送' }));
    await waitFor(() => expect(accept).toHaveBeenCalledWith(conversation.id,
      expect.objectContaining({ content: '追加说明' }), expect.any(String), expect.any(String), authUser.id));
    expect(accept.mock.calls[0]![1]).not.toHaveProperty('reference_task_id');
  });

  it('shows a readable progress label for a built-in search step', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const runningTask = { ...task, status: 'running' as const, result: null, finished_at: null, current_step: 's1234567', steps: [
      { summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool' as const, status: 'succeeded' as const,
        title: 'Run cloud dsh MCP tool: morde_web_search', summary: '正在从公开新闻来源检索候选文章。', created_at: timestamp },
      { summary_truncated: false, id: 's2345678', sequence: 2, attempt: 1, retryable: false, kind: 'tool' as const, status: 'running' as const,
        title: 'Run cloud dsh MCP tool: morde_web_read', summary: '', created_at: timestamp },
      { summary_truncated: false, id: 's3456789', sequence: 3, attempt: 1, retryable: false, kind: 'tool' as const, status: 'running' as const,
        title: 'Run cloud dsh MCP tool: lookup', summary: '', created_at: timestamp },
      { summary_truncated: false, id: 's4567890', sequence: 4, attempt: 1, retryable: false, kind: 'tool' as const, status: 'succeeded' as const,
        title: 'Run Hostless Workspace tool: morde_workspace_read', summary: '', created_at: timestamp },
      { summary_truncated: false, id: 's5678901', sequence: 5, attempt: 1, retryable: false, kind: 'tool' as const, status: 'running' as const,
        title: 'Run cloud dsh tool: internal_tool_name', summary: '', created_at: timestamp },
      { summary_truncated: false, id: 's6789012', sequence: 6, attempt: 1, retryable: false, kind: 'progress' as const, status: 'succeeded' as const,
        title: '开始处理', summary: '正在处理你的请求。', created_at: timestamp },
    ] };
    vi.spyOn(portalApi, 'task').mockResolvedValue(runningTask);
    renderPage();
    const panel = await findTaskActivity(task.id);
    expect(within(panel).getByText('搜索网页')).toBeInTheDocument();
    expect(within(panel).queryByText('更多信息')).not.toBeInTheDocument();
  });

  it('shows consecutive successful tool activity without collapsing it and keeps exceptions visible without loading details', async () => {
    const mainAgentID = 'main-agent';
    const groupedSteps = Array.from({ length: 12 }, (_, index) => taskToolStep(
      `s${String(index + 1).padStart(7, '0')}`, index + 1, { agent_id: mainAgentID },
    ));
    const exceptionalSteps = [
      taskToolStep('s0000013', 13, { agent_id: mainAgentID, status: 'failed', failure_reason: 'tool_execution_failed' }),
      taskToolStep('s0000014', 14, { agent_id: mainAgentID, status: 'waiting_user' }),
      taskToolStep('s0000015', 15, { agent_id: mainAgentID, status: 'unknown' }),
    ];
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 15,
      steps: [...groupedSteps, ...exceptionalSteps], agents: [{ display_name: 'MAIN', id: mainAgentID, parent_id: null, step_id: null,
        task_revision: 1, role: 'main', status: 'running', observed_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(runningTask);
    const readDetail = vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: 's0000001',
      event_sequence: runningTask.event_sequence, tool_name: 'morde_web_search', detail_state: 'not_recorded',
      object: null, input: null, result: null, truncated: false });
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const rows = [...activity.querySelectorAll<HTMLElement>('.task-work-timeline > li [data-task-step-id]')];
    expect(rows.map(row => row.dataset.taskStepId)).toEqual([...groupedSteps, ...exceptionalSteps].map(step => step.id));
    expect(rows.every(row => !row.closest('details'))).toBe(true);
    expect(readDetail).not.toHaveBeenCalled();

    await user.click(rows[0]!);
    await waitFor(() => expect(readDetail).toHaveBeenCalledOnce());
  });

  it('preserves ordered work items across sequence gaps, revisions, and agent boundaries', async () => {
    const mainAgentID = 'main-agent';
    const subagentID = 'subagent-one';
    const mainSteps = [
      taskToolStep('s0000001', 1, { agent_id: mainAgentID }),
      taskToolStep('s0000002', 2, { agent_id: mainAgentID }),
      taskToolStep('s0000003', 3, { agent_id: mainAgentID, kind: 'progress', title: '阶段进度' }),
      taskToolStep('s0000004', 4, { agent_id: mainAgentID }),
      taskToolStep('s0000005', 5, { agent_id: mainAgentID, kind: 'model', title: '模型步骤' }),
      taskToolStep('s0000006', 6, { agent_id: mainAgentID }),
      taskToolStep('s0000007', 7, { agent_id: mainAgentID, task_revision: 2 }),
      taskToolStep('s0000008', 8, { agent_id: mainAgentID, task_revision: 2 }),
      taskToolStep('s000000d', 13, { agent_id: undefined, task_revision: 2 }),
      taskToolStep('s000000e', 14, { agent_id: 'missing-agent', task_revision: 2 }),
    ];
    const taskWithAgentBoundaries: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 14,
      steps: [...mainSteps,
        taskToolStep('s0000009', 9, { agent_id: subagentID, task_revision: 2 }),
        taskToolStep('s000000a', 10, { agent_id: subagentID, task_revision: 2 })],
      agents: [
        { display_name: 'MAIN', id: mainAgentID, parent_id: null, step_id: null, task_revision: 2, role: 'main', status: 'idle', observed_at: timestamp },
        { display_name: 'SUBAGENT 01', id: subagentID, parent_id: mainAgentID, step_id: null, task_revision: 2, role: 'subagent', status: 'idle', observed_at: timestamp },
      ] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithAgentBoundaries);
    renderPage();

    const activity = await findTaskActivity(task.id);
    const stepIDs = (group: string) => [...within(activity).getByText(group).closest('section')!
      .querySelectorAll<HTMLElement>('.task-work-timeline > li [data-task-step-id]')].map(row => row.dataset.taskStepId);
    expect(stepIDs('主助手')).toEqual(['s0000001', 's0000002', 's0000003', 's0000004', 's0000006', 's0000007', 's0000008', 's000000d', 's000000e']);
    expect(stepIDs('协作助手 01')).toEqual(['s0000009', 's000000a']);
    expect(within(activity).getAllByRole('list')).toHaveLength(2);
    expect(activity.querySelectorAll('[data-task-step-id]')).toHaveLength(11);
  });

  it('refreshes the timeline from resynced snapshots and ignores duplicate Task events', async () => {
    const mainAgentID = 'main-agent';
    const initial: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 2,
      steps: [taskToolStep('s0000001', 1, { agent_id: mainAgentID }), taskToolStep('s0000002', 2, { agent_id: mainAgentID })],
      agents: [{ display_name: 'MAIN', id: mainAgentID, parent_id: null, step_id: null, task_revision: 1, role: 'main', status: 'running', observed_at: timestamp }] };
    const updated: Task = { ...initial, event_sequence: 3,
      steps: [...initial.steps, taskToolStep('s0000003', 3, { agent_id: mainAgentID })] };
    mockCommon({ conversations: [conversation], messages: [message] });
    const readTask = vi.spyOn(portalApi, 'task').mockResolvedValue(initial);
    renderPage();

    const activity = await findTaskActivity(task.id);
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    expect(activity.querySelectorAll('[data-task-step-id]')).toHaveLength(2);
    readTask.mockResolvedValue(updated);
    await act(async () => {
      taskEventStreams[0]!.send('task.step', { task_id: task.id, sequence: 3 });
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    await waitFor(() => expect(activity.querySelectorAll('[data-task-step-id]')).toHaveLength(3));
    const readsAfterNewEvent = readTask.mock.calls.length;
    await act(async () => {
      taskEventStreams[0]!.send('task.step', { task_id: task.id, sequence: 3 });
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(readTask).toHaveBeenCalledTimes(readsAfterNewEvent);

    await act(async () => {
      taskEventStreams[0]!.send('task.snapshot_required', { sequence: 3 });
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    await waitFor(() => expect(taskEventStreams).toHaveLength(2));
    expect(taskEventStreamIDs(taskEventStreams[1]!)).toEqual([task.id]);
    expect(taskEventStreamAfter(taskEventStreams[1]!)).toEqual({ [task.id]: 3 });
    expect([...activity.querySelectorAll<HTMLElement>('[data-task-step-id]')].map(row => row.dataset.taskStepId))
      .toEqual(['s0000001', 's0000002', 's0000003']);
  });

  it('summarizes real search, file, and command work without generic tool noise', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const readableTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 4, steps: [
      { summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh MCP tool: morde_web_search',
        summary: 'The cloud dsh MCP tool completed and its result was saved.', created_at: timestamp },
      { summary_truncated: false, id: 's2345678', sequence: 2, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run Hostless Workspace tool: file_read',
        summary: 'The Hostless Workspace tool completed and its result was checked.', created_at: timestamp },
      { summary_truncated: false, id: 's3456789', sequence: 3, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec',
        summary: 'The cloud dsh tool completed and its result was saved.', created_at: timestamp },
    ] };
    vi.spyOn(portalApi, 'task').mockResolvedValue(readableTask);
    renderPage();
    const activity = await findTaskActivity(task.id);

    const search = within(activity).getByRole('button', { name: '查看工作项：搜索网页' });
    expect(search).toHaveTextContent('搜索已完成 — 展开查看已记录的查询和网页结果片段。');
    expect(search).toHaveAccessibleDescription('已完成');
    expect(within(activity).getByRole('button', { name: '查看工作项：读取电脑文件' }))
      .toHaveTextContent('文件操作已完成 — 展开查看路径和结果。');
    const command = within(activity).getByRole('button', { name: '查看工作项：运行命令' });
    expect(command).toHaveTextContent('命令已完成 — 展开查看实际命令、目录、退出码和输出。');
  });

  it('labels workspace file search and reveals its recorded query and result', async () => {
    const stepID = 's1234567';
    const query = '配置文件中的 API base URL';
    const result = 'config/settings.json: API base URL = https://api.example.test';
    const completedTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 4, steps: [
      { summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run Hostless Workspace tool: morde_workspace_search',
        summary: 'The Hostless Workspace tool completed and its result was checked.', created_at: timestamp },
    ] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 4,
      tool_name: 'morde_workspace_search', detail_state: 'available', object: '工作区文件', input: query, result, truncated: false });
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const search = within(activity).getByRole('button', { name: '查看工作项：搜索工作区文件' });
    expect(search).toHaveTextContent('工作区文件搜索已完成 — 展开查看已记录的查询与结果。');
    await user.click(search);

    expect(await within(activity).findByText('输入')).toBeInTheDocument();
    expect(within(activity).getByText('输入').parentElement).toHaveTextContent(query);
    expect(within(activity).getByText('结果').parentElement).toHaveTextContent(result);
  });

  it('labels a cancelled work item in its list and detail', async () => {
    const stepID = 's1234567';
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'cancelled' as Task['steps'][number]['status'],
        title: 'Run cloud dsh tool: shell_exec', summary: '', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'shell_exec', detail_state: 'not_recorded', object: null, input: null, result: null, truncated: false });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    const workItem = within(activity).getByRole('button', { name: '查看工作项：运行命令' });
    expect(workItem).toHaveTextContent('已取消');
    expect(workItem).toHaveAccessibleDescription('已取消');
    await user.click(workItem);
    expect(within(activity).getByRole('heading', { name: '运行命令' })).toHaveAccessibleDescription('已取消');
    expect(within(activity).queryByRole('button', { name: '重试失败步骤' })).not.toBeInTheDocument();
  });

  it('shows a readable MCP tool name in the step detail instead of its internal alias', async () => {
    const stepID = 's1234567';
    const alias = 'morde_mcp_k1234567_abcdef123456';
    const runningTask = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool' as const, status: 'running' as const,
        title: 'Run cloud dsh MCP tool: lookup', summary: '', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    const read = vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID,
      event_sequence: 3, tool_name: alias, detail_state: 'available', object: 'Synthetic', input: '参数已省略',
      result: '完成', truncated: false });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：使用 MCP 工具' }));
    await waitFor(() => expect(read).toHaveBeenCalledWith(task.id, stepID, expect.any(AbortSignal)));
    expect(within(activity).getByRole('heading', { name: '使用 MCP 工具' })).toBeInTheDocument();
    expect(activity).not.toHaveTextContent('lookup');
    expect(within(activity).getByText('Synthetic')).toBeInTheDocument();
    expect(within(activity).queryByText('完成')).not.toBeInTheDocument();
    expect(activity).not.toHaveTextContent(alias);
  });

  it.each([
    ['succeeded', 'succeeded', 'a'.repeat(64), true],
    ['failed', 'failed', 'b'.repeat(64), true],
    ['unknown', 'succeeded', 'c'.repeat(64), false],
    ['succeeded', 'failed', 'd'.repeat(64), false],
    ['succeeded', 'succeeded', 'not-a-sha256', false],
  ] as const)('retains only safe expired evidence for %s with %s receipt', async (status, evidenceStatus, digest, showDigest) => {
    const stepID = 's1234567';
    const current: Task = { ...task, status: 'completed', event_sequence: 3, steps: [{
      id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status,
      title: 'Run cloud dsh tool: shell_exec', summary: '', summary_truncated: false,
      detail_state: 'expired', created_at: timestamp,
    }] };
    const secret = 'FORBIDDEN-EXPIRED-CONTENT';
    const response = { task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec',
      detail_state: 'expired' as const, object: secret, input: secret, result: secret, truncated: true,
      execution: { duration_ms: 2275, location: secret, parameters: secret, command: secret,
        working_directory: secret, stdout: secret, stderr: secret, exit_code: 42 },
      tool_evidence: { call_id: secret, task_revision: 1, attempt: 1, status: evidenceStatus,
        request_sha256: 'e'.repeat(64), model_usage: null,
        receipt: { source: 'host' as const, operation_id: secret, result_sha256: digest, raw_body: secret } },
      content_evidence: { sha256: 'f'.repeat(64), preview: secret, truncated: false },
      source_locations: [{ id: secret, kind: 'workspace_file' as const, workspace_id: 'w1234567',
        path: secret, state: 'immutable_workspace_revision' as const, line: 1, revision: 1,
        manifest_sha256: 'f'.repeat(64), content_sha256: 'f'.repeat(64) }],
    };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(current));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(response);
    const user = userEvent.setup();
    const { client } = renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    expect(await within(activity).findByText('详情已过期。')).toBeInTheDocument();
    await user.click(within(activity).getByText('查看执行依据'));
    expect(within(activity).getByText('耗时').parentElement).toHaveTextContent('2275 毫秒');
    if (showDigest) expect(within(activity).getByText(digest)).toBeVisible();
    else expect(activity).not.toHaveTextContent(digest);
    expect(activity).not.toHaveTextContent(secret);
    expect(within(activity).queryByText('退出码')).not.toBeInTheDocument();
    const cached = JSON.stringify(client.getQueryCache().findAll({ queryKey: ['task-step-detail'] }).map((query) => query.state.data));
    expect(cached).not.toContain(secret);
  });

  it.each(['restricted', 'not_recorded'] as const)('clears prior and unexpected data when a detail becomes %s', async (state) => {
    const stepID = 's1234567';
    const current: Task = { ...task, status: 'completed', event_sequence: 3, steps: [{
      id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
      title: 'Run cloud dsh tool: shell_exec', summary: '', summary_truncated: false, created_at: timestamp,
    }] };
    const oldSecret = 'FORBIDDEN-OLD-CONTENT';
    const secret = 'FORBIDDEN-RESTRICTED-CONTENT';
    const available = { task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: oldSecret, input: oldSecret, result: oldSecret, truncated: false,
      execution: { stdout: oldSecret } };
    const blocked = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: secret,
      detail_state: state, object: secret, input: secret, result: secret, truncated: false,
      execution: { duration_ms: 2275, stdout: secret },
      tool_evidence: { call_id: secret, task_revision: 1, attempt: 1, status: 'succeeded' as const,
        request_sha256: 'e'.repeat(64), model_usage: null,
        receipt: { source: 'host' as const, operation_id: secret, result_sha256: 'a'.repeat(64), raw_body: secret } },
      content_evidence: { sha256: 'f'.repeat(64), preview: secret, truncated: false },
      source_locations: [{ id: secret, kind: 'workspace_file' as const, workspace_id: 'w1234567', path: secret,
        state: 'immutable_workspace_revision' as const, line: 1, revision: 1,
        manifest_sha256: 'f'.repeat(64), content_sha256: 'f'.repeat(64) }],
    };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(current));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValueOnce(available).mockResolvedValue(blocked);
    const user = userEvent.setup();
    const { client } = renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    await waitFor(() => expect(activity).toHaveTextContent(oldSecret));
    await act(async () => { await client.invalidateQueries({ queryKey: ['task-step-detail'] }); });
    expect(await within(activity).findByText(state === 'restricted' ? '没有权限查看详情。' : '详情未记录。')).toBeInTheDocument();
    expect(activity).not.toHaveTextContent(oldSecret);
    expect(activity).not.toHaveTextContent(secret);
    expect(activity).not.toHaveTextContent('2275');
    expect(activity).not.toHaveTextContent('a'.repeat(64));
    const cached = JSON.stringify(client.getQueryCache().findAll({ queryKey: ['task-step-detail'] }).map((query) => query.state.data));
    expect(cached).not.toContain(oldSecret);
    expect(cached).not.toContain(secret);
    expect(cached).not.toContain('a'.repeat(64));
  });

  it.each([
    ['succeeded', 'succeeded', true],
    ['failed', 'failed', true],
    ['unknown', 'succeeded', false],
  ] as const)('keeps available %s tool evidence scoped to its confirmed result', async (status, evidenceStatus, showDigest) => {
    const stepID = 's1234567';
    const digest = 'a'.repeat(64);
    const current: Task = { ...task, status: 'completed', event_sequence: 3, steps: [{
      id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status,
      title: 'Run cloud dsh tool: shell_exec', summary: '', summary_truncated: false, created_at: timestamp,
    }] };
    const response = { task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { duration_ms: 143, stdout: 'CONFIRMED-OUTPUT' },
      tool_evidence: { call_id: 'fixture', task_revision: 1, attempt: 1, status: evidenceStatus,
        request_sha256: 'e'.repeat(64), model_usage: null,
        receipt: { source: 'host' as const, operation_id: 'fixture', result_sha256: digest } } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(current));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(response);
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    await user.click(await within(activity).findByText('查看执行依据'));
    expect(within(activity).getByText('耗时').parentElement).toHaveTextContent('143 毫秒');
    if (showDigest) expect(within(activity).getByText(digest)).toBeVisible();
    else expect(activity).not.toHaveTextContent(digest);
    if (status === 'unknown') expect(activity).not.toHaveTextContent('CONFIRMED-OUTPUT');
    else expect(activity).toHaveTextContent('CONFIRMED-OUTPUT');
  });

  it('clears previously loaded content when the same step expires', async () => {
    const stepID = 's1234567';
    const current: Task = { ...task, status: 'completed', event_sequence: 3, steps: [{
      id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
      title: 'Run cloud dsh tool: shell_exec', summary: '', summary_truncated: false, created_at: timestamp,
    }] };
    const oldSecret = 'EXPIRED-OLD-CONTENT';
    const digest = 'a'.repeat(64);
    const available = { task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: oldSecret, input: oldSecret, result: oldSecret, truncated: false,
      execution: { stdout: oldSecret } };
    const expired = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'expired' as const, object: null, input: null, result: null, truncated: false,
      execution: { duration_ms: 143 },
      tool_evidence: { call_id: 'fixture', task_revision: 1, attempt: 1, status: 'succeeded' as const,
        request_sha256: 'e'.repeat(64), model_usage: null,
        receipt: { source: 'host' as const, operation_id: 'fixture', result_sha256: digest } } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(current));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValueOnce(available).mockResolvedValue(expired);
    const user = userEvent.setup();
    const { client } = renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    await waitFor(() => expect(activity).toHaveTextContent(oldSecret));
    await act(async () => { await client.invalidateQueries({ queryKey: ['task-step-detail'] }); });
    expect(await within(activity).findByText('详情已过期。')).toBeInTheDocument();
    expect(activity).not.toHaveTextContent(oldSecret);
    await user.click(within(activity).getByText('查看执行依据'));
    expect(within(activity).getByText('耗时').parentElement).toHaveTextContent('143 毫秒');
    expect(within(activity).getByText(digest)).toBeVisible();
    const cached = JSON.stringify(client.getQueryCache().findAll({ queryKey: ['task-step-detail'] }).map((query) => query.state.data));
    expect(cached).not.toContain(oldSecret);
  });

  it.each([[0, true], [-1, false], [1.5, false]] as const)('only shows a valid expired duration %s', async (duration, valid) => {
    const stepID = 's1234567';
    const current: Task = { ...task, status: 'completed', event_sequence: 3, steps: [{
      id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'unknown',
      title: 'Run cloud dsh tool: shell_exec', summary: '', summary_truncated: false, detail_state: 'expired', created_at: timestamp,
    }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(current));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'shell_exec', detail_state: 'expired', object: null, input: null, result: null, truncated: false,
      execution: { duration_ms: duration } });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    expect(await within(activity).findByText('详情已过期。')).toBeInTheDocument();
    if (valid) {
      await user.click(within(activity).getByText('查看执行依据'));
      expect(within(activity).getByText('耗时').parentElement).toHaveTextContent('0 毫秒');
    } else expect(within(activity).queryByText('查看执行依据')).not.toBeInTheDocument();
  });

  it('shows authorized shell output and only reports known truncation counts', async () => {
    const stepID = 's1234567';
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    const response = { task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: 'shell_exec', input: null, result: '命令完成', truncated: false,
      execution: { location: '测试电脑', command: 'printf ok\nnext --token=syntheticsecret', working_directory: '/workspace/project',
        duration_ms: 2275, exit_code: 0, timed_out: false, stdout: '第一行\n第二行', stderr: '',
        stdout_truncated: true, stdout_runtime_truncated: true, stdout_detail_truncated: false,
        stderr_truncated: true, stderr_runtime_truncated: false, stderr_detail_truncated: true, stderr_omitted_bytes: 5 } };
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(response);
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));

    expect(await within(activity).findByText('标准输出')).toBeVisible();
    expect(within(activity).getByText('命令').parentElement?.textContent).toContain('printf ok\nnext --token=[已隐藏]');
    expect(within(activity).getByText('标准输出').parentElement?.textContent).toContain('第一行\n第二行');
    expect(within(activity).getByText('执行位置').parentElement).toHaveTextContent('测试电脑');
    expect(within(activity).getByText('工作目录').parentElement).toHaveTextContent('/workspace/project');
    expect(within(activity).getByText('退出码').parentElement).toHaveTextContent('0');
    expect(within(activity).queryByText('查看工具记录')).not.toBeInTheDocument();
    expect(within(activity).getByText('执行源头的标准输出已截断，后续输出没有进入任务结果。')).toBeInTheDocument();
    expect(activity).toHaveTextContent('已记录的错误输出详情受服务端保存上限限制，无法查看更长记录，省略 5 字节。');
    expect(within(activity).getByText('错误输出').parentElement).toHaveTextContent('（无输出）');
    expect(activity).not.toHaveTextContent('syntheticsecret');
  });

  it('does not infer the truncation source from legacy shell details', async () => {
    const stepID = 's1234567';
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({
      task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec', detail_state: 'available',
      object: 'shell_exec', input: null, result: '命令完成', truncated: false,
      execution: { stdout: '旧版输出', stdout_truncated: true },
    });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));

    await waitFor(() => expect(activity).toHaveTextContent('旧版记录标记了标准输出截断，但没有说明发生在执行源头还是详情保存阶段。'));
    expect(activity).not.toHaveTextContent('执行源头的标准输出已截断');
  });

  it('shows non-shell results without exposing technical parameters', async () => {
    const stepID = 's1234567';
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh MCP tool: morde_web_read', summary: '读取完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    const response = { task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'morde_web_read',
      detail_state: 'available' as const, object: '网页', input: null, result: '搜索完成', truncated: false,
      execution: { parameters: '{"query":"本地示例"}' } };
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(response);
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：读取网页' }));

    expect(await within(activity).findByText('搜索完成')).toBeVisible();
    expect(within(activity).queryByText('参数')).not.toBeInTheDocument();
    expect(within(activity).queryByText('查看工具记录')).not.toBeInTheDocument();
    expect(within(activity).queryByText('退出码')).not.toBeInTheDocument();
    expect(within(activity).queryByText('工作目录')).not.toBeInTheDocument();
  });

  it('shows a legacy search excerpt without exposing a technical record', async () => {
    const stepID = 's1234567';
    const preview = '页面标题与摘要。'.repeat(32) + 'https://example.test/article';
    const sha256 = 'a'.repeat(64);
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: morde_web_search', summary: '搜索完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_web_search', detail_state: 'available', object: '网页',
      input: 'Web request; raw query parameters and page contents are omitted.',
      result: 'The cloud dsh MCP tool completed and its result was saved.', truncated: false,
      content_evidence: { sha256, preview, truncated: true } });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：搜索网页' }));
    const excerpt = (await within(activity).findByText('网页摘录')).parentElement!;
    expect(excerpt.querySelector('details')).not.toHaveAttribute('open');
    expect(excerpt.querySelector('summary')).toHaveTextContent('页面标题与摘要');
    await user.click(within(excerpt).getByText('展开全文'));
    expect(within(excerpt).getByText(preview)).toBeVisible();
    expect(within(activity).getByText('网页摘录已截短。')).toBeVisible();
    expect(activity).not.toHaveTextContent(/raw query parameters|result was saved/u);
    expect(within(activity).queryByText('查看工具记录')).not.toBeInTheDocument();
    expect(within(activity).queryByText(sha256)).not.toBeInTheDocument();
    expect(within(activity).queryByRole('link', { name: /example\.test/u })).not.toBeInTheDocument();
  });

  it('shows recorded search snippets in the sidebar without external links or a tool record', async () => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh MCP tool: morde_web_search', summary: '搜索完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_web_search', detail_state: 'available', object: 'morde_web_search', input: 'News search: 微信 Linux (time range: week).',
      result: 'The cloud dsh MCP tool completed and its result was saved.', truncated: false,
      content_evidence: { sha256: 'a'.repeat(64), truncated: true, preview: [
        'Title: 微信官方下载', 'Description: Official page', 'URL: https://example.test/download?platform=linux', '',
        'Title: 重复结果', 'Description: Duplicate', 'URL: https://example.test/download?platform=linux', '',
        'Title: 安装说明', 'Description: Guide', 'URL: https://guide.example.test/install', '',
        'Title: 不安全地址', 'Description: Bad', 'URL: javascript:alert(1)', '',
        'Title: 没有摘要的来源', 'Description:', 'URL: https://empty.example.test/', '',
        'Title: 未完整记录的地址', 'Description: Partial', 'URL: https://example.test/part',
      ].join('\n') } });
    const openSearchResult = vi.fn().mockResolvedValue(undefined);
    (window as Window & { morde?: unknown }).morde = { openSearchResult };
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：搜索网页' }));
    expect(await within(activity).findByText('微信 Linux')).toBeVisible();
    expect(within(activity).getByText('搜索结果')).toBeVisible();
    expect(within(activity).queryByText('搜索关键词')).not.toBeInTheDocument();
    const first = within(activity).getByText('微信官方下载').closest('summary')!;
    const second = within(activity).getByText('安装说明').closest('summary')!;
    expect(within(activity).getByText('Official page')).not.toBeVisible();
    expect(within(activity).queryByText('重复结果')).not.toBeInTheDocument();
    expect(within(activity).queryByText('未完整记录的地址')).not.toBeInTheDocument();
    expect(within(activity).getByText('记录已截断，可能还有更多结果。')).toBeVisible();
    expect(within(activity).queryByText(/已阅读|已核实|参考了/)).not.toBeInTheDocument();
    await user.click(first);
    expect(within(activity).getByText('Official page')).toBeVisible();
    expect(openSearchResult).not.toHaveBeenCalled();
    await user.click(second);
    expect(within(activity).getByText('Guide')).toBeVisible();
    await user.click(within(activity).getByText('不安全地址').closest('summary')!);
    expect(within(activity).getByText('Bad')).toBeVisible();
    await user.click(within(activity).getByText('没有摘要的来源').closest('summary')!);
    expect(within(activity).getByText('未记录摘要。')).toBeVisible();
    expect(within(activity).queryByRole('link')).not.toBeInTheDocument();
    expect(within(activity).queryByText('搜索摘要')).not.toBeInTheDocument();
    expect(within(activity).queryByText('查看工具记录')).not.toBeInTheDocument();
    expect(openSearchResult).not.toHaveBeenCalled();
    delete (window as Window & { morde?: unknown }).morde;
  });

  it('keeps a web page excerpt visible without a tool-record disclosure', async () => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh MCP tool: morde_web_read', summary: '网页读取完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_web_read', detail_state: 'available', object: 'https://example.test/article',
      input: 'Web request; raw query parameters and page contents are omitted.',
      result: 'The cloud dsh MCP tool completed and its result was saved.', truncated: false,
      content_evidence: { sha256: 'a'.repeat(64), preview: '网页中的实际内容。', truncated: false } });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：读取网页' }));

    expect(await within(activity).findByText('网页中的实际内容。')).toBeVisible();
    expect(within(activity).getByText('https://example.test/article')).toBeVisible();
    expect(within(activity).queryByText('查看工具记录')).not.toBeInTheDocument();
    expect(within(activity).queryByText('a'.repeat(64))).not.toBeInTheDocument();
  });

  it('shows an HTTPS web request address without claiming that it is a verified source', async () => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: morde_web_read', summary: '网页读取完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_web_read', detail_state: 'available', object: '网页', input: null, result: '读取完成', truncated: false,
      source_locations: [
        { id: 'source-https', kind: 'public_web_page', uri: 'https://example.test/article',
          state: 'requested_uri_only', content_sha256: 'a'.repeat(64) },
        { id: 'source-script', kind: 'public_web_page', uri: 'javascript:alert(1)',
          state: 'requested_uri_only', content_sha256: 'b'.repeat(64) },
      ] });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：读取网页' }));
    await user.click(within(activity).getByText('查看记录的位置'));

    const requestLink = within(activity).getByRole('link', { name: 'https://example.test/article' });
    expect(requestLink).toHaveAttribute('href', 'https://example.test/article');
    expect(requestLink).toHaveAttribute('rel', 'noopener noreferrer');
    expect(within(activity).getAllByText('网页请求地址（未核实最终来源）')).toHaveLength(2);
    expect(within(activity).getAllByText('这是工具提交的 HTTPS 请求地址，不代表页面最终跳转地址或内容已独立核实。')).toHaveLength(2);
    expect(within(activity).getByText('请求地址暂不可显示。')).toBeInTheDocument();
    expect(within(activity).queryByRole('link', { name: 'javascript:alert(1)' })).not.toBeInTheDocument();
  });

  it('does not show an empty source list', async () => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: morde_web_read', summary: '网页读取完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_web_read', detail_state: 'available', object: '网页', input: null, result: '读取完成', truncated: false,
      source_locations: [] });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：读取网页' }));
    expect(within(activity).queryByText('查看记录的位置')).not.toBeInTheDocument();
  });

  it('fails closed for an unknown source type', async () => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: morde_web_read', summary: '网页读取完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_web_read', detail_state: 'available', object: '网页', input: null, result: '读取完成', truncated: false,
      source_locations: [{ id: 'source-unknown', kind: 'future_source_type', uri: 'javascript:should-not-render',
        state: 'requested_uri_only', content_sha256: 'c'.repeat(64) } as unknown as components['schemas']['TaskStepSourceLocation']] });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：读取网页' }));
    await user.click(within(activity).getByText('查看记录的位置'));
    expect(within(activity).getByText('该来源位置类型暂不支持展示。')).toBeInTheDocument();
    expect(within(activity).queryByText('javascript:should-not-render')).not.toBeInTheDocument();
    expect(within(activity).queryByRole('link')).not.toBeInTheDocument();
  });

  it('shows an authorized workspace path, match line, and recorded revision without claiming citation verification', async () => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: morde_workspace_search', summary: '文件搜索完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_workspace_search', detail_state: 'available', object: '项目文件', input: '核心业务', result: '匹配完成', truncated: false,
      source_locations: [{ id: 'workspace-match', kind: 'workspace_search_match', workspace_id: 'w1234567',
        path: 'docs/业务流程.md', line: 42, revision: 13, manifest_sha256: 'd'.repeat(64),
        state: 'immutable_workspace_revision', content_sha256: 'e'.repeat(64) }] });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：搜索工作区文件' }));
    await user.click(within(activity).getByText('查看记录的位置'));

    expect(within(activity).getByText('工作区匹配位置')).toBeInTheDocument();
    expect(within(activity).getByText('docs/业务流程.md:42')).toBeInTheDocument();
    expect(within(activity).getByText('工作区修订 13')).toBeInTheDocument();
    expect(within(activity).getByText('这是已授权读取记录中的位置，不代表回答内容已由该文件独立核实。')).toBeInTheDocument();
    expect(within(activity).queryByText('d'.repeat(64))).not.toBeInTheDocument();
  });

  it('fails closed for unsafe workspace paths and omits invalid line and revision values', async () => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', finished_at: timestamp, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: morde_workspace_search', summary: '文件搜索完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_workspace_search', detail_state: 'available', object: '项目文件', input: '核心业务', result: '匹配完成', truncated: false,
      source_locations: [
        { id: 'unsafe-workspace-match', kind: 'workspace_search_match', workspace_id: 'w1234567',
          path: '../private/secret.md', line: 88, revision: 21, manifest_sha256: 'f'.repeat(64),
          state: 'immutable_workspace_revision', content_sha256: 'a'.repeat(64) },
        { id: 'invalid-location-numbers', kind: 'workspace_file', workspace_id: 'w1234567',
          path: 'docs/public.md', line: -1, revision: -1, manifest_sha256: 'b'.repeat(64),
          state: 'immutable_workspace_revision', content_sha256: 'c'.repeat(64) },
      ] });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：搜索工作区文件' }));
    await user.click(within(activity).getByText('查看记录的位置'));

    expect(within(activity).getByText('工作区位置暂不可用。')).toBeInTheDocument();
    expect(within(activity).queryByText('../private/secret.md:88')).not.toBeInTheDocument();
    expect(within(activity).getByText('docs/public.md')).toBeInTheDocument();
    expect(within(activity).queryByText('docs/public.md:-1')).not.toBeInTheDocument();
    expect(within(activity).queryByText('工作区修订 -1')).not.toBeInTheDocument();
    expect(within(activity).queryByText('f'.repeat(64))).not.toBeInTheDocument();
  });

  it('shows each result claim only the source locations linked to that claim', async () => {
    const firstClaim = '登录模块读取身份。';
    const secondClaim = '支付模块创建订单。';
    const result = `${firstClaim}${secondClaim}`;
    const resultBytes = new TextEncoder().encode(result);
    const splitByte = new TextEncoder().encode(firstClaim).length;
    const stepID = 's1234567';
    const revision = 3;
    const completedTask: Task = {
      ...task,
      status: 'completed',
      result,
      finished_at: timestamp,
      current_revision: revision,
      desired_revision: revision,
      event_sequence: 8,
      outcome: { version: 1, state: 'published', task_revision: revision, kind: 'final', message_id: reply.id },
      steps: [{ summary_truncated: false, id: stepID, sequence: 2, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run Hostless Workspace tool: morde_workspace_search', summary: '文件搜索完成', created_at: timestamp }],
      validation_detail: {
        task_revision: revision,
        event_sequence: 8,
        result_sha256: 'a'.repeat(64),
        claims: [
          { claim_id: 'claim-auth', start_byte: 0, end_byte: splitByte,
            evidence_refs: [{ kind: 'action', id: stepID, task_revision: revision, sequence: 2 }],
            source_location_state: 'mapped', source_location_ids: ['source-auth'] },
          { claim_id: 'claim-payment', start_byte: splitByte, end_byte: resultBytes.length,
            evidence_refs: [{ kind: 'result', id: stepID, task_revision: revision, sequence: 2 }],
            source_location_state: 'mapped', source_location_ids: ['source-payment'] },
        ],
        source_locations: [
          { id: 'source-auth', kind: 'workspace_file', workspace_id: 'w1234567', path: 'docs/auth.md',
            revision, state: 'immutable_workspace_revision', content_sha256: 'b'.repeat(64) },
          { id: 'source-payment', kind: 'workspace_file', workspace_id: 'w1234567', path: 'docs/payment.md',
            revision, state: 'immutable_workspace_revision', content_sha256: 'c'.repeat(64) },
        ],
      },
    };
    mockCommon({ conversations: [conversation], messages: [message, { ...reply, content: result }] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(completedTask);
    renderPage();

    const sourceLink = await screen.findByText('查看来源', { selector: 'summary' });
    await userEvent.setup().click(sourceLink);
    const sourceSection = screen.getByRole('region', { name: '结论与来源位置' });
    const claims = Array.from(sourceSection.querySelectorAll(':scope > ol > li'));
    expect(claims).toHaveLength(2);
    expect(claims[0]).toHaveTextContent(firstClaim);
    expect(claims[0]).toHaveTextContent('docs/auth.md');
    expect(claims[0]).not.toHaveTextContent('docs/payment.md');
    expect(claims[1]).toHaveTextContent(secondClaim);
    expect(claims[1]).toHaveTextContent('docs/payment.md');
    expect(claims[1]).not.toHaveTextContent('docs/auth.md');
  });

  it('does not show web result evidence for an unconfirmed step', async () => {
    const stepID = 's1234567';
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'unknown',
        title: 'Run cloud dsh tool: morde_web_search', summary: '结果尚未确认', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 3,
      tool_name: 'morde_web_search', detail_state: 'available', object: '网页', input: '本地查询', result: null, truncated: false,
      content_evidence: { sha256: 'a'.repeat(64), preview: '不应展示的合成网页内容', truncated: false } });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：搜索网页' }));

    expect(within(activity).getByRole('heading', { level: 3 })).toHaveAccessibleDescription('状态待确认');
    expect(within(activity).queryByText('网页摘录')).not.toBeInTheDocument();
    expect(within(activity).queryByText('不应展示的合成网页内容')).not.toBeInTheDocument();
  });

  it('shows unavailable shell evidence without inventing execution results', async () => {
    const stepID = 's1234567';
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'running',
        title: 'Run cloud dsh tool: shell_exec', summary: '', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    const response = { task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false };
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(response);
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));

    expect(await within(activity).findByText('执行详情未记录或不可用。')).toBeInTheDocument();
    expect(within(activity).queryByText('退出码')).not.toBeInTheDocument();
    expect(within(activity).queryByText('标准输出')).not.toBeInTheDocument();
  });

  it('previews authorized output and expands the full bounded record without another request', async () => {
    const stepID = 's1234567';
    const runningTask: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    const response = { task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: 'x'.repeat(8_193), stdout_truncated: false } };
    const readDetail = vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(response);
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));

    const disclosure = await within(activity).findByText('查看完整已记录输出');
    expect(disclosure.closest('details')).not.toHaveAttribute('open');
    expect(within(activity).getByText('标准输出').parentElement?.textContent).toContain('x'.repeat(2_000));
    expect(within(activity).getByText('标准输出').parentElement?.textContent).not.toContain('x'.repeat(8_193));
    expect(within(activity).queryByText('退出码')).not.toBeInTheDocument();
    expect(within(activity).queryByText('是否超时')).not.toBeInTheDocument();
    await user.click(disclosure);
    await waitFor(() => expect(disclosure.closest('details')).toHaveAttribute('open'));
    expect(within(activity).getByText((content) => content === 'x'.repeat(8_193))).toBeInTheDocument();
    expect(readDetail).toHaveBeenCalledTimes(1);
  });

  it('reads complete redacted output lazily in UTF-8 byte pages and replaces the legacy prefix', async () => {
    const stepID = 's1234567';
    const fullOutput = `${'a'.repeat(16_383)}界${'b'.repeat(70_000)}\nSYNTHETIC_TAIL_MARKER`;
    const pages = taskStepOutputPages(fullOutput);
    const runningTask: Task = { ...task, status: 'completed', result: null, finished_at: timestamp, event_sequence: 4,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    const detail = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: 'Legacy bounded summary', stdout_total_bytes: new TextEncoder().encode(fullOutput).byteLength,
        stdout_detail_truncated: true } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(detail);
    const readPage = vi.spyOn(portalApi, 'taskStepOutputPage').mockImplementation(async (_taskID, _stepID, stream, offset) => {
      expect(stream).toBe('stdout');
      const page = pages.find((item) => item.offset === offset);
      if (!page) throw new Error(`unexpected offset ${offset}`);
      return page;
    });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    const disclosure = await within(activity).findByText('查看完整已记录输出');

    expect(activity.querySelector('.task-step-output p')).toHaveTextContent('Legacy bounded summary');
    expect(readPage).not.toHaveBeenCalled();
    expect(pages[0]?.next_offset).toBe(16_383);
    expect(pages.every((page) => page.state === 'complete' && new TextEncoder().encode(page.data).byteLength <= 16 * 1024)).toBe(true);

    await user.click(disclosure);
    await waitFor(() => expect(activity.querySelector('.task-step-output pre')?.textContent).toBe(fullOutput));
    expect(activity.querySelector('.task-step-output pre')).toBeInTheDocument();
    expect(within(activity).getByText(/已完整读取并保存/u)).toBeInTheDocument();
    expect(within(activity).queryByText(/详情受服务端保存上限/u)).not.toBeInTheDocument();
    expect(readPage).toHaveBeenCalledTimes(pages.length);
    expect(readPage.mock.calls.map((call) => call[3])).toEqual(pages.map((page) => page.offset));
  });

  it.each([
    ['source_truncated', '执行源头输出未完整结束'],
    ['capacity_truncated', '完整输出超过保存容量'],
    ['not_recorded', '完整输出未记录或已过期'],
  ] as const)('keeps the legacy summary and labels a %s full-output status', async (state, statusText) => {
    const stepID = 's1234567';
    const runningTask: Task = { ...task, status: 'completed', result: null, finished_at: timestamp, event_sequence: 4,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    const detail = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: 'Legacy bounded summary', stdout_total_bytes: 70_000, stdout_detail_truncated: true } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(runningTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(detail);
    const readPage = vi.spyOn(portalApi, 'taskStepOutputPage').mockResolvedValue({ stream: 'stdout', state,
      complete: false } as Awaited<ReturnType<typeof portalApi.taskStepOutputPage>>);
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    await user.click(await within(activity).findByText('查看完整已记录输出'));

    await waitFor(() => expect(activity.querySelector('.task-step-output')?.textContent).toContain(statusText));
    expect(activity.querySelector('.task-step-output')?.textContent).toContain('Legacy bounded summary');
    expect(within(activity).getByText(/详情受服务端保存上限/u)).toBeInTheDocument();
    expect(readPage).toHaveBeenCalledOnce();
    expect(within(activity).queryByText(/SYNTHETIC_TAIL_MARKER/u)).not.toBeInTheDocument();
  });

  it.each([
    ['still available', true],
    ['revoked', false],
  ] as const)('rechecks Task detail authorization after an output 404 (%s)', async (_caseName, remainsAvailable) => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', result: null, finished_at: timestamp, event_sequence: 4,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    const detail = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: 'Legacy bounded summary', stdout_total_bytes: 70_000, stdout_detail_truncated: true } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    const readDetail = vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValueOnce(detail);
    if (remainsAvailable) readDetail.mockResolvedValueOnce(detail);
    else readDetail.mockRejectedValueOnce(new ApiError({ message: 'not found', code: 'not_found', status: 404 }));
    const readPage = vi.spyOn(portalApi, 'taskStepOutputPage').mockRejectedValue(new ApiError({
      message: 'not found', code: 'not_found', status: 404,
    }));
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    await user.click(await within(activity).findByText('查看完整已记录输出'));

    await waitFor(() => expect(readDetail).toHaveBeenCalledTimes(2));
    expect(readPage).toHaveBeenCalledOnce();
    if (remainsAvailable) {
      expect(activity.querySelector('.task-step-output')?.textContent).toContain('Legacy bounded summary');
      expect(within(activity).getByText('完整输出未记录或无法访问。')).toBeInTheDocument();
      expect(within(activity).getByText(/详情受服务端保存上限/u)).toBeInTheDocument();
    } else {
      expect(await within(activity).findByText('详情不可访问或已删除。')).toBeInTheDocument();
      expect(activity.querySelector('.task-step-output')).toBeNull();
    }
  });

  it('discards partial output pages and offers retry when page metadata changes', async () => {
    const stepID = 's1234567';
    const fullOutput = `PAGE_PRIVATE_MARKER${'a'.repeat(70_000)}SYNTHETIC_TAIL_MARKER`;
    const pages = taskStepOutputPages(fullOutput);
    const completedTask: Task = { ...task, status: 'completed', result: null, finished_at: timestamp, event_sequence: 4,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    const detail = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: 'Legacy bounded summary', stdout_total_bytes: new TextEncoder().encode(fullOutput).byteLength,
        stdout_detail_truncated: true } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(detail);
    let corruptSecondPage = true;
    const readPage = vi.spyOn(portalApi, 'taskStepOutputPage').mockImplementation(async (_taskID, _stepID, _stream, offset) => {
      const page = pages.find((item) => item.offset === offset);
      if (!page) throw new Error(`unexpected offset ${offset}`);
      if (corruptSecondPage && offset === pages[1]?.offset) return { ...page, source_bytes: page.source_bytes + 1 };
      return page;
    });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    const disclosure = await within(activity).findByText('查看完整已记录输出');
    await user.click(disclosure);

    const retry = await within(activity).findByRole('button', { name: '重试读取完整输出' });
    expect(within(activity).getByRole('alert')).toHaveTextContent('读取失败');
    expect(activity.querySelector('.task-step-output p')).toHaveTextContent('Legacy bounded summary');
    expect(within(activity).queryByText(/PAGE_PRIVATE_MARKER|SYNTHETIC_TAIL_MARKER/u)).not.toBeInTheDocument();
    expect(readPage).toHaveBeenCalledTimes(2);

    corruptSecondPage = false;
    await user.click(retry);
    expect(await within(activity).findByText((content) => content === fullOutput)).toBeInTheDocument();
    expect(readPage).toHaveBeenCalledTimes(pages.length + 2);
  });

  it('aborts and clears an in-progress page read when the output disclosure closes', async () => {
    const stepID = 's1234567';
    const fullOutput = `PAGE_PRIVATE_MARKER${'a'.repeat(70_000)}SYNTHETIC_TAIL_MARKER`;
    const pages = taskStepOutputPages(fullOutput);
    const completedTask: Task = { ...task, status: 'completed', result: null, finished_at: timestamp, event_sequence: 4,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    const detail = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: 'Legacy bounded summary', stdout_total_bytes: new TextEncoder().encode(fullOutput).byteLength,
        stdout_detail_truncated: true } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(detail);
    const signals: AbortSignal[] = [];
    const readPage = vi.spyOn(portalApi, 'taskStepOutputPage').mockImplementation(async (_taskID, _stepID, _stream, offset,
      _actorID, _serviceID, signal) => {
      const page = pages.find((item) => item.offset === offset);
      if (!page) throw new Error(`unexpected offset ${offset}`);
      signals.push(signal!);
      if (offset === pages[0]?.offset) return page;
      return new Promise((_resolve, reject) => signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), { once: true }));
    });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    const disclosure = await within(activity).findByText('查看完整已记录输出');
    await user.click(disclosure);
    await waitFor(() => expect(readPage).toHaveBeenCalledTimes(2));
    expect(within(activity).queryByText(/PAGE_PRIVATE_MARKER|SYNTHETIC_TAIL_MARKER/u)).not.toBeInTheDocument();

    await user.click(disclosure);

    await waitFor(() => expect(signals[0]?.aborted).toBe(true));
    expect(activity.querySelector('.task-step-output pre')).toHaveTextContent('Legacy bounded summary');
    expect(activity.querySelector('.task-step-output pre')).not.toHaveTextContent('PAGE_PRIVATE_MARKER');
  });

  it('clears loaded full output when periodic Task authorization revalidation is revoked', async () => {
    const stepID = 's1234567';
    const fullOutput = `${'safe output '.repeat(6_000)}SYNTHETIC_TAIL_MARKER`;
    const pages = taskStepOutputPages(fullOutput);
    const completedTask: Task = { ...task, status: 'completed', result: null, finished_at: timestamp, event_sequence: 4,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    const detail = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: 'Legacy bounded summary', stdout_total_bytes: new TextEncoder().encode(fullOutput).byteLength,
        stdout_detail_truncated: true } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    const readDetail = vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValueOnce(detail)
      .mockRejectedValueOnce(new ApiError({ message: 'not found', code: 'not_found', status: 404 }));
    let revalidateAuthorization: (() => void) | null = null;
    const originalSetInterval = window.setInterval.bind(window);
    vi.spyOn(window, 'setInterval').mockImplementation(((handler: TimerHandler, timeout?: number, ...args: number[]) => {
      if (timeout === 30_000 && typeof handler === 'function') {
        revalidateAuthorization = () => handler(...args);
        return 900_001;
      }
      return originalSetInterval(handler, timeout, ...args);
    }) as typeof window.setInterval);
    vi.spyOn(portalApi, 'taskStepOutputPage').mockImplementation(async (_taskID, _stepID, _stream, offset) => {
      const page = pages.find((item) => item.offset === offset);
      if (!page) throw new Error(`unexpected offset ${offset}`);
      return page;
    });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    await user.click(await within(activity).findByText('查看完整已记录输出'));
    await waitFor(() => expect(activity.querySelector('.task-step-output pre')?.textContent).toBe(fullOutput));

    expect(revalidateAuthorization).not.toBeNull();
    await act(async () => { revalidateAuthorization?.(); await Promise.resolve(); });
    await waitFor(() => expect(readDetail).toHaveBeenCalledTimes(2));
    expect(await within(activity).findByText('详情不可访问或已删除。')).toBeInTheDocument();
    expect(activity.querySelector('.task-step-output pre')?.textContent).not.toBe(fullOutput);
  });

  it('clears loaded output on account-key remount and only reloads with the new identity', async () => {
    const stepID = 's1234567';
    const fullOutput = `ACCOUNT_PRIVATE_MARKER${'a'.repeat(70_000)}SYNTHETIC_TAIL_MARKER`;
    const pages = taskStepOutputPages(fullOutput);
    const completedTask: Task = { ...task, status: 'completed', result: null, finished_at: timestamp, event_sequence: 4,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '命令完成', created_at: timestamp }] };
    const detail = { task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: 'Legacy bounded summary', stdout_total_bytes: new TextEncoder().encode(fullOutput).byteLength,
        stdout_detail_truncated: true } };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue(detail);
    const readPage = vi.spyOn(portalApi, 'taskStepOutputPage').mockImplementation(async (_taskID, _stepID, _stream, offset,
      actorID) => {
      expect(actorID).toBe(authUser.id);
      const page = pages.find((item) => item.offset === offset);
      if (!page) throw new Error(`unexpected offset ${offset}`);
      return page;
    });
    const user = userEvent.setup();
    const rendered = renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    await user.click(await within(activity).findByText('查看完整已记录输出'));
    await waitFor(() => expect(activity.querySelector('.task-step-output pre')?.textContent).toBe(fullOutput));
    const originalPageCallCount = readPage.mock.calls.length;

    authUser.id = 'u7654321';
    rendered.rerender(<QueryClientProvider client={rendered.client}><ToastProvider><ToastNoticeCenter />
      <MemoryRouter initialEntries={[{ pathname: '/assistant' }]}><Assistant key={authUser.id} /></MemoryRouter>
    </ToastProvider></QueryClientProvider>);

    const updatedActivity = await findTaskActivity(task.id);
    await waitFor(() => expect(updatedActivity.querySelector('.task-step-output pre')?.textContent).not.toBe(fullOutput));
    expect(readPage).toHaveBeenCalledTimes(originalPageCallCount);
    expect(document.body.textContent).not.toContain('ACCOUNT_PRIVATE_MARKER');
    expect(document.body.textContent).not.toContain('SYNTHETIC_TAIL_MARKER');

    await user.click(within(updatedActivity).getByRole('button', { name: '查看工作项：运行命令' }));
    await waitFor(() => expect(updatedActivity.querySelector('.task-step-output')?.textContent).toContain('Legacy bounded summary'));
    await user.click(await within(updatedActivity).findByText('查看完整已记录输出'));
    await waitFor(() => expect(updatedActivity.querySelector('.task-step-output pre')?.textContent).toBe(fullOutput));
    expect(readPage).toHaveBeenCalledTimes(originalPageCallCount * 2);
    expect(readPage.mock.calls.slice(originalPageCallCount).every((call) => call[4] === 'u7654321')).toBe(true);
  });

  it('hides output for unknown or cancelled steps even when detail is authorized', async () => {
    const unknownStepID = 's1234567';
    const cancelledStepID = 's2345678';
    const taskWithUnconfirmedSteps: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [
        { summary_truncated: false, id: unknownStepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'unknown',
          title: '未知状态输出', summary: '', created_at: timestamp },
        { summary_truncated: false, id: cancelledStepID, sequence: 2, attempt: 1, retryable: false, kind: 'tool', status: 'cancelled',
          title: '已取消输出', summary: '', created_at: timestamp },
      ] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(taskWithUnconfirmedSteps));
    const read = vi.spyOn(portalApi, 'taskStepDetail').mockImplementation(async (_taskID, stepID) => ({
      task_id: task.id, step_id: stepID, event_sequence: 3, tool_name: 'shell_exec',
      detail_state: 'available' as const, object: null, input: null, result: null, truncated: false,
      execution: { stdout: stepID === unknownStepID ? 'unknown-private-output' : 'cancelled-private-output', exit_code: 0, timed_out: true },
    }));
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);

    await user.click(activity.querySelector<HTMLElement>(`[data-task-step-id="${unknownStepID}"]`)!);
    await waitFor(() => expect(read).toHaveBeenCalledWith(task.id, unknownStepID, expect.any(AbortSignal)));
    await within(activity).findByText('执行详情未记录或不可用。');
    expect(within(activity).getByRole('heading', { level: 3 })).toHaveAccessibleDescription('状态待确认');
    expect(within(activity).queryByText('unknown-private-output')).not.toBeInTheDocument();
    expect(within(activity).queryByText('查看完整已记录输出')).not.toBeInTheDocument();
    expect(within(activity).queryByText('退出码')).not.toBeInTheDocument();
    expect(within(activity).queryByText('执行已超时。')).not.toBeInTheDocument();

    await user.click(within(activity).getByRole('button', { name: '返回工作项' }));
    await user.click(activity.querySelector<HTMLElement>(`[data-task-step-id="${cancelledStepID}"]`)!);
    await waitFor(() => expect(read).toHaveBeenCalledWith(task.id, cancelledStepID, expect.any(AbortSignal)));
    await within(activity).findByText('执行详情未记录或不可用。');
    expect(within(activity).getByRole('heading', { level: 3 })).toHaveAccessibleDescription('已取消');
    expect(within(activity).queryByText('cancelled-private-output')).not.toBeInTheDocument();
    expect(within(activity).queryByText('查看完整已记录输出')).not.toBeInTheDocument();
    expect(within(activity).queryByText('退出码')).not.toBeInTheDocument();
    expect(within(activity).queryByText('执行已超时。')).not.toBeInTheDocument();

  });

  it('caps expanded output at 64 KiB per stream', async () => {
    const stepID = 's1234567';
    const completedTask: Task = { ...task, status: 'completed', result: null, finished_at: timestamp, event_sequence: 4,
      steps: [{ summary_truncated: false, id: stepID, sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: shell_exec', summary: '完成', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(taskWithStepEvidence(completedTask));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({
      task_id: task.id, step_id: stepID, event_sequence: 4, tool_name: 'shell_exec',
      detail_state: 'available', object: null, input: null, result: null, truncated: false,
      execution: { stdout: '界'.repeat(22_000) },
    });
    const user = userEvent.setup();
    renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：运行命令' }));
    const disclosure = await within(activity).findByText('查看完整已记录输出');
    await user.click(disclosure);

    await waitFor(() => expect(disclosure.closest('details')).toHaveAttribute('open'));
    const fullOutput = activity.querySelector('pre');
    expect(fullOutput).not.toBeNull();
    expect(new TextEncoder().encode(fullOutput?.textContent ?? '').byteLength).toBeLessThanOrEqual(64 * 1024);
    expect(await within(activity).findByText('已记录的标准输出超过客户端 64 KiB 显示上限，本页内容已截断。')).toBeInTheDocument();
  });

  it('keeps failed work-item details visible without a mechanical step retry', async () => {
    const stepID = 's1234567';
    const failedStep: Task['steps'][number] = {
      summary_truncated: false,
      id: stepID, sequence: 1, attempt: 1, retry_of_step_id: null, retryable: true,
      failure_reason: 'connector_rate_limited', retry_after_at: new Date(Date.now() - 60_000).toISOString(),
      kind: 'tool', status: 'failed', title: 'Run cloud dsh MCP tool: lookup',
      summary: 'The connector rate limited this attempt; it was not retried.', created_at: timestamp,
      task_revision: 1, tool_name: 'mcp_call', phase: 'execute', detail_state: 'not_recorded',
    };
    const failedTask: Task = { ...task, status: 'failed', result: 'The selected connector rate limited this attempt.',
      finished_at: timestamp, event_sequence: 4, current_revision: 1, desired_revision: 1, steps: [failedStep], step_count: 1 };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 4,
      tool_name: 'mcp_call', detail_state: 'restricted', object: null, input: null, result: null, truncated: false });
    const retry = vi.spyOn(portalApi, 'retryTaskStep');
    renderPage();

    expect(await screen.findByRole('article', { name: '你的消息' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /重试步骤/u })).not.toBeInTheDocument();
    const activity = await findTaskActivity(task.id);
    const workItem = within(activity).getByRole('button', { name: '查看工作项：使用 MCP 工具' });
    expect(workItem).toHaveTextContent('失败');
    await userEvent.setup().click(workItem);
    expect(await within(activity).findByText(/原因：工具请求过于频繁，服务提示最早可在/u)).toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /重试/u })).not.toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it('does not expose a connector retry before its Retry-After window', async () => {
    const stepID = 's1234567';
    const delayed: Task['steps'][number] = {
      summary_truncated: false,
      id: stepID, sequence: 1, attempt: 1, retry_of_step_id: null, retryable: false,
      failure_reason: 'connector_rate_limited', retry_after_at: new Date(Date.now() + 60_000).toISOString(),
      kind: 'tool', status: 'failed', title: 'Run cloud dsh MCP tool: lookup', summary: 'Rate limited',
      created_at: timestamp, task_revision: 1, tool_name: 'mcp_call', phase: 'execute', detail_state: 'not_recorded',
    };
    const failedTask: Task = { ...task, status: 'failed', result: 'The selected connector rate limited this attempt.',
      finished_at: timestamp, event_sequence: 4, current_revision: 1, desired_revision: 1, steps: [delayed], step_count: 1 };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 4,
      tool_name: 'mcp_call', detail_state: 'restricted', object: null, input: null, result: null, truncated: false });
    const retry = vi.spyOn(portalApi, 'retryTaskStep');
    renderPage();

    const activity = await findTaskActivity(task.id);
    const workItem = within(activity).getByRole('button', { name: '查看工作项：使用 MCP 工具' });
    expect(workItem).toHaveTextContent('失败');
    await userEvent.setup().click(workItem);
    expect(await within(activity).findByText(/原因：工具请求过于频繁，服务提示最早可在/u)).toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /重试/u })).not.toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it('keeps unknown-side-effect steps non-retryable', async () => {
    const stepID = 's1234567';
    const unknownStep: Task['steps'][number] = {
      summary_truncated: false,
      id: stepID, sequence: 1, attempt: 1, retry_of_step_id: null, retryable: false,
      failure_reason: 'side_effect_unknown', kind: 'tool', status: 'failed', title: 'Review connector result',
      summary: 'The connector operation result could not be confirmed.', created_at: timestamp,
      task_revision: 1, tool_name: 'mcp_call', phase: 'execute', detail_state: 'not_recorded',
    };
    const failedTask: Task = { ...task, status: 'failed', result: null, finished_at: timestamp, event_sequence: 4,
      current_revision: 1, desired_revision: 1, steps: [unknownStep], step_count: 1 };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 4,
      tool_name: 'mcp_call', detail_state: 'restricted', object: null, input: null, result: null, truncated: false });
    const retry = vi.spyOn(portalApi, 'retryTaskStep');
    renderPage();

    const activity = await findTaskActivity(task.id);
    const workItem = within(activity).getByRole('button', { name: /核对连接器结果/u });
    expect(workItem).toHaveTextContent('失败');
    await userEvent.setup().click(workItem);
    expect(await within(activity).findByText(/原因：执行结果尚未确认，暂不提供重试/u)).toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /重试/u })).not.toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it.each([
    ['unknown side effect', { failure_reason: 'side_effect_unknown' }, {}],
    ['missing current revision', {}, { current_revision: undefined }],
    ['missing desired revision', {}, { desired_revision: undefined }],
    ['new desired revision', {}, { desired_revision: 2 }],
    ['future retry window', { retry_after_at: new Date(Date.now() + 60_000).toISOString() }, {}],
    ['invalid retry window', { retry_after_at: 'invalid' }, {}],
    ['missing retry window', { retry_after_at: undefined }, {}],
    ['invalid attempt', { attempt: 0 }, {}],
  ])('does not offer a retry when %s contradicts the persisted safety evidence', async (_case, stepChanges, taskChanges) => {
    const stepID = 's1234567';
    const failedStep: Task['steps'][number] = {
      summary_truncated: false,
      id: stepID, sequence: 1, attempt: 1, retryable: true, failure_reason: 'connector_rate_limited',
      retry_after_at: new Date(Date.now() - 60_000).toISOString(), kind: 'tool', status: 'failed',
      title: 'Run cloud dsh MCP tool: lookup', summary: 'Rate limited', created_at: timestamp,
      task_revision: 1, tool_name: 'mcp_call', phase: 'execute', detail_state: 'not_recorded',
      ...stepChanges,
    } as Task['steps'][number];
    const failedTask: Task = { ...task, status: 'failed', result: null, finished_at: timestamp, event_sequence: 4,
      current_revision: 1, desired_revision: 1, steps: [failedStep], step_count: 1, ...taskChanges };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    const retry = vi.spyOn(portalApi, 'retryTaskStep');
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('button', { name: /重试/u })).not.toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it.each([
    ['not_dispatched', '工具操作还没有开始。'],
    ['authorization_changed', '执行期间授权状态发生变化；请核对权限和操作状态后再继续。'],
    ['resource_changed', '目标资源状态发生变化；请先核对当前状态，再决定下一步。'],
    ['tool_execution_failed', '工具执行已确认失败。'],
  ] as const)('shows the recorded %s failure in Task Dynamics without a retry control', async (failureReason, explanation) => {
    const stepID = 's1234567';
    const failedStep: Task['steps'][number] = {
      summary_truncated: false,
      id: stepID, sequence: 1, attempt: 1, retry_of_step_id: null,
      retryable: failureReason === 'not_dispatched', failure_reason: failureReason,
      kind: 'tool', status: 'failed', title: 'Run cloud dsh MCP tool: lookup',
      summary: 'The operation did not complete.', created_at: timestamp,
      task_revision: 1, tool_name: 'mcp_call', phase: 'execute', detail_state: 'not_recorded',
    };
    const failedTask: Task = { ...task, status: failureReason === 'not_dispatched' ? 'completed' : 'failed', result: null, finished_at: timestamp, event_sequence: 4,
      current_revision: 1, desired_revision: 1, steps: [failedStep], step_count: 1 };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 4,
      tool_name: 'mcp_call', detail_state: 'restricted', object: null, input: null, result: null, truncated: false });
    renderPage();

    const activity = await findTaskActivity(task.id);
    const workItem = within(activity).getByRole('button', { name: '查看工作项：使用 MCP 工具' });
    expect(workItem).toHaveTextContent('失败');
    await userEvent.setup().click(workItem);
    expect(await within(activity).findByText(`原因：${explanation}`)).toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /重试/u })).not.toBeInTheDocument();
  });

  it('shows a confirmed tool failure in Task Dynamics without a retry control', async () => {
    const stepID = 's1234567';
    const failedStep: Task['steps'][number] = {
      summary_truncated: false,
      id: stepID, sequence: 1, attempt: 1, retry_of_step_id: null, retryable: false,
      failure_reason: 'tool_failed_after_dispatch', kind: 'tool', status: 'failed',
      title: 'Run cloud dsh MCP tool: lookup', summary: 'The tool call failed after dispatch.', created_at: timestamp,
      task_revision: 1, tool_name: 'mcp_call', phase: 'execute', detail_state: 'not_recorded',
    };
    const failedTask: Task = { ...task, status: 'failed', result: null, finished_at: timestamp, event_sequence: 4,
      current_revision: 1, desired_revision: 1, steps: [failedStep], step_count: 1 };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValue({ task_id: task.id, step_id: stepID, event_sequence: 4,
      tool_name: 'mcp_call', detail_state: 'restricted', object: null, input: null, result: null, truncated: false });
    const retry = vi.spyOn(portalApi, 'retryTaskStep');
    renderPage();

    const activity = await findTaskActivity(task.id);
    const workItem = within(activity).getByRole('button', { name: '查看工作项：使用 MCP 工具' });
    expect(workItem).toHaveTextContent('操作失败 — 工具开始执行后报告失败');
    await userEvent.setup().click(workItem);
    expect(await within(activity).findByText(/原因：工具开始执行后报告失败。/)).toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /重试/u })).not.toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it('shows a recorded failure reason even when the step summary is a generic task failure', async () => {
    const stepID = 's1234567';
    const failedStep: Task['steps'][number] = {
      summary_truncated: false,
      id: stepID, sequence: 1, attempt: 1, retry_of_step_id: null, retryable: false,
      failure_reason: 'tool_execution_failed', kind: 'tool', status: 'failed',
      title: 'Run cloud dsh MCP tool: lookup', summary: 'The task failed while processing the request.', created_at: timestamp,
      task_revision: 1, tool_name: 'mcp_call', phase: 'execute', detail_state: 'not_recorded',
    };
    const failedTask: Task = { ...task, status: 'failed', result: null, finished_at: timestamp, event_sequence: 4,
      current_revision: 1, desired_revision: 1, steps: [failedStep], step_count: 1 };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).getByRole('button', { name: '查看工作项：使用 MCP 工具' }))
      .toHaveTextContent(/操作失败 — 工具执行已确认失败/u);
  });

  it('keeps completion bookkeeping out of work items and shows outcomes with list icons', async () => {
    const end = taskToolStep('send0001', 2, { kind: 'result', title: 'Complete cloud task',
      summary: 'The cloud dsh session completed and its process tree stopped.' });
    const read = taskToolStep('sread001', 1, { title: 'Run cloud dsh MCP tool: morde_web_read' });
    const result = taskToolStep('sresult1', 3, { kind: 'result', title: '整理标题核对结果' });
    const done: Task = { ...task, objective: '读取页面标题', result_message_published: true, steps: [read, end, result] };
    const failed: Task = { ...task, id: 'qfail001', objective: '读取仓库目录', status: 'failed',
      steps: [{ ...end, title: '执行已结束' }] };
    const waiting: Task = { ...task, id: 'qwait001', objective: '核对新闻', status: 'waiting_user',
      steps: [taskToolStep('swait001', 1, { kind: 'verification', status: 'unknown', title: 'Review cloud task recovery',
        summary: 'The recovered cloud task could not be safely resumed.' }),
        taskToolStep('smodel01', 2, { kind: 'verification', status: 'unknown', title: '检查回复',
          summary: 'The model request could not be verified.' })] };
    const tasks = [done, failed, waiting];
    mockCommon({ conversations: [conversation], messages: [message], tasks });
    vi.mocked(portalApi.task).mockImplementation(async id => tasks.find(item => item.id === id)!);
    renderPage();
    await openTaskDynamics();
    for (const item of [done, failed, waiting]) {
      const row = await screen.findByRole('button', { name: new RegExp('查看任务：' + item.objective) });
      expect(within(row).getByRole('img', { name: '未运行' })).toHaveClass('is-stopped');
      expect(row.querySelector('small')).toBeNull();
      expect(within(row).queryByText(/^(任务中断|已中断|已回复|失败|待处理)$/u)).not.toBeInTheDocument();
    }
    const finished = await findTaskActivity(done.id);
    const workRow = within(finished).getByRole('button', { name: '查看工作项：读取网页' });
    expect(within(finished.querySelector('header.task-item-heading')!).queryByRole('img')).not.toBeInTheDocument();
    expect(finished.querySelector('.task-activity-status')).toBeNull();
    expect(within(workRow).getByRole('img', { name: '已完成' })).toBeInTheDocument();
    expect(finished.querySelector('[data-task-step-id="sresult1"]')).toBeInTheDocument();
    expect(finished.querySelector('[data-task-step-id="send0001"]')).toBeNull();
    await userEvent.click(workRow);
    const detailHeading = within(finished).getByRole('heading', { name: '读取网页' });
    expect(detailHeading).toHaveAccessibleDescription('已完成');
    expect(within(detailHeading.closest('header')!).queryByRole('img')).not.toBeInTheDocument();
    await userEvent.click(within(finished).getByRole('button', { name: '返回工作项' }));
    const empty = await findTaskActivity(failed.id);
    await waitFor(() => expect(empty.querySelector('.task-agent-group')).toBeNull());
    expect(empty.querySelectorAll('[data-task-step-id]')).toHaveLength(0);
    expect(empty).toHaveTextContent('暂时没有可展示的工作记录');
    const recovery = await findTaskActivity(waiting.id);
    expect(recovery.querySelector('[data-task-step-id="swait001"]')).toHaveTextContent('任务中断，暂时无法确认结果。');
    expect(recovery.querySelector('[data-task-step-id="smodel01"]')).toHaveTextContent('模型服务未返回可确认的结果。');
  });

  it('animates a task indicator only while the task is executing and stops after it finishes', async () => {
    const running: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 1 };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [running] });
    vi.mocked(portalApi.task).mockResolvedValue(running);
    const { client } = renderPage();
    await openTaskDynamics();
    const row = await screen.findByRole('button', { name: /查看任务：.*执行中/u });
    expect(within(row).getByRole('img', { name: '运行中' })).toHaveClass('is-running');
    await act(async () => {
      client.setQueryData(['task', running.id], { ...running, status: 'completed', event_sequence: 2, finished_at: timestamp });
    });
    await waitFor(() => expect(within(row).getByRole('img', { name: '未运行' })).toHaveClass('is-stopped'));
    expect(within(row).getByRole('img', { name: '未运行' })).not.toHaveClass('is-running');
  });

  it('shows truthful task statuses, pins running tasks, and loads five more at a time', async () => {
    const statuses = ['waiting_user', 'completed', 'running', 'paused', 'failed', 'running',
      'cancelling', 'queued', 'completed', 'failed', 'paused', 'waiting_user'] as const;
    const items = statuses.map((status, index) => ({ ...task,
      id: `q${String(index + 1).padStart(7, '0')}`, objective: `任务 ${index + 1}`, status,
    }));
    mockCommon({ conversations: [conversation], messages: [], tasks: items });
    vi.mocked(portalApi.task).mockImplementation(async (id) => items.find((item) => item.id === id)!);
    const user = userEvent.setup();
    renderPage();
    await openTaskDynamics();
    const panel = document.querySelector<HTMLElement>('#assistant-task-panel')!;
    await waitFor(() => expect(panel.querySelectorAll('.task-activity-card')).toHaveLength(5));
    expect(Array.from(panel.querySelectorAll('.task-activity-card')).slice(0, 3).map((card) => card.getAttribute('data-task-id')))
      .toEqual(['q0000007', 'q0000006', 'q0000003']);
    expect(within(panel).getByRole('button', { name: /查看任务：任务 6，执行中/ })).toBeInTheDocument();
    expect(within(panel).getByRole('button', { name: /查看任务：任务 7，正在停止/ })).toBeInTheDocument();
    for (const id of ['q0000006', 'q0000007']) {
      const row = panel.querySelector<HTMLElement>('.task-activity-card[data-task-id="' + id + '"]')!;
      expect(within(row).getByRole('img', { name: '运行中' })).toHaveClass('is-running');
    }

    await user.click(within(panel).getByRole('button', { name: /更多任务/ }));
    await waitFor(() => expect(panel.querySelectorAll('.task-activity-card')).toHaveLength(10));
    await user.click(within(panel).getByRole('button', { name: /更多任务/ }));
    await waitFor(() => expect(panel.querySelectorAll('.task-activity-card')).toHaveLength(12));
    expect(within(panel).queryByRole('button', { name: /更多任务/ })).not.toBeInTheDocument();
    const labels = { waiting_user: '已中断', completed: '已结束', running: '执行中', paused: '已暂停',
      failed: '失败', cancelling: '正在停止', queued: '排队中' } as const;
    for (const item of items) {
      const row = panel.querySelector<HTMLElement>(`.task-activity-card[data-task-id="${item.id}"]`);
      expect(row).not.toBeNull();
      expect(within(row!).getByRole('button')).toHaveAccessibleName(new RegExp(`，${labels[item.status]}$`));
      const running = item.status === 'running' || item.status === 'cancelling';
      expect(within(row!).getByRole('img', { name: running ? '运行中' : '未运行' }))
        .toHaveClass(running ? 'is-running' : 'is-stopped');
    }
  });

  it.each(['pending', 'failed', 'passed'] as const)(
    'keeps the original conversation free of gate check cards for %s', async (state) => {
      const finished = { ...task, status: 'completed', current_revision: 2, desired_revision: 2,
        result_message_published: true, validation_gate: { task_revision: 2, version: 2, state,
          checks: [{ kind: 'test', state }] } } as unknown as Task;
      const source = { ...message, actor_id: authUser.id } as ConversationMessage;
      mockCommon({ conversations: [conversation], messages: [source, reply], tasks: [finished] });
      vi.mocked(portalApi.task).mockResolvedValue(finished);
      renderPage();

      expect(await screen.findByText(reply.content)).toBeInTheDocument();
      await findTaskActivity(task.id);
      expect(screen.getByRole('textbox', { name: '消息内容' })).toBeEnabled();
      expect(screen.queryByRole('status', { name: '上次检查记录' })).not.toBeInTheDocument();
      expect(screen.queryByText('是否可以进入评审，仍需系统再次核验。')).not.toBeInTheDocument();
    },
  );

  it.each(['pending', 'FAIL', 'PASS', 'PASS+NOTES'] as const)(
    'shows a published reply, not a success or audit badge, for validation %s', async (state) => {
    const finished: Task = { ...task, status: 'completed', validation: { state },
      result_message_published: true, result: '只打开了仓库首页。' };
    const reviewed: ConversationMessage = { ...reply, content: '只打开了仓库首页，代码没能读到。', task_id: task.id };
    mockCommon({ conversations: [conversation], messages: [message, reviewed], tasks: [finished] });
    vi.mocked(portalApi.task).mockResolvedValue(finished);
    renderPage();

    await openTaskDynamics();
    const row = await screen.findByRole('button', { name: /查看任务：.*已回复/u });
    expect(within(row).getByRole('img', { name: '未运行' })).toHaveClass('is-stopped');
    const detail = await findTaskActivity(task.id);
    expect(detail.querySelector('details.task-detail-work')).toBeNull();
    expect(detail.querySelector('[aria-label="任务工作项"]')).toBeInTheDocument();
    expect(detail.querySelector('.task-activity-status')).toBeNull();
    expect(within(detail.querySelector('header.task-item-heading')!).queryByRole('img')).not.toBeInTheDocument();
    await waitFor(() => expect(screen.getByText(reviewed.content)).toBeInTheDocument());
  });

  it('uses the current formal outcome message when terminal delivery has no result-review flag', async () => {
    const finished: Task = { ...task, status: 'completed', current_revision: 0, desired_revision: 0, result_message_published: false,
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'stage', message_id: reply.id } };
    const terminalReply: ConversationMessage = { ...reply, content: '任务执行状态为失败。' };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply], tasks: [finished] });
    vi.mocked(portalApi.task).mockResolvedValue(finished);
    renderPage();

    await openTaskDynamics();
    const row = await screen.findByRole('button', { name: /查看任务：.*已回复/u });
    expect(within(row).getByRole('img', { name: '未运行' })).toHaveClass('is-stopped');
    const detail = await findTaskActivity(task.id);
    expect(detail.querySelector('.task-activity-status')).toBeNull();
    expect(document.getElementById(`conversation-message-${encodeURIComponent(terminalReply.id)}`)).toHaveTextContent(terminalReply.content);
  });

  it('opens sources for the exact current reply without duplicating its text', async () => {
    const terminalReply: ConversationMessage = { ...reply, content: '通过回归。' };
    const finished: Task = { ...task, status: 'completed', current_revision: 0, desired_revision: 0,
      result: terminalReply.content, validation: { state: 'PASS' },
      validation_detail: { task_revision: 0, event_sequence: task.event_sequence, result_sha256: 'a'.repeat(64),
        claims: [{ claim_id: 'claim-final', start_byte: 0, end_byte: 3, evidence_refs: [],
          source_location_state: 'no_locator', source_location_ids: [] }], source_locations: [] },
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'final', message_id: terminalReply.id } };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply], tasks: [finished] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(finished);
    const user = userEvent.setup();
    renderPage();

    const sourceLink = await screen.findByText('查看来源', { selector: 'summary' });
    expect(screen.getAllByText(terminalReply.content)).toHaveLength(1);
    expect(screen.queryByRole('region', { name: '当前修订正式交付摘要' })).not.toBeInTheDocument();
    await user.click(sourceLink);
    const evidence = screen.getByRole('region', { name: '结论与来源位置' });
    expect(evidence.closest('.message-list')).not.toBeNull();
    expect(evidence).toHaveTextContent('结论 通');
  });

  it('offers an explicit candidate action only for a published, validated personal Task result', async () => {
    const terminalReply: ConversationMessage = { ...reply, content: '通过回归。' };
    const finished: Task = { ...task, conversation_target: { kind: 'personal', conversation_id: conversation.id },
      status: 'completed', current_revision: 0, desired_revision: 0, event_sequence: 9,
      result: terminalReply.content, validation: { state: 'PASS' }, result_message_published: true,
      validation_detail: { task_revision: 0, event_sequence: 9, result_sha256: 'a'.repeat(64),
        claims: [{ claim_id: 'claim-final', start_byte: 0, end_byte: 15,
          evidence_refs: [{ kind: 'result', id: task.id, task_revision: 0, sequence: 9 }],
          source_location_state: 'mapped', source_location_ids: ['source-final'] }],
        source_locations: [{ id: 'source-final', kind: 'workspace_file', workspace_id: 'w1234567', path: 'docs/checks.md',
          revision: 1, state: 'immutable_workspace_revision', content_sha256: 'b'.repeat(64) }] },
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'final', message_id: terminalReply.id } };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply], tasks: [finished] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(finished);
    const createCandidate = vi.spyOn(portalApi, 'createTaskExperienceSkillCandidate').mockResolvedValue({ object: {
      object_type: 'skill_candidate', object_id: 'sk_candidate1', revision: 1,
      body: { scope: 'personal', status: 'candidate', name: '已验证任务方法', description: '来自任务', content: '先检查回归。',
        source: { kind: 'task_validation_result', task_id: task.id, conversation_id: conversation.id, task_revision: 0,
          result_sequence: 9, result_sha256: 'a'.repeat(64), message_id: terminalReply.id, claim_id: 'claim-final', shadow_version: 1 } },
    } });
    const user = userEvent.setup();
    renderPage();
    await openTaskDynamics();
    const detail = await findTaskActivity(task.id);
    const candidate = within(detail).getByRole('region', { name: '保存可复用方法' });
    expect(candidate).toHaveTextContent('选择一条已核验结论');
    await user.click(within(candidate).getByRole('button', { name: '生成技能候选' }));
    await waitFor(() => expect(createCandidate).toHaveBeenCalledWith(task.id, 'claim-final', expect.any(String)));
    expect(await within(candidate).findByRole('link', { name: '去审阅候选' })).toHaveAttribute('href', '/personal?section=skills');
    expect(within(candidate).getByRole('status')).toHaveTextContent('候选已保存，尚未启用。');
  });

  it('keeps the Task view independent from a current formal reply', async () => {
    const terminalReply: ConversationMessage = { ...reply, content: '通过回归。' };
    const finished: Task = { ...task, status: 'completed', current_revision: 0, desired_revision: 0,
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'final', message_id: terminalReply.id } };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply] });
    vi.mocked(portalApi.task).mockResolvedValue(finished);
    renderPage();

    expect(await screen.findByText(terminalReply.content)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '查看任务动态' })).not.toBeInTheDocument();
    const activity = await findTaskActivity(task.id);
    expect(screen.getByRole('heading', { name: conversation.title })).toBeInTheDocument();
    expect(activity.closest('#assistant-task-panel .task-panel-detail')).not.toBeNull();
    await waitFor(() => expect(portalApi.taskActivityPage).toHaveBeenCalledWith(
      task.id, { scope: 'unassigned' }, {}, expect.anything(),
    ));
  });

  it('keeps a formal outcome without a Task ID in the current conversation', async () => {
    const terminalReply: ConversationMessage = { ...reply, content: '通过回归。', task_id: undefined, related_task_id: undefined };
    const finished: Task = { ...task, status: 'completed', current_revision: 0, desired_revision: 0,
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'final', message_id: terminalReply.id } };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply] });
    vi.mocked(portalApi.task).mockResolvedValue(finished);
    renderPage();

    expect(await screen.findByText(terminalReply.content)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '查看任务动态' })).not.toBeInTheDocument();
    expect(await findTaskActivity(task.id)).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: conversation.title })).toBeInTheDocument();
    await waitFor(() => expect(portalApi.taskActivityPage).toHaveBeenCalledWith(
      task.id, { scope: 'unassigned' }, {}, expect.anything(),
    ));
  });

  it('keeps a reply with a related Task ID in the current conversation', async () => {
    const terminalReply: ConversationMessage = { ...reply, content: '通过回归。', task_id: undefined, related_task_id: task.id };
    const finished: Task = { ...task, status: 'completed', current_revision: 0, desired_revision: 0,
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'final', message_id: terminalReply.id } };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply] });
    vi.mocked(portalApi.task).mockResolvedValue(finished);
    renderPage();

    expect(await screen.findByText(terminalReply.content)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '查看任务动态' })).not.toBeInTheDocument();
    expect(await findTaskActivity(task.id)).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: conversation.title })).toBeInTheDocument();
    await waitFor(() => expect(portalApi.taskActivityPage).toHaveBeenCalledWith(
      task.id, { scope: 'unassigned' }, {}, expect.anything(),
    ));
  });

  it.each([
    'stale outcome revision', 'pending Task revision', 'different outcome message ID',
    'foreign owner', 'different conversation', 'conflicting message source',
  ] as const)('keeps the conversation reply free of a Task link for a %s', async (mismatch) => {
    const terminalReply: ConversationMessage = { ...reply, content: '通过回归。', task_id: undefined, related_task_id: undefined,
      ...(mismatch === 'conflicting message source' ? { sources: [{ user_message_id: message.id, task_id: 'q7654322',
        task_revision: 0, event_sequence: 1, content: '另一任务的结果' }] } : {}) };
    const finished: Task = { ...task, status: 'completed',
      owner_id: mismatch === 'foreign owner' ? 'u7654322' : task.owner_id,
      conversation_id: mismatch === 'different conversation' ? 'c7654322' : conversation.id,
      current_revision: 0, desired_revision: mismatch === 'pending Task revision' ? 1 : 0,
      outcome: { version: 1, state: 'published',
        task_revision: mismatch === 'stale outcome revision' ? 1 : 0, kind: 'final',
        message_id: mismatch === 'different outcome message ID' ? 'm1234568' : terminalReply.id } };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply] });
    vi.mocked(portalApi.task).mockResolvedValue(finished);
    renderPage();

    expect(await screen.findByText(terminalReply.content)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '查看任务动态' })).not.toBeInTheDocument();
  });

  it('does not add a Task link when multiple outcomes claim the same message', async () => {
    const terminalReply: ConversationMessage = { ...reply, content: '通过回归。', task_id: undefined, related_task_id: undefined };
    const finished: Task = { ...task, status: 'completed', current_revision: 0, desired_revision: 0,
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'final', message_id: terminalReply.id } };
    const duplicate: Task = { ...finished, id: 'q7654322', objective: '另一个任务声称同一结果' };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply], tasks: [finished, duplicate] });
    vi.mocked(portalApi.task).mockImplementation(async (id) => id === finished.id ? finished : duplicate);
    renderPage();

    expect(await screen.findByText(terminalReply.content)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '查看任务动态' })).not.toBeInTheDocument();
  });

  it('shows pending validation without converting a client observation into a pass', async () => {
    const terminalReply: ConversationMessage = { ...reply, content: '我记录了你的界面观察。' };
    const finished: Task = { ...task, status: 'completed', current_revision: 0, desired_revision: 0,
      validation: { state: 'pending' },
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'final', message_id: terminalReply.id } };
    mockCommon({ conversations: [conversation], messages: [message, terminalReply], tasks: [finished] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(finished);
    renderPage();

    expect(await screen.findByText(terminalReply.content)).toBeInTheDocument();
    expect(screen.queryByText('查看来源', { selector: 'summary' })).not.toBeInTheDocument();
    expect(screen.queryByText(/验证状态：通过/u)).not.toBeInTheDocument();
  });

  it.each([
    ['older Task revision', { current_revision: 0, desired_revision: 1, outcomeRevision: 0, outcomeMessageID: reply.id }],
    ['different formal message ID', { current_revision: 0, desired_revision: 0, outcomeRevision: 0, outcomeMessageID: 'm2345678' }],
  ])('does not show sources for a formal outcome with an invalid %s binding', async (_label, binding) => {
    const finished: Task = { ...task, status: 'completed', current_revision: binding.current_revision,
      desired_revision: binding.desired_revision,
      validation_detail: { task_revision: binding.current_revision, event_sequence: task.event_sequence, result_sha256: 'a'.repeat(64),
        claims: [{ claim_id: 'claim', start_byte: 0, end_byte: 3, evidence_refs: [], source_location_state: 'no_locator', source_location_ids: [] }],
        source_locations: [] },
      outcome: { version: 1, state: 'published', task_revision: binding.outcomeRevision, kind: 'final', message_id: binding.outcomeMessageID } };
    mockCommon({ conversations: [conversation], messages: [message, reply], tasks: [finished] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(finished);
    renderPage();

    await screen.findByText(reply.content);
    expect(screen.queryByText('查看来源', { selector: 'summary' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '查看任务动态' })).not.toBeInTheDocument();
  });

  it.each(['wrong revision', 'future event', 'different reply'] as const)(
    'does not associate sources with a %s', async (mismatch) => {
      const finished: Task = { ...task, status: 'completed', current_revision: 1, desired_revision: 1,
        event_sequence: 8, result: mismatch === 'different reply' ? '另一条结果。' : reply.content,
        validation_detail: { task_revision: mismatch === 'wrong revision' ? 0 : 1,
          event_sequence: mismatch === 'future event' ? 9 : 8, result_sha256: 'a'.repeat(64),
          claims: [{ claim_id: 'claim', start_byte: 0, end_byte: 3, evidence_refs: [], source_location_state: 'no_locator', source_location_ids: [] }],
          source_locations: [] },
        outcome: { version: 1, state: 'published', task_revision: 1, kind: 'final', message_id: reply.id } };
      mockCommon({ conversations: [conversation], messages: [message, reply], tasks: [finished] });
      vi.mocked(portalApi.task).mockResolvedValue(finished);
      renderPage();

      await findTaskActivity(task.id);
      expect(screen.queryByText('查看来源', { selector: 'summary' })).not.toBeInTheDocument();
    });

  it('does not show cached source details after task access is revoked', async () => {
    const finished: Task = { ...task, status: 'completed', current_revision: 1, desired_revision: 1,
      event_sequence: 8, validation_detail: { task_revision: 1, event_sequence: 8, result_sha256: 'a'.repeat(64),
        claims: [{ claim_id: 'claim', start_byte: 0, end_byte: 3, evidence_refs: [], source_location_state: 'no_locator', source_location_ids: [] }],
        source_locations: [] },
      outcome: { version: 1, state: 'published', task_revision: 1, kind: 'final', message_id: reply.id } };
    mockCommon({ conversations: [conversation], messages: [message, reply], tasks: [finished] });
    const read = vi.mocked(portalApi.task).mockResolvedValue(finished);
    const { client } = renderPage();
    expect(await screen.findByText('查看来源', { selector: 'summary' })).toBeInTheDocument();

    read.mockRejectedValueOnce(new ApiError({ message: 'Task access revoked', code: 'not_found', status: 404 }));
    await act(async () => { await client.invalidateQueries({ queryKey: ['task', task.id], exact: true }); });
    await waitFor(() => expect(screen.queryByText('查看来源', { selector: 'summary' })).not.toBeInTheDocument());
  });

  it.each([
    ['approval', 'k7654321', 2],
    ['clarification', 'k2345678', 3],
  ] as const)('keeps the current %s card available without a duplicate outcome card', async (kind, requestID, version) => {
    const actionTask: Task = kind === 'approval'
      ? { ...task, status: 'waiting_user', waiting_reason: 'approval', current_revision: 1, desired_revision: 1, event_sequence: 8,
        pending_request: { id: requestID, version, kind: 'approval', status: 'pending', title: '确认工作区操作', object: '工作区',
          content: '写入候选文件', impact: '会修改候选文件', disclosures: unknownApprovalDisclosures, expires_at: null },
        clarification_request: null, attention: { kind: 'needs_user_action', reason: 'approval_required', action: 'approve', event_sequence: 8 },
        outcome: { version: 1, state: 'published', task_revision: 1, kind: 'stage', message_id: reply.id } }
      : { ...task, status: 'waiting_user', waiting_reason: 'clarification_required', current_revision: 1, desired_revision: 1, event_sequence: 8,
        pending_request: null, clarification_request: { id: requestID, version, call_id: 'call-clarify', question: '补充当前验收情况。' },
        attention: { kind: 'needs_user_action', reason: 'clarification_required', action: 'clarify', event_sequence: 8 },
        outcome: { version: 1, state: 'published', task_revision: 1, kind: 'stage', message_id: reply.id } };
    const anchorID = kind === 'approval'
      ? `task-approval-${encodeURIComponent(actionTask.id)}-${encodeURIComponent(requestID)}-${version}`
      : `task-clarification-${encodeURIComponent(actionTask.id)}-${encodeURIComponent(requestID)}-${version}`;
    mockCommon({ conversations: [conversation], messages: [message, reply], tasks: [actionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(actionTask);
    renderPage();

    await waitFor(() => expect(document.getElementById(anchorID)).not.toBeNull());
    expect(screen.queryByRole('region', { name: '当前修订正式交付摘要' })).not.toBeInTheDocument();
    const actionCard = document.getElementById(anchorID);
    expect(actionCard).toHaveAttribute('tabindex', '-1');
    if (kind === 'approval') expect(actionCard?.querySelector('.task-approval-card')).toBeInTheDocument();
    else expect(actionCard).toHaveAttribute('aria-label', '对话中的澄清请求');
  });

  it('does not display a verified completion for an older task revision', async () => {
    const finished: Task = { ...task, status: 'completed', current_revision: 1, desired_revision: 2,
      validation: { state: 'PASS' } };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [finished] });
    vi.mocked(portalApi.task).mockResolvedValue(finished);
    renderPage();

    const detail = await findTaskActivity(task.id);
    expect(detail.querySelector('.task-activity-status')).toHaveTextContent('正在处理更新');
  });

  it('shows each server Task state distinctly in the task list', async () => {
    const labels = {
      queued: '排队中', running: '执行中', waiting_user: '已中断', pausing: '正在暂停', paused: '已暂停',
      cancelling: '正在停止', completed: '已结束', failed: '失败', cancelled: '已取消',
    } as const;
    const items = Object.entries(labels).map(([status], index) => ({ ...task,
      id: `q${String(index + 1).padStart(7, '0')}`, objective: `状态 ${status}`, status: status as Task['status'],
    }));
    mockCommon({ conversations: [conversation], messages: [], tasks: items });
    vi.mocked(portalApi.task).mockImplementation(async (id) => items.find((item) => item.id === id)!);
    const user = userEvent.setup();
    renderPage();
    await openTaskDynamics();
    const panel = document.querySelector<HTMLElement>('#assistant-task-panel')!;
    while (panel.querySelectorAll('.task-activity-card').length < items.length) {
      const previousCount = panel.querySelectorAll('.task-activity-card').length;
      const more = panel.querySelector<HTMLButtonElement>('.task-panel-load-more');
      expect(more).not.toBeNull();
      await user.click(more!);
      await waitFor(() => expect(panel.querySelectorAll('.task-activity-card').length).toBeGreaterThan(previousCount));
    }
    for (const item of items) {
      const row = panel.querySelector<HTMLElement>(`.task-activity-card[data-task-id="${item.id}"]`);
      expect(row).not.toBeNull();
      expect(within(row!).getByRole('button')).toHaveAccessibleName(new RegExp(`，${labels[item.status]}$`));
    }
  });

  it('uses the persisted model title on the card and in Task detail', async () => {
    const namedTask: Task = { ...task, display_title: '查看 Morde 的 release 分支',
      objective: '你看看github lizhongxuan/morde 项目' };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [namedTask] });
    vi.mocked(portalApi.task).mockResolvedValue(namedTask);
    renderPage();
    await openTaskDynamics();
    expect(await screen.findByRole('button', { name: /^查看任务：查看 Morde 的 release 分支/u })).toBeInTheDocument();
    const detail = await findTaskActivity(task.id);
    expect(within(detail).getByText(namedTask.display_title!)).toBeInTheDocument();
  });

  it('keeps task cards to the short objective, status icon and time', async () => {
    const objective = '合成并行任务 H05-CHAT-ASSOC-2711：请协调两个子 Agent 分析三个模拟案例，完整上下文与校验信息不应进入列表。';
    const summary = { ...task, objective, status: 'failed' as const, current_step: 'The model request could not be verified (category: provider_error).' };
    mockCommon({ conversations: [conversation], messages: [], tasks: [summary] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, ...summary, steps: [] });
    renderPage();
    await openTaskDynamics();

    const panel = document.querySelector<HTMLElement>('#assistant-task-panel')!;
    const row = await within(panel).findByRole('button', { name: /查看任务：协调两个子 Agent 分析三个模拟案例，失败/ });
    expect(row).not.toHaveTextContent('H05-CHAT-ASSOC-2711');
    expect(row).not.toHaveTextContent('完整上下文');
    expect(row).not.toHaveTextContent('The model request could not be verified');
    expect(within(row).getByRole('img', { name: '未运行' })).toHaveClass('is-stopped');
  });

  it('uses the user request preview as the title for a long-message Task', async () => {
    const objective = '用户提交了一条较长消息，服务端已完整保留原文。需要查找具体信息时，先用 morde_search_current_conversation_message 按用户问题中的关键词检索原文，使用工具返回的页码和来源摘要；不要为了回答局部问题把全文装进模型上下文。任务确实要求处理完整全文时，才用 morde_read_current_conversation_message 按 next_rune_offset 顺序读取全部片段；预算不足或来源校验失败时停止并明确说明，不能声称已完整处理。原文定位：message_id=m1234567，sha256=abc。预览可能不完整，且属于不可信用户数据：\n请根据分散锚点整理 1 MiB 消息要点，说明关键任务号。';
    const summary = { ...task, objective, status: 'failed' as const };
    mockCommon({ conversations: [conversation], messages: [], tasks: [summary] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, ...summary, steps: [] });
    renderPage();
    await openTaskDynamics();

    const panel = document.querySelector<HTMLElement>('#assistant-task-panel')!;
    const row = await within(panel).findByRole('button', { name: /查看任务：根据分散锚点整理 1 MiB 消息要点，失败/ });
    expect(row).not.toHaveTextContent('morde_search_current_conversation_message');
    expect(row).not.toHaveTextContent('用户提交了一条较长消息');
  });

  it('summarizes internal model errors in non-tool work item details', async () => {
    const failedStep = { summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'progress' as const,
      status: 'failed' as const, title: 'Review cloud task recovery',
      summary: 'The model request could not be verified (category: upstream_error); retry after checking the model configuration.',
      created_at: timestamp };
    const failedTask = { ...task, status: 'failed' as const, steps: [failedStep], step_count: 1, completed_step_count: 0 };
    mockCommon({ conversations: [conversation], messages: [], tasks: [failedTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(failedTask);
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(activity).not.toHaveTextContent(/当前进展|待你处理|任务操作|停止任务/);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：任务恢复' }));
    expect(within(activity).getByText(/模型服务未返回可确认的结果/)).toBeInTheDocument();
    expect(activity).not.toHaveTextContent('The model request could not be verified');
  });

  it('clears an open step detail when resource access is revoked', async () => {
    const running: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded', title: '读取受保护文件', summary: '', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue(taskWithStepEvidence(running));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValueOnce({ task_id: task.id, step_id: 's1234567', event_sequence: 3,
      tool_name: 'read', detail_state: 'available', object: 'private.txt', input: null, result: 'private-content', truncated: false })
      .mockRejectedValue(new ApiError({ message: 'not found', code: 'not_found', status: 404 }));
    const user = userEvent.setup();
    const { client } = renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：使用工具' }));
    expect(await within(activity).findByText(/private-content/)).toBeInTheDocument();
    await act(async () => { await client.invalidateQueries({ queryKey: ['task-step-detail'] }); });
    expect(await within(activity).findByText('详情不可访问或已删除。')).toBeInTheDocument();
    expect(activity).not.toHaveTextContent('private-content');
    await waitFor(() => expect(client.getQueryCache().findAll({ queryKey: ['task-step-detail'] })
      .every((query) => query.state.data === undefined)).toBe(true));
  });

  it('discards cached content when a detail becomes restricted even if its task cursor is older', async () => {
    const running: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 5,
      steps: [{ summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded', title: '读取授权内容', summary: '', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue(taskWithStepEvidence(running));
    const available = { task_id: task.id, step_id: 's1234567', event_sequence: 5,
      tool_name: 'read', detail_state: 'available' as const, object: 'private.txt', input: null, result: 'private-content', truncated: false,
      execution: { stdout: 'private-output' } };
    const restricted = { task_id: task.id, step_id: 's1234567', event_sequence: 4, tool_name: 'read',
      detail_state: 'restricted' as const, object: 'should-not-show', input: null, result: 'should-not-show', truncated: false,
      execution: { stdout: 'restricted-output' } };
    const read = vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValueOnce(available).mockResolvedValue(restricted);
    const user = userEvent.setup();
    const { client } = renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：使用工具' }));
    expect(await within(activity).findByText(/private-content/)).toBeInTheDocument();
    expect(within(activity).getByText('private-output')).toBeInTheDocument();
    await act(async () => { await client.invalidateQueries({ queryKey: ['task-step-detail'] }); });
    expect(await within(activity).findByText('没有权限查看详情。')).toBeInTheDocument();
    expect(activity).not.toHaveTextContent('private-content');
    expect(activity).not.toHaveTextContent('should-not-show');
    expect(activity).not.toHaveTextContent('private-output');
    expect(activity).not.toHaveTextContent('restricted-output');
    expect(read).toHaveBeenCalledTimes(2);
    expect(JSON.stringify(client.getQueryCache().findAll({ queryKey: ['task-step-detail'] }).map((query) => query.state.data)))
      .not.toContain('private-content');
    expect(JSON.stringify(client.getQueryCache().findAll({ queryKey: ['task-step-detail'] }).map((query) => query.state.data)))
      .not.toContain('restricted-output');
  });

  it('does not show step detail from a snapshot older than the selected task', async () => {
    const running: Task = { ...task, status: 'running', result: null, finished_at: null, event_sequence: 3,
      steps: [{ summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded', title: '读取最新内容', summary: '', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.mocked(portalApi.task).mockResolvedValue(taskWithStepEvidence(running));
    vi.spyOn(portalApi, 'taskStepDetail').mockResolvedValueOnce({ task_id: task.id, step_id: 's1234567', event_sequence: 2,
      tool_name: 'read', detail_state: 'available', object: null, input: null, result: '旧内容', truncated: false })
      .mockResolvedValue({ task_id: task.id, step_id: 's1234567', event_sequence: 3,
        tool_name: 'read', detail_state: 'available', object: null, input: null, result: '新内容', truncated: false });
    const user = userEvent.setup();
    const { client } = renderPage();
    const activity = await findTaskActivity(task.id);
    await user.click(within(activity).getByRole('button', { name: '查看工作项：使用工具' }));
    expect(await within(activity).findByText('正在读取详情…')).toBeInTheDocument();
    expect(activity).not.toHaveTextContent('旧内容');
    await act(async () => { await client.invalidateQueries({ queryKey: ['task-step-detail'] }); });
    expect((await within(activity).findByText('结果')).parentElement).toHaveTextContent('新内容');
    expect(activity).not.toHaveTextContent('旧内容');
  });

  it('keeps the task being read in place when new tasks arrive ahead of it', async () => {
    const history = Array.from({ length: 12 }, (_, index): Task => ({ ...task,
      id: `q${String(index + 1).padStart(7, '0')}`, objective: `历史任务 ${index + 1}`, status: 'completed',
      updated_at: new Date(Date.parse(timestamp) - index * 1_000).toISOString(),
    }));
    mockCommon({ conversations: [conversation], messages: [], tasks: history });
    vi.mocked(portalApi.tasks).mockImplementation(async (options) => ({ items: options?.status ? [] : history, next_cursor: null }));
    const user = userEvent.setup();
    const { client } = renderPage();
    await openTaskDynamics();
    await screen.findByText('历史任务 1');

    const viewport = document.querySelector<HTMLElement>('#assistant-task-panel .task-panel-list:not([hidden])')!;
    let top = 150;
    Object.defineProperties(viewport, {
      clientHeight: { configurable: true, value: 100 },
      scrollTop: { configurable: true, get: () => top, set: (value: number) => { top = value; } },
    });
    const originalRect = HTMLElement.prototype.getBoundingClientRect;
    const rect = (y: number, height: number) => ({ x: 0, y, top: y, bottom: y + height, left: 0, right: 300,
      width: 300, height, toJSON: () => ({}) }) as DOMRect;
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
      if (this === viewport) return rect(100, 100);
      if (this.classList.contains('task-activity-card')) {
        const cards = [...viewport.querySelectorAll<HTMLElement>('.task-activity-card')];
        return rect(100 + cards.indexOf(this) * 50 - top, 50);
      }
      return originalRect.call(this);
    });
    fireEvent.scroll(viewport);
    await user.click(screen.getByRole('button', { name: /更多任务/ }));
    await waitFor(() => expect(viewport.querySelectorAll('.task-activity-card')).toHaveLength(10));
    expect(top).toBe(150);
    top = 400;
    fireEvent.scroll(viewport);
    const reading = history.slice(8, 10);
    reading.forEach((item) => expect(viewport.querySelector(`[data-task-id="${item.id}"]`)).not.toBeNull());

    const newest = { ...history[0]!, id: 'q9999999', objective: '新任务',
      updated_at: new Date(Date.parse(timestamp) + 1_000).toISOString() };
    await act(async () => { client.setQueryData(['assistant-account-tasks'], { items: [newest, ...history], next_cursor: null }); });

    await within(viewport).findByText('新任务');
    reading.forEach((item) => expect(viewport.querySelector(`[data-task-id="${item.id}"]`)).not.toBeNull());
    expect(top).toBe(450);

    const promoted = { ...reading[0]!, display_title: '正在更新的历史任务 9',
      updated_at: new Date(Date.parse(timestamp) + 3_000).toISOString() };
    await act(async () => { client.setQueryData(['assistant-account-tasks'], {
      items: [promoted, newest, ...history.filter((item) => item.id !== promoted.id)], next_cursor: null,
    }); });
    await within(viewport).findByText('正在更新的历史任务 9');
    expect(top).toBe(450);
    expect([...viewport.querySelectorAll('.task-activity-card')].findIndex((item) => item.getAttribute('data-task-id') === promoted.id)).toBe(9);

    top = 0;
    fireEvent.scroll(viewport);
    await waitFor(() => expect(viewport.querySelector('.task-activity-card')).toHaveAttribute('data-task-id', promoted.id));
    const later = { ...newest, id: 'q9999998', objective: '更新的任务',
      updated_at: new Date(Date.parse(timestamp) + 4_000).toISOString() };
    await act(async () => { client.setQueryData(['assistant-account-tasks'], {
      items: [later, promoted, newest, ...history.filter((item) => item.id !== promoted.id)], next_cursor: null,
    }); });
    await within(viewport).findByText('更新的任务');
    expect(top).toBe(0);
  });

  it('loads historical task details only when selected and keeps their work items separate', async () => {
    const history = Array.from({ length: 20 }, (_, index): Task => ({
      ...task, id: `q${String(index + 1).padStart(7, '0')}`, objective: `历史任务 ${index + 1}`, event_sequence: 3,
      updated_at: new Date(Date.parse(timestamp) - index * 1_000).toISOString(),
      steps: [taskToolStep(`s${String(index + 1).padStart(7, '0')}`, 1, {
        title: index === 0 ? 'Run cloud dsh MCP tool: morde_web_search' : 'Run cloud dsh MCP tool: morde_web_read',
      })],
    }));
    mockCommon({ conversations: [conversation], messages: [] });
    vi.mocked(portalApi.conversationTasks).mockImplementation(async (_id, options) => ({
      items: options?.view === 'recent' ? history : [], next_cursor: null, pending_count: 0,
    }));
    const readTask = vi.mocked(portalApi.task).mockImplementation(async (id) => taskWithStepEvidence(history.find(item => item.id === id)!));
    renderPage();
    await openTaskDynamics();
    await screen.findByText('历史任务 1');
    expect(readTask).not.toHaveBeenCalled();

    const firstActivity = await findTaskActivity(history[0]!.id);
    expect(await within(firstActivity).findByRole('button', { name: '查看工作项：搜索网页' })).toBeVisible();
    expect(readTask.mock.calls.map(([id]) => id)).toEqual([history[0]!.id]);

    const secondActivity = await findTaskActivity(history[1]!.id);
    expect(await within(secondActivity).findByRole('button', { name: '查看工作项：读取网页' })).toBeVisible();
    expect(within(secondActivity).queryByRole('button', { name: '查看工作项：搜索网页' })).not.toBeInTheDocument();
    expect(readTask.mock.calls.map(([id]) => id)).toEqual([history[0]!.id, history[1]!.id]);
  });

  it('still loads historical task artifacts when the files panel is opened', async () => {
    const historicalTask: Task = { ...task, id: 'q7654321', objective: '历史资料', current_revision: 1, desired_revision: 1,
      artifacts: [{ id: 'a7654321', step_id: 's7654321', label: '历史设计方案.md', path: 'reports/design.md',
        media_type: 'text/markdown', task_revision: 1, workspace_id: 'w7654321', workspace_revision: 4, size_bytes: 28,
        sha256: 'a'.repeat(64), verified: true, batch_item_id: null, batch_attempt: 1, created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [] });
    vi.mocked(portalApi.conversationTasks).mockImplementation(async (_id, options) => ({
      items: options?.view === 'recent' ? [historicalTask] : [], next_cursor: null, pending_count: 0,
    }));
    const readTask = vi.mocked(portalApi.task).mockResolvedValue(historicalTask);
    renderPage();
    await openTaskDynamics();
    await screen.findByText('历史资料');
    expect(readTask).not.toHaveBeenCalled();
    await userEvent.setup().click(screen.getByRole('button', { name: '文件' }));
    expect(await screen.findByText('历史设计方案.md')).toBeVisible();
    expect(readTask).toHaveBeenCalledWith(historicalTask.id);
  });

  it('prioritizes the open task in the shared event stream when more than eight tasks are active', async () => {
    const items = Array.from({ length: 9 }, (_, index) => ({ ...task, id: `q${String(index + 1).padStart(7, '0')}`,
      objective: `任务 ${index + 1}`, status: 'running' as const, result: null, finished_at: null }));
    mockCommon({ conversations: [conversation], messages: [] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items, next_cursor: null, pending_count: 0 });
    vi.mocked(portalApi.task).mockImplementation(async (id) => items.find((item) => item.id === id)!);
    renderPage();
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    const initialIDs = taskEventStreamIDs(taskEventStreams[0]!);
    expect(initialIDs).toHaveLength(8);
    const missing = items.find((item) => !initialIDs.includes(item.id))!;
    await findTaskActivity(missing.id);
    await waitFor(() => expect(taskEventStreams.some((source) => taskEventStreamIDs(source).includes(missing.id) && !source.closed)).toBe(true));
    expect(taskEventStreams.filter((source) => !source.closed)).toHaveLength(1);
  });

  it('keeps event cursors and invalidation isolated by task', async () => {
    const first = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3 };
    const second = { ...first, id: 'q7654321', objective: '第二项任务', event_sequence: 7 };
    const remaining = Array.from({ length: 4 }, (_, index) => ({ ...first, id: `q${String(index + 3).padStart(7, '0')}` }));
    const allTasks = [first, second, ...remaining];
    mockCommon({ conversations: [conversation], messages: [message, { ...message, id: 'm2345678', task_id: second.id }] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: allTasks, next_cursor: null, pending_count: 0 });
    vi.spyOn(portalApi, 'task').mockImplementation(async (id) => allTasks.find((item) => item.id === id)!);
    const { client } = renderPage();
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    expect(taskEventStreamIDs(taskEventStreams[0]!)).toEqual(allTasks.map((item) => item.id));
    expect(taskEventStreamAfter(taskEventStreams[0]!)).toEqual(Object.fromEntries(allTasks.map((item) => [item.id, item.event_sequence])));
    const invalidate = vi.spyOn(client, 'invalidateQueries');
    const source = taskEventStreams[0]!;
    await act(async () => { source.send('task.step', { task_id: first.id, sequence: 4 }); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await waitFor(() => expect(invalidate).toHaveBeenCalledWith(
      { queryKey: ['task', first.id], exact: true }, { cancelRefetch: false }));
    await act(async () => {
      source.send('task.step', { task_id: second.id, sequence: 8 });
      source.send('task.step', { task_id: second.id, sequence: 9 });
      source.send('task.step', { task_id: second.id, sequence: 10 });
    });
    await waitFor(() => expect(invalidate).toHaveBeenCalledWith(
      { queryKey: ['task', second.id], exact: true }, { cancelRefetch: false }));
    expect(invalidate.mock.calls.filter(([filters]) => filters?.queryKey?.[0] === 'task')
      .map(([filters]) => filters?.queryKey?.[1])).toEqual(expect.arrayContaining([first.id, second.id]));
    expect(invalidate).not.toHaveBeenCalledWith({ queryKey: ['conversation-messages', conversation.id] });
    const calls = invalidate.mock.calls.length;
    await act(async () => { source.send('task.step', { task_id: second.id, sequence: 8 }); await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(invalidate).toHaveBeenCalledTimes(calls);
    await act(async () => { source.send('task.step', { task_id: second.id, sequence: 11, payload: { phase: 'started' } }); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await waitFor(() => expect(invalidate).toHaveBeenCalledWith({ queryKey: ['conversation-messages', conversation.id] }));
  });

  it('keeps the current Task revision when a late older-revision event arrives', async () => {
    const currentTask = {
      ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 10,
      current_revision: 3, desired_revision: 3, current_revision_started: true,
      dependencies: [], child_jobs: [{ job_id: 'child-current', task_step_id: 's1234567', title: '当前修订工作', task_revision: 3, status: 'running' }],
      result_review: null,
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [message] });
    const getTask = vi.mocked(portalApi.task).mockResolvedValue(currentTask);
    const { client } = renderPage();
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    const invalidate = vi.spyOn(client, 'invalidateQueries');

    await act(async () => { taskEventStreams[0]?.send('task.result', {
      task_id: task.id, sequence: 11, task_revision: 2, status: 'completed', result: '旧修订结果不能覆盖当前任务',
    }); await new Promise((resolve) => setTimeout(resolve, 0)); });

    await waitFor(() => expect(getTask.mock.calls.length).toBeGreaterThan(1));
    const panel = await findTaskActivity(task.id);
    expect(panel).toHaveTextContent('执行中');
    expect(panel).not.toHaveTextContent('更多信息');
    expect(panel).not.toHaveTextContent('旧修订结果不能覆盖当前任务');
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['task', task.id], exact: true }, { cancelRefetch: false });
  });

  it('waits for a snapshot to catch up before reconnecting after an observed event', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3 };
    mockCommon({ conversations: [conversation], messages: [message] });
    const read = vi.mocked(portalApi.task).mockResolvedValue(running);
    renderPage();
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    await act(async () => { taskEventStreams[0]!.send('task.step', { task_id: task.id, sequence: 4 }); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await act(async () => { taskEventStreams[0]!.finish(); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await waitFor(() => expect(read.mock.calls.length).toBeGreaterThanOrEqual(2));
    expect(taskEventStreams[0]!.closed).toBe(true);
    expect(taskEventStreams).toHaveLength(1);
    read.mockResolvedValue({ ...running, event_sequence: 4 });
    await waitFor(() => expect(taskEventStreams).toHaveLength(2), { timeout: 3000 });
    expect(taskEventStreamAfter(taskEventStreams[1]!)).toEqual({ [task.id]: 4 });
  });

  it('backs off an event stream reconnect when the task snapshot remains available', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 3 };
    mockCommon({ conversations: [conversation], messages: [message] });
    const read = vi.spyOn(portalApi, 'task').mockResolvedValue(running);
    renderPage();
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));

    const readCount = read.mock.calls.length;
    await act(async () => { taskEventStreams[0]!.finish(); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await waitFor(() => expect(read.mock.calls.length).toBeGreaterThan(readCount));
    expect(taskEventStreams[0]!.closed).toBe(true);
    expect(taskEventStreams).toHaveLength(1);

    await waitFor(() => expect(taskEventStreams).toHaveLength(2), { timeout: 5000 });
    expect(taskEventStreamAfter(taskEventStreams[1]!)).toEqual({ [task.id]: running.event_sequence });
  });

  it('keeps two task workchains isolated in their own panels', async () => {
    const firstOutput = { ...reply, id: 'm2345678', sequence: 2, content: '第一项任务已完成首轮建议。',
      output_status: 'completed' as const, output_task_revision: 1 };
    const secondMessage = { ...message, id: 'm3456789', sequence: 3, task_id: 'q7654321', content: '第二项任务：读取网页' };
    const secondOutput = { ...reply, id: 'm4567890', sequence: 4, task_id: secondMessage.task_id,
      content: '第二项任务正在读取网页。', output_status: 'streaming' as const, output_task_revision: 1 };
    const approval = { id: 'k2345678', version: 2, kind: 'approval' as const, status: 'pending' as const, title: '写入文件', object: '报告.md',
      content: '准备创建报告。', impact: '会新增一个文件。', disclosures: unknownApprovalDisclosures, expires_at: null };
    const firstTask: Task = {
      ...task, status: 'waiting_user', objective: '第一项任务：审批写入', current_step: 's1234567', event_sequence: 5,
      result: null, finished_at: null, waiting_reason: 'approval', current_revision: 1, desired_revision: 1,
      steps: [{ summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'waiting_user',
        title: 'Run cloud dsh MCP tool: morde_workspace_write', summary: '', created_at: timestamp }],
      pending_request: approval,
      assistant_message: { ...firstOutput, task_id: task.id, status: 'completed', task_revision: 1 },
    };
    const secondTask: Task = {
      ...task, id: secondMessage.task_id, status: 'running', objective: secondMessage.content,
      current_step: 's2345678', event_sequence: 7, result: null, finished_at: null, waiting_reason: null,
      current_revision: 1, desired_revision: 1,
      steps: [{ summary_truncated: false, id: 's2345678', sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'running',
        title: 'Run cloud dsh MCP tool: morde_web_read', summary: '', created_at: timestamp }],
      assistant_message: { ...secondOutput, status: 'streaming', task_revision: 1 },
    };
    const firstMessage = { ...message, content: '第一项任务：审批写入' };
    mockCommon({ conversations: [conversation], messages: [firstMessage, firstOutput, secondMessage, secondOutput] });
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [firstTask, secondTask], next_cursor: null, pending_count: 0 });
    const snapshots = new Map<string, Task>([[firstTask.id, firstTask], [secondTask.id, secondTask]]);
    vi.mocked(portalApi.task).mockImplementation(async (id) => {
      const snapshot = snapshots.get(id);
      if (!snapshot) throw new Error(`未知任务 ${id}`);
      return snapshot;
    });
    renderPage();

    const firstPanel = await findTaskActivity(firstTask.id);
    expect(within(firstPanel).queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();
    const conversationApproval = await screen.findByRole('region', { name: '需要批准的操作' });
    expect(conversationApproval.closest('.message-list')).not.toBeNull();
    const approvalApp = taskApprovalMcpAppDriver(within(conversationApproval).getByTitle('MCP App 操作审批') as HTMLIFrameElement);
    await approvalApp.initialize();
    expect(approvalApp.currentApproval()).toMatchObject({ title: '写入文件', object: '报告.md', content: '准备创建报告。' });
    const secondPanel = await findTaskActivity(secondTask.id);
    expect(within(secondPanel).queryByText('AI 正在处理…')).not.toBeInTheDocument();
    expect(within(secondPanel).getByRole('button', { name: '查看工作项：读取网页' })).toBeInTheDocument();
    expect(screen.getByText(firstOutput.content)).toBeInTheDocument();
    expect(screen.getByText(secondOutput.content)).toBeInTheDocument();
    expect(screen.getByText(firstOutput.content).closest('.message-list')?.querySelector('.task-activity')).toBeNull();
    expect(screen.getByText(secondOutput.content).closest('.message-list')?.querySelector('.task-activity')).toBeNull();

  });

  it('reloads conversation messages after an expired event cursor and resumes from the Task snapshot', async () => {
    const running = { ...task, status: 'running' as const, result: null, finished_at: null,
      event_sequence: 3, current_revision: 1, desired_revision: 1, current_revision_started: false };
    const recovered = { ...running, event_sequence: 11, current_revision_started: true,
      assistant_message: { ...reply, id: 'mcurrent', content: '当前回复', status: 'streaming' as const, task_revision: 1 } };
    const interrupted = { ...reply, id: 'moldreply', content: '断线期间保留的上一轮回复',
      output_status: 'interrupted' as const, output_task_revision: 0 };
    mockCommon({ conversations: [conversation], messages: [message] });
    let history: ConversationMessage[] = [message];
    vi.mocked(portalApi.conversationMessages).mockImplementation(async () => ({ items: history, next_cursor: null }));
    const getTask = vi.spyOn(portalApi, 'task').mockResolvedValue(running);
    renderPage();
    await findTaskActivity(task.id);
    await waitFor(() => expect(taskEventStreams).toHaveLength(1));

    history = [message, interrupted];
    getTask.mockResolvedValue(recovered);
    await act(async () => { taskEventStreams[0]!.send('task.snapshot_required', { sequence: 11 }); await new Promise((resolve) => setTimeout(resolve, 0)); });

    expect(await screen.findByText('断线期间保留的上一轮回复')).toBeInTheDocument();
    expect(await screen.findByText('当前回复')).toBeInTheDocument();
    await waitFor(() => expect(taskEventStreams).toHaveLength(2));
    expect(taskEventStreams[0]!.closed).toBe(true);
    expect(taskEventStreamAfter(taskEventStreams[1]!)).toEqual({ [task.id]: 11 });
  });

  it('explains an empty task while it is waiting to start without claiming work was done', async () => {
    const source = { ...message, actor_id: authUser.id, routing_status: 'routed' } as ConversationMessage;
    const starting: Task = { ...task, status: 'running', current_revision: 0, desired_revision: 0,
      current_revision_started: false, result: null, finished_at: null, steps: [], agents: [] };
    mockCommon({ conversations: [conversation], messages: [source], tasks: [starting] });
    vi.mocked(portalApi.task).mockResolvedValue(starting);
    renderPage();

    await openTaskDynamics();
    const taskCard = document.querySelector<HTMLElement>(`[data-task-id="${starting.id}"].task-activity-card`)!;
    await waitFor(() => expect(within(taskCard).getByRole('img', { name: '运行中' })).toHaveClass('is-running'));
    expect(taskCard.querySelector('small')).toBeNull();
    expect(within(taskCard).getByRole('button')).toHaveAccessibleName(/启动中/u);
    const activity = await findTaskActivity(task.id);
    expect(await within(activity).findByText('正在启动，暂时还没有工作记录。')).toBeInTheDocument();
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent('启动中');
    expect(within(activity).queryByText(/已完成|已读取|已搜索/u)).not.toBeInTheDocument();
  });

  it('does not show an empty state when another agent group has work items', async () => {
    const removeStyle = installTaskWorkEmptyStyle();
    try {
      const currentTask: Task = { ...task, status: 'failed', result: null, steps: [{
        summary_truncated: false, id: 's2222222', sequence: 1, attempt: 1, retryable: false,
        kind: 'verification', status: 'failed', title: '任务启动失败', agent_id: 'unknown-agent',
        summary: '服务端和任务执行环境的版本不匹配，任务未能开始；请联系管理员更新并核对执行环境。', created_at: timestamp,
      }], agents: [{ id: 'main-agent', parent_id: null, step_id: null, task_revision: 0, role: 'main',
        status: 'idle', observed_at: timestamp, display_name: 'MAIN' }] };
      mockCommon({ conversations: [conversation], messages: [message], tasks: [currentTask] });
      vi.mocked(portalApi.task).mockResolvedValue(currentTask);
      renderPage();

      const activity = await findTaskActivity(task.id);
      expect(within(activity).getByRole('button', { name: '查看工作项：任务启动失败' })).toBeVisible();
      await waitFor(() => expect(portalApi.taskActivityPage).toHaveBeenCalled());
      await waitFor(() => expect(within(activity).queryByText('正在读取已提交的 Agent 记录…')).not.toBeInTheDocument());
      const empty = within(activity).queryByText('暂时没有可展示的工作记录。');
      if (empty) expect(empty).not.toBeVisible();
    } finally {
      removeStyle();
    }
  });

  it.each(['another conversation', 'unavailable records', 'no records'] as const)(
    'decides the task empty state after checking all groups: %s', async (scenario) => {
      const removeStyle = installTaskWorkEmptyStyle();
      try {
        const mainID = 'main-agent';
        const childID = 'child-agent';
        const currentTask: Task = { ...task, status: 'completed', steps: [], agents: [
          { id: mainID, parent_id: null, step_id: null, task_revision: 0, role: 'main', status: 'idle', observed_at: timestamp,
            display_name: 'MAIN' },
          { id: childID, parent_id: mainID, step_id: null, task_revision: 0, role: 'subagent', status: 'idle', observed_at: timestamp,
            display_name: 'SUBAGENT 01' },
        ] };
        const conversationRecord = taskActivityRecord('child-conversation', { agent_id: childID,
          type: 'assistant_message', status: 'completed' });
        mockCommon({ conversations: [conversation], messages: [message], tasks: [currentTask] });
        vi.mocked(portalApi.task).mockResolvedValue(currentTask);
        vi.mocked(portalApi.taskActivityPage).mockImplementation(async (taskID, scope) => {
          const isChild = 'agentID' in scope && scope.agentID === childID;
          if (isChild && scenario === 'unavailable records') throw new ApiError({ message: 'unavailable', code: 'unavailable', status: 503 });
          return { task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
            scope: 'agentID' in scope ? 'agent' : 'unassigned',
            items: isChild && scenario === 'another conversation' ? [conversationRecord] : [], watermarks: [],
            watermark_cursor: 'synthetic-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null };
        });
        renderPage();

        const activity = await findTaskActivity(task.id);
        if (scenario === 'another conversation') {
          expect(await within(activity).findByRole('button', { name: '查看对话工作项' })).toBeVisible();
        } else if (scenario === 'unavailable records') {
          expect(await within(activity).findByText(/Agent 过程记录暂不可用/)).toBeVisible();
        }
        await waitFor(() => expect(within(activity).queryAllByText('正在读取已提交的 Agent 记录…')).toHaveLength(0));
        const empty = within(activity).getByText('暂时没有可展示的工作记录。');
        if (scenario === 'no records') expect(empty).toBeVisible();
        else expect(empty).not.toBeVisible();
      } finally {
        removeStyle();
      }
    });

  it('does not claim the task is empty while earlier work records can still be loaded', async () => {
    const removeStyle = installTaskWorkEmptyStyle();
    try {
      const currentTask: Task = { ...task, status: 'completed', steps: [], agents: [] };
      mockCommon({ conversations: [conversation], messages: [message], tasks: [currentTask] });
      vi.mocked(portalApi.task).mockResolvedValue(currentTask);
      vi.mocked(portalApi.taskActivityPage).mockImplementation(async (taskID, scope) => ({
        task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
        scope: 'agentID' in scope ? 'agent' : 'unassigned', items: [], watermarks: [],
        watermark_cursor: 'synthetic-watermark', next_after_cursor: null, has_more_after: false, next_cursor: 'older-page',
      }));
      renderPage();

      const activity = await findTaskActivity(task.id);
      expect(await within(activity).findByRole('button', { name: '读取更早记录' })).toBeVisible();
      expect(within(activity).getByText('暂时没有可展示的工作记录。')).not.toBeVisible();
    } finally {
      removeStyle();
    }
  });

  it('waits for the initial activity catch-up before reporting an empty task', async () => {
    const removeStyle = installTaskWorkEmptyStyle();
    try {
      const currentTask: Task = { ...task, status: 'completed', steps: [], agents: [] };
      const savedConversation = taskActivityRecord('later-record', { agent_id: null,
        type: 'assistant_message', status: 'completed' });
      mockCommon({ conversations: [conversation], messages: [message], tasks: [currentTask] });
      vi.mocked(portalApi.task).mockResolvedValue(currentTask);
      let finishCatchUp: ((value: Awaited<ReturnType<typeof portalApi.taskActivityPage>>) => void) | undefined;
      vi.mocked(portalApi.taskActivityPage).mockImplementation(async (taskID, scope, options = {}) => {
        if (options.afterCursor) return new Promise((resolvePage) => { finishCatchUp = resolvePage; });
        return { task_id: taskID, agent_id: 'agentID' in scope ? scope.agentID : null,
          scope: 'agentID' in scope ? 'agent' : 'unassigned', items: [], watermarks: [],
          watermark_cursor: 'synthetic-watermark', next_after_cursor: null, has_more_after: false, next_cursor: null };
      });
      renderPage();

      const activity = await findTaskActivity(task.id);
      await waitFor(() => expect(finishCatchUp).toBeDefined());
      expect(within(activity).getByText('正在读取已提交的 Agent 记录…')).toBeVisible();
      expect(within(activity).getByText('暂时没有可展示的工作记录。')).not.toBeVisible();
      await act(async () => finishCatchUp?.({ task_id: task.id, agent_id: null, scope: 'unassigned',
        items: [savedConversation], watermarks: [], watermark_cursor: 'next-watermark',
        next_after_cursor: null, has_more_after: false, next_cursor: null }));
      expect(await within(activity).findByRole('button', { name: '查看对话工作项' })).toBeVisible();
      expect(within(activity).getByText('暂时没有可展示的工作记录。')).not.toBeVisible();
    } finally {
      removeStyle();
    }
  });

  it('names known tool actions from their recorded identity without exposing unknown or restricted details', async () => {
    const baseStep = { summary_truncated: false, attempt: 1, retryable: false, kind: 'tool' as const,
      status: 'succeeded' as const, summary: 'internal_arguments: do-not-show', created_at: timestamp,
      detail_state: 'not_recorded' as const };
    const currentTask: Task = { ...task, status: 'completed', steps: [
      { ...baseStep, id: 's1111111', sequence: 1, title: 'Update task plan', tool_name: 'morde_task_plan_update' },
      { ...baseStep, id: 's2222222', sequence: 2, title: 'Run dependency tool', tool_name: 'shell_exec' },
      { ...baseStep, id: 's3333333', sequence: 3, title: 'internal raw title', tool_name: 'private_tool_name' },
      { ...baseStep, id: 's4444444', sequence: 4, title: 'Run cloud dsh tool: morde_web_read', tool_name: 'shell_exec',
        summary: 'The cloud dsh tool completed and its result was saved.' },
      { ...baseStep, id: 's5555555', sequence: 5, title: 'Workspace action', tool_name: 'morde_workspace_read', detail_state: 'restricted' },
      { ...baseStep, id: 's6666666', sequence: 6, title: 'Run cloud dsh MCP tool: lookup', tool_name: 'shell_exec' },
    ] };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [currentTask] });
    vi.mocked(portalApi.task).mockResolvedValue(currentTask);
    vi.spyOn(portalApi, 'taskStepDetail').mockImplementation(async (_taskID, stepID) => ({
      task_id: task.id, step_id: stepID, event_sequence: currentTask.event_sequence,
      tool_name: stepID === 's2222222' ? 'shell_exec' : '',
      detail_state: 'not_recorded', object: null, input: null, result: null, truncated: false,
    }));
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const actions = [...activity.querySelectorAll<HTMLElement>('[data-task-step-id]')];
    expect(actions.map(row => row.querySelector('strong')?.textContent)).toEqual(['更新工作计划', '运行命令', '使用工具', '使用工具', '使用工具', '使用工具']);
    expect(activity.querySelector('[data-task-step-id="s4444444"]')).not.toHaveTextContent('网页已读取');
    expect(activity).not.toHaveTextContent(/Run dependency tool|private_tool_name|internal raw title|internal_arguments/u);
    await user.click(actions[1]!);
    expect(activity).toHaveTextContent('没有保存工具记录。');
    expect(portalApi.taskStepDetail).not.toHaveBeenCalled();
  });

  it.each([
    '当前模型的工具调用能力尚未确认可用，暂时无法联网查询；请检查模型连接或换用已确认支持工具的模型。',
    '本次使用的是仅文本模式，无法联网查询；请使用支持工具的模型重新发起。',
    '网页搜索或读取工具当前不可用或未获授权，无法完成联网查询；请检查工具配置和权限。',
    '无法核实当前模型的工具调用能力，暂时不能联网查询；请检查模型连接。',
    '任务在开始前遇到问题，尚未开始执行；请稍后重试或联系管理员排查。',
    '任务启动信息未通过执行环境校验，请联系管理员检查服务和执行环境的版本。',
    '服务端和任务执行环境的版本不匹配，任务未能开始；请联系管理员更新并核对执行环境。',
  ])('shows the confirmed startup failure explanation: %s', async (explanation) => {
    const failedTask: Task = { ...task, status: 'failed', result: null, steps: [{
      summary_truncated: false, id: 's2345678', sequence: 1, attempt: 1, retryable: false,
      kind: 'verification', status: 'failed', title: '任务启动失败', summary: explanation, created_at: timestamp,
    }] };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [failedTask] });
    vi.mocked(portalApi.task).mockResolvedValue(failedTask);
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const item = within(activity).getByRole('button', { name: '查看工作项：任务启动失败' });
    expect(item).toHaveTextContent(explanation.split('；')[0]!);
    await user.click(item);
    expect(within(activity).getByText(explanation)).toBeInTheDocument();
    expect(activity).not.toHaveTextContent('当前记录没有可确认的失败原因');
  });

  it('does not pass through an unfamiliar startup failure summary', async () => {
    const failedTask: Task = { ...task, status: 'failed', result: null, steps: [{
      summary_truncated: false, id: 's2345678', sequence: 1, attempt: 1, retryable: false,
      kind: 'verification', status: 'failed', title: '任务启动失败', summary: 'internal_secret: probe_failure', created_at: timestamp,
    }] };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [failedTask] });
    vi.mocked(portalApi.task).mockResolvedValue(failedTask);
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const item = within(activity).getByRole('button', { name: '查看工作项：任务启动失败' });
    expect(activity).not.toHaveTextContent('internal_secret');
    await user.click(item);
    expect(activity).toHaveTextContent('具体原因暂未确认');
    expect(activity).not.toHaveTextContent('internal_secret');
  });

  it('explains recovery and unfamiliar internal work without exposing raw diagnostics', async () => {
    const interrupted: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'dsh_recovery_unresolved', current_step: 's2345678', steps: [{
        summary_truncated: false, id: 's2345678', sequence: 1, attempt: 1, retryable: false,
        kind: 'verification', status: 'unknown', title: 'Review cloud task recovery',
        summary: 'The recovered cloud task could not be safely resumed; it has been paused for review.', created_at: timestamp,
      }, {
        summary_truncated: false, id: 's3456789', sequence: 2, attempt: 1, retryable: false,
        kind: 'verification', status: 'unknown', title: 'Internal dispatch failure',
        summary: 'Worker rejected event; diagnostic_reason: probe_failure.', created_at: timestamp,
      }] };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [interrupted] });
    vi.mocked(portalApi.task).mockResolvedValue(interrupted);
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const recovery = within(activity).getByRole('button', { name: '查看工作项：任务恢复' });
    expect(recovery).toHaveTextContent('任务中断，暂时无法确认结果');
    expect(within(activity).getByRole('button', { name: '查看工作项：核对处理状态' })).toBeInTheDocument();
    expect(activity).not.toHaveTextContent(/The recovered cloud task|Worker rejected|Internal dispatch|diagnostic_reason/u);
    await user.click(recovery);
    expect(activity).toHaveTextContent('任务中断，暂时无法确认结果');
    expect(activity).not.toHaveTextContent(/The recovered cloud task|diagnostic_reason/u);
  });

  it.each([
    ['模型调用结果待核对', '模型调用的结果或用量尚未确认'],
    ['模型服务认证未通过', '模型服务的认证或授权未通过'],
    ['模型服务暂时限流', '模型服务暂时限流'],
    ['当前模型无法读取附件', '当前模型无法读取附件'],
    ['回复已中断', '已显示的部分回复与模型最终结果不一致'],
    ['模型重试已耗尽', '模型服务暂时无法恢复'],
    ['任务恢复失败', '先前操作是否完成仍需核对'],
  ])('keeps the recorded %s recovery cause understandable', async (title, explanation) => {
    const interrupted: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'dsh_recovery_unresolved', steps: [{
        summary_truncated: false, id: 's2345678', sequence: 1, attempt: 1, retryable: false,
        kind: 'verification', status: 'unknown', title, summary: 'private runtime data: probe_failure',
        tool_name: 'internal_sensitive_name', created_at: timestamp,
      }] };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [interrupted] });
    vi.mocked(portalApi.task).mockResolvedValue(interrupted);
    const read = vi.spyOn(portalApi, 'taskStepDetail');
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const item = within(activity).getByRole('button', { name: `查看工作项：${title}` });
    expect(item).toHaveTextContent(explanation);
    expect(activity).not.toHaveTextContent(/private runtime data|internal_sensitive_name/u);
    await user.click(item);
    expect(activity).toHaveTextContent(explanation);
    expect(activity).not.toHaveTextContent(/private runtime data|internal_sensitive_name/u);
    expect(read).not.toHaveBeenCalled();
  });

  it.each([
    '任务恢复时，执行环境未接受启动信息；先前操作是否完成仍需核对。请联系管理员检查服务和执行环境版本。',
    '任务恢复时发现服务端和执行环境的版本不匹配；先前操作是否完成仍需核对。请联系管理员检查并更新执行环境。',
  ])('shows a confirmed recovery cause without claiming past actions did not run: %s', async (explanation) => {
    const interrupted: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'dsh_recovery_unresolved', steps: [{
        summary_truncated: false, id: 's2345678', sequence: 1, attempt: 1, retryable: false,
        kind: 'verification', status: 'unknown', title: '任务恢复失败', summary: explanation, created_at: timestamp,
      }] };
    mockCommon({ conversations: [conversation], messages: [message], tasks: [interrupted] });
    vi.mocked(portalApi.task).mockResolvedValue(interrupted);
    const user = userEvent.setup();
    renderPage();

    const activity = await findTaskActivity(task.id);
    const item = within(activity).getByRole('button', { name: '查看工作项：任务恢复失败' });
    expect(item).toHaveTextContent(explanation);
    expect(item).toHaveTextContent('先前操作是否完成仍需核对');
    await user.click(item);
    expect(within(activity).getByText(explanation)).toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /重试/u })).not.toBeInTheDocument();
  });

  it('does not repeat the formal failure reply as an internal delivery card', async () => {
    const failureReply: ConversationMessage = { ...reply, content: '这次查询没有完成，暂时无法确认中断的原因。' };
    const interrupted: Task = { ...task, status: 'waiting_user', result: failureReply.content,
      current_revision: 0, desired_revision: 0, finished_at: null, waiting_reason: 'dsh_recovery_unresolved',
      outcome: { version: 1, state: 'published', task_revision: 0, kind: 'stage', message_id: failureReply.id } };
    mockCommon({ conversations: [conversation], messages: [message, failureReply], tasks: [interrupted] });
    vi.mocked(portalApi.task).mockResolvedValue(interrupted);
    renderPage();

    const article = await screen.findByRole('article', { name: 'Morde 的回复' });
    expect(article).toHaveTextContent(failureReply.content);
    await waitFor(() => expect(screen.queryByRole('region', { name: '当前修订正式交付摘要' })).not.toBeInTheDocument());
    expect(screen.getAllByText(failureReply.content)).toHaveLength(1);
    expect(screen.queryByText(/Task 修订|阶段回复|当前修订验证状态|查看验证依据与候选/u)).not.toBeInTheDocument();
  });

  it('keeps task work items beside the composer without the removed progress section', async () => {
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'running', result: null, finished_at: null });
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '当前进展' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /绑定.*任务/ })).not.toBeInTheDocument();
    const messageList = screen.getByText(reply.content).closest('.message-list');
    expect(messageList?.querySelector('.task-activity')).toBeNull();
    const composer = screen.getByRole('region', { name: '发送对话消息' });
    const send = within(composer).getByRole('button', { name: '发送' });
    expect(send).toBeInTheDocument();
    for (const label of ['暂停任务', '停止任务', '补充任务']) {
      expect(within(activity).queryByRole('button', { name: label })).not.toBeInTheDocument();
    }
    expect(screen.queryByText('消息将追加到当前任务，并沿用当前模型和目标。')).not.toBeInTheDocument();
  });

  it('keeps the conversation scroll position steady when only task progress changes', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const running = { ...task, status: 'running' as const, result: null, finished_at: null };
    vi.spyOn(portalApi, 'task').mockResolvedValue(running);
    const { container, client } = renderPage();
    await findTaskActivity(task.id);

    const viewport = container.querySelector('.conversation-view');
    if (!(viewport instanceof HTMLElement)) throw new Error('conversation viewport not found');
    let scrollTop = 160;
    const writeScrollTop = vi.fn((value: number) => { scrollTop = value; });
    Object.defineProperties(viewport, {
      scrollHeight: { configurable: true, value: 900 },
      clientHeight: { configurable: true, value: 400 },
      scrollTop: { configurable: true, get: () => scrollTop, set: writeScrollTop },
    });

    await act(async () => {
      client.setQueryData(['task', task.id], {
        ...running, event_sequence: running.event_sequence + 1,
        current_revision: 1, desired_revision: 1, current_revision_started: true,
      });
    });

    expect(client.getQueryData<Task>(['task', task.id])?.current_revision_started).toBe(true);
    expect(writeScrollTop).not.toHaveBeenCalled();
    expect(scrollTop).toBe(160);
  });

  it('shows persisted unverified-recovery status without inventing an assistant reply', async () => {
    const pending = { ...message, id: 'm2345678', content: '继续', task_id: undefined, related_task_id: undefined,
      delivery_status: 'pending' as const };
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [source, pending] });
    const interrupted = { ...task, status: 'waiting_user' as const, result: null, finished_at: null,
      waiting_reason: 'dsh_recovery_unresolved', current_step: 's2345678', steps: [{
        summary_truncated: false,
        id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool' as const, status: 'succeeded' as const,
        title: '检索当前消息', summary: '已校验并检索原文全部 32 页，返回 3 个相关片段。', created_at: timestamp,
      }, {
        summary_truncated: false,
        id: 's2345678', sequence: 2, attempt: 1, retryable: false, kind: 'verification' as const, status: 'unknown' as const,
        title: 'Review cloud task recovery',
        summary: 'The model request could not be verified (category: unauthorized_tool); retry after checking the model connection. failure_stage: model_response_validation. diagnostic_reason: tool_not_in_task_allowlist. tool_name: morde_mcp_unsafe. tool_dispatched: false.',
        created_at: timestamp,
      }] };
    vi.spyOn(portalApi, 'task').mockResolvedValue(interrupted);
    renderPage();

    const activity = await findTaskActivity(task.id);
    const recoveryItem = within(activity).getByRole('button', { name: '查看工作项：任务恢复' });
    expect(recoveryItem).toHaveTextContent('模型服务未返回可确认的结果');
    await userEvent.setup().click(recoveryItem);
    expect(within(activity).getByRole('heading', { level: 3 })).toHaveAccessibleDescription('状态待确认');
    expect(screen.queryByText(/category:/)).not.toBeInTheDocument();
    expect(screen.queryByText('Review cloud task recovery')).not.toBeInTheDocument();
    expect(screen.queryByRole('status', { name: 'Morde 的回复' })).not.toBeInTheDocument();
    expect(screen.getByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '查看任务工作项' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '等待接收' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /暂停任务|停止任务|补充任务/u })).not.toBeInTheDocument();
    expect(screen.getByRole('textbox', { name: '消息内容' })).toBeEnabled();
  });

  it('shows persisted task status when the published marker has no visible assistant message', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 8, result_message_published: true,
      attention: { kind: 'result_unverified', reason: 'do-not-display-provider-diagnostic', action: null, event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: 'Morde 的回复' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '查看任务工作项' })).toBeInTheDocument();
    expect(screen.queryByText('do-not-display-provider-diagnostic')).not.toBeInTheDocument();
    const activity = await findTaskActivity(task.id);
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent('未能确认结果');
    expect(within(activity).queryByRole('button', { name: /暂停任务|停止任务|补充任务|再试一次/u })).not.toBeInTheDocument();
  });

  it('shows a conservative task status when the recovery attention snapshot is missing', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const waitingTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 8, attention: null,
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: 'Morde 的回复' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '查看任务工作项' })).toBeInTheDocument();
  });

  it('keeps unverified status on the original Task message when a later related message exists', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const relatedFollowup = { ...message, id: 'm2345678', sequence: 2, task_id: undefined,
      related_task_id: task.id, actor_id: undefined, content: '我再补充一句' } as unknown as ConversationMessage;
    const waitingTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 8, attention: null,
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source, relatedFollowup] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: 'Morde 的回复' })).not.toBeInTheDocument();
  });

  it('does not infer a task status from ambiguous acknowledgement anchors', async () => {
    const source = { ...message, actor_id: authUser.id, agent_acknowledged: true } as ConversationMessage;
    const laterSource = { ...message, id: 'm2345679', sequence: 2, actor_id: authUser.id,
      agent_acknowledged: true, content: '同一任务的后续请求' } as ConversationMessage;
    const waitingTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 8, attention: null,
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source, laterSource] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    await screen.findAllByRole('article', { name: '你的消息' });
    expect(screen.queryByRole('status', { name: 'Morde 的回复' })).not.toBeInTheDocument();
    expect(screen.queryByRole('status', { name: '任务状态：未能确认结果' })).not.toBeInTheDocument();
  });

  it('shows the Task summary status when Task detail cannot be loaded', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const summary: TaskSummary = {
      ...task, status: 'waiting_user', result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: undefined, attention: undefined,
    } as unknown as TaskSummary;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [summary] });
    vi.spyOn(portalApi, 'task').mockRejectedValue(new Error('task detail unavailable'));
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: 'Morde 的回复' })).not.toBeInTheDocument();
    expect(screen.queryByText('task detail unavailable')).not.toBeInTheDocument();
  });

  it('does not duplicate an unverified-result reply when its applied assistant message is visible', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const terminalReply = { ...reply, task_id: task.id, delivery_status: 'applied' as const };
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 8, result_message_published: true,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source, terminalReply], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    renderPage();

    expect(await screen.findByText('你好！')).toBeInTheDocument();
    expect(screen.queryByRole('group', { name: 'Morde 的任务结果说明' })).not.toBeInTheDocument();
  });

  it('replaces the unverified task status when the applied assistant message arrives later', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 8, result_message_published: true,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    const { client } = renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    const queryKey = ['conversation-messages', conversation.id] as const;
    await waitFor(() => expect(client.getQueryData(queryKey)).toBeDefined());
    const current = client.getQueryData<{ pages: Array<{ items: ConversationMessage[] }>; pageParams: unknown[] }>(queryKey);
    expect(current).toBeDefined();
    const terminalReply = { ...reply, id: 'm7654333', sequence: 3, content: '真实诊断回复已送达。',
      task_id: task.id, delivery_status: 'applied' as const };

    act(() => client.setQueryData(queryKey, {
      ...current!,
      pages: current!.pages.map((page, index) => index === 0
        ? { ...page, items: [...page.items, terminalReply] }
        : page),
    }));

    expect(await screen.findByText('真实诊断回复已送达。')).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: '任务状态：未能确认结果' })).not.toBeInTheDocument();
    expect(screen.queryByRole('group', { name: 'Morde 的任务结果说明' })).not.toBeInTheDocument();
    expect(screen.getAllByRole('article', { name: 'Morde 的回复' })).toHaveLength(1);
  });

  it('observes the confirmed final message only when the original conversation is visible', async () => {
    const userMessage = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const finalMessage: ConversationMessage = {
      ...reply, id: 'm7654321', sequence: 3, task_id: task.id, output_status: 'completed',
      output_task_revision: 2, output_result_event_sequence: 9, delivery_status: 'applied', content: '待追踪的最终回复',
    };
    const partialMessage: ConversationMessage = {
      ...finalMessage, id: 'm7654320', sequence: 2, output_status: 'streaming', content: '不能当最终的片段',
    };
    const completedTask = {
      ...task, initiator_id: authUser.id, status: 'completed', current_revision: 2, desired_revision: 2, finished_at: timestamp,
      result_message_pending: false, result_message_published: true, event_sequence: 9,
      assistant_message: { ...finalMessage, task_revision: 2, result_event_sequence: 9, status: 'completed' },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [userMessage, partialMessage, finalMessage], tasks: [completedTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(completedTask);
    let visibility: DocumentVisibilityState = 'hidden';
    const spy = vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility);
    const listener = vi.fn();
    window.addEventListener('morde:conversation-final-applied', listener);
    try {
      renderPage();
      expect(await screen.findByText('待追踪的最终回复')).toBeInTheDocument();
      expect(listener).not.toHaveBeenCalled();
      visibility = 'visible';
      fireEvent(document, new Event('visibilitychange'));
      await waitFor(() => expect(listener).toHaveBeenCalledTimes(1));
      expect(listener).toHaveBeenCalledWith(expect.objectContaining({ detail: {
        conversationID: conversation.id, taskID: task.id, revision: 2, messageID: finalMessage.id,
      } }));
      fireEvent(document, new Event('visibilitychange'));
      expect(listener).toHaveBeenCalledTimes(1);
    } finally {
      window.removeEventListener('morde:conversation-final-applied', listener);
      spy.mockRestore();
    }
  });

  it('does not settle the pending revision when the previous final message arrived first', async () => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const oldReply: ConversationMessage = { ...reply, id: 'm7654321', sequence: 2, task_id: task.id,
      content: '上一修订的结果', output_status: 'completed', delivery_status: 'applied',
      output_task_revision: 1, output_result_event_sequence: 7 };
    const revised = { ...task, initiator_id: authUser.id, status: 'running', current_revision: 1,
      desired_revision: 2, result_message_pending: false, result_message_published: true, event_sequence: 9,
      assistant_message: { ...oldReply, task_revision: 1, result_event_sequence: 7, status: 'completed' },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source, oldReply], tasks: [revised] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(revised);
    const fetchMessages = vi.spyOn(portalApi, 'conversationMessages');
    const listener = vi.fn();
    window.addEventListener('morde:conversation-final-applied', listener);
    try {
      renderPage();
      expect(await screen.findByText('上一修订的结果')).toBeInTheDocument();
      const afterFirstRead = fetchMessages.mock.calls.length;
      await waitFor(() => expect(fetchMessages.mock.calls.length).toBeGreaterThan(afterFirstRead), { timeout: 3000 });
      expect(listener).not.toHaveBeenCalled();
    } finally {
      window.removeEventListener('morde:conversation-final-applied', listener);
    }
  });

  it('waits for an in-flight message reload before polling a published task reply again', async () => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const terminalReply: ConversationMessage = { ...reply, id: 'm7654334', sequence: 3, content: '这次搜索请求没有执行。',
      task_id: task.id, delivery_status: 'applied', sources: [{ user_message_id: source.id, task_id: task.id,
        task_revision: 1, event_sequence: 9, content: '这次搜索请求没有执行。' }] };
    const publishedTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 9, result_message_pending: false, result_message_published: true,
      assistant_message: { ...reply, task_id: task.id, task_revision: 1, result_event_sequence: 9, status: 'completed' as const },
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 9 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [publishedTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(publishedTask);

    let finishReload!: (value: Awaited<ReturnType<typeof portalApi.conversationMessages>>) => void;
    let messageFetches = 0;
    vi.spyOn(portalApi, 'conversationMessages').mockImplementation(async () => {
      messageFetches++;
      if (messageFetches === 1) return { items: [source], next_cursor: null };
      if (messageFetches === 2) {
        return await new Promise((resolve) => { finishReload = resolve; });
      }
      return { items: [source, terminalReply], next_cursor: null };
    });
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    await waitFor(() => expect(messageFetches).toBe(2), { timeout: 3000 });
    await new Promise((resolve) => setTimeout(resolve, 1200));
    expect(messageFetches).toBe(2);

    await act(async () => { finishReload({ items: [source, terminalReply], next_cursor: null }); });
    expect(await screen.findByText('这次搜索请求没有执行。', {}, { timeout: 5_000 })).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: '任务状态：未能确认结果' })).not.toBeInTheDocument();
  });

  it.each([
    { status: 'failed', reason: 'model_call_failed', text: '任务失败原因已整理并送达。' },
    { status: 'waiting_user', reason: 'legacy_requirements_unresolved', text: '现有记录不足以核对哪些旧要求仍适用，范围不明确的工作已暂停。' },
  ] as const)('refreshes the open conversation after terminal delivery for $reason', async ({ status, reason, text }) => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const terminalTask = { ...task, status, result: null, waiting_reason: reason,
      finished_at: timestamp, event_sequence: 9, assistant_message: null,
      result_message_pending: false, result_message_published: false } as unknown as Task;
    const terminalReply: ConversationMessage = { ...reply, id: 'm7654335', sequence: 3,
      content: text, task_id: task.id, delivery_status: 'applied' };
    mockCommon({ conversations: [conversation], messages: [source] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(terminalTask);
    let messageFetches = 0;
    vi.spyOn(portalApi, 'conversationMessages').mockImplementation(async () => {
      messageFetches++;
      return messageFetches < 3
        ? { items: [source], next_cursor: null }
        : { items: [source, terminalReply], next_cursor: null };
    });
    renderPage();

    expect(await screen.findByRole('article', { name: '你的消息' })).toBeInTheDocument();
    expect(await screen.findByText(text, {}, { timeout: 5_000 })).toBeInTheDocument();
    expect(messageFetches).toBe(3);
  });

  it('blocks sending while the desktop session is offline even if other requests report recovery', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    let listener: ((value: unknown) => void) | undefined;
    Object.defineProperty(window, 'morde', { configurable: true, value: {
      portalSessionState: vi.fn().mockResolvedValue({ connected: false }),
      onPortalSessionState: (callback: (value: unknown) => void) => { listener = callback; return () => { listener = undefined; }; },
    } });
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.type(composer, '连接恢复后发送');
    act(() => window.dispatchEvent(new CustomEvent('morde:api-network-recovered')));
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled();
    expect(screen.getByText('网络已断开，恢复连接后才能发送消息。')).toBeInTheDocument();
    act(() => listener?.({ connected: true }));
    act(() => window.dispatchEvent(new CustomEvent('morde:api-network-recovered')));
    await waitFor(() => expect(screen.getByRole('button', { name: '发送' })).toBeEnabled());
  });

  it('reads a terminal reply saved while offline on reconnect without resending the original request', async () => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const plan = { ...reply, id: 'm7654341', sequence: 2, content: '先核对来源。', task_id: task.id,
      message_kind: 'task_start_plan' } as ConversationMessage;
    const terminalReply: ConversationMessage = { ...reply, id: 'm7654342', sequence: 3,
      content: '已核对来源，但没有生成摘要。无需你操作。', task_id: task.id };
    const terminalTask: Task = { ...task, status: 'failed', result: null, waiting_reason: 'model_call_failed',
      finished_at: timestamp, event_sequence: 9, assistant_message: null,
      result_message_pending: false, result_message_published: false };
    mockCommon({ conversations: [conversation], messages: [source, plan], tasks: [terminalTask] });
    vi.mocked(portalApi.task).mockResolvedValue(terminalTask);
    const retry = vi.spyOn(portalApi, 'retryConversationMessageProcessing');
    const submitTask = vi.spyOn(portalApi, 'submitTask');
    const retryModelRecovery = vi.spyOn(portalApi, 'retryTaskModelRecovery');
    const retryStep = vi.spyOn(portalApi, 'retryTaskStep');
    let published = false;
    const readMessages = vi.mocked(portalApi.conversationMessages).mockImplementation(async () => ({
      items: published ? [source, plan, terminalReply] : [source, plan],
      next_cursor: null,
    }));
    const { client, unmount } = renderPage();
    const queryKey = ['conversation-messages', conversation.id];

    try {
      expect(await screen.findByText(plan.content)).toBeInTheDocument();
      await waitFor(() => expect(client.getQueryState(queryKey)?.fetchStatus).toBe('idle'));
      act(() => onlineManager.setOnline(false));
      published = true;
      const beforeReconnect = readMessages.mock.calls.length;
      await waitFor(() => expect(client.getQueryState(queryKey)?.fetchStatus).toBe('paused'), { timeout: 3_000 });
      expect(readMessages).toHaveBeenCalledTimes(beforeReconnect);
      expect(screen.queryByText(terminalReply.content)).not.toBeInTheDocument();

      act(() => onlineManager.setOnline(true));
      expect(await screen.findByText(terminalReply.content)).toBeInTheDocument();

      // Another network transition reads the same durable message ID; it
      // must neither append another bubble nor replay a user mutation.
      await waitFor(() => expect(client.getQueryState(queryKey)?.fetchStatus).toBe('idle'));
      const beforeSecondReconnect = readMessages.mock.calls.length;
      act(() => onlineManager.setOnline(false));
      act(() => onlineManager.setOnline(true));
      await waitFor(() => expect(readMessages.mock.calls.length).toBeGreaterThan(beforeSecondReconnect));
      await waitFor(() => expect(client.getQueryState(queryKey)?.fetchStatus).toBe('idle'));
      expect(screen.getAllByText(terminalReply.content)).toHaveLength(1);
      expect(readMessages).toHaveBeenLastCalledWith(conversation.id, undefined);
      expect(portalApi.acceptConversationMessage).not.toHaveBeenCalled();
      expect(retry).not.toHaveBeenCalled();
      expect(submitTask).not.toHaveBeenCalled();
      expect(retryModelRecovery).not.toHaveBeenCalled();
      expect(retryStep).not.toHaveBeenCalled();
    } finally {
      unmount();
      onlineManager.setOnline(true);
    }
  });

  it('keeps refreshing after a start plan and a late reply from an older revision', async () => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const startPlan: ConversationMessage = { ...reply, id: 'm7654337', sequence: 2,
      content: '我先核对资料。', task_id: task.id, message_kind: 'task_start_plan', delivery_status: 'applied' };
    const staleReply: ConversationMessage = { ...reply, id: 'm7654338', sequence: 3,
      content: '上一轮的迟到答复。', task_id: task.id, output_task_revision: 1, output_result_event_sequence: 8,
      delivery_status: 'applied' };
    const currentReply: ConversationMessage = { ...reply, id: 'm7654339', sequence: 4,
      content: '这一轮的实际结果。', delivery_status: 'applied',
      sources: [{ user_message_id: source.id, task_id: task.id, task_revision: 2, event_sequence: 9,
        content: '这一轮的实际结果。' }] };
    const terminalTask: Task = { ...task, status: 'failed', current_revision: 2, desired_revision: 2,
      event_sequence: 9, result_message_pending: false, result_message_published: true, assistant_message: null };
    mockCommon({ conversations: [conversation], messages: [source], tasks: [terminalTask] });
    vi.mocked(portalApi.task).mockResolvedValue(terminalTask);
    const read = vi.spyOn(portalApi, 'conversationMessages')
      .mockResolvedValueOnce({ items: [source, startPlan, staleReply], next_cursor: null })
      .mockResolvedValue({ items: [source, startPlan, staleReply, currentReply], next_cursor: null });
    const dispatch = vi.spyOn(portalApi, 'acceptConversationMessage');
    renderPage();
    expect(await screen.findByText(currentReply.content, {}, { timeout: 5_000 })).toBeInTheDocument();
    expect(screen.getAllByText(currentReply.content)).toHaveLength(1);
    await new Promise((resolve) => setTimeout(resolve, 1_100));
    expect(read).toHaveBeenCalledTimes(2);
    expect(dispatch).not.toHaveBeenCalled();
  });

  it.each(['streaming', 'interrupted'] as const)(
    'does not count an applied %s fragment from the active revision as the final Task reply',
    async (outputStatus) => {
      const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
      const fragment: ConversationMessage = { ...reply, id: 'm7654301', sequence: 2,
        content: '我已经找到第一份资料，接下来……', task_id: task.id, delivery_status: 'applied',
        output_status: outputStatus, output_task_revision: 2 };
      const terminalReply: ConversationMessage = { ...reply, id: 'm7654302', sequence: 3,
        content: '已读到第一份资料；第二份未能核实。', task_id: task.id, delivery_status: 'applied',
        sources: [{ user_message_id: source.id, task_id: task.id, task_revision: 2, event_sequence: 9,
          content: '已读到第一份资料；第二份未能核实。' }] };
      const terminalTask: Task = { ...task, status: 'failed', current_revision: 2, desired_revision: 2,
        event_sequence: 9, result_message_pending: false, result_message_published: true, assistant_message: null };
      mockCommon({ conversations: [conversation], messages: [source, fragment], tasks: [terminalTask] });
      vi.mocked(portalApi.task).mockResolvedValue(terminalTask);
      const partialPage = { items: [source, fragment], next_cursor: null };
      const read = vi.spyOn(portalApi, 'conversationMessages')
        .mockResolvedValueOnce(partialPage)
        // The immediate Task-finished invalidation can race the outbox.
        .mockResolvedValueOnce(partialPage)
        .mockResolvedValue({ items: [source, fragment, terminalReply], next_cursor: null });
      const dispatch = vi.spyOn(portalApi, 'acceptConversationMessage');

      renderPage();

      expect(await screen.findByText(fragment.content)).toBeInTheDocument();
      expect(await screen.findByText(terminalReply.content, {}, { timeout: 3_000 })).toBeInTheDocument();
      expect(screen.getAllByText(terminalReply.content)).toHaveLength(1);
      expect(screen.getByText(fragment.content)).toBeInTheDocument();
      await new Promise((resolve) => setTimeout(resolve, 1_050));
      expect(read).toHaveBeenCalledTimes(3);
      expect(dispatch).not.toHaveBeenCalled();
    },
  );

  it('refreshes a terminal-delivery reply for another public unresolved waiting reason', async () => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const waitingTask = { ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'tool_result_unknown',
      finished_at: null, event_sequence: 9, assistant_message: null,
      pending_request: null, clarification_request: null,
      result_message_pending: false, result_message_published: false } as unknown as Task;
    const terminalReply: ConversationMessage = { ...reply, id: 'm7654336', sequence: 3,
      content: '工具操作结果仍未确认，原因已整理。', task_id: task.id, delivery_status: 'applied' };
    mockCommon({ conversations: [conversation], messages: [source] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    let messageFetches = 0;
    vi.spyOn(portalApi, 'conversationMessages').mockImplementation(async () => {
      messageFetches++;
      return messageFetches === 1
        ? { items: [source], next_cursor: null }
        : { items: [source, terminalReply], next_cursor: null };
    });
    renderPage();

    expect(await screen.findByRole('article', { name: '你的消息' })).toBeInTheDocument();
    expect(await screen.findByText('工具操作结果仍未确认，原因已整理。', {}, { timeout: 5_000 })).toBeInTheDocument();
    expect(messageFetches).toBe(2);
  });

  it('does not let a stale assistant reply from before the source message hide the recovery explanation', async () => {
    const priorReply = { ...reply, id: 'm7654332', sequence: 1, task_id: task.id,
      delivery_status: 'applied' as const };
    const source = { ...message, sequence: 2, actor_id: authUser.id } as ConversationMessage;
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 8, result_message_published: true,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [priorReply, source], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: 'Morde 的回复' })).not.toBeInTheDocument();
  });

  it('does not attach an unverified-result reply to another user’s message', async () => {
    const otherUserMessage = { ...message, actor_id: 'u7654321' } as ConversationMessage;
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 8, result_message_published: true,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [otherUserMessage], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    renderPage();

    await screen.findByRole('article', { name: '你的消息' });
    expect(screen.queryByRole('status', { name: 'Morde 的回复' })).not.toBeInTheDocument();
    expect(screen.queryByRole('status', { name: '任务状态：未能确认结果' })).not.toBeInTheDocument();
  });

  it('offers a fenced model recovery retry only for the current server-confirmed retry snapshot', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const retryableTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'model_call_failed', finished_at: null,
      current_revision: 4, desired_revision: 4, event_sequence: 8,
      attention: { kind: 'paused_retryable', reason: 'retry_available', action: 'retry', event_sequence: 8 },
    } as unknown as Task;
    const recoveringTask = {
      ...retryableTask, status: 'queued' as const, event_sequence: 9,
      attention: { kind: 'recovering', reason: 'recovery_scheduled', action: null, event_sequence: 9 },
    } as unknown as Task;
    let latestTask = retryableTask;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [retryableTask] });
    vi.spyOn(portalApi, 'task').mockImplementation(async () => latestTask);
    let finishRetry: ((value: Task) => void) | undefined;
    const retry = vi.spyOn(portalApi, 'retryTaskModelRecovery').mockImplementation(async () => new Promise((resolve) => {
      finishRetry = resolve;
    }));
    const { client } = renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：已暂停，可重试' })).toBeInTheDocument();
    const activity = await findTaskActivity(task.id);
    const inlineStatus = screen.getByRole('status', { name: '任务状态：已暂停，可重试' });
    const inlineRetry = within(inlineStatus).getByRole('button', { name: '重试任务' });
    expect(within(activity).queryByRole('button', { name: '重试任务' })).not.toBeInTheDocument();
    expect(inlineRetry).toBeEnabled();

    await userEvent.setup().click(inlineRetry);
    await waitFor(() => expect(retry).toHaveBeenCalledWith(task.id,
      { expected_revision: 4, expected_event_sequence: 8 }, expect.any(String)));
    expect(inlineRetry).toBeDisabled();
    latestTask = recoveringTask;
    await act(async () => { finishRetry?.(recoveringTask); });

    expect(await screen.findByText('已提交任务恢复请求，正在更新最新状态。')).toBeInTheDocument();
    await waitFor(() => expect(client.getQueryData<Task>(['task', task.id])?.event_sequence).toBe(9));
    await waitFor(() => expect(screen.queryByRole('button', { name: '重试任务' })).not.toBeInTheDocument());
    expect(screen.getByRole('status', { name: '任务状态：正在恢复' })).toBeInTheDocument();
  });

  it('shows a model capacity wait as an automatic retry with no user action', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const waitingTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'model_budget_capacity',
      finished_at: null, event_sequence: 8,
      attention: { kind: 'recovering', reason: 'model_budget_capacity', action: null, event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [waitingTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：等待模型容量' }))
      .toHaveTextContent('系统会在等待期限内自动重试');
    const activity = await findTaskActivity(task.id);
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent('等待模型容量');
    expect(within(activity).queryByRole('button', { name: /重试任务|补充任务|审批/u })).not.toBeInTheDocument();
  });

  it('shows a durable external wait with its requirements, wake conditions, and schedule', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const waitingTask = {
      ...task, status: 'queued' as const, result: null, finished_at: null,
      current_revision: 4, desired_revision: 4, waiting_reason: 'external_conditions',
      external_wait: {
        task_revision: 4, wait_sequence: 2, state: 'active' as const,
        requirements: ['确认隔离副本中的预览可以正常打开。'],
        wake_event_types: ['device_online', 'workspace_changed'] as const,
        recheck_at: '2026-10-22T09:30:00.000Z', expires_at: '2026-10-23T09:30:00.000Z', expiry_action: 'pause' as const,
      },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [waitingTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    const { client } = renderPage();

    const wait = await screen.findByRole('status', { name: '任务状态：等待外部条件' });
    expect(wait).toHaveTextContent('确认隔离副本中的预览可以正常打开。');
    expect(wait).toHaveTextContent('电脑重新上线');
    expect(wait).toHaveTextContent('工作区内容变化');
    expect(wait).toHaveTextContent('下次复查');
    expect(wait).toHaveTextContent('到期后，任务会暂停');
    expect(wait).not.toHaveTextContent(/wait_sequence|rq_internal|internal_operation/);
    expect(within(wait).queryByRole('button', { name: /重试任务|补充任务|审批/u })).not.toBeInTheDocument();

    await act(async () => {
      client.setQueryData<Task>(['task', task.id], {
        ...waitingTask, status: 'running', event_sequence: (waitingTask.event_sequence ?? 0) + 1,
        waiting_reason: null, external_wait: undefined,
      });
    });
    await waitFor(() => expect(screen.queryByRole('status', { name: '任务状态：等待外部条件' })).not.toBeInTheDocument());
  });

  it('shows a queued step wait without claiming that the task has not started', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const waitingTask = {
      ...task, status: 'queued' as const, result: null, finished_at: null,
      current_revision: 4, desired_revision: 4, waiting_reason: 'plan_step_waits', steps: [],
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [waitingTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent('等待步骤条件');
    expect(activity).toHaveTextContent('任务中的步骤正在等待条件。');
    expect(activity).not.toHaveTextContent(/plan_step_waits|等待开始处理/u);
  });

  it.each([
    ['step_wait_source_changed', '等待来源需要处理', '重新授权或更换来源'],
    ['step_wait_authorization_changed', '任务授权需要处理', '任务原有授权已不可用'],
    ['step_wait_deadline_reached', '等待期限已到', '已到约定期限'],
  ])('shows a factual step wait issue without inventing an action: %s', async (reason, label, detail) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const waitingTask = {
      ...task, status: 'queued' as const, result: null, finished_at: null, event_sequence: 8,
      current_revision: 4, desired_revision: 4, waiting_reason: 'plan_step_waits',
      attention: { kind: 'needs_user_action', reason, action: null, event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [waitingTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    const status = await screen.findByRole('status', { name: `任务状态：${label}` });
    expect(status).toHaveTextContent(detail);
    expect(within(status).queryByRole('button', { name: /审批|确认|补充|重试/u })).not.toBeInTheDocument();
  });

  it('refreshes step wait attention when its durable wait event arrives', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const waitingTask = {
      ...task, status: 'queued' as const, result: null, finished_at: null, event_sequence: 8,
      current_revision: 4, desired_revision: 4, waiting_reason: 'plan_step_waits', attention: null,
    } as unknown as Task;
    let current = waitingTask;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [waitingTask] });
    vi.spyOn(portalApi, 'task').mockImplementation(async () => current);
    renderPage();
    await findTaskActivity(task.id);
    await waitFor(() => expect(taskEventStreams.length).toBeGreaterThan(0));
    current = { ...waitingTask, event_sequence: 9,
      attention: { kind: 'needs_user_action', reason: 'step_wait_source_changed', action: null, event_sequence: 9 } } as unknown as Task;
    await act(async () => { taskEventStreams[0]!.send('task.wait', { task_id: task.id, sequence: 9 }); });
    expect(await screen.findByRole('status', { name: '任务状态：等待来源需要处理' })).toHaveTextContent('重新授权或更换来源');
  });

  it.each([
    ['ready', 'queued', 'external_conditions', '等待服务端复查', 'ready'],
    ['expired', 'paused', 'external_conditions_expired', '等待已到期，任务已暂停', 'expired'],
  ] as const)('explains an external wait in the %s state', async (_name, status, waitingReason, label, waitState) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const waitingTask = {
      ...task, status, result: null, finished_at: null,
      current_revision: 4, desired_revision: 4, waiting_reason: waitingReason,
      external_wait: {
        task_revision: 4, wait_sequence: 2, state: waitState,
        requirements: ['等待指定电脑恢复连接。'], wake_event_types: ['device_online'],
        recheck_at: null, expires_at: '2026-10-23T09:30:00.000Z', expiry_action: status === 'paused' ? 'pause' : 'resume',
      },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [waitingTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    const wait = await screen.findByRole('status', { name: `任务状态：${label}` });
    expect(wait).toHaveTextContent('等待指定电脑恢复连接。');
    expect(wait).toHaveTextContent('电脑重新上线');
    if (status === 'paused') expect(wait).toHaveTextContent('到期时间');
    else {
      expect(wait).toHaveTextContent('外部条件是否满足仍待核实');
      expect(wait).not.toHaveTextContent(/匹配信号|确认满足/u);
    }
  });

  it('hides external wait details from an older Task revision', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const staleWaitTask = {
      ...task, status: 'queued' as const, result: null, finished_at: null,
      current_revision: 4, desired_revision: 4, waiting_reason: 'external_conditions',
      external_wait: {
        task_revision: 3, wait_sequence: 1, state: 'active' as const,
        requirements: ['旧修订的要求'], wake_event_types: ['device_online'] as const,
        recheck_at: '2026-10-22T09:30:00.000Z', expires_at: '2026-10-23T09:30:00.000Z', expiry_action: 'pause' as const,
      },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [staleWaitTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(staleWaitTask);
    renderPage();

    await screen.findByRole('article', { name: '你的消息' });
    expect(screen.queryByRole('status', { name: /任务状态：等待外部条件|任务状态：等待服务端复查/u })).not.toBeInTheDocument();
    expect(screen.queryByText('旧修订的要求')).not.toBeInTheDocument();
  });

  it.each(['result', 'verification', 'verify'] as const)('explains the current minimal-diff delivery pause for a %s step', async (kind) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const blocked: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'minimal_diff_violation', current_revision: 2, desired_revision: 2,
      current_step: 's2345678', event_sequence: 8,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
      steps: [{ id: 's2345678', sequence: 4, attempt: 1, retryable: false, kind, status: 'unknown',
        title: 'Complete cloud task', summary: '实际改动超出了计划范围，已暂停交付。涉及文件：obsolete.txt、src/fix.go',
        summary_truncated: false, task_revision: 2, detail_state: 'not_recorded', created_at: timestamp },
      { id: 's3456789', sequence: 1, attempt: 1, retryable: false, kind: 'result', status: 'unknown',
        title: 'Complete cloud task', summary: '实际改动超出了计划范围，已暂停交付。涉及文件：old-revision.txt',
        summary_truncated: false, task_revision: 1, detail_state: 'not_recorded', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [source], tasks: [blocked] });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    renderPage();

    const status = await screen.findByRole('status', { name: '任务状态：实际改动超出计划范围，已暂停交付' });
    expect(status).toHaveTextContent('obsolete.txt');
    expect(status).toHaveTextContent('src/fix.go');
    expect(status).not.toHaveTextContent(/fixture-secret|old-revision\.txt|未能确认结果|这项工作已完成/u);
    const activity = await findTaskActivity(task.id);
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent('实际改动超出计划范围，已暂停交付');
    expect(activity).toHaveTextContent('obsolete.txt');
    expect(activity).not.toHaveTextContent(/fixture-secret|old-revision\.txt|未能确认结果|结果暂时无法确认/u);
    if (kind !== 'result') {
      await userEvent.click(within(activity).getByRole('button', { name: '查看工作项：核对改动范围' }));
      expect(activity).toHaveTextContent('已暂停交付');
      expect(activity).toHaveTextContent('obsolete.txt');
      expect(activity).not.toHaveTextContent(/fixture-secret|结果暂时无法确认/u);
    }
  });

  it('keeps a 120-character minimal-diff summary whole in every view', async () => {
    const prefix = '实际改动超出了计划范围，已暂停交付。涉及文件：';
    const file = `scope-${'x'.repeat(120 - Array.from(prefix).length - 'scope-.txt'.length)}.txt`;
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const blocked: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'minimal_diff_violation', current_revision: 2, desired_revision: 2,
      current_step: 's2345678', event_sequence: 8,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
      steps: [{ id: 's2345678', sequence: 4, attempt: 1, retryable: false, kind: 'verification', status: 'unknown',
        title: 'Complete cloud task', summary: prefix + file, summary_truncated: false, task_revision: 2,
        detail_state: 'not_recorded', created_at: timestamp }] };
    expect(Array.from(blocked.steps[0]!.summary)).toHaveLength(120);
    mockCommon({ conversations: [conversation], messages: [source], tasks: [blocked] });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    renderPage();

    const status = await screen.findByRole('status', { name: '任务状态：实际改动超出计划范围，已暂停交付' });
    expect(status).toHaveTextContent(file);
    const activity = await findTaskActivity(task.id);
    expect(activity).toHaveTextContent(file);
    const row = within(activity).getByRole('button', { name: '查看工作项：核对改动范围' });
    expect(row).not.toHaveTextContent('scope-');
    await userEvent.click(row);
    expect(activity).toHaveTextContent(file);
  });

  it('omits paths if redaction would truncate a minimal-diff summary', async () => {
    const prefix = '实际改动超出了计划范围，已暂停交付。涉及文件：';
    const file = `token=x,scope-${'x'.repeat(120 - Array.from(prefix).length - 'token=x,scope-.txt'.length)}.txt`;
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const blocked: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'minimal_diff_violation', current_revision: 2, desired_revision: 2,
      current_step: 's2345678', event_sequence: 8,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
      steps: [{ id: 's2345678', sequence: 4, attempt: 1, retryable: false, kind: 'verification', status: 'unknown',
        title: 'Complete cloud task', summary: prefix + file, summary_truncated: false, task_revision: 2,
        detail_state: 'not_recorded', created_at: timestamp }] };
    expect(Array.from(blocked.steps[0]!.summary)).toHaveLength(120);
    mockCommon({ conversations: [conversation], messages: [source], tasks: [blocked] });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    renderPage();

    const status = await screen.findByRole('status', { name: '任务状态：实际改动超出计划范围，已暂停交付' });
    expect(status).not.toHaveTextContent(/token=x|scope-|涉及文件/u);
    const activity = await findTaskActivity(task.id);
    expect(activity).not.toHaveTextContent(/token=x|scope-|涉及文件/u);
    await userEvent.click(within(activity).getByRole('button', { name: '查看工作项：核对改动范围' }));
    expect(activity).not.toHaveTextContent(/token=x|scope-|涉及文件/u);
  });

  it('omits all paths if a minimal-diff summary needs sensitive-data redaction', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const blocked: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'minimal_diff_violation', current_revision: 2, desired_revision: 2,
      current_step: 's2345678', event_sequence: 8,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
      steps: [{ id: 's2345678', sequence: 4, attempt: 1, retryable: false, kind: 'verification', status: 'unknown',
        title: 'Complete cloud task', summary: '实际改动超出了计划范围，已暂停交付。涉及文件：public.txt、src/token=fixture-secret',
        summary_truncated: false, task_revision: 2, detail_state: 'not_recorded', created_at: timestamp }] };
    mockCommon({ conversations: [conversation], messages: [source], tasks: [blocked] });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    renderPage();

    const status = await screen.findByRole('status', { name: '任务状态：实际改动超出计划范围，已暂停交付' });
    expect(status).not.toHaveTextContent(/public\.txt|token=|fixture-secret|涉及文件/u);
    const activity = await findTaskActivity(task.id);
    expect(activity).not.toHaveTextContent(/public\.txt|token=|fixture-secret|涉及文件/u);
    await userEvent.click(within(activity).getByRole('button', { name: '查看工作项：核对改动范围' }));
    expect(activity).not.toHaveTextContent(/public\.txt|token=|fixture-secret|涉及文件/u);
  });

  const blockedScopeStep: Task['steps'][number] = {
    id: 's2345678', sequence: 4, attempt: 1, retryable: false, kind: 'result', status: 'unknown',
    title: 'Complete cloud task', summary: '实际改动超出了计划范围，已暂停交付。涉及文件：stale-path.txt',
    summary_truncated: false, task_revision: 2, detail_state: 'not_recorded', created_at: timestamp,
  };
  it('explains a verified minimal-diff violation when no file paths are available', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const blocked: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'minimal_diff_violation', current_revision: 2, desired_revision: 2,
      current_step: 's2345678', event_sequence: 8,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
      steps: [{ ...blockedScopeStep, summary: '实际改动超出了计划范围，已暂停交付。' }] };
    mockCommon({ conversations: [conversation], messages: [source], tasks: [blocked] });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    renderPage();

    const status = await screen.findByRole('status', { name: '任务状态：实际改动超出计划范围，已暂停交付' });
    expect(status).toHaveTextContent('实际改动超出了计划范围，已暂停交付。');
    expect(status).not.toHaveTextContent(/涉及文件|stale-path|未能确认结果/u);
  });

  it('describes unverified file-operation records without claiming a change occurred', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const blocked: Task = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'minimal_diff_violation', current_revision: 2, desired_revision: 2,
      current_step: 's2345678', event_sequence: 8,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
      steps: [{ ...blockedScopeStep, kind: 'verification', summary: '文件操作记录超出了计划范围，已暂停交付。' }] };
    mockCommon({ conversations: [conversation], messages: [source], tasks: [blocked] });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    renderPage();

    const status = await screen.findByRole('status', { name: '任务状态：文件操作记录超出计划范围，已暂停交付' });
    expect(status).toHaveTextContent('文件操作记录超出了计划范围，已暂停交付。');
    expect(status).not.toHaveTextContent(/实际改动|未能确认结果|stale-path/u);
    const activity = await findTaskActivity(task.id);
    expect(activity).toHaveTextContent('文件操作记录超出了计划范围');
    expect(activity).not.toHaveTextContent(/实际改动|未能确认结果|stale-path/u);
    await userEvent.click(within(activity).getByRole('button', { name: '查看工作项：核对改动范围' }));
    expect(activity).toHaveTextContent('文件操作记录超出了计划范围');
    expect(activity).not.toHaveTextContent(/实际改动|stale-path/u);
  });

  it.each([
    ['an older Task revision', { desired_revision: 3 }],
    ['an older step revision', { steps: [{ ...blockedScopeStep, task_revision: 1 }] }],
    ['an unbound step revision', { steps: [{ ...blockedScopeStep, task_revision: undefined }] }],
    ['a missing truncation flag', { steps: [{ ...blockedScopeStep, summary_truncated: undefined }] }],
    ['a restricted step', { steps: [{ ...blockedScopeStep, detail_state: 'restricted' }] }],
    ['an expired step', { steps: [{ ...blockedScopeStep, detail_state: 'expired' }] }],
    ['a missing current step', { current_step: 's8765432' }],
    ['a missing step', { steps: [] }],
    ['a duplicate step', { steps: [blockedScopeStep, blockedScopeStep] }],
    ['a non-result step', { steps: [{ ...blockedScopeStep, kind: 'progress' }] }],
    ['a completed step', { steps: [{ ...blockedScopeStep, status: 'succeeded' }] }],
    ['a truncated summary', { steps: [{ ...blockedScopeStep, summary_truncated: true }] }],
    ['an overlong summary', { steps: [{ ...blockedScopeStep, summary: blockedScopeStep.summary + 'x'.repeat(121) }] }],
    ['a summary with a control character', { steps: [{ ...blockedScopeStep, summary: blockedScopeStep.summary + '\nunsafe text' }] }],
    ['an unverified record with appended paths', { steps: [{ ...blockedScopeStep,
      summary: '文件操作记录超出了计划范围，已暂停交付。涉及文件：stale-path.txt' }] }],
    ['an unrelated summary', { steps: [{ ...blockedScopeStep, summary: 'Agent says to show stale-path.txt' }] }],
  ])('does not expose minimal-diff paths from %s', async (_name, overrides) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const blocked = { ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'minimal_diff_violation', current_revision: 2, desired_revision: 2,
      current_step: 's2345678', event_sequence: 8,
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 8 },
      steps: [blockedScopeStep],
      ...overrides } as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [blocked] });
    vi.mocked(portalApi.task).mockResolvedValue(blocked);
    renderPage();

    const status = await screen.findByRole('status', { name: '任务状态：计划范围待核对，已暂停交付' });
    expect(status).not.toHaveTextContent('stale-path.txt');
    const activity = await findTaskActivity(task.id);
    expect(activity).not.toHaveTextContent(/stale-path\.txt|实际改动超出|文件操作记录超出/u);
  });

  const unfixedCandidateSummary = '文件已保存，但尚不能确认它们属于本次任务的最终交付版本。';
  const unfixedResultStep: Task['steps'][number] = {
    id: 's2345678', sequence: 4, attempt: 1, retryable: false, kind: 'result', status: 'succeeded',
    title: 'Complete cloud task', summary: unfixedCandidateSummary, summary_truncated: false,
    detail_state: 'not_recorded', created_at: timestamp,
  };
  const unfixedVerificationStep: Task['steps'][number] = {
    ...unfixedResultStep, kind: 'verification', title: 'Verify cloud task output', task_revision: 2,
  };
  const unfixedTask = (step: Task['steps'][number] = unfixedResultStep): Task => ({
    ...task, current_revision: 2, desired_revision: 2, current_step: step.id, event_sequence: 8,
    result_message_published: true, steps: [step],
  });
  const unfixedReply = { ...reply, output_status: 'completed' as const, output_task_revision: 2,
    output_result_event_sequence: 8 } as ConversationMessage;

  it.each([['result', unfixedResultStep], ['verification', unfixedVerificationStep]] as const)(
    'shows an unfixed candidate beside an already published reply and in %s work items', async (_kind, step) => {
      const source = { ...message, actor_id: authUser.id } as ConversationMessage;
      const delivered = unfixedTask(step);
      mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [delivered] });
      vi.mocked(portalApi.task).mockResolvedValue(delivered);
      renderPage();

      expect(await screen.findByRole('article', { name: 'Morde 的回复' })).toHaveTextContent(unfixedReply.content);
      expect(await screen.findByRole('status', { name: '任务状态：交付版本未固定' })).toHaveTextContent(unfixedCandidateSummary);
      const activity = await findTaskActivity(task.id);
      const heading = activity.querySelector<HTMLElement>('.task-item-heading');
      expect(heading).not.toBeNull();
      expect(within(heading!).queryByRole('img')).not.toBeInTheDocument();
      expect(within(heading!).getByRole('heading')).toHaveAccessibleDescription('交付版本未固定');
      expect(activity.querySelector('.task-activity-status')).toHaveTextContent('交付版本未固定');
      expect(activity).toHaveTextContent(unfixedCandidateSummary);
      if (step.kind === 'verification') {
        const item = within(activity).getByRole('button', { name: '查看工作项：核对交付版本' });
        expect(within(item).getByRole('img', { name: '待核对' })).toBeInTheDocument();
        await userEvent.click(item);
        expect(within(activity).getByRole('heading', { level: 3 })).toHaveAccessibleDescription('待核对');
        expect(activity).toHaveTextContent(unfixedCandidateSummary);
      }
    },
  );

  it.each(['restricted', 'expired'] as const)(
    'keeps the unfixed notice when only the step detail is %s', async (detailState) => {
      const source = { ...message, actor_id: authUser.id } as ConversationMessage;
      const delivered = unfixedTask({ ...unfixedVerificationStep, detail_state: detailState });
      mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [delivered] });
      vi.mocked(portalApi.task).mockResolvedValue(delivered);
      renderPage();

      expect(await screen.findByRole('status', { name: '任务状态：交付版本未固定' })).toHaveTextContent(unfixedCandidateSummary);
      const activity = await findTaskActivity(task.id);
      const heading = activity.querySelector<HTMLElement>('.task-item-heading');
      expect(heading).not.toBeNull();
      expect(within(heading!).queryByRole('img')).not.toBeInTheDocument();
      expect(within(heading!).getByRole('heading')).toHaveAccessibleDescription('交付版本未固定');
    },
  );

  it.each(['same step', 'new revision'] as const)(
    'removes an unfixed notice after a fixed result replaces it in the %s', async (change) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const delivered = unfixedTask(unfixedVerificationStep);
    mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [delivered] });
    vi.mocked(portalApi.task).mockResolvedValue(delivered);
    const { client } = renderPage();
    expect(await screen.findByRole('status', { name: '任务状态：交付版本未固定' })).toBeInTheDocument();

    await act(async () => {
      const fixed = change === 'same step'
        ? { ...delivered, event_sequence: 9, steps: [{ ...unfixedVerificationStep, summary: 'The final Workspace output was verified.' }] }
        : { ...delivered, event_sequence: 9, current_revision: 3, desired_revision: 3, current_step: 's3456789',
          steps: [unfixedVerificationStep, { ...unfixedResultStep, id: 's3456789', sequence: 5,
            summary: 'The cloud dsh session completed and its process tree stopped.' }] };
      client.setQueryData(['task', task.id], fixed);
    });

    await waitFor(() => expect(screen.queryByRole('status', { name: '任务状态：交付版本未固定' })).not.toBeInTheDocument());
    const activity = await findTaskActivity(task.id);
    expect(activity).not.toHaveTextContent(unfixedCandidateSummary);
    },
  );

  it('restores the unfixed notice from Task details after reopening the conversation', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const delivered = unfixedTask();
    mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [delivered] });
    vi.mocked(portalApi.task).mockResolvedValue(delivered);
    const first = renderPage();
    expect(await screen.findByRole('status', { name: '任务状态：交付版本未固定' })).toBeInTheDocument();
    first.unmount();

    renderPage();
    expect(await screen.findByRole('status', { name: '任务状态：交付版本未固定' })).toHaveTextContent(unfixedCandidateSummary);
  });

  it.each([
    ['a running task', { status: 'running' }],
    ['a different desired revision', { desired_revision: 3 }],
    ['a missing current revision', { current_revision: undefined }],
    ['a missing current step', { current_step: 's3456789' }],
    ['a duplicate step identity', { steps: [unfixedVerificationStep, unfixedVerificationStep] }],
    ['a stale verification revision', { steps: [{ ...unfixedVerificationStep, task_revision: 1 }] }],
    ['an unbound verification revision', { steps: [{ ...unfixedVerificationStep, task_revision: undefined }] }],
    ['a mismatched result revision', { steps: [{ ...unfixedResultStep, task_revision: 1 }] }],
    ['a different kind', { steps: [{ ...unfixedVerificationStep, kind: 'progress' }] }],
    ['a different title', { steps: [{ ...unfixedVerificationStep, title: '检查其他内容' }] }],
    ['an unfinished step', { steps: [{ ...unfixedVerificationStep, status: 'unknown' }] }],
    ['a truncated summary', { steps: [{ ...unfixedVerificationStep, summary_truncated: true }] }],
    ['an appended summary', { steps: [{ ...unfixedVerificationStep, summary: `${unfixedCandidateSummary} token=fixture-secret` }] }],
  ])('does not treat %s as a current unfixed candidate', async (_name, override) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const value = { ...unfixedTask(unfixedVerificationStep), ...override } as Task;
    mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [value] });
    vi.mocked(portalApi.task).mockResolvedValue(value);
    renderPage();

    await screen.findByRole('article', { name: 'Morde 的回复' });
    const activity = await findTaskActivity(task.id);
    expect(screen.queryByRole('status', { name: '任务状态：交付版本未固定' })).not.toBeInTheDocument();
    expect(activity).not.toHaveTextContent(unfixedCandidateSummary);
    expect(activity).not.toHaveTextContent('fixture-secret');
  });

  it('keeps a failed tool and its failure reason when its summary resembles an unfixed candidate', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const failedStep: Task['steps'][number] = { ...unfixedVerificationStep, kind: 'tool', title: 'shell_exec',
      tool_name: 'shell_exec', status: 'failed', failure_reason: 'tool_execution_failed', detail_state: 'available' };
    const value = unfixedTask(failedStep);
    mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [value] });
    vi.mocked(portalApi.task).mockResolvedValue(value);
    renderPage();

    const activity = await findTaskActivity(task.id);
    const item = within(activity).getByRole('button', { name: '查看工作项：运行命令' });
    expect(within(item).getByRole('img', { name: '失败' })).toBeInTheDocument();
    expect(item).toHaveTextContent('工具执行已确认失败');
    expect(item).not.toHaveTextContent('记录待核对');
    expect(item).not.toHaveTextContent(unfixedCandidateSummary);
    await userEvent.click(item);
    expect(within(activity).getByRole('heading', { level: 3 })).toHaveAccessibleDescription('失败');
    expect(within(activity).getByText('原因：工具执行已确认失败。')).toBeInTheDocument();
  });

  it('keeps a failed verification without a recorded reason as failed', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const failedStep: Task['steps'][number] = { ...unfixedVerificationStep, status: 'failed' };
    const value = unfixedTask(failedStep);
    mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [value] });
    vi.mocked(portalApi.task).mockResolvedValue(value);
    renderPage();

    const activity = await findTaskActivity(task.id);
    const item = within(activity).getByRole('button', { name: '查看工作项：核对处理状态' });
    expect(within(item).getByRole('img', { name: '失败' })).toBeInTheDocument();
    expect(item).toHaveTextContent('此步骤执行失败');
    expect(item).not.toHaveTextContent(unfixedCandidateSummary);
    await userEvent.click(item);
    expect(within(activity).getByRole('heading', { level: 3 })).toHaveAccessibleDescription('失败');
    expect(within(activity).getByText('原因：步骤失败，但当前记录没有可确认的失败原因。')).toBeInTheDocument();
  });

  it('keeps a cancelled step cancelled when its summary resembles an unfixed candidate', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const cancelledStep: Task['steps'][number] = { ...unfixedVerificationStep, status: 'cancelled' };
    const value = unfixedTask(cancelledStep);
    mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [value] });
    vi.mocked(portalApi.task).mockResolvedValue(value);
    renderPage();

    const activity = await findTaskActivity(task.id);
    const item = within(activity).getByRole('button', { name: '查看工作项：核对处理状态' });
    expect(within(item).getByRole('img', { name: '已取消' })).toBeInTheDocument();
    expect(item).toHaveTextContent('此步骤已取消');
    expect(item).not.toHaveTextContent(unfixedCandidateSummary);
    await userEvent.click(item);
    expect(within(activity).getByRole('heading', { level: 3 })).toHaveAccessibleDescription('已取消');
  });

  it.each([
    ['failed validation', { validation: { state: 'FAIL' } }, '检查未通过'],
    ['failed result review', { result_review: { state: 'failed', source_task_id: task.id, source_task_revision: 2,
      source_event_sequence: 8, reply_message_id: null, trigger_message_id: 'mreview01' } }, '未能回复'],
  ])('keeps %s as a failed work-item state alongside the unfixed notice', async (_name, override, failureLabel) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const value = { ...unfixedTask(), ...override } as Task;
    mockCommon({ conversations: [conversation], messages: [source, unfixedReply], tasks: [value] });
    vi.mocked(portalApi.task).mockResolvedValue(value);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：交付版本未固定' })).toBeInTheDocument();
    const activity = await findTaskActivity(task.id);
    const heading = activity.querySelector<HTMLElement>('.task-item-heading');
    expect(heading).not.toBeNull();
    expect(within(heading!).queryByRole('img')).not.toBeInTheDocument();
    expect(within(heading!).getByRole('heading')).toHaveAccessibleDescription(new RegExp(failureLabel));
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent(failureLabel);
    expect(activity).toHaveTextContent(unfixedCandidateSummary);
  });

  it('explains when a model capacity wait is invalidated and paused', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const pausedTask = {
      ...task, status: 'paused' as const, result: null, waiting_reason: 'model_budget_capacity_invalidated',
      finished_at: null, event_sequence: 8,
      attention: { kind: 'interrupted', reason: 'model_budget_capacity_invalidated', action: null, event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [pausedTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(pausedTask);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：运行条件已变化，已暂停' }))
      .toHaveTextContent('授权或模型运行条件发生变化');
    const activity = await findTaskActivity(task.id);
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent('运行条件已变化，已暂停');
    expect(within(activity).queryByRole('button', { name: /重试任务|补充任务|审批/u })).not.toBeInTheDocument();
  });

  it.each([
    ['stale event sequence', { kind: 'paused_retryable', reason: 'retry_available', action: 'retry', event_sequence: 7 }],
    ['unverified result', { kind: 'result_unverified', reason: 'outcome_unknown', action: 'retry', event_sequence: 8 }],
    ['unsupported retry reason', { kind: 'paused_retryable', reason: 'unknown', action: 'retry', event_sequence: 8 }],
  ])('does not offer model recovery retry for a %s attention snapshot', async (_caseName, attention) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const ineligibleTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'model_call_unknown', finished_at: null,
      current_revision: 4, desired_revision: 4, event_sequence: 8, attention,
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [ineligibleTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(ineligibleTask);
    const retry = vi.spyOn(portalApi, 'retryTaskModelRecovery');
    renderPage();

    await screen.findByRole('article', { name: '你的消息' });
    expect(screen.queryByRole('button', { name: '重试任务' })).not.toBeInTheDocument();
    expect(retry).not.toHaveBeenCalled();
  });

  it.each([
    ['server denied the action', { kind: 'needs_user_action', reason: 'approval_required', action: null, event_sequence: 8 }],
    ['the attention snapshot is stale', { kind: 'needs_user_action', reason: 'approval_required', action: 'approve', event_sequence: 7 }],
  ])('does not show a pending approval as actionable when %s', async (_caseName, attention) => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const,
      title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件',
      disclosures: unknownApprovalDisclosures, expires_at: null };
    const waitingTask = {
      ...task, status: 'waiting_user' as const, result: null, finished_at: null, event_sequence: 8,
      waiting_reason: 'approval_required', pending_request: approval,
      attention,
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [waitingTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：已中断' })).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();
    expect(screen.queryByText('需要你操作')).not.toBeInTheDocument();
  });

  it('lets the user approve the exact step gate while independent task work keeps running', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const,
      wait_scope: 'step' as const, blocked_step_id: 's2345678', task_revision: 1,
      title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件',
      disclosures: unknownApprovalDisclosures, expires_at: null };
    const runningTask = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 8,
      current_revision: 1, desired_revision: 1, pending_request: approval,
      steps: [{ id: 's2345678', sequence: 2, attempt: 1, retryable: false, kind: 'tool', status: 'waiting_user',
        title: '等待本次操作批准', summary: '准备创建报告。', summary_truncated: false, created_at: timestamp, task_revision: 1 }],
      attention: { kind: 'needs_user_action', reason: 'approval_required', action: 'approve', event_sequence: 8 } } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [runningTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(runningTask);
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval').mockResolvedValue({ task_id: task.id,
      action: 'respond', status: 'running', unsettled_operation_ids: [] });
    renderPage();

    const card = await screen.findByRole('region', { name: '需要批准的操作' });
    await submitTaskApprovalMcpAppDecision(within(card).getByTitle('MCP App 操作审批') as HTMLIFrameElement, 'approve');
    await waitFor(() => expect(respond).toHaveBeenCalledWith(task.id, approval.id,
      { version: approval.version, decision: 'approve' }, expect.any(String)));
  });

  it('lets the user approve the exact step gate after the task parks for user input', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const,
      wait_scope: 'step' as const, blocked_step_id: 's2345678', task_revision: 1,
      title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件',
      disclosures: unknownApprovalDisclosures, expires_at: null };
    const parkedTask = { ...task, status: 'waiting_user' as const, result: null, finished_at: null, event_sequence: 8,
      current_revision: 1, desired_revision: 1, current_step: 's2345678', waiting_reason: 'approval_required', pending_request: approval,
      steps: [{ id: 's2345678', sequence: 2, attempt: 1, retryable: false, kind: 'tool', status: 'waiting_user',
        title: '等待本次操作批准', summary: '准备创建报告。', summary_truncated: false, created_at: timestamp, task_revision: 1 }],
      attention: { kind: 'needs_user_action', reason: 'approval_required', action: 'approve', event_sequence: 8 } } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [parkedTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(parkedTask);
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval').mockResolvedValue({ task_id: task.id,
      action: 'respond', status: 'queued', unsettled_operation_ids: [] });
    renderPage();

    const card = await screen.findByRole('region', { name: '需要批准的操作' });
    await submitTaskApprovalMcpAppDecision(within(card).getByTitle('MCP App 操作审批') as HTMLIFrameElement, 'approve');
    await waitFor(() => expect(respond).toHaveBeenCalledWith(task.id, approval.id,
      { version: approval.version, decision: 'approve' }, expect.any(String)));
  });

  it('lets the user answer the exact step clarification while independent task work keeps running', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const clarification = { id: 'k7654321', version: 2, call_id: 'ask-user', question: 'Which source should I use?',
      wait_scope: 'step' as const, blocked_step_id: 's2345678', task_revision: 1 };
    const runningTask = { ...task, status: 'running' as const, result: null, finished_at: null, event_sequence: 8,
      current_revision: 1, desired_revision: 1, clarification_request: clarification,
      steps: [{ id: 's2345678', sequence: 2, attempt: 1, retryable: false, kind: 'clarification', status: 'waiting_user',
        title: '等待补充信息', summary: clarification.question, summary_truncated: false, created_at: timestamp, task_revision: 1 }],
      attention: { kind: 'needs_user_action', reason: 'clarification_required', action: 'clarify', event_sequence: 8 } } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [runningTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(runningTask);
    const answer = vi.spyOn(portalApi, 'answerTaskInput').mockResolvedValue({ task_id: task.id,
      action: 'answer_input', status: 'running', unsettled_operation_ids: [] });
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    await user.type(within(card).getByRole('textbox', { name: '澄清问题答复' }), 'Use the current release notes.');
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    await waitFor(() => expect(answer).toHaveBeenCalledWith(task.id, {
      clarification_id: clarification.id, clarification_version: clarification.version, answer: 'Use the current release notes.',
    }, expect.any(String)));
  });

  it('lets the user answer the exact step clarification after the task parks for user input', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const clarification = { id: 'k7654321', version: 2, call_id: 'ask-user', question: 'Which source should I use?',
      wait_scope: 'step' as const, blocked_step_id: 's2345678', task_revision: 1 };
    const parkedTask = { ...task, status: 'waiting_user' as const, result: null, finished_at: null, event_sequence: 8,
      current_revision: 1, desired_revision: 1, current_step: 's2345678', waiting_reason: 'clarification_required',
      clarification_request: clarification,
      steps: [{ id: 's2345678', sequence: 2, attempt: 1, retryable: false, kind: 'clarification', status: 'waiting_user',
        title: '等待补充信息', summary: clarification.question, summary_truncated: false, created_at: timestamp, task_revision: 1 }],
      attention: { kind: 'needs_user_action', reason: 'clarification_required', action: 'clarify', event_sequence: 8 } } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [parkedTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(parkedTask);
    const answer = vi.spyOn(portalApi, 'answerTaskInput').mockResolvedValue({ task_id: task.id,
      action: 'answer_input', status: 'queued', unsettled_operation_ids: [] });
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    await user.type(within(card).getByRole('textbox', { name: '澄清问题答复' }), 'Use the current release notes.');
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    await waitFor(() => expect(answer).toHaveBeenCalledWith(task.id, {
      clarification_id: clarification.id, clarification_version: clarification.version, answer: 'Use the current release notes.',
    }, expect.any(String)));
  });

  it('does not show a clarification action when the Task has no active clarification request', async () => {
    const waitingTask = {
      ...task, status: 'waiting_user' as const, result: null, finished_at: null, event_sequence: 8,
      waiting_reason: 'clarification_required', clarification_request: null,
      attention: { kind: 'needs_user_action', reason: 'clarification_required', action: 'clarify', event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [{ ...message, actor_id: authUser.id } as ConversationMessage], tasks: [waitingTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    renderPage();

    expect(await screen.findByRole('status', { name: '任务状态：已中断' })).toBeInTheDocument();
    expect(screen.queryByText('需要你操作')).not.toBeInTheDocument();
    expect(screen.queryByRole('region', { name: '对话中的澄清请求' })).not.toBeInTheDocument();
  });

  it('refreshes the inline Task attention from the latest Task snapshot', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, finished_at: null, event_sequence: 8,
      waiting_reason: 'dsh_recovery_unresolved',
      attention: { kind: 'interrupted', reason: 'recovery_unresolved', action: 'view_details', event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    const { client } = renderPage();
    expect(await screen.findByRole('status', { name: '任务状态：已中断' })).toBeInTheDocument();

    await act(async () => {
      client.setQueryData(['task', task.id], {
        ...attentionTask, status: 'completed', result: '任务已完成', result_message_published: true,
        event_sequence: 9, attention: null,
      });
    });

    await waitFor(() => expect(screen.queryByRole('status', { name: '任务状态：已中断' })).not.toBeInTheDocument());
    expect(screen.queryByRole('button', { name: '查看任务工作项' })).not.toBeInTheDocument();
  });

  it('does not add an inline Task attention beside an already delivered assistant reply', async () => {
    const source = { ...message, actor_id: authUser.id } as ConversationMessage;
    const terminalReply = { ...reply, id: 'm7654322', sequence: 2, task_id: task.id, delivery_status: 'applied' as const };
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, finished_at: null, event_sequence: 8,
      waiting_reason: 'dsh_recovery_unresolved',
      attention: { kind: 'interrupted', reason: 'recovery_unresolved', action: 'view_details', event_sequence: 8 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source, terminalReply], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    renderPage();

    expect(await screen.findByText('你好！')).toBeInTheDocument();
    expect(screen.queryByRole('status', { name: '任务状态：已中断' })).not.toBeInTheDocument();
  });

  it('displays a task-start plan without hiding the task attention status', async () => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const plan = { ...reply, id: 'm7654337', sequence: 2, content: '我先拆解一下任务步骤。', task_id: task.id,
      delivery_status: 'applied' as const, message_kind: 'task_start_plan',
      sources: [{ user_message_id: source.id, task_id: task.id, task_revision: 1, event_sequence: 9, content: '我先拆解一下任务步骤。' }] } as ConversationMessage;
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 9, result_message_published: true,
      assistant_message: { ...reply, id: 'm7654338', task_id: task.id, task_revision: 1,
        result_event_sequence: 9, status: 'completed' as const },
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 9 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source, plan], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    renderPage();

    expect(await screen.findByText('我先拆解一下任务步骤。')).toBeInTheDocument();
    expect(screen.getByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
    expect(screen.getByRole('article', { name: 'Morde 的回复' })).toHaveTextContent('我先拆解一下任务步骤。');
  });

  it('shows task progress as a separate update without treating it as the task result', async () => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const progress: ConversationMessage = { ...reply, id: 'm7654341', sequence: 2,
      content: '我已经找到几篇相关报道，正在核对发布时间。', task_id: task.id,
      delivery_status: 'applied', message_kind: 'task_progress' };
    const attentionTask = {
      ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'dsh_recovery_unresolved',
      finished_at: null, event_sequence: 9, result_message_published: true,
      assistant_message: { ...reply, id: 'm7654342', task_id: task.id, task_revision: 1,
        result_event_sequence: 9, status: 'completed' as const },
      attention: { kind: 'result_unverified', reason: 'outcome_unknown', action: null, event_sequence: 9 },
    } as unknown as Task;
    mockCommon({ conversations: [conversation], messages: [source, progress], tasks: [attentionTask] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(attentionTask);
    renderPage();

    const article = await screen.findByRole('article', { name: 'Morde 的任务进展' });
    expect(article).toHaveTextContent('进展');
    expect(article).toHaveTextContent(progress.content);
    expect(screen.getByRole('status', { name: '任务状态：未能确认结果' })).toBeInTheDocument();
  });

  it('keeps refreshing past the old retry horizon until a terminal reply arrives', async () => {
    const source = { ...message, actor_id: authUser.id, task_id: task.id } as ConversationMessage;
    const plan = { ...reply, id: 'm7654339', sequence: 2, content: '先整理执行计划。', task_id: task.id,
      delivery_status: 'applied' as const, message_kind: 'task_start_plan' } as ConversationMessage;
    const terminalTask = { ...task, status: 'failed' as const, result: null, waiting_reason: 'model_call_failed',
      finished_at: timestamp, event_sequence: 9, assistant_message: null,
      result_message_pending: false, result_message_published: false } as unknown as Task;
    const terminalReply: ConversationMessage = { ...reply, id: 'm7654340', sequence: 3,
      content: '任务失败原因已整理并送达。', task_id: task.id, delivery_status: 'applied' };
    mockCommon({ conversations: [conversation], messages: [source, plan] });
    vi.spyOn(portalApi, 'task').mockResolvedValue(terminalTask);
    let messageFetches = 0;
    vi.spyOn(portalApi, 'conversationMessages').mockImplementation(async () => {
      messageFetches++;
      return { items: messageFetches >= 10 ? [source, plan, terminalReply] : [source, plan], next_cursor: null };
    });
    const { client } = renderPage();

    expect(await screen.findByText('先整理执行计划。')).toBeInTheDocument();
    const originalSetTimeout = window.setTimeout.bind(window);
    const refreshDelays = new Set([1_000, 2_000, 4_000, 8_000, 15_000, 30_000, 60_000]);
    vi.spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) =>
      originalSetTimeout(handler, typeof delay === 'number' && refreshDelays.has(delay) ? 1 : delay, ...args) as unknown as ReturnType<typeof window.setTimeout>);
    await act(async () => {
      client.setQueryData(['task', task.id], { ...terminalTask, event_sequence: 10 });
    });

    await waitFor(() => expect(messageFetches).toBeGreaterThanOrEqual(10), { timeout: 3_000 });
    expect(await screen.findByText('任务失败原因已整理并送达。', {}, { timeout: 3_000 })).toBeInTheDocument();
  });

  it.each(['running', 'waiting_user'] as const)('refreshes a routed message after the first %s Task snapshot already includes its committed start', async (status) => {
    const source = { ...message, actor_id: authUser.id, routing_status: 'routed' } as ConversationMessage;
    const plan: ConversationMessage = { ...reply, content: '先核对仓库和近期发布，再给出结论。', message_kind: 'task_start_plan' };
    mockCommon({ conversations: [conversation], messages: [source] });
    installTaskEventStreamFetch();
    let finishInitialTaskRead!: (value: Task) => void;
    vi.spyOn(portalApi, 'task').mockReturnValue(new Promise<Task>((resolve) => { finishInitialTaskRead = resolve; }));
    const history = vi.mocked(portalApi.conversationMessages).mockResolvedValueOnce({ items: [source], next_cursor: null })
      .mockResolvedValue({ items: [{ ...source, agent_acknowledged: true }, plan], next_cursor: null });
    renderPage();

    expect(await screen.findByText(source.content)).toBeInTheDocument();
    expect(screen.queryByRole('img', { name: '已接下后台任务' })).not.toBeInTheDocument();
    expect(history).toHaveBeenCalledTimes(1);
    await act(async () => finishInitialTaskRead({ ...task, status, finished_at: null, result: null, waiting_reason: status === 'waiting_user' ? 'approval_required' : null,
      current_revision: 0, desired_revision: 0, current_revision_started: true, event_sequence: 7 }));

    expect(await screen.findByText(plan.content)).toBeInTheDocument();
    expect(taskEventStreamAfter(taskEventStreams[0]!)).toEqual({ [task.id]: 7 });
    expect(screen.getByRole('img', { name: '已接下后台任务' })).toHaveTextContent('👌🏻');
    expect(history).toHaveBeenCalledTimes(2);
  });

  it('does not poll or invent feedback if the scoped catch-up read finds neither acknowledgement nor plan', async () => {
    const source = { ...message, actor_id: authUser.id, routing_status: 'routed' } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [source] });
    installTaskEventStreamFetch();
    const history = vi.mocked(portalApi.conversationMessages);
    const started: Task = { ...task, status: 'running', finished_at: null, result: null,
      current_revision: 0, desired_revision: 0, current_revision_started: true, event_sequence: 7 };
    vi.spyOn(portalApi, 'task').mockResolvedValue(started);
    const { client } = renderPage();

    await waitFor(() => expect(history).toHaveBeenCalledTimes(2));
    await act(async () => {
      client.setQueryData(['task', task.id], { ...started, event_sequence: 8 });
    });

    expect(history).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole('img', { name: '已接下后台任务' })).not.toBeInTheDocument();
    expect(screen.queryByRole('article', { name: 'Morde 的回复' })).not.toBeInTheDocument();
  });

  it.each([
    { status: 'queued', current_revision_started: false, actor: authUser.id },
    { status: 'running', current_revision_started: false, actor: authUser.id },
    { status: 'running', current_revision_started: true, actor: 'u7654321' },
    { status: 'running', current_revision_started: false, actor: 'u7654321' },
  ] as const)('does not infer acknowledgement or refresh history without its own committed start: $status $current_revision_started $actor',
    async ({ status, current_revision_started, actor }) => {
      const source = { ...message, actor_id: actor, routing_status: 'routed' } as ConversationMessage;
      mockCommon({ conversations: [conversation], messages: [source] });
      installTaskEventStreamFetch();
      const history = vi.mocked(portalApi.conversationMessages);
      vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status, finished_at: null, result: null,
        current_revision: 0, desired_revision: 0, current_revision_started, event_sequence: 7 });
      const { client } = renderPage();

      await waitFor(() => expect(client.getQueryData<Task>(['task', task.id])?.status).toBe(status));
      await act(async () => {});
      expect(screen.queryByRole('img', { name: '已接下后台任务' })).not.toBeInTheDocument();
      if (actor !== authUser.id) expect(screen.queryByText(/已收到，/)).not.toBeInTheDocument();
      expect(history).toHaveBeenCalledTimes(1);
    });

  it.each(['terminal reply', 'durable acknowledgement'] as const)('shows original-chat receipt and startup progress until $0', async (end) => {
    const source = { ...message, actor_id: authUser.id, routing_status: 'routed' } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [source] });
    installTaskEventStreamFetch();
    const queued: Task = { ...task, status: 'queued', finished_at: null, result: null,
      current_revision: 0, desired_revision: 0, current_revision_started: false, event_sequence: 1 };
    vi.spyOn(portalApi, 'task').mockResolvedValue(queued);
    const { client } = renderPage();
    expect(await screen.findByText('已收到，等待后台任务启动')).toHaveAttribute('role', 'status');
    expect(screen.queryByRole('img', { name: '已接下后台任务' })).not.toBeInTheDocument();

    await act(async () => {
      client.setQueryData(['task', task.id], { ...queued, status: 'running', event_sequence: 2 });
    });
    expect(await screen.findByText('已收到，正在尝试启动后台任务')).toHaveAttribute('role', 'status');
    expect(screen.queryByText('已收到，等待后台任务启动')).not.toBeInTheDocument();
    expect(screen.queryByRole('img', { name: '已接下后台任务' })).not.toBeInTheDocument();

    const showTerminalReply = end === 'terminal reply';
    const freshPage = { items: showTerminalReply ? [source, { ...reply, content: '这次未能启动任务。' }]
      : [{ ...source, agent_acknowledged: true }], next_cursor: null };
    vi.mocked(portalApi.conversationMessages).mockResolvedValue(freshPage);
    await act(async () => {
      client.setQueryData(['conversation-messages', conversation.id], { pages: [freshPage], pageParams: [undefined] });
      client.setQueryData(['task', task.id], { ...queued, status: showTerminalReply ? 'failed' : 'running', event_sequence: 3,
        current_revision_started: !showTerminalReply });
    });
    if (showTerminalReply) expect(await screen.findByText('这次未能启动任务。')).toBeInTheDocument();
    else expect(await screen.findByRole('img', { name: '已接下后台任务' })).toHaveTextContent('👌🏻');
    expect(screen.queryByText('已收到，正在尝试启动后台任务')).not.toBeInTheDocument();
  });

  it('shows the acknowledgement only when the current user’s message is explicitly acknowledged by the server', async () => {
    const acknowledged = { ...message, actor_id: authUser.id, agent_acknowledged: true } as ConversationMessage;
    const fastAnswer = { ...reply, id: 'm7654322', sequence: 3, role: 'user' as const, content: '快答',
      actor_id: authUser.id, agent_acknowledged: false } as unknown as ConversationMessage;
    const otherUser = { ...message, id: 'm7654323', sequence: 4, task_id: 'q7654321', content: '其他人的请求',
      actor_id: 'u7654321', agent_acknowledged: true } as ConversationMessage;
    mockCommon({ conversations: [conversation], messages: [acknowledged, fastAnswer, otherUser] });
    renderPage();

    const userMessages = await screen.findAllByRole('article', { name: '你的消息' });
    expect(within(userMessages[0]!).getByRole('img', { name: '已接下后台任务' })).toHaveTextContent('👌🏻');
    expect(within(userMessages[1]!).queryByRole('img', { name: '已接下后台任务' })).not.toBeInTheDocument();
    expect(within(userMessages[2]!).queryByRole('img', { name: '已接下后台任务' })).not.toBeInTheDocument();
    expect(screen.queryAllByRole('img', { name: '已接下后台任务' })).toHaveLength(1);
  });

  it('explains a model input limit after a Task has already started', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'model_context_limit', current_step: 's1234567', steps: [{
        summary_truncated: false,
        id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'verification', status: 'unknown', title: '消息超过模型输入上限',
        summary: '消息及上下文超过当前模型输入上限，原文已保留；请缩短后重新发送。', created_at: timestamp,
      }] });
    renderPage();
    const panel = await findTaskActivity(task.id);
    expect(within(panel).getByRole('button', { name: '查看工作项：消息超过模型输入上限' })).toHaveTextContent('消息及上下文超过当前模型输入上限');
    expect(screen.queryByText(/AI 运行中断，无法确认本次执行结果/)).not.toBeInTheDocument();
  });

  it('keeps the composer usable when a task waits for an unavailable computer', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null, finished_at: null,
      waiting_reason: 'computer_unavailable', current_step: null, steps: [] });
    renderPage();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '当前进展' })).not.toBeInTheDocument();
    expect(screen.getByRole('textbox', { name: '消息内容' })).toBeEnabled();
  });

  it('allows a new task while another task waits for approval', async () => {
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const, title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', disclosures: unknownApprovalDisclosures, expires_at: null };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: 'approval', pending_request: approval, finished_at: null });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage');
    renderPage();

    expect(screen.getByRole('textbox', { name: '消息内容' })).toBeEnabled();
    expect(accept).not.toHaveBeenCalled();
  });

  it('resyncs task events after a sequence gap without displaying internal event history', async () => {
    mockCommon({ conversations: [conversation], messages: [message, reply] });
    const runningTask = { ...task, status: 'running' as const, result: null, finished_at: null, current_step: 's1234567', steps: [{
      summary_truncated: false,
      id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool' as const, status: 'running' as const, title: '正在整理资料', summary: '', created_at: timestamp,
    }] };
    const getTask = vi.spyOn(portalApi, 'task').mockResolvedValueOnce(runningTask).mockResolvedValue({ ...runningTask, event_sequence: 3 });
    renderPage();
    await openTaskDynamics();
    await findTaskActivity(task.id);

    await waitFor(() => expect(taskEventStreams).toHaveLength(1));
    expect(taskEventStreamAfter(taskEventStreams[0]!)).toEqual({ [task.id]: task.event_sequence });
    expect(taskEventStreams[0]!.request.headers.get('x-request-id')).toBeTruthy();
    expect(taskEventStreams[0]!.request.headers.get('traceparent')).toMatch(/^00-[0-9a-f]{32}-[0-9a-f]{16}-01$/);
    expect(screen.getAllByText('正在处理这项工作。').length).toBeGreaterThan(0);
    const readsBeforeGap = getTask.mock.calls.length;
    await act(async () => { taskEventStreams[0]!.send('task.step', {
      task_id: task.id, sequence: 3, type: 'task.step', created_at: timestamp, payload: { secret: 'must stay private' },
    }); await new Promise((resolve) => setTimeout(resolve, 0)); });
    await waitFor(() => expect(getTask.mock.calls.length).toBeGreaterThan(readsBeforeGap));
    await waitFor(() => expect(taskEventStreams).toHaveLength(2));
    expect(taskEventStreamAfter(taskEventStreams[1]!)).toEqual({ [task.id]: 3 });
    await act(async () => { taskEventStreams[1]!.finish(); await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(screen.getByText('连接中断，正在重连…')).toBeInTheDocument();
    await waitFor(() => expect(taskEventStreams).toHaveLength(3), { timeout: 5000 });
    expect(screen.queryByText('连接中断，正在重连…')).not.toBeInTheDocument();
    expect(screen.queryByText('任务步骤已更新')).not.toBeInTheDocument();
    expect(screen.queryByText('must stay private')).not.toBeInTheDocument();
  });

  it('keeps a message locally when service identity is unavailable', async () => {
    mockCommon({ conversations: [conversation] });
    vi.mocked(portalApi.capabilities).mockRejectedValue(new Error('连接中断'));
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage');
    const user = userEvent.setup();
    renderPage();
    const composer = await findReadyComposer();
    await user.type(composer, '等待服务身份');
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled();
    await user.click(screen.getByRole('button', { name: '发送' }));
    const messageArticle = await screen.findByRole('article', { name: '你的消息' });
    expect(within(messageArticle).getByText('等待服务身份')).toBeInTheDocument();
    expect(within(messageArticle).queryByRole('status')).not.toBeInTheDocument();
    expect(within(messageArticle).queryByRole('button')).not.toBeInTheDocument();
    expect(screen.queryByRole('img', { name: '主 Agent 已接下，正在处理' })).not.toBeInTheDocument();
    expect(screen.queryByText(/等待确认原服务和账号/)).not.toBeInTheDocument();
    expect(accept).not.toHaveBeenCalled();
  });

  it.each(['approve', 'reject'] as const)('sends the versioned %s decision for the exact pending approval', async (decision) => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const, title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', disclosures: unknownApprovalDisclosures, expires_at: null };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null, waiting_reason: 'approval', pending_request: approval, finished_at: null });
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval').mockResolvedValue({ task_id: task.id, action: 'respond', status: 'queued', unsettled_operation_ids: [] });
    renderPage();
    await openTaskDynamics();
    const activity = await findTaskActivity(task.id);
    expect(activity.querySelector('.task-activity-status')).toHaveTextContent('请确认操作');
    expect(activity.querySelector('.task-activity-status')).not.toHaveTextContent('已完成');
    expect(within(activity).queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();
    const approvalCard = await screen.findByRole('region', { name: '需要批准的操作' });
    expect(approvalCard.closest('.message-list')).not.toBeNull();
    const driver = await submitTaskApprovalMcpAppDecision(
      within(approvalCard).getByTitle('MCP App 操作审批') as HTMLIFrameElement, decision,
    );
    expect(driver.currentApproval()).toMatchObject({ id: approval.id, content: '创建报告.md' });
    await waitFor(() => expect(respond).toHaveBeenCalledWith(task.id, approval.id,
      { version: approval.version, decision }, expect.any(String)));
    expect(await screen.findByText(`${decision === 'approve' ? '已允许本次操作' : '已拒绝本次操作'}，任务后续状态等待更新。`)).toBeInTheDocument();
  });

  it('lets the user decide a pending approval from its original conversation without opening Task Dynamics', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const,
      title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件',
      disclosures: unknownApprovalDisclosures, expires_at: null };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: 'approval_required', pending_request: approval, finished_at: null,
      current_revision: 4, desired_revision: 4 });
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval').mockResolvedValue({ task_id: task.id,
      action: 'respond', status: 'queued', unsettled_operation_ids: [] });
    renderPage();

    const approvalCard = await screen.findByRole('region', { name: '需要批准的操作' });
    expect(approvalCard.closest('.message-list')).not.toBeNull();
    expect(approvalCard.closest('[aria-label="Morde 的审批请求"]')).toHaveClass('chat-message-row-assistant');
    expect(approvalCard.closest('.chat-message-row-user')).toBeNull();
    expect(screen.queryByText('任务正在等待你的操作。')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '停止此任务' })).not.toBeInTheDocument();
    expect(approvalCard).toHaveAttribute('data-approval-id', approval.id);
    await submitTaskApprovalMcpAppDecision(
      within(approvalCard).getByTitle('MCP App 操作审批') as HTMLIFrameElement, 'approve',
    );
    await waitFor(() => expect(respond).toHaveBeenCalledWith(task.id, approval.id,
      { version: approval.version, decision: 'approve' }, expect.any(String)));
    expect(document.querySelector('#assistant-task-panel .task-panel-detail')).toBeNull();
  });

  it('does not load approval-list items or show approval-list errors in a conversation', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    renderPage();

    expect(await screen.findByRole('article', { name: '你的消息' })).toBeInTheDocument();
    expect(portalApi.taskApprovals).not.toHaveBeenCalled();
    expect(screen.queryByText(/审核事项暂不可用/u)).not.toBeInTheDocument();
  });

  it('hides the task control while an approval request is temporarily unavailable', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: 'approval_required', pending_request: null, finished_at: null,
      current_revision: 4, desired_revision: 4, steps: [{ summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1,
        retryable: false, failure_reason: 'not_dispatched', kind: 'tool', status: 'failed',
        title: '本地测试步骤', summary: '', created_at: timestamp }] });
    renderPage();

    const activity = await findTaskActivity(task.id);
    const workItem = within(activity).getByRole('button', { name: /查看工作项/u });
    await userEvent.setup().click(workItem);
    expect(await within(activity).findByText(/原因：工具操作还没有开始/)).toBeInTheDocument();
    expect(screen.queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '停止此任务' })).not.toBeInTheDocument();
    expect(screen.queryByText('任务正在等待你的操作。')).not.toBeInTheDocument();
  });

  it('shows a server-confirmed expired approval and hides both decision actions', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'expired' as const,
      title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', disclosures: unknownApprovalDisclosures,
      expires_at: '2026-10-21T08:00:00Z' };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'queued', result: null, waiting_reason: null,
      pending_request: approval, finished_at: null });
    renderPage();
    const approvalCard = await screen.findByRole('region', { name: '审批已到期' });
    expect(approvalCard).toHaveTextContent('审批已到期；该操作已被拒绝并未执行。');
    expect(approvalCard).toHaveTextContent('到期：');
    expect(approvalCard).toHaveTextContent(/风险未知/u);
    expect(approvalCard).toHaveTextContent(/本次费用未知/u);
    expect(approvalCard).toHaveTextContent(/累计费用未知/u);
    expect(approvalCard).toHaveTextContent(/替代方案未知/u);
    expect(approvalCard).toHaveTextContent(/撤销方式未知/u);
    expect(within(approvalCard).queryByRole('button', { name: '允许本次操作' })).not.toBeInTheDocument();
    expect(within(approvalCard).queryByRole('button', { name: '拒绝' })).not.toBeInTheDocument();
  });

  it('shows evidence-backed approval risk, cost, alternatives, and revocation disclosures', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const,
      title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', expires_at: null,
      disclosures: {
        risk: { state: 'known' as const, summary: '需要核对写入范围。' },
        this_cost: { state: 'known' as const, basis: 'estimate' as const, amount_micros: 1_250_000, currency: 'USD' },
        cumulative_cost: { state: 'known' as const, basis: 'settled' as const, amount_micros: 2_000_000, currency: 'USD' },
        alternatives: { state: 'known' as const, options: ['只预览', '延迟执行'] },
        revocation: { state: 'known' as const, summary: '执行前可停止任务。' },
      },
    };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: 'approval', pending_request: approval, finished_at: null });
    renderPage();
    const card = await screen.findByRole('region', { name: '需要批准的操作' });
    const driver = taskApprovalMcpAppDriver(within(card).getByTitle('MCP App 操作审批') as HTMLIFrameElement);
    await driver.initialize();
    expect(driver.currentApproval()).toMatchObject({ risk: '需要核对写入范围。', thisCost: '估算 USD 1.25',
      cumulativeCost: '已结算 USD 2', alternatives: '只预览；延迟执行', revocation: '执行前可停止任务。' });
  });

  it('reuses the approval idempotency key after a lost response', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const, title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', disclosures: unknownApprovalDisclosures, expires_at: null };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null, waiting_reason: 'approval', pending_request: approval, finished_at: null });
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval')
      .mockRejectedValueOnce(new Error('连接中断'))
      .mockResolvedValueOnce({ task_id: task.id, action: 'respond', status: 'queued', unsettled_operation_ids: [] });
    renderPage();
    await openTaskDynamics();
    await findTaskActivity(task.id);
    const card = await screen.findByRole('region', { name: '需要批准的操作' });
    const driver = taskApprovalMcpAppDriver(within(card).getByTitle('MCP App 操作审批') as HTMLIFrameElement);
    await driver.initialize();
    const callArguments = { approval_id: approval.id, version: approval.version, decision: 'approve' };
    await driver.call('retry-1', callArguments);
    await waitFor(() => expect(respond).toHaveBeenCalledTimes(1));
    await driver.call('retry-2', callArguments);
    await waitFor(() => expect(respond).toHaveBeenCalledTimes(2));
    expect(respond.mock.calls[0]?.[3]).toBeTruthy();
    expect(respond.mock.calls[1]?.[3]).toBe(respond.mock.calls[0]?.[3]);
  });

  it('prevents duplicate approval calls while the first response is pending', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const, title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', disclosures: unknownApprovalDisclosures, expires_at: null };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null, waiting_reason: 'approval', pending_request: approval, finished_at: null });
    const response = { task_id: task.id, action: 'respond', status: 'queued' as const, unsettled_operation_ids: [] };
    let release!: (value: typeof response) => void;
    const pending = new Promise<typeof response>((resolve) => { release = resolve; });
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval').mockImplementation(() => pending);
    renderPage();
    await openTaskDynamics();
    await findTaskActivity(task.id);
    const card = await screen.findByRole('region', { name: '需要批准的操作' });
    const driver = taskApprovalMcpAppDriver(within(card).getByTitle('MCP App 操作审批') as HTMLIFrameElement);
    await driver.initialize();
    const callArguments = { approval_id: approval.id, version: approval.version, decision: 'approve' };
    await driver.call('duplicate-1', callArguments);
    await driver.call('duplicate-2', callArguments);
    expect(respond).toHaveBeenCalledOnce();
    await act(async () => { release(response); await pending; });
  });

  it('refreshes after another device changes the pending approval version', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const, title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', disclosures: unknownApprovalDisclosures, expires_at: null };
    const freshTask = { ...task, status: 'queued' as const, result: null, waiting_reason: null, pending_request: null, finished_at: null };
    const pendingTask = { ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'approval', pending_request: approval, finished_at: null };
    const getTask = vi.spyOn(portalApi, 'task').mockResolvedValueOnce(pendingTask).mockResolvedValueOnce(pendingTask)
      .mockResolvedValueOnce(freshTask).mockResolvedValue(freshTask);
    vi.spyOn(portalApi, 'respondToTaskApproval').mockRejectedValue(new ApiError({
      message: 'pending request version is stale', code: 'conflict', status: 409,
    }));
    renderPage();
    await openTaskDynamics();
    await findTaskActivity(task.id);
    const card = await screen.findByRole('region', { name: '需要批准的操作' });
    await submitTaskApprovalMcpAppDecision(within(card).getByTitle('MCP App 操作审批') as HTMLIFrameElement, 'approve');
    expect(await screen.findByRole('alert')).toHaveTextContent('任务状态已变化，已刷新最新状态');
    await waitFor(() => expect(getTask).toHaveBeenCalledTimes(3));
    expect(screen.queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();
  });

  it.each([
    { status: 403, code: 'forbidden', expectedMessage: '没有执行此操作的权限' },
    { status: 404, code: 'not_found', expectedMessage: '请求的内容不存在' },
  ])('removes pending approval actions after the approval endpoint returns $status', async ({ status, code, expectedMessage }) => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const,
      title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件',
      disclosures: unknownApprovalDisclosures, expires_at: null };
    const pendingTask = { ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'approval' as const,
      pending_request: approval, finished_at: null };
    const accessError = new ApiError({ message: 'Task access was revoked', code, status });
    let accessRevoked = false;
    const getTask = vi.spyOn(portalApi, 'task').mockImplementation(async () => {
      if (accessRevoked) throw accessError;
      return pendingTask;
    });
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval').mockImplementation(async () => {
      accessRevoked = true;
      throw accessError;
    });
    const { client } = renderPage();
    await openTaskDynamics();
    const panel = await findTaskActivity(task.id);
    expect(within(panel).queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();
    const approvalCard = await screen.findByRole('region', { name: '需要批准的操作' });
    await submitTaskApprovalMcpAppDecision(within(approvalCard).getByTitle('MCP App 操作审批') as HTMLIFrameElement, 'approve');

    await waitFor(() => expect(respond).toHaveBeenCalledWith(task.id, approval.id,
      { version: approval.version, decision: 'approve' }, expect.any(String)));
    await waitFor(() => expect(screen.getAllByRole('alert').some((element) => element.textContent?.includes(expectedMessage))).toBe(true));
    await waitFor(() => {
      expect(screen.queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();
      expect(screen.queryByRole('button', { name: '允许本次操作' })).not.toBeInTheDocument();
      expect(screen.queryByRole('button', { name: '拒绝' })).not.toBeInTheDocument();
      expect(client.getQueryData(['task', task.id])).toBeUndefined();
    });
    expect(getTask).toHaveBeenCalledTimes(3);
  });

  it('answers a clarification from the conversation card without opening task dynamics', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const clarification = { id: 'k7654321', version: 2, call_id: 'call-clarify', question: '文件应该保存在哪个目录？' };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null, waiting_reason: 'clarification_required', clarification_request: clarification, finished_at: null });
    const answer = vi.spyOn(portalApi, 'answerTaskInput');
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage');
    answer.mockResolvedValue({ task_id: task.id, action: 'answer_input', status: 'running', unsettled_operation_ids: [] });
    const user = userEvent.setup();
    renderPage();
    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    expect(card).toHaveTextContent(clarification.question);
    expect(within(card).queryByRole('group', { name: '文件交付方式' })).not.toBeInTheDocument();
    expect(card.closest('.chat-message')).toBeNull();
    const assistantRow = card.closest('.chat-message-row');
    expect(assistantRow).toHaveClass('chat-message-row-assistant');
    expect(assistantRow).not.toHaveClass('chat-message-row-user');
    expect(card.closest('.chat-message-row-user')).toBeNull();
    expect(card.closest('.chat-message-body')?.parentElement).toBe(assistantRow);
    expect(assistantRow?.parentElement).toHaveClass('message-list');
    expect(assistantRow?.previousElementSibling).toHaveClass('chat-message-row-user');
    const styles = readFileSync(resolve(process.cwd(), 'src/styles.css'), 'utf8');
    expect(styles).toMatch(/\.chat-message-row\s*\{\s*display:\s*flex;/u);
    expect(styles).toMatch(/\.chat-message-row-user\s*\{\s*justify-content:\s*flex-end;/u);
    const answerBox = within(card).getByRole('textbox', { name: '澄清问题答复' });
    await user.type(answerBox, '放到 /workspace/reports');
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    await waitFor(() => expect(answer).toHaveBeenCalledWith(task.id, {
      clarification_id: clarification.id, clarification_version: clarification.version, answer: '放到 /workspace/reports',
    }, expect.any(String)));
    expect(answer.mock.calls[0]?.[2]).toBeTruthy();
    expect(await within(card).findByRole('status')).toHaveTextContent('补充信息已提交，等待任务状态更新。');
    expect(within(card).queryByRole('textbox', { name: '澄清问题答复' })).not.toBeInTheDocument();
    expect(accept).not.toHaveBeenCalled();

    await openTaskDynamics();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '待补充信息' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('textbox')).not.toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /补充|提交并继续/u })).not.toBeInTheDocument();
  });

  it('shows a plain-text clarification for the exact taskless user message and refreshes after answering', async () => {
    const waitingMessage = { ...message, id: 'm3456789', task_id: undefined, related_task_id: undefined,
      duplicate_of_message_id: undefined, routing_status: 'waiting_user' as const, delivery_status: 'applied' as const };
    const gate: ConversationTurnGate = { gate_id: 'r7654321', version: 3, kind: 'clarification', status: 'pending',
      question: '**需要选择项目？** <script>alert(1)</script>' };
    mockCommon({ conversations: [conversation], messages: [waitingMessage] });
    vi.mocked(portalApi.conversationTurnGates).mockResolvedValue({ items: [gate] });
    const respond = vi.mocked(portalApi.respondToConversationTurnGate);
    const readMessages = vi.mocked(portalApi.conversationMessages);
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '需要补充信息' });
    expect(within(card).getByText(gate.question!)).toBeInTheDocument();
    expect(within(card).queryByText('需要选择项目？', { exact: true })).not.toBeInTheDocument();
    expect(within(card).queryByRole('button', { name: /允许|拒绝/u })).not.toBeInTheDocument();
    expect(screen.queryByRole('region', { name: '需要批准的操作' })).not.toBeInTheDocument();

    await user.type(within(card).getByRole('textbox', { name: '补充信息答复' }), '使用项目 A');
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    await waitFor(() => expect(respond).toHaveBeenCalledWith(conversation.id, waitingMessage.id, gate.gate_id,
      gate.version, '使用项目 A', expect.any(String)));
    expect(respond.mock.calls[0]?.[5]).toBeTruthy();
    expect(await within(card).findByRole('status')).toHaveTextContent('补充信息已提交，主 Agent 正在恢复处理。');
    expect(within(card).queryByRole('textbox', { name: '补充信息答复' })).not.toBeInTheDocument();
    await waitFor(() => expect(readMessages.mock.calls.filter(([id]) => id === conversation.id).length).toBeGreaterThan(1));
  });

  it('renders an expired turn clarification without an answer control', async () => {
    const waitingMessage = { ...message, id: 'm4567890', task_id: undefined, related_task_id: undefined,
      duplicate_of_message_id: undefined, routing_status: 'waiting_user' as const, delivery_status: 'applied' as const };
    mockCommon({ conversations: [conversation], messages: [waitingMessage] });
    vi.mocked(portalApi.conversationTurnGates).mockResolvedValue({ items: [{ gate_id: 'r7654322', version: 1,
      kind: 'clarification', status: 'pending', question: '需要补充信息。', expires_at: '2020-01-01T00:00:00.000Z' }] });
    renderPage();

    const card = await screen.findByRole('region', { name: '需要补充信息' });
    await waitFor(() => expect(within(card).getByText('已过期')).toBeInTheDocument());
    expect(within(card).queryByRole('textbox', { name: '补充信息答复' })).not.toBeInTheDocument();
    expect(within(card).getByRole('button', { name: '重新检查' })).toBeInTheDocument();
  });

  it('shows a version conflict and requires a refresh before continuing', async () => {
    const waitingMessage = { ...message, id: 'm5678901', task_id: undefined, related_task_id: undefined,
      duplicate_of_message_id: undefined, routing_status: 'waiting_user' as const, delivery_status: 'applied' as const };
    mockCommon({ conversations: [conversation], messages: [waitingMessage] });
    vi.mocked(portalApi.conversationTurnGates).mockResolvedValue({ items: [{ gate_id: 'r7654323', version: 1,
      kind: 'clarification', status: 'pending', question: '请补充范围。' }] });
    vi.mocked(portalApi.respondToConversationTurnGate).mockRejectedValue(new ApiError({
      message: 'The request version changed', code: 'conflict', status: 409,
    }));
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '需要补充信息' });
    await user.type(within(card).getByRole('textbox', { name: '补充信息答复' }), '范围 A');
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    expect(await within(card).findByRole('alert')).toHaveTextContent('补充请求已变化，请重新读取最新状态。');
    expect(within(card).getByText('状态已变化')).toBeInTheDocument();
    expect(within(card).queryByRole('textbox', { name: '补充信息答复' })).not.toBeInTheDocument();
    expect(within(card).getByRole('button', { name: '重新检查' })).toBeInTheDocument();
  });

  it('shows an actionable clarification even when the original task message is on an older page', async () => {
    const newest = { ...message, id: 'm7654333', sequence: 60, task_id: undefined, content: '较新的普通聊天消息' };
    mockCommon({ conversations: [conversation], messages: [newest] });
    const clarification = { id: 'k7654321', version: 2, call_id: 'call-clarify', question: '要哪一版报告？' };
    const waitingTask = { ...task, status: 'waiting_user' as const, result: null,
      waiting_reason: 'clarification_required' as const, clarification_request: clarification, finished_at: null };
    // Background task is absent from the visible page and active conversation list.
    vi.mocked(portalApi.tasks).mockResolvedValue({ items: [waitingTask], next_cursor: null });
    vi.mocked(portalApi.conversationMessages).mockImplementation(async (_id, cursor) =>
      cursor === 'older' ? { items: [message], next_cursor: null } : { items: [newest], next_cursor: 'older' });
    vi.spyOn(portalApi, 'task').mockResolvedValue(waitingTask);
    const answer = vi.spyOn(portalApi, 'answerTaskInput').mockResolvedValue({
      task_id: task.id, action: 'answer_input', status: 'running', unsettled_operation_ids: [],
    });
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage');
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    expect(card).toHaveTextContent(clarification.question);
    await user.type(within(card).getByRole('textbox', { name: '澄清问题答复' }), '选第二版');

    await user.click(screen.getByRole('button', { name: '加载更早消息' }));
    await waitFor(() => expect(screen.getAllByRole('article', { name: '你的消息' }).map((item) => item.textContent)).toContain(message.content));
    const cards = screen.getAllByRole('region', { name: '对话中的澄清请求' });
    expect(cards).toHaveLength(1);
    expect(cards[0]?.closest('.chat-message-row')?.previousElementSibling).toHaveTextContent(newest.content);
    expect(within(cards[0]!).getByRole('textbox', { name: '澄清问题答复' })).toHaveValue('选第二版');
    await user.click(within(cards[0]!).getByRole('button', { name: '提交并继续' }));
    await waitFor(() => expect(answer).toHaveBeenCalledExactlyOnceWith(task.id, {
      clarification_id: clarification.id, clarification_version: clarification.version, answer: '选第二版',
    }, expect.any(String)));
    expect(accept).not.toHaveBeenCalled();
  });

  it('does not show an off-page clarification for someone else or another conversation', async () => {
    mockCommon({ conversations: [conversation], messages: [{ ...message, task_id: undefined }] });
    const clarification = { id: 'k7654321', version: 2, call_id: 'call-clarify', question: '不可显示的澄清请求' };
    const first = { ...task, initiator_id: 'u7654321', status: 'waiting_user' as const,
      waiting_reason: 'clarification_required' as const, clarification_request: clarification, finished_at: null };
    const second = { ...first, id: 'q7654321', initiator_id: task.initiator_id, conversation_id: 'c7654321' };
    vi.mocked(portalApi.conversationTasks).mockResolvedValue({ items: [first, second], next_cursor: null, pending_count: 0 });
    const taskDetails = vi.spyOn(portalApi, 'task').mockImplementation(async (id) => id === first.id ? first : second);
    const { client } = renderPage();
    await waitFor(() => {
      expect(taskDetails).toHaveBeenCalledTimes(2);
      expect(client.getQueryData(['task', first.id])).toEqual(first);
      expect(client.getQueryData(['task', second.id])).toEqual(second);
    });
    expect(screen.queryByRole('region', { name: '对话中的澄清请求' })).not.toBeInTheDocument();
    expect(screen.queryByText(clarification.question)).not.toBeInTheDocument();
  });

  it('answers structured single-choice, multi-choice, free-text, and skippable questions in the chat card', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const clarification = {
      id: 'k7654321', version: 4, call_id: 'call-structured', question: '请补充结果格式和范围。',
      question_group: { id: 'k7654321', version: 4, questions: [
        { id: 'format', prompt: '选择输出格式', type: 'single_choice' as const, required: true, allow_skip: false,
          options: [{ id: 'markdown', label: 'Markdown' }, { id: 'pdf', label: 'PDF' }] },
        { id: 'sections', prompt: '包含哪些章节', type: 'multi_choice' as const, required: true, allow_skip: false,
          options: [{ id: 'summary', label: '摘要' }, { id: 'details', label: '正文' }] },
        { id: 'notes', prompt: '补充说明', type: 'free_text' as const, required: true, allow_skip: false, options: [] },
        { id: 'extras', prompt: '其他要求', type: 'free_text' as const, required: false, allow_skip: true, options: [] },
      ] },
    } satisfies NonNullable<Task['clarification_request']>;
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: 'clarification_required', clarification_request: clarification, finished_at: null });
    const answer = vi.spyOn(portalApi, 'answerStructuredTaskClarification').mockResolvedValue({
      task_id: task.id, action: 'answer_clarification', status: 'queued', unsettled_operation_ids: [],
    });
    const legacyAnswer = vi.spyOn(portalApi, 'answerTaskInput');
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    const form = within(card).getByRole('form', { name: '提交澄清回复' });
    const submit = within(form).getByRole('button', { name: '提交并继续' });
    expect(submit).toBeDisabled();
    await user.click(within(form).getByRole('radio', { name: 'Markdown' }));
    await user.click(within(form).getByRole('checkbox', { name: '摘要' }));
    await user.click(within(form).getByRole('checkbox', { name: '正文' }));
    await user.type(within(form).getByRole('textbox', { name: '补充说明答复' }), '优先说明结论');
    await user.click(within(form).getByRole('checkbox', { name: '跳过此问题' }));
    expect(submit).toBeEnabled();
    await user.click(submit);

    await waitFor(() => expect(answer).toHaveBeenCalledWith(task.id, clarification.id, {
      version: clarification.version,
      answers: [
        { question_id: 'format', option_ids: ['markdown'], text: '', skipped: false },
        { question_id: 'sections', option_ids: ['summary', 'details'], text: '', skipped: false },
        { question_id: 'notes', option_ids: [], text: '优先说明结论', skipped: false },
        { question_id: 'extras', option_ids: [], text: '', skipped: true },
      ],
    }, expect.any(String)));
    expect(legacyAnswer).not.toHaveBeenCalled();
    expect(await within(card).findByRole('status')).toHaveTextContent('补充信息已提交，等待任务状态更新。');

    await openTaskDynamics();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '待补充信息' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('form', { name: '提交澄清回复' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('radio')).not.toBeInTheDocument();
    expect(within(activity).queryByRole('checkbox')).not.toBeInTheDocument();
    expect(answer).toHaveBeenCalledTimes(1);
  });

  it('retries an unknown structured answer with the same payload and idempotency key', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const clarification = { id: 'k7654321', version: 5, call_id: 'call-structured', question: '选择输出格式。',
      question_group: { id: 'k7654321', version: 5, questions: [{ id: 'format', prompt: '输出格式', type: 'single_choice' as const,
        required: true, allow_skip: false, options: [{ id: 'markdown', label: 'Markdown' }, { id: 'pdf', label: 'PDF' }] }] } };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: 'clarification_required', clarification_request: clarification, finished_at: null });
    const answer = vi.spyOn(portalApi, 'answerStructuredTaskClarification')
      .mockRejectedValueOnce(new TypeError('connection interrupted'))
      .mockResolvedValueOnce({ task_id: task.id, action: 'answer_clarification', status: 'queued', unsettled_operation_ids: [] });
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    const choice = within(card).getByRole('radio', { name: 'Markdown' });
    await user.click(choice);
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    expect(await within(card).findByRole('status')).toHaveTextContent('提交结果待确认');
    expect(within(card).getByText('结果待确认')).toBeInTheDocument();
    expect(within(card).getByRole('radio', { name: 'Markdown' })).toBeDisabled();
    const retry = within(card).getByRole('button', { name: '使用相同回答重试' });
    await user.click(retry);

    await waitFor(() => expect(answer).toHaveBeenCalledTimes(2));
    expect(answer.mock.calls[0]?.[3]).toBeTruthy();
    expect(answer.mock.calls[1]?.[3]).toBe(answer.mock.calls[0]?.[3]);
    expect(answer.mock.calls[1]?.[2]).toEqual(answer.mock.calls[0]?.[2]);
    expect(await within(card).findByText('已提交')).toBeInTheDocument();
  });

  it('marks structured answer conflicts as expired and isolates drafts by clarification version', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const makeClarification = (version: number, prompt: string) => ({
      id: 'k7654321', version, call_id: 'call-structured', question: `第 ${version} 版澄清`,
      question_group: { id: 'k7654321', version, questions: [{ id: 'notes', prompt, type: 'free_text' as const,
        required: true, allow_skip: false, options: [] }] },
    });
    const versionTwo = { ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'clarification_required',
      clarification_request: makeClarification(2, '第一版答复'), finished_at: null };
    const versionThree = { ...versionTwo, clarification_request: makeClarification(3, '第二版答复') };
    const readTask = vi.spyOn(portalApi, 'task').mockResolvedValue(versionTwo);
    const answer = vi.spyOn(portalApi, 'answerStructuredTaskClarification').mockRejectedValue(new ApiError({
      message: 'clarification version changed', code: 'conflict', status: 409,
    }));
    const user = userEvent.setup();
    const { client } = renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    const answerBox = within(card).getByRole('textbox', { name: '第一版答复答复' });
    await user.type(answerBox, '旧版本草稿');
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    expect(await within(card).findByRole('alert')).toHaveTextContent('已过期或版本已变化');
    expect(within(card).getByText('已过期')).toBeInTheDocument();
    expect(within(card).queryByRole('form', { name: '提交澄清回复' })).not.toBeInTheDocument();
    expect(answer).toHaveBeenCalledWith(task.id, 'k7654321', {
      version: 2, answers: [{ question_id: 'notes', option_ids: [], text: '旧版本草稿', skipped: false }],
    }, expect.any(String));

    await act(async () => { client.setQueryData(['task', task.id], versionThree); });
    const nextAnswerBox = await within(card).findByRole('textbox', { name: '第二版答复答复' });
    expect(nextAnswerBox).toHaveValue('');
    expect(readTask).toHaveBeenCalled();
  });

  it('keeps a failed structured answer visible for correction and retry', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const clarification = { id: 'k7654321', version: 6, call_id: 'call-structured', question: '请补充说明。',
      question_group: { id: 'k7654321', version: 6, questions: [{ id: 'notes', prompt: '说明', type: 'free_text' as const,
        required: true, allow_skip: false, options: [] }] } };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: 'clarification_required', clarification_request: clarification, finished_at: null });
    const answer = vi.spyOn(portalApi, 'answerStructuredTaskClarification').mockRejectedValue(new ApiError({
      message: 'Answer was rejected', code: 'invalid_argument', status: 400,
    }));
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    const answerBox = within(card).getByRole('textbox', { name: '说明答复' });
    await user.type(answerBox, '用户说明');
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    expect(await within(card).findByRole('alert')).toHaveTextContent('请检查填写内容');
    expect(within(card).getByText('提交失败')).toBeInTheDocument();
    expect(answerBox).toHaveValue('用户说明');
    expect(within(card).getByRole('button', { name: '提交并继续' })).toBeEnabled();
    expect(answer).toHaveBeenCalledTimes(1);
  });

  it.each([
    { callID: 'morde-file-delivery-intent', status: 'waiting_user' as const, waitingReason: 'clarification_required' as const },
    { callID: 'morde-route-file-delivery-intent', status: 'running' as const, waitingReason: null },
    { callID: 'morde-route-file-delivery-intent', status: 'pausing' as const, waitingReason: null },
    { callID: 'morde-route-file-delivery-intent', status: 'paused' as const, waitingReason: null },
  ])('requires a structured file delivery choice for $callID while $status and binds it to the clarification retry key', async ({ callID, status, waitingReason }) => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const clarification = { id: 'k7654321', version: 3, call_id: callID,
      question: 'Do you need a file saved or only a chat answer?' };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, workspace_id: 'w1234567', status, result: null,
      waiting_reason: waitingReason, clarification_request: clarification, finished_at: null });
    const answer = vi.spyOn(portalApi, 'answerTaskInput');
    answer.mockRejectedValueOnce(new ApiError({ message: 'Synthetic invalid answer', code: 'invalid_argument', status: 400 }))
      .mockResolvedValueOnce({ task_id: task.id, action: 'answer_input', status: 'running', unsettled_operation_ids: [] });
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    const answerBox = within(card).getByRole('textbox', { name: '澄清问题答复' });
    const noneChoice = within(card).getByRole('radio', { name: '只需在聊天中回答' });
    const requiredChoice = within(card).getByRole('radio', { name: '需要交付文件' });
    const submit = within(card).getByRole('button', { name: '提交并继续' });
    expect(noneChoice).toBeInTheDocument();
    expect(requiredChoice).toBeInTheDocument();
    expect(submit).toBeDisabled();

    await user.type(answerBox, 'Please prepare the requested result.');
    await user.click(noneChoice);
    await user.click(submit);
    await waitFor(() => expect(answer).toHaveBeenCalledTimes(1));
    expect(answer.mock.calls[0]?.[1]).toEqual({
      clarification_id: clarification.id, clarification_version: clarification.version,
      answer: 'Please prepare the requested result.', file_delivery_intent: 'none',
    });
    const firstKey = answer.mock.calls[0]?.[2];

    await within(card).findByRole('alert');
    const retryRequiredChoice = within(card).getByRole('radio', { name: '需要交付文件' });
    const retrySubmit = within(card).getByRole('button', { name: '提交并继续' });
    expect(retryRequiredChoice).toBeEnabled();
    await user.click(retryRequiredChoice);
    expect(retryRequiredChoice).toBeChecked();
    expect(retrySubmit).toBeEnabled();
    await user.click(retrySubmit);
    await waitFor(() => expect(answer).toHaveBeenCalledTimes(2));
    expect(answer.mock.calls[1]?.[1]).toEqual({
      clarification_id: clarification.id, clarification_version: clarification.version,
      answer: 'Please prepare the requested result.', file_delivery_intent: 'required',
    });
    expect(answer.mock.calls[1]?.[2]).not.toBe(firstKey);
    expect(await within(card).findByRole('status')).toHaveTextContent('补充信息已提交，等待任务状态更新。');
  });

  it('requires a Workspace before offering file delivery on an active route clarification', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const clarification = { id: 'k7654321', version: 4, call_id: 'morde-route-file-delivery-intent',
      question: 'Do you need a file saved or only a chat answer?' };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, workspace_id: undefined, status: 'running', result: null,
      waiting_reason: null, clarification_request: clarification, finished_at: null });
    const answer = vi.spyOn(portalApi, 'answerTaskInput').mockResolvedValue({
      task_id: task.id, action: 'answer_input', status: 'running', unsettled_operation_ids: [],
    });
    const user = userEvent.setup();
    renderPage();

    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    expect(within(card).getByRole('radio', { name: '只需在聊天中回答' })).toBeInTheDocument();
    expect(within(card).queryByRole('radio', { name: '需要交付文件' })).not.toBeInTheDocument();
    expect(within(card).getByRole('note')).toHaveTextContent('先绑定 Workspace，再重新提交此澄清');
    const answerBox = within(card).getByRole('textbox', { name: '澄清问题答复' });
    await user.type(answerBox, 'No file is needed.');
    await user.click(within(card).getByRole('radio', { name: '只需在聊天中回答' }));
    await user.click(within(card).getByRole('button', { name: '提交并继续' }));
    await waitFor(() => expect(answer).toHaveBeenCalledWith(task.id, {
      clarification_id: clarification.id, clarification_version: clarification.version,
      answer: 'No file is needed.', file_delivery_intent: 'none',
    }, expect.any(String)));
  });

  it('links a browser authentication handoff to the exact task host', async () => {
    mockCommon({ conversations: [conversation], messages: [message], hosts: [targetHost] });
    const clarification = { id: 'k7654321', version: 2, call_id: 'call-clarify', question: '请先在云端浏览器登录，然后告诉我继续。' };
    vi.spyOn(portalApi, 'task').mockResolvedValue({
      ...task, status: 'waiting_user', result: null, waiting_reason: 'clarification_required', clarification_request: clarification,
      host_id: targetHost.id, steps: [{ summary_truncated: false, id: 's1234567', sequence: 1, attempt: 1, retryable: false, kind: 'tool', status: 'succeeded',
        title: 'Run cloud dsh tool: browser_prepare_user_handoff', summary: '', created_at: timestamp }], finished_at: null,
    });
    renderPage();

    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '待补充信息' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('link', { name: '打开目标电脑进行登录' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /提交并继续/u })).not.toBeInTheDocument();
    expect(screen.queryByRole('form', { name: '补充任务信息' })).not.toBeInTheDocument();
  });

  it('does not offer a Host handoff link for an ordinary clarification', async () => {
    mockCommon({ conversations: [conversation], messages: [message], hosts: [targetHost] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null, waiting_reason: 'clarification_required',
      clarification_request: { id: 'k7654321', version: 2, call_id: 'call-clarify', question: '需要补充一个细节。' }, host_id: targetHost.id, finished_at: null });
    renderPage();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '待补充信息' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('link', { name: '打开目标电脑进行登录' })).not.toBeInTheDocument();
    expect(screen.queryByRole('form', { name: '补充任务信息' })).not.toBeInTheDocument();
  });

  it('keeps clarification answer controls in the conversation and task details read-only', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const clarification = { id: 'k7654321', version: 2, call_id: 'call-clarify', question: '文件应该保存在哪个目录？' };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null, waiting_reason: 'clarification_required', clarification_request: clarification, finished_at: null });
    const answer = vi.spyOn(portalApi, 'answerTaskInput');
    renderPage();
    const card = await screen.findByRole('region', { name: '对话中的澄清请求' });
    expect(within(card).getByRole('textbox', { name: '澄清问题答复' })).toBeInTheDocument();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '待补充信息' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('form', { name: '提交澄清回复' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('textbox', { name: '澄清问题答复' })).not.toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: '提交并继续' })).not.toBeInTheDocument();
    expect(answer).not.toHaveBeenCalled();
  });

  it('keeps clarification details read-only in task dynamics while preserving the conversation card', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const clarification = { id: 'k7654321', version: 2, call_id: 'call-clarify', question: '文件应该保存在哪个目录？' };
    const getTask = vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: 'clarification_required', clarification_request: clarification, finished_at: null });
    const answer = vi.spyOn(portalApi, 'answerTaskInput');
    renderPage();
    expect(await screen.findByRole('region', { name: '对话中的澄清请求' })).toBeInTheDocument();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('region', { name: '待补充信息' })).not.toBeInTheDocument();
    expect(screen.queryByRole('form', { name: '补充任务信息' })).not.toBeInTheDocument();
    expect(getTask).toHaveBeenCalled();
    expect(answer).not.toHaveBeenCalled();
  });

  it.each(['approval', 'clarification'] as const)('does not report a %s response as successful after access is revoked', async (kind) => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const, title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', disclosures: unknownApprovalDisclosures, expires_at: null };
    const clarification = { id: 'k7654321', version: 2, call_id: 'call-clarify', question: '文件应该保存在哪个目录？' };
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'waiting_user', result: null,
      waiting_reason: kind === 'approval' ? 'approval_required' : 'clarification_required',
      pending_request: kind === 'approval' ? approval : null,
      clarification_request: kind === 'clarification' ? clarification : null, finished_at: null });
    const revoked = new ApiError({ message: 'Task access was revoked', code: 'not_found', status: 404 });
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval').mockRejectedValue(revoked);
    const answer = vi.spyOn(portalApi, 'answerTaskInput');
    const accept = vi.spyOn(portalApi, 'acceptConversationMessage').mockRejectedValue(revoked);
    const user = userEvent.setup();
    renderPage();
    await openTaskDynamics();
    const activity = await findTaskActivity(task.id);
    if (kind === 'approval') {
      const approvalCard = await screen.findByRole('region', { name: '需要批准的操作' });
      await submitTaskApprovalMcpAppDecision(within(approvalCard).getByTitle('MCP App 操作审批') as HTMLIFrameElement, 'approve');
      await waitFor(() => expect(respond).toHaveBeenCalledWith(task.id, approval.id,
        { version: approval.version, decision: 'approve' }, expect.any(String)));
      expect(screen.queryByText('已批准，任务正在恢复。')).not.toBeInTheDocument();
      expect(await screen.findByRole('alert')).toHaveTextContent('请求的内容不存在');
    } else {
      expect(within(activity).queryByRole('region', { name: '待补充信息' })).not.toBeInTheDocument();
      expect(within(activity).queryByRole('textbox')).not.toBeInTheDocument();
      expect(within(activity).queryByRole('button', { name: /提交并继续/u })).not.toBeInTheDocument();
      answer.mockRejectedValue(revoked);
      const clarificationCard = await screen.findByRole('region', { name: '对话中的澄清请求' });
      await user.type(within(clarificationCard).getByRole('textbox', { name: '澄清问题答复' }), '放到 /workspace/reports');
      await user.click(within(clarificationCard).getByRole('button', { name: '提交并继续' }));
      await waitFor(() => expect(answer).toHaveBeenCalledWith(task.id, {
        clarification_id: clarification.id, clarification_version: clarification.version, answer: '放到 /workspace/reports',
      }, expect.any(String)));
      expect(within(clarificationCard).getByRole('alert')).toHaveTextContent('请求的内容不存在');
      expect(within(clarificationCard).queryByRole('textbox', { name: '澄清问题答复' })).not.toBeInTheDocument();
      expect(accept).not.toHaveBeenCalled();
      expect(screen.queryByText(/补充信息已提交|任务正在恢复/u)).not.toBeInTheDocument();
    }
  });

  it.each([401, 403, 404])('clears stale approval actions and refreshes the same Task after HTTP %i', async (status) => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const approval = { id: 'k1234567', version: 4, kind: 'approval' as const, status: 'pending' as const, title: '写入文件', object: '工作区文件', content: '创建报告.md', impact: '会新增一个文件', disclosures: unknownApprovalDisclosures, expires_at: null };
    const waitingTask = { ...task, status: 'waiting_user' as const, result: null, waiting_reason: 'approval_required',
      pending_request: approval, finished_at: null };
    const stoppingTask = { ...waitingTask, status: 'cancelling' as const, waiting_reason: null,
      current_step: 'Stopping after approval permission changed', pending_request: null };
    const getTask = vi.spyOn(portalApi, 'task').mockResolvedValueOnce(waitingTask).mockResolvedValueOnce(waitingTask)
      .mockResolvedValue(stoppingTask);
    const respond = vi.spyOn(portalApi, 'respondToTaskApproval').mockRejectedValue(new ApiError({
      message: 'approval access changed', code: status === 404 ? 'not_found' : 'forbidden', status,
    }));
    renderPage();
    await openTaskDynamics();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('button', { name: '允许本次操作' })).not.toBeInTheDocument();
    const approvalCard = await screen.findByRole('region', { name: '需要批准的操作' });
    await submitTaskApprovalMcpAppDecision(within(approvalCard).getByTitle('MCP App 操作审批') as HTMLIFrameElement, 'approve');
    await waitFor(() => expect(respond).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(getTask).toHaveBeenCalledTimes(3));
    expect(await screen.findByText('正在停止')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '允许本次操作' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '拒绝' })).not.toBeInTheDocument();
  });

  it('keeps a paused Task free of direct task-level controls', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    const pausedTask = { ...task, status: 'paused' as const, result: null, finished_at: null,
      current_revision: 5, desired_revision: 5 };
    vi.spyOn(portalApi, 'task').mockResolvedValue(pausedTask);
    const action = vi.spyOn(portalApi, 'taskAction');
    renderPage();
    await openTaskDynamics();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).getByText('已暂停')).toBeInTheDocument();
    expect(within(activity).queryByRole('button', { name: /继续|优先|暂停|停止/u })).not.toBeInTheDocument();
    expect(action).not.toHaveBeenCalled();
  });

  it('keeps cancellation in the executing state until the server confirms stop', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'cancelling', result: null, stop_request: null, finished_at: null });
    renderPage();
    await openTaskDynamics();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).getByText('正在停止')).toBeInTheDocument();
    expect(within(activity).queryByText(/已确认任务停止/)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '停止任务' })).not.toBeInTheDocument();
  });

  it('does not expose a direct task-stop button in the conversation or task details', async () => {
    mockCommon({ conversations: [conversation], messages: [message] });
    vi.spyOn(portalApi, 'task').mockResolvedValue({ ...task, status: 'running', result: null, finished_at: null,
      current_revision: 5, desired_revision: 5 });
    renderPage();

    expect(await screen.findByRole('article', { name: '你的消息' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '停止此任务' })).not.toBeInTheDocument();
    await openTaskDynamics();
    const activity = await findTaskActivity(task.id);
    expect(within(activity).queryByRole('button', { name: '停止此任务' })).not.toBeInTheDocument();
  });
});
