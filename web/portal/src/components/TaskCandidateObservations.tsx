import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useRef, useState } from 'react';
import { errorDetails, newIdempotencyKey, portalApi } from '../app/api';
import type { TaskCandidateObservation, TaskCandidateObservationEvidenceRef, TaskCandidateObservationRequest,
  TaskCandidateObservationResult } from '../app/api';
import type { components } from '../api/schema';

type Task = components['schemas']['Task'];
type Artifact = Task['artifacts'][number];
type Step = Task['steps'][number];
type Requirement = NonNullable<NonNullable<Task['plan']>['requirement_manifest']>['obligations'][number];

function verifiedCurrentArtifact(artifact: Artifact, workspaceID: string, workspaceRevision: number): boolean {
  return artifact.verified && artifact.workspace_id === workspaceID && artifact.workspace_revision === workspaceRevision &&
    Number.isSafeInteger(artifact.size_bytes) && (artifact.size_bytes ?? -1) >= 0 &&
    typeof artifact.sha256 === 'string' && /^[0-9a-f]{64}$/u.test(artifact.sha256);
}

function currentSuccessfulToolStep(step: Step, revision: number): boolean {
  return step.kind === 'tool' && step.status === 'succeeded' && step.task_revision === revision;
}

function requiredRequirementMappings(task: Task, obligations: Requirement[]): Map<string, string[]> {
  const mappings = new Map(obligations.map((item) => [item.id, [] as string[]]));
  for (const step of task.plan?.steps ?? []) {
    const check = step.verification_check;
    if (check?.basis !== 'required') continue;
    for (const requirementID of check.requirement_ids ?? []) {
      mappings.get(requirementID)?.push(step.id);
    }
  }
  return mappings;
}

function observationResultLabel(value: TaskCandidateObservationResult): string {
  if (value === 'pass') return '观察到符合';
  if (value === 'fail') return '观察到不符合';
  return '无法判断';
}

function observationEvidenceLabel(value: TaskCandidateObservationEvidenceRef): string {
  return value.kind === 'artifact' ? `产物 ${value.id}` : `成功步骤 ${value.id}`;
}

function utf8ByteLength(value: string): number {
  return new TextEncoder().encode(value).byteLength;
}

function observationEvidenceLink(taskID: string, value: TaskCandidateObservationEvidenceRef) {
  return value.kind === 'artifact'
    ? <a href={portalApi.taskArtifactContentURL(taskID, value.id)} download>打开候选产物 {value.id}</a>
    : <a href={`#task-step-status-${encodeURIComponent(taskID)}-${encodeURIComponent(value.id)}`}>查看成功步骤 {value.id}</a>;
}

function observationListMatches(value: TaskCandidateObservation[], task: Task, taskRevision: number, planRevision: number): boolean {
  const manifest = task.plan?.requirement_manifest;
  const requirementIDs = new Set(manifest?.obligations.map((item) => item.id) ?? []);
  return value.every((item) => item.task_id === task.id && item.task_revision === taskRevision && item.plan_revision === planRevision &&
    requirementIDs.has(item.requirement_id) && item.workspace_id === task.workspace_id &&
    item.workspace_revision === task.workspace_checkpoint_revision && item.client_build_identity_status === 'client_reported_unverified' &&
    item.source === 'user_client_observation');
}

