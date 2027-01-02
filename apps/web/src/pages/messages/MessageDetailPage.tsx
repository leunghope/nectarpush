import { useEffect, useState } from 'react';
import { Link, useLocation, useNavigate, useParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { formatDate, formatLatency, DELIVERY_STATUS_LABEL, DELIVERY_STATUS_TONE, MESSAGE_STATUS_LABEL, RENDER_MODE_LABEL } from '@/lib/format';
import { renderContent } from '@/lib/markdown';
import { useDocumentTitle } from '@/hooks/misc';
import { toast } from '@/stores/ui';
import { SendFailure, sendErrorMessage, useSendMessage, type SendOutcomeInfo } from '@/hooks/sendMessage';
import { Modal, useConfirm } from '@/components/ui/Modal';
import type { MessageDetail, MessageDelivery, RenderMode } from '@nectarpush/shared';
import { PageHead, Alert, SkeletonRows, Empty } from '@/components/ui/Feedback';
import { Field, Segmented, Badge } from '@/components/ui/Field';
import { MessageStatusBadge } from '@/components/ui/StatusBadge';
import { CopyButton } from '@/components/ui/CopyButton';
import { Icon } from '@/components/ui/Icon';
import { analyzeMessageRetry, buildMessagePatch, initialEditForm, type MessageEditForm } from './messageDetail';
import { TrackingFallback } from '@/components/biz/SavedTracking';

export function MessageDetailPage() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const location = useLocation();
  const deliver = useSendMessage();
  const qc = useQueryClient();
  const confirm = useConfirm();
  const listHref = (location.state as { from?: string } | null)?.from || '/messages';
  const [editing, setEditing] = useState(false);
  const [form, setForm] = useState<MessageEditForm | null>(null);
  const [editErrors, setEditErrors] = useState<{ url?: string; form?: string }>({});
  const [busy, setBusy] = useState(false);
  const [viewDelivery, setViewDelivery] = useState<MessageDelivery | null>(null);
  const [resendResult, setResendResult] = useState<{ info: SendOutcomeInfo; error?: string } | null>(null);

  const detailQ = useQuery({
    queryKey: ['message', id],
    queryFn: () => call<MessageDetail>(api.GET('/api/messages/{id}', { params: { path: { id: Number(id) } } })),
    enabled: !!id,
    // 待发送 / 异步等待时轮询，直到状态收敛
    refetchInterval: (q) => {
      const d = q.state.data;
      return d && (d.status === 'pending' || d.status === 'async_pending') ? 3000 : false;
    },
  });
  const msg = detailQ.data;
  useDocumentTitle(msg ? msg.title || '消息详情' : '消息详情');

  // Navigating to another message resets any in-progress edit / feedback.
  useEffect(() => {
    setEditing(false);
    setForm(null);
    setEditErrors({});
    setResendResult(null);
  }, [id]);

  if (detailQ.isLoading) {
    return (
      <>
        <PageHead title="消息详情" />
        <div className="panel">
          <div className="panel-body">
            <SkeletonRows rows={8} />
          </div>
        </div>
      </>
    );
  }
  if (detailQ.isError || !msg) {
    return (
      <>
        <PageHead title="消息详情" />
        <Alert tone="error">加载失败：{errMessage(detailQ.error)}</Alert>
        <div style={{ marginTop: 16 }}>
          <Link className="btn" to={listHref}>
            返回列表
          </Link>
        </div>
      </>
    );
  }

  const editable = msg.status === 'pending' || msg.status === 'failed';
  const retry = analyzeMessageRetry(msg);
  const isGroup = msg.channel_type === 'group';

  function startEdit() {
    if (!msg) return;
    setForm(initialEditForm(msg));
    setEditErrors({});
    setResendResult(null);
    setEditing(true);
  }

  function cancelEdit() {
    setEditing(false);
    setForm(null);
    setEditErrors({});
  }

  async function resend() {
    if (editing) return;
    setBusy(true);
    try {
      const info = await deliver(
        api.POST('/api/messages/{id}/resend', { params: { path: { id: Number(id) } } }),
        '已重新发送',
      );
      setResendResult({ info });
    } catch (err) {
      if (err instanceof SendFailure) setResendResult({ info: err.info, error: err.message });
      toast.error(sendErrorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  /** Re-send only the failed rows in place (no new message / uuid). */
  async function retryFailed() {
    setBusy(true);
    try {
      const updated = await call<MessageDetail>(
        api.POST('/api/messages/{id}/retry', { params: { path: { id: Number(id) } } }),
      );
      qc.setQueryData(['message', id], updated);
      void qc.invalidateQueries({ queryKey: ['messages'] });
      if (updated.status === 'success') toast.success('失败项已重试成功');
      else toast.warning('已重试失败项，仍有通道未成功');
    } catch (err) {
      toast.error(sendErrorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  async function remove() {
    const ok = await confirm({ title: '删除消息', message: '确定删除这条消息记录吗？此操作不可撤销。', confirmText: '删除', danger: true });
    if (!ok) return;
    try {
      await call(api.DELETE('/api/messages/{id}', { params: { path: { id: Number(id) } } }));
      toast.success('已删除');
      void qc.invalidateQueries({ queryKey: ['messages'] });
      navigate(listHref, { replace: true });
    } catch (err) {
      toast.error(errMessage(err));
    }
  }

  async function save() {
    if (!msg || !form) return;
    const { patch, errors } = buildMessagePatch(msg, form);
    if (errors.url) {
      setEditErrors({ url: errors.url });
      return;
    }
    if (Object.keys(patch).length === 0) {
      setEditErrors({});
      setEditing(false);
      setForm(null);
      toast.info('没有需要保存的更改');
      return;
    }
    setBusy(true);
    setEditErrors({});
    try {
      const updated = await call<MessageDetail>(
        api.PATCH('/api/messages/{id}', {
          params: { path: { id: Number(id) } },
          body: patch,
        }),
      );
      qc.setQueryData(['message', id], updated);
      void qc.invalidateQueries({ queryKey: ['messages'] });
      setEditing(false);
      setForm(null);
      toast.success('已保存');
    } catch (err) {
      const message = errMessage(err);
      setEditErrors({ form: message });
      toast.error(message);
    } finally {
      setBusy(false);
    }
  }

  const resendInfo = resendResult?.info ?? null;
  const resendError = resendResult?.error;
  const resendDetailId = resendInfo?.detailId ?? null;

  return (
    <>
      <PageHead
        eyebrow="Work / Messages"
        title={msg.title || '（无标题）'}
        description={`公开 UUID · ${msg.uuid}`}
        actions={
          <>
            <Link className="btn" to={listHref}>
              <Icon name="chevron-left" className="icon-sm" /> 返回列表
            </Link>
            {editable && !editing && (
              <button className="btn" onClick={startEdit}>
                <Icon name="edit" /> 编辑
              </button>
            )}
            <Link className="btn" to={`/message/${msg.uuid}`} target="_blank" rel="noreferrer">
              <Icon name="external" /> 查看公开链接
            </Link>
            <button
              className="btn"
              onClick={resend}
              disabled={busy || editing}
              title={
                editing
                  ? '请先保存或取消编辑，未保存的修改不会用于重新发送'
                  : '会创建新消息记录并再次通知全部目标（包括此前已成功的目标）'
              }
            >
              <Icon name="refresh" /> 重新发送
            </button>
            {retry.canRetry && !editing && (
              <button
                className="btn btn-primary"
                onClick={retryFailed}
                disabled={busy}
                title="仅重发失败的投递项，保留原消息与 UUID，不会重复通知已成功的目标"
              >
                重试失败项（{retry.retryableFailed.length}）
              </button>
            )}
          </>
        }
      />

      {resendInfo && (
        resendInfo.saved ? (
          <Alert
            tone={
              resendError || resendInfo.status === 'failed'
                ? 'error'
                : resendInfo.status === 'partial'
                  ? 'warning'
                  : 'success'
            }
            actions={
              resendDetailId && resendDetailId !== Number(id) ? (
                <Link className="btn btn-sm" to={`/messages/${resendDetailId}`}>
                  查看新消息
                </Link>
              ) : !resendDetailId ? (
                <Link className="btn btn-sm" to="/messages">
                  查看消息列表
                </Link>
              ) : undefined
            }
          >
            {resendError
              ? `重新发送失败：${resendError}。已创建新的失败记录，原消息保留不变。`
              : resendInfo.status === 'partial'
                ? '已创建新消息记录，部分通道发送失败，请在新记录中查看失败项。'
                : resendInfo.status === 'async_pending' || resendInfo.status === 'pending'
                  ? '已创建新消息记录，投递尚未完成。'
                  : '已创建新消息记录，原消息保留不变。'}
            {!resendDetailId && <TrackingFallback uuid={resendInfo.uuid} />}
          </Alert>
        ) : (
          <Alert tone={resendError ? 'error' : 'info'}>
            {resendError
              ? `重新发送失败：${resendError}`
              : '重新发送未保存记录（当前账号没有消息持久化权限或系统未开启消息持久化），不会出现在消息历史中。'}
          </Alert>
        )
      )}

      {retry.failedDeliveries.length > 0 && (
        <Alert tone="warning">
          有 {retry.failedDeliveries.length} 个通道投递失败：{retry.failedDeliveries.map((d) => d.channel_name).join('、')}。
          {retry.mixedDeletedNotice && <div>{retry.mixedDeletedNotice}</div>}
          {retry.notice && !retry.canRetry && <div>{retry.notice}</div>}
        </Alert>
      )}
      {retry.notice && retry.failedDeliveries.length === 0 && <Alert tone="info">{retry.notice}</Alert>}

      {editing && (
        <Alert tone="info">当前正在编辑，未保存的修改不会用于重新发送或重试；请先保存或取消。</Alert>
      )}

      <p className="muted-text" style={{ marginBottom: 14 }}>
        「重试失败项」只重发失败的投递明细，保留原消息与 UUID，不会重复通知已成功的目标；「重新发送」会创建新消息记录（开启持久化时）并再次通知全部目标，包括此前已成功的目标。
      </p>

      <div className="grid-2">
        <section className="panel">
          <div className="panel-title">
            <div className="panel-title-copy">
              <h2>消息内容</h2>
              <p>{RENDER_MODE_LABEL[msg.render_mode] || msg.render_mode} 渲染结果</p>
            </div>
            <div className="head-tools">
              <MessageStatusBadge status={msg.status} />
            </div>
          </div>
          <div className="panel-body">
            {editing && form ? (
              <div className="stack">
                {editErrors.form && <Alert tone="error">{editErrors.form}</Alert>}
                <Field label="标题" htmlFor="m-title" hint="TITLE">
                  <input
                    id="m-title"
                    className="input"
                    value={form.title}
                    onChange={(e) => setForm((f) => (f ? { ...f, title: e.target.value } : f))}
                  />
                </Field>
                <Field label="渲染格式" htmlFor="m-mode" hint="FORMAT">
                  <Segmented<RenderMode>
                    ariaLabel="渲染格式"
                    value={form.render_mode}
                    options={(Object.keys(RENDER_MODE_LABEL) as RenderMode[]).map((m) => ({ value: m, label: RENDER_MODE_LABEL[m] }))}
                    onChange={(v) => setForm((f) => (f ? { ...f, render_mode: v } : f))}
                  />
                </Field>
                <Field label="内容" htmlFor="m-content" hint={RENDER_MODE_LABEL[form.render_mode] ?? form.render_mode}>
                  <textarea
                    id="m-content"
                    className="textarea"
                    rows={12}
                    value={form.content}
                    onChange={(e) => setForm((f) => (f ? { ...f, content: e.target.value } : f))}
                  />
                </Field>
                <Field label="描述" htmlFor="m-desc" hint="DESCRIPTION">
                  <input
                    id="m-desc"
                    className="input"
                    value={form.description}
                    onChange={(e) => setForm((f) => (f ? { ...f, description: e.target.value } : f))}
                  />
                </Field>
                <Field label="跳转链接" htmlFor="m-url" hint="URL" error={editErrors.url}>
                  <input
                    id="m-url"
                    className="input"
                    value={form.url}
                    onChange={(e) => setForm((f) => (f ? { ...f, url: e.target.value } : f))}
                    placeholder="https://"
                  />
                </Field>
                {(msg.url ?? '') !== '' && (
                  <p className="field-help">跳转链接不支持清空：保留原值即不修改；留空保存会被拒绝。</p>
                )}
                <div className="form-actions">
                  <button className="btn" type="button" onClick={cancelEdit} disabled={busy}>
                    取消
                  </button>
                  <span className="spacer" />
                  <button className="btn btn-primary" type="button" onClick={save} disabled={busy}>
                    {busy ? '保存中…' : '保存'}
                  </button>
                </div>
              </div>
            ) : msg.content ? (
              <div className="article" dangerouslySetInnerHTML={{ __html: renderContent(msg.content, msg.render_mode) }} />
            ) : (
              <Empty icon="inbox" title="无正文内容" description="该消息没有正文。" />
            )}
            {msg.description && !editing && <p className="muted-text" style={{ marginTop: 16 }}>{msg.description}</p>}
          </div>
        </section>

        <aside className="panel">
          <div className="panel-title">
            <div className="panel-title-copy">
              <h2>元信息</h2>
              <p>来源、格式与创建者</p>
            </div>
          </div>
          <div className="panel-body">
            <dl className="kv">
              <div>
                <dt>状态</dt>
                <dd>{MESSAGE_STATUS_LABEL[msg.status]}</dd>
              </div>
              <div>
                <dt>创建时间</dt>
                <dd>{formatDate(msg.created_at)}</dd>
              </div>
              <div>
                <dt>来源</dt>
                <dd className="mono">{msg.channel_name}</dd>
              </div>
              <div>
                <dt>内容格式</dt>
                <dd>{RENDER_MODE_LABEL[msg.render_mode] || msg.render_mode}</dd>
              </div>
              <div>
                <dt>接收目标</dt>
                <dd className="mono-ellipsis">{msg.to || '—'}</dd>
              </div>
              <div>
                <dt>内部 ID</dt>
                <dd className="mono">{msg.id}</dd>
              </div>
              <div>
                <dt>公开 UUID</dt>
                <dd>
                  <span className="mono-ellipsis">{msg.uuid}</span>
                  <CopyButton value={msg.uuid} showLabel={false} />
                </dd>
              </div>
              <div>
                <dt>公开链接</dt>
                <dd>
                  <span className="mono-ellipsis">/message/{msg.uuid}</span>
                  <CopyButton value={`${window.location.origin}/message/${msg.uuid}`} showLabel={false} />
                </dd>
              </div>
            </dl>
            <div className="section-actions" style={{ marginTop: 20 }}>
              <button className="btn btn-danger btn-block" onClick={remove}>
                <Icon name="trash" /> 删除消息
              </button>
            </div>
          </div>
        </aside>
      </div>

      <div className="mt-4">
        <section className="panel">
          <div className="panel-title">
            <div className="panel-title-copy">
              <h2>投递明细</h2>
              <p>{isGroup ? `群组 ${msg.channel_name} · 逐个子通道的投递结果` : '每个通道与接收目标的独立投递结果'}</p>
            </div>
            <div className="head-tools">
              <span className="tag">共 {msg.deliveries.length} 条</span>
            </div>
          </div>
          <div className="table-scroll">
            <table className="data-table responsive-table">
              <thead>
                <tr>
                  <th>通道</th>
                  <th>接收目标</th>
                  <th>状态</th>
                  <th>响应 / 错误</th>
                  <th>耗时</th>
                </tr>
              </thead>
              <tbody>
                {msg.deliveries.length === 0 ? (
                  <tr>
                    <td colSpan={5} style={{ padding: 0 }}>
                      <Empty icon="inbox" title="暂无投递记录" description="消息尚未产生投递明细。" />
                    </td>
                  </tr>
                ) : (
                  msg.deliveries.map((d: MessageDelivery) => (
                    <tr key={d.id}>
                      <td data-label="通道" className="record-title">
                        {d.channel_name}
                        {d.channel_id === null && (
                          <span className="tag tag-warning" style={{ marginLeft: 6 }}>
                            通道已删除
                          </span>
                        )}
                      </td>
                      <td data-label="接收目标" className="mono-ellipsis">{msg.to || '—'}</td>
                      <td data-label="状态" className="record-status">
                        <Badge tone={DELIVERY_STATUS_TONE[d.status]}>{DELIVERY_STATUS_LABEL[d.status]}</Badge>
                      </td>
                      <td data-label="响应 / 错误" style={{ maxWidth: 360 }}>
                        {d.error ? (
                          <span className="cell-action">
                            <span className="mono-ellipsis text-danger" title={d.error}>
                              {d.error}
                            </span>
                            <button type="button" className="table-link" onClick={() => setViewDelivery(d)}>
                              查看
                            </button>
                          </span>
                        ) : (
                          <span className="muted-text">—</span>
                        )}
                      </td>
                      <td data-label="耗时">{formatLatency(d.latency_ms)}</td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        </section>
      </div>

      {viewDelivery && (
        <Modal
          open
          title={`投递详情 · ${viewDelivery.channel_name}`}
          onClose={() => setViewDelivery(null)}
          actions={
            <button className="btn" onClick={() => setViewDelivery(null)}>
              关闭
            </button>
          }
        >
          <dl className="kv">
            <div>
              <dt>通道</dt>
              <dd className="mono">{viewDelivery.channel_name}</dd>
            </div>
            <div>
              <dt>状态</dt>
              <dd>
                <Badge tone={DELIVERY_STATUS_TONE[viewDelivery.status]}>{DELIVERY_STATUS_LABEL[viewDelivery.status]}</Badge>
              </dd>
            </div>
            <div>
              <dt>耗时</dt>
              <dd>{formatLatency(viewDelivery.latency_ms)}</dd>
            </div>
            <div>
              <dt>投递时间</dt>
              <dd>{formatDate(viewDelivery.created_at)}</dd>
            </div>
          </dl>
          <div style={{ marginTop: 16 }}>
            <div className="field-label">响应 / 错误</div>
            <pre className="raw-pre" style={{ marginTop: 8 }}>
              {viewDelivery.error || '通道未返回错误信息'}
            </pre>
            {viewDelivery.error && (
              <div style={{ marginTop: 8 }}>
                <CopyButton value={viewDelivery.error} />
              </div>
            )}
          </div>
        </Modal>
      )}
    </>
  );
}
