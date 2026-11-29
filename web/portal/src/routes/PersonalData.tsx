import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useLocation } from 'react-router';
import { newIdempotencyKey, portalApi } from '../app/api';
import { isTransientNetworkError } from '../api/errors';
import { useAuth } from '../app/auth';
import { useToast } from '../app/toast';
import { useNetworkReadNotice } from '../app/use-network-read-notice';
import { ScreenPagination } from '../components/ScreenPagination';
import './PersonalData.css';
import { ideasFromFeedPreferences, personalIdeas } from '../data/ideas';
import {
  PersonalDataStore,
  personalObjectKey,
  sha256Hex,
  synchronizePersonalData,
  type PersonalDataAPI,
  type PersonalDataState,
  type PersonalMemoryRevision,
  type PersonalObject,
  type PersonalObjectBody,
  type PersonalObjectType,
} from './personal-data-store';
import { FloatingError, FloatingNotice } from '../components/FloatingError';

type Section = 'profile' | 'soul' | 'memory' | 'feed' | 'ideas' | 'library' | 'preferences';
type ProfileBody = { name: string; avatar: 'dragon' | 'emoji'; emoji?: string; color?: string; description?: string; style?: string };
type SoulBody = { name: string; emoji?: string; style?: string; lang?: string; content: string };
type MemoryBody = { content: string; category?: string };
type RuleCandidateBody = {
  scope: 'personal'; status: 'candidate' | 'validated' | 'active';
  source_memory_id: string; source_memory_revision: number;
};
type SkillCandidateBody = {
  scope: 'personal'; status: 'candidate' | 'validated' | 'active';
  name: string; description: string; content: string;
};
type FeedPostBody = { title: string; type: string; emoji?: string; created_at?: string; liked?: boolean; body: string };
type LibraryBody = { name: string; kind: 'artifact' | 'media'; mime?: string; size_bytes?: number; attachment_id?: string };
type GoalStepBody = { id?: unknown; title?: unknown; status?: unknown };
type GoalSuggestionBody = { title?: unknown; status?: unknown; steps?: unknown };
type GoalSuggestion = { id: string; title: string; stepLabel: string; stepTitle: string; prompt: string };

const sections: Array<{ id: Section; title: string }> = [
  { id: 'profile', title: '个人资料' }, { id: 'soul', title: 'AI 个性' }, { id: 'memory', title: '记忆' }, { id: 'feed', title: '动态' },
  { id: 'ideas', title: '灵感' }, { id: 'library', title: '资源库' }, { id: 'preferences', title: '偏好' },
];

function personalAPIFor(serviceInstanceID: string | undefined, actorID: string | undefined): PersonalDataAPI {
  const base = portalApi as unknown as PersonalDataAPI;
  if (!serviceInstanceID || !actorID) return base;
  return {
    ...base,
    replacePersonalObject: (type, id, baseRevision, body, key) => portalApi.replacePersonalObject(
      type as Parameters<typeof portalApi.replacePersonalObject>[0], id, baseRevision,
      body as Parameters<typeof portalApi.replacePersonalObject>[3], key, actorID, serviceInstanceID,
    ),
    deletePersonalObject: (type, id, baseRevision, key) => portalApi.deletePersonalObject(
      type as Parameters<typeof portalApi.deletePersonalObject>[0], id, baseRevision, key, serviceInstanceID, actorID,
    ),
    createPersonalAttachmentUpload: (body, key) => portalApi.createPersonalAttachmentUpload(
      body as Parameters<typeof portalApi.createPersonalAttachmentUpload>[0], key, serviceInstanceID, actorID,
    ),
    putPersonalAttachmentChunk: (uploadID, sequence, body, sha256) => portalApi.putPersonalAttachmentChunk(
      uploadID, sequence, body, sha256, serviceInstanceID, actorID,
    ),
    commitPersonalAttachment: (uploadID, key) => portalApi.commitPersonalAttachment(uploadID, key, serviceInstanceID, actorID),
    cancelPersonalAttachmentUpload: (uploadID) => portalApi.cancelPersonalAttachmentUpload(uploadID, serviceInstanceID, actorID),
  };
}

function objectsWithDrafts(state: PersonalDataState): PersonalObject[] {
  const objects = new Map(Object.entries(state.objects));
  for (const mutation of [...state.outbox].sort((left, right) => left.createdAt - right.createdAt)) {
    const key = personalObjectKey(mutation.objectType, mutation.objectID);
    if (mutation.operation === 'delete') objects.delete(key);
    else if (mutation.body) objects.set(key, {
      object_type: mutation.objectType, object_id: mutation.objectID,
      revision: mutation.baseRevision, body: mutation.body,
    });
  }
  return [...objects.values()];
}

function objectOf<T extends PersonalObjectBody>(objects: PersonalObject[], type: PersonalObjectType, id: string): (PersonalObject & { body: T }) | undefined {
  return objects.find((item) => item.object_type === type && item.object_id === id) as (PersonalObject & { body: T }) | undefined;
}

function goalSuggestionsFrom(objects: PersonalObject[]): GoalSuggestion[] {
  return objects.flatMap((item) => {
    if (item.object_type !== 'goal') return [];
    const body = item.body as GoalSuggestionBody;
    if (body.status !== 'active' || typeof body.title !== 'string' || !Array.isArray(body.steps)) return [];
    const steps = body.steps as GoalStepBody[];
    const step = steps.find((candidate) => candidate.status === 'blocked' &&
      typeof candidate.title === 'string' && candidate.title.trim()) ??
      steps.find((candidate) => candidate.status === 'in_progress' && typeof candidate.title === 'string' && candidate.title.trim()) ??
      steps.find((candidate) => candidate.status === 'pending' &&
      typeof candidate.title === 'string' && candidate.title.trim());
    if (!step || typeof step.title !== 'string') return [];
    const title = body.title.trim();
    const stepTitle = step.title.trim();
    if (!title || !stepTitle) return [];
    const stepLabel = step.status === 'blocked' ? '受阻步骤' : '当前步骤';
    return [{
      id: item.object_id,
      title,
      stepLabel,
      stepTitle,
      prompt: step.status === 'blocked'
        ? `请根据我的目标“${title}”帮我处理受阻步骤“${stepTitle}”。先检查已有记录并提出可行的解决办法；涉及修改、发送或其他需要确认的操作时，先向我说明并等待确认。`
        : `请根据我的目标“${title}”继续推进当前步骤“${stepTitle}”。先结合已有记录和可用工具给出下一步；涉及修改、发送或其他需要确认的操作时，先向我说明并等待确认。`,
    }];
  }).slice(0, 5);
}

function profileFrom(value: PersonalObject | undefined, fallbackName: string): ProfileBody {
  const body = value?.body;
  return {
    name: typeof body?.name === 'string' ? body.name : fallbackName,
    avatar: body?.avatar === 'emoji' ? 'emoji' : 'dragon',
    emoji: typeof body?.emoji === 'string' ? body.emoji : '',
    color: typeof body?.color === 'string' ? body.color : '#E8B85A',
    description: typeof body?.description === 'string' ? body.description : '',
    style: typeof body?.style === 'string' ? body.style : '',
  };
}

function randomMemoryID(existing: Set<string>): string {
  let candidate: string;
  do {
    const bytes = new Uint8Array(4);
    globalThis.crypto.getRandomValues(bytes);
    candidate = `m_${[...bytes].map((byte) => byte.toString(16).padStart(2, '0')).join('')}`;
  } while (existing.has(candidate));
  return candidate;
}

function randomRuleCandidateID(existing: Set<string>): string {
  let candidate: string;
  do {
    const bytes = new Uint8Array(4);
    globalThis.crypto.getRandomValues(bytes);
    candidate = `r_${[...bytes].map((byte) => byte.toString(16).padStart(2, '0')).join('')}`;
  } while (existing.has(candidate));
  return candidate;
}

function randomSkillCandidateID(existing: Set<string>): string {
  let candidate: string;
  do {
    const bytes = new Uint8Array(4);
    globalThis.crypto.getRandomValues(bytes);
    candidate = `sk_${[...bytes].map((byte) => byte.toString(16).padStart(2, '0')).join('')}`;
  } while (existing.has(candidate));
  return candidate;
}

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}

function asString(value: unknown): string {
  return typeof value === 'string' ? value : '';
}

function downloadBlob(blob: Blob, name: string): void {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = name;
  anchor.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 0);
}

