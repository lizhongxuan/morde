import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MemoryRouter, Route, Routes } from 'react-router';
import { AuthProvider } from '../../app/auth';
import type { PortalUser } from '../../app/types';
import { portalApi } from '../../app/api';
import { ToastNoticeCenter, ToastProvider } from '../../app/toast';
import { AdminRecords } from './AdminRecords';

type Access = Awaited<ReturnType<typeof portalApi.adminRecordAccess>>;
type Settings = Awaited<ReturnType<typeof portalApi.adminRecordSettings>>;
type RecordPage = Awaited<ReturnType<typeof portalApi.adminRecords>>;
type RecordItem = RecordPage['items'][number];

const fullRecordConsent: Access['consents'][number] = { owner_id: 'uowner01', purpose: 'full_record', enabled: false, version: 0, updated_at: '' };
const sampleConsent: Access['consents'][number] = { owner_id: 'uowner01', purpose: 'training_contribution', enabled: false, version: 0, updated_at: '' };
const defaultAccess: Access = { capabilities: [], consents: [fullRecordConsent, sampleConsent] };
const defaultSettings: Settings = {
  owner_id: 'uowner01',
  consents: defaultAccess.consents,
  quota: { owner_id: 'uowner01', retention_days: 30, limit_bytes: 1_073_741_824, used_bytes: 0, reserved_bytes: 0, version: 1, updated_at: '2026-11-02T00:00:00Z' },
  grants: [],
};
const oneRecord: RecordItem = {
  id: 'vrecord1', owner_id: 'uowner01', purpose: 'full_record', kind: 'turn', consent_version: 1,
  created_at: '2026-11-01T00:00:00Z', expires_at: '2026-12-01T00:00:00Z', payload_bytes: 32,
  attachment_bytes: 8, attachment_count: 1, state: 'active',
};

function renderPage(role: PortalUser['role']) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.spyOn(portalApi, 'me').mockResolvedValue({ id: 'uadmin01', name: 'admin', role, must_change_password: false } as never);
  return render(<QueryClientProvider client={client}><AuthProvider><ToastProvider><ToastNoticeCenter autoOpenErrors overlay /><MemoryRouter initialEntries={['/admin/users/uowner01/records']}><Routes>
    <Route path="/admin/users/:id/records" element={<AdminRecords />} />
  </Routes></MemoryRouter></ToastProvider></AuthProvider></QueryClientProvider>);
}

