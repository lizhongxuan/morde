import { dehydrate, hydrate, type QueryClient } from '@tanstack/react-query';
import { useEffect, useState, type ReactNode } from 'react';

const cacheVersion = 1;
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
  'schedules', 'task', 'task-activity', 'task-activity-after', 'task-activity-content',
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

function validCachePayload(value: unknown): value is { version: 1; savedAt: number; state: Parameters<typeof hydrate>[1] } {
  if (!value || typeof value !== 'object') return false;
  const record = value as Record<string, unknown>;
  if (record.version !== cacheVersion || typeof record.savedAt !== 'number' || !Number.isFinite(record.savedAt) ||
    Date.now() - record.savedAt > cacheMaxAgeMs || record.savedAt > Date.now() + 60_000 ||
    !record.state || typeof record.state !== 'object' || !Array.isArray((record.state as { queries?: unknown }).queries)) return false;
  return true;
}

async function persistAssistantQueries(queryClient: QueryClient): Promise<void> {
  const bridge = desktopCacheBridge();
  if (!bridge?.writeAssistantQueryCache) return;
  const user = queryClient.getQueryData<{ id?: unknown } | null>(['auth', 'me']);
  if (!user?.id || typeof user.id !== 'string') return;
  const state = dehydrate(queryClient, {
    shouldDehydrateQuery: (query) => isCacheableQueryKey(query.queryKey) && query.state.data !== undefined &&
      !(query.state.error && typeof query.state.error === 'object' &&
        'status' in query.state.error && [401, 403, 404].includes(Number(query.state.error.status))),
  });
  const queries: typeof state.queries = [];
  let usedBytes = 0;
  const byRecency = [...state.queries].sort((left, right) => right.state.dataUpdatedAt - left.state.dataUpdatedAt);
  for (const query of byRecency) {
    let queryBytes: number;
    try { queryBytes = new TextEncoder().encode(JSON.stringify(query)).byteLength; }
    catch { continue; }
    if (queryBytes > cacheMaxQueryBytes || usedBytes + queryBytes > cacheMaxBytes - 2048) continue;
    queries.push(query);
    usedBytes += queryBytes;
  }
  const serialized = JSON.stringify({ version: cacheVersion, savedAt: Date.now(), state: { mutations: [], queries } });
  if (new TextEncoder().encode(serialized).byteLength <= cacheMaxBytes) {
    await bridge.writeAssistantQueryCache(serialized);
  }
}

function enqueueAssistantQueryPersist(queryClient: QueryClient): Promise<void> {
  persistQueue = persistQueue.catch(() => undefined).then(() => persistAssistantQueries(queryClient));
  return persistQueue;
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
  useEffect(() => {
    let active = true;
    let unsubscribe: (() => void) | undefined;
    let persistTimer: number | undefined;
    const clearTimer = () => {
      if (persistTimer !== undefined) window.clearTimeout(persistTimer);
      persistTimer = undefined;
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
      unsubscribe = queryClient.getQueryCache().subscribe(() => {
        clearTimer();
        persistTimer = window.setTimeout(() => {
          persistTimer = undefined;
          void enqueueAssistantQueryPersist(queryClient).catch(() => undefined);
        }, 700);
      });
      setReady(true);
    })();
    return () => {
      active = false;
      clearTimer();
      unsubscribe?.();
    };
  }, [queryClient]);
  return ready ? children : <div className="loading-card" role="status">正在读取本机对话缓存…</div>;
}
