import { Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import type { CSSProperties, DragEvent as ReactDragEvent, FormEvent, KeyboardEvent as ReactKeyboardEvent, ReactNode, SyntheticEvent } from 'react';
import { Link, useLocation, useNavigate, useOutletContext } from 'react-router';
import { useInfiniteQuery, useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query';
import { errorDetails, newIdempotencyKey, portalApi } from '../app/api';
import { conversationFinalAppliedEvent, newConversationDeliveryObserver } from '../app/conversation-delivery-observation';
import { useNativePCFinalDelivery } from '../app/use-native-pc-final-delivery';
import type { FinalConversationDelivery } from '../app/conversation-delivery-observation';
import type { ConversationDeliveryStatus, HostEmbedTicket, HostEmbedTicketRequest, HostMemberPermission,
  ConversationTurnGate, TaskActivityPage, TaskActivityRecord, TaskActivityScope, TaskStepOutputStream } from '../app/api';
import type { components } from '../api/schema';
import { readK2TaskProjection } from '../app/k2-task-projection';
import type { MessageOutboxEntry } from '../app/use-message-outbox';
import { useMessageOutbox } from '../app/use-message-outbox';
import { useMessageVariantOutbox } from '../app/use-message-variant-outbox';
import type { MessageVariantOutboxEntry } from '../app/use-message-variant-outbox';
import { buildMessageVariantTimeline, createMessageVariant, messageVariantActionLabel } from '../app/message-variants';
import type { VersionableMessage } from '../app/message-variants';
import { clearProcessingRetryKey, processingRetryKey, retryEligibilityNeedsRefresh } from '../app/message-processing-retry';
import { routingFailureText, taskConversationPrivacyBlocked, taskConversationPrivacyBlockedText, userVisibleRoutingStatusText } from '../app/message-status';
import { maxMessageBytes, needsMessageUpload, uploadMessage } from '../app/message-upload';
import { conversationTitleFromText, firstOutboxConversationMessage, messageOutbox, outboxReceiptRequest } from '../app/message-outbox';
import type { PendingConversationMessage, PendingMessageAttachment } from '../app/message-outbox';
import { ApiError, consumeServerSentEvents, requestFetch } from '../api/client';
import { isTransientNetworkError } from '../api/errors';
import { useAuth } from '../app/auth';
import { formatBytes, formatDate, hostStateLabel } from '../app/format';
import { useToast } from '../app/toast';
import { assistantTaskDetailInterval, assistantTaskListInterval, assistantTaskPreviewNeedsDetail } from '../app/assistant-task-refresh';
import { AssistantVoiceInput } from '../components/AssistantVoiceInput';
import { AgentWorkspaceBrowser } from '../components/AgentWorkspaceBrowser';
import { ChatMarkdown } from '../components/ChatMarkdown';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { HostControlPanel } from '../components/HostControlPanel';
import { MordeIcon } from '../components/MordeIcon';
import { ScreenPagination } from '../components/ScreenPagination';
import { TaskApprovalCard } from '../components/TaskApprovalCard';
import { sha256Hex } from './personal-data-store';
import { extractAssistantPDFArtifact } from './assistant-pdf';
import { taskSearchQuery, taskSearchResults } from './task-search-results';
import { assistantComposerDraftIdentity, AssistantDraftPreviewURLRegistry, assistantComposerDraftScope, assistantDraftStorage } from './assistant-drafts';
import type { AssistantComposerDraft } from './assistant-drafts';
import './AssistantSidebar.css';
import './MessageVariants.css';
import { FloatingError, FloatingNotice } from '../components/FloatingError';

type Conversation = Awaited<ReturnType<typeof portalApi.conversations>>['items'][number];
type ConversationMessage = Awaited<ReturnType<typeof portalApi.conversationMessages>>['items'][number];
type ConversationMessagePage = Awaited<ReturnType<typeof portalApi.conversationMessages>>;
type ConversationMessagesData = { pages: ConversationMessagePage[]; pageParams: unknown[] };
type ConversationResponseMode = 'short' | 'long_form';
type ConversationMessageRequest = components['schemas']['AcceptConversationMessageRequest'] & { response_mode?: ConversationResponseMode };
type TaskSummary = Awaited<ReturnType<typeof portalApi.tasks>>['items'][number];
type Task = Awaited<ReturnType<typeof portalApi.task>>;
type TaskExternalWait = NonNullable<Task['external_wait']>;
type AssistantTaskAttention = {
  kind: 'needs_user_action' | 'recovering' | 'paused_retryable' | 'interrupted' | 'result_unverified';
  reason: string;
  action: 'approve' | 'clarify' | 'retry' | 'view_details' | null;
  event_sequence: number;
};
type AssistantTaskStatusInput = {
  status: string;
  conversation_delivery_blocked_reason?: string | null;
  event_sequence?: number;
  current_step?: string | null;
  current_revision?: number | null;
  desired_revision?: number | null;
  current_revision_started?: boolean;
  result_message_published?: boolean;
  result_message_pending?: boolean;
  outcome?: Task['outcome'];
  result_review?: TaskSummary['result_review'];
  validation?: TaskSummary['validation'];
  waiting_reason?: string | null;
  external_wait?: Task['external_wait'];
  initiator_id?: string;
  steps?: Task['steps'];
  pending_request?: Task['pending_request'] | null;
  clarification_request?: Task['clarification_request'] | null;
  attention?: unknown;
};
type AssistantTaskAttentionView = {
  kind: AssistantTaskAttention['kind'];
  label: string;
  detail: string;
  action: AssistantTaskAttention['action'];
};

function taskModelRecoveryRetryIsAvailable(task: AssistantTaskStatusInput): boolean {
  const rawAttention = task.attention;
  if (!rawAttention || typeof rawAttention !== 'object' || Array.isArray(rawAttention)) return false;
  const attention = rawAttention as Partial<AssistantTaskAttention>;
  return attention.kind === 'paused_retryable' && attention.reason === 'retry_available' && attention.action === 'retry' &&
    Number.isSafeInteger(task.event_sequence) && Number.isSafeInteger(attention.event_sequence) &&
    attention.event_sequence === task.event_sequence && Number.isSafeInteger(task.current_revision) &&
    task.current_revision! >= 0 && task.current_revision === task.desired_revision && task.status !== 'completed' &&
    task.result_message_published !== true;
}
type TaskStep = Task['steps'][number];
type TaskStepDetail = Awaited<ReturnType<typeof portalApi.taskStepDetail>>;
type TaskStepDetailWithExecution = Omit<TaskStepDetail, 'execution' | 'tool_evidence'> & {
  execution?: TaskStepDetail['execution'] | null;
  tool_evidence?: { status: NonNullable<TaskStepDetail['tool_evidence']>['status']; receipt?: { result_sha256?: string } };
};
type TaskStepSourceLocation = NonNullable<TaskStepDetail['source_locations']>[number];
type TaskValidationClaim = NonNullable<Task['validation_detail']>['claims'][number];
type TaskArtifact = Task['artifacts'][number];
type ClarificationQuestionGroup = components['schemas']['TaskClarificationQuestionGroup'];
type ClarificationAnswerDraft = { optionIDs?: string[]; text?: string; skipped?: boolean };
type ClarificationInteraction = {
  conversationID: string;
  actorID: string;
  clarificationID: string;
  version: number;
  question: string;
  status: 'sending' | 'submitted' | 'expired' | 'failed' | 'unknown' | 'revoked';
  message?: string;
};
type AssistantPanelTab = 'tasks' | 'files' | 'computer';
type AssistantOutletContext = {
  panelOpen: boolean;
  panelTab: AssistantPanelTab;
  workspaceWidth: number | null;
  setWorkspaceWidth: (width: number) => void;
  setPanelOpen: (open: boolean) => void;
  setPanelTab: (tab: AssistantPanelTab) => void;
  focusPanelToggle?: () => void;
};
type Host = Awaited<ReturnType<typeof portalApi.hosts>>['items'][number];
type ComputerHostOption = { id: string; name: string; url: string; state: string; owned: boolean; permissions: HostMemberPermission[]; control_state?: Host['control_state'] };
type ComputerEmbedSession = {
  conversationID: string;
  hostID: string;
  hostOrigin: string;
  exchangeURL?: string;
  nonce: string;
  ticket?: string;
  native?: boolean;
  targets: HostEmbedTicket['targets'];
  status: 'requesting' | 'submitting' | 'loading' | 'ready' | 'error';
  remoteDesktop: 'connecting' | 'connected' | 'disconnected' | 'failed';
  activeTarget: 'browser' | 'terminal' | 'files' | 'vscode' | null;
  controlLocked: boolean;
  controlVersion: number | null;
  selectionSeq: number | null;
  lockSeq: number | null;
  error?: string;
};
type ComputerEmbedCommand =
  | { type: 'init'; conversation_id: string; visible: boolean }
  | { type: 'visibility'; conversation_id: string; visible: boolean }
  | { type: 'select_target'; target: 'browser' | 'terminal' | 'files' | 'vscode'; seq: number }
  | { type: 'control_lock'; locked: boolean; seq: number };
type NativeWorkbenchBridge = {
  openHostWorkbenchEmbed?: (request: { hostID: string; conversationID: string; initialTarget: string; targets: string[]; shared: boolean }) => Promise<unknown>;
  setHostWorkbenchBounds?: (nonce: string, bounds: { x: number; y: number; width: number; height: number }) => Promise<unknown>;
  sendHostWorkbenchCommand?: (nonce: string, command: ComputerEmbedCommand) => Promise<unknown>;
  closeHostWorkbenchEmbed?: (nonce: string) => Promise<unknown>;
  onHostWorkbenchMessage?: (listener: (value: unknown) => void) => () => void;
};
type DesktopSessionBridge = {
  portalSessionState?: () => Promise<unknown>;
  onPortalSessionState?: (listener: (value: unknown) => void) => () => void;
};
function desktopSessionBridge(): DesktopSessionBridge | undefined {
  return (window as Window & { morde?: DesktopSessionBridge }).morde;
}
type ComputerLockAck = { nonce: string; seq: number; locked: boolean; resolve: (acknowledged: boolean) => void; promise: Promise<boolean>; timer: number };
function nativeWorkbenchBridge(): NativeWorkbenchBridge | undefined {
  return (window as Window & { morde?: NativeWorkbenchBridge }).morde;
}
type AssistantDisplayMessage = Omit<ConversationMessage, 'delivery_status'> & { delivery_status?: ConversationDeliveryStatus } & {
  snapshotStatus?: 'streaming' | 'completed' | 'interrupted';
} & Pick<VersionableMessage, 'variant_group_id' | 'variant_version' | 'variant_action'>;
type ConversationForkTarget = {
  conversationID: string;
  projectID?: string;
  messageID: string;
  variantGroupID: string;
  variantVersion: number;
  actorID: string;
  serviceInstanceID: string;
};
type ConversationForkReceipt = {
  conversationID: string;
  contextTruncated: boolean;
};
type RoutingFailureMessage = Pick<ConversationMessage,
  'id' | 'role' | 'routing_status' | 'routing_failure_reason' | 'task_id' | 'related_task_id' | 'duplicate_of_message_id'> & {
  actor_id?: unknown;
};
type ComposerAttachment = { id: string; file: File; displayName?: string; objectID: string; objectKey: string; uploadKey: string; commitKey: string; attachmentID?: string; needsPreparation?: boolean; preparationCancelled?: boolean };
type OfficePreviewState = { status: 'loading' } | { status: 'ready'; text: string };

function conversationTitleFromMessages(messages: readonly Pick<ConversationMessage, 'role' | 'content'>[]): string | null {
  return conversationTitleFromText([...messages].reverse().find((message) => message.role === 'user')?.content);
}

function isPlaceholderConversationTitle(title?: string): boolean {
  return !title?.trim() || ['新对话', '新旁聊', '对话'].includes(title.trim());
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === 'object' && !Array.isArray(value);
}

async function throwConversationForkError(response: Response): Promise<never> {
  let payload: unknown;
  try { payload = await response.json(); } catch { payload = undefined; }
  const outer = isPlainRecord(payload) && isPlainRecord(payload.error) ? payload.error : {};
  const retryAfter = Number(response.headers.get('Retry-After'));
  throw new ApiError({
    message: typeof outer.message === 'string' ? outer.message : '创建会话分支失败，请核对当前消息后重试。',
    code: typeof outer.code === 'string' ? outer.code : 'internal',
    status: response.status,
    retryAfter: Number.isFinite(retryAfter) && retryAfter > 0 ? retryAfter : undefined,
    details: isPlainRecord(outer.details) ? outer.details : {},
  });
}

async function requestConversationFork(input: {
  target: ConversationForkTarget;
  actorID: string;
  serviceInstanceID: string;
  idempotencyKey: string;
}): Promise<ConversationForkReceipt> {
  const { target } = input;
  const prefix = target.projectID
    ? `/api/projects/${encodeURIComponent(target.projectID)}/conversations/${encodeURIComponent(target.conversationID)}/forks`
    : `/api/conversations/${encodeURIComponent(target.conversationID)}/forks`;
  const response = await requestFetch(prefix, {
    method: 'POST',
    cache: 'no-store',
    headers: {
      'Content-Type': 'application/json',
      'Idempotency-Key': input.idempotencyKey,
      'X-Morde-Service-Instance-ID': input.serviceInstanceID,
      'X-Morde-Actor-ID': input.actorID,
    },
    body: JSON.stringify({
      anchor_message_id: target.messageID,
      anchor_variant_group_id: target.variantGroupID,
      anchor_variant_version: target.variantVersion,
    } satisfies components['schemas']['CreateConversationForkRequest']),
  });
  if (!response.ok) return throwConversationForkError(response);
  let value: unknown;
  try { value = await response.json(); } catch { throw new Error('会话分支响应格式无效。'); }
  if (!isPlainRecord(value) || !isPlainRecord(value.conversation) || typeof value.conversation.id !== 'string' ||
    !value.conversation.id || !isPlainRecord(value.source) || value.source.conversation_id !== target.conversationID ||
    value.source.message_id !== target.messageID || value.source.variant_group_id !== target.variantGroupID ||
    value.source.variant_version !== target.variantVersion || typeof value.context_truncated !== 'boolean') {
    throw new Error('会话分支响应与所选消息版本不一致。');
  }
  return { conversationID: value.conversation.id, contextTruncated: value.context_truncated };
}

function conversationForkStorageKey(input: {
  actorID: string;
  serviceInstanceID: string;
  target: ConversationForkTarget;
}): string {
  return `morde.assistant.conversation-fork.v1:${encodeURIComponent(JSON.stringify([
    input.actorID, input.serviceInstanceID, input.target.projectID ?? '', input.target.conversationID,
    input.target.messageID, input.target.variantGroupID, input.target.variantVersion,
  ]))}`;
}

function conversationForkActionScope(target: ConversationForkTarget): string {
  return `conversation-fork:${target.projectID ?? 'personal'}:${target.conversationID}:${target.messageID}:${target.variantGroupID}:${target.variantVersion}`;
}

function readConversationForkIdempotencyKey(storageKey: string): string | null {
  try {
    const value = window.localStorage.getItem(storageKey);
    return value && /^[A-Za-z0-9._~-]{8,128}$/.test(value) ? value : null;
  } catch { return null; }
}

function writeConversationForkIdempotencyKey(storageKey: string, value: string): void {
  try { window.localStorage.setItem(storageKey, value); } catch { /* the operation remains retryable during this page session */ }
}

function removeConversationForkIdempotencyKey(storageKey: string): void {
  try { window.localStorage.removeItem(storageKey); } catch { /* no persistent retry record was available */ }
}

function clarificationDraftKey(taskID: string, clarificationID: string, version: number): string {
  return `${taskID}:${clarificationID}:${version}`;
}

function clarificationStructuredDraftIsValid(group: ClarificationQuestionGroup, draft: Record<string, ClarificationAnswerDraft>): boolean {
  return group.questions.every((question) => {
    const answer = draft[question.id] ?? {};
    if (answer.skipped) return !question.required && question.allow_skip;
    if (question.type === 'free_text') return Boolean(answer.text?.trim());
    const optionIDs = answer.optionIDs ?? [];
    const validIDs = new Set(question.options.map((option) => option.id));
    return optionIDs.length > 0 && optionIDs.every((id) => validIDs.has(id)) &&
      (question.type !== 'single_choice' || optionIDs.length === 1);
  });
}

function clarificationStructuredRequestBody(group: ClarificationQuestionGroup,
  draft: Record<string, ClarificationAnswerDraft>): components['schemas']['TaskStructuredInputRequest'] {
  return {
    version: group.version,
    answers: group.questions.map((question) => {
      const answer = draft[question.id] ?? {};
      return {
        question_id: question.id,
        option_ids: answer.skipped ? [] : answer.optionIDs ?? [],
        text: answer.skipped ? '' : answer.text ?? '',
        skipped: Boolean(answer.skipped),
      };
    }),
  };
}

function conversationMessageActorID(message: RoutingFailureMessage): string | undefined {
  const actorID = message.actor_id;
  return typeof actorID === 'string' ? actorID : undefined;
}

function isUnlinkedRoutingFailure(message: RoutingFailureMessage): boolean {
  return message.role === 'user' && message.routing_status === 'failed'
    && !message.task_id && !message.related_task_id && !message.duplicate_of_message_id;
}

function conversationResponseMode(value: unknown): ConversationResponseMode | undefined {
  if (!value || typeof value !== 'object' || !('response_mode' in value)) return undefined;
  return value.response_mode === 'short' || value.response_mode === 'long_form' ? value.response_mode : undefined;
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
    case 'partial_reply_interrupted': return '回复已中断，请新建空白会话并重新描述你的请求。';
    case 'privacy_context_reset_required': return '当前会话无法继续，请新建空白会话并重新描述你的请求。';
    default: return '服务端暂时无法确认这条消息是否可以重试；原消息仍已保留。';
  }
}

function retryEligibilityAllowsDispatch(eligibility: { retry_eligible: boolean; retry_reason: string; retry_warning?: string } | undefined): boolean {
  return eligibility?.retry_eligible === true && eligibility.retry_reason === 'retry_available'
    && (!eligibility.retry_warning || eligibility.retry_warning === 'previous_personal_model_call_outcome_unknown');
}

function routingFailureNextStep(message: RoutingFailureMessage, actorMatches: boolean,
  capability: 'confirmed' | 'unsupported' | 'unknown', eligibility?: {
    isFetching: boolean;
    isError: boolean;
    data?: { retry_eligible: boolean; retry_reason: string; retry_warning?: string };
  }): string {
  if (message.routing_failure_reason === 'message_too_long') return '原文已保留；请缩短后重新发送，不能重试这条原文。';
  if (message.routing_failure_reason === 'partial_reply_interrupted' || message.routing_failure_reason === 'privacy_context_reset_required') return '';
  if (!actorMatches) return '只有发送这条消息的账号可以重新处理。';
  if (capability === 'unknown') return '服务身份或消息处理能力尚未确认；请检查服务状态后再试。';
  if (capability === 'unsupported') return '当前服务未开放安全重试；消息已保留，请稍后检查服务功能。';
  if (!eligibility || eligibility.isFetching) return '正在核对服务端重试条件；核对完成前不会发送重试。';
  if (eligibility.isError || !eligibility.data) return '暂时无法确认重试资格；原消息已保留，请稍后重新核对。';
  if (!eligibility.data.retry_eligible) return retryEligibilityReasonText(eligibility.data.retry_reason);
  if (eligibility.data.retry_reason !== 'retry_available') return retryEligibilityReasonText(eligibility.data.retry_reason);
  if (eligibility.data.retry_warning === 'previous_personal_model_call_outcome_unknown') {
    return '上一次个人模型调用结果仍未知；新的尝试可能产生重复调用，确认后才会继续。';
  }
  if (eligibility.data.retry_warning) return '服务端返回尚未支持的重试警告；为避免重复操作，暂不重试。';
  return '';
}

const fileDeliveryIntentClarificationCallIDs = new Set([
  'morde-file-delivery-intent',
  'morde-route-file-delivery-intent',
]);
const routeFileDeliveryIntentClarificationCallID = 'morde-route-file-delivery-intent';

function isFileDeliveryIntentClarification(callID: string | null | undefined): boolean {
  return callID != null && fileDeliveryIntentClarificationCallIDs.has(callID);
}

function taskAttentionActionIsAvailable(task: AssistantTaskStatusInput, action: AssistantTaskAttention['action'], actorID?: string,
  requireInitiator = true): boolean {
  if (!actorID || (requireInitiator && (!task.initiator_id || actorID !== task.initiator_id))) return false;
  const rawAttention = task.attention;
  const attention = rawAttention && typeof rawAttention === 'object' && !Array.isArray(rawAttention)
    ? rawAttention as Partial<AssistantTaskAttention> : null;
  const trustedCurrentAction = !requireInitiator && attention?.kind === 'needs_user_action' && attention.action === action &&
    Number.isSafeInteger(task.event_sequence) && Number.isSafeInteger(attention.event_sequence) &&
    attention.event_sequence === task.event_sequence &&
    (action === 'approve' ? attention.reason === 'approval_required' : attention.reason === 'clarification_required');
  const currentStepGate = (stepID: string | undefined, revision: number | undefined, kind: 'tool' | 'clarification') => {
    const parkedReason = kind === 'tool' ? 'approval_required' : 'clarification_required';
    const activeTaskState = task.status === 'running' || (task.status === 'waiting_user' &&
      task.waiting_reason === parkedReason && task.current_step === stepID);
    if (!trustedCurrentAction || !activeTaskState || !stepID || !Number.isSafeInteger(revision) ||
        !Number.isSafeInteger(task.current_revision) || task.current_revision !== task.desired_revision ||
        revision !== task.current_revision) return false;
    return task.steps?.some((step) => step.id === stepID && step.kind === kind && step.status === 'waiting_user' &&
      step.task_revision === revision) === true;
  };
  if (action === 'approve') {
    const approval = task.pending_request;
    const stepGate = approval?.wait_scope === 'step' && currentStepGate(approval.blocked_step_id, approval.task_revision, 'tool');
    const wholeTaskGate = task.status === 'waiting_user' && approval?.wait_scope !== 'step' &&
      (!requireInitiator || ['approval', 'approval_required'].includes(task.waiting_reason ?? ''));
    if (!wholeTaskGate && !stepGate) return false;
    if (!approval || approval.status !== 'pending') return false;
    const expiresAt = approval.expires_at === null ? null : Date.parse(approval.expires_at);
    return expiresAt === null || (Number.isFinite(expiresAt) && expiresAt > Date.now());
  }
  if (action === 'clarify') {
    const clarification = task.clarification_request;
    const stepGate = clarification?.wait_scope === 'step' &&
      currentStepGate(clarification.blocked_step_id, clarification.task_revision, 'clarification');
    const waitingForClarification = task.status === 'waiting_user' &&
      clarification?.wait_scope !== 'step' && (!requireInitiator || task.waiting_reason === 'clarification_required');
    const activeFileDeliveryChoice = clarification?.call_id === routeFileDeliveryIntentClarificationCallID &&
      (task.status === 'running' || task.status === 'pausing' || task.status === 'paused');
    return Boolean(clarification?.question && (waitingForClarification || activeFileDeliveryChoice || stepGate));
  }
  return false;
}

function taskAttentionActionIsAvailableForCurrentUser(task: AssistantTaskStatusInput,
  action: AssistantTaskAttention['action'], actorID?: string): boolean {
  const rawAttention = task.attention;
  if (rawAttention && typeof rawAttention === 'object' && !Array.isArray(rawAttention)) {
    const attention = rawAttention as Partial<AssistantTaskAttention>;
    if (!Number.isSafeInteger(task.event_sequence) || !Number.isSafeInteger(attention.event_sequence) ||
        attention.event_sequence !== task.event_sequence || attention.kind !== 'needs_user_action' || attention.action !== action) return false;
    return taskAttentionActionIsAvailable(task, action, actorID, false);
  }
  return taskAttentionActionIsAvailable(task, action, actorID);
}

function isCurrentMinimalDiffStep(task: AssistantTaskStatusInput, step: TaskStep): boolean {
  return task.status === 'waiting_user' && task.waiting_reason === 'minimal_diff_violation' &&
    Number.isSafeInteger(task.current_revision) && task.current_revision! >= 0 &&
    task.current_revision === task.desired_revision && step.id === task.current_step &&
    task.steps?.filter((candidate) => candidate.id === step.id).length === 1 &&
    step.task_revision === task.current_revision && ['result', 'verification', 'verify'].includes(step.kind) && step.status === 'unknown';
}

function minimalDiffAttention(task: AssistantTaskStatusInput): AssistantTaskAttentionView | null {
  if (task.status !== 'waiting_user' || task.waiting_reason !== 'minimal_diff_violation') return null;
  let label = '计划范围待核对，已暂停交付';
  let detail = '交付已暂停，请在原会话说明如何处理。';
  const step = task.steps?.find((candidate) => candidate.id === task.current_step);
  if (step && isCurrentMinimalDiffStep(task, step) &&
      (step.detail_state === 'available' || step.detail_state === 'not_recorded') &&
      step.summary_truncated === false && typeof step.summary === 'string' && Array.from(step.summary).length <= 120 &&
      !/[\p{Cc}\p{Cf}\u2028\u2029]/u.test(step.summary)) {
    const actual = '实际改动超出了计划范围，已暂停交付。';
    const records = '文件操作记录超出了计划范围，已暂停交付。';
    const hasActualChange = step.summary === actual ||
      (step.summary.startsWith(actual + '涉及文件：') && step.summary.length > (actual + '涉及文件：').length);
    if (hasActualChange || step.summary === records) {
      label = hasActualChange ? '实际改动超出计划范围，已暂停交付' : '文件操作记录超出计划范围，已暂停交付';
      const safe = safeTaskActivityText(step.summary, 120);
      const explanation = safe.truncated || safe.value !== step.summary ? hasActualChange ? actual : records : safe.value;
      detail = `${explanation} 请在原会话说明如何处理。`;
    }
  }
  return { kind: 'interrupted', label, detail, action: null };
}

const unfixedCandidateSummary = '文件已保存，但尚不能确认它们属于本次任务的最终交付版本。';

function isCurrentUnfixedCandidateStep(task: AssistantTaskStatusInput, step: TaskStep): boolean {
  if (task.status !== 'completed' || !Number.isSafeInteger(task.current_revision) || task.current_revision! < 0 ||
      task.current_revision !== task.desired_revision || !task.current_step || step.id !== task.current_step ||
      task.steps?.filter((item) => item.id === step.id).length !== 1 || step.status !== 'succeeded' ||
      step.summary_truncated !== false || step.summary !== unfixedCandidateSummary) return false;
  if (step.kind === 'result' && step.title === 'Complete cloud task') {
    return step.task_revision == null || step.task_revision === task.current_revision;
  }
  return step.kind === 'verification' && step.title === 'Verify cloud task output' &&
    step.task_revision === task.current_revision;
}

function hasUnfixedCandidateSummary(step: TaskStep): boolean {
  return typeof step.summary === 'string' && step.summary.trim().startsWith(unfixedCandidateSummary);
}

function unfixedCandidateAttention(task: AssistantTaskStatusInput): AssistantTaskAttentionView | null {
  const step = task.steps?.find((item) => item.id === task.current_step);
  if (!step || !isCurrentUnfixedCandidateStep(task, step)) return null;
  return { kind: 'result_unverified', label: '交付版本未固定', detail: unfixedCandidateSummary, action: null };
}

function taskAttentionPresentation(task: AssistantTaskStatusInput, actorID?: string): AssistantTaskAttentionView | null {
  const unfixedCandidate = unfixedCandidateAttention(task);
  if (unfixedCandidate) return unfixedCandidate;
  const minimalDiff = minimalDiffAttention(task);
  if (minimalDiff) return minimalDiff;
  if (task.status === 'waiting_user' && task.waiting_reason === 'legacy_requirements_unresolved') {
    return { kind: 'interrupted', label: '原有要求待核对，已暂停', detail: '现有记录不足以确认哪些要求仍适用。', action: null };
  }
  if (task.status === 'waiting_user' && task.waiting_reason === 'workspace_range_repeat') {
    return { kind: 'interrupted', label: '重复读取已暂停', detail: '已有读取结果已保留。请在原会话补充要核对的范围或下一步目标。', action: null };
  }
  const rawAttention = task.attention;
  if (rawAttention && typeof rawAttention === 'object' && !Array.isArray(rawAttention)) {
    const attention = rawAttention as Partial<AssistantTaskAttention>;
    const sequenceMatches = Number.isSafeInteger(task.event_sequence) &&
      Number.isSafeInteger(attention.event_sequence) && attention.event_sequence === task.event_sequence;
    if (sequenceMatches) {
      switch (attention.kind) {
        case 'needs_user_action':
          if (attention.action === null && ['queued', 'running', 'waiting_user', 'paused'].includes(task.status) &&
              Number.isSafeInteger(task.current_revision) && task.current_revision === task.desired_revision) {
            if (attention.reason === 'step_wait_source_changed') {
              return { kind: attention.kind, label: '等待来源需要处理', detail: '等待来源的权限或配置发生变化，请在对话中确认是否重新授权或更换来源。', action: null };
            }
            if (attention.reason === 'step_wait_authorization_changed') {
              return { kind: attention.kind, label: '任务授权需要处理', detail: '任务原有授权已不可用，请在对话中重新确认后续处理方式。', action: null };
            }
            if (attention.reason === 'step_wait_deadline_reached') {
              return { kind: attention.kind, label: '等待期限已到', detail: '步骤等待已到约定期限，请在对话中确认下一步。', action: null };
            }
          }
          if (attention.action && taskAttentionActionIsAvailableForCurrentUser(task, attention.action, actorID)) {
            return { kind: attention.kind, label: attention.action === 'approve' ? '请确认操作' : '请补充信息', detail: attention.action === 'approve'
              ? '你确认后，我再继续这项操作。' : '回答对话里的问题后，我会继续。', action: attention.action };
          }
          break;
        case 'recovering':
          if (attention.reason === 'model_budget_capacity') {
            return { kind: attention.kind, label: '等待模型容量', detail: '模型并发容量暂时占满，系统会在等待期限内自动重试。', action: null };
          }
          return { kind: attention.kind, label: '正在恢复', detail: '服务端已安排继续处理。', action: attention.action ?? null };
        case 'paused_retryable':
          if (attention.reason === 'retry_available' && attention.action === 'retry' && taskModelRecoveryRetryIsAvailable(task)) {
            return { kind: attention.kind, label: '已暂停，可重试', detail: '任务已暂停，服务端确认当前任务可以安全重试。', action: attention.action };
          }
          return { kind: 'interrupted', label: '已中断', detail: '这次任务已暂停，当前没有可用的继续操作。', action: attention.action ?? null };
        case 'interrupted':
          if (attention.reason === 'model_budget_capacity_timeout') {
            return { kind: attention.kind, label: '等待超时，已暂停', detail: '等待模型并发容量超时，任务已暂停。', action: null };
          }
          if (attention.reason === 'model_budget_exhausted') {
            return { kind: attention.kind, label: '预算不足，已暂停', detail: '当前预算无法满足模型调用最低额度，任务已暂停。', action: null };
          }
          if (attention.reason === 'model_budget_capacity_invalidated') {
            return { kind: attention.kind, label: '运行条件已变化，已暂停', detail: '等待期间授权或模型运行条件发生变化，任务已暂停。请检查后重新提交。', action: null };
          }
          return { kind: attention.kind, label: '已中断', detail: '这次没有拿到已核实的结果。', action: attention.action ?? null };
        case 'result_unverified':
          return { kind: attention.kind, label: '未能确认结果', detail: '我还不能确认这次操作是否生效，先不重复执行。', action: attention.action ?? null };
      }
    }
    if (task.status === 'waiting_user') {
      return ['tool_result_unknown', 'usage_unknown', 'result_unknown', 'model_call_unknown', 'dsh_recovery_unresolved'].includes(task.waiting_reason ?? '')
        ? { kind: 'result_unverified', label: '未能确认结果', detail: '我还不能确认这次操作是否生效，先不重复执行。', action: null }
        : { kind: 'interrupted', label: '已中断', detail: '这次任务已暂停，当前没有可用的继续操作。', action: null };
    }
    return null;
  }

  if (task.status === 'paused' && task.waiting_reason === 'model_budget_capacity_timeout') {
    return { kind: 'interrupted', label: '等待超时，已暂停', detail: '等待模型并发容量超时，任务已暂停。', action: null };
  }
  if (task.status === 'paused' && task.waiting_reason === 'model_budget_exhausted') {
    return { kind: 'interrupted', label: '预算不足，已暂停', detail: '当前预算无法满足模型调用最低额度，任务已暂停。', action: null };
  }
  if (task.status === 'paused' && task.waiting_reason === 'model_budget_capacity_invalidated') {
    return { kind: 'interrupted', label: '运行条件已变化，已暂停', detail: '等待期间授权或模型运行条件发生变化，任务已暂停。请检查后重新提交。', action: null };
  }
  if (task.status !== 'waiting_user') return null;
  if (task.waiting_reason === 'model_budget_capacity') {
    return { kind: 'recovering', label: '等待模型容量', detail: '模型并发容量暂时占满，系统会在等待期限内自动重试。', action: null };
  }
  if (taskAttentionActionIsAvailableForCurrentUser(task, 'approve', actorID)) {
    return { kind: 'needs_user_action', label: '请确认操作', detail: '你确认后，我再继续这项操作。', action: 'approve' };
  }
  if (taskAttentionActionIsAvailableForCurrentUser(task, 'clarify', actorID)) {
    return { kind: 'needs_user_action', label: '请补充信息', detail: '回答对话里的问题后，我会继续。', action: 'clarify' };
  }
  if (['tool_result_unknown', 'usage_unknown', 'result_unknown', 'model_call_unknown', 'dsh_recovery_unresolved'].includes(task.waiting_reason ?? '')) {
    return { kind: 'result_unverified', label: '未能确认结果', detail: '我还不能确认这次操作是否生效，先不重复执行。', action: null };
  }
  return { kind: 'interrupted', label: '已中断', detail: '这次任务已暂停，当前没有可用的继续操作。', action: null };
}

const taskExternalWaitEventLabels: Record<TaskExternalWait['wake_event_types'][number], string> = {
  connector_state_changed: '连接器状态变化',
  device_online: '电脑重新上线',
  external_confirmation: '收到外部确认',
  resource_changed: '关联资源变化',
  workspace_changed: '工作区内容变化',
};

type TaskExternalWaitPresentation = {
  label: string;
  detail: string;
  requirements: string[];
  wakeEvents: string[];
  recheckAt: string | null;
  expiryDetail: string;
};

function taskExternalWaitPresentation(task: AssistantTaskStatusInput): TaskExternalWaitPresentation | null {
  const wait = task.external_wait;
  if (!wait || !Number.isSafeInteger(task.current_revision) || !Number.isSafeInteger(task.desired_revision) ||
      task.current_revision !== task.desired_revision || wait.task_revision !== task.current_revision ||
      !Number.isSafeInteger(wait.wait_sequence) || wait.wait_sequence < 1 || wait.requirements.length === 0 ||
      wait.requirements.length > 64 || wait.requirements.some((requirement) =>
        typeof requirement !== 'string' || requirement.trim().length === 0 || requirement.length > 2048 || requirement.includes('\0')) ||
      wait.wake_event_types.length === 0 || wait.wake_event_types.length > 5 ||
      wait.wake_event_types.some((eventType) => !Object.hasOwn(taskExternalWaitEventLabels, eventType)) ||
      !Number.isFinite(Date.parse(wait.expires_at))) return null;
  const expiresAt = Date.parse(wait.expires_at);
  const recheckAt = wait.recheck_at === null ? null : Date.parse(wait.recheck_at);
  if ((wait.recheck_at !== null && (recheckAt === null || !Number.isFinite(recheckAt) || recheckAt > expiresAt)) ||
      (new Set(wait.wake_event_types).size !== wait.wake_event_types.length)) return null;

  if (task.status === 'queued' && task.waiting_reason === 'external_conditions' && (wait.state === 'active' || wait.state === 'ready')) {
    return {
      label: wait.state === 'ready' ? '等待服务端复查' : '等待外部条件',
      detail: wait.state === 'ready' ? '服务端已安排复查，外部条件是否满足仍待核实。' : '收到相关变化或到达复查时间后，服务端会核实下列条件。',
      requirements: wait.requirements,
      wakeEvents: wait.wake_event_types.map((eventType) => taskExternalWaitEventLabels[eventType]),
      recheckAt: wait.recheck_at,
      expiryDetail: `等待期限：${formatDate(wait.expires_at)}。${wait.expiry_action === 'pause' ? '到期后，任务会暂停。' : '到期后，系统会再次检查并继续。'}`,
    };
  }
  if (task.status === 'paused' && task.waiting_reason === 'external_conditions_expired' &&
      wait.state === 'expired' && wait.expiry_action === 'pause') {
    return {
      label: '等待已到期，任务已暂停',
      detail: '等待期限已到；任务保留了已完成的工作，尚未核实的条件仍待处理。',
      requirements: wait.requirements,
      wakeEvents: wait.wake_event_types.map((eventType) => taskExternalWaitEventLabels[eventType]),
      recheckAt: null,
      expiryDetail: `到期时间：${formatDate(wait.expires_at)}。`,
    };
  }
  return null;
}

function UserMessageContent({ content, attachmentIDs = [] }: { content: string; attachmentIDs?: string[] }) {
  const [expanded, setExpanded] = useState(false);
  const isLong = content.length > 600 || content.split(/\r?\n/u).length > 8;
  return <>
    <p className={isLong && !expanded ? 'chat-message-user-collapsed' : undefined}>{content}</p>
    {isLong && <button type="button" className="chat-message-expand" aria-expanded={expanded} onClick={(event) => {
      if (expanded) {
        const message = event.currentTarget.closest('.chat-message');
        window.requestAnimationFrame(() => message?.scrollIntoView({ behavior: 'smooth', block: 'start' }));
      }
      setExpanded((value) => !value);
    }}>
      {expanded ? '收起' : '显示更多'}<span className={`chat-message-expand-chevron${expanded ? ' is-expanded' : ''}`} aria-hidden="true" />
    </button>}
    {attachmentIDs.length > 0 && <small className="chat-message-attachments">附件 · {attachmentIDs.length}
      {attachmentIDs.map((attachmentID, attachmentIndex) => <span key={attachmentID}> · <a
        href={`/api/personal-data/attachments/${encodeURIComponent(attachmentID)}`} download>下载附件 {attachmentIndex + 1}</a></span>)}
    </small>}
  </>;
}

function AssistantConversationRow({ item, isMain, selected, recent, previewTitle, onSelect, onMakeMain, makeMainPending }: {
  item: Conversation; isMain?: boolean; selected: boolean; recent: boolean; previewTitle?: string | null; onSelect: (id: string) => void;
  onMakeMain?: (id: string) => void; makeMainPending?: boolean;
}) {
  const title = isMain ? '主会话' : isPlaceholderConversationTitle(item.title) ? previewTitle || item.title || '新对话' : item.title;
  return <div className={`conversation-row${isMain ? ' conversation-row-main' : ''}`}>
    <button type="button" className={`conversation-item ${selected ? 'is-selected' : ''}`} onClick={() => onSelect(item.id)}>
      {isMain && <span className="assistant-logo conversation-main-logo" aria-hidden="true" />}
      <strong>{title}</strong>
      {recent && !isMain && <small>本机最近查看</small>}
      <small>{isMain ? '最近更新 · ' : ''}{formatDate(item.updated_at)}</small>
    </button>
    {onMakeMain && <button type="button" className="button button-small button-secondary conversation-make-main"
      aria-label={`将 ${title} 设为主会话`} disabled={makeMainPending} onClick={() => onMakeMain(item.id)}>
      {makeMainPending ? '正在设为主会话…' : '设为主会话'}
    </button>}
  </div>;
}

function hasCompleteVerifiedArtifactProof(artifact: TaskArtifact): boolean {
  return artifact.verified && Boolean(artifact.workspace_id) && Number.isSafeInteger(artifact.workspace_revision)
    && (artifact.workspace_revision ?? -1) >= 0 && Number.isSafeInteger(artifact.size_bytes)
    && (artifact.size_bytes ?? -1) >= 0 && /^[a-f0-9]{64}$/iu.test(artifact.sha256 ?? '')
    && Boolean(artifact.path.trim()) && Boolean(artifact.media_type.trim());
}

function taskArtifactRevisionStatus(task: Pick<Task, 'current_revision'>, artifact: TaskArtifact): 'current' | 'history' | 'unknown' {
  if (Number.isSafeInteger(task.current_revision) && (task.current_revision ?? -1) >= 0 &&
      Number.isSafeInteger(artifact.task_revision) && artifact.task_revision === task.current_revision) return 'current';
  if (Number.isSafeInteger(task.current_revision) && (task.current_revision ?? -1) >= 0 &&
      Number.isSafeInteger(artifact.task_revision) && (artifact.task_revision ?? -1) >= 0 &&
      artifact.task_revision! < task.current_revision!) return 'history';
  return 'unknown';
}

function taskArtifactRevisionLabel(task: Pick<Task, 'current_revision'>, artifact: TaskArtifact): string {
  const artifactRevision = Number.isSafeInteger(artifact.task_revision) && (artifact.task_revision ?? -1) >= 0
    ? `Task 修订 ${artifact.task_revision}` : 'Task 修订待确认';
  const status = taskArtifactRevisionStatus(task, artifact);
  return `${artifactRevision} · ${status === 'current' ? '当前修订产物' : status === 'history' ? '历史产物' : '修订归属待确认'}`;
}

function hostEmbedTargetPlan(host: ComputerHostOption): HostEmbedTicketRequest['targets'] {
  if (host.owned) return ['browser', 'terminal', 'workspace', 'files', 'vscode'];
  const has = (permission: HostMemberPermission) => host.permissions.includes(permission);
  const targets: HostEmbedTicketRequest['targets'] = [];
  if (has('desktop:view') || has('desktop:control')) targets.push('browser');
  // Embedded terminal needs a user control lease as well as terminal permission.
  if (has('terminal:control') && has('desktop:control')) targets.push('terminal');
  if (has('workspace:file:read')) targets.push('workspace');
  return targets;
}

const computerQuickActions: { target: 'browser' | 'terminal' | 'files' | 'vscode'; label: string; icon: 'browser' | 'terminal' | 'files' | 'vscode' }[] = [
  { target: 'browser', label: '桌面', icon: 'browser' },
  { target: 'terminal', label: '终端', icon: 'terminal' },
  { target: 'files', label: '文件', icon: 'files' },
  { target: 'vscode', label: 'VS Code', icon: 'vscode' },
];

function ComputerActionIcon({ icon }: { icon: 'browser' | 'terminal' | 'files' | 'vscode' }) {
  if (icon === 'browser') return <svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="8.5" /><path d="M3.5 12h17M12 3.5c2.4 2.3 3.6 5.2 3.6 8.5s-1.2 6.2-3.6 8.5c-2.4-2.3-3.6-5.2-3.6-8.5S9.6 5.8 12 3.5Z" /></svg>;
  if (icon === 'terminal') return <svg viewBox="0 0 24 24"><rect x="3" y="4.5" width="18" height="15" rx="2.5" /><path d="m7 9.5 3 2.5-3 2.5M12.5 15.5H17" /></svg>;
  if (icon === 'files') return <svg viewBox="0 0 24 24"><path d="M3.5 6.5A1.5 1.5 0 0 1 5 5h4l2 2.5h8A1.5 1.5 0 0 1 20.5 9v8.5a1.5 1.5 0 0 1-1.5 1.5H5a1.5 1.5 0 0 1-1.5-1.5Z" /></svg>;
  return <svg viewBox="0 0 24 24"><path d="m8.5 8.5-4 3.5 4 3.5m7-7 4 3.5-4 3.5m-2-10-3 13" /></svg>;
}

const assistantAttachmentTypes = new Set([
  'image/jpeg', 'image/png', 'text/plain',
  'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
  'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
  'application/vnd.openxmlformats-officedocument.presentationml.presentation',
]);
const assistantOfficeAttachmentTypes = new Set([
  'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
  'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
  'application/vnd.openxmlformats-officedocument.presentationml.presentation',
]);
const attachmentChunkBytes = 4 * 1024 * 1024;

function assistantFileMediaType(file: File): string {
  if (assistantAttachmentTypes.has(file.type)) return file.type;
  const extension = file.name.toLowerCase().split('.').at(-1);
  return ({ txt: 'text/plain', jpg: 'image/jpeg', jpeg: 'image/jpeg', png: 'image/png',
    docx: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
    xlsx: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
    pptx: 'application/vnd.openxmlformats-officedocument.presentationml.presentation', pdf: 'application/pdf' } as Record<string, string>)[extension ?? ''] ?? file.type;
}

function assistantFileError(file: File, mediaType: string): string | null {
  if (!assistantAttachmentTypes.has(mediaType)) return '暂不支持读取此文件类型。可添加 PNG、JPEG、TXT、DOCX、XLSX 或 PPTX。';
  if (file.size < 1) return '空文件无法读取。';
  const maxBytes = mediaType === 'image/jpeg' || mediaType === 'image/png' ? 512 * 1024
    : mediaType === 'text/plain' ? 63 * 1024 : 16 * 1024 * 1024;
  if (file.size > maxBytes) return mediaType.startsWith('image/') ? '图片不能超过 512 KiB。'
    : mediaType === 'text/plain' ? 'TXT 文件不能超过 63 KiB。' : 'DOCX/XLSX/PPTX 文件不能超过 16 MiB。';
  return null;
}

function transferContainsFiles(dataTransfer: DataTransfer): boolean {
  return dataTransfer.files.length > 0 || Array.from(dataTransfer.types).includes('Files') ||
    Array.from(dataTransfer.items).some((item) => item.kind === 'file');
}

function filesFromTransfer(dataTransfer: DataTransfer): File[] {
  const files = Array.from(dataTransfer.files);
  if (files.length) return files;
  return Array.from(dataTransfer.items)
    .filter((item) => item.kind === 'file')
    .map((item) => item.getAsFile())
    .filter((file): file is File => file !== null);
}

async function uploadAssistantAttachment(item: PendingMessageAttachment, serviceInstanceID: string, actorID: string, checkScope: () => void): Promise<string> {
  if (item.attachmentID) return item.attachmentID;
  const file = new File([item.blob], item.name, { type: item.mediaType });
  const mediaType = assistantFileMediaType(file);
  const fileError = assistantFileError(file, mediaType);
  if (fileError) throw new Error(fileError);
  const bytes = await file.arrayBuffer();
  const digest = await sha256Hex(bytes);
  checkScope();
  const object = await portalApi.replacePersonalObject('library_item', item.objectID, 0, {
    name: file.name, kind: mediaType.startsWith('image/') ? 'media' : 'artifact', mime: mediaType, size_bytes: file.size,
  }, item.objectKey, actorID, serviceInstanceID);
  checkScope();
  const upload = await portalApi.createPersonalAttachmentUpload({
    object_id: item.objectID, base_revision: object.result_revision, size_bytes: file.size,
    sha256: digest, media_type: mediaType,
  }, item.uploadKey, serviceInstanceID, actorID);
  const chunkCount = Math.ceil(bytes.byteLength / attachmentChunkBytes);
  if (!['active', 'committed'].includes(upload.state) || upload.chunk_count !== chunkCount ||
    !Array.isArray(upload.received_sequences) || upload.received_sequences.some((sequence) =>
      !Number.isSafeInteger(sequence) || sequence < 0 || sequence >= chunkCount) ||
    new Set(upload.received_sequences).size !== upload.received_sequences.length) {
    throw new Error('附件上传进度无效，消息已保留，请重试。');
  }
  const received = new Set(upload.received_sequences);
  for (let offset = 0, sequence = 0; offset < bytes.byteLength; offset += attachmentChunkBytes, sequence += 1) {
    if (received.has(sequence)) continue;
    const chunk = bytes.slice(offset, Math.min(offset + attachmentChunkBytes, bytes.byteLength));
    const chunkDigest = await sha256Hex(chunk);
    checkScope();
    await portalApi.putPersonalAttachmentChunk(upload.upload_id, sequence, chunk, chunkDigest, serviceInstanceID, actorID);
  }
  checkScope();
  const committed = await portalApi.commitPersonalAttachment(upload.upload_id, item.commitKey, serviceInstanceID, actorID);
  return committed.attachment_id;
}

function sortAssistantMessages(messages: AssistantDisplayMessage[]): AssistantDisplayMessage[] {
  return messages.sort((left, right) => (left.sequence ?? Number.MAX_SAFE_INTEGER) - (right.sequence ?? Number.MAX_SAFE_INTEGER) ||
    left.created_at.localeCompare(right.created_at) || left.id.localeCompare(right.id));
}

function flattenConversationPages(data: ConversationMessagesData | undefined): ConversationMessage[] {
  const unique = new Map<string, ConversationMessage>();
  for (const page of data?.pages ?? []) for (const message of page.items) unique.set(message.id, message);
  return [...unique.values()].sort((left, right) => left.sequence - right.sequence ||
    left.created_at.localeCompare(right.created_at) || left.id.localeCompare(right.id));
}

function appendConversationReceipt(data: ConversationMessagesData | undefined, receipt: ConversationMessage): ConversationMessagesData | undefined {
  if (data?.pages.some((page) => page.items.some((item) => item.id === receipt.id))) return data;
  if (!data?.pages.length) {
    return { pages: [{ items: [receipt], next_cursor: null }], pageParams: [undefined] };
  }
  const [latest, ...older] = data.pages;
  if (!latest) return data;
  return { ...data, pages: [{ ...latest, items: [...latest.items, receipt].sort((left, right) => left.sequence - right.sequence) }, ...older] };
}

function browserIanaTimeZone(): string | undefined {
  try {
    const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
    if (!zone) return undefined;
    new Intl.DateTimeFormat('en', { timeZone: zone });
    return zone;
  } catch { return undefined; }
}

export function assistantRecentConversationKey(serviceInstanceID: string, userID: string): string {
  return `morde.assistant.recentConversation.v1:${serviceInstanceID}:${userID}`;
}

export function assistantMainConversationCacheKey(userID: string): string {
  return `morde.assistant.mainConversation.v1:${window.location.origin}:${userID}`;
}

type CachedMainConversation = { conversationID: string; serviceInstanceID: string | null };

function readMainConversationCache(key: string): CachedMainConversation | null {
  try {
    const value: unknown = JSON.parse(window.localStorage.getItem(key) ?? 'null');
    if (!value || typeof value !== 'object' || !('conversationID' in value) || typeof value.conversationID !== 'string' ||
      !value.conversationID || value.conversationID.length > 200 || !('serviceInstanceID' in value) ||
      (value.serviceInstanceID !== null && typeof value.serviceInstanceID !== 'string')) return null;
    return { conversationID: value.conversationID, serviceInstanceID: value.serviceInstanceID };
  } catch { return null; }
}

function writeMainConversationCache(key: string, value: CachedMainConversation | null): void {
  try {
    if (value) window.localStorage.setItem(key, JSON.stringify(value));
    else window.localStorage.removeItem(key);
  } catch { /* the current page can still use its in-memory conversation */ }
}

export function resolveTaskObservationURL(ticket: string, hostURL: string, hostID: string, portalHostname = window.location.hostname): string {
  let host: URL;
  try { host = new URL(hostURL); } catch { throw new Error('服务器返回了无效的 Workbench 地址。'); }
  const localHTTP = ['portal.localhost', 'localhost', '127.0.0.1', '[::1]'].includes(portalHostname)
    && host.protocol === 'http:' && host.hostname === `${hostID}.hosts.localhost` && !host.port;
  // eslint-disable-next-line no-control-regex -- Control bytes must not enter an opaque credential URL.
  if (!ticket || ticket.length < 16 || ticket.length > 4096 || /[\u0000-\u001f\u007f]/.test(ticket)) throw new Error('Task 观察票据格式无效。');
  if ((!localHTTP && host.protocol !== 'https:') || host.username || host.password || host.hash || host.search || host.pathname !== '/') {
    throw new Error('服务器返回的 Workbench 地址不符合安全规则。');
  }
  const entry = new URL('/__ch/task-auth', host);
  entry.searchParams.set('ticket', ticket);
  return entry.href;
}

function readRecentConversation(key: string): string | null {
  try { return window.localStorage.getItem(key); } catch { return null; }
}

function writeRecentConversation(key: string, conversationID: string | null): void {
  try {
    if (conversationID) window.localStorage.setItem(key, conversationID);
    else window.localStorage.removeItem(key);
  } catch { /* the conversation remains usable for this page session */ }
}

export function mergeTaskAssistantMessage(items: AssistantDisplayMessage[], task: Task | undefined): AssistantDisplayMessage[] {
  const messages: AssistantDisplayMessage[] = items.map((message) => message.output_status
    ? { ...message, snapshotStatus: message.output_status } : message);
  const snapshot = task?.assistant_message;
  const k2Read = readK2TaskProjection(task);
  const currentK2Snapshot = k2Read.kind !== 'available' || (task?.current_revision !== undefined &&
    snapshot?.task_revision === task.current_revision);
  // K2 publication is represented by its durable conversation message; a Task snapshot is never a fallback final reply.
  if (k2Read.kind === 'invalid' || (k2Read.kind === 'available' && (snapshot?.status !== 'streaming'
    || !task || terminalTaskStatuses.has(task.status) || !currentK2Snapshot))) {
    return sortAssistantMessages(messages);
  }
  if ((task?.result_message_pending || task?.result_message_published) &&
    snapshot?.status !== 'streaming' && snapshot?.status !== 'interrupted') {
    return sortAssistantMessages(messages);
  }
  if (snapshot?.role === 'assistant') {
    const existingIndex = messages.findIndex((message) => message.id === snapshot.id);
    if (existingIndex >= 0) {
      const existing = messages[existingIndex];
      if (existing?.output_status === 'streaming' && existing.output_task_revision !== undefined &&
        existing.output_task_revision === snapshot.task_revision && snapshot.content.startsWith(existing.content)) {
        // A Task event can arrive after the conversation page was read. Keep
        // its sequence, but use the newer verified prefix for the same revision.
        messages[existingIndex] = {
          ...existing,
          content: snapshot.content,
          snapshotStatus: resolveTaskSnapshotStatus(task, snapshot.status),
        };
      } else if (existing) {
        // A persisted completion or interruption cannot be reverted by a stale snapshot.
        messages[existingIndex] = {
          ...existing,
          snapshotStatus: resolveTaskSnapshotStatus(task, existing.output_status ?? 'completed'),
        };
      }
    } else {
      const coveredByCombinedMessage = snapshot.task_revision !== undefined && snapshot.result_event_sequence !== undefined
        && messages.some((message) => message.role === 'assistant' && message.sources?.some((source) =>
          source.task_id === task?.id && snapshot.task_id === task?.id
          && source.task_revision === snapshot.task_revision && source.event_sequence === snapshot.result_event_sequence));
      if (coveredByCombinedMessage) return sortAssistantMessages(messages);
      const sequence = snapshot.sequence ?? messages.reduce((latest, message) => Math.max(latest, message.sequence), 0) + 1;
      messages.push({ ...snapshot, sequence, agent_acknowledged: false, snapshotStatus: resolveTaskSnapshotStatus(task, snapshot.status) });
    }
  }
  return sortAssistantMessages(messages);
}

// Older publishers serialized the receipt into a linked assistant message.
// Only project that known envelope; never rewrite ordinary/user/stream text.
function publicConversationMessage(message: ConversationMessage): ConversationMessage {
  const prefix = '结果摘要（主助手整理，不代表独立验收）：\n';
  const receipt = '\n\nTask 执行状态：completed\n服务端验收状态（当前修订）：\n- ';
  if (message.role !== 'assistant' || message.delivery_status !== 'applied' ||
      !message.sources?.length || !message.content.startsWith(prefix)) return message;
  const marker = message.content.lastIndexOf(receipt);
  if (marker <= prefix.length) return message;
  const tail = message.content.slice(marker + receipt.length);
  // A batch starts with the exact revision of one of its published sources.
  if (!message.sources.some((source) => {
    const key = `${source.task_id} r${source.task_revision}：`;
    return ['pending', 'PASS', 'PASS+NOTES', 'FAIL'].some((status) => tail.startsWith(key + status) &&
      ['', '\n', '（'].includes(tail.charAt(key.length + status.length)));
  })) return message;
  const warnings: string[] = [];
  const rows = tail.split('\n').map((row) => row.replace(/^- /u, ''));
  if (message.sources.some((source) => rows.some((row) =>
    row.startsWith(`${source.task_id} r${source.task_revision}：FAIL（`)))) {
    warnings.push('有检查未通过，可在任务工作项查看。');
  }
  // Preserve safety-critical warnings when projecting a saved legacy receipt.
  if (rows.some((row) => /^q[a-z0-9]+ r\d+ 其他操作账本：(?:[1-9]\d* 条待处理|\d+ 条待处理、[1-9]\d* 条未知待对账)/u.test(row) ||
      /^q[a-z0-9]+ r\d+ 审批#\d+ .+；操作回执：(?:未知|已派发，结果待确认|待处理|无执行回执；批准不代表执行成功)/u.test(row))) {
    warnings.push('有操作的结果尚未确认，不要视为已经生效。');
  }
  return { ...message, content: [message.content.slice(prefix.length, marker).trim(), ...warnings].join('\n\n') };
}

function mergeTaskAssistantMessages(items: ConversationMessage[], tasks: Task[]): AssistantDisplayMessage[] {
  const initial: AssistantDisplayMessage[] = items.map(publicConversationMessage).map((message) => message.output_status
    ? { ...message, snapshotStatus: message.output_status } : message);
  return tasks.reduce<AssistantDisplayMessage[]>((current, task) => mergeTaskAssistantMessage(current, task), initial);
}

const terminalTaskStatuses = new Set<Task['status']>(['completed', 'failed', 'cancelled']);
const terminalDeliveryWaitingReasons = new Set([
  'mcp_result_unknown', 'hub_action_unknown', 'tool_result_unknown', 'target_result_unknown', 'dsh_recovery_unresolved',
  'legacy_requirements_unresolved',
]);
const conversationReplyRefreshDelaysMs = [1_000, 1_000, 2_000, 4_000, 8_000, 15_000, 30_000, 60_000] as const;

type TaskReplyCandidate = Pick<ConversationMessage, 'id' | 'role' | 'sequence'> & {
  delivery_status?: ConversationMessage['delivery_status'];
  message_kind?: string;
  task_id?: ConversationMessage['task_id'];
  sources?: ConversationMessage['sources'];
  output_status?: ConversationMessage['output_status'];
  output_task_revision?: ConversationMessage['output_task_revision'];
  output_result_event_sequence?: ConversationMessage['output_result_event_sequence'];
};

function taskHasPendingRevision(task?: { current_revision?: number | null; desired_revision?: number | null } | null): boolean {
  return task?.current_revision != null && task.desired_revision != null && task.current_revision !== task.desired_revision;
}

function taskApprovalCardAnchorID(taskID: string, approvalID: string, version: number): string {
  return `task-approval-${encodeURIComponent(taskID)}-${encodeURIComponent(approvalID)}-${version}`;
}

function taskClarificationCardAnchorID(taskID: string, clarificationID: string, version: number): string {
  return `task-clarification-${encodeURIComponent(taskID)}-${encodeURIComponent(clarificationID)}-${version}`;
}

function taskValidationStateText(task: Pick<Task, 'current_revision' | 'desired_revision' | 'validation'>): string {
  if (!Number.isSafeInteger(task.current_revision) || taskHasPendingRevision(task)) return '当前修订待确认';
  switch (task.validation?.state) {
    case 'PASS': return '通过';
    case 'PASS+NOTES': return '通过，有说明';
    case 'FAIL': return '未通过';
    case 'pending': return '待验证';
    default: return '未记录';
  }
}

function isTaskStartPlanMessage(message: { role: string; message_kind?: string }): boolean {
  return message.message_kind === 'task_start_plan';
}

function isTaskProgressMessage(message: { role: string; message_kind?: string }): boolean {
  return message.role === 'assistant' && message.message_kind === 'task_progress';
}

function isAppliedTaskReplyMessage(
  message: TaskReplyCandidate,
  taskID: string,
  afterSequence: number,
  assistantMessage?: Task['assistant_message'],
  currentRevision?: Task['current_revision'],
  formalOutcome?: Task['outcome'],
): boolean {
  if (message.role !== 'assistant' || message.delivery_status !== 'applied' || isTaskStartPlanMessage(message) ||
      isTaskProgressMessage(message) || message.sequence <= afterSequence) return false;
  // The server also marks persisted stream fragments as applied. They are
  // history, not the terminal delivery, even when the revision matches.
  if (message.output_status === 'streaming' || message.output_status === 'interrupted') return false;
  const formalOutcomeBindsMessage = formalOutcome?.version === 1 && formalOutcome.state === 'published' &&
    (formalOutcome.kind === 'stage' || formalOutcome.kind === 'final') && Number.isSafeInteger(currentRevision) &&
    formalOutcome.task_revision === currentRevision && formalOutcome.message_id === message.id;
  const relatedToTask = message.task_id === taskID || message.sources?.some((source) => source.task_id === taskID) === true ||
    formalOutcomeBindsMessage;
  if (!relatedToTask) return false;
  const sources = message.sources?.filter((source) => source.task_id === taskID) ?? [];
  const directRevision = message.task_id === taskID ? message.output_task_revision : undefined;
  const directRevisionKnown = Number.isSafeInteger(directRevision);
  const snapshotRevision = assistantMessage?.task_revision;
  const snapshotIsCurrent = !Number.isSafeInteger(currentRevision) || snapshotRevision === currentRevision;
  const revision = Number.isSafeInteger(currentRevision) ? currentRevision : snapshotRevision;
  if (formalOutcome) {
    return formalOutcomeBindsMessage;
  }
  const resultEventSequence = snapshotIsCurrent ? assistantMessage?.result_event_sequence : undefined;
  if (Number.isSafeInteger(revision)) {
    // A late structured result from an earlier revision must not end the refresh
    // or hide the current failure explanation, even before its snapshot arrives.
    const bySource = sources.some((source) => source.task_revision === revision &&
      (!Number.isSafeInteger(resultEventSequence) || source.event_sequence === resultEventSequence));
    const byOutput = directRevision === revision &&
      (!Number.isSafeInteger(resultEventSequence) || message.output_result_event_sequence === resultEventSequence);
    if (sources.length || directRevisionKnown) return bySource || byOutput;
    if (Number.isSafeInteger(resultEventSequence)) {
      return snapshotIsCurrent && assistantMessage?.id === message.id;
    }
    if (!snapshotIsCurrent && assistantMessage?.id === message.id) return false;
  }
  return true;
}

type ConversationFileItem =
  | { kind: 'attachment'; key: string; attachmentID: string; messageID: string; index: number; createdAt: string }
  | { kind: 'artifact'; key: string; taskID: string; taskTitle: string; revisionLabel: string; artifact: TaskArtifact };
// Keep the live feed bounded while multiplexing active Task cursors onto one SSE connection.
const maxTaskEventStreams = 8;
function resolveTaskSnapshotStatus(task: Task | undefined, status: AssistantDisplayMessage['snapshotStatus']): AssistantDisplayMessage['snapshotStatus'] {
  if (status === 'streaming' && task && terminalTaskStatuses.has(task.status)) {
    return task.status === 'completed' ? 'completed' : 'interrupted';
  }
  return status;
}

function latestConversationClientMessageID(messages: ConversationMessage[] | undefined): string | undefined {
  return messages?.reduce<ConversationMessage | undefined>((latest, current) => {
    if (current.role !== 'user' || !current.client_message_id) return latest;
    return !latest || current.sequence > latest.sequence ? current : latest;
  }, undefined)?.client_message_id;
}

function isResourceNoLongerAccessible(error: unknown): boolean {
  return error instanceof ApiError && [401, 403, 404].includes(error.status);
}

const taskEventTypes = [
  'task.status', 'task.step', 'task.operation', 'task.message', 'task.batch_item',
  'task.artifact', 'task.waiting_user', 'task.wait', 'task.response', 'task.result', 'task.plan', 'task.priority', 'task.snapshot_required',
] as const;

function stepTitle(step: Task['steps'][number]): string {
  return stepPresentationTitle(step.title);
}

function taskStepStatusText(status: string): string {
  switch (status) {
    case 'queued': return '等待执行';
    case 'running': return '进行中';
    case 'waiting_user': return '等待用户';
    case 'succeeded': return '已完成';
    case 'failed': return '失败';
    case 'cancelled': return '已取消';
    default: return '状态待确认';
  }
}

const taskStepOutputMaxBytes = 64 * 1024;
const taskStepOutputPageMaxBytes = 2 * 1024 * 1024;
const taskStepOutputPreviewCharacters = 2_000;

function safeTaskStepOutput(value: unknown): { value: string; truncated: boolean } | null {
  if (typeof value !== 'string') return null;
  const redacted = safeTaskActivityText(value, taskStepOutputMaxBytes);
  let bytes = 0;
  let bounded = '';
  let byteTruncated = false;
  for (const character of redacted.value) {
    const point = character.codePointAt(0) ?? 0;
    const characterBytes = point <= 0x7f ? 1 : point <= 0x7ff ? 2 : point <= 0xffff ? 3 : 4;
    if (bytes + characterBytes > taskStepOutputMaxBytes) {
      byteTruncated = true;
      break;
    }
    bounded += character;
    bytes += characterBytes;
  }
  return { value: bounded, truncated: redacted.truncated || byteTruncated };
}

type TaskStepOutputReadState =
  | { status: 'idle' }
  | { status: 'loading'; receivedBytes: number; totalBytes: number | null }
  | { status: 'complete'; value: string; totalBytes: number; sourceBytes: number }
  | { status: 'not_available' }
  | { status: 'source_truncated' }
  | { status: 'capacity_truncated' }
  | { status: 'not_recorded' }
  | { status: 'failed' }
  | { status: 'error' };

function TaskStepOutput({ label, value, stream, canReadFullOutput, taskID, stepID, actorID, serviceInstanceID,
  taskRevision, onAccessRevoked, clientTruncated, truncated, runtimeTruncated, detailTruncated, omittedBytes }: {
  label: string;
  value: string;
  stream: TaskStepOutputStream;
  canReadFullOutput: boolean;
  taskID: string;
  stepID: string;
  actorID: string;
  serviceInstanceID: string;
  taskRevision: number | null;
  onAccessRevoked: () => void;
  clientTruncated: boolean;
  truncated: boolean;
  runtimeTruncated: boolean;
  detailTruncated: boolean;
  omittedBytes: number | null;
}) {
  const [readState, setReadState] = useState<TaskStepOutputReadState>({ status: 'idle' });
  const readGeneration = useRef(0);
  const requestController = useRef<AbortController | null>(null);
  const authorizationCheckController = useRef<AbortController | null>(null);
  const pagesBuffer = useRef<string[]>([]);
  let preview = '';
  let previewCharacters = 0;
  let hasMore = false;
  for (const character of value) {
    if (previewCharacters >= taskStepOutputPreviewCharacters) {
      hasMore = true;
      break;
    }
    preview += character;
    previewCharacters += 1;
  }

  const discardRead = () => {
    readGeneration.current += 1;
    requestController.current?.abort();
    requestController.current = null;
    authorizationCheckController.current?.abort();
    authorizationCheckController.current = null;
    pagesBuffer.current = [];
    setReadState((current) => current.status === 'complete' || current.status === 'loading' ? { status: 'idle' } : current);
  };

  useEffect(() => () => {
    readGeneration.current += 1;
    requestController.current?.abort();
    requestController.current = null;
    authorizationCheckController.current?.abort();
    authorizationCheckController.current = null;
    pagesBuffer.current = [];
  }, []);

  const readFullOutput = async () => {
    requestController.current?.abort();
    const controller = new AbortController();
    requestController.current = controller;
    const generation = ++readGeneration.current;
    let offset = 0;
    let expectedTotalBytes: number | null = null;
    let expectedSourceBytes: number | null = null;
    let receivedBytes = 0;
    pagesBuffer.current = [];
    setReadState({ status: 'loading', receivedBytes, totalBytes: null });
    try {
      for (let pageNumber = 0; pageNumber < taskStepOutputPageMaxBytes / (16 * 1024); pageNumber += 1) {
        const page = await portalApi.taskStepOutputPage(taskID, stepID, stream, offset, actorID, serviceInstanceID, controller.signal);
        if (controller.signal.aborted || generation !== readGeneration.current) return;
        if (page.state !== 'complete') {
          pagesBuffer.current = [];
          setReadState({ status: page.state });
          return;
        }
        if (page.offset !== offset || (expectedTotalBytes !== null && page.total_bytes !== expectedTotalBytes) ||
          (expectedSourceBytes !== null && page.source_bytes !== expectedSourceBytes) || page.complete !== true) {
          throw new Error('输出分页与前页不一致。');
        }
        expectedTotalBytes ??= page.total_bytes;
        expectedSourceBytes ??= page.source_bytes;
        const pageBytes = new TextEncoder().encode(page.data).byteLength;
        receivedBytes += pageBytes;
        if (receivedBytes > taskStepOutputPageMaxBytes || receivedBytes > expectedTotalBytes || page.next_offset !== receivedBytes) {
          throw new Error('输出分页超出已确认范围。');
        }
        pagesBuffer.current.push(page.data);
        offset = page.next_offset;
        setReadState({ status: 'loading', receivedBytes, totalBytes: expectedTotalBytes });
        if (page.eof) {
          if (!page.complete || offset !== expectedTotalBytes || receivedBytes !== expectedTotalBytes) {
            throw new Error('输出分页尚未完整结束。');
          }
          const completeText = safeTaskActivityText(pagesBuffer.current.join(''), taskStepOutputPageMaxBytes);
          if (completeText.truncated) throw new Error('输出内容超过客户端显示上限。');
          pagesBuffer.current = [];
          setReadState({ status: 'complete', value: completeText.value, totalBytes: expectedTotalBytes,
            sourceBytes: expectedSourceBytes ?? 0 });
          return;
        }
      }
      throw new Error('输出分页数量超过客户端安全上限。');
    } catch (error) {
      if (controller.signal.aborted || generation !== readGeneration.current) return;
      pagesBuffer.current = [];
      if (error instanceof ApiError && error.status === 404) {
        try {
          const latest = await portalApi.taskStepDetail(taskID, stepID, controller.signal) as TaskStepDetailWithExecution;
          if (controller.signal.aborted || generation !== readGeneration.current) return;
          if (latest.task_id !== taskID || latest.step_id !== stepID || latest.detail_state !== 'available') {
            onAccessRevoked();
            return;
          }
        } catch (detailError) {
          if (controller.signal.aborted || generation !== readGeneration.current) return;
          if (detailError instanceof ApiError && [401, 403, 404].includes(detailError.status)) {
            onAccessRevoked();
            return;
          }
        }
        if (controller.signal.aborted || generation !== readGeneration.current) return;
        setReadState({ status: 'not_available' });
      } else setReadState({ status: 'error' });
    } finally {
      if (requestController.current === controller) requestController.current = null;
    }
  };

  const handleToggle = (event: SyntheticEvent<HTMLDetailsElement>) => {
    if (!event.currentTarget.open) {
      discardRead();
      return;
    }
    if (canReadFullOutput) void readFullOutput();
  };

  useEffect(() => {
    if (readState.status !== 'complete') return;
    let disposed = false;
    let activeController: AbortController | null = null;
    const verifyAccess = async () => {
      activeController?.abort();
      const controller = new AbortController();
      activeController = controller;
      authorizationCheckController.current = controller;
      try {
        const latest = await portalApi.taskStepDetail(taskID, stepID, controller.signal) as TaskStepDetailWithExecution;
        if (disposed || controller.signal.aborted) return;
        if (latest.task_id !== taskID || latest.step_id !== stepID || latest.detail_state !== 'available') onAccessRevoked();
      } catch (error) {
        if (!disposed && !controller.signal.aborted && error instanceof ApiError && [401, 403, 404].includes(error.status)) {
          onAccessRevoked();
        }
      } finally {
        if (authorizationCheckController.current === controller) authorizationCheckController.current = null;
        if (activeController === controller) activeController = null;
      }
    };
    const interval = window.setInterval(() => { void verifyAccess(); }, 30_000);
    return () => {
      disposed = true;
      window.clearInterval(interval);
      activeController?.abort();
      if (authorizationCheckController.current === activeController) authorizationCheckController.current = null;
    };
  }, [onAccessRevoked, readState.status, stepID, taskID, taskRevision]);

  const displayFullOutput = readState.status === 'complete';
  return <div className="task-step-output">
    {displayFullOutput
      ? <p><strong>{label}</strong> 已完整读取并保存（脱敏后 {readState.totalBytes} 字节）。</p>
      : <p><strong>{label}</strong> {value ? preview : '（无输出）'}{hasMore ? '…' : ''}</p>}
    {!displayFullOutput && clientTruncated && <p role="status">已记录的{label}超过客户端 64 KiB 显示上限，本页内容已截断。</p>}
    {!displayFullOutput && runtimeTruncated && <p role="status">执行源头的{label}已截断，后续输出没有进入任务结果。</p>}
    {!displayFullOutput && detailTruncated && <p role="status">已记录的{label}详情受服务端保存上限限制，无法查看更长记录{omittedBytes === null ? '。' : `，省略 ${omittedBytes} 字节。`}</p>}
    {!displayFullOutput && truncated && !runtimeTruncated && !detailTruncated && <p role="status">旧版记录标记了{label}截断，但没有说明发生在执行源头还是详情保存阶段。</p>}
    {(hasMore || canReadFullOutput) && <details onToggle={handleToggle}>
      <summary>查看完整已记录输出</summary>
      {readState.status === 'complete' ? <pre>{readState.value || '（无输出）'}</pre> : <>
        {readState.status === 'idle' && !canReadFullOutput && <pre>{value}</pre>}
        {readState.status === 'loading' && <p role="status">正在读取完整{label}{readState.totalBytes === null
          ? '…' : `：${readState.receivedBytes} / ${readState.totalBytes} 字节`}</p>}
        {readState.status === 'not_available' && <p role="status">完整输出未记录或无法访问。</p>}
        {readState.status === 'source_truncated' && <p role="status">执行源头输出未完整结束，无法显示完整输出。</p>}
        {readState.status === 'capacity_truncated' && <p role="status">完整输出超过保存容量，服务端未返回部分内容。</p>}
        {readState.status === 'not_recorded' && <p role="status">完整输出未记录或已过期。</p>}
        {(readState.status === 'failed' || readState.status === 'error') && <p role="alert">完整输出保存或读取失败，请重试。</p>}
        {(readState.status === 'failed' || readState.status === 'error') && <button type="button" className="button button-small button-secondary"
          onClick={() => void readFullOutput()}>重试读取完整输出</button>}
        {canReadFullOutput && readState.status === 'idle' && <p role="status">展开后读取完整输出。</p>}
        {canReadFullOutput && value && <pre>{value}</pre>}
      </>}
    </details>}
  </div>;
}

function conversationToolActivity(message: Pick<ConversationMessage, 'role' | 'tool_activity'>): { tool: 'web_search' | 'web_read'; status: string } | null {
  if (message.role !== 'user') return null;
  const activity: unknown = message.tool_activity;
  if (!activity || typeof activity !== 'object' || Array.isArray(activity)) return null;
  const { tool, status } = activity as Record<string, unknown>;
  if ((tool !== 'web_search' && tool !== 'web_read') || typeof status !== 'string' ||
      !['queued', 'running', 'waiting_user', 'succeeded', 'failed', 'unknown', 'cancelled'].includes(status)) return null;
  return { tool, status };
}

function stepPresentationTitle(title: string): string {
  const mcpPrefix = 'Run cloud dsh MCP tool: ';
  const prefix = ['Run cloud dsh tool: ', mcpPrefix, 'Run Hostless Workspace tool: ']
    .find((value) => title.startsWith(value));
  if (!prefix) return title;
  const name = title.slice(prefix.length);
  if (name === 'morde_web_search' || name === 'searxng_web_search') return '搜索网页';
  if (name === 'morde_web_read' || name === 'web_url_read') return '读取网页';
  if (name === 'morde_workspace_list') return '查看电脑文件';
  if (name === 'morde_workspace_read') return '读取电脑文件';
  if (name === 'morde_workspace_search') return '搜索工作区文件';
  if (name === 'morde_workspace_write') return '保存电脑文件';
  if (['read_file', 'file_read', 'workspace_read_file'].includes(name)) return '读取电脑文件';
  if (['write_file', 'file_write', 'workspace_write_file'].includes(name)) return '保存电脑文件';
  if (['list_files', 'file_list', 'workspace_list_files'].includes(name)) return '查看电脑文件';
  if (['delete_file', 'file_delete', 'workspace_delete_file'].includes(name)) return '删除电脑文件';
  if (prefix === mcpPrefix) return '使用 MCP 工具';
  if (name.startsWith('browser_')) return '操作浏览器';
  if (name.startsWith('desktop_')) return '操作云端电脑';
  if (name.startsWith('file_')) return '处理文件';
  if (name === 'shell_exec') return '运行命令';
  return '使用工具';
}

function stepDetailToolName(step: TaskStep, fallback?: string | null): string | undefined {
  const title = taskActivityStepTitle(step);
  if (title !== '使用工具' || step.detail_state === 'restricted' || step.tool_name) return title;
  return taskToolNameLabel(fallback) ?? title;
}

function stepDetailObject(step: TaskStep, object: string | null): string | null {
  if (object === null || !step.title.startsWith('Run cloud dsh MCP tool: ') || !object.startsWith('morde_mcp_')) return object;
  return 'MCP 连接器';
}

type TaskAgent = NonNullable<Task['agents']>[number];
type TaskAgentActivityGroup = { title: string; agentID: string | null; isMain: boolean; currentActivity: string | null; steps: TaskStep[] };
type TaskAgentActivityItem = { kind: 'step'; step: TaskStep }
  | { kind: 'record'; record: TaskActivityRecord };

const taskActivityHistoryPageLimit = 32;
const taskActivityAfterPageLimit = 16;
const taskActivityPollIntervalMs = 10_000;

function activityPageWatermarkDoesNotRegress(previous: TaskActivityPage, next: TaskActivityPage): boolean {
  const previousWatermarks = new Map(previous.watermarks.map((item) => [item.source, item.sequence]));
  return next.watermarks.every((item) => previousWatermarks.has(item.source) &&
    (previousWatermarks.get(item.source) ?? -1) >= item.sequence);
}

function taskActivityTypeLabel(type: string): string {
  switch (type) {
    case 'plan': return '计划';
    case 'reasoning': case 'reasoning_text': case 'reasoning_summary': case 'thinking': return '思考';
    case 'assistant': case 'assistant_message': case 'conversation': case 'delegation': case 'delegated': case 'result': case 'return':
      return '对话';
    case 'tool': case 'tool_call': return '工具';
    default: return '工作项';
  }
}

function taskActivityRecordTitle(type: string): string {
  switch (type) {
    case 'assistant_message': case 'assistant': case 'conversation': return '对话';
    case 'plan': return '任务计划';
    case 'reasoning': case 'reasoning_text': case 'reasoning_summary': case 'thinking': return '分析任务';
    case 'delegation': case 'delegated': return '协作任务';
    case 'result': case 'return': return '协作结果';
    case 'tool': case 'tool_call': return '使用工具';
    default: return '工作项';
  }
}

function taskActivityRecordContentIsUserFacing(record: TaskActivityRecord): boolean {
  return (record.type === 'assistant_message' || record.type === 'return') &&
    ['succeeded', 'completed', 'complete', 'recorded'].includes(record.status) &&
    ['available', 'complete', 'partial', 'truncated'].includes(record.content_state);
}

function taskActivityStatusPresentation(record: TaskActivityRecord): { label: string; style: string } {
  if (['delegation', 'delegated'].includes(record.type) && !['restricted', 'expired'].includes(record.content_state)) {
    return record.status === 'failed' ? { label: '委派失败', style: 'failed' } : { label: '已委派', style: 'delegated' };
  }
  if (record.type === 'return' && taskActivityRecordContentIsUserFacing(record)) return { label: '已回传', style: 'returned' };
  switch (record.content_state) {
    case 'not_recorded': case 'unrecorded': return { label: '未记录', style: 'unknown' };
    case 'truncated': case 'partial': return { label: '已记录部分', style: 'unknown' };
    case 'expired': return { label: '已过期', style: 'unknown' };
    case 'restricted': return { label: '受限', style: 'unknown' };
    case 'unavailable': case 'failed': return { label: '读取失败', style: 'failed' };
  }
  switch (record.status) {
    case 'running': case 'started': case 'processing': return { label: '进行中', style: 'running' };
    case 'delegated': return { label: '已委派', style: 'delegated' };
    case 'succeeded': case 'completed': case 'complete': case 'recorded': return { label: '已记录', style: 'succeeded' };
    case 'failed': return { label: '失败', style: 'failed' };
    case 'pending': case 'unknown': case 'unconfirmed': return { label: '结果待核对', style: 'unknown' };
    default: return { label: '状态待确认', style: 'unknown' };
  }
}

function taskActivityContentStateText(state: string): string {
  switch (state) {
    case 'available': case 'complete': return '已记录';
    case 'partial': case 'truncated': return '只保存了部分内容';
    case 'not_recorded': case 'unrecorded': return '内容未记录';
    case 'expired': return '记录已过期';
    case 'restricted': return '当前权限不允许查看';
    case 'unavailable': case 'failed': return '记录暂时无法读取';
    default: return '记录状态待确认';
  }
}

function taskActivityCompletenessText(value: string): string {
  switch (value) {
    case 'complete': return '内容完整';
    case 'partial': return '已保存部分内容';
    case 'truncated': return '内容已截断';
    case 'not_recorded': return '内容未记录';
    case 'expired': return '记录已过期';
    case 'restricted': return '内容受权限限制';
    case 'failed': case 'unavailable': return '读取失败';
    default: return '记录暂不完整';
  }
}

type TaskActivityIncrement = { items: TaskActivityRecord[]; hasMore: boolean };

function taskActivityRecordIsOlder(candidate: TaskActivityRecord, current: TaskActivityRecord): boolean {
  if (current.task_version === null) return false;
  return candidate.task_version === null || candidate.task_version < current.task_version;
}

function mergeTaskActivityRecord(records: Map<string, TaskActivityRecord>, incoming: TaskActivityRecord): void {
  const current = records.get(incoming.id);
  if (!current || !taskActivityRecordIsOlder(incoming, current)) records.set(incoming.id, incoming);
}
const emptyTaskActivityPages: TaskActivityPage[] = [];

const taskMarks = {
  success: { icon: 'checkCircle', label: '成功完成' },
  failed: { icon: 'crossCircle', label: '失败' },
  pending: { icon: 'clock', label: '待处理' },
} as const;
type TaskMark = keyof typeof taskMarks;

function workItemMark(status: string): TaskMark {
  if (status === 'succeeded' || status === 'returned') return 'success';
  if (status === 'failed' || status === 'cancelled') return 'failed';
  return 'pending';
}

function TaskStatusIcon({ state, label, hint = label, id }: { state: TaskMark; label: string; hint?: string; id?: string }) {
  return <span className={'task-status-icon is-' + state} id={id} role="img" aria-label={label} title={hint}>
    <MordeIcon name={taskMarks[state].icon} />
  </span>;
}

function TaskRunIndicator({ status, hint }: { status: string; hint: string }) {
  const running = taskActivityIsExecuting(status);
  return <span className={'task-run-indicator ' + (running ? 'is-running' : 'is-stopped')}
    role="img" aria-label={running ? '运行中' : '未运行'} title={hint}>
    <svg viewBox="0 0 24 24" aria-hidden="true" focusable="false">
      <circle className="task-run-track" cx="12" cy="12" r="8" />
      <g className="task-run-orbit"><path d="M12 4a8 8 0 0 1 7.3 4.7" /><circle cx="12" cy="4" r="1.5" /></g>
      <circle className="task-run-center" cx="12" cy="12" r="2" />
    </svg>
  </span>;
}

function TaskItemHeading({ title, label, children }: { title: string; label: string; children?: ReactNode }) {
  return <header className="task-item-heading">
    <h3 className="task-item-title" tabIndex={-1} aria-description={label}>{title}</h3>
    {children && <div className="task-item-meta">{children}</div>}
  </header>;
}

function TaskWorkRow({ taskID, recordID, kind, title, summary, state, label, onOpen }: {
  taskID: string; recordID: string; kind: 'step' | 'activity'; title: string; summary: string;
  state: { label: string; style: string }; label: string; onOpen?: (origin: HTMLButtonElement) => void;
}) {
  const id = 'task-work-' + taskID + '-' + kind + '-' + recordID;
  const attrs = { id, className: 'task-activity-step-button task-work-item',
    'data-task-step-id': kind === 'step' ? recordID : undefined,
    'data-task-activity-id': kind === 'activity' ? recordID : undefined };
  const stateID = id + '-state';
  const content = <>
    <TaskStatusIcon state={workItemMark(state.style)} label={state.label} id={stateID} />
    <span className="task-work-copy"><strong>{title}</strong>{summary && <small>{summary}</small>}</span>
    {state.style !== 'succeeded' && <span className="task-work-status" aria-hidden="true">{state.label}</span>}
    {onOpen && <span className="task-work-arrow"><MordeIcon name="chevronRight" /></span>}
  </>;
  return onOpen ? <button {...attrs} type="button" aria-label={label} aria-describedby={stateID}
    onClick={event => onOpen(event.currentTarget)}>{content}</button> : <div {...attrs}>{content}</div>;
}

type TaskActivityContext = {
  task: Task;
  actorID: string;
  serviceInstanceID: string;
  conversationID: string;
  eventConnected: boolean;
};
type TaskActivityGroupProps = TaskActivityContext & {
  group: TaskAgentActivityGroup;
  onOpenRecord: (taskID: string, record: TaskActivityRecord, origin: HTMLButtonElement) => void;
  renderStep: (step: TaskStep) => ReactNode;
};

function useTaskActivitySource({ task, actorID, serviceInstanceID, conversationID, eventConnected }: TaskActivityContext, agentID: string | null) {
  const queryClient = useQueryClient();
  const canQuery = Boolean(actorID && serviceInstanceID && conversationID);
  const queryScope: TaskActivityScope = agentID ? { agentID } : { scope: 'unassigned' };
  const scopeKey = agentID ? `agent:${agentID}` : 'unassigned';
  const historyKey = useMemo(() => ['task-activity', actorID, serviceInstanceID, conversationID, task.id, scopeKey] as const,
    [actorID, conversationID, scopeKey, serviceInstanceID, task.id]);
  const updatesKey = useMemo(() => ['task-activity-after', actorID, serviceInstanceID, conversationID, task.id, scopeKey] as const,
    [actorID, conversationID, scopeKey, serviceInstanceID, task.id]);
  const watermarkCursor = useRef<string | null>(null);
  const history = useInfiniteQuery({
    queryKey: historyKey,
    queryFn: ({ pageParam, signal }) => portalApi.taskActivityPage(task.id, queryScope,
      typeof pageParam === 'string' ? { cursor: pageParam } : {}, signal),
    initialPageParam: null as string | null,
    getNextPageParam: (lastPage, allPages, _lastPageParam, allPageParams) => {
      const next = lastPage.next_cursor;
      return next && allPages.length < taskActivityHistoryPageLimit && !allPageParams.includes(next) ? next : undefined;
    },
    enabled: canQuery,
    staleTime: 0,
    gcTime: 5 * 60_000,
    retry: false,
    refetchOnWindowFocus: false,
    structuralSharing: (previous: unknown, incoming: unknown) => {
      const previousData = previous as { pages: TaskActivityPage[] } | undefined;
      const nextData = incoming as { pages: TaskActivityPage[] };
      if (!previousData || nextData.pages.length !== previousData.pages.length || !previousData.pages[0] || !nextData.pages[0]) return nextData;
      return activityPageWatermarkDoesNotRegress(previousData.pages[0], nextData.pages[0]) ? previousData : nextData;
    },
  });
  const firstWatermarkCursor = history.data?.pages[0]?.watermark_cursor ?? null;

  const updates = useQuery({
    queryKey: updatesKey,
    queryFn: async ({ signal }): Promise<TaskActivityIncrement> => {
      const pages: TaskActivityPage[] = [];
      let cursor = watermarkCursor.current ?? firstWatermarkCursor;
      if (!cursor) {
        const latest = await portalApi.taskActivityPage(task.id, queryScope, {}, signal);
        pages.push(latest);
        cursor = latest.watermark_cursor;
        watermarkCursor.current = cursor;
        return { items: latest.items, hasMore: latest.has_more_after };
      }

      for (let pageNumber = 0; pageNumber < taskActivityAfterPageLimit; pageNumber += 1) {
        const page = await portalApi.taskActivityPage(task.id, queryScope, { afterCursor: cursor }, signal);
        pages.push(page);
        if (!page.has_more_after) {
          watermarkCursor.current = page.watermark_cursor ?? cursor;
          return { items: pages.flatMap((item) => item.items), hasMore: false };
        }
        const nextCursor = page.next_after_cursor;
        if (!nextCursor || nextCursor === cursor) throw new Error('任务活动增量游标无效。');
        cursor = nextCursor;
      }
      watermarkCursor.current = cursor;
      return { items: pages.flatMap((item) => item.items), hasMore: true };
    },
    enabled: canQuery && Boolean(history.data),
    staleTime: 0,
    gcTime: 5 * 60_000,
    retry: false,
    refetchOnWindowFocus: !eventConnected,
    refetchInterval: !eventConnected && taskActivityIsExecuting(task.status) ? taskActivityPollIntervalMs : false,
    refetchIntervalInBackground: false,
    structuralSharing: (previous: unknown, incoming: unknown) => {
      const previousData = previous as TaskActivityIncrement | undefined;
      const nextData = incoming as TaskActivityIncrement;
      if (!previousData) return nextData;
      const merged = new Map(previousData.items.map((item) => [item.id, item]));
      nextData.items.forEach((item) => mergeTaskActivityRecord(merged, item));
      return { items: Array.from(merged.values()).slice(-500), hasMore: nextData.hasMore };
    },
  });

  const wasExecuting = useRef(taskActivityIsExecuting(task.status));
  const refetchHistory = history.refetch;
  const refetchUpdates = updates.refetch;
  useEffect(() => {
    const isExecuting = taskActivityIsExecuting(task.status);
    if (wasExecuting.current && !isExecuting && canQuery) {
      void refetchHistory();
      void refetchUpdates();
    }
    wasExecuting.current = isExecuting;
  }, [canQuery, refetchHistory, refetchUpdates, task.status]);

  const historyPages = history.data?.pages ?? emptyTaskActivityPages;
  const revoked = isResourceNoLongerAccessible(history.error) || isResourceNoLongerAccessible(updates.error);
  const visibleRecords = useMemo(() => {
    if (revoked) return [];
    const records = new Map<string, TaskActivityRecord>();
    historyPages.forEach((page) => page.items.forEach((item) => mergeTaskActivityRecord(records, item)));
    updates.data?.items.forEach((item) => mergeTaskActivityRecord(records, item));
    const linkedToolStepIDs = new Set(task.steps.filter(step => step.kind === 'tool').map(step => step.id));
    return Array.from(records.values()).filter((item) =>
      !(item.step_id && linkedToolStepIDs.has(item.step_id) && ['tool', 'tool_call'].includes(item.type)));
  }, [historyPages, revoked, task.steps, updates.data?.items]);
  useEffect(() => {
    if (!revoked) return;
    void queryClient.cancelQueries({ queryKey: historyKey });
    void queryClient.cancelQueries({ queryKey: updatesKey });
    queryClient.removeQueries({ queryKey: historyKey });
    queryClient.removeQueries({ queryKey: updatesKey });
  }, [historyKey, queryClient, revoked, updatesKey]);

  return { visibleRecords, history, updates, revoked,
    loading: canQuery && (history.isPending || (Boolean(history.data) && updates.isPending)),
    atHistoryLimit: historyPages.length >= taskActivityHistoryPageLimit && Boolean(historyPages.at(-1)?.next_cursor) };
}

function MainTaskActivityGroup(props: TaskActivityGroupProps) {
  const unassigned = useTaskActivitySource(props, null);
  return <TaskActivityGroup {...props} unassigned={unassigned} />;
}

function TaskActivityGroup({ unassigned, ...props }: TaskActivityGroupProps & { unassigned?: ReturnType<typeof useTaskActivitySource> }) {
  const { task, group, onOpenRecord, renderStep } = props;
  const source = useTaskActivitySource(props, group.agentID);
  const sources = unassigned ? [source, unassigned] : [source];
  const assignedRecords = source.visibleRecords;
  const fallbackRecords = unassigned?.visibleRecords;
  const visibleRecords = useMemo(() => {
    if (!fallbackRecords?.length) return assignedRecords;
    const records = new Map(assignedRecords.map(record => [record.id, record]));
    fallbackRecords.forEach(record => mergeTaskActivityRecord(records, record));
    return Array.from(records.values());
  }, [assignedRecords, fallbackRecords]);
  const sourceName = assignedRecords.find(item => item.display_name && item.agent_id === group.agentID)?.display_name ?? group.title;
  const childNumber = /^SUBAGENT ([\d.]+)$/u.exec(sourceName)?.[1];
  const groupTitle = group.isMain ? '主助手' : childNumber ? `协作助手 ${childNumber}` : '协作助手';

  const readable = sources.filter(item => !item.revoked);
  const revoked = readable.length !== sources.length;
  const historyErrors = readable.filter(item => item.history.isError);
  const retryable = historyErrors.filter(item => !isTransientNetworkError(item.history.error));
  const updatesFailed = readable.some(item => item.updates.isError);
  const earlier = readable.filter(item => item.history.hasNextPage);
  const fetchingEarlier = earlier.some(item => item.history.isFetchingNextPage);
  const catchingUp = readable.some(item => item.updates.data?.hasMore);
  const loadingRecords = readable.some(item => item.loading);
  if (!group.steps.length && !group.currentActivity && !visibleRecords.length && !earlier.length && !catchingUp &&
    !loadingRecords && !revoked && !historyErrors.length && !updatesFailed) return null;
  return <section className="task-agent-group">
    <h4><strong>{groupTitle}</strong><span aria-hidden="true" /></h4>
    {group.currentActivity && <p className="muted task-agent-current-activity" role="status">{group.currentActivity}</p>}
    <ol className="task-work-timeline" aria-label={groupTitle + '的工作项'}>
      {taskAgentActivityItems(group.steps, visibleRecords).map(item => {
        if (item.kind === 'step') return <li key={'step:' + item.step.id}>{renderStep(item.step)}</li>;
        const record = item.record;
        const readable = taskActivityRecordContentIsUserFacing(record);
        const preview = readable && record.preview ? safeTaskActivityText(record.preview, 160).value.replace(/\*\*([^*]+)\*\*/gu, '$1') : '';
        const title = taskActivityRecordTitle(record.type);
        const state = taskActivityStatusPresentation(record);
        const typeLabel = taskActivityTypeLabel(record.type);
        const label = title === '对话' ? '查看对话工作项' : '查看' + typeLabel + '工作项：' + title;
        return <li key={'record:' + record.id}><TaskWorkRow taskID={task.id} recordID={record.id} kind="activity"
          title={title} summary={preview} state={state} label={label}
          onOpen={readable ? origin => onOpenRecord(task.id, record, origin) : undefined} /></li>;
      })}
    </ol>
    {loadingRecords && <p className="muted" role="status">正在读取已提交的 Agent 记录…</p>}
    {revoked && <p className="task-step-detail-message" role="status">部分过程记录已超出当前账号的查看权限。</p>}
    {historyErrors.length > 0 && <p className="task-step-detail-message" role={retryable.length ? 'alert' : 'status'}>
      Agent 过程记录暂不可用。{retryable.length > 0 && <button type="button" className="button button-small button-secondary"
        onClick={() => retryable.forEach(item => void item.history.refetch())}>重试</button>}
    </p>}
    {updatesFailed && <p className="task-step-detail-message" role="status">新增过程记录暂不可用，显示最近一次已确认内容。</p>}
    {earlier.length > 0 && <button type="button" className="button button-small button-secondary task-activity-load-more"
      disabled={fetchingEarlier} onClick={() => earlier.forEach(item => void item.history.fetchNextPage())}>
      {fetchingEarlier ? '正在读取…' : '读取更早记录'}
    </button>}
    {readable.some(item => item.atHistoryLimit) &&
      <p className="muted" role="status">已达到本次过程记录读取页数上限。</p>}
    {catchingUp && <p className="muted" role="status">正在补读已提交的过程记录…</p>}
  </section>;
}

function TaskActivityRecordDetails({ taskID, record, actorID, serviceInstanceID, conversationID, isMainAssistantMessage }: {
  taskID: string;
  record: TaskActivityRecord;
  actorID: string;
  serviceInstanceID: string;
  conversationID: string;
  isMainAssistantMessage: boolean;
}) {
  const queryClient = useQueryClient();
  const canShowContent = taskActivityRecordContentIsUserFacing(record);
  const queryKey = useMemo(() => ['task-activity-content', actorID, serviceInstanceID, conversationID, taskID, record.id] as const,
    [actorID, conversationID, record.id, serviceInstanceID, taskID]);
  const detail = useInfiniteQuery({
    queryKey,
    queryFn: ({ pageParam, signal }) => portalApi.taskActivityContentPage(taskID, record.id,
      typeof pageParam === 'string' ? pageParam : undefined, signal),
    initialPageParam: null as string | null,
    getNextPageParam: (lastPage, allPages, _lastPageParam, allPageParams) => {
      const next = lastPage.next_cursor;
      return next && allPages.length < taskActivityHistoryPageLimit && !allPageParams.includes(next) ? next : undefined;
    },
    enabled: Boolean(actorID && serviceInstanceID && conversationID) && canShowContent,
    retry: false,
    gcTime: 0,
  });
  const inaccessible = isResourceNoLongerAccessible(detail.error);
  useEffect(() => {
    if (!inaccessible) return;
    void queryClient.cancelQueries({ queryKey, exact: true });
    queryClient.removeQueries({ queryKey, exact: true });
  }, [detail.error, inaccessible, queryClient, queryKey]);
  const pages = detail.data?.pages ?? [];
  const sourceMatches = pages.length > 0 && pages.every((page) => page.id === record.id &&
    ['agent_checkpoint', 'dsh_checkpoint'].includes(page.source));
  const content = pages.flatMap((page) => typeof page.content === 'string' ? [page.content] : []).join('');
  const hasContent = pages.some((page) => typeof page.content === 'string');
  const completeness = pages[0]?.completeness ?? record.content_state;
  const detailUnavailable = inaccessible;
  const state = taskActivityStatusPresentation(record);
  const recordContent = safeTaskActivityText(content, 1_048_576);
  const recordMessage = !canShowContent ? <p className="task-step-detail-message" role="status">{record.content_state === 'not_recorded'
    ? '内容未记录' : '这项工作暂没有可展示的内容。'}</p>
    : detailUnavailable ? <p className="task-step-detail-message" role="status">当前账号已不能读取此记录。</p>
    : detail.isPending && !detail.data ? <p className="task-step-detail-message" role="status">正在读取已提交记录…</p>
      : detail.isError && !detail.data ? <p className="task-step-detail-message" role="alert">记录详情暂不可用。
        <button type="button" className="button button-small button-secondary" onClick={() => void detail.refetch()}>重试</button></p>
        : !sourceMatches ? <p className="task-step-detail-message" role="status">记录来源暂无法确认。</p> : <>
          {hasContent ? isMainAssistantMessage ? <ChatMarkdown content={recordContent.value} /> : <pre>{recordContent.value}</pre>
            : <p className="task-step-detail-message" role="status">{taskActivityContentStateText(completeness)}</p>}
          {recordContent.truncated && <p className="task-step-detail-message" role="status">此消息过长，超过当前显示上限的部分已省略。</p>}
          {detail.isError && <p className="task-step-detail-message" role="status">后续内容暂不可用，已保留当前已读取部分。
            <button type="button" className="button button-small button-secondary" onClick={() => void detail.refetch()}>重试</button></p>}
        </>;
  return <section className={`task-step-detail${isMainAssistantMessage ? ' task-agent-message-detail' : ''}`} aria-label="Agent 记录详情">
    <TaskItemHeading title={taskActivityRecordTitle(record.type)} label={state.label}>
      {state.style !== 'succeeded' && state.label}
    </TaskItemHeading>
    {recordMessage}
    {!detailUnavailable && sourceMatches && ['truncated', 'partial'].includes(completeness) &&
      <p className="task-step-detail-message">{taskActivityCompletenessText(completeness)}</p>}
    {!detailUnavailable && sourceMatches && detail.hasNextPage && <button type="button" className="button button-small button-secondary task-activity-load-more"
      disabled={detail.isFetchingNextPage} onClick={() => void detail.fetchNextPage()}>
      {detail.isFetchingNextPage ? '正在读取…' : '读取更多内容'}
    </button>}
    {!detailUnavailable && pages.length >= taskActivityHistoryPageLimit && pages.at(-1)?.next_cursor &&
      <p className="muted" role="status">已达到本次记录详情读取页数上限。</p>}
  </section>;
}

function taskAgentCurrentActivity(agent: TaskAgent): string | null {
  if (!agent.activity_phase || !agent.activity_state) return null;
  const phaseLabels = { model: '思考', tool: '工具操作', subagent: '协作任务', checkpoint: '保存进度' } as const;
  const phaseLabel = phaseLabels[agent.activity_phase as keyof typeof phaseLabels];
  if (!phaseLabel) return null;
  const phaseActivity = {
    model: { started: '正在思考', waiting: '正在等待回复' },
    tool: { started: '正在使用工具', waiting: '正在等待工具结果' },
    subagent: { started: '协作助手正在处理', waiting: '正在等待协作结果' },
    checkpoint: { started: '正在保存进度', waiting: '正在等待进度保存' },
  } as const;
  const terminal = { completed: '已完成', failed: '执行失败', cancelled: '已取消' } as const;
  const terminalLabel = terminal[agent.activity_state as keyof typeof terminal];
  if (terminalLabel) return `${phaseLabel}：${terminalLabel}`;
  return phaseActivity[agent.activity_phase as keyof typeof phaseActivity]?.[agent.activity_state as 'started' | 'waiting'] ?? null;
}

function latestTaskSnapshot(previous: unknown, next: unknown): unknown {
  const oldTask = previous as Task | undefined;
  const newTask = next as Task;
  return oldTask && oldTask.id === newTask.id && (oldTask.event_sequence > newTask.event_sequence ||
    (taskConversationPrivacyBlocked(oldTask) && !taskConversationPrivacyBlocked(newTask))) ? oldTask : newTask;
}

// These summaries indicate fields withheld by the service. They contain no tool input or result.
const omittedToolInputs = new Set([
  'Web request; raw query parameters and page contents are omitted.',
  'Workspace request; file contents and write payloads are omitted.',
  'Connector request; raw parameters and response are omitted.',
  'Tool request; raw parameters and output are omitted for safety.',
  'Web search request; query was omitted because it could not be safely displayed.',
  'News search request; query was omitted because it could not be safely displayed.',
  'Publisher source search request; query was omitted because it could not be safely displayed.',
]);
const genericToolCompletion = /^(?:the cloud dsh (?:mcp )?tool completed and its result was saved|the hostless workspace tool completed and its result was checked)\.?$/iu;

function TaskToolField({ label, value }: { label: string; value: string }) {
  const preview = safeTaskActivityText(value.replace(/\s+/gu, ' ').trim(), 180);
  return <div className="task-tool-field"><span className="task-tool-label">{label}</span>
    {preview.truncated || value.split('\n').length > 5 ? <details className="task-tool-text">
      <summary><span className="task-tool-preview">{preview.value}</span><span className="task-tool-more">展开全文</span><span className="task-tool-less">收起全文</span></summary>
      <p>{value}</p>
    </details> : <p>{value}</p>}
  </div>;
}

function TaskStepDetails({ task, step, conversationID, actorID, serviceInstanceID, eventConnected }: {
  task: Task; step: TaskStep; conversationID: string; actorID: string; serviceInstanceID: string; eventConnected: boolean;
}) {
  const client = useQueryClient();
  const { notify, dismiss } = useToast();
  const [accessRevoked, setAccessRevoked] = useState(false);
  const [evidenceOpen, setEvidenceOpen] = useState(false);
  const queryKey = useMemo(() => ['task-step-detail', actorID, serviceInstanceID, conversationID, task.id, step.id] as const,
    [actorID, conversationID, serviceInstanceID, step.id, task.id]);
  const revokeOutputAccess = useCallback(() => {
    setAccessRevoked(true);
    void client.cancelQueries({ queryKey, exact: true });
    client.removeQueries({ queryKey, exact: true });
  }, [client, queryKey]);
  const detail = useQuery({
    queryKey,
    queryFn: async ({ signal }) => {
      const result = await portalApi.taskStepDetail(task.id, step.id, signal) as TaskStepDetailWithExecution;
      if (result.task_id !== task.id || result.step_id !== step.id) throw new Error('详情身份不匹配');
      if (result.detail_state === 'available') return result;
      const expired = result.detail_state === 'expired';
      const duration = result.execution?.duration_ms;
      const evidence = result.tool_evidence;
      const digest = evidence?.receipt?.result_sha256;
      const receipt = expired && ['succeeded', 'failed'].includes(step.status) && evidence?.status === step.status &&
        typeof digest === 'string' && /^[0-9a-f]{64}$/u.test(digest) ? { status: evidence.status, receipt: { result_sha256: digest } } : undefined;
      return { task_id: result.task_id, step_id: result.step_id, event_sequence: result.event_sequence,
        tool_name: '', detail_state: result.detail_state, object: null, input: null, result: null, truncated: false,
        ...(expired && typeof duration === 'number' && Number.isSafeInteger(duration) && duration >= 0
          ? { execution: { duration_ms: duration } } : {}),
        ...(receipt ? { tool_evidence: receipt } : {}) };
    },
    enabled: Boolean(actorID && serviceInstanceID && conversationID) && !accessRevoked,
    retry: false,
    refetchOnWindowFocus: !eventConnected,
    gcTime: 0,
    structuralSharing: (previous: unknown, next: unknown) => {
      const oldDetail = previous as TaskStepDetailWithExecution | undefined;
      const newDetail = next as TaskStepDetailWithExecution;
      if (newDetail.detail_state !== 'available') return newDetail;
      return oldDetail && oldDetail.task_id === newDetail.task_id && oldDetail.step_id === newDetail.step_id &&
        oldDetail.event_sequence > newDetail.event_sequence ? oldDetail : newDetail;
    },
    refetchInterval: (query) => !eventConnected && (!terminalTaskStatuses.has(task.status) ||
      (query.state.data && query.state.data.event_sequence < task.event_sequence)) ? 5_000 : false,
  });
  useEffect(() => () => {
    void client.cancelQueries({ queryKey, exact: true });
    client.removeQueries({ queryKey, exact: true });
  }, [client, queryKey]);
  const refetchDetail = detail.refetch;
  const inaccessible = isResourceNoLongerAccessible(detail.error);
  if (inaccessible && !accessRevoked) setAccessRevoked(true);
  useEffect(() => {
    if (!accessRevoked) return;
    client.removeQueries({ queryKey: ['task-step-detail', actorID, serviceInstanceID, conversationID, task.id, step.id], exact: true });
  }, [accessRevoked, actorID, client, conversationID, serviceInstanceID, step.id, task.id]);
  useEffect(() => {
    if (!detail.isError || !isTransientNetworkError(detail.error)) return;
    let toastID = 0;
    toastID = notify('网络异常，步骤详情暂时无法读取。', 'error', {
      label: '重试',
      onClick: () => { void refetchDetail().then((result) => { if (!result.isError) dismiss(toastID); }); },
    });
    return () => dismiss(toastID);
  }, [detail.error, detail.isError, dismiss, notify, refetchDetail]);
  if (accessRevoked || inaccessible) return <p className="task-step-detail-message" role="status">详情不可访问或已删除。</p>;
  if (detail.isError && isTransientNetworkError(detail.error)) return <p className="task-step-detail-message" role="status">正在读取详情…</p>;
  if (detail.isError) return <p className="task-step-detail-message" role="alert">详情暂不可用。
    <button type="button" className="button button-small button-secondary" onClick={() => void detail.refetch()}>重试</button></p>;
  if (!actorID || !serviceInstanceID) return <p className="task-step-detail-message" role="status">账号或服务身份暂不可确认。</p>;
  const data = detail.data;
  if (!data) return <p className="task-step-detail-message" role="status">正在读取详情…</p>;
  if (data.task_id !== task.id || data.step_id !== step.id) return <p className="task-step-detail-message" role="alert">详情身份不匹配。</p>;
  const unavailable: Record<Exclude<TaskStepDetail['detail_state'], 'available'>, string> = {
    not_recorded: '详情未记录。', expired: '详情已过期。', restricted: '没有权限查看详情。',
  };
  const toolName = stepDetailToolName(step, data.tool_name);
  const object = stepDetailObject(step, data.object);
  if (data.detail_state === 'available' && data.event_sequence < task.event_sequence) return <p className="task-step-detail-message" role="status">正在读取详情…</p>;
  const safeObject = object && object !== data.tool_name ? safeTaskActivityText(object) : null;
  const safeInput = data.input && !omittedToolInputs.has(data.input.trim()) ? safeTaskActivityText(data.input) : null;
  const safeResult = data.result !== null && step.status === 'succeeded' && !genericToolCompletion.test(data.result.trim())
    ? safeTaskActivityText(data.result) : null;
  const contentEvidence = data.detail_state === 'available' && step.status === 'succeeded' &&
    data.content_evidence && typeof data.content_evidence === 'object' &&
    typeof data.content_evidence.preview === 'string' && data.content_evidence.preview.length > 0 &&
    data.content_evidence.preview.length <= 4_096 && /^[0-9a-f]{64}$/u.test(data.content_evidence.sha256) &&
    typeof data.content_evidence.truncated === 'boolean' ? data.content_evidence : null;
  const safeContentEvidence = contentEvidence ? safeTaskActivityText(contentEvidence.preview, 4_096) : null;
  const isWebSearch = ['morde_web_search', 'searxng_web_search'].includes(data.tool_name);
  const searchResults = isWebSearch && safeContentEvidence
    ? taskSearchResults(safeContentEvidence.value, contentEvidence?.truncated === true || safeContentEvidence.truncated) : [];
  const searchQuery = isWebSearch && safeInput ? taskSearchQuery(safeInput.value) : null;
  const sourceLocations = data.detail_state === 'available' && step.status === 'succeeded' &&
    Array.isArray(data.source_locations) ? data.source_locations : [];
  const execution = (data.detail_state === 'available' || data.detail_state === 'expired') && data.execution && !Array.isArray(data.execution) &&
    typeof data.execution === 'object' ? data.execution : null;
  const isShell = data.tool_name === 'shell_exec';
  const executionText = (value: unknown) => typeof value === 'string' ? safeTaskActivityText(value, 8_192) : null;
  const executionNumber = (value: unknown) => typeof value === 'number' && Number.isSafeInteger(value) && value >= 0 ? value : null;
  const command = executionText(execution?.command);
  const location = isShell ? executionText(execution?.location) : null;
  const cwd = isShell ? executionText(execution?.working_directory) : null;
  const confirmedResult = data.detail_state === 'available' && ['succeeded', 'failed'].includes(step.status);
  const duration = executionNumber(execution?.duration_ms);
  const toolEvidence = data.detail_state === 'available' || data.detail_state === 'expired' ? data.tool_evidence : undefined;
  const receiptDigest = ['succeeded', 'failed'].includes(step.status) && toolEvidence?.status === step.status &&
    toolEvidence.receipt?.result_sha256 && /^[0-9a-f]{64}$/u.test(toolEvidence.receipt.result_sha256)
    ? toolEvidence.receipt.result_sha256 : null;
  const safeStdout = confirmedResult ? safeTaskStepOutput(execution?.stdout) : null;
  const safeStderr = confirmedResult ? safeTaskStepOutput(execution?.stderr) : null;
  const exitCode = confirmedResult ? executionNumber(execution?.exit_code) : null;
  const timedOut = confirmedResult && execution?.timed_out === true;
  const stdoutBytes = executionNumber(execution?.stdout_total_bytes);
  const stderrBytes = executionNumber(execution?.stderr_total_bytes);
  const stdoutOmitted = executionNumber(execution?.stdout_omitted_bytes);
  const stderrOmitted = executionNumber(execution?.stderr_omitted_bytes);
  const stdoutPrefixBytes = safeStdout ? new TextEncoder().encode(safeStdout.value).byteLength : 0;
  const stderrPrefixBytes = safeStderr ? new TextEncoder().encode(safeStderr.value).byteLength : 0;
  const canReadFullStdout = confirmedResult && isShell && Boolean(safeStdout?.truncated || execution?.stdout_truncated === true ||
    execution?.stdout_detail_truncated === true || (stdoutOmitted ?? 0) > 0 || (stdoutBytes !== null && stdoutBytes > stdoutPrefixBytes));
  const canReadFullStderr = confirmedResult && isShell && Boolean(safeStderr?.truncated || execution?.stderr_truncated === true ||
    execution?.stderr_detail_truncated === true || (stderrOmitted ?? 0) > 0 || (stderrBytes !== null && stderrBytes > stderrPrefixBytes));
  const visibleInput = !isWebSearch && toolName !== '读取网页' ? safeInput : null;
  const truncated = data.truncated || [safeObject, visibleInput, safeResult].some((field) => field?.truncated);
  const hasExecutionResult = exitCode !== null || timedOut || safeStdout || safeStderr ||
    canReadFullStdout || canReadFullStderr;
  return <div className="task-step-detail" aria-label="动作详情">
    {data.detail_state !== 'available' ? <p role="status">{unavailable[data.detail_state]}</p> : <>
      {searchQuery && <div className="task-search-query"><p>{searchQuery}</p></div>}
      {searchResults.length > 0 ? <section className="task-search-results" aria-label="搜索结果">
        <div className="task-search-results-heading"><h3>搜索结果</h3><span>{searchResults.length} 条</span></div>
        <ol>{searchResults.map((result, index) => <li key={`${result.url ?? result.title}:${index}`}>
          <details className="task-search-result">
            <summary><span className="task-search-number">{index + 1}</span><span className="task-search-source">
              <strong>{result.title}</strong><small>{result.host ?? '来源不可用'}</small></span><MordeIcon name="chevronRight" /></summary>
            <div className="task-search-description"><p>{result.description ?? '未记录摘要。'}</p></div>
          </details>
        </li>)}</ol>
        {contentEvidence?.truncated && <p className="task-step-detail-message">记录已截断，可能还有更多结果。</p>}
      </section> : <>
        {safeObject && <TaskToolField label={toolName === '读取网页' ? '页面地址' : '对象'} value={safeObject.value} />}
        {safeContentEvidence && <TaskToolField label="网页摘录" value={safeContentEvidence.value} />}
        {contentEvidence?.truncated && <p className="task-step-detail-message">网页摘录已截短。</p>}
      </>}
      {command && <TaskToolField label="命令" value={command.value} />}
      {location && <TaskToolField label="执行位置" value={location.value} />}
      {cwd && <TaskToolField label="工作目录" value={cwd.value} />}
      {visibleInput && <TaskToolField label="输入" value={visibleInput.value} />}
      {!safeContentEvidence && safeResult && <TaskToolField label="结果" value={safeResult.value || '（空结果）'} />}
      {safeContentEvidence && safeResult && safeResult.value !== safeContentEvidence.value &&
        <TaskToolField label="结果" value={safeResult.value || '（空结果）'} />}
      {isShell && !command && !hasExecutionResult && <p>执行详情未记录或不可用。</p>}
      {isWebSearch && !searchQuery && !safeObject && !safeContentEvidence && !safeResult && <p>没有可展示的搜索结果。</p>}
      {!safeObject && !command && !safeResult && !safeContentEvidence && !visibleInput && !sourceLocations.length &&
        !hasExecutionResult && !isShell && !isWebSearch && <p>没有可展示的输入或结果。</p>}
      {!isWebSearch && sourceLocations.length > 0 && <details className="task-step-web-evidence task-step-source-locations">
        <summary>查看记录的位置</summary>
        <ul>{sourceLocations.map((source, index) => renderTaskStepSourceLocation(source, index))}</ul>
      </details>}
      {!isWebSearch && execution && hasExecutionResult ? <div className="task-execution-result">
          {exitCode !== null && <p><strong>退出码</strong> {exitCode}</p>}
          {timedOut && <p role="status">执行已超时。</p>}
          {(safeStdout || canReadFullStdout) && <TaskStepOutput key={JSON.stringify([actorID, serviceInstanceID, conversationID, task.id,
            step.id, task.current_revision ?? null, step.task_revision ?? null, 'stdout'])}
            label="标准输出" value={safeStdout?.value ?? ''} stream="stdout" canReadFullOutput={canReadFullStdout}
            taskID={task.id} stepID={step.id} actorID={actorID} serviceInstanceID={serviceInstanceID}
            taskRevision={task.current_revision ?? step.task_revision ?? null} onAccessRevoked={revokeOutputAccess}
            clientTruncated={safeStdout?.truncated ?? false}
            truncated={execution.stdout_truncated === true}
            runtimeTruncated={execution.stdout_runtime_truncated === true} detailTruncated={execution.stdout_detail_truncated === true}
            omittedBytes={stdoutOmitted} />}
          {(safeStderr || canReadFullStderr) && <TaskStepOutput key={JSON.stringify([actorID, serviceInstanceID, conversationID, task.id,
            step.id, task.current_revision ?? null, step.task_revision ?? null, 'stderr'])}
            label="错误输出" value={safeStderr?.value ?? ''} stream="stderr" canReadFullOutput={canReadFullStderr}
            taskID={task.id} stepID={step.id} actorID={actorID} serviceInstanceID={serviceInstanceID}
            taskRevision={task.current_revision ?? step.task_revision ?? null} onAccessRevoked={revokeOutputAccess}
            clientTruncated={safeStderr?.truncated ?? false}
            truncated={execution.stderr_truncated === true}
            runtimeTruncated={execution.stderr_runtime_truncated === true} detailTruncated={execution.stderr_detail_truncated === true}
            omittedBytes={stderrOmitted} />}
      </div> : null}
      {[command, location, cwd].some((field) => field?.truncated) && <p className="task-step-detail-message">执行信息在界面显示时截断。</p>}
      {truncated && <p className="task-step-detail-message">详情已截断。</p>}
    </>}
    {(duration !== null || receiptDigest) && <details className="task-step-web-evidence"
      onToggle={(event) => setEvidenceOpen(event.currentTarget.open)}>
      <summary>查看执行依据</summary>
      {evidenceOpen && <>
        {duration !== null && <p><strong>耗时</strong> {duration} 毫秒</p>}
        {receiptDigest && <><p>执行回执校验值 · SHA-256</p><pre>{receiptDigest}</pre></>}
      </>}
    </details>}
    {step.failure_reason === 'connector_rate_limited' && step.retry_after_at && Number.isFinite(Date.parse(step.retry_after_at)) && !step.retryable &&
      <p role="status">连接器限流，最早可在 {formatDate(step.retry_after_at)} 后手动重试。</p>}
  </div>;
}

function safeTaskStepWebRequestURI(value: unknown): string | null {
  if (typeof value !== 'string' || value.length === 0 || value.length > 4_096 || /[?#]/u.test(value)) return null;
  try {
    const url = new URL(value);
    if (url.protocol !== 'https:' || !url.hostname || url.username || url.password || url.search || url.hash) return null;
    return url.toString();
  } catch {
    return null;
  }
}

function safeTaskStepWorkspacePath(value: unknown): string | null {
  if (typeof value !== 'string' || value.length === 0 || value.length > 2_048 || value.startsWith('/') ||
    value.includes('\\') || Array.from(value).some((character) => {
      const code = character.charCodeAt(0);
      return code < 0x20 || code === 0x7f;
    })) return null;
  const segments = value.split('/');
  if (segments.some((segment) => segment.length === 0 || segment === '.' || segment === '..')) return null;
  return value;
}

function renderTaskStepSourceLocation(source: TaskStepSourceLocation, index: number) {
  const key = `${typeof source?.id === 'string' ? source.id : 'source'}:${index}`;
  if (!source || typeof source !== 'object') {
    return <li key={key}>来源位置暂不可用。</li>;
  }

  if (source.kind === 'public_web_page') {
    const requestURI = source.state === 'requested_uri_only' ? safeTaskStepWebRequestURI(source.uri) : null;
    return <li key={key}>
      <strong>网页请求地址（未核实最终来源）</strong>
      {requestURI ? <p><a href={requestURI} target="_blank" rel="noopener noreferrer">{requestURI}</a></p>
        : <p>请求地址暂不可显示。</p>}
      <p>这是工具提交的 HTTPS 请求地址，不代表页面最终跳转地址或内容已独立核实。</p>
    </li>;
  }

  if (source.kind === 'workspace_file' || source.kind === 'workspace_search_match') {
    const path = safeTaskStepWorkspacePath(source.path);
    if (!path) return <li key={key}>工作区位置暂不可用。</li>;
    const safePath = safeTaskActivityText(path, 2_048);
    const line = Number.isSafeInteger(source.line) && (source.line ?? 0) > 0 ? source.line : null;
    const revision = Number.isSafeInteger(source.revision) && (source.revision ?? -1) >= 0 ? source.revision : null;
    const locationState = source.state === 'immutable_workspace_revision' && revision !== null
      ? `工作区修订 ${revision}`
      : source.state === 'live_workspace_directory' ? '任务工作区检查点' : null;
    return <li key={key}>
      <strong>{source.kind === 'workspace_search_match' ? '工作区匹配位置' : '工作区文件位置'}</strong>
      <p><code>{safePath.value}{line === null ? '' : `:${line}`}</code></p>
      {locationState && <p>{locationState}</p>}
      <p>这是已授权读取记录中的位置，不代表回答内容已由该文件独立核实。</p>
    </li>;
  }

  return <li key={key}>该来源位置类型暂不支持展示。</li>;
}

function taskValidationClaimText(result: string | null, claim: TaskValidationClaim): string | null {
  if (!result || !Number.isSafeInteger(claim.start_byte) || !Number.isSafeInteger(claim.end_byte) ||
    claim.start_byte < 0 || claim.end_byte <= claim.start_byte) return null;
  try {
    const bytes = new TextEncoder().encode(result);
    if (claim.end_byte > bytes.length) return null;
    return new TextDecoder('utf-8', { fatal: true }).decode(bytes.slice(claim.start_byte, claim.end_byte));
  } catch {
    return null;
  }
}

function taskValidationSourceLocationStateText(state: TaskValidationClaim['source_location_state']): string {
  switch (state) {
    case 'mapped': return '已关联此结论引用步骤中的来源位置。位置本身不代表内容或结论已独立核实。';
    case 'partial': return '只有部分引用步骤的位置可用；另有位置缺失、不可读取或受限。';
    case 'unavailable': return '引用步骤的来源位置未记录、已过期或无法读取。';
    case 'restricted': return '引用步骤的来源位置受当前 Workspace 权限限制。';
    case 'no_locator': return '引用步骤没有可展示的来源位置。';
    case 'truncated': return '来源位置数量超过展示上限，当前无法列出位置。';
    default: return '来源映射未记录。';
  }
}

function TaskResultSources({ task }: { task: Task }) {
  const evidence = task.validation_detail;
  if (!task.result) return null;
  if (!evidence?.claims.length) return null;
  const locationsByID = new Map((evidence.source_locations ?? []).map((source) => [source.id, source]));
  return <section className="task-activity-k2 task-result-sources" aria-label="结论与来源位置">
    <h3>结论与来源位置</h3>
    <p>以下是本次回答引用过的网页或文件位置；列出来源不代表内容已经独立核实。</p>
    <ol>
      {evidence.claims.map((claim) => {
        const text = taskValidationClaimText(task.result, claim);
        const locations = (claim.source_location_ids ?? []).map((id) => locationsByID.get(id)).filter((source): source is TaskStepSourceLocation => source !== undefined);
        return <li key={claim.claim_id}>
          <p><strong>结论</strong> {text ? safeTaskActivityText(text, 1_000).value : '结论文本暂不可读取。'}</p>
          <p role="status">{taskValidationSourceLocationStateText(claim.source_location_state)}</p>
          {locations.length > 0 && <ul>{locations.map((source, index) => renderTaskStepSourceLocation(source, index))}</ul>}
        </li>;
      })}
    </ol>
  </section>;
}

function TaskExperienceCandidateActions({ task, actorID }: { task: Task; actorID: string }) {
  const [savingClaimID, setSavingClaimID] = useState<string | null>(null);
  const [createdCandidateID, setCreatedCandidateID] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const evidence = task.validation_detail;
  const eligible = Boolean(actorID && task.owner_id === actorID && task.initiator_id === actorID && task.conversation_target?.kind === 'personal' &&
    task.status === 'completed' && task.validation?.state === 'PASS' && task.result_message_published && task.result &&
    Number.isSafeInteger(task.current_revision) && task.current_revision === task.desired_revision &&
    evidence && evidence.task_revision === task.current_revision && Number.isSafeInteger(evidence.event_sequence) &&
    evidence.event_sequence > 0 && task.outcome?.state === 'published' && task.outcome.version === 1 &&
    task.outcome.task_revision === task.current_revision);
  if (!eligible || !evidence?.claims.length || !task.result) return null;
  const claims = evidence.claims.map((claim) => ({ claim, text: taskValidationClaimText(task.result, claim) }))
    .filter((value): value is { claim: TaskValidationClaim; text: string } => Boolean(value.text?.trim()) &&
      value.claim.source_location_state === 'mapped' && (value.claim.source_location_ids?.length ?? 0) > 0 &&
      value.claim.evidence_refs.length > 0);
  if (!claims.length) return null;

  const create = async (claimID: string) => {
    if (savingClaimID) return;
    setSavingClaimID(claimID);
    setError(null);
    setCreatedCandidateID(null);
    try {
      const result = await portalApi.createTaskExperienceSkillCandidate(task.id, claimID, newIdempotencyKey());
      const body = result.object.body as components['schemas']['PersonalSkillCandidate'];
      if (result.object.object_type !== 'skill_candidate' || body.status !== 'candidate' || !body.source) {
        throw new Error('服务端返回的候选状态无效。');
      }
      setCreatedCandidateID(result.object.object_id);
    } catch {
      setError('暂时无法生成候选。任务来源已变化或当前结果不可用时，请先查看最新任务结果。');
    } finally {
      setSavingClaimID(null);
    }
  };

  return <section className="task-activity-k2 task-experience-candidate" aria-label="保存可复用方法">
    <h3>保存可复用方法</h3>
    <p>选择一条已核验结论，生成个人技能草稿。草稿需要你审阅后才会启用。</p>
    <ul>{claims.map(({ claim, text }) => <li key={claim.claim_id}>
      <p>{safeTaskActivityText(text, 1_000).value}</p>
      {createdCandidateID && savingClaimID === null
        ? <Link className="button button-small button-secondary" to="/personal?section=skills">去审阅候选</Link>
        : <button type="button" className="button button-small button-secondary" disabled={savingClaimID !== null}
          onClick={() => void create(claim.claim_id)}>
          {savingClaimID === claim.claim_id ? '正在生成…' : '生成技能候选'}
        </button>}
    </li>)}</ul>
    {error && <p role="alert">{error}</p>}
    {createdCandidateID && <p role="status">候选已保存，尚未启用。</p>}
  </section>;
}

function TaskReplySources({ task, message, afterSequence }: {
  task: Task;
  message: AssistantDisplayMessage;
  afterSequence: number;
}) {
  const outcome = task.outcome;
  const evidence = task.validation_detail;
  if (taskConversationPrivacyBlocked(task) || !outcome || task.conversation_id !== message.conversation_id || taskHasPendingRevision(task) ||
      task.current_revision !== task.desired_revision || outcome.version !== 1 || outcome.state !== 'published' ||
      outcome.task_revision !== task.current_revision || outcome.message_id !== message.id ||
      (message.snapshotStatus !== undefined && message.snapshotStatus !== 'completed') ||
      !isAppliedTaskReplyMessage(message, task.id, afterSequence, task.assistant_message, task.current_revision, outcome) ||
      !evidence?.claims.length || task.result !== message.content || !Number.isSafeInteger(task.current_revision) ||
      evidence.task_revision !== task.current_revision || !Number.isSafeInteger(evidence.event_sequence) ||
      evidence.event_sequence < 0 || !Number.isSafeInteger(task.event_sequence) || evidence.event_sequence > task.event_sequence) return null;

  return <details className="task-reply-sources">
    <summary>查看来源</summary>
    <TaskResultSources task={task} />
  </details>;
}

function taskReplyHasCurrentOutcome(task: Task, message: AssistantDisplayMessage, afterSequence: number, ownerID?: string): boolean {
  const revision = task.current_revision;
  const sources = message.sources ?? [];
  return Boolean(
    !taskConversationPrivacyBlocked(task) && ownerID && task.owner_id === ownerID && task.conversation_id === message.conversation_id &&
    Number.isSafeInteger(revision) && (revision ?? -1) >= 0 && revision === task.desired_revision &&
    task.outcome?.version === 1 && task.outcome.state === 'published' &&
    task.outcome.task_revision === revision && task.outcome.message_id === message.id &&
    (!sources.length || sources.some((source) => source.task_id === task.id && source.task_revision === revision)) &&
    isAppliedTaskReplyMessage(message, task.id, afterSequence, task.assistant_message, task.current_revision, task.outcome),
  );
}

function isPublishedFinalTaskResultMessage(task: Task | undefined, message: AssistantDisplayMessage,
  conversationID: string | null | undefined, actorID: string | undefined): task is Task {
  const outcome = task?.outcome;
  const revision = task?.current_revision;
  return Boolean(task && !taskConversationPrivacyBlocked(task) && actorID && conversationID && task.initiator_id === actorID &&
    task.conversation_id === conversationID && message.conversation_id === conversationID &&
    message.role === 'assistant' && message.delivery_status === 'applied' &&
    message.snapshotStatus !== 'streaming' && message.snapshotStatus !== 'interrupted' &&
    message.output_status !== 'streaming' && message.output_status !== 'interrupted' &&
    Number.isSafeInteger(revision) && revision === task.desired_revision &&
    task.result_message_pending !== true && task.result_message_published === true &&
    outcome?.version === 1 && outcome.state === 'published' && outcome.kind === 'final' &&
    outcome.task_revision === revision && outcome.message_id === message.id);
}

function uniqueTaskForFormalOutcomeMessage(
  message: AssistantDisplayMessage,
  candidates: readonly Task[],
  ownerID: string | undefined,
  latestUserMessageSequenceByTaskID: ReadonlyMap<string, number>,
): Task | undefined {
  if (message.role !== 'assistant' || !ownerID) return undefined;
  const matches = candidates.filter((task) => taskReplyHasCurrentOutcome(
    task, message, latestUserMessageSequenceByTaskID.get(task.id) ?? -1, ownerID,
  ));
  return matches.length === 1 ? matches[0] : undefined;
}

function TaskCandidateWorkspaceReview({ task, actorID }: { task: Task; actorID: string }) {
  const [diffOpen, setDiffOpen] = useState(false);
  const workspaceID = task.workspace_id;
  const fromRevision = task.input_revision;
  const toRevision = task.workspace_checkpoint_revision;
  const taskRevisionStable = Number.isSafeInteger(task.current_revision) && task.current_revision! >= 0 &&
    Number.isSafeInteger(task.desired_revision) && task.current_revision === task.desired_revision;
  const revisionsValid = Number.isSafeInteger(fromRevision) && (fromRevision ?? -1) >= 0 &&
    Number.isSafeInteger(toRevision) && (toRevision ?? -1) >= 0 && (toRevision ?? -1) >= (fromRevision ?? 0);
  const candidateIdentityReady = Boolean(workspaceID && taskRevisionStable && revisionsValid);
  const canReadWorkspaceDiff = Boolean(actorID && task.owner_id === actorID);
  const hasChangesToCompare = candidateIdentityReady && toRevision! > fromRevision!;
  const diffQuery = useQuery({
    queryKey: ['task-candidate-workspace-diff', task.id, task.owner_id, actorID, workspaceID ?? '', fromRevision ?? -1,
      toRevision ?? -1, task.current_revision ?? -1, task.desired_revision ?? -1],
    queryFn: () => {
      if (!workspaceID || !Number.isSafeInteger(fromRevision) || !Number.isSafeInteger(toRevision) ||
          fromRevision! < 0 || toRevision! < fromRevision! || !taskRevisionStable || !canReadWorkspaceDiff) {
        throw new Error('Candidate Workspace identity is unavailable.');
      }
      return portalApi.workspaceDiff(workspaceID, fromRevision!, toRevision!);
    },
    enabled: diffOpen && hasChangesToCompare && canReadWorkspaceDiff,
    retry: false,
  });

  if (!workspaceID) return null;
  const candidateArtifacts = candidateIdentityReady
    ? task.artifacts.filter((artifact) => hasCompleteVerifiedArtifactProof(artifact) &&
      taskArtifactRevisionStatus(task, artifact) === 'current' && artifact.workspace_id === workspaceID &&
      artifact.workspace_revision === toRevision)
    : [];
  const diff = diffQuery.data;
  const diffMatchesIdentity = Boolean(diff && candidateIdentityReady && diff.workspace_id === workspaceID &&
    diff.from_revision === fromRevision && diff.to_revision === toRevision);
  const validationLabel = taskValidationStateText(task);
  const changeActionLabel: Record<string, string> = { added: '新增', removed: '删除', changed: '修改', renamed: '重命名' };
  const displayStatusLabel: Record<string, string> = {
    text: '文本内容', binary: '二进制文件', too_large: '文件过大，未展示文本', metadata_only: '仅元数据', not_applicable: '无文本预览',
  };

  return <section className="task-activity-k2 task-candidate-workspace" aria-label="候选差异与已核验产物">
    <h3>候选差异与已核验产物</h3>
    <p>任务核验摘要：{validationLabel}。核验状态与文件差异分别展示；差异本身不代表检查通过。</p>
    {!taskRevisionStable && <p role="status">任务修订正在更新，候选身份尚未稳定，暂不能打开差异。</p>}
    {taskRevisionStable && !revisionsValid && <p role="status">起始或候选 Workspace 修订身份暂不可用，差异未开放。</p>}
    {candidateIdentityReady && <p>Workspace 修订 {fromRevision} → {toRevision} · Task 修订 {task.current_revision}</p>}
    {candidateIdentityReady && toRevision === fromRevision && <p role="status">候选与任务起始修订相同，当前没有 Workspace 文件差异。</p>}
    {candidateIdentityReady && toRevision! > fromRevision! && canReadWorkspaceDiff && <button type="button"
      className="button button-small button-secondary" onClick={() => setDiffOpen((open) => !open)}>
      {diffOpen ? '收起候选差异' : '查看候选差异'}
    </button>}
    {candidateIdentityReady && toRevision! > fromRevision! && !canReadWorkspaceDiff &&
      <p role="status">当前账号没有 Workspace 差异读取入口；已核验的任务成果仍按任务授权提供。</p>}
    {diffOpen && hasChangesToCompare && canReadWorkspaceDiff && <div className="task-candidate-diff" aria-label="候选文件差异">
      {diffQuery.isFetching && <p role="status">正在读取固定修订差异…</p>}
      {diffQuery.isError && <p role="alert">候选差异暂不可读取。请确认任务和 Workspace 仍对当前账号开放后重试。
        <button type="button" className="button button-small button-secondary" onClick={() => void diffQuery.refetch()}>重试</button>
      </p>}
      {diff && !diffMatchesIdentity && <p role="alert">差异响应与请求的 Workspace 修订不一致，已隐藏差异内容。</p>}
      {diffMatchesIdentity && diff && (diff.changes.length > 0
        ? <ol>{diff.changes.map((change, index) => <li key={`${index}:${change.path}`}>
          <strong>{changeActionLabel[change.action] ?? '变更'} · <code>{change.path}</code></strong>
          <p>{displayStatusLabel[change.display_status] ?? '内容预览不可用'}</p>
          {change.display_status === 'text' && (change.before_text !== null || change.after_text !== null)
            ? <details><summary>查看文本范围</summary>
              {change.before_text !== null && <div><h4>修改前</h4><pre>{change.before_text}</pre></div>}
              {change.after_text !== null && <div><h4>修改后</h4><pre>{change.after_text}</pre></div>}
            </details>
            : null}
        </li>)}</ol>
        : <p role="status">此候选修订没有文件差异。</p>)}
    </div>}
    <section className="task-candidate-artifacts" aria-label="当前候选的已核验产物">
      <h4>当前候选的已核验产物</h4>
      {candidateArtifacts.length > 0
        ? <ul>{candidateArtifacts.map((artifact) => <li key={artifact.id}>
          <strong>{artifact.label}</strong><small>{taskArtifactRevisionLabel(task, artifact)} · {artifact.path} · {artifact.media_type} · Workspace 修订 {artifact.workspace_revision}</small>
          <a className="task-activity-link" href={portalApi.taskArtifactContentURL(task.id, artifact.id)} download
            aria-label={`下载当前候选成果 ${artifact.label}`}>打开已核验成果 ↓</a>
        </li>)}</ul>
        : <p role="status">当前候选没有可打开的完整核验成果。</p>}
      <p className="muted">成果仅在完整核验且属于当前候选修订时显示。</p>
    </section>
  </section>;
}

function taskRequirementRebaseReviewIsCurrent(task: Task,
  review: Task['requirement_rebase_review'], actorID?: string): review is NonNullable<Task['requirement_rebase_review']> {
  const plan = task.plan;
  const currentManifestDigest = plan?.requirement_manifest?.digest;
  return Boolean(actorID && actorID === task.owner_id &&
    !terminalTaskStatuses.has(task.status) && task.status !== 'cancelling' && review && plan &&
    Number.isSafeInteger(task.current_revision) &&
    task.current_revision === task.desired_revision && task.current_revision === review.current_task_revision &&
    plan.task_revision === review.current_task_revision && plan.revision === review.current_plan_revision &&
    Number.isSafeInteger(task.plan_event_sequence) && task.plan_event_sequence === review.plan_event_sequence &&
    review.plan_event_sequence > 0 && Number.isSafeInteger(review.current_plan_revision) &&
    review.current_plan_revision > 0 && review.version === 1 &&
    Number.isSafeInteger(review.prior_task_revision) && review.prior_task_revision >= 0 &&
    Number.isSafeInteger(review.prior_plan_revision) && review.prior_plan_revision >= 0 &&
    /^[0-9a-f]{64}$/u.test(review.prior_manifest_digest) && /^[0-9a-f]{64}$/u.test(review.current_manifest_digest) &&
    review.current_manifest_digest === currentManifestDigest && Array.isArray(review.dispositions) &&
    new Set(review.dispositions.map((item) => item.prior_requirement_id)).size === review.dispositions.length);
}

function requirementRebaseReviewFence(taskID: string, review: NonNullable<Task['requirement_rebase_review']>): string {
  return JSON.stringify([taskID, review.version, review.current_task_revision, review.current_plan_revision,
    review.plan_event_sequence, review.prior_task_revision, review.prior_plan_revision,
    review.prior_manifest_digest, review.current_manifest_digest]);
}

function isPendingRequirementChange(item: NonNullable<Task['requirement_rebase_review']>['dispositions'][number]): boolean {
  return item.requires_confirmation === true && item.confirmed === false &&
    /^[0-9a-f]{64}$/u.test(item.disposition_digest ?? '') && typeof item.prior_statement === 'string' &&
    item.prior_statement.trim() !== '' && Array.isArray(item.current_requirements) &&
    (item.action === 'remove' ? item.current_requirements.length === 0
      : item.action === 'redo' && item.current_requirements.length > 0 &&
        item.current_requirements.every((requirement) => typeof requirement?.statement === 'string' && requirement.statement.trim() !== ''));
}

function TaskRequirementRebaseReview({ task, actorID }: { task: Task; actorID: string }) {
  const queryClient = useQueryClient();
  const idempotency = useRef(new Map<string, { fence: string; key: string }>());
  const review = task.requirement_rebase_review;
  const reviewIsCurrent = taskRequirementRebaseReviewIsCurrent(task, review, actorID);
  const reviewFence = reviewIsCurrent ? requirementRebaseReviewFence(task.id, review) : '';
  const mutation = useMutation({
    mutationFn: async (input: {
      priorRequirementID: string;
      dispositionDigest: string;
      fence: string;
      idempotencyKey: string;
      body: components['schemas']['TaskRequirementRebaseConfirmationRequest'];
    }) => {
      const latestReview = task.requirement_rebase_review;
      if (!taskRequirementRebaseReviewIsCurrent(task, latestReview, actorID) || requirementRebaseReviewFence(task.id, latestReview) !== input.fence) {
        throw new Error('任务内容已更新，请查看最新的变更。');
      }
      const disposition = latestReview.dispositions.find((item) => item.prior_requirement_id === input.priorRequirementID);
      if (!disposition || disposition.disposition_digest !== input.dispositionDigest || !isPendingRequirementChange(disposition)) {
        throw new Error('任务内容已更新，请查看最新的变更。');
      }
      await portalApi.confirmTaskRequirementRebase(task.id, input.body, input.dispositionDigest, input.idempotencyKey);
    },
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['task', task.id], exact: true }),
        queryClient.invalidateQueries({ queryKey: ['assistant-account-tasks'] }),
        queryClient.invalidateQueries({ queryKey: ['conversation-tasks', task.conversation_id] }),
      ]);
    },
    onError: async () => {
      await queryClient.invalidateQueries({ queryKey: ['task', task.id], exact: true });
    },
  });
  if (!reviewIsCurrent) return null;
  const pendingChanges = review.dispositions.filter(isPendingRequirementChange);
  if (!pendingChanges.length) return null;

  return <div className="chat-message-row chat-message-row-assistant">
    <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
    <div className="chat-message-body">
      <section className="chat-approval" aria-label="确认任务变更">
        <div className="task-approval-card-heading"><h3>请确认任务变更</h3></div>
        {pendingChanges.map((item) => {
          const priorID = item.prior_requirement_id;
          const dispositionDigest = item.disposition_digest ?? '';
          const idempotencyFence = `${reviewFence}:${priorID}:${dispositionDigest}`;
          const removing = item.action === 'remove';
          const isSubmitting = mutation.isPending && mutation.variables?.priorRequirementID === priorID;
          const currentError = mutation.isError && mutation.variables?.fence === reviewFence &&
            mutation.variables?.dispositionDigest === dispositionDigest && mutation.variables?.priorRequirementID === priorID;
          return <div className="chat-requirement-change" key={priorID}>
            <p><strong>原要求</strong> {safeTaskActivityText(item.prior_statement, 1_024).value}</p>
            {removing
              ? <p>确认后，本次工作将撤回这项要求。</p>
              : item.current_requirements.map((requirement) => <p key={requirement.id}>
                <strong>拟改为</strong> {safeTaskActivityText(requirement.statement, 1_024).value}
              </p>)}
            {currentError && <p role="alert">{errorDetails(mutation.error).code === 'conflict'
              ? '任务内容已更新，请查看最新的变更。' : '暂时无法保存你的确认，请重试。'}</p>}
            <div className="chat-approval-actions">
              <button type="button" className="button button-small button-primary" disabled={mutation.isPending} onClick={() => {
                const existing = idempotency.current.get(priorID);
                const idempotencyKey = existing?.fence === idempotencyFence ? existing.key : newIdempotencyKey();
                idempotency.current.set(priorID, { fence: idempotencyFence, key: idempotencyKey });
                mutation.mutate({ priorRequirementID: priorID, dispositionDigest, fence: reviewFence, idempotencyKey,
                  body: { expected_task_revision: review.current_task_revision, expected_plan_revision: review.current_plan_revision,
                    expected_plan_event_sequence: review.plan_event_sequence, prior_requirement_id: priorID } });
              }}>{isSubmitting ? '正在确认…' : removing ? '确认撤回这项要求' : '确认按新要求重做'}</button>
            </div>
          </div>;
        })}
      </section>
    </div>
  </div>;
}

function taskActivityIsExecuting(status: string): boolean {
  return status === 'running' || status === 'cancelling';
}

function completedTaskPresentation(task: AssistantTaskStatusInput): { label: string; mark: TaskMark } {
  if (task.current_revision != null && task.desired_revision != null && task.current_revision !== task.desired_revision) {
    return { label: '正在处理更新', mark: 'pending' };
  }
  const publishedState = task.validation?.state === 'FAIL' || task.result_review?.state === 'failed' ? 'failed' : 'success';
  if (task.outcome?.version === 1 && task.outcome.state === 'published' &&
      task.outcome.task_revision === task.current_revision) {
    return { label: '已回复', mark: task.outcome.kind === 'stage' && publishedState !== 'failed' ? 'pending' : publishedState };
  }
  if (task.result_review?.state === 'failed') return { label: '未能回复', mark: 'failed' };
  if (task.result_message_pending || task.result_review?.state === 'pending' || task.result_review?.state === 'processing') {
    return { label: '正在整理回复', mark: 'pending' };
  }
  if (task.result_message_published || task.result_review?.state === 'published') {
    return { label: '已回复', mark: publishedState };
  }
  // Older peers can report a terminal run without a delivery or review projection.
  return { label: '已结束', mark: task.validation?.state === 'FAIL' ? 'failed' : 'pending' };
}

function taskStatusText(task: AssistantTaskStatusInput, actorID?: string): string {
  if (taskConversationPrivacyBlocked(task)) return '对话交付已中断';
  if (unfixedCandidateAttention(task)) {
    if (task.result_review?.state === 'failed') return '未能回复；交付版本未固定';
    if (task.validation?.state === 'FAIL') return '检查未通过；交付版本未固定';
  }
  const attention = taskAttentionPresentation(task, actorID);
  if (attention) return attention.label;
  switch (task.status) {
    case 'queued': return task.waiting_reason === 'plan_step_waits' ? '等待步骤条件' : '排队中';
    case 'running': return task.current_revision_started === false ? '启动中' : '执行中';
    case 'waiting_user': return '已中断';
    case 'pausing': return '正在暂停';
    case 'paused': return '已暂停';
    case 'cancelling': return '正在停止';
    case 'completed': return completedTaskPresentation(task).label;
    case 'failed': return '失败';
    case 'cancelled': return '已取消';
    default: return '状态待确认';
  }
}

function taskActivitySnippet(value: string, maximumCharacters: number): string | null {
  const safe = safeTaskActivityText(value, 1_000).value.replace(/\s+/gu, ' ').trim();
  if (!safe || /^(?:the model request could not be verified|the cloud dsh session completed|the task (?:failed|was interrupted)|(?:internal|runtime) error\b|traceback\b)/iu.test(safe)) return null;
  const first = safe.split(/(?<=[。！？!?；;，,：\n])|(?<=:)(?!\/\/)/u, 1)[0]?.trim();
  return first ? safeTaskActivityText(first, maximumCharacters).value : null;
}

const taskToolNameLabels: Record<string, string> = {
  shell_exec: '运行命令',
  morde_task_plan_update: '更新工作计划',
  morde_web_search: '搜索网页',
  morde_web_read: '读取网页',
  morde_workspace_list: '查看电脑文件',
  morde_workspace_read: '读取电脑文件',
  morde_workspace_read_range: '读取电脑文件',
  morde_workspace_search: '搜索工作区文件',
  morde_workspace_write: '保存电脑文件',
  morde_read_task_attachment: '读取附件',
};

function taskToolNameLabel(name?: string | null): string | undefined {
  return name && Object.hasOwn(taskToolNameLabels, name) ? taskToolNameLabels[name] : undefined;
}

function taskActivityStepTitle(step: TaskStep): string {
  const title = stepTitle(step);
  if (step.kind === 'tool' && step.title === 'Workspace action' && step.detail_state === 'restricted') return '使用工具';
  if (title === 'Review cloud task recovery') return '任务恢复';
  if (title === 'Review connector result') return '核对连接器结果';
  if (title === '任务启动失败' && step.kind === 'verification' && step.status === 'failed') return title;
  if ((step.kind === 'verification' || step.kind === 'verify') &&
      (title === '任务恢复失败' || Object.hasOwn(taskRecoveryExplanations, title))) return title;
  if (/^the model request could not be verified\b/iu.test(title)) return '模型请求未能确认';
  if (/^the cloud dsh session completed\b/iu.test(title)) return '任务会话已结束';
  if (/^the task (?:failed|was interrupted)\b/iu.test(title)) return '任务未完成';
  if (/^(?:internal|runtime) error\b|^traceback\b/iu.test(title)) return '运行步骤失败';
  const toolNameTitle = step.kind === 'tool' ? taskToolNameLabel(step.tool_name) : undefined;
  if (toolNameTitle && title !== step.title && title !== '使用工具' && title !== toolNameTitle) {
    return '使用工具';
  }
  if (toolNameTitle) return toolNameTitle;
  if (title !== step.title) return title;
  if (step.kind === 'tool') return '使用工具';
  if (step.kind === 'verification' || step.kind === 'verify') return '核对处理状态';
  if (step.kind === 'wait') return '等待处理';
  if (step.kind === 'clarification') return '补充信息';
  if (step.kind === 'subagent' || step.kind === 'batch_item' || step.kind === 'batch_result') return '协作处理';
  if (step.kind === 'result') return '整理结果';
  return '处理任务';
}

const taskRecoveryExplanations: Record<string, string> = {
  '核对原有要求': '现有记录不足以确认哪些要求仍适用，已暂停受影响的工作。',
  '消息超过模型输入上限': '消息及上下文超过当前模型输入上限，原文已保留；请缩短后重新发送。',
  '模型调用结果待核对': '模型调用的结果或用量尚未确认，任务已暂停；请先核对后再决定是否恢复。',
  '模型服务认证未通过': '模型服务的认证或授权未通过，任务已暂停；请检查模型连接及授权。',
  '模型服务暂时限流': '模型服务暂时限流，任务已暂停；本次调用结果和用量如尚未确认，需先核对后再恢复。',
  '当前模型无法读取附件': '当前模型无法读取附件，请切换到支持工具的模型，或将附件内容粘贴到对话中。',
  '回复已中断': '已显示的部分回复与模型最终结果不一致，回复已中断；请重新发送消息。',
  '模型重试已耗尽': '模型服务暂时无法恢复，任务已暂停。',
};

const taskRecoveryFailureExplanations = new Set([
  '任务恢复时，执行环境未接受启动信息；先前操作是否完成仍需核对。请联系管理员检查服务和执行环境版本。',
  '任务恢复时发现服务端和执行环境的版本不匹配；先前操作是否完成仍需核对。请联系管理员检查并更新执行环境。',
]);

const taskStartupFailureExplanations = new Set([
  '当前模型的工具调用能力尚未确认可用，暂时无法联网查询；请检查模型连接或换用已确认支持工具的模型。',
  '本次使用的是仅文本模式，无法联网查询；请使用支持工具的模型重新发起。',
  '网页搜索或读取工具当前不可用或未获授权，无法完成联网查询；请检查工具配置和权限。',
  '无法核实当前模型的工具调用能力，暂时不能联网查询；请检查模型连接。',
  '任务在开始前遇到问题，尚未开始执行；请稍后重试或联系管理员排查。',
  '任务启动信息未通过执行环境校验，请联系管理员检查服务和执行环境的版本。',
  '服务端和任务执行环境的版本不匹配，任务未能开始；请联系管理员更新并核对执行环境。',
]);

function taskStepFailureText(step: TaskStep): string {
  switch (step.failure_reason) {
    case 'not_dispatched': return '工具操作还没有开始。';
    case 'tool_failed_after_dispatch': return '工具开始执行后报告失败。';
    case 'tool_execution_failed': return '工具执行已确认失败。';
    case 'side_effect_unknown': return '执行结果尚未确认，暂不提供重试；先核对已记录状态，避免重复操作。';
    case 'authorization_changed': return '执行期间授权状态发生变化；请核对权限和操作状态后再继续。';
    case 'resource_changed': return '目标资源状态发生变化；请先核对当前状态，再决定下一步。';
    case 'connector_rate_limited': return step.retry_after_at && Number.isFinite(Date.parse(step.retry_after_at))
      ? `工具请求过于频繁，服务提示最早可在 ${formatDate(step.retry_after_at)} 后再试。`
      : '工具请求过于频繁，可再试的时间尚未记录。';
    default: return '步骤失败，但当前记录没有可确认的失败原因。';
  }
}

function taskActivityStepSummary(step: TaskStep): string {
  const summary = step.summary.trim();
  const source = summary || taskActivityStepTitle(step);
  if (step.title === '任务启动失败' && step.status === 'failed' && taskStartupFailureExplanations.has(summary)) return summary;
  if (step.status === 'failed' && step.failure_reason) return `操作失败 — ${taskStepFailureText(step)}`;
  if (hasUnfixedCandidateSummary(step) && step.status === 'failed') return '此步骤执行失败，详细原因暂不可用。';
  if (hasUnfixedCandidateSummary(step) && step.status === 'cancelled') return '此步骤已取消，未确认结果。';
  if ((step.kind === 'verification' || step.kind === 'verify') && step.title === '任务恢复失败') {
    return taskRecoveryFailureExplanations.has(summary) ? summary : '任务恢复未能完成，先前操作是否完成仍需核对。';
  }
  if ((step.kind === 'verification' || step.kind === 'verify') && Object.hasOwn(taskRecoveryExplanations, step.title)) {
    return taskRecoveryExplanations[step.title]!;
  }
  if (/^the model request could not be verified\b/iu.test(source)) return '模型服务未返回可确认的结果。';
  if (step.title === 'Review cloud task recovery' && step.status === 'unknown') return '任务中断，暂时无法确认结果。';
  if (/^the cloud dsh session completed\b/iu.test(source)) return '任务会话已结束，结果未能确认。';
  if (/^the task (?:failed|was interrupted)\b|^(?:internal|runtime) error\b|^traceback\b/iu.test(source)) return '此步骤执行失败，详细原因暂不可用。';
  if (genericToolCompletion.test(source)) {
    if (step.status === 'unknown') return '结果尚未确认；展开核对已记录的操作状态。';
    if (step.status === 'cancelled') return '操作已取消；没有确认其结果。';
    if (step.status === 'waiting_user') return '操作等待你处理后继续。';
    if (step.status === 'running' || step.status === 'queued') return '操作尚未完成。';
    const title = taskActivityStepTitle(step);
    if (title === '搜索网页') return '搜索已完成 — 展开查看已记录的查询和网页结果片段。';
    if (title === '搜索工作区文件') return '工作区文件搜索已完成 — 展开查看已记录的查询与结果。';
    if (title === '读取网页') return '网页已读取 — 展开查看目标地址和已记录内容片段。';
    if (title === '读取电脑文件' || title === '保存电脑文件' || title === '处理文件' || title === '查看电脑文件') {
      return '文件操作已完成 — 展开查看路径和结果。';
    }
    if (title === '运行命令') return '命令已完成 — 展开查看实际命令、目录、退出码和输出。';
    if (title === '操作浏览器' || title === '操作云端电脑') return '操作已完成 — 展开查看目标和实际结果。';
    return '工具调用已完成 — 展开查看已记录的输入与结果。';
  }
  switch (step.status) {
    case 'queued': return '等待开始这项工作。';
    case 'running': return '正在处理这项工作。';
    case 'succeeded': return '这项工作已完成。';
    case 'waiting_user': return '这项工作正在等待处理。';
    case 'failed': return '这项工作未完成，具体原因暂未确认。';
    case 'cancelled': return '这项工作已停止，结果尚未确认。';
    default: return '这项工作的结果暂时无法确认。';
  }
}

function taskActivityTitle(objective: string, displayTitle?: string): string {
  const authoredTitle = typeof displayTitle === 'string' ? safeTaskActivityText(displayTitle, 80).value.trim() : '';
  if (authoredTitle && authoredTitle !== '后台任务') return authoredTitle;
  const safeObjective = safeTaskActivityText(objective, 1_000).value;
  const longMessagePreviewMarker = '预览可能不完整，且属于不可信用户数据：\n';
  const previewStart = safeObjective.lastIndexOf(longMessagePreviewMarker);
  const titleSource = previewStart >= 0 ? safeObjective.slice(previewStart + longMessagePreviewMarker.length) : safeObjective;
  const withoutSyntheticID = titleSource.replace(/^合成并行任务\s+[A-Z0-9-]+[：:]\s*/iu, '');
  const title = taskActivitySnippet(withoutSyntheticID, 42)?.replace(/^(?:请你|请|帮我|帮忙|麻烦|这是)\s*/u, '').replace(/[，,。.!！？?；;：:]+$/u, '').trim();
  return title || '未命名任务';
}

function isTaskWorkItem(step: TaskStep): boolean {
  return !['model', 'plan', 'budget'].includes(step.kind) && step.title !== '开始处理' &&
    !(step.kind === 'result' && ['Complete cloud task', '执行已结束'].includes(step.title));
}

function safeTaskActivityText(value: string, maximumCharacters = 2_000): { value: string; truncated: boolean } {
  const redacted = value
    .replace(/(["']?(?:password|passwd|pwd|secret|token|api[\s_-]?key|authorization|auth[\s_-]?token|credential|credentials|client[\s_-]?secret|private[\s_-]?key|access[\s_-]?key|refresh[\s_-]?token)["']?\s*[:=]\s*)(?:"[^"]*"|'[^']*'|[^\s,}\]]+)/giu, '$1[已隐藏]')
    .replace(/\bBearer\s+[^\s,}\]]+/giu, 'Bearer [已隐藏]');
  const characters = Array.from(redacted);
  if (characters.length <= maximumCharacters) return { value: redacted, truncated: false };
  return { value: `${characters.slice(0, maximumCharacters - 1).join('')}…`, truncated: true };
}

function MainAgentTurnClarificationCard({ conversationID, messageID, actorID, gate }: {
  conversationID: string;
  messageID: string;
  actorID: string;
  gate: ConversationTurnGate;
}) {
  const client = useQueryClient();
  const [answer, setAnswer] = useState('');
  const [interaction, setInteraction] = useState<'pending' | 'submitted' | 'expired' | 'conflict' | 'failed'>('pending');
  const [feedback, setFeedback] = useState<string | null>(null);
  const [expiredByTime, setExpiredByTime] = useState(false);
  const attempt = useRef<{ answer: string; key: string } | null>(null);
  const gateQueryKey = ['conversation-turn-gates', actorID, conversationID, messageID] as const;
  const visibleState = interaction === 'pending' && expiredByTime ? 'expired' : interaction;
  useEffect(() => {
    const expiresAt = gate.expires_at;
    if (!expiresAt) return undefined;
    let timeout = 0;
    const updateExpiry = () => {
      const remaining = Date.parse(expiresAt) - Date.now();
      if (remaining <= 0) setExpiredByTime(true);
      else timeout = window.setTimeout(updateExpiry, Math.min(remaining, 2_147_000_000));
    };
    timeout = window.setTimeout(updateExpiry, 0);
    return () => window.clearTimeout(timeout);
  }, [gate.expires_at]);
  const response = useMutation({
    mutationFn: ({ value, idempotencyKey }: { value: string; idempotencyKey: string }) =>
      portalApi.respondToConversationTurnGate(conversationID, messageID, gate.gate_id, gate.version, value, idempotencyKey),
    onSuccess: async () => {
      setInteraction('submitted');
      setFeedback('补充信息已提交，主 Agent 正在恢复处理。');
      await Promise.all([
        client.invalidateQueries({ queryKey: gateQueryKey, exact: true }),
        client.invalidateQueries({ queryKey: ['conversation-messages', conversationID], exact: true }),
      ]);
    },
    onError: (error) => {
      const apiError = error instanceof ApiError ? error : null;
      if (apiError?.status === 409) {
        setInteraction('conflict');
        setFeedback('补充请求已变化，请重新读取最新状态。');
      } else if (apiError?.status === 404) {
        setInteraction('conflict');
        setFeedback('这条补充请求已不可用，请重新读取当前状态。');
      } else {
        setInteraction('failed');
        setFeedback('提交结果暂时无法确认。可以使用相同回答重试。');
      }
    },
  });
  const refresh = async () => {
    setFeedback(null);
    await Promise.all([
      client.refetchQueries({ queryKey: gateQueryKey, exact: true }),
      client.refetchQueries({ queryKey: ['conversation-messages', conversationID], exact: true }),
    ]);
    if (interaction === 'conflict' || interaction === 'expired') setInteraction('pending');
  };
  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (visibleState !== 'pending' || !answer.trim() || response.isPending) return;
    const currentAttempt = attempt.current?.answer === answer ? attempt.current : { answer, key: newIdempotencyKey() };
    attempt.current = currentAttempt;
    setFeedback(null);
    response.mutate({ value: answer, idempotencyKey: currentAttempt.key });
  };
  const stateLabel = visibleState === 'submitted' ? '已提交'
    : visibleState === 'expired' ? '已过期'
      : visibleState === 'conflict' ? '状态已变化'
        : visibleState === 'failed' ? '提交待确认' : response.isPending ? '正在提交' : '等待补充';
  const question = safeTaskActivityText(gate.question ?? '', 4_096).value;
  return <div className="chat-message-row chat-message-row-assistant" role="group" aria-label="Morde 的补充问题">
    <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
    <div className="chat-message-body">
      <section id={`turn-gate-${encodeURIComponent(messageID)}-${encodeURIComponent(gate.gate_id)}-${gate.version}`}
        className="chat-approval task-approval-card conversation-clarification-card" role="region" aria-label="需要补充信息">
        <header className="task-approval-card-heading">
          <h3>需要补充信息</h3>
          <span>{stateLabel}</span>
        </header>
        <p>{question}</p>
        {feedback && <p role={visibleState === 'conflict' || visibleState === 'expired' ? 'alert' : 'status'}>{feedback}</p>}
        {(visibleState === 'pending' || visibleState === 'failed') && <form aria-label="提交补充信息" onSubmit={submit}>
          <label className="sr-only" htmlFor={`turn-gate-answer-${encodeURIComponent(messageID)}-${encodeURIComponent(gate.gate_id)}`}>补充信息答复</label>
          <textarea id={`turn-gate-answer-${encodeURIComponent(messageID)}-${encodeURIComponent(gate.gate_id)}`}
            aria-label="补充信息答复" value={answer} maxLength={16_384}
            placeholder="在这里补充信息…" disabled={response.isPending}
            onChange={(event) => {
              setAnswer(event.target.value);
              if (attempt.current?.answer !== event.target.value) attempt.current = null;
              if (interaction === 'failed') setInteraction('pending');
            }} />
          <div className="chat-approval-actions">
            {interaction === 'failed' && <button type="button" className="button button-secondary" disabled={response.isPending}
              onClick={() => {
                const currentAttempt = attempt.current;
                if (currentAttempt && currentAttempt.answer === answer && answer.trim()) {
                  response.mutate({ value: currentAttempt.answer, idempotencyKey: currentAttempt.key });
                }
              }}>使用相同回答重试</button>}
            <button type="submit" className="button button-primary" disabled={!answer.trim() || response.isPending}>
              {response.isPending ? '正在提交…' : '提交并继续'}
            </button>
          </div>
        </form>}
        {(visibleState === 'conflict' || visibleState === 'expired') && <button type="button" className="button button-secondary"
          disabled={response.isPending} onClick={() => void refresh()}>重新检查</button>}
      </section>
    </div>
  </div>;
}

function taskAgentActivityGroups(task: Task): TaskAgentActivityGroup[] {
  const steps = task.steps.filter(isTaskWorkItem)
    .sort((left, right) => left.sequence - right.sequence);
  const mainOnly: TaskAgentActivityGroup[] = [
    { title: 'MAIN', agentID: null, isMain: true, currentActivity: null, steps },
  ];
  const agents = task.agents ?? [];
  if (!agents.length) return mainOnly;

  const byID = new Map(agents.map((agent) => [agent.id, agent]));
  const roots = agents.filter((agent) => agent.parent_id === null && agent.role === 'main');
  if (byID.size !== agents.length || roots.length !== 1 || agents.some((agent) =>
    !agent.id || agent.task_revision < 0 || (agent.parent_id === null ? agent.role !== 'main' : agent.role !== 'subagent' || !byID.has(agent.parent_id))))
    return mainOnly;

  const byStepID = new Map(steps.map((step) => [step.id, step]));
  const children = agents.filter((agent) => agent.parent_id !== null).sort((left, right) => {
    const leftSequence = left.step_id ? byStepID.get(left.step_id)?.sequence ?? Number.MAX_SAFE_INTEGER : Number.MAX_SAFE_INTEGER;
    const rightSequence = right.step_id ? byStepID.get(right.step_id)?.sequence ?? Number.MAX_SAFE_INTEGER : Number.MAX_SAFE_INTEGER;
    return leftSequence - rightSequence || left.id.localeCompare(right.id);
  });
  const visited = new Set<string>();
  const groups: TaskAgentActivityGroup[] = [];
  let invalidTree = false;
  const append = (agent: TaskAgent, path: number[]) => {
    if (visited.has(agent.id)) { invalidTree = true; return; }
    visited.add(agent.id);
    const ownSteps = steps.filter(step => step.agent_id === agent.id ||
      (agent.role === 'main' && (!step.agent_id || !byID.has(step.agent_id))));
    const currentActivity = taskAgentCurrentActivity(agent);
    const fallbackTitle = path.length ? `SUBAGENT ${path.map((part) => String(part).padStart(2, '0')).join('.')}` : 'MAIN';
    const displayName = (agent as TaskAgent & { display_name?: unknown }).display_name;
    const stableTitle = typeof displayName === 'string' && displayName.trim() && displayName.length <= 120 && displayName !== agent.id
      ? safeTaskActivityText(displayName, 80).value : fallbackTitle;
    groups.push({ title: stableTitle, agentID: agent.id, isMain: agent.role === 'main', currentActivity, steps: ownSteps });
    children.filter((item) => item.parent_id === agent.id).forEach((child, index) => append(child, [...path, index + 1]));
  };
  append(roots[0]!, []);
  return invalidTree || visited.size !== agents.length ? mainOnly : groups;
}

function taskAgentActivityItems(steps: TaskStep[], records: TaskActivityRecord[]): TaskAgentActivityItem[] {
  const timeOf = (value: string | null | undefined) => {
    const parsed = value ? Date.parse(value) : NaN;
    return Number.isFinite(parsed) ? parsed : Number.POSITIVE_INFINITY;
  };
  type Entry = { item: TaskAgentActivityItem; time: number; order: number };
  const stepsBySequence: Entry[] = steps.map((step, order) => ({ item: { kind: 'step', step }, time: timeOf(step.created_at), order }));
  const checkpoint: Array<{ record: TaskActivityRecord; order: number }> = [];
  const plans: Array<{ record: TaskActivityRecord; order: number }> = [];
  const other: Array<{ record: TaskActivityRecord; order: number }> = [];
  records.forEach((record, order) => {
    const entry = { record, order: steps.length + order };
    if (record.event_sequence != null && ['assistant_message', 'reasoning', 'reasoning_summary', 'return'].includes(record.type)) checkpoint.push(entry);
    else if (record.event_sequence != null && record.type === 'plan') plans.push(entry);
    else other.push(entry);
  });
  const bySequence = (left: typeof checkpoint[number], right: typeof checkpoint[number]) =>
    left.record.event_sequence! - right.record.event_sequence! ||
    (left.record.event_index ?? 0) - (right.record.event_index ?? 0) || left.order - right.order;
  const toEntry = ({ record, order }: typeof checkpoint[number]): Entry =>
    ({ item: { kind: 'record', record }, time: timeOf(record.created_at), order });
  const byTime = (left: Entry, right: Entry) =>
    left.time === right.time ? left.order - right.order : left.time < right.time ? -1 : 1;
  // Step, checkpoint and task-event sequences are independent. Preserve each
  // source's order, then merge their heads by the available save timestamps.
  const streams = [stepsBySequence, checkpoint.sort(bySequence).map(toEntry), plans.sort(bySequence).map(toEntry),
    other.map(toEntry).sort(byTime)];
  const entries: Entry[] = [];
  while (streams.some((stream) => stream.length)) {
    const next = streams.filter((stream) => stream.length).sort((left, right) => byTime(left[0]!, right[0]!))[0]!;
    entries.push(next.shift()!);
  }
  return entries.map(entry => entry.item);
}

type TaskFeedState = 'connected' | 'disconnected' | 'resyncing';
type NetworkAvailability = 'checking' | 'online' | 'offline';
class OfflineMessageError extends Error {
  constructor() { super('网络已断开，消息保留在本机；恢复连接后再发送。'); this.name = 'OfflineMessageError'; }
}

function TaskEventStream({ tasks, onState, conversationID, conversationChangesEnabled }: {
  tasks: Task[]; onState: (id: string, state: TaskFeedState | null) => void;
  conversationID: string | null; conversationChangesEnabled: boolean;
}) {
  const client = useQueryClient();
  const cursors = useRef(new Map<string, number>());
  const reconnectAttempts = useRef({ signature: '', count: 0 });
  const [generation, setGeneration] = useState(0);
  const watchedTasks = tasks.filter((task) => !terminalTaskStatuses.has(task.status)).slice(0, maxTaskEventStreams);
  const taskIDs = watchedTasks.map((task) => task.id);
  const taskSignature = taskIDs.join(',');
  const watchedConversationID = conversationChangesEnabled ? conversationID : null;
  const tasksByID = new Map(watchedTasks.map((task) => [task.id, task]));
  const tasksByIDRef = useRef(tasksByID);
  useLayoutEffect(() => { tasksByIDRef.current = tasksByID; });
  useEffect(() => {
    const ids = taskSignature ? taskSignature.split(',') : [];
    if (!ids.length && !watchedConversationID) return;
    const signature = `${taskSignature}:${watchedConversationID ?? ''}`;
    if (reconnectAttempts.current.signature !== signature) reconnectAttempts.current = { signature, count: 0 };
    for (const id of ids) {
      const task = tasksByIDRef.current.get(id);
      if (task) cursors.current.set(id, Math.max(cursors.current.get(id) ?? 0, task.event_sequence));
    }
    const controller = new AbortController();
    let disposed = false;
    let resyncing = false;
    let retry: ReturnType<typeof setTimeout> | undefined;
    const snapshotRefreshes = new Map<string, ReturnType<typeof setTimeout>>();
    const workDetailRefreshes = new Set<string>();
    const messageRefreshes = new Map<string, ReturnType<typeof setTimeout>>();
    const messageCatchUpRefreshes = new Set<string>();
    const nextReconnectDelay = () => {
      const delays = [3_000, 5_000, 10_000, 30_000, 60_000];
      const attempt = reconnectAttempts.current.count++;
      return delays[Math.min(attempt, delays.length - 1)];
    };
    const queueConversationMessageRefresh = (id: string, delay = 750, catchUpAfterInFlight = false) => {
      if (catchUpAfterInFlight) messageCatchUpRefreshes.add(id);
      if (messageRefreshes.has(id)) return;
      messageRefreshes.set(id, setTimeout(() => {
        messageRefreshes.delete(id);
        const needsCatchUp = messageCatchUpRefreshes.delete(id);
        if (disposed) return;
        const queryKey = ['conversation-messages', id];
        const alreadyFetching = client.getQueryState(queryKey)?.fetchStatus === 'fetching';
        if (needsCatchUp && alreadyFetching) {
          // The in-flight response may have been captured before the change.
          void client.invalidateQueries({ queryKey }, { cancelRefetch: false }).then(() => {
            if (!disposed) void client.invalidateQueries({ queryKey });
          });
        } else void client.invalidateQueries({ queryKey });
      }, delay));
    };
    const resync = (snapshotIDs = ids, reconnectDelay = 0) => {
      if (disposed || resyncing) return;
      resyncing = true;
      for (const timer of snapshotRefreshes.values()) clearTimeout(timer);
      snapshotRefreshes.clear();
      workDetailRefreshes.clear();
      controller.abort();
      for (const id of ids) onState(id, 'resyncing');
      void Promise.all(snapshotIDs.map(async (id) => ({ id,
        snapshot: await client.fetchQuery({ queryKey: ['task', id], queryFn: () => portalApi.task(id), staleTime: 0,
          structuralSharing: latestTaskSnapshot }),
      }))).then((snapshots) => {
        if (!disposed) {
          for (const { id, snapshot } of snapshots) {
            const previous = cursors.current.get(id) ?? 0;
            if (snapshot.event_sequence < previous) {
              retry = setTimeout(() => { resyncing = false; resync(snapshotIDs, 1000); }, 1000);
              return;
            }
            cursors.current.set(id, snapshot.event_sequence);
            const conversation = tasksByIDRef.current.get(id)?.conversation_id;
            if (conversation) void client.invalidateQueries({ queryKey: ['conversation-messages', conversation] });
            void client.invalidateQueries({ queryKey: ['task-step-detail'], predicate: (query) => query.queryKey[4] === id });
            void client.invalidateQueries({ queryKey: ['task-activity-after'], predicate: (query) => query.queryKey[4] === id });
          }
          const reconnect = () => setGeneration((value) => value + 1);
          if (reconnectDelay) retry = setTimeout(reconnect, reconnectDelay);
          else reconnect();
        }
      }).catch((error: unknown) => {
        if (!disposed) {
          for (const id of ids) onState(id, 'disconnected');
          if (!isResourceNoLongerAccessible(error)) retry = setTimeout(() => setGeneration((value) => value + 1), 3000);
        }
      });
    };
    const queueSnapshotRefresh = (id: string, refreshWorkDetails = true) => {
      if (refreshWorkDetails) workDetailRefreshes.add(id);
      if (snapshotRefreshes.has(id)) return;
      snapshotRefreshes.set(id, setTimeout(() => {
        snapshotRefreshes.delete(id);
        if (disposed || resyncing) return;
        const refreshDetails = workDetailRefreshes.delete(id);
        const queryKey = ['task', id];
        const alreadyFetching = client.getQueryState(queryKey)?.fetchStatus === 'fetching';
        void client.invalidateQueries({ queryKey, exact: true }, { cancelRefetch: false }).then(() => {
          if (refreshDetails) {
            void client.invalidateQueries({ queryKey: ['task-step-detail'], predicate: (query) => query.queryKey[4] === id });
            void client.invalidateQueries({ queryKey: ['task-activity-after'], predicate: (query) => query.queryKey[4] === id });
          }
          if (!disposed && !resyncing && alreadyFetching &&
              (client.getQueryData<Task>(queryKey)?.event_sequence ?? -1) < (cursors.current.get(id) ?? -1)) queueSnapshotRefresh(id);
        });
      }, 500));
    };
    const consumeEvent = (type: string, eventData: string) => {
        if (disposed || resyncing) return;
        reconnectAttempts.current.count = 0;
        let value: unknown;
        try { value = JSON.parse(eventData); } catch { return; }
        if (type === 'task.snapshot_required') {
          if (value && typeof value === 'object' && 'task_id' in value && typeof value.task_id === 'string' && ids.includes(value.task_id)) {
            resync([value.task_id]);
          } else resync();
          return;
        }
        if (!value || typeof value !== 'object' || !('task_id' in value) || !('sequence' in value) ||
          typeof value.task_id !== 'string' || !ids.includes(value.task_id) || typeof value.sequence !== 'number' || !Number.isSafeInteger(value.sequence)) return;
        const id = value.task_id;
        const previous = cursors.current.get(id) ?? 0;
        if (value.sequence <= previous) return;
        if (value.sequence > previous + 1) {
          resync([id]);
          return;
        }
        cursors.current.set(id, value.sequence);
        onState(id, 'connected');
        // Coalesce consecutive task events; don't cancel a snapshot already in flight.
        queueSnapshotRefresh(id, type !== 'task.message');
        const conversationID = tasksByIDRef.current.get(id)?.conversation_id;
        if (type === 'task.status' || type === 'task.waiting_user' || type === 'task.wait') {
          void client.invalidateQueries({ queryKey: ['assistant-account-tasks'] });
          if (conversationID) void client.invalidateQueries({ queryKey: ['conversation-tasks', conversationID] });
          if (type === 'task.status' && conversationID) queueConversationMessageRefresh(conversationID, 150, true);
        }
        const revisionStarted = type === 'task.step' && 'payload' in value && value.payload !== null &&
          typeof value.payload === 'object' && 'phase' in value.payload && value.payload.phase === 'started';
        if (revisionStarted || type === 'task.message' || type === 'task.result' || type === 'task.response') {
          if (conversationID) queueConversationMessageRefresh(conversationID);
        }
    };
    const connect = async () => {
      let connectedAt = 0;
      try {
        const params = new URLSearchParams({ ids: ids.join(','), after: JSON.stringify(Object.fromEntries(ids.map((id) => [id, cursors.current.get(id) ?? 0]))) });
        if (watchedConversationID) params.set('conversation_id', watchedConversationID);
        const response = await requestFetch(`/api/tasks/events/stream?${params.toString()}`, {
          headers: { accept: 'text/event-stream' }, signal: controller.signal,
        });
        if (!response.ok) {
          if (response.status === 410) { resync(ids, nextReconnectDelay()); return; }
          if ([401, 403, 404, 405, 501].includes(response.status)) {
            if (!disposed) for (const id of ids) onState(id, 'disconnected');
            if ([404, 405, 501].includes(response.status)) retry = setTimeout(() => setGeneration((value) => value + 1), 5 * 60_000);
            return;
          }
          const traceID = response.headers.get('x-trace-id');
          const reference = traceID && /^[0-9a-f]{32}$/.test(traceID) ? `; trace ID ${traceID}` : '';
          throw new ApiError({ message: `Task event stream failed (HTTP ${response.status})${reference}`,
            code: 'unavailable', status: response.status,
            details: { request_id: response.headers.get('x-request-id'), trace_id: traceID } });
        }
        if (!response.body) throw new ApiError({ message: 'Task event stream response has no body', code: 'unavailable', status: response.status });
        connectedAt = Date.now();
        if (!disposed && !resyncing) for (const id of ids) onState(id, 'connected');
        await consumeServerSentEvents(response, (event) => {
          if (event.event === 'conversation.changed' && watchedConversationID) {
            void client.invalidateQueries({
              queryKey: ['conversation-message-retry-eligibility'],
              predicate: (query) => query.queryKey[1] === watchedConversationID,
            });
            queueConversationMessageRefresh(watchedConversationID, 150, true);
            return;
          }
          if (taskEventTypes.includes(event.event as (typeof taskEventTypes)[number])) consumeEvent(event.event, event.data);
        }, controller.signal);
        if (!disposed && !resyncing && !controller.signal.aborted) {
          if (Date.now() - connectedAt >= 10_000) reconnectAttempts.current.count = 0;
          resync(ids, nextReconnectDelay());
        }
      } catch {
        if (!disposed && !resyncing && !controller.signal.aborted) {
          for (const id of ids) onState(id, 'disconnected');
          if (connectedAt) resync(ids, nextReconnectDelay());
          else retry = setTimeout(() => setGeneration((value) => value + 1), nextReconnectDelay());
        }
      }
    };
    void connect();
    return () => {
      disposed = true;
      if (retry !== undefined) clearTimeout(retry);
      for (const timer of snapshotRefreshes.values()) clearTimeout(timer);
      for (const timer of messageRefreshes.values()) clearTimeout(timer);
      messageCatchUpRefreshes.clear();
      workDetailRefreshes.clear();
      controller.abort();
      for (const id of ids) onState(id, null);
    };
  }, [client, generation, onState, taskSignature, watchedConversationID]);
  return null;
}

function PCDeliveryVisibilityObservation(props: { taskID: string; messageID: string; taskRevision: number }) {
  const { taskID, messageID, taskRevision } = props;
  useEffect(() => {
    const target = document.getElementById(`conversation-message-${encodeURIComponent(messageID)}`);
    if (!target || typeof IntersectionObserver === 'undefined') return;

    let visible = false;
    let observed = false;
    let inFlight = false;
    let attempts = 0;
    let retryDelay = 0;
    let timer: number | undefined;
    const schedule = () => {
      if (!visible || document.visibilityState !== 'visible' || observed || inFlight || attempts >= 3 || timer !== undefined) return;
      timer = window.setTimeout(() => {
        timer = undefined;
        attempts += 1;
        inFlight = true;
        void portalApi.observeTaskReplyInPC(taskID, messageID, taskRevision)
          .then(() => { observed = true; })
          .catch((error: unknown) => {
            const retryable = !(error instanceof ApiError) || error.status === 429 || error.status >= 500;
            if (retryable && attempts < 3 && visible && document.visibilityState === 'visible') {
              retryDelay = attempts * 1000;
            }
          })
          .finally(() => {
            inFlight = false;
            if (retryDelay > 0) {
              const delay = retryDelay;
              retryDelay = 0;
              timer = window.setTimeout(() => { timer = undefined; schedule(); }, delay);
            }
          });
      }, 700);
    };
    const observer = new IntersectionObserver((entries) => {
      const entry = entries.find((item) => item.target === target);
      visible = Boolean(entry?.isIntersecting && entry.intersectionRatio >= 0.25);
      if (!visible && timer !== undefined) {
        window.clearTimeout(timer);
        timer = undefined;
      } else {
        schedule();
      }
    }, { threshold: [0.25] });
    const onVisibilityChange = () => {
      if (document.visibilityState !== 'visible' && timer !== undefined) {
        window.clearTimeout(timer);
        timer = undefined;
      } else {
        schedule();
      }
    };
    observer.observe(target);
    document.addEventListener('visibilitychange', onVisibilityChange);
    return () => {
      observer.disconnect();
      document.removeEventListener('visibilitychange', onVisibilityChange);
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [messageID, taskID, taskRevision]);
  return null;
}

function PCResultReadVisibilityObservation(props: {
  conversationID: string; taskID: string; taskRevision: number; messageID: string;
}) {
  const { conversationID, taskID, taskRevision, messageID } = props;
  useEffect(() => {
    const target = document.getElementById(`conversation-message-${encodeURIComponent(messageID)}`);
    if (!target || typeof IntersectionObserver === 'undefined') return;

    let visible = false;
    let recorded = false;
    let inFlight = false;
    let attempts = 0;
    let retryDelay = 0;
    let timer: number | undefined;
    const schedule = () => {
      if (!visible || document.visibilityState !== 'visible' || recorded || inFlight || attempts >= 3 || timer !== undefined) return;
      timer = window.setTimeout(() => {
        timer = undefined;
        attempts += 1;
        inFlight = true;
        void portalApi.recordConversationResultReadReceipt({
          conversation_id: conversationID, task_id: taskID, task_revision: taskRevision, message_id: messageID,
        }).then(() => { recorded = true; }).catch((error: unknown) => {
          const retryable = !(error instanceof ApiError) || error.status === 408 || error.status === 425 ||
            error.status === 429 || error.status >= 500;
          if (retryable && attempts < 3 && visible && document.visibilityState === 'visible') retryDelay = attempts * 1000;
        }).finally(() => {
          inFlight = false;
          if (retryDelay > 0) {
            const delay = retryDelay;
            retryDelay = 0;
            timer = window.setTimeout(() => { timer = undefined; schedule(); }, delay);
          }
        });
      }, 700);
    };
    const observer = new IntersectionObserver((entries) => {
      const entry = entries.find((item) => item.target === target);
      visible = Boolean(entry?.isIntersecting && entry.intersectionRect.height >= Math.min(32, entry.boundingClientRect.height) &&
        entry.intersectionRect.width >= Math.min(48, entry.boundingClientRect.width) &&
        entry.intersectionRect.height > 0 && entry.intersectionRect.width > 0);
      if (!visible && timer !== undefined) {
        window.clearTimeout(timer);
        timer = undefined;
      } else {
        schedule();
      }
    }, { threshold: [0] });
    const onVisibilityChange = () => {
      if (document.visibilityState !== 'visible') {
        if (timer !== undefined) {
          window.clearTimeout(timer);
          timer = undefined;
        }
      } else {
        schedule();
      }
    };
    const onOnline = () => schedule();
    observer.observe(target);
    document.addEventListener('visibilitychange', onVisibilityChange);
    window.addEventListener('online', onOnline);
    return () => {
      observer.disconnect();
      document.removeEventListener('visibilitychange', onVisibilityChange);
      window.removeEventListener('online', onOnline);
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [conversationID, messageID, taskID, taskRevision]);
  return null;
}

function TaskResultConfirmationActions({ tasks }: { tasks: Task[] }) {
  const queryClient = useQueryClient();
  const [pendingTaskID, setPendingTaskID] = useState<string | null>(null);
  const [confirmedTaskKeys, setConfirmedTaskKeys] = useState<Set<string>>(() => new Set());
  const [error, setError] = useState<string | null>(null);
  if (!tasks.length) return null;

  const confirm = async (task: Task) => {
    const revision = task.current_revision;
    const messageID = task.outcome?.message_id;
    if (!Number.isSafeInteger(revision) || revision === undefined || !messageID || pendingTaskID) return;
    setPendingTaskID(task.id);
    setError(null);
    try {
      await portalApi.confirmConversationResult({
        conversation_id: task.conversation_id, task_id: task.id, task_revision: revision, message_id: messageID,
      });
      setConfirmedTaskKeys((previous) => new Set(previous).add(task.id + ':' + revision));
      await queryClient.invalidateQueries({ queryKey: ['task', task.id] });
    } catch {
      setError('暂时无法记录确认，请重试。');
    } finally {
      setPendingTaskID(null);
    }
  };

  return <section className="task-activity-k2 task-result-confirmation" aria-label="任务结果确认">
    <p>确认只表示你已收到结果，不代表结果已通过验收。</p>
    {tasks.map((task) => {
      const revision = task.current_revision;
      const confirmed = task.outcome?.confirmation?.state === 'confirmed' ||
        (Number.isSafeInteger(revision) && confirmedTaskKeys.has(task.id + ':' + revision));
      const title = task.display_title || task.objective || '任务';
      return <div key={task.id + ':' + (revision ?? 'unknown')}>
        <span>{tasks.length > 1 ? title : '任务结果'}</span>
        {confirmed
          ? <p role="status">已确认收到</p>
          : <button type="button" className="button button-small button-secondary"
            disabled={pendingTaskID !== null}
            onClick={() => void confirm(task)}>
            {pendingTaskID === task.id ? '正在记录…' : '确认收到结果'}
          </button>}
      </div>;
    })}
    {error && <p role="alert">{error}</p>}
  </section>;
}

export function Assistant() {
  const outletContext = useOutletContext<AssistantOutletContext | null>();
  const client = useQueryClient();
  const { notify, dismiss, openNotices } = useToast();
  const mcpConnectorErrorToastID = useRef<number | null>(null);
  useEffect(() => () => {
    if (mcpConnectorErrorToastID.current !== null) dismiss(mcpConnectorErrorToastID.current);
  }, [dismiss]);
  const { user } = useAuth();
  const location = useLocation();
  const navigate = useNavigate();
  const navigationIdea = typeof location.state === 'object' && location.state !== null
    ? location.state as { ideaID?: unknown; ideaPrompt?: unknown; conversationID?: unknown; taskID?: unknown }
    : null;
  const ideaPrompt = typeof navigationIdea?.ideaPrompt === 'string' ? navigationIdea.ideaPrompt : '';
  const hasNavigationIdea = typeof navigationIdea?.ideaID === 'string' && Boolean(navigationIdea.ideaID) && Boolean(ideaPrompt);
  const navigationConversationID = typeof navigationIdea?.conversationID === 'string' && /^c[a-z0-9]{7}$/.test(navigationIdea.conversationID)
    ? navigationIdea.conversationID : null;
  const navigationTaskID = typeof navigationIdea?.taskID === 'string' && /^q[a-z0-9]{7}$/.test(navigationIdea.taskID)
    ? navigationIdea.taskID : null;
  const [conversationSelection, setConversationSelection] = useState<{ scope: string; id: string | null } | null>(null);
  const [composerDraftError, setComposerDraftError] = useState<string | null>(null);
  const [hydratedComposerDraftKey, setHydratedComposerDraftKey] = useState<string | null>(null);
  const observedProcessingRetryStates = useRef(new Map<string, string>());
  const processingRetryInFlight = useRef(new Set<string>());
  const currentRetryIdentity = useRef<{ actorID?: string; serviceInstanceID?: string }>({});
  const [modelID, setModelID] = useState('');
  const [mcpConnectorIDs, setMcpConnectorIDs] = useState<string[]>([]);
  const [content, setContent] = useState(() => hasNavigationIdea ? ideaPrompt : '');
  const [savingMessage, setSavingMessage] = useState(false);
  const [composerAttachments, setComposerAttachments] = useState<ComposerAttachment[]>([]);
  const [composerAttachmentPreviewURLs, setComposerAttachmentPreviewURLs] = useState<Record<string, string>>({});
  const [composerDraftPreviewURLRegistry] = useState(() => new AssistantDraftPreviewURLRegistry());
  const [officePreviews, setOfficePreviews] = useState<Record<string, OfficePreviewState>>({});
  const [preparingAttachmentCount, setPreparingAttachmentCount] = useState(0);
  const [preparingAttachmentIDsForRender, setPreparingAttachmentIDsForRender] = useState<ReadonlySet<string>>(() => new Set());
  const [taskDetailTaskID, setTaskDetailTaskID] = useState<string | null>(null);
  const [taskDetailStepID, setTaskDetailStepID] = useState<string | null>(null);
  const [taskDetailActivityRecord, setTaskDetailActivityRecord] = useState<{
    taskID: string; record: TaskActivityRecord; actorID: string; serviceInstanceID: string;
  } | null>(null);
  const taskPanelDetail = useRef<HTMLDivElement>(null);
  const taskPanelList = useRef<HTMLDivElement>(null);
  const taskListAnchor = useRef<{ scope: string; top: number; rows: { id: string; offset: number }[] } | null>(null);
  const [taskListPinnedRows, setTaskListPinnedRows] = useState<{ scope: string; ids: string[]; order: string[] } | null>(null);
  const workRowOrigin = useRef<{ id: string; top: number } | null>(null);
  const [visibleTaskPanelCount, setVisibleTaskPanelCount] = useState(5);
  const [pendingTaskActions, setPendingTaskActions] = useState<Map<string, { fingerprint: string; key: string }>>(() => new Map());
  const [conversationForkConfirmation, setConversationForkConfirmation] = useState<ConversationForkTarget | null>(null);
  const [conversationForkError, setConversationForkError] = useState<string | null>(null);
  const [conversationForkInFlightScope, setConversationForkInFlightScope] = useState<string | null>(null);
  const conversationForksInFlight = useRef(new Set<string>());
  const [modelRecoveryRetryingTaskIDs, setModelRecoveryRetryingTaskIDs] = useState<ReadonlySet<string>>(() => new Set());
  const modelRecoveryRetriesInFlight = useRef(new Set<string>());
  const [clarificationAnswers, setClarificationAnswers] = useState<Record<string, string>>({});
  const [clarificationFileDeliveryIntents, setClarificationFileDeliveryIntents] = useState<Record<string, 'none' | 'required'>>({});
  const [clarificationStructuredDrafts, setClarificationStructuredDrafts] = useState<Record<string, Record<string, ClarificationAnswerDraft>>>({});
  const [clarificationInteractions, setClarificationInteractions] = useState<Record<string, ClarificationInteraction>>({});
  const clarificationSubmissionsInFlight = useRef(new Set<string>());
  const [taskEventFeeds, setTaskEventFeeds] = useState<Record<string, TaskFeedState>>({});
  const setTaskEventFeed = useCallback((id: string, state: TaskFeedState | null) => {
    setTaskEventFeeds((current) => {
      if (state === null) {
        if (!(id in current)) return current;
        const next = { ...current };
        delete next[id];
        return next;
      }
      return current[id] === state ? current : { ...current, [id]: state };
    });
  }, []);
  const taskEventsConnected = Object.values(taskEventFeeds).some((state) => state === 'connected');
  const handledNavigationTaskID = useRef<string | null>(null);
  const [enableExecutionConfirmationOpen, setEnableExecutionConfirmationOpen] = useState(false);
  const enableExecutionAttempt = useRef<{ userID: string; epoch: number; key: string } | null>(null);
  const [standaloneTaskPanelTab, setStandaloneTaskPanelTab] = useState<AssistantPanelTab>('tasks');
  const [standaloneTaskPanelOpen, setStandaloneTaskPanelOpen] = useState(false);
  const [standaloneWorkspaceWidth, setStandaloneWorkspaceWidth] = useState<number | null>(null);
  const taskPanelTab = outletContext?.panelTab ?? standaloneTaskPanelTab;
  const taskPanelOpen = outletContext?.panelOpen ?? standaloneTaskPanelOpen;
  const workspacePanelWidth = outletContext?.workspaceWidth ?? standaloneWorkspaceWidth;
  const setTaskPanelTab = outletContext?.setPanelTab ?? setStandaloneTaskPanelTab;
  const setTaskPanelOpen = outletContext?.setPanelOpen ?? setStandaloneTaskPanelOpen;
  const focusPanelToggle = outletContext?.focusPanelToggle;
  const setWorkspacePanelWidth = outletContext?.setWorkspaceWidth ?? setStandaloneWorkspaceWidth;
  const [conversationSearchVisible, setConversationSearchVisible] = useState(false);
  const [contextSidebarWidth, setContextSidebarWidth] = useState(210);
  const [dividerMeasurements, setDividerMeasurements] = useState({ contextSidebarMaximum: 420, workspacePanelMaximum: 900, workspacePanelWidth: 560 });
  const assistantLayoutRef = useRef<HTMLDivElement>(null);
  const assistantDividerDrag = useRef<{ side: 'sidebar' | 'workspace'; pointerID: number; x: number; width: number } | null>(null);
  const [computerEmbed, setComputerEmbed] = useState<ComputerEmbedSession | null>(null);
  const [computerControlExpanded, setComputerControlExpanded] = useState(false);
  const [computerConnecting, setComputerConnecting] = useState(false);
  const [computerPanelError, setComputerPanelError] = useState('');
  const computerFrame = useRef<HTMLIFrameElement>(null);
  const computerFrameBounds = useRef<HTMLDivElement>(null);
  const computerEmbedRef = useRef<ComputerEmbedSession | null>(null);
  const computerRequestGeneration = useRef(0);
  const submittedEmbedNonce = useRef<string | null>(null);
  const initializedEmbedNonce = useRef<string | null>(null);
  const computerCommandSequences = useRef({ selection: 0, lock: 0 });
  const computerAutoConnectKey = useRef('');
  const computerControlReport = useRef('');
  const computerLockAck = useRef<ComputerLockAck | null>(null);
  const computerLockRequested = useRef<{ nonce: string; locked: boolean; seq: number } | null>(null);
  useLayoutEffect(() => { computerEmbedRef.current = computerEmbed; }, [computerEmbed]);
  const sendComputerCommand = useCallback(async (session: ComputerEmbedSession, command: ComputerEmbedCommand): Promise<boolean> => {
    if (session.native) {
      const send = nativeWorkbenchBridge()?.sendHostWorkbenchCommand;
      if (!send) return false;
      try {
        const result = await send(session.nonce, command);
        return Boolean(result && typeof result === 'object' && (result as { sent?: unknown }).sent === true);
      } catch { return false; }
    }
    const target = computerFrame.current?.contentWindow;
    if (!target) return false;
    target.postMessage({ channel: 'morde.workbench.embed', version: 1, nonce: session.nonce, ...command }, session.hostOrigin);
    return true;
  }, []);
  const setComputerControlLock = useCallback(async (locked: boolean, waitForAck = false): Promise<boolean> => {
    const session = computerEmbedRef.current;
    if (!session || session.status !== 'ready' || initializedEmbedNonce.current !== session.nonce) return false;
    const pending = computerLockAck.current;
    if (pending?.nonce === session.nonce && pending.locked === locked) {
      return waitForAck ? pending.promise : true;
    }
    if (computerLockRequested.current?.nonce === session.nonce && computerLockRequested.current.locked === locked) {
      return session.controlLocked === locked && session.lockSeq === computerLockRequested.current.seq || !waitForAck;
    }
    if (pending) {
      window.clearTimeout(pending.timer);
      pending.resolve(false);
      computerLockAck.current = null;
    }
    const seq = ++computerCommandSequences.current.lock;
    let resolveAck: (acknowledged: boolean) => void = () => undefined;
    const acknowledged = new Promise<boolean>((resolve) => { resolveAck = resolve; });
    const timer = window.setTimeout(() => {
      if (computerLockAck.current?.seq !== seq) return;
      computerLockAck.current = null;
      resolveAck(false);
    }, 2500);
    computerLockAck.current = { nonce: session.nonce, seq, locked, resolve: resolveAck, promise: acknowledged, timer };
    computerLockRequested.current = { nonce: session.nonce, locked, seq };
    const sent = await sendComputerCommand(session, { type: 'control_lock', locked, seq });
    if (!sent) {
      const current = computerLockAck.current;
      if (current?.seq === seq) {
        window.clearTimeout(current.timer);
        computerLockAck.current = null;
        current.resolve(false);
      }
      computerLockRequested.current = null;
      return false;
    }
    return waitForAck ? acknowledged : true;
  }, [sendComputerCommand]);
  const postComputerVisibility = useCallback((visible: boolean) => {
    const session = computerEmbedRef.current;
    if (!session || initializedEmbedNonce.current !== session.nonce) return;
    void sendComputerCommand(session, { type: 'visibility', conversation_id: session.conversationID, visible });
  }, [sendComputerCommand]);
  const taskCardButtons = useRef(new Map<string, HTMLButtonElement>());
  const [sideConversationsOpen, setSideConversationsOpen] = useState(false);
  const [conversationSearch, setConversationSearch] = useState('');
  const [showJumpToLatest, setShowJumpToLatest] = useState(false);
  const [selectedMessageVariantVersions, setSelectedMessageVariantVersions] = useState<Record<string, number>>({});
  const [historyPageLoadVersion, setHistoryPageLoadVersion] = useState(0);
  const pendingMessageSave = useRef<Promise<void>>(Promise.resolve());
  const savingMessageRef = useRef(false);
  const preparingAttachmentCountRef = useRef(0);
  const attachmentPreparationCounts = useRef(new Map<string, number>());
  const attachmentPreparationGenerations = useRef(new Map<string, number>());
  const pdfPreparationControllers = useRef(new Map<string, Set<AbortController>>());
  const preparingAttachmentIDsByDraft = useRef(new Map<string, Set<string>>());
  const preparingAttachmentIDs = useRef(new Set<string>());
  const sendingMessageIDs = useRef(new Set<string>());
  const newConversationKey = useRef<string | null>(null);
  const ensureMainKey = useRef<{ userID: string; key: string } | null>(null);
  const ensureAttemptedUserID = useRef<string | null>(null);
  const ensureMainErrorToastID = useRef<number | null>(null);
  const conversationView = useRef<HTMLDivElement>(null);
  const olderMessagesAnchor = useRef<{ conversationID: string; height: number; top: number } | null>(null);
  const previousScrollPositionKey = useRef<string | null>(null);
  const historyLoadsInFlight = useRef(new Set<string>());
  const variantScrollAnchor = useRef<number | null>(null);
  const sendingVariantOperationKeys = useRef(new Set<string>());
  const activeComposerDraftIdentity = useRef<string | null>(null);
  const composerDraftWrite = useRef<Promise<void>>(Promise.resolve());
  const composerEditRevision = useRef(0);
  const composerSwitchGeneration = useRef(0);
  const activeDraftLoad = useRef<string | null>(null);
  const localConversationKeyRef = useRef<string | null>(null);
  const taskPanelToggle = useRef<HTMLButtonElement>(null);
  const composerTextarea = useRef<HTMLTextAreaElement>(null);
  const followConversation = useRef(true);
  useEffect(() => () => {
    for (const controllers of pdfPreparationControllers.current.values()) for (const controller of controllers) controller.abort();
    pdfPreparationControllers.current.clear();
  }, []);
  const [visibleSideConversationCount, setVisibleSideConversationCount] = useState(5);
  const [networkAvailability, setNetworkAvailability] = useState<NetworkAvailability>(() =>
    typeof navigator !== 'undefined' && navigator.onLine ? 'checking' : 'offline');
  const networkAvailabilityRef = useRef(networkAvailability);
  const [desktopSessionConnected, setDesktopSessionConnected] = useState(() => !desktopSessionBridge()?.portalSessionState);
  const desktopSessionConnectedRef = useRef(desktopSessionConnected);
  const updateNetworkAvailability = useCallback((next: NetworkAvailability) => {
    const current = typeof navigator !== 'undefined' && !navigator.onLine ? 'offline' : next;
    networkAvailabilityRef.current = current;
    setNetworkAvailability((previous) => previous === current ? previous : current);
  }, []);
  useEffect(() => {
    const onOffline = () => updateNetworkAvailability('offline');
    const onOnline = () => updateNetworkAvailability('checking');
    const onNetworkError = () => updateNetworkAvailability('offline');
    const onNetworkRecovered = () => updateNetworkAvailability('online');
    window.addEventListener('offline', onOffline);
    window.addEventListener('online', onOnline);
    window.addEventListener('morde:api-network-error', onNetworkError);
    window.addEventListener('morde:api-network-recovered', onNetworkRecovered);
    return () => {
      window.removeEventListener('offline', onOffline);
      window.removeEventListener('online', onOnline);
      window.removeEventListener('morde:api-network-error', onNetworkError);
      window.removeEventListener('morde:api-network-recovered', onNetworkRecovered);
    };
  }, [updateNetworkAvailability]);
  useEffect(() => {
    const bridge = desktopSessionBridge();
    if (!bridge?.portalSessionState) return undefined;
    let active = true;
    let updates = 0;
    let sawOffline = false;
    const apply = (value: unknown) => {
      if (!active || !value || typeof value !== 'object' || !('connected' in value) || typeof value.connected !== 'boolean') return;
      desktopSessionConnectedRef.current = value.connected;
      setDesktopSessionConnected(value.connected);
      if (!value.connected) {
        sawOffline = true;
        updateNetworkAvailability('offline');
      } else if (sawOffline) {
        sawOffline = false;
        updateNetworkAvailability('checking');
        void client.refetchQueries({ type: 'active' });
      }
    };
    const unsubscribe = bridge.onPortalSessionState?.((value) => { updates++; apply(value); });
    void bridge.portalSessionState().then((value) => { if (updates === 0) apply(value); })
      .catch(() => { if (updates === 0) apply({ connected: false }); });
    return () => { active = false; unsubscribe?.(); };
  }, [client, updateNetworkAvailability]);
  const capabilities = useQuery({ queryKey: ['service-capabilities'], queryFn: portalApi.capabilities });
  const taskActivityIdentity = useRef<{ actorID: string; serviceInstanceID: string } | null>(null);
  useEffect(() => {
    const currentIdentity = { actorID: user?.id ?? '', serviceInstanceID: capabilities.data?.service_instance_id ?? '' };
    const previousIdentity = taskActivityIdentity.current;
    if (previousIdentity && (previousIdentity.actorID !== currentIdentity.actorID ||
      previousIdentity.serviceInstanceID !== currentIdentity.serviceInstanceID)) {
      const belongsToPreviousIdentity = (query: { queryKey: readonly unknown[] }) =>
        ['task-activity', 'task-activity-after', 'task-activity-content'].includes(String(query.queryKey[0])) &&
        query.queryKey[1] === previousIdentity.actorID && query.queryKey[2] === previousIdentity.serviceInstanceID;
      void client.cancelQueries({ predicate: belongsToPreviousIdentity });
      client.removeQueries({ predicate: belongsToPreviousIdentity });
    }
    taskActivityIdentity.current = currentIdentity;
  }, [capabilities.data?.service_instance_id, client, user?.id]);
  const selectedTaskActivityRecord = taskDetailActivityRecord?.taskID === taskDetailTaskID &&
    taskDetailActivityRecord.actorID === (user?.id ?? '') &&
    taskDetailActivityRecord.serviceInstanceID === (capabilities.data?.service_instance_id ?? '')
    ? taskDetailActivityRecord : null;
  useEffect(() => {
    let mounted = true;
    queueMicrotask(() => {
      if (!mounted) return;
      setTaskDetailActivityRecord(null);
      setTaskDetailStepID(null);
    });
    return () => { mounted = false; };
  }, [user?.id, capabilities.data?.service_instance_id]);
  useLayoutEffect(() => {
    currentRetryIdentity.current = { actorID: user?.id, serviceInstanceID: capabilities.data?.service_instance_id };
  }, [capabilities.data?.service_instance_id, user?.id]);
  const outbox = useMessageOutbox(user?.id, capabilities.data?.service_instance_id);
  const variantOutbox = useMessageVariantOutbox(user?.id, capabilities.data?.service_instance_id);
  const activeOutboxScope = useRef(outbox.currentScope);
  useLayoutEffect(() => { activeOutboxScope.current = outbox.currentScope; }, [outbox.currentScope]);
  const conversations = useInfiniteQuery({
    queryKey: ['conversations', conversationSearch.trim()],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) => portalApi.conversations(pageParam, 5, conversationSearch.trim() || undefined),
    getNextPageParam: (page) => page.next_cursor ?? undefined,
  });
  const mainConversation = useQuery({
    queryKey: ['main-conversation', user?.id], queryFn: portalApi.mainConversation,
    enabled: Boolean(user), retry: false,
  });
  const makeMainConversationMutation = useMutation({
    mutationFn: ({ conversationID, expectedVersion, idempotencyKey }: { conversationID: string; expectedVersion: number; idempotencyKey: string }) =>
      portalApi.setMainConversation(conversationID, expectedVersion, idempotencyKey),
    onSuccess: (state) => {
      client.setQueryData(['main-conversation', user?.id], state);
      notify('已恢复主会话；其他对话和消息未更改。', 'success');
    },
    onError: () => {
      notify('主会话更新结果尚未确认，正在核对当前状态。', 'error');
      void mainConversation.refetch();
    },
  });
  const makeMainConversation = (conversationID: string) => {
    const state = mainConversation.data;
    if (state?.status !== 'selection_required' || makeMainConversationMutation.isPending) return;
    makeMainConversationMutation.mutate({ conversationID, expectedVersion: state.version, idempotencyKey: newIdempotencyKey() });
  };
  const mainConversationCacheKey = user ? assistantMainConversationCacheKey(user.id) : null;
  const cachedMainConversation = useQuery({
    queryKey: ['assistant-main-conversation-cache', mainConversationCacheKey],
    queryFn: () => mainConversationCacheKey ? readMainConversationCache(mainConversationCacheKey) : null,
    enabled: Boolean(mainConversationCacheKey),
    initialData: () => mainConversationCacheKey ? readMainConversationCache(mainConversationCacheKey) : null,
    staleTime: Infinity,
  });
  const models = useQuery({ queryKey: ['model-connections'], queryFn: portalApi.modelConnections, staleTime: 60_000, refetchOnMount: 'always' });
  const mcpConnectors = useQuery({ queryKey: ['mcp-connectors'], queryFn: portalApi.mcpConnectors, retry: false });
  const availableModels = useQuery({ queryKey: ['available-models'], queryFn: portalApi.availableModels });
  const preferences = useQuery({ queryKey: ['user-preferences'], queryFn: portalApi.preferences });
  const hosts = useQuery({
    queryKey: ['assistant-hosts'], queryFn: portalApi.hosts,
    refetchInterval: (query) => query.state.data?.items.some((host) => ['creating', 'stopping', 'deleting'].includes(host.state)) ? 3000 : 30000,
  });
  const sharedHosts = useQuery({
    queryKey: ['assistant-shared-hosts'], queryFn: portalApi.sharedHosts,
    enabled: taskPanelOpen && taskPanelTab === 'computer',
  });
  const execution = useQuery({ queryKey: ['execution-control'], queryFn: portalApi.execution, refetchInterval: 15000,
    enabled: capabilities.data?.supported_features.includes('cloud_tasks') === true });
  const lastExecutionControlFence = useRef<string | null>(null);
  const executionOwnerID = execution.data?.owner_id;
  const executionEpoch = execution.data?.epoch;
  const executionState = execution.data?.state;
  useEffect(() => {
    if (!executionOwnerID || executionEpoch === undefined || !executionState) return;
    const fence = `${executionOwnerID}:${executionEpoch}:${executionState}`;
    const previousFence = lastExecutionControlFence.current;
    lastExecutionControlFence.current = fence;
    if (previousFence === fence || (previousFence === null && executionState === 'enabled')) return;
    void client.invalidateQueries({ queryKey: ['task'] });
    void client.invalidateQueries({ queryKey: ['conversation-tasks'] });
    void client.invalidateQueries({ queryKey: ['assistant-account-tasks'] });
  }, [client, executionEpoch, executionOwnerID, executionState]);
  const enableExecution = useMutation({
    mutationFn: async ({ ownerID, epoch, key }: { ownerID: string; epoch: number; key: string }) => {
      const state = await portalApi.enableExecution(epoch, key);
      if (state.owner_id !== ownerID || state.state !== 'enabled' || state.epoch < epoch) {
        throw new Error('服务器未确认云端执行权限已启用。');
      }
      return state;
    },
    onSuccess: (state) => {
      client.setQueryData(['execution-control'], state);
      setEnableExecutionConfirmationOpen(false);
      notify('已启用云端任务；执行仍受现有授权范围和审批规则约束。', 'success');
    },
    onError: () => {
      notify('启用结果尚未确认，正在读取最新状态。', 'error');
      void execution.refetch().then(({ data }) => {
        if (data && user?.id === data.owner_id && data.state === 'enabled') setEnableExecutionConfirmationOpen(false);
      });
    },
  });
  const conversationsData = [...new Map((conversations.data?.pages.flatMap((page) => page.items) ?? [])
    .map((item) => [item.id, item])).values()]
    .sort((left, right) => Date.parse(right.updated_at) - Date.parse(left.updated_at) || right.id.localeCompare(left.id));
  const ensureMainConversation = useMutation({
    mutationFn: portalApi.ensureMainConversation,
    onSuccess: (state) => {
      client.setQueryData(['main-conversation', user?.id], state);
      if (ensureMainErrorToastID.current !== null) dismiss(ensureMainErrorToastID.current);
      ensureMainErrorToastID.current = null;
    },
    onError: (error) => {
      if (ensureMainErrorToastID.current !== null) dismiss(ensureMainErrorToastID.current);
      ensureMainErrorToastID.current = notify(errorDetails(error).message, 'error', {
        label: '重试',
        onClick: () => {
          const attempt = ensureMainKey.current;
          if (attempt && attempt.userID === user?.id) ensureMainConversation.mutate(attempt.key);
        },
      });
    },
  });
  const ensureMain = useCallback(() => {
    if (!user) return;
    ensureAttemptedUserID.current = user.id;
    if (ensureMainKey.current?.userID !== user.id) ensureMainKey.current = { userID: user.id, key: newIdempotencyKey() };
    ensureMainConversation.mutate(ensureMainKey.current.key);
  }, [ensureMainConversation, user]);
  useEffect(() => {
    if (user && mainConversation.data?.status === 'uninitialized' && ensureAttemptedUserID.current !== user.id) ensureMain();
  }, [ensureMain, mainConversation.data?.status, user]);
  const recentConversationKey = user && capabilities.data?.service_instance_id
    ? assistantRecentConversationKey(capabilities.data.service_instance_id, user.id) : null;
  const recentConversation = useQuery({
    queryKey: ['assistant-recent-conversation', recentConversationKey],
    queryFn: () => recentConversationKey ? readRecentConversation(recentConversationKey) : null,
    enabled: Boolean(recentConversationKey),
    staleTime: Infinity,
  });
  const conversationScope = `${capabilities.data?.service_instance_id ?? window.location.origin}:${user?.id ?? 'anonymous'}`;
  const scopedConversationSelection = conversationSelection?.scope === conversationScope ? conversationSelection
    : navigationConversationID && user?.id && capabilities.data?.service_instance_id
      ? { scope: conversationScope, id: navigationConversationID } : null;
  const cachedMainConversationID = cachedMainConversation.data && (!capabilities.data?.service_instance_id ||
    cachedMainConversation.data.serviceInstanceID === capabilities.data.service_instance_id)
    ? cachedMainConversation.data.conversationID : null;
  const mainConversationID = mainConversation.data?.status === 'ready' ? mainConversation.data.conversation_id
    : mainConversation.data && !mainConversation.isError ? null : cachedMainConversationID;
  useEffect(() => {
    if (!mainConversationCacheKey) return;
    if (mainConversation.data?.status === 'ready' && mainConversation.data.conversation_id) {
      const next = { conversationID: mainConversation.data.conversation_id,
        serviceInstanceID: capabilities.data?.service_instance_id ?? cachedMainConversation.data?.serviceInstanceID ?? null };
      if (cachedMainConversation.data?.conversationID !== next.conversationID || cachedMainConversation.data.serviceInstanceID !== next.serviceInstanceID) {
        writeMainConversationCache(mainConversationCacheKey, next);
        client.setQueryData(['assistant-main-conversation-cache', mainConversationCacheKey], next);
      }
    } else if (mainConversation.data && !mainConversation.isError && cachedMainConversation.data) {
      writeMainConversationCache(mainConversationCacheKey, null);
      client.setQueryData(['assistant-main-conversation-cache', mainConversationCacheKey], null);
    }
  }, [cachedMainConversation.data, capabilities.data?.service_instance_id, client, mainConversation.data, mainConversation.isError, mainConversationCacheKey]);
  const recentConversationID = recentConversation.data && conversationsData.some((item) => item.id === recentConversation.data)
    ? recentConversation.data : null;
  const selectedConversationValue = scopedConversationSelection?.id;
  const selectedLocalDraftKey = selectedConversationValue?.startsWith('local:') ? selectedConversationValue.slice('local:'.length) : null;
  const conversationID = selectedConversationValue === undefined ? mainConversationID
    : selectedLocalDraftKey ? null : selectedConversationValue;
  useEffect(() => {
    if (!navigationTaskID || !navigationConversationID || conversationID !== navigationConversationID ||
      handledNavigationTaskID.current === navigationTaskID) return;
    handledNavigationTaskID.current = navigationTaskID;
    setTaskDetailActivityRecord(null);
    setTaskDetailStepID(null);
    setTaskDetailTaskID(navigationTaskID);
    setTaskPanelTab('tasks');
    setTaskPanelOpen(true);
    navigate('/assistant', { replace: true, state: { conversationID: navigationConversationID } });
  }, [conversationID, navigate, navigationConversationID, navigationTaskID, setTaskPanelOpen, setTaskPanelTab]);
  const conversationScrollPositionKey = conversationID ? JSON.stringify([conversationScope, conversationID]) : null;
  const [panelConversationID, setPanelConversationID] = useState(conversationID);
  if (panelConversationID !== conversationID) {
    setPanelConversationID(conversationID);
    setTaskDetailActivityRecord(null);
    setTaskDetailStepID(null);
    setTaskDetailTaskID(null);
    setComputerConnecting(false);
    setComputerEmbed(null);
    setComputerControlExpanded(false);
    setComputerPanelError('');
  }
  const setConversationID = (id: string | null) => setConversationSelection({ scope: conversationScope, id });
  const selectedConversation = useRef(conversationID);
  useLayoutEffect(() => {
    selectedConversation.current = conversationID;
    localConversationKeyRef.current = selectedLocalDraftKey;
  }, [conversationID, selectedLocalDraftKey]);
  const composerDraftScope = user?.id && capabilities.data?.service_instance_id
    ? assistantComposerDraftScope(capabilities.data.service_instance_id, user.id) : null;
  const composerDraftID = selectedLocalDraftKey ? `local:${selectedLocalDraftKey}` : conversationID;
  const composerDraftIdentity = composerDraftScope && composerDraftID
    ? assistantComposerDraftIdentity(composerDraftScope, composerDraftID) : null;
  const composerDrafts = useQuery({
    queryKey: ['assistant-composer-drafts', composerDraftScope],
    queryFn: () => assistantDraftStorage.list(composerDraftScope!),
    enabled: Boolean(composerDraftScope), retry: false, staleTime: 30_000,
  });
  const localDraftItems = new Map<string, Pick<AssistantComposerDraft, 'id' | 'content' | 'updatedAt'> & { pendingMessage?: boolean }>();
  for (const draft of composerDrafts.data ?? []) {
    if (draft.conversationID === null && draft.id.startsWith('local:') && (draft.content.trim() || draft.attachments.length)) {
      localDraftItems.set(draft.id, draft);
    }
  }
  for (const { message } of outbox.entries) {
    if (message.projectID || message.conversationID || !message.conversationCreateKey) continue;
    const id = `local:${message.conversationCreateKey}`;
    if (!localDraftItems.has(id)) {
      localDraftItems.set(id, { id, content: message.request.content, updatedAt: message.createdAt, pendingMessage: true });
    }
  }
  const localComposerDrafts = [...localDraftItems.values()].sort((left, right) => right.updatedAt - left.updatedAt);
  const latestComposerDraft = useRef<{ scope: string; identity: string; draft: AssistantComposerDraft } | null>(null);
  const composerDraftSnapshots = useRef(new Map<string, { scope: string; draft: AssistantComposerDraft }>());
  const migratedComposerDrafts = useRef(new Map<string, string>());
  const preparationKeysForIdentity = useCallback((identity: string) => {
    const keys = [identity];
    for (const [source, target] of migratedComposerDrafts.current) {
      const [scope] = JSON.parse(source) as [string, string];
      if (JSON.stringify([scope, target]) === identity) keys.push(source);
    }
    return keys;
  }, []);
  const updateComposerDraftSnapshot = (change: Partial<AssistantComposerDraft>) => {
    const current = latestComposerDraft.current;
    if (!current || current.identity !== composerDraftIdentity) return;
    const draft = { ...current.draft, ...change };
    latestComposerDraft.current = { ...current, draft };
    composerDraftSnapshots.current.set(current.identity, { scope: current.scope, draft });
    const migratedID = migratedComposerDrafts.current.get(current.identity);
    if (migratedID) composerDraftSnapshots.current.set(JSON.stringify([current.scope, migratedID]),
      { scope: current.scope, draft: { ...draft, id: migratedID, conversationID: migratedID } });
  };
  const composerInputSnapshot = useRef({ content, attachments: composerAttachments.length });
  const draftSnapshot: AssistantComposerDraft | null = composerDraftScope && composerDraftID ? {
    id: composerDraftID,
    conversationID: selectedLocalDraftKey ? null : conversationID,
    content, modelID, hostID: '', mcpConnectorIDs: [...mcpConnectorIDs],
    attachments: composerAttachments.map((item) => {
      const preview = officePreviews[item.id];
      return {
        id: item.id, name: item.file.name, ...(item.displayName ? { displayName: item.displayName } : {}),
        mediaType: assistantFileMediaType(item.file), blob: item.file, objectID: item.objectID, objectKey: item.objectKey,
        uploadKey: item.uploadKey, commitKey: item.commitKey, ...(item.attachmentID ? { attachmentID: item.attachmentID } : {}),
        ...(item.needsPreparation ? { needsPreparation: true } : {}), ...(item.preparationCancelled ? { preparationCancelled: true } : {}),
        ...(preview?.status === 'ready' ? { previewText: preview.text } : {}),
      };
    }),
    updatedAt: 0,
  } : null;
  useLayoutEffect(() => {
    activeComposerDraftIdentity.current = composerDraftIdentity;
    const currentDraft = draftSnapshot;
    latestComposerDraft.current = currentDraft && composerDraftScope && composerDraftIdentity
      ? { scope: composerDraftScope, identity: composerDraftIdentity, draft: currentDraft } : null;
    composerInputSnapshot.current = { content, attachments: composerAttachments.length };
    if (currentDraft && composerDraftScope && composerDraftIdentity) {
      composerDraftSnapshots.current.set(composerDraftIdentity, { scope: composerDraftScope, draft: currentDraft });
      const migratedID = migratedComposerDrafts.current.get(composerDraftIdentity);
      if (migratedID) composerDraftSnapshots.current.set(JSON.stringify([composerDraftScope, migratedID]),
        { scope: composerDraftScope, draft: { ...currentDraft, id: migratedID, conversationID: migratedID } });
    }
  });
  useLayoutEffect(() => {
    const count = composerDraftIdentity ? preparationKeysForIdentity(composerDraftIdentity)
      .reduce((total, key) => total + (attachmentPreparationCounts.current.get(key) ?? 0), 0) : 0;
    preparingAttachmentCountRef.current = count;
    setPreparingAttachmentCount(count);
  }, [composerDraftIdentity, preparationKeysForIdentity]);
  const persistComposerDraft = useCallback(async (scope: string, draft: AssistantComposerDraft) => {
    const migratedID = migratedComposerDrafts.current.get(JSON.stringify([scope, draft.id]));
    const currentDraft = { ...draft, ...(migratedID ? { id: migratedID, conversationID: migratedID } : {}), updatedAt: Date.now() };
    const identity = JSON.stringify([scope, currentDraft.id]);
    client.setQueryData<AssistantComposerDraft[]>(['assistant-composer-drafts', scope], (previous) => {
      const next = (previous ?? []).filter((item) => item.id !== currentDraft.id);
      return [...next, currentDraft].sort((left, right) => right.updatedAt - left.updatedAt);
    });
    const write = composerDraftWrite.current.then(() => assistantDraftStorage.put(scope, currentDraft));
    composerDraftWrite.current = write.catch(() => undefined);
    try {
      await write;
      setComposerDraftError(null);
      return identity;
    } catch (error) {
      setComposerDraftError(errorDetails(error).message);
      throw error;
    }
  }, [client]);
  const persistActiveComposerDraft = useCallback(async () => {
    const current = latestComposerDraft.current;
    if (!current) return true;
    try { await persistComposerDraft(current.scope, current.draft); return true; }
    catch { return false; }
  }, [persistComposerDraft]);
  const restoreComposerDraft = useCallback((draft: AssistantComposerDraft | null, scope: string, id: string) => {
    setContent(draft?.content ?? '');
    setModelID(draft?.modelID ?? '');
    setMcpConnectorIDs(draft?.mcpConnectorIDs ?? []);
    const attachments: ComposerAttachment[] = [];
    const previews: Record<string, OfficePreviewState> = {};
    for (const item of draft?.attachments ?? []) {
      try {
        if (!(item.blob instanceof Blob)) throw new Error('附件原文件不可用。');
        attachments.push({ id: item.id, file: new File([item.blob], item.name, { type: item.mediaType }),
          ...(item.displayName ? { displayName: item.displayName } : {}), objectID: item.objectID,
          objectKey: item.objectKey, uploadKey: item.uploadKey, commitKey: item.commitKey,
          ...(item.attachmentID ? { attachmentID: item.attachmentID } : {}), ...(item.needsPreparation ? { needsPreparation: true } : {}),
          ...(item.preparationCancelled ? { preparationCancelled: true } : {}) });
        if (item.previewText !== undefined) previews[item.id] = { status: 'ready', text: item.previewText };
      } catch {
        setComposerDraftError('部分附件原文件已不可用；草稿文字和其他附件仍已保留，请重新选择该文件。');
      }
    }
    setComposerAttachments(attachments);
    setOfficePreviews(previews);
    const identity = JSON.stringify([scope, id]);
    activeDraftLoad.current = identity;
    setHydratedComposerDraftKey(identity);
  }, []);
  useEffect(() => {
    const draftSnapshots = composerDraftSnapshots.current;
    const migratedDrafts = migratedComposerDrafts.current;
    if (!composerDraftScope || !composerDraftID || !composerDraftIdentity) {
      activeDraftLoad.current = null;
      return;
    }
    if (activeDraftLoad.current === composerDraftIdentity && hydratedComposerDraftKey === composerDraftIdentity) return;
    const previousIdentity = activeDraftLoad.current;
    const preserveUnboundInput = previousIdentity === null && (composerInputSnapshot.current.content || composerInputSnapshot.current.attachments > 0);
    const editRevision = composerEditRevision.current;
    activeDraftLoad.current = composerDraftIdentity;
    let cancelled = false;
    if (previousIdentity !== null) {
      setContent('');
      setModelID('');
      setMcpConnectorIDs([]);
      setComposerAttachments([]);
      setOfficePreviews({});
    }
    void assistantDraftStorage.get(composerDraftScope, composerDraftID).then((draft) => {
      if (cancelled || activeDraftLoad.current !== composerDraftIdentity) return;
      if (composerEditRevision.current !== editRevision) {
        setHydratedComposerDraftKey(composerDraftIdentity);
        setComposerDraftError(null);
        return;
      }
      if (draft) restoreComposerDraft(
        preserveUnboundInput && composerInputSnapshot.current.content && !draft.content
          ? { ...draft, content: composerInputSnapshot.current.content }
          : draft,
        composerDraftScope, composerDraftID,
      );
      else {
        if (!preserveUnboundInput) {
          setContent('');
          setModelID('');
          setMcpConnectorIDs([]);
          setComposerAttachments([]);
          setOfficePreviews({});
        }
        setHydratedComposerDraftKey(composerDraftIdentity);
      }
      setComposerDraftError(null);
    }).catch((error) => {
      if (cancelled || activeDraftLoad.current !== composerDraftIdentity) return;
      setComposerDraftError(errorDetails(error).message);
      setHydratedComposerDraftKey(composerDraftIdentity);
    });
    return () => {
      cancelled = true;
      const previous = draftSnapshots.get(composerDraftIdentity);
      if (previous && !migratedDrafts.has(composerDraftIdentity)) {
        void persistComposerDraft(previous.scope, previous.draft).catch(() => undefined);
      }
    };
  }, [composerDraftID, composerDraftIdentity, composerDraftScope, hydratedComposerDraftKey, persistComposerDraft, restoreComposerDraft]);
  useEffect(() => {
    if (!composerDraftScope || !composerDraftIdentity || hydratedComposerDraftKey !== composerDraftIdentity) return;
    const snapshot = latestComposerDraft.current;
    if (!snapshot || snapshot.identity !== composerDraftIdentity) return;
    const timer = window.setTimeout(() => {
      void persistComposerDraft(snapshot.scope, snapshot.draft).catch(() => undefined);
    }, 250);
    return () => window.clearTimeout(timer);
  }, [composerDraftIdentity, composerDraftScope, content, modelID, mcpConnectorIDs, composerAttachments, officePreviews, hydratedComposerDraftKey, persistComposerDraft]);
  const conversationDetail = useQuery({
    queryKey: ['conversation', conversationID],
    queryFn: () => portalApi.conversation(conversationID!),
    enabled: Boolean(conversationID) && !conversationsData.some((item) => item.id === conversationID),
  });
  const mainConversationDetail = useQuery({
    queryKey: ['conversation', mainConversationID],
    queryFn: () => portalApi.conversation(mainConversationID!),
    enabled: Boolean(mainConversationID) && !conversationsData.some((item) => item.id === mainConversationID),
  });
  const mainConversationItem = conversationsData.find((item) => item.id === mainConversationID) ?? mainConversationDetail.data;
  const sideConversations = conversationsData.filter((item) => item.id !== mainConversationID);
  const conversationPreviewItems = sideConversations.slice(0, visibleSideConversationCount);
  const conversationPreviewQueries = useQueries({ queries: conversationPreviewItems.map((item) => ({
    queryKey: ['conversation-preview', item.id],
    queryFn: () => portalApi.conversationPreview(item.id),
    enabled: sideConversationsOpen && isPlaceholderConversationTitle(item.title),
    staleTime: 60_000,
    retry: false,
  })) });
  const conversationPreviewTitles = new Map(conversationPreviewItems.map((item, index) => {
    const preview = conversationPreviewQueries[index];
    return [item.id, isResourceNoLongerAccessible(preview?.error) ? null : conversationTitleFromMessages(preview?.data?.items ?? [])] as const;
  }));
  const messages = useInfiniteQuery({
    queryKey: ['conversation-messages', conversationID],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) => portalApi.conversationMessages(conversationID!, pageParam),
    getNextPageParam: (page) => page.next_cursor ?? undefined,
    enabled: Boolean(conversationID),
    refetchInterval: (query) => {
      if (isResourceNoLongerAccessible(query.state.error)) return false;
      if (query.state.error) return isTransientNetworkError(query.state.error) ? 30_000 : false;
      const activeMessages = query.state.data?.pages.flatMap((page) => page.items).filter((item) =>
        item.routing_status === 'pending' || item.routing_status === 'processing' || item.routing_status === 'cancel_requested' || item.routing_status === 'waiting_adjustment' ||
        ['queued', 'running', 'waiting_user'].includes(conversationToolActivity(item)?.status ?? '')) ?? [];
      if (!activeMessages.length) {
        return query.state.data?.pages.some((page) => page.items.some((item) => item.role === 'assistant')) ? 5_000 : false;
      }
      const needsPolling = activeMessages.some((item) => {
        const taskID = item.task_id ?? item.related_task_id;
        return !taskID || taskEventFeeds[taskID] !== 'connected';
      });
      return needsPolling || !taskEventsConnected ? 15_000 : false;
    },
  });
  const messageReadScope = JSON.stringify([user?.id ?? '', capabilities.data?.service_instance_id ?? '', conversationID ?? '']);
  const [lastMessageReadFailure, setLastMessageReadFailure] = useState<{ scope: string; error: unknown } | null>(null);
  useEffect(() => {
    if (!conversationID) return undefined;
    let active = true;
    const key = ['conversation-messages', conversationID] as const;
    const unsubscribe = client.getQueryCache().subscribe((event) => {
      if (event.type !== 'updated' || event.query.queryKey[0] !== key[0] || event.query.queryKey[1] !== key[1]) return;
      if (event.action.type === 'error') setLastMessageReadFailure({ scope: messageReadScope, error: event.query.state.error });
      else if (event.action.type === 'success' && !event.action.manual) setLastMessageReadFailure((previous) => previous?.scope === messageReadScope ? null : previous);
    });
    queueMicrotask(() => {
      const state = active ? client.getQueryState(key) : undefined;
      if (state?.status === 'error') setLastMessageReadFailure({ scope: messageReadScope, error: state.error });
    });
    return () => { active = false; unsubscribe(); };
  }, [client, conversationID, messageReadScope]);
  const messageReadError = messages.isError ? messages.error : lastMessageReadFailure?.scope === messageReadScope
    ? lastMessageReadFailure.error : null;
  const conversationContentAccessRevoked = isResourceNoLongerAccessible(messageReadError);
  const messageReadOffline = messages.fetchStatus === 'paused' || networkAvailability === 'offline' || !desktopSessionConnected;
  const showMessageReadProblem = !conversationContentAccessRevoked &&
    (Boolean(messageReadError) && !messages.isFetchNextPageError || messages.isPending && messageReadOffline);
  const conversationReadBlocksSending = Boolean(conversationID && (conversationContentAccessRevoked || showMessageReadProblem));
  const canSendConversationMessage = desktopSessionConnected && networkAvailability === 'online' && typeof navigator !== 'undefined' && navigator.onLine
    && !conversationReadBlocksSending;
  const sendBlockMessage = !navigator.onLine || networkAvailability === 'offline' || !desktopSessionConnected
    ? '网络已断开，恢复连接后才能发送消息。'
    : conversationContentAccessRevoked ? '当前对话暂不可访问，恢复后才能发送。输入内容会保留。'
      : conversationReadBlocksSending ? '消息暂时无法读取，恢复后才能发送。输入内容会保留。'
        : '正在确认服务连接，确认后即可发送消息。';
  const conversationMessageItems = conversationContentAccessRevoked ? [] : flattenConversationPages(messages.data);
  const routingRetryCapabilityConfirmed = capabilities.isSuccess && !capabilities.isError && !capabilities.isFetching
    && Boolean(capabilities.data?.service_instance_id)
    && capabilities.data.supported_features.includes('conversation_auto_routing_v1');
  const routingRetryCapabilityState: 'confirmed' | 'unsupported' | 'unknown' = !capabilities.isSuccess || capabilities.isError
    || capabilities.isFetching || !capabilities.data?.service_instance_id ? 'unknown'
      : routingRetryCapabilityConfirmed ? 'confirmed' : 'unsupported';
  const routingRetryCandidateMessages = conversationMessageItems.filter((item) =>
    isUnlinkedRoutingFailure(item) && item.routing_failure_reason !== 'partial_reply_interrupted' &&
      item.routing_failure_reason !== 'privacy_context_reset_required' &&
      Boolean(user?.id) && conversationMessageActorID(item) === user?.id);
  const routingRetryEligibilityQueries = useQueries({ queries: routingRetryCandidateMessages.map((item) => {
    const actorID = user!.id;
    const serviceInstanceID = capabilities.data?.service_instance_id ?? '';
    return {
      queryKey: ['conversation-message-retry-eligibility', item.conversation_id, item.id, actorID, serviceInstanceID],
      queryFn: () => portalApi.conversationMessageRetryEligibility(item.conversation_id, item.id, serviceInstanceID, actorID),
      enabled: Boolean(routingRetryCapabilityConfirmed && serviceInstanceID),
      staleTime: 5_000,
      retry: false,
      refetchOnWindowFocus: false,
      refetchInterval: (query: { state: { data: Awaited<ReturnType<typeof portalApi.conversationMessageRetryEligibility>> | undefined } }) =>
        retryEligibilityNeedsRefresh(query.state.data) ? 10_000 : false,
      refetchIntervalInBackground: true,
    };
  }) });
  const retrySnapshotNeedsRefresh = routingRetryEligibilityQueries.some((query) => retryEligibilityNeedsRefresh(query.data));
  useEffect(() => {
    if (!conversationID || !retrySnapshotNeedsRefresh || messageReadError) return;
    const refreshMessages = () => void client.invalidateQueries({ queryKey: ['conversation-messages', conversationID] });
    refreshMessages();
    const timer = window.setInterval(refreshMessages, 10_000);
    return () => window.clearInterval(timer);
  }, [client, conversationID, messageReadError, retrySnapshotNeedsRefresh]);
  const routingRetryEligibilityByMessageID = new Map(routingRetryCandidateMessages.map((item, index) =>
    [item.id, routingRetryEligibilityQueries[index]] as const));
  const [unknownRetryConfirmation, setUnknownRetryConfirmation] = useState<{ messageID: string; warning: string } | null>(null);
  const retryConversationMessageProcessing = useMutation({
    mutationFn: async (targetInput: { messageID: string; confirmedWarning?: string }): Promise<{ conversationID: string; messageID: string } | null> => {
      const { messageID, confirmedWarning } = targetInput;
      if (processingRetryInFlight.current.has(messageID)) return null;
      const target = conversationMessageItems.find((item) => item.id === messageID && item.conversation_id === conversationID);
      const actorID = user?.id;
      const serviceInstanceID = capabilities.data?.service_instance_id;
      if (!target || !isUnlinkedRoutingFailure(target) || target.routing_failure_reason === 'message_too_long'
        || target.routing_failure_reason === 'partial_reply_interrupted' || target.routing_failure_reason === 'privacy_context_reset_required'
        || !actorID || conversationMessageActorID(target) !== actorID
        || !capabilities.isSuccess || capabilities.isError || capabilities.isFetching || !serviceInstanceID
        || !capabilities.data.supported_features.includes('conversation_auto_routing_v1')) {
        throw new Error('此消息、账号或服务状态尚未通过安全重试检查。');
      }
      processingRetryInFlight.current.add(messageID);
      try {
        const [currentCapabilities, currentEligibility] = await Promise.all([
          portalApi.capabilities(),
          portalApi.conversationMessageRetryEligibility(target.conversation_id, target.id, serviceInstanceID, actorID),
        ]);
        if (currentCapabilities.service_instance_id !== serviceInstanceID
          || !currentCapabilities.supported_features.includes('conversation_auto_routing_v1')) {
          throw new Error('服务身份已变化或尚不支持消息处理；未发送重试请求。');
        }
        if (currentRetryIdentity.current.actorID !== actorID || currentRetryIdentity.current.serviceInstanceID !== serviceInstanceID) {
          throw new Error('账号或服务身份已变化；未发送重试请求。');
        }
        if (!retryEligibilityAllowsDispatch(currentEligibility)) {
          const unknownWarning = currentEligibility.retry_eligible && currentEligibility.retry_reason === 'retry_available'
            && currentEligibility.retry_warning;
          if (unknownWarning) {
            throw new Error('服务端返回尚未支持的重试警告；为避免重复操作，暂不重试。');
          }
          throw new Error(retryEligibilityReasonText(currentEligibility.retry_reason));
        }
        if (currentEligibility.retry_warning && currentEligibility.retry_warning !== confirmedWarning) {
          setUnknownRetryConfirmation({ messageID, warning: currentEligibility.retry_warning });
          return null;
        }
        const key = processingRetryKey(serviceInstanceID, actorID, '', target.conversation_id, target.id);
        await portalApi.retryConversationMessageProcessing(target.conversation_id, target.id, key, serviceInstanceID, actorID);
        // A confirmed 202 has consumed this key. If the new attempt fails
        // before the next poll, its next retry must use a fresh key.
        try {
          clearProcessingRetryKey(serviceInstanceID, actorID, '', target.conversation_id, target.id);
        } catch {
          // A storage error must not turn a confirmed acceptance into a failure.
        }
        return { conversationID: target.conversation_id, messageID: target.id };
      } finally {
        processingRetryInFlight.current.delete(messageID);
      }
    },
    onSuccess: (target) => {
      if (target) {
        void client.invalidateQueries({ queryKey: ['conversation-messages', target.conversationID] });
        void client.invalidateQueries({ queryKey: ['conversation-message-retry-eligibility', target.conversationID, target.messageID] });
      }
    },
    onError: (error, target) => {
      void client.invalidateQueries({ queryKey: ['conversation-message-retry-eligibility', conversationID, target.messageID] });
      notify(errorDetails(error).message, 'error');
    },
  });
  const cancelLongReply = useMutation({
    mutationFn: async (targetInput: { conversationID: string; messageID: string }) => {
      const target = conversationMessageItems.find((item) => item.id === targetInput.messageID &&
        item.conversation_id === targetInput.conversationID);
      const actorID = user?.id;
      const serviceInstanceID = capabilities.data?.service_instance_id;
      const routingStatus = target?.routing_status as string | undefined;
      if (!target || target.role !== 'user' || conversationResponseMode(target) !== 'long_form' ||
        !['pending', 'processing'].includes(routingStatus ?? '') || !actorID || conversationMessageActorID(target) !== actorID ||
        !serviceInstanceID || !capabilities.isSuccess || capabilities.isError || capabilities.isFetching ||
        currentRetryIdentity.current.actorID !== actorID || currentRetryIdentity.current.serviceInstanceID !== serviceInstanceID) {
        throw new Error('现在无法取消这条回复。');
      }
      const result = await portalApi.cancelConversationMessage(target.conversation_id, target.id, serviceInstanceID, actorID);
      return { ...result, conversationID: target.conversation_id, messageID: target.id };
    },
    onSuccess: async (result) => {
      const queryKey = ['conversation-messages', result.conversationID] as const;
      client.setQueryData<ConversationMessagesData>(queryKey, (previous) => previous && ({
        ...previous,
        pages: previous.pages.map((page) => ({
          ...page,
          items: page.items.map((item) => item.id === result.messageID ? result.message : item),
        })),
      }));
      await client.invalidateQueries({ queryKey });
      const routingStatus = String(result.message.routing_status);
      notify(routingStatus === 'cancelled' ? '回复已取消。'
        : routingStatus === 'partial' ? '回复已停止，已保存的部分内容仍保留。'
          : '取消请求已受理，正在核对回复状态。', 'success');
    },
    onError: (error, target) => {
      void client.invalidateQueries({ queryKey: ['conversation-messages', target.conversationID] });
      notify(`无法确认回复是否已取消：${errorDetails(error).message}`, 'error');
    },
  });
  const conversationTasks = useQuery({
    queryKey: ['conversation-tasks', conversationID],
    queryFn: () => portalApi.conversationTasks(conversationID!),
    enabled: Boolean(conversationID),
    refetchInterval: (query) => assistantTaskListInterval(query.state.data?.items, isResourceNoLongerAccessible(query.state.error)),
  });
  const accountTasks = useQuery({
    queryKey: ['assistant-account-tasks'], queryFn: () => portalApi.tasks(),
    enabled: taskPanelOpen && taskPanelTab === 'tasks',
    refetchInterval: (query) => assistantTaskListInterval(query.state.data?.items, isResourceNoLongerAccessible(query.state.error)),
  });
  const waitingAccountTasks = useQuery({
    queryKey: ['assistant-account-tasks', 'waiting_user'],
    queryFn: () => portalApi.tasks({ status: 'waiting_user' }),
    enabled: Boolean(user?.id), refetchInterval: (query) => query.state.data?.items.length ? 30_000 : 60_000,
  });
  const recentConversationTasks = useQuery({
    queryKey: ['conversation-tasks', conversationID, 'recent'],
    queryFn: () => portalApi.conversationTasks(conversationID!, { view: 'recent' }),
    enabled: Boolean(conversationID) && taskPanelOpen,
    refetchInterval: 60_000,
  });
  const conversationTaskItems = conversationContentAccessRevoked ? [] : conversationTasks.data?.items ?? [];
  const recentConversationTaskItems = conversationContentAccessRevoked ? [] : recentConversationTasks.data?.items ?? [];
  const taskPrivacyBlockedIDs = new Set([...(accountTasks.data?.items ?? []), ...(waitingAccountTasks.data?.items ?? []),
    ...conversationTaskItems, ...recentConversationTaskItems].filter(taskConversationPrivacyBlocked).map((item) => item.id));
  const taskPanelItemsByID = new Map<string, TaskSummary>();
  for (const item of accountTasks.data?.items ?? []) taskPanelItemsByID.set(item.id, item);
  for (const item of waitingAccountTasks.data?.items ?? []) taskPanelItemsByID.set(item.id, item);
  for (const item of [...conversationTaskItems, ...recentConversationTaskItems]) taskPanelItemsByID.set(item.id, item);
  const taskPanelSummaryItems = [...taskPanelItemsByID.values()].sort((left, right) =>
    Number(taskActivityIsExecuting(right.status)) - Number(taskActivityIsExecuting(left.status)) || Date.parse(right.updated_at) - Date.parse(left.updated_at));
  const taskPanelPreviewTaskIDs = new Set(taskPanelOpen && taskPanelTab === 'tasks'
    ? taskPanelSummaryItems.slice(0, visibleTaskPanelCount).filter((item) => assistantTaskPreviewNeedsDetail(item.status)).map((item) => item.id)
    : []);
  const filePanelRecentTaskIDs = taskPanelOpen && taskPanelTab === 'files' ? recentConversationTaskItems.map((item) => item.id) : [];
  // Recent finished tasks already have list summaries. Read their full records
  // only for a conversation message, a selected task, or its files panel.
  const taskIDs = [...new Set([
    ...conversationTaskItems.map((item) => item.id),
    ...filePanelRecentTaskIDs,
    ...conversationMessageItems.flatMap((message) => [
      message.task_id, message.related_task_id, ...(message.sources ?? []).map((source) => source.task_id),
    ].filter((id): id is string => Boolean(id))),
    ...(waitingAccountTasks.data?.items.map((item) => item.id) ?? []),
    ...taskPanelPreviewTaskIDs,
    ...(taskDetailTaskID ? [taskDetailTaskID] : []),
  ])];
  const currentConversationTaskIDs = new Set([
    ...conversationTaskItems.map((item) => item.id),
    ...filePanelRecentTaskIDs,
    ...conversationMessageItems.flatMap((message) => [
      message.task_id, message.related_task_id, ...(message.sources ?? []).map((source) => source.task_id),
    ].filter((id): id is string => Boolean(id))),
    ...(waitingAccountTasks.data?.items ?? []).filter((item) => item.conversation_id === conversationID).map((item) => item.id),
  ]);
  const taskQueries = useQueries({ queries: taskIDs.map((id) => ({
    queryKey: ['task', id], queryFn: () => portalApi.task(id),
    enabled: currentConversationTaskIDs.has(id) || taskPanelPreviewTaskIDs.has(id) || taskDetailTaskID === id,
    structuralSharing: latestTaskSnapshot,
    refetchInterval: (query: { state: { data: Task | undefined; error: unknown } }) => {
      if (query.state.data && terminalTaskStatuses.has(query.state.data.status) && currentConversationTaskIDs.has(id) &&
          !isResourceNoLongerAccessible(query.state.error)) return 5_000;
      return assistantTaskDetailInterval(query.state.data, isResourceNoLongerAccessible(query.state.error),
        taskEventFeeds[id] === 'connected', conversationID, taskDetailTaskID === id);
    },
  })) });
  const allTasks = taskQueries.flatMap((query) => query.data && !isResourceNoLongerAccessible(query.error) ? [query.data] : []);
  const tasks = allTasks.filter((task) => task.conversation_id === conversationID);
  const allTasksByID = new Map(allTasks.map((task) => [task.id, task]));
  // The first Task snapshot can be newer than the already loaded conversation
  // page. In that case its event cursor is past the committed start event, so
  // the stream won't prompt us to read the durable acknowledgement/plan. A
  // fast approval or clarification can already put the started Task on hold.
  const startFeedbackActor = user?.id;
  const startFeedbackScope = capabilities.data?.service_instance_id && startFeedbackActor && conversationID
    ? JSON.stringify([capabilities.data.service_instance_id, startFeedbackActor, conversationID]) : '';
  const visibleStartFeedback = new Set(conversationMessageItems.filter((message) =>
    isTaskStartPlanMessage(message) || isTaskProgressMessage(message)).map((message) => message.task_id));
  const startedWithoutVisibleFeedback = startFeedbackScope ? conversationMessageItems.flatMap((message) => {
    if (message.role !== 'user' || conversationMessageActorID(message) !== startFeedbackActor || message.routing_status !== 'routed' ||
        message.duplicate_of_message_id || !message.task_id || message.agent_acknowledged || visibleStartFeedback.has(message.task_id)) return [];
    const started = allTasksByID.get(message.task_id);
    return started?.conversation_id === conversationID && started.initiator_id === startFeedbackActor &&
      (started.status === 'running' || started.status === 'waiting_user') && started.current_revision_started === true &&
      started.current_revision === 0 && started.desired_revision === 0 ? [started.id] : [];
  }).sort().join('|') : '';
  const startFeedbackRefreshed = useRef({ scope: '', taskIDs: new Set<string>() });
  useEffect(() => {
    if (startFeedbackRefreshed.current.scope !== startFeedbackScope) {
      startFeedbackRefreshed.current = { scope: startFeedbackScope, taskIDs: new Set<string>() };
    }
    if (!conversationID || !startedWithoutVisibleFeedback || messages.fetchStatus !== 'idle') return;
    const alreadyRefreshed = startFeedbackRefreshed.current.taskIDs;
    const unresolved = startedWithoutVisibleFeedback.split('|').filter((id) => !alreadyRefreshed.has(id));
    if (!unresolved.length) return;
    unresolved.forEach((id) => alreadyRefreshed.add(id));
    // At most one catch-up read per Task; only the conversation response may
    // supply the actual acknowledgement or plan. Do not make this polling.
    void client.invalidateQueries({ queryKey: ['conversation-messages', conversationID], exact: true }, { cancelRefetch: false });
  }, [client, conversationID, messages.fetchStatus, startFeedbackScope, startedWithoutVisibleFeedback]);
  useEffect(() => {
    const serviceInstanceID = capabilities.data?.service_instance_id;
    const actorID = user?.id;
    if (!messages.data || !serviceInstanceID || !actorID) return;
    for (const page of messages.data.pages) {
      for (const message of page.items) {
        const routingStatus = message.routing_status;
        if (!routingStatus) continue;
        const retryIdentity = JSON.stringify([serviceInstanceID, actorID, message.conversation_id, message.id]);
        const previousStatus = observedProcessingRetryStates.current.get(retryIdentity);
        observedProcessingRetryStates.current.set(retryIdentity, routingStatus);
        if (routingStatus === 'failed' || previousStatus === routingStatus) continue;
        try {
          clearProcessingRetryKey(serviceInstanceID, actorID, '', message.conversation_id, message.id);
        } catch {
          // Keeping a stale key is safe; it prevents a duplicate retry if state is still uncertain.
        }
      }
    }
  }, [capabilities.data?.service_instance_id, messages.data, user?.id]);
  for (const item of allTasks) {
    if (taskConversationPrivacyBlocked(item)) taskPrivacyBlockedIDs.add(item.id);
    taskPanelItemsByID.set(item.id, item);
  }
  const [privacyTaskEvidence, setPrivacyTaskEvidence] = useState({ scope: '', ids: [] as string[] });
  const retainedPrivacyIDs = privacyTaskEvidence.scope === messageReadScope ? privacyTaskEvidence.ids : [];
  for (const id of retainedPrivacyIDs) taskPrivacyBlockedIDs.add(id);
  const privacyTaskIDs = [...new Set([...retainedPrivacyIDs, ...[...taskPrivacyBlockedIDs].filter((id) =>
    taskPanelItemsByID.get(id)?.conversation_id === conversationID)])].sort().join(',');
  if (privacyTaskEvidence.scope !== messageReadScope || privacyTaskEvidence.ids.join(',') !== privacyTaskIDs) {
    setPrivacyTaskEvidence({ scope: messageReadScope, ids: privacyTaskIDs ? privacyTaskIDs.split(',') : [] });
  }
  const privacyMessageGuardKey = privacyTaskIDs ? JSON.stringify([messageReadScope, privacyTaskIDs]) : '';
  const [privacyMessageCheckedKey, setPrivacyMessageCheckedKey] = useState('');
  const privacyMessageRefreshPending = Boolean(privacyMessageGuardKey && privacyMessageCheckedKey !== privacyMessageGuardKey);
  const refetchPrivacyMessages = messages.refetch;
  useEffect(() => {
    if (!privacyMessageGuardKey || !conversationID) return;
    let active = true;
    let retry: ReturnType<typeof setTimeout> | undefined;
    const queryKey = ['conversation-messages', conversationID] as const;
    const refresh = () => {
      void client.invalidateQueries({ queryKey, exact: true }, { cancelRefetch: false })
        .then(() => refetchPrivacyMessages({ cancelRefetch: true }))
        .then((result) => {
          if (!active) return;
          if (result.isSuccess) setPrivacyMessageCheckedKey(privacyMessageGuardKey);
          else retry = setTimeout(refresh, 5_000);
        })
        .catch(() => { if (active) retry = setTimeout(refresh, 5_000); });
    };
    refresh();
    return () => { active = false; if (retry) clearTimeout(retry); };
  }, [client, conversationID, refetchPrivacyMessages, privacyMessageGuardKey]);
  const conversationRequiresPrivacyReset = conversationMessageItems.some((item) =>
    item.routing_failure_reason === 'partial_reply_interrupted' || item.routing_failure_reason === 'privacy_context_reset_required') ||
    [...taskPanelItemsByID.values()].some((item) => item.conversation_id === conversationID && taskPrivacyBlockedIDs.has(item.id));
  const taskPanelTasks = [...taskPanelItemsByID.values()].sort((left, right) => {
    const leftTask = allTasksByID.get(left.id);
    const rightTask = allTasksByID.get(right.id);
    return Number(taskActivityIsExecuting(rightTask?.status ?? right.status)) - Number(taskActivityIsExecuting(leftTask?.status ?? left.status)) ||
      Date.parse(rightTask?.updated_at ?? right.updated_at) - Date.parse(leftTask?.updated_at ?? left.updated_at) || right.id.localeCompare(left.id);
  });
  const taskProgressReadError = taskQueries.some((query, index) => query.isError && !isResourceNoLongerAccessible(query.error) &&
    currentConversationTaskIDs.has(taskIDs[index] ?? ''));
  const taskProgressNetworkReadError = taskQueries.some((query, index) => query.isError &&
    isTransientNetworkError(query.error) && currentConversationTaskIDs.has(taskIDs[index] ?? ''));
  const taskListScope = JSON.stringify([user?.id ?? '', capabilities.data?.service_instance_id ?? '']);
  const pinnedList = taskListPinnedRows?.scope === taskListScope ? taskListPinnedRows : null;
  const priorOrder = new Map(pinnedList?.order.map((id, index) => [id, index]) ?? []);
  // Keep existing rows in place while reading; new tasks remain available above them.
  const orderedTaskPanelTasks = pinnedList ? [...taskPanelTasks].sort((left, right) => {
    const leftIndex = priorOrder.get(left.id);
    const rightIndex = priorOrder.get(right.id);
    return leftIndex === undefined ? (rightIndex === undefined ? 0 : -1)
      : rightIndex === undefined ? 1 : leftIndex - rightIndex;
  }) : taskPanelTasks;
  const anchorIndex = Math.max(-1, ...(pinnedList?.ids ?? []).map((id) => orderedTaskPanelTasks.findIndex((item) => item.id === id)));
  const visibleTaskPanelTasks = orderedTaskPanelTasks.slice(0, Math.max(visibleTaskPanelCount, anchorIndex + 1));
  const conversationFiles: ConversationFileItem[] = [
    ...conversationMessageItems.flatMap((item) => (item.attachment_ids ?? []).map((attachmentID, index) => ({
      kind: 'attachment' as const, key: `attachment:${item.id}:${attachmentID}`, attachmentID,
      messageID: item.id, index: index + 1, createdAt: item.created_at,
    }))),
    ...tasks.filter((item) => !taskPrivacyBlockedIDs.has(item.id)).flatMap((item) => item.artifacts.filter(hasCompleteVerifiedArtifactProof).map((artifact) => ({ kind: 'artifact' as const,
      key: `artifact:${item.id}:${artifact.id}`, taskID: item.id, taskTitle: item.objective || '未命名任务',
      revisionLabel: taskArtifactRevisionLabel(item, artifact), artifact }))),
  ];
  const localFinalDeliveries: FinalConversationDelivery[] = [];
  const tasksAwaitingConversationReply = tasks.filter((task) => {
    if (taskPrivacyBlockedIDs.has(task.id)) return false;
    // A newly requested revision owns the next result even while the previous
    // revision is still current on the worker. Its late reply stays in history.
    if (taskHasPendingRevision(task)) return true;
    const sourceSequence = conversationMessageItems.reduce((latest, message) =>
      message.role === 'user' && (message.task_id === task.id || message.related_task_id === task.id)
        ? Math.max(latest, message.sequence) : latest, -1);
    const appliedReplyVisible = conversationMessageItems.some((message) =>
      isAppliedTaskReplyMessage(message, task.id, sourceSequence, task.assistant_message, task.current_revision, task.outcome));
    const revision = task.current_revision;
    const confirmed = task.assistant_message;
    if (appliedReplyVisible && conversationID && task.initiator_id === user?.id && !task.result_message_pending &&
        typeof revision === 'number' &&
        (task.result_message_published || terminalTaskStatuses.has(task.status))) {
      const hasExactSnapshot = confirmed?.task_revision === revision && confirmed.status === 'completed' &&
        confirmed.result_event_sequence != null;
      const appliedFinal = conversationMessageItems.reduce<ConversationMessage | undefined>((latest, message) => {
        if (message.conversation_id !== conversationID || !isAppliedTaskReplyMessage(message, task.id, sourceSequence, confirmed, revision, task.outcome)) return latest;
        const isPublishedBatchSource = task.result_message_published && message.sources?.some((source) =>
          source.task_id === task.id && source.task_revision === revision);
        if (!isPublishedBatchSource && (hasExactSnapshot ? message.id !== confirmed.id : message.task_id !== task.id)) return latest;
        return !latest || message.sequence > latest.sequence ? message : latest;
      }, undefined);
      if (appliedFinal) localFinalDeliveries.push({ conversationID, taskID: task.id, revision, messageID: appliedFinal.id });
    }
    if (task.result_message_pending || (task.result_message_published && !appliedReplyVisible)) return true;

    // Task terminal-delivery runs after the Task status event and does not
    // publish another Task event. Keep a low-frequency message refresh alive
    // until the applied assistant result reaches this page.
    const terminalDeliveryCanReply = terminalTaskStatuses.has(task.status) ||
      (task.status === 'waiting_user' && terminalDeliveryWaitingReasons.has(task.waiting_reason ?? '') &&
        task.pending_request?.status !== 'pending' && !task.clarification_request);
    if (!terminalDeliveryCanReply) return false;
    return !appliedReplyVisible;
  });
  const conversationReplyRefreshKey = tasksAwaitingConversationReply.map((task) =>
    `${task.id}:${task.status}:${task.current_revision ?? ''}:${task.desired_revision ?? ''}:${task.event_sequence ?? ''}:${task.waiting_reason ?? ''}:` +
    `${task.result_message_pending ? 'pending' : ''}:` +
    `${task.result_message_published ? 'published' : ''}:${task.assistant_message?.result_event_sequence ?? ''}`)
    .sort().join('|');
  const conversationReplyRefreshAttempts = useRef<{ key: string; count: number } | null>(null);
  useEffect(() => {
    if (!conversationID || !conversationReplyRefreshKey) {
      conversationReplyRefreshAttempts.current = null;
      return;
    }
    if (messageReadError) return;
    if (conversationReplyRefreshAttempts.current?.key !== conversationReplyRefreshKey) {
      conversationReplyRefreshAttempts.current = { key: conversationReplyRefreshKey, count: 0 };
    }
    const attempts = conversationReplyRefreshAttempts.current;
    if (!attempts) return;
    const queryKey = ['conversation-messages', conversationID] as const;
    let active = true;
    let timer: number | undefined;
    const scheduleRefresh = () => {
      if (!active || conversationReplyRefreshAttempts.current?.key !== conversationReplyRefreshKey) return;
      const delay = conversationReplyRefreshDelaysMs[Math.min(attempts.count, conversationReplyRefreshDelaysMs.length - 1)];
      timer = window.setTimeout(() => {
        if (!active || conversationReplyRefreshAttempts.current?.key !== conversationReplyRefreshKey) return;
        if (client.getQueryState(queryKey)?.fetchStatus === 'fetching') {
          scheduleRefresh();
          return;
        }
        attempts.count = Math.min(attempts.count + 1, conversationReplyRefreshDelaysMs.length - 1);
        void client.invalidateQueries({ queryKey, exact: true }).finally(scheduleRefresh);
      }, delay);
    };
    scheduleRefresh();
    return () => {
      active = false;
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [client, conversationID, conversationReplyRefreshKey, messageReadError]);
  const tasksByID = new Map(tasks.map((task) => [task.id, task]));
  const activePanelTasks = tasks.filter((task) => !terminalTaskStatuses.has(task.status));
  const selectedActiveTask = activePanelTasks.find((task) => task.id === taskDetailTaskID);
  const streamedTasks = [
    ...(selectedActiveTask ? [selectedActiveTask] : []),
    ...activePanelTasks.filter((task) => task.id !== selectedActiveTask?.id),
  ].slice(0, maxTaskEventStreams);
  const showConsolidatedNetworkError = [
    { failed: capabilities.isError, error: capabilities.error },
    { failed: conversations.isError, error: conversations.error },
    { failed: Boolean(user) && mainConversation.isError, error: mainConversation.error },
    { failed: models.isError, error: models.error },
    { failed: availableModels.isError, error: availableModels.error },
    { failed: preferences.isError, error: preferences.error },
    { failed: hosts.isError, error: hosts.error },
    { failed: sharedHosts.isError, error: sharedHosts.error },
    { failed: execution.isError, error: execution.error },
    { failed: Boolean(conversationID) && conversationDetail.isError, error: conversationDetail.error },
    { failed: Boolean(mainConversationID) && mainConversationDetail.isError, error: mainConversationDetail.error },
    { failed: Boolean(conversationID) && conversationTasks.isError, error: conversationTasks.error },
    { failed: taskPanelOpen && taskPanelTab === 'tasks' && accountTasks.isError, error: accountTasks.error },
    { failed: Boolean(user?.id) && waitingAccountTasks.isError, error: waitingAccountTasks.error },
    { failed: Boolean(conversationID) && taskPanelOpen && recentConversationTasks.isError, error: recentConversationTasks.error },
    ...conversationPreviewQueries.map((query) => ({ failed: query.isError, error: query.error })),
    ...taskQueries.map((query) => ({ failed: query.isError, error: query.error })),
  ].some((item) => item.failed && isTransientNetworkError(item.error));
  const networkErrorToastID = useRef<number | null>(null);
  useEffect(() => {
    if (!showConsolidatedNetworkError) {
      if (networkErrorToastID.current !== null) dismiss(networkErrorToastID.current);
      networkErrorToastID.current = null;
      return;
    }
    if (networkErrorToastID.current === null) {
      networkErrorToastID.current = notify('网络异常，部分对话数据暂时无法读取。', 'error');
    }
  }, [dismiss, notify, showConsolidatedNetworkError]);
  const selected = conversationsData.find((item) => item.id === conversationID) ?? conversationDetail.data;
  const readyModels = models.data?.items.filter((item) => item.checked_at && item.capabilities.text) ?? [];
  const unavailableModels = models.data?.items.filter((item) => !item.checked_at || !item.capabilities.text) ?? [];
  const modelConfigurationKnown = models.isSuccess && !models.isStale;
  const enabledMCPConnectors = mcpConnectors.data?.items.filter((item) => item.enabled) ?? [];
  const selectMCPConnector = (id: string, checked: boolean) => {
    composerEditRevision.current += 1;
    const snapshot = latestComposerDraft.current;
    const current = snapshot?.identity === composerDraftIdentity ? snapshot.draft.mcpConnectorIDs : mcpConnectorIDs;
    const next = checked ? [...new Set([...current, id])] : current.filter((item) => item !== id);
    updateComposerDraftSnapshot({ mcpConnectorIDs: next });
    setMcpConnectorIDs(next);
  };
  const refreshMCPConnectorsForUse = () => {
    void mcpConnectors.refetch().then((result) => {
      if (result.isError) {
        mcpConnectorErrorToastID.current = notify('暂时无法读取工具连接，请稍后重试。', 'error');
      } else {
        if (mcpConnectorErrorToastID.current !== null) dismiss(mcpConnectorErrorToastID.current);
        mcpConnectorErrorToastID.current = null;
        if (!result.data?.items.some((item) => item.enabled)) {
          notify('当前没有已启用的工具连接。', 'info');
          openNotices();
        }
      }
    });
  };
  const defaultModelID = availableModels.data?.default_model_id;
  const defaultModelReady = Boolean(availableModels.data?.default_model_configured && defaultModelID &&
    availableModels.data.items.some((item) => item.id === defaultModelID) &&
    readyModels.some((item) => item.id === defaultModelID));
  const chosenModelID = modelID || preferences.data?.selected_model_id ||
    (defaultModelReady ? defaultModelID : readyModels.length === 1 ? readyModels[0]?.id : '') || '';
  const effectiveModelID = chosenModelID;
  const cloudTasksAvailable = capabilities.isSuccess
    ? capabilities.data.supported_features.includes('cloud_tasks')
    : undefined;
  const requestExecutionEnable = () => {
    const state = execution.data;
    if (!user?.id || !state || state.owner_id !== user.id || state.state !== 'disabled') {
      void execution.refetch();
      return;
    }
    enableExecution.reset();
    setEnableExecutionConfirmationOpen(true);
  };
  const confirmExecutionEnable = () => {
    const state = execution.data;
    if (!user?.id || !state || state.owner_id !== user.id || state.state !== 'disabled') {
      void execution.refetch();
      setEnableExecutionConfirmationOpen(false);
      return;
    }
    const previous = enableExecutionAttempt.current;
    const attempt = previous?.userID === user.id && previous.epoch === state.epoch
      ? previous : { userID: user.id, epoch: state.epoch, key: newIdempotencyKey() };
    enableExecutionAttempt.current = attempt;
    enableExecution.mutate({ ownerID: user.id, epoch: state.epoch, key: attempt.key });
  };
  const hostItems = useMemo(() => hosts.data?.items ?? [], [hosts.data?.items]);
  const preferredHostID = preferences.data?.default_host_id || (hostItems.length === 1 ? hostItems[0]?.id : '') || '';
  const computerHostOptions = useMemo<ComputerHostOption[]>(() => [
    ...hostItems.map((host) => ({ id: host.id, name: host.name || host.id, url: host.url, state: host.state, owned: true, permissions: [], control_state: host.control_state })),
    ...(sharedHosts.data?.items ?? []).map((host) => ({
      id: host.id, name: host.name || host.id, url: host.url, state: host.state, owned: false, permissions: host.permissions,
    })),
  ], [hostItems, sharedHosts.data?.items]);
  const selectedComputerHost = useMemo(() => preferredHostID ? computerHostOptions.find((host) => host.id === preferredHostID) : undefined,
    [computerHostOptions, preferredHostID]);
  const selectedComputerTargets = useMemo(() => selectedComputerHost ? hostEmbedTargetPlan(selectedComputerHost) : [], [selectedComputerHost]);
  const computerControl = useQuery({
    queryKey: ['host-control', selectedComputerHost?.id ?? ''],
    queryFn: () => portalApi.hostControl(selectedComputerHost!.id),
    enabled: Boolean(selectedComputerHost),
  });
  const computerControlHeldByMe = computerControl.data?.control_state === 'user'
    && computerControl.data.control_lease_active && computerControl.data.control_lease_held_by_me
    && !computerControl.isFetching && !computerControl.isError;
  const computerEmbedFailed = computerEmbed?.status === 'error' && computerEmbed.conversationID === conversationID
    && computerEmbed.hostID === selectedComputerHost?.id;
  const computerEmbedReady = computerEmbed?.status === 'ready';
  const requestComputerEmbed = useCallback(async (requestedTarget?: HostEmbedTicketRequest['target']) => {
    const target = requestedTarget ?? 'browser';
    if (!conversationID) { setComputerPanelError('先发送一条消息创建当前旁聊，再连接云端电脑。'); return; }
    if (!selectedComputerHost) { setComputerPanelError('请先在云端电脑设置中配置默认电脑。'); return; }
    if (selectedComputerHost.state !== 'running') { setComputerPanelError('此电脑当前未运行，启动后才能连接。'); return; }
    if (!selectedComputerTargets.includes(target)) { setComputerPanelError('当前账号没有此电脑的可用工作台权限。'); return; }
    if (computerConnecting) return;
    if (computerLockAck.current) {
      window.clearTimeout(computerLockAck.current.timer);
      computerLockAck.current.resolve(false);
      computerLockAck.current = null;
    }
    computerCommandSequences.current = { selection: 0, lock: 0 };
    computerLockRequested.current = null;
    computerControlReport.current = '';
    const generation = ++computerRequestGeneration.current;
    setComputerConnecting(true);
    setComputerPanelError('');
    setComputerEmbed(null);
    setComputerControlExpanded(false);
    try {
      const desktopBridge = nativeWorkbenchBridge();
      if (desktopBridge?.openHostWorkbenchEmbed) {
        const opened = await desktopBridge.openHostWorkbenchEmbed({
          hostID: selectedComputerHost.id, conversationID,
          initialTarget: target, targets: selectedComputerTargets,
          shared: !selectedComputerHost.owned,
        }) as { hostID?: unknown; hostOrigin?: unknown; conversationID?: unknown; nonce?: unknown; targets?: unknown };
        if (generation !== computerRequestGeneration.current) {
          if (typeof opened?.nonce === 'string') void desktopBridge.closeHostWorkbenchEmbed?.(opened.nonce);
          return;
        }
        if (opened?.hostID !== selectedComputerHost.id || opened.conversationID !== conversationID ||
          typeof opened.hostOrigin !== 'string' || typeof opened.nonce !== 'string' || !Array.isArray(opened.targets) ||
          !opened.targets.length || !opened.targets.every((item) => selectedComputerTargets.includes(item as HostEmbedTicket['targets'][number]))) {
          throw new Error('桌面客户端返回了无效的工作台状态。');
        }
        setComputerEmbed({ conversationID, hostID: selectedComputerHost.id, hostOrigin: opened.hostOrigin, nonce: opened.nonce,
          targets: opened.targets as HostEmbedTicket['targets'], native: true, status: 'loading', remoteDesktop: 'connecting',
          activeTarget: target === 'workspace' ? 'files' : target as ComputerEmbedSession['activeTarget'],
          controlLocked: true, controlVersion: null, selectionSeq: null, lockSeq: null });
        return;
      }
      const issued = await portalApi.issueHostEmbedTicket(selectedComputerHost.id, {
        conversation_id: conversationID, target, targets: selectedComputerTargets,
      });
      if (generation !== computerRequestGeneration.current) return;
      const hostURL = new URL(selectedComputerHost.url);
      const exchangeURL = new URL(issued.exchange_url);
      const allowedTargets = new Set(selectedComputerTargets);
      const validTargets = issued.targets.length > 0 && issued.targets.every((target) => allowedTargets.has(target));
      if (hostURL.username || hostURL.password || exchangeURL.origin !== hostURL.origin ||
        exchangeURL.pathname !== '/__ch/embed-auth' || exchangeURL.search || exchangeURL.hash ||
        exchangeURL.username || exchangeURL.password || !/^[\w-]{43}$/.test(issued.ticket) ||
        !/^[\w-]{32}$/.test(issued.embed_nonce) || !validTargets || !issued.targets.includes(target)) {
        throw new Error('电脑连接凭据或授权范围无效，请刷新后重试。');
      }
      setComputerEmbed({
        conversationID, hostID: selectedComputerHost.id, hostOrigin: hostURL.origin,
        exchangeURL: exchangeURL.toString(), nonce: issued.embed_nonce, ticket: issued.ticket,
        targets: issued.targets, status: 'submitting', native: false, remoteDesktop: 'connecting',
        activeTarget: target === 'workspace' ? 'files' : target as ComputerEmbedSession['activeTarget'],
        controlLocked: true, controlVersion: null, selectionSeq: null, lockSeq: null,
      });
    } catch (error) {
      if (generation === computerRequestGeneration.current) {
        setComputerEmbed({ conversationID, hostID: selectedComputerHost.id, hostOrigin: selectedComputerHost.url,
          nonce: `failed-${generation}`, targets: selectedComputerTargets, status: 'error', remoteDesktop: 'connecting',
          activeTarget: null, controlLocked: true, controlVersion: null, selectionSeq: null, lockSeq: null,
          error: errorDetails(error).message || '连接云端电脑失败。' });
      }
    } finally {
      if (generation === computerRequestGeneration.current) setComputerConnecting(false);
    }
  }, [computerConnecting, conversationID, selectedComputerHost, selectedComputerTargets]);
  const applyComputerWorkbenchState = useCallback((nonce: string, message: Record<string, unknown>) => {
    const current = computerEmbedRef.current;
    if (!current || current.nonce !== nonce) return;
    if (typeof message.control_state === 'string' && typeof message.control_lease_active === 'boolean' &&
      typeof message.control_lease_held_by_me === 'boolean' &&
      (typeof message.control_version === 'number' || message.control_version === null)) {
      const signature = [nonce, message.control_state, message.control_version, message.control_lease_active,
        message.control_lease_held_by_me, message.control_lease_expires_at].join(':');
      if (computerControlReport.current !== signature) {
        computerControlReport.current = signature;
        void client.invalidateQueries({ queryKey: ['host-control', current.hostID] });
      }
    }
    const remoteDesktop = ['connecting', 'connected', 'disconnected', 'failed'].includes(String(message.remote_desktop))
      ? message.remote_desktop as ComputerEmbedSession['remoteDesktop'] : current.remoteDesktop;
    const incomingSelectionSeq = Number.isSafeInteger(message.selection_seq) && Number(message.selection_seq) >= 0
      ? Number(message.selection_seq) : null;
    const incomingLockSeq = Number.isSafeInteger(message.lock_seq) && Number(message.lock_seq) >= 0
      ? Number(message.lock_seq) : null;
    const selectionIsCurrent = incomingSelectionSeq !== null &&
      (current.selectionSeq === null || incomingSelectionSeq >= current.selectionSeq);
    const lockIsCurrent = incomingLockSeq !== null &&
      (current.lockSeq === null || incomingLockSeq >= current.lockSeq);
    const activeTarget = selectionIsCurrent && ['browser', 'terminal', 'files', 'vscode'].includes(String(message.active_target))
      ? message.active_target as ComputerEmbedSession['activeTarget'] : current.activeTarget;
    const controlLocked = lockIsCurrent && typeof message.control_locked === 'boolean'
      ? message.control_locked : current.controlLocked;
    const controlVersion = typeof message.control_version === 'number' && Number.isSafeInteger(message.control_version) && message.control_version >= 0
      ? message.control_version : message.control_version === null ? null : current.controlVersion;
    const next: ComputerEmbedSession = {
      ...current,
      status: message.workbench_ready === true ? 'ready' : current.status,
      remoteDesktop, activeTarget, controlLocked, controlVersion,
      selectionSeq: selectionIsCurrent ? incomingSelectionSeq : current.selectionSeq,
      lockSeq: lockIsCurrent ? incomingLockSeq : current.lockSeq,
    };
    computerEmbedRef.current = next;
    setComputerEmbed(next);
    if (message.control_state === 'user' && message.control_lease_active === true && message.control_lease_held_by_me === true) {
      setComputerControlExpanded(true);
    } else if (message.control_state === 'ai' && message.control_lease_active === false && message.control_lease_held_by_me === false) {
      setComputerControlExpanded(false);
    }
    const pending = computerLockAck.current;
    if (pending && pending.nonce === nonce && incomingLockSeq === pending.seq && message.control_locked === pending.locked) {
      window.clearTimeout(pending.timer);
      computerLockAck.current = null;
      computerLockRequested.current = { nonce, locked: pending.locked, seq: pending.seq };
      pending.resolve(true);
    }
  }, [client]);
  const selectComputerTarget = useCallback(async (requested: 'browser' | 'terminal' | 'files' | 'vscode') => {
    const session = computerEmbedRef.current;
    if (!conversationID || !selectedComputerHost || selectedComputerHost.state !== 'running') return;
    if (!computerControlHeldByMe || session?.controlLocked !== false) return;
    const target: HostEmbedTicketRequest['target'] = requested === 'files' && !selectedComputerTargets.includes('files') && selectedComputerTargets.includes('workspace')
      ? 'workspace' : requested;
    if (!selectedComputerTargets.includes(target)) {
      setComputerPanelError('当前账号没有此电脑的可用工作台权限。');
      return;
    }
    setComputerPanelError('');
    if (!session || session.conversationID !== conversationID || session.hostID !== selectedComputerHost.id || session.status === 'error') {
      await requestComputerEmbed(target);
      return;
    }
    if (session.status !== 'ready' || initializedEmbedNonce.current !== session.nonce) return;
    const seq = ++computerCommandSequences.current.selection;
    const sent = await sendComputerCommand(session, { type: 'select_target', target: requested, seq });
    if (!sent) setComputerPanelError('工作台尚未确认功能切换，请重试。');
  }, [computerControlHeldByMe, conversationID, requestComputerEmbed, selectedComputerHost, selectedComputerTargets, sendComputerCommand]);
  const prepareComputerControlAction = useCallback(async () => {
    const ready = await setComputerControlLock(true, true);
    if (!ready) notify('工作台尚未确认已锁定输入，控制权请求没有发送。', 'error');
    return ready;
  }, [notify, setComputerControlLock]);
  useEffect(() => {
    if (!taskPanelOpen || taskPanelTab !== 'computer') {
      computerAutoConnectKey.current = '';
      return;
    }
    if (!conversationID || !selectedComputerHost) return;
    const key = `${conversationID}:${selectedComputerHost.id}`;
    const existing = computerEmbed?.conversationID === conversationID && computerEmbed.hostID === selectedComputerHost.id;
    if (existing && computerEmbed?.status !== 'error') return;
    if (computerAutoConnectKey.current === key) return;
    if (computerConnecting) return;
    if (selectedComputerHost.state !== 'running' || !selectedComputerTargets.includes('browser')) return;
    const timer = window.setTimeout(() => {
      computerAutoConnectKey.current = key;
      void requestComputerEmbed('browser');
    }, 0);
    return () => window.clearTimeout(timer);
  }, [computerConnecting, computerEmbed?.conversationID, computerEmbed?.hostID, computerEmbed?.status, conversationID, requestComputerEmbed,
    selectedComputerHost, selectedComputerTargets, taskPanelOpen, taskPanelTab]);
  useEffect(() => {
    if (!computerEmbedReady || !computerControl.data) return;
    const status = computerControl.data;
    const locked = !(status.control_state === 'user' && status.control_lease_active && status.control_lease_held_by_me
      && !computerControl.isFetching && !computerControl.isError);
    void setComputerControlLock(locked);
  }, [computerControl.data, computerControl.isError, computerControl.isFetching, computerEmbed?.nonce, computerEmbedReady, setComputerControlLock]);
  const mergedDisplayMessages = mergeTaskAssistantMessages(conversationMessageItems, tasks);
  const selectedVariantMap = new Map(Object.entries(selectedMessageVariantVersions).map(([groupID, version]) => [groupID, version]));
  const variantTimeline = buildMessageVariantTimeline(mergedDisplayMessages, selectedVariantMap);
  const displayMessages = variantTimeline.items;
  const tasklessClarificationMessages = displayMessages.filter((message) => Boolean(user?.id) && message.role === 'user' &&
    message.conversation_id === conversationID && message.delivery_status === 'applied' && message.routing_status === 'waiting_user' &&
    !message.task_id && !message.related_task_id && !message.duplicate_of_message_id);
  const turnGateQueries = useQueries({ queries: tasklessClarificationMessages.map((message) => {
    const actorID = user?.id ?? '';
    return {
      queryKey: ['conversation-turn-gates', actorID, message.conversation_id, message.id],
      queryFn: () => portalApi.conversationTurnGates(message.conversation_id, message.id),
      enabled: Boolean(actorID && !conversationContentAccessRevoked),
      retry: false,
      staleTime: 0,
      refetchOnWindowFocus: true,
      refetchInterval: (query: { state: { data: Awaited<ReturnType<typeof portalApi.conversationTurnGates>> | undefined } }) =>
        query.state.data?.items.some((gate) => gate.kind === 'clarification' && gate.status === 'pending' &&
          (!gate.expires_at || Date.parse(gate.expires_at) > Date.now())) ? 5_000 : false,
      refetchIntervalInBackground: false,
    };
  }) });
  const turnGatesByMessageID = new Map(tasklessClarificationMessages.map((message, index) =>
    [message.id, turnGateQueries[index]] as const));
  const localDeliveryObserver = useMemo(() => newConversationDeliveryObserver((detail) => {
    window.dispatchEvent(new CustomEvent(conversationFinalAppliedEvent, { detail }));
  }), []);
  const localDeliveryScope = user?.id && capabilities.data?.service_instance_id && conversationID
    ? JSON.stringify([capabilities.data.service_instance_id, user.id, conversationID]) : '';
  const remoteReceiptReady = Boolean(nativeWorkbenchBridge() &&
    capabilities.data?.supported_features.includes('conversation_delivery_receipts_v1'));
  const appliedDeliveryMessageIDs = new Set(displayMessages
    .filter((message) => !message.snapshotStatus || message.snapshotStatus === 'completed').map((message) => message.id));
  const localFinalDeliveryKey = localFinalDeliveries.map((item) =>
    `${item.conversationID}:${item.taskID}:${item.revision}:${item.messageID}`).join('|');
  useNativePCFinalDelivery(remoteReceiptReady ? localDeliveryScope : '', localFinalDeliveries
    .filter((item) => appliedDeliveryMessageIDs.has(item.messageID)));
  useEffect(() => {
    const appliedIDs = new Set(displayMessages.filter((message) => !message.snapshotStatus || message.snapshotStatus === 'completed').map((message) => message.id));
    const observeVisibleConversation = () => {
      if (document.visibilityState === 'visible') localDeliveryObserver(localDeliveryScope, localFinalDeliveries.filter((item) => appliedIDs.has(item.messageID)));
    };
    observeVisibleConversation();
    document.addEventListener('visibilitychange', observeVisibleConversation);
    return () => document.removeEventListener('visibilitychange', observeVisibleConversation);
    // The key is a stable projection of every field consumed above; query snapshots may recreate the array without changing any receipt.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [localDeliveryScope, localDeliveryObserver, localFinalDeliveryKey, displayMessages]);

  const messageVariantOperationGroups = (conversationRequiresPrivacyReset ? [] : [...variantTimeline.groups.values()]).flatMap((group) => {
    const groupMessages = [...group.versions.values()].flatMap((version) => version.messages);
    const interruptedMessages = groupMessages.filter((item) => item.role === 'assistant' && item.output_status === 'interrupted');
    const operations = variantOutbox.entries.filter((entry) => entry.operation.input.conversationID === conversationID &&
      (entry.operation.input.messageID === group.id || group.messageIDs.has(entry.operation.input.messageID)) &&
      entry.operation.status !== 'failed');
    return group.versions.size > 1 || interruptedMessages.length > 0 || operations.length > 0
      ? [{ group, groupMessages, interruptedMessages, operations }]
      : [];
  });
  const latestUserMessageByTaskID = new Map<string, string>();
  const relatedUserMessageByTaskID = new Map<string, string>();
  const latestSourceUserMessageByTaskID = new Map<string, string>();
  const latestUserMessageSequenceByTaskID = new Map<string, number>();
  for (const message of displayMessages) {
    if (message.role !== 'user') continue;
    if (message.task_id) latestSourceUserMessageByTaskID.set(message.task_id, message.id);
    else if (message.related_task_id) relatedUserMessageByTaskID.set(message.related_task_id, message.id);
    for (const taskID of new Set([message.task_id, message.related_task_id].filter((id): id is string => Boolean(id)))) {
      latestUserMessageSequenceByTaskID.set(taskID, Math.max(latestUserMessageSequenceByTaskID.get(taskID) ?? -1, message.sequence));
    }
  }
  for (const [taskID, messageID] of relatedUserMessageByTaskID) latestUserMessageByTaskID.set(taskID, messageID);
  for (const [taskID, messageID] of latestSourceUserMessageByTaskID) latestUserMessageByTaskID.set(taskID, messageID);
  // Keep live questions near the composer instead of depending on which history
  // pages happen to be open. Authorization still comes from fresh Task details.
  const liveClarifications = new Map<string, Task | undefined>();
  const liveClarificationKeys: string[] = [];
  for (const task of tasks) {
    const request = task.clarification_request;
    if (!request || !taskAttentionActionIsAvailableForCurrentUser(task, 'clarify', user?.id)) continue;
    liveClarifications.set(task.id, task);
    liveClarificationKeys.push(clarificationDraftKey(task.id, request.id, request.version));
  }
  // Keep the response receipt in the same card while fresh Task details converge.
  for (const [taskID, interaction] of Object.entries(clarificationInteractions)) {
    if (interaction.conversationID === conversationID && interaction.actorID === user?.id &&
        !liveClarifications.has(taskID)) liveClarifications.set(taskID, tasksByID.get(taskID));
  }
  const liveClarificationKey = liveClarificationKeys.sort().join('|');
  const acknowledgedUserMessageByTaskID = new Map<string, string>();
  const ambiguousAcknowledgementTaskIDs = new Set<string>();
  for (const message of displayMessages) {
    const linkedTaskID = message.task_id ?? message.related_task_id;
    if (message.role !== 'user' || !linkedTaskID || message.agent_acknowledged !== true) continue;
    if (acknowledgedUserMessageByTaskID.has(linkedTaskID)) ambiguousAcknowledgementTaskIDs.add(linkedTaskID);
    else acknowledgedUserMessageByTaskID.set(linkedTaskID, message.id);
  }
  const variantSelectionSignature = JSON.stringify(Object.entries(selectedMessageVariantVersions).sort(([left], [right]) => left.localeCompare(right)));
  let showConversationThinking = displayMessages.some((message) => message.role === 'assistant' && message.snapshotStatus === 'streaming');
  const checkedTaskIDs = new Set<string>();
  for (const message of [...displayMessages].reverse()) {
    if (message.role !== 'user' || message.duplicate_of_message_id) continue;
    const taskID = message.task_id ?? message.related_task_id;
    if (!taskID) {
      if (message.routing_status === 'processing' && !messages.isError && !messages.isRefetchError) showConversationThinking = true;
      continue;
    }
    if (checkedTaskIDs.has(taskID)) continue;
    checkedTaskIDs.add(taskID);
    const task = tasksByID.get(taskID);
    const taskQuery = taskQueries[taskIDs.indexOf(taskID)];
    const revisionIsCurrent = task?.current_revision === undefined || task?.desired_revision === undefined ||
      task.current_revision === task.desired_revision;
    if (!task || taskQuery?.isError || taskQuery?.isRefetchError || task.status !== 'running' ||
      task.current_revision_started !== true || !revisionIsCurrent || task.waiting_reason || task.pending_request?.status === 'pending') continue;
    showConversationThinking = true;
  }
  const latestDisplayMessageContent = displayMessages.at(-1)?.content;
  const loadOlderMessages = async () => {
    const view = conversationView.current;
    if (!view || !conversationID || !messages.hasNextPage || messages.isFetchingNextPage || historyLoadsInFlight.current.has(conversationID)) return;
    const targetConversationID = conversationID;
    historyLoadsInFlight.current.add(targetConversationID);
    olderMessagesAnchor.current = { conversationID: targetConversationID, height: view.scrollHeight, top: view.scrollTop };
    followConversation.current = false;
    setShowJumpToLatest(true);
    try {
      const result = await messages.fetchNextPage();
      if (selectedConversation.current !== targetConversationID) return;
      if (result.isFetchNextPageError) olderMessagesAnchor.current = null;
      else setHistoryPageLoadVersion((version) => version + 1);
    } finally {
      historyLoadsInFlight.current.delete(targetConversationID);
    }
  };
  const selectMessageVariantVersion = (groupID: string, version: number) => {
    variantScrollAnchor.current = conversationView.current?.scrollTop ?? 0;
    followConversation.current = false;
    setSelectedMessageVariantVersions((current) => ({ ...current, [groupID]: version }));
  };
  const submissionModelID = readyModels.some((item) => item.id === effectiveModelID) ? effectiveModelID : '';
  const taskActionKey = (scope: string, fingerprint: string) => {
    const previous = pendingTaskActions.get(scope);
    if (previous?.fingerprint === fingerprint) return previous.key;
    const key = newIdempotencyKey();
    setPendingTaskActions((current) => new Map(current).set(scope, { fingerprint, key }));
    return key;
  };
  const clearTaskActionKey = (scope: string, key: string) => {
    setPendingTaskActions((current) => {
      if (current.get(scope)?.key !== key) return current;
      const next = new Map(current);
      next.delete(scope);
      return next;
    });
  };
  const handleTaskActionError = async (error: unknown, taskID: string) => {
    const details = errorDetails(error);
    if (details.code === 'conflict') {
      await client.invalidateQueries({ queryKey: ['task', taskID] });
      notify('任务状态已变化，已刷新最新状态。请核对后再操作。', 'error');
      return;
    }
    notify(details.message, 'error');
  };
  const refreshModelRecoveryTaskViews = async (taskID: string, targetConversationID: string) => Promise.all([
    client.invalidateQueries({ queryKey: ['task', taskID] }),
    client.invalidateQueries({ queryKey: ['assistant-account-tasks'] }),
    client.invalidateQueries({ queryKey: ['conversation-tasks', targetConversationID] }),
    client.invalidateQueries({ queryKey: ['conversation-messages', targetConversationID] }),
  ]);
  const retryTaskModelRecovery = async (task: Task) => {
    if (!user?.id || modelRecoveryRetriesInFlight.current.has(task.id)) return;
    modelRecoveryRetriesInFlight.current.add(task.id);
    setModelRecoveryRetryingTaskIDs((current) => new Set(current).add(task.id));
    const actionScope = `model-recovery:${task.id}`;
    let idempotencyKey: string | undefined;
    try {
      const freshTask = await client.fetchQuery({
        queryKey: ['task', task.id], queryFn: () => portalApi.task(task.id), staleTime: 0,
      });
      if (freshTask.conversation_id !== task.conversation_id || !taskModelRecoveryRetryIsAvailable(freshTask)) {
        await refreshModelRecoveryTaskViews(task.id, task.conversation_id);
        notify('任务状态已变化，已刷新最新状态。请核对后再操作。', 'error');
        return;
      }
      const request = {
        expected_revision: freshTask.current_revision!,
        expected_event_sequence: freshTask.event_sequence!,
      };
      const fingerprint = JSON.stringify(request);
      idempotencyKey = taskActionKey(actionScope, fingerprint);
      const updatedTask = await portalApi.retryTaskModelRecovery(task.id, request, idempotencyKey);
      client.setQueryData<Task>(['task', task.id], (current) => current && current.event_sequence > updatedTask.event_sequence
        ? current : updatedTask);
      clearTaskActionKey(actionScope, idempotencyKey);
      await refreshModelRecoveryTaskViews(task.id, freshTask.conversation_id);
      notify('已提交任务恢复请求，正在更新最新状态。', 'success');
    } catch (error) {
      if (errorDetails(error).code === 'conflict' && idempotencyKey) clearTaskActionKey(actionScope, idempotencyKey);
      await refreshModelRecoveryTaskViews(task.id, task.conversation_id);
      const uncertain = !(error instanceof ApiError) || error.status >= 500 || [408, 425, 429].includes(error.status);
      if (uncertain) notify('任务恢复请求结果待确认，正在刷新任务状态；请核对后再操作。', 'error');
      else await handleTaskActionError(error, task.id);
    } finally {
      modelRecoveryRetriesInFlight.current.delete(task.id);
      setModelRecoveryRetryingTaskIDs((current) => {
        if (!current.has(task.id)) return current;
        const next = new Set(current);
        next.delete(task.id);
        return next;
      });
    }
  };
  const createTaskModelRecoveryRetryHandler = (task: Task) => () => {
    void retryTaskModelRecovery(task);
  };
  const sendVariantOperation = async (entry: MessageVariantOutboxEntry): Promise<boolean> => {
    const key = entry.operation.input.idempotencyKey;
    if (sendingVariantOperationKeys.current.has(key)) return false;
    sendingVariantOperationKeys.current.add(key);
    try {
      if (entry.scope !== variantOutbox.currentScope || entry.operation.input.actorID !== user?.id ||
        entry.operation.input.serviceInstanceID !== capabilities.data?.service_instance_id) {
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
        void client.invalidateQueries({ queryKey: ['conversation-messages', entry.operation.input.conversationID] });
        notify('还没确认消息是否更新。可在原消息下点「核对并重试」，不会重复提交。', 'error');
        return false;
      }
      await variantOutbox.remove(entry.scope, key);
      if (result.state !== 'failed') {
        setSelectedMessageVariantVersions((current) => ({ ...current, [result.variant_group_id]: result.variant_version }));
      }
      void client.invalidateQueries({ queryKey: ['conversation-messages', entry.operation.input.conversationID] });
      void client.invalidateQueries({ queryKey: ['conversation-tasks', entry.operation.input.conversationID] });
      if (result.state === 'failed') {
        notify('服务端已确认消息版本操作失败；对话已刷新。', 'error');
        return false;
      }
      notify(result.state === 'completed' ? '已创建新的消息版本。' : '消息版本操作已受理，正在更新对话。', 'success');
      return true;
    } catch (error) {
      const staleVersion = error instanceof ApiError && error.status === 409;
      const uncertain = !(error instanceof ApiError) || error.status >= 500 || [408, 425, 429].includes(error.status);
      const details = errorDetails(error);
      await variantOutbox.change(entry.scope, key, (operation) => ({ ...operation,
        status: staleVersion ? 'failed' : uncertain ? 'unknown' : 'failed', error: staleVersion
          ? '版本已变化，已刷新消息；请选中最新版本后重新操作。' : details.message }));
      if (staleVersion) {
        await client.invalidateQueries({ queryKey: ['conversation-messages', entry.operation.input.conversationID] });
        notify('消息版本已变化，已刷新对话；请核对后再操作。', 'error');
      } else if (uncertain) notify('还没确认这次更改。可在原消息下点「核对并重试」，不会重复提交。', 'error');
      else notify(details.message, 'error');
      return false;
    } finally {
      sendingVariantOperationKeys.current.delete(key);
    }
  };

  const startVariantOperation = async (groupID: string, messageID: string) => {
    const group = variantTimeline.groups.get(groupID);
    const serviceInstanceID = capabilities.data?.service_instance_id;
    if (conversationRequiresPrivacyReset) {
      notify('请新建空白会话并重新描述请求。', 'error');
      return false;
    }
    if (!group || !user?.id || !serviceInstanceID) {
      notify('账号、服务或消息版本尚未确认，无法执行此操作。', 'error');
      return false;
    }
    try {
      const operation = await variantOutbox.enqueue({
        conversationID: conversationID!, messageID, action: 'continue_generation', expectedVersion: group.latestVersion,
        serviceInstanceID, actorID: user.id,
      });
      return sendVariantOperation(operation);
    } catch (error) {
      notify(errorDetails(error).message, 'error');
      return false;
    }
  };

  const sendMessage = async (entry: MessageOutboxEntry, reconcile: boolean) => {
    if (!desktopSessionConnectedRef.current || networkAvailabilityRef.current !== 'online' || !navigator.onLine) {
      await outbox.change(entry.scope, entry.message.request.client_message_id, (current) => ({
        ...current, status: current.status === 'accepted' ? 'accepted' : 'pending',
        error: '网络已断开，消息保留在本机；恢复连接后再发送。',
      })).catch(() => undefined);
      return;
    }
    let { scope, message } = entry;
    const id = message.request.client_message_id;
    if (sendingMessageIDs.current.has(id)) return;
    sendingMessageIDs.current.add(id);
    let accepted = message.status === 'accepted' && Boolean(message.messageID);
    const checkScope = () => {
      if (!desktopSessionConnectedRef.current || networkAvailabilityRef.current !== 'online' || !navigator.onLine) throw new OfflineMessageError();
      if (!activeOutboxScope.current || scope !== activeOutboxScope.current || scope === outbox.unknownScope || !message.actorID
        || message.actorID !== user?.id || !message.serviceInstanceID || message.serviceInstanceID !== capabilities.data?.service_instance_id) {
        throw new Error('账号或服务尚未确认，消息保留在本机。');
      }
    };
    try {
      if (scope === outbox.unknownScope) {
        if (!capabilities.data?.service_instance_id || !reconcile) {
          await outbox.change(scope, id, (current) => ({ ...current, status: 'pending', error: '等待确认原服务和账号。' }));
          return;
        }
        message = { ...message, serviceInstanceID: capabilities.data.service_instance_id };
        const nextScope = await outbox.add(message);
        await outbox.remove(scope, id);
        scope = nextScope;
      }
      checkScope();
      const currentCapabilities = await portalApi.capabilities();
      if (currentCapabilities.service_instance_id !== message.serviceInstanceID) {
        throw new Error('服务身份已变化，消息保留在原服务的本机队列中。');
      }
      let targetID = message.conversationID;
      if (!targetID) {
        if (!message.conversationCreateKey) throw new Error('缺少会话编号，请重新核对。');
        const original = message.conversationCreateTitle === undefined
          ? firstOutboxConversationMessage(await messageOutbox.read(scope), message) : message;
        const title = original.conversationCreateTitle === undefined
          ? conversationTitleFromText(original.request.content) : original.conversationCreateTitle;
        checkScope();
        const created = await portalApi.createConversation(title ? { title } : {}, message.conversationCreateKey, message.serviceInstanceID!, message.actorID);
        targetID = created.id;
        await outbox.bindConversation(scope, message.actorID, message.conversationCreateKey, targetID);
        checkScope();
        message = { ...message, conversationID: targetID };
        const localDraftID = `local:${message.conversationCreateKey}`;
        const draftScope = assistantComposerDraftScope(message.serviceInstanceID!, message.actorID);
        const localDraftIdentity = JSON.stringify([draftScope, localDraftID]);
        let canSelectCreatedConversation = true;
        if (localConversationKeyRef.current === message.conversationCreateKey) canSelectCreatedConversation = await persistActiveComposerDraft();
        try {
          const localDraft = canSelectCreatedConversation ? await assistantDraftStorage.get(draftScope, localDraftID) : null;
          if (localDraft) {
            const latest = composerDraftSnapshots.current.get(localDraftIdentity)?.draft ?? localDraft;
            const migratedDraft = { ...latest, id: targetID, conversationID: targetID };
            migratedComposerDrafts.current.set(localDraftIdentity, targetID);
            composerDraftSnapshots.current.set(JSON.stringify([draftScope, targetID]), { scope: draftScope, draft: migratedDraft });
            await persistComposerDraft(draftScope, migratedDraft);
            await assistantDraftStorage.remove(draftScope, localDraftID);
            composerDraftSnapshots.current.delete(localDraftIdentity);
            client.setQueryData<AssistantComposerDraft[]>(['assistant-composer-drafts', draftScope], (previous) =>
              (previous ?? []).filter((item) => item.id !== localDraftID));
          }
        } catch (error) {
          migratedComposerDrafts.current.delete(localDraftIdentity);
          canSelectCreatedConversation = false;
          setComposerDraftError(errorDetails(error).message);
        }
        if (canSelectCreatedConversation && localConversationKeyRef.current === message.conversationCreateKey && activeOutboxScope.current === scope) {
          newConversationKey.current = null;
          activeDraftLoad.current = JSON.stringify([draftScope, targetID]);
          setHydratedComposerDraftKey(activeDraftLoad.current);
          setConversationID(targetID);
        }
      }

      if (reconcile || message.status === 'accepted' || message.status === 'unknown') {
        const page = await portalApi.conversationMessages(targetID, undefined, id, message.serviceInstanceID!, message.actorID);
        const receipt = page.items.find((item) => item.id === message.messageID || item.client_message_id === id);
        if (receipt) {
          if (receipt.conversation_id !== targetID || receipt.role !== 'user' || receipt.client_message_id !== id ||
            receipt.content !== message.request.content) throw new Error('恢复的消息回执与当前账号或原文不匹配，消息已保留。');
          accepted = true;
          message = { ...message, messageID: receipt.id, status: 'accepted' };
          await outbox.change(scope, id, (current) => ({ ...current, messageID: receipt.id, status: 'accepted', error: undefined }));
          client.setQueryData<ConversationMessagesData>(['conversation-messages', targetID], (previous) => appendConversationReceipt(previous, receipt));
        }
      }

      if (!accepted) {
        const request: ConversationMessageRequest = {
          ...outboxReceiptRequest(message),
          ...(conversationResponseMode(message.request) === 'long_form' ? { response_mode: 'long_form' } : {}),
        };
        await outbox.change(scope, id, (current) => ({ ...current, status: 'sending', error: undefined }));
        checkScope();
        let receipt: ConversationMessage;
        if (needsMessageUpload(request.content)) {
          receipt = await uploadMessage<ConversationMessage>({ conversationID: targetID }, request, message.serviceInstanceID!, message.actorID, checkScope);
        } else {
          try {
            receipt = (await portalApi.acceptConversationMessage(targetID, request, id, message.serviceInstanceID!, message.actorID)).message;
          } catch (error) {
            const uncertain = !(error instanceof ApiError) || error.status >= 500 || [408, 425, 429].includes(error.status);
            if (!uncertain) throw error;
            let recovered: ConversationMessage | undefined;
            try {
              const page = await portalApi.conversationMessages(targetID, undefined, id, message.serviceInstanceID!, message.actorID);
              recovered = page.items.find((item) => item.client_message_id === id);
            } catch {
              throw error;
            }
            if (!recovered) throw error;
            receipt = recovered;
          }
        }
        if (receipt.conversation_id !== targetID || receipt.role !== 'user' || receipt.client_message_id !== id ||
          receipt.content !== request.content) throw new Error('服务端消息回执与当前账号或原文不匹配，请核对后重试。');
        accepted = true;
        message = { ...message, messageID: receipt.id, status: 'accepted' };
        await outbox.change(scope, id, (current) => ({ ...current, messageID: receipt.id, status: 'accepted', error: undefined }));
        client.setQueryData<ConversationMessagesData>(['conversation-messages', targetID], (previous) => appendConversationReceipt(previous, receipt));
      }
      if (recentConversationKey && activeOutboxScope.current === scope) {
        writeRecentConversation(recentConversationKey, targetID);
        client.setQueryData(['assistant-recent-conversation', recentConversationKey], targetID);
      }
      for (const attachment of message.attachments) {
        checkScope();
        const attachmentID = await uploadAssistantAttachment(attachment, message.serviceInstanceID!, message.actorID, checkScope);
        message = { ...message, attachments: message.attachments.map((item) => item.id === attachment.id ? { ...item, attachmentID } : item) };
        await outbox.change(scope, id, (current) => ({ ...current,
          attachments: current.attachments.map((item) => item.id === attachment.id ? { ...item, attachmentID } : item) }));
        checkScope();
        await portalApi.associateConversationAttachment(targetID, message.messageID!, attachment.id, attachmentID, message.serviceInstanceID!, message.actorID);
      }
      await outbox.remove(scope, id);
      void client.invalidateQueries({ queryKey: ['conversations'] });
      void client.invalidateQueries({ queryKey: ['conversation-messages', targetID] });
      void client.invalidateQueries({ queryKey: ['conversation-tasks', targetID] });
    } catch (error) {
      const uncertain = !(error instanceof ApiError) || error.status >= 500 || [408, 425, 429].includes(error.status);
      const offline = error instanceof OfflineMessageError;
      const details = error instanceof ApiError && error.status === 409
        ? '账号、服务或消息状态已变化，消息保留在本机，请核对后重试。'
        : offline ? error.message : errorDetails(error).message;
      await outbox.change(scope, id, (current) => ({ ...current,
        status: accepted ? 'accepted' : offline ? 'pending' : uncertain ? 'unknown' : 'failed', error: details }))
        .catch(() => notify('无法更新本地消息状态，消息将保留等待核对。', 'error'));
    } finally {
      sendingMessageIDs.current.delete(id);
    }
  };
  const respondToApproval = useMutation({
    mutationFn: (request: { taskID: string; approvalID: string; version: number; decision: 'approve' | 'reject'; actionScope: string; key: string }) =>
      portalApi.respondToTaskApproval(request.taskID, request.approvalID,
        { version: request.version, decision: request.decision }, request.key),
    onSuccess: async (_response, request) => {
      clearTaskActionKey(request.actionScope, request.key);
      await Promise.all([
        client.invalidateQueries({ queryKey: ['task', request.taskID] }),
        client.invalidateQueries({ queryKey: ['assistant-account-tasks'] }),
        client.invalidateQueries({ queryKey: ['conversation-tasks', conversationID] }),
        client.invalidateQueries({ queryKey: ['task-approvals'] }),
      ]);
      const decisionLabel = request.decision === 'approve' ? '已允许本次操作' : '已拒绝本次操作';
      notify(`${decisionLabel}，任务后续状态等待更新。`, 'success');
    },
    onError: async (error, request) => {
      if (isResourceNoLongerAccessible(error)) {
        clearTaskActionKey(request.actionScope, request.key);
        client.removeQueries({ queryKey: ['task', request.taskID], exact: true });
        await Promise.all([
          client.invalidateQueries({ queryKey: ['task', request.taskID], exact: true }),
          client.invalidateQueries({ queryKey: ['assistant-account-tasks'] }),
          client.invalidateQueries({ queryKey: ['conversation-tasks'] }),
          client.invalidateQueries({ queryKey: ['task-approvals'] }),
        ]);
        notify(errorDetails(error).message, 'error');
        return;
      }
      await handleTaskActionError(error, request.taskID);
    },
  });
  const submitApprovalDecision = (task: Task, decision: 'approve' | 'reject') => {
    const request = task.pending_request;
    if (!request || request.status !== 'pending' || task.conversation_id !== conversationID ||
        !taskAttentionActionIsAvailableForCurrentUser(task, 'approve', user?.id)) {
      return Promise.reject(new Error('审批状态已变化，请刷新后核对。'));
    }
    const actionScope = `approval:${task.id}:${request.id}`;
    const fingerprint = JSON.stringify({ version: request.version, decision });
    return respondToApproval.mutateAsync({ taskID: task.id, approvalID: request.id, version: request.version,
      decision, actionScope, key: taskActionKey(actionScope, fingerprint) });
  };
  const submitClarificationAnswer = async (task: Task) => {
    const request = task.clarification_request;
    const actorID = user?.id;
    if (!actorID || !request || !taskAttentionActionIsAvailableForCurrentUser(task, 'clarify', actorID) || task.conversation_id !== conversationID) {
      notify('澄清请求已变化，请核对任务最新状态。', 'error');
      return;
    }
    const draftKey = clarificationDraftKey(task.id, request.id, request.version);
    const questionGroup = request.question_group ?? null;
    const structuredDraft = clarificationStructuredDrafts[draftKey] ?? {};
    const structuredBody = questionGroup ? clarificationStructuredRequestBody(questionGroup, structuredDraft) : null;
    if (questionGroup && (questionGroup.id !== request.id || questionGroup.version !== request.version ||
        !clarificationStructuredDraftIsValid(questionGroup, structuredDraft))) return;
    const answer = (clarificationAnswers[draftKey] ?? '').trim();
    if (!questionGroup && !answer) return;
    const isFileDeliveryClarification = isFileDeliveryIntentClarification(request.call_id);
    const fileDeliveryIntent = isFileDeliveryClarification ? clarificationFileDeliveryIntents[draftKey] : undefined;
    if (!questionGroup && isFileDeliveryClarification && (!fileDeliveryIntent ||
      (fileDeliveryIntent === 'required' && !task.workspace_id))) return;
    if (clarificationSubmissionsInFlight.current.has(task.id)) return;
    clarificationSubmissionsInFlight.current.add(task.id);
    const actionScope = `clarification:${task.id}:${request.id}`;
    const fingerprint = JSON.stringify(structuredBody
      ? { call_id: request.call_id, clarification_id: request.id, version: structuredBody.version, answers: structuredBody.answers }
      : { call_id: request.call_id, clarification_id: request.id, version: request.version, answer,
        ...(fileDeliveryIntent ? { file_delivery_intent: fileDeliveryIntent } : {}) });
    const key = taskActionKey(actionScope, fingerprint);
    setClarificationInteractions((current) => ({ ...current, [task.id]: {
      conversationID: task.conversation_id, actorID, clarificationID: request.id, version: request.version, question: request.question, status: 'sending',
    } }));
    try {
      if (structuredBody) {
        await portalApi.answerStructuredTaskClarification(task.id, request.id, structuredBody, key);
      } else {
        await portalApi.answerTaskInput(task.id, {
          clarification_id: request.id,
          clarification_version: request.version,
          answer,
          ...(fileDeliveryIntent ? { file_delivery_intent: fileDeliveryIntent } : {}),
        }, key);
      }
      clearTaskActionKey(actionScope, key);
      setClarificationAnswers((current) => ({ ...current, [draftKey]: '' }));
      setClarificationFileDeliveryIntents((current) => {
        if (!(draftKey in current)) return current;
        const next = { ...current };
        delete next[draftKey];
        return next;
      });
      setClarificationStructuredDrafts((current) => {
        if (!(draftKey in current)) return current;
        const next = { ...current };
        delete next[draftKey];
        return next;
      });
      setClarificationInteractions((current) => ({ ...current, [task.id]: {
        conversationID: task.conversation_id, actorID, clarificationID: request.id, version: request.version, question: request.question,
        status: 'submitted', message: '补充信息已提交，等待任务状态更新。',
      } }));
      await Promise.all([
        client.invalidateQueries({ queryKey: ['task', task.id] }),
        client.invalidateQueries({ queryKey: ['assistant-account-tasks'] }),
        client.invalidateQueries({ queryKey: ['conversation-tasks', conversationID] }),
      ]);
      notify('补充信息已提交，等待任务状态更新。', 'success');
    } catch (error) {
      const details = errorDetails(error);
      if (isResourceNoLongerAccessible(error)) {
        clearTaskActionKey(actionScope, key);
        setClarificationInteractions((current) => ({ ...current, [task.id]: {
          conversationID: task.conversation_id, actorID, clarificationID: request.id, version: request.version, question: request.question,
          status: 'revoked', message: details.message,
        } }));
        client.removeQueries({ queryKey: ['task', task.id], exact: true });
        await Promise.all([
          client.invalidateQueries({ queryKey: ['task', task.id], exact: true }),
          client.invalidateQueries({ queryKey: ['assistant-account-tasks'] }),
          client.invalidateQueries({ queryKey: ['conversation-tasks'] }),
        ]);
        notify(details.message, 'error');
      } else if (details.code === 'conflict') {
        clearTaskActionKey(actionScope, key);
        setClarificationInteractions((current) => ({ ...current, [task.id]: {
          conversationID: task.conversation_id, actorID, clarificationID: request.id, version: request.version, question: request.question,
          status: 'expired', message: '此澄清已过期或版本已变化，正在刷新任务状态。请核对最新问题后再回答。',
        } }));
        await Promise.all([
          client.invalidateQueries({ queryKey: ['task', task.id] }),
          client.invalidateQueries({ queryKey: ['assistant-account-tasks'] }),
          client.invalidateQueries({ queryKey: ['conversation-tasks', conversationID] }),
        ]);
        notify('澄清请求状态已变化，已刷新最新任务状态。请核对后再操作。', 'error');
      } else {
        const uncertain = !(error instanceof ApiError) || error.status >= 500 || [408, 425, 429].includes(error.status);
        setClarificationInteractions((current) => ({ ...current, [task.id]: {
          conversationID: task.conversation_id, actorID, clarificationID: request.id, version: request.version, question: request.question,
          status: uncertain ? 'unknown' : 'failed',
          message: uncertain ? '提交结果待确认；重试相同回答会复用原请求编号。' : details.message,
        } }));
        if (uncertain) notify('补充信息提交结果待确认；重试相同回答会复用原请求编号。', 'error');
        else notify(details.message, 'error');
      }
    } finally {
      clarificationSubmissionsInFlight.current.delete(task.id);
    }
  };
  const cancelComposerAttachmentPreparation = () => {
    const identity = activeComposerDraftIdentity.current;
    if (!identity) return;
    const cancelledIDs = new Set<string>();
    for (const key of preparationKeysForIdentity(identity)) {
      attachmentPreparationGenerations.current.set(key, (attachmentPreparationGenerations.current.get(key) ?? 0) + 1);
      for (const controller of pdfPreparationControllers.current.get(key) ?? []) controller.abort();
      pdfPreparationControllers.current.delete(key);
      for (const id of preparingAttachmentIDsByDraft.current.get(key) ?? []) cancelledIDs.add(id);
      preparingAttachmentIDsByDraft.current.delete(key);
      attachmentPreparationCounts.current.set(key, 0);
    }
    for (const id of cancelledIDs) preparingAttachmentIDs.current.delete(id);
    setPreparingAttachmentIDsForRender((current) => {
      const next = new Set(current);
      for (const id of cancelledIDs) next.delete(id);
      return next;
    });
    preparingAttachmentCountRef.current = 0;
    setPreparingAttachmentCount(0);
    setComposerAttachments((current) => current.map((item) => item.needsPreparation
      ? { ...item, preparationCancelled: true } : item));
    const current = latestComposerDraft.current;
    if (current?.identity === identity) {
      const draft = { ...current.draft,
        attachments: current.draft.attachments.map((item) => item.needsPreparation ? { ...item, preparationCancelled: true } : item),
        updatedAt: Date.now(),
      };
      latestComposerDraft.current = { ...current, draft };
      composerDraftSnapshots.current.set(identity, { scope: current.scope, draft });
      void persistComposerDraft(current.scope, draft).catch(() => undefined);
    }
  };

  const prepareComposerAttachmentItems = useCallback(async (items: ComposerAttachment[], scope: string | null, draftID: string | null) => {
    const pending = items.filter((item) => item.needsPreparation && !preparingAttachmentIDs.current.has(item.id));
    if (!pending.length) return;
    const identity = scope && draftID ? JSON.stringify([scope, draftID]) : null;
    const preparationKey = identity ?? `unscoped:${draftID ?? 'composer'}`;
    const generation = attachmentPreparationGenerations.current.get(preparationKey) ?? 0;
    const controller = new AbortController();
    const controllers = pdfPreparationControllers.current.get(preparationKey) ?? new Set<AbortController>();
    controllers.add(controller);
    pdfPreparationControllers.current.set(preparationKey, controllers);
    const ids = preparingAttachmentIDsByDraft.current.get(preparationKey) ?? new Set<string>();
    for (const item of pending) { preparingAttachmentIDs.current.add(item.id); ids.add(item.id); }
    preparingAttachmentIDsByDraft.current.set(preparationKey, ids);
    setPreparingAttachmentIDsForRender((current) => new Set([...current, ...pending.map((item) => item.id)]));
    const currentCount = (attachmentPreparationCounts.current.get(preparationKey) ?? 0) + pending.length;
    attachmentPreparationCounts.current.set(preparationKey, currentCount);
    if (identity && activeComposerDraftIdentity.current === identity) {
      preparingAttachmentCountRef.current = currentCount;
      setPreparingAttachmentCount(currentCount);
    }
    const accepted = new Map<string, ComposerAttachment>();
    const rejected = new Set<string>();
    try {
      for (const item of pending) {
        if (controller.signal.aborted || generation !== (attachmentPreparationGenerations.current.get(preparationKey) ?? 0)) break;
        const file = item.file;
        const mediaType = assistantFileMediaType(file);
        const unsafeName = !file.name || file.name === '.' || file.name === '..' || [...file.name].length > 255 ||
          file.name.includes('/') || file.name.includes('\\') || [...file.name].some((character) => character.charCodeAt(0) < 32 || character.charCodeAt(0) === 127);
        if (unsafeName) {
          notify('附件文件名无效。', 'error');
          rejected.add(item.id);
          continue;
        }
        let preparedFile = file;
        let displayName = item.displayName;
        if (mediaType === 'application/pdf') {
          try {
            const extractedText = await extractAssistantPDFArtifact(file, controller.signal);
            if (controller.signal.aborted || generation !== (attachmentPreparationGenerations.current.get(preparationKey) ?? 0)) break;
            const safeDerivedName = `${Array.from(file.name).slice(0, 250).join('')}.txt`;
            preparedFile = new File([extractedText], safeDerivedName, { type: 'text/plain', lastModified: file.lastModified });
            displayName = `${file.name} · 已提取文字`;
          } catch (error) {
            if (generation === (attachmentPreparationGenerations.current.get(preparationKey) ?? 0) && !(error instanceof Error && error.name === 'AbortError')) {
              notify(`${file.name}：${error instanceof Error ? error.message : '无法读取 PDF。'}`, 'error');
            }
            continue;
          }
        }
        const fileError = assistantFileError(preparedFile, assistantFileMediaType(preparedFile));
        if (fileError) {
          notify(`${file.name}：${fileError}`, 'error');
          rejected.add(item.id);
          continue;
        }
        accepted.set(item.id, { ...item, needsPreparation: undefined, preparationCancelled: undefined, file: preparedFile, ...(displayName ? { displayName } : {}) });
      }
    } finally {
      controllers.delete(controller);
      if (!controllers.size) pdfPreparationControllers.current.delete(preparationKey);
      const activeIDs = preparingAttachmentIDsByDraft.current.get(preparationKey);
      for (const item of pending) { preparingAttachmentIDs.current.delete(item.id); activeIDs?.delete(item.id); }
      setPreparingAttachmentIDsForRender((current) => {
        const next = new Set(current);
        for (const item of pending) next.delete(item.id);
        return next;
      });
      if (activeIDs && !activeIDs.size) preparingAttachmentIDsByDraft.current.delete(preparationKey);
      const nextCount = Math.max(0, (attachmentPreparationCounts.current.get(preparationKey) ?? 0) - pending.length);
      attachmentPreparationCounts.current.set(preparationKey, nextCount);
      const activeIdentity = activeComposerDraftIdentity.current;
      if (activeIdentity && preparationKeysForIdentity(activeIdentity).includes(preparationKey)) {
        const total = preparationKeysForIdentity(activeIdentity)
          .reduce((count, key) => count + (attachmentPreparationCounts.current.get(key) ?? 0), 0);
        preparingAttachmentCountRef.current = total;
        setPreparingAttachmentCount(total);
      }
    }
    if (generation === (attachmentPreparationGenerations.current.get(preparationKey) ?? 0)) {
      let effectiveDraftID = (identity && migratedComposerDrafts.current.get(identity)) || draftID;
      const targetLocalKey = effectiveDraftID?.startsWith('local:') ? effectiveDraftID.slice('local:'.length) : null;
      const isCurrent = effectiveDraftID ? targetLocalKey ? localConversationKeyRef.current === targetLocalKey : selectedConversation.current === effectiveDraftID : false;
      if (isCurrent && (accepted.size || rejected.size)) {
        setComposerAttachments((current) => current.filter((item) => !rejected.has(item.id)).map((item) => accepted.get(item.id) ?? item));
      }
      if (scope && effectiveDraftID) {
        try {
          let stored = await assistantDraftStorage.get(scope, effectiveDraftID);
          const migratedID = identity && migratedComposerDrafts.current.get(identity);
          if (migratedID && migratedID !== effectiveDraftID) {
            effectiveDraftID = migratedID;
            stored = await assistantDraftStorage.get(scope, effectiveDraftID);
            if (selectedConversation.current === effectiveDraftID && (accepted.size || rejected.size)) {
              setComposerAttachments((current) => current.filter((item) => !rejected.has(item.id)).map((item) => accepted.get(item.id) ?? item));
            }
          }
          const effectiveIdentity = JSON.stringify([scope, effectiveDraftID]);
          const snapshot = effectiveIdentity ? composerDraftSnapshots.current.get(effectiveIdentity) : undefined;
          const base = snapshot?.scope === scope ? snapshot.draft : stored;
          if (base) {
            const attachments = base.attachments.flatMap((item) => {
              if (rejected.has(item.id)) return [];
              const ready = accepted.get(item.id);
              if (!ready) return [item];
              return [{ ...item, name: ready.file.name, ...(ready.displayName ? { displayName: ready.displayName } : {}),
                mediaType: assistantFileMediaType(ready.file), blob: ready.file, needsPreparation: undefined, preparationCancelled: undefined }];
            });
            const draft = { ...base, attachments };
            if (effectiveIdentity) {
              composerDraftSnapshots.current.set(effectiveIdentity, { scope, draft });
              if (latestComposerDraft.current?.identity === effectiveIdentity) latestComposerDraft.current = { scope, identity: effectiveIdentity, draft };
            }
            await persistComposerDraft(scope, draft);
          }
        } catch (error) { setComposerDraftError(errorDetails(error).message); }
      }
    }
  }, [notify, persistComposerDraft, preparationKeysForIdentity]);

  const addComposerFiles = async (fileList: FileList | File[] | null) => {
    if (!fileList) return;
    composerEditRevision.current += 1;
    if (!conversationID && !selectedLocalDraftKey) ensureLocalConversationKey();
    const incoming = Array.from(fileList);
    const available = Math.max(0, 16 - composerAttachments.length - preparingAttachmentCountRef.current);
    const selected = incoming.slice(0, available);
    const localKey = selectedLocalDraftKey ?? localConversationKeyRef.current ?? newConversationKey.current;
    const draftID = conversationID ?? (localKey ? `local:${localKey}` : null);
    const scope = composerDraftScope;
    const staged = selected.map((file) => {
      const id = newIdempotencyKey();
      return { id, file, objectID: `chat-${id}`, objectKey: newIdempotencyKey(), uploadKey: newIdempotencyKey(),
        commitKey: newIdempotencyKey(), needsPreparation: true } satisfies ComposerAttachment;
    });
    if (staged.length && draftID) {
      const targetIdentity = scope ? JSON.stringify([scope, draftID]) : null;
      const active = latestComposerDraft.current;
      const base = targetIdentity && active?.identity === targetIdentity ? active.draft : {
        id: draftID, conversationID: draftID.startsWith('local:') ? null : draftID, content, modelID,
        hostID: '', mcpConnectorIDs: [...mcpConnectorIDs],
        attachments: composerAttachments.map((item) => ({ id: item.id, name: item.file.name, mediaType: assistantFileMediaType(item.file),
          blob: item.file, objectID: item.objectID, objectKey: item.objectKey, uploadKey: item.uploadKey, commitKey: item.commitKey,
          ...(item.attachmentID ? { attachmentID: item.attachmentID } : {}), ...(item.needsPreparation ? { needsPreparation: true } : {}),
          ...(item.preparationCancelled ? { preparationCancelled: true } : {}) })),
        updatedAt: 0,
      } satisfies AssistantComposerDraft;
      const draft = { ...base, attachments: [...base.attachments, ...staged.map((item) => ({
        id: item.id, name: item.file.name, mediaType: assistantFileMediaType(item.file), blob: item.file,
        objectID: item.objectID, objectKey: item.objectKey, uploadKey: item.uploadKey, commitKey: item.commitKey,
        needsPreparation: true,
      }))] };
      if (scope && targetIdentity) {
        composerDraftSnapshots.current.set(targetIdentity, { scope, draft });
        if (!active || active.identity === targetIdentity) latestComposerDraft.current = { scope, identity: targetIdentity, draft };
      }
      const isCurrent = draftID.startsWith('local:') ? localConversationKeyRef.current === draftID.slice('local:'.length)
        : selectedConversation.current === draftID;
      if (isCurrent) setComposerAttachments((current) => [...current, ...staged]);
      if (scope) {
        try {
          await persistComposerDraft(scope, draft);
        } catch { /* the resilient draft store keeps the staged file in memory */ }
      }
      void prepareComposerAttachmentItems(staged, scope, draftID);
    }
    if (incoming.length > available) notify('每条消息最多添加 16 个附件。', 'error');
  };

  const handleComposerDragOver = (event: ReactDragEvent<HTMLFormElement>) => {
    if (!transferContainsFiles(event.dataTransfer)) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = 'copy';
  };

  const handleComposerDrop = (event: ReactDragEvent<HTMLFormElement>) => {
    if (!transferContainsFiles(event.dataTransfer)) return;
    event.preventDefault();
    const files = filesFromTransfer(event.dataTransfer);
    if (files.length) void addComposerFiles(files);
  };

  const previewOfficeAttachment = async (item: ComposerAttachment) => {
    const mediaType = assistantFileMediaType(item.file);
    if (!assistantOfficeAttachmentTypes.has(mediaType)) return;
    setOfficePreviews((current) => ({ ...current, [item.id]: { status: 'loading' } }));
    try {
      const text = await portalApi.previewPersonalOfficeText(item.file, mediaType);
      setOfficePreviews((current) => ({ ...current, [item.id]: { status: 'ready', text } }));
    } catch (error) {
      setOfficePreviews((current) => {
        const next = { ...current };
        delete next[item.id];
        return next;
      });
      notify(`${item.file.name} 预览失败：${errorDetails(error).message}`, 'error');
    }
  };

  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!canSendConversationMessage) return;
    if (savingMessageRef.current || preparingAttachmentCountRef.current > 0 || composerAttachments.some((item) => item.needsPreparation)) return;
    const text = content;
    if (!text.trim() && !composerAttachments.length) return;
    const effectiveText = text.trim() ? text : '请阅读并处理我附加的文件。';
    const timeZone = browserIanaTimeZone();
    if (new TextEncoder().encode(effectiveText).length > maxMessageBytes) {
      notify('单条消息不能超过 8 MiB；完整内容仍保留在输入框中。', 'error');
      return;
    }
    if (models.isSuccess && !models.isStale && models.data.configuration_status === 'not_configured') {
      return;
    }
    if (models.isSuccess && preferences.isSuccess && availableModels.isSuccess && readyModels.length > 1 && !chosenModelID) {
      notify('请先选择 AI 模型，输入内容已保留。', 'error');
      return;
    }
    if (mcpConnectorIDs.length > 0 && mcpConnectors.isError) {
      mcpConnectorErrorToastID.current = notify('工具连接列表暂时无法读取，已选工具将由服务端核验。', 'error');
    }
    const id = newIdempotencyKey();
    if (!conversationID && !newConversationKey.current) newConversationKey.current = selectedLocalDraftKey ?? newIdempotencyKey();
    const createKey = conversationID ? undefined : selectedLocalDraftKey ?? newConversationKey.current ?? undefined;
    const attachments: PendingMessageAttachment[] = composerAttachments.map((item) => ({
      id: item.id, name: item.file.name, mediaType: assistantFileMediaType(item.file), blob: item.file,
      objectID: item.objectID, objectKey: item.objectKey, uploadKey: item.uploadKey, commitKey: item.commitKey,
      ...(item.attachmentID ? { attachmentID: item.attachmentID } : {}),
    }));
    savingMessageRef.current = true;
    setSavingMessage(true);
    const previous = pendingMessageSave.current.then(async () => {
      const request: ConversationMessageRequest = {
        client_message_id: id, content: effectiveText,
        ...(timeZone ? { time_zone: timeZone } : {}),
        ...(submissionModelID ? { model_id: submissionModelID } : {}),
        ...(preferredHostID ? { host_id: preferredHostID } : {}),
        ...(mcpConnectorIDs.length ? { mcp_connector_ids: [...mcpConnectorIDs] } : {}),
        ...(attachments.length ? { client_attachment_ids: attachments.map((item) => item.id) } : {}),
      };
      const message: PendingConversationMessage = {
        actorID: user?.id ?? '',
        request,
        conversationID, ...(createKey ? { conversationCreateKey: createKey } : {}),
        ...(capabilities.data?.service_instance_id ? { serviceInstanceID: capabilities.data.service_instance_id } : {}),
        attachments, status: 'pending', createdAt: Date.now(),
      };
      const serverPredecessor = latestConversationClientMessageID(conversationMessageItems);
      const entry = await outbox.enqueue(message, serverPredecessor);
      if (activeOutboxScope.current === entry.scope) {
        setContent((current) => current === text ? '' : current);
        setComposerAttachments((current) => current.filter((item) => !attachments.some((attachment) => attachment.id === item.id)));
        setOfficePreviews((current) => {
          const next = { ...current };
          for (const attachment of attachments) delete next[attachment.id];
          return next;
        });
        followConversation.current = true;
      }
      void sendMessage(entry, false);
    }).finally(() => {
      savingMessageRef.current = false;
      setSavingMessage(false);
    });
    pendingMessageSave.current = previous.catch((error) => { notify(`${errorDetails(error).message} 输入已保留。`, 'error'); });
  };

  const copyConversationMessage = async (text: string, role: 'user' | 'assistant') => {
    try {
      await navigator.clipboard.writeText(text);
      notify(role === 'assistant' ? '已复制回复。' : '已复制消息。', 'success');
    } catch {
      notify('无法访问剪贴板，请检查系统权限。', 'error');
    }
  };

  const ensureLocalConversationKey = () => {
    if (conversationID) return null;
    const key = selectedLocalDraftKey ?? newConversationKey.current ?? newIdempotencyKey();
    newConversationKey.current = key;
    if (!selectedLocalDraftKey) {
      const localID = `local:${key}`;
      setConversationID(localID);
      localConversationKeyRef.current = key;
      if (composerDraftScope) {
        const identity = JSON.stringify([composerDraftScope, localID]);
        activeDraftLoad.current = identity;
        setHydratedComposerDraftKey(identity);
      }
    }
    return key;
  };

  const startNew = async () => {
    const generation = ++composerSwitchGeneration.current;
    if (!composerDraftScope && (content || composerAttachments.length)) {
      notify('账号或服务身份尚未确认；当前草稿仍留在此页面，请待服务恢复后再切换。', 'error');
      return;
    }
    const revision = composerEditRevision.current;
    const saved = await persistActiveComposerDraft();
    if (generation !== composerSwitchGeneration.current) return;
    if (!saved) {
      notify('当前草稿尚未可靠保存，已留在此会话，请重试。', 'error');
      return;
    }
    if (revision !== composerEditRevision.current) {
      notify('输入已变化，请再次选择新建旁聊。', 'error');
      return;
    }
    const key = newIdempotencyKey();
    const id = `local:${key}`;
    newConversationKey.current = key;
    localConversationKeyRef.current = key;
    setConversationID(id);
    setModelID('');
    setMcpConnectorIDs([]);
    setContent('');
    setComposerAttachments([]);
    setOfficePreviews({});
    if (composerDraftScope) restoreComposerDraft(null, composerDraftScope, id);
    if (recentConversationKey) {
      writeRecentConversation(recentConversationKey, null);
      client.setQueryData(['assistant-recent-conversation', recentConversationKey], null);
    }
  };
  const selectConversationID = async (id: string) => {
    const generation = ++composerSwitchGeneration.current;
    if (!composerDraftScope && (content || composerAttachments.length)) {
      notify('账号或服务身份尚未确认；当前草稿仍留在此页面，请待服务恢复后再切换。', 'error');
      return;
    }
    const revision = composerEditRevision.current;
    const saved = await persistActiveComposerDraft();
    if (generation !== composerSwitchGeneration.current) return;
    if (!saved) {
      notify('当前草稿尚未可靠保存，已留在此会话，请重试。', 'error');
      return;
    }
    if (composerDraftScope) {
      try { await assistantDraftStorage.get(composerDraftScope, id); }
      catch (error) {
        if (generation !== composerSwitchGeneration.current) return;
        setComposerDraftError(errorDetails(error).message);
        notify('无法恢复目标会话草稿；当前输入仍已保留。', 'error');
        return;
      }
    }
    if (generation !== composerSwitchGeneration.current) return;
    if (revision !== composerEditRevision.current) {
      notify('输入已变化，请再次选择会话。', 'error');
      return;
    }
    setConversationSelection({ scope: conversationScope, id });
    if (recentConversationKey && !id.startsWith('local:')) {
      writeRecentConversation(recentConversationKey, id);
      client.setQueryData(['assistant-recent-conversation', recentConversationKey], id);
    }
  };

  const openConversationForkConfirmation = (target: ConversationForkTarget) => {
    setConversationForkError(null);
    setConversationForkConfirmation(target);
  };

  const submitConversationFork = async () => {
    const target = conversationForkConfirmation;
    if (!target) return;
    if (conversationRequiresPrivacyReset) {
      setConversationForkError('请新建空白会话并重新描述请求。');
      return;
    }
    const scope = conversationForkActionScope(target);
    if (conversationForksInFlight.current.has(scope)) return;
    if (user?.id !== target.actorID || capabilities.data?.service_instance_id !== target.serviceInstanceID) {
      setConversationForkError('账号或服务身份已变化。请关闭此窗口，并从当前会话重新选择消息版本。');
      return;
    }
    const storageKey = conversationForkStorageKey({ actorID: target.actorID, serviceInstanceID: target.serviceInstanceID, target });
    const fingerprint = JSON.stringify({
      project_id: target.projectID ?? null,
      conversation_id: target.conversationID,
      anchor_message_id: target.messageID,
      anchor_variant_group_id: target.variantGroupID,
      anchor_variant_version: target.variantVersion,
    });
    const idempotencyKey = readConversationForkIdempotencyKey(storageKey) ?? taskActionKey(scope, fingerprint);
    writeConversationForkIdempotencyKey(storageKey, idempotencyKey);
    conversationForksInFlight.current.add(scope);
    setConversationForkInFlightScope(scope);
    setConversationForkError(null);
    try {
      const result = await requestConversationFork({
        target,
        actorID: target.actorID,
        serviceInstanceID: target.serviceInstanceID,
        idempotencyKey,
      });
      removeConversationForkIdempotencyKey(storageKey);
      clearTaskActionKey(scope, idempotencyKey);
      void client.invalidateQueries({ queryKey: ['conversations'] });
      void client.invalidateQueries({ queryKey: ['conversation-messages', target.conversationID] });
      setConversationForkConfirmation(null);
      setConversationForkError(null);
      notify(result.contextTruncated
        ? '已创建分支。较早的部分历史超出服务端保留范围；附件和未完成工作未复制。'
        : '已创建分支。原会话保持不变；附件、审批、等待和正在执行的任务未复制。', 'success');
      void selectConversationID(result.conversationID);
    } catch (error) {
      const details = errorDetails(error);
      if (error instanceof ApiError && error.status === 409) {
        removeConversationForkIdempotencyKey(storageKey);
        clearTaskActionKey(scope, idempotencyKey);
        void client.invalidateQueries({ queryKey: ['conversation-messages', target.conversationID] });
        setConversationForkError('原会话权限或所选消息版本已变化。请关闭此窗口、刷新消息后重新选择。');
      } else {
        const uncertain = !(error instanceof ApiError) || error.status >= 500 || [408, 425, 429].includes(error.status);
        if (uncertain) {
          setConversationForkError('服务端尚未确认创建结果。再次点击“核对并重试”会复用同一请求编号。');
          notify('会话分支创建结果待确认；再次重试会复用同一请求编号。', 'error');
        } else {
          removeConversationForkIdempotencyKey(storageKey);
          clearTaskActionKey(scope, idempotencyKey);
          setConversationForkError(details.message);
        }
      }
    } finally {
      conversationForksInFlight.current.delete(scope);
      setConversationForkInFlightScope((current) => current === scope ? null : current);
    }
  };

  const showMoreSideConversations = async () => {
    const targetCount = Math.min(Math.max(sideConversations.length, localComposerDrafts.length), visibleSideConversationCount) + 5;
    let result = conversations;
    let loadedSideCount = sideConversations.length;
    while (loadedSideCount < Math.min(targetCount, sideConversations.length + 5) && result.hasNextPage) {
      result = await conversations.fetchNextPage();
      loadedSideCount = new Set((result.data?.pages.flatMap((page) => page.items) ?? [])
        .filter((item) => item.id !== mainConversationID).map((item) => item.id)).size;
      if (result.isFetchNextPageError) break;
    }
    setVisibleSideConversationCount(targetCount);
  };
  const renderLocalDraftItem = (draft: typeof localComposerDrafts[number]) => {
    const title = draft.content.trim().split('\n')[0]?.slice(0, 42) || '新旁聊草稿';
    const label = draft.pendingMessage ? '待发送消息' : '未发送草稿';
    return <div className="conversation-row" key={draft.id}>
      <button type="button" className={`conversation-item ${selectedLocalDraftKey && draft.id === `local:${selectedLocalDraftKey}` ? 'is-selected' : ''}`}
        aria-label={`恢复${draft.pendingMessage ? label : '草稿'}：${title}`} onClick={() => void selectConversationID(draft.id)}>
        <strong>{title}</strong><small>{label} · {new Date(draft.updatedAt).toLocaleString()}</small>
      </button>
    </div>;
  };
  const renderCachedMainConversation = () => mainConversationID ? <div className="conversation-row conversation-row-main" key={mainConversationID}>
    <button type="button" className={`conversation-item ${conversationID === mainConversationID ? 'is-selected' : ''}`}
      onClick={() => selectConversationID(mainConversationID)}>
      <span className="assistant-logo conversation-main-logo" aria-hidden="true" />
      <strong>主会话</strong><small>最近记录</small>
    </button>
  </div> : null;

  const finishedTaskIDs = tasks.filter((task) => terminalTaskStatuses.has(task.status)).map((task) => task.id).join(',');
  useEffect(() => {
    olderMessagesAnchor.current = null;
    postComputerVisibility(false);
    computerRequestGeneration.current += 1;
  }, [conversationID, conversationScrollPositionKey, postComputerVisibility]);
  useEffect(() => {
    const session = computerEmbed;
    if (!session || session.native || session.status !== 'submitting' || !session.ticket || !session.exchangeURL) return;
    const ticket = session.ticket;
    const frame = computerFrame.current;
    if (!frame || submittedEmbedNonce.current === session.nonce) return;
    submittedEmbedNonce.current = session.nonce;
    const form = document.createElement('form');
    form.method = 'post';
    form.enctype = 'application/x-www-form-urlencoded';
    form.action = session.exchangeURL;
    form.target = frame.name;
    form.hidden = true;
    const fields: [string, string][] = [['ticket', ticket], ['embed_nonce', session.nonce]];
    for (const [name, value] of fields) {
      const input = document.createElement('input');
      input.type = 'hidden';
      input.name = name;
      input.value = value;
      form.append(input);
    }
    document.body.append(form);
    try {
      form.submit();
      window.setTimeout(() => setComputerEmbed((current) => current?.nonce === session.nonce
        ? { ...current, ticket: undefined, status: 'loading' } : current), 0);
    } catch {
      submittedEmbedNonce.current = null;
      window.setTimeout(() => setComputerEmbed((current) => current?.nonce === session.nonce
        ? { ...current, ticket: undefined, status: 'error', error: '无法提交电脑连接请求。' } : current), 0);
    } finally {
      form.remove();
    }
  }, [computerEmbed]);
  useEffect(() => {
    const session = computerEmbed;
    if (!session) return;
    if (session.native) {
      const nativeSession = session;
      const bridge = nativeWorkbenchBridge();
      if (!bridge?.onHostWorkbenchMessage) return;
      const unsubscribe = bridge.onHostWorkbenchMessage((value) => {
        if (!value || typeof value !== 'object') return;
        const message = value as Record<string, unknown>;
        if (message.nonce !== nativeSession.nonce) return;
        if (message.type === 'error' && typeof message.error === 'string') {
          void Promise.resolve(bridge.closeHostWorkbenchEmbed?.(nativeSession.nonce)).catch(() => undefined);
          setComputerEmbed((current) => current?.nonce === nativeSession.nonce
            ? { ...current, native: false, status: 'error', error: message.error as string } : current);
        } else if (message.type === 'state' && message.conversation_id === nativeSession.conversationID &&
          message.host_id === nativeSession.hostID && typeof message.workbench_ready === 'boolean') {
          applyComputerWorkbenchState(nativeSession.nonce, message);
        }
      });
      if (initializedEmbedNonce.current === nativeSession.nonce) {
        void Promise.resolve(bridge.sendHostWorkbenchCommand?.(nativeSession.nonce, {
          type: 'visibility', conversation_id: nativeSession.conversationID, visible: taskPanelOpen && taskPanelTab === 'computer',
        })).catch(() => undefined);
      }
      return () => unsubscribe();
    }
    const send = (type: 'init' | 'visibility', visible: boolean) => {
      computerFrame.current?.contentWindow?.postMessage({
        channel: 'morde.workbench.embed', version: 1, type, nonce: session.nonce,
        conversation_id: session.conversationID, visible,
      }, session.hostOrigin);
    };
    const onMessage = (event: MessageEvent<unknown>) => {
      if (event.origin !== session.hostOrigin || event.source !== computerFrame.current?.contentWindow ||
        !event.data || typeof event.data !== 'object') return;
      const message = event.data as Record<string, unknown>;
      if (message.channel !== 'morde.workbench.embed' || message.version !== 1 || message.nonce !== session.nonce) return;
      if (message.type === 'ready') {
        initializedEmbedNonce.current = session.nonce;
        send('init', taskPanelOpen && taskPanelTab === 'computer');
      } else if (message.type === 'error' && typeof message.error === 'string') {
        setComputerEmbed((current) => current?.nonce === session.nonce
          ? { ...current, status: 'error', error: message.error as string } : current);
      } else if (message.type === 'state' && message.conversation_id === session.conversationID &&
        message.host_id === session.hostID && typeof message.workbench_ready === 'boolean') {
        applyComputerWorkbenchState(session.nonce, message);
      }
    };
    window.addEventListener('message', onMessage);
    if (initializedEmbedNonce.current === session.nonce) send('visibility', taskPanelOpen && taskPanelTab === 'computer');
    return () => window.removeEventListener('message', onMessage);
  }, [applyComputerWorkbenchState, computerEmbed, taskPanelOpen, taskPanelTab]);
  const nativeEmbedNonce = computerEmbed?.native ? computerEmbed.nonce : null;
  const nativeEmbedConversationID = computerEmbed?.native ? computerEmbed.conversationID : null;
  useEffect(() => {
    if (!nativeEmbedNonce || !nativeEmbedConversationID || initializedEmbedNonce.current === nativeEmbedNonce) return;
    initializedEmbedNonce.current = nativeEmbedNonce;
    void Promise.resolve(nativeWorkbenchBridge()?.sendHostWorkbenchCommand?.(nativeEmbedNonce, {
      type: 'init', conversation_id: nativeEmbedConversationID, visible: taskPanelOpen && taskPanelTab === 'computer',
    })).catch(() => undefined);
  }, [nativeEmbedNonce, nativeEmbedConversationID, taskPanelOpen, taskPanelTab]);
  useEffect(() => {
    if (!nativeEmbedNonce) return;
    const bridge = nativeWorkbenchBridge();
    return () => { void Promise.resolve(bridge?.closeHostWorkbenchEmbed?.(nativeEmbedNonce)).catch(() => undefined); };
  }, [nativeEmbedNonce]);
  useLayoutEffect(() => {
    if (!nativeEmbedNonce) return;
    const element = computerFrameBounds.current;
    const setBounds = nativeWorkbenchBridge()?.setHostWorkbenchBounds;
    if (!setBounds) return;
    let boundsUpdateFailed = false;
    const updateBounds = (bounds: { x: number; y: number; width: number; height: number }) => {
      const reportFailure = () => {
        if (boundsUpdateFailed) return;
        boundsUpdateFailed = true;
        setComputerEmbed((current) => current?.nonce === nativeEmbedNonce && current.native
          ? { ...current, native: false, status: 'error', error: '云端电脑窗口布局失败，请关闭并重新打开云端电脑面板。' }
          : current);
      };
      void Promise.resolve().then(() => setBounds(nativeEmbedNonce, bounds)).then((result) => {
        if (!result || typeof result !== 'object' || (result as { updated?: unknown }).updated !== true) reportFailure();
      }).catch(reportFailure);
    };
    if (!taskPanelOpen || taskPanelTab !== 'computer' || !element) {
      updateBounds({ x: 0, y: 0, width: 0, height: 0 });
      return;
    }
    const update = () => {
      const rect = element.getBoundingClientRect();
      let left = Math.max(0, rect.left), top = Math.max(0, rect.top);
      let right = Math.min(window.innerWidth, rect.right), bottom = Math.min(window.innerHeight, rect.bottom);
      for (let parent = element.parentElement; parent && parent !== document.body; parent = parent.parentElement) {
        const style = window.getComputedStyle(parent);
        if ([style.overflow, style.overflowX, style.overflowY].some((value) => value !== 'visible')) {
          const clip = parent.getBoundingClientRect();
          left = Math.max(left, clip.left); top = Math.max(top, clip.top);
          right = Math.min(right, clip.right); bottom = Math.min(bottom, clip.bottom);
        }
      }
      left = Math.min(window.innerWidth, Math.max(0, left));
      top = Math.min(window.innerHeight, Math.max(0, top));
      right = Math.max(left, Math.min(window.innerWidth, right));
      bottom = Math.max(top, Math.min(window.innerHeight, bottom));
      const x = Math.floor(left), y = Math.floor(top);
      const width = Math.max(0, Math.ceil(right) - x), height = Math.max(0, Math.ceil(bottom) - y);
      updateBounds({ x, y, width, height });
    };
    const observer = new ResizeObserver(update);
    observer.observe(element);
    window.addEventListener('resize', update);
    window.addEventListener('scroll', update, true);
    update();
    return () => { observer.disconnect(); window.removeEventListener('resize', update); window.removeEventListener('scroll', update, true); };
  }, [nativeEmbedNonce, taskPanelOpen, taskPanelTab, conversationID]);
  useEffect(() => {
    if (!computerEmbed || computerEmbed.status !== 'loading') return;
    const nonce = computerEmbed.nonce;
    const timer = window.setTimeout(() => {
      if (computerEmbed.native) void Promise.resolve(nativeWorkbenchBridge()?.closeHostWorkbenchEmbed?.(nonce)).catch(() => undefined);
      setComputerEmbed((current) => current?.nonce === nonce && current.status === 'loading'
        ? { ...current, native: false, status: 'error', error: '工作台连接超时，请关闭并重新打开云端电脑面板。' } : current);
    }, 30_000);
    return () => window.clearTimeout(timer);
  }, [computerEmbed]);
  useEffect(() => {
    if (!taskPanelOpen) return;
    const closeOnEscape = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      postComputerVisibility(false);
      computerRequestGeneration.current += 1;
      setComputerConnecting(false);
      setComputerEmbed(null);
      setComputerControlExpanded(false);
      setTaskPanelOpen(false);
      setTaskDetailStepID(null);
      setTaskDetailTaskID(null);
      window.requestAnimationFrame(() => {
        if (focusPanelToggle) focusPanelToggle();
        else taskPanelToggle.current?.focus();
      });
    };
    window.addEventListener('keydown', closeOnEscape);
    return () => window.removeEventListener('keydown', closeOnEscape);
  }, [focusPanelToggle, postComputerVisibility, setTaskPanelOpen, taskPanelOpen]);
  useLayoutEffect(() => {
    const view = conversationView.current;
    if (previousScrollPositionKey.current !== conversationScrollPositionKey) {
      previousScrollPositionKey.current = conversationScrollPositionKey;
      olderMessagesAnchor.current = null;
      variantScrollAnchor.current = null;
      followConversation.current = true;
    }
    const anchor = olderMessagesAnchor.current;
    if (view && anchor?.conversationID === conversationID) {
      view.scrollTop = anchor.top + view.scrollHeight - anchor.height;
      olderMessagesAnchor.current = null;
      followConversation.current = false;
      setShowJumpToLatest(true);
      return;
    }
    if (anchor && anchor.conversationID !== conversationID) olderMessagesAnchor.current = null;
    if (view && variantScrollAnchor.current !== null) {
      view.scrollTop = variantScrollAnchor.current;
      variantScrollAnchor.current = null;
      const atLatest = view.scrollHeight - view.scrollTop - view.clientHeight < 80;
      followConversation.current = atLatest;
      setShowJumpToLatest(!atLatest);
      return;
    }
    if (view && followConversation.current) {
      view.scrollTop = view.scrollHeight;
      setShowJumpToLatest(false);
    }
  }, [conversationID, conversationScrollPositionKey, messages.data, displayMessages.length, latestDisplayMessageContent,
    outbox.entries.length, historyPageLoadVersion, variantSelectionSignature, liveClarificationKey]);

  useLayoutEffect(() => {
    const view = conversationView.current;
    const list = view?.querySelector('.message-list');
    if (!view || !list || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => {
      if (followConversation.current) view.scrollTop = view.scrollHeight;
    });
    observer.observe(view);
    observer.observe(list);
    return () => observer.disconnect();
  }, [conversationID, messages.data, displayMessages.length, conversationContentAccessRevoked, showMessageReadProblem]);

  useEffect(() => {
    if (conversationID && finishedTaskIDs) {
      void client.invalidateQueries({ queryKey: ['conversation-messages', conversationID] });
      void client.invalidateQueries({ queryKey: ['conversation-tasks', conversationID] });
    }
  }, [finishedTaskIDs, client, conversationID]);

  useEffect(() => {
    if (!hasNavigationIdea) return;
    // A routed prompt can arrive after mount; preserve an existing user draft.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setContent((current) => current || ideaPrompt);
    navigate(`${location.pathname}${location.search}${location.hash}`, { replace: true, state: null });
  }, [hasNavigationIdea, ideaPrompt, location.hash, location.pathname, location.search, navigate]);

  const pendingMessages = outbox.entries.filter(({ message }) => !message.projectID && (conversationID
    ? message.conversationID === conversationID
    : Boolean(selectedLocalDraftKey) && message.conversationCreateKey === selectedLocalDraftKey));
  const composerDraftReady = !composerDraftIdentity || hydratedComposerDraftKey === composerDraftIdentity;
  const unlistedMCPConnectorIDs = composerDraftReady
    ? mcpConnectorIDs.filter((id) => !enabledMCPConnectors.some((item) => item.id === id)) : [];
  const visibleComposerContent = composerDraftReady ? content : '';
  useEffect(() => {
    let cancelled = false;
    const urls = composerDraftPreviewURLRegistry.sync(composerDraftReady ? composerDraftIdentity : null,
      composerDraftReady ? composerAttachments.map((item) => ({ id: item.id, blob: item.file,
        mediaType: assistantFileMediaType(item.file), needsPreparation: item.needsPreparation })) : []);
    queueMicrotask(() => { if (!cancelled) setComposerAttachmentPreviewURLs(urls); });
    return () => { cancelled = true; };
  }, [composerAttachments, composerDraftIdentity, composerDraftPreviewURLRegistry, composerDraftReady]);
  useEffect(() => () => composerDraftPreviewURLRegistry.clear(), [composerDraftPreviewURLRegistry]);
  const resizeComposer = useCallback(() => {
    const textarea = composerTextarea.current;
    if (!textarea) return;
    const lineHeight = Number.parseFloat(getComputedStyle(textarea).lineHeight) || 24;
    const minHeight = lineHeight * 2;
    const maxHeight = lineHeight * 6;
    textarea.style.height = 'auto';
    const contentHeight = textarea.scrollHeight;
    textarea.style.height = `${Math.min(Math.max(contentHeight, minHeight), maxHeight)}px`;
    textarea.style.overflowY = contentHeight > maxHeight ? 'auto' : 'hidden';
    const view = conversationView.current;
    if (view && followConversation.current) {
      view.scrollTop = view.scrollHeight;
    }
  }, []);
  useLayoutEffect(resizeComposer, [resizeComposer, visibleComposerContent]);
  useEffect(() => {
    const textarea = composerTextarea.current;
    if (!textarea || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(resizeComposer);
    observer.observe(textarea);
    return () => observer.disconnect();
  }, [resizeComposer]);
  const incompleteAttachmentPreparationKey = composerAttachments.filter((item) => item.needsPreparation && !item.preparationCancelled).map((item) => item.id).join(',');
  useEffect(() => {
    if (!composerDraftReady || !composerDraftID || !incompleteAttachmentPreparationKey) return;
    void prepareComposerAttachmentItems(composerAttachments.filter((item) => item.needsPreparation && !item.preparationCancelled), composerDraftScope, composerDraftID);
  }, [composerAttachments, composerDraftID, composerDraftIdentity, composerDraftReady, composerDraftScope, incompleteAttachmentPreparationKey, prepareComposerAttachmentItems]);
  const renderPendingMessage = (entry: MessageOutboxEntry) => {
    const { message } = entry;
    const alreadyVisible = displayMessages.some((item) => item.client_message_id === message.request.client_message_id);
    if (alreadyVisible) return null;
    const content = message.request.content || (message.attachments.length ? '发送了附件' : '');
    const createdAt = new Date(message.createdAt).toISOString();
    return <div className="chat-message-row chat-message-row-user chat-message-row-pending" key={`outbox:${message.request.client_message_id}`}>
      <div className="chat-message-body">
        <article className="chat-message chat-message-user" aria-label="你的消息" tabIndex={0}>
          <UserMessageContent content={content} />
        </article>
        <div className="chat-message-meta">
          <time className="chat-message-time" dateTime={createdAt} aria-label={`消息时间：${formatDate(createdAt)}`}>{formatDate(createdAt)}</time>
          <button type="button" className="chat-message-copy" aria-label="复制你的消息" title="复制消息"
            onClick={() => void copyConversationMessage(content, 'user')}><MordeIcon name="copy" /></button>
        </div>
      </div>
    </div>;
  };
  const renderRequirementChangeDecision = (task?: Task) => {
    const actorID = user?.id;
    if (!actorID || !task?.requirement_rebase_review || task.conversation_id !== conversationID || conversationContentAccessRevoked) return null;
    const query = taskQueries[taskIDs.indexOf(task.id)];
    if (query?.isError || query?.isRefetchError) return null;
    return <TaskRequirementRebaseReview key={JSON.stringify([actorID, task.id])} task={task} actorID={actorID} />;
  };

  const renderClarificationCard = (messageTaskID: string, messageTask?: Task) => {
    const activeClarification = messageTask?.conversation_id === conversationID &&
      taskAttentionActionIsAvailableForCurrentUser(messageTask, 'clarify', user?.id)
      ? messageTask.clarification_request : null;
    const interaction = clarificationInteractions[messageTaskID];
    const savedClarificationInteraction = interaction?.conversationID === conversationID &&
      interaction?.actorID === user?.id ? interaction : undefined;
    const clarificationInteraction = activeClarification && savedClarificationInteraction &&
      (savedClarificationInteraction.clarificationID !== activeClarification.id || savedClarificationInteraction.version !== activeClarification.version)
      ? undefined : savedClarificationInteraction;
    const clarificationDisplay = activeClarification ?? (clarificationInteraction ? {
      id: clarificationInteraction.clarificationID,
      version: clarificationInteraction.version,
      question: clarificationInteraction.question,
    } : null);
    const clarificationDraftID = activeClarification
      ? clarificationDraftKey(messageTaskID, activeClarification.id, activeClarification.version) : '';
    const clarificationAnswer = clarificationDraftID ? clarificationAnswers[clarificationDraftID] ?? '' : '';
    const clarificationQuestionGroup = activeClarification?.question_group ?? null;
    const clarificationStructuredDraft = clarificationDraftID ? clarificationStructuredDrafts[clarificationDraftID] ?? {} : {};
    const clarificationStructuredDraftIsSubmittable = clarificationQuestionGroup
      ? clarificationStructuredDraftIsValid(clarificationQuestionGroup, clarificationStructuredDraft) : false;
    const fileDeliveryClarification = !clarificationQuestionGroup && isFileDeliveryIntentClarification(activeClarification?.call_id);
    const clarificationFileDeliveryIntent = fileDeliveryClarification
      ? clarificationFileDeliveryIntents[clarificationDraftID] : undefined;
    const updateStructuredClarificationAnswer = (questionID: string, changes: Partial<ClarificationAnswerDraft>) => {
      setClarificationStructuredDrafts((current) => {
        const draft = current[clarificationDraftID] ?? {};
        return { ...current, [clarificationDraftID]: {
          ...draft, [questionID]: { ...draft[questionID], ...changes },
        } };
      });
    };
    const clarificationInteractionLabel = clarificationInteraction?.status === 'submitted' ? '已提交'
      : clarificationInteraction?.status === 'sending' ? '正在提交'
        : clarificationInteraction?.status === 'expired' ? '已过期'
          : clarificationInteraction?.status === 'failed' ? '提交失败'
            : clarificationInteraction?.status === 'unknown' ? '结果待确认'
              : clarificationInteraction?.status === 'revoked' ? '权限已变化' : '等待回复';
    if (!clarificationDisplay) return null;
    return <div className="chat-message-row chat-message-row-assistant" role="group" aria-label="Morde 的澄清回复">
        <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
        <div className="chat-message-body">
          <section id={taskClarificationCardAnchorID(messageTaskID, clarificationDisplay.id, clarificationDisplay.version)} tabIndex={-1}
            className="chat-approval task-approval-card conversation-clarification-card" role="region" aria-label="对话中的澄清请求">
            <header className="task-approval-card-heading">
              <h3>需要补充信息</h3>
              <span>{clarificationInteractionLabel}</span>
            </header>
            {messageTask && clarificationInteraction?.status !== 'revoked' && <p>{safeTaskActivityText(clarificationDisplay.question, 1_000).value}</p>}
            {clarificationInteraction?.status === 'submitted' && <p role="status">{clarificationInteraction.message}</p>}
            {clarificationInteraction?.status === 'sending' && <p role="status">正在提交补充信息…</p>}
            {clarificationInteraction?.status === 'unknown' && <p role="status">{clarificationInteraction.message}</p>}
            {(clarificationInteraction?.status === 'expired' || clarificationInteraction?.status === 'failed' || clarificationInteraction?.status === 'revoked') &&
              <p role="alert">{clarificationInteraction.message}</p>}
            {activeClarification && clarificationInteraction?.status !== 'submitted' &&
              clarificationInteraction?.status !== 'sending' && clarificationInteraction?.status !== 'expired' &&
              clarificationInteraction?.status !== 'revoked' &&
              <form aria-label="提交澄清回复" onSubmit={(event) => {
                event.preventDefault();
                if (messageTask) void submitClarificationAnswer(messageTask);
              }}>
                {clarificationQuestionGroup ? clarificationQuestionGroup.questions.map((question) => {
                  const answerDraft = clarificationStructuredDraft[question.id] ?? {};
                  const selectedOptionIDs = answerDraft.optionIDs ?? [];
                  const skipped = Boolean(answerDraft.skipped);
                  const controlsDisabled = clarificationInteraction?.status === 'unknown' || skipped;
                  const inputName = `clarification-${encodeURIComponent(messageTaskID)}-${encodeURIComponent(clarificationQuestionGroup.id)}-${question.id}`;
                  return <fieldset className="fieldset task-clarification-question" key={question.id}>
                    <legend>{safeTaskActivityText(question.prompt, 1_024).value}{question.required ? '（必填）' : '（可选）'}</legend>
                    {question.type === 'free_text' ? <textarea aria-label={`${question.prompt}答复`}
                      value={answerDraft.text ?? ''} maxLength={4_096} disabled={controlsDisabled}
                      placeholder="在这里填写…"
                      onChange={(event) => updateStructuredClarificationAnswer(question.id, {
                        optionIDs: [], text: event.target.value, skipped: false,
                      })} /> : question.options.map((option) => <label key={option.id}>
                      <input type={question.type === 'single_choice' ? 'radio' : 'checkbox'} name={inputName}
                        checked={selectedOptionIDs.includes(option.id)} disabled={controlsDisabled}
                        onChange={(event) => {
                          if (question.type === 'single_choice') {
                            updateStructuredClarificationAnswer(question.id, { optionIDs: [option.id], text: '', skipped: false });
                            return;
                          }
                          const nextSelected = new Set(selectedOptionIDs);
                          if (event.currentTarget.checked) nextSelected.add(option.id);
                          else nextSelected.delete(option.id);
                          updateStructuredClarificationAnswer(question.id, {
                            optionIDs: question.options.filter((item) => nextSelected.has(item.id)).map((item) => item.id),
                            text: '', skipped: false,
                          });
                        }} />{option.label}
                    </label>)}
                    {question.allow_skip && <label><input type="checkbox" checked={skipped}
                      disabled={clarificationInteraction?.status === 'unknown'}
                      onChange={(event) => updateStructuredClarificationAnswer(question.id, {
                        optionIDs: [], text: '', skipped: event.currentTarget.checked,
                      })} />跳过此问题</label>}
                  </fieldset>;
                }) : <>
                  <label className="sr-only" htmlFor={`clarification-answer-${encodeURIComponent(messageTaskID)}`}>澄清问题答复</label>
                  <textarea id={`clarification-answer-${encodeURIComponent(messageTaskID)}`} aria-label="澄清问题答复"
                    value={clarificationAnswer} maxLength={16_384}
                    onChange={(event) => setClarificationAnswers((current) => ({ ...current, [clarificationDraftID]: event.target.value }))}
                    placeholder="在这里补充信息…" disabled={clarificationInteraction?.status === 'unknown'} />
                </>}
                {fileDeliveryClarification && <fieldset aria-label="文件交付方式">
                  <legend>文件交付方式</legend>
                  <label><input type="radio" name={`file-delivery-intent-${encodeURIComponent(messageTaskID)}`}
                    checked={clarificationFileDeliveryIntent === 'none'}
                    disabled={clarificationInteraction?.status === 'unknown'}
                    onChange={() => setClarificationFileDeliveryIntents((current) => ({ ...current, [clarificationDraftID]: 'none' }))} />
                    只需在聊天中回答</label>
                  {messageTask?.workspace_id ? <label><input type="radio" name={`file-delivery-intent-${encodeURIComponent(messageTaskID)}`}
                    checked={clarificationFileDeliveryIntent === 'required'}
                    disabled={clarificationInteraction?.status === 'unknown'}
                    onChange={() => setClarificationFileDeliveryIntents((current) => ({ ...current, [clarificationDraftID]: 'required' }))} />
                    需要交付文件</label> : <p role="note">当前任务尚未绑定 Workspace。若需要交付文件，请先绑定 Workspace，再重新提交此澄清。</p>}
                </fieldset>}
                <div className="chat-approval-actions">
                  <button type="submit" className="button button-primary"
                    disabled={clarificationQuestionGroup ? !clarificationStructuredDraftIsSubmittable
                      : !clarificationAnswer.trim() || (fileDeliveryClarification && (!clarificationFileDeliveryIntent ||
                        (clarificationFileDeliveryIntent === 'required' && !messageTask?.workspace_id)))}>
                    {clarificationInteraction?.status === 'unknown' ? '使用相同回答重试' : '提交并继续'}
                  </button>
                </div>
              </form>}
          </section>
        </div>
      </div>;
  };
  const closeTaskPanel = () => {
    postComputerVisibility(false);
    computerRequestGeneration.current += 1;
    setComputerConnecting(false);
    setComputerEmbed(null);
    setComputerControlExpanded(false);
    setTaskPanelOpen(false);
    setTaskDetailStepID(null);
    setTaskDetailActivityRecord(null);
    setTaskDetailTaskID(null);
    setTaskPanelTab('tasks');
    window.requestAnimationFrame(() => {
      if (outletContext?.focusPanelToggle) outletContext.focusPanelToggle();
      else taskPanelToggle.current?.focus();
    });
  };
  const rememberWorkRow = (origin: HTMLButtonElement) => {
    workRowOrigin.current = { id: origin.id, top: taskPanelDetail.current?.scrollTop ?? 0 };
    window.requestAnimationFrame(() => {
      const panel = taskPanelDetail.current;
      if (!panel) return;
      panel.scrollTop = 0;
      panel.querySelector<HTMLElement>('.task-item-title')?.focus({ preventScroll: true });
    });
  };
  const openActivityRecord = (taskID: string, record: TaskActivityRecord, origin: HTMLButtonElement) => {
    rememberWorkRow(origin);
    setTaskDetailStepID(null);
    setTaskDetailActivityRecord({ taskID, record, actorID: user?.id ?? '',
      serviceInstanceID: capabilities.data?.service_instance_id ?? '' });
  };
  const backFromTaskWork = () => {
    if (selectedTaskActivityRecord || taskDetailStepID) {
      const origin = workRowOrigin.current;
      setTaskDetailActivityRecord(null);
      setTaskDetailStepID(null);
      window.requestAnimationFrame(() => {
        const panel = taskPanelDetail.current;
        if (!panel) return;
        panel.scrollTop = origin?.top ?? 0;
        const row = origin && document.getElementById(origin.id);
        (row ?? panel.querySelector<HTMLButtonElement>('.task-work-back'))?.focus({ preventScroll: true });
      });
    } else if (taskDetailTaskID) {
      const taskID = taskDetailTaskID;
      setTaskDetailTaskID(null);
      window.requestAnimationFrame(() => {
        if (document.activeElement === document.body && !taskPanelDetail.current) {
          taskCardButtons.current.get(taskID)?.focus({ preventScroll: true });
        }
      });
    }
  };

  const taskPanelTitle = (task: TaskSummary) => {
    if (taskConversationPrivacyBlocked(task)) return '任务结果未投递';
    const title = taskActivityTitle(task.objective, task.display_title);
    if (!['后台任务', '未命名任务'].includes(title)) return title;
    const request = conversationMessageItems.find(message => message.conversation_id === task.conversation_id &&
      message.role === 'user' && message.task_id === task.id && !message.duplicate_of_message_id);
    return request ? conversationTitleFromText(safeTaskActivityText(request.content, 1_000).value) ?? title : title;
  };
  const renderTaskWork = (summary: TaskSummary) => {
    const task = allTasksByID.get(summary.id);
    if (taskPrivacyBlockedIDs.has(summary.id)) {
      return <p role="status">{taskConversationPrivacyBlockedText}</p>;
    }
    const taskQuery = taskQueries[taskIDs.indexOf(summary.id)];
    if (!task) return isResourceNoLongerAccessible(taskQuery?.error)
      ? <p className="muted" role="status">任务不可访问或已删除。</p>
      : taskQuery?.isError && !isTransientNetworkError(taskQuery.error)
      ? <FloatingError className="error-inline task-detail-load-error" role="alert">任务工作过程暂不可用。
        <button type="button" className="button button-small button-secondary" onClick={() => void taskQuery.refetch()}>重试</button></FloatingError>
      : <p className="muted" role="status">正在读取任务工作过程…</p>;

    const scopeAttention = minimalDiffAttention(task);
    const candidateAttention = unfixedCandidateAttention(task);
    if (taskDetailStepID) {
      const step = task.steps.find((item) => item.id === taskDetailStepID);
      if (!step) return <p className="muted" role="status">此工作项已不在当前任务记录中。</p>;
      const scopeStep = scopeAttention && isCurrentMinimalDiffStep(task, step);
      const candidateStep = candidateAttention && isCurrentUnfixedCandidateStep(task, step);
      const unboundCandidateSummary = hasUnfixedCandidateSummary(step) && !candidateStep &&
        step.status !== 'failed' && step.status !== 'cancelled';
      return <div className="task-work-step-detail" aria-label="工作项详情">
        <TaskItemHeading title={scopeStep ? '核对改动范围' : candidateStep ? '核对交付版本' : taskActivityStepTitle(step)}
          label={scopeStep ? '已暂停交付' : candidateStep ? '待核对' : unboundCandidateSummary ? '记录待核对' : taskStepStatusText(step.status)}>
          {(step.status !== 'succeeded' || candidateStep || unboundCandidateSummary) &&
            <span>{scopeStep ? '已暂停交付' : candidateStep ? '待核对' : unboundCandidateSummary ? '记录待核对' : taskStepStatusText(step.status)}</span>}
          <time dateTime={step.created_at}>{formatDate(step.created_at)}</time>
        </TaskItemHeading>
        {step.status === 'failed' && !(step.title === '任务启动失败' && taskStartupFailureExplanations.has(step.summary.trim())) &&
          <p className="task-step-detail-message" role="status">原因：{taskStepFailureText(step)}</p>}
        {step.kind === 'tool'
          ? <TaskStepDetails key={JSON.stringify([user?.id ?? '', capabilities.data?.service_instance_id ?? '', task.conversation_id,
            task.id, step.id, task.current_revision ?? null, step.task_revision ?? null])}
            task={task} step={step} conversationID={task.conversation_id} actorID={user?.id ?? ''}
            serviceInstanceID={capabilities.data?.service_instance_id ?? ''} eventConnected={taskEventFeeds[task.id] === 'connected'} />
          : <div className="task-step-detail" aria-label="步骤结果"><p>{safeTaskActivityText(scopeStep ? scopeAttention.detail :
            candidateStep ? candidateAttention.detail : unboundCandidateSummary ? '该记录与当前交付版本的对应关系尚未确认。' : taskActivityStepSummary(step)).value}</p></div>}
      </div>;
    }

    if (selectedTaskActivityRecord?.taskID === task.id) {
      const mainAgentID = task.agents?.find((agent) => agent.parent_id === null && agent.role === 'main')?.id;
      const isMainAssistantMessage = selectedTaskActivityRecord.record.type === 'assistant_message' &&
        (selectedTaskActivityRecord.record.agent_id === null || selectedTaskActivityRecord.record.agent_id === mainAgentID);
      return <TaskActivityRecordDetails
        key={JSON.stringify([user?.id ?? '', capabilities.data?.service_instance_id ?? '', task.conversation_id, task.id, selectedTaskActivityRecord.record.id])}
        taskID={task.id} record={selectedTaskActivityRecord.record} actorID={user?.id ?? ''}
        serviceInstanceID={capabilities.data?.service_instance_id ?? ''} conversationID={task.conversation_id}
        isMainAssistantMessage={isMainAssistantMessage} />;
    }

    const groups = taskAgentActivityGroups(task);
    const renderActivityStep = (step: TaskStep) => {
      const scopeStep = scopeAttention && isCurrentMinimalDiffStep(task, step);
      const candidateStep = candidateAttention && isCurrentUnfixedCandidateStep(task, step);
      const unboundCandidateSummary = hasUnfixedCandidateSummary(step) && !candidateStep &&
        step.status !== 'failed' && step.status !== 'cancelled';
      const stepTitleText = safeTaskActivityText(conversationTitleFromText(scopeStep ? '核对改动范围' :
        candidateStep ? '核对交付版本' : taskActivityStepTitle(step)) ?? 'Agent 工作项', 120).value;
      const stepSummaryText = scopeStep ? '交付已暂停，展开查看范围说明。' : candidateStep ? candidateAttention.detail :
        unboundCandidateSummary ? '该记录与当前交付版本的对应关系尚未确认。' : safeTaskActivityText(taskActivityStepSummary(step), 120).value;
      const unavailable = step.kind === 'tool' && step.detail_state && step.detail_state !== 'available'
        ? { expired: '工具记录已过期。', restricted: '当前权限不允许查看工具记录。', not_recorded: '没有保存工具记录。' }[step.detail_state]
        : null;
      const hasFailureReason = step.status === 'failed' && Boolean(step.failure_reason);
      return <TaskWorkRow taskID={task.id} recordID={step.id} kind="step" title={stepTitleText}
        summary={hasFailureReason ? stepSummaryText : unavailable || stepSummaryText} state={{
          label: scopeStep ? '已暂停交付' : candidateStep ? '待核对' : unboundCandidateSummary ? '记录待核对' : taskStepStatusText(step.status),
          style: scopeStep || candidateStep || unboundCandidateSummary ? 'waiting_user' : step.status }}
        label={'查看工作项：' + stepTitleText} onOpen={unavailable && step.detail_state !== 'expired' && !hasFailureReason ? undefined : origin => {
          rememberWorkRow(origin);
          setTaskDetailActivityRecord(null);
          setTaskDetailStepID(step.id);
        }} />;
    };
    const title = taskPanelTitle(task);
    const headingStatus = taskStatusText(task, user?.id);
    return <section className="task-activity task-work-view" data-task-id={task.id} aria-label={'工作项：' + title}>
      <TaskItemHeading title={title} label={headingStatus}>
        {headingStatus !== '已回复' && <span className="task-activity-status">{headingStatus}</span>}
        <time dateTime={task.updated_at}>{formatDate(task.updated_at)}</time>
      </TaskItemHeading>
      <TaskExperienceCandidateActions task={task} actorID={user?.id ?? ''} />
      {(scopeAttention || candidateAttention) && <p className="task-step-detail-message" role="status">{(scopeAttention || candidateAttention)!.detail}</p>}
      {['disconnected', 'resyncing'].includes(taskEventFeeds[task.id] ?? '') && !showConsolidatedNetworkError &&
        <p role="status">连接中断，正在重连…</p>}
      <section className="task-detail-work" aria-label="任务工作项">
        {groups.map(group => {
          const Group = group.isMain && group.agentID ? MainTaskActivityGroup : TaskActivityGroup;
          return <Group key={JSON.stringify([task.id, group.agentID, user?.id, capabilities.data?.service_instance_id])}
            task={task} group={group} actorID={user?.id ?? ''}
            serviceInstanceID={capabilities.data?.service_instance_id ?? ''} conversationID={task.conversation_id}
            eventConnected={taskEventFeeds[task.id] === 'connected'}
            onOpenRecord={openActivityRecord} renderStep={renderActivityStep} />;
        })}
        <p className="muted task-work-empty" role="status">{task.status === 'queued' ? task.waiting_reason === 'plan_step_waits'
          ? '任务中的步骤正在等待条件。' : '任务已收到，等待开始处理。'
          : taskActivityIsExecuting(task.status) ? task.current_revision_started === false ? '正在启动，暂时还没有工作记录。'
            : '暂时还没有工作记录，任务状态会在这里更新。' : '暂时没有可展示的工作记录。'}</p>
      </section>
    </section>;
  };

  const renderTaskSummary = (summary: TaskSummary) => {
    const task = allTasksByID.get(summary.id);
    const blocked = taskPrivacyBlockedIDs.has(summary.id);
    const title = blocked ? '任务结果未投递' : taskPanelTitle(task ?? summary);
    const current = task ?? summary;
    const statusText = blocked ? '对话交付已中断' : taskStatusText(current, user?.id);
    const updatedAt = current.updated_at;
    return <article className="task-activity-card" data-task-id={summary.id} key={summary.id}>
      <button ref={(button) => { if (button) taskCardButtons.current.set(summary.id, button); else taskCardButtons.current.delete(summary.id); }}
        type="button" className="task-activity-card-button"
        aria-label={`查看任务：${title}，${statusText}`}
        onClick={() => {
          void client.invalidateQueries({ queryKey: ['task', summary.id], exact: true });
          setTaskDetailStepID(null);
          setTaskDetailActivityRecord(null);
          setTaskDetailTaskID(summary.id);
        }}>
        {blocked ? <span className="task-run-indicator is-stopped" role="img" aria-label={statusText}><MordeIcon name="info" /></span>
          : <TaskRunIndicator status={current.status} hint={statusText} />}
        <span className="task-activity-card-copy"><strong>{title}</strong>
          <time dateTime={updatedAt}>{formatDate(updatedAt)}</time></span>
        <span className="task-work-arrow"><MordeIcon name="chevronRight" /></span>
      </button>
    </article>;
  };
  const rememberTaskListPosition = () => {
    const panel = taskPanelList.current;
    if (!panel || taskDetailTaskID) return;
    if (panel.scrollTop <= 1) {
      taskListAnchor.current = null;
      setTaskListPinnedRows((current) => current === null ? current : null);
      return;
    }
    const bounds = panel.getBoundingClientRect();
    const rows: { id: string; offset: number }[] = [];
    for (const card of panel.querySelectorAll<HTMLElement>('.task-activity-card[data-task-id]')) {
      const rect = card.getBoundingClientRect();
      if (rect.top >= bounds.bottom) break;
      if (rect.bottom > bounds.top && card.dataset.taskId) rows.push({ id: card.dataset.taskId, offset: rect.top - bounds.top });
    }
    taskListAnchor.current = { scope: taskListScope, top: panel.scrollTop, rows };
    const ids = rows.map((row) => row.id);
    const order = orderedTaskPanelTasks.map((item) => item.id);
    setTaskListPinnedRows((current) => current?.scope === taskListScope && current.ids.length === ids.length &&
      current.ids.every((id, index) => id === ids[index]) && current.order.length === order.length &&
      current.order.every((id, index) => id === order[index]) ? current : { scope: taskListScope, ids, order });
  };
  const taskListRevision = JSON.stringify(visibleTaskPanelTasks.map((summary) => {
    const current = allTasksByID.get(summary.id) ?? summary;
    return [summary.id, current.status, current.updated_at, taskPanelTitle(current)];
  }));
  useLayoutEffect(() => {
    const panel = taskPanelList.current;
    const anchor = taskListAnchor.current;
    if (!panel || !anchor || anchor.scope !== taskListScope || !taskPanelOpen || taskPanelTab !== 'tasks' || taskDetailTaskID) return;
    const row = anchor.rows.find((item) => taskCardButtons.current.has(item.id));
    const card = row && taskCardButtons.current.get(row.id)?.closest<HTMLElement>('.task-activity-card');
    if (!row || !card) {
      panel.scrollTop = anchor.top;
      return;
    }
    const displacement = card.getBoundingClientRect().top - panel.getBoundingClientRect().top - row.offset;
    if (Math.abs(displacement) > 0.5) panel.scrollTop += displacement;
  }, [accountTasks.isError, accountTasks.isPending, capabilities.isPending, taskDetailTaskID, taskListRevision, taskListScope,
    taskPanelOpen, taskPanelTab, taskProgressNetworkReadError, taskProgressReadError]);
  const selectedTaskSummary = taskDetailTaskID ? taskPanelTasks.find((item) => item.id === taskDetailTaskID) ?? null : null;
  const selectedTaskQuery = taskDetailTaskID ? taskQueries[taskIDs.indexOf(taskDetailTaskID)] : undefined;
  const mainConversationNeedsSelection = mainConversation.data?.status === 'selection_required';
  const selectedConversationTitle = selected && !isPlaceholderConversationTitle(selected.title) ? selected.title
    : conversationTitleFromMessages(conversationMessageItems) ?? (conversationID ? conversationPreviewTitles.get(conversationID) : null)
      ?? (conversationID ? '对话' : selectedLocalDraftKey ? '新旁聊' : mainConversationNeedsSelection ? '选择主会话'
        : mainConversation.isError && !isTransientNetworkError(mainConversation.error) ? '主会话暂不可用' : '主会话');
  const showConversationWelcome = Boolean(conversationID && messages.isSuccess && displayMessages.length === 0 && pendingMessages.length === 0);
  const messageReadNotice = <div className="conversation-read-notice" role="alert" aria-label="消息读取失败">
    <span className="conversation-read-notice-icon"><MordeIcon name="info" /></span>
    <div className="conversation-read-notice-content"><strong>暂时无法读取消息</strong>
      <p>{messageReadOffline || isTransientNetworkError(messageReadError)
        ? '请检查网络连接，恢复后可以重试。' : '服务暂时无法读取这段对话，请稍后重试。'}</p>
      {messages.data && <p>当前显示最近一次读取的消息。</p>}
      <button type="button" className="button button-secondary conversation-read-notice-retry" disabled={messages.isFetching}
        onClick={() => void messages.refetch()}><MordeIcon name="refresh" />{messages.isFetching ? '正在重试…' : '重试读取消息'}</button>
    </div>
  </div>;
  const conversationWelcome = <div className="assistant-welcome"><span className="assistant-mark assistant-logo" aria-hidden="true" />
    {mainConversationNeedsSelection ? <><h2>选择一条旧对话</h2><p>检测到多条旧个人对话。请从左侧旁聊中选择一条设为主会话；其他记录不会被合并或删除。</p></>
      : selectedLocalDraftKey || mainConversation.data?.status === 'ready' ? <><h2>今天想聊些什么？</h2><p>告诉我你想完成的事情。</p></>
        : mainConversation.isError && !isTransientNetworkError(mainConversation.error) ? <><h2>暂时无法连接</h2><p>暂时无法确认主会话状态。重试读取不会删除已有对话。</p>
          <button type="button" className="button button-small button-secondary" aria-label="重试读取主会话" onClick={() => void mainConversation.refetch()}>重试</button></>
          : mainConversation.data?.status === 'uninitialized' ? <><h2>正在初始化主会话…</h2><p>正在确认会话状态，已有对话会保留。</p></>
            : <><h2>正在读取主会话…</h2><p>正在读取服务端会话状态。</p></>}
  </div>;
  const contextSidebarWidthLimits = useCallback(() => {
    const layout = assistantLayoutRef.current;
    const columns = layout ? getComputedStyle(layout).gridTemplateColumns.trim().split(/\s+/) : [];
    const panel = layout?.querySelector<HTMLElement>('.assistant-task-panel');
    const panelWidth = columns.length > 2 ? Number.parseFloat(columns[columns.length - 1] ?? '') || 0
      : panel && getComputedStyle(panel).position !== 'absolute' ? panel.getBoundingClientRect().width : 0;
    const maximum = Math.min(420, (layout?.getBoundingClientRect().width ?? 900) - panelWidth - 320);
    return { minimum: 170, maximum: Math.max(170, maximum) };
  }, []);
  const resizeContextSidebar = (width: number) => {
    const { minimum, maximum } = contextSidebarWidthLimits();
    setContextSidebarWidth(Math.round(Math.min(maximum, Math.max(minimum, width))));
  };
  const workspacePanelWidthLimits = useCallback(() => {
    const layout = assistantLayoutRef.current;
    const sidebarWidth = layout?.querySelector<HTMLElement>('.assistant-sidebar')?.getBoundingClientRect().width ?? contextSidebarWidth;
    const layoutWidth = layout?.getBoundingClientRect().width ?? 1200;
    const panelColumnReserved = Boolean(layout && getComputedStyle(layout).gridTemplateColumns.trim().split(/\s+/).length > 2);
    const maximum = window.innerWidth <= 1100
      ? Math.min(380, layoutWidth - sidebarWidth)
      : Math.min(900, layoutWidth - (panelColumnReserved ? sidebarWidth + 320 : 12));
    return { minimum: 350, maximum: Math.max(350, maximum) };
  }, [contextSidebarWidth]);
  const currentWorkspacePanelWidth = useCallback(() => {
    if (workspacePanelWidth !== null) return Math.round(workspacePanelWidth);
    const layout = assistantLayoutRef.current;
    const columns = layout ? getComputedStyle(layout).gridTemplateColumns.trim().split(/\s+/) : [];
    if (columns.length > 2) return Math.round(Number.parseFloat(columns[columns.length - 1] ?? '') || 560);
    const panel = layout?.querySelector<HTMLElement>('.assistant-task-panel');
    return Math.round(panel?.getBoundingClientRect().width || workspacePanelWidth || 560);
  }, [workspacePanelWidth]);
  useLayoutEffect(() => {
    const layout = assistantLayoutRef.current;
    if (!layout) return;
    const measure = () => {
      const next = {
        contextSidebarMaximum: contextSidebarWidthLimits().maximum,
        workspacePanelMaximum: workspacePanelWidthLimits().maximum,
        workspacePanelWidth: currentWorkspacePanelWidth(),
      };
      setDividerMeasurements((current) => current.contextSidebarMaximum === next.contextSidebarMaximum &&
        current.workspacePanelMaximum === next.workspacePanelMaximum && current.workspacePanelWidth === next.workspacePanelWidth
        ? current : next);
    };
    measure();
    const observer = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(measure);
    observer?.observe(layout);
    const taskPanel = layout.querySelector<HTMLElement>('.assistant-task-panel');
    if (taskPanel) observer?.observe(taskPanel);
    window.addEventListener('resize', measure);
    return () => {
      observer?.disconnect();
      window.removeEventListener('resize', measure);
    };
  }, [contextSidebarWidthLimits, currentWorkspacePanelWidth, taskPanelOpen, taskPanelTab, workspacePanelWidth, workspacePanelWidthLimits]);
  const resizeWorkspacePanel = (width: number) => {
    const { minimum, maximum } = workspacePanelWidthLimits();
    setWorkspacePanelWidth(Math.round(Math.min(maximum, Math.max(minimum, width))));
  };
  const dividerWidth = (side: 'sidebar' | 'workspace') => side === 'sidebar' ? contextSidebarWidth : currentWorkspacePanelWidth();
  const resizeDivider = (side: 'sidebar' | 'workspace', width: number) => {
    if (side === 'sidebar') resizeContextSidebar(width);
    else resizeWorkspacePanel(width);
  };
  const beginDividerDrag = (side: 'sidebar' | 'workspace', pointerID: number, x: number) => {
    assistantDividerDrag.current = { side, pointerID, x, width: dividerWidth(side) };
  };
  const moveDividerDrag = (pointerID: number, x: number, finish = false) => {
    const drag = assistantDividerDrag.current;
    if (drag?.pointerID !== pointerID) return;
    const delta = x - drag.x;
    resizeDivider(drag.side, drag.width + (drag.side === 'sidebar' ? delta : -delta));
    if (finish) assistantDividerDrag.current = null;
  };
  const handleDividerKeyDown = (event: ReactKeyboardEvent<HTMLButtonElement>, side: 'sidebar' | 'workspace') => {
    const current = dividerWidth(side);
    if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') {
      const delta = event.key === 'ArrowRight' ? 16 : -16;
      resizeDivider(side, current + (side === 'sidebar' ? delta : -delta));
      event.preventDefault();
    } else if (event.key === 'Home' || event.key === 'End') {
      const { minimum, maximum } = side === 'sidebar' ? contextSidebarWidthLimits() : workspacePanelWidthLimits();
      resizeDivider(side, event.key === 'Home' ? minimum : maximum);
      event.preventDefault();
    }
  };
  const computerSessionMatches = Boolean(computerEmbed && computerEmbed.conversationID === conversationID &&
    computerEmbed.hostID === selectedComputerHost?.id);
  const computerSession = computerSessionMatches ? computerEmbed : null;
  const computerViewportMessage = computerEmbedFailed ? computerEmbed?.error || '无法连接云端电脑。'
    : computerPanelError || (!conversationID ? '发送一条消息后连接当前会话的云端电脑。'
      : preferences.isPending ? '正在读取云端电脑设置…'
        : !selectedComputerHost ? preferredHostID && hosts.isPending ? '正在检查默认云端电脑…' : '尚未配置默认云端电脑。'
          : selectedComputerHost.state !== 'running' ? `云端电脑当前${hostStateLabel[selectedComputerHost.state] || '不可用'}。`
            : !selectedComputerTargets.includes('browser') ? '当前账号没有查看此电脑桌面的权限。'
              : computerConnecting || !computerSession ? '正在连接云端电脑…'
                : computerSession.status === 'error' ? computerSession.error || '工作台连接失败。'
                  : !computerSession.native && computerSession.status !== 'ready' ? '正在加载云端电脑工作台…' : '');
  const computerViewportConnectionError = Boolean(computerEmbedFailed || computerSession &&
    computerSession.activeTarget === 'browser' && ['disconnected', 'failed'].includes(computerSession.remoteDesktop));
  const computerWorkbenchReady = Boolean(computerSession?.status === 'ready');
  const forkDialogScope = conversationForkConfirmation ? conversationForkActionScope(conversationForkConfirmation) : null;
  const forkDialogStorageKey = conversationForkConfirmation ? conversationForkStorageKey({
    actorID: conversationForkConfirmation.actorID,
    serviceInstanceID: conversationForkConfirmation.serviceInstanceID,
    target: conversationForkConfirmation,
  }) : null;
  const forkDialogIsRetry = Boolean((forkDialogScope && pendingTaskActions.has(forkDialogScope)) ||
    (forkDialogStorageKey && readConversationForkIdempotencyKey(forkDialogStorageKey)));

  return <section className="assistant-page">
    <div ref={assistantLayoutRef} style={{ '--pc-context-sidebar-width': `${contextSidebarWidth}px`,
      ...(!outletContext ? { '--pc-workspace-panel-width': `${workspacePanelWidth ?? dividerMeasurements.workspacePanelWidth}px` } : {}) } as CSSProperties}
      onPointerMove={(event) => moveDividerDrag(event.pointerId, event.clientX)}
      onPointerUp={(event) => moveDividerDrag(event.pointerId, event.clientX, true)}
      onMouseMove={(event) => moveDividerDrag(-1, event.clientX)}
      onMouseUp={(event) => moveDividerDrag(-1, event.clientX, true)}
      className={`assistant-layout${taskPanelOpen ? ' assistant-layout-with-task-panel' : ''}${taskPanelOpen && taskPanelTab === 'computer' ? ' assistant-layout-with-computer-panel' : ''}${taskPanelOpen && taskPanelTab === 'computer' && computerControlExpanded ? ' assistant-layout-computer-expanded' : ''}`}>
      <aside id="context-sidebar" className="assistant-sidebar" aria-label="对话">
        <div className="assistant-sidebar-heading">
          <h2>Morde</h2>
          <button type="button" className="icon-button" aria-label="搜索会话" title="搜索会话" aria-expanded={conversationSearchVisible}
            onClick={() => { setConversationSearchVisible((visible) => !visible); if (conversationSearchVisible) setConversationSearch(''); }}><MordeIcon name="search" /></button>
        </div>
        <div id="conversation-history" className="assistant-history-content">
          {mainConversationID && (mainConversationItem ? <AssistantConversationRow item={mainConversationItem} isMain selected={conversationID === mainConversationItem.id}
            recent={false} onSelect={selectConversationID} />
            : renderCachedMainConversation())}
          {!mainConversationID && (mainConversation.isPending || isTransientNetworkError(mainConversation.error)) && <p className="muted" role="status">正在读取主会话…</p>}
          {!mainConversationID && mainConversation.isError && !isTransientNetworkError(mainConversation.error) && <div className="conversation-row conversation-row-main">
            <button type="button" className="conversation-item" aria-label="重试读取主会话" onClick={() => void mainConversation.refetch()}>
              <strong>主会话</strong><small>暂时无法读取 · 点击重试</small>
            </button>
          </div>}
          {!mainConversationID && mainConversation.data?.status === 'uninitialized' && <div className="conversation-row conversation-row-main" role="status">
            <div className="conversation-item"><strong>主会话</strong>
              <small>正在初始化…</small></div>
          </div>}
          {mainConversationNeedsSelection && <div className="conversation-row conversation-row-main conversation-row-main-recovery">
            <div className="conversation-item" role="status"><strong>主会话待恢复</strong>
              <small>选择旧对话设为主会话，其余记录保留。</small></div>
            <button type="button" className="button button-small button-secondary" aria-label="查看可设为主会话的旧对话"
              onClick={() => setSideConversationsOpen(true)}>查看旧对话</button>
          </div>}
          {(conversations.isPending || isTransientNetworkError(conversations.error)) && !conversations.data && <p className="muted" role="status">正在读取旁聊…</p>}
          {conversations.isError && !conversations.data && !isTransientNetworkError(conversations.error) && <p className="muted" role="status">旁聊历史暂不可用</p>}
          {conversationSearchVisible && <label className="conversation-search">
            <span className="sr-only">搜索旁聊标题</span>
            <input type="search" aria-label="搜索旁聊标题" placeholder="搜索旁聊标题" value={conversationSearch}
              onChange={(event) => { setConversationSearch(event.currentTarget.value); setVisibleSideConversationCount(5);
                if (event.currentTarget.value.trim()) setSideConversationsOpen(true); }} />
          </label>}
          <div className="conversation-group">
            <details className="conversation-group-details" open={sideConversationsOpen || mainConversationNeedsSelection} onToggle={(event) => setSideConversationsOpen(event.currentTarget.open)}>
              <summary>旁聊</summary>
              <div className="conversation-list">
                {localComposerDrafts.slice(0, visibleSideConversationCount).map(renderLocalDraftItem)}
                {sideConversations.slice(0, visibleSideConversationCount).map((item) => <AssistantConversationRow key={item.id} item={item}
                  selected={conversationID === item.id} recent={recentConversationID === item.id} previewTitle={conversationPreviewTitles.get(item.id)} onSelect={selectConversationID}
                  onMakeMain={mainConversationNeedsSelection ? makeMainConversation : undefined} makeMainPending={makeMainConversationMutation.isPending} />)}
              </div>
              {composerDrafts.isError && <FloatingError className="error-inline" role="alert">未发送草稿暂不可用：{errorDetails(composerDrafts.error).message}
                <button type="button" className="button button-small button-secondary" onClick={() => void composerDrafts.refetch()}>重试</button></FloatingError>}
              {composerDraftError && <FloatingError className="error-inline" role="alert">草稿保存状态：{composerDraftError}</FloatingError>}
              {conversations.isFetchNextPageError && !isTransientNetworkError(conversations.error) && <FloatingError className="error-inline" role="alert">{errorDetails(conversations.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void conversations.fetchNextPage()}>重试</button></FloatingError>}
              {(sideConversations.length > visibleSideConversationCount || localComposerDrafts.length > visibleSideConversationCount || conversations.hasNextPage) && <button type="button" className="button button-secondary button-small conversation-more"
                disabled={conversations.isFetchingNextPage} onClick={() => void showMoreSideConversations()}>
                {conversations.isFetchingNextPage ? '正在加载…' : '更多'}
              </button>}
              {!conversations.isError && conversations.isSuccess && !sideConversations.length && !localComposerDrafts.length && !conversations.hasNextPage && !composerDrafts.isPending && <p className="muted assistant-sidebar-empty">{conversationSearch.trim() ? '没有找到匹配标题的旁聊。' : '还没有旁聊。'}</p>}
              {composerDrafts.isPending && !localComposerDrafts.length && <p className="muted assistant-sidebar-empty" role="status">正在读取未发送草稿…</p>}
            </details>
            <button type="button" className="icon-button conversation-new" aria-label="新建旁聊" title="新建旁聊" onClick={startNew}><MordeIcon name="plus" /></button>
          </div>
          <p className="assistant-sidebar-hint">主会话保留日常交流，旁聊可用于单独讨论。</p>
        </div>
      </aside>
      <button type="button" className="assistant-context-resizer" role="separator" aria-orientation="vertical"
        aria-label="调整对话侧栏宽度" aria-valuemin={170} aria-valuemax={dividerMeasurements.contextSidebarMaximum} aria-valuenow={contextSidebarWidth}
        aria-valuetext={`${contextSidebarWidth} 像素`} title="拖动调整对话侧栏宽度"
        onPointerDown={(event) => {
          if (event.button !== 0) return;
          event.preventDefault();
          beginDividerDrag('sidebar', event.pointerId, event.clientX);
          event.currentTarget.setPointerCapture(event.pointerId);
        }}
        onPointerCancel={() => { assistantDividerDrag.current = null; }}
        onMouseDown={(event) => {
          if (event.button !== 0 || assistantDividerDrag.current) return;
          event.preventDefault();
          beginDividerDrag('sidebar', -1, event.clientX);
        }}
        onKeyDown={(event) => handleDividerKeyDown(event, 'sidebar')} />
      {taskPanelOpen && <button type="button" className="assistant-workspace-resizer" role="separator" aria-orientation="vertical"
        aria-label="调整右侧工作区宽度" aria-valuemin={350} aria-valuemax={dividerMeasurements.workspacePanelMaximum} aria-valuenow={dividerMeasurements.workspacePanelWidth}
        aria-valuetext={`${dividerMeasurements.workspacePanelWidth} 像素`} title="拖动调整右侧工作区宽度"
        onPointerDown={(event) => {
          if (event.button !== 0) return;
          event.preventDefault();
          beginDividerDrag('workspace', event.pointerId, event.clientX);
          event.currentTarget.setPointerCapture(event.pointerId);
        }}
        onPointerCancel={() => { assistantDividerDrag.current = null; }}
        onMouseDown={(event) => {
          if (event.button !== 0 || assistantDividerDrag.current) return;
          event.preventDefault();
          beginDividerDrag('workspace', -1, event.clientX);
        }}
        onKeyDown={(event) => handleDividerKeyDown(event, 'workspace')} />}
      <div className="assistant-main">
        {!taskPanelOpen && !outletContext?.focusPanelToggle && <button ref={taskPanelToggle} type="button" className="button button-secondary task-panel-toggle"
          aria-label="打开侧边栏"
          aria-expanded="false" aria-controls="assistant-task-panel"
          title="打开侧边栏"
          onClick={() => setTaskPanelOpen(true)}>
          <MordeIcon name="panel" />
        </button>}
        <header className="conversation-view-heading assistant-chat-heading-accessible sr-only">
          <h2>{conversationID && conversationID === mainConversationID ? '主会话' : selectedConversationTitle}</h2>
          <p>{conversationID && conversationID === mainConversationID ? '与 Morde 对话' : selectedLocalDraftKey || conversationID ? '旁聊' : '与 Morde 对话'}</p>
        </header>
        <TaskEventStream tasks={streamedTasks} onState={setTaskEventFeed} conversationID={conversationID}
          conversationChangesEnabled={capabilities.data?.supported_features.includes('conversation_change_stream_v1') === true} />
        <div className={`conversation-view${!conversationID || showConversationWelcome ? ' conversation-view-welcome' : ''}`} aria-live="polite" ref={conversationView} onScroll={(event) => {
          const view = event.currentTarget;
          const atLatest = view.scrollHeight - view.scrollTop - view.clientHeight < 80;
          followConversation.current = atLatest;
          setShowJumpToLatest(!atLatest);
          if (view.scrollTop <= 12 && !messages.isFetchNextPageError) void loadOlderMessages();
        }}>
          {!conversationID ? <>{conversationWelcome}{pendingMessages.map(renderPendingMessage)}</> : <>
          {conversationContentAccessRevoked ? <div className="empty-card" role="alert">
            <strong>当前对话内容暂不可访问。</strong><p className="muted">可以重试，或从左侧切换其他会话。</p>
            <button type="button" className="button button-secondary" onClick={() => void messages.refetch()}>重试读取对话</button>
          </div> : showMessageReadProblem && displayMessages.length === 0 ? messageReadNotice
            : messages.isPending && displayMessages.length === 0 ? <div className="loading-card" role="status">正在加载消息…</div>
              : <div className="message-list">
                {showConversationWelcome && conversationWelcome}
                {showMessageReadProblem && messageReadNotice}
                {messages.hasNextPage && <div className="conversation-history-load">
                  {messages.isFetchNextPageError && !isTransientNetworkError(messages.error) && <FloatingError className="error-inline" role="alert">更早的消息暂不可用：{errorDetails(messages.error).message}</FloatingError>}
                  <button type="button" className="button button-small button-secondary" disabled={messages.isFetchingNextPage}
                    onClick={() => void loadOlderMessages()}>{messages.isFetchingNextPage ? '正在加载更早消息…' : messages.isFetchNextPageError ? '重试加载更早消息' : '加载更早消息'}</button>
                </div>}
                {displayMessages.map((message, index) => {
                  const linkedMessageTaskID = message.task_id ?? message.related_task_id ?? '';
                  const directlyLinkedTask = linkedMessageTaskID ? tasksByID.get(linkedMessageTaskID) : undefined;
                  const outcomeMatchedTask = !linkedMessageTaskID
                    ? uniqueTaskForFormalOutcomeMessage(message, tasks, user?.id, latestUserMessageSequenceByTaskID)
                    : undefined;
                  const messageTask = directlyLinkedTask ?? outcomeMatchedTask;
                  const messageTaskID = messageTask?.id ?? linkedMessageTaskID;
                  const messageResponseMode = conversationResponseMode(message);
                  const messageRoutingStatus = message.routing_status as string | undefined;
                  const longReplyIsPending = message.role === 'user' && messageResponseMode === 'long_form' && messageRoutingStatus === 'pending';
                  const longReplyIsProcessing = message.role === 'user' && messageResponseMode === 'long_form' && messageRoutingStatus === 'processing';
                  const longReplyIsCancelRequested = message.role === 'user' && messageResponseMode === 'long_form' && messageRoutingStatus === 'cancel_requested';
                  const longReplyIsPartial = message.role === 'user' && messageResponseMode === 'long_form' && messageRoutingStatus === 'partial';
                  const longReplyIsCancelled = message.role === 'user' && messageResponseMode === 'long_form' && messageRoutingStatus === 'cancelled';
                  const cancellingThisLongReply = cancelLongReply.isPending && cancelLongReply.variables?.messageID === message.id;
                  const messageTaskAttentionSource = messageTask ?? taskPanelItemsByID.get(messageTaskID) ?? null;
                  const blockedTask = taskPrivacyBlockedIDs.has(messageTaskID);
                  const blockedTaskMessage = message.role === 'assistant' && (privacyMessageRefreshPending || taskPrivacyBlockedIDs.has(messageTaskID) ||
                    (message.sources ?? []).some((source) => taskPrivacyBlockedIDs.has(source.task_id)));
                  const messageTaskSourceSequence = messageTaskID ? latestUserMessageSequenceByTaskID.get(messageTaskID) ?? -1 : -1;
                  const messageActorID = conversationMessageActorID(message);
                  const acknowledgedByServer = message.role === 'user' && message.agent_acknowledged === true &&
                    Boolean(user?.id) && messageActorID === user?.id &&
                    Boolean(messageTaskID) && !ambiguousAcknowledgementTaskIDs.has(messageTaskID) &&
                    acknowledgedUserMessageByTaskID.get(messageTaskID) === message.id &&
                    (!messageTask || messageTask.initiator_id === messageActorID);
                  const taskAttention = !blockedTask && messageTaskAttentionSource?.conversation_id === conversationID && messageTaskAttentionSource.initiator_id === messageActorID
                    ? taskAttentionPresentation(messageTaskAttentionSource, user?.id) : null;
                  const taskExternalWait = !blockedTask && messageTaskAttentionSource?.conversation_id === conversationID && messageTaskAttentionSource.initiator_id === messageActorID
                    ? taskExternalWaitPresentation(messageTaskAttentionSource) : null;
                  const taskHasTerminalReply = Boolean(messageTaskID && !taskHasPendingRevision(messageTask) && displayMessages.some((item) =>
                    isAppliedTaskReplyMessage(item, messageTaskID, message.sequence, messageTask?.assistant_message,
                      messageTask?.current_revision, messageTask?.outcome)));
                  const showTaskAttention = Boolean(message.role === 'user' && messageTaskAttentionSource && taskAttention &&
                    !taskExternalWait &&
                    (taskAttention.kind !== 'needs_user_action' || taskAttention.action === null) && !ambiguousAcknowledgementTaskIDs.has(messageTaskID) &&
                    (!taskHasTerminalReply || unfixedCandidateAttention(messageTaskAttentionSource) !== null) &&
                    (acknowledgedUserMessageByTaskID.get(messageTaskID) ?? latestUserMessageByTaskID.get(messageTaskID)) === message.id);
                  const showTaskExternalWait = Boolean(message.role === 'user' && messageTaskAttentionSource && taskExternalWait &&
                    !ambiguousAcknowledgementTaskIDs.has(messageTaskID) && !taskHasTerminalReply &&
                    (acknowledgedUserMessageByTaskID.get(messageTaskID) ?? latestUserMessageByTaskID.get(messageTaskID)) === message.id);
                  const messageTaskQuery = messageTask ? taskQueries[taskIDs.indexOf(messageTask.id)] : undefined;
                  // A claimed Task can be "running" before the Agent has
                  // committed its first checkpoint. Show receipt/startup, not
                  // the durable Agent acknowledgement or active tool work.
                  const waitingForTaskStart = Boolean(user?.id && messageActorID === user.id &&
                    message.role === 'user' && message.delivery_status === 'applied' && message.routing_status === 'routed' &&
                    message.task_id && !message.duplicate_of_message_id && latestUserMessageByTaskID.get(message.task_id) === message.id &&
                    messageTask && messageTask.conversation_id === conversationID && messageTask.initiator_id === user.id &&
                    messageTask.current_revision === 0 && messageTask.desired_revision === 0 && messageTask.current_revision_started === false &&
                    !messageTask.waiting_reason && !messageTaskQuery?.isError && !messageTaskQuery?.isRefetchError &&
                    !message.agent_acknowledged && !visibleStartFeedback.has(message.task_id) && !taskHasTerminalReply && !taskAttention);
                  const taskStartupText = waitingForTaskStart ? messageTask?.status === 'queued' ? '已收到，等待后台任务启动'
                    : messageTask?.status === 'running' ? '已收到，正在尝试启动后台任务' : null : null;
                  const visibleRoutingStatus = message.role === 'user' && messageResponseMode !== 'long_form'
                    ? userVisibleRoutingStatusText(message.routing_status) ?? taskStartupText : null;
                  const canRetryModelRecovery = Boolean(user?.id && messageTask && taskAttention?.kind === 'paused_retryable' &&
                    taskAttention.action === 'retry' && taskModelRecoveryRetryIsAvailable(messageTask));
                  const retryingModelRecovery = messageTask ? modelRecoveryRetryingTaskIDs.has(messageTask.id) : false;
                  const canHandleApproval = messageTask?.conversation_id === conversationID &&
                    taskAttentionActionIsAvailableForCurrentUser(messageTask, 'approve', user?.id);
                  const showRoutingFailure = isUnlinkedRoutingFailure(message);
                  const routingRetryActorMatches = conversationMessageActorID(message) === user?.id;
                  const retryEligibilityQuery = routingRetryEligibilityByMessageID.get(message.id);
                  const canRetryRoutingFailure = showRoutingFailure && routingRetryActorMatches && routingRetryCapabilityConfirmed
                    && retryEligibilityQuery?.isSuccess === true && !retryEligibilityQuery.isFetching
                    && retryEligibilityAllowsDispatch(retryEligibilityQuery.data);
                  const retryingRoutingFailure = retryConversationMessageProcessing.isPending
                    && retryConversationMessageProcessing.variables?.messageID === message.id;
                  const routingFailureNextStepText = routingFailureNextStep(message, routingRetryActorMatches,
                    routingRetryCapabilityState, retryEligibilityQuery);
                  const forkGroupID = variantTimeline.groupByMessageID.get(message.id);
                  const forkGroup = forkGroupID ? variantTimeline.groups.get(forkGroupID) : undefined;
                  const requestedForkVersion = forkGroupID
                    ? selectedMessageVariantVersions[forkGroupID] ?? forkGroup?.latestVersion : undefined;
                  const forkVersion = forkGroup?.versions.get(requestedForkVersion ?? -1) ?? forkGroup?.versions.get(1) ??
                    (forkGroup ? [...forkGroup.versions.values()].sort((left, right) => left.version - right.version)[0] : undefined);
                  const forkableMessage = Boolean(!blockedTaskMessage && !conversationRequiresPrivacyReset && conversationID && user?.id && capabilities.data?.service_instance_id &&
                    message.conversation_id === conversationID && message.delivery_status === 'applied' &&
                    !isTaskProgressMessage(message) && message.snapshotStatus !== 'streaming' && message.snapshotStatus !== 'interrupted' &&
                    message.output_status !== 'streaming' && message.output_status !== 'interrupted' && forkGroupID &&
                    /^m[a-z0-9]{7}$/u.test(forkGroupID) && Number.isSafeInteger(forkVersion?.version) && (forkVersion?.version ?? 0) > 0);
                  const forkTarget: ConversationForkTarget | null = forkableMessage && conversationID && user?.id &&
                    capabilities.data?.service_instance_id && forkGroupID && forkVersion ? {
                      conversationID,
                      messageID: message.id,
                      variantGroupID: forkGroupID,
                      variantVersion: forkVersion.version,
                      actorID: user.id,
                      serviceInstanceID: capabilities.data.service_instance_id,
                    } : null;
                  const forkScope = forkTarget ? conversationForkActionScope(forkTarget) : null;
                  const forkStorageKey = forkTarget ? conversationForkStorageKey({
                    actorID: forkTarget.actorID, serviceInstanceID: forkTarget.serviceInstanceID, target: forkTarget,
                  }) : null;
                  const hasPendingForkRequest = Boolean(forkScope && (
                    pendingTaskActions.has(forkScope) || (forkStorageKey && readConversationForkIdempotencyKey(forkStorageKey))));
                  const previous = displayMessages[index - 1];
                  const messageDate = formatDate(message.created_at).split(' ')[0];
                  const showDate = !previous || formatDate(previous.created_at).split(' ')[0] !== messageDate;
                  return <Fragment key={message.id}>
                    {showDate && <div className="conversation-time-divider"><time dateTime={message.created_at}>{messageDate}</time></div>}
                    <div className={`chat-message-row chat-message-row-${message.role}`}>
                    {message.role === 'assistant' && <span className="assistant-logo assistant-logo-message" aria-hidden="true" />}
                    <div className="chat-message-body">
                    <article id={`conversation-message-${encodeURIComponent(message.id)}`} className={`chat-message chat-message-${message.role}${isTaskProgressMessage(message) ? ' chat-message-progress' : ''}`}
                      aria-label={message.role === 'assistant' ? isTaskProgressMessage(message) ? 'Morde 的任务进展' : 'Morde 的回复' : '你的消息'} tabIndex={0}>
                      {message.role === 'assistant' ? <>
                        {isTaskProgressMessage(message) && <span className="chat-message-kind-label">进展</span>}
                        {blockedTaskMessage ? <p role="status">{taskConversationPrivacyBlockedText}</p> : <ChatMarkdown content={message.content} />}
                      </>
                        : <><UserMessageContent content={message.content} attachmentIDs={message.attachment_ids ?? []} />
                          {acknowledgedByServer && <span className="chat-message-agent-acknowledged" role="img" aria-label="已接下后台任务" title="已接下后台任务">👌🏻</span>}
                        </>}
                    </article>
                    {message.role === 'assistant' && !blockedTaskMessage && !isTaskProgressMessage(message) && messageTask && <TaskReplySources task={messageTask} message={message}
                      afterSequence={messageTaskSourceSequence} />}
                    {visibleRoutingStatus && <p className="chat-message-status" role="status" aria-live="polite">{visibleRoutingStatus}</p>}
                    {message.role === 'assistant' && !blockedTaskMessage && message.task_id && message.delivery_status === 'applied'
                      && message.output_status === 'completed' && typeof message.output_task_revision === 'number'
                      && Number.isSafeInteger(message.output_task_revision) && typeof message.output_result_event_sequence === 'number'
                      && <PCDeliveryVisibilityObservation taskID={message.task_id} messageID={message.id} taskRevision={message.output_task_revision} />}
                    {!blockedTaskMessage && isPublishedFinalTaskResultMessage(messageTask, message, conversationID, user?.id) &&
                      <PCResultReadVisibilityObservation conversationID={conversationID!} taskID={messageTask.id}
                        taskRevision={messageTask.current_revision!} messageID={message.id} />}
                    {!blockedTaskMessage && capabilities.data?.supported_features.includes('conversation_result_confirmations_v1') &&
                      <TaskResultConfirmationActions tasks={allTasks.filter((candidate) =>
                        !taskPrivacyBlockedIDs.has(candidate.id) && isPublishedFinalTaskResultMessage(candidate, message, conversationID, user?.id))} />}
                    {showTaskExternalWait && taskExternalWait && <section className="chat-message-task-wait" role="status"
                      aria-label={`任务状态：${taskExternalWait.label}`}>
                      <strong>{taskExternalWait.label}</strong>
                      <p>{taskExternalWait.detail}</p>
                      <div>
                        <span>等待事项</span>
                        <ul>{taskExternalWait.requirements.map((requirement, requirementIndex) => <li key={`${requirementIndex}:${requirement}`}>{requirement}</li>)}</ul>
                      </div>
                      <p><span>匹配条件：</span>{taskExternalWait.wakeEvents.join('、')}</p>
                      {taskExternalWait.recheckAt && <p><span>下次复查：</span>{formatDate(taskExternalWait.recheckAt)}</p>}
                      <p>{taskExternalWait.expiryDetail}</p>
                    </section>}
                    <div className="chat-message-meta">
                      <time className="chat-message-time" dateTime={message.created_at}
                        aria-label={`${message.role === 'assistant' ? '回复' : '消息'}时间：${formatDate(message.created_at)}`}>{formatDate(message.created_at)}</time>
                      {!blockedTaskMessage && <button type="button" className="chat-message-copy"
                        aria-label={message.role === 'assistant' ? '复制 Morde 回复' : '复制你的消息'}
                        title={message.role === 'assistant' ? '复制回复' : '复制消息'}
                        onClick={() => void copyConversationMessage(message.content, message.role)}><MordeIcon name="copy" /></button>}
                      {forkTarget && <button type="button" className="chat-message-copy" aria-label="从此处创建分支"
                        title={hasPendingForkRequest ? '上次创建结果待核对；将复用原请求编号。' : `基于消息版本 ${forkTarget.variantVersion} 创建分支；附件和未完成工作不会复制。`}
                        aria-haspopup="dialog" disabled={Boolean(conversationForkInFlightScope)}
                        onClick={() => openConversationForkConfirmation(forkTarget)}><MordeIcon name="link" /></button>}
                    </div>
                    {showTaskAttention && taskAttention && <section className={`chat-message-task-attention task-attention-${taskAttention.kind}`}
                      role="status" aria-label={`任务状态：${taskAttention.label}`}>
                      <strong>{taskAttention.label}</strong>
                      <p>{taskAttention.detail}</p>
                      {(taskAttention.action === 'view_details' || taskAttention.kind === 'interrupted' || taskAttention.kind === 'result_unverified') &&
                        <button type="button" className="button button-small button-secondary" aria-label="查看任务工作项"
                          onClick={() => {
                            if (!messageTaskAttentionSource) return;
                            void client.invalidateQueries({ queryKey: ['task', messageTaskAttentionSource.id], exact: true });
                            setTaskDetailActivityRecord(null);
                            setTaskDetailStepID(null);
                            setTaskPanelTab('tasks');
                            setTaskPanelOpen(true);
                            setTaskDetailTaskID(messageTaskAttentionSource.id);
                          }}>查看任务工作项</button>}
                      {canRetryModelRecovery && messageTask && <button type="button" className="button button-small button-secondary task-model-recovery-retry"
                        aria-label="重试任务" disabled={retryingModelRecovery} onClick={createTaskModelRecoveryRetryHandler(messageTask)}>
                        <MordeIcon name="refresh" />{retryingModelRecovery ? '正在重试…' : '重试任务'}
                      </button>}
                    </section>}
                    </div>
                    </div>
                    {message.role === 'user' && (() => {
                      const gateQuery = turnGatesByMessageID.get(message.id);
                      if (!gateQuery) return null;
                      if (gateQuery.isError) return <div className="chat-message-row chat-message-row-assistant" role="group" aria-label="补充问题状态">
                        <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
                        <div className="chat-message-body"><p className="chat-message-status" role="status">暂时无法读取这条消息的补充问题。
                          <button type="button" className="button button-small button-secondary" onClick={() => void gateQuery.refetch()}>重新检查</button>
                        </p></div>
                      </div>;
                      if (gateQuery.isPending && !gateQuery.data) return <div className="chat-message-row chat-message-row-assistant" role="status">
                        <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
                        <div className="chat-message-body"><p className="chat-message-status">正在读取补充问题…</p></div>
                      </div>;
                      return (gateQuery.data?.items ?? []).filter((gate) => gate.kind === 'clarification').map((gate) =>
                        <MainAgentTurnClarificationCard key={`${gate.gate_id}:${gate.version}`} conversationID={message.conversation_id}
                          messageID={message.id} actorID={user?.id ?? ''} gate={gate} />);
                    })()}
                    {(longReplyIsPending || longReplyIsProcessing || longReplyIsCancelRequested || longReplyIsPartial || longReplyIsCancelled) && <div
                      className="chat-message-row chat-message-row-assistant" role="group"
                      aria-label={`回复状态：${longReplyIsPartial ? '部分完成' : longReplyIsCancelled ? '已取消' : longReplyIsCancelRequested ? '正在取消' : longReplyIsPending ? '等待处理' : '正在生成'}`}>
                      <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
                      <div className="chat-message-body">
                        <div className="chat-message-processing-status" role="status" aria-live="polite">
                          <strong className="chat-message-processing-title">{longReplyIsPartial ? '回复未完整生成' : longReplyIsCancelled ? '回复已取消' : longReplyIsCancelRequested ? '正在取消回复' : longReplyIsPending ? '回复等待处理' : '正在回复'}</strong>
                          {longReplyIsPartial && <p>已保存的部分内容仍保留在对话中。</p>}
                          {longReplyIsCancelled && <p>这条回复已停止。</p>}
                          {longReplyIsCancelRequested && <p>取消请求已受理，正在停止本次生成。</p>}
                          {longReplyIsPending && <p>消息已保存，等待开始生成。</p>}
                          {longReplyIsProcessing && <p>回复仍在生成；你可以取消本次生成。</p>}
                          {(longReplyIsPending || longReplyIsProcessing) && <button type="button" className="button button-secondary chat-message-processing-retry"
                            aria-label="取消回复" disabled={cancellingThisLongReply}
                            onClick={() => cancelLongReply.mutate({ conversationID: message.conversation_id, messageID: message.id })}>
                            {cancellingThisLongReply ? '正在取消…' : '取消回复'}
                          </button>}
                        </div>
                      </div>
                    </div>}
                    {showRoutingFailure && <div className="chat-message-row chat-message-row-assistant" role="group" aria-label="Morde 的消息处理状态">
                      <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
                      <div className="chat-message-body">
                        <div className="chat-message-processing-status" role="status" aria-live="polite">
                          <strong className="chat-message-processing-title">{message.routing_failure_reason === 'partial_reply_interrupted'
                            ? '回复已中断' : message.routing_failure_reason === 'privacy_context_reset_required' ? '需要新建会话' : '刚才没能处理你的消息'}</strong>
                          <p>{message.routing_failure_reason === 'message_too_long'
                            ? '消息内容或上下文超过当前处理上限，原消息已保留。'
                            : message.routing_failure_reason === 'partial_reply_interrupted' || message.routing_failure_reason === 'privacy_context_reset_required'
                              ? routingFailureText(message.routing_failure_reason)
                              : `${routingFailureText(message.routing_failure_reason)}，原消息已保留。`}</p>
                          {routingFailureNextStepText && <p className="chat-message-processing-hint">{routingFailureNextStepText}</p>}
                          {canRetryRoutingFailure && <button type="button" className="button button-secondary chat-message-processing-retry"
                            aria-label="重新处理这条消息" disabled={retryingRoutingFailure}
                            onClick={() => {
                              if (processingRetryInFlight.current.has(message.id)) return;
                              retryConversationMessageProcessing.mutate({ messageID: message.id });
                            }}><MordeIcon name="refresh" />{retryingRoutingFailure ? '正在重试…' : retryEligibilityQuery?.data.retry_warning
                              ? '核对后重试' : '再试一次'}</button>}
                          {routingRetryActorMatches && message.routing_failure_reason !== 'message_too_long' && message.routing_failure_reason !== 'partial_reply_interrupted'
                            && message.routing_failure_reason !== 'privacy_context_reset_required'
                            && ((routingRetryCapabilityState === 'unknown' && !capabilities.isFetching)
                              || (routingRetryCapabilityConfirmed && retryEligibilityQuery?.isError && !retryEligibilityQuery.isFetching))
                            && <button type="button" className="button button-secondary chat-message-processing-retry"
                              onClick={() => {
                                if (!routingRetryCapabilityConfirmed) void capabilities.refetch();
                                else void retryEligibilityQuery?.refetch();
                              }}><MordeIcon name="refresh" />重新检查</button>}
                        </div>
                      </div>
                    </div>}
                    {message.role === 'user' && blockedTask && latestUserMessageByTaskID.get(messageTaskID) === message.id &&
                      <div className="chat-message-processing-status" role="status">{taskConversationPrivacyBlockedText}</div>}
                    {message.role === 'user' && !blockedTask && latestUserMessageByTaskID.get(messageTaskID) === message.id &&
                      renderRequirementChangeDecision(messageTask)}
                    {message.role === 'user' && !blockedTask && messageTaskID && latestUserMessageByTaskID.get(messageTaskID) === message.id &&
                      messageTask?.pending_request &&
                      (messageTask.pending_request.status !== 'pending' || canHandleApproval) &&
                      messageTask.conversation_id === conversationID &&
                      <div className="chat-message-row chat-message-row-assistant" role="group" aria-label="Morde 的审批请求">
                        <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
                        <div className="chat-message-body">
                          <div id={taskApprovalCardAnchorID(messageTask.id, messageTask.pending_request.id, messageTask.pending_request.version)}
                            className="task-action-anchor" tabIndex={-1}>
                            <TaskApprovalCard taskID={messageTask.id} approval={messageTask.pending_request} submitting={respondToApproval.isPending}
                              onDecision={(decision) => submitApprovalDecision(messageTask, decision)} />
                          </div>
                        </div>
                      </div>}
                  </Fragment>;
                })}
                {tasks.filter((task) => !taskPrivacyBlockedIDs.has(task.id) && !latestUserMessageByTaskID.has(task.id)).map(renderRequirementChangeDecision)}
                {[...liveClarifications].filter(([taskID]) => !taskPrivacyBlockedIDs.has(taskID)).map(([taskID, task]) => <Fragment key={`clarification:${taskID}`}>
                  {renderClarificationCard(taskID, task)}
                </Fragment>)}
              </div>}
          {pendingMessages.map(renderPendingMessage)}
          {showConversationThinking && <div className="chat-message-row chat-message-row-assistant chat-thinking-row" role="status" aria-label="Morde 正在思考">
            <span className="assistant-logo assistant-logo-message" aria-hidden="true" />
            <div className="thinking-bubble"><div className="thinking-dots" aria-hidden="true"><span /><span /><span /></div></div>
          </div>}
          </>}
          {models.isError && !isTransientNetworkError(models.error) && <FloatingError className="error-inline" role="alert">无法读取模型：{errorDetails(models.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void models.refetch()}>重试</button></FloatingError>}
          {modelConfigurationKnown && models.data?.configuration_status === 'not_configured' && <FloatingNotice className="notice-warning">还没有配置云端模型。<Link to="/connections">配置模型</Link></FloatingNotice>}
          {modelConfigurationKnown && models.data?.configuration_status === 'configured' && !readyModels.length && <FloatingNotice className="notice-warning">模型已配置，当前没有通过检查的文字模型；消息仍可先发送。<Link to="/connections">检查模型设置</Link></FloatingNotice>}
          {outbox.storageError && <FloatingError className="error-inline" role="alert">本地消息存储不可用：{outbox.storageError}</FloatingError>}
          {variantOutbox.storageError && <FloatingError className="error-inline" role="alert">本地消息版本操作存储不可用：{variantOutbox.storageError}</FloatingError>}
          {execution.isError && !isTransientNetworkError(execution.error) && <FloatingError className="error-inline" role="alert">无法读取 AI 服务状态：{errorDetails(execution.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void execution.refetch()}>重试</button></FloatingError>}
          {cloudTasksAvailable && execution.data && user?.id === execution.data.owner_id && execution.data.state === 'disabled' && <FloatingNotice className="notice-warning">
            云端任务尚未启用；普通文字对话仍可使用。<button type="button" className="button button-small button-secondary" onClick={requestExecutionEnable}>启用云端任务</button>
          </FloatingNotice>}
          {execution.data?.state === 'stopping' && <FloatingNotice className="notice-warning">AI 服务正在停止；消息仍可先发送。</FloatingNotice>}
          {taskPanelOpen && taskPanelTab === 'computer' && hosts.isError && !isTransientNetworkError(hosts.error) && <FloatingError className="error-inline" role="alert">无法读取云端电脑：{errorDetails(hosts.error).message}<button type="button" className="button button-small button-secondary" onClick={() => void hosts.refetch()}>重试</button></FloatingError>}
        </div>
        {showJumpToLatest && conversationID && <div className="assistant-jump-latest"><button type="button" className="button button-secondary"
          onClick={() => { followConversation.current = true; if (conversationView.current) conversationView.current.scrollTop = conversationView.current.scrollHeight; setShowJumpToLatest(false); }}>
          ↓ 回到最新消息</button></div>}
        <section className="assistant-composer" aria-label="发送对话消息">
          {conversationID && messageVariantOperationGroups.length > 0 && <details className="assistant-message-operations">
            <summary>消息版本与恢复</summary>
            <div className="assistant-message-operations-list">
              {messageVariantOperationGroups.map(({ group, groupMessages, interruptedMessages, operations }) => {
                const sourceMessage = groupMessages.find((item) => item.role === 'user');
                const operationLabel = sourceMessage?.content.replace(/\s+/gu, ' ').trim().slice(0, 72) || '对话消息';
                const selectedVariantVersion = selectedMessageVariantVersions[group.id] ?? group.latestVersion;
                const operationIsSending = operations.some((entry) => entry.operation.status === 'sending');
                return <div className="assistant-message-operations-item" key={group.id} aria-label={`消息操作：${operationLabel}`}>
                  <p>{operationLabel}</p>
                  {group.versions.size > 1 && <label className="message-variant-picker">版本
                    <select aria-label={`选择消息版本：${operationLabel}`} value={selectedVariantVersion}
                      onChange={(event) => selectMessageVariantVersion(group.id, Number(event.target.value))}>
                      {[...group.versions.values()].sort((left, right) => left.version - right.version).map((version) => <option key={version.version} value={version.version}>
                        {`v${version.version} · ${messageVariantActionLabel(version.action)}`}
                      </option>)}
                    </select>
                  </label>}
                  {interruptedMessages.map((interruptedMessage) => <button type="button" key={interruptedMessage.id}
                    className="button button-small button-secondary" disabled={operationIsSending}
                    onClick={() => void startVariantOperation(group.id, interruptedMessage.id)}>继续生成</button>)}
                  {operations.map((entry) => <div className="message-variant-operation" role="status" key={entry.operation.input.idempotencyKey}>
                    <span>{entry.operation.status === 'sending' ? '正在创建消息版本…' : entry.operation.status === 'unknown'
                      ? '还没确认这次更改。核对后再继续。' : '这次更改还没发送。'}</span>
                    {(entry.operation.status === 'unknown' || entry.operation.status === 'pending') && <button type="button" className="button button-small button-secondary"
                      disabled={operationIsSending} onClick={() => void sendVariantOperation(entry)}>核对并重试</button>}
                  </div>)}
                </div>;
              })}
            </div>
          </details>}
          <form onSubmit={submit} onDragOver={handleComposerDragOver} onDrop={handleComposerDrop}>
            {!composerDraftReady && <p className="muted" role="status">正在恢复此会话草稿…</p>}
            {composerDraftError && <FloatingError className="error-inline" role="alert">草稿尚未可靠保存：{composerDraftError}。当前输入仍保留在页面中。</FloatingError>}
            <label className="sr-only" htmlFor="assistant-content">消息内容</label>
            <textarea ref={composerTextarea} id="assistant-content" value={visibleComposerContent} style={{ resize: 'none' }} onChange={(event) => {
              composerEditRevision.current += 1;
              if (!conversationID) ensureLocalConversationKey();
              const value = event.target.value;
              updateComposerDraftSnapshot({ content: value });
              setContent(value);
            }} onKeyDown={(event) => {
              if (event.key !== 'Enter' || event.shiftKey || event.nativeEvent.isComposing || event.nativeEvent.keyCode === 229) return;
              event.preventDefault();
              event.currentTarget.form?.requestSubmit();
            }} disabled={!composerDraftReady} placeholder="和 Morde 聊聊，或告诉我你想完成什么…" />
            {composerDraftReady && composerAttachments.length > 0 && <div className="assistant-attachment-list" aria-label="待发送附件">
              {composerAttachments.map((item) => {
                const mediaType = assistantFileMediaType(item.file);
                const preview = officePreviews[item.id];
                return <Fragment key={item.id}>
                  <span className="assistant-attachment-chip">
                    {composerAttachmentPreviewURLs[item.id] && <img className="assistant-attachment-preview"
                      src={composerAttachmentPreviewURLs[item.id]} width={32} height={32}
                      alt={`图片预览：${item.displayName ?? item.file.name}`} />}
                    <span title={item.displayName ?? item.file.name}>{item.displayName ?? item.file.name}{item.attachmentID ? ' · 已准备' : item.needsPreparation ? item.preparationCancelled ? ' · 已暂停读取' : ' · 待读取' : ''}</span>
                    {item.needsPreparation && <button type="button" className="button button-small button-secondary"
                      disabled={preparingAttachmentIDsForRender.has(item.id)} onClick={() => void prepareComposerAttachmentItems([item], composerDraftScope, composerDraftID)}>
                      {preparingAttachmentIDsForRender.has(item.id) ? '读取中…' : '继续读取'}
                    </button>}
                    {assistantOfficeAttachmentTypes.has(mediaType) && <button type="button" aria-label={`预览附件 ${item.file.name}`}
                      disabled={preview?.status === 'loading'} style={{ width: 'auto', padding: '0 5px', whiteSpace: 'nowrap' }}
                      onClick={() => void previewOfficeAttachment(item)}>{preview?.status === 'loading' ? '预览中…' : '预览文本'}</button>}
                    <button type="button" aria-label={`移除附件 ${item.file.name}`} onClick={() => {
                      composerEditRevision.current += 1;
                      const snapshot = latestComposerDraft.current;
                      if (snapshot?.identity === composerDraftIdentity) {
                        updateComposerDraftSnapshot({ attachments: snapshot.draft.attachments.filter((candidate) => candidate.id !== item.id) });
                      }
                      setComposerAttachments((current) => current.filter((candidate) => candidate.id !== item.id));
                      setOfficePreviews((current) => {
                        const next = { ...current };
                        delete next[item.id];
                        return next;
                      });
                    }}>×</button>
                  </span>
                  {preview?.status === 'loading' && <span role="status" style={{ flexBasis: '100%' }}>正在提取 {item.file.name} 的文字…</span>}
                  {preview?.status === 'ready' && <pre role="region" aria-label={`文本预览 ${item.file.name}`}
                    style={{ flexBasis: '100%', maxHeight: '12rem', overflow: 'auto', whiteSpace: 'pre-wrap', overflowWrap: 'anywhere', margin: '4px 0', padding: '8px', border: '1px solid #dce5f4', borderRadius: '6px' }}>
                    {preview.text}</pre>}
                </Fragment>;
              })}
            </div>}
            <div className="assistant-composer-footer">
              <div className="assistant-composer-actions">
                <label className="assistant-attach-control" title="添加附件">
                  <MordeIcon name="paperclip" /><span className="sr-only">附件</span>
                  <input type="file" aria-label="添加附件" accept=".txt,.jpg,.jpeg,.png,.docx,.xlsx,.pptx,.pdf,text/plain,image/jpeg,image/png,application/pdf,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.openxmlformats-officedocument.presentationml.presentation"
                    multiple onChange={(event) => { if (!conversationID) ensureLocalConversationKey(); void addComposerFiles(event.currentTarget.files); event.currentTarget.value = ''; }} />
                </label>
              </div>
              <div className="assistant-selectors">
                <label className="assistant-selector assistant-model-selector"><span className="sr-only">AI 模型</span><select aria-label="选择 AI 模型"
                  value={composerDraftReady ? effectiveModelID : ''} onChange={(event) => { composerEditRevision.current += 1; updateComposerDraftSnapshot({ modelID: event.target.value }); setModelID(event.target.value); }} disabled={!composerDraftReady || models.isPending}>
                  <option value="">{readyModels.length > 1 && !chosenModelID ? '请选择模型' : '自动选择模型'}</option>{effectiveModelID && !models.data?.items.some((item) => item.id === effectiveModelID) && <option value={effectiveModelID} disabled>已选择模型，状态待核对</option>}{readyModels.map((item) => <option key={item.id} value={item.id}>{item.name} · {item.model_name}</option>)}
                  {unavailableModels.map((item) => <option key={item.id} value={item.id} disabled>{item.name} · {item.checked_at ? '文字能力未验证或不可用' : '请先检查连接'}</option>)}
                </select></label>
                {unavailableModels.length > 0 && <Link to="/connections">查看模型连接</Link>}
                {(enabledMCPConnectors.length > 0 || unlistedMCPConnectorIDs.length > 0) && <details className="assistant-tool-menu"
                  onToggle={(event) => { if (event.currentTarget.open && mcpConnectors.isError) refreshMCPConnectorsForUse(); }}>
                  <summary><MordeIcon name="sliders" />工具</summary>
                  <fieldset className="assistant-tool-connectors"><legend>工具连接</legend>
                    <div>{enabledMCPConnectors.map((connector) => <label key={connector.id}>
                      <input type="checkbox" checked={composerDraftReady && mcpConnectorIDs.includes(connector.id)} disabled={!composerDraftReady}
                        onChange={(event) => selectMCPConnector(connector.id, event.target.checked)} />
                      <span>{connector.name}</span>
                    </label>)}{unlistedMCPConnectorIDs.map((id, index) => <label key={id}>
                      <input type="checkbox" checked onChange={() => selectMCPConnector(id, false)} />
                      <span>已选工具 {index + 1}（状态待核对）</span>
                    </label>)}</div>
                  </fieldset>
                </details>}
                {mcpConnectors.isError && enabledMCPConnectors.length === 0 && unlistedMCPConnectorIDs.length === 0 &&
                  <button type="button" className="assistant-tool-menu-trigger" disabled={mcpConnectors.isFetching}
                    onClick={refreshMCPConnectorsForUse}><MordeIcon name="sliders" />工具</button>}
              </div>
              <div className="assistant-task-actions" role="group" aria-label="发送操作">
                <AssistantVoiceInput key={composerDraftIdentity ?? 'composer'} compact onTranscript={(transcript) => {
                  composerEditRevision.current += 1;
                  if (!conversationID) ensureLocalConversationKey();
                  const snapshot = latestComposerDraft.current;
                  const current = snapshot?.identity === composerDraftIdentity ? snapshot.draft.content : content;
                  const value = current.trim() ? `${current.trimEnd()} ${transcript}` : transcript;
                  updateComposerDraftSnapshot({ content: value });
                  setContent(value);
                }} />
                {preparingAttachmentCount > 0 && <button type="button" className="button button-secondary" onClick={cancelComposerAttachmentPreparation}>取消读取</button>}
                <button className="button button-primary assistant-send" type="submit" disabled={!canSendConversationMessage || !composerDraftReady || savingMessage || preparingAttachmentCount > 0 || composerAttachments.some((item) => item.needsPreparation) || (!content.trim() && !composerAttachments.length)}>
                  {preparingAttachmentCount > 0 || composerAttachments.some((item) => item.needsPreparation) ? '读取附件…' : savingMessage ? '保存中…' : '发送'}
                  <svg className="assistant-send-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M12 19V5m-5 5 5-5 5 5" /></svg>
                </button>
              </div>
            </div>
          </form>
          <p className="assistant-composer-hint" role={!canSendConversationMessage ? 'status' : undefined}>
            {canSendConversationMessage ? 'Enter 发送 · Shift + Enter 换行' : sendBlockMessage}
          </p>
        </section>
      </div>
      {taskPanelOpen && <aside id="assistant-task-panel" className="assistant-task-panel" aria-label="用户任务与文件侧边栏">
        {(!outletContext || taskPanelTab !== 'tasks') && <header className={'task-panel-heading' + (taskPanelTab === 'tasks' ? ' task-list-heading' : '')}>
          <nav className="task-panel-tabs" aria-label="侧边栏内容">
            <button type="button" aria-pressed={taskPanelTab === 'tasks'} className={taskPanelTab === 'tasks' ? 'is-selected' : ''}
              onClick={() => setTaskPanelTab('tasks')}>任务</button>
            <button type="button" aria-pressed={taskPanelTab === 'files'} className={taskPanelTab === 'files' ? 'is-selected' : ''}
              onClick={() => setTaskPanelTab('files')}>文件</button>
            <button type="button" aria-pressed={taskPanelTab === 'computer'} className={taskPanelTab === 'computer' ? 'is-selected' : ''}
              onClick={() => setTaskPanelTab('computer')}>云端电脑</button>
          </nav>
          <div className="inline-actions" hidden={taskPanelTab === 'tasks' && Boolean(taskDetailTaskID)}>
            {taskPanelTab !== 'computer' && <button type="button" className="icon-button" aria-label="刷新任务与文件侧边栏" onClick={() => {
              void conversationTasks.refetch();
              void recentConversationTasks.refetch();
              void accountTasks.refetch();
              void waitingAccountTasks.refetch();
              void client.invalidateQueries({ queryKey: ['task'] });
              if (taskPanelTab === 'files' && conversationID === mainConversationID) {
                void client.invalidateQueries({ queryKey: ['my-agent-workspace'] });
                void client.invalidateQueries({ queryKey: ['agent-workspace-entries'] });
              }
            }}><MordeIcon name="refresh" /></button>}
            <button type="button" className="icon-button" aria-label="关闭侧边栏" onClick={closeTaskPanel}><MordeIcon name="cross" /></button>
          </div>
        </header>}
        {conversationContentAccessRevoked && taskPanelTab === 'files' && <div className="loading-card" role="alert">
          当前会话内容暂不可访问。<button type="button" className="button button-small button-secondary" onClick={() => void messages.refetch()}>重试</button>
        </div>}
        {taskPanelTab === 'tasks' && taskDetailTaskID && <div className="task-panel-detail task-panel-list" ref={taskPanelDetail}
          onKeyDown={event => {
            if (event.key === 'Escape' && !event.defaultPrevented) {
              event.stopPropagation();
              backFromTaskWork();
            }
          }}>
          <div className="task-panel-detail-nav">
            <button type="button" className="task-work-back" autoFocus onClick={backFromTaskWork}><MordeIcon name="back" />
              {selectedTaskActivityRecord || taskDetailStepID ? '返回工作项' : '返回任务列表'}</button>
            <button type="button" className="icon-button" aria-label="关闭侧边栏" onClick={closeTaskPanel}><MordeIcon name="cross" /></button>
          </div>
          {isResourceNoLongerAccessible(selectedTaskQuery?.error) ? <p className="muted" role="status">任务不可访问或已删除。</p>
            : selectedTaskQuery?.isError && !isTransientNetworkError(selectedTaskQuery.error) ? <FloatingError className="error-inline task-detail-load-error" role="alert">任务工作项暂不可用。
              <button type="button" className="button button-small button-secondary" onClick={() => void selectedTaskQuery.refetch()}>重试</button></FloatingError>
              : selectedTaskSummary ? renderTaskWork(selectedTaskSummary)
              : selectedTaskQuery?.isPending || selectedTaskQuery?.isError ? <p className="muted" role="status">正在读取工作项…</p>
                : <p className="muted" role="status">此任务已不在当前可见列表中，请刷新任务动态。</p>}
        </div>}
        {taskPanelTab === 'tasks' && <div className="task-panel-list task-panel-task-list" ref={taskPanelList}
          onScroll={rememberTaskListPosition} hidden={Boolean(taskDetailTaskID)}>
          {capabilities.isPending && <p className="muted" role="status">正在确认账号与服务身份…</p>}
          {accountTasks.isPending && !accountTasks.data && <p className="muted" role="status">正在读取用户任务…</p>}
          {accountTasks.isError && !isTransientNetworkError(accountTasks.error) && <FloatingError className="error-inline" role="alert">用户任务暂不可用：{errorDetails(accountTasks.error).message}
            <button type="button" className="button button-small button-secondary" onClick={() => void accountTasks.refetch()}>重试</button></FloatingError>}
          {taskProgressReadError && !taskProgressNetworkReadError && <FloatingError className="error-inline" role="alert">
            部分任务进展暂不可用，显示最近一次已确认状态。<button type="button" className="button button-small button-secondary"
              onClick={() => void client.invalidateQueries({ queryKey: ['task'] })}>重试</button></FloatingError>}
          {accountTasks.isSuccess && !visibleTaskPanelTasks.length && <p className="muted">当前账号还没有任务。</p>}
          {visibleTaskPanelTasks.length > 0 && <div className="task-panel-cards">{visibleTaskPanelTasks.map(renderTaskSummary)}</div>}
          {visibleTaskPanelTasks.length < taskPanelTasks.length && <button type="button" className="task-panel-load-more"
            onClick={() => { rememberTaskListPosition(); setVisibleTaskPanelCount((count) => Math.min(taskPanelTasks.length, Math.max(count, visibleTaskPanelTasks.length) + 5)); }}>
            更多任务 <span aria-hidden="true">↓</span>
          </button>}
        </div>}
        {!conversationContentAccessRevoked && taskPanelTab === 'files' && <div className="task-panel-list task-panel-files">
          <Link className="button button-secondary button-small" to="/hosts?sync=1">管理本机项目</Link>
          {conversationID === mainConversationID && <AgentWorkspaceBrowser active={taskPanelOpen && taskPanelTab === 'files'} />}
          {tasks.filter((item) => item.workspace_id).map((item) => <details className="task-file-candidate" key={item.id}>
            <summary>查看任务改动：{taskActivityTitle(item.objective, item.display_title)}</summary>
            <TaskCandidateWorkspaceReview task={item} actorID={user?.id ?? ''} />
          </details>)}
          {messages.hasNextPage && <button type="button" className="button button-small button-secondary" disabled={messages.isFetchingNextPage}
            onClick={() => void loadOlderMessages()}>{messages.isFetchingNextPage ? '正在加载更早消息…' : '加载更早消息中的附件'}</button>}
          {!conversationFiles.length ? <p className="muted">此会话还没有附件或任务成果。</p> : <ScreenPagination items={conversationFiles}
            getKey={(item) => item.key} estimatedItemHeight={72} height="100%" ariaLabel="当前会话文件分页"
            renderItem={(item) => item.kind === 'attachment'
              ? <article className="task-file-card" key={item.key}>
                <strong>消息附件 {item.index}</strong><small>{formatDate(item.createdAt)}</small>
                <a href={`/api/personal-data/attachments/${encodeURIComponent(item.attachmentID)}`} download
                  aria-label={`下载消息附件 ${item.index}`}>下载附件 <span aria-hidden="true">↓</span></a>
              </article>
              : <article className="task-file-card" key={item.key}>
                <strong>{item.artifact.label || '任务成果'}</strong>
                <small>{item.taskTitle} · {item.revisionLabel} · {item.artifact.path} · {item.artifact.media_type} · {formatBytes(item.artifact.size_bytes!)}</small>
                <a href={portalApi.taskArtifactContentURL(item.taskID, item.artifact.id)} download
                  aria-label={`下载任务成果 ${item.artifact.label}`}>下载成果 ↓</a>
                <button type="button" className="button button-small button-secondary" onClick={() => {
                  setTaskPanelTab('tasks');
                  setTaskDetailActivityRecord(null);
                  setTaskDetailStepID(null);
                  setTaskDetailTaskID(item.taskID);
                }}>查看任务工作项</button>
              </article>} />}
        </div>}
        <section className="task-panel-list task-panel-computer" aria-label="当前会话云端电脑" hidden={taskPanelTab !== 'computer'}>
          <div ref={computerFrameBounds} className={`computer-panel-frame${computerViewportConnectionError ? ' is-connection-error' : ''}`}
            data-remote-desktop={computerSession?.remoteDesktop ?? 'connecting'}>
            {computerSession && !computerSession.native && computerSession.status !== 'error' &&
              <iframe key={computerSession.nonce} ref={computerFrame} name={`morde-cloud-${computerSession.nonce}`} title="当前会话云端电脑工作台"
                src="about:blank" allow="fullscreen" onError={() => setComputerEmbed((current) => current?.nonce === computerSession.nonce
                  ? { ...current, status: 'error', error: '工作台页面加载失败。' } : current)} />}
            {computerViewportMessage && <div className={`computer-panel-message${computerViewportConnectionError ? ' is-error' : ''}`}
              role={computerViewportConnectionError ? 'alert' : 'status'} aria-live="polite">
              {computerConnecting && <span className="computer-panel-spinner" aria-hidden="true" />}
              <span>{computerViewportMessage}</span>
            </div>}
          </div>
          <div className="computer-panel-dock">
            <div className="computer-panel-actions" role="group" aria-label="云端电脑功能">
              {computerQuickActions.map((action) => {
                const ticketTarget = action.target === 'files' && !selectedComputerTargets.includes('files') && selectedComputerTargets.includes('workspace')
                  ? 'workspace' : action.target;
                const allowed = selectedComputerTargets.includes(ticketTarget);
                const disabled = !conversationID || !selectedComputerHost || selectedComputerHost.state !== 'running' || !allowed ||
                  !computerControlHeldByMe || !computerWorkbenchReady || computerSession?.controlLocked !== false || computerConnecting;
                const reason = !conversationID ? '发送一条消息后连接当前会话'
                  : !selectedComputerHost ? '尚未配置默认云端电脑'
                    : selectedComputerHost.state !== 'running' ? '云端电脑当前不可用'
                      : !allowed ? '此功能未获授权'
                        : !computerControlHeldByMe ? '接管电脑后可使用'
                          : !computerWorkbenchReady ? '工作台尚未就绪'
                            : computerSession?.controlLocked !== false ? '工作台输入仍处于锁定状态' : action.label;
                const selected = (computerSession?.activeTarget ?? 'browser') === action.target || action.target === 'files' && computerSession?.activeTarget === 'files';
                return <button key={action.icon} type="button" className={`computer-panel-action computer-panel-action-${action.icon}${selected ? ' is-active' : ''}`}
                  aria-label={action.label} aria-pressed={selected} title={reason} disabled={disabled}
                  onClick={() => void selectComputerTarget(action.target)}>
                  <ComputerActionIcon icon={action.icon} /><span>{action.label}</span>
                </button>;
              })}
            </div>
            {selectedComputerHost ? <HostControlPanel host={selectedComputerHost}
              canControl={selectedComputerHost.owned || selectedComputerHost.permissions.includes('desktop:control')}
              canReleaseAnyLease={selectedComputerHost.owned} compact actionReady={computerWorkbenchReady}
              onBeforeAction={prepareComputerControlAction} /> : <section className="host-control host-control-compact computer-panel-control"
                aria-label="云端电脑控制"><button type="button" className="button button-primary" disabled
                  title={preferredHostID && hosts.isPending ? '正在确认云端电脑' : '尚未配置默认云端电脑'}>
                {preferredHostID && hosts.isPending ? '正在确认控制权…' : '接管控制权'}
              </button></section>}
          </div>
        </section>
      </aside>}
    </div>
    {enableExecutionConfirmationOpen && execution.data && user?.id === execution.data.owner_id && execution.data.state === 'disabled' && <ConfirmDialog
      title="启用云端任务"
      description="启用后，Morde 可在你已有授权范围内运行云端任务和工具；审批与授权规则保持不变。普通文字对话现在也可继续使用。"
      confirmLabel="确认启用" busy={enableExecution.isPending} onClose={() => setEnableExecutionConfirmationOpen(false)} onConfirm={confirmExecutionEnable}>
      {enableExecution.isError && <p role="alert">{errorDetails(enableExecution.error).message}。确认结果不明时会先核对服务端状态。</p>}
    </ConfirmDialog>}
    {unknownRetryConfirmation && conversationMessageItems.some((message) => message.id === unknownRetryConfirmation.messageID)
      && <ConfirmDialog title="上一次模型调用结果未知"
        description="上一次个人模型调用没有确定结果。继续会创建新的独立尝试，可能产生重复调用；服务端不会重复派发旧调用。请确认后继续。"
        confirmLabel="确认后重试" busy={retryConversationMessageProcessing.isPending}
        onClose={() => setUnknownRetryConfirmation(null)}
        onConfirm={() => {
          const confirmation = unknownRetryConfirmation;
          setUnknownRetryConfirmation(null);
          retryConversationMessageProcessing.mutate({ messageID: confirmation.messageID, confirmedWarning: confirmation.warning });
        }} />}
    {conversationForkConfirmation && forkDialogScope && <ConfirmDialog title="从所选消息版本创建分支"
      description="新分支会复制截至所选消息版本的稳定文字历史。附件、审批、等待和正在执行的任务不会复制；原会话及其任务保持不变。"
      confirmLabel={forkDialogIsRetry ? '核对并重试' : '创建分支'}
      busy={conversationForkInFlightScope === forkDialogScope}
      onClose={() => {
        if (conversationForkInFlightScope === forkDialogScope) return;
        setConversationForkConfirmation(null);
        setConversationForkError(null);
      }}
      onConfirm={() => void submitConversationFork()}>
      {conversationForkError && <p role="alert">{conversationForkError}</p>}
    </ConfirmDialog>}
  </section>;
}