export function PersonalData() {
  const { user } = useAuth();
  const { notify } = useToast();
  const location = useLocation();
  const userID = user?.id;
  const capabilities = useQuery({ queryKey: ['service-capabilities'], queryFn: portalApi.capabilities });
  useNetworkReadNotice([{ failed: capabilities.isError, error: capabilities.error, retry: () => capabilities.refetch() }], '网络异常，服务状态暂时无法读取。');
  const serviceInstanceID = capabilities.data?.service_instance_id;
  const personalAPI = useMemo(() => personalAPIFor(serviceInstanceID, userID), [serviceInstanceID, userID]);
  const store = useMemo(() => userID ? new PersonalDataStore(userID, window.location.origin, undefined, serviceInstanceID) : null, [userID, serviceInstanceID]);
  const storeScope = store?.scope;
  const activeScopeRef = useRef(storeScope);
  useLayoutEffect(() => { activeScopeRef.current = storeScope; }, [storeScope]);
  const [scopedState, setScopedState] = useState<{ scope: string; value: PersonalDataState } | null>(null);
  const state = scopedState && scopedState.scope === storeScope ? scopedState.value : null;
  const [scopedOtherInstanceDrafts, setScopedOtherInstanceDrafts] = useState<{
    scope: string; value: Array<{ scope: string; serviceInstanceID: string | null; state: PersonalDataState }>;
  } | null>(null);
  const otherInstanceDrafts = scopedOtherInstanceDrafts && scopedOtherInstanceDrafts.scope === storeScope ? scopedOtherInstanceDrafts.value : [];
  const requestedSection = new URLSearchParams(location.search).get('section');
  const activeSection: Section = sections.some((section) => section.id === requestedSection) ? requestedSection as Section : 'profile';
  const [scopedLocalError, setScopedLocalError] = useState<{ scope: string; value: string } | null>(null);
  const localError = scopedLocalError && scopedLocalError.scope === storeScope ? scopedLocalError.value : null;
  const [actionError, setActionError] = useState<string | null>(null);
  const [confirmOldDelete, setConfirmOldDelete] = useState<string | null>(null);
  const [syncingScopes, setSyncingScopes] = useState<ReadonlySet<string>>(() => new Set());
  const syncingScopesRef = useRef(new Set<string>());
  const requestedSyncScopesRef = useRef(new Set<string>());
  const syncCallbacksRef = useRef(new Map<string, () => void>());
  const syncing = storeScope ? syncingScopes.has(storeScope) : false;
  const [scopedQuota, setScopedQuota] = useState<{
    scope: string; value: { used_bytes: number; remaining_bytes: number; quota_bytes: number; max_attachment_bytes: number };
  } | null>(null);
  const quota = scopedQuota && scopedQuota.scope === storeScope ? scopedQuota.value : null;
  const [scopedQuotaError, setScopedQuotaError] = useState<{ scope: string; value: string } | null>(null);
  const quotaError = scopedQuotaError && scopedQuotaError.scope === storeScope ? scopedQuotaError.value : null;
  const [memoryDraft, setMemoryDraft] = useState<{ scope: string; content: string; category: string } | null>(null);
  const [scopedRuleDraft, setRuleDraft] = useState<{ scope: string; memoryID: string; revision: number } | null>(null);
  const currentMemoryDraft = memoryDraft?.scope === storeScope ? memoryDraft : null;
  const ruleDraft = scopedRuleDraft?.scope === storeScope ? scopedRuleDraft : null;
  const ruleDraftSource = ruleDraft ? state?.objects[personalObjectKey('memory', ruleDraft.memoryID)] : undefined;
  const ruleDraftSourceCurrent = Boolean(ruleDraft && ruleDraftSource?.revision === ruleDraft.revision);
  const [skillName, setSkillName] = useState('');
  const [skillDescription, setSkillDescription] = useState('');
  const [skillContent, setSkillContent] = useState('');
  const [feedTitle, setFeedTitle] = useState('');
  const [feedBody, setFeedBody] = useState('');
  const [libraryKind, setLibraryKind] = useState<'artifact' | 'media'>('artifact');
  const refreshOtherInstanceDrafts = useCallback(async () => {
    if (!store) return;
    if (!serviceInstanceID) {
      if (activeScopeRef.current === store.scope) setScopedOtherInstanceDrafts({ scope: store.scope, value: [] });
      return;
    }
    try {
      await store.quarantineOtherInstanceDrafts();
      const drafts = await store.otherInstanceDraftScopes();
      if (activeScopeRef.current === store.scope) setScopedOtherInstanceDrafts({ scope: store.scope, value: drafts });
    } catch (error) {
      if (activeScopeRef.current === store.scope) setActionError(error instanceof Error ? error.message : '无法读取其他服务实例保留的草稿。');
    }
  }, [store, serviceInstanceID]);

  const refreshLocal = useCallback(async () => {
    if (!store) return;
    try {
      const next = await store.read();
      if (activeScopeRef.current !== store.scope) return;
      setScopedState({ scope: store.scope, value: next });
      setScopedLocalError(null);
      await refreshOtherInstanceDrafts();
    } catch (error) {
      if (activeScopeRef.current === store.scope) setScopedLocalError({ scope: store.scope, value: error instanceof Error ? error.message : '无法读取本地个人数据。' });
    }
  }, [store, refreshOtherInstanceDrafts]);

  const sync = useCallback(async () => {
    if (!store || !serviceInstanceID) return;
    const scope = store.scope;
    if (activeScopeRef.current !== scope) return;
    if (syncingScopesRef.current.has(scope)) {
      requestedSyncScopesRef.current.add(scope);
      return;
    }
    syncingScopesRef.current.add(scope);
    setSyncingScopes(new Set(syncingScopesRef.current));
    try {
      await synchronizePersonalData(store, personalAPI, () => activeScopeRef.current === scope);
      if (activeScopeRef.current === scope && (typeof navigator === 'undefined' || navigator.onLine)) {
        try {
          const result = await personalAPI.personalDataQuota();
          if (activeScopeRef.current === scope) {
            setScopedQuota({ scope, value: { used_bytes: result.used_bytes, remaining_bytes: result.remaining_bytes, quota_bytes: result.quota_bytes, max_attachment_bytes: result.max_attachment_bytes } });
            setScopedQuotaError(null);
          }
        } catch (error) {
          if (activeScopeRef.current === scope) setScopedQuotaError({ scope, value: error instanceof Error ? error.message : '无法读取附件空间。' });
        }
      }
    } finally {
      syncingScopesRef.current.delete(scope);
      setSyncingScopes(new Set(syncingScopesRef.current));
      await refreshLocal();
      if (requestedSyncScopesRef.current.delete(scope)) {
        const queuedSync = syncCallbacksRef.current.get(scope);
        if (queuedSync) void queuedSync();
      }
    }
  }, [store, refreshLocal, personalAPI, serviceInstanceID]);

  useEffect(() => {
    if (!store) return undefined;
    const callbacks = syncCallbacksRef.current;
    callbacks.set(store.scope, sync);
    return () => {
      if (callbacks.get(store.scope) === sync) callbacks.delete(store.scope);
    };
  }, [store, sync]);

  useEffect(() => {
    if (!store) return undefined;
    let alive = true;
    const unsubscribeStore = store.subscribe((next) => {
      if (alive && activeScopeRef.current === store.scope) setScopedState({ scope: store.scope, value: next });
    });
    const onOnline = () => { void sync(); };
    window.addEventListener('online', onOnline);
    void store.read().then((next) => {
      if (!alive || activeScopeRef.current !== store.scope) return;
      setScopedState({ scope: store.scope, value: next });
      setScopedLocalError(null);
      void refreshOtherInstanceDrafts().finally(() => { if (alive) void sync(); });
    }).catch((error: unknown) => {
      if (alive && activeScopeRef.current === store.scope) setScopedLocalError({ scope: store.scope, value: error instanceof Error ? error.message : '无法读取本地个人数据。' });
    });
    return () => {
      alive = false;
      unsubscribeStore();
      window.removeEventListener('online', onOnline);
    };
  }, [store, sync, refreshOtherInstanceDrafts]);

  const allObjects = useMemo(() => state ? objectsWithDrafts(state) : [], [state]);
  const goalSuggestions = useMemo(() => goalSuggestionsFrom(allObjects), [allObjects]);
  const profileObject = objectOf<ProfileBody>(allObjects, 'profile', 'default');
  const soulObject = objectOf<SoulBody>(allObjects, 'soul', 'default');
  const memoryObjects = allObjects.filter((item) => item.object_type === 'memory');
  const ruleCandidateObjects = allObjects.filter((item) => item.object_type === 'rule_candidate');
  const skillCandidateObjects = allObjects.filter((item) => item.object_type === 'skill_candidate');
  // Show the confirmed server value, not an offline draft, for this consent.
  const memorySetting = state?.objects[personalObjectKey('skill_setting', 'builtin_memory')];
  const memoryEnabled = memorySetting ? memorySetting.body.enabled === true : state?.snapshotComplete === true;
  const memorySettingPending = state?.outbox.some((item) => item.objectType === 'skill_setting' && item.objectID === 'builtin_memory' && !item.resolutionQueued) ?? false;
  const ideasSetting = state?.objects[personalObjectKey('skill_setting', 'builtin_ideas')];
  const ideasEnabled = ideasSetting ? ideasSetting.body.enabled === true : state?.snapshotComplete === true;
  const ideasSettingPending = state?.outbox.some((item) => item.objectType === 'skill_setting' && item.objectID === 'builtin_ideas' && !item.resolutionQueued) ?? false;
  const goalFollowupsSetting = state?.objects[personalObjectKey('skill_setting', 'builtin_goal_followups')];
  const goalFollowupsEnabled = goalFollowupsSetting?.body.enabled === true;
  const goalFollowupsSettingPending = state?.outbox.some((item) => item.objectType === 'skill_setting' && item.objectID === 'builtin_goal_followups' && !item.resolutionQueued) ?? false;
  const feedObjects = allObjects.filter((item) => item.object_type === 'feed_post').sort((a, b) => asString(b.body.created_at).localeCompare(asString(a.body.created_at)));
  const ideaMarks = useMemo(() => new Map(allObjects.filter((item) => item.object_type === 'idea_mark').map((item) => [item.object_id, asString(item.body.state)])), [allObjects]);
  const libraryObjects = allObjects.filter((item) => item.object_type === 'library_item');
  const feedPreference = objectOf<{ content: string }>(allObjects, 'feed_preferences', 'default');
  const preferenceIdeas = useMemo(() => ideasFromFeedPreferences(feedPreference?.body.content ?? ''), [feedPreference?.body.content]);
  const ideaCards = useMemo(() => [
    ...(ideasEnabled ? preferenceIdeas.map((idea) => ({
      id: `preference-${idea.id}`, kind: 'preference' as const, title: idea.title, emoji: idea.emoji,
      body: idea.body, source: '来自你保存的动态偏好', prompt: idea.prompt, ideaID: idea.id,
    })) : []),
    ...(ideasEnabled ? goalSuggestions.map((idea) => ({
      id: `goal-${idea.id}`, kind: 'goal' as const, title: idea.title, emoji: '🎯',
      body: `${idea.stepLabel}：${idea.stepTitle}`, source: '来自你的目标进度', prompt: idea.prompt, ideaID: `goal-${idea.id}`,
    })) : []),
    ...personalIdeas.flatMap((group) => group.ideas.map((idea) => ({
      id: idea.id, kind: 'curated' as const, title: idea.title, emoji: idea.emoji,
      body: idea.body, source: ideaMarks.get(idea.id) === 'saved' ? '已收藏' : ideaMarks.get(idea.id) === 'dismissed' ? '已忽略' : group.title,
      prompt: idea.prompt, ideaID: idea.id, mark: ideaMarks.get(idea.id),
    }))),
  ], [ideasEnabled, preferenceIdeas, goalSuggestions, ideaMarks]);
  const conflicts = useMemo(() => state?.outbox.filter((item) => item.status === 'conflict' && !item.resolutionQueued) ?? [], [state?.outbox]);
  const archivedConflicts = useMemo(() => state?.outbox.filter((item) => item.status === 'conflict' && item.resolutionQueued) ?? [], [state?.outbox]);
  const pendingCount = (state?.outbox.filter((item) => item.status === 'pending').length ?? 0) + (state?.attachments.filter((item) => item.status === 'pending').length ?? 0);
  const remoteLoading = Boolean(state && !state.snapshotComplete && !state.syncError && (typeof navigator === 'undefined' || navigator.onLine));

  const saveObject = useCallback(async (type: PersonalObjectType, id: string, body: PersonalObjectBody): Promise<boolean> => {
    if (!store) return false;
    setActionError(null);
    try {
      const conflict = conflicts.find((entry) => entry.objectType === type && entry.objectID === id);
      if (conflict) await store.rebaseDraft(conflict.id, body);
      else await store.queueReplace(type, id, body);
      void sync();
      return true;
    } catch (error) {
      setActionError(error instanceof Error ? error.message : '无法保存个人数据。');
      return false;
    }
  }, [store, conflicts, sync]);

  const deleteObject = useCallback(async (type: PersonalObjectType, id: string) => {
    if (!store) return;
    setActionError(null);
    try {
      await store.queueDelete(type, id);
      void sync();
    } catch (error) {
      setActionError(error instanceof Error ? error.message : '无法删除个人数据。');
    }
  }, [store, sync]);

  const updateMemoryDraft = (field: 'content' | 'category', value: string) => {
    if (!storeScope || activeScopeRef.current !== storeScope) return;
    setMemoryDraft((previous) => ({
      ...(previous?.scope === storeScope ? previous : { scope: storeScope, content: '', category: '' }),
      [field]: value,
    }));
  };

  const addMemory = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!currentMemoryDraft || activeScopeRef.current !== currentMemoryDraft.scope) return;
    const content = currentMemoryDraft.content.trim();
    const category = currentMemoryDraft.category.trim();
    if (!content) return;
    const ids = new Set(memoryObjects.map((item) => item.object_id));
    const id = randomMemoryID(ids);
    const saved = await saveObject('memory', id, { content, ...(category ? { category } : {}) });
    if (saved) setMemoryDraft((current) => current === currentMemoryDraft ? null : current);
  };

  const saveRuleCandidate = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!ruleDraft || !store || activeScopeRef.current !== ruleDraft.scope) return;
    if (!ruleDraftSourceCurrent) {
      setActionError('来源记忆已变化；请从当前版本重新提议规则。');
      setRuleDraft(null);
      return;
    }
    const id = randomRuleCandidateID(new Set(ruleCandidateObjects.map((item) => item.object_id)));
    const saved = await saveObject('rule_candidate', id, {
      scope: 'personal', status: 'candidate',
      source_memory_id: ruleDraft.memoryID, source_memory_revision: ruleDraft.revision,
    });
    if (saved) setRuleDraft((current) => current === ruleDraft ? null : current);
  };

  const activateRuleCandidate = (item: PersonalObject) => {
    const body = item.body as RuleCandidateBody;
    if (body.status !== 'validated') {
      setActionError('请先完成来源版本校验，再单独确认启用。');
      return;
    }
    const source = state?.objects[personalObjectKey('memory', body.source_memory_id)];
    if (!source || source.revision !== body.source_memory_revision) {
      setActionError('来源记忆已变化；此候选不会生效，请从当前记忆重新提议。');
      return;
    }
    if (!window.confirm('启用后，Morde 会把这条规则作为个人对话中的常驻指引，在你的请求和现有权限范围内遵循；它不会授予工具权限、跳过审批或增加预算。确定启用吗？')) return;
    void saveObject('rule_candidate', item.object_id, { ...body, status: 'active' });
  };

  const validateRuleCandidate = (item: PersonalObject) => {
    const body = item.body as RuleCandidateBody;
    const source = state?.objects[personalObjectKey('memory', body.source_memory_id)];
    if (!source || source.revision !== body.source_memory_revision) {
      setActionError('来源记忆已变化；请从当前版本重新提议规则。');
      return;
    }
    if (window.confirm('服务端会在保存验证状态的同一事务中复核来源记忆仍是指定版本。之后仍需单独确认启用。继续吗？')) {
      void saveObject('rule_candidate', item.object_id, { ...body, status: 'validated' });
    }
  };

  const deleteRuleCandidate = (item: PersonalObject) => {
    if (window.confirm('删除此规则候选后，Morde 将不再在个人对话中使用它。确定删除吗？')) {
      void deleteObject('rule_candidate', item.object_id);
    }
  };

  const addSkillCandidate = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const name = skillName.trim();
    const description = skillDescription.trim();
    const content = skillContent.trim();
    if (!name || !description || !content) return;
    const id = randomSkillCandidateID(new Set(skillCandidateObjects.map((item) => item.object_id)));
    const saved = await saveObject('skill_candidate', id, {
      scope: 'personal', status: 'candidate', name, description, content,
    });
    if (saved) {
      setSkillName('');
      setSkillDescription('');
      setSkillContent('');
    }
  };

  const validateSkillCandidate = (item: PersonalObject) => {
    const body = item.body as SkillCandidateBody;
    if (window.confirm('服务端会检查候选字段、文本大小和格式。通过只表示结构有效，不代表工作流已经实测。继续校验吗？')) {
      void saveObject('skill_candidate', item.object_id, { ...body, status: 'validated' });
    }
  };

  const activateSkillCandidate = (item: PersonalObject) => {
    const body = item.body as SkillCandidateBody;
    if (window.confirm('启用后，Morde 可在你的个人对话中按需读取此工作流。它只提供文字指引，不会授予工具权限、跳过审批或增加预算；你可以随时撤销。确认启用吗？')) {
      void saveObject('skill_candidate', item.object_id, { ...body, status: 'active' });
    }
  };

  const revokeSkillCandidate = (item: PersonalObject) => {
    if (window.confirm('撤销后，新的 Skill 读取会立即被拒绝。已完成的读取保留其任务审计记录。确认撤销吗？')) {
      void deleteObject('skill_candidate', item.object_id);
    }
  };

  const skillCandidatePending = (id: string) => state?.outbox.some((item) =>
    item.objectType === 'skill_candidate' && item.objectID === id && !item.resolutionQueued) ?? false;

  const addFeedPost = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const title = feedTitle.trim();
    const body = feedBody.trim();
    if (!title || !body) return;
    const saved = await saveObject('feed_post', newIdempotencyKey(), {
      title, type: 'note', created_at: new Date().toISOString(), liked: false, body,
    });
    if (saved) {
      setFeedTitle('');
      setFeedBody('');
    }
  };

  const saveFeedPreferences = (content: string) => {
    if (!content.trim()) {
      if (feedPreference) void deleteObject('feed_preferences', 'default');
      return;
    }
    void saveObject('feed_preferences', 'default', { content: content.trim() });
  };

  const toggleIdea = (ideaID: string) => {
    const next = ideaMarks.get(ideaID) === 'saved' ? 'dismissed' : 'saved';
    void saveObject('idea_mark', ideaID, { state: next });
  };

  const chooseFile = async (file: File, target?: PersonalObject) => {
    if (!store) return;
    setActionError(null);
    try {
      const hasControlCharacter = [...file.name].some((character) => character.charCodeAt(0) < 32 || character.charCodeAt(0) === 127);
      if (!file.name || file.name === '.' || file.name === '..' || [...file.name].length > 255 || file.name.includes('/') || file.name.includes('\\') || hasControlCharacter) {
        throw new Error('文件名需为 1 到 255 个字符，且不能包含斜杠或控制字符。');
      }
      if (file.type.length > 128) throw new Error('文件媒体类型过长，无法保存。');
      if (quota && file.size > quota.max_attachment_bytes) throw new Error(`单个附件不能超过 ${formatBytes(quota.max_attachment_bytes)}。`);
      if (quota && file.size > quota.remaining_bytes) throw new Error('附件空间不足，请先清理资源库内容。');
      const kind: LibraryBody['kind'] = target ? (target.body.kind === 'media' ? 'media' : 'artifact') : libraryKind;
      const objectID = target?.object_id ?? newIdempotencyKey();
      const mediaType = file.type || 'application/octet-stream';
      const digest = await sha256Hex(await file.arrayBuffer());
      const baseRevision = target?.revision ?? 0;
      if (!target) {
        await store.queueLibraryAttachment({
          objectID, name: file.name, kind, mediaType, sizeBytes: file.size, sha256: digest, blob: file,
        }, {
          name: file.name, kind, mime: mediaType, size_bytes: file.size,
        });
      } else {
        await store.queueAttachment({
          objectID, name: file.name, kind, mediaType, sizeBytes: file.size, sha256: digest, blob: file, baseRevision,
        });
      }
      void sync();
    } catch (error) {
      setActionError(error instanceof Error ? error.message : '无法保存附件草稿。');
    }
  };

  const downloadAttachment = async (item: PersonalObject & { body: LibraryBody }) => {
    const attachmentID = item.body.attachment_id;
    if (!attachmentID || !store) return;
    setActionError(null);
    try {
      const cached = await store.cachedAttachment(attachmentID);
      if (cached) { downloadBlob(cached.blob, cached.name || item.body.name); return; }
      if (typeof navigator !== 'undefined' && navigator.onLine === false) throw new Error('当前离线，且此附件尚未缓存。联网后重试。');
      const blob = await personalAPI.personalAttachment(attachmentID);
      await store.cacheAttachment({ attachmentID, name: item.body.name, mediaType: item.body.mime ?? blob.type, blob });
      downloadBlob(blob, item.body.name);
    } catch (error) {
      if (isTransientNetworkError(error)) notify('网络异常，附件暂时无法读取。', 'error');
      else setActionError(error instanceof Error ? error.message : '无法读取附件。');
    }
  };

  const rebaseConflict = async (mutationID: string) => {
    if (!store) return;
    try {
      await store.rebaseDraft(mutationID);
      void sync();
    } catch (error) {
      setActionError(error instanceof Error ? error.message : '无法基于当前版本保存草稿。');
    }
  };

  const rebaseAttachment = async (id: string, objectID: string) => {
    if (!store) return;
    const remote = state?.objects[personalObjectKey('library_item', objectID)];
    if (!remote || remote.body.attachment_id) {
      setActionError('远端资源不存在或已有附件，不能重试上传。');
      return;
    }
    try {
      await store.rebaseAttachment(id, remote.revision);
      void sync();
    } catch (error) {
      setActionError(error instanceof Error ? error.message : '无法重新排队附件。');
    }
  };

  const importOldMutation = async (sourceScope: string, mutationID: string) => {
    if (!store) return;
    try {
      await store.importOtherInstanceMutation(sourceScope, mutationID);
      await refreshLocal();
      void sync();
    } catch (error) {
      setActionError(error instanceof Error ? error.message : '无法将旧服务草稿复制到当前服务。');
    }
  };

  const importOldAttachment = async (sourceScope: string, attachmentID: string) => {
    if (!store) return;
    try {
      await store.importOtherInstanceAttachment(sourceScope, attachmentID);
      await refreshLocal();
      void sync();
    } catch (error) {
      setActionError(error instanceof Error ? error.message : '无法将旧服务附件复制到当前服务。');
    }
  };

  if (!user) return <section><div className="loading-card" role="status">正在读取账号…</div></section>;

  return <section className="personal-data-page design-panel" data-layout="viewport-fit">
    <div className="design-panel-header">
      <div><h2>我的数据</h2><p>管理个人资料、AI 个性、记忆与受控工作流、动态、灵感和资源库。</p></div>
    </div>
    <nav className="personal-data-tabs" aria-label="个人数据分类">
      {sections.filter(({ id }) => id === 'feed' || id === 'ideas' || id === 'preferences').map((section) => <Link
        key={section.id}
        className={`button ${activeSection === section.id ? 'button-primary' : 'button-secondary'}`}
        to={`/personal?section=${section.id}`}
        aria-current={activeSection === section.id ? 'page' : undefined}
      >{section.title}</Link>)}
    </nav>
    <p className="sr-only" aria-live="polite">{syncing ? '正在更新云端数据…' : state?.syncError ? '云端更新待重试' : '保存后自动更新云端'} · {pendingCount} 项待提交 · {conflicts.length} 条冲突草稿</p>

    {!serviceInstanceID && <FloatingNotice className="notice-warning">正在确认服务实例；此期间新保存内容只会保存在本机，不会提交到未确认的服务。</FloatingNotice>}

    {localError && <FloatingError inline className="error-card" role="alert">{localError}<button type="button" className="button button-secondary" onClick={() => void refreshLocal()}>重试</button></FloatingError>}
    {state?.syncError && <FloatingError inline className="error-card" role="alert">云端更新未完成：{state.syncError} 本地草稿和附件仍保留。<button type="button" className="button button-secondary" disabled={syncing} onClick={() => void sync()}>重试保存</button></FloatingError>}
    {actionError && <FloatingError className="error-inline" role="alert">{actionError}</FloatingError>}
    {!state && !localError && <div className="loading-card" role="status">正在读取本地个人数据…</div>}

    {!!conflicts.length && <section className="notice notice-warning" aria-label="保留的冲突草稿">
      <h2>有 {conflicts.length} 条草稿需要处理</h2>
      <p>服务端版本已单独保留。你可以查看远端版本，再明确选择基于当前版本另存草稿；原冲突草稿会继续保留。</p>
      <ul>{conflicts.map((item) => {
        const remote = state?.objects[personalObjectKey(item.objectType, item.objectID)];
        return <li key={item.id}>
          <strong>{item.objectType} / {item.objectID}</strong>：{item.message ?? '版本冲突'}
          {remote && <span> 远端版本 {remote.revision}：{JSON.stringify(remote.body).slice(0, 180)}</span>}
          {!item.resolutionQueued && <button type="button" className="button button-small button-secondary" onClick={() => void rebaseConflict(item.id)}>{item.operation === 'delete' ? '基于当前远端版本重试删除' : '基于当前远端版本另存此草稿'}</button>}
        </li>;
      })}</ul>
    </section>}
    {!!archivedConflicts.length && <details className="notice notice-info">
      <summary>已另存处理、仍保留原文的冲突草稿（{archivedConflicts.length}）</summary>
      <ul>{archivedConflicts.map((item) => <li key={item.id}>
        <strong>{item.objectType} / {item.objectID}</strong>：{JSON.stringify(item.body).slice(0, 240)}
      </li>)}</ul>
    </details>}

    {!!otherInstanceDrafts.length && <section className="notice notice-warning" aria-label="其他服务实例保留的草稿">
      <h2>其他服务实例保留的草稿</h2>
      <p>这些内容来自旧版或其他服务实例，不会自动上传。逐项查看后，你可以选择把副本按当前服务已确认的版本重新排队；旧服务中的删除草稿会要求再次确认。原草稿和附件会保留在旧范围。</p>
      {otherInstanceDrafts.map((candidate) => <details key={candidate.scope}>
        <summary>{candidate.serviceInstanceID ? `服务实例 ${candidate.serviceInstanceID.slice(0, 8)}` : '旧版或尚未确认服务'} · {candidate.state.outbox.length} 条草稿 · {candidate.state.attachments.length} 个附件</summary>
        <ul>{candidate.state.outbox.map((item) => {
          const confirmationKey = `${candidate.scope}\u0000${item.id}`;
          return <li key={item.id}>
            <strong>{item.objectType} / {item.objectID}</strong> · {item.operation === 'delete' ? '删除' : '修改'} · {item.message ?? '已保留'}
            {item.body && <pre>{JSON.stringify(item.body).slice(0, 240)}</pre>}
            {item.resolutionQueued ? <span>已在当前服务另存，原草稿仍保留</span>
              : item.operation === 'delete' ? confirmOldDelete === confirmationKey
                ? <div className="notice notice-warning" role="group" aria-label={`确认在当前服务重试删除 ${item.objectID}`}>
                  <p>这会按当前服务已确认的版本重新执行删除；原服务草稿仍保留。</p>
                  <div className="inline-actions">
                    <button type="button" className="button button-small button-secondary" onClick={() => setConfirmOldDelete(null)}>取消</button>
                    <button type="button" className="button button-small button-danger-quiet" disabled={!state?.snapshotComplete || syncing || !serviceInstanceID}
                      onClick={() => { setConfirmOldDelete(null); void importOldMutation(candidate.scope, item.id); }}>确认并提交删除</button>
                  </div>
                </div>
                : <button type="button" className="button button-small button-secondary" disabled={!state?.snapshotComplete || syncing || !serviceInstanceID}
                  onClick={() => setConfirmOldDelete(confirmationKey)}>在当前服务重试删除</button>
                : <button type="button" className="button button-small button-secondary" disabled={!state?.snapshotComplete || syncing || !serviceInstanceID}
                  onClick={() => void importOldMutation(candidate.scope, item.id)}>复制到当前服务并提交</button>}
          </li>;
        })}{candidate.state.attachments.map((item) => <li key={item.id}>
          <strong>{item.name}</strong> · {formatBytes(item.sizeBytes)} · {item.message ?? '已保留'}
          {item.resolutionQueued ? <span>已在当前服务另存，原附件仍保留</span>
            : <button type="button" className="button button-small button-secondary" disabled={!state?.snapshotComplete || syncing || !serviceInstanceID || Boolean(item.cancelUploadPending)}
              onClick={() => void importOldAttachment(candidate.scope, item.id)}>复制到当前服务并上传</button>}
        </li>)}</ul>
      </details>)}
    </section>}

    {remoteLoading && <div className="loading-card" role="status">正在读取服务端个人数据；本地草稿仍可离线访问。</div>}

    {state && !remoteLoading && activeSection === 'profile' && <section className="connection-section" aria-labelledby="personal-profile-title">
      <div className="connection-section-heading"><div><h2 id="personal-profile-title" className="sr-only">个人资料</h2><p className="muted">这里只保存服务端允许的资料字段。</p></div></div>
      <ProfileEditor key={`${profileObject?.revision ?? 0}:${JSON.stringify(profileObject?.body ?? null)}`} value={profileObject} fallbackName={user?.name ?? ''}
        hasConflict={conflicts.some((item) => item.objectType === 'profile' && item.objectID === 'default')}
        onSave={(body) => void saveObject('profile', 'default', body as unknown as PersonalObjectBody)} onInvalid={setActionError} />
    </section>}

    {state && !remoteLoading && activeSection === 'soul' && <section className="connection-section" aria-labelledby="personal-soul-title">
      <h2 id="personal-soul-title" className="sr-only">AI 个性</h2>
      <SoulEditor key={`${soulObject?.revision ?? 0}:${JSON.stringify(soulObject?.body ?? null)}`} value={soulObject}
        hasConflict={conflicts.some((item) => item.objectType === 'soul' && item.objectID === 'default')}
        onSave={(body) => void saveObject('soul', 'default', body as unknown as PersonalObjectBody)}
        onDelete={() => void deleteObject('soul', 'default')} onInvalid={setActionError} />
    </section>}

    {state && !remoteLoading && activeSection === 'memory' && <section className="connection-section" aria-labelledby="personal-memory-title">
      <div className="connection-section-heading"><div><h2 id="personal-memory-title" className="sr-only">记忆</h2><p className="muted">默认开启后，Morde 可在个人对话中按需检索有限的历史片段和已保存记忆；不会注入完整历史。项目对话不会读取个人记忆。</p></div></div>
      <label className="checkbox-row"><input type="checkbox" checked={memoryEnabled}
        disabled={!state.snapshotComplete || syncing || memorySettingPending}
        onChange={(event) => void saveObject('skill_setting', 'builtin_memory', { enabled: event.target.checked })} />允许 AI 使用个人记忆</label>
      <p className="muted">{memorySettingPending ? '同步中，服务端确认后生效。' : '默认开启，仅用于个人对话；关闭后不再读取历史片段或已存记忆。'}</p>
      <p className="muted">普通记忆只作为事实和表达偏好的参考。你可以从记忆提议一条个人规则；候选只有经你明确确认后，才会作为个人对话的常驻指引。当前请求优先；规则不会授予工具权限、跳过审批或增加预算。</p>
      <form className="form-card form-stack" onSubmit={addMemory}>
        <label>新增记忆<textarea value={currentMemoryDraft?.content ?? ''} maxLength={65536} required onChange={(event) => updateMemoryDraft('content', event.target.value)} /></label>
        <label>分类（可选）<input value={currentMemoryDraft?.category ?? ''} maxLength={64} onChange={(event) => updateMemoryDraft('category', event.target.value)} /></label>
        <button className="button button-primary" type="submit">保存记忆</button>
      </form>
      {memoryObjects.length === 0 ? <p className="muted">暂无记忆。</p> : <ScreenPagination
        items={memoryObjects} getKey={(item) => item.object_id} estimatedItemHeight={156} height={300}
        ariaLabel="已保存记忆" className="personal-data-pager"
        renderItem={(item) => <MemoryRow key={`${storeScope}:${item.object_id}`} item={item}
          api={personalAPI} canRestore={Boolean(state.snapshotComplete && !syncing && serviceInstanceID)}
          canProposeRule={Boolean(state.objects[personalObjectKey('memory', item.object_id)]?.revision === item.revision)}
          onSave={(body) => void saveObject('memory', item.object_id, body)}
          onRestore={(body) => saveObject('memory', item.object_id, body)}
          onProposeRule={() => { if (storeScope) setRuleDraft({ scope: storeScope, memoryID: item.object_id, revision: item.revision }); }}
          onDelete={() => void deleteObject('memory', item.object_id)} />}
      />}
      {ruleDraft && <form className="form-card form-stack" onSubmit={saveRuleCandidate}>
        <h3>新建规则候选</h3>
        <p className="muted">来源：记忆第 {ruleDraft.revision} 版。候选只引用这条记忆，不另存一份文本；想调整内容，请先编辑并保存记忆。保存后仍须单独确认才能启用。</p>
        {ruleDraftSourceCurrent
          ? <p className="muted">来源内容：{asString(ruleDraftSource?.body.content)}</p>
          : <p className="muted">来源记忆已变化或不可用，请从当前版本重新提议。</p>}
        <div className="inline-actions"><button className="button button-primary" type="submit" disabled={!ruleDraftSourceCurrent}>保存为候选</button>
          <button className="button button-secondary" type="button" onClick={() => setRuleDraft(null)}>取消</button></div>
      </form>}
      <section className="personal-data-setting" aria-labelledby="personal-rule-candidates-title">
        <h3 id="personal-rule-candidates-title">规则候选</h3>
        <p className="muted">候选不会自动生效。先验证来源记忆版本，再单独确认启用；启用后可指导个人对话，但不能扩展现有权限或绕过审批。</p>
        {ruleCandidateObjects.length === 0 ? <p className="muted">暂无规则候选。</p> : ruleCandidateObjects.map((item) => {
          const body = item.body as RuleCandidateBody;
          const source = state.objects[personalObjectKey('memory', body.source_memory_id)];
          const sourceCurrent = Boolean(source && source.revision === body.source_memory_revision);
          return <article className="model-connection-card" key={`${item.object_id}:${item.revision}`}>
            <div className="model-connection-main"><p>{sourceCurrent ? asString(source?.body.content) : '来源记忆已变化或不可用。'}</p><small>来源记忆：{body.source_memory_id} 第 {body.source_memory_revision} 版 · 范围：仅个人对话</small>
              <p className="muted">{!sourceCurrent ? '来源已变化或不可用；此候选不会进入对话上下文。' : body.status === 'active' ? '已确认并启用' : body.status === 'validated' ? '来源版本已校验，待你确认' : '待来源版本校验'}</p></div>
            <div className="inline-actions">{body.status === 'candidate' && <button type="button" className="button button-primary"
              disabled={!sourceCurrent || syncing} onClick={() => validateRuleCandidate(item)}>验证来源版本</button>}
              {body.status === 'validated' && <button type="button" className="button button-primary"
                disabled={!sourceCurrent || syncing} onClick={() => activateRuleCandidate(item)}>确认并启用</button>}
              <button type="button" className="button button-secondary" disabled={syncing} onClick={() => deleteRuleCandidate(item)}>{body.status === 'active' ? '撤销启用并删除' : '删除候选'}</button></div>
          </article>;
        })}
      </section>
      <section className="personal-data-setting" aria-labelledby="personal-skill-candidates-title">
        <h3 id="personal-skill-candidates-title">受控工作流 Skill</h3>
        <p className="muted">Skill 只保存你提供的文字流程。候选默认不可读取；服务端格式校验后还需你单独确认启用。工作流不会获得额外工具或操作权限，仍受当前 Task 授权、预算与审批限制。结构校验不等于实际效果评测。</p>
        <form className="form-card form-stack" onSubmit={addSkillCandidate}>
          <label>名称<input value={skillName} maxLength={80} required onChange={(event) => setSkillName(event.target.value)} /></label>
          <label>用途说明<input value={skillDescription} maxLength={240} required onChange={(event) => setSkillDescription(event.target.value)} /></label>
          <label>工作流内容<textarea value={skillContent} maxLength={8192} required onChange={(event) => setSkillContent(event.target.value)} /></label>
          <button className="button button-primary" type="submit" disabled={!state?.snapshotComplete || syncing}>保存为未启用候选</button>
        </form>
        {skillCandidateObjects.length === 0 ? <p className="muted">暂无自定义 Skill 候选。</p> : skillCandidateObjects.map((item) => {
          const body = item.body as SkillCandidateBody;
          const pending = skillCandidatePending(item.object_id);
          return <article className="model-connection-card" key={`${item.object_id}:${item.revision}`}>
            <div className="model-connection-main"><h4>{body.name}</h4><p className="muted">{body.description}</p><pre>{body.content}</pre>
              <small>仅个人对话 · 修订 {item.revision} · {body.status === 'candidate' ? '未启用候选' : body.status === 'validated' ? '格式校验通过，待你确认' : '已启用'}</small>
            </div>
            <div className="inline-actions">{body.status === 'candidate' && <button type="button" className="button button-secondary"
              disabled={!state.snapshotComplete || syncing || pending} onClick={() => validateSkillCandidate(item)}>运行格式校验</button>}
              {body.status === 'validated' && <button type="button" className="button button-primary"
                disabled={!state.snapshotComplete || syncing || pending} onClick={() => activateSkillCandidate(item)}>确认并启用</button>}
              <button type="button" className="button button-secondary" disabled={syncing || pending} onClick={() => revokeSkillCandidate(item)}>
                {body.status === 'active' ? '撤销启用并删除' : '删除候选'}
              </button>
            </div>
          </article>;
        })}
      </section>
    </section>}

    {state && !remoteLoading && activeSection === 'feed' && <section className="connection-section" aria-labelledby="personal-feed-title">
      <div className="connection-section-heading"><div><h2 id="personal-feed-title" className="sr-only">动态</h2><p className="muted">个人动态保存在 feed_post 对象中；偏好设置与动态分开保存。</p></div></div>
      <form className="form-card form-stack" onSubmit={addFeedPost}>
        <label>新增动态标题<input value={feedTitle} maxLength={200} required onChange={(event) => setFeedTitle(event.target.value)} /></label>
        <label>内容<textarea value={feedBody} maxLength={65536} required onChange={(event) => setFeedBody(event.target.value)} /></label>
        <button className="button button-primary" type="submit">发布到个人动态</button>
      </form>
      {feedObjects.length === 0 ? <p className="empty-card">还没有动态。</p> : <ScreenPagination
        items={feedObjects} getKey={(item) => item.object_id} estimatedItemHeight={132} height={300}
        ariaLabel="个人动态" className="personal-data-pager"
        renderItem={(item) => {
        const body = item.body as FeedPostBody;
        return <article className="model-connection-card" key={item.object_id}>
          <div className="model-connection-main"><h3>{body.title}</h3><p className="muted">{body.created_at ? new Date(body.created_at).toLocaleString() : '时间未知'} · {body.type}</p><p>{body.body}</p></div>
          <div className="inline-actions"><button type="button" className="button button-secondary" onClick={() => void saveObject('feed_post', item.object_id, { ...body, liked: !body.liked })}>{body.liked ? '取消喜欢' : '喜欢'}</button><button type="button" className="button button-secondary" onClick={() => void deleteObject('feed_post', item.object_id)}>删除</button></div>
        </article>;
      }}
      />}
    </section>}

    {state && !remoteLoading && activeSection === 'preferences' && <section className="connection-section" aria-labelledby="personal-preferences-title">
      <div className="connection-section-heading"><div><h2 id="personal-preferences-title" className="sr-only">偏好</h2><p className="muted">设置你希望关注的动态内容。</p></div></div>
      <FeedPreferencesEditor key={feedPreference?.body.content ?? 'empty'} initialContent={feedPreference?.body.content ?? ''} onSave={saveFeedPreferences} />
    </section>}

    {state && !remoteLoading && activeSection === 'ideas' && <section className="connection-section" aria-labelledby="personal-ideas-title">
      <div className="connection-section-heading"><div><h2 id="personal-ideas-title" className="sr-only">灵感</h2><p className="muted">建议基于当前账号的目标、关注偏好和 Morde 内置目录生成；点选后会预填助手，不会自动提交任务。</p></div></div>
      <section className="personal-data-setting" aria-labelledby="goal-followups-title">
        <h3 id="goal-followups-title">目标受阻自动跟进</h3>
        <label className="checkbox-row"><input type="checkbox" checked={goalFollowupsEnabled}
          disabled={!state.snapshotComplete || syncing || goalFollowupsSettingPending}
          onChange={(event) => void saveObject('skill_setting', 'builtin_goal_followups', { enabled: event.target.checked })} />自动分析新受阻的目标</label>
        <details><summary>查看功能说明</summary><p className="muted">默认关闭。开启后，目标步骤首次变为受阻时，Morde 会创建一个无电脑目标的一次性后台分析任务，使用当前账号的默认模型和只读工具，并给你下一步建议；不会修改目标、创建计划、发送外部消息或操作电脑。执行服务未运行时，任务会排队等待服务启动。关闭后不会创建新的跟进任务。{goalFollowupsSettingPending ? '设置正在同步，服务端确认后生效。' : '修改在服务端确认后生效。'}</p></details>
      </section>
      <label className="checkbox-row"><input type="checkbox" checked={ideasEnabled}
        disabled={!state.snapshotComplete || syncing || ideasSettingPending}
        onChange={(event) => void saveObject('skill_setting', 'builtin_ideas', { enabled: event.target.checked })} />显示个性化建议</label>
      <details className="personal-data-setting-help"><summary>个性化建议说明</summary><p className="muted">只控制灵感页中根据你的目标和关注偏好生成的建议；不会在后台自动创建任务，也不影响已设置的计划和通知。{ideasSettingPending ? '设置正在同步，服务端确认后生效。' : '修改在服务端确认后生效。'}</p></details>
      {ideaCards.length > 0 && <ScreenPagination
        items={ideaCards} getKey={(idea) => idea.id} estimatedItemHeight={112} height={260}
        ariaLabel="灵感建议" className="personal-data-pager personal-ideas-pager"
        renderItem={(idea) => <article className="model-connection-card" key={idea.id}>
          <div className="model-connection-main"><h3>{idea.emoji} {idea.title}</h3><p>{idea.body}</p><small className="muted">{idea.source}</small></div>
          <div className="inline-actions">{idea.kind === 'curated' && <>
            <button type="button" className="button button-secondary" onClick={() => toggleIdea(idea.ideaID)}>{idea.mark === 'saved' ? '取消收藏' : '收藏'}</button>
            {idea.mark !== 'dismissed' && <button type="button" className="button button-secondary" onClick={() => void saveObject('idea_mark', idea.ideaID, { state: 'dismissed' })}>忽略</button>}
          </>}
            <Link className="button button-primary" to="/assistant" state={{ ideaID: idea.ideaID, ideaPrompt: idea.prompt }}>{idea.kind === 'preference' ? '按主题搜索' : idea.kind === 'goal' ? '继续目标' : '带入助手'}</Link>
          </div>
        </article>}
      />}
    </section>}

    {state && !remoteLoading && activeSection === 'library' && <section className="connection-section" aria-labelledby="personal-library-title">
      <div className="connection-section-heading"><div><h2 id="personal-library-title" className="sr-only">资源库</h2><p className="muted">附件字节保存在本机离线队列；联网后按 4 MiB 分块上传。</p></div></div>
      {quota && <p className="muted" role="status">附件空间：已用 {formatBytes(quota.used_bytes)} / {formatBytes(quota.quota_bytes)} · 剩余 {formatBytes(quota.remaining_bytes)} · 单文件 ≤ {formatBytes(quota.max_attachment_bytes)}</p>}
      {quotaError && <FloatingError inline className="error-inline" role="alert">无法读取附件空间：{quotaError}<button type="button" className="button button-small button-secondary" onClick={() => void sync()}>重试</button></FloatingError>}
      <form className="form-card form-stack" onSubmit={(event) => event.preventDefault()}>
        <label>类型<select value={libraryKind} onChange={(event) => setLibraryKind(event.target.value as LibraryBody['kind'])}><option value="artifact">文档/产物</option><option value="media">媒体</option></select></label>
        <label>添加文件<input type="file" onChange={(event) => {
          const file = event.currentTarget.files?.[0];
          if (file) void chooseFile(file);
          event.currentTarget.value = '';
        }} /></label>
      </form>
      {libraryObjects.length === 0 ? <p className="muted">暂无资源。</p> : <ScreenPagination
        items={libraryObjects} getKey={(item) => item.object_id} estimatedItemHeight={96} height={300}
        ariaLabel="个人资源库" className="personal-data-pager"
        renderItem={(item) => {
        const body = item.body as LibraryBody;
        const attachment = state.attachments.find((entry) => entry.objectID === item.object_id);
        return <article className="model-connection-card" key={item.object_id}>
          <div className="model-connection-main"><h3>{body.name}</h3><p className="muted">{body.kind === 'media' ? '媒体' : '文档/产物'} · {formatBytes(body.size_bytes ?? 0)} · {body.mime ?? '未知格式'}</p>
            {attachment && <p role="status">{attachment.status === 'conflict' ? `附件冲突：${attachment.message ?? '草稿已保留'}` : '附件已保存在本机，等待提交或正在提交'}</p>}</div>
          <div className="inline-actions">{body.attachment_id && <button type="button" className="button button-secondary" onClick={() => void downloadAttachment(item as PersonalObject & { body: LibraryBody })}>下载附件</button>}
            {!body.attachment_id && !attachment && <label className="button button-secondary">添加附件<input className="sr-only" type="file" onChange={(event) => {
              const file = event.currentTarget.files?.[0];
              if (file) void chooseFile(file, item);
              event.currentTarget.value = '';
            }} /></label>}
            <button type="button" className="button button-secondary" onClick={() => void deleteObject('library_item', item.object_id)}>删除</button></div>
        </article>;
      }}
      />}
      {!!state.attachments.filter((item) => item.status === 'conflict').length && <section className="notice notice-warning"><h3>附件草稿冲突</h3>{state.attachments.filter((item) => item.status === 'conflict').map((item) => <p key={item.id}>{item.name}：{item.message} <button type="button" className="button button-small button-secondary" onClick={() => void rebaseAttachment(item.id, item.objectID)}>保留草稿并基于远端重试</button></p>)}</section>}
    </section>}
  </section>;
}

