import { IDBFactory } from 'fake-indexeddb';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { bindOutboxConversation, enqueueOutboxMessage, IndexedDBMessageOutbox, messageOutboxScope, type PendingConversationMessage } from './message-outbox';

beforeEach(() => vi.stubGlobal('indexedDB', new IDBFactory()));
afterEach(() => vi.unstubAllGlobals());

function message(id: string): PendingConversationMessage {
  return {
    request: { client_message_id: id, content: id }, actorID: 'u1234567', serviceInstanceID: 'instance-one',
    conversationID: 'c1234567', attachments: [], status: 'pending', createdAt: 1,
  };
}

describe('persistent message outbox', () => {
  it('serializes simultaneous enqueues and keeps the last predecessor after reopening', async () => {
    const storage = new IndexedDBMessageOutbox();
    const scope = messageOutboxScope('u1234567', 'instance-one');
    const [first, second] = await Promise.all([
      enqueueOutboxMessage(storage, scope, message('message-1'), 'server-message'),
      enqueueOutboxMessage(storage, scope, message('message-2'), 'server-message'),
    ]);
    expect(first.request.previous_client_message_id).toBe('server-message');
    expect(second.request.previous_client_message_id).toBe('message-1');
    await storage.update(scope, () => []);

    const reopened = new IndexedDBMessageOutbox();
    const third = await enqueueOutboxMessage(reopened, scope, message('message-3'), 'stale-server-message');
    expect(third.request.previous_client_message_id).toBe('message-2');
    expect((await reopened.read(scope)).map((item) => item.request.client_message_id)).toEqual(['message-3']);
  });

  it('isolates accounts and services and rolls back failed updates and duplicate IDs', async () => {
    const storage = new IndexedDBMessageOutbox();
    const alice = messageOutboxScope('alice', 'instance-one');
    const otherService = messageOutboxScope('alice', 'instance-two');
    const bob = messageOutboxScope('bob', 'instance-one');
    await enqueueOutboxMessage(storage, alice, message('original'));
    await enqueueOutboxMessage(storage, bob, message('bob-message'));
    await expect(storage.update(alice, (items, ordering) => {
      items.splice(0);
      ordering.heads['damaged'] = 'damaged';
      throw new Error('test transaction failure');
    })).rejects.toThrow('test transaction failure');
    await expect(enqueueOutboxMessage(storage, alice, message('original'))).rejects.toThrow('消息编号已存在');
    expect((await storage.read(alice)).map((item) => item.request.client_message_id)).toEqual(['original']);
    expect(await storage.read(otherService)).toEqual([]);
    expect((await storage.read(bob)).map((item) => item.request.client_message_id)).toEqual(['bob-message']);
    expect((await enqueueOutboxMessage(storage, alice, message('next'))).request.previous_client_message_id).toBe('original');
  });

  it('persists a new conversation binding and preserves messages on conflicting rebinding', async () => {
    const storage = new IndexedDBMessageOutbox();
    const scope = 'account-service';
    const draft = { ...message('draft-1'), conversationID: null, conversationCreateKey: 'create-1' };
    await enqueueOutboxMessage(storage, scope, draft);
    await bindOutboxConversation(storage, scope, draft.actorID, 'create-1', 'c1234567');
    const reopened = new IndexedDBMessageOutbox();
    const next = await enqueueOutboxMessage(reopened, scope, { ...draft, request: { client_message_id: 'draft-2', content: 'next' } });
    expect(next.conversationID).toBe('c1234567');
    expect(next.request.previous_client_message_id).toBe('draft-1');
    await expect(bindOutboxConversation(reopened, scope, draft.actorID, 'create-1', 'c7654321'))
      .rejects.toThrow('新会话的本地身份不一致');
    expect((await reopened.read(scope)).map((item) => item.request.client_message_id)).toEqual(['draft-1', 'draft-2']);
  });

  it('reports unavailable storage rather than accepting a message that was not saved', async () => {
    vi.stubGlobal('indexedDB', undefined);
    const storage = new IndexedDBMessageOutbox();
    await expect(storage.read('scope')).rejects.toThrow('不支持离线消息存储');
    await expect(enqueueOutboxMessage(storage, 'scope', message('message-1'))).rejects.toThrow('不支持离线消息存储');
  });
});
