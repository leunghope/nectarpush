import { useBriefChannels } from '@/hooks/channels';
import { useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { useDocumentTitle } from '@/hooks/misc';
import { toast } from '@/stores/ui';
import type { Channel, PushSettingsData } from '@nectarpush/shared';
import { PageHead, Alert, SkeletonRows } from '@/components/ui/Feedback';
import { CopyButton } from '@/components/ui/CopyButton';
import { Icon } from '@/components/ui/Icon';
import { SettingsLayout, SettingsSection, SettingRow, type SettingsNavItem } from '@/components/layout/SettingsLayout';
import { messageStatusCommand } from './pushExamples';

const SECTIONS: SettingsNavItem[] = [
  { id: 'channel', label: '默认通道' },
  { id: 'start', label: '快速开始' },
  { id: 'params', label: '参数说明' },
  { id: 'status', label: '查询状态' },
];

const PARAMS: Array<[string, string, string, string]> = [
  ['channel', 'string', '否', '目标通道名称；留空时依次使用个人默认通道、内置 email 通道'],
  ['title', 'string', '否', '消息标题'],
  ['description', 'string', '否', '纯文本正文；别名 short'],
  ['content', 'string', '否', '长文 / Markdown 源；别名 desp'],
  ['url', 'string', '否', '点击跳转链接'],
  [
    'to',
    'string',
    '否',
    '接收目标：通道名 / a|b 多目标 / @all 广播全部启用通道；目标通道解析为 email 且值为邮箱地址时作为收件人',
  ],
  ['render_mode', 'string', '否', 'markdown / code / raw'],
  ['async', 'string', '否', '仅字符串 "true" 表示异步投递；需要消息持久化权限'],
  ['token', 'string', '条件', '推送令牌（个人令牌或目标通道令牌）；也可放 Authorization: Bearer'],
];

export function PushSettingsPage() {
  useDocumentTitle('推送设置');
  const qc = useQueryClient();
  const [defaultChannel, setDefaultChannel] = useState<string>('');
  const [editingDefault, setEditingDefault] = useState(false);

  const pushQ = useQuery({
    queryKey: ['me-push'],
    queryFn: () => call<PushSettingsData>(api.GET('/api/me/push')),
  });
  const channelsQ = useBriefChannels();
  const channels: Channel[] = channelsQ.data?.items ?? [];
  const data = pushQ.data;

  async function saveDefault() {
    try {
      await call(api.PATCH('/api/me/push', { body: { default_channel: defaultChannel || undefined } }));
      toast.success('默认通道已更新');
      setEditingDefault(false);
      qc.invalidateQueries({ queryKey: ['me-push'] });
    } catch (err) {
      toast.error(errMessage(err));
    }
  }

  const quickStart = data?.examples?.curl ?? data?.examples?.[Object.keys(data?.examples ?? {})[0] ?? ''] ?? '';
  const statusExample = data
    ? messageStatusCommand({
        pushEndpoint: data.push_endpoint,
        username: data.username,
        examples: data.examples,
      })
    : '';

  return (
    <>
      <PageHead eyebrow="Account / Push" title="推送设置" description="了解如何通过 API 或 Webhook 向已有通道推送消息" />
      <SettingsLayout sections={SECTIONS}>
        {pushQ.isError ? (
          <Alert tone="error">加载失败：{errMessage(pushQ.error)}</Alert>
        ) : pushQ.isLoading || !data ? (
          <div className="panel"><div className="panel-body"><SkeletonRows rows={6} /></div></div>
        ) : (
          <>
            <SettingsSection id="channel" title="默认通道" description="未显式指定 channel 时，消息将投递到该通道">
              <SettingRow label="推送通道" description="留空时依次使用个人默认通道、内置 email 通道">
                {editingDefault ? (
                  <div className="row-gap">
                    <select className="select" value={defaultChannel} onChange={(e) => setDefaultChannel(e.target.value)}>
                      <option value="">未设置</option>
                      {channels.map((c) => (
                        <option key={c.id} value={c.name}>{c.name}（{c.type}）</option>
                      ))}
                    </select>
                    <button className="btn btn-sm btn-primary" onClick={saveDefault}>保存</button>
                    <button className="btn btn-sm btn-ghost" onClick={() => setEditingDefault(false)}>取消</button>
                  </div>
                ) : (
                  <div className="row-gap">
                    <span>{data.default_channel || '未设置'}</span>
                    <button
                      className="btn btn-sm btn-ghost"
                      onClick={() => {
                        setDefaultChannel(data.default_channel ?? '');
                        setEditingDefault(true);
                      }}
                    >
                      修改
                    </button>
                  </div>
                )}
              </SettingRow>
              <SettingRow label="推送地址" description="使用 POST 调用此地址即可推送消息">
                <div className="row-gap" style={{ maxWidth: 420 }}>
                  <span className="mono-ellipsis mono" style={{ flex: 1 }}>{data.push_endpoint}</span>
                  <CopyButton value={data.push_endpoint} showLabel={false} className="icon-btn" />
                </div>
              </SettingRow>
            </SettingsSection>

            <SettingsSection
              id="start"
              title="快速开始"
              description="使用 curl 发送一条消息"
              actions={
                <Link className="btn btn-sm btn-ghost" to="/me#token">
                  <Icon name="key" className="icon-sm" /> 管理 Token
                </Link>
              }
            >
              <div className="code-head">
                <span className="field-label">curl</span>
                {quickStart && <CopyButton value={quickStart} />}
              </div>
              <pre className="code-block">{quickStart || '暂无示例'}</pre>
              <p className="field-help">
                示例中的 <code className="mono">&lt;你的令牌&gt;</code> 是占位符，请替换为「个人设置 → API Token」生成的令牌；示例不包含真实凭据。
              </p>
              <p className="field-help">
                <strong>异步投递：</strong>外部推送接口只接受字符串 <code className="mono">&quot;true&quot;</code>（控制台发送接口使用布尔值）。
                异步依赖消息持久化：个人权限「保存消息正文」与站点设置「消息持久化」同时开启才可用，否则返回 422 ASYNC_NOT_ALLOWED。
              </p>
              <p className="field-help">
                请求被受理（<code className="mono">async_pending</code>）只代表已进入投递队列，不代表已经送达；未开启持久化时同步消息返回{' '}
                <code className="mono">uuid: &quot;unsaved&quot;</code>，不会保存历史，也无法查询状态。
              </p>
            </SettingsSection>

            <SettingsSection id="params" title="参数说明" description="推送接口的请求体字段">
              <div className="table-scroll">
                <table className="data-table">
                  <thead>
                    <tr>
                      <th>参数</th>
                      <th>类型</th>
                      <th>必填</th>
                      <th>说明</th>
                    </tr>
                  </thead>
                  <tbody>
                    {PARAMS.map(([name, type, required, desc]) => (
                      <tr key={name}>
                        <td className="mono">{name}</td>
                        <td className="muted-text">{type}</td>
                        <td className="muted-text">{required}</td>
                        <td>{desc}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
              <p className="field-help">
                目标通道解析顺序：显式 <code className="mono">channel</code> → 个人默认通道 → 内置 email 通道。
                目标通道为 email 且 <code className="mono">to</code> 是邮箱地址时，该地址作为收件人；向非本人邮箱发送需要管理员授予「向他人邮箱发送」权限，否则返回 403。
              </p>
            </SettingsSection>

            <SettingsSection id="status" title="查询推送状态" description="使用返回的 data.uuid 查询投递状态">
              <div className="code-head">
                <span className="field-label">curl</span>
                {statusExample && <CopyButton value={statusExample} />}
              </div>
              <pre className="code-block">{statusExample || '暂无示例'}</pre>
              <p className="field-help">
                把 <code className="mono">{'{uuid}'}</code> 替换为响应里的 <code className="mono">data.uuid</code>（32 位十六进制）。
                状态接口是公开的，无需令牌，也不受「消息渲染页」开关影响。
              </p>
              <p className="field-help">
                控制台详情使用内部数字 ID（<code className="mono">{'/messages/{id}'}</code>），不能用于状态查询；
                <code className="mono">{'GET /api/messages/{uuid}'}</code> 是公开正文接口，不能代替状态查询。
              </p>
            </SettingsSection>
          </>
        )}
      </SettingsLayout>
    </>
  );
}
