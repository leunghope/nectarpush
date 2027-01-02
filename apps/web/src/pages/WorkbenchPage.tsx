import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { renderContent } from '@/lib/markdown';
import { errMessage } from '@/lib/errors';
import { RENDER_MODE_LABEL, formatRelative } from '@/lib/format';
import { useDocumentTitle } from '@/hooks/misc';
import { useSavedSendStatus } from '@/hooks/useSavedSendStatus';
import { useAuthStore } from '@/stores/auth';
import { useUIStore } from '@/stores/ui';
import { SendFailure, sendErrorMessage, useSendMessage, type SendOutcomeInfo } from '@/hooks/sendMessage';
import { SSE_STATUS_TEXT, useSseContext } from '@/components/layout/SseProvider';
import type {
  Channel,
  MessageDetail,
  MessagePageData,
  MessageStatus,
  MessageSummary,
  RenderMode,
} from '@nectarpush/shared';
import { PageHead, Alert, Empty, SkeletonRows } from '@/components/ui/Feedback';
import { Field, Switch, Segmented } from '@/components/ui/Field';
import { Icon } from '@/components/ui/Icon';
import { MessageStatusBadge } from '@/components/ui/StatusBadge';
import { SignalBar, type Signal } from '@/components/biz/SignalBar';
import { resolveSendTarget } from '@/components/biz/sendTarget';
import {
  ChannelSelect,
  SendChannelNotice,
  SendPreviewSummary,
  TARGET_HELP,
  TARGET_PLACEHOLDER,
  TargetScope,
  useSendChannels,
} from '@/components/biz/SendTargetParts';
import { localDayStartIso, msUntilNextLocalDay, successRateText } from '@/components/biz/workbenchStats';
import {
  isPendingMessageStatus,
  mergeRecentMessages,
  resolveTrackedSendStatus,
} from '@/components/biz/workbenchMessages';
import { TrackingFallback } from '@/components/biz/SavedTracking';

type Mode = 'edit' | 'preview';

/** Keep the acceptance toast readable, but dismiss it well before 1.6s once settled. */
const PENDING_TOAST_MIN_VISIBLE_MS = 800;
/** Bounded fallback poll on the tracked detail query; stops once status is final. */
const TRACK_POLL_INTERVAL_MS = 800;

const STATUS_DOT: Record<MessageStatus, string> = {
  pending: 'dot-warning',
  async_pending: 'dot-warning',
  success: 'dot-success',
  partial: 'dot-warning',
  failed: 'dot-danger',
};

function useCount(status: MessageStatus | undefined, since: string) {
  return useQuery({
    queryKey: ['messages', 'stat', status ?? 'all', since],
    queryFn: () =>
      call<MessagePageData>(
        api.GET('/api/messages', {
          params: { query: { page: 1, page_size: 1, since, ...(status ? { status } : {}) } },
        }),
      ),
    staleTime: 30_000,
  });
}

