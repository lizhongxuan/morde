import { QueryClient } from '@tanstack/react-query';
import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { DesktopAssistantCacheBootstrap, pruneDeletedMemoryHistory } from './desktop-assistant-cache';
import type { PersonalDataState } from '../routes/personal-data-store';

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  delete (window as Window & { morde?: unknown }).morde;
});

it('reports a failed local write and clears the warning after a successful retry', async () => {
  const write = vi.fn().mockRejectedValueOnce(new Error('disk full')).mockResolvedValue({ saved: true });
  Object.defineProperty(window, 'morde', { configurable: true, value: {
    readAssistantQueryCache: vi.fn().mockResolvedValue(null), writeAssistantQueryCache: write,
  } });
  const client = new QueryClient();
  client.setQueryData(['auth', 'me'], { id: 'user-a' });
  render(<DesktopAssistantCacheBootstrap queryClient={client}><div>ready</div></DesktopAssistantCacheBootstrap>);
  await act(async () => {});
  await act(async () => {
    client.setQueryData(['task', 't1'], { status: 'running' });
    await vi.advanceTimersByTimeAsync(700);
  });
  expect(screen.getByRole('alert')).toHaveTextContent('本机缓存暂时无法保存');
  await act(async () => {
    client.setQueryData(['task', 't1'], { status: 'completed' });
    await vi.advanceTimersByTimeAsync(700);
  });
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  expect(write).toHaveBeenCalledTimes(2);
  client.clear();
});

it('flushes pending changes when the page is being hidden', async () => {
  const write = vi.fn().mockResolvedValue({ saved: true });
  Object.defineProperty(window, 'morde', { configurable: true, value: {
    readAssistantQueryCache: vi.fn().mockResolvedValue(null), writeAssistantQueryCache: write,
  } });
  const client = new QueryClient();
  client.setQueryData(['auth', 'me'], { id: 'user-a' });
  render(<DesktopAssistantCacheBootstrap queryClient={client}><div>ready</div></DesktopAssistantCacheBootstrap>);
  await act(async () => {});
  await act(async () => {
    client.setQueryData(['conversation-messages', 'c1'], { pages: ['new message'] });
    window.dispatchEvent(new Event('pagehide'));
  });
  expect(write.mock.calls.at(-1)?.[0]).toContain('new message');
  client.clear();
});

it('restores the previously saved messages, tasks and service identity', async () => {
  let persisted: string | null = null;
  Object.defineProperty(window, 'morde', { configurable: true, value: {
    readAssistantQueryCache: vi.fn().mockImplementation(async () => persisted),
    writeAssistantQueryCache: vi.fn().mockImplementation(async (value: string) => { persisted = value; return { saved: true }; }),
  } });
  const first = new QueryClient();
  first.setQueryData(['auth', 'me'], { id: 'user-a' });
  const view = render(<DesktopAssistantCacheBootstrap queryClient={first}><div>first</div></DesktopAssistantCacheBootstrap>);
  await act(async () => {});
  await act(async () => {
    first.setQueryData(['conversation-messages', 'c1'], { pages: [{ items: ['saved message'] }] });
    first.setQueryData(['task', 't1'], { status: 'completed' });
    first.setQueryData(['service-capabilities'], { service_instance_id: 'service-a' });
    await vi.advanceTimersByTimeAsync(700);
  });
  expect(persisted).not.toBeNull();
  view.unmount();
  const second = new QueryClient();
  render(<DesktopAssistantCacheBootstrap queryClient={second}><div>second</div></DesktopAssistantCacheBootstrap>);
  await act(async () => {});
  expect(second.getQueryData(['conversation-messages', 'c1'])).toEqual({ pages: [{ items: ['saved message'] }] });
  expect(second.getQueryData(['task', 't1'])).toEqual({ status: 'completed' });
  expect(second.getQueryData(['service-capabilities'])).toEqual({ service_instance_id: 'service-a' });
  first.clear();
  second.clear();
});

