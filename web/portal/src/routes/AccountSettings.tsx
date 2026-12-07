import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useState } from 'react';
import { Link } from 'react-router';
import type { FormEvent } from 'react';
import { errorDetails, newIdempotencyKey, portalApi } from '../app/api';
import { projectApi } from '../app/project-api';
import type { Project } from '../app/project-api';
import { api, unwrapApiResponse } from '../api/client';
import type { components } from '../api/schema';
import { isTransientNetworkError } from '../api/errors';
import { useAuth } from '../app/auth';
import { formatBytes } from '../app/format';
import { useNetworkReadNotice } from '../app/use-network-read-notice';
import { FloatingError } from '../components/FloatingError';
import {
  subscribePersonalDataSyncStatus,
  type PersonalDataSyncStatus,
} from './personal-data-store';
import './AccountSettings.css';

type DesktopNotificationBridge = {
  desktopNotificationSettings?: () => Promise<unknown>;
  setDesktopNotificationsEnabled?: (enabled: boolean) => Promise<unknown>;
};

function desktopNotificationBridge(): DesktopNotificationBridge | undefined {
  if (typeof window === 'undefined') return undefined;
  return (window as Window & { morde?: DesktopNotificationBridge }).morde;
}

function DesktopNotificationSettings() {
  const bridge = desktopNotificationBridge();
  const loadPreference = bridge?.desktopNotificationSettings;
  const savePreference = bridge?.setDesktopNotificationsEnabled;
  const [enabled, setEnabled] = useState(false);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let current = true;
    if (!loadPreference || !savePreference) {
      return () => { current = false; };
    }
    queueMicrotask(() => {
      if (!current) return;
      setLoading(true);
      setError(null);
      void loadPreference().then((value) => {
        const state = value && typeof value === 'object' ? value as { enabled?: unknown } : null;
        if (!state || typeof state.enabled !== 'boolean') throw new Error('Invalid desktop notification setting');
        if (current) setEnabled(state.enabled);
      }).catch(() => {
        if (current) setError('无法读取本机桌面提醒设置。');
      }).finally(() => {
        if (current) setLoading(false);
      });
    });
    return () => { current = false; };
  }, [loadPreference, savePreference]);

  if (!loadPreference || !savePreference) return null;

  const toggle = async () => {
    if (saving || loading || error) return;
    setSaving(true);
    setError(null);
    try {
      const result = await savePreference(!enabled);
      const state = result && typeof result === 'object' ? result as { enabled?: unknown } : null;
      if (!state || typeof state.enabled !== 'boolean') throw new Error('Invalid desktop notification setting');
      setEnabled(state.enabled);
    } catch {
      setError('无法保存本机桌面提醒设置，请重试。');
    } finally {
      setSaving(false);
    }
  };

  return <section className="account-settings-info-block" aria-labelledby="desktop-notification-title">
    <div className="account-settings-toggle-row">
      <div>
        <h3 id="desktop-notification-title">任务完成桌面提醒</h3>
        <p>仅在 Morde 窗口未聚焦时尝试系统通知。通知不含任务标题或内容；点击后只打开 Assistant。系统通知不可用时，可在站内通知查看。</p>
      </div>
      <button type="button" role="switch" aria-label="任务完成桌面提醒" aria-checked={enabled} disabled={loading || saving || Boolean(error)}
        className="account-settings-switch" onClick={() => void toggle()}>
        <span aria-hidden="true" />
      </button>
    </div>
    {loading && <p role="status" className="notice notice-info">正在读取本机设置…</p>}
    {saving && <p role="status" className="notice notice-info">正在保存本机设置…</p>}
    {error && <p role="alert" className="notice notice-warning">{error}<button type="button" className="button button-secondary" onClick={() => {
      setError(null);
      setLoading(true);
      void loadPreference().then((value) => {
        const state = value && typeof value === 'object' ? value as { enabled?: unknown } : null;
        if (!state || typeof state.enabled !== 'boolean') throw new Error('Invalid desktop notification setting');
        setEnabled(state.enabled);
      }).catch(() => setError('无法读取本机桌面提醒设置。')).finally(() => setLoading(false));
    }}>重试</button></p>}
  </section>;
}