export function TaskCandidateObservations({ task, actorID }: { task: Task; actorID: string }) {
  const queryClient = useQueryClient();
  const pendingEvent = useRef<{ fingerprint: string; eventID: string } | null>(null);
  const [requirementID, setRequirementID] = useState('');
  const [surface, setSurface] = useState('morde-pc');
  const [buildIdentity, setBuildIdentity] = useState('morde-pc');
  const [inputAction, setInputAction] = useState('');
  const [expectedPostcondition, setExpectedPostcondition] = useState('');
  const [observedResult, setObservedResult] = useState<TaskCandidateObservationResult>('inconclusive');
  const [evidenceKey, setEvidenceKey] = useState('');
  const plan = task.plan;
  const manifest = plan?.requirement_manifest;
  const taskRevision = task.current_revision;
  const planRevision = plan?.revision;
  const workspaceID = task.workspace_id;
  const workspaceRevision = task.workspace_checkpoint_revision;
  const taskRevisionReady = Number.isSafeInteger(taskRevision) && taskRevision! >= 0 && task.desired_revision === taskRevision &&
    plan?.task_revision === taskRevision;
  const candidateReady = Boolean(manifest && /^[0-9a-f]{64}$/u.test(manifest.digest) && workspaceID &&
    Number.isSafeInteger(workspaceRevision) && workspaceRevision! >= 0 && taskRevisionReady &&
    Number.isSafeInteger(planRevision) && planRevision! > 0);
  const canObserve = Boolean(actorID && (task.owner_id === actorID || task.initiator_id === actorID));
  const candidateFence = candidateReady ? `${task.id}:${taskRevision}:${planRevision}:${workspaceID}:${workspaceRevision}` : '';
  const mappings = requiredRequirementMappings(task, manifest?.obligations ?? []);
  const mappedRequirements = (manifest?.obligations ?? []).filter((item) => mappings.get(item.id)?.length === 1);
  const currentArtifacts = candidateReady
    ? task.artifacts.filter((artifact) => verifiedCurrentArtifact(artifact, workspaceID!, workspaceRevision!)) : [];
  const currentSteps = candidateReady ? task.steps.filter((step) => currentSuccessfulToolStep(step, taskRevision!)) : [];
  const evidenceOptions = [
    ...currentArtifacts.map((artifact) => ({ key: `artifact:${artifact.id}`, label: `产物 · ${artifact.label}`, ref: { kind: 'artifact' as const, id: artifact.id } })),
    ...currentSteps.map((step) => ({ key: `step:${step.id}`, label: `成功工具步骤 · ${step.title}`, ref: { kind: 'step' as const, id: step.id } })),
  ];
  const selectedRequirement = mappedRequirements.find((item) => item.id === requirementID) ?? mappedRequirements[0];
  const selectedEvidence = evidenceOptions.find((item) => item.key === evidenceKey) ?? evidenceOptions[0];
  const surfaceValid = surface === surface.trim() && utf8ByteLength(surface) > 0 && utf8ByteLength(surface) <= 128 &&
    !Array.from(surface).some((character) => character === '\\' || (character.codePointAt(0) ?? 0) <= 0x20 || character.codePointAt(0) === 0x7f);
  const buildIdentityValid = /^[A-Za-z0-9._:+-]{1,128}$/u.test(buildIdentity);
  const inputActionValid = inputAction === inputAction.trim() && utf8ByteLength(inputAction) > 0 && utf8ByteLength(inputAction) <= 2048;
  const expectedPostconditionValid = expectedPostcondition === expectedPostcondition.trim() && utf8ByteLength(expectedPostcondition) > 0 &&
    utf8ByteLength(expectedPostcondition) <= 2048;
  const query = useQuery({
    queryKey: ['task-candidate-observations', task.id, actorID, taskRevision ?? -1, planRevision ?? -1, workspaceID ?? '', workspaceRevision ?? -1],
    queryFn: () => portalApi.taskCandidateObservations(task.id, taskRevision!, planRevision!),
    enabled: candidateReady && canObserve,
    retry: false,
    staleTime: 0,
  });
  const mutation = useMutation({
    mutationFn: () => {
      if (!selectedRequirement || !selectedEvidence || !candidateReady || !taskRevisionReady || !canObserve ||
        !surfaceValid || !buildIdentityValid || !inputActionValid || !expectedPostconditionValid) {
        throw new Error('当前候选或观察内容不完整。');
      }
      const fingerprint = JSON.stringify({ candidateFence, requirementID: selectedRequirement.id, surface, buildIdentity,
        inputAction, expectedPostcondition, observedResult, evidence: selectedEvidence.key });
      const eventID = pendingEvent.current?.fingerprint === fingerprint ? pendingEvent.current.eventID : newIdempotencyKey();
      pendingEvent.current = { fingerprint, eventID };
      const request: TaskCandidateObservationRequest = {
        task_id: task.id,
        task_revision: taskRevision!,
        plan_revision: planRevision!,
        requirement_id: selectedRequirement.id,
        client_event_id: eventID,
        client_build_identity: buildIdentity.trim(),
        surface: surface.trim(),
        input_action: inputAction.trim(),
        expected_postcondition: expectedPostcondition.trim(),
        observed_result: observedResult,
        evidence_ref: selectedEvidence.ref,
      };
      return portalApi.recordTaskCandidateObservation(task.id, request);
    },
    onSuccess: async () => {
      pendingEvent.current = null;
      setInputAction('');
      setExpectedPostcondition('');
      setObservedResult('inconclusive');
      await queryClient.invalidateQueries({ queryKey: ['task-candidate-observations', task.id] });
    },
  });
  const observations = query.data?.items ?? [];
  const recentObservations = observations.slice(-100);
  const listMatches = query.data ? observationListMatches(observations, task, taskRevision!, planRevision!) : false;
  const resultOptions: Array<{ value: TaskCandidateObservationResult; label: string }> = [
    { value: 'pass', label: '观察到符合' }, { value: 'fail', label: '观察到不符合' }, { value: 'inconclusive', label: '无法判断' },
  ];

  return <section className="task-activity-k2 task-candidate-observations" aria-label="客户端候选观察">
    <h4>客户端候选观察</h4>
    <p>请先在实际客户端操作当前候选，再记录看到了什么。此记录是用户/客户端自述，不是可信 Runner 回执，也不会单独把任务核验标为通过。</p>
    {!taskRevisionReady && <p role="status">Task 或计划修订正在变化；旧观察不适用于新版本，当前不能记录。</p>}
    {taskRevisionReady && !candidateReady && <p role="status">当前候选的 Workspace 或要求清单身份不可用；需要先取得稳定候选。</p>}
    {!canObserve && <p role="status">只有当前任务发起人/所有者可以提交此观察。</p>}
    {candidateReady && <p>绑定 Task 修订 {taskRevision}、计划修订 {planRevision}、Workspace 修订 {workspaceRevision}。候选变化后，旧观察不会显示为当前观察。</p>}
    {candidateReady && canObserve && <>
      {mappedRequirements.length === 0
        ? <p role="status">当前要求清单没有唯一对应的必需检查，暂不能登记逐项观察。</p>
        : <form className="task-candidate-observation-form" onSubmit={(event) => { event.preventDefault(); mutation.mutate(); }}>
          <label>当前要求
            <select value={selectedRequirement?.id ?? ''} onChange={(event) => setRequirementID(event.currentTarget.value)}>
              {mappedRequirements.map((item) => <option key={item.id} value={item.id}>{item.statement}</option>)}
            </select>
          </label>
          <label>实际操作界面（自述）
            <input value={surface} maxLength={128} aria-invalid={surface.length > 0 && !surfaceValid}
              onChange={(event) => setSurface(event.currentTarget.value)} required />
          </label>
          <label>客户端构建标识（自述，服务端未验证）
            <input value={buildIdentity} maxLength={128} aria-invalid={buildIdentity.length > 0 && !buildIdentityValid}
              onChange={(event) => setBuildIdentity(event.currentTarget.value)} required />
          </label>
          <label>完成的真实输入/操作
            <textarea value={inputAction} maxLength={2048} aria-invalid={inputAction.length > 0 && !inputActionValid}
              onChange={(event) => setInputAction(event.currentTarget.value)} required />
          </label>
          <label>预期的可观察结果
            <textarea value={expectedPostcondition} maxLength={2048} aria-invalid={expectedPostcondition.length > 0 && !expectedPostconditionValid}
              onChange={(event) => setExpectedPostcondition(event.currentTarget.value)} required />
          </label>
          <label>实际观察
            <select value={observedResult} onChange={(event) => setObservedResult(event.currentTarget.value as TaskCandidateObservationResult)}>
              {resultOptions.map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}
            </select>
          </label>
          <label>当前候选证据
            <select value={selectedEvidence?.key ?? ''} onChange={(event) => setEvidenceKey(event.currentTarget.value)} required>
              {evidenceOptions.length === 0 && <option value="">没有当前候选证据</option>}
              {evidenceOptions.map((item) => <option key={item.key} value={item.key}>{item.label}</option>)}
            </select>
          </label>
          <small>提交时服务端会复核证据是否属于本候选以及是否覆盖该要求；旧步骤、未核验产物和不匹配证据会被拒绝。</small>
          {!surfaceValid && surface.length > 0 && <small role="alert">界面标识不能含空格或控制字符，长度不超过 128 UTF-8 字节。</small>}
          {!buildIdentityValid && buildIdentity.length > 0 && <small role="alert">构建标识仅支持英文字母、数字、点、下划线、冒号、加号和连字符，长度不超过 128。</small>}
          {!inputActionValid && inputAction.length > 0 && <small role="alert">操作描述须去除首尾空格，且不超过 2048 UTF-8 字节。</small>}
          {!expectedPostconditionValid && expectedPostcondition.length > 0 && <small role="alert">预期结果须去除首尾空格，且不超过 2048 UTF-8 字节。</small>}
          {mutation.isError && <p role="alert">观察未保存：{errorDetails(mutation.error).message}</p>}
          <button type="submit" className="button button-small button-secondary" disabled={!selectedEvidence || !selectedRequirement ||
            !inputActionValid || !expectedPostconditionValid || !surfaceValid || !buildIdentityValid || mutation.isPending}>
            {mutation.isPending ? '正在保存观察…' : '保存当前候选观察'}
          </button>
        </form>}
      {query.isPending && <p role="status">正在读取当前候选的观察记录…</p>}
      {query.isError && <p role="alert">当前观察不可读取：{errorDetails(query.error).message}</p>}
      {query.data && !listMatches && <p role="alert">观察响应与当前 Task、计划或 Workspace 候选不一致，已隐藏。</p>}
      {query.data && listMatches && <>
        <h5>本候选的用户/客户端观察（不等同于可信验证）</h5>
        {(query.data.truncated || observations.length > recentObservations.length) &&
          <p role="status">候选观察历史超过服务端返回上限；此处只显示当前响应中的最近记录。</p>}
        {observations.length === 0
          ? <p role="status">当前候选尚无观察记录。旧修订上的记录不会用于说明这个候选。</p>
          : <>
            {observations.length > recentObservations.length && <p role="status">本机仅展示最近 {recentObservations.length} 条，共收到 {observations.length} 条。</p>}
            <ul className="task-candidate-observation-list">{recentObservations.map((item) => <li key={`${item.id}:${item.client_event_id}`}>
            <strong>{mappedRequirements.find((requirement) => requirement.id === item.requirement_id)?.statement ?? item.requirement_id}</strong>
            <span>观察结果：{observationResultLabel(item.observed_result)} · {item.surface} · {formatObservationTime(item.observed_at)}</span>
            <p>操作：{item.input_action}</p>
            <p>预期：{item.expected_postcondition}</p>
            <small>证据：{observationEvidenceLabel(item.evidence_ref)} · {observationEvidenceLink(task.id, item.evidence_ref)} · 客户端构建“{item.client_build_identity}”未经验证。</small>
            </li>)}</ul>
          </>}
      </>}
    </>}
  </section>;
}

function formatObservationTime(value: string): string {
  const date = new Date(value);
  return Number.isFinite(date.getTime()) ? date.toLocaleString() : '时间未知';
}
