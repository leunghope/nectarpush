import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router-dom';
import type { MessageStatus } from '@nectarpush/shared';
import { useUIStore } from '@/stores/ui';
import { SseProvider } from '@/components/layout/SseProvider';
import { ToastStack } from '@/components/ui/Toast';
import { WorkbenchPage } from '@/pages/WorkbenchPage';

const mocks = vi.hoisted(() => ({
  apiGet: vi.fn(),
  apiPost: vi.fn(),
}));

vi.mock('@/api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/client')>();
  return {
    ...actual,
    // Real `call` / `sendResult` run over mocked transport promises.
    api: { ...actual.api, GET: mocks.apiGet, POST: mocks.apiPost },
  };
});

type Listener = (event: MessageEvent) => void;

class MockEventSource {
  static instances: MockEventSource[] = [];
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  closed = false;
  private listeners = new Map<string, Set<Listener>>();

  constructor() {
    MockEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: Listener) {
    const set = this.listeners.get(type) ?? new Set<Listener>();
    set.add(listener);
    this.listeners.set(type, set);
  }

  close() {
    this.closed = true;
  }
}

function okEnvelope(data: unknown, message = '') {
  return Promise.resolve({
    data: { success: true, message, data },
    error: undefined,
    response: { ok: true, status: 200 } as Response,
  });
}

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

describe('WorkbenchPage async send settlement feedback', () => {
  let targetStatus: MessageStatus;
  let otherStatus: MessageStatus;
  let postCount: number;
  let detailFetchCount: number;

  const summary = (id: number, uuid: string, status: MessageStatus) => ({
    id,
    uuid,
    title: `msg-${id}`,
    channel_name: 'stub-a',
    channel_type: 'none',
    to: null,
    status,
    created_at: '2026-12-31T06:00:00.000Z',
  });

  beforeEach(() => {
    vi.useFakeTimers();
    targetStatus = 'async_pending';
    otherStatus = 'async_pending';
    postCount = 0;
    detailFetchCount = 0;
    MockEventSource.instances = [];
    act(() => {
      useUIStore.setState({ toasts: [] });
    });
    vi.stubGlobal('EventSource', MockEventSource as unknown as typeof EventSource);

    mocks.apiGet.mockImplementation((path: string, options?: { params?: { query?: Record<string, unknown>; path?: { id?: number } } }) => {
      if (path === '/api/channels') {
        const channels = [
          { id: 1, name: 'stub-a', type: 'none', enabled: true, config: {}, created_at: '2026-12-31T06:00:00.000Z' },
        ];
        return okEnvelope({
          items: channels,
          page: { page: 1, page_size: 10, total: 1, total_pages: 1 },
        });
      }
      if (path === '/api/messages') {
        const query = options?.params?.query ?? {};
        const all = [summary(101, 'uuid-target', targetStatus), summary(100, 'uuid-other', otherStatus)];
        if (query.page_size === 1) {
          const filtered = query.status ? all.filter((m) => m.status === query.status) : all;
          return okEnvelope({
            items: filtered.slice(0, 1),
            page: { page: 1, page_size: 1, total: filtered.length, total_pages: filtered.length ? 1 : 0 },
          });
        }
        return okEnvelope({
          items: all,
          page: { page: 1, page_size: Number(query.page_size) || 10, total: all.length, total_pages: 1 },
        });
      }
      if (path === '/api/messages/{id}') {
        detailFetchCount += 1;
        const id = options?.params?.path?.id;
        const s = id === 100 ? summary(100, 'uuid-other', otherStatus) : summary(101, 'uuid-target', targetStatus);
        return okEnvelope({
          ...s,
          description: null,
          content: 'body',
          url: null,
          render_mode: 'markdown',
          deliveries: [],
        });
      }
      return okEnvelope({});
    });

    mocks.apiPost.mockImplementation((path: string) => {
      if (path === '/api/messages') {
        postCount += 1;
        return okEnvelope({ uuid: 'uuid-target', status: 'async_pending' }, '已受理');
      }
      return okEnvelope({});
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
    vi.unstubAllGlobals();
    act(() => {
      useUIStore.setState({ toasts: [] });
    });
  });

  async function startAsyncSend() {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
    });
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <SseProvider>
            <WorkbenchPage />
          </SseProvider>
          <ToastStack />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    await advance(0);
    await advance(0);

    const channelSelect = document.getElementById('wb-channel') as HTMLSelectElement;
    expect(channelSelect.value).toBe('stub-a');
    fireEvent.click(screen.getByRole('switch', { name: '异步投递' }));
    fireEvent.change(document.getElementById('wb-title')!, { target: { value: 'async subject' } });
    fireEvent.change(document.getElementById('wb-content')!, { target: { value: 'async body' } });
    fireEvent.click(screen.getByRole('button', { name: /发送消息/ }));
    await advance(10);
    await advance(10);

    expect(postCount).toBe(1);
    expect(screen.getByText('消息已受理，投递尚未完成；请稍后查看最终状态。')).toBeInTheDocument();
    expect(document.querySelector('.toast-info')?.textContent).toContain('已提交异步发送');
    expect(document.querySelector('.toast-success')).toBeNull();
    return qc;
  }

  it('keeps this message pending when another message succeeds, then settles via query refetch without extra SSE', async () => {
    await startAsyncSend();

    // Another message finishes first; SSE is deliberately silent (no events emitted).
    otherStatus = 'success';
    await advance(2500);
    expect(screen.getByText('消息已受理，投递尚未完成；请稍后查看最终状态。')).toBeInTheDocument();
    expect(document.querySelector('.toast-info')?.textContent).toContain('已提交异步发送');

    // Only the simulated server result for THIS message changes to success.
    targetStatus = 'success';
    await advance(3000);
    await advance(50);
    expect(screen.getByText('该消息已完成投递（全部成功）。')).toBeInTheDocument();
    expect(screen.queryByText(/投递尚未完成/)).toBeNull();
    expect(document.querySelector('.toast-info')).toBeNull();
    expect(document.querySelector('.toast-success')).toBeNull();

    // Once settled, query polling stops (no unbounded background requests).
    const fetchesAtSettlement = detailFetchCount;
    await advance(20000);
    expect(detailFetchCount).toBe(fetchesAtSettlement);
  });

  it('replaces pending notice with partial outcome once the tracked message reports partial', async () => {
    await startAsyncSend();
    targetStatus = 'partial';
    await advance(3000);
    await advance(50);
    expect(screen.getByText('部分通道发送失败，消息已保存；请查看失败项并重试。')).toBeInTheDocument();
    expect(screen.queryByText(/投递尚未完成/)).toBeNull();
    expect(document.querySelector('.toast-info')).toBeNull();
  });
});