function PersonalSyncSettings() {
  const { user } = useAuth();
  const userID = user?.id ?? null;
  const capabilities = useQuery({ queryKey: ['service-capabilities'], queryFn: portalApi.capabilities });
  useNetworkReadNotice([{ failed: capabilities.isError, error: capabilities.error, retry: () => capabilities.refetch() }], '网络异常，服务状态暂时无法读取。');
  const serviceInstanceID = capabilities.data?.service_instance_id;
  const [storedStatus, setStoredStatus] = useState<PersonalDataSyncStatus & { userID: string | null }>(() => ({
    userID, pendingCount: null, conflictCount: null,
  }));
  const status = storedStatus.userID === userID ? storedStatus : {
    userID, pendingCount: null, conflictCount: null,
  };
  const quota = useQuery({ queryKey: ['personal-data-quota', serviceInstanceID], queryFn: portalApi.personalDataQuota,
    enabled: Boolean(serviceInstanceID), refetchInterval: serviceInstanceID ? 30000 : false });
  const quotaNetworkError = quota.isError && isTransientNetworkError(quota.error);
  useNetworkReadNotice([{ failed: quota.isError, error: quota.error, retry: () => quota.refetch() }], '网络异常，个人数据额度暂时无法读取。');

  useEffect(() => {
    if (!userID || !serviceInstanceID) return;
    const origin = window.location.origin;
    const unsubscribeStatus = subscribePersonalDataSyncStatus(userID, (next) => setStoredStatus({ ...next, userID }), origin, serviceInstanceID);
    return unsubscribeStatus;
  }, [userID, serviceInstanceID]);

  return <section className="account-settings-card" aria-labelledby="personal-data-title">
    <header className="account-settings-card-heading">
      <h2 id="personal-data-title">个人数据</h2>
      <p>管理个人资料同步状态与存储额度。</p>
    </header>
    <div className="account-settings-card-body">
      <section className="account-settings-info-block" aria-labelledby="personal-sync-title">
        <div>
          <h3 id="personal-sync-title">个人数据同步</h3>
          <p>保存后自动更新云端；手机连接后会获取最新资料。</p>
        </div>
        <p role="status" className="notice notice-info">{status.pendingCount === null || status.conflictCount === null ? '本机状态正在读取' : `待提交 ${status.pendingCount} 项 · 冲突 ${status.conflictCount} 项`}</p>
        {status.error && <FloatingError className="error-inline" role="alert">无法读取本机同步队列：{status.error}</FloatingError>}
        {status.conflictCount !== null && status.conflictCount > 0 && <p className="notice notice-warning">存在未解决冲突；本地草稿已保留，请到<Link to="/personal">个人数据</Link>查看并处理。</p>}
      </section>
      <section className="account-settings-info-block" aria-labelledby="personal-quota-title">
        <div>
          <h3 id="personal-quota-title">存储额度</h3>
          <p>包括个人对象、计划和个人附件，不包括聊天和云端电脑文件。</p>
        </div>
        {quota.isPending || (quotaNetworkError && !quota.data) ? <p className="notice notice-info" role="status">正在读取个人数据额度…</p>
          : quota.isError && !quotaNetworkError ? <FloatingError className="error-card" role="alert">{errorDetails(quota.error).message}<button type="button" className="button button-secondary" onClick={() => void quota.refetch()}>重试</button></FloatingError>
            : quota.data && <p className="notice notice-info" role="status">已用 {formatBytes(quota.data.used_bytes)}，待上传预留 {formatBytes(quota.data.reserved_bytes)}，总额度 {formatBytes(quota.data.quota_bytes)}，可用 {formatBytes(quota.data.remaining_bytes)}；单附件上限 {formatBytes(quota.data.max_attachment_bytes)}。</p>}
      </section>
    </div>
  </section>;
}

type PersonalSkill = components['schemas']['PersonalSkill'];
type PersonalSkillShare = components['schemas']['PersonalSkillShare'];
type SkillPreview = components['schemas']['SkillImportPreview'];
type VaultSecret = components['schemas']['VaultSecretMetadata'];
type VaultTargetKind = components['schemas']['VaultSecretScope']['target_kind'];
type VaultCapability = components['schemas']['VaultSecretScope']['capability'];
type VaultPurpose = components['schemas']['VaultSecretScope']['purpose'];
type SkillFileDraft = {
  file: File;
  path: string;
  objectID: string;
  objectKey: string;
  uploadKey: string;
  commitKey: string;
  attachmentID?: string;
};
type SkillPreviewState = { data: SkillPreview; confirmKey: string };

const skillFileLimit = 32;
const skillTotalBytesLimit = 2 * 1024 * 1024;
const skillFileBytesLimit = 512 * 1024;
const attachmentChunkBytes = 4 * 1024 * 1024;
const vaultPurposes: Array<{ value: VaultPurpose; label: string }> = [
  { value: 'api_key', label: 'API 密钥' }, { value: 'access_token', label: '访问令牌' },
  { value: 'refresh_token', label: '刷新令牌' }, { value: 'password', label: '密码' },
  { value: 'ssh_private_key', label: 'SSH 私钥' }, { value: 'signing_secret', label: '签名密钥' },
  { value: 'service_identity', label: '服务身份' },
];
const vaultCapabilities: Record<VaultTargetKind, VaultCapability[]> = {
  host: ['computer.observe', 'computer.operate', 'host.command'],
  device: ['computer.observe', 'computer.operate'],
  workspace: ['workspace.read', 'workspace.write', 'workspace.sync', 'workspace.restore'],
};
const capabilityLabels: Record<VaultCapability, string> = {
  'computer.observe': '观察电脑', 'computer.operate': '操作电脑', 'host.command': '执行电脑命令',
  'workspace.read': '读取工作区', 'workspace.write': '写入工作区',
  'workspace.sync': '同步工作区', 'workspace.restore': '恢复工作区',
};
const targetKindLabels: Record<VaultTargetKind, string> = { host: '云端电脑', device: '本机设备', workspace: '工作区' };

function randomLibraryObjectID(): string {
  const suffix = globalThis.crypto?.randomUUID?.().replaceAll('-', '') ?? `${Date.now()}${Math.random().toString(36).slice(2)}`;
  return `skill-import-${suffix}`;
}

function pathsForSkillFiles(files: File[]): Array<{ file: File; path: string }> {
  const sourcePaths = files.map((file) => (file.webkitRelativePath || file.name).replaceAll('\\', '/'));
  const firstSegments = sourcePaths.map((path) => path.split('/')[0]);
  const stripFolder = sourcePaths.every((path) => path.includes('/')) && firstSegments.every((segment) => segment === firstSegments[0]);
  const paths = files.map((file, index) => {
    const raw = sourcePaths[index] ?? '';
    const relative = stripFolder ? raw.slice(raw.indexOf('/') + 1) : raw;
    const path = relative.replace(/^\/+|\/+$/gu, '');
    const parts = path.split('/');
    if (!path || path.length > 240 || parts.some((part) => !part || part === '.' || part === '..')) {
      throw new Error('文件路径无效；请重新选择技能文件夹。');
    }
    return { file, path };
  }).sort((left, right) => left.path.localeCompare(right.path));
  if (new Set(paths.map((item) => item.path)).size !== paths.length) throw new Error('所选文件包含重复路径，请重新整理后选择。');
  if (!paths.some((item) => item.path === 'SKILL.md')) throw new Error('所选内容必须包含根目录的 SKILL.md 文件。');
  if (paths.length > skillFileLimit) throw new Error(`一次最多导入 ${skillFileLimit} 个文件。`);
  if (paths.some(({ file }) => file.size < 1 || file.size > skillFileBytesLimit)) throw new Error('每个技能文件需为 1 B 至 512 KiB。');
  if (paths.reduce((total, item) => total + item.file.size, 0) > skillTotalBytesLimit) throw new Error('技能文件总大小不能超过 2 MiB。');
  return paths;
}

