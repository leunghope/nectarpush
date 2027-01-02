import { useCallback, useEffect, useRef, useState } from 'react';
import './messages.css';
import { Link, useLocation, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { formatDate } from '@/lib/format';
import { useDebouncedValue, useDocumentTitle } from '@/hooks/misc';
import { useAuthStore } from '@/stores/auth';
import { toast } from '@/stores/ui';
import { useConfirm } from '@/components/ui/Modal';
import type { Channel, MessagePageData, MessageStatus } from '@nectarpush/shared';
import { PageHead, Alert, Empty, SkeletonRows } from '@/components/ui/Feedback';
import { MessageStatusBadge } from '@/components/ui/StatusBadge';
import { TableFoot } from '@/components/ui/Pagination';
import { Icon } from '@/components/ui/Icon';
import { useSendChannels } from '@/components/biz/SendTargetParts';
import {
  SCROLL_KEY,
  clampScrollY,
  parseStoredScroll,
  serializeScroll,
  shouldRestoreScroll,
} from './listScroll';

const PAGE_SIZE = 10;
const STATUS_OPTIONS: MessageStatus[] = ['success', 'partial', 'pending', 'async_pending', 'failed'];
/** Filter wording follows the prototype: short labels rather than badge wording. */
const STATUS_FILTER_LABEL: Record<MessageStatus, string> = {
  success: '成功',
  partial: '部分成功',
  pending: '待发送',
  async_pending: '异步等待',
  failed: '失败',
};

export function MessagesPage() {
  useDocumentTitle('消息');
  const qc = useQueryClient();
  const confirm = useConfirm();
  const moreRef = useRef<HTMLDetailsElement>(null);
  useEffect(() => {
    const outside = (event: PointerEvent) => {
      if (moreRef.current && !moreRef.current.contains(event.target as Node)) moreRef.current.open = false;
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && moreRef.current?.open) {
        moreRef.current.open = false;
        moreRef.current.querySelector('summary')?.focus();
      }
    };
    document.addEventListener('pointerdown', outside);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('pointerdown', outside);
      document.removeEventListener('keydown', escape);
    };
  }, []);
  const role = useAuthStore((s) => s.user?.role);
  const location = useLocation();

  const [params, setParams] = useSearchParams();
  const rawPage = Number(params.get('page') || 1);
  const page = Number.isFinite(rawPage) && rawPage >= 1 ? Math.floor(rawPage) : 1;
  const keyword = params.get('keyword') || '';
  const status = params.get('status') || '';
  const channel = params.get('channel') || '';
  const listHref = location.search ? `/messages${location.search}` : '/messages';

  const [kwInput, setKwInput] = useState(keyword);
  const debouncedKw = useDebouncedValue(kwInput, 350);

  const update = useCallback(
    (patch: Record<string, string | number | undefined>) => {
      setParams(
        (prev) => {
          const next = new URLSearchParams(prev);
          for (const [k, v] of Object.entries(patch)) {
            if (v === undefined || v === '' || v === null || (k === 'page' && Number(v) <= 1)) next.delete(k);
            else next.set(k, String(v));
          }
          if (!('page' in patch)) next.delete('page');
          return next;
        },
        { replace: true },
      );
    },
    [setParams],
  );

  useEffect(() => {
    setKwInput(keyword);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [keyword]);

  useEffect(() => {
    if (debouncedKw === keyword) return;
    update({ keyword: debouncedKw });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [debouncedKw]);

  const channelsQ = useSendChannels();
  const channels: Channel[] = channelsQ.channels;

  const listQ = useQuery({
    queryKey: ['messages', 'list', { page, keyword, status, channel }],
    queryFn: () =>
      call<MessagePageData>(
        api.GET('/api/messages', {
          params: {
            query: {
              page,
              page_size: PAGE_SIZE,
              keyword: keyword || undefined,
              status: (status || undefined) as MessageStatus | undefined,
              channel: channel || undefined,
            },
          },
        }),
      ),
  });

  const items = listQ.data?.items ?? [];
  const meta = listQ.data?.page;
  const hasFilters = !!(keyword || status || channel);

  // Deleting the last item on the last page (or clearing) leaves page=N out of
  // range; clamp back to a valid page instead of showing a false empty state.
  const maxPage = Math.max(1, meta?.total_pages ?? 1);
  useEffect(() => {
    if (!meta) return;
    if (page > maxPage) update({ page: maxPage });
  }, [meta, page, maxPage, update]);
  const pageOutOfRange = !!meta && items.length === 0 && meta.total > 0 && page > meta.total_pages;

  // Restore the list scroll position when coming back from a detail page.
  const restoredRef = useRef(false);
  useEffect(() => {
    restoredRef.current = false;
  }, [location.search]);
  useEffect(() => {
    if (restoredRef.current || listQ.isLoading || !listQ.data) return;
    restoredRef.current = true;
    let frame = 0;
    try {
      const raw = sessionStorage.getItem(SCROLL_KEY);
      const saved = parseStoredScroll(raw);
      if (raw && !saved) sessionStorage.removeItem(SCROLL_KEY);
      if (!shouldRestoreScroll(saved, location.search)) return;
      const y = saved.y;
      frame = window.requestAnimationFrame(() => {
        const target = clampScrollY(y, document.documentElement.scrollHeight, window.innerHeight);
        window.scrollTo(0, target);
      });
    } catch {
      /* ignore unavailable storage */
    }
    return () => {
      if (frame) window.cancelAnimationFrame(frame);
    };
  }, [listQ.isLoading, listQ.data, location.search]);

  function rememberScroll() {
    try {
      const serialized = serializeScroll(location.search, window.scrollY);
      if (serialized) sessionStorage.setItem(SCROLL_KEY, serialized);
    } catch {
      /* ignore unavailable storage */
    }
  }

  function clearFilters() {
    setKwInput('');
    setParams(new URLSearchParams(), { replace: true });
  }

  /** 清空消息（阶段3 D-18）：own=仅本人（所有用户）；all=全部用户（仅 root）。 */
  async function clearMessages(scope: 'own' | 'all') {
    if (moreRef.current) {
      moreRef.current.open = false;
      moreRef.current.querySelector('summary')?.focus();
    }
    const ok = await confirm({
      title: scope === 'all' ? '清空全部用户的消息' : '清空我的消息',
      message:
        scope === 'all'
          ? '将删除全部用户的消息记录（含投递明细），不会受当前筛选、关键词或分页影响。此操作不可撤销，仅超级管理员可执行。'
          : '将删除你本人拥有的全部消息记录（不受当前筛选、关键词或分页影响），不会影响其他用户。此操作不可撤销。',
      confirmText: scope === 'all' ? '确认清空全部用户消息' : '确认清空我的消息',
      danger: true,
    });
    if (!ok) return;
    try {
      await call(api.DELETE('/api/messages', { params: { query: { scope } } }));
      toast.success(scope === 'all' ? '已清空全部用户的消息' : '已清空我的消息');
      void qc.invalidateQueries({ queryKey: ['messages'] });
    } catch (err) {
      toast.error(errMessage(err));
    }
  }

  return (
    <section className="messages-page" aria-label="消息投递记录">
      <PageHead
        eyebrow="Work / Messages"
        title="消息列表"
        description="筛选、追踪并排查每一次消息投递"
        actions={
          <>
            <Link className="btn btn-primary messages-create" to="/messages/new">
              <Icon name="plus" /> 新建消息
            </Link>
            <details ref={moreRef} className="messages-more">
              <summary className="btn">更多操作 <Icon name="chevron-down" className="icon-sm" /></summary>
              <div className="messages-menu">
                <p>清空操作不受当前筛选影响</p>
                <button type="button" onClick={() => clearMessages('own')}>
                  <Icon name="trash" /> 清空我的消息
                </button>
                {role === 'root' && (
                  <button type="button" onClick={() => clearMessages('all')}>
                    <Icon name="trash" /> 清空全部用户消息
                  </button>
                )}
              </div>
            </details>
          </>
        }
      />
      <div className="panel messages-panel">
        <div className="messages-panel-heading">
          <h2>投递记录 <span className="messages-result" role="status" aria-live="polite">
            {listQ.isFetching ? '正在更新…' : meta ? (hasFilters ? '筛选结果 ' : '全部 ') + meta.total + ' 条' : '—'}
          </span></h2>
          <div className="messages-heading-actions">
            <span className="messages-order">每页 {PAGE_SIZE} 条</span>
            <button className="btn messages-refresh" onClick={() => void listQ.refetch()} aria-label="刷新" disabled={listQ.isFetching}>
              <Icon name="refresh" className="icon-sm" /> 刷新
            </button>
          </div>
        </div>
        <div className="messages-toolbar">
          <div className="messages-filter messages-search">
            <label htmlFor="messages-keyword">搜索消息</label>
            <div className="toolbar-search">
              <Icon name="search" className="toolbar-search-icon" />
              <input id="messages-keyword" className="input" type="search" placeholder="搜索标题、描述或内容"
                aria-label="搜索消息" value={kwInput} onChange={(e) => setKwInput(e.target.value)} />
            </div>
          </div>
          <div className="messages-filter">
            <label htmlFor="messages-status">投递状态</label>
            <select id="messages-status" className="select" value={status} onChange={(e) => update({ status: e.target.value })} aria-label="按状态筛选">
              <option value="">全部状态</option>
              {STATUS_OPTIONS.map((s) => <option key={s} value={s}>{STATUS_FILTER_LABEL[s]}</option>)}
            </select>
          </div>
          <div className="messages-filter">
            <label htmlFor="messages-channel">投递通道</label>
            <select id="messages-channel" className="select" value={channel} onChange={(e) => update({ channel: e.target.value })} aria-label="按通道筛选">
              <option value="">全部通道</option>
              {channels.map((c) => <option key={c.id} value={c.name}>{c.name}</option>)}
            </select>
          </div>
          {hasFilters && <button className="btn btn-ghost" onClick={clearFilters}>清除筛选</button>}
        </div>
        {listQ.isError ? (
          <div className="messages-state">
            <Alert tone="error" actions={<button type="button" className="btn btn-sm" onClick={() => void listQ.refetch()}>重试</button>}>
              加载失败：{errMessage(listQ.error)}
            </Alert>
          </div>
        ) : (
          <table className="data-table messages-table" role="table">
            <caption className="sr-only">消息投递记录</caption>
            <colgroup><col style={{ width: '34%' }} /><col style={{ width: '12%' }} /><col style={{ width: '13%' }} /><col style={{ width: '17%' }} /><col style={{ width: '16%' }} /><col style={{ width: '8%' }} /></colgroup>
            <thead role="rowgroup"><tr role="row">
              <th scope="col">消息</th><th scope="col">状态</th><th scope="col">通道</th><th scope="col">接收目标</th><th scope="col">创建时间</th><th scope="col">操作</th>
            </tr></thead>
            <tbody role="rowgroup">
              {listQ.isLoading || pageOutOfRange ? (
                <tr role="row" className="messages-state-row"><td role="cell" colSpan={6} className="messages-state-cell" style={{ padding: 0 }}>
                  <div role="status" aria-label="正在加载消息"><SkeletonRows rows={6} /></div>
                </td></tr>
              ) : items.length === 0 ? (
                <tr role="row" className="messages-state-row"><td role="cell" colSpan={6} className="messages-state-cell" style={{ padding: 0 }}>
                  {hasFilters ? (
                    <Empty icon="inbox" title="没有找到匹配的消息" description="当前筛选条件下没有结果，可调整筛选条件或清除筛选。">
                      <button type="button" className="btn btn-sm" onClick={clearFilters}>清除筛选</button>
                      <Link className="btn btn-primary btn-sm" to="/messages/new">新建消息</Link>
                    </Empty>
                  ) : (
                    <Empty icon="inbox" title="还没有消息" description="发送第一条消息后会显示在这里。">
                      <Link className="btn btn-primary btn-sm" to="/messages/new">新建消息</Link>
                    </Empty>
                  )}
                </td></tr>
              ) : items.map((m) => (
                <tr key={m.id} role="row">
                  <td className="messages-title" role="cell">
                    <Link className="table-link title-link" to={`/messages/${m.id}`} state={{ from: listHref }} onClick={rememberScroll} title={m.title || '（无标题）'}>
                      {m.title || '（无标题）'}
                    </Link>
                    <span className="mono messages-uuid" title="公开 UUID">{m.uuid}</span>
                  </td>
                  <td className="messages-status" role="cell"><MessageStatusBadge status={m.status} /></td>
                  <td className="messages-channel" role="cell"><span className="messages-mobile-label" aria-hidden="true">通道</span>{m.channel_name}</td>
                  <td className="messages-target" role="cell"><span className="messages-mobile-label" aria-hidden="true">目标</span><span className="mono messages-target-value" title={m.to || '使用所选通道'}>{m.to || '使用所选通道'}</span></td>
                  <td className="messages-time" role="cell"><time dateTime={m.created_at}>{formatDate(m.created_at)}</time></td>
                  <td className="messages-view" role="cell"><Link className="table-link" to={`/messages/${m.id}`} state={{ from: listHref }} onClick={rememberScroll} aria-label={`查看消息：${m.title || m.uuid}`}>查看</Link></td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        {meta && items.length > 0 && <TableFoot total={meta.total} page={meta.page} totalPages={meta.total_pages} onChange={(p) => update({ page: p })} />}
      </div>
    </section>
  );
}