function ProfileEditor({ value, fallbackName, hasConflict, onSave, onInvalid }: {
  value: PersonalObject | undefined;
  fallbackName: string;
  hasConflict: boolean;
  onSave: (body: ProfileBody) => void;
  onInvalid: (message: string) => void;
}) {
  const [profile, setProfile] = useState(() => profileFrom(value, fallbackName));
  const save = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const name = profile.name.trim();
    if (!name) { onInvalid('名称不能为空。'); return; }
    onSave({
      name, avatar: profile.avatar,
      ...(profile.avatar === 'emoji' ? { emoji: profile.emoji?.trim(), color: profile.color } : { emoji: '', color: '' }),
      description: profile.description?.trim() ?? '', style: profile.style ?? '',
    });
  };
  return <form className="form-card form-stack" onSubmit={save}>
    <label>名称<input value={profile.name} maxLength={60} required onChange={(event) => setProfile({ ...profile, name: event.target.value })} /></label>
    <label>简介<textarea value={profile.description ?? ''} maxLength={200} onChange={(event) => setProfile({ ...profile, description: event.target.value })} /></label>
    <button type="submit" className="button button-primary">{hasConflict ? '基于远端版本保存草稿' : '保存个人资料'}</button>
  </form>;
}

function FeedPreferencesEditor({ initialContent, onSave }: { initialContent: string; onSave: (content: string) => void }) {
  const [content, setContent] = useState(initialContent);
  return <form className="form-card form-stack" onSubmit={(event) => { event.preventDefault(); onSave(content); }}>
    <label>动态偏好<textarea value={content} maxLength={8192} onChange={(event) => setContent(event.target.value)} placeholder="写下你想看到的动态内容" /></label>
    <button type="submit" className="button button-secondary">{content.trim() ? '保存动态偏好' : '清除动态偏好'}</button>
  </form>;
}