function mediaTypeForSkillFile(file: File): string {
  return file.type && /^[a-z0-9!#$&^_.+-]+\/[a-z0-9!#$&^_.+-]+$/iu.test(file.type)
    ? file.type.toLowerCase() : 'application/octet-stream';
}

async function skillFileSha256(value: ArrayBuffer | Uint8Array): Promise<string> {
  const bytes = value instanceof Uint8Array ? value : new Uint8Array(value);
  const stableBytes = new Uint8Array(bytes.byteLength);
  stableBytes.set(bytes);
  const digest = await globalThis.crypto.subtle.digest('SHA-256', stableBytes.buffer);
  return [...new Uint8Array(digest)].map((part) => part.toString(16).padStart(2, '0')).join('');
}

async function uploadSkillFile(item: SkillFileDraft): Promise<string> {
  const bytes = await item.file.arrayBuffer();
  const digest = await skillFileSha256(bytes);
  const mediaType = mediaTypeForSkillFile(item.file);
  const object = await portalApi.replacePersonalObject('library_item', item.objectID, 0, {
    name: item.file.name.slice(0, 255), kind: 'artifact', mime: mediaType, size_bytes: item.file.size,
  }, item.objectKey);
  const upload = await portalApi.createPersonalAttachmentUpload({
    object_id: item.objectID, base_revision: object.result_revision, size_bytes: item.file.size, sha256: digest, media_type: mediaType,
  }, item.uploadKey);
  const expectedChunks = Math.ceil(bytes.byteLength / attachmentChunkBytes);
  if (!['active', 'committed'].includes(upload.state) || upload.chunk_count !== expectedChunks || !Array.isArray(upload.received_sequences) ||
    upload.received_sequences.some((sequence) => !Number.isSafeInteger(sequence) || sequence < 0 || sequence >= upload.chunk_count) ||
    new Set(upload.received_sequences).size !== upload.received_sequences.length) {
    throw new Error('附件上传进度无效，请重试。');
  }
  if (upload.state !== 'committed') {
    const received = new Set(upload.received_sequences);
    for (let offset = 0, sequence = 0; offset < bytes.byteLength; offset += attachmentChunkBytes, sequence += 1) {
      if (received.has(sequence)) continue;
      const chunk = bytes.slice(offset, Math.min(offset + attachmentChunkBytes, bytes.byteLength));
      await portalApi.putPersonalAttachmentChunk(upload.upload_id, sequence, chunk, await skillFileSha256(chunk));
    }
  }
  const receipt = await portalApi.commitPersonalAttachment(upload.upload_id, item.commitKey);
  return receipt.attachment_id;
}

function PersonalSkillSharing({ skill, projects, projectsPending, projectsError, onRetryProjects }: {
  skill: PersonalSkill;
  projects: Project[];
  projectsPending: boolean;
  projectsError: boolean;
  onRetryProjects: () => void;
}) {
  const queryClient = useQueryClient();
  const shares = useQuery({ queryKey: ['personal-skill-shares', skill.skill_id],
    queryFn: () => portalApi.personalSkillShares(skill.skill_id), retry: false });
  const [projectID, setProjectID] = useState('');
  const [memberID, setMemberID] = useState('');
  const [shareKeyState, setShareKeyState] = useState(() => ({ version: skill.version, revision: skill.revision, key: newIdempotencyKey() }));
  const [pendingRevoke, setPendingRevoke] = useState<PersonalSkillShare | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const members = useQuery({ queryKey: ['personal-skill-share-members', projectID],
    queryFn: () => projectApi.members(projectID), enabled: Boolean(projectID), retry: false });

  const currentShareKey = () => {
    if (shareKeyState.version === skill.version && shareKeyState.revision === skill.revision) return shareKeyState.key;
    const next = { version: skill.version, revision: skill.revision, key: newIdempotencyKey() };
    setShareKeyState(next);
    return next.key;
  };
  const resetShareKey = () => setShareKeyState({ version: skill.version, revision: skill.revision, key: newIdempotencyKey() });

  const reportFailure = async (failure: unknown, isRevocation = false) => {
    const detail = errorDetails(failure);
    setError(detail.code === 'conflict'
      ? `${detail.message} 技能或共享状态已变化，已刷新最新状态，请核对后重试。`
      : detail.message);
    if (detail.code === 'conflict') {
      if (isRevocation) setPendingRevoke(null);
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['personal-skills'] }),
        queryClient.invalidateQueries({ queryKey: ['personal-skill-shares', skill.skill_id] }),
      ]);
    }
  };

  const createShare = async () => {
    if (busy || !skill.enabled || !projectID || projectsPending || projectsError || shares.isPending || shares.isError) return;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      const idempotencyKey = currentShareKey();
      await portalApi.sharePersonalSkill(skill.skill_id, {
        version: skill.version,
        expected_skill_revision: skill.revision,
        project_id: projectID,
        ...(memberID ? { member_id: memberID } : {}),
      }, idempotencyKey);
      resetShareKey();
      setNotice('已共享此固定版本。项目成员仍需通过服务端当前权限检查才能读取。');
      await shares.refetch();
    } catch (failure) {
      await reportFailure(failure);
    } finally {
      setBusy(false);
    }
  };

  const revokeShare = async () => {
    if (busy || !pendingRevoke) return;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      await portalApi.revokePersonalSkillShare(skill.skill_id, pendingRevoke.share_id, pendingRevoke.revision);
      setPendingRevoke(null);
      setNotice('共享已撤回。');
      await shares.refetch();
    } catch (failure) {
      await reportFailure(failure, true);
    } finally {
      setBusy(false);
    }
  };

  return <section className="account-settings-skill-sharing" aria-label={`技能共享：${skill.name}`}>
    <div>
      <h4>项目共享</h4>
      <p>共享固定版本；不会授予额外工具或电脑权限，读取时仍由服务端检查项目成员资格和现有权限。</p>
    </div>
    {error && <p className="notice notice-warning" role="alert">{error}</p>}
    {notice && <p className="notice notice-info" role="status">{notice}</p>}
    {shares.isPending ? <p className="notice notice-info" role="status">正在读取共享状态…</p>
      : shares.isError ? <p className="notice notice-warning" role="alert">{errorDetails(shares.error).message}<button type="button" className="button button-secondary" onClick={() => void shares.refetch()}>重试</button></p>
        : (shares.data ?? []).length === 0 ? <p className="account-settings-inline-note">尚未共享此技能。</p>
          : <ul className="account-settings-skill-share-list">{shares.data?.map((share) => {
            const projectName = projects.find((project) => project.id === share.project_id)?.name;
            return <li key={share.share_id}>
              <div><strong>{projectName ?? share.project_id}</strong><p>{share.member_id ? `仅成员 ${share.member_id}` : '当前项目成员'} · 固定版本 {share.version} · {share.state === 'revoked' ? '已撤回' : share.available ? '有效' : '授权当前不可用'}</p>
                {share.state === 'revoked' && share.revoked_at && <span>撤回于 {new Date(share.revoked_at).toLocaleString()}</span>}
              </div>
              {share.state === 'active' && <button type="button" className="button button-secondary" disabled={busy}
                onClick={() => { setError(null); setPendingRevoke(share); }}>撤回</button>}
              {pendingRevoke?.share_id === share.share_id && <div className="account-settings-revoke-confirm">
                <p>撤回后，该授权不能再用于读取此技能版本。</p>
                <button type="button" className="button button-secondary" disabled={busy} onClick={() => setPendingRevoke(null)}>取消</button>
                <button type="button" className="button button-danger" disabled={busy} onClick={() => void revokeShare()}>{busy ? '正在撤回…' : '确认撤回'}</button>
              </div>}
            </li>;
          })}</ul>}
    {skill.enabled ? <div className="account-settings-skill-share-form">
      <label>共享到项目<select aria-label={`共享技能“${skill.name}”到项目`} value={projectID} disabled={projectsPending || projectsError || projects.length === 0 || busy}
        onChange={(event) => { setProjectID(event.target.value); setMemberID(''); resetShareKey(); setError(null); }}>
        <option value="">{projectsPending ? '正在读取项目…' : projectsError ? '项目读取失败' : projects.length ? '选择一个项目' : '没有可共享的项目'}</option>
        {projects.map((project) => <option key={project.id} value={project.id}>{project.name}</option>)}
      </select></label>
      <label>成员范围<select aria-label={`技能“${skill.name}”的成员范围`} value={memberID} disabled={!projectID || members.isPending || members.isError || busy}
        onChange={(event) => { setMemberID(event.target.value); resetShareKey(); setError(null); }}>
        <option value="">项目内当前成员</option>
        {(members.data ?? []).filter((member) => member.role === 'owner' || member.role === 'member')
          .map((member) => <option key={member.user_id} value={member.user_id}>{member.user_id}（{member.role}）</option>)}
      </select></label>
      {projectID && members.isPending && <p role="status" className="account-settings-inline-note">正在读取当前项目成员…</p>}
      {projectID && members.isError && <p role="alert" className="notice notice-warning">无法读取当前成员；仍可选择共享给项目内所有当前成员。<button type="button" className="button button-secondary" onClick={() => void members.refetch()}>重试</button></p>}
      {projectsError && <p role="alert" className="notice notice-warning">无法读取可访问项目，暂不能创建共享。<button type="button" className="button button-secondary" onClick={onRetryProjects}>重试</button></p>}
      <button type="button" className="button button-secondary" disabled={busy || !projectID || projectsPending || projectsError || shares.isPending || shares.isError}
        onClick={() => void createShare()}>{busy ? '正在共享…' : `共享版本 ${skill.version}`}</button>
    </div> : <p className="account-settings-inline-note">技能已停用。启用后可创建共享；现有共享仍可在上方查看或撤回。</p>}
  </section>;
}

