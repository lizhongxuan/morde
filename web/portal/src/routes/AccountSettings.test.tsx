import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MemoryRouter } from 'react-router';
import type { components } from '../api/schema';
import { ApiError, api } from '../api/client';
import { portalApi } from '../app/api';
import { projectApi } from '../app/project-api';
import { ToastNoticeCenter, ToastProvider } from '../app/toast';
import { AccountSettings } from './AccountSettings';

vi.mock('../app/auth', () => ({ useAuth: () => ({ user: { id: 'u1', name: 'Alice', role: 'user' } }) }));
const personalSyncStore = vi.hoisted(() => ({
  subscribeStatus: vi.fn((_userID: string, listener: (status: { pendingCount: number; conflictCount: number }) => void) => {
    listener({ pendingCount: 2, conflictCount: 1 });
    return vi.fn();
  }),
}));
vi.mock('./personal-data-store', () => ({
  subscribePersonalDataSyncStatus: personalSyncStore.subscribeStatus,
}));

describe('AccountSettings', () => {
  afterEach(() => { cleanup(); delete (window as Window & { morde?: unknown }).morde; vi.restoreAllMocks(); });

  function renderSettings() {
    const capabilities = vi.spyOn(portalApi, 'capabilities').mockResolvedValue({ service_instance_id: 'service-account-test' } as Awaited<ReturnType<typeof portalApi.capabilities>>);
    const personalDataQuota = vi.spyOn(portalApi, 'personalDataQuota').mockResolvedValue({ owner_id: 'u1', used_bytes: 10, reserved_bytes: 2,
      quota_bytes: 1000, max_attachment_bytes: 500, remaining_bytes: 988, version: 1 });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(<QueryClientProvider client={queryClient}><ToastProvider><ToastNoticeCenter autoOpenErrors overlay /><MemoryRouter><AccountSettings /></MemoryRouter></ToastProvider></QueryClientProvider>);
    return { capabilities, personalDataQuota };
  }

  it('shows the account and personal data sections without record controls', () => {
    renderSettings();

    expect(screen.getByRole('heading', { level: 1, name: '账户设置' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { level: 2, name: '账号与安全' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { level: 3, name: 'Alice' })).toBeInTheDocument();
    expect(screen.getByText('普通用户')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '修改密码' })).toHaveAttribute('href', '/settings/password');
    expect(screen.getByRole('link', { name: '管理客户端' })).toHaveAttribute('href', '/clients');
    expect(screen.getAllByRole('tab')).toHaveLength(3);
    expect(screen.getByRole('tab', { name: '账号' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: '个人数据' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: '扩展能力' })).toBeInTheDocument();
    expect(screen.queryByRole('tab', { name: '隐私与同意' })).not.toBeInTheDocument();
    expect(screen.queryByRole('tab', { name: '记录状态' })).not.toBeInTheDocument();
    expect(screen.queryByRole('tab', { name: '已保存记录' })).not.toBeInTheDocument();
  });

  it('loads and displays personal data status only when its section is opened', async () => {
    const { capabilities, personalDataQuota } = renderSettings();
    expect(capabilities).not.toHaveBeenCalled();
    expect(personalDataQuota).not.toHaveBeenCalled();

    await userEvent.setup().click(screen.getByRole('tab', { name: '个人数据' }));
    await waitFor(() => {
      expect(capabilities).toHaveBeenCalledOnce();
      expect(personalDataQuota).toHaveBeenCalledOnce();
    });
    expect(await screen.findByText('待提交 2 项 · 冲突 1 项')).toBeInTheDocument();
    expect(await screen.findByText(/已用 10 B/)).toBeInTheDocument();
    expect(personalSyncStore.subscribeStatus).toHaveBeenCalledWith('u1', expect.any(Function), window.location.origin, 'service-account-test');
  });

  it('shows the PC-only task completion switch and persists it through the native bridge', async () => {
    const desktopNotificationSettings = vi.fn().mockResolvedValue({ enabled: false });
    const setDesktopNotificationsEnabled = vi.fn().mockResolvedValue({ enabled: true });
    (window as Window & { morde?: unknown }).morde = { desktopNotificationSettings, setDesktopNotificationsEnabled };
    renderSettings();

    const toggle = await screen.findByRole('switch', { name: '任务完成桌面提醒' });
    expect(toggle).toHaveAttribute('aria-checked', 'false');
    expect(screen.getByText(/通知不含任务标题或内容/)).toBeInTheDocument();
    expect(localStorage.length).toBe(0);

    await userEvent.setup().click(toggle);
    await waitFor(() => expect(setDesktopNotificationsEnabled).toHaveBeenCalledWith(true));
    await waitFor(() => expect(toggle).toHaveAttribute('aria-checked', 'true'));
    expect(localStorage.length).toBe(0);
  });

  it('uploads, previews and explicitly confirms a private skill import while keeping it disabled', async () => {
    let currentSkills: components['schemas']['PersonalSkill'][] = [];
    const skill: components['schemas']['PersonalSkill'] = {
      skill_id: 'si_1234567', version: 1, digest: 'a'.repeat(64), name: '示例技能', description: '整理项目变更',
      enabled: false, revision: 1, created_at: '2026-12-08T00:00:00Z', updated_at: '2026-12-08T00:00:00Z', replay: false,
    };
    const preview: components['schemas']['SkillImportPreview'] = {
      preview_id: 'o1234567', manifest_sha256: 'b'.repeat(64), state: 'pending', file_count: 2, total_bytes: 42,
      expires_at: '2099-12-08T00:00:00Z', replay: false,
      files: [
        { path: 'SKILL.md', size_bytes: 22, sha256: 'c'.repeat(64) },
        { path: 'src/index.ts', size_bytes: 20, sha256: 'd'.repeat(64) },
      ],
    };
    vi.spyOn(api, 'GET').mockImplementation(((path: string) => Promise.resolve({
      data: path === '/api/skills' ? currentSkills : [], response: new Response(null, { status: 200 }),
    })) as never);
    const postCalls: Array<{ path: string; options?: unknown }> = [];
    vi.spyOn(api, 'POST').mockImplementation(((path: string, options?: unknown) => {
      postCalls.push({ path, options });
      if (path === '/api/skill-imports/preview') return Promise.resolve({ data: preview, response: new Response(null, { status: 200 }) });
      if (path === '/api/skill-imports') {
        currentSkills = [skill];
        return Promise.resolve({ data: skill, response: new Response(null, { status: 200 }) });
      }
      return Promise.reject(new Error(`Unexpected POST ${path}`));
    }) as never);
    vi.spyOn(portalApi, 'hosts').mockResolvedValue({ items: [] });
    vi.spyOn(portalApi, 'workspaces').mockResolvedValue({ items: [] });
    vi.spyOn(portalApi, 'clients').mockResolvedValue({ items: [] });
    vi.spyOn(portalApi, 'replacePersonalObject').mockResolvedValue({ result_revision: 1 } as never);
    vi.spyOn(portalApi, 'createPersonalAttachmentUpload').mockImplementation(async (_body, key) => ({
      upload_id: `pu_${(key ?? 'upload-key').replaceAll('-', '').slice(0, 32).padEnd(32, '0')}`, state: 'active', chunk_count: 1, received_sequences: [], replay: false,
    } as never));
    vi.spyOn(portalApi, 'putPersonalAttachmentChunk').mockResolvedValue({} as never);
    vi.spyOn(portalApi, 'commitPersonalAttachment').mockImplementation(async (uploadID) => ({
      attachment_id: `pa_${uploadID.slice(3, 35).padEnd(32, '0')}`, object_type: 'library_item', object_id: 'library-test',
      result_revision: 2, account_change_sequence: 1, replay: false,
    } as never));
    renderSettings();
    const user = userEvent.setup();
    await user.click(screen.getByRole('tab', { name: '扩展能力' }));
    const skillFile = new File(['name: 示例技能\ndescription: 整理项目变更'], 'SKILL.md', { type: 'text/markdown' });
    const sourceFile = new File(['export {};'], 'index.ts', { type: 'text/plain' });
    Object.defineProperty(skillFile, 'webkitRelativePath', { value: 'example-skill/SKILL.md' });
    Object.defineProperty(sourceFile, 'webkitRelativePath', { value: 'example-skill/src/index.ts' });
    await user.upload(screen.getByLabelText('选择技能文件夹或文件'), [skillFile, sourceFile]);
    expect(await screen.findByText(/已选 2 个文件/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '上传文件并生成预览' }));
    expect(await screen.findByRole('heading', { name: '导入预览' })).toBeInTheDocument();
    expect(screen.getByText('SKILL.md')).toBeInTheDocument();
    expect(screen.getByText('src/index.ts')).toBeInTheDocument();
    const previewCall = postCalls.find((call) => call.path === '/api/skill-imports/preview');
    expect(previewCall?.options).toMatchObject({ body: { files: [
      { path: 'SKILL.md', attachment_id: expect.stringMatching(/^pa_/u) },
      { path: 'src/index.ts', attachment_id: expect.stringMatching(/^pa_/u) },
    ] } });

    await user.click(screen.getByRole('button', { name: '确认导入并保持停用' }));
    expect(await screen.findByText('示例技能')).toBeInTheDocument();
    expect(screen.getByText(/版本 1 · 已停用/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '共享版本 1' })).not.toBeInTheDocument();
    expect(postCalls.some((call) => call.path === '/api/skill-imports')).toBe(true);
  });

  it('shares an enabled imported skill at its fixed version and revokes the selected project member grant', async () => {
    const skill: components['schemas']['PersonalSkill'] = {
      skill_id: 'si_1234567', version: 4, digest: 'a'.repeat(64), name: '发布检查', description: '核对发布步骤',
      enabled: true, revision: 8, created_at: '2026-12-08T00:00:00Z', updated_at: '2026-12-08T00:00:00Z', replay: false,
    };
    const activeShare: components['schemas']['PersonalSkillShare'] = {
      share_id: 'ss_1234567', skill_id: skill.skill_id, version: 4, digest: 'a'.repeat(64), name: skill.name,
      description: skill.description, project_id: 'j1234567', member_id: 'u1234567', state: 'active', available: true, revision: 3,
      created_at: '2026-12-08T00:00:00Z', updated_at: '2026-12-08T00:00:00Z', revoked_at: null, replay: false,
    };
    const revokedShare = { ...activeShare, state: 'revoked' as const, available: false, revision: 4, revoked_at: '2026-12-08T00:01:00Z' };
    let currentShares: components['schemas']['PersonalSkillShare'][] = [];
    vi.spyOn(api, 'GET').mockImplementation(((path: string) => Promise.resolve({
      data: path === '/api/skills' ? [skill] : [], response: new Response(null, { status: 200 }),
    })) as never);
    vi.spyOn(projectApi, 'projects').mockResolvedValue([{ id: 'j1234567', owner_id: 'u7654321', name: '星云项目', description: '', version: 1 }]);
    vi.spyOn(projectApi, 'members').mockResolvedValue([{ project_id: 'j1234567', user_id: 'u1234567', role: 'member', version: 2 }]);
    vi.spyOn(portalApi, 'personalSkillShares').mockImplementation(async () => currentShares);
    const createShare = vi.spyOn(portalApi, 'sharePersonalSkill').mockImplementation(async (skillID, body) => {
      const created = { ...activeShare, skill_id: skillID, version: body.version, project_id: body.project_id, member_id: body.member_id ?? '' };
      currentShares = [created];
      return created;
    });
    const revokeShare = vi.spyOn(portalApi, 'revokePersonalSkillShare').mockImplementation(async () => {
      currentShares = [revokedShare];
      return revokedShare;
    });
    renderSettings();
    const user = userEvent.setup();
    await user.click(screen.getByRole('tab', { name: '扩展能力' }));
    const projectSelect = await screen.findByRole('combobox', { name: '共享技能“发布检查”到项目' });
    await user.selectOptions(projectSelect, 'j1234567');
    const memberSelect = await screen.findByRole('combobox', { name: '技能“发布检查”的成员范围' });
    await user.selectOptions(memberSelect, 'u1234567');
    await user.click(screen.getByRole('button', { name: '共享版本 4' }));

    expect(await screen.findByRole('status')).toHaveTextContent('已共享此固定版本');
    expect(createShare).toHaveBeenCalledWith(skill.skill_id, {
      version: 4, expected_skill_revision: 8, project_id: 'j1234567', member_id: 'u1234567',
    }, expect.any(String));
    expect(screen.getByText(/仅成员 u1234567 · 固定版本 4 · 有效/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '撤回' }));
    await user.click(screen.getByRole('button', { name: '确认撤回' }));

    expect(revokeShare).toHaveBeenCalledWith(skill.skill_id, activeShare.share_id, activeShare.revision);
    expect(await screen.findByText(/仅成员 u1234567 · 固定版本 4 · 已撤回/)).toBeInTheDocument();
  });

  it('explains a stale skill share conflict and refreshes the current share state', async () => {
    const skill: components['schemas']['PersonalSkill'] = {
      skill_id: 'si_1234567', version: 2, digest: 'a'.repeat(64), name: '版本核对', description: '',
      enabled: true, revision: 5, created_at: '2026-12-08T00:00:00Z', updated_at: '2026-12-08T00:00:00Z', replay: false,
    };
    vi.spyOn(api, 'GET').mockImplementation(((path: string) => Promise.resolve({
      data: path === '/api/skills' ? [skill] : [], response: new Response(null, { status: 200 }),
    })) as never);
    vi.spyOn(projectApi, 'projects').mockResolvedValue([{ id: 'j1234567', owner_id: 'u7654321', name: '星云项目', description: '', version: 1 }]);
    vi.spyOn(projectApi, 'members').mockResolvedValue([]);
    const readShares = vi.spyOn(portalApi, 'personalSkillShares').mockResolvedValue([]);
    vi.spyOn(portalApi, 'sharePersonalSkill').mockRejectedValue(new ApiError({
      message: '共享冲突', code: 'conflict', status: 409,
    }));
    renderSettings();
    const user = userEvent.setup();
    await user.click(screen.getByRole('tab', { name: '扩展能力' }));
    await user.selectOptions(await screen.findByRole('combobox', { name: '共享技能“版本核对”到项目' }), 'j1234567');
    await user.click(screen.getByRole('button', { name: '共享版本 2' }));

    expect(await screen.findByText(/技能或共享状态已变化，已刷新最新状态/)).toBeInTheDocument();
    await waitFor(() => expect(readShares).toHaveBeenCalledTimes(2));
  });

  it('marks an active grant unavailable when its membership fence no longer authorizes reads', async () => {
    const skill: components['schemas']['PersonalSkill'] = {
      skill_id: 'si_1234567', version: 2, digest: 'a'.repeat(64), name: '共享检查', description: '',
      enabled: true, revision: 5, created_at: '2026-12-08T00:00:00Z', updated_at: '2026-12-08T00:00:00Z', replay: false,
    };
    const unavailable: components['schemas']['PersonalSkillShare'] = {
      share_id: 'ss_1234567', skill_id: skill.skill_id, version: 1, digest: 'b'.repeat(64), name: skill.name,
      description: '', project_id: 'j1234567', member_id: 'u1234567', state: 'active', available: false, revision: 2,
      created_at: '2026-12-08T00:00:00Z', updated_at: '2026-12-08T00:00:00Z', revoked_at: null, replay: false,
    };
    vi.spyOn(api, 'GET').mockImplementation(((path: string) => Promise.resolve({
      data: path === '/api/skills' ? [skill] : [], response: new Response(null, { status: 200 }),
    })) as never);
    vi.spyOn(portalApi, 'personalSkillShares').mockResolvedValue([unavailable]);
    renderSettings();
    await userEvent.setup().click(screen.getByRole('tab', { name: '扩展能力' }));
    expect(await screen.findByText(/固定版本 1 · 授权当前不可用/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '撤回' })).toBeInTheDocument();
  });

  it('shows vault metadata only, clears the form, and reveals submitted values only once', async () => {
    let secrets: components['schemas']['VaultSecretMetadata'][] = [];
    const secretValue = 'only-once-test-secret';
    const initialSecret: components['schemas']['VaultSecretMetadata'] = {
      id: 'v1234567', name: '部署令牌', scope: { target_kind: 'host', target_id: 'h1234567', capability: 'host.command', purpose: 'api_key' },
      version: 1, status: 'active', created_at: '2026-12-08T00:00:00Z', updated_at: '2026-12-08T00:00:00Z', revoked_at: null,
    };
    vi.spyOn(api, 'GET').mockImplementation(((path: string) => Promise.resolve({
      data: path === '/api/skills' ? [] : secrets, response: new Response(null, { status: 200 }),
    })) as never);
    const submittedVaultOptions: unknown[] = [];
    const post = vi.spyOn(api, 'POST').mockImplementation(((path: string, options?: unknown) => {
      if (path !== '/api/vault/secrets') return Promise.reject(new Error(`Unexpected POST ${path}`));
      submittedVaultOptions.push(options);
      secrets = [initialSecret];
      return Promise.resolve({ data: { secret: initialSecret, replayed: false }, response: new Response(null, { status: 200 }) });
    }) as never);
    vi.spyOn(api, 'PUT').mockImplementation((() => {
      const rotated = { ...initialSecret, version: 2, updated_at: '2026-12-08T00:01:00Z' };
      secrets = [rotated];
      return Promise.resolve({ data: { secret: rotated, replayed: false }, response: new Response(null, { status: 200 }) });
    }) as never);
    vi.spyOn(api, 'DELETE').mockImplementation((() => {
      const revoked = { ...(secrets[0] ?? initialSecret), status: 'revoked' as const, revoked_at: '2026-12-08T00:02:00Z' };
      secrets = [revoked];
      return Promise.resolve({ data: { secret: revoked, replayed: false }, response: new Response(null, { status: 200 }) });
    }) as never);
    vi.spyOn(portalApi, 'hosts').mockResolvedValue({ items: [{ id: 'h1234567', name: '我的电脑' }] as never });
    vi.spyOn(portalApi, 'workspaces').mockResolvedValue({ items: [] });
    vi.spyOn(portalApi, 'clients').mockResolvedValue({ items: [] });
    renderSettings();
    const user = userEvent.setup();
    await user.click(screen.getByRole('tab', { name: '扩展能力' }));
    await user.type(await screen.findByLabelText('密钥名称'), '部署令牌');
    await user.selectOptions(screen.getByRole('combobox', { name: '授权目标' }), 'host:h1234567');
    await user.selectOptions(screen.getByRole('combobox', { name: '能力范围' }), 'host.command');
    await user.type(screen.getByLabelText('密钥值'), secretValue);
    await user.click(screen.getByRole('button', { name: '加密保存密钥' }));
    expect(await screen.findByRole('status', { name: '一次性密钥值' })).toHaveTextContent(secretValue);
    expect(post).toHaveBeenCalledWith('/api/vault/secrets', expect.objectContaining({
      params: { header: { 'Idempotency-Key': expect.any(String) } },
      body: expect.objectContaining({ name: '部署令牌', scope: expect.objectContaining({ target_id: 'h1234567', capability: 'host.command' }), value: secretValue }),
    }));
    expect(submittedVaultOptions[0]).toMatchObject({ body: expect.objectContaining({ value: secretValue }) });
    await user.click(screen.getByRole('button', { name: '我已保存，隐藏此值' }));
    await waitFor(() => expect(screen.queryByText(secretValue)).not.toBeInTheDocument());
    expect(screen.getByText('部署令牌')).toBeInTheDocument();
    expect(screen.getByText(/云端电脑 h1234567 · 执行电脑命令 · 有效 · 版本 1/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '轮换' }));
    await user.type(screen.getByLabelText('新密钥值'), 'rotated-once-secret');
    await user.click(screen.getByRole('button', { name: '确认轮换' }));
    expect(await screen.findByRole('status', { name: '一次性密钥值' })).toHaveTextContent('rotated-once-secret');
    await user.click(screen.getByRole('button', { name: '我已保存，隐藏此值' }));
    await user.click(await screen.findByRole('button', { name: '撤销' }));
    await user.click(screen.getByRole('button', { name: '确认撤销' }));
    await waitFor(() => expect(screen.getByText(/已撤销 · 版本 2/)).toBeInTheDocument());
    expect(screen.queryByText(secretValue)).not.toBeInTheDocument();
    expect(screen.queryByText('rotated-once-secret')).not.toBeInTheDocument();
  });
});
