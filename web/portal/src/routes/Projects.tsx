import { useEffect, useLayoutEffect, useRef, useState, type KeyboardEvent, type ReactNode } from 'react';
import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query';
import { useSearchParams } from 'react-router';
import { ApiError, requestFetch } from '../api/client';
import { isTransientNetworkError } from '../api/errors';
import type { components } from '../api/schema';
import { errorDetails, newIdempotencyKey, portalApi } from '../app/api';
import { useAuth } from '../app/auth';
import { useNetworkReadNotice } from '../app/use-network-read-notice';
import { useMessageOutbox } from '../app/use-message-outbox';
import { useMessageVariantOutbox } from '../app/use-message-variant-outbox';
import type { MessageVariantOutboxEntry } from '../app/use-message-variant-outbox';
import { buildMessageVariantTimeline, createMessageVariant, maxMessageVariantScalars, messageVariantActionLabel, messageVariantContentTooLong } from '../app/message-variants';
import type { MessageVariantAction, VersionableMessage } from '../app/message-variants';
import { needsMessageUpload, uploadMessage } from '../app/message-upload';
import { deliveryStatusText, routingFailureText, routingStatusText, taskConversationPrivacyBlocked, taskConversationPrivacyBlockedText } from '../app/message-status';
import { clearProcessingRetryKey, processingRetryKey, retryEligibilityNeedsRefresh } from '../app/message-processing-retry';
import type { MessageOutboxEntry } from '../app/use-message-outbox';
import type { PendingConversationMessage } from '../app/message-outbox';
import { outboxReceiptRequest } from '../app/message-outbox';
import { useNativePCFinalDelivery } from '../app/use-native-pc-final-delivery';
import type { FinalConversationDelivery } from '../app/conversation-delivery-observation';
import { ChatMarkdown } from '../components/ChatMarkdown';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { Modal } from '../components/Modal';
import { MordeIcon } from '../components/MordeIcon';
import { AssistantReplySpeech } from '../components/AssistantReplySpeech';
import { AssistantVoiceInput } from '../components/AssistantVoiceInput';
import { projectApi } from '../app/project-api';
import type { CreateProjectWorkItemRequest, Project, ProjectConversation, ProjectConversationMessage, ProjectInvitation, ProjectMember, ProjectResource, ProjectRole, ProjectWorkItem, ProjectWorkItemCategory } from '../app/project-api';
import { FloatingError, FloatingNotice } from '../components/FloatingError';
import './MessageVariants.css';
import './Projects.css';

type RequestKeyRecord = { fingerprint: string; key: string };
type ActionNotice = { kind: 'success' | 'error' | 'unknown'; message: string };
type LedgerEntry = components['schemas']['ProjectBudgetLedgerEntry'];
type ResourceKind = components['schemas']['ProjectResourceKind'];
type ProjectMessageReceipt = { projectID: string; conversationID: string };
type ProjectVersionableMessage = ProjectConversationMessage & Pick<VersionableMessage, 'variant_group_id' | 'variant_version' | 'variant_action'>;
type ProjectConversationForkTarget = {
  projectID: string;
  conversationID: string;
  messageID: string;
  variantGroupID: string;
  variantVersion: number;
  actorID: string;
  serviceInstanceID: string;
};
type ProjectConversationForkReceipt = { conversation: ProjectConversation; contextTruncated: boolean };
type ProjectDialog = 'project' | 'invitations' | 'conversation' | 'work' | 'resource' | 'invite' | 'transfer' | 'budget';
type ProjectDraft = { content: string; modelID: string; hostID: string; workspaceID: string };

const emptyProjectDraft: ProjectDraft = { content: '', modelID: '', hostID: '', workspaceID: '' };
const projectSections = [
  { id: 'conversation', title: '共享对话', icon: 'chat' },
  { id: 'work', title: '工作项', icon: 'tasks' },
  { id: 'resources', title: '资源', icon: 'folder' },
  { id: 'members', title: '成员', icon: 'users' },
  { id: 'budget', title: '预算', icon: 'chart' },
] as const;
type ProjectSection = (typeof projectSections)[number]['id'];
const projectTaskStatusLabels: Record<components['schemas']['TaskStatus'], string> = {
  queued: '排队中', running: '执行中', waiting_user: '等待确认', pausing: '正在暂停', paused: '已暂停',
  cancelling: '正在停止', completed: '执行已结束', failed: '执行失败', cancelled: '已取消',
};

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === 'object' && !Array.isArray(value);
}

function projectConversationForkStorageKey(target: ProjectConversationForkTarget): string {
  return `morde.projects.conversation-fork.v1:${encodeURIComponent(JSON.stringify([
    target.actorID, target.serviceInstanceID, target.projectID, target.conversationID,
    target.messageID, target.variantGroupID, target.variantVersion,
  ]))}`;
}

function projectConversationForkActionScope(target: ProjectConversationForkTarget): string {
  return `project-conversation-fork:${target.actorID}:${target.serviceInstanceID}:${target.projectID}:${target.conversationID}:${target.messageID}:${target.variantGroupID}:${target.variantVersion}`;
}

function readProjectConversationForkIdempotencyKey(storageKey: string): string | null {
  try {
    const value = window.localStorage.getItem(storageKey);
    return value && /^[A-Za-z0-9._~-]{8,128}$/u.test(value) ? value : null;
  } catch { return null; }
}

function writeProjectConversationForkIdempotencyKey(storageKey: string, value: string): void {
  try { window.localStorage.setItem(storageKey, value); } catch { /* retry remains available during this page session */ }
}

function removeProjectConversationForkIdempotencyKey(storageKey: string): void {
  try { window.localStorage.removeItem(storageKey); } catch { /* no persistent retry record was available */ }
}

async function throwProjectConversationForkError(response: Response): Promise<never> {
  let payload: unknown;
  try { payload = await response.json(); } catch { payload = undefined; }
  const outer = isPlainRecord(payload) && isPlainRecord(payload.error) ? payload.error : {};
  const retryAfter = Number(response.headers.get('Retry-After'));
  throw new ApiError({
    message: typeof outer.message === 'string' ? outer.message : '创建项目对话分支失败，请核对当前消息后重试。',
    code: typeof outer.code === 'string' ? outer.code : 'internal',
    status: response.status,
    retryAfter: Number.isFinite(retryAfter) && retryAfter > 0 ? retryAfter : undefined,
    details: isPlainRecord(outer.details) ? outer.details : {},
  });
}

async function requestProjectConversationFork(target: ProjectConversationForkTarget, idempotencyKey: string): Promise<ProjectConversationForkReceipt> {
  const response = await requestFetch(`/api/projects/${encodeURIComponent(target.projectID)}/conversations/${encodeURIComponent(target.conversationID)}/forks`, {
    method: 'POST',
    cache: 'no-store',
    headers: {
      'Content-Type': 'application/json',
      'Idempotency-Key': idempotencyKey,
      'X-Morde-Service-Instance-ID': target.serviceInstanceID,
      'X-Morde-Actor-ID': target.actorID,
    },
    body: JSON.stringify({
      anchor_message_id: target.messageID,
      anchor_variant_group_id: target.variantGroupID,
      anchor_variant_version: target.variantVersion,
    } satisfies components['schemas']['CreateConversationForkRequest']),
  });
  if (!response.ok) return throwProjectConversationForkError(response);
  let value: unknown;
  try { value = await response.json(); } catch { throw new Error('项目分支响应格式无效。'); }
  if (!isPlainRecord(value) || !isPlainRecord(value.conversation) || typeof value.conversation.id !== 'string' ||
    !value.conversation.id || value.conversation.id === target.conversationID || value.conversation.project_id !== target.projectID ||
    !isPlainRecord(value.source) || value.source.conversation_id !== target.conversationID || value.source.message_id !== target.messageID ||
    value.source.variant_group_id !== target.variantGroupID || value.source.variant_version !== target.variantVersion ||
    !Number.isSafeInteger(value.source.sequence) || typeof value.context_truncated !== 'boolean') {
    throw new Error('项目分支响应与所选消息版本不一致。');
  }
  return { conversation: value.conversation as unknown as ProjectConversation, contextTruncated: value.context_truncated };
}

function definiteProjectMessageAcceptanceFailure(error: unknown) {
  if (!(error instanceof ApiError)) return false;
  return (error.status >= 400 && error.status < 500 && ![408, 425, 429].includes(error.status)) || error.status === 501;
}

function transientReadFailure(query: { isError: boolean; error: unknown }) {
  return query.isError && isTransientNetworkError(query.error);
}

function showReadError(query: { isError: boolean; error: unknown }) {
  return query.isError && !isTransientNetworkError(query.error);
}

function showReadLoading(query: { isPending: boolean; isError: boolean; error: unknown; data: unknown }) {
  return query.isPending || (transientReadFailure(query) && query.data === undefined);
}

function isUnlinkedProjectRetryFailure(message: ProjectConversationMessage): boolean {
  return message.role === 'user' && message.routing_status === 'failed' && !message.task_id
    && !message.related_task_id && !message.duplicate_of_message_id && message.routing_failure_reason !== 'partial_reply_interrupted'
    && message.routing_failure_reason !== 'privacy_context_reset_required';
}

function retryEligibilityReasonText(reason: string): string {
  switch (reason) {
    case 'route_not_failed': return '服务端确认这条消息当前不再处于失败状态；刷新对话后核对最新状态。';
    case 'task_already_created': return '服务端确认这条消息已关联任务；请从该任务查看进度。';
    case 'message_too_long': return '原文超过当前处理限制；请缩短后重新发送，不能原样重试。';
    case 'reconciliation_required': return '上次共享模型调用仍待对账；完成对账前不会重复处理。';
    case 'route_processing': return '这条消息仍在处理中；请稍后刷新状态。';
    case 'result_review_not_retryable': return '这条结果复核不支持从原消息重试。';
    case 'result_review_outcome_unknown': return '结果复核调用状态仍未知；核对完成前不会重试。';
    case 'retry_limit_reached': return '这条消息已达到重试次数上限。';
    default: return '服务端暂时无法确认这条消息是否可以重试；原消息仍已保留。';
  }
}

function retryEligibilityAllowsDispatch(eligibility: { retry_eligible: boolean; retry_reason: string; retry_warning?: string } | undefined): boolean {
  return eligibility?.retry_eligible === true && eligibility.retry_reason === 'retry_available'
    && (!eligibility.retry_warning || eligibility.retry_warning === 'previous_personal_model_call_outcome_unknown');
}

function roleLabel(role: ProjectRole) {
  return ({ owner: '负责人', member: '成员', viewer: '只读成员' })[role];
}

function invitationStateLabel(invitation: ProjectInvitation) {
  return ({ pending: '待接受', accepted: '已接受', revoked: '已撤回' })[invitation.state];
}

function workItemStateLabel(item: ProjectWorkItem) {
  return ({ open: '开放', blocked: '已阻塞', delivered: '已交付' })[item.state];
}

function workItemCategoryLabel(category: ProjectWorkItemCategory | undefined) {
  return ({ bug: '缺陷', request: '需求', unclassified: '未分类' })[category ?? 'unclassified'];
}

function safeMoney(value: number, currency: string) {
  if (!Number.isSafeInteger(value)) return '超出浏览器安全整数精度';
  const amount = BigInt(value);
  const whole = amount / 1_000_000n;
  const fraction = (amount % 1_000_000n).toString().padStart(6, '0').replace(/0+$/, '');
  return `${currency} ${whole.toLocaleString('zh-CN')}${fraction ? `.${fraction}` : ''}`;
}

function microsToInput(value: number) {
  if (!Number.isSafeInteger(value) || value < 0) return '';
  const amount = BigInt(value);
  const whole = amount / 1_000_000n;
  const fraction = (amount % 1_000_000n).toString().padStart(6, '0').replace(/0+$/, '');
  return `${whole}${fraction ? `.${fraction}` : ''}`;
}

function parseMicros(input: string): number | null {
  const match = /^(0|[1-9]\d*)(?:\.(\d{1,6}))?$/.exec(input.trim());
  if (!match) return null;
  const amount = BigInt(match[1]!) * 1_000_000n + BigInt((match[2] ?? '').padEnd(6, '0') || '0');
  if (amount < 1n || amount > BigInt(Number.MAX_SAFE_INTEGER)) return null;
  return Number(amount);
}

function usageLabel(entry: LedgerEntry) {
  if (entry.status === 'unknown') return '未知用量；费用尚未确认';
  if (!entry.actual_usage) return '尚无实际用量';
  return `输入 ${entry.actual_usage.input_tokens.toLocaleString('zh-CN')} tokens · 输出 ${entry.actual_usage.output_tokens.toLocaleString('zh-CN')} tokens`;
}

function ProjectEntries<T>({ label, items, pageSize, getKey, renderItem, grid = false, latest = false, pageState }: {
  label: string; items: readonly T[]; pageSize: number; getKey: (item: T) => string;
  renderItem: (item: T, showItem: (key: string) => boolean) => ReactNode;
  grid?: boolean; latest?: boolean; pageState?: { page: number; setPage: (page: number) => void };
}) {
  const [pageChoice, setPageChoice] = useState<number | null>(null);
  const lastPage = Math.max(0, Math.ceil(items.length / pageSize) - 1);
  const page = Math.min(pageState?.page ?? pageChoice ?? (latest ? lastPage : 0), lastPage);
  const setPage = (next: number) => {
    if (pageState) pageState.setPage(next);
    else setPageChoice(latest && next === lastPage ? null : next);
  };
  const showItem = (key: string) => {
    const index = items.findIndex((item) => getKey(item) === key);
    if (index < 0) return false;
    setPage(Math.floor(index / pageSize));
    return true;
  };
  return <section className="project-entries" aria-label={label}>
    <ul className={grid ? 'project-grid' : 'project-entry-list'}>
      {items.slice(page * pageSize, (page + 1) * pageSize).map((item) => <li key={getKey(item)}>{renderItem(item, showItem)}</li>)}
    </ul>
    {lastPage > 0 && <nav className="project-pagination" aria-label={`${label}分页`}>
      <button type="button" className="button button-secondary button-small" disabled={page === 0} onClick={() => setPage(page - 1)}>上一页</button>
      <span aria-live="polite">第 {page + 1} / {lastPage + 1} 页</span>
      <button type="button" className="button button-secondary button-small" disabled={page === lastPage} onClick={() => setPage(page + 1)}>下一页</button>
    </nav>}
  </section>;
}

function ProjectForm({ title, submitLabel, busyLabel, busy, disabled = false, onClose, onSubmit, children, feedback }: {
  title: string; submitLabel: string; busyLabel: string; busy: boolean; disabled?: boolean; onClose: () => void;
  onSubmit: () => void; children: ReactNode; feedback: ReactNode;
}) {
  return <Modal title={title} onClose={onClose} focusFirstField closeDisabled={busy}>
    <form onSubmit={(event) => { event.preventDefault(); if (!busy && !disabled) onSubmit(); }} aria-busy={busy}>
      <fieldset className="modal-body project-form-fields" disabled={busy} aria-label={title}>{children}</fieldset>
      {feedback}
      <footer className="modal-actions">
        <button type="button" className="button button-secondary" disabled={busy} onClick={onClose}>取消</button>
        <button type="submit" className="button button-primary" disabled={busy || disabled}>{busy ? busyLabel : submitLabel}</button>
      </footer>
    </form>
  </Modal>;
}

export function Projects() {
  const { user } = useAuth();
  if (user?.role !== 'user') return <section className="connection-section" role="status">
    <h2>项目功能仅支持普通用户</h2>
    <p className="muted">当前管理员账号没有项目成员身份。请使用普通用户账号打开项目，管理员账号仍可使用其他用户端功能。</p>
  </section>;
  return <UserProjects />;
}

