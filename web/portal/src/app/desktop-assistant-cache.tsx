import { dehydrate, hydrate, type QueryClient } from '@tanstack/react-query';
import { useEffect, useState, type ReactNode } from 'react';
import type { PersonalDataState } from '../routes/personal-data-store';

const cacheVersion = 1;
// shortcut: bounded snapshots omit oversized records; move to incremental storage for larger histories.
const cacheMaxBytes = 64 * 1024 * 1024;
const cacheMaxAgeMs = 180 * 24 * 60 * 60 * 1000;
const cacheMaxQueryBytes = 16 * 1024 * 1024;
const cacheableRoots = new Set([
  'agent-workspace-entries', 'assistant-account-tasks', 'assistant-composer-drafts', 'assistant-main-conversation-cache',
  'assistant-recent-conversation', 'conversation', 'conversation-messages', 'conversation-preview', 'conversation-tasks',
  'conversations', 'goals', 'main-conversation', 'my-agent-workspace', 'personal-memory-history', 'project',
  'project-budget', 'project-budget-ledger', 'project-conversation-messages', 'project-conversation-task',
  'project-conversations', 'project-members', 'project-resources', 'project-task-candidates', 'project-task-hosts',
  'project-task-workspaces', 'project-work-items', 'project-workspace-files', 'projects', 'schedule-personal-data',
  'schedules', 'service-capabilities', 'task', 'task-activity', 'task-activity-after', 'task-activity-content',
  'task-candidate-workspace-diff', 'task-step-detail', 'user-preferences',
]);
let persistQueue: Promise<void> = Promise.resolve();

type DesktopCacheBridge = {
  readAssistantQueryCache?: () => Promise<unknown>;
  writeAssistantQueryCache?: (value: string) => Promise<unknown>;
  clearAssistantQueryCache?: () => Promise<unknown>;
};

function desktopCacheBridge(): DesktopCacheBridge | undefined {
  return (window as Window & { morde?: DesktopCacheBridge }).morde;
}

function isCacheableQueryKey(queryKey: readonly unknown[]): boolean {
  if (queryKey[0] === 'auth') return queryKey[1] === 'me';
  return typeof queryKey[0] === 'string' && cacheableRoots.has(queryKey[0]);
}

export function pruneDeletedMemoryHistory(queryClient: QueryClient, scope: string, state: PersonalDataState): void {
  if (!state.snapshotComplete) return;
  const present = new Set(Object.values(state.objects).filter((item) => item.object_type === 'memory').map((item) => item.object_id));
  for (const entry of [...state.outbox].sort((left, right) => left.createdAt - right.createdAt)) {
    if (entry.objectType !== 'memory') continue;
    if (entry.operation === 'delete') present.delete(entry.objectID);
    else if (entry.body) present.add(entry.objectID);
  }
  for (const query of queryClient.getQueryCache().findAll({ queryKey: ['personal-memory-history', scope] })) {
    const id = query.queryKey[2];
    if (typeof id === 'string' && !present.has(id)) {
      queryClient.removeQueries({ queryKey: query.queryKey, exact: true });
    }
  }
}

function validCachePayload(value: unknown): value is { version: 1; savedAt: number; state: Parameters<typeof hydrate>[1] } {
  if (!value || typeof value !== 'object') return false;
  const record = value as Record<string, unknown>;
  if (record.version !== cacheVersion || typeof record.savedAt !== 'number' || !Number.isFinite(record.savedAt) ||
    Date.now() - record.savedAt > cacheMaxAgeMs || record.savedAt > Date.now() + 60_000 ||
    !record.state || typeof record.state !== 'object' || !Array.isArray((record.state as { queries?: unknown }).queries)) return false;
  return true;
}

type CacheWriteResult = { saved: boolean; partial: boolean };

