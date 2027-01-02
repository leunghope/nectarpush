import { useEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { useDocumentTitle } from '@/hooks/misc';
import { toast } from '@/stores/ui';
import type { Option, OptionListData, VersionData } from '@nectarpush/shared';
import { PageHead, Alert, SkeletonRows } from '@/components/ui/Feedback';
import { SettingsLayout, SettingsSection, type SettingsNavItem } from '@/components/layout/SettingsLayout';

const LABELS: Record<string, string> = {
  Notice: '公告内容',
  About: '关于内容',
  Footer: '页脚',
  HomePageLink: '首页链接',
};

const HINTS: Record<string, string> = {
  Notice: '显示在工作台顶部公告条，留空则不显示；支持 Markdown',
  About: '「关于」页面正文，支持 Markdown；留空则显示空态',
  Footer: '公共页脚文本，支持 Markdown',
  HomePageLink: '页脚「关于」与导航链接的跳转地址',
};

const SECTIONS: SettingsNavItem[] = [
  { id: 'announcement', label: '站点公告' },
  { id: 'about', label: '关于页面' },
  { id: 'footer', label: '页脚' },
  { id: 'home', label: '首页链接' },
];

type SaveOutcome = {
  message: string;
  saved: string[];
  failed: string | null;
  pending: string[];
};

function labelOf(key: string): string {
  return LABELS[key] ?? key;
}

export function OtherSettingsPage() {
  useDocumentTitle('其他设置');
  const qc = useQueryClient();
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [baseline, setBaseline] = useState<Record<string, string>>({});
  const baselineRef = useRef<Record<string, string>>({});
  const draftRef = useRef<Record<string, string>>({});
  const [saving, setSaving] = useState(false);
  const [outcome, setOutcome] = useState<SaveOutcome | null>(null);

  const optionsQ = useQuery({
    queryKey: ['options'],
    queryFn: () => call<OptionListData>(api.GET('/api/options')),
  });
  const versionQ = useQuery({
    queryKey: ['version'],
    queryFn: () => call<VersionData>(api.GET('/api/version')),
    staleTime: 5 * 60_000,
  });

  useEffect(() => {
    draftRef.current = draft;
  }, [draft]);

  // 服务端数据刷新时只同步「未被改动」的键：保存一项不会冲掉其他未保存的输入。
  useEffect(() => {
    if (!optionsQ.data) return;
    const server: Record<string, string> = {};
    for (const o of optionsQ.data.items) server[o.key] = o.value ?? '';
    const prevBaseline = baselineRef.current;
    baselineRef.current = server;
    setBaseline(server);
    setDraft((prev) => {
      const next = { ...prev };
      for (const key of Object.keys(server)) {
        const touched = prev[key] !== undefined && prev[key] !== (prevBaseline[key] ?? '');
        if (!touched) next[key] = server[key];
      }
      return next;
    });
  }, [optionsQ.data]);

  const map = useMemo(() => {
    const m: Record<string, Option> = {};
    for (const o of optionsQ.data?.items ?? []) m[o.key] = o;
    return m;
  }, [optionsQ.data]);

  const dirtyKeys = useMemo(
    () => Object.keys(baseline).filter((key) => (draft[key] ?? '') !== (baseline[key] ?? '')),
    [draft, baseline],
  );

  function change(key: string, value: string) {
    setDraft((d) => ({ ...d, [key]: value }));
  }

  async function saveAll() {
    if (saving) return;
    setOutcome(null);
    const keys = dirtyKeys;
    if (keys.length === 0) return;
    // 冻结本次提交的键和值：保存期间继续编辑的内容不会进入本次请求，也不会被覆盖。
    const snapshot = keys.map((key) => ({ key, value: draftRef.current[key] ?? '' }));
    setSaving(true);
    const saved: string[] = [];
    let failed: string | null = null;
    let failureMessage = '';
    let pending: string[] = [];
    for (let i = 0; i < snapshot.length; i += 1) {
      const { key, value } = snapshot[i];
      try {
        await call(api.PATCH('/api/options', { body: { key, value } }));
        saved.push(key);
        baselineRef.current = { ...baselineRef.current, [key]: value };
        setBaseline((b) => ({ ...b, [key]: value }));
      } catch (err) {
        failed = key;
        failureMessage = errMessage(err);
        pending = snapshot.slice(i + 1).map(({ key: restKey }) => restKey);
        break;
      }
    }
    setSaving(false);
    if (saved.length > 0) {
      qc.invalidateQueries({ queryKey: ['options'] });
      qc.invalidateQueries({ queryKey: ['public-about'] });
      qc.invalidateQueries({ queryKey: ['public-announcement'] });
      qc.invalidateQueries({ queryKey: ['public-footer'] });
    }
    if (failed) {
      setOutcome({ message: failureMessage, saved, failed, pending });
    } else {
      toast.success('其他设置已保存');
    }
  }

  function textarea(key: string, rows = 4, placeholder = '') {
    const opt = map[key];
    if (!opt) return null;
    return (
      <>
        <div className="row-gap" style={{ justifyContent: 'space-between', marginBottom: 6 }}>
          <label className="field-label" htmlFor={`other-settings-${key}`}>{LABELS[key]}</label>
          <span className="badge badge-neutral">{draft[key] ? '已填写' : '空'}</span>
        </div>
        <textarea id={`other-settings-${key}`} className="textarea" rows={rows} value={draft[key] ?? ''} onChange={(e) => change(key, e.target.value)} placeholder={placeholder} />
        <p className="field-help">{HINTS[key]}</p>
      </>
    );
  }

  return (
    <>
      <PageHead eyebrow="Admin / Other" title="其他设置" description="公告、关于、页脚与首页链接" />
      <SettingsLayout sections={SECTIONS}>
        {optionsQ.isError ? (
          <Alert tone="error">加载失败：{errMessage(optionsQ.error)}</Alert>
        ) : optionsQ.isLoading ? (
          <div className="panel"><div className="panel-body"><SkeletonRows rows={6} /></div></div>
        ) : (
          <>
            {outcome && (
              <Alert tone="error">
                <div>保存未完成：{outcome.message}</div>
                <ul style={{ margin: '6px 0 0', paddingLeft: 18 }}>
                  {outcome.saved.length > 0 && <li>已生效：{outcome.saved.map(labelOf).join('、')}</li>}
                  {outcome.failed && <li>失败：{labelOf(outcome.failed)}（已保留你的输入，可修正后重试）</li>}
                  {outcome.pending.length > 0 && <li>未提交：{outcome.pending.map(labelOf).join('、')}</li>}
                </ul>
                <p className="small muted" style={{ marginTop: 6 }}>
                  各项逐条提交，已生效项不会因后续失败回滚；保存完成后立即生效。
                </p>
              </Alert>
            )}

            <SettingsSection id="announcement" title="站点公告" description="显示在工作台顶部，留空则不显示">
              {textarea('Notice', 3, '例如：本周日 02:00–04:00 进行系统维护。')}
            </SettingsSection>

            <SettingsSection id="about" title="关于页面" description="公开 /about 页面的正文内容">
              <div className="kv" style={{ marginBottom: 12 }}>
                <div className="kv-row"><dt>版本</dt><dd className="mono">{versionQ.data?.version ?? '—'}</dd></div>
                <div className="kv-row"><dt>关于页</dt><dd><a className="text-link" href="/about">/about</a></dd></div>
              </div>
              {textarea('About', 6, '介绍这个站点的用途与设计原则。')}
            </SettingsSection>

            <SettingsSection id="footer" title="页脚" description="公共页面底部的版权与备案信息">
              {textarea('Footer', 3, '例如：© 2026 NectarPush · 保留所有权利。')}
            </SettingsSection>

            <SettingsSection id="home" title="首页链接" description="站点首页与外部入口">
              {map.HomePageLink && (
                <>
                  <label htmlFor="other-settings-home" className="field-label" style={{ display: 'block', marginBottom: 6 }}>{LABELS.HomePageLink}</label>
                  <input
                    id="other-settings-home"
                    className="input"
                    value={draft.HomePageLink ?? ''}
                    onChange={(e) => change('HomePageLink', e.target.value)}
                    placeholder="https://example.com"
                  />
                  <p className="field-help">{HINTS.HomePageLink}</p>
                </>
              )}
              <div className="kv" style={{ marginTop: 12 }}>
                <div className="kv-row"><dt>健康检查</dt><dd className="mono">/api/health</dd></div>
              </div>
            </SettingsSection>

            <div className="section-actions">
              <button className="btn btn-primary" onClick={saveAll} disabled={saving || dirtyKeys.length === 0}>
                {saving ? '保存中…' : '保存其他设置'}
              </button>
              <span className="saved-note" role="status">
                {dirtyKeys.length > 0 ? `${dirtyKeys.length} 项未保存` : '当前已是最新'}
              </span>
            </div>
          </>
        )}
      </SettingsLayout>
    </>
  );
}
