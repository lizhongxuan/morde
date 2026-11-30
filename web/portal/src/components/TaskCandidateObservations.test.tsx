import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { portalApi } from '../app/api';
import type { TaskCandidateObservation } from '../app/api';
import type { components } from '../api/schema';
import { TaskCandidateObservations } from './TaskCandidateObservations';

type Task = components['schemas']['Task'];

function candidateTask(revision = 4): Task {
  return {
    id: 'q1234567', owner_id: 'u1234567', initiator_id: 'u1234567', workspace_id: 'w1234567',
    current_revision: revision, desired_revision: revision, workspace_checkpoint_revision: 8,
    plan: {
      task_revision: revision, revision: 2, goal: '检查列表交互', cost_estimate_state: 'unknown', created_at: '2026-12-01T00:00:00Z',
      steps: [{ id: 'ui_check', title: '检查列表状态', description: '', depends_on: [], outputs: [], completion_criteria: [], status: 'completed',
        verification_applicability: 'check', verification_check: { kind: 'other', basis: 'required', command: '手动检查列表', coverage_paths: ['src/'] ,
          requirement_ids: ['requirement-list'] } }],
      requirement_manifest: { version: 1, digest: 'a'.repeat(64), obligations: [{ id: 'requirement-list', statement: '正常、空和错误状态可理解', kind: 'other',
        scope_mode: 'targeted', coverage_paths: ['src/'], source: { kind: 'user_message', message_id: 'm1234567', content_sha256: 'b'.repeat(64) } }] },
    },
    artifacts: [{ id: 'a1234567', step_id: 's1234567', label: '检查截图.png', path: 'evidence/list.png', media_type: 'image/png',
      workspace_id: 'w1234567', workspace_revision: 8, size_bytes: 256, sha256: 'c'.repeat(64), verified: true,
      batch_item_id: null, batch_attempt: 1, created_at: '2026-12-01T00:00:00Z' }],
    steps: [],
  } as unknown as Task;
}

function candidateObservation(overrides: Partial<TaskCandidateObservation> = {}): TaskCandidateObservation {
  return {
    id: 1, task_id: 'q1234567', owner_id: 'u1234567', observer_id: 'u1234567', client_installation_id: 'ci1234567',
    client_platform: 'desktop', task_revision: 4, plan_revision: 2, requirement_id: 'requirement-list',
    requirement_manifest_sha256: 'a'.repeat(64), workspace_id: 'w1234567', workspace_revision: 8,
    workspace_manifest_sha256: 'd'.repeat(64), client_event_id: 'event-1', client_build_identity: 'morde-pc',
    client_build_identity_status: 'client_reported_unverified', surface: 'morde-pc', input_action: '打开正常列表和筛选',
    expected_postcondition: '正常列表、空结果和错误提示能区分', observed_result: 'pass',
    evidence_ref: { kind: 'artifact', id: 'a1234567' }, source: 'user_client_observation', observed_at: '2026-12-01T00:01:00Z',
    ...overrides,
  };
}

function renderPanel(task = candidateTask()) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(<QueryClientProvider client={queryClient}><TaskCandidateObservations task={task} actorID="u1234567" /></QueryClientProvider>);
}

describe('TaskCandidateObservations', () => {
  afterEach(() => { cleanup(); vi.restoreAllMocks(); });

  it('records a user observation against the current requirement, candidate evidence and explicit client fence', async () => {
    const saved = candidateObservation({ input_action: '点开筛选并清空搜索词', expected_postcondition: '筛选项可还原完整列表' });
    const read = vi.spyOn(portalApi, 'taskCandidateObservations').mockResolvedValueOnce({ items: [], truncated: false })
      .mockResolvedValue({ items: [saved], truncated: false });
    const record = vi.spyOn(portalApi, 'recordTaskCandidateObservation').mockResolvedValue({ item: saved, replayed: false });
    const user = userEvent.setup();
    renderPanel();

    expect(await screen.findByText(/当前候选尚无观察记录/u)).toBeInTheDocument();
    expect(screen.getByText(/不是可信 Runner 回执/u)).toBeInTheDocument();
    expect(read).toHaveBeenCalledWith('q1234567', 4, 2);
    await user.type(screen.getByLabelText('完成的真实输入/操作'), '点开筛选并清空搜索词');
    await user.type(screen.getByLabelText('预期的可观察结果'), '筛选项可还原完整列表');
    await user.selectOptions(screen.getByLabelText('实际观察'), 'pass');
    await user.click(screen.getByRole('button', { name: '保存当前候选观察' }));

    await waitFor(() => expect(record).toHaveBeenCalledTimes(1));
    const [taskID, request] = record.mock.calls[0]!;
    expect(taskID).toBe('q1234567');
    expect(request).toMatchObject({ task_id: 'q1234567', task_revision: 4, plan_revision: 2,
      requirement_id: 'requirement-list', client_build_identity: 'morde-pc', surface: 'morde-pc',
      input_action: '点开筛选并清空搜索词', expected_postcondition: '筛选项可还原完整列表', observed_result: 'pass',
      evidence_ref: { kind: 'artifact', id: 'a1234567' } });
    expect(request.client_event_id).toBeTruthy();
    expect(await screen.findByText('操作：点开筛选并清空搜索词')).toBeInTheDocument();
    expect(screen.getByText(/构建“morde-pc”未经验证/u)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '打开候选产物 a1234567' })).toHaveAttribute('href', '/api/tasks/q1234567/artifacts/a1234567/content');
    expect(screen.queryByText('任务核验摘要：通过')).not.toBeInTheDocument();
  });

  it('does not load or record observations while the Task revision is changing', async () => {
    const task = candidateTask(4);
    task.desired_revision = 5;
    const read = vi.spyOn(portalApi, 'taskCandidateObservations');
    const record = vi.spyOn(portalApi, 'recordTaskCandidateObservation');
    renderPanel(task);

    expect(screen.getByText(/Task 或计划修订正在变化/u)).toBeInTheDocument();
    expect(read).not.toHaveBeenCalled();
    expect(record).not.toHaveBeenCalled();
  });

  it('hides stale observations from another candidate revision', async () => {
    const read = vi.spyOn(portalApi, 'taskCandidateObservations').mockResolvedValue({
      items: [candidateObservation({ task_revision: 3 })], truncated: false,
    });
    renderPanel();

    expect(await screen.findByRole('alert')).toHaveTextContent('响应与当前 Task、计划或 Workspace 候选不一致');
    expect(screen.queryByText('操作：打开正常列表和筛选')).not.toBeInTheDocument();
    expect(read).toHaveBeenCalledWith('q1234567', 4, 2);
  });

  it('reports the server history cap instead of implying the list is complete', async () => {
    vi.spyOn(portalApi, 'taskCandidateObservations').mockResolvedValue({
      items: [candidateObservation()], truncated: true,
    });
    renderPanel();

    expect(await screen.findByText(/候选观察历史超过服务端返回上限/u)).toBeInTheDocument();
    expect(screen.getByText('操作：打开正常列表和筛选')).toBeInTheDocument();
  });
});
