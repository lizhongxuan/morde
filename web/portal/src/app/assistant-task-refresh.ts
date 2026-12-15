// Live events are the primary signal. Polling repairs missed events and keeps
// the task the user is viewing current even when its event stream is connected.
const terminal = new Set(['completed', 'failed', 'cancelled']);
const changing = new Set(['queued', 'running', 'pausing', 'cancelling']);
type TaskScope = { status: string; conversation_id: string; result_message_pending?: boolean };

export function assistantTaskDetailInterval(task: TaskScope | undefined, inaccessible: boolean,
  connected: boolean, conversationID: string | null | undefined, selected: boolean): number | false {
  if (inaccessible) return false;
  if (!task) return 5_000;
  const foreground = selected || task.conversation_id === conversationID;
  if (task.result_message_pending) return foreground ? 3_000 : 10_000;
  if (terminal.has(task.status)) return false;
  // A connected event stream can miss a final authorization or cancellation
  // fence. Keep the selected active task on a bounded fallback poll.
  if (selected && changing.has(task.status)) return 5_000;
  if (connected) return false;
  if (task.status === 'waiting_user') return foreground ? 10_000 : 30_000;
  if (changing.has(task.status)) return foreground ? 5_000 : 15_000;
  return 30_000;
}

export function assistantTaskListInterval(items: readonly { status: string }[] | undefined, inaccessible: boolean): number | false {
  if (inaccessible) return false;
  return items?.some((task) => changing.has(task.status) || task.status === 'waiting_user') ? 15_000 : 60_000;
}

export function assistantTaskPreviewNeedsDetail(status: string): boolean {
  return !terminal.has(status);
}