function PersonalExtensionsSettings() {
  const queryClient = useQueryClient();
  const skills = useQuery({ queryKey: ['personal-skills'], queryFn: async () => unwrapApiResponse(await api.GET('/api/skills')) });
  const shareProjects = useQuery({ queryKey: ['personal-skill-share-projects'], queryFn: projectApi.projects,
    enabled: (skills.data ?? []).some((skill) => skill.enabled), retry: false });
  const vault = useQuery({ queryKey: ['personal-vault-secrets'], queryFn: async () => unwrapApiResponse(await api.GET('/api/vault/secrets')) });
  const hosts = useQuery({ queryKey: ['personal-vault-host-targets'], queryFn: portalApi.hosts });
  const workspaces = useQuery({ queryKey: ['personal-vault-workspace-targets'], queryFn: portalApi.workspaces });
  const clients = useQuery({ queryKey: ['personal-vault-device-targets'], queryFn: portalApi.clients });
  const [selectedFiles, setSelectedFiles] = useState<SkillFileDraft[]>([]);
  const [preview, setPreview] = useState<SkillPreviewState | null>(null);
  const [previewExpired, setPreviewExpired] = useState(false);
  const [previewRequestKey, setPreviewRequestKey] = useState(() => newIdempotencyKey());
  const [skillBusy, setSkillBusy] = useState(false);
  const [skillError, setSkillError] = useState<string | null>(null);
  const [skillNotice, setSkillNotice] = useState<string | null>(null);
  const [vaultName, setVaultName] = useState('');
  const [vaultValue, setVaultValue] = useState('');
  const [vaultPurpose, setVaultPurpose] = useState<VaultPurpose>('api_key');
  const [vaultTargetKey, setVaultTargetKey] = useState('');
  const [vaultCapability, setVaultCapability] = useState<VaultCapability>('computer.observe');
  const [vaultBusy, setVaultBusy] = useState(false);
  const [vaultError, setVaultError] = useState<string | null>(null);
  const [vaultNotice, setVaultNotice] = useState<string | null>(null);
  const [vaultOneTimeValue, setVaultOneTimeValue] = useState<{ value: string; label: string } | null>(null);
  const [selectedRotateSecret, setSelectedRotateSecret] = useState<VaultSecret | null>(null);
  const [rotateValue, setRotateValue] = useState('');
  const [pendingRevoke, setPendingRevoke] = useState<{ secret: VaultSecret; key: string } | null>(null);
  const [createVaultKey, setCreateVaultKey] = useState(() => newIdempotencyKey());
  const [rotateVaultKey, setRotateVaultKey] = useState(() => newIdempotencyKey());

  useEffect(() => {
    if (!vaultOneTimeValue) return;
    const timeout = window.setTimeout(() => setVaultOneTimeValue(null), 60_000);
    return () => window.clearTimeout(timeout);
  }, [vaultOneTimeValue]);

  useEffect(() => {
    if (!preview || preview.data.state !== 'pending') return;
    const expiresAt = Date.parse(preview.data.expires_at);
    const maxTimerDelay = 2_147_483_647;
    let timeout = 0;
    const checkExpiry = () => {
      const remaining = expiresAt - Date.now();
      if (remaining <= 0) setPreviewExpired(true);
      else timeout = window.setTimeout(checkExpiry, Math.min(remaining, maxTimerDelay));
    };
    timeout = window.setTimeout(checkExpiry, Math.min(Math.max(0, expiresAt - Date.now()), maxTimerDelay));
    return () => window.clearTimeout(timeout);
  }, [preview]);

  const targetOptions = [
    ...(hosts.data?.items ?? []).map((host) => ({ kind: 'host' as const, id: host.id, label: host.name, capabilities: vaultCapabilities.host })),
    ...(clients.data?.items ?? []).filter((client) => !client.revoked).map((client) => ({
      kind: 'device' as const, id: client.id, label: `${client.display_name}（${client.platform}）`, capabilities: vaultCapabilities.device,
    })),
    ...(workspaces.data?.items ?? []).filter((workspace) => workspace.state === 'ready').map((workspace) => ({
      kind: 'workspace' as const, id: workspace.id, label: workspace.name,
      capabilities: workspace.is_read_only ? ['workspace.read'] as VaultCapability[] : vaultCapabilities.workspace,
    })),
  ];
  const selectedTarget = targetOptions.find((target) => `${target.kind}:${target.id}` === vaultTargetKey);
  const sourceQueries = [hosts, clients, workspaces];
  const targetListPending = sourceQueries.some((query) => query.isPending);
  const targetListFailures = sourceQueries.filter((query) => query.isError);
  const vaultFormBlocked = targetListPending || targetListFailures.length > 0 || targetOptions.length === 0;

  const chooseSkillFiles = (list: FileList | null) => {
    setSkillError(null);
    setSkillNotice(null);
    setPreview(null);
    setPreviewExpired(false);
    setPreviewRequestKey(newIdempotencyKey());
    try {
      const normalized = pathsForSkillFiles(Array.from(list ?? []));
      setSelectedFiles(normalized.map(({ file, path }) => ({
        file, path, objectID: randomLibraryObjectID(), objectKey: newIdempotencyKey(),
        uploadKey: newIdempotencyKey(), commitKey: newIdempotencyKey(),
      })));
    } catch (error) {
      setSelectedFiles([]);
      setSkillError(error instanceof Error ? error.message : '无法读取所选技能文件。');
    }
  };

  const makeSkillPreview = async (refresh = false) => {
    if (skillBusy || selectedFiles.length === 0) return;
    setSkillBusy(true);
    setSkillError(null);
    setSkillNotice(null);
    try {
      let files = selectedFiles;
      for (let index = 0; index < files.length; index += 1) {
        const currentFile = files[index];
        if (!currentFile || currentFile.attachmentID) continue;
        const attachmentID = await uploadSkillFile(currentFile);
        files = files.map((item, itemIndex) => itemIndex === index ? { ...item, attachmentID } : item);
        setSelectedFiles(files);
      }
      const requestKey = refresh ? newIdempotencyKey() : previewRequestKey;
      if (refresh) setPreviewRequestKey(requestKey);
      const result = unwrapApiResponse(await api.POST('/api/skill-imports/preview', {
        params: { header: { 'Idempotency-Key': requestKey } },
        body: { files: files.map((item) => ({ path: item.path, attachment_id: item.attachmentID! })) },
      }));
      setPreview({ data: result, confirmKey: newIdempotencyKey() });
      setPreviewExpired(result.state === 'expired' || Date.parse(result.expires_at) <= Date.now());
      setSkillNotice('文件已完成上传，请核对下面的路径、大小和摘要后再导入。');
    } catch (error) {
      setSkillError(errorDetails(error).message);
    } finally {
      setSkillBusy(false);
    }
  };

  const confirmSkillImport = async () => {
    if (!preview || skillBusy || preview.data.state !== 'pending' || Date.parse(preview.data.expires_at) <= Date.now()) return;
    setSkillBusy(true);
    setSkillError(null);
    setSkillNotice(null);
    try {
      const imported = unwrapApiResponse(await api.POST('/api/skill-imports', {
        params: { header: { 'Idempotency-Key': preview.confirmKey } },
        body: { preview_id: preview.data.preview_id, manifest_sha256: preview.data.manifest_sha256 },
      }));
      await queryClient.invalidateQueries({ queryKey: ['personal-skills'] });
      setPreview(null);
      setPreviewExpired(false);
      setSelectedFiles([]);
      setPreviewRequestKey(newIdempotencyKey());
      setSkillNotice(`“${imported.name}”已导入并保持停用。你可以在下方核对技能信息并手动启用。`);
    } catch (error) {
      setSkillError(errorDetails(error).message);
    } finally {
      setSkillBusy(false);
    }
  };

  const toggleSkill = async (skill: PersonalSkill) => {
    if (skillBusy) return;
    setSkillBusy(true);
    setSkillError(null);
    setSkillNotice(null);
    try {
      unwrapApiResponse(await api.POST('/api/skills/{id}/actions', {
        params: { path: { id: skill.skill_id } },
        body: { action: skill.enabled ? 'disable' : 'enable', expected_revision: skill.revision },
      }));
      await queryClient.invalidateQueries({ queryKey: ['personal-skills'] });
    } catch (error) {
      setSkillError(errorDetails(error).message);
    } finally {
      setSkillBusy(false);
    }
  };

  const resetCreateVaultKey = () => setCreateVaultKey(newIdempotencyKey());
  const resetRotateVaultKey = () => setRotateVaultKey(newIdempotencyKey());

  const createVaultSecret = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (vaultBusy || !vaultName.trim() || !vaultValue || !selectedTarget || !selectedTarget.capabilities.includes(vaultCapability)) return;
    const value = vaultValue;
    setVaultBusy(true);
    setVaultError(null);
    setVaultNotice(null);
    setVaultOneTimeValue(null);
    try {
      const result = unwrapApiResponse(await api.POST('/api/vault/secrets', {
        params: { header: { 'Idempotency-Key': createVaultKey } },
        body: { name: vaultName.trim(), scope: {
          target_kind: selectedTarget.kind, target_id: selectedTarget.id, capability: vaultCapability, purpose: vaultPurpose,
        }, value },
      }));
      setVaultOneTimeValue({ value, label: `“${result.secret.name}”本次提交的值` });
      setVaultValue('');
      setVaultName('');
      resetCreateVaultKey();
      await queryClient.invalidateQueries({ queryKey: ['personal-vault-secrets'] });
      setVaultNotice('密钥已加密保存。服务端只返回元数据；本次填写值在此临时显示，关闭后无法再次读取。');
    } catch (error) {
      setVaultError(errorDetails(error).message);
    } finally {
      setVaultBusy(false);
    }
  };

  const rotateVaultSecret = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (vaultBusy || !selectedRotateSecret || !rotateValue) return;
    const value = rotateValue;
    setVaultBusy(true);
    setVaultError(null);
    setVaultNotice(null);
    setVaultOneTimeValue(null);
    try {
      const result = unwrapApiResponse(await api.PUT('/api/vault/secrets/{id}', {
        params: { path: { id: selectedRotateSecret.id }, header: { 'Idempotency-Key': rotateVaultKey } },
        body: { expected_version: selectedRotateSecret.version, value },
      }));
      setVaultOneTimeValue({ value, label: `“${result.secret.name}”轮换时提交的值` });
      setRotateValue('');
      setSelectedRotateSecret(null);
      resetRotateVaultKey();
      await queryClient.invalidateQueries({ queryKey: ['personal-vault-secrets'] });
      setVaultNotice('密钥已轮换，旧版本已失效。新值仅在此临时显示，关闭后无法再次读取。');
    } catch (error) {
      setVaultError(errorDetails(error).message);
    } finally {
      setVaultBusy(false);
    }
  };

  const revokeVaultSecret = async () => {
    if (vaultBusy || !pendingRevoke) return;
    setVaultBusy(true);
    setVaultError(null);
    setVaultNotice(null);
    try {
      unwrapApiResponse(await api.DELETE('/api/vault/secrets/{id}', {
        params: { path: { id: pendingRevoke.secret.id }, header: { 'Idempotency-Key': pendingRevoke.key } },
        body: { expected_version: pendingRevoke.secret.version },
      }));
      setPendingRevoke(null);
      await queryClient.invalidateQueries({ queryKey: ['personal-vault-secrets'] });
      setVaultNotice('密钥已撤销，不能再由受授权目标读取。');
    } catch (error) {
      setVaultError(errorDetails(error).message);
    } finally {
      setVaultBusy(false);
    }
  };

  return <section className="account-settings-card" aria-labelledby="extensions-title">
    <header className="account-settings-card-heading">
      <h2 id="extensions-title">个人技能与密钥</h2>
      <p>导入仅当前账号可用的技能，并管理按目标授权的加密密钥。</p>
    </header>
    <div className="account-settings-card-body account-settings-extensions-body">
      <section className="account-settings-info-block" aria-labelledby="personal-skills-title">
        <div>
          <h3 id="personal-skills-title">导入技能</h3>
          <p>选择含根目录 SKILL.md 的文件夹。导入后保持停用；启用的已导入技能可共享固定版本到项目。共享不会增加工具或电脑权限，技能正文不会在共享状态中回显。</p>
        </div>
        <label className="account-settings-file-picker">
          <span>选择技能文件夹或文件</span>
          <input type="file" multiple aria-label="选择技能文件夹或文件" onChange={(event) => {
            chooseSkillFiles(event.currentTarget.files);
            event.currentTarget.value = '';
          }} ref={(element) => {
            if (element && !element.hasAttribute('webkitdirectory')) element.setAttribute('webkitdirectory', '');
          }} />
        </label>
        {selectedFiles.length > 0 && <p className="account-settings-inline-note">已选 {selectedFiles.length} 个文件，共 {formatBytes(selectedFiles.reduce((total, item) => total + item.file.size, 0))}。单文件上限 512 KiB，总量上限 2 MiB。</p>}
        {skillError && <p className="notice notice-warning" role="alert">{skillError}</p>}
        {skillNotice && <p className="notice notice-info" role="status">{skillNotice}</p>}
        {preview && <div className="account-settings-skill-preview" aria-labelledby="skill-preview-title">
          <h4 id="skill-preview-title">导入预览</h4>
          <p>文件 {preview.data.file_count} 个 · 合计 {formatBytes(preview.data.total_bytes)} · 清单摘要 <code>{preview.data.manifest_sha256}</code></p>
          <ul>
            {preview.data.files.map((file) => <li key={file.path}><span>{file.path}</span><span>{formatBytes(file.size_bytes)}</span><code>{file.sha256}</code></li>)}
          </ul>
          <p>预览有效期至 <time dateTime={preview.data.expires_at}>{new Date(preview.data.expires_at).toLocaleString()}</time>。服务端会校验预览摘要后才导入。</p>
          {preview.data.state === 'expired' || previewExpired
            ? <button type="button" className="button button-secondary" disabled={skillBusy} onClick={() => void makeSkillPreview(true)}>重新生成预览</button>
            : <button type="button" className="button button-primary" disabled={skillBusy || preview.data.state !== 'pending'} onClick={() => void confirmSkillImport()}>{skillBusy ? '正在导入…' : '确认导入并保持停用'}</button>}
        </div>}
        {!preview && <button type="button" className="button button-primary" disabled={skillBusy || selectedFiles.length === 0} onClick={() => void makeSkillPreview()}>{skillBusy ? '正在上传并生成预览…' : '上传文件并生成预览'}</button>}
        {skills.isPending ? <p role="status" className="notice notice-info">正在读取已导入技能…</p>
          : skills.isError ? <div className="notice notice-warning" role="alert">{errorDetails(skills.error).message}<button type="button" className="button button-secondary" onClick={() => void skills.refetch()}>重试</button></div>
            : (skills.data ?? []).length === 0 ? <p className="account-settings-inline-note">还没有导入技能。</p>
              : <div className="account-settings-imported-skills">
                <ul className="account-settings-extension-list">{skills.data?.map((skill) => <li key={skill.skill_id}>
                  <div><strong>{skill.name}</strong><p>{skill.description || '暂无说明'} · 版本 {skill.version} · {skill.enabled ? '已启用' : '已停用'}</p><code>SHA-256 {skill.digest}</code></div>
                  <button type="button" className="button button-secondary" disabled={skillBusy} onClick={() => void toggleSkill(skill)}>{skill.enabled ? '停用' : '启用'}</button>
                </li>)}</ul>
                {skills.data?.map((skill) => <PersonalSkillSharing key={skill.skill_id} skill={skill} projects={shareProjects.data ?? []}
                  projectsPending={shareProjects.isPending} projectsError={shareProjects.isError} onRetryProjects={() => void shareProjects.refetch()} />)}
              </div>}
      </section>

      <section className="account-settings-info-block" aria-labelledby="personal-vault-title">
        <div>
          <h3 id="personal-vault-title">密钥库</h3>
          <p>密钥按账号和目标范围加密保存。当前管理接口不返回密钥值，且尚未接入 Agent 或第三方服务的自动注入。</p>
        </div>
        {targetListFailures.length > 0 && <p className="notice notice-warning" role="alert">无法读取部分授权目标；为避免选择不完整，此时不能创建密钥。<button type="button" className="button button-secondary" onClick={() => void Promise.all(sourceQueries.map((query) => query.refetch()))}>重试目标列表</button></p>}
        {vaultError && <p className="notice notice-warning" role="alert">{vaultError}</p>}
        {vaultNotice && <p className="notice notice-info" role="status">{vaultNotice}</p>}
        {vaultOneTimeValue && <div className="account-settings-one-time-secret" role="status" aria-label="一次性密钥值">
          <p>{vaultOneTimeValue.label}（60 秒后自动隐藏）：</p><code>{vaultOneTimeValue.value}</code>
          <button type="button" className="button button-secondary" onClick={() => setVaultOneTimeValue(null)}>我已保存，隐藏此值</button>
        </div>}
        <form className="account-settings-vault-form" onSubmit={(event) => void createVaultSecret(event)}>
          <label>密钥名称<input value={vaultName} maxLength={80} disabled={vaultFormBlocked} onChange={(event) => { setVaultName(event.target.value); resetCreateVaultKey(); }} required /></label>
          <label>授权目标<select aria-label="授权目标" value={vaultTargetKey} disabled={vaultFormBlocked} onChange={(event) => {
            const next = targetOptions.find((target) => `${target.kind}:${target.id}` === event.target.value);
            setVaultTargetKey(event.target.value);
            setVaultCapability(next?.capabilities[0] ?? 'computer.observe');
            resetCreateVaultKey();
          }} required>
            <option value="">{targetListPending ? '正在读取授权目标…' : targetOptions.length ? '选择一个授权目标' : '没有可用的授权目标'}</option>
            {targetOptions.map((target) => <option key={`${target.kind}:${target.id}`} value={`${target.kind}:${target.id}`}>{targetKindLabels[target.kind]}：{target.label}（{target.id}）</option>)}
          </select></label>
          <label>能力范围<select aria-label="能力范围" value={vaultCapability} disabled={!selectedTarget || vaultFormBlocked} onChange={(event) => { setVaultCapability(event.target.value as VaultCapability); resetCreateVaultKey(); }} required>
            {selectedTarget?.capabilities.map((capability) => <option key={capability} value={capability}>{capabilityLabels[capability]}</option>)}
          </select></label>
          <label>密钥用途<select value={vaultPurpose} disabled={vaultFormBlocked} onChange={(event) => { setVaultPurpose(event.target.value as VaultPurpose); resetCreateVaultKey(); }}>
            {vaultPurposes.map((purpose) => <option key={purpose.value} value={purpose.value}>{purpose.label}</option>)}
          </select></label>
          <label className="account-settings-vault-value">密钥值<input type="password" autoComplete="new-password" value={vaultValue} maxLength={32768} disabled={vaultFormBlocked} onChange={(event) => { setVaultValue(event.target.value); resetCreateVaultKey(); }} required /></label>
          <button type="submit" className="button button-primary" disabled={vaultBusy || vaultFormBlocked || !selectedTarget || !vaultName.trim() || !vaultValue || !selectedTarget.capabilities.includes(vaultCapability)}>{vaultBusy ? '正在保存…' : '加密保存密钥'}</button>
        </form>
        {selectedRotateSecret && <form className="account-settings-vault-form account-settings-vault-rotate" onSubmit={(event) => void rotateVaultSecret(event)}>
          <h4>轮换“{selectedRotateSecret.name}”</h4>
          <label>新密钥值<input type="password" autoComplete="new-password" value={rotateValue} maxLength={32768} onChange={(event) => { setRotateValue(event.target.value); resetRotateVaultKey(); }} required /></label>
          <div><button type="submit" className="button button-primary" disabled={vaultBusy || !rotateValue}>确认轮换</button><button type="button" className="button button-secondary" onClick={() => { setSelectedRotateSecret(null); setRotateValue(''); resetRotateVaultKey(); }}>取消</button></div>
        </form>}
        {pendingRevoke && <div className="account-settings-revoke-confirm" role="alertdialog" aria-label="确认撤销密钥">
          <p>撤销“{pendingRevoke.secret.name}”后，授权目标将不能再读取该密钥。</p>
          <button type="button" className="button button-danger" disabled={vaultBusy} onClick={() => void revokeVaultSecret()}>{vaultBusy ? '正在撤销…' : '确认撤销'}</button>
          <button type="button" className="button button-secondary" disabled={vaultBusy} onClick={() => setPendingRevoke(null)}>取消</button>
        </div>}
        {vault.isPending ? <p role="status" className="notice notice-info">正在读取密钥元数据…</p>
          : vault.isError ? <div className="notice notice-warning" role="alert">{errorDetails(vault.error).message}<button type="button" className="button button-secondary" onClick={() => void vault.refetch()}>重试</button></div>
            : (vault.data ?? []).length === 0 ? <p className="account-settings-inline-note">还没有保存密钥。</p>
              : <ul className="account-settings-extension-list">{vault.data?.map((secret) => <li key={secret.id}>
                <div><strong>{secret.name}</strong><p>{targetKindLabels[secret.scope.target_kind]} {secret.scope.target_id} · {capabilityLabels[secret.scope.capability]} · {secret.status === 'active' ? '有效' : '已撤销'} · 版本 {secret.version}</p><span>{vaultPurposes.find((purpose) => purpose.value === secret.scope.purpose)?.label ?? secret.scope.purpose}</span></div>
                {secret.status === 'active' && <div className="account-settings-row-actions">
                  <button type="button" className="button button-secondary" disabled={vaultBusy} onClick={() => { setSelectedRotateSecret(secret); setRotateValue(''); resetRotateVaultKey(); }}>轮换</button>
                  <button type="button" className="button button-secondary" disabled={vaultBusy} onClick={() => setPendingRevoke({ secret, key: newIdempotencyKey() })}>撤销</button>
                </div>}
              </li>)}</ul>}
      </section>
    </div>
  </section>;
}

