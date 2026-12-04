import { afterEach, describe, expect, it, vi } from 'vitest';
import { projectApi } from './project-api';

describe('project API request boundaries', () => {
  afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); });

  it('forwards the project, version, body, and stable retry key for mutations', async () => {
    const requests: Request[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      requests.push(new Request(input, init));
      return Response.json({ id: 'result' });
    }));
    const version = { expected_version: 3 };
    const resource = { kind: 'workspace' as const, resource_id: 'w1234567', ...version };
    const cases = [
      { run: () => projectApi.createProject({ name: 'Alpha' }, 'stable-key'), method: 'POST', path: '/api/projects', body: { name: 'Alpha' } },
      { run: () => projectApi.inviteMember('j1234567', { user_id: 'u1234567', role: 'member', ...version }, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/members', body: { user_id: 'u1234567', role: 'member', ...version } },
      { run: () => projectApi.updateMemberRole('j1234567', 'u1234567', { role: 'viewer', ...version }, 'stable-key'), method: 'PATCH', path: '/api/projects/j1234567/members/u1234567', body: { role: 'viewer', ...version } },
      { run: () => projectApi.removeMember('j1234567', 'u1234567', version, 'stable-key'), method: 'DELETE', path: '/api/projects/j1234567/members/u1234567', body: version },
      { run: () => projectApi.revokeInvitation('j1234567', 'i1234567', version, 'stable-key'), method: 'DELETE', path: '/api/projects/j1234567/invitations/i1234567', body: version },
      { run: () => projectApi.transferOwner('j1234567', { user_id: 'u1234567', ...version }, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/owner-transfer', body: { user_id: 'u1234567', ...version } },
      { run: () => projectApi.addResource('j1234567', resource, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/resources', body: resource },
      { run: () => projectApi.removeResource('j1234567', resource, 'stable-key'), method: 'DELETE', path: '/api/projects/j1234567/resources', body: resource },
      { run: () => projectApi.setBudget('j1234567', { currency: 'USD', limit_micros: 500, ...version }, 'stable-key'), method: 'PUT', path: '/api/projects/j1234567/budget', body: { currency: 'USD', limit_micros: 500, ...version } },
      { run: () => projectApi.createWorkItem('j1234567', { title: 'Investigate', category: 'bug', unassigned: true }, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/work-items', body: { title: 'Investigate', category: 'bug', unassigned: true } },
      { run: () => projectApi.assignWorkItem('j1234567', 'wi1234567', { assignee_id: 'u1234567', ...version }, 'stable-key'), method: 'PATCH', path: '/api/projects/j1234567/work-items/wi1234567', body: { assignee_id: 'u1234567', ...version } },
      { run: () => projectApi.claimWorkItem('j1234567', 'wi1234567', version, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/work-items/wi1234567/claim', body: version },
      { run: () => projectApi.blockWorkItem('j1234567', 'wi1234567', { blocked_reason: 'Waiting', ...version }, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/work-items/wi1234567/block', body: { blocked_reason: 'Waiting', ...version } },
      { run: () => projectApi.resumeWorkItem('j1234567', 'wi1234567', version, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/work-items/wi1234567/resume', body: version },
      { run: () => projectApi.linkWorkItemTask('j1234567', 'wi1234567', { task_id: 'q1234567', ...version }, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/work-items/wi1234567/tasks', body: { task_id: 'q1234567', ...version } },
      { run: () => projectApi.deliverWorkItem('j1234567', 'wi1234567', { task_id: 'q1234567', workspace_id: 'w1234567', revision: 8, ...version }, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/work-items/wi1234567/delivery', body: { task_id: 'q1234567', workspace_id: 'w1234567', revision: 8, ...version } },
      { run: () => projectApi.createProjectConversation('j1234567', { title: 'Discussion' }, 'stable-key'), method: 'POST', path: '/api/projects/j1234567/conversations', body: { title: 'Discussion' } },
    ];
    for (const item of cases) {
      await item.run();
      const request = requests.at(-1)!;
      expect(request.method).toBe(item.method);
      expect(new URL(request.url).pathname).toBe(item.path);
      expect(request.headers.get('Idempotency-Key')).toBe('stable-key');
      expect(await request.json()).toEqual(item.body);
    }
    await projectApi.acceptInvitation('i1234567');
    expect(requests.at(-1)?.headers.get('Idempotency-Key')).toBeTruthy();
  });

  it('reads each page with its project and filter, and rejects repeated cursors', async () => {
    const requests: Request[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = new Request(input, init);
      requests.push(request);
      const cursor = new URL(request.url).searchParams.get('cursor');
      return Response.json(cursor ? { items: [{ id: 'second' }], next_cursor: null } : { items: [{ id: 'first' }], next_cursor: 'next' });
    }));
    const items = await projectApi.workItems('j1234567', true);
    expect(items.map((item) => item.id)).toEqual(['first', 'second']);
    expect(requests.map((request) => {
      const url = new URL(request.url);
      return [url.pathname, url.searchParams.get('limit'), url.searchParams.get('cursor'), url.searchParams.get('include_unassigned')];
    })).toEqual([
      ['/api/projects/j1234567/work-items', '100', null, 'true'],
      ['/api/projects/j1234567/work-items', '100', 'next', 'true'],
    ]);

    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ items: [], next_cursor: 'same' })));
    await expect(projectApi.projects()).rejects.toThrow('分页游标重复');
    expect(fetch).toHaveBeenCalledTimes(2);
  });

  it('rejects project messages without an exact account, service, and receipt', async () => {
    const send = vi.fn(async () => Response.json({ message: { id: 'm1234567', conversation_id: 'c1234567' } }, { status: 202 }));
    vi.stubGlobal('fetch', send);
    expect(() => projectApi.projectConversationMessages('j1234567', 'c1234567', 'client-id', '', 'u1234567')).toThrow('身份尚未确认');
    await expect(projectApi.acceptProjectConversationMessage('j1234567', 'c1234567', { client_message_id: 'client-id', content: 'Hello' }, 'wrong-key', 'service', 'u1234567')).rejects.toThrow('编号');
    await expect(projectApi.projectConversationMessageRetryEligibility('j1234567', 'c1234567', 'm1234567', '', 'u1234567')).rejects.toThrow('身份尚未确认');
    expect(send).not.toHaveBeenCalled();
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ message: { id: 'other', conversation_id: 'c1234567' } }, { status: 202 })));
    await expect(projectApi.cancelProjectConversationMessage('j1234567', 'c1234567', 'm1234567', 'service', 'u1234567')).rejects.toThrow('不匹配');
  });
});