export function WorkbenchPage() {
  useDocumentTitle('工作台');
  const deliver = useSendMessage();
  const user = useAuthStore((s) => s.user);
  const { subscribe, status: sseStatus, reconnectCount } = useSseContext();

  const channelsQ = useSendChannels();
  const channels: Channel[] = channelsQ.channels;
  const enabledChannels = useMemo(() => channels.filter((c) => c.enabled), [channels]);
  const channelsReady = !channelsQ.isLoading && !channelsQ.isError && channels.length > 0;
  const canSend = !channelsQ.isLoading && !channelsQ.isError && enabledChannels.length > 0;

  const recentQ = useQuery({
    queryKey: ['messages', 'recent'],
    queryFn: () => call<MessagePageData>(api.GET('/api/messages', { params: { query: { page: 1, page_size: 10 } } })),
  });

  // "今日" follows the browser's local midnight and rolls over without reload.
  const [todaySince, setTodaySince] = useState(() => localDayStartIso());
  useEffect(() => {
    let timer = 0;
    const schedule = () => {
      timer = window.setTimeout(() => {
        setTodaySince(localDayStartIso());
        schedule();
      }, msUntilNextLocalDay());
    };
    schedule();
    return () => window.clearTimeout(timer);
  }, []);

  const totalQ = useCount(undefined, todaySince);
  const successQ = useCount('success', todaySince);
  const asyncQ = useCount('async_pending', todaySince);
  const failedQ = useCount('failed', todaySince);
  const statQueries = [totalQ, successQ, asyncQ, failedQ];
  const statsLoading = statQueries.some((q) => q.isLoading);
  const statsError = statQueries.find((q) => q.isError)?.error ?? null;
  const retryStats = () => {
    for (const q of statQueries) void q.refetch();
  };

  const total = totalQ.data?.page.total ?? 0;
  const success = successQ.data?.page.total ?? 0;
  const asyncPending = asyncQ.data?.page.total ?? 0;
  const failed = failedQ.data?.page.total ?? 0;
  const successRate = successRateText(success, total);

  const [live, setLive] = useState<MessageSummary[]>([]);
  const [highlightId, setHighlightId] = useState<number | null>(null);
  const highlightTimer = useRef<number | null>(null);

  useEffect(() => {
    const unsubscribe = subscribe((ev) => {
      if (ev.type !== 'message.created') return;
      const payload = ev.payload;
      setLive((prev) => [payload, ...prev.filter((m) => m.id !== payload.id)].slice(0, 12));
      setHighlightId(payload.id);
      if (highlightTimer.current !== null) window.clearTimeout(highlightTimer.current);
      highlightTimer.current = window.setTimeout(() => {
        highlightTimer.current = null;
        setHighlightId((id) => (id === payload.id ? null : id));
      }, 2200);
    });
    return () => {
      unsubscribe();
      if (highlightTimer.current !== null) {
        window.clearTimeout(highlightTimer.current);
        highlightTimer.current = null;
      }
    };
  }, [subscribe]);

  // After a reconnect the provider has already invalidated queries; drop the
  // local overlay so the refreshed server list is the single source of truth.
  useEffect(() => {
    if (reconnectCount === 0) return;
    setLive([]);
    setHighlightId(null);
    if (highlightTimer.current !== null) {
      window.clearTimeout(highlightTimer.current);
      highlightTimer.current = null;
    }
  }, [reconnectCount]);

  // Once the server page refreshes, it is authoritative; drop the optimistic
  // overlay so old or deleted rows cannot linger at the top of the list.
  useEffect(() => {
    if (!recentQ.dataUpdatedAt) return;
    setLive([]);
  }, [recentQ.dataUpdatedAt]);

  const merged = useMemo<MessageSummary[]>(
    () => mergeRecentMessages(recentQ.data?.items ?? [], live),
    [recentQ.data, live],
  );

  // compose state
  const [channel, setChannel] = useState('');
  const [title, setTitle] = useState('');
  const [content, setContent] = useState('');
  const [to, setTo] = useState('');
  const [renderMode, setRenderMode] = useState<RenderMode>('markdown');
  const [isAsync, setIsAsync] = useState(false);
  const [mode, setMode] = useState<Mode>('edit');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [lastSend, setLastSend] = useState<SendOutcomeInfo | null>(null);
  const lastSendAtRef = useRef(0);
  const submitLock = useRef(false);

  // Enabled detail query for the exact tracked message (same cache family as
  // MessageDetailPage and SseProvider's ['message'] invalidation). Other messages
  // finishing never change this query's identity.
  const trackedDetailId =
    lastSend && lastSend.saved && isPendingMessageStatus(lastSend.status) ? lastSend.detailId : null;
  const sendTrackQ = useQuery({
    queryKey: ['message', trackedDetailId !== null ? String(trackedDetailId) : 'none'],
    queryFn: () =>
      call<MessageDetail>(
        api.GET('/api/messages/{id}', { params: { path: { id: trackedDetailId as number } } }),
      ),
    enabled: trackedDetailId !== null,
    refetchInterval: (q) =>
      q.state.data && isPendingMessageStatus(q.state.data.status) ? TRACK_POLL_INTERVAL_MS : false,
  });

  const uuidTrack = useSavedSendStatus(lastSend, lastSend?.detailId == null);
  const trackedStatus = lastSend
    ? uuidTrack.status ?? resolveTrackedSendStatus(lastSend, recentQ.data?.items ?? [], sendTrackQ.data)
    : null;

  useEffect(() => {
    if (!lastSend || lastSend.toastId == null || trackedStatus === null || isPendingMessageStatus(trackedStatus)) {
      return;
    }
    const toastId = lastSend.toastId;
    const remaining = Math.max(0, PENDING_TOAST_MIN_VISIBLE_MS - (Date.now() - lastSendAtRef.current));
    const timer = window.setTimeout(() => {
      useUIStore.getState().remove(toastId);
    }, remaining);
    return () => window.clearTimeout(timer);
  }, [lastSend, trackedStatus]);

  const effectiveLastSend: SendOutcomeInfo | null =
    lastSend && trackedStatus && trackedStatus !== lastSend.status ? { ...lastSend, status: trackedStatus } : lastSend;

  const allowSave = user?.permissions?.save_message ?? true;
  const allowEmailToOthers = user?.permissions?.send_email_to_others ?? null;

  // Only auto-select an enabled channel; never silently pick a disabled one.
  useEffect(() => {
    if (!channelsReady || channel) return;
    const firstEnabled = channels.find((c) => c.enabled);
    if (firstEnabled) setChannel(firstEnabled.name);
  }, [channels, channelsReady, channel]);

  const resolution = useMemo(
    () =>
      resolveSendTarget({
        channel,
        to,
        channels,
        allowEmailToOthers,
        boundEmail: user?.email ?? null,
      }),
    [channel, to, channels, allowEmailToOthers, user?.email],
  );
  const visibleResolution = channelsReady && enabledChannels.length > 0 ? resolution : null;

  const send = useCallback(async () => {
    if (submitLock.current) return;
    setError('');
    setLastSend(null);
    const check = resolveSendTarget({
      channel,
      to,
      channels,
      allowEmailToOthers,
      boundEmail: user?.email ?? null,
    });
    if (!check.ok) {
      setError(check.errors.join('；'));
      return;
    }
    if (!content.trim() && !title.trim()) {
      setError('请输入标题或内容');
      return;
    }
    submitLock.current = true;
    setBusy(true);
    try {
      const info = await deliver(
        api.POST('/api/messages', {
          body: {
            channel,
            title: title || undefined,
            content: content || undefined,
            to: to.trim() || undefined,
            render_mode: renderMode,
            async: isAsync && allowSave,
          },
        }),
      );
      lastSendAtRef.current = Date.now();
      setLastSend(info);
      if (info.status === 'success' || info.status === 'pending' || info.status === 'async_pending') {
        setTitle('');
        setContent('');
        setTo('');
        setMode('edit');
      }
    } catch (err) {
      if (err instanceof SendFailure) {
        lastSendAtRef.current = Date.now();
        setLastSend(err.info);
      }
      setError(sendErrorMessage(err));
    } finally {
      submitLock.current = false;
      setBusy(false);
    }
  }, [
    channel,
    to,
    channels,
    allowEmailToOthers,
    user?.email,
    content,
    title,
    renderMode,
    isAsync,
    allowSave,
    deliver,
  ]);

  // ⌘ ↵ / Ctrl ↵ sends from within the composer (same validation path).
  function onComposerKeyDown(e: React.KeyboardEvent) {
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
      e.preventDefault();
      if (!submitLock.current) void send();
    }
  }

  const today = new Date();
  const weekday = ['周日', '周一', '周二', '周三', '周四', '周五', '周六'][today.getDay()];
  const desc = `${today.getFullYear()} 年 ${today.getMonth() + 1} 月 ${today.getDate()} 日 · ${weekday}`;

  const signals: Signal[] = [
    {
      tone: sseStatus === 'open' ? 'live' : 'warning',
      content: SSE_STATUS_TEXT[sseStatus],
    },
    { content: <>今日发送 <strong>{total}</strong> 条</> },
    {
      content: <>成功率 <strong>{successRate}</strong></>,
      title: '成功率 = 今日状态为「全部成功」的消息数 ÷ 今日消息总数',
    },
    { content: <>异步等待 <strong>{asyncPending}</strong></> },
    {
      content: <>今日失败 <strong>{failed}</strong></>,
      title: '今日状态为「发送失败」的消息数',
    },
  ];
  if (totalQ.isSuccess && total === 0) {
    signals.push({ content: <>今日暂无发送记录</> });
  }

  return (
    <>
      <PageHead
        eyebrow="Work / Overview"
        title="工作台"
        description={desc}
        actions={
          <>
            <Link className="btn" to="/messages">
              查看全部消息
            </Link>
            <Link className="btn btn-primary" to="/me/push">
              API 文档
            </Link>
          </>
        }
      />

      <SignalBar
        loading={statsLoading}
        error={statsError ? errMessage(statsError) : null}
        onRetry={retryStats}
        signals={signals}
      />

      <SendChannelNotice
        isLoading={channelsQ.isLoading}
        isError={channelsQ.isError}
        error={channelsQ.error}
        onRetry={() => void channelsQ.refetch()}
        channels={channels}
        selectedName={channel}
      />

      <div className="workbench-grid">
        <section className="panel compose" aria-labelledby="compose-title" onKeyDown={onComposerKeyDown}>
          <div className="panel-head">
            <div className="panel-head-copy">
              <span className="panel-index">01 / SEND</span>
              <h2 id="compose-title">快速发送</h2>
              <p>选择通道，写好内容，一次送达多个目标。</p>
            </div>
            <span className="tag tag-accent">{RENDER_MODE_LABEL[renderMode] ?? renderMode}</span>
          </div>
          <div className="panel-body">
            {error && (
              <Alert
                tone="error"
                actions={
                  lastSend?.saved && lastSend.detailId ? (
                    <Link className="btn btn-sm" to={`/messages/${lastSend.detailId}`}>
                      查看详情
                    </Link>
                  ) : lastSend?.saved ? (
                    <Link className="btn btn-sm" to="/messages">
                      查看消息列表
                    </Link>
                  ) : undefined
                }
              >
                {error}
                {lastSend?.saved && !lastSend.detailId && <TrackingFallback uuid={lastSend.uuid} />}
              </Alert>
            )}
            {effectiveLastSend && !error && effectiveLastSend.status === 'partial' && (
              effectiveLastSend.saved ? (
                <Alert
                  tone="warning"
                  actions={
                    effectiveLastSend.detailId ? (
                      <Link className="btn btn-sm" to={`/messages/${effectiveLastSend.detailId}`}>
                        查看详情
                      </Link>
                    ) : (
                      <Link className="btn btn-sm" to="/messages">
                        查看消息列表
                      </Link>
                    )
                  }
                >
                  部分通道发送失败，消息已保存；请查看失败项并重试。
                  {!effectiveLastSend.detailId && <TrackingFallback uuid={effectiveLastSend.uuid} />}
                </Alert>
              ) : (
                <Alert tone="warning">部分通道发送失败，本次发送未保存记录，不会出现在消息历史中。</Alert>
              )
            )}
            {effectiveLastSend &&
              !error &&
              (effectiveLastSend.status === 'pending' || effectiveLastSend.status === 'async_pending') && (
                effectiveLastSend.saved ? (
                  <Alert
                    tone="info"
                    actions={
                      effectiveLastSend.detailId ? (
                        <Link className="btn btn-sm" to={`/messages/${effectiveLastSend.detailId}`}>
                          查看详情
                        </Link>
                      ) : (
                        <Link className="btn btn-sm" to="/messages">
                          查看消息列表
                        </Link>
                      )
                    }
                  >
                    消息已受理，投递尚未完成；请稍后查看最终状态。
                    {!effectiveLastSend.detailId && <TrackingFallback uuid={effectiveLastSend.uuid} />}
                  </Alert>
                ) : (
                  <Alert tone="info">消息已受理，投递尚未完成；本次发送未保存记录，不会出现在消息历史中。</Alert>
                )
              )}
            {lastSend &&
              isPendingMessageStatus(lastSend.status) &&
              effectiveLastSend &&
              !error &&
              effectiveLastSend.status === 'success' && (
                effectiveLastSend.saved && effectiveLastSend.detailId ? (
                  <Alert
                    tone="success"
                    actions={
                      <Link className="btn btn-sm" to={`/messages/${effectiveLastSend.detailId}`}>
                        查看详情
                      </Link>
                    }
                  >
                    该消息已完成投递（全部成功）。
                  </Alert>
                ) : effectiveLastSend.saved ? (
                  <Alert
                    tone="info"
                    actions={
                      <Link className="btn btn-sm" to="/messages">
                        查看消息列表
                      </Link>
                    }
                  >
                    该消息已完成投递（全部成功）。
                    <TrackingFallback uuid={effectiveLastSend.uuid} />
                  </Alert>
                ) : (
                  <Alert tone="info">消息已发送，但未保存记录，不会出现在消息历史中。</Alert>
                )
              )}
            {effectiveLastSend && !error && effectiveLastSend.status === 'failed' && (
              <Alert
                tone="error"
                actions={
                  effectiveLastSend.saved && effectiveLastSend.detailId ? (
                    <Link className="btn btn-sm" to={`/messages/${effectiveLastSend.detailId}`}>
                      查看详情
                    </Link>
                  ) : (
                    <Link className="btn btn-sm" to="/messages">
                      查看消息列表
                    </Link>
                  )
                }
              >
                该消息投递失败（发送失败），请查看失败明细或重新发送。
                {effectiveLastSend.saved && !effectiveLastSend.detailId && (
                  <TrackingFallback uuid={effectiveLastSend.uuid} />
                )}
              </Alert>
            )}
            {lastSend && !error && lastSend.status === 'success' && !lastSend.saved && (
              <Alert tone="info">消息已发送，但未保存记录，不会出现在消息历史中。</Alert>
            )}
            {lastSend && !error && lastSend.status === 'success' && lastSend.saved && !lastSend.detailId && (
              <Alert
                tone="info"
                actions={
                  <Link className="btn btn-sm" to="/messages">
                    查看消息列表
                  </Link>
                }
              >
                <TrackingFallback uuid={lastSend.uuid} />
              </Alert>
            )}
            {mode === 'preview' && (
              <SendPreviewSummary
                title={title}
                format={renderMode}
                channel={channel}
                resolution={visibleResolution}
              />
            )}

            <div className="form-grid">
              <Field label="通道" htmlFor="wb-channel" hint="CHANNEL" required>
                <ChannelSelect
                  id="wb-channel"
                  value={channel}
                  onChange={setChannel}
                  channels={channels}
                  isLoading={channelsQ.isLoading}
                  isError={channelsQ.isError}
                  disabled={busy}
                />
              </Field>
              <Field label="目标" htmlFor="wb-to" hint="TO / 可选">
                <input
                  id="wb-to"
                  className="input"
                  value={to}
                  onChange={(e) => setTo(e.target.value)}
                  placeholder={TARGET_PLACEHOLDER}
                  aria-describedby="wb-target-scope"
                  disabled={busy}
                />
              </Field>
            </div>
            <div id="wb-target-scope">
              <TargetScope resolution={visibleResolution} />
              <p className="field-help">{TARGET_HELP}</p>
            </div>

            <Field label="标题" htmlFor="wb-title" hint="可选">
              <input id="wb-title" className="input" value={title} onChange={(e) => setTitle(e.target.value)} placeholder="缺省使用系统名" disabled={busy} />
            </Field>

            <Field label="内容" htmlFor="wb-content" hint={RENDER_MODE_LABEL[renderMode] ?? renderMode}>
              {mode === 'edit' ? (
                <textarea
                  id="wb-content"
                  className="textarea"
                  rows={4}
                  value={content}
                  onChange={(e) => setContent(e.target.value)}
                  placeholder={'**构建成功** ✅ 用时 12s\n\n分支 `main` 已部署到生产环境。'}
                  disabled={busy}
                />
              ) : (
                <div className="article md-preview" dangerouslySetInnerHTML={{ __html: renderContent(content || '*（暂无内容）*', renderMode) }} />
              )}
            </Field>

            <div className="compose-row">
              <Segmented<RenderMode>
                ariaLabel="渲染模式"
                value={renderMode}
                options={(Object.keys(RENDER_MODE_LABEL) as RenderMode[]).map((m) => ({ value: m, label: RENDER_MODE_LABEL[m] }))}
                onChange={setRenderMode}
                disabled={busy}
              />
              <span className="inline-control">
                异步投递{' '}
                <Switch
                  checked={isAsync && allowSave}
                  onChange={setIsAsync}
                  label="异步投递"
                  disabled={!allowSave || busy}
                />
              </span>
              {!allowSave && (
                <span className="field-help">当前账号没有消息持久化权限，异步投递不可用；请使用同步投递或联系管理员。</span>
              )}
            </div>

            <div className="compose-actions">
              <button className="btn btn-primary" onClick={send} disabled={busy || !canSend}>
                {busy ? '发送中…' : (<>发送消息 <Icon name="send" className="icon-sm" /></>)}
              </button>
              <button className="btn" type="button" onClick={() => setMode(mode === 'preview' ? 'edit' : 'preview')} disabled={busy}>
                {mode === 'preview' ? '返回编辑' : '预览'}
              </button>
              <span className="shortcut">⌘ ↵</span>
            </div>
          </div>
        </section>

        <section className="panel recent">
          <div className="recent-head">
            <div>
              <h2>最近消息</h2>
              <p>{recentQ.isLoading ? '正在加载投递状态…' : `${merged.length} 条投递 · 按时间倒序`}</p>
            </div>
            {sseStatus === 'open' ? (
              <span className="live-flag" data-sse-status="open">
                <span className="dot dot-live" />
                LIVE
              </span>
            ) : (
              <span className="live-flag" data-sse-status={sseStatus}>
                <span className="dot dot-warning" />
                {sseStatus === 'reconnecting' ? '重连中' : '连接中'}
              </span>
            )}
          </div>
          {recentQ.isLoading ? (
            <SkeletonRows rows={5} />
          ) : recentQ.isError ? (
            <div className="table-empty" style={{ padding: 24 }}>
              <Alert
                tone="error"
                actions={
                  <button type="button" className="btn btn-sm" onClick={() => void recentQ.refetch()}>
                    重试
                  </button>
                }
              >
                加载失败：{errMessage(recentQ.error)}
              </Alert>
            </div>
          ) : merged.length === 0 ? (
            <Empty icon="inbox" title="还没有发送记录" description="配置一个消息通道，或直接发送第一条消息。">
              <Link className="btn" to="/channels/new">配置通道</Link>
              <Link className="btn btn-primary" to="/messages/new">发送第一条</Link>
            </Empty>
          ) : (
            <div className="message-list">
              {merged.map((m) => (
                <Link key={m.id} to={`/messages/${m.id}`} className={`message-row${highlightId === m.id ? ' is-live' : ''}`}>
                  <span className={`dot ${STATUS_DOT[m.status] ?? 'dot-accent'}`} aria-hidden="true" />
                  <div>
                    <p className="message-title">{m.title || '（无标题）'}</p>
                    <div className="message-meta">
                      <span>{m.channel_name}</span>
                      <MessageStatusBadge status={m.status} />
                    </div>
                  </div>
                  <span className="message-time">{formatRelative(m.created_at)}</span>
                </Link>
              ))}
            </div>
          )}
          <div className="recent-foot">
            <span className="tertiary xs">SSE 新消息高亮 2 秒</span>
            <Link to="/messages">查看全部 →</Link>
          </div>
        </section>
      </div>
    </>
  );
}
