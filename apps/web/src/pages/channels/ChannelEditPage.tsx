import { ConfigControl, ChannelGuideBlock } from './ChannelFormFields';
import { useBriefChannels } from '@/hooks/channels';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { formatLatency } from '@/lib/format';
import { useDocumentTitle } from '@/hooks/misc';
import { toast } from '@/stores/ui';
import { useConfirm } from '@/components/ui/Modal';
import type {
  Channel,
  ChannelCreated,
  ChannelTokenData,
  ChannelTypeDescriptor,
  ChannelTypeListData,
  ChannelTestResultData,
  ChannelType,
  ConfigField,
} from '@nectarpush/shared';
import { PageHead, Alert, Empty, SkeletonRows, Spinner } from '@/components/ui/Feedback';
import { Field, Switch, Badge } from '@/components/ui/Field';
import { CopyButton } from '@/components/ui/CopyButton';
import { Icon } from '@/components/ui/Icon';

const TO_MODE_LABEL: Record<string, string> = {
  recipient: '接收人',
  '@mention': '@提及',
  chat: '会话 / 群组',
  none: '无需目标',
};

export function ChannelEditPage() {
  const { id } = useParams<{ id: string }>();
  const mountedRef = useRef(false);
  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);
  const isEdit = !!id;
  const channelIdNum = Number(id);
  // 记录当前正在查看的通道，用于丢弃切换通道后才返回的轮换结果。
  const activeChannelRef = useRef(channelIdNum);
  activeChannelRef.current = channelIdNum;
  // 每次进入/切换通道（含 A → B → A）都会推进访问序号；旧访问发出的轮换响应一律丢弃。
  const visitRef = useRef(0);
  const lastRouteIdRef = useRef<string | undefined>(id);
  if (lastRouteIdRef.current !== id) {
    lastRouteIdRef.current = id;
    visitRef.current += 1;
  }
  useDocumentTitle(isEdit ? '编辑通道' : '新建通道');
  const navigate = useNavigate();
  const qc = useQueryClient();
  const confirm = useConfirm();

  const typesQ = useQuery({
    queryKey: ['channel-types'],
    queryFn: () => call<ChannelTypeListData>(api.GET('/api/channels/types')),
    staleTime: 5 * 60_000,
  });
  const types: ChannelTypeDescriptor[] = typesQ.data?.items ?? [];

  const channelQ = useQuery({
    queryKey: ['channel', id],
    queryFn: () => call<Channel>(api.GET('/api/channels/{id}', { params: { path: { id: Number(id) } } })),
    enabled: isEdit,
  });

  const [selectedType, setSelectedType] = useState('');
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [enabled, setEnabled] = useState(true);
  // 手动输入的通道令牌按通道 ID 归属：切换通道后旧输入立即失效，既不会显示也不会被提交。
  const [tokenDraft, setTokenDraft] = useState<{ channelId: string | undefined; value: string }>({
    channelId: id,
    value: '',
  });
  const token = tokenDraft.channelId === id ? tokenDraft.value : '';
  const setToken = (value: string) => setTokenDraft({ channelId: id, value });
  // Q-07: channel-level tokens are shown exactly once (create / rotate).
  const [issuedToken, setIssuedToken] = useState<{ channelId: number; token: string } | null>(null);
  const visibleIssuedToken = issuedToken && issuedToken.channelId === channelIdNum ? issuedToken : null;
  const [config, setConfig] = useState<Record<string, string>>({});
  const [testTo, setTestTo] = useState('');
  const [testResult, setTestResult] = useState<ChannelTestResultData | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const savingRef = useRef(false);
  const [rotatingId, setRotatingId] = useState<number | null>(null);
  const rotatingRef = useRef<number | null>(null);
  const [testing, setTesting] = useState(false);
  const rotating = rotatingId === channelIdNum;
  const anyRotating = rotatingId !== null;

  useEffect(() => {
    if (channelQ.data) {
      const c = channelQ.data;
      setSelectedType(c.type);
      setName(c.name);
      setDescription(c.description ?? '');
      setEnabled(c.enabled);
      setConfig({ ...(c.config ?? {}) });
    }
  }, [channelQ.data]);

  // A token is scoped to the channel that issued it; never show it (or keep a
  // manually typed one) after switching to another channel.
  useEffect(() => {
    // 只清掉属于其他通道的草稿；切换后已经输入的新草稿保留。
    setTokenDraft((cur) => (cur.channelId === id ? cur : { channelId: id, value: '' }));
    setIssuedToken((cur) => (cur && cur.channelId !== channelIdNum ? null : cur));
    setError('');
    setTestResult(null);
  }, [channelIdNum, id]);

  const descriptor = useMemo(() => types.find((t) => t.type === selectedType), [types, selectedType]);
  const fields: ConfigField[] = descriptor?.config_schema?.fields ?? [];

  // `hidden` types (currently only `none`) keep working for existing channels
  // but are no longer offered when creating one — they stay listed only when
  // the channel being edited already uses them.
  const visibleTypes = useMemo(
    () => types.filter((t) => !t.hidden || t.type === selectedType),
    [types, selectedType],
  );

  // Group children are picked from the user's real channels, so the edit screen
  // needs the brief channel list whenever a field asks for it.
  const needsChannelOptions = fields.some((f) => f.options_source === 'channels');
  const channelOptionsQ = useBriefChannels(needsChannelOptions);

  // On the create screen preselect the first core type so the schema form is
  // immediately visible (matches the prototype's default channel-config state).
  useEffect(() => {
    if (isEdit || selectedType || types.length === 0) return;
    const first =
      types.find((t) => !t.hidden && t.status === 'core') ?? types.find((t) => !t.hidden) ?? types[0];
    setSelectedType(first.type);
    setConfig({});
  }, [isEdit, selectedType, types]);

  useEffect(() => {
    if (!descriptor) return;
    setConfig((prev) => {
      const next = { ...prev };
      for (const f of descriptor.config_schema.fields) {
        if (next[f.key] === undefined && f.default !== null && f.default !== undefined) {
          next[f.key] = String(f.default);
        }
      }
      return next;
    });
  }, [descriptor]);

  const latestSaveRef = useRef({ name, description, enabled, selectedType, config, fields, token });
  latestSaveRef.current = { name, description, enabled, selectedType, config, fields, token };

  function buildConfig(values: Record<string, string>, schema: ConfigField[]): Record<string, string> {
    const out: Record<string, string> = {};
    for (const f of schema) {
      let v = values[f.key];
      if (v === undefined) v = f.default != null ? String(f.default) : '';
      if (f.secret && v === '******') v = '';
      out[f.key] = v;
    }
    return out;
  }

  async function save() {
    if (savingRef.current || busy || rotatingRef.current !== null || anyRotating) return;
    const targetId = id;
    const visit = visitRef.current;
    const savedName = channelQ.data?.name;
    if (isEdit && !savedName) return;
    setError('');
    savingRef.current = true;
    setBusy(true);
    try {
      if (isEdit && latestSaveRef.current.token) {
        const ok = await confirm({
          title: '替换通道令牌',
          message: `将替换通道「${savedName}」的通道级令牌并保存配置。旧通道级令牌会立即失效，仍在使用旧值的调用方会收到 401。个人令牌和其他通道不受影响。`,
          confirmText: '替换并保存',
          cancelText: '取消',
          danger: true,
        });
        if (!ok) return;
      }
      if (!mountedRef.current || lastRouteIdRef.current !== targetId || visitRef.current !== visit) return;
      // 确认后再取得最新输入，随后固定本次请求的身份和值。
      const draft = latestSaveRef.current;
      const { name, description, enabled, selectedType, config, fields, token } = draft;
      if (!isEdit && !selectedType) {
        setError('请选择通道类型');
        return;
      }
      if (!name.trim()) {
        setError('请填写通道名称');
        return;
      }
      if (name !== savedName && (name === '@all' || name.includes('|'))) {
        setError('通道名不能为 @all 或包含 |');
        return;
      }
      for (const f of fields) {
        if (!f.required) continue;
        const v = config[f.key];
        if (f.secret) {
          if (!isEdit && (!v || v === '******')) {
            setError(`请填写 ${f.label}`);
            return;
          }
        } else if (!v) {
          setError(`请填写 ${f.label}`);
          return;
        }
      }
      if (isEdit) {
        await call(api.PATCH('/api/channels/{id}', {
          params: { path: { id: Number(targetId) } },
          body: { status_only: false, name, description: description || undefined, enabled, config: buildConfig(config, fields), token: token || undefined },
        }));
        toast.success('通道已更新');
        qc.invalidateQueries({ queryKey: ['channels'] });
        qc.invalidateQueries({ queryKey: ['channel', targetId] });
        if (lastRouteIdRef.current === targetId && visitRef.current === visit) navigate('/channels');
      } else {
        const created = await call<ChannelCreated>(api.POST('/api/channels', {
          body: { type: selectedType as ChannelType, name, description: description || undefined, enabled, config: buildConfig(config, fields), token: token || undefined },
        }));
        toast.success('通道已创建');
        if (created.access_token) setIssuedToken({ channelId: created.id, token: created.access_token });
        qc.invalidateQueries({ queryKey: ['channels'] });
        navigate(`/channels/${created.id}/edit`, { replace: true });
      }
    } catch (err) {
      if (lastRouteIdRef.current === targetId && visitRef.current === visit) setError(errMessage(err));
    } finally {
      savingRef.current = false;
      setBusy(false);
    }
  }

  async function testSend() {
    if (testing || !channelQ.data) return;
    const targetId = channelIdNum;
    const visit = visitRef.current;
    const savedName = channelQ.data.name;
    const target = testTo;
    setTesting(true);
    try {
      const ok = await confirm({
        title: '确认测试发送',
        message: `将使用通道「${savedName}」已保存的配置进行测试，页面中未保存的配置不会用于本次测试。测试可能向外部接收目标真实发送消息。确认继续吗？`,
        confirmText: '确认测试',
        cancelText: '取消',
      });
      if (!ok || !mountedRef.current || activeChannelRef.current !== targetId || visitRef.current !== visit) return;
      setTestResult(null);
      const res = await call<ChannelTestResultData>(api.POST('/api/channels/{id}/test', {
        params: { path: { id: targetId } },
        body: { to: target || undefined },
      }));
      if (!mountedRef.current || activeChannelRef.current !== targetId || visitRef.current !== visit) return;
      setTestResult(res);
      if (res.success) toast.success('测试发送成功');
      else toast.error(res.message || '测试发送失败');
    } catch (err) {
      if (mountedRef.current && activeChannelRef.current === targetId && visitRef.current === visit) toast.error(errMessage(err));
    } finally {
      if (mountedRef.current) setTesting(false);
    }
  }

  async function rotateToken() {
    if (rotatingRef.current !== null || anyRotating || savingRef.current || busy) return;
    const targetId = channelIdNum;
    const visit = visitRef.current;
    // 确认文案使用服务端已保存的通道名，不受未保存的草稿改名影响。
    const savedName = channelQ.data?.name ?? '';
    const target = savedName || '当前通道';
    const draftRenamed = !!savedName && name.trim() !== '' && name.trim() !== savedName;
    rotatingRef.current = targetId;
    setRotatingId(targetId);
    try {
      const ok = await confirm({
        title: '重新生成通道令牌',
        message: `将为通道「${target}」生成新的通道级令牌。旧通道级令牌会立即失效，仍在使用旧值的调用方会收到 401；个人令牌和其他通道不受影响。${draftRenamed ? '当前未保存的名称修改不会改变轮换目标。' : ''}`,
        confirmText: '重新生成',
        cancelText: '取消',
        danger: true,
      });
      if (!ok || !mountedRef.current || activeChannelRef.current !== targetId || visitRef.current !== visit) return;
      const res = await call<ChannelTokenData>(api.POST('/api/channels/{id}/token', {
        params: { path: { id: targetId } },
        body: {},
      }));
      if (!mountedRef.current || activeChannelRef.current !== targetId || visitRef.current !== visit) {
        // 已离开过该通道（含 A → B → A）：丢弃明文，不污染当前页面，也不恢复旧明文或清空新草稿。
        toast.success(`通道「${target}」的令牌已重新生成；由于切换过页面，本次不展示明文，如需明文请在该通道重新生成。`);
        return;
      }
      setIssuedToken({ channelId: targetId, token: res.access_token });
      setToken('');
      toast.success('通道级令牌已重新生成');
    } catch (err) {
      toast.error(errMessage(err));
    } finally {
      if (rotatingRef.current === targetId) rotatingRef.current = null;
      if (mountedRef.current) setRotatingId((cur) => (cur === targetId ? null : cur));
    }
  }

  async function remove() {
    if (savingRef.current || rotatingRef.current !== null) return;
    const targetId = channelIdNum;
    const visit = visitRef.current;
    const ok = await confirm({ title: '删除通道', message: `确定删除通道「${name}」吗？此操作不可撤销。`, confirmText: '删除', danger: true });
    if (!ok || !mountedRef.current || activeChannelRef.current !== targetId || visitRef.current !== visit) return;
    try {
      await call(api.DELETE('/api/channels/{id}', { params: { path: { id: Number(id) } } }));
      toast.success('通道已删除');
      qc.invalidateQueries({ queryKey: ['channels'] });
      navigate('/channels', { replace: true });
    } catch (err) {
      toast.error(errMessage(err));
    }
  }

  if (isEdit && channelQ.isLoading) {
    return (
      <>
        <PageHead eyebrow="Connect / Channels" title="编辑通道" />
        <div className="panel">
          <div className="panel-body">
            <SkeletonRows rows={8} />
          </div>
        </div>
      </>
    );
  }
  if (isEdit && channelQ.isError) {
    return (
      <>
        <PageHead eyebrow="Connect / Channels" title="编辑通道" />
        <Alert tone="error">加载失败：{errMessage(channelQ.error)}</Alert>
        <div style={{ marginTop: 16 }}>
          <Link className="btn" to="/channels">返回列表</Link>
        </div>
      </>
    );
  }

  const caps = descriptor?.capabilities;

  // Child ids that are checked but no longer resolvable (deleted, someone
  // else's, or a group). Surfaced so the user does not save a broken group.
  const childField = fields.find((f) => f.options_source === 'channels');
  const staleChildIds = (() => {
    if (!childField || !channelOptionsQ.data) return [] as string[];
    const items = channelOptionsQ.data.items ?? [];
    return (config[childField.key] ?? '')
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
      .filter((s) => !items.some((c) => String(c.id) === s && c.id !== Number(id) && c.type !== 'group'));
  })();

  const capabilityTags = caps
    ? [
        caps.title && '标题',
        caps.content && '正文',
        caps.url && '链接',
        caps.markdown && 'Markdown',
      ].filter(Boolean) as string[]
    : [];

  const formPanel = !descriptor ? (
    <section className="panel">
      <div className="panel-title">
        <div className="panel-title-copy">
          <h2>配置通道</h2>
          <p>尚未选择通道类型</p>
        </div>
      </div>
      <div className="panel-body">
        <Empty icon="plug" title="选择一种协议类型" description="在「协议类型」中选择一种通道，即可按配置表单填写。" />
      </div>
    </section>
  ) : (
    <section className="panel">
      <div className="panel-title">
        <div className="panel-title-copy">
          <h2>{descriptor.display_name} 通道配置</h2>
          <p>{descriptor.type} · JSON Schema v1</p>
        </div>
        {descriptor.status === 'draft' && <div className="head-tools"><Badge tone="badge-warning" dot={false}>骨架未联调</Badge></div>}
      </div>
      <div className="panel-body">
        {error && <Alert tone="error">{error}</Alert>}

        {staleChildIds.length > 0 && (
          <Alert tone="warning">
            子通道 {staleChildIds.join('、')} 已不可用（已删除或不属于你），请取消勾选后再保存。
          </Alert>
        )}

        <Field label="通道名称" htmlFor="ch-name" hint="NAME" required>
          <input id="ch-name" className="input" value={name} onChange={(e) => setName(e.target.value)} />
        </Field>

        <Field label="协议类型" htmlFor="ch-type" hint="PROTOCOL" required>
          <select
            id="ch-type"
            className="select"
            value={selectedType}
            disabled={isEdit}
            onChange={(e) => {
              setSelectedType(e.target.value);
              setConfig({});
              setError('');
              setTestResult(null);
            }}
          >
            {(isEdit ? visibleTypes.filter((t) => t.type === selectedType) : visibleTypes).map((t) => (
              <option key={t.type} value={t.type}>
                {t.type} · {t.display_name}
                {t.status === 'draft' ? '（骨架未联调）' : ''}
              </option>
            ))}
          </select>
          {isEdit && <p className="small muted" style={{ marginTop: 6 }}>通道创建后协议类型不可更改。</p>}
        </Field>

        {descriptor.guide && <ChannelGuideBlock guide={descriptor.guide} name={descriptor.display_name} />}

        {fields.map((f) => (
          <Field
            key={f.key}
            label={f.label}
            // Checkbox groups and switches are not labelable form controls.
            htmlFor={f.type === 'multiselect' || f.type === 'boolean' ? undefined : `cfg-${f.key}`}
            hint={
              f.secret && isEdit
                ? `${f.help ? `${f.help} · ` : ''}留空保持原值`
                : f.help ?? undefined
            }
            required={f.required}
          >
            <ConfigControl
              id={`cfg-${f.key}`}
              field={f}
              value={config[f.key] ?? ''}
              onChange={(v) => setConfig((prev) => ({ ...prev, [f.key]: v }))}
              dynamicOptions={channelOptionsQ.data?.items}
              selfId={isEdit ? Number(id) : undefined}
            />
          </Field>
        ))}

        <Field label="通道级令牌" htmlFor="ch-token" hint={isEdit ? '留空则不修改' : 'TOKEN（可选）'}>
          <div className="form-row-inline">
            <input id="ch-token" className="input" value={token} onChange={(e) => setToken(e.target.value)} placeholder={isEdit ? '留空保持不变' : ''} />
            {isEdit && (
              <button type="button" className="btn" onClick={rotateToken} disabled={anyRotating || busy}>
                {rotating ? '生成中…' : '重新生成'}
              </button>
            )}
          </div>
          <p className="small muted" style={{ marginTop: 6 }}>
            通道级令牌只作用于当前通道，与「个人设置」中的个人令牌互相独立。令牌仅在创建或重新生成时明文显示一次；列表与详情不再回显。
          </p>
        </Field>

        {visibleIssuedToken && (
          <Alert tone="success">
            <div className="row-inline" style={{ marginTop: 8 }}>
              <code className="mono" data-testid="issued-token" style={{ wordBreak: 'break-all' }}>{visibleIssuedToken.token}</code>
              <CopyButton value={visibleIssuedToken.token} />
            </div>
            <p className="small muted" style={{ marginTop: 6 }}>请立即保存；关闭后无法再次查看，只能重新生成。</p>
            <div style={{ marginTop: 10 }}>
              <Link className="btn btn-sm" to="/channels">返回列表</Link>
            </div>
          </Alert>
        )}

        <Field label="说明" htmlFor="ch-desc" hint="DESCRIPTION（可选）">
          <input id="ch-desc" className="input" value={description} onChange={(e) => setDescription(e.target.value)} />
        </Field>

        <p className="field-help">测试使用已保存的通道配置，未保存的配置修改不会生效，可能真实发送消息。</p>
        <Field label="测试接收目标" htmlFor="ch-test-to" hint="TEST TO（可选）">
          <input id="ch-test-to" className="input" value={testTo} onChange={(e) => setTestTo(e.target.value)} placeholder="用于测试发送的接收目标，留空使用默认" />
        </Field>

        {capabilityTags.length > 0 && (
          <div className="capability-row">
            <span className="small muted">接收能力：</span>
            {capabilityTags.map((t) => (
              <span key={t} className="tag tag-accent">{t}</span>
            ))}
          </div>
        )}

        <div className="mt-4">
          <div className="setting-row">
            <div className="setting-label">
              <h3>启用此通道</h3>
              <p>停用后，新消息无法通过此通道发送</p>
            </div>
            <div className="setting-control">
              <Switch checked={enabled} onChange={setEnabled} label="启用此通道" />
            </div>
          </div>
        </div>
        <div className="panel-actions">
          <Link className="btn btn-ghost" to="/channels">取消</Link>
          <span className="spacer" />
          <button className="btn" onClick={testSend} disabled={testing || !isEdit} title={isEdit ? undefined : '请先保存通道后再测试'}>
            {testing ? '测试中…' : '测试发送'}
          </button>
          <button className="btn btn-primary" onClick={save} disabled={busy || anyRotating}>
            {busy ? '保存中…' : '保存配置'}
          </button>
        </div>
      </div>
    </section>
  );

  const sidePanel = testing || testResult ? (
    <aside className="panel">
      <div className="panel-title">
        <div className="panel-title-copy">
          <h2>{testResult ? '测试结果' : '测试发送'}</h2>
          <p>{testResult ? '上游返回与耗时' : '请确认测试或等待测试结果'}</p>
        </div>
      </div>
      <div className="panel-body">
        {testing && <Spinner label="等待确认或测试结果" />}
        {testResult && (
          <div className="test-result">
            <Badge tone={testResult.success ? 'badge-success' : 'badge-danger'}>{testResult.success ? '成功' : '失败'}</Badge>
            <p className="muted-text" style={{ marginTop: 8 }}>{testResult.message}</p>
            {testResult.latency_ms != null && <p className="small muted">耗时 {formatLatency(testResult.latency_ms)}</p>}
            {testResult.raw && (
              <div style={{ marginTop: 10 }}>
                <div className="row-gap" style={{ justifyContent: 'space-between', marginBottom: 6 }}>
                  <span className="field-label">原始响应</span>
                  <CopyButton value={testResult.raw} />
                </div>
                <pre className="code-block">{testResult.raw}</pre>
              </div>
            )}
          </div>
        )}
      </div>
    </aside>
  ) : (
    <aside className="panel">
      <div className="panel-title">
        <div className="panel-title-copy">
          <h2>通道能力</h2>
          <p>由通道 Schema 决定可用目标类型</p>
        </div>
      </div>
      <div className="panel-body">
        <dl className="kv">
          <div>
            <dt>Schema</dt>
            <dd className="mono">{descriptor ? `${descriptor.type}/v1.json` : '—'}</dd>
          </div>
          <div>
            <dt>目标模式</dt>
            <dd>{caps?.to_mode ? (TO_MODE_LABEL[caps.to_mode] ?? caps.to_mode) : '—'}</dd>
          </div>
          <div>
            <dt>内容能力</dt>
            <dd>{capabilityTags.length ? capabilityTags.join(' · ') : '—'}</dd>
          </div>
          <div>
            <dt>状态</dt>
            <dd>{descriptor?.status === 'draft' ? '骨架未联调' : '核心支持'}</dd>
          </div>
        </dl>
      </div>
    </aside>
  );

  return (
    <>
      <PageHead
        eyebrow="Connect / Channels"
        title={isEdit ? '配置消息通道' : '添加消息通道'}
        description="字段由通道 Schema 驱动，能力决定可选目标。"
        actions={
          <>
            {isEdit && (
              <button className="btn btn-danger" onClick={remove} disabled={busy}>
                <Icon name="trash" /> 删除
              </button>
            )}
            <Link className="btn btn-ghost" to="/channels">返回列表</Link>
          </>
        }
      />
      <div className="channel-edit-layout">
        {formPanel}
        {sidePanel}
      </div>
    </>
  );
}
