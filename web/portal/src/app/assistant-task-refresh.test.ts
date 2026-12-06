import { describe, expect, it } from 'vitest';
import { assistantTaskDetailInterval, assistantTaskListInterval, assistantTaskPreviewNeedsDetail } from './assistant-task-refresh';

const task = (status: string, result_message_pending = false) => ({ status, conversation_id: 'this-chat', result_message_pending });

describe('PC task refresh policy', () => {
  it('uses a low-frequency fallback and relies on the event stream while connected', () => {
    expect(assistantTaskDetailInterval(task('running'), false, false, 'this-chat', false)).toBe(5000);
    expect(assistantTaskDetailInterval(task('running'), false, true, 'this-chat', false)).toBe(false);
    expect(assistantTaskDetailInterval(task('running'), false, true, 'this-chat', true)).toBe(5000);
    expect(assistantTaskDetailInterval(task('running'), false, false, 'other-chat', false)).toBe(15000);
  });

  it('keeps terminal delivery fast until the reply is committed, then stops', () => {
    expect(assistantTaskDetailInterval(task('completed', true), false, true, 'this-chat', false)).toBe(3000);
    expect(assistantTaskDetailInterval(task('completed', true), false, false, 'other-chat', false)).toBe(10000);
    expect(assistantTaskDetailInterval(task('completed', true), false, false, 'other-chat', true)).toBe(3000);
    expect(assistantTaskDetailInterval(task('completed'), false, true, 'this-chat', false)).toBe(false);
  });

  it('still discovers approval and paused task updates without a tight loop', () => {
    expect(assistantTaskDetailInterval(task('waiting_user'), false, false, 'this-chat', false)).toBe(10000);
    expect(assistantTaskDetailInterval(task('paused'), false, false, 'this-chat', false)).toBe(30000);
    expect(assistantTaskDetailInterval(undefined, false, false, 'this-chat', false)).toBe(5000);
    expect(assistantTaskDetailInterval(task('running'), true, true, 'this-chat', true)).toBe(false);
  });

  it('slows idle list polling and uses settled previews without extra details', () => {
    expect(assistantTaskListInterval([task('completed'), task('paused')], false)).toBe(60000);
    expect(assistantTaskListInterval([task('completed'), task('queued')], false)).toBe(15000);
    expect(assistantTaskListInterval([task('waiting_user')], false)).toBe(15000);
    expect(assistantTaskListInterval([task('running')], true)).toBe(false);
    expect(assistantTaskPreviewNeedsDetail('failed')).toBe(false);
    expect(assistantTaskPreviewNeedsDetail('waiting_user')).toBe(true);
  });
});
