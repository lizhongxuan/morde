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
          !Number.isSafeInteger(revision) || revision < 1) continue;
      const key = JSON.stringify([conversationID, taskID, revision, messageID]);
      if (seen.has(key)) continue;
      seen.add(key);
      if (seen.size > 200) seen.delete(seen.values().next().value!);
      emit({ conversationID, taskID, revision, messageID });
    }
  };
}
