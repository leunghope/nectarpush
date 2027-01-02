import { useEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { useDocumentTitle } from '@/hooks/misc';
import { toast } from '@/stores/ui';
import type { OAuth2CallbackBaseData, Option, OptionListData, UpdateCheckData, VersionData } from '@nectarpush/shared';
import { PageHead, Alert, SkeletonRows } from '@/components/ui/Feedback';
import { Switch } from '@/components/ui/Field';
import { Icon } from '@/components/ui/Icon';
import { SettingsLayout, SettingsSection, SettingRow, type SettingsNavItem } from '@/components/layout/SettingsLayout';
import { OAuthProvidersForm } from './OAuthProvidersForm';
import './system-settings.css';
import { parseProviderDrafts, readIconFile, validateProviderDrafts, type ProviderDraft } from './oauthProviders';

const LABELS: Record<string, string> = {
  SystemName: '站点名称',
  SiteEnglishName: '站点英文名',
  SiteIcon: '站点图标',
  ServerAddress: '服务器地址',
  HomePageLink: '主页链接',
  RegisterEnabled: '开放注册',
  PasswordLoginEnabled: '密码登录',
  EmailVerificationEnabled: '邮箱验证',
  SMTPServer: 'SMTP 服务器',
  SMTPAccount: 'SMTP 账号',
  SMTPPort: 'SMTP 端口',
  SMTPToken: 'SMTP 令牌',
  OAuth2Providers: 'OAuth2 提供方',
  TurnstileCheckEnabled: '人机验证',
  TurnstileSiteKey: 'Turnstile Site Key',
  TurnstileSecretKey: 'Turnstile Secret Key',
  MessagePersistenceEnabled: '消息持久化',
  MessageRenderEnabled: '消息渲染页',
};

const HINTS: Record<string, string> = {
  SystemName: '显示在页面标题、品牌与登录页',
  SiteEnglishName: '品牌字标与页脚使用的英文名',
  SiteIcon: '上传后替换品牌图标与浏览器标签页图标',
  ServerAddress: '用于生成邮件链接与推送地址',
  HomePageLink: '页脚「关于」跳转地址',
  RegisterEnabled: '关闭后注册接口返回 403',
  PasswordLoginEnabled: '关闭后仅允许 OAuth 登录',
  EmailVerificationEnabled: '仅控制注册验证码；配置 SMTP 后修改邮箱仍需验证码',
  SMTPPort: '常用 465 / 587',
  SMTPToken: '敏感项，留空保持不变',
  OAuth2Providers: '卡片式管理第三方登录提供方；client_secret 不回显，留空保持不变',
  TurnstileCheckEnabled: '开启需先填写 Site Key 与 Secret Key',
  TurnstileSiteKey: '来自 Cloudflare Turnstile 控制台',
  TurnstileSecretKey: '敏感项，留空保持不变',
  MessagePersistenceEnabled: '关闭后消息不落库：没有历史记录，也无法使用异步投递（async 需要持久化）',
  MessageRenderEnabled: '仅控制公开正文页 /message/{uuid} 是否可访问；关闭后分享链接返回 404，状态查询不受影响',
};

const BOOLEAN_KEYS = new Set([
  'RegisterEnabled',
  'PasswordLoginEnabled',
  'EmailVerificationEnabled',
  'TurnstileCheckEnabled',
  'MessagePersistenceEnabled',
  'MessageRenderEnabled',
]);
const TEXTAREA_KEYS = new Set(['OAuth2Providers']);
const NUMBER_KEYS = new Set(['SMTPPort']);

type Group = { id: string; title: string; description: string; keys: string[] };

const GROUPS: Group[] = [
  { id: 'general', title: '通用', description: '站点名称、英文名、图标、服务器地址与外部链接。', keys: ['SystemName', 'SiteEnglishName', 'SiteIcon', 'ServerAddress'] },
  { id: 'auth', title: '注册与登录', description: '控制账户注册与登录方式。', keys: ['RegisterEnabled', 'PasswordLoginEnabled', 'EmailVerificationEnabled'] },
  { id: 'smtp', title: '邮件 SMTP', description: '用于发送验证码与重置密码邮件。', keys: ['SMTPServer', 'SMTPAccount', 'SMTPPort', 'SMTPToken'] },
  { id: 'oauth', title: 'OAuth2', description: '配置第三方授权登录提供方。', keys: ['OAuth2Providers'] },
  { id: 'turnstile', title: 'Turnstile', description: 'Cloudflare Turnstile 校验配置。', keys: ['TurnstileCheckEnabled', 'TurnstileSiteKey', 'TurnstileSecretKey'] },
  { id: 'render', title: '消息与渲染', description: '控制消息持久化与公开渲染页。', keys: ['MessagePersistenceEnabled', 'MessageRenderEnabled'] },
  { id: 'update', title: '版本更新', description: '手动检查是否有新版本可用。', keys: [] },
];

const SECTIONS: SettingsNavItem[] = GROUPS.map((g) => ({ id: g.id, label: g.title }));

type ModuleOutcome = {
  message: string;
  saved: string[];
  failed: string | null;
  pending: string[];
};

function labelOf(key: string): string {
  return LABELS[key] ?? key;
}

export function SystemSettingsPage() {
  useDocumentTitle('系统设置');
  const qc = useQueryClient();
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [baseline, setBaseline] = useState<Record<string, string>>({});
  const [openIds, setOpenIds] = useState<Set<string>>(() => new Set(GROUPS.map((g) => g.id)));
  const [savingId, setSavingId] = useState<string | null>(null);
  const [oauthDrafts, setOauthDrafts] = useState<ProviderDraft[]>([]);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [outcomes, setOutcomes] = useState<Record<string, ModuleOutcome | undefined>>({});
  // Baseline is mirrored in a ref so the refresh effect can tell "untouched" from
  // "edited but not saved yet" without depending on its own state.
  const baselineRef = useRef<Record<string, string>>({});
  const draftRef = useRef<Record<string, string>>({});

  const optionsQ = useQuery({
    queryKey: ['options'],
    queryFn: () => call<OptionListData>(api.GET('/api/options')),
  });

  // 回调基址以服务端为准（服务器地址优先），前端不自行拼 window.location.origin。
  const callbackBaseQ = useQuery({
    queryKey: ['options', 'oauth2-callback'],
    queryFn: () => call<OAuth2CallbackBaseData>(api.GET('/api/options/oauth2/callback')),
  });

  // 服务端数据刷新时，只同步「未被改动」的键：保存 A 模块不会冲掉 B 模块未保存的编辑。
  useEffect(() => {
    if (!optionsQ.data) return;
    const server: Record<string, string> = {};
    for (const o of optionsQ.data.items) server[o.key] = o.value ?? '';
    const prevDraft = draftRef.current;
    const prevBaseline = baselineRef.current;
    baselineRef.current = server;
    setBaseline(server);
    const nextDraft = { ...prevDraft };
    let oauthSynced: ProviderDraft[] | null = null;
    for (const key of Object.keys(server)) {
      const touched = prevDraft[key] !== undefined && prevDraft[key] !== (prevBaseline[key] ?? '');
      if (!touched) {
        nextDraft[key] = server[key];
        if (key === 'OAuth2Providers') {
          oauthSynced = parseProviderDrafts(server[key]);
        }
      }
    }
    draftRef.current = nextDraft;
    setDraft(nextDraft);
    if (oauthSynced !== null) {
      setOauthDrafts(oauthSynced);
    }
  }, [optionsQ.data]);

  useEffect(() => {
    draftRef.current = draft;
  }, [draft]);

  const map = useMemo(() => {
    const m: Record<string, Option> = {};
    for (const o of optionsQ.data?.items ?? []) m[o.key] = o;
    return m;
  }, [optionsQ.data]);

  // Stage 9 (design §5.2): live-validate the OAuth2 provider form so an invalid
  // config blocks saving that module instead of hitting the API's 422.
  const oauthIssues = useMemo(
    () => validateProviderDrafts(oauthDrafts),
    [oauthDrafts],
  );

  // 已配置的敏感项留空（含纯空白）表示保持原值：与提交语义一致，不视为未保存改动。
  const keepsOriginalSecret = (key: string) => {
    const opt = map[key];
    return !!opt && opt.sensitive && opt.configured && (draft[key] ?? '').trim() === '';
  };
  const changedKeys = (g: Group) =>
    g.keys.filter((k) => (draft[k] ?? '') !== (baseline[k] ?? '') && !keepsOriginalSecret(k));
  const isDirty = (g: Group) => changedKeys(g).length > 0;

  function change(key: string, value: string) {
    const next = { ...draftRef.current, [key]: value };
    draftRef.current = next;
    setDraft(next);
  }

  function changeOAuthProviders(value: string, drafts?: ProviderDraft[]) {
    change('OAuth2Providers', value);
    setOauthDrafts(drafts ?? parseProviderDrafts(value));
  }

  function toggleSection(id: string) {
    setOpenIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }

  async function saveModule(g: Group) {
    if (savingId !== null) return;
    setErrors((e) => ({ ...e, [g.id]: '' }));
    setOutcomes((o) => ({ ...o, [g.id]: undefined }));
    if (g.id === 'oauth' && oauthIssues.length > 0) {
      setErrors((e) => ({ ...e, oauth: 'OAuth2 提供方配置未通过校验，请先修正表单中的错误' }));
      setOpenIds((prev) => new Set(prev).add('oauth'));
      return;
    }
    let keys = changedKeys(g);
    if (keys.length === 0) return;
    // 启用前先提交密钥，关闭时仍先关闭开关。
    if (g.id === 'turnstile' && keys.includes('TurnstileCheckEnabled') && draftRef.current.TurnstileCheckEnabled === 'true') {
      keys = [...keys.filter((key) => key !== 'TurnstileCheckEnabled'), 'TurnstileCheckEnabled'];
    }
    // 冻结本次提交的键和值：保存期间继续编辑的内容不会进入本次请求，也不会被覆盖。
    const snapshot = keys.map((key) => ({ key, value: draftRef.current[key] ?? '' }));
    setSavingId(g.id);
    const saved: string[] = [];
    let failed: string | null = null;
    let failureMessage = '';
    let pending: string[] = [];
    for (let i = 0; i < snapshot.length; i += 1) {
      const { key, value } = snapshot[i];
      const opt = map[key];
      if (!opt) continue;
      try {
        await call(api.PATCH('/api/options', { body: { key, value } }));
        saved.push(key);
        // 逐项推进基线：保存期间继续编辑的键仍保持未保存状态
        const committed = { ...baselineRef.current, [key]: value };
        baselineRef.current = committed;
        setBaseline(committed);
      } catch (err) {
        failed = key;
        failureMessage = opt.sensitive || key === 'OAuth2Providers'
          ? '敏感配置保存失败，请检查输入后重试'
          : errMessage(err);
        pending = snapshot.slice(i + 1).map(({ key: restKey }) => restKey);
        break;
      }
    }
    setSavingId(null);
    if (saved.length > 0) {
      qc.invalidateQueries({ queryKey: ['options'] });
      qc.invalidateQueries({ queryKey: ['public-branding'] });
    }
    if (failed) {
      setOutcomes((o) => ({ ...o, [g.id]: { message: failureMessage, saved, failed, pending } }));
    } else {
      toast.success(`已保存：${g.title}`);
    }
  }

  function control(o: Option) {
    const key = o.key;
    const value = draft[key] ?? '';
    if (BOOLEAN_KEYS.has(key)) {
      // AC-068: a masked/empty value must never be rendered as "off". The API
      // echoes booleans verbatim since Q-05; this branch keeps older/masked
      // payloads honest instead of showing a false "关闭".
      const masked = o.sensitive && o.configured && value === '';
      return (
        <Switch
          checked={value === 'true'}
          disabled={masked}
          onChange={(b) => change(key, b ? 'true' : 'false')}
          label={`${labelOf(key)}：${masked ? '已配置（未回显）' : value === 'true' ? '开启' : '关闭'}`}
        />
      );
    }
    if (key === 'SiteIcon') {
      return (
        <div className="site-icon-control">
          <span className="site-icon-preview" aria-hidden="true">
            {value ? <img src={value} alt="" /> : <Icon name="grid" className="icon" />}
          </span>
          <label className="btn btn-sm">
            {value ? '更换图标' : '上传图标'}
            <input
              type="file"
              accept="image/png,image/jpeg,image/gif,image/webp,image/svg+xml"
              hidden
              onChange={(e) => {
                const file = e.target.files?.[0];
                e.target.value = '';
                if (!file) return;
                void readIconFile(file)
                  .then((url) => change('SiteIcon', url))
                  .catch((err) => toast.error(errMessage(err)));
              }}
            />
          </label>
          {value && (
            <button type="button" className="btn btn-ghost btn-sm" onClick={() => change('SiteIcon', '')}>
              移除
            </button>
          )}
        </div>
      );
    }
    if (TEXTAREA_KEYS.has(key)) {
      return <textarea aria-label={labelOf(key)} className="textarea" rows={3} value={value} onChange={(e) => change(key, e.target.value)} placeholder={o.sensitive && o.configured ? '已配置（留空保持不变）' : ''} />;
    }
    if (o.sensitive) {
      return <input aria-label={labelOf(key)} type="password" className="input" value={value} onChange={(e) => change(key, e.target.value)} placeholder={o.configured ? '已配置（留空保持不变）' : ''} autoComplete="new-password" />;
    }
    if (NUMBER_KEYS.has(key)) {
      return <input aria-label={labelOf(key)} type="number" className="input" value={value} onChange={(e) => change(key, e.target.value)} />;
    }
    return <input aria-label={labelOf(key)} className="input" value={value} onChange={(e) => change(key, e.target.value)} />;
  }

  return (
    <>
      <PageHead eyebrow="Admin / System" title="系统设置" description="站点、注册、邮件、OAuth2 与渲染策略" />
      <div className="system-settings-page">
        <SettingsLayout
          sections={SECTIONS}
          onNavigate={(id) => setOpenIds((prev) => (prev.has(id) ? prev : new Set(prev).add(id)))}
        >
          {optionsQ.isError ? (
            <Alert tone="error">加载失败：{errMessage(optionsQ.error)}</Alert>
          ) : optionsQ.isLoading ? (
            <div className="panel"><div className="panel-body"><SkeletonRows rows={10} /></div></div>
          ) : (
            GROUPS.map((g) => {
              const dirty = isDirty(g);
              const count = changedKeys(g).length;
              const saving = savingId === g.id;
              const outcome = outcomes[g.id];
              const canSave = g.keys.length > 0;
              return (
                <SettingsSection
                  key={g.id}
                  id={g.id}
                  title={g.title}
                  description={g.description}
                  collapsible
                  open={openIds.has(g.id)}
                  onToggle={() => toggleSection(g.id)}
                  badge={dirty ? <span className="section-dirty-dot" aria-label="有未保存的改动" /> : undefined}
                  actions={
                    canSave ? (
                      <>
                        <span className="section-status" role="status">{dirty ? `${count} 项未保存` : '当前已是最新'}</span>
                        <button
                          type="button"
                          className="btn btn-primary btn-sm"
                          data-testid={`settings-save-${g.id}`}
                          onClick={() => void saveModule(g)}
                          disabled={!dirty || savingId !== null}
                          title="仅保存本模块有改动的项，逐项提交后立即生效"
                        >
                          {saving ? '保存中…' : '保存本模块'}
                        </button>
                      </>
                    ) : undefined
                  }
                >
                  {errors[g.id] ? <div className="section-error" role="alert">{errors[g.id]}</div> : null}
                  {outcome && (
                    <div className="section-error" role="alert">
                      <div>保存未完成：{outcome.message}</div>
                      <ul className="system-settings-outcome-list">
                        {outcome.saved.length > 0 && <li>已生效：{outcome.saved.map(labelOf).join('、')}</li>}
                        {outcome.failed && <li>失败：{labelOf(outcome.failed)}</li>}
                        {outcome.pending.length > 0 && <li>未提交：{outcome.pending.map(labelOf).join('、')}</li>}
                      </ul>
                      {outcome.failed && (
                        <p className="system-settings-outcome-help">
                          各项逐条提交，已生效项不会因后续失败回滚；修正后可再次点击「保存本模块」重试。
                        </p>
                      )}
                    </div>
                  )}
                  {g.id === 'oauth' ? (
                    <OAuthProvidersForm
                      value={draft['OAuth2Providers'] ?? '[]'}
                      onChange={changeOAuthProviders}
                      callbackBase={callbackBaseQ.data}
                    />
                  ) : g.id === 'update' ? (
                    <UpdateSection />
                  ) : (
                    <>
                      {g.keys.map((key) => {
                        const opt = map[key];
                        if (!opt) return null;
                        return (
                          <SettingRow
                            key={key}
                            label={
                              <>
                                {LABELS[key] ?? key}
                                {opt.sensitive && (
                                  <span className={`badge ${opt.configured ? 'badge-success' : 'badge-neutral'}`} style={{ marginLeft: 8 }}>
                                    {opt.configured ? '已配置' : '未配置'}
                                  </span>
                                )}
                              </>
                            }
                            description={HINTS[key]}
                          >
                            {control(opt)}
                          </SettingRow>
                        );
                      })}
                      {g.id === 'render' && (
                        <p className="field-help">
                          「消息持久化」决定消息是否写入历史并支持异步投递；「消息渲染页」只决定公开正文链接是否可访问，不影响投递结果与状态查询。保存后立即生效。
                        </p>
                      )}
                    </>
                  )}
                </SettingsSection>
              );
            })
          )}
        </SettingsLayout>
      </div>
    </>
  );
}


/** 手动检查更新：只在点击时请求，避免每次打开设置都打 GitHub。 */
function UpdateSection() {
  const [result, setResult] = useState<UpdateCheckData | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const versionQ = useQuery({
    queryKey: ['version'],
    queryFn: () => call<VersionData>(api.GET('/api/version')),
    staleTime: 5 * 60_000,
  });

  async function check() {
    setBusy(true);
    setError('');
    try {
      const data = await call<UpdateCheckData>(api.GET('/api/update/check', { params: { query: { force: true } } }));
      setResult(data);
    } catch (err) {
      setError(errMessage(err));
      setResult(null);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="update-card">
      <div className="update-current">
        <span className="small muted">当前版本</span>
        <strong className="mono">{versionQ.data?.version ? `v${versionQ.data.version}` : '—'}</strong>
        {versionQ.data?.commit && <span className="small muted mono">{versionQ.data.commit.slice(0, 7)}</span>}
        <span className="spacer" />
        <button type="button" className="btn" onClick={check} disabled={busy}>
          <Icon name="refresh" className="icon-sm" />
          {busy ? '检查中…' : '检查更新'}
        </button>
      </div>
      {error && <Alert tone="error">{error}</Alert>}
      {result && !result.update_available && (
        <Alert tone="success">已是最新版本（v{result.current_version}）。</Alert>
      )}
      {result && result.update_available && (
        <Alert tone="info">
          <div>
            发现新版本 <strong>v{result.latest_version}</strong>（当前 v{result.current_version}）。
          </div>
          <div className="row-inline" style={{ marginTop: 8 }}>
            {result.release_url && (
              <a className="btn btn-primary btn-sm" href={result.release_url} target="_blank" rel="noreferrer">
                查看更新说明 <Icon name="external" className="icon-sm" />
              </a>
            )}
            <span className="small muted">
              升级方法：拉取新镜像后重启容器（docker compose pull &amp;&amp; docker compose up -d）。
            </span>
          </div>
        </Alert>
      )}
    </div>
  );
}
