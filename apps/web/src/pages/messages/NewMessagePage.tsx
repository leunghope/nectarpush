import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { api } from '@/api/client';
import { renderContent } from '@/lib/markdown';
import { RENDER_MODE_LABEL } from '@/lib/format';
import { useDocumentTitle } from '@/hooks/misc';
import { useSavedSendStatus } from '@/hooks/useSavedSendStatus';
import { useAuthStore } from '@/stores/auth';
import { useUIStore } from '@/stores/ui';
import { SendFailure, sendErrorMessage, useSendMessage, type SendOutcomeInfo } from '@/hooks/sendMessage';
import type { Channel, RenderMode } from '@nectarpush/shared';
import { PageHead, Alert } from '@/components/ui/Feedback';
import { Field, Switch } from '@/components/ui/Field';
import { Icon } from '@/components/ui/Icon';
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
import { TrackingFallback } from '@/components/biz/SavedTracking';

const FORMAT_OPTIONS: RenderMode[] = ['markdown', 'code', 'raw'];

/**
 * P08 新建消息：独立的「编辑消息 + 实时预览」两栏页面。
 * 不再展示后端未提供的草稿操作或实现说明。
 */
export function NewMessagePage() {
  useDocumentTitle('新建消息');
  const navigate = useNavigate();
  const deliver = useSendMessage();
  const user = useAuthStore((s) => s.user);

  const channelsQ = useSendChannels();
  const channels: Channel[] = channelsQ.channels;
  const enabledChannels = useMemo(() => channels.filter((c) => c.enabled), [channels]);
  const channelsReady = !channelsQ.isLoading && !channelsQ.isError && channels.length > 0;
  const canSend = !channelsQ.isLoading && !channelsQ.isError && enabledChannels.length > 0;

  const [title, setTitle] = useState('');
  const [content, setContent] = useState('');
  const [format, setFormat] = useState<RenderMode>('markdown');
  const [channel, setChannel] = useState('');
  const [to, setTo] = useState('');
  const [isAsync, setIsAsync] = useState(false);
  const [fullPreview, setFullPreview] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [lastSend, setLastSend] = useState<SendOutcomeInfo | null>(null);
  const submitLock = useRef(false);
  const sendStatus = useSavedSendStatus(lastSend);
  useEffect(() => {
    if (!sendStatus.status) return;
    if (sendStatus.status !== 'pending' && sendStatus.status !== 'async_pending' && lastSend?.toastId != null) {
      useUIStore.getState().remove(lastSend.toastId);
    }
    setLastSend((previous) => previous && previous.status !== sendStatus.status
      ? { ...previous, status: sendStatus.status! } : previous);
  }, [sendStatus.status, lastSend?.toastId]);

  const allowSave = user?.permissions?.save_message ?? true;
  const allowEmailToOthers = user?.permissions?.send_email_to_others ?? null;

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
  const previewHtml = useMemo(() => renderContent(content || '*（暂无内容）*', format), [content, format]);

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
            render_mode: format,
            async: isAsync && allowSave,
          },
        }),
      );
      setLastSend(info);
      if (!info.saved) return;
      if (info.status === 'partial' && info.detailId) {
        navigate(`/messages/${info.detailId}`);
        return;
      }
      if (info.detailId) {
        navigate('/messages');
        return;
      }
      // Saved but internal id unresolved: stay and show the UUID tracking fallback.
    } catch (err) {
      if (err instanceof SendFailure) setLastSend(err.info);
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
    format,
    isAsync,
    allowSave,
    deliver,
    navigate,
  ]);

  function onComposerKeyDown(e: React.KeyboardEvent) {
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
      e.preventDefault();
      if (!submitLock.current) void send();
    }
  }

  const errorAlert = error && (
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
  );

  const sendNotice = lastSend && !error ? (
    lastSend.status === 'failed' ? (
      <Alert tone="error" actions={<Link className="btn btn-sm" to="/messages">查看消息列表</Link>}>
        投递失败，消息已保存；请查看失败项后重试。
        {!lastSend.detailId && <TrackingFallback uuid={lastSend.uuid} />}
      </Alert>
    ) : lastSend.status === 'partial' ? (
      lastSend.saved ? (
        <Alert
          tone="warning"
          actions={
            lastSend.detailId ? (
              <Link className="btn btn-sm" to={`/messages/${lastSend.detailId}`}>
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
          {!lastSend.detailId && <TrackingFallback uuid={lastSend.uuid} />}
        </Alert>
      ) : (
        <Alert tone="warning">部分通道发送失败，且未保存记录，不会出现在消息历史中。</Alert>
      )
    ) : lastSend.status === 'success' ? (
      lastSend.saved ? (
        !lastSend.detailId ? (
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
        ) : null
      ) : (
        <Alert tone="info">消息已发送，但未保存记录，不会出现在消息历史中。</Alert>
      )
    ) : lastSend.status === 'pending' || lastSend.status === 'async_pending' ? (
      lastSend.saved ? (
        <Alert
          tone="info"
          actions={
            lastSend.detailId ? (
              <Link className="btn btn-sm" to={`/messages/${lastSend.detailId}`}>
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
          {!lastSend.detailId && <TrackingFallback uuid={lastSend.uuid} />}
        </Alert>
      ) : (
        <Alert tone="info">消息已受理，投递尚未完成；本次发送未保存记录，不会出现在消息历史中。</Alert>
      )
    ) : null
  ) : null;

  if (fullPreview) {
    return (
      <div onKeyDown={onComposerKeyDown}>
        <PageHead
          eyebrow="Work / Messages"
          title="预览消息"
          description="确认实际发送内容。最终样式可能因通道而异。"
          actions={
            <>
              <button className="btn" type="button" onClick={() => setFullPreview(false)} disabled={busy}>
                <Icon name="chevron-left" className="icon-sm" /> 返回编辑
              </button>
              <button className="btn btn-primary" type="button" onClick={send} disabled={busy || !canSend}>
                确认发送 <Icon name="send" className="icon-sm" />
              </button>
            </>
          }
        />
        {errorAlert}
        {sendNotice}
        <section className="panel">
          <div className="panel-body">
            <SendPreviewSummary
              title={title}
              format={format}
              channel={channel}
              resolution={visibleResolution}
            />
            <div className="article" dangerouslySetInnerHTML={{ __html: previewHtml }} />
          </div>
        </section>
      </div>
    );
  }

  return (
    <>
      <PageHead eyebrow="Work / Messages" title="新建消息" description="编写一次，通过多个通道触达目标。" />

      <SendChannelNotice
        isLoading={channelsQ.isLoading}
        isError={channelsQ.isError}
        error={channelsQ.error}
        onRetry={() => void channelsQ.refetch()}
        channels={channels}
        selectedName={channel}
      />

      {errorAlert}
      {sendNotice}

      <div className="grid-2" onKeyDown={onComposerKeyDown}>
        <section className="panel">
          <div className="panel-title">
            <div className="panel-title-copy">
              <h2>编辑消息</h2>
              <p>支持 Markdown、代码与纯文本，最终按通道能力渲染</p>
            </div>
          </div>
          <div className="panel-body">
            <Field label="标题" htmlFor="nm-title" hint="TITLE">
              <input id="nm-title" className="input" value={title} onChange={(e) => setTitle(e.target.value)} placeholder="消息标题" disabled={busy} />
            </Field>
            <div className="form-grid">
              <Field label="消息格式" htmlFor="nm-format" hint="FORMAT">
                <select id="nm-format" className="select" value={format} onChange={(e) => setFormat(e.target.value as RenderMode)} disabled={busy}>
                  {FORMAT_OPTIONS.map((mode) => (
                    <option key={mode} value={mode}>
                      {RENDER_MODE_LABEL[mode] ?? mode}
                    </option>
                  ))}
                </select>
              </Field>
              <Field label="发送通道" htmlFor="nm-channel" hint="CHANNEL" required>
                <ChannelSelect
                  id="nm-channel"
                  value={channel}
                  onChange={setChannel}
                  channels={channels}
                  isLoading={channelsQ.isLoading}
                  isError={channelsQ.isError}
                  disabled={busy}
                />
              </Field>
            </div>
            <Field label="接收目标" htmlFor="nm-to" hint="TO / 可选">
              <input
                id="nm-to"
                className="input"
                value={to}
                onChange={(e) => setTo(e.target.value)}
                placeholder={TARGET_PLACEHOLDER}
                aria-describedby="nm-target-scope"
                disabled={busy}
              />
            </Field>
            <div id="nm-target-scope">
              <TargetScope resolution={visibleResolution} />
              <p className="field-help">{TARGET_HELP}</p>
            </div>
            <Field label="内容" htmlFor="nm-content" hint={RENDER_MODE_LABEL[format] ?? format}>
              <textarea
                id="nm-content"
                className="textarea"
                rows={14}
                value={content}
                onChange={(e) => setContent(e.target.value)}
                placeholder={'# 部署完成\n\n**api-gateway v2.4.1** 已成功发布到生产环境。'}
                disabled={busy}
              />
            </Field>
            <div className="compose-row">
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
            <div className="form-actions">
              <span className="spacer" />
              <button className="btn" type="button" onClick={() => setFullPreview(true)} disabled={busy}>
                全屏预览
              </button>
              <button className="btn btn-primary" type="button" onClick={send} disabled={busy || !canSend}>
                {busy ? '发送中…' : (<>发送 <Icon name="send" className="icon-sm" /></>)}
              </button>
              <span className="shortcut">⌘ ↵</span>
            </div>
          </div>
        </section>

        <section className="panel">
          <div className="panel-title">
            <div className="panel-title-copy">
              <h2>实时预览</h2>
              <p>最终样式可能因通道而异</p>
            </div>
            <div className="head-tools">
              <span className="tag">{RENDER_MODE_LABEL[format] ?? format}</span>
            </div>
          </div>
          <div className="panel-body">
            <SendPreviewSummary
              title={title}
              format={format}
              channel={channel}
              resolution={visibleResolution}
            />
            <div className="article" dangerouslySetInnerHTML={{ __html: previewHtml }} />
          </div>
        </section>
      </div>
    </>
  );
}
