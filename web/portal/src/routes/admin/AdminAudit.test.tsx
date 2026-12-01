import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { portalApi } from '../../app/api';
import { getDesktopDownloads, type DesktopDownloads } from '../../app/desktopDownloads';
import { ToastNoticeCenter, ToastProvider } from '../../app/toast';
import { AdminAudit } from './AdminAudit';

vi.mock('../../app/desktopDownloads', () => ({
  desktopCapabilityNames: { install: '原生安装', launch_idle_network: '启动与闲置网络', user_web_workbench: 'PC 客户端与云端电脑', workspace_sync_recovery: 'Workspace 同步与恢复', update: '更新', uninstall: '卸载' },
  getDesktopDownloads: vi.fn(),
}));

const downloads: DesktopDownloads = { version: '0.1.0', artifacts: [{
  platform: 'macos', architecture: 'arm64', filename: 'morde-pc-0.1.0-macos-arm64.dmg',
  download_url: '/downloads/files/morde-pc-0.1.0-macos-arm64.dmg', bytes: 1, sha256: 'a'.repeat(64),
  acceptance: { status: 'verified', verified_at: '2026-11-15T00:00:00.000Z', evidence_ref: 'local-acceptance-001',
    signature_status: 'signed_and_notarized', capabilities: ['install', 'launch_idle_network', 'user_web_workbench', 'workspace_sync_recovery', 'update', 'uninstall'] },
}] };

describe('admin desktop release downloads', () => {
  afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.clearAllMocks(); });

  it('exposes a local link for a verified package without starting a download', async () => {
    vi.spyOn(portalApi, 'audit').mockResolvedValue({ items: [] });
    vi.mocked(getDesktopDownloads).mockResolvedValue(downloads);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(<QueryClientProvider client={client}><ToastProvider><ToastNoticeCenter autoOpenErrors overlay /><AdminAudit /></ToastProvider></QueryClientProvider>);

    const link = await screen.findByRole('link', { name: '下载 morde-pc-0.1.0-macos-arm64.dmg' });
    expect(link).toHaveAttribute('href', '/downloads/files/morde-pc-0.1.0-macos-arm64.dmg');
    expect(link).toHaveAttribute('download', 'morde-pc-0.1.0-macos-arm64.dmg');
  });

  it('filters audit records by the entered actor, action, target and start time', async () => {
    const user = userEvent.setup();
    const audit = vi.spyOn(portalApi, 'audit').mockResolvedValue({ items: [{
      id: 1, at: '2026-11-01T00:00:00Z', actor_id: 'uadmin01', actor_kind: 'session',
      action: 'host.create', target: 'h1234567', ip: '127.0.0.1', detail: { result: 'created' },
    }] });
    vi.mocked(getDesktopDownloads).mockResolvedValue(downloads);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(<QueryClientProvider client={client}><ToastProvider><ToastNoticeCenter overlay /><AdminAudit /></ToastProvider></QueryClientProvider>);
    expect(await screen.findByText('host.create')).toBeVisible();
    expect(screen.getByText(/"result": "created"/)).toBeInTheDocument();
    await user.type(screen.getByLabelText('操作人'), ' uadmin01 ');
    await user.type(screen.getByLabelText('操作类型'), ' host.create ');
    await user.type(screen.getByLabelText('目标'), ' h1234567 ');
    fireEvent.change(screen.getByLabelText('开始时间'), { target: { value: '2026-11-01T08:00' } });
    await user.click(screen.getByRole('button', { name: '筛选' }));

    await waitFor(() => expect(audit).toHaveBeenCalledTimes(2));
    const filters = audit.mock.calls[1]![0];
    expect(Object.fromEntries(filters)).toEqual({
      limit: '100', actor: 'uadmin01', action: 'host.create', target: 'h1234567',
      since: new Date('2026-11-01T08:00').toISOString(),
    });
    await user.click(screen.getByRole('button', { name: '刷新数据' }));
    await waitFor(() => expect(audit).toHaveBeenCalledTimes(3));
    expect(getDesktopDownloads).toHaveBeenCalledTimes(2);
  });

  it('shows explicit empty states for audits and verified packages', async () => {
    vi.spyOn(portalApi, 'audit').mockResolvedValue({ items: [] });
    vi.mocked(getDesktopDownloads).mockResolvedValue({ version: '0.1.0', artifacts: [] });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(<QueryClientProvider client={client}><ToastProvider><ToastNoticeCenter overlay /><AdminAudit /></ToastProvider></QueryClientProvider>);
    expect(await screen.findByText('没有匹配的审计记录。')).toBeVisible();
    expect(await screen.findByText('当前没有通过平台验收的桌面发行包。')).toBeVisible();
    expect(screen.queryByRole('link', { name: /下载/ })).not.toBeInTheDocument();
  });
});
