import { IDBFactory } from 'fake-indexeddb';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { IndexedDBMessageVariantOutbox, messageVariantOutboxScope, type PendingMessageVariantOperation } from './message-variant-outbox';

beforeEach(() => vi.stubGlobal('indexedDB', new IDBFactory()));
afterEach(() => vi.unstubAllGlobals());

function operation(key: string): PendingMessageVariantOperation {
  return {
    input: {
      conversationID: 'c1234567', messageID: 'm1234567', action: 'edit_resend', expectedVersion: 1,
      content: '离线编辑', idempotencyKey: key, actorID: 'alice', serviceInstanceID: 'service-a',
    },
    status: 'pending', createdAt: 1,
  };
}

describe('persistent message variant operations', () => {
  it('serializes concurrent updates and recovers the same operations after reopening', async () => {
    const storage = new IndexedDBMessageVariantOutbox();
    const scope = messageVariantOutboxScope('alice', 'service-a');
    await Promise.all([
      storage.update(scope, (items) => [...items, operation('first')]),
      storage.update(scope, (items) => [...items, operation('second')]),
    ]);
    const reopened = new IndexedDBMessageVariantOutbox();
    expect((await reopened.read(scope)).map((item) => item.input.idempotencyKey)).toEqual(['first', 'second']);
    await reopened.update(scope, (items) => items.map((item) => item.input.idempotencyKey === 'second'
      ? { ...item, status: 'unknown', error: '连接中断' } : item));
    expect(await storage.read(scope)).toEqual([operation('first'), { ...operation('second'), status: 'unknown', error: '连接中断' }]);
  });

  it('isolates accounts and services and rolls back an interrupted transaction', async () => {
    const storage = new IndexedDBMessageVariantOutbox();
    const alice = messageVariantOutboxScope('alice', 'service-a');
    const bob = messageVariantOutboxScope('bob', 'service-a');
    const otherService = messageVariantOutboxScope('alice', 'service-b');
    const unknownService = messageVariantOutboxScope('alice', undefined);
    await storage.update(alice, () => [operation('keep')]);
    await storage.update(bob, () => [operation('bob')]);
    await expect(storage.update(alice, (items) => {
      items.splice(0);
      throw new Error('synthetic write interruption');
    })).rejects.toThrow('synthetic write interruption');
    expect(await storage.read(alice)).toEqual([operation('keep')]);
    expect(await storage.read(bob)).toEqual([operation('bob')]);
    expect(await storage.read(otherService)).toEqual([]);
    expect(await storage.read(unknownService)).toEqual([]);
  });

  it('reports unsupported persistent storage instead of treating operations as saved', async () => {
    vi.stubGlobal('indexedDB', undefined);
    const storage = new IndexedDBMessageVariantOutbox();
    await expect(storage.read('scope')).rejects.toThrow('此浏览器不支持离线消息版本操作存储');
    await expect(storage.update('scope', () => [operation('unsaved')])).rejects.toThrow('此浏览器不支持离线消息版本操作存储');
  });
});