function SoulEditor({ value, hasConflict, onSave, onDelete, onInvalid }: {
  value: PersonalObject | undefined;
  hasConflict: boolean;
  onSave: (body: SoulBody) => void;
  onDelete: () => void;
  onInvalid: (message: string) => void;
}) {
  const [content, setContent] = useState(asString(value?.body.content));
  const save = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const normalizedContent = content.trim();
    if (!normalizedContent) { onInvalid('人格内容不能为空。'); return; }
    onSave({ name: asString(value?.body.name) || 'Morde', lang: 'zh-CN', content: normalizedContent });
  };
  return <>
    <p className="muted">{value ? '仅影响个人对话；删除个人人格可恢复默认。' : '当前使用 Morde 默认人格，仅影响个人对话。'}</p>
    <form className="form-card form-stack" onSubmit={save}>
      <label>个性偏好<textarea value={content} maxLength={65536} required onChange={(event) => setContent(event.target.value)} placeholder="例如：回答简洁，先检查已有信息再提问" /></label>
      <div className="inline-actions">
        <button type="submit" className="button button-primary">{hasConflict ? '基于远端版本保存' : '保存偏好'}</button>
        {value && <button type="button" className="button button-secondary" onClick={onDelete}>删除个人人格</button>}
      </div>
    </form>
  </>;
}

