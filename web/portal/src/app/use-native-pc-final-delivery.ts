import { useEffect, useRef } from 'react';
import { newNativePCFinalDeliveryQueue } from './conversation-delivery-observation';
import type { FinalConversationDelivery } from './conversation-delivery-observation';

export function useNativePCFinalDelivery(scope: string, candidates: readonly FinalConversationDelivery[]) {
  const queue = useRef<ReturnType<typeof newNativePCFinalDeliveryQueue> | null>(null);
  const candidateJSON = JSON.stringify(candidates);
  useEffect(() => {
    if (!scope) return;
    const lifetime = new AbortController();
    const isVisible = () => document.visibilityState === 'visible';
    const current = newNativePCFinalDeliveryQueue(lifetime.signal, isVisible);
    queue.current = current;
    document.addEventListener('visibilitychange', current.wake);
    window.addEventListener('online', current.wake);
    return () => {
      lifetime.abort();
      document.removeEventListener('visibilitychange', current.wake);
      window.removeEventListener('online', current.wake);
      queue.current = null;
    };
  }, [scope]);
  useEffect(() => {
    queue.current?.update(JSON.parse(candidateJSON) as FinalConversationDelivery[]);
  }, [scope, candidateJSON]);
}
