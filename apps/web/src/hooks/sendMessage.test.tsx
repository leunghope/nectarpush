import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReactNode } from 'react';
import { act, renderHook } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ApiError } from '@nectarpush/shared';
import { useUIStore } from '@/stores/ui';

const mocks = vi.hoisted(() => ({
  sendResult: vi.fn(),
  call: vi.fn(),
  apiGet: vi.fn(),
}));

vi.mock('@/api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/client')>();
  return {
    ...actual,
    sendResult: mocks.sendResult,
    call: mocks.call,
    api: { ...actual.api, GET: mocks.apiGet },
  };
});

import {
  DETAIL_LOOKUP_MAX_PAGES,
  DETAIL_LOOKUP_PAGE_SIZE,
  DETAIL_LOOKUP_TIMEOUT_MS,
  SendFailure,
  sendErrorMessage,
  useSendMessage,
  type SendOutcomeInfo,
} from './sendMessage';

const request = Promise.resolve() as never;

function setup() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const invalidate = vi.spyOn(qc, 'invalidateQueries').mockResolvedValue(undefined);
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={qc}>{children}</QueryClientProvider>
  );
  const hook = renderHook(() => useSendMessage(), { wrapper });
  return { qc, invalidate, hook };
}

function toastMessages(): string[] {
  return useUIStore.getState().toasts.map((t) => t.message);
}

