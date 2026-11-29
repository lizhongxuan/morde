import { describe, expect, it, vi } from 'vitest';
import { newConversationDeliveryObserver, newNativePCFinalDeliveryQueue, reportNativePCFinalDelivery } from './conversation-delivery-observation';

const receipt = { conversationID: 'chat_b2', taskID: 'task_123', revision: 3, messageID: 'msg_789' };

describe('local conversation delivery observation', () => {
  it('emits only receipt metadata, deduped by scoped final message', () => {
    const emit = vi.fn();
    const observe = newConversationDeliveryObserver(emit);
    observe('scope', [{ ...receipt, content: 'not in event' } as typeof receipt]);
    observe('scope', [receipt]);
    expect(emit).toHaveBeenCalledExactlyOnceWith(receipt);
    observe('scope', [{ ...receipt, revision: 4 }]);
    expect(emit).toHaveBeenCalledTimes(2);
  });

  it('clears seen state on scope changes and rejects malformed identities', () => {
    const emit = vi.fn();
    const observe = newConversationDeliveryObserver(emit);
    observe('', [receipt]);
    observe('scope', [{ ...receipt, messageID: 'texto !' }, { ...receipt, revision: -1 }]);
    expect(emit).not.toHaveBeenCalled();
    observe('scope', [receipt]);
    observe('switched', [receipt]);
    expect(emit).toHaveBeenCalledTimes(2);
  });
});

it('sends only scoped identifiers and does not retry an authorization or old-revision rejection', async () => {
  const fetcher = vi.fn(async () => new Response(null, { status: 404 }));
  const lifetime = new AbortController();
  const valid = { conversationID: 'c1234567', taskID: 'q1234567', revision: 0, messageID: 'm1234567' };
  await reportNativePCFinalDelivery(valid, lifetime.signal, () => true, fetcher);
  expect(fetcher).toHaveBeenCalledExactlyOnceWith('/api/conversation-delivery-receipts', expect.objectContaining({
    method: 'POST', credentials: 'same-origin',
    body: JSON.stringify({ conversation_id: 'c1234567', task_id: 'q1234567',
      task_revision: 0, message_id: 'm1234567', surface: 'pc' }),
  }));
  lifetime.abort();
  await reportNativePCFinalDelivery(valid, lifetime.signal, () => true, fetcher);
  expect(fetcher).toHaveBeenCalledTimes(1);
});


const pcReceipt = { conversationID: 'c1234567', taskID: 'q1234567', revision: 1, messageID: 'm1234567' };

it('retries undelivered PC receipts after a reconnect without double-posting accepted or rejected receipts', async () => {
  let visible = true;
  const controller = new AbortController();
  const report = vi.fn(async (item: typeof pcReceipt, _signal: AbortSignal, shown: () => boolean) => {
    expect(shown()).toBe(true);
    if (item.messageID === 'm1234568') return 'declined' as const;
    return report.mock.calls.length < 3 ? 'deferred' as const : 'accepted' as const;
  });
  const queue = newNativePCFinalDeliveryQueue(controller.signal, () => visible, report);
  queue.update([pcReceipt, { ...pcReceipt, messageID: 'm1234568' }]);
  await vi.waitFor(() => expect(report).toHaveBeenCalledTimes(2));
  queue.update([pcReceipt, { ...pcReceipt, messageID: 'm1234568' }]);
  expect(report).toHaveBeenCalledTimes(2);
  visible = false;
  queue.wake();
  expect(report).toHaveBeenCalledTimes(2);
  visible = true;
  queue.wake();
  await vi.waitFor(() => expect(report).toHaveBeenCalledTimes(3));
  queue.wake();
  expect(report.mock.calls.map(([item]) => item.messageID)).toEqual(['m1234567', 'm1234568', 'm1234567']);
});

it('does not retry an old revision or a scope that closed during a request', async () => {
  const controller = new AbortController();
  let release!: (outcome: 'deferred') => void;
  let originalShown!: () => boolean;
  const report = vi.fn((_item: typeof pcReceipt, _signal: AbortSignal, shown: () => boolean) => {
    originalShown = shown;
    return new Promise<'deferred'>((resolve) => { release = resolve; });
  });
  const queue = newNativePCFinalDeliveryQueue(controller.signal, () => true, report);
  queue.update([pcReceipt]);
  expect(originalShown()).toBe(true);
  queue.update([]);
  expect(originalShown()).toBe(false);
  controller.abort();
  release('deferred');
  queue.wake();
  queue.update([{ ...pcReceipt, revision: 2 }]);
  await Promise.resolve();
  expect(report).toHaveBeenCalledTimes(1);
});
