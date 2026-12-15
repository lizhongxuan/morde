import { useState, type FormEvent } from 'react';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { Modal } from '../components/Modal';
import { MordeIcon } from '../components/MordeIcon';
import type { components } from '../api/schema';
import type { PersonalObject } from './personal-data-store';
import './PersonalSkills.css';

export type SkillFields = { name: string; description: string; content: string };
export type PersonalSkillBody = SkillFields & {
  scope: 'personal';
  status: 'candidate' | 'validated' | 'active';
  source?: components['schemas']['PersonalSkillCandidateSource'];
};

const builtinExamples = [
  { name: '修复缺陷', description: '复现问题，定位并修复原因，再跑回归。', icon: 'tasks' },
  { name: '交付产品改动', description: '找到实际入口，完成并核验改动，再交付差异和结果。', icon: 'spark' },
] as const;

function SkillEditor({ item, onClose, onSave }: {
  item?: PersonalObject;
  onClose: () => void;
  onSave: (fields: SkillFields, item?: PersonalObject) => Promise<boolean>;
}) {
  const initial = item?.body as PersonalSkillBody | undefined;
  const [name, setName] = useState(initial?.name ?? '');
  const [description, setDescription] = useState(initial?.description ?? '');
  const [content, setContent] = useState(initial?.content ?? '');
  const [saving, setSaving] = useState(false);
  const close = () => { if (!saving) onClose(); };

  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (saving || !name.trim() || !description.trim() || !content.trim()) return;
    setSaving(true);
    try {
      if (await onSave({ name: name.trim(), description: description.trim(), content: content.trim() }, item)) onClose();
    } finally {
      setSaving(false);
    }
  };

  return <Modal title={item ? '编辑技能草稿' : '新建技能'} onClose={close}>
    <form className="personal-skills-editor" onSubmit={(event) => void submit(event)}>
      <div className="modal-body">
        <label>名称<input value={name} onChange={(event) => setName(event.target.value)} placeholder="整理周报" maxLength={80} required /></label>
        <label>什么时候使用<input value={description} onChange={(event) => setDescription(event.target.value)} placeholder="需要汇总本周工作时" maxLength={240} required /></label>
        <label>怎么做<textarea value={content} onChange={(event) => setContent(event.target.value)} placeholder="按顺序写下每个步骤" rows={6} maxLength={8192} required /></label>
      </div>
      <footer className="modal-actions">
        <button type="button" className="button button-secondary" onClick={close} disabled={saving}>取消</button>
        <button type="submit" className="button button-primary" disabled={saving || !name.trim() || !description.trim() || !content.trim()}>{saving ? '正在保存…' : '保存草稿'}</button>
      </footer>
    </form>
  </Modal>;
}

type SkillDialog =
  | { kind: 'create' }
  | { kind: 'details' | 'edit' | 'delete'; item: PersonalObject };

