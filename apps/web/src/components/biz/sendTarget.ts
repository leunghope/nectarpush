/**
 * Shared console send-target logic. Mirrors the server-side resolution in
 * apps/api-go/internal/modules/push (ResolveTargets / SendSelected) without
 * changing it:
 *
 * - empty `to`  -> only the selected channel
 * - `@all`      -> every enabled channel (disabled ones are excluded)
 * - `a|b`       -> those channels in order; the server does not de-duplicate
 * - email in `to` on an email channel -> recipient override (permission/rate rules)
 */

export type SendTargetChannel = {
  id: number;
  name: string;
  type: string;
  enabled: boolean;
  config?: Record<string, string> | null;
};

export type SendTargetMode = 'channel' | 'channels' | 'all' | 'recipient' | 'invalid';

export type SendTargetResolution = {
  ok: boolean;
  mode: SendTargetMode;
  targets: SendTargetChannel[];
  deliveryCount: number;
  recipient?: string;
  summary: string;
  errors: string[];
  warnings: string[];
};

/** Same shape as the server's emailRecipientPattern (push.go). */
export const EMAIL_RECIPIENT_PATTERN = /^[^@\s]+@[^@\s]+\.[^@\s]+$/;

export function isEmailRecipient(value: string): boolean {
  return EMAIL_RECIPIENT_PATTERN.test(value.trim());
}

/** `config.other` is a comma-separated list of child channel ids (deduped). */
export function groupChildIds(channel: SendTargetChannel): number[] {
  if (channel.type !== 'group') return [];
  const raw = channel.config?.other;
  if (!raw || !raw.trim()) return [];
  const seen = new Set<number>();
  const ids: number[] = [];
  for (const part of raw.split(',')) {
    const text = part.trim();
    if (!text) continue;
    const id = Number(text);
    if (!Number.isInteger(id) || id <= 0 || seen.has(id)) continue;
    seen.add(id);
    ids.push(id);
  }
  return ids;
}

function channelDeliveryCount(channel: SendTargetChannel): number {
  if (channel.type !== 'group') return 1;
  const ids = groupChildIds(channel);
  return ids.length > 0 ? ids.length : 1;
}

function groupWarnings(targets: SendTargetChannel[], channels: SendTargetChannel[]): string[] {
  const warnings: string[] = [];
  for (const target of targets) {
    if (target.type !== 'group') continue;
    const ids = groupChildIds(target);
    if (ids.length === 0) {
      warnings.push(`群组「${target.name}」未配置子通道，发送将失败`);
      continue;
    }
    const missing = ids.filter((id) => !channels.some((c) => c.id === id));
    if (missing.length > 0) {
      warnings.push(
        `群组「${target.name}」包含已删除的子通道（${missing.map((id) => `#${id}`).join('、')}），发送时这些子项会失败`,
      );
    }
    const disabledChildren = ids
      .map((id) => channels.find((c) => c.id === id))
      .filter((c): c is SendTargetChannel => !!c && !c.enabled);
    if (disabledChildren.length > 0) {
      warnings.push(
        `群组「${target.name}」的子通道 ${disabledChildren.map((c) => `「${c.name}」`).join('、')} 已停用，发送时这些子项会失败`,
      );
    }
  }
  return warnings;
}

/**
 * Detect repeated delivery: the server fans out duplicates (a|a, or a group
 * plus one of its children) and does not de-duplicate.
 */
function overlapWarnings(targets: SendTargetChannel[], channels: SendTargetChannel[]): string[] {
  const occurrences = new Map<string, string[]>();
  const add = (label: string, source: string) => {
    const list = occurrences.get(label) ?? [];
    list.push(source);
    occurrences.set(label, list);
  };
  for (const target of targets) {
    if (target.type === 'group') {
      const ids = groupChildIds(target);
      if (ids.length === 0) {
        add(target.name, `群组「${target.name}」`);
        continue;
      }
      for (const id of ids) {
        const child = channels.find((c) => c.id === id);
        add(child ? child.name : `已删除通道 #${id}`, `群组「${target.name}」`);
      }
    } else {
      add(target.name, `通道「${target.name}」`);
    }
  }
  const warnings: string[] = [];
  for (const [label, sources] of occurrences) {
    if (sources.length > 1) {
      warnings.push(`「${label}」会被重复投递 ${sources.length} 次（${sources.join('、')}）；服务端不会去重`);
    }
  }
  return warnings;
}

