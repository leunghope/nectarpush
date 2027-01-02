import { describe, expect, it } from 'vitest';
import type { MessageDetail } from '@nectarpush/shared';
import { analyzeMessageRetry, buildMessagePatch, initialEditForm } from './messageDetail';

function detail(overrides: Partial<MessageDetail> = {}): MessageDetail {
  return {
    id: 101,
    uuid: '9f8b2a1c7d6e4f0a3b2c1d0e9f8a7b6c',
    title: '标题',
    description: '描述',
    content: '正文',
    url: 'https://example.com/a',
    channel_name: 'alpha',
    channel_type: 'none',
    to: null,
    render_mode: 'markdown',
    status: 'failed',
    created_at: '2026-12-31T05:00:00.000Z',
    deliveries: [],
    ...overrides,
  };
}

describe('message detail editing helpers', () => {
  it('omits unchanged fields', () => {
    const msg = detail();
    const { patch, errors } = buildMessagePatch(msg, initialEditForm(msg));
    expect(patch).toEqual({});
    expect(errors).toEqual({});
  });

  it('sends explicit empty strings for clearable fields', () => {
    const msg = detail();
    const { patch, errors } = buildMessagePatch(msg, {
      ...initialEditForm(msg),
      title: '',
      description: '',
      content: '',
    });
    expect(patch).toEqual({ title: '', description: '', content: '' });
    expect(errors).toEqual({});
  });

  it('refuses to clear a url instead of pretending to save', () => {
    const msg = detail();
    const { patch, errors } = buildMessagePatch(msg, { ...initialEditForm(msg), url: '   ' });
    expect(errors.url).toContain('不支持清空');
    expect(patch.url).toBeUndefined();
  });

  it('includes a changed url or render mode', () => {
    const msg = detail();
    const { patch } = buildMessagePatch(msg, {
      ...initialEditForm(msg),
      url: 'https://example.com/b',
      render_mode: 'raw',
    });
    expect(patch).toEqual({ url: 'https://example.com/b', render_mode: 'raw' });
  });
});

describe('analyzeMessageRetry', () => {
  it('offers in-place retry when failed rows still have channels', () => {
    const msg = detail({
      status: 'partial',
      deliveries: [
        { id: 1, channel_id: 1, channel_name: 'alpha', status: 'success', created_at: 't' },
        { id: 2, channel_id: 2, channel_name: 'beta', status: 'failed', error: 'boom', created_at: 't' },
      ],
    });
    const result = analyzeMessageRetry(msg);
    expect(result.canRetry).toBe(true);
    expect(result.retryableFailed).toHaveLength(1);
    expect(result.notice).toBeNull();
    expect(result.mixedDeletedNotice).toBeNull();
  });

  it('explains why a specified email recipient cannot be retried in place', () => {
    const msg = detail({
      channel_name: 'mail',
      channel_type: 'email',
      to: 'other@example.com',
      status: 'failed',
      deliveries: [{ id: 1, channel_id: 5, channel_name: 'mail', status: 'failed', error: 'x', created_at: 't' }],
    });
    const result = analyzeMessageRetry(msg);
    expect(result.emailTarget).toBe(true);
    expect(result.canRetry).toBe(false);
    expect(result.notice).toContain('指定邮箱');
    expect(result.notice).toContain('重新发送');
  });

  it('explains a non-single email target such as @all', () => {
    const msg = detail({
      channel_name: 'mail',
      channel_type: 'email',
      to: '@all',
      status: 'partial',
      deliveries: [{ id: 1, channel_id: 5, channel_name: 'mail', status: 'failed', error: 'x', created_at: 't' }],
    });
    const result = analyzeMessageRetry(msg);
    expect(result.emailTarget).toBe(true);
    expect(result.canRetry).toBe(false);
    expect(result.notice).toContain('不是单一通道');
  });

  it('explains deleted channels and distinguishes mixed failed rows', () => {
    const deletedOnly = detail({
      status: 'failed',
      deliveries: [{ id: 1, channel_id: null, channel_name: '已删除通道 #9', status: 'failed', created_at: 't' }],
    });
    const only = analyzeMessageRetry(deletedOnly);
    expect(only.canRetry).toBe(false);
    expect(only.notice).toContain('已删除');
    expect(only.notice).toContain('重新发送');

    const mixed = detail({
      status: 'partial',
      deliveries: [
        { id: 1, channel_id: null, channel_name: '已删除通道 #9', status: 'failed', created_at: 't' },
        { id: 2, channel_id: 2, channel_name: 'beta', status: 'failed', created_at: 't' },
      ],
    });
    const mixedResult = analyzeMessageRetry(mixed);
    expect(mixedResult.canRetry).toBe(true);
    expect(mixedResult.mixedDeletedNotice).toContain('1 个失败项');
  });

  it('explains legacy summaries with no failed delivery rows', () => {
    const msg = detail({ status: 'partial', deliveries: [] });
    const result = analyzeMessageRetry(msg);
    expect(result.canRetry).toBe(false);
    expect(result.notice).toContain('没有可重试的失败投递明细');
  });

  it('does not show retry explanations for a successful message', () => {
    const emailSuccess = detail({
      channel_name: 'mail',
      channel_type: 'email',
      to: 'other@example.com',
      status: 'success',
      deliveries: [{ id: 1, channel_id: 5, channel_name: 'mail', status: 'success', created_at: 't' }],
    });
    const result = analyzeMessageRetry(emailSuccess);
    expect(result.notice).toBeNull();
    expect(result.canRetry).toBe(false);
  });
});