export function PersonalSkills({ items, pendingIDs, canChange, syncing, onSave, onEnable, onDisable, onDelete }: {
  items: PersonalObject[];
  pendingIDs: ReadonlySet<string>;
  canChange: boolean;
  syncing: boolean;
  onSave: (fields: SkillFields, item?: PersonalObject) => Promise<boolean>;
  onEnable: (item: PersonalObject) => Promise<void>;
  onDisable: (item: PersonalObject) => Promise<void>;
  onDelete: (id: string) => Promise<void>;
}) {
  const [dialog, setDialog] = useState<SkillDialog | null>(null);
  const [enablingID, setEnablingID] = useState<string | null>(null);
  const [disablingID, setDisablingID] = useState<string | null>(null);
  const close = () => setDialog(null);
  const originalDialogItem = dialog && dialog.kind !== 'create' ? dialog.item : undefined;
  const currentDialogItem = originalDialogItem && items.find((item) => item.object_id === originalDialogItem.object_id);
  const dialogItem = dialog?.kind === 'details' ? currentDialogItem ?? originalDialogItem : originalDialogItem;
  const dialogBody = dialogItem?.body as PersonalSkillBody | undefined;
  const canChangeDialogItem = canChange && dialogItem && !pendingIDs.has(dialogItem.object_id) &&
    currentDialogItem?.revision === dialogItem.revision;

  const enable = async (item: PersonalObject) => {
    setEnablingID(item.object_id);
    try {
      await onEnable(item);
    } finally {
      setEnablingID(null);
    }
  };

  const disable = async (item: PersonalObject) => {
    setDisablingID(item.object_id);
    try {
      await onDisable(item);
    } finally {
      setDisablingID(null);
    }
  };

  return <section className="personal-skills-page" aria-labelledby="personal-skills-title">
    <div className="personal-skills-content">
      <header className="personal-skills-heading">
        <div>
          <h2 id="personal-skills-title">技能</h2>
          <p>把常用的做事方法保存下来，供 Morde 在个人对话中使用。</p>
        </div>
        <button type="button" className="button button-primary personal-skills-add" disabled={!canChange}
          onClick={() => setDialog({ kind: 'create' })}><MordeIcon name="plus" />新建技能</button>
      </header>

      <section className="personal-skills-group" aria-labelledby="personal-skills-mine">
        <h3 id="personal-skills-mine">我的技能</h3>
        {items.length === 0 ? <div className="personal-skills-empty">
          <span className="personal-skill-icon"><MordeIcon name="tasks" /></span>
          <p>还没有自定义技能</p>
          <span>可以从整理周报之类的重复工作开始。</span>
        </div> : <ul className="personal-skills-list">
          {items.map((item) => {
            const body = item.body as PersonalSkillBody;
            const pending = pendingIDs.has(item.object_id);
            const enabling = enablingID === item.object_id;
            const disabling = disablingID === item.object_id;
            const active = body.status === 'active' && !pending && !enabling && !disabling;
            const status = enabling ? '正在启用' : disabling ? '正在停用' : pending ? (syncing ? '正在同步' : '待同步') : active ? '已启用' : '未启用';
            return <li key={item.object_id} className="personal-skill-row">
              <button type="button" className="personal-skill-open" aria-label={`查看 ${body.name}`}
                onClick={() => setDialog({ kind: 'details', item })}>
                <span className="personal-skill-icon"><MordeIcon name="tasks" /></span>
                <span className="personal-skill-text"><strong>{body.name}</strong><span>{body.description}</span></span>
              </button>
              <div className="personal-skill-controls">
                <span className="personal-skill-status" data-active={active} role="status">{status}</span>
                {!active && !pending && !enabling && <button type="button" className="button button-small button-secondary"
                  aria-label={`启用 ${body.name}`} disabled={!canChange || enablingID !== null} onClick={() => void enable(item)}>启用</button>}
              </div>
            </li>;
          })}
        </ul>}
      </section>

      <section className="personal-skills-group" aria-labelledby="personal-skills-builtin">
        <h3 id="personal-skills-builtin">内置技能示例</h3>
        <ul className="personal-skills-builtins">
          {builtinExamples.map(({ name, description, icon }) => <li key={name}>
            <span className="personal-skill-icon"><MordeIcon name={icon} /></span>
            <div><strong>{name}</strong><p>{description}</p></div>
          </li>)}
        </ul>
      </section>
    </div>

    {(dialog?.kind === 'create' || dialog?.kind === 'edit') &&
      <SkillEditor item={dialogItem} onClose={close} onSave={onSave} />}

    {dialog?.kind === 'details' && dialogItem && dialogBody && <Modal title={dialogBody.name} onClose={close}>
      <div className="modal-body personal-skills-detail">
        <div><h3>什么时候使用</h3><p>{dialogBody.description}</p></div>
        <div><h3>怎么做</h3><p>{dialogBody.content}</p></div>
        {dialogBody.source && <div className="personal-skill-source">
          <h3>来源</h3>
          <p>来自任务中的已核验结论（任务修订 {dialogBody.source.task_revision}）。</p>
          <p className="muted">每次使用前都会重新核对来源；来源变化或失效时，这项技能将停止提供。</p>
        </div>}
      </div>
      <footer className="modal-actions">
        {dialogBody.source && dialogBody.status === 'active' && <button type="button" className="button button-secondary"
          disabled={!canChangeDialogItem || disablingID !== null} onClick={() => void disable(dialogItem)}>
          {disablingID === dialogItem.object_id ? '正在停用…' : '停用'}
        </button>}
        <button type="button" className="button button-secondary" disabled={!canChangeDialogItem}
          onClick={() => setDialog({ kind: 'delete', item: dialogItem })}>{dialogBody.source ? '撤回并删除' : dialogBody.status === 'active' ? '停用并删除' : '删除草稿'}</button>
        {dialogBody.status === 'candidate' && <button type="button" className="button button-primary"
          disabled={!canChangeDialogItem} onClick={() => setDialog({ kind: 'edit', item: dialogItem })}>编辑草稿</button>}
      </footer>
    </Modal>}

    {dialog?.kind === 'delete' && dialogItem && dialogBody && <ConfirmDialog title={`删除「${dialogBody.name}」`}
      description={dialogBody.source ? '撤回后，Morde 会停止使用这项技能，并撤销它的任务来源授权。' : dialogBody.status === 'active' ? '删除后，Morde 会停止使用这项技能。' : '删除后，这份草稿将无法找回。'}
      confirmLabel={dialogBody.source ? '撤回并删除' : '删除'} danger confirmDisabled={!canChangeDialogItem}
      onClose={close} onConfirm={() => { void onDelete(dialogItem.object_id); close(); }} />}
  </section>;
}
