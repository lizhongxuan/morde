import { IDBFactory } from 'fake-indexeddb';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getPersonalDataSyncStatus, IndexedDBPersonalDataStorage, PersonalDataStore, subscribePersonalDataSyncStatus, type PersonalObject } from './personal-data-store';

beforeEach(() => vi.stubGlobal('indexedDB', new IDBFactory()));
afterEach(() => vi.unstubAllGlobals());

describe('IndexedDB personal data storage', () => {
  it('persists drafts across store instances while isolating users and service instances', async () => {
    const storage = new IndexedDBPersonalDataStorage();
    const alice = new PersonalDataStore('u_alice', 'https://portal.example.test', storage, 'instance-one');
    const aliceOtherService = new PersonalDataStore('u_alice', 'https://portal.example.test', storage, 'instance-two');
    const bob = new PersonalDataStore('u_bob', 'https://portal.example.test', storage, 'instance-one');
    const profile: PersonalObject = { object_type: 'profile', object_id: 'default', revision: 3, body: { name: 'Confirmed' } };
    await alice.applySnapshot([profile], 8);
    const draft = await alice.queueReplace('profile', 'default', { name: 'Private draft' });
    await bob.queueReplace('profile', 'default', { name: 'Bob draft' });

    const reopened = new PersonalDataStore('u_alice', 'https://portal.example.test', new IndexedDBPersonalDataStorage(), 'instance-one');
    const state = await reopened.read();
    expect(state.cursor).toEqual({ initialized: true, afterSequence: 8 });
    expect(state.outbox).toEqual([expect.objectContaining({ id: draft.id, key: draft.key, body: { name: 'Private draft' } })]);
    expect((await aliceOtherService.read()).outbox).toHaveLength(0);
    expect((await bob.read()).outbox[0]?.body).toEqual({ name: 'Bob draft' });
    expect(await storage.listScopes('https://portal.example.test\u0000u_alice\u0000')).toEqual([alice.scope]);

    state.outbox[0]!.body!.name = 'changed outside storage';
    expect((await reopened.read()).outbox[0]?.body?.name).toBe('Private draft');
  });

  it('rolls back an update whose callback fails and serializes concurrent updates', async () => {
    const storage = new IndexedDBPersonalDataStorage();
    const scope = 'local-scope';
    await storage.update(scope, (state) => ({ ...state, cursor: { initialized: true, afterSequence: 2 } }));
    await expect(storage.update(scope, (state) => {
      state.cursor.afterSequence = 999;
      throw new Error('local write failed');
    })).rejects.toThrow('local write failed');
    expect((await storage.read(scope)).cursor.afterSequence).toBe(2);

    await Promise.all(Array.from({ length: 5 }, () => storage.update(scope, (state) => ({
      ...state, cursor: { initialized: true, afterSequence: state.cursor.afterSequence + 1 },
    }))));
    expect((await storage.read(scope)).cursor.afterSequence).toBe(7);
  });

  it('keeps a conflicting draft and its original idempotency key after reopening', async () => {
    const storage = new IndexedDBPersonalDataStorage();
    const store = new PersonalDataStore('u_conflict', 'https://portal.example.test', storage, 'instance-one');
    await store.applySnapshot([{ object_type: 'profile', object_id: 'default', revision: 2, body: { name: 'Before' } }], 1);
    const draft = await store.queueReplace('profile', 'default', { name: 'Local change' });
    await store.applyRemote({ object_type: 'profile', object_id: 'default', revision: 3, body: { name: 'Remote change' } }, 'profile', 'default');

    const reopened = new PersonalDataStore('u_conflict', 'https://portal.example.test', new IndexedDBPersonalDataStorage(), 'instance-one');
    expect((await reopened.read()).outbox[0]).toMatchObject({ id: draft.id, key: draft.key, status: 'conflict', body: { name: 'Local change' } });
    expect((await reopened.visibleObjects())[0]?.body.name).toBe('Local change');
  });

  it('fails without modifying data when IndexedDB is unavailable', async () => {
    vi.stubGlobal('indexedDB', undefined);
    const storage = new IndexedDBPersonalDataStorage();
    await expect(storage.read('scope')).rejects.toThrow('此浏览器不支持离线数据存储');
    await expect(storage.update('scope', (state) => state)).rejects.toThrow('此浏览器不支持离线数据存储');
    await expect(storage.listScopes('scope')).rejects.toThrow('此浏览器不支持离线数据存储');
  });

  it('reports pending data only to listeners for the same account and service', async () => {
    const origin = 'https://portal.example.test';
    const listener = vi.fn();
    const unsubscribe = subscribePersonalDataSyncStatus('u_alice', listener, origin, 'instance-one');
    try {
      await vi.waitFor(() => expect(listener).toHaveBeenCalledWith({ pendingCount: 0, conflictCount: 0 }));
      const store = new PersonalDataStore('u_alice', origin, new IndexedDBPersonalDataStorage(), 'instance-one');
      await store.queueReplace('profile', 'default', { name: 'draft' });
      expect(listener).toHaveBeenLastCalledWith({ pendingCount: 1, conflictCount: 0 });
      expect(await getPersonalDataSyncStatus('u_bob', origin, 'instance-one')).toEqual({ pendingCount: 0, conflictCount: 0 });
      expect(await getPersonalDataSyncStatus('u_alice', origin, 'instance-two')).toEqual({ pendingCount: 0, conflictCount: 0 });
    } finally {
      unsubscribe();
    }
  });
});
