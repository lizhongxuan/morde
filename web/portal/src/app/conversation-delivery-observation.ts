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


type ReceiptReportOutcome = 'accepted' | 'declined' | 'deferred';

export async function reportNativePCFinalDelivery(receipt: FinalConversationDelivery, signal: AbortSignal,
  shown: () => boolean, fetcher: typeof fetch = fetch): Promise<ReceiptReportOutcome> {
  const { conversationID, taskID, revision, messageID } = receipt;
  if (!/^c[a-z0-9]{7}$/.test(conversationID) || !/^q[a-z0-9]{7}$/.test(taskID) ||
      !/^m[a-z0-9]{7}$/.test(messageID) || !Number.isSafeInteger(revision) || revision < 0) return 'declined';
  const body = JSON.stringify({
    conversation_id: conversationID, task_id: taskID, task_revision: revision, message_id: messageID, surface: 'pc',
  });
  for (let attempt = 0; attempt < 2 && !signal.aborted && shown(); attempt++) {
    if (attempt) {
      await new Promise((resolve) => setTimeout(resolve, 500));
      if (signal.aborted || !shown()) return 'deferred';
    }
    try {
      const response = await fetcher('/api/conversation-delivery-receipts', {
        method: 'POST', credentials: 'same-origin', signal,
        headers: { 'Content-Type': 'application/json' }, body,
      });
      if (signal.aborted) return 'deferred';
      if (response.status === 204) return 'accepted';
      if (response.status === 401) return 'deferred';
      if (![408, 425, 429, 500, 502, 503, 504].includes(response.status)) return 'declined';
    } catch {
      // Best-effort metadata: no toast, auth redirect, or change to chat status.
    }
  }
  return 'deferred';
}

const finalKey = ({ conversationID, taskID, revision, messageID }: FinalConversationDelivery) =>
  JSON.stringify([conversationID, taskID, revision, messageID]);

// A receipt that could not reach the server does not become "reported". The
// next explicit online/foreground wake can retry; never spin on a failed POST.
export function newNativePCFinalDeliveryQueue(signal: AbortSignal,
  isVisible: () => boolean, report = reportNativePCFinalDelivery) {
  let available = new Map<string, FinalConversationDelivery>();
  const settled = new Set<string>();
  const active = new Set<string>();
  const attempted = new Set<string>();
  let wakeVersion = 0;

  function pump() {
    if (signal.aborted || !isVisible()) return;
    for (const [key, receipt] of available) {
      if (active.size >= 4) break;
      if (active.has(key) || attempted.has(key) || settled.has(key)) continue;
      attempted.add(key);
      active.add(key);
      const runVersion = wakeVersion;
      void report(receipt, signal, () => isVisible() && available.has(key)).then((outcome) => {
        if (!signal.aborted && outcome !== 'deferred') {
          settled.add(key);
          if (settled.size > 200) settled.delete(settled.values().next().value!);
        }
      }).finally(() => {
        active.delete(key);
        // If connectivity returned during an in-flight attempt, give a
        // deferred item the wake it would otherwise miss.
        if (wakeVersion !== runVersion && !settled.has(key)) attempted.delete(key);
        pump();
      });
    }
  }

  return {
    update(candidates: readonly FinalConversationDelivery[]) {
      // The view already limits this to currently applied, authorized
      // candidates. Decode only its newest bounded window per update.
      available = new Map(candidates.slice(-32).map((item) => [finalKey(item), item]));
      for (const key of attempted) if (!available.has(key) && !active.has(key)) attempted.delete(key);
      pump();
    },
    wake() {
      wakeVersion++;
      attempted.clear();
      pump();
    },
  };
}
