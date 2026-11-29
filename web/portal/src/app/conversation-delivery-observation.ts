// A local diagnostic signal: the focused renderer applied the final message.
// It is not evidence that a human read it, and never transmits network data.
export const conversationFinalAppliedEvent = 'morde:conversation-final-applied';

export type FinalConversationDelivery = {
  conversationID: string;
  taskID: string;
  revision: number;
  messageID: string;
};

const opaqueID = /^[A-Za-z0-9_-]{1,128}$/;

export function newConversationDeliveryObserver(emit: (receipt: FinalConversationDelivery) => void) {
  let selectedScope = '';
  const seen = new Set<string>();

  return (scope: string, candidates: readonly FinalConversationDelivery[]) => {
    if (selectedScope !== scope) {
      selectedScope = scope;
      seen.clear();
    }
    if (!scope) return;
    for (const item of candidates) {
      const { conversationID, taskID, revision, messageID } = item;
      if (![conversationID, taskID, messageID].every((id) => opaqueID.test(id)) ||
          !Number.isSafeInteger(revision) || revision < 0) continue;
      const key = JSON.stringify([conversationID, taskID, revision, messageID]);
      if (seen.has(key)) continue;
      seen.add(key);
      if (seen.size > 200) seen.delete(seen.values().next().value!);
      emit({ conversationID, taskID, revision, messageID });
    }
  };
}


export async function reportNativePCFinalDelivery(receipt: FinalConversationDelivery, signal: AbortSignal,
  shown: () => boolean, fetcher: typeof fetch = fetch): Promise<void> {
  const { conversationID, taskID, revision, messageID } = receipt;
  if (!/^c[a-z0-9]{7}$/.test(conversationID) || !/^q[a-z0-9]{7}$/.test(taskID) ||
      !/^m[a-z0-9]{7}$/.test(messageID) || !Number.isSafeInteger(revision) || revision < 0) return;
  const body = JSON.stringify({
    conversation_id: conversationID, task_id: taskID, task_revision: revision, message_id: messageID, surface: 'pc',
  });
  for (let attempt = 0; attempt < 2 && !signal.aborted && shown(); attempt++) {
    if (attempt) {
      await new Promise((resolve) => setTimeout(resolve, 500));
      if (signal.aborted || !shown()) return;
    }
    try {
      const response = await fetcher('/api/conversation-delivery-receipts', {
        method: 'POST', credentials: 'same-origin', signal,
        headers: { 'Content-Type': 'application/json' }, body,
      });
      if (response.status === 204 || ![408, 425, 429, 500, 502, 503, 504].includes(response.status)) return;
    } catch {
      // Best-effort metadata: no toast, auth redirect, or change to chat status.
    }
  }
}
