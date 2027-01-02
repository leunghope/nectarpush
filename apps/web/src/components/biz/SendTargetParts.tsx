import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import type { Channel, ChannelListData, RenderMode } from '@nectarpush/shared';
import { api, call } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { RENDER_MODE_LABEL } from '@/lib/format';
import { Alert } from '@/components/ui/Feedback';
import type { SendTargetResolution } from './sendTarget';

export const TARGET_PLACEHOLDER = '留空=所选通道 · a|b=多个通道 · @all=全部启用';

export const TARGET_HELP =
  '目标留空时只发送到所选通道；a|b 按顺序发送到指定通道；@all 广播到全部启用通道。选择邮件通道并填写邮箱地址时，该地址作为收件人；发往与绑定邮箱不同的地址需要「向他人发送邮件」权限并受频率限制。';

/** Console send channel list (full rows, so group child ids in config are available). */
export function useSendChannels() {
  const query = useQuery({
    queryKey: ['channels', 'send-options'],
    queryFn: () => call<ChannelListData>(api.GET('/api/channels')),
  });
  const channels: Channel[] = query.data?.items ?? [];
  return { ...query, channels };
}

export function ChannelSelect({
  id,
  value,
  onChange,
  channels,
  isLoading,
  isError,
  disabled = false,
}: {
  id: string;
  value: string;
  onChange: (value: string) => void;
  channels: Channel[];
  isLoading: boolean;
  isError: boolean;
  disabled?: boolean;
}) {
  const unavailable = isLoading || isError || channels.length === 0;
  return (
    <select
      id={id}
      className="select"
      value={value}
      onChange={(e) => onChange(e.target.value)}
      disabled={disabled || unavailable}
      aria-required="true"
    >
      {isLoading && <option value="">正在加载通道…</option>}
      {!isLoading && isError && <option value="">通道加载失败</option>}
      {!isLoading && !isError && channels.length === 0 && <option value="">暂无可用通道</option>}
      {!isLoading && !isError && channels.length > 0 && !value && (
        <option value="" disabled>
          请选择通道
        </option>
      )}
      {value && !channels.some((c) => c.name === value) && (
        <option value={value} disabled>
          已失效：{value}
        </option>
      )}
      {channels.map((c) => (
        <option key={c.id} value={c.name} disabled={!c.enabled}>
          {c.name}
          {c.type ? ` · ${c.type}` : ''}
          {c.enabled ? '' : '（已停用）'}
        </option>
      ))}
    </select>
  );
}

/** Loading / failure / empty / all-disabled / invalid-selection states for channel picking. */
export function SendChannelNotice({
  isLoading,
  isError,
  error,
  onRetry,
  channels,
  selectedName,
}: {
  isLoading: boolean;
  isError: boolean;
  error: unknown;
  onRetry: () => void;
  channels: Channel[];
  selectedName: string;
}) {
  if (isLoading) return null;
  if (isError) {
    return (
      <Alert
        tone="error"
        actions={
          <button type="button" className="btn btn-sm" onClick={onRetry}>
            重试
          </button>
        }
      >
        通道列表加载失败：{errMessage(error)}。请重试后再发送。
      </Alert>
    );
  }
  if (channels.length === 0) {
    return (
      <Alert tone="warning" actions={<Link className="btn btn-sm" to="/channels/new">创建通道</Link>}>
        还没有可用通道，请先创建一个通道再发送消息。
      </Alert>
    );
  }
  if (channels.every((c) => !c.enabled)) {
    return (
      <Alert tone="warning" actions={<Link className="btn btn-sm" to="/channels">前往通道管理</Link>}>
        全部通道均已停用，请先启用至少一个通道后再发送。
      </Alert>
    );
  }
  if (!selectedName) return null;
  const selected = channels.find((c) => c.name === selectedName);
  if (!selected) {
    return (
      <Alert tone="warning" actions={<Link className="btn btn-sm" to="/channels">前往通道管理</Link>}>
        已选通道「{selectedName}」不存在或已失效，请重新选择可用通道。
      </Alert>
    );
  }
  if (!selected.enabled) {
    return (
      <Alert tone="warning" actions={<Link className="btn btn-sm" to="/channels">前往通道管理</Link>}>
        已选通道「{selected.name}」已停用，请重新选择可用通道或前往通道管理启用。
      </Alert>
    );
  }
  return null;
}

/** Actual delivery scope + blocking errors + non-blocking risk warnings. */
export function TargetScope({
  resolution,
  id,
}: {
  resolution: SendTargetResolution | null;
  id?: string;
}) {
  if (!resolution) return null;
  return (
    <div id={id} className="stack-sm" style={{ marginTop: 6 }} aria-live="polite">
      {resolution.ok && resolution.summary && (
        <p className="field-help" style={{ marginTop: 0 }}>
          <strong>投递范围：</strong>
          {resolution.summary}
        </p>
      )}
      {resolution.errors.length > 0 && (
        <div role="alert">
          {resolution.errors.map((message, index) => (
            <p key={`e-${index}`} className="error-text">
              {message}
            </p>
          ))}
        </div>
      )}
      {resolution.warnings.map((message, index) => (
        <p key={`w-${index}`} className="field-help" style={{ color: 'var(--warning)' }}>
          {message}
        </p>
      ))}
    </div>
  );
}

/** Preview summary shared by both send entries (title / format / channel / target). */
export function SendPreviewSummary({
  title,
  format,
  channel,
  resolution,
}: {
  title: string;
  format: RenderMode;
  channel: string;
  resolution: SendTargetResolution | null;
}) {
  return (
    <div style={{ marginBottom: 16 }}>
      <dl className="kv">
        <div>
          <dt>标题</dt>
          <dd>{title.trim() || '（无标题）'}</dd>
        </div>
        <div>
          <dt>格式</dt>
          <dd>{RENDER_MODE_LABEL[format] ?? format}</dd>
        </div>
        <div>
          <dt>通道</dt>
          <dd className="mono">{channel || '—'}</dd>
        </div>
        <div>
          <dt>目标</dt>
          <dd>{resolution?.ok ? resolution.summary : '—'}</dd>
        </div>
      </dl>
      {resolution && !resolution.ok && resolution.errors.length > 0 && (
        <div role="alert" style={{ marginTop: 10 }}>
          {resolution.errors.map((message, index) => (
            <p key={index} className="error-text">
              {message}
            </p>
          ))}
        </div>
      )}
      {resolution && resolution.warnings.length > 0 && (
        <div style={{ marginTop: 10 }}>
          {resolution.warnings.map((message, index) => (
            <p key={index} className="field-help" style={{ color: 'var(--warning)' }}>
              {message}
            </p>
          ))}
        </div>
      )}
    </div>
  );
}
