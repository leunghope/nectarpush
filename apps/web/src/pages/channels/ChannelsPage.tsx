import { useEffect, useMemo, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { formatDate } from '@/lib/format';
import { useDocumentTitle } from '@/hooks/misc';
import { toast } from '@/stores/ui';
import { useConfirm } from '@/components/ui/Modal';
import type { Channel, ChannelListData, ChannelTestResultData } from '@nectarpush/shared';
import { PageHead, Alert, Empty, SkeletonRows } from '@/components/ui/Feedback';
import { Switch, Segmented } from '@/components/ui/Field';
import { Icon } from '@/components/ui/Icon';

type Filter = 'all' | 'enabled' | 'disabled';

export function ChannelsPage() {
  const mountedRef = useRef(false);
  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);
  useDocumentTitle('通道');
  const qc = useQueryClient();
  const confirm = useConfirm();
  const [filter, setFilter] = useState<Filter>('all');
  const [testingId, setTestingId] = useState<number | null>(null);

  const listQ = useQuery({
    queryKey: ['channels', 'list'],
    queryFn: () => call<ChannelListData>(api.GET('/api/channels')),
  });
  const items: Channel[] = listQ.data?.items ?? [];

  const enabledCount = items.filter((c) => c.enabled).length;
  const visible = useMemo(() => {
    if (filter === 'enabled') return items.filter((c) => c.enabled);
    if (filter === 'disabled') return items.filter((c) => !c.enabled);
    return items;
  }, [items, filter]);

  async function toggle(c: Channel, enabled: boolean) {
    try {
      await call(api.PATCH('/api/channels/{id}', { params: { path: { id: c.id } }, body: { status_only: true, enabled } }));
      qc.invalidateQueries({ queryKey: ['channels'] });
    } catch (err) {
      toast.error(errMessage(err));
    }
  }

  async function test(c: Channel) {
    setTestingId(c.id);
    try {
      const ok = await confirm({
        title: '确认测试发送',
        message: `将使用通道「${c.name}」已保存的配置进行测试，可能向外部接收目标真实发送消息。确认继续吗？`,
        confirmText: '确认测试',
        cancelText: '取消',
      });
      if (!ok || !mountedRef.current) return;
      const res = await call<ChannelTestResultData>(api.POST('/api/channels/{id}/test', {
        params: { path: { id: c.id } },
        body: {},
      }));
      if (!mountedRef.current) return;
      if (res.success) toast.success(`「${c.name}」测试成功 · ${res.latency_ms ?? 0} ms`);
      else toast.error(`「${c.name}」测试失败：${res.message || '未知错误'}`);
    } catch (err) {
      toast.error(errMessage(err));
    } finally {
      if (mountedRef.current) setTestingId(null);
    }
  }

  return (
    <>
      <PageHead
        eyebrow="Connect / Channels"
        title="消息通道"
        description="集中管理 16 类推送协议与接收能力"
        actions={
          <Link className="btn btn-primary" to="/channels/new">
            <Icon name="plus" /> 添加通道
          </Link>
        }
      />

      {listQ.isError ? (
        <Alert tone="error">加载失败：{errMessage(listQ.error)}</Alert>
      ) : listQ.isLoading ? (
        <div className="panel" style={{ padding: 16 }}>
          <SkeletonRows rows={6} />
        </div>
      ) : items.length === 0 ? (
        <div className="panel">
          <Empty icon="plug" title="还没有消息通道" description="从邮件、Webhook、飞书等 16 种类型中选择，完成首次配置。">
            <Link className="btn btn-primary btn-sm" to="/channels/new">
              添加第一个通道
            </Link>
          </Empty>
        </div>
      ) : (
        <div className="panel" style={{ marginTop: 16 }}>
          <div className="table-toolbar">
            <span className="small muted">
              {items.length} 个通道 · {enabledCount} 个已启用
            </span>
            <span className="spacer" />
            <Segmented<Filter>
              ariaLabel="筛选通道"
              value={filter}
              options={[
                { value: 'all', label: '全部' },
                { value: 'enabled', label: '已启用' },
                { value: 'disabled', label: '已停用' },
              ]}
              onChange={setFilter}
            />
          </div>

          {visible.length === 0 ? (
            <Empty icon="plug" title="没有符合条件的通道" description="试试切换筛选条件。" />
          ) : (
            <div className="table-scroll">
              <table className="data-table channel-table responsive-table">
                <thead>
                  <tr>
                    <th>名称</th>
                    <th>协议类型</th>
                    <th>说明</th>
                    <th>状态</th>
                    <th>创建时间</th>
                    <th>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {visible.map((c) => (
                    <tr key={c.id}>
                      <td data-label="名称" className="record-title">
                        <strong className="channel-name">{c.name}</strong>
                      </td>
                      <td data-label="协议类型">
                        <span className="tag">{c.type}</span>
                      </td>
                      <td data-label="说明" className="channel-desc">
                        <span className={c.description?.trim() ? undefined : 'muted'}>
                          {c.description?.trim() || '未填写说明'}
                        </span>
                      </td>
                      <td data-label="状态" className="record-status">
                        <div className="row-gap">
                          <Switch
                            checked={c.enabled}
                            onChange={(v) => toggle(c, v)}
                            label={`${c.name} ${c.enabled ? '已启用' : '已停用'}`}
                          />
                          <span className="small muted">{c.enabled ? '已启用' : '已停用'}</span>
                        </div>
                      </td>
                      <td data-label="创建时间">
                        <span className="small muted" title={c.created_at}>
                          {formatDate(c.created_at)}
                        </span>
                      </td>
                      <td data-label="操作" className="record-actions">
                        <div className="cell-action">
                          <Link className="table-link" to={`/channels/${c.id}/edit`}>
                            配置
                          </Link>
                          <button
                            type="button"
                            className="table-link table-link-muted"
                            onClick={() => test(c)}
                            disabled={testingId !== null}
                          >
                            {testingId === c.id ? '测试中…' : '测试'}
                          </button>
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
    </>
  );
}