const roleLabels: Record<string, string> = {
  user: '普通用户', admin: '管理员', super_admin: '超级管理员',
};

const accountSections = [
  { id: 'account', title: '账号' },
  { id: 'personal-data', title: '个人数据' },
  { id: 'extensions', title: '扩展能力' },
] as const;
type AccountSectionID = typeof accountSections[number]['id'];

export function AccountSettings() {
  const { user } = useAuth();
  const [activeSection, setActiveSection] = useState<AccountSectionID>('account');
  const [loadedSections, setLoadedSections] = useState<Set<AccountSectionID>>(() => new Set(['account']));
  const displayName = user?.name || '当前账号';

  return <section className="account-settings-page">
    <header className="account-settings-heading"><h1>账户设置</h1><p>管理账号安全、登录设备和个人数据。</p></header>
    <nav className="account-settings-tabs" role="tablist" aria-label="账户设置分区">
      {accountSections.map((item) => <button key={item.id} type="button" role="tab" id={`account-settings-tab-${item.id}`}
        aria-selected={activeSection === item.id} aria-controls={`account-settings-panel-${item.id}`}
        className="account-settings-tab" onClick={() => {
          setActiveSection(item.id);
          setLoadedSections((current) => current.has(item.id) ? current : new Set(current).add(item.id));
        }}>{item.title}</button>)}
    </nav>
    <section className="account-settings-panel" role="tabpanel" id="account-settings-panel-account" aria-labelledby="account-settings-tab-account" hidden={activeSection !== 'account'}>
      {loadedSections.has('account') && <section className="account-settings-card" aria-labelledby="account-info-title">
        <header className="account-settings-card-heading">
          <h2 id="account-info-title">账号与安全</h2>
          <p>查看账号信息并管理登录方式。</p>
        </header>
        <div className="account-settings-card-body">
          <div className="account-settings-account-row">
            <span className="account-settings-avatar" aria-hidden="true">{displayName.trim().slice(0, 1).toUpperCase()}</span>
            <div className="account-settings-account-copy">
              <div className="account-settings-name"><h3>{displayName}</h3><span className="status status-ready">{user ? roleLabels[user.role] ?? '已登录' : '加载中'}</span></div>
              <p>账号权限由服务端管理。</p>
            </div>
          </div>
          <div className="account-settings-action-row">
            <div><h3>登录密码</h3><p>修改密码后，其他设备需要重新登录。</p></div>
            <Link className="button button-secondary" to="/settings/password">修改密码</Link>
          </div>
          <div className="account-settings-action-row">
            <div><h3>已登录设备</h3><p>查看或撤销已登录的电脑和手机。</p></div>
            <Link className="button button-secondary" to="/clients">管理客户端</Link>
          </div>
          <DesktopNotificationSettings />
        </div>
      </section>}
    </section>
    <section className="account-settings-panel" role="tabpanel" id="account-settings-panel-personal-data" aria-labelledby="account-settings-tab-personal-data" hidden={activeSection !== 'personal-data'}>
      {loadedSections.has('personal-data') && <PersonalSyncSettings />}
    </section>
    <section className="account-settings-panel" role="tabpanel" id="account-settings-panel-extensions" aria-labelledby="account-settings-tab-extensions" hidden={activeSection !== 'extensions'}>
      {loadedSections.has('extensions') && <PersonalExtensionsSettings />}
    </section>
  </section>;
}
