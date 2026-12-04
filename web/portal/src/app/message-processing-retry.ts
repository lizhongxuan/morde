import { newIdempotencyKey } from './api';

export function retryEligibilityNeedsRefresh(eligibility: { retry_eligible: boolean; retry_reason: string } | undefined): boolean {
  return eligibility?.retry_eligible === false &&
    ['route_not_failed', 'route_processing', 'task_already_created'].includes(eligibility.retry_reason);
}

function storageKey(instanceID: string, actorID: string, projectID: string, conversationID: string, messageID: string) {
  return `morde:message-processing-retry:${instanceID}:${actorID}:${projectID}:${conversationID}:${messageID}`;
}

// Persist before dispatch so a lost response can be reconciled with the same key.
export function processingRetryKey(instanceID: string, actorID: string, projectID: string, conversationID: string, messageID: string): string {
  const name = storageKey(instanceID, actorID, projectID, conversationID, messageID);
  const existing = localStorage.getItem(name);
  if (existing) return existing;
  const key = newIdempotencyKey();
  localStorage.setItem(name, key);
  return key;
}

export function clearProcessingRetryKey(instanceID: string, actorID: string, projectID: string, conversationID: string, messageID: string) {
  localStorage.removeItem(storageKey(instanceID, actorID, projectID, conversationID, messageID));
}