describe('admin records', () => {
  afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

  it('shows default-off consent and skips record reads', async () => {
    const records = vi.spyOn(portalApi, 'adminRecords').mockResolvedValue({ items: [], next_before: '' });
    vi.spyOn(portalApi, 'adminRecordAccess').mockResolvedValue(defaultAccess);
    vi.spyOn(portalApi, 'adminRecordSettings').mockResolvedValue(defaultSettings);
    renderPage('super_admin');

    expect(await screen.findByRole('heading', { name: '记录与样本' })).toBeInTheDocument();
    expect(await screen.findByText('用户同意状态')).toBeInTheDocument();
    expect(screen.getAllByText('默认关闭')).toHaveLength(2);
    expect(await screen.findByText('当前管理员没有查看记录的授权。')).toBeInTheDocument();
    expect(screen.getByText('记录额度')).toBeInTheDocument();
    expect(records).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: /开启同意|设置同意/ })).not.toBeInTheDocument();
  });

  it('does not request or expose records without view capability', async () => {
    const records = vi.spyOn(portalApi, 'adminRecords').mockResolvedValue({ items: [oneRecord], next_before: '' });
    vi.spyOn(portalApi, 'adminRecordAccess').mockResolvedValue({
      capabilities: [],
      consents: [{ ...fullRecordConsent, enabled: true, version: 1, updated_at: '2026-11-01T00:00:00Z' }, sampleConsent],
    });
    const settings = vi.spyOn(portalApi, 'adminRecordSettings').mockResolvedValue(defaultSettings);
    renderPage('admin');

    expect(await screen.findByText('当前管理员没有查看记录的授权。')).toBeInTheDocument();
    expect(records).not.toHaveBeenCalled();
    expect(settings).not.toHaveBeenCalled();
    expect(screen.queryByText(oneRecord.id)).not.toBeInTheDocument();
  });

  it('allows view only when granted and keeps attachment, export, and delete controls separate', async () => {
    const user = userEvent.setup();
    vi.spyOn(portalApi, 'adminRecordAccess').mockResolvedValue({
      capabilities: ['view'],
      consents: [{ ...fullRecordConsent, enabled: true, version: 1, updated_at: '2026-11-01T00:00:00Z' }, sampleConsent],
    });
    vi.spyOn(portalApi, 'adminRecords').mockResolvedValue({ items: [oneRecord], next_before: '' });
    vi.spyOn(portalApi, 'adminRecord').mockResolvedValue({ metadata: oneRecord, payload: 'synthetic record body' });
    const attachments = vi.spyOn(portalApi, 'adminRecordAttachments').mockResolvedValue({ items: [] });
    const exportRecord = vi.spyOn(portalApi, 'adminRecordExport').mockResolvedValue(new Blob(['{}'], { type: 'application/json' }));
    const deleteRecord = vi.spyOn(portalApi, 'deleteAdminRecord').mockResolvedValue({ state: 'pending' } as never);
    renderPage('admin');

    await user.click(await screen.findByRole('button', { name: `查看 ${oneRecord.id}` }));
    expect(await screen.findByText('synthetic record body')).toBeInTheDocument();
    expect(screen.getByText('当前管理员没有附件权限。')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '导出 JSON' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '删除记录' })).not.toBeInTheDocument();
    expect(attachments).not.toHaveBeenCalled();
    expect(exportRecord).not.toHaveBeenCalled();
    expect(deleteRecord).not.toHaveBeenCalled();
  });

  it('requires a second confirmation before deleting an authorized record', async () => {
    const user = userEvent.setup();
    vi.spyOn(portalApi, 'adminRecordAccess').mockResolvedValue({
      capabilities: ['view', 'delete'],
      consents: [{ ...fullRecordConsent, enabled: true, version: 1, updated_at: '2026-11-01T00:00:00Z' }, sampleConsent],
    });
    vi.spyOn(portalApi, 'adminRecords').mockResolvedValue({ items: [oneRecord], next_before: '' });
    vi.spyOn(portalApi, 'adminRecord').mockResolvedValue({ metadata: oneRecord, payload: 'synthetic record body' });
    const remove = vi.spyOn(portalApi, 'deleteAdminRecord').mockResolvedValue({ state: 'pending' } as never);
    renderPage('admin');

    await user.click(await screen.findByRole('button', { name: `查看 ${oneRecord.id}` }));
    await screen.findByText('synthetic record body');
    await user.click(screen.getByRole('button', { name: '删除记录' }));
    expect(remove).not.toHaveBeenCalled();
    expect(screen.getByRole('group', { name: '确认删除记录' })).toHaveTextContent('不能撤销');
    await user.click(screen.getByRole('button', { name: '确认删除记录' }));
    await waitFor(() => expect(remove).toHaveBeenCalledWith('uowner01', oneRecord.id));
  });

  it('does not load records when the user has not enabled the relevant consent', async () => {
    vi.spyOn(portalApi, 'adminRecordAccess').mockResolvedValue({ ...defaultAccess, capabilities: ['view'] });
    const records = vi.spyOn(portalApi, 'adminRecords').mockResolvedValue({ items: [oneRecord], next_before: '' });
    renderPage('admin');

    expect(await screen.findByText('此类别的记录同意默认关闭，当前没有可访问的记录。')).toBeVisible();
    expect(records).not.toHaveBeenCalled();
    expect(screen.queryByText(oneRecord.id)).not.toBeInTheDocument();
  });

  it('submits quota changes with the current version and manages individual grants', async () => {
    const user = userEvent.setup();
    const grant = {
      owner_id: 'uowner01', admin_id: 'uadmin02', capability: 'view' as const, granted: true,
      granted_by: 'uadmin01', version: 1, updated_at: '2026-11-01T00:00:00Z',
    };
    vi.spyOn(portalApi, 'adminRecordAccess').mockResolvedValue(defaultAccess);
    vi.spyOn(portalApi, 'adminRecordSettings').mockResolvedValue({ ...defaultSettings, grants: [grant] });
    const quota = vi.spyOn(portalApi, 'updateRecordQuota').mockResolvedValue(defaultSettings.quota);
    const updateGrant = vi.spyOn(portalApi, 'updateRecordGrant').mockResolvedValue(grant);
    renderPage('super_admin');

    const days = await screen.findByLabelText('保留天数');
    await user.clear(days);
    await user.type(days, '90');
    const limit = screen.getByLabelText('总额度（字节）');
    await user.clear(limit);
    await user.type(limit, '2048');
    await user.click(screen.getByRole('button', { name: '保存记录额度' }));
    await waitFor(() => expect(quota).toHaveBeenCalledWith('uowner01', { retention_days: 90, limit_bytes: 2048, expected_version: 1 }));

    await user.type(screen.getByLabelText('管理员账号 ID'), ' uadmin03 ');
    await user.selectOptions(screen.getByLabelText('权限'), 'export');
    await user.selectOptions(screen.getByLabelText('状态'), 'revoked');
    await user.click(screen.getByRole('button', { name: '更新授权' }));
    await waitFor(() => expect(updateGrant).toHaveBeenCalledWith('uowner01', { admin_id: 'uadmin03', capability: 'export', granted: false }));
    await user.click(screen.getByRole('button', { name: '撤销' }));
    await waitFor(() => expect(updateGrant).toHaveBeenCalledWith('uowner01', { admin_id: 'uadmin02', capability: 'view', granted: false }));
    expect(screen.queryByRole('button', { name: /开启同意|设置同意/ })).not.toBeInTheDocument();
  });

  it('loads and downloads only authorized record attachments and exports', async () => {
    const user = userEvent.setup();
    vi.spyOn(portalApi, 'adminRecordAccess').mockResolvedValue({
      capabilities: ['view', 'attachment', 'export'],
      consents: [{ ...fullRecordConsent, enabled: true, version: 1 }, sampleConsent],
    });
    vi.spyOn(portalApi, 'adminRecords').mockResolvedValue({ items: [oneRecord], next_before: '' });
    vi.spyOn(portalApi, 'adminRecord').mockResolvedValue({ metadata: oneRecord, payload: { text: 'test content' } });
    vi.spyOn(portalApi, 'adminRecordAttachments').mockResolvedValue({ items: [{
      id: 'a1234567', record_id: oneRecord.id, file_name: 'fixture.txt', media_type: 'text/plain', size_bytes: 8, sha256: 'a'.repeat(64),
    }] });
    const attachment = vi.spyOn(portalApi, 'adminRecordAttachment').mockResolvedValue(new Blob(['fixture']));
    const exportRecord = vi.spyOn(portalApi, 'adminRecordExport').mockResolvedValue(new Blob(['{}']));
    const createObjectURL = vi.fn().mockReturnValue('blob:local-fixture');
    const revokeObjectURL = vi.fn();
    class LocalURL extends URL {
      static createObjectURL = createObjectURL;
      static revokeObjectURL = revokeObjectURL;
    }
    vi.stubGlobal('URL', LocalURL);
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    renderPage('admin');

    await user.click(await screen.findByRole('button', { name: `查看 ${oneRecord.id}` }));
    expect(await screen.findByText('fixture.txt · 8 B')).toBeVisible();
    expect(screen.getByText(/test content/)).toBeVisible();
    expect(screen.queryByRole('button', { name: '删除记录' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '下载到本机' }));
    await waitFor(() => expect(attachment).toHaveBeenCalledWith('uowner01', oneRecord.id, 'a1234567'));
    await user.click(screen.getByRole('button', { name: '导出 JSON' }));
    await waitFor(() => expect(exportRecord).toHaveBeenCalledWith('uowner01', oneRecord.id));
    await waitFor(() => expect(revokeObjectURL).toHaveBeenCalledTimes(2));
    expect(createObjectURL).toHaveBeenCalledTimes(2);
    expect(click).toHaveBeenCalledTimes(2);
  });

  it('does not request record data when the access check fails', async () => {
    const access = vi.spyOn(portalApi, 'adminRecordAccess').mockRejectedValue(new Error('权限服务不可用'));
    const records = vi.spyOn(portalApi, 'adminRecords').mockResolvedValue({ items: [], next_before: '' });
    renderPage('admin');

    expect(await screen.findByRole('alert')).toHaveTextContent('权限服务不可用');
    expect(records).not.toHaveBeenCalled();
    expect(access).toHaveBeenCalledOnce();
  });
});