export function resolveSendTarget(input: {
  channel: string;
  to: string;
  channels: SendTargetChannel[];
  allowEmailToOthers?: boolean | null;
  boundEmail?: string | null;
}): SendTargetResolution {
  const channelName = input.channel.trim();
  const to = input.to.trim();
  const { channels } = input;
  const errors: string[] = [];
  const warnings: string[] = [];

  const invalid = (mode: SendTargetMode = 'invalid'): SendTargetResolution => ({
    ok: false,
    mode,
    targets: [],
    deliveryCount: 0,
    summary: '',
    errors,
    warnings,
  });

  const selected = channels.find((c) => c.name === channelName);
  if (!channelName) errors.push('请选择推送通道');
  else if (!selected) errors.push(`已选通道「${channelName}」不存在或已失效，请重新选择可用通道`);
  else if (!selected.enabled) errors.push(`已选通道「${selected.name}」已停用，请重新选择可用通道或前往通道管理启用`);
  if (errors.length > 0 || !selected) return invalid();

  if (to.length > 256) {
    errors.push('目标长度不能超过 256 个字符');
    return invalid();
  }

  if (!to) {
    const ids = groupChildIds(selected);
    if (selected.type === 'group') warnings.push(...groupWarnings([selected], channels));
    return {
      ok: true,
      mode: 'channel',
      targets: [selected],
      deliveryCount: channelDeliveryCount(selected),
      summary:
        selected.type === 'group'
          ? `仅发送到所选群组通道「${selected.name}」（群组会扇出到其 ${ids.length} 个子通道）`
          : `仅发送到所选通道「${selected.name}」`,
      errors,
      warnings,
    };
  }

  if (to === '@all') {
    const enabled = channels.filter((c) => c.enabled);
    if (enabled.length === 0) {
      errors.push('没有启用的通道，无法广播到 @all');
      return invalid();
    }
    const disabled = channels.filter((c) => !c.enabled);
    const deliveryCount = enabled.reduce((sum, c) => sum + channelDeliveryCount(c), 0);
    warnings.push(...overlapWarnings(enabled, channels), ...groupWarnings(enabled, channels));
    const summary = `广播到全部启用通道（${enabled.length} 个）：${enabled.map((c) => c.name).join('、')}${
      disabled.length > 0 ? `；已停用通道不参与：${disabled.map((c) => c.name).join('、')}` : ''
    }`;
    return {
      ok: true,
      mode: 'all',
      targets: enabled,
      deliveryCount,
      summary,
      errors,
      warnings,
    };
  }

  if (selected.type === 'email' && isEmailRecipient(to)) {
    const rawBound = selected.config?.account_id?.trim();
    const bound = rawBound && rawBound !== '******' ? rawBound : input.boundEmail?.trim() ?? '';
    const isOthers = !bound || to !== bound;
    if (isOthers && input.allowEmailToOthers === false) {
      errors.push(
        `当前账号没有向他人邮箱发送邮件的权限，无法发送到 ${to}；请改用绑定邮箱${
          bound ? `（${bound}）` : ''
        }或联系管理员开启「向他人发送邮件」权限`,
      );
      return invalid();
    }
    if (isOthers) {
      warnings.push('发往与通道绑定邮箱不同的地址需要「向他人发送邮件」权限，并受频率限制（每 3 分钟最多 10 次）');
    }
    return {
      ok: true,
      mode: 'recipient',
      targets: [],
      deliveryCount: 1,
      recipient: to,
      summary: isOthers
        ? `作为邮件收件人发送到 ${to}（经由邮件通道「${selected.name}」）`
        : `发送到绑定邮箱 ${to}（经由邮件通道「${selected.name}」）`,
      errors,
      warnings,
    };
  }

  const names = to
    .split('|')
    .map((part) => part.trim())
    .filter(Boolean);
  if (names.length === 0) {
    errors.push('目标格式无效：请填写通道名、a|b 或 @all');
    return invalid();
  }
  const targets: SendTargetChannel[] = [];
  for (const name of names) {
    const match = channels.find((c) => c.name === name);
    if (!match) errors.push(`目标中包含不存在的通道「${name}」`);
    else if (!match.enabled) errors.push(`目标中的通道「${name}」已停用，请先启用或从目标中移除`);
    else targets.push(match);
  }
  if (errors.length > 0) return invalid();

  warnings.push(...overlapWarnings(targets, channels), ...groupWarnings(targets, channels));
  const deliveryCount = targets.reduce((sum, c) => sum + channelDeliveryCount(c), 0);
  const summary = `按目标选择器发送到 ${targets.length} 个通道：${targets.map((c) => c.name).join('、')}${
    deliveryCount !== targets.length ? `（展开群组后共 ${deliveryCount} 个投递目标）` : ''
  }`;
  return {
    ok: true,
    mode: 'channels',
    targets,
    deliveryCount,
    summary,
    errors,
    warnings,
  };
}