function MemoryRow({ item, api, canRestore, canProposeRule, onSave, onRestore, onProposeRule, onDelete }: {
  item: PersonalObject;
  api: PersonalDataAPI;
  canRestore: boolean;
  canProposeRule: boolean;
  onSave: (body: MemoryBody) => void;
  onRestore: (body: MemoryBody) => Promise<boolean>;
  onProposeRule: () => void;
  onDelete: () => void;
}) {
  const { notify } = useToast();
  const itemBodySignature = JSON.stringify(item.body);
  const draftSignature = JSON.stringify([item.object_id, item.revision, itemBodySignature]);
  const [draft, setDraft] = useState(() => ({
    signature: draftSignature,
    content: asString(item.body.content),
    category: asString(item.body.category),
  }));
  const currentDraft = draft.signature === draftSignature ? draft : {
    signature: draftSignature,
    content: asString(item.body.content),
    category: asString(item.body.category),
  };
  const updateDraft = (field: 'content' | 'category', value: string) => {
    setDraft((previous) => {
      const base = previous.signature === draftSignature ? previous : {
        signature: draftSignature,
        content: asString(item.body.content),
        category: asString(item.body.category),
      };
      return { ...base, [field]: value };
    });
  };
  const [historyOpen, setHistoryOpen] = useState(false);
  const [history, setHistory] = useState<PersonalMemoryRevision[] | null>(null);
  const [historyCursor, setHistoryCursor] = useState<string | null>(null);
  const [historyLoading, setHistoryLoading] = useState(false);
  const [historyError, setHistoryError] = useState<string | null>(null);
  const [restoreNotice, setRestoreNotice] = useState<string | null>(null);
  const requestVersion = useRef(0);
  const historySectionRef = useRef<HTMLElement | null>(null);
  useEffect(() => () => { requestVersion.current++; }, [api, item.object_id]);
  useEffect(() => {
    if (!historyOpen) return;
    const target = historySectionRef.current?.querySelector<HTMLElement>('.memory-history-revision')
      ?? historySectionRef.current;
    target?.scrollIntoView?.({ block: 'nearest' });
  }, [historyOpen, history?.length]);
  const loadHistory = async (cursor?: string) => {
    const request = ++requestVersion.current;
    setHistoryLoading(true);
    setHistoryError(null);
    try {
      const page = await api.personalMemoryHistory(item.object_id, cursor, 25);
      if (requestVersion.current !== request) {
        setHistoryError('记忆范围已变化，历史结果未采用。请重试。');
        setHistoryLoading(false);
        return;
      }
      if (!page || !Array.isArray(page.items) ||
          !(page.next_cursor === null || typeof page.next_cursor === 'string')) {
        throw new Error('记忆历史响应格式无效。');
      }
      setHistory((current) => cursor && current ? [...current, ...page.items] : page.items);
      setHistoryCursor(page.next_cursor);
    } catch (error) {
      if (requestVersion.current === request) {
        const message = isTransientNetworkError(error)
          ? '网络异常，记忆历史暂时无法读取。'
          : error instanceof Error ? error.message : '无法读取记忆历史。';
        setHistoryError(message);
        if (isTransientNetworkError(error)) notify(message, 'error');
      }
    } finally {
      if (requestVersion.current === request) setHistoryLoading(false);
    }
  };
  const toggleHistory = () => {
    const open = !historyOpen;
    setHistoryOpen(open);
    if (open && history === null) void loadHistory();
  };
  const restore = async (revision: PersonalMemoryRevision) => {
    if (!revision.restorable || !revision.body || revision.revision === item.revision || !canRestore) return;
    const saved = await onRestore({ content: asString(revision.body.content),
      ...(asString(revision.body.category).trim() ? { category: asString(revision.body.category).trim() } : {}) });
    setRestoreNotice(saved ? `第 ${revision.revision} 版已加入同步；服务端确认后会成为新版本。` : null);
  };
  return <article className="model-connection-card">
    <div className="model-connection-main"><label>记忆内容<textarea value={currentDraft.content} maxLength={65536} onChange={(event) => updateDraft('content', event.target.value)} /></label><label>分类<input value={currentDraft.category} maxLength={64} onChange={(event) => updateDraft('category', event.target.value)} /></label></div>
    <div className="inline-actions"><button type="button" className="button button-secondary" onClick={() => onSave({ content: currentDraft.content.trim(), ...(currentDraft.category.trim() ? { category: currentDraft.category.trim() } : {}) })}>保存修改</button>
      <button type="button" className="button button-secondary" aria-expanded={historyOpen} onClick={toggleHistory}>历史版本</button>
      {historyOpen && history !== null && <small className="memory-history-count" role="status">已读取 {history.length} 个历史版本。</small>}
      <button type="button" className="button button-secondary" disabled={!canProposeRule} onClick={onProposeRule}>提议为规则</button>
      <button type="button" className="button button-secondary" onClick={() => {
        if (window.confirm('删除这条记忆会同时清理它的历史正文；历史正文无法恢复。确定删除吗？')) onDelete();
      }}>删除</button></div>
    {restoreNotice && <p className="muted" role="status">{restoreNotice}</p>}
    {historyOpen && <section ref={historySectionRef} className="memory-history" aria-label="记忆历史版本">
      {historyLoading && <p className="muted" role="status">正在读取记忆历史…</p>}
      {historyError && <p className="error-inline" role="alert">历史读取失败：{historyError} <button type="button" className="button button-small button-secondary" disabled={historyLoading} onClick={() => void loadHistory()}>重试</button></p>}
      {history?.map((revision) => <article className="memory-history-revision" key={revision.revision}>
        <div><strong>第 {revision.revision} 版</strong><small>{Number.isFinite(Date.parse(revision.changed_at)) ? new Date(revision.changed_at).toLocaleString() : '时间未知'}</small></div>
        {revision.revision === item.revision ? <small>当前版本</small>
          : revision.superseded_by_revision != null ? <small>已由第 {revision.superseded_by_revision} 版替代</small>
            : revision.source_status === 'available' && <small className="muted">无法确认该版本的后继关系。</small>}
        {revision.body ? <><p>{asString(revision.body.content) || '（空内容）'}</p>{asString(revision.body.category) && <small>分类：{asString(revision.body.category)}</small>}</>
          : <p className="muted">{revision.source_status === 'unavailable' ? '来源当前不可访问，正文已隐藏，无法恢复。' : '未保存该版本正文，无法恢复。'}</p>}
        {revision.sources.length > 0 && <small>来源：{revision.sources.map((source) => source.kind === 'conversation_message'
          ? `会话消息 ${source.id}` : `修改记录 ${source.id}`).join('、')}</small>}
        {revision.restorable && revision.revision !== item.revision && <button type="button" className="button button-small button-secondary"
          disabled={!canRestore} onClick={() => void restore(revision)}>恢复此版本</button>}
      </article>)}
      {history !== null && history.length === 0 && <p className="muted">暂无历史版本。</p>}
      {historyCursor && <button type="button" className="button button-small button-secondary" disabled={historyLoading}
        onClick={() => void loadHistory(historyCursor)}>{historyLoading ? '正在读取…' : '加载更多历史'}</button>}
    </section>}
  </article>;
}

export default PersonalData;