it('warns when a query exceeds the local cache limit and still saves smaller records', async () => {
  const write = vi.fn().mockResolvedValue({ saved: true });
  Object.defineProperty(window, 'morde', { configurable: true, value: {
    readAssistantQueryCache: vi.fn().mockResolvedValue(null), writeAssistantQueryCache: write,
  } });
  const client = new QueryClient();
  client.setQueryData(['auth', 'me'], { id: 'user-a' });
  render(<DesktopAssistantCacheBootstrap queryClient={client}><div>ready</div></DesktopAssistantCacheBootstrap>);
  await act(async () => {});
  await act(async () => {
    client.setQueryData(['task', 'large'], { result: 'x'.repeat(16 * 1024 * 1024) });
    client.setQueryData(['task', 'small'], { status: 'completed' });
    await vi.advanceTimersByTimeAsync(700);
  });
  expect(screen.getByRole('alert')).toHaveTextContent('超过本机缓存容量');
  const saved = JSON.parse(write.mock.calls.at(-1)![0]);
  expect(saved.state.queries.some((query: { queryKey: unknown[] }) => query.queryKey[1] === 'small')).toBe(true);
  expect(saved.state.queries.some((query: { queryKey: unknown[] }) => query.queryKey[1] === 'large')).toBe(false);
  client.clear();
});

it('removes cached memory history after local or remote deletion without touching other accounts', () => {
  const client = new QueryClient();
  client.setQueryData(['personal-memory-history', 'account-a', 'local-delete'], ['local']);
  client.setQueryData(['personal-memory-history', 'account-a', 'remote-delete'], ['remote']);
  client.setQueryData(['personal-memory-history', 'account-a', 'keep'], ['keep']);
  client.setQueryData(['personal-memory-history', 'account-b', 'remote-delete'], ['other user']);
  const state: PersonalDataState = {
    snapshotComplete: true,
    objects: {
      one: { object_type: 'memory', object_id: 'local-delete', revision: 1, body: {} },
      two: { object_type: 'memory', object_id: 'keep', revision: 1, body: {} },
    },
    outbox: [{ id: 'delete-1', key: 'mutation-1', objectType: 'memory', objectID: 'local-delete', operation: 'delete',
      baseRevision: 1, body: null, status: 'pending', createdAt: 1 }],
    attachments: [], cachedAttachments: [], cursor: { initialized: true, afterSequence: 1 }, syncError: null, lastSyncedAt: null,
  };
  pruneDeletedMemoryHistory(client, 'account-a', { ...state, snapshotComplete: false });
  expect(client.getQueryData(['personal-memory-history', 'account-a', 'remote-delete'])).toBeDefined();
  pruneDeletedMemoryHistory(client, 'account-a', state);
  expect(client.getQueryData(['personal-memory-history', 'account-a', 'local-delete'])).toBeUndefined();
  expect(client.getQueryData(['personal-memory-history', 'account-a', 'remote-delete'])).toBeUndefined();
  expect(client.getQueryData(['personal-memory-history', 'account-a', 'keep'])).toEqual(['keep']);
  expect(client.getQueryData(['personal-memory-history', 'account-b', 'remote-delete'])).toEqual(['other user']);
  client.clear();
});

it('persists changed user data while unrelated queries keep updating', async () => {
  const write = vi.fn().mockResolvedValue({ saved: true });
  Object.defineProperty(window, 'morde', { configurable: true, value: {
    readAssistantQueryCache: vi.fn().mockResolvedValue(null), writeAssistantQueryCache: write,
  } });
  const client = new QueryClient();
  client.setQueryData(['auth', 'me'], { id: 'user-a' });
  render(<DesktopAssistantCacheBootstrap queryClient={client}><div>ready</div></DesktopAssistantCacheBootstrap>);
  await act(async () => {});
  expect(screen.getByText('ready')).toBeInTheDocument();
  act(() => client.setQueryData(['conversation-messages', 'c1'], { pages: ['saved message'] }));
  for (let index = 0; index < 5; index++) {
    await act(async () => {
      client.setQueryData(['transient-poll'], index);
      await vi.advanceTimersByTimeAsync(400);
    });
  }
  expect(write).toHaveBeenCalled();
  expect(write.mock.calls.at(-1)?.[0]).toContain('saved message');
  client.clear();
});
