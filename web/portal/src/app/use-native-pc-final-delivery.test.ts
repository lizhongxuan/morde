import { act, renderHook, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useNativePCFinalDelivery } from './use-native-pc-final-delivery';

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it('retries only displayed receipts after online or foreground, and cleans up on scope change', async () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get');
  visibility.mockReturnValue('hidden');
  const network = vi.fn<typeof fetch>().mockResolvedValueOnce(new Response(null, { status: 401 }))
    .mockResolvedValue(new Response(null, { status: 204 }));
  vi.stubGlobal('fetch', network);
  const receipt = { conversationID: 'c1234567', taskID: 'q1234567', revision: 0, messageID: 'm1234567' };
  const { rerender, unmount } = renderHook(({ scope, candidates }) => useNativePCFinalDelivery(scope, candidates), {
    initialProps: { scope: 'service:user:chat', candidates: [receipt] },
  });
  expect(network).not.toHaveBeenCalled();

  visibility.mockReturnValue('visible');
  await act(async () => document.dispatchEvent(new Event('visibilitychange')));
  await waitFor(() => expect(network).toHaveBeenCalledTimes(1));
  expect(JSON.parse(String(network.mock.calls[0]?.[1]?.body))).toEqual({
    conversation_id: receipt.conversationID, task_id: receipt.taskID, message_id: receipt.messageID,
    task_revision: 0, surface: 'pc',
  });
  await act(async () => window.dispatchEvent(new Event('online')));
  await waitFor(() => expect(network).toHaveBeenCalledTimes(2));

  const originalSignal = network.mock.calls[0]?.[1]?.signal;
  expect(originalSignal?.aborted).toBe(false);
  rerender({ scope: '', candidates: [receipt] });
  expect(originalSignal?.aborted).toBe(true);
  await act(async () => window.dispatchEvent(new Event('online')));
  expect(network).toHaveBeenCalledTimes(2);
  unmount();
});