describe('useSendMessage', () => {
  afterEach(() => vi.useRealTimers());
  beforeEach(() => {
    vi.clearAllMocks();
    useUIStore.setState({ toasts: [] });
    mocks.apiGet.mockReturnValue(Promise.resolve({}));
    mocks.call.mockResolvedValue({ items: [{ id: 42, uuid: 'uuid-1' }] });
  });

  it('reports success, resolves the numeric detail id, and invalidates messages', async () => {
    mocks.sendResult.mockResolvedValue({
      success: true,
      message: '发送成功',
      data: { uuid: 'uuid-1', status: 'success' },
    });
    const { hook, invalidate } = setup();
    let info: SendOutcomeInfo | undefined;
    await act(async () => {
      info = await hook.result.current(request);
    });
    expect(info).toMatchObject({ saved: true, status: 'success', detailId: 42, uuid: 'uuid-1' });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['messages'] });
    expect(toastMessages()).toContain('消息已发送');
  });

  it('shows the returned result before a stalled lookup and releases the form after its time limit', async () => {
    vi.useFakeTimers();
    mocks.sendResult.mockResolvedValue({ success: true, data: { uuid: 'uuid-1', status: 'success' } });
    mocks.call.mockReturnValue(new Promise(() => {}));
    const { hook } = setup();
    let pending: Promise<SendOutcomeInfo>;
    await act(async () => { pending = hook.result.current(request); });
    expect(toastMessages()).toContain('消息已发送');
    await act(async () => { await vi.advanceTimersByTimeAsync(DETAIL_LOOKUP_TIMEOUT_MS); });
    await expect(pending!).resolves.toMatchObject({ uuid: 'uuid-1', saved: true, detailId: null });
    expect(mocks.apiGet.mock.calls[0][1].signal.aborted).toBe(true);
  });

  it('keeps the partial-success wording and resolves the detail link', async () => {
    mocks.sendResult.mockResolvedValue({
      success: true,
      data: { uuid: 'uuid-1', status: 'partial' },
    });
    const { hook } = setup();
    let info: SendOutcomeInfo | undefined;
    await act(async () => {
      info = await hook.result.current(request);
    });
    expect(info).toMatchObject({ saved: true, status: 'partial', detailId: 42 });
    expect(toastMessages()).toContain('部分通道发送失败，请在消息详情中查看');
  });

  it('throws on HTTP 200 business failure while carrying the saved detail id', async () => {
    mocks.sendResult.mockResolvedValue({
      success: false,
      message: '客户端未连接',
      data: { uuid: 'uuid-1', status: 'failed' },
    });
    const { hook } = setup();
    let caught: unknown;
    await act(async () => {
      try {
        await hook.result.current(request);
      } catch (err) {
        caught = err;
      }
    });
    expect(caught).toBeInstanceOf(SendFailure);
    const failure = caught as SendFailure;
    expect(failure.message).toBe('客户端未连接');
    expect(failure.info).toMatchObject({ saved: true, status: 'failed', detailId: 42 });
    expect(toastMessages()).not.toContain('消息已发送');
  });

  it('explains unsaved results and never resolves a detail id', async () => {
    mocks.sendResult.mockResolvedValue({
      success: false,
      message: '客户端未连接',
      data: { uuid: 'unsaved', status: 'failed' },
    });
    const { hook } = setup();
    let caught: unknown;
    await act(async () => {
      try {
        await hook.result.current(request);
      } catch (err) {
        caught = err;
      }
    });
    const failure = caught as SendFailure;
    expect(failure.message).toContain('未保存记录，不会出现在消息历史中');
    expect(failure.info).toMatchObject({ saved: false, detailId: null });
    expect(mocks.call).not.toHaveBeenCalled();
  });

  it('announces async acceptance without claiming delivery success', async () => {
    mocks.sendResult.mockResolvedValue({
      success: true,
      data: { uuid: 'uuid-1', status: 'async_pending' },
    });
    const { hook } = setup();
    await act(async () => {
      await hook.result.current(request);
    });
    const messages = toastMessages();
    expect(messages.some((m) => m.includes('已提交异步发送'))).toBe(true);
    expect(messages.some((m) => m.includes('投递尚未完成'))).toBe(true);
    expect(messages).not.toContain('消息已发送');
  });

  it('appends the no-history suffix for unsaved success', async () => {
    mocks.sendResult.mockResolvedValue({
      success: true,
      data: { uuid: 'unsaved', status: 'success' },
    });
    const { hook } = setup();
    let info: SendOutcomeInfo | undefined;
    await act(async () => {
      info = await hook.result.current(request);
    });
    expect(info).toMatchObject({ saved: false, detailId: null });
    expect(toastMessages().some((m) => m.includes('未保存记录，不会出现在消息历史中'))).toBe(true);
  });

  it('finds a saved record that is not on the first lookup page', async () => {
    mocks.sendResult.mockResolvedValue({
      success: true,
      data: { uuid: 'uuid-1', status: 'success' },
    });
    mocks.call
      .mockResolvedValueOnce({
        items: [{ id: 1, uuid: 'other' }],
        page: { page: 1, page_size: DETAIL_LOOKUP_PAGE_SIZE, total: 150, total_pages: 2 },
      })
      .mockResolvedValueOnce({
        items: [{ id: 77, uuid: 'uuid-1' }],
        page: { page: 2, page_size: DETAIL_LOOKUP_PAGE_SIZE, total: 150, total_pages: 2 },
      });
    const { hook } = setup();
    let info: SendOutcomeInfo | undefined;
    await act(async () => {
      info = await hook.result.current(request);
    });
    expect(info).toMatchObject({ saved: true, detailId: 77 });
    expect(mocks.call).toHaveBeenCalledTimes(2);
    expect(mocks.apiGet).toHaveBeenNthCalledWith(1, '/api/messages', {
      signal: expect.any(AbortSignal),
      params: { query: { page: 1, page_size: DETAIL_LOOKUP_PAGE_SIZE } },
    });
    expect(mocks.apiGet).toHaveBeenNthCalledWith(2, '/api/messages', {
      signal: expect.any(AbortSignal),
      params: { query: { page: 2, page_size: DETAIL_LOOKUP_PAGE_SIZE } },
    });
  });

  it('stops lookup after the bounded page count when the record is not found', async () => {
    mocks.sendResult.mockResolvedValue({
      success: true,
      data: { uuid: 'uuid-missing', status: 'success' },
    });
    mocks.call.mockResolvedValue({
      items: [{ id: 1, uuid: 'other' }],
      page: { page: 1, page_size: DETAIL_LOOKUP_PAGE_SIZE, total: 500, total_pages: 5 },
    });
    const { hook } = setup();
    let info: SendOutcomeInfo | undefined;
    await act(async () => {
      info = await hook.result.current(request);
    });
    expect(info).toMatchObject({ saved: true, detailId: null });
    expect(mocks.call).toHaveBeenCalledTimes(DETAIL_LOOKUP_MAX_PAGES);
  });

  it('keeps the send result when the tracking lookup request fails', async () => {
    mocks.sendResult.mockResolvedValue({
      success: true,
      data: { uuid: 'uuid-1', status: 'success' },
    });
    mocks.call.mockRejectedValue(new Error('lookup failed'));
    const { hook } = setup();
    let info: SendOutcomeInfo | undefined;
    await act(async () => {
      info = await hook.result.current(request);
    });
    expect(info).toMatchObject({ saved: true, status: 'success', detailId: null, uuid: 'uuid-1' });
    expect(toastMessages()).toContain('消息已发送');
  });

  it('carries saved failure info even when the tracking lookup fails', async () => {
    mocks.sendResult.mockResolvedValue({
      success: false,
      message: '客户端未连接',
      data: { uuid: 'uuid-1', status: 'failed' },
    });
    mocks.call.mockRejectedValue(new Error('lookup failed'));
    const { hook } = setup();
    let caught: unknown;
    await act(async () => {
      try {
        await hook.result.current(request);
      } catch (err) {
        caught = err;
      }
    });
    expect(caught).toBeInstanceOf(SendFailure);
    const failure = caught as SendFailure;
    expect(failure.message).toBe('客户端未连接');
    expect(failure.info).toMatchObject({ saved: true, status: 'failed', detailId: null, uuid: 'uuid-1' });
  });

  it('reports unsaved partial success without saved-record wording', async () => {
    mocks.sendResult.mockResolvedValue({
      success: true,
      data: { uuid: 'unsaved', status: 'partial' },
    });
    const { hook } = setup();
    let info: SendOutcomeInfo | undefined;
    await act(async () => {
      info = await hook.result.current(request);
    });
    expect(info).toMatchObject({ saved: false, status: 'partial', detailId: null });
    expect(mocks.call).not.toHaveBeenCalled();
    const messages = toastMessages();
    expect(messages.some((m) => m.includes('部分通道发送失败'))).toBe(true);
    expect(messages.some((m) => m.includes('未保存记录，不会出现在消息历史中'))).toBe(true);
    expect(messages.some((m) => m.includes('消息已保存'))).toBe(false);
  });

  it('maps ASYNC_NOT_ALLOWED to actionable guidance', () => {
    const text = sendErrorMessage(
      new ApiError('异步发送消息需要用户具备消息持久化的权限', 'ASYNC_NOT_ALLOWED', 422),
    );
    expect(text).toContain('同步投递');
    expect(text).toContain('联系管理员');
    expect(sendErrorMessage(new Error('客户端未连接'))).toBe('客户端未连接');
  });
});