function UserProjects() {
  const queryClient = useQueryClient();
  const { user } = useAuth();
  const [searchParams, setSearchParams] = useSearchParams();
  const projectID = searchParams.get('project') ?? '';
  const requestedSection = searchParams.get('tab');
  const activeSection = projectSections.find(({ id }) => id === requestedSection)?.id ?? 'conversation';
  const [projectSearch, setProjectSearch] = useState('');
  const [projectListPage, setProjectListPage] = useState(0);
  const searchInputRef = useRef<HTMLInputElement>(null);
  const [dialog, setDialog] = useState<ProjectDialog | null>(null);
  const headingRef = useRef<HTMLHeadingElement>(null);
  const previousProjectID = useRef(projectID);
  const threadRef = useRef<HTMLDivElement>(null);
  const followThreadEnd = useRef(true);
  const [projectName, setProjectName] = useState('');
  const [projectDescription, setProjectDescription] = useState('');
  const [inviteUserID, setInviteUserID] = useState('');
  const [inviteRole, setInviteRole] = useState<Exclude<ProjectRole, 'owner'>>('member');
  const [ownerTargetID, setOwnerTargetID] = useState('');
  const [resourceKind, setResourceKind] = useState<ResourceKind>('workspace');
  const [resourceID, setResourceID] = useState('');
  const [manualResource, setManualResource] = useState(false);
  const [workspaceFileView, setWorkspaceFileView] = useState<{
    projectID: string; workspaceID: string; revision?: number; cursor?: string; previousCursors: (string | undefined)[];
  } | null>(null);
  const [workTitle, setWorkTitle] = useState('');
  const [workDescription, setWorkDescription] = useState('');
  const [acceptanceCriteria, setAcceptanceCriteria] = useState('');
  const [workCategory, setWorkCategory] = useState<ProjectWorkItemCategory>('bug');
  const [workItemFilter, setWorkItemFilter] = useState<'all' | 'bug' | 'request' | 'unclaimed'>('all');
  const [blockReasons, setBlockReasons] = useState<Record<string, string>>({});
  const [taskChoices, setTaskChoices] = useState<Record<string, string>>({});
  const [deliveryChoices, setDeliveryChoices] = useState<Record<string, { taskID: string; workspaceID: string; revision: string }>>({});
  const [budgetCurrency, setBudgetCurrency] = useState('USD');
  const [budgetLimit, setBudgetLimit] = useState('');
  const [projectConversationTitle, setProjectConversationTitle] = useState('');
  const [conversationSelections, setConversationSelections] = useState<Record<string, string>>({});
  const [projectDrafts, setProjectDrafts] = useState<Record<string, ProjectDraft>>({});
  const [projectMessageReceipt, setProjectMessageReceipt] = useState<ProjectMessageReceipt | null>(null);
  const [selectedMessageVariantVersions, setSelectedMessageVariantVersions] = useState<Record<string, number>>({});
  const [editingMessageVariant, setEditingMessageVariant] = useState<{ groupID: string; messageID: string; content: string } | null>(null);
  const pendingProjectSave = useRef<Promise<void>>(Promise.resolve());
  const sendingProjectMessages = useRef(new Set<string>());
  const sendingVariantOperationKeys = useRef(new Set<string>());
  const [localOutgoingInvitations, setLocalOutgoingInvitations] = useState<Record<string, ProjectInvitation[]>>({});
  const [pendingAction, setPendingAction] = useState('');
  const [notice, setNotice] = useState<ActionNotice | null>(null);
  const [retryAcceptedMessageIDs, setRetryAcceptedMessageIDs] = useState<Set<string>>(() => new Set());
  const [unknownProjectRetryConfirmation, setUnknownProjectRetryConfirmation] = useState<{ messageID: string; warning: string } | null>(null);
  const [projectConversationForkConfirmation, setProjectConversationForkConfirmation] = useState<ProjectConversationForkTarget | null>(null);
  const [projectConversationForkError, setProjectConversationForkError] = useState<string | null>(null);
  const [projectConversationForkInFlightScope, setProjectConversationForkInFlightScope] = useState<string | null>(null);
  const [projectConversationForkRetryScope, setProjectConversationForkRetryScope] = useState<string | null>(null);
  const requestKeys = useRef(new Map<string, RequestKeyRecord>());
  const projectRetryInFlight = useRef(new Set<string>());
  const projectConversationForksInFlight = useRef(new Set<string>());
  const currentProjectRetryIdentity = useRef<{ actorID?: string; serviceInstanceID?: string }>({});

  const projectsQuery = useQuery({ queryKey: ['projects'], queryFn: projectApi.projects, retry: false });
  const projects = projectsQuery.data ?? [];
  const searchText = projectSearch.trim().toLocaleLowerCase();
  const visibleProjects = projects.filter((item) => !searchText || [item.name, item.description].some((value) => value?.toLocaleLowerCase().includes(searchText)));
  const searchProjects = (value: string) => { setProjectSearch(value); setProjectListPage(0); };
  const projectTaskMock = import.meta.env.DEV && import.meta.env.VITE_MOCK_API === '1';
  const projectQuery = useQuery({ queryKey: ['project', projectID], queryFn: () => projectApi.getProject(projectID), enabled: Boolean(projectID), retry: false });
  const project = projectQuery.data;
  const membersQuery = useQuery({ queryKey: ['project-members', projectID], queryFn: () => projectApi.members(projectID), enabled: Boolean(projectID), retry: false });
  const members = membersQuery.data ?? [];
  const resourcesQuery = useQuery({ queryKey: ['project-resources', projectID], queryFn: () => projectApi.resources(projectID), enabled: Boolean(projectID), retry: false });
  const resources = resourcesQuery.data ?? [];
  const visibleWorkspaceFileView = workspaceFileView?.projectID === projectID
    && resources.some((resource) => resource.kind === 'workspace' && resource.resource_id === workspaceFileView.workspaceID)
    ? workspaceFileView : null;
  const workspaceManifestQuery = useQuery({
    queryKey: ['project-workspace-files', projectID, visibleWorkspaceFileView?.workspaceID, visibleWorkspaceFileView?.revision, visibleWorkspaceFileView?.cursor],
    queryFn: () => projectApi.workspaceManifest(projectID, visibleWorkspaceFileView!.workspaceID, {
      limit: 100,
      ...(visibleWorkspaceFileView?.revision !== undefined ? { revision: visibleWorkspaceFileView.revision } : {}),
      ...(visibleWorkspaceFileView?.cursor ? { cursor: visibleWorkspaceFileView.cursor } : {}),
    }),
    enabled: Boolean(projectID && visibleWorkspaceFileView), retry: false,
  });
  const projectConversationsQuery = useQuery({ queryKey: ['project-conversations', projectID], queryFn: () => projectApi.projectConversations(projectID), enabled: Boolean(projectID), retry: false });
  const modelConnectionsQuery = useQuery({ queryKey: ['model-connections'], queryFn: portalApi.modelConnections, enabled: Boolean(projectID), retry: false });
  const taskHostsQuery = useQuery({ queryKey: ['project-task-hosts'], queryFn: portalApi.hosts, enabled: Boolean(projectID), retry: false });
  const taskWorkspacesQuery = useQuery({ queryKey: ['project-task-workspaces'], queryFn: portalApi.workspaces, enabled: Boolean(projectID), retry: false });
  const projectTaskCapabilitiesQuery = useQuery({ queryKey: ['service-capabilities'], queryFn: portalApi.capabilities, enabled: Boolean(projectID), retry: false });
  const outbox = useMessageOutbox(user?.id, projectTaskCapabilitiesQuery.data?.service_instance_id);
  const variantOutbox = useMessageVariantOutbox(user?.id, projectTaskCapabilitiesQuery.data?.service_instance_id);
  const activeOutboxScope = useRef(outbox.currentScope);
  useLayoutEffect(() => { activeOutboxScope.current = outbox.currentScope; }, [outbox.currentScope]);
  const projectTaskExecutionReady = projectTaskMock || projectTaskCapabilitiesQuery.data?.supported_features.includes('project_budget_execution') === true;
  const projectWorkItemsV2 = projectTaskCapabilitiesQuery.data?.supported_features.includes('project_work_items_v2') === true;
  const workItemsQuery = useQuery({
    queryKey: ['project-work-items', projectID, projectWorkItemsV2],
    queryFn: () => projectApi.workItems(projectID, projectWorkItemsV2),
    enabled: Boolean(projectID), retry: false,
  });
  const workItems = workItemsQuery.data ?? [];
  const visibleWorkItems = workItems.filter((item) => {
    if (!projectWorkItemsV2 || workItemFilter === 'all') return true;
    if (workItemFilter === 'unclaimed') return item.assignee_id === null;
    return item.category === workItemFilter;
  });
  const budgetQuery = useQuery({ queryKey: ['project-budget', projectID], queryFn: () => projectApi.budget(projectID), enabled: Boolean(projectID), retry: false });
  const budget = budgetQuery.data;
  const ledgerQuery = useQuery({ queryKey: ['project-budget-ledger', projectID], queryFn: () => projectApi.ledger(projectID), enabled: Boolean(projectID), retry: false });
  const ledger = ledgerQuery.data ?? [];
  const invitationsQuery = useQuery({ queryKey: ['my-project-invitations'], queryFn: projectApi.myInvitations, retry: false });
  const invitations = invitationsQuery.data ?? [];
  const tasksQuery = useQuery({ queryKey: ['project-task-candidates'], queryFn: projectApi.tasks, enabled: Boolean(projectID), retry: false,
    refetchInterval: (query) => query.state.data?.some((task) => ['queued', 'running', 'waiting_user', 'pausing', 'paused', 'cancelling'].includes(task.status)) ? 3000 : false });
  const tasks = tasksQuery.data ?? [];
  const projectConversations = projectConversationsQuery.data ?? [];
  const selectedProjectConversation = projectConversations.find((item) => item.id === conversationSelections[projectID])
    ?? projectConversations[0];
  const draftKey = `${projectID}/${selectedProjectConversation?.id ?? ''}`;
  const { content: projectPrompt, modelID: projectModelID, hostID: projectHostID, workspaceID: projectWorkspaceID } = projectDrafts[draftKey] ?? emptyProjectDraft;
  const updateProjectDraft = (changes: Partial<ProjectDraft> | ((draft: ProjectDraft) => Partial<ProjectDraft>)) => {
    setProjectDrafts((current) => {
      const draft = current[draftKey] ?? emptyProjectDraft;
      return { ...current, [draftKey]: { ...draft, ...(typeof changes === 'function' ? changes(draft) : changes) } };
    });
  };
  const selectProjectConversation = (id: string) => {
    followThreadEnd.current = true;
    setConversationSelections((current) => ({ ...current, [projectID]: id }));
    setProjectMessageReceipt(null);
  };
  const projectConversationMessagesQuery = useQuery({
    queryKey: ['project-conversation-messages', projectID, selectedProjectConversation?.id],
    queryFn: () => projectApi.projectConversationMessages(projectID, selectedProjectConversation!.id),
    enabled: Boolean(projectID && selectedProjectConversation), retry: false,
    refetchInterval: (query) => query.state.data?.some((message) => message.output_status === 'streaming') ? 1000
      : query.state.data?.some((message) => message.routing_status === 'pending' || message.routing_status === 'processing' || message.routing_status === 'waiting_adjustment') ? 2000 : 5000,
  });
  const projectConversationTaskIDs = [...new Set((projectConversationMessagesQuery.data ?? []).flatMap((message) =>
    message.role === 'user' && !message.duplicate_of_message_id ? [message.task_id, message.related_task_id].filter((id): id is string => Boolean(id)) : []))];
  const projectConversationTaskQueries = useQueries({ queries: projectConversationTaskIDs.map((id) => ({
    queryKey: ['project-conversation-task', id], queryFn: () => portalApi.task(id), enabled: Boolean(projectID && selectedProjectConversation), retry: false,
    refetchInterval: (query: { state: { data: Awaited<ReturnType<typeof portalApi.task>> | undefined } }) =>
      query.state.data ? ['completed', 'failed', 'cancelled'].includes(query.state.data.status) ? 5000 : 1500 : false,
  })) });
  const projectConversationTaskQueriesByID = new Map(projectConversationTaskIDs.map((id, index) => [id, projectConversationTaskQueries[index]]));
  useNetworkReadNotice([
    { failed: projectsQuery.isError, error: projectsQuery.error, retry: () => projectsQuery.refetch() },
    { failed: projectQuery.isError, error: projectQuery.error, retry: () => projectQuery.refetch() },
    { failed: membersQuery.isError, error: membersQuery.error, retry: () => membersQuery.refetch() },
    { failed: resourcesQuery.isError, error: resourcesQuery.error, retry: () => resourcesQuery.refetch() },
    { failed: workspaceManifestQuery.isError, error: workspaceManifestQuery.error, retry: () => workspaceManifestQuery.refetch() },
    { failed: projectConversationsQuery.isError, error: projectConversationsQuery.error, retry: () => projectConversationsQuery.refetch() },
    { failed: modelConnectionsQuery.isError, error: modelConnectionsQuery.error, retry: () => modelConnectionsQuery.refetch() },
    { failed: taskHostsQuery.isError, error: taskHostsQuery.error, retry: () => taskHostsQuery.refetch() },
    { failed: taskWorkspacesQuery.isError, error: taskWorkspacesQuery.error, retry: () => taskWorkspacesQuery.refetch() },
    { failed: projectTaskCapabilitiesQuery.isError, error: projectTaskCapabilitiesQuery.error, retry: () => projectTaskCapabilitiesQuery.refetch() },
    { failed: workItemsQuery.isError, error: workItemsQuery.error, retry: () => workItemsQuery.refetch() },
    { failed: budgetQuery.isError, error: budgetQuery.error, retry: () => budgetQuery.refetch() },
    { failed: ledgerQuery.isError, error: ledgerQuery.error, retry: () => ledgerQuery.refetch() },
    { failed: invitationsQuery.isError, error: invitationsQuery.error, retry: () => invitationsQuery.refetch() },
    { failed: tasksQuery.isError, error: tasksQuery.error, retry: () => tasksQuery.refetch() },
    { failed: projectConversationMessagesQuery.isError, error: projectConversationMessagesQuery.error, retry: () => projectConversationMessagesQuery.refetch() },
  ], '网络异常，项目数据暂时无法读取。');
  const projectMessagesByID = new Map<string, ProjectConversationMessage>();
  for (const message of projectConversationMessagesQuery.data ?? []) {
    if (!projectMessagesByID.has(message.id)) projectMessagesByID.set(message.id, message);
  }
  const projectConversationMessages = [...projectMessagesByID.values()].sort((left, right) =>
    left.sequence - right.sequence || left.created_at.localeCompare(right.created_at) || left.id.localeCompare(right.id));
  const projectPrivacyScope = JSON.stringify([user?.id, projectTaskCapabilitiesQuery.data?.service_instance_id, projectID, selectedProjectConversation?.id]);
  const [projectPrivacyEvidence, setProjectPrivacyEvidence] = useState({ scope: '', ids: [] as string[] });
  const blockedProjectTaskIDs = new Set([
    ...(projectPrivacyEvidence.scope === projectPrivacyScope ? projectPrivacyEvidence.ids : []),
    ...[...tasks, ...projectConversationTaskQueries.flatMap((query) => query.data ? [query.data] : [])]
      .filter((task) => task.conversation_id === selectedProjectConversation?.id && taskConversationPrivacyBlocked(task)).map((task) => task.id),
  ]);
  const blockedProjectTaskSignature = [...blockedProjectTaskIDs].sort().join(',');
  if (projectPrivacyEvidence.scope !== projectPrivacyScope || projectPrivacyEvidence.ids.join(',') !== blockedProjectTaskSignature) {
    setProjectPrivacyEvidence({ scope: projectPrivacyScope, ids: blockedProjectTaskSignature ? blockedProjectTaskSignature.split(',') : [] });
  }
  const projectPrivacyGuardKey = blockedProjectTaskSignature
    ? JSON.stringify([user?.id, projectID, selectedProjectConversation?.id, blockedProjectTaskSignature]) : '';
  const [projectPrivacyCheckedKey, setProjectPrivacyCheckedKey] = useState('');
  const projectPrivacyRefreshPending = Boolean(projectPrivacyGuardKey && projectPrivacyCheckedKey !== projectPrivacyGuardKey);
  const refetchProjectPrivacyMessages = projectConversationMessagesQuery.refetch;
  useEffect(() => {
    if (!projectPrivacyGuardKey || !selectedProjectConversation?.id) return;
    let active = true;
    let retry: ReturnType<typeof setTimeout> | undefined;
    const queryKey = ['project-conversation-messages', projectID, selectedProjectConversation.id] as const;
    const refresh = () => {
      void queryClient.invalidateQueries({ queryKey, exact: true }, { cancelRefetch: false })
        .then(() => refetchProjectPrivacyMessages({ cancelRefetch: true }))
        .then((result) => {
          if (!active) return;
          if (result.isSuccess) setProjectPrivacyCheckedKey(projectPrivacyGuardKey);
          else retry = setTimeout(refresh, 5_000);
        })
        .catch(() => { if (active) retry = setTimeout(refresh, 5_000); });
    };
    refresh();
    return () => { active = false; if (retry) clearTimeout(retry); };
  }, [projectID, projectPrivacyGuardKey, queryClient, refetchProjectPrivacyMessages, selectedProjectConversation?.id]);
  const projectRequiresPrivacyReset = blockedProjectTaskIDs.size > 0 || projectConversationMessages.some((message) =>
    message.routing_failure_reason === 'partial_reply_interrupted' || message.routing_failure_reason === 'privacy_context_reset_required');
  const selectedVariantMap = new Map(Object.entries(selectedMessageVariantVersions).map(([groupID, version]) => [groupID, version]));
  const projectVariantTimeline = buildMessageVariantTimeline(projectConversationMessages as ProjectVersionableMessage[], selectedVariantMap);
  const visibleProjectConversationMessages = projectVariantTimeline.items;
  const deliveryScope = user?.id && projectID && selectedProjectConversation &&
    (window as Window & { morde?: unknown }).morde &&
    projectTaskCapabilitiesQuery.data?.supported_features.includes('conversation_delivery_receipts_v1') &&
    projectTaskCapabilitiesQuery.data.service_instance_id && !projectConversationMessagesQuery.isError
    ? JSON.stringify([projectTaskCapabilitiesQuery.data.service_instance_id, user.id, projectID, selectedProjectConversation.id]) : '';
  const finalProjectDeliveries = deliveryScope && selectedProjectConversation
    ? projectConversationTaskQueries.flatMap((query): FinalConversationDelivery[] => {
      const task = query.isError ? null : query.data;
      const revision = task?.current_revision;
      if (!task || blockedProjectTaskIDs.has(task.id) || task.initiator_id !== user?.id || task.conversation_id !== selectedProjectConversation.id ||
          typeof revision !== 'number' || (task.desired_revision != null && task.desired_revision !== revision) ||
          task.result_message_pending) return [];
      const message = visibleProjectConversationMessages.reduce<ProjectConversationMessage | undefined>((latest, row) => {
        if (row.role !== 'assistant' || row.conversation_id !== selectedProjectConversation.id ||
            row.message_kind === 'task_start_plan' || row.message_kind === 'task_progress' || row.delivery_status !== 'applied' ||
            row.output_status === 'streaming' || row.output_status === 'interrupted' ||
            (row.task_id === task.id && row.output_task_revision != null && row.output_task_revision !== revision)) return latest;
        const publishedSource = task.result_message_published && row.sources?.some((source) =>
          source.task_id === task.id && source.task_revision === revision);
        const snapshot = task.assistant_message;
        const confirmed = snapshot?.task_revision === revision && snapshot.status === 'completed';
        const matched = publishedSource || (row.task_id === task.id && (confirmed ? snapshot.id === row.id :
          ['completed', 'failed', 'cancelled'].includes(task.status)));
        return matched && (!latest || row.sequence > latest.sequence) ? row : latest;
      }, undefined);
      return message ? [{ conversationID: selectedProjectConversation.id, taskID: task.id, revision, messageID: message.id }] : [];
    }) : [];
  useNativePCFinalDelivery(deliveryScope, finalProjectDeliveries);


  const canOperateProjectConversation = members.some((member) => member.user_id === user?.id && member.role !== 'viewer');
  useLayoutEffect(() => {
    currentProjectRetryIdentity.current = { actorID: user?.id, serviceInstanceID: projectTaskCapabilitiesQuery.data?.service_instance_id };
  }, [projectTaskCapabilitiesQuery.data?.service_instance_id, user?.id]);
  const projectRetryCandidateMessages = visibleProjectConversationMessages.filter((message) =>
    isUnlinkedProjectRetryFailure(message) && canOperateProjectConversation && Boolean(user?.id) && message.actor_id === user?.id);
  const projectRetryEligibilityQueries = useQueries({ queries: projectRetryCandidateMessages.map((message) => {
    const actorID = user!.id;
    const serviceInstanceID = projectTaskCapabilitiesQuery.data?.service_instance_id ?? '';
    return {
      queryKey: ['project-conversation-message-retry-eligibility', projectID, message.conversation_id, message.id, actorID, serviceInstanceID],
      queryFn: () => projectApi.projectConversationMessageRetryEligibility(projectID, message.conversation_id, message.id, serviceInstanceID, actorID),
      enabled: Boolean(!projectTaskMock && serviceInstanceID && projectTaskCapabilitiesQuery.data?.supported_features.includes('conversation_auto_routing_v1')),
      staleTime: 5_000,
      retry: false,
      refetchOnWindowFocus: false,
      refetchInterval: (query: { state: { data: Awaited<ReturnType<typeof projectApi.projectConversationMessageRetryEligibility>> | undefined } }) =>
        retryEligibilityNeedsRefresh(query.state.data) ? 2000 : false,
      refetchIntervalInBackground: true,
    };
  }) });
  const projectRetryEligibilityByMessageID = new Map(projectRetryCandidateMessages.map((message, index) =>
    [message.id, projectRetryEligibilityQueries[index]] as const));
  const latestProjectMessageByTaskID = new Map<string, string>();
  for (const message of visibleProjectConversationMessages) {
    const taskID = message.task_id ?? message.related_task_id;
    if (message.role === 'user' && !message.duplicate_of_message_id && taskID) latestProjectMessageByTaskID.set(taskID, message.id);
  }
  const readyTextModels = modelConnectionsQuery.data?.items.filter((model) => model.checked_at && model.capabilities.text) ?? [];
  const effectiveProjectModelID = projectModelID || (readyTextModels.length === 1 ? readyTextModels[0]?.id : '') || '';

  const currentMember = members.find((member) => member.user_id === user?.id);
  const isOwner = currentMember?.role === 'owner';
  const canEditWork = currentMember?.role === 'owner' || currentMember?.role === 'member';
  const memberName = (id: string) => id === user?.id ? user.name || '你' : id;
  const sessionInvitations = localOutgoingInvitations[projectID] ?? [];
  const pendingInvitations = invitations.filter((invitation) => invitation.state === 'pending').length;
  const taskByID = new Map(tasks.map((task) => [task.id, task]));
  const projectIsAgentProcessing = visibleProjectConversationMessages.some((message) => {
    if (message.role !== 'user' || message.duplicate_of_message_id) return false;
    const taskID = message.task_id ?? message.related_task_id;
    if (!taskID) return message.routing_status === 'processing' && !projectConversationMessagesQuery.isError && !projectConversationMessagesQuery.isRefetchError;
    const query = projectConversationTaskQueriesByID.get(taskID);
    const task = query?.data;
    const revisionIsCurrent = task?.current_revision === undefined || task?.desired_revision === undefined ||
      task.current_revision === task.desired_revision;
    return latestProjectMessageByTaskID.get(taskID) === message.id && Boolean(task) && !query?.isError && !query?.isRefetchError &&
      task?.status === 'running' && task.current_revision_started === true && revisionIsCurrent && !task.waiting_reason &&
      task.pending_request?.status !== 'pending';
  });
  const projectHostIDs = new Set(resources.filter((resource) => resource.kind === 'host').map((resource) => resource.resource_id));
  const taskHosts = (taskHostsQuery.data?.items ?? []).filter((host) => projectHostIDs.has(host.id) && host.state === 'running' && host.control_state === 'ai');
  const selectedTaskHost = taskHosts.find((host) => host.id === projectHostID);
  const projectWorkspaceIDs = new Set(resources.filter((resource) => resource.kind === 'workspace').map((resource) => resource.resource_id));
  const taskWorkspaces = (taskWorkspacesQuery.data?.items ?? []).filter((workspace) => projectWorkspaceIDs.has(workspace.id)
    && workspace.state === 'ready' && Number.isSafeInteger(workspace.revision) && workspace.revision >= 0)
    .filter((workspace) => !selectedTaskHost || selectedTaskHost.workspaces.some((binding) => binding.workspace.id === workspace.id
      && binding.state === 'active' && binding.sync_state === 'healthy'
      && binding.desired_revision === workspace.revision && binding.applied_revision === workspace.revision));
  const selectedTaskWorkspace = taskWorkspaces.find((workspace) => workspace.id === projectWorkspaceID);
  const invalidTaskTargetSelection = Boolean(projectHostID && !selectedTaskHost) || Boolean(projectWorkspaceID && !selectedTaskWorkspace);
  const visibleProjectMessageReceipt = projectMessageReceipt?.projectID === projectID
    && projectMessageReceipt.conversationID === selectedProjectConversation?.id ? projectMessageReceipt : null;
  const pendingProjectMessages = outbox.entries.filter(({ message }) => message.projectID === projectID
    && message.conversationID === selectedProjectConversation?.id);

  const resourceOptions = resourceKind === 'host' ? taskHostsQuery.data?.items ?? [] : taskWorkspacesQuery.data?.items ?? [];
  const linkableResources = resourceOptions.filter(({ id }) => !resources.some((resource) => resource.kind === resourceKind && resource.resource_id === id));
  const resourceName = (kind: ResourceKind, id: string) => {
    const available = kind === 'host' ? taskHostsQuery.data?.items : taskWorkspacesQuery.data?.items;
    return available?.find((item) => item.id === id)?.name || id;
  };

  useLayoutEffect(() => {
    if (previousProjectID.current === projectID) return;
    previousProjectID.current = projectID;
    followThreadEnd.current = true;
    setDialog(null);
    setWorkItemFilter('all');
    setWorkspaceFileView(null);
    setUnknownProjectRetryConfirmation(null);
    setProjectConversationForkConfirmation(null);
    setProjectConversationForkError(null);
    setProjectConversationForkRetryScope(null);
    const heading = headingRef.current;
    heading?.focus({ preventScroll: true });
    const scrollPage = heading?.closest<HTMLElement>('.morde-page');
    if (scrollPage) scrollPage.scrollTop = 0;
  }, [projectID]);

  useLayoutEffect(() => {
    const thread = threadRef.current;
    if (thread && followThreadEnd.current) thread.scrollTop = thread.scrollHeight;
  });

  const openProject = (id: string) => setSearchParams({ project: id });
  const selectSection = (section: ProjectSection) => {
    if (section === activeSection) return;
    if (section === 'conversation') followThreadEnd.current = true;
    setSearchParams({ project: projectID, tab: section }, { replace: true });
  };
  const onSectionKeyDown = (event: KeyboardEvent<HTMLButtonElement>, section: ProjectSection) => {
    const index = projectSections.findIndex(({ id }) => id === section);
    const last = projectSections.length - 1;
    const next = event.key === 'Home' ? 0 : event.key === 'End' ? last : event.key === 'ArrowRight' ? (index + 1) % (last + 1)
      : event.key === 'ArrowLeft' ? (index + last) % (last + 1) : -1;
    if (next < 0) return;
    event.preventDefault();
    const target = projectSections[next]!.id;
    selectSection(target);
    event.currentTarget.parentElement?.querySelector<HTMLElement>(`#project-tab-${target}`)?.focus();
  };
  const showDialog = (next: ProjectDialog) => {
    setNotice(null);
    setDialog(next);
  };
  const closeDialog = () => {
    setNotice(null);
    setDialog(null);
  };

  const invalidateProjectData = async () => Promise.all([
    queryClient.invalidateQueries({ queryKey: ['projects'] }),
    queryClient.invalidateQueries({ queryKey: ['project'] }),
    queryClient.invalidateQueries({ queryKey: ['project-members'] }),
    queryClient.invalidateQueries({ queryKey: ['project-resources'] }),
    queryClient.invalidateQueries({ queryKey: ['project-work-items'] }),
    queryClient.invalidateQueries({ queryKey: ['project-conversations'] }),
    queryClient.invalidateQueries({ queryKey: ['project-conversation-messages'] }),
    queryClient.invalidateQueries({ queryKey: ['project-budget'] }),
    queryClient.invalidateQueries({ queryKey: ['project-budget-ledger'] }),
    queryClient.invalidateQueries({ queryKey: ['my-project-invitations'] }),
    queryClient.invalidateQueries({ queryKey: ['project-task-candidates'] }),
  ]);

  const requestKeyFor = (scope: string, request: unknown) => {
    const fingerprint = JSON.stringify(request);
    const existing = requestKeys.current.get(scope);
    if (existing?.fingerprint === fingerprint) return existing.key;
    const key = newIdempotencyKey();
    requestKeys.current.set(scope, { fingerprint, key });
    return key;
  };

  const runAction = async <T,>(input: {
    action: string;
    run: () => Promise<T>;
    requestKey?: { scope: string; key: string };
    onSuccess?: (value: T) => void;
    successMessage: string;
  }) => {
    if (pendingAction) return;
    setPendingAction(input.action);
    setNotice(null);
    try {
      const value = await input.run();
      if (input.requestKey) requestKeys.current.delete(input.requestKey.scope);
      input.onSuccess?.(value);
      setNotice({ kind: 'success', message: input.successMessage });
    } catch (error) {
      const definite = error instanceof ApiError && (error.status < 500 || error.status === 501);
      if (definite && input.requestKey) requestKeys.current.delete(input.requestKey.scope);
      const message = errorDetails(error).message;
      setNotice({
        kind: definite ? 'error' : 'unknown',
        message: definite ? message : `结果尚未确认：${message}。已刷新项目数据，请以服务端返回状态为准；重试同一操作会复用请求编号。`,
      });
    } finally {
      await invalidateProjectData();
      setPendingAction('');
    }
  };

  const openProjectConversationForkConfirmation = (target: ProjectConversationForkTarget) => {
    const scope = projectConversationForkActionScope(target);
    const storageKey = projectConversationForkStorageKey(target);
    setProjectConversationForkError(null);
    setProjectConversationForkRetryScope(requestKeys.current.has(scope) || readProjectConversationForkIdempotencyKey(storageKey) ? scope : null);
    setProjectConversationForkConfirmation(target);
  };

  const submitProjectConversationFork = async () => {
    const target = projectConversationForkConfirmation;
    if (!target) return;
    if (projectRequiresPrivacyReset) {
      setProjectConversationForkError('请新建空白会话并重新描述请求。');
      return;
    }
    const scope = projectConversationForkActionScope(target);
    if (projectConversationForksInFlight.current.has(scope)) return;
    if (user?.id !== target.actorID || project?.id !== target.projectID ||
      projectTaskCapabilitiesQuery.data?.service_instance_id !== target.serviceInstanceID ||
      selectedProjectConversation?.id !== target.conversationID || !canOperateProjectConversation) {
      setProjectConversationForkError('项目成员或服务身份已变化。请关闭此窗口，并从当前共享对话重新选择消息版本。');
      return;
    }
    const anchor = visibleProjectConversationMessages.find((message) => message.id === target.messageID &&
      message.conversation_id === target.conversationID && message.delivery_status === 'applied' &&
      message.message_kind !== 'task_progress' && message.message_kind !== 'task_start_plan' &&
      message.output_status !== 'streaming' && message.output_status !== 'interrupted');
    const currentGroupID = projectVariantTimeline.groupByMessageID.get(target.messageID);
    const group = currentGroupID ? projectVariantTimeline.groups.get(currentGroupID) : undefined;
    const currentVersion = group ? selectedMessageVariantVersions[group.id] ?? group.latestVersion : 0;
    const version = group?.versions.get(target.variantVersion);
    if (!anchor || currentGroupID !== target.variantGroupID || currentVersion !== target.variantVersion ||
      !version?.messages.some((message) => message.id === target.messageID) ||
      !/^m[a-z0-9]{7}$/u.test(target.variantGroupID) || !Number.isSafeInteger(target.variantVersion) || target.variantVersion < 1) {
      setProjectConversationForkError('所选消息版本已不在当前可见历史中。请关闭此窗口、刷新共享对话后重新选择。');
      return;
    }

    const storageKey = projectConversationForkStorageKey(target);
    const body = {
      project_id: target.projectID,
      conversation_id: target.conversationID,
      anchor_message_id: target.messageID,
      anchor_variant_group_id: target.variantGroupID,
      anchor_variant_version: target.variantVersion,
    };
    const idempotencyKey = readProjectConversationForkIdempotencyKey(storageKey) ?? requestKeyFor(scope, body);
    writeProjectConversationForkIdempotencyKey(storageKey, idempotencyKey);
    projectConversationForksInFlight.current.add(scope);
    setProjectConversationForkInFlightScope(scope);
    setProjectConversationForkError(null);
    setNotice(null);
    try {
      const receipt = await requestProjectConversationFork(target, idempotencyKey);
      removeProjectConversationForkIdempotencyKey(storageKey);
      requestKeys.current.delete(scope);
      queryClient.setQueryData<ProjectConversation[]>(['project-conversations', target.projectID], (current) => [
        receipt.conversation,
        ...(current ?? []).filter((conversation) => conversation.id !== receipt.conversation.id),
      ]);
      selectProjectConversation(receipt.conversation.id);
      setProjectConversationForkConfirmation(null);
      setProjectConversationForkError(null);
      setProjectConversationForkRetryScope(null);
      setNotice({ kind: 'success', message: receipt.contextTruncated
        ? '已创建项目分支。较早的部分历史超出服务端保留范围；附件、审批、等待和运行中任务未复制。'
        : '已创建项目分支。原共享对话保持不变；附件、审批、等待和运行中任务未复制。' });
      void queryClient.invalidateQueries({ queryKey: ['project-conversations', target.projectID] });
      void queryClient.invalidateQueries({ queryKey: ['project-conversation-messages', target.projectID, target.conversationID] });
      void queryClient.invalidateQueries({ queryKey: ['project-conversation-messages', target.projectID, receipt.conversation.id] });
    } catch (error) {
      const details = errorDetails(error);
      const uncertain = !(error instanceof ApiError) || error.status >= 500 || [408, 425, 429].includes(error.status);
      if (!uncertain) {
        removeProjectConversationForkIdempotencyKey(storageKey);
        requestKeys.current.delete(scope);
        setProjectConversationForkRetryScope(null);
      }
      if (error instanceof ApiError && error.status === 409) {
        setProjectConversationForkError('共享对话权限或所选消息版本已变化。已刷新来源对话；请关闭窗口并重新选择。');
        void queryClient.invalidateQueries({ queryKey: ['project-conversation-messages', target.projectID, target.conversationID] });
      } else if (uncertain) {
        setProjectConversationForkRetryScope(scope);
        setProjectConversationForkError('服务端尚未确认创建结果。再次点击“核对并重试”会复用同一请求编号。');
        setNotice({ kind: 'unknown', message: '项目分支创建结果待确认；再次重试会复用同一请求编号。' });
      } else {
        setProjectConversationForkError(details.message);
        setNotice({ kind: 'error', message: details.message });
      }
    } finally {
      projectConversationForksInFlight.current.delete(scope);
      setProjectConversationForkInFlightScope((current) => current === scope ? null : current);
    }
  };

  const createProjectConversation = () => {
    if (!project || !canOperateProjectConversation) return;
    const title = projectConversationTitle.trim();
    const body = title ? { title } : {};
    const scope = `create-project-conversation:${project.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.createProjectConversation(project.id, body, key), requestKey: { scope, key },
      onSuccess: (created) => {
        queryClient.setQueryData<ProjectConversation[]>(['project-conversations', project.id], (previous) => [
          created, ...(previous ?? []).filter((item) => item.id !== created.id),
        ]);
        selectProjectConversation(created.id);
        setProjectConversationTitle('');
        setDialog(null);
      },
      successMessage: '共享对话已创建。',
    });
  };

  const sendProjectMessage = async (entry: MessageOutboxEntry, reconcile: boolean) => {
    let { scope, message } = entry;
    const id = message.request.client_message_id;
    if (sendingProjectMessages.current.has(id)) return;
    sendingProjectMessages.current.add(id);
    try {
      if (scope === outbox.unknownScope) {
        if (!projectTaskCapabilitiesQuery.data?.service_instance_id || !reconcile) {
          await outbox.change(scope, id, (current) => ({ ...current, status: 'pending', error: '等待确认原服务和账号。' }));
          return;
        }
        message = { ...message, serviceInstanceID: projectTaskCapabilitiesQuery.data.service_instance_id };
        const nextScope = await outbox.add(message);
        await outbox.remove(scope, id);
        scope = nextScope;
      }
      if (scope !== activeOutboxScope.current || !message.projectID || !message.conversationID || !user || message.actorID !== user.id || !message.serviceInstanceID
        || message.serviceInstanceID !== projectTaskCapabilitiesQuery.data?.service_instance_id) {
        throw new Error('账号或服务尚未确认，消息保留在本机。');
      }
      const currentCapabilities = await portalApi.capabilities();
      if (currentCapabilities.service_instance_id !== message.serviceInstanceID) {
        throw new Error('服务身份已变化，消息保留在原服务的本机队列中。');
      }
      const targetProjectID = message.projectID;
      const targetConversationID = message.conversationID;
      const checkScope = () => {
        if (scope !== activeOutboxScope.current) throw new Error('账号或服务已变化，消息保留在本机。');
      };
      await outbox.change(scope, id, (current) => ({ ...current, status: 'sending', error: undefined }));
      checkScope();
      let receipt = reconcile ? (await projectApi.projectConversationMessages(targetProjectID, targetConversationID, id, message.serviceInstanceID, message.actorID))
        .find((item) => item.client_message_id === id) : undefined;
      if (!receipt) {
        checkScope();
        const request = outboxReceiptRequest(message);
        if (request.client_attachment_ids?.length) throw new Error('项目附件上传尚未在此页面开放；原消息和附件已保留。');
        receipt = needsMessageUpload(request.content)
          ? await uploadMessage<components['schemas']['ProjectConversationMessage']>(
            { projectID: targetProjectID, conversationID: targetConversationID },
            request, message.serviceInstanceID, message.actorID, checkScope,
          )
          : (await projectApi.acceptProjectConversationMessage(targetProjectID, targetConversationID, request, id, message.serviceInstanceID, message.actorID)).message;
      }
      checkScope();
      if (receipt.conversation_id !== targetConversationID || receipt.actor_id !== user.id || receipt.owner_id !== message.conversationOwnerID
        || receipt.client_message_id !== id || receipt.content !== message.request.content || receipt.role !== 'user') {
        throw new Error('服务端消息回执与项目或发起人不一致，请核对后重试。');
      }
      queryClient.setQueryData<components['schemas']['ProjectConversationMessage'][]>(
        ['project-conversation-messages', targetProjectID, targetConversationID], (previous) => previous?.some((item) => item.id === receipt!.id)
          ? previous : [...(previous ?? []), receipt!],
      );
      setProjectMessageReceipt({ projectID: targetProjectID, conversationID: targetConversationID });
      await outbox.remove(scope, id);
      void queryClient.invalidateQueries({ queryKey: ['project-conversation-messages', targetProjectID, targetConversationID] });
      void queryClient.invalidateQueries({ queryKey: ['project-task-candidates'] });
    } catch (error) {
      const definite = definiteProjectMessageAcceptanceFailure(error);
      const uploadWaiting = error instanceof ApiError && error.code === 'message_upload_unavailable';
      const details = error instanceof ApiError && error.status === 409
        ? '账号、服务或消息状态已变化，消息保留在本机，请核对后重试。' : errorDetails(error).message;
      await outbox.change(scope, id, (current) => ({ ...current, status: uploadWaiting ? 'pending' : definite ? 'failed' : 'unknown', error: details }))
        .catch(() => setNotice({ kind: 'error', message: '无法更新本地消息状态，消息将保留等待核对。' }));
    } finally {
      sendingProjectMessages.current.delete(id);
    }
  };
  const retryProjectProcessing = useMutation({
    mutationFn: async (target: { projectID: string; conversationID: string; messageID: string; confirmedWarning?: string }) => {
      if (projectRetryInFlight.current.has(target.messageID)) return null;
      const actorID = user?.id;
      const instanceID = projectTaskCapabilitiesQuery.data?.service_instance_id;
      const message = visibleProjectConversationMessages.find((item) => item.id === target.messageID && item.conversation_id === target.conversationID);
      if (!actorID || !instanceID || target.projectID !== projectID || !message || !isUnlinkedProjectRetryFailure(message)
        || message.actor_id !== actorID || !canOperateProjectConversation || projectTaskMock
        || !projectTaskCapabilitiesQuery.data?.supported_features.includes('conversation_auto_routing_v1')) {
        throw new Error('此消息、账号或服务状态尚未通过安全重试检查。');
      }
      projectRetryInFlight.current.add(target.messageID);
      try {
        const [current, eligibility] = await Promise.all([
          portalApi.capabilities(),
          projectApi.projectConversationMessageRetryEligibility(target.projectID, target.conversationID, target.messageID, instanceID, actorID),
        ]);
        if (current.service_instance_id !== instanceID || !current.supported_features.includes('conversation_auto_routing_v1')) {
          throw new Error('服务身份已变化或尚不支持消息处理，请核对后重试。');
        }
        if (currentProjectRetryIdentity.current.actorID !== actorID || currentProjectRetryIdentity.current.serviceInstanceID !== instanceID) {
          throw new Error('账号或服务身份已变化；未发送重试请求。');
        }
        if (!retryEligibilityAllowsDispatch(eligibility)) {
          const unknownWarning = eligibility.retry_eligible && eligibility.retry_reason === 'retry_available'
            && eligibility.retry_warning;
          if (unknownWarning) {
            throw new Error('服务端返回尚未支持的重试警告；为避免重复操作，暂不重试。');
          }
          throw new Error(retryEligibilityReasonText(eligibility.retry_reason));
        }
        if (eligibility.retry_warning && eligibility.retry_warning !== target.confirmedWarning) {
          setUnknownProjectRetryConfirmation({ messageID: target.messageID, warning: eligibility.retry_warning });
          return null;
        }
        const key = processingRetryKey(instanceID, actorID, target.projectID, target.conversationID, target.messageID);
        await projectApi.retryProjectConversationMessageProcessing(target.projectID, target.conversationID, target.messageID, key, instanceID, actorID);
        clearProcessingRetryKey(instanceID, actorID, target.projectID, target.conversationID, target.messageID);
        return { projectID: target.projectID, conversationID: target.conversationID, messageID: target.messageID };
      } finally {
        projectRetryInFlight.current.delete(target.messageID);
      }
    },
    onSuccess: async (result, target) => {
      if (!result) return;
      setRetryAcceptedMessageIDs((current) => new Set(current).add(target.messageID));
      window.setTimeout(() => setRetryAcceptedMessageIDs((current) => {
        if (!current.has(target.messageID)) return current;
        const next = new Set(current);
        next.delete(target.messageID);
        return next;
      }), 30_000);
      await queryClient.invalidateQueries({ queryKey: ['project-conversation-messages', result.projectID, result.conversationID] });
      await queryClient.invalidateQueries({ queryKey: ['project-conversation-message-retry-eligibility', result.projectID, result.conversationID, result.messageID] });
    },
    onError: (error, target) => {
      setRetryAcceptedMessageIDs((current) => {
        if (!current.has(target.messageID)) return current;
        const next = new Set(current);
        next.delete(target.messageID);
        return next;
      });
      void queryClient.invalidateQueries({ queryKey: ['project-conversation-message-retry-eligibility', target.projectID, target.conversationID, target.messageID] });
      setNotice({ kind: 'error', message: errorDetails(error).message });
    },
  });

  const sendProjectVariantOperation = async (entry: MessageVariantOutboxEntry): Promise<boolean> => {
    const key = entry.operation.input.idempotencyKey;
    if (projectRequiresPrivacyReset) {
      setNotice({ kind: 'error', message: '请新建空白会话并重新描述请求。' });
      return false;
    }
    if (sendingVariantOperationKeys.current.has(key)) return false;
    sendingVariantOperationKeys.current.add(key);
    try {
      if (entry.scope !== variantOutbox.currentScope || entry.operation.input.actorID !== user?.id ||
        entry.operation.input.serviceInstanceID !== projectTaskCapabilitiesQuery.data?.service_instance_id) {
        throw new Error('账号或服务身份已变化；此操作保留在本机，请核对后重新发起。');
      }
      await variantOutbox.change(entry.scope, key, (operation) => ({ ...operation, status: 'sending', error: undefined }));
      const currentCapabilities = await portalApi.capabilities();
      if (currentCapabilities.service_instance_id !== entry.operation.input.serviceInstanceID) {
        throw new Error('服务身份已变化；此操作未重放，请核对后重新发起。');
      }
      const result = await createMessageVariant(entry.operation.input);
      if (result.state === 'unknown') {
        await variantOutbox.change(entry.scope, key, (operation) => ({ ...operation, status: 'unknown', error: '服务端尚未确认操作结果；重试会复用原操作编号。' }));
        void queryClient.invalidateQueries({ queryKey: ['project-conversation-messages', entry.operation.input.projectID, entry.operation.input.conversationID] });
        setNotice({ kind: 'unknown', message: '操作结果待核对；可以使用同一请求编号安全重试。' });
        return false;
      }
      await variantOutbox.remove(entry.scope, key);
      if (result.state !== 'failed') {
        setSelectedMessageVariantVersions((current) => ({ ...current, [result.variant_group_id]: result.variant_version }));
        setEditingMessageVariant((current) => current?.groupID === result.variant_group_id ? null : current);
      }
      void queryClient.invalidateQueries({ queryKey: ['project-conversation-messages', entry.operation.input.projectID, entry.operation.input.conversationID] });
      void queryClient.invalidateQueries({ queryKey: ['project-task-candidates'] });
      if (result.state === 'failed') {
        setNotice({ kind: 'error', message: '服务端已确认项目消息版本操作失败；共享历史已刷新。' });
        return false;
      }
      setNotice({ kind: 'success', message: result.state === 'completed' ? '已创建新的项目消息版本。' : '项目消息版本操作已受理，正在更新共享历史。' });
      return true;
    } catch (error) {
      const staleVersion = error instanceof ApiError && error.status === 409;
      const uncertain = !(error instanceof ApiError) || error.status >= 500 || [408, 425, 429].includes(error.status);
      const details = errorDetails(error);
      await variantOutbox.change(entry.scope, key, (operation) => ({ ...operation,
        status: staleVersion ? 'failed' : uncertain ? 'unknown' : 'failed', error: staleVersion
          ? '版本已变化，已刷新共享历史；请选中最新版本后重新操作。' : details.message }));
      if (staleVersion) {
        await queryClient.invalidateQueries({ queryKey: ['project-conversation-messages', entry.operation.input.projectID, entry.operation.input.conversationID] });
        setNotice({ kind: 'error', message: '项目消息版本已变化，已刷新共享历史；请核对后再操作。' });
      } else setNotice({ kind: uncertain ? 'unknown' : 'error', message: uncertain
        ? '操作结果待核对；可以使用同一请求编号安全重试。' : details.message });
      return false;
    } finally {
      sendingVariantOperationKeys.current.delete(key);
    }
  };

  const startProjectVariantOperation = async (groupID: string, messageID: string, action: MessageVariantAction, contentValue?: string) => {
    const group = projectVariantTimeline.groups.get(groupID);
    const serviceInstanceID = projectTaskCapabilitiesQuery.data?.service_instance_id;
    if (projectRequiresPrivacyReset) {
      setNotice({ kind: 'error', message: '请新建空白会话并重新描述请求。' });
      return false;
    }
    if (!project || !selectedProjectConversation || !group || !user?.id || !serviceInstanceID || !currentMember || currentMember.role === 'viewer') {
      setNotice({ kind: 'error', message: '项目成员或服务身份尚未确认，无法执行此操作。' });
      return false;
    }
    try {
      const operation = await variantOutbox.enqueue({
        projectID: project.id, conversationID: selectedProjectConversation.id, messageID, action,
        expectedVersion: group.latestVersion, ...(contentValue !== undefined ? { content: contentValue } : {}),
        serviceInstanceID, actorID: user.id,
      });
      return sendProjectVariantOperation(operation);
    } catch (error) {
      setNotice({ kind: 'error', message: errorDetails(error).message });
      return false;
    }
  };

  const queueProjectMessage = () => {
    const content = projectPrompt;
    if (!project || !canOperateProjectConversation || !selectedProjectConversation || !content.trim()) return;
    followThreadEnd.current = true;
    // Freshness is evaluated when the user submits the form.
    const now = Date.now();
    if (modelConnectionsQuery.isSuccess && now - modelConnectionsQuery.dataUpdatedAt < 60_000
      && modelConnectionsQuery.data.configuration_status === 'not_configured') {
      setNotice({ kind: 'error', message: '请先配置云端模型，输入内容已保留。' });
      return;
    }
    const id = newIdempotencyKey();
    const targetProjectID = project.id;
    const targetConversation = selectedProjectConversation;
    const serverPredecessor = [...projectConversationMessages].reverse()
      .find((item) => item.role === 'user' && item.actor_id === user?.id && item.client_message_id)?.client_message_id;
    const previous = pendingProjectSave.current.then(async () => {
      const message: PendingConversationMessage = {
        actorID: user?.id ?? '',
        request: {
          client_message_id: id, content,
          time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone,
          ...(effectiveProjectModelID ? { model_id: effectiveProjectModelID } : {}),
          ...(projectHostID ? { host_id: projectHostID } : {}),
          ...(projectWorkspaceID ? { workspace_id: projectWorkspaceID } : {}),
        },
        projectID: targetProjectID, conversationID: targetConversation.id, conversationOwnerID: targetConversation.owner_id,
        ...(projectTaskCapabilitiesQuery.data?.service_instance_id ? { serviceInstanceID: projectTaskCapabilitiesQuery.data.service_instance_id } : {}),
        attachments: [], status: 'pending', createdAt: Date.now(),
      };
      const entry = await outbox.enqueue(message, serverPredecessor);
      if (activeOutboxScope.current === entry.scope) updateProjectDraft((draft) => draft.content === content ? { content: '' } : {});
      void sendProjectMessage(entry, false);
    });
    pendingProjectSave.current = previous.catch((error) => setNotice({ kind: 'error', message: `${errorDetails(error).message} 输入已保留。` }));
  };

  const createProject = () => {
    const body = { name: projectName.trim(), ...(projectDescription.trim() ? { description: projectDescription.trim() } : {}) };
    if (!body.name) return;
    const scope = 'create-project';
    const key = requestKeyFor(scope, body);
    void runAction({
      action: 'create-project', run: () => projectApi.createProject(body, key), requestKey: { scope, key },
      onSuccess: (created) => {
        queryClient.setQueryData<Project>(['project', created.id], created);
        setProjectName('');
        setProjectDescription('');
        setDialog(null);
        openProject(created.id);
      },
      successMessage: '项目已创建。',
    });
  };

  const inviteMember = () => {
    if (!project || !inviteUserID.trim()) return;
    const body = { user_id: inviteUserID.trim(), role: inviteRole, expected_version: project.version };
    const scope = `invite:${project.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.inviteMember(project.id, body, key), requestKey: { scope, key },
      onSuccess: (invitation) => {
        setLocalOutgoingInvitations((current) => ({ ...current, [project.id]: [...(current[project.id] ?? []).filter((item) => item.id !== invitation.id), invitation] }));
        setInviteUserID('');
        setDialog(null);
      },
      successMessage: '服务端已创建待接受邀请；这不会发送邮件。',
    });
  };

  const acceptInvitation = (invitation: ProjectInvitation) => {
    const scope = `accept-invitation:${invitation.id}`;
    const key = requestKeyFor(scope, { invitation_id: invitation.id });
    void runAction({
      action: scope, run: () => projectApi.acceptInvitation(invitation.id, key), requestKey: { scope, key },
      onSuccess: (member) => { setDialog(null); openProject(member.project_id); },
      successMessage: '服务端已确认接受邀请并建立成员关系。',
    });
  };

  const revokeOutgoingInvitation = (invitation: ProjectInvitation) => {
    if (!project) return;
    const body = { expected_version: invitation.version };
    const scope = `revoke-invitation:${invitation.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.revokeInvitation(project.id, invitation.id, body, key), requestKey: { scope, key },
      onSuccess: () => setLocalOutgoingInvitations((current) => ({
        ...current, [project.id]: (current[project.id] ?? []).filter((item) => item.id !== invitation.id),
      })),
      successMessage: '服务端已确认撤回邀请。',
    });
  };

  const transferOwner = () => {
    if (!project || !ownerTargetID) return;
    const body = { user_id: ownerTargetID, expected_version: project.version };
    const scope = `transfer-owner:${project.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.transferOwner(project.id, body, key), requestKey: { scope, key },
      onSuccess: () => { setOwnerTargetID(''); setDialog(null); },
      successMessage: '服务端已确认负责人移交。',
    });
  };

  const updateMemberRole = (member: ProjectMember, role: Exclude<ProjectRole, 'owner'>) => {
    if (!project) return;
    const body = { role, expected_version: member.version };
    const scope = `update-member:${project.id}:${member.user_id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.updateMemberRole(project.id, member.user_id, body, key), requestKey: { scope, key },
      successMessage: `服务端已更新成员 ${member.user_id} 的角色。`,
    });
  };

  const removeMember = (member: ProjectMember) => {
    if (!project) return;
    const body = { expected_version: member.version };
    const scope = `remove-member:${project.id}:${member.user_id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.removeMember(project.id, member.user_id, body, key), requestKey: { scope, key },
      successMessage: `服务端已撤销成员 ${member.user_id} 的项目访问。`,
    });
  };

  const addResource = () => {
    if (!project || !resourceID.trim()) return;
    const body = { kind: resourceKind, resource_id: resourceID.trim(), expected_version: project.version };
    const scope = `add-resource:${project.id}:${resourceKind}:${resourceID.trim()}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.addResource(project.id, body, key), requestKey: { scope, key },
      onSuccess: () => { setResourceID(''); setDialog(null); },
      successMessage: '服务端已关联资源。关联不会增加资源的访问权限。',
    });
  };

  const removeResource = (resource: ProjectResource) => {
    if (!project) return;
    const body = { kind: resource.kind, resource_id: resource.resource_id, expected_version: project.version };
    const scope = `remove-resource:${project.id}:${resource.kind}:${resource.resource_id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.removeResource(project.id, body, key), requestKey: { scope, key },
      successMessage: '服务端已移除项目资源关联。资源本身和它的权限未改变。',
    });
  };

  const setProjectBudget = () => {
    if (!project || !budget) return;
    const micros = parseMicros(budgetLimit);
    const currency = budgetCurrency.trim().toUpperCase();
    if (micros === null || !/^[A-Z]{3}$/.test(currency)) return;
    const body = { currency, limit_micros: micros, expected_version: budget.version };
    const scope = `set-budget:${project.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.setBudget(project.id, body, key), requestKey: { scope, key },
      onSuccess: () => setDialog(null),
      successMessage: '服务端已确认预算更新。',
    });
  };

  const createWorkItem = () => {
    if (!project || !workTitle.trim()) return;
    const body: CreateProjectWorkItemRequest = {
      title: workTitle.trim(),
      ...(workDescription.trim() ? { description: workDescription.trim() } : {}),
      ...(acceptanceCriteria.trim() ? { acceptance_criteria: acceptanceCriteria.split('\n').map((line) => line.trim()).filter(Boolean) } : {}),
      ...(projectWorkItemsV2 ? { category: workCategory, unassigned: true } : {}),
    };
    const scope = `create-work-item:${project.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.createWorkItem(project.id, body, key), requestKey: { scope, key },
      onSuccess: () => { setWorkTitle(''); setWorkDescription(''); setAcceptanceCriteria(''); setWorkCategory('bug'); setDialog(null); },
      successMessage: '工作项已创建。',
    });
  };

  const claimWorkItem = (item: ProjectWorkItem) => {
    if (!project || !projectWorkItemsV2 || !canEditWork || item.assignee_id !== null) return;
    const body = { expected_version: item.version };
    const scope = `claim-work-item:${project.id}:${item.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.claimWorkItem(project.id, item.id, body, key), requestKey: { scope, key },
      successMessage: '服务端已确认认领工作项。',
    });
  };

  const assignWorkItem = (item: ProjectWorkItem, assigneeID: string) => {
    if (!project || !assigneeID || assigneeID === item.assignee_id) return;
    const body = { assignee_id: assigneeID, expected_version: item.version };
    const scope = `assign-work-item:${project.id}:${item.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.assignWorkItem(project.id, item.id, body, key), requestKey: { scope, key },
      successMessage: '服务端已更新工作项负责人。',
    });
  };

  const blockWorkItem = (item: ProjectWorkItem) => {
    if (!project) return;
    const blockedReason = (blockReasons[item.id] ?? '').trim();
    if (!blockedReason) return;
    const body = { blocked_reason: blockedReason, expected_version: item.version };
    const scope = `block-work-item:${project.id}:${item.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.blockWorkItem(project.id, item.id, body, key), requestKey: { scope, key },
      successMessage: '服务端已确认工作项进入阻塞状态。',
    });
  };

  const resumeWorkItem = (item: ProjectWorkItem) => {
    if (!project) return;
    const body = { expected_version: item.version };
    const scope = `resume-work-item:${project.id}:${item.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.resumeWorkItem(project.id, item.id, body, key), requestKey: { scope, key },
      successMessage: '服务端已确认恢复工作项。',
    });
  };

  const linkTask = (item: ProjectWorkItem) => {
    if (!project) return;
    const taskID = taskChoices[item.id];
    if (!taskID) return;
    const body = { task_id: taskID, expected_version: item.version };
    const scope = `link-task:${project.id}:${item.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.linkWorkItemTask(project.id, item.id, body, key), requestKey: { scope, key },
      successMessage: '服务端已确认 Task 关联。',
    });
  };

  const deliverWorkItem = (item: ProjectWorkItem) => {
    if (!project) return;
    const selected = deliveryChoices[item.id];
    const revision = Number(selected?.revision);
    if (!selected?.taskID || !selected.workspaceID.trim() || !Number.isSafeInteger(revision) || revision < 1) return;
    const body = { task_id: selected.taskID, workspace_id: selected.workspaceID.trim(), revision, expected_version: item.version };
    const scope = `deliver-work-item:${project.id}:${item.id}`;
    const key = requestKeyFor(scope, body);
    void runAction({
      action: scope, run: () => projectApi.deliverWorkItem(project.id, item.id, body, key), requestKey: { scope, key },
      successMessage: '服务端已确认交付证据并返回工作项。',
    });
  };

  const canSubmitBudget = budget !== undefined && parseMicros(budgetLimit) !== null && /^[A-Za-z]{3}$/.test(budgetCurrency.trim());
  const canManageWork = Boolean(project && canEditWork);

  const feedback = notice && <div className={`project-feedback project-feedback-${notice.kind}`} role={notice.kind === 'error' ? 'alert' : 'status'}>
    <p>{notice.message}</p><button type="button" className="icon-button" aria-label="关闭操作提示" onClick={() => setNotice(null)}>×</button>
  </div>;
  const projectForkDialogScope = projectConversationForkConfirmation
    ? projectConversationForkActionScope(projectConversationForkConfirmation) : null;
  const projectForkDialogIsRetry = Boolean(projectForkDialogScope && projectConversationForkRetryScope === projectForkDialogScope);

  return <section className="projects-page">
    {!projectID ? <section className="project-index" aria-labelledby="project-select-title">
      <header className="project-page-heading">
        <div><h1 id="project-select-title" ref={headingRef} tabIndex={-1}>我的项目</h1><p>在项目里与成员共享对话、跟进工作和交付。</p></div>
        <div className="project-actions">
          <button type="button" className="button button-secondary" aria-haspopup="dialog" disabled={Boolean(pendingAction)} onClick={() => showDialog('invitations')}>
            <MordeIcon name="bell" />项目邀请{pendingInvitations > 0 && <span className="project-invitation-count" aria-label={`${pendingInvitations} 条待接受邀请`}>{pendingInvitations}</span>}
          </button>
          <button type="button" className="button button-primary" aria-haspopup="dialog" disabled={Boolean(pendingAction)} onClick={() => {
            setProjectName(''); setProjectDescription(''); showDialog('project');
          }}><MordeIcon name="plus" />新建项目</button>
        </div>
      </header>
      {!dialog && feedback}
      {showReadLoading(projectsQuery) ? <p className="project-empty" role="status">正在读取项目…</p>
        : showReadError(projectsQuery) ? <FloatingError inline className="error-card">读取项目失败：{errorDetails(projectsQuery.error).message}<button type="button" className="button button-secondary" onClick={() => void projectsQuery.refetch()}>重试</button></FloatingError>
          : !projects.length ? <div className="project-empty"><span className="project-folder-mark"><MordeIcon name="folder" /></span><h2>还没有项目</h2><p>新建一个项目，或接受成员发给你的邀请。</p></div> : <>
            <div className="project-list-tools">
              <span className="project-list-count" aria-live="polite">{searchText ? `${visibleProjects.length} / ${projects.length} 个项目` : `${projects.length} 个项目`}</span>
              <label className="project-search"><MordeIcon name="search" /><span className="sr-only">搜索项目</span><input ref={searchInputRef} type="search" value={projectSearch}
                onChange={(event) => searchProjects(event.target.value)} placeholder="搜索项目名称或说明" /></label>
            </div>
            {visibleProjects.length ? <ProjectEntries label="项目列表" items={visibleProjects} pageSize={9} getKey={(item) => item.id} grid pageState={{ page: projectListPage, setPage: setProjectListPage }}
              renderItem={(item) => <button type="button" className="project-card" aria-label={`查看项目 ${item.name}`} disabled={Boolean(pendingAction)} onClick={() => openProject(item.id)}>
                <span className="project-card-top"><span className="project-folder-mark"><MordeIcon name="folder" /></span><span className="project-card-arrow"><MordeIcon name="forward" /></span></span>
                <span className="project-card-name">{item.name}</span>
                {item.description && <span className="project-card-description">{item.description}</span>}
              </button>} /> : <div className="project-empty"><h2>没有匹配的项目</h2><button type="button" className="button button-secondary" onClick={() => { searchProjects(''); searchInputRef.current?.focus(); }}>清空搜索</button></div>}
          </>}
      {dialog === 'project' && <ProjectForm title="新建项目" submitLabel="创建项目" busyLabel="正在创建…" busy={Boolean(pendingAction)} disabled={!projectName.trim()}
        onClose={closeDialog} onSubmit={createProject} feedback={feedback}>
        <label htmlFor="new-project-name">项目名称</label>
        <input id="new-project-name" value={projectName} maxLength={120} onChange={(event) => setProjectName(event.target.value)} placeholder="例如：客户交付" required />
        <label htmlFor="new-project-description">项目说明（可选）</label>
        <textarea id="new-project-description" value={projectDescription} maxLength={2000} onChange={(event) => setProjectDescription(event.target.value)} rows={3} />
      </ProjectForm>}
      {dialog === 'invitations' && <Modal title="项目邀请" onClose={closeDialog} closeDisabled={Boolean(pendingAction)}>
        <div className="modal-body">
          {feedback}
          {showReadLoading(invitationsQuery) ? <p role="status">正在读取邀请…</p>
            : showReadError(invitationsQuery) ? <FloatingError inline className="error-inline">读取邀请失败：{errorDetails(invitationsQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void invitationsQuery.refetch()}>重试</button></FloatingError>
              : !invitations.length ? <p className="project-empty-inline">暂时没有收到项目邀请。</p> : <ProjectEntries
                label="收到的项目邀请" items={invitations} getKey={(invitation) => invitation.id} pageSize={6}
                renderItem={(invitation) => <article className="project-row">
                  <div><h3>{projects.find(({ id }) => id === invitation.project_id)?.name ?? `项目 ${invitation.project_id}`}</h3><p>邀请人 {invitation.inviter_id} · {roleLabel(invitation.role)}</p></div>
                  {invitation.state === 'pending' ? <button type="button" className="button button-primary button-small" disabled={Boolean(pendingAction)} onClick={() => acceptInvitation(invitation)}>{pendingAction === `accept-invitation:${invitation.id}` ? '正在接受…' : '接受邀请'}</button>
                    : <span className="status">{invitationStateLabel(invitation)}</span>}
                </article>} />}
        </div>
      </Modal>}
    </section> : <>
      <section className="project-detail-heading" aria-label="项目详情">
        <button type="button" className="button button-quiet project-back" onClick={() => setSearchParams({})}><MordeIcon name="back" />返回项目列表</button>
        <header className="project-page-heading">
          <span className="project-folder-mark project-detail-mark"><MordeIcon name="folder" /></span>
          <div className="project-detail-title"><h1 ref={headingRef} tabIndex={-1}>{project?.name || '项目详情'}</h1>{project?.description && <p>{project.description}</p>}</div>
          {currentMember && <span className="project-role">{roleLabel(currentMember.role)}</span>}
        </header>
        {showReadLoading(projectQuery) && <p className="project-empty" role="status">正在读取项目详情…</p>}
        {showReadError(projectQuery) && <FloatingError inline className="error-inline">读取项目详情失败：{errorDetails(projectQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void projectQuery.refetch()}>重试</button></FloatingError>}
      </section>
      {project && <nav className="project-tabs" role="tablist" aria-label="项目分区">
        {projectSections.map(({ id, title, icon }) => <button type="button" role="tab" id={`project-tab-${id}`} aria-controls={`project-panel-${id}`} aria-selected={activeSection === id}
          tabIndex={activeSection === id ? 0 : -1} key={id} onClick={() => selectSection(id)} onKeyDown={(event) => onSectionKeyDown(event, id)}><MordeIcon name={icon} />{title}</button>)}
      </nav>}
      {!dialog && feedback}
    </>}

    {projectID && project && <>
      <section className="project-panel" role="tabpanel" id="project-panel-members" aria-labelledby="project-tab-members" hidden={activeSection !== 'members'}>
        {activeSection === 'members' && <>
          <header className="project-panel-heading">
            <div><h2>项目成员</h2><p>成员可以查看本项目的共享对话和工作项。</p></div>
            {isOwner && <div className="project-actions">
              {members.some((member) => member.role !== 'owner') && <button type="button" className="button button-secondary" aria-haspopup="dialog" disabled={Boolean(pendingAction)} onClick={() => { setOwnerTargetID(''); showDialog('transfer'); }}>移交负责人</button>}
              <button type="button" className="button button-primary" aria-haspopup="dialog" disabled={Boolean(pendingAction)} onClick={() => { setInviteUserID(''); setInviteRole('member'); showDialog('invite'); }}><MordeIcon name="plus" />邀请成员</button>
            </div>}
          </header>
          {showReadLoading(membersQuery) ? <p role="status">正在读取成员…</p> : showReadError(membersQuery) ? <FloatingError inline className="error-inline">读取成员失败：{errorDetails(membersQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void membersQuery.refetch()}>重试</button></FloatingError>
            : members.length ? <ProjectEntries label="项目成员" items={members} getKey={(member) => member.user_id} pageSize={8}
              renderItem={(member) => <article className="project-row">
                <div className="project-row-main"><span className="project-row-icon"><MordeIcon name="user" /></span><div><h3>{memberName(member.user_id)}</h3><p>{roleLabel(member.role)}</p></div></div>
                {isOwner && member.role !== 'owner' && <div className="project-actions">
                  <select aria-label={`${memberName(member.user_id)} 的角色`} value={member.role} disabled={Boolean(pendingAction)} onChange={(event) => updateMemberRole(member, event.target.value as Exclude<ProjectRole, 'owner'>)}><option value="member">成员</option><option value="viewer">只读成员</option></select>
                  <button type="button" className="button button-danger-quiet" disabled={Boolean(pendingAction)} onClick={() => removeMember(member)}>移除成员</button>
                </div>}
              </article>} /> : <p className="project-empty-inline">暂时没有可查看的成员。</p>}
          {sessionInvitations.length > 0 && <div className="project-subsection">
            <h3>最近发出的邀请</h3><p>显示本次打开项目页面后发出的邀请。</p>
            <ProjectEntries label="本次发出的项目邀请" items={sessionInvitations} getKey={(invitation) => invitation.id} pageSize={6}
              renderItem={(invitation) => <article className="project-row">
                <div><h4>{invitation.invitee_id}</h4><p>{roleLabel(invitation.role)} · {invitationStateLabel(invitation)}</p></div>
                {invitation.state === 'pending' && <button type="button" className="button button-danger-quiet" disabled={!isOwner || Boolean(pendingAction)} onClick={() => revokeOutgoingInvitation(invitation)}>撤回邀请</button>}
              </article>} />
          </div>}
          {dialog === 'invite' && <ProjectForm title="邀请成员" submitLabel="创建邀请" busyLabel="正在邀请…" busy={Boolean(pendingAction)} disabled={!isOwner || !/^u[a-z0-9]{7}$/.test(inviteUserID.trim())}
            onClose={closeDialog} onSubmit={inviteMember} feedback={feedback}>
            <label htmlFor="invite-user-id">被邀请账号 ID</label><input id="invite-user-id" value={inviteUserID} onChange={(event) => setInviteUserID(event.target.value)} placeholder="例如：u123abcd" pattern="u[a-z0-9]{7}" maxLength={8} required />
            <label htmlFor="invite-role">项目角色</label><select id="invite-role" value={inviteRole} onChange={(event) => setInviteRole(event.target.value as Exclude<ProjectRole, 'owner'>)}><option value="member">成员</option><option value="viewer">只读成员</option></select>
          </ProjectForm>}
          {dialog === 'transfer' && <ProjectForm title="移交负责人" submitLabel="确认移交" busyLabel="正在移交…" busy={Boolean(pendingAction)} disabled={!isOwner || !ownerTargetID}
            onClose={closeDialog} onSubmit={transferOwner} feedback={feedback}>
            <label htmlFor="owner-transfer-target">新的负责人</label><select id="owner-transfer-target" value={ownerTargetID} onChange={(event) => setOwnerTargetID(event.target.value)} required>
              <option value="">选择成员</option>{members.filter((member) => member.role !== 'owner').map((member) => <option key={member.user_id} value={member.user_id}>{memberName(member.user_id)}（{roleLabel(member.role)}）</option>)}
            </select>
          </ProjectForm>}
        </>}
      </section>

      <section className="project-panel" role="tabpanel" id="project-panel-resources" aria-labelledby="project-tab-resources" hidden={activeSection !== 'resources'}>
        {activeSection === 'resources' && <>
          <header className="project-panel-heading">
            <div><h2>关联资源</h2><p>把现有工作区或云端电脑关联到项目，使用时仍需拥有资源访问权限。</p></div>
            {isOwner && <button type="button" className="button button-primary" aria-haspopup="dialog" disabled={Boolean(pendingAction)} onClick={() => {
              setResourceKind('workspace'); setResourceID(''); setManualResource(false); showDialog('resource');
            }}><MordeIcon name="plus" />关联资源</button>}
          </header>
          {showReadLoading(resourcesQuery) ? <p role="status">正在读取资源…</p> : showReadError(resourcesQuery) ? <FloatingError inline className="error-inline">读取资源失败：{errorDetails(resourcesQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void resourcesQuery.refetch()}>重试</button></FloatingError>
            : resources.length ? <ProjectEntries label="项目资源" items={resources} getKey={(resource) => `${resource.kind}:${resource.resource_id}`} pageSize={8}
              renderItem={(resource) => <article className="project-row">
                <div className="project-row-main"><span className="project-row-icon"><MordeIcon name={resource.kind === 'workspace' ? 'folder' : 'monitor'} /></span><div><h3>{resourceName(resource.kind, resource.resource_id)}</h3><p>{resource.kind === 'workspace' ? '工作区' : '云端电脑'}</p></div></div>
                <div className="project-actions">
                  {resource.kind === 'workspace' && <button type="button" className="button button-secondary" aria-expanded={visibleWorkspaceFileView?.workspaceID === resource.resource_id} aria-controls="project-workspace-files" onClick={() => setWorkspaceFileView(
                    visibleWorkspaceFileView?.workspaceID === resource.resource_id ? null : { projectID, workspaceID: resource.resource_id, previousCursors: [] },
                  )}>查看文件目录</button>}
                  {isOwner && <button type="button" className="button button-danger-quiet" disabled={Boolean(pendingAction)} onClick={() => removeResource(resource)}>移除关联</button>}
                </div>
              </article>} /> : <p className="project-empty-inline">当前没有已关联且你可以访问的资源。</p>}
          <section id="project-workspace-files" className="project-file-browser" hidden={!visibleWorkspaceFileView} aria-labelledby="project-file-browser-title">
            {visibleWorkspaceFileView && <>
              <header className="project-panel-heading">
                <div><h3 id="project-file-browser-title">{resourceName('workspace', visibleWorkspaceFileView.workspaceID)} · 文件目录</h3>
                  {workspaceManifestQuery.data && <p>已确认版本 v{workspaceManifestQuery.data.revision}</p>}</div>
                <button type="button" className="button button-secondary" onClick={() => setWorkspaceFileView(null)}>关闭目录</button>
              </header>
              {showReadLoading(workspaceManifestQuery) ? <p role="status">正在读取工作区文件目录…</p>
                : showReadError(workspaceManifestQuery) ? <FloatingError inline className="error-inline">读取文件目录失败：{errorDetails(workspaceManifestQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void workspaceManifestQuery.refetch()}>重试</button></FloatingError>
                  : workspaceManifestQuery.data && <>
                    <ul className="project-file-list" aria-label="文件与空目录">
                      {workspaceManifestQuery.data.files.map((file) => <li key={`file:${file.path}`}><code>{file.path}</code><span>{file.kind === 'symlink' ? '符号链接' : '文件'} · {file.size_bytes.toLocaleString('zh-CN')} B · {file.mode.toString(8)}</span></li>)}
                      {workspaceManifestQuery.data.empty_directories.map((path) => <li key={`dir:${path}`}><code>{path}/</code><span>空目录</span></li>)}
                    </ul>
                    {!workspaceManifestQuery.data.files.length && !workspaceManifestQuery.data.empty_directories.length && <p className="project-empty-inline">此版本没有可显示的文件。</p>}
                    {(visibleWorkspaceFileView.previousCursors.length > 0 || workspaceManifestQuery.data.next_cursor) && <nav className="project-pagination" aria-label="文件目录分页">
                      <button type="button" className="button button-secondary button-small" disabled={!visibleWorkspaceFileView.previousCursors.length} onClick={() => setWorkspaceFileView({
                        ...visibleWorkspaceFileView, cursor: visibleWorkspaceFileView.previousCursors.at(-1), previousCursors: visibleWorkspaceFileView.previousCursors.slice(0, -1),
                      })}>上一页</button>
                      <span aria-live="polite">第 {visibleWorkspaceFileView.previousCursors.length + 1} 页</span>
                      <button type="button" className="button button-secondary button-small" disabled={!workspaceManifestQuery.data.next_cursor} onClick={() => setWorkspaceFileView({
                        ...visibleWorkspaceFileView, revision: workspaceManifestQuery.data!.revision, cursor: workspaceManifestQuery.data!.next_cursor!,
                        previousCursors: [...visibleWorkspaceFileView.previousCursors, visibleWorkspaceFileView.cursor],
                      })}>下一页</button>
                    </nav>}
                  </>}
            </>}
          </section>
          {dialog === 'resource' && <ProjectForm title="关联资源" submitLabel="确认关联" busyLabel="正在关联…" busy={Boolean(pendingAction)} disabled={!isOwner || !resourceID.trim()}
            onClose={closeDialog} onSubmit={addResource} feedback={feedback}>
            <label htmlFor="resource-kind">资源类型</label><select id="resource-kind" value={resourceKind} onChange={(event) => {
              setResourceKind(event.target.value as ResourceKind); setResourceID(''); setManualResource(false);
            }}><option value="workspace">工作区</option><option value="host">云端电脑</option></select>
            <label htmlFor="project-resource-choice">选择资源</label><select id="project-resource-choice" value={manualResource ? 'manual' : resourceID} onChange={(event) => {
              setManualResource(event.target.value === 'manual'); setResourceID(event.target.value === 'manual' ? '' : event.target.value);
            }}><option value="">{linkableResources.length ? '选择要关联的资源' : '暂无可选资源'}</option>
              {linkableResources.map(({ id, name }) => <option key={id} value={id}>{name || id}</option>)}<option value="manual">手动输入资源 ID</option>
            </select>
            {manualResource && <><label htmlFor="resource-id">资源 ID</label><input id="resource-id" value={resourceID} onChange={(event) => setResourceID(event.target.value)} required /></>}
          </ProjectForm>}
        </>}
      </section>

      <section className="project-panel project-conversation-panel" role="tabpanel" id="project-panel-conversation" aria-labelledby="project-tab-conversation" hidden={activeSection !== 'conversation'}>
        {activeSection === 'conversation' && <>
        <header className="project-panel-heading project-conversation-heading">
          <div className="project-conversation-heading-copy">
            {selectedProjectConversation ? <>
              <label className="sr-only" htmlFor="project-conversation-select">选择共享对话</label>
              <select id="project-conversation-select" value={selectedProjectConversation.id} disabled={Boolean(pendingAction)} onChange={(event) => selectProjectConversation(event.target.value)}>
                {projectConversations.map((conversation) => <option key={conversation.id} value={conversation.id}>{conversation.title}</option>)}
              </select>
            </> : <h2>项目共享对话</h2>}
            <p>项目成员可以查看这里的消息。</p>
          </div>
          {canOperateProjectConversation && <button type="button" className={`button ${selectedProjectConversation ? 'button-secondary' : 'button-primary'}`} aria-haspopup="dialog" disabled={Boolean(pendingAction)} onClick={() => {
            setProjectConversationTitle(''); showDialog('conversation');
          }}><MordeIcon name="plus" />新建对话</button>}
        </header>
        {projectTaskMock && <FloatingNotice className="notice-warning" data-notice-label="演示模式">本机 MSW 只模拟消息接收；不会预留预算、调用模型或读取、写入文件。</FloatingNotice>}
        {!projectTaskMock && (showReadLoading(projectTaskCapabilitiesQuery) ? <p role="status">正在确认项目模型执行能力…</p>
            : showReadError(projectTaskCapabilitiesQuery) ? <FloatingError inline className="error-inline">无法确认项目模型执行能力，消息仍可先保存在本机。<button type="button" className="button button-small button-secondary" onClick={() => void projectTaskCapabilitiesQuery.refetch()}>重试</button></FloatingError>
              : !projectTaskExecutionReady && <FloatingNotice className="notice-warning">服务端尚未声明项目模型执行能力；消息仍可先发送或保存在本机。</FloatingNotice>)}
        {!projectTaskMock && projectTaskCapabilitiesQuery.data &&
          !projectTaskCapabilitiesQuery.data.supported_features.includes('conversation_auto_routing_v1') &&
          <FloatingNotice className="notice-warning">服务端尚未确认支持对话自动处理；仍会尝试发送，无法受理的消息会保留在本机。</FloatingNotice>}
        {dialog === 'conversation' && <ProjectForm title="新建共享对话" submitLabel="创建共享对话" busyLabel="正在创建…" busy={Boolean(pendingAction)} disabled={!canOperateProjectConversation}
          onClose={closeDialog} onSubmit={createProjectConversation} feedback={feedback}>
          <label htmlFor="project-conversation-title-input">对话标题（可选）</label><input id="project-conversation-title-input" value={projectConversationTitle} maxLength={120} onChange={(event) => setProjectConversationTitle(event.target.value)} />
        </ProjectForm>}
        {currentMember?.role === 'viewer' && <p className="project-empty-inline">你是只读成员，可以查看共享对话。</p>}
        {showReadLoading(projectConversationsQuery) ? <p role="status">正在读取共享对话…</p>
          : showReadError(projectConversationsQuery) ? <FloatingError inline className="error-inline">读取项目共享对话失败：{errorDetails(projectConversationsQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void projectConversationsQuery.refetch()}>重试</button></FloatingError>
            : projectConversations.length === 0 ? <div className="project-empty"><span className="project-folder-mark"><MordeIcon name="chat" /></span><h3>还没有共享对话</h3>{canOperateProjectConversation && <p>新建对话后，可以和项目成员一起查看消息和 Morde 的回复。</p>}</div> : <>
              <div ref={threadRef} className="project-thread" role="region" aria-label="项目共享对话历史" tabIndex={0} onScroll={(event) => {
                const thread = event.currentTarget;
                followThreadEnd.current = thread.scrollHeight - thread.scrollTop - thread.clientHeight < 24;
              }}>
                {showReadLoading(projectConversationMessagesQuery) ? <p role="status">正在读取共享历史…</p>
                  : showReadError(projectConversationMessagesQuery) ? <FloatingError inline className="error-inline">读取共享历史失败：{errorDetails(projectConversationMessagesQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void projectConversationMessagesQuery.refetch()}>重试</button></FloatingError>
                    : !projectConversationMessages.length ? <p className="project-empty-inline">该共享对话暂无消息。</p>
                      : <ProjectEntries
                        key={draftKey} label="项目共享对话消息" items={visibleProjectConversationMessages} getKey={(message) => message.id}
                        pageSize={24} latest
                        renderItem={(message, showMessage) => {
                        const variantGroupID = projectVariantTimeline.groupByMessageID.get(message.id);
                        const variantGroup = variantGroupID ? projectVariantTimeline.groups.get(variantGroupID) : undefined;
                        const selectedVariantVersion = variantGroup ? selectedMessageVariantVersions[variantGroup.id] ?? variantGroup.latestVersion : 1;
                        const selectedVariant = variantGroup?.versions.get(selectedVariantVersion);
                        const projectForkTarget = !projectRequiresPrivacyReset && project && selectedProjectConversation && user?.id && projectTaskCapabilitiesQuery.data?.service_instance_id &&
                          canOperateProjectConversation && message.conversation_id === selectedProjectConversation.id &&
                          message.delivery_status === 'applied' && message.message_kind !== 'task_progress' && message.message_kind !== 'task_start_plan' &&
                          message.output_status !== 'streaming' && message.output_status !== 'interrupted' && variantGroupID &&
                          /^m[a-z0-9]{7}$/u.test(variantGroupID) && Number.isSafeInteger(selectedVariantVersion) && selectedVariantVersion > 0 &&
                          selectedVariant?.messages.some((candidate) => candidate.id === message.id)
                          ? {
                            projectID: project.id,
                            conversationID: selectedProjectConversation.id,
                            messageID: message.id,
                            variantGroupID,
                            variantVersion: selectedVariantVersion,
                            actorID: user.id,
                            serviceInstanceID: projectTaskCapabilitiesQuery.data.service_instance_id,
                          } satisfies ProjectConversationForkTarget : null;
                        const selectedVariantUser = variantGroup?.versions.get(selectedVariantVersion)?.messages.find((candidate) => candidate.role === 'user') as ProjectVersionableMessage | undefined;
                        const canOperateVariant = !projectRequiresPrivacyReset && currentMember?.role !== 'viewer' && selectedVariantUser?.actor_id === user?.id;
                        const groupOperations = variantGroup && !projectRequiresPrivacyReset ? variantOutbox.entries.filter((entry) => entry.operation.input.projectID === project.id &&
                          entry.operation.input.conversationID === message.conversation_id &&
                          (entry.operation.input.messageID === variantGroup.id || variantGroup.messageIDs.has(entry.operation.input.messageID))) : [];
                        const editingThisMessage = editingMessageVariant?.messageID === message.id;
                        const taskID = message.task_id ?? message.related_task_id;
                        const task = taskID ? taskByID.get(taskID) : undefined;
                        const taskDetailQuery = taskID ? projectConversationTaskQueriesByID.get(taskID) : undefined;
                        const taskDetail = taskDetailQuery?.isSuccess ? taskDetailQuery.data : undefined;
                        const repeatPause = taskID && latestProjectMessageByTaskID.get(taskID) === message.id &&
                          taskDetail?.id === taskID && taskDetail.conversation_id === message.conversation_id &&
                          taskDetail.status === 'waiting_user' && taskDetail.waiting_reason === 'workspace_range_repeat'
                          ? taskDetail.steps.find((step) => step.id === taskDetail.current_step &&
                            step.kind === 'verification' && step.status === 'waiting_user') : undefined;
                        const retryAccepted = retryAcceptedMessageIDs.has(message.id);
                        const retryAcceptedStatus = retryAccepted && ['failed', 'pending', 'processing'].includes(message.routing_status ?? '')
                          ? '正在重新处理消息' : null;
                        const retryCandidate = isUnlinkedProjectRetryFailure(message) && canOperateProjectConversation
                          && message.actor_id === user?.id;
                        const retryEligibilityQuery = projectRetryEligibilityByMessageID.get(message.id);
                        const projectRetryCapabilityReady = !projectTaskMock && Boolean(projectTaskCapabilitiesQuery.data?.service_instance_id
                          && projectTaskCapabilitiesQuery.data.supported_features.includes('conversation_auto_routing_v1'));
                        const retryEligibilityStatus = !retryCandidate ? null
                          : !projectRetryCapabilityReady ? '当前服务尚未确认安全重试能力；原消息已保留。'
                            : !retryEligibilityQuery || retryEligibilityQuery.isPending || retryEligibilityQuery.isFetching ? '正在核对服务端重试条件；核对完成前不会发送重试。'
                              : retryEligibilityQuery.isError || !retryEligibilityQuery.data ? '暂时无法确认重试资格；原消息已保留，请稍后重新核对。'
                                : !retryEligibilityQuery.data.retry_eligible ? retryEligibilityReasonText(retryEligibilityQuery.data.retry_reason)
                                  : retryEligibilityQuery.data.retry_warning === 'previous_personal_model_call_outcome_unknown'
                                    ? '上一次个人模型调用结果仍未知；新的尝试可能产生重复调用，确认后才会继续。'
                                    : retryEligibilityQuery.data.retry_warning
                                      ? '服务端返回尚未支持的重试警告；为避免重复操作，暂不重试。'
                                      : retryEligibilityQuery.data.retry_reason !== 'retry_available'
                                        ? retryEligibilityReasonText(retryEligibilityQuery.data.retry_reason)
                                        : '服务端确认这条消息当前可以重试。';
                        const canRetryProjectMessage = retryCandidate && projectRetryCapabilityReady && !retryAccepted
                          && retryEligibilityQuery?.isSuccess === true && !retryEligibilityQuery.isFetching
                          && retryEligibilityAllowsDispatch(retryEligibilityQuery.data);
                        const taskStatus = taskID && blockedProjectTaskIDs.has(taskID) ? '对话交付已中断'
                          : task?.status ? projectTaskStatusLabels[task.status] : '状态待确认';
                        const messageStatus = message.duplicate_of_message_id
                          ? `重复请求 · 原消息 ${message.duplicate_of_message_id}${message.related_task_id
                            ? ` · 关联任务${message.related_task_id} · ${taskStatus}` : ''}`
                            : message.message_kind === 'task_progress' ? '进展'
                              : message.role === 'user' ? retryAcceptedStatus ?? retryEligibilityStatus ?? (message.delivery_status === 'applied' ? deliveryStatusText('applied') : null)
                            : routingStatusText(message.routing_status) ?? deliveryStatusText(message.delivery_status);
                        const canEditThisMessage = !projectRequiresPrivacyReset && message.role === 'user' && message.actor_id === user?.id && currentMember && currentMember.role !== 'viewer' && !editingThisMessage;
                        const hasVariantControls = Boolean(projectForkTarget || variantGroup && (
                          (message.role === 'user' && (variantGroup.versions.size > 1 || Boolean(canEditThisMessage))) ||
                          (message.role === 'assistant' && message.message_kind !== 'task_progress' && canOperateVariant && ((message.content.trim() && message.output_status !== 'streaming') || message.output_status === 'interrupted'))
                        ));
                        const projectForkScope = projectForkTarget ? projectConversationForkActionScope(projectForkTarget) : null;
                        const projectForkRetryAvailable = Boolean(projectForkScope && projectConversationForkRetryScope === projectForkScope);
                        const sources = message.role === 'assistant' ? message.sources ?? [] : [];
                        const blockedTaskMessage = message.role === 'assistant' && Boolean(projectPrivacyRefreshPending || (taskID && blockedProjectTaskIDs.has(taskID)) ||
                          sources.some((source) => blockedProjectTaskIDs.has(source.task_id)));
                        const sourceContentMatches = sources.length > 0 && sources.every((source) => source.content.length > 0) &&
                          sources.map((source) => source.content).join('\n\n') === message.content;
                        return <article id={`project-conversation-message-${encodeURIComponent(message.id)}`} className={`project-message project-message-${message.role}${message.message_kind === 'task_progress' ? ' project-message-progress' : ''}`} aria-label={message.message_kind === 'task_progress' ? '项目任务进展' : '项目对话消息'} tabIndex={-1}>
                          <div className="schedule-card-heading">
                            {canRetryProjectMessage && <button type="button"
                                className="message-retry" aria-label="重新处理这条消息" title="重新处理"
                                style={{ flex: '0 0 22px', width: 22, height: 22, margin: '2px 0 0', padding: 0, display: 'grid', placeItems: 'center', border: '1px solid #f0b8b4', borderRadius: '50%', color: '#c72f2b', background: '#fff5f4', fontSize: 14, fontWeight: 800, lineHeight: 1, cursor: 'pointer' }}
                                disabled={retryProjectProcessing.isPending && retryProjectProcessing.variables?.messageID === message.id}
                                onClick={() => retryProjectProcessing.mutate({ projectID: project.id, conversationID: message.conversation_id, messageID: message.id })}>
                                {retryEligibilityQuery?.data.retry_warning ? '↻' : '!'}
                              </button>}
                            <div><h4>{message.role === 'assistant' ? 'Morde' : message.actor_id === user?.id ? '你' : '成员消息'}</h4>
                              <p className="muted" title={`执行者 ${message.actor_id} · 对话创建者 ${message.owner_id}`}>发起人 {memberName(message.actor_id)}</p></div>
                            {(message.output_status === 'streaming' || message.output_status === 'interrupted' || messageStatus) &&
                              <span className="status">{message.output_status === 'streaming' ? '生成中' : message.output_status === 'interrupted' ? '已中断' : messageStatus}</span>}
                          </div>
                          {editingThisMessage ? <form className="message-variant-edit" onSubmit={(event) => {
                            event.preventDefault();
                            if (variantGroupID && editingMessageVariant) void startProjectVariantOperation(variantGroupID, message.id, 'edit_resend', editingMessageVariant.content);
                          }}>
                            <label className="sr-only" htmlFor={`project-message-version-edit-${encodeURIComponent(message.id)}`}>编辑项目消息并创建新版本</label>
                            <textarea id={`project-message-version-edit-${encodeURIComponent(message.id)}`} value={editingMessageVariant.content}
                              maxLength={maxMessageVariantScalars * 2}
                              onChange={(event) => setEditingMessageVariant((current) => current?.messageID === message.id ? { ...current, content: event.target.value } : current)} />
                            {messageVariantContentTooLong(editingMessageVariant.content) && <small role="alert">编辑后的消息不能超过 {maxMessageVariantScalars} 个字符。</small>}
                            <div className="message-variant-control-actions">
                              <button type="submit" className="button button-small button-primary" disabled={!editingMessageVariant.content.trim() || messageVariantContentTooLong(editingMessageVariant.content) || groupOperations.some((entry) => entry.operation.status === 'sending')}>创建新版本</button>
                              <button type="button" className="button button-small button-secondary" onClick={() => setEditingMessageVariant(null)}>取消</button>
                            </div>
                          </form> : blockedTaskMessage ? <p role="status">{taskConversationPrivacyBlockedText}</p>
                            : sourceContentMatches ? <div className="chat-message-source-list">
                            {sources.map((source) => {
                              const sourceMessage = projectConversationMessages.find((candidate) => candidate.id === source.user_message_id);
                              const prompt = sourceMessage?.content.trim().replace(/\s+/g, ' ');
                              const excerpt = prompt && [...prompt].length > 72 ? `${[...prompt].slice(0, 72).join('')}…` : prompt;
                              return <section className="chat-message-source" key={`${source.task_id}:${source.task_revision}:${source.event_sequence}`}>
                                <div className="chat-message-source-meta">
                                  {sourceMessage ? <a className="chat-message-source-origin"
                                    href={`#project-conversation-message-${encodeURIComponent(source.user_message_id)}`}
                                    title={prompt} aria-label={`查看关联的成员消息：${prompt}`} onClick={(event) => {
                                      if (!showMessage(source.user_message_id)) return;
                                      event.preventDefault();
                                      followThreadEnd.current = false;
                                      window.requestAnimationFrame(() => {
                                        const origin = document.getElementById(`project-conversation-message-${encodeURIComponent(source.user_message_id)}`);
                                        origin?.scrollIntoView?.({ block: 'nearest' });
                                        origin?.focus({ preventScroll: true });
                                      });
                                    }}>
                                    {excerpt ? `回复消息：${excerpt}` : '查看关联消息'}
                                  </a> : <span className="chat-message-source-origin">关联消息 {source.user_message_id}</span>}
                                  <span className="chat-message-source-task">任务 {source.task_id} · 修订 {source.task_revision} · 结果事件 {source.event_sequence}</span>
                                </div>
                                <ChatMarkdown content={source.content} />
                              </section>;
                            })}
                          </div> : <>
                            {message.role === 'assistant' ? <ChatMarkdown content={message.content} /> : <p>{message.content}</p>}
                            {sources.length > 0 && <div className="chat-message-source-meta" aria-label="回复来源">
                              {sources.map((source) => <span className="chat-message-source-task" key={`${source.task_id}:${source.task_revision}:${source.event_sequence}`}>
                                关联消息 {source.user_message_id} · 任务 {source.task_id} · 修订 {source.task_revision} · 结果事件 {source.event_sequence}
                              </span>)}
                            </div>}
                          </>}
                            {message.role === 'assistant' && !blockedTaskMessage && message.message_kind !== 'task_progress' && message.output_status !== 'streaming' && message.output_status !== 'interrupted' &&
                            <AssistantReplySpeech text={message.content} sessionKey={`project:${project.id}:conversation:${message.conversation_id}`} />}
                          {!blockedTaskMessage && message.attachment_ids?.length ? <p className="muted">附件 · {message.attachment_ids.length}
                            {message.attachment_ids.map((attachmentID, index) => <span key={attachmentID}> · <a
                              href={`/api/projects/${encodeURIComponent(project.id)}/conversations/${encodeURIComponent(message.conversation_id)}/messages/${encodeURIComponent(message.id)}/attachments-by-id/${encodeURIComponent(attachmentID)}/content`}
                              download>下载附件 {index + 1}</a></span>)}
                          </p> : null}
                          {!blockedTaskMessage && message.output_status === 'streaming' && <small role="status">正在生成…</small>}
                          {!blockedTaskMessage && message.output_status === 'interrupted' && <small role="status">回复已中断</small>}
                          {hasVariantControls && variantGroup && <div className="message-variant-controls" aria-label="项目消息版本操作">
                            {message.role === 'user' && variantGroup.versions.size > 1 && <label className="message-variant-picker">版本
                              <select aria-label="选择项目消息版本" value={selectedVariantVersion} onChange={(event) => setSelectedMessageVariantVersions((current) => ({
                                ...current, [variantGroup.id]: Number(event.target.value),
                              }))}>
                                {[...variantGroup.versions.values()].sort((left, right) => left.version - right.version).map((version) => <option key={version.version} value={version.version}>
                                  {`v${version.version} · ${messageVariantActionLabel(version.action)}`}
                                </option>)}
                              </select>
                            </label>}
                            {message.role === 'user' && message.actor_id === user?.id && currentMember && currentMember.role !== 'viewer' && !editingThisMessage && <button type="button" className="button button-small button-secondary"
                              disabled={groupOperations.some((entry) => entry.operation.status === 'sending')}
                              onClick={() => setEditingMessageVariant({ groupID: variantGroup.id, messageID: message.id, content: message.content })}>编辑并重发</button>}
                            {message.role === 'assistant' && message.content.trim() && message.output_status !== 'streaming' && canOperateVariant && <button type="button"
                              className="button button-small button-secondary" disabled={groupOperations.some((entry) => entry.operation.status === 'sending')}
                              onClick={() => void startProjectVariantOperation(variantGroup.id, message.id, 'regenerate_text')}>重新生成文字</button>}
                            {message.role === 'assistant' && message.output_status === 'interrupted' && canOperateVariant && <button type="button"
                              className="button button-small button-secondary" disabled={groupOperations.some((entry) => entry.operation.status === 'sending')}
                              onClick={() => void startProjectVariantOperation(variantGroup.id, message.id, 'continue_generation')}>继续生成</button>}
                            {projectForkTarget && <button type="button" className="button button-small button-secondary"
                              title={projectForkRetryAvailable ? '上次创建结果待核对；将复用原请求编号。' : `基于消息版本 ${projectForkTarget.variantVersion} 创建项目分支。`}
                              aria-haspopup="dialog" disabled={Boolean(projectConversationForkInFlightScope || pendingAction)}
                              onClick={() => openProjectConversationForkConfirmation(projectForkTarget)}>从此处创建分支</button>}
                          </div>}
                          {message.role === 'user' && groupOperations.map((entry) => <div className="message-variant-operation" role="status" key={entry.operation.input.idempotencyKey}>
                            <span>{entry.operation.status === 'sending' ? '正在创建消息版本…' : entry.operation.status === 'unknown'
                              ? `操作结果待核对：${entry.operation.error ?? ''}` : entry.operation.error ?? '消息版本操作待发送。'}</span>
                            {(entry.operation.status === 'unknown' || entry.operation.status === 'pending') && <button type="button" className="button button-small button-secondary"
                              disabled={groupOperations.some((item) => item.operation.status === 'sending')} onClick={() => void sendProjectVariantOperation(entry)}>核对并重试</button>}
                          </div>)}
                          {message.role === 'user' && message.routing_status === 'failed' &&
                            (message.routing_failure_reason === 'message_too_long' || message.routing_failure_reason === 'partial_reply_interrupted' ||
                              message.routing_failure_reason === 'privacy_context_reset_required') &&
                            <p role="alert" className="muted">{routingFailureText(message.routing_failure_reason)}</p>}
                          {repeatPause ? <p role="status" className="notice notice-info">{repeatPause.summary}</p>
                            : message.task_id && <p className="muted" title={`任务编号 ${message.task_id}`}>任务 · {taskStatus}
                            {task && Number.isSafeInteger(task.step_count) && task.step_count! > 0 && Number.isSafeInteger(task.completed_step_count) &&
                              <> · 已完成 {Math.min(task.completed_step_count!, task.step_count!)} / {task.step_count!} 步</>}

                          </p>}
                        </article>;
                      }}
                      />}
                {pendingProjectMessages.length > 0 && <ProjectEntries
                  key={`pending:${draftKey}`} label="待发送项目消息" items={pendingProjectMessages} getKey={({ message }) => message.request.client_message_id}
                  pageSize={10} latest
                  renderItem={({ scope, message }) => <article className="project-message project-message-user" aria-label="待发送项目消息">
                  <p>{message.request.content}</p><p role="status">{message.status === 'sending' ? '正在发送' : message.status === 'unknown' ? '发送结果待确认' : message.status === 'failed' ? '发送失败' : '已保存在本机，等待发送'}{message.error ? `：${message.error}` : ''}</p>
                  {message.status !== 'sending' && <button type="button" className="button button-small button-secondary" onClick={() => void sendProjectMessage({ scope, message }, true)}>核对并重试</button>}
                  </article>}
                />}
                {projectIsAgentProcessing && <div className="chat-message-row chat-message-row-assistant chat-thinking-row project-agent-processing" role="status" aria-label="Morde 正在思考">
                  <div className="thinking-bubble"><div className="thinking-dots" aria-hidden="true"><span /><span /><span /></div></div>
                </div>}
              </div>
              {canOperateProjectConversation && <form onSubmit={(event) => { event.preventDefault(); queueProjectMessage(); }} className="project-composer">
                {outbox.storageError && <FloatingError inline className="error-inline">本地消息存储不可用：{outbox.storageError}</FloatingError>}
                {variantOutbox.storageError && <FloatingError inline className="error-inline">本地项目消息版本操作存储不可用：{variantOutbox.storageError}</FloatingError>}
                <label className="sr-only" htmlFor="project-task-prompt">提交到共享对话的提示</label>
                <textarea id="project-task-prompt" value={projectPrompt} rows={3} placeholder="给项目成员和 Morde 留一条消息…" onChange={(event) => updateProjectDraft({ content: event.target.value })} required />
                <details className="project-execution-settings" key={draftKey}>
                  <summary><MordeIcon name="sliders" /><span>执行设置</span>{(selectedTaskWorkspace || selectedTaskHost) && <small>{[selectedTaskHost?.name, selectedTaskWorkspace?.name].filter(Boolean).join(' · ')}</small>}</summary>
                  <div className="project-execution-fields">
                    <div><label htmlFor="project-task-model">文本模型</label><select id="project-task-model" value={projectModelID} disabled={modelConnectionsQuery.isPending} onChange={(event) => updateProjectDraft({ modelID: event.target.value })}>
                      <option value="">{readyTextModels.length === 1 ? `自动 · ${readyTextModels[0]?.name}` : '自动选择模型'}</option>
                      {projectModelID && !readyTextModels.some((model) => model.id === projectModelID) && <option value={projectModelID}>所选模型状态待核对</option>}
                      {readyTextModels.map((model) => <option key={model.id} value={model.id}>{model.name} · {model.model_name}</option>)}
                    </select></div>
                    <div><label htmlFor="project-task-host">目标电脑（可选）</label><select id="project-task-host" value={projectHostID} disabled={!resourcesQuery.isSuccess || taskHostsQuery.isPending} onChange={(event) => updateProjectDraft({ hostID: event.target.value, workspaceID: '' })}>
                      <option value="">不指定电脑</option>
                      {projectHostID && !selectedTaskHost && <option value={projectHostID}>所选电脑状态待核对</option>}{taskHosts.map((host) => <option key={host.id} value={host.id}>{host.name || host.id}</option>)}
                    </select></div>
                    <div><label htmlFor="project-task-workspace">输入工作区（可选）</label><select id="project-task-workspace" value={projectWorkspaceID} disabled={!resourcesQuery.isSuccess || taskWorkspacesQuery.isPending} onChange={(event) => updateProjectDraft({ workspaceID: event.target.value })}>
                      <option value="">不指定工作区</option>
                      {projectWorkspaceID && !selectedTaskWorkspace && <option value={projectWorkspaceID}>所选工作区状态待核对</option>}{taskWorkspaces.map((workspace) => <option key={workspace.id} value={workspace.id}>{workspace.name || workspace.id}</option>)}
                    </select></div>
                  </div>
                  {showReadLoading(modelConnectionsQuery) ? <p role="status">正在读取可用模型…</p>
                    : showReadError(modelConnectionsQuery) ? <FloatingError inline className="error-inline">读取模型失败：{errorDetails(modelConnectionsQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void modelConnectionsQuery.refetch()}>重试</button></FloatingError>
                      : !readyTextModels.length && <p>当前没有已验证的文字模型，消息仍可发送。</p>}
                  {[resourcesQuery, taskHostsQuery, taskWorkspacesQuery].some(showReadLoading)
                    ? <p role="status">正在核对可用的关联资源…</p>
                    : [resourcesQuery, taskHostsQuery, taskWorkspacesQuery].some(showReadError)
                      ? <p>部分资源暂时无法选择。你仍可发送消息。</p>
                      : !taskHosts.length && !taskWorkspaces.length
                        ? <p>本项目暂无你可以使用的就绪资源。</p>
                        : selectedTaskHost && !taskWorkspaces.length && <p>所选电脑上没有已就绪的项目工作区。</p>}
                </details>
                <div className="project-actions project-composer-actions">
                  <AssistantVoiceInput key={draftKey} onTranscript={(transcript) => updateProjectDraft(({ content }) => ({ content: content.trim()
                    ? `${content.trimEnd()} ${transcript}` : transcript }))} disabled={Boolean(pendingAction)} />
                  <button type="submit" className="button button-primary" disabled={!projectPrompt.trim()}>发送消息<MordeIcon name="forward" /></button>
                </div>
                {invalidTaskTargetSelection && <p className="form-error" role="status">所选资源的状态待核对。处理消息时会重新检查资源权限和状态。</p>}
                {visibleProjectMessageReceipt && <p role="status" className="project-message-receipt">消息已发送。</p>}
              </form>}
            </>}
        </>}
      </section>

      <section className="project-panel" role="tabpanel" id="project-panel-budget" aria-labelledby="project-tab-budget" hidden={activeSection !== 'budget'}>
        {activeSection === 'budget' && <>
          <header className="project-panel-heading">
            <div><h2>项目预算</h2><p>查看项目使用模型产生的费用。</p></div>
            {isOwner && budget && <button type="button" className="button button-primary" aria-haspopup="dialog" disabled={Boolean(pendingAction)} onClick={() => {
              setBudgetCurrency(budget.currency || 'USD'); setBudgetLimit(budget.configured ? microsToInput(budget.limit_micros) : ''); showDialog('budget');
            }}>{budget.configured ? '修改预算' : '设置预算'}</button>}
          </header>
          {showReadLoading(budgetQuery) ? <p role="status">正在读取预算…</p> : showReadError(budgetQuery) ? <FloatingError inline className="error-inline">读取预算失败：{errorDetails(budgetQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void budgetQuery.refetch()}>重试</button></FloatingError> : budget && <>
            {budget.configured ? <dl className="project-budget-summary">
              <div><dt>预算额度</dt><dd>{safeMoney(budget.limit_micros, budget.currency)}</dd></div>
              <div><dt>已结算</dt><dd>{safeMoney(budget.spent_micros, budget.currency)}</dd></div>
              <div><dt>已预留</dt><dd>{safeMoney(budget.reserved_micros, budget.currency)}</dd></div>
            </dl> : <p className="project-empty-inline">尚未配置项目预算。</p>}
            {budget.has_unknown && <FloatingNotice className="notice-warning">存在未知费用，需等待服务端对账。</FloatingNotice>}
            {projectTaskMock && <FloatingNotice className="notice-warning">本机 MSW 只展示合成预算归因；保存限额不会预留真实模型费用或启动 Task。</FloatingNotice>}
          </>}
          {dialog === 'budget' && <ProjectForm title={budget?.configured ? '修改预算' : '设置预算'} submitLabel="保存预算" busyLabel="正在保存…" busy={Boolean(pendingAction)} disabled={!isOwner || !canSubmitBudget}
            onClose={closeDialog} onSubmit={setProjectBudget} feedback={feedback}>
            <label htmlFor="budget-limit">预算限额（主币种单位，最多 6 位小数）</label><input id="budget-limit" inputMode="decimal" value={budgetLimit} onChange={(event) => setBudgetLimit(event.target.value)} placeholder="例如：10.00" required />
            <label htmlFor="budget-currency">币种（3 位大写代码）</label><input id="budget-currency" value={budgetCurrency} maxLength={3} onChange={(event) => setBudgetCurrency(event.target.value.toUpperCase())} pattern="[A-Z]{3}" required />
          </ProjectForm>}
          <div className="project-subsection">
            <h3>费用明细</h3>
            {showReadLoading(ledgerQuery) ? <p role="status">正在读取费用明细…</p> : showReadError(ledgerQuery) ? <FloatingError inline className="error-inline">读取费用明细失败：{errorDetails(ledgerQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void ledgerQuery.refetch()}>重试</button></FloatingError> : !ledger.length ? <p className="project-empty-inline">还没有费用记录。</p> : <ProjectEntries
              label="项目账本" items={ledger} getKey={(entry) => entry.call_id} pageSize={8}
              renderItem={(entry) => <article className="project-record">
                <header className="project-record-heading"><div><h4>{({ client: '客户端调用', chat: '共享对话', task: '任务', route: '消息分流', compaction: '整理对话历史' })[entry.source]}</h4>
                  <p>{readyTextModels.find((model) => model.id === entry.model_id)?.name ?? entry.model_id} · {memberName(entry.actor_id)}</p></div>
                  <span className={`status ${entry.status === 'settled' ? 'status-running' : entry.status === 'unknown' ? 'status-failed' : ''}`}>{({ reserved: '已预留', settled: '已结算', unknown: '费用待确认' })[entry.status]}</span></header>
                <p>预留 {safeMoney(entry.reserved_micros, entry.currency)} · 实际 {entry.actual_micros === undefined ? (entry.status === 'unknown' ? '未知' : '未结算') : safeMoney(entry.actual_micros, entry.currency)}</p>
                <details className="project-disclosure"><summary>查看用量和记录</summary><div>
                  <p>预留用量 · 输入 {entry.reserved_usage.input_tokens.toLocaleString('zh-CN')} / 输出 {entry.reserved_usage.output_tokens.toLocaleString('zh-CN')} tokens</p><p>{usageLabel(entry)}</p>
                  <p>调用 {entry.call_id} · 费率版本 v{entry.rate_version}{entry.task_id && <> · 任务 {entry.task_id}</>}</p>
                </div></details>
              </article>} />}
          </div>
        </>}
      </section>

      <section className="project-panel" role="tabpanel" id="project-panel-work" aria-labelledby="project-tab-work" hidden={activeSection !== 'work'}>
        {activeSection === 'work' && <>
        <header className="project-panel-heading">
          <div><h2>项目工作项</h2><p>跟进需求、缺陷和交付结果。</p></div>
          {canManageWork && <button type="button" className="button button-primary" aria-haspopup="dialog" disabled={Boolean(pendingAction)} onClick={() => {
            setWorkTitle(''); setWorkDescription(''); setAcceptanceCriteria(''); setWorkCategory('bug'); showDialog('work');
          }}><MordeIcon name="plus" />新建工作项</button>}
        </header>
        {dialog === 'work' && <ProjectForm title="新建工作项" submitLabel="创建工作项" busyLabel="正在创建…" busy={Boolean(pendingAction)} disabled={!canManageWork || !workTitle.trim()}
          onClose={closeDialog} onSubmit={createWorkItem} feedback={feedback}>
          <label htmlFor="work-title">工作项标题</label><input id="work-title" value={workTitle} maxLength={200} onChange={(event) => setWorkTitle(event.target.value)} required />
          {projectWorkItemsV2 && <><label htmlFor="work-category">类型</label><select id="work-category" value={workCategory} onChange={(event) => setWorkCategory(event.target.value as ProjectWorkItemCategory)}>
            <option value="bug">缺陷</option><option value="request">需求</option>
          </select></>}
          <label htmlFor="work-description">说明（可选）</label><textarea id="work-description" value={workDescription} maxLength={4096} rows={3} onChange={(event) => setWorkDescription(event.target.value)} />
          <label htmlFor="work-criteria">验收标准（每行一项）</label><textarea id="work-criteria" value={acceptanceCriteria} rows={3} onChange={(event) => setAcceptanceCriteria(event.target.value)} />
        </ProjectForm>}

        {projectWorkItemsV2 && <div className="project-work-filters" role="group" aria-label="工作项筛选">
          {([['all', '全部'], ['bug', '缺陷'], ['request', '需求'], ['unclaimed', '待认领']] as const).map(([filter, label]) => <button key={filter} type="button" aria-pressed={workItemFilter === filter} onClick={() => setWorkItemFilter(filter)}>{label}</button>)}
        </div>}
        {showReadLoading(workItemsQuery) ? <p role="status">正在读取工作项…</p> : showReadError(workItemsQuery) ? <FloatingError inline className="error-inline">读取工作项失败：{errorDetails(workItemsQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void workItemsQuery.refetch()}>重试</button></FloatingError> : <>
          {visibleWorkItems.length ? <ProjectEntries
            key={workItemFilter} label="项目工作项" items={visibleWorkItems} getKey={(item) => item.id} pageSize={6}
            renderItem={(item) => {
            const linkedTaskIDs = new Set(item.task_ids);
            const taskCandidates = tasks.filter((task) => !linkedTaskIDs.has(task.id));
            const deliveryChoice = deliveryChoices[item.id] ?? { taskID: item.task_ids[0] ?? '', workspaceID: '', revision: '' };
            return <article className="project-record project-work-item">
              <header className="project-record-heading">
                <div><h3>{item.title}</h3><p>{projectWorkItemsV2 && <>{workItemCategoryLabel(item.category)} · </>}{item.assignee_id ? `负责人 ${memberName(item.assignee_id)}` : '待认领'}</p></div>
                <div className="project-actions"><span className={`status ${item.state === 'open' ? 'status-running' : item.state === 'delivered' ? 'status-completed' : 'project-status-blocked'}`}>{workItemStateLabel(item)}</span>
                  {projectWorkItemsV2 && item.assignee_id === null && canEditWork && <button type="button" className="button button-secondary" disabled={Boolean(pendingAction)} onClick={() => claimWorkItem(item)}>认领工作项</button>}
                  {item.state === 'blocked' && canManageWork && <button type="button" className="button button-secondary" disabled={Boolean(pendingAction)} onClick={() => resumeWorkItem(item)}>恢复工作项</button>}
                </div>
              </header>
              {item.description && <p>{item.description}</p>}
              {item.blocked_reason && <p className="notice notice-warning">阻塞原因：{item.blocked_reason}</p>}
              <details className="project-disclosure"><summary>{canManageWork ? '详情与操作' : '查看详情'}</summary><div className="project-work-details">
              {item.acceptance_criteria.length > 0 && <div><h4>验收标准</h4><ul>{item.acceptance_criteria.map((criterion, index) => <li key={`${index}:${criterion}`}>{criterion}</li>)}</ul></div>}
              {canManageWork && <div className="project-fields-row">
                <label htmlFor={`assignee-${item.id}`}>负责人</label>
                <select id={`assignee-${item.id}`} value={item.assignee_id ?? ''} disabled={Boolean(pendingAction)} onChange={(event) => assignWorkItem(item, event.target.value)}>
                  {item.assignee_id === null && <option value="" disabled>待认领</option>}
                  {item.assignee_id && !members.some((member) => member.user_id === item.assignee_id) && <option value={item.assignee_id}>{memberName(item.assignee_id)}</option>}
                  {members.map((member) => <option key={member.user_id} value={member.user_id}>{memberName(member.user_id)}</option>)}
                </select>
              </div>}
              {item.state === 'open' && canManageWork && <div className="project-fields-row">
                <div><label htmlFor={`block-reason-${item.id}`}>阻塞原因</label><input id={`block-reason-${item.id}`} maxLength={2000} value={blockReasons[item.id] ?? ''} onChange={(event) => setBlockReasons((current) => ({ ...current, [item.id]: event.target.value }))} /></div>
                <button type="button" className="button button-secondary" disabled={!blockReasons[item.id]?.trim() || Boolean(pendingAction)} onClick={() => blockWorkItem(item)}>阻塞工作项</button>
              </div>}
              <div className="project-subsection">
                <h4>已关联任务</h4>
                {item.task_ids.length ? <ul>{item.task_ids.map((taskID) => <li key={taskID}>{taskByID.get(taskID)?.objective || `任务 ${taskID}`}</li>)}</ul> : <p>暂无关联任务。</p>}
                {showReadError(tasksQuery) && <FloatingError inline className="error-inline">读取任务列表失败：{errorDetails(tasksQuery.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void tasksQuery.refetch()}>重试</button></FloatingError>}
              </div>
              {canManageWork && <div className="project-fields-row">
                <div><label htmlFor={`task-link-${item.id}`}>关联已有任务</label><select id={`task-link-${item.id}`} value={taskChoices[item.id] ?? ''} disabled={tasksQuery.isPending || Boolean(pendingAction)} onChange={(event) => setTaskChoices((current) => ({ ...current, [item.id]: event.target.value }))}>
                  <option value="">{taskCandidates.length ? '选择任务' : '暂无可关联的任务'}</option>{taskCandidates.map((task) => <option key={task.id} value={task.id}>{task.objective || task.id}</option>)}
                </select></div>
                <button type="button" className="button button-secondary" disabled={!taskChoices[item.id] || linkedTaskIDs.has(taskChoices[item.id]!) || Boolean(pendingAction)} onClick={() => linkTask(item)}>关联任务</button>
              </div>}

              {canManageWork && item.state !== 'delivered' && item.task_ids.length > 0 && <div className="project-work-delivery">
                <h4>交付证据</h4>
                <label htmlFor={`delivery-task-${item.id}`}>交付任务</label>
                <select id={`delivery-task-${item.id}`} value={deliveryChoice.taskID} disabled={Boolean(pendingAction)} onChange={(event) => setDeliveryChoices((current) => ({ ...current, [item.id]: { ...deliveryChoice, taskID: event.target.value } }))}>
                  <option value="">选择关联任务</option>{item.task_ids.map((taskID) => <option key={taskID} value={taskID}>{taskByID.get(taskID)?.objective || taskID}</option>)}
                </select>
                <label htmlFor={`delivery-workspace-${item.id}`}>已保存工作区 ID</label>
                <input id={`delivery-workspace-${item.id}`} list={`delivery-workspace-options-${item.id}`} value={deliveryChoice.workspaceID} onChange={(event) => setDeliveryChoices((current) => ({ ...current, [item.id]: { ...deliveryChoice, workspaceID: event.target.value } }))} />
                <datalist id={`delivery-workspace-options-${item.id}`}>{resources.filter((resource) => resource.kind === 'workspace').map((resource) => <option key={resource.resource_id} value={resource.resource_id} label={resourceName('workspace', resource.resource_id)} />)}</datalist>
                <label htmlFor={`delivery-revision-${item.id}`}>已保存版本号</label>
                <input id={`delivery-revision-${item.id}`} type="number" min="1" step="1" value={deliveryChoice.revision} onChange={(event) => setDeliveryChoices((current) => ({ ...current, [item.id]: { ...deliveryChoice, revision: event.target.value } }))} />
                <div className="project-actions"><button type="button" className="button button-secondary" disabled={!linkedTaskIDs.has(deliveryChoice.taskID) || !deliveryChoice.workspaceID.trim() || !Number.isSafeInteger(Number(deliveryChoice.revision)) || Number(deliveryChoice.revision) < 1 || Boolean(pendingAction)} onClick={() => deliverWorkItem(item)}>提交交付证据</button></div>
              </div>}
              {item.delivery && <p className="notice notice-success">服务端交付证据：任务 {taskByID.get(item.delivery.task_id)?.objective || item.delivery.task_id} · 工作区 {resourceName('workspace', item.delivery.workspace_id)} · 版本 v{item.delivery.revision}</p>}
              </div></details>
            </article>;
          }}
          /> : <div className="project-empty"><span className="project-folder-mark"><MordeIcon name="tasks" /></span><h3>{workItemFilter === 'all' ? '还没有工作项' : '没有符合条件的工作项'}</h3></div>}
        </>}
        </>}
      </section>
    </>}
    {unknownProjectRetryConfirmation && visibleProjectConversationMessages.some((message) => message.id === unknownProjectRetryConfirmation.messageID)
      && <ConfirmDialog title="上一次模型调用结果未知"
        description="上一次个人模型调用没有确定结果。继续会创建新的独立尝试，可能产生重复调用；服务端不会重复派发旧调用。请确认后继续。"
        confirmLabel="确认后重试" busy={retryProjectProcessing.isPending}
        onClose={() => setUnknownProjectRetryConfirmation(null)}
        onConfirm={() => {
          const confirmation = unknownProjectRetryConfirmation;
          setUnknownProjectRetryConfirmation(null);
          retryProjectProcessing.mutate({ projectID, conversationID: selectedProjectConversation!.id,
            messageID: confirmation.messageID, confirmedWarning: confirmation.warning });
        }} />}
    {projectConversationForkConfirmation && projectForkDialogScope && <ConfirmDialog title="从所选消息版本创建项目分支"
      description="新分支会复制截至所选消息版本的稳定文字历史。附件、审批、等待和正在运行的任务不会复制；原共享对话及其任务保持不变。"
      confirmLabel={projectForkDialogIsRetry ? '核对并重试' : '创建分支'}
      busy={projectConversationForkInFlightScope === projectForkDialogScope}
      onClose={() => {
        if (projectConversationForkInFlightScope === projectForkDialogScope) return;
        setProjectConversationForkConfirmation(null);
        setProjectConversationForkError(null);
      }}
      onConfirm={() => void submitProjectConversationFork()}>
      {projectConversationForkError && <p role="alert">{projectConversationForkError}</p>}
    </ConfirmDialog>}
  </section>;
}
