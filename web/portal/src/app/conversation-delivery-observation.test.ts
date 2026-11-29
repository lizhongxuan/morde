import { describe, expect, it, vi } from 'vitest';
import { newConversationDeliveryObserver, reportNativePCFinalDelivery } from './conversation-delivery-observation';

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
