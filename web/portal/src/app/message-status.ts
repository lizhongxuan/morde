import type { components } from '../api/schema';

type ConversationMessage = components['schemas']['ConversationMessage'];

export const taskConversationPrivacyBlockedText = '会话因隐私设置变化而中断，任务结果未投递到聊天。请新建空白会话并重新描述你的请求。';

export function taskConversationPrivacyBlocked(task: { conversation_delivery_blocked_reason?: string | null } | null | undefined): boolean {
  return task?.conversation_delivery_blocked_reason === 'privacy_context_blocked';
}

export function routingStatusText(status: ConversationMessage['routing_status']): string | null {
  if (status === 'pending') return '已受理，等待处理';
  if (status === 'processing') return '正在处理消息';
  if (status === 'waiting_user') return '等待补充或确认';
  if (status === 'waiting_adjustment') return '已收到修改，等待调整';
  if (status === 'failed') return '消息处理失败';
  return null;
}

/** Keep routine routing receipts out of the user bubble; Task cards show actionable Task state separately. */
export function userVisibleRoutingStatusText(status: ConversationMessage['routing_status']): string | null {
  if (status === 'pending') return '已收到，正在等待处理';
  if (status === 'processing') return 'Agent 正在理解你的请求';
  if (status === 'waiting_adjustment') return '已收到修改，正在更新任务';
  return null;
}

export function deliveryStatusText(status: ConversationMessage['delivery_status'] | undefined): string {
  if (status === 'pending') return '已发送，等待处理';
  if (status === 'applied') return '已发送';
  return '已发送，处理状态待确认';
}

export function routingFailureText(reason: ConversationMessage['routing_failure_reason']): string {
  // This route category also covers provider errors and timeouts; it does not
  // establish that the model is unavailable or that the user is out of quota.
  if (reason === 'model_unavailable') return '暂时无法确定具体原因';
  if (reason === 'runtime_unavailable') return '云端执行服务暂时不可用';
  if (reason === 'routing_context_unavailable') return '暂时无法获取完整的会话上下文';
  if (reason === 'partial_reply_interrupted') return '回复已中断，已显示的内容可能不完整。请新建空白会话并重新描述你的请求。';
  if (reason === 'privacy_context_reset_required') return '当前会话无法继续处理新消息。请新建空白会话并重新描述你的请求。';
  if (reason === 'message_too_long') return '消息及上下文超过当前模型输入上限，原文已保留；请缩短后重新发送。';
  return '暂时无法完成消息处理';
}
