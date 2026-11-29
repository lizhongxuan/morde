import { describe, expect, it, vi } from 'vitest';
import { newConversationDeliveryObserver } from './conversation-delivery-observation';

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
    observe('scope', [{ ...receipt, messageID: 'texto !' }, { ...receipt, revision: 0 }]);
    expect(emit).not.toHaveBeenCalled();
    observe('scope', [receipt]);
    observe('switched', [receipt]);
    expect(emit).toHaveBeenCalledTimes(2);
  });
});
