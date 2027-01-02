import type { MessageDelivery, MessageDetail, RenderMode } from '@nectarpush/shared';
import { isEmailRecipient } from '@/components/biz/sendTarget';

export type MessageEditForm = {
  title: string;
  description: string;
  content: string;
  url: string;
  render_mode: RenderMode;
};

export type MessagePatch = {
  title?: string;
  description?: string;
  content?: string;
  url?: string;
  render_mode?: RenderMode;
};

export function initialEditForm(msg: MessageDetail): MessageEditForm {
  return {
    title: msg.title ?? '',
    description: msg.description ?? '',
    content: msg.content ?? '',
    url: msg.url ?? '',
    render_mode: msg.render_mode,
  };
}

/**
 * Build a PATCH body that distinguishes "unchanged" (omit) from "cleared"
 * (explicit empty string). The contract accepts "" for title/description/content
 * but rejects "" for url (z.string().url()), so clearing a URL is blocked with
 * a field error instead of pretending to save.
 */
export function buildMessagePatch(
  msg: MessageDetail,
  form: MessageEditForm,
): { patch: MessagePatch; errors: { url?: string; form?: string } } {
  const patch: MessagePatch = {};
  const errors: { url?: string; form?: string } = {};
  if (form.title !== (msg.title ?? '')) patch.title = form.title;
  if (form.description !== (msg.description ?? '')) patch.description = form.description;
  if (form.content !== (msg.content ?? '')) patch.content = form.content;
  if (form.render_mode !== msg.render_mode) patch.render_mode = form.render_mode;

  const originalUrl = msg.url ?? '';
  if (form.url !== originalUrl) {
    if (form.url.trim() === '') {
      errors.url = '跳转链接不支持清空：服务端校验不接受空 URL，请保留原值。';
    } else {
      patch.url = form.url;
    }
  }
  return { patch, errors };
}

export type RetryAnalysis = {
  failedDeliveries: MessageDelivery[];
  retryableFailed: MessageDelivery[];
  deletedFailed: MessageDelivery[];
  emailTarget: boolean;
  canRetry: boolean;
  notice: string | null;
  mixedDeletedNotice: string | null;
};

/** Explain retry eligibility before the user acts (mirrors messages/retry.go). */
export function analyzeMessageRetry(msg: MessageDetail): RetryAnalysis {
  const failedDeliveries = msg.deliveries.filter((d) => d.status === 'failed');
  const retryableFailed = failedDeliveries.filter((d) => d.channel_id !== null);
  const deletedFailed = failedDeliveries.filter((d) => d.channel_id === null);
  const emailTarget = msg.channel_type === 'email' && !!msg.to && msg.to !== msg.channel_name;
  const failedStatus = msg.status === 'partial' || msg.status === 'failed';

  let notice: string | null = null;
  if (emailTarget && (failedDeliveries.length > 0 || failedStatus)) {
    notice = isEmailRecipient(msg.to ?? '')
      ? '该消息发往指定邮箱，不支持原位重试；请使用「重新发送」（会创建新消息记录并再次通知该收件地址）。'
      : '该邮件消息的目标不是单一通道，不支持原位重试；请使用「重新发送」。';
  } else if (failedDeliveries.length === 0 && failedStatus) {
    notice = '该消息没有可重试的失败投递明细（可能为旧版本发送的汇总记录），无法单独重试失败项。';
  } else if (deletedFailed.length > 0 && retryableFailed.length === 0) {
    notice = `失败的投递项所属通道已删除（${deletedFailed
      .map((d) => d.channel_name)
      .join('、')}），无法原位重试；可重新发送或重建通道后再发送。`;
  }

  const mixedDeletedNotice =
    !emailTarget && deletedFailed.length > 0 && retryableFailed.length > 0
      ? `其中 ${deletedFailed.length} 个失败项的通道已删除（${deletedFailed
          .map((d) => d.channel_name)
          .join('、')}），重试不会恢复它们。`
      : null;

  return {
    failedDeliveries,
    retryableFailed,
    deletedFailed,
    emailTarget,
    canRetry: !emailTarget && retryableFailed.length > 0,
    notice,
    mixedDeletedNotice,
  };
}
