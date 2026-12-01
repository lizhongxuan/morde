import { IDBFactory } from 'fake-indexeddb';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { assistantComposerDraftScope, IndexedDBAssistantDraftStorage, type AssistantComposerDraft } from './assistant-drafts';

beforeEach(() => vi.stubGlobal('indexedDB', new IDBFactory()));
afterEach(() => vi.unstubAllGlobals());

function draft(id: string, content: string): AssistantComposerDraft {
  return { id, conversationID: null, content, modelID: '', hostID: '', mcpConnectorIDs: [], attachments: [], updatedAt: 1 };
}

describe('persistent assistant drafts', () => {
  it('reopens saved drafts and isolates users, services and origins', async () => {
    const storage = new IndexedDBAssistantDraftStorage();
    const alice = assistantComposerDraftScope('instance-one', 'alice', 'https://one.example.test');
    const bob = assistantComposerDraftScope('instance-one', 'bob', 'https://one.example.test');
    const otherService = assistantComposerDraftScope('instance-two', 'alice', 'https://one.example.test');
    const otherOrigin = assistantComposerDraftScope('instance-one', 'alice', 'https://two.example.test');
    await storage.put(alice, draft('draft-1', 'Alice draft'));
    await storage.put(alice, draft('draft-2', 'Second draft'));
    await storage.put(bob, draft('draft-1', 'Bob draft'));

    const reopened = new IndexedDBAssistantDraftStorage();
    expect(await reopened.get(alice, 'draft-1')).toMatchObject({ content: 'Alice draft' });
    expect((await reopened.list(alice)).map((item) => item.id)).toEqual(['draft-1', 'draft-2']);
    expect(await reopened.get(bob, 'draft-1')).toMatchObject({ content: 'Bob draft' });
    expect(await reopened.list(otherService)).toEqual([]);
    expect(await reopened.list(otherOrigin)).toEqual([]);

    await reopened.remove(alice, 'draft-1');
    expect(await storage.get(alice, 'draft-1')).toBeNull();
    expect((await storage.list(alice)).map((item) => item.id)).toEqual(['draft-2']);
    expect(await storage.get(bob, 'draft-1')).toMatchObject({ content: 'Bob draft' });
  });

  it('reports unavailable storage for reading and writing', async () => {
    vi.stubGlobal('indexedDB', undefined);
    const storage = new IndexedDBAssistantDraftStorage();
    await expect(storage.get('scope', 'draft')).rejects.toThrow('不支持本地对话草稿存储');
    await expect(storage.put('scope', draft('draft', 'content'))).rejects.toThrow('不支持本地对话草稿存储');
    await expect(storage.remove('scope', 'draft')).rejects.toThrow('不支持本地对话草稿存储');
  });
});
