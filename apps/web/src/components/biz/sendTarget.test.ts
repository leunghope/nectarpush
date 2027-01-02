import { describe, expect, it } from 'vitest';
import { isEmailRecipient, resolveSendTarget, type SendTargetChannel } from './sendTarget';

const channels: SendTargetChannel[] = [
  { id: 1, name: 'alpha', type: 'none', enabled: true },
  { id: 2, name: 'beta', type: 'none', enabled: true },
  { id: 3, name: 'off', type: 'none', enabled: false },
  { id: 4, name: 'group', type: 'group', enabled: true, config: { other: '1,2' } },
  { id: 5, name: 'mail', type: 'email', enabled: true, config: { account_id: 'me@example.com' } },
  { id: 6, name: 'empty-group', type: 'group', enabled: true, config: {} },
  { id: 7, name: 'stale-group', type: 'group', enabled: true, config: { other: '1,999' } },
];

describe('resolveSendTarget', () => {
  it('sends to the selected channel when target is empty', () => {
    const result = resolveSendTarget({ channel: 'alpha', to: '', channels });
    expect(result.ok).toBe(true);
    expect(result.mode).toBe('channel');
    expect(result.targets.map((c) => c.name)).toEqual(['alpha']);
    expect(result.deliveryCount).toBe(1);
    expect(result.summary).toContain('仅发送到所选通道「alpha」');
  });

  it('sends to a|b in order', () => {
    const result = resolveSendTarget({ channel: 'alpha', to: 'beta|alpha', channels });
    expect(result.ok).toBe(true);
    expect(result.mode).toBe('channels');
    expect(result.targets.map((c) => c.name)).toEqual(['beta', 'alpha']);
    expect(result.summary).toContain('beta、alpha');
    expect(result.warnings).toEqual([]);
  });

  it('broadcasts @all to enabled channels only and notes disabled ones', () => {
    const result = resolveSendTarget({ channel: 'alpha', to: '@all', channels });
    expect(result.ok).toBe(true);
    expect(result.mode).toBe('all');
    expect(result.targets.map((c) => c.name)).toEqual(['alpha', 'beta', 'group', 'mail', 'empty-group', 'stale-group']);
    expect(result.summary).toContain('全部启用通道（6 个）');
    expect(result.summary).toContain('已停用通道不参与：off');
    expect(result.warnings.some((w) => w.includes('重复投递'))).toBe(true);
  });

  it('warns about duplicate selector entries without deduplicating', () => {
    const result = resolveSendTarget({ channel: 'alpha', to: 'alpha|alpha', channels });
    expect(result.ok).toBe(true);
    expect(result.targets).toHaveLength(2);
    expect(result.deliveryCount).toBe(2);
    expect(result.warnings.join('\n')).toContain('会被重复投递 2 次');
    expect(result.warnings.join('\n')).toContain('服务端不会去重');
  });

  it('warns when a group and one of its children are both selected', () => {
    const result = resolveSendTarget({ channel: 'alpha', to: 'group|alpha', channels });
    expect(result.ok).toBe(true);
    expect(result.warnings.join('\n')).toContain('「alpha」会被重复投递 2 次');
    expect(result.warnings.join('\n')).toContain('群组「group」');
  });

  it('expands group delivery count and warns about missing/empty children', () => {
    const result = resolveSendTarget({ channel: 'group', to: '', channels });
    expect(result.ok).toBe(true);
    expect(result.deliveryCount).toBe(2);
    expect(result.summary).toContain('群组会扇出到其 2 个子通道');
    const empty = resolveSendTarget({ channel: 'empty-group', to: '', channels });
    expect(empty.warnings.join('\n')).toContain('未配置子通道');
    const stale = resolveSendTarget({ channel: 'stale-group', to: '', channels });
    expect(stale.warnings.join('\n')).toContain('已删除的子通道（#999）');
  });

  it('rejects unknown or disabled selector targets', () => {
    const unknown = resolveSendTarget({ channel: 'alpha', to: 'alpha|nope', channels });
    expect(unknown.ok).toBe(false);
    expect(unknown.errors.join('\n')).toContain('不存在的通道「nope」');
    const disabled = resolveSendTarget({ channel: 'alpha', to: 'off', channels });
    expect(disabled.ok).toBe(false);
    expect(disabled.errors.join('\n')).toContain('已停用');
  });

  it('rejects an invalid selected channel', () => {
    expect(resolveSendTarget({ channel: 'gone', to: '', channels }).errors.join()).toContain('不存在或已失效');
    expect(resolveSendTarget({ channel: 'off', to: '', channels }).errors.join()).toContain('已停用');
    expect(resolveSendTarget({ channel: '', to: '', channels }).errors.join()).toContain('请选择推送通道');
  });

  it.each(['none', 'email'])('resolves an email-shaped %s channel name when the selected channel is non-email', (type) => {
    const target = { id: 8, name: 'other@example.com', type, enabled: true };
    const result = resolveSendTarget({
      channel: 'alpha',
      to: ' other@example.com ',
      channels: [...channels, target],
      allowEmailToOthers: false,
    });
    expect(result.ok).toBe(true);
    expect(result.mode).toBe('channels');
    expect(result.targets).toEqual([target]);
    expect(result.deliveryCount).toBe(1);
    expect(result.recipient).toBeUndefined();
    expect(result.errors).toEqual([]);
    expect(result.warnings).toEqual([]);
  });

  it('rejects missing or disabled email-shaped channel names when the selected channel is non-email', () => {
    const missing = resolveSendTarget({ channel: 'alpha', to: 'other@example.com', channels });
    expect(missing.ok).toBe(false);
    expect(missing.errors).toEqual(['目标中包含不存在的通道「other@example.com」']);

    const disabled = resolveSendTarget({
      channel: 'alpha',
      to: 'other@example.com',
      channels: [...channels, { id: 8, name: 'other@example.com', type: 'none', enabled: false }],
    });
    expect(disabled.ok).toBe(false);
    expect(disabled.errors).toEqual(['目标中的通道「other@example.com」已停用，请先启用或从目标中移除']);
  });

  it('prioritizes recipient override on the selected email channel even when a matching channel is disabled', () => {
    const result = resolveSendTarget({
      channel: 'mail',
      to: 'me@example.com',
      channels: [...channels, { id: 8, name: 'me@example.com', type: 'none', enabled: false }],
      allowEmailToOthers: false,
    });
    expect(result.ok).toBe(true);
    expect(result.mode).toBe('recipient');
    expect(result.recipient).toBe('me@example.com');
    expect(result.targets).toEqual([]);
    expect(result.deliveryCount).toBe(1);
    expect(result.errors).toEqual([]);
    expect(result.warnings).toEqual([]);
  });

  it('handles email recipient override rules', () => {
    expect(isEmailRecipient('a@b.com')).toBe(true);
    expect(isEmailRecipient('@all')).toBe(false);

    const bound = resolveSendTarget({ channel: 'mail', to: 'me@example.com', channels });
    expect(bound.ok).toBe(true);
    expect(bound.mode).toBe('recipient');
    expect(bound.summary).toContain('绑定邮箱 me@example.com');
    expect(bound.warnings).toEqual([]);

    const denied = resolveSendTarget({
      channel: 'mail',
      to: 'other@example.com',
      channels,
      allowEmailToOthers: false,
    });
    expect(denied.ok).toBe(false);
    expect(denied.errors.join()).toContain('没有向他人邮箱发送邮件的权限');

    const allowed = resolveSendTarget({
      channel: 'mail',
      to: 'other@example.com',
      channels,
      allowEmailToOthers: true,
    });
    expect(allowed.ok).toBe(true);
    expect(allowed.warnings.join()).toContain('频率限制');
  });

  it('rejects malformed or overlong targets', () => {
    expect(resolveSendTarget({ channel: 'alpha', to: '|', channels }).errors.join()).toContain('目标格式无效');
    expect(resolveSendTarget({ channel: 'alpha', to: 'x'.repeat(257), channels }).errors.join()).toContain('256');
  });
});