async function persistAssistantQueries(queryClient: QueryClient): Promise<CacheWriteResult> {
  const bridge = desktopCacheBridge();
  if (!bridge?.writeAssistantQueryCache) return { saved: false, partial: false };
  const user = queryClient.getQueryData<{ id?: unknown } | null>(['auth', 'me']);
  if (!user?.id || typeof user.id !== 'string') return { saved: false, partial: false };
  const state = dehydrate(queryClient, {
    shouldDehydrateQuery: (query) => isCacheableQueryKey(query.queryKey) && query.state.data !== undefined &&
      !(query.state.error && typeof query.state.error === 'object' &&
        'status' in query.state.error && [401, 403, 404].includes(Number(query.state.error.status))),
  });
  const queries: typeof state.queries = [];
  let usedBytes = 0;
  let partial = false;
  const byRecency = [...state.queries].sort((left, right) => {
    const leftAuth = left.queryKey[0] === 'auth' ? 1 : 0;
    const rightAuth = right.queryKey[0] === 'auth' ? 1 : 0;
    return rightAuth - leftAuth || right.state.dataUpdatedAt - left.state.dataUpdatedAt;
  });
  for (const query of byRecency) {
    let queryBytes: number;
    try { queryBytes = new TextEncoder().encode(JSON.stringify(query)).byteLength; }
    catch { partial = true; continue; }
    if (queryBytes > cacheMaxQueryBytes || usedBytes + queryBytes + 1 > cacheMaxBytes - 2048) { partial = true; continue; }
    queries.push(query);
    usedBytes += queryBytes + 1;
  }
  const serialized = JSON.stringify({ version: cacheVersion, savedAt: Date.now(), state: { mutations: [], queries } });
  if (new TextEncoder().encode(serialized).byteLength > cacheMaxBytes) throw new Error('本机缓存超出容量');
  const result = await bridge.writeAssistantQueryCache(serialized);
  if (result && typeof result === 'object' && 'saved' in result && result.saved === false) throw new Error('本机缓存未保存');
  return { saved: true, partial };
}

function enqueueAssistantQueryPersist(queryClient: QueryClient): Promise<CacheWriteResult> {
  const current = persistQueue.catch(() => undefined).then(() => persistAssistantQueries(queryClient));
  persistQueue = current.then(() => undefined, () => undefined);
  return current;
}

export async function flushDesktopAssistantQueryCache(queryClient: QueryClient): Promise<void> {
  await enqueueAssistantQueryPersist(queryClient);
}

export async function clearDesktopAssistantQueryCache(): Promise<void> {
  try { await desktopCacheBridge()?.clearAssistantQueryCache?.(); }
  catch { /* The signed-in UI still clears its in-memory user queries. */ }
}

export function DesktopAssistantCacheBootstrap({ queryClient, children }: { queryClient: QueryClient; children: ReactNode }) {
  const [ready, setReady] = useState(false);
  const [warning, setWarning] = useState<string | null>(null);
  useEffect(() => {
    let active = true;
    let unsubscribe: (() => void) | undefined;
    let persistTimer: number | undefined;
    const clearTimer = () => {
      if (persistTimer !== undefined) window.clearTimeout(persistTimer);
      persistTimer = undefined;
    };
    const persist = () => {
      void enqueueAssistantQueryPersist(queryClient).then((result) => {
        if (active && result.saved) setWarning(result.partial ? '部分已读取的内容超过本机缓存容量，暂未保存在此电脑。' : null);
      }).catch(() => {
        if (active) setWarning('本机缓存暂时无法保存，请检查电脑存储空间或系统安全存储。');
      });
    };
    const flushPending = () => {
      if (persistTimer === undefined) return;
      clearTimer();
      persist();
    };
    void (async () => {
      try {
        const raw = await desktopCacheBridge()?.readAssistantQueryCache?.();
        if (typeof raw === 'string' && new TextEncoder().encode(raw).byteLength <= cacheMaxBytes) {
          const parsed: unknown = JSON.parse(raw);
          if (validCachePayload(parsed)) hydrate(queryClient, parsed.state);
        }
      } catch { /* A missing or unreadable local cache must not block the app. */ }
      if (!active) return;
      unsubscribe = queryClient.getQueryCache().subscribe((event) => {
        if (!isCacheableQueryKey(event.query.queryKey) ||
          !(event.type === 'removed' || event.type === 'updated' && ['success', 'error', 'invalidate'].includes(event.action.type)) ||
          persistTimer !== undefined) return;
        persistTimer = window.setTimeout(() => {
          persistTimer = undefined;
          persist();
        }, 700);
      });
      window.addEventListener('pagehide', flushPending);
      setReady(true);
    })();
    return () => {
      active = false;
      window.removeEventListener('pagehide', flushPending);
      clearTimer();
      unsubscribe?.();
    };
  }, [queryClient]);
  return ready ? <>{warning && <div className="error-notice-overlay"><div className="toast-notice toast-error" role="alert">
    {warning}<button type="button" className="icon-button" aria-label="关闭本机缓存提示" onClick={() => setWarning(null)}>×</button>
  </div></div>}{children}</> : <div className="loading-card" role="status">正在读取本机对话缓存…</div>;
}
