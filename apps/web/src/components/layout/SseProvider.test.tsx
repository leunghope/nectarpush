import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, render, screen } from '@testing-library/react';
import { useEffect, useState } from 'react';
import { QueryClient, QueryObserver, QueryClientProvider } from '@tanstack/react-query';
import { SseProvider, useSseContext } from './SseProvider';

type Listener = (event: MessageEvent) => void;

class MockEventSource {
  static instances: MockEventSource[] = [];
  url: string;
  withCredentials: boolean;
  closed = false;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  private listeners = new Map<string, Set<Listener>>();

  constructor(url: string, init?: EventSourceInit) {
    this.url = url;
    this.withCredentials = !!init?.withCredentials;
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

  emitOpen() {
    this.onopen?.(new Event('open'));
  }

  emitError() {
    this.onerror?.(new Event('error'));
  }

  emit(type: string, payload: unknown) {
    const event = { data: JSON.stringify(payload) } as MessageEvent;
    this.listeners.get(type)?.forEach((listener) => listener(event));
  }
}

function Probe() {
  const { status, subscribe, reconnectCount } = useSseContext();
  const [events, setEvents] = useState<string[]>([]);
  useEffect(() => subscribe((ev) => setEvents((prev) => [...prev, ev.type])), [subscribe]);
  return (
    <div>
      <span data-testid="status">{status}</span>
      <span data-testid="reconnect">{reconnectCount}</span>
      <span data-testid="events">{events.join(',')}</span>
    </div>
  );
}

function setup(existing?: QueryClient) {
  const qc = existing ?? new QueryClient({ defaultOptions: { queries: { retry: false } } });
  // Count invalidations WITHOUT replacing the real implementation: active
  // queries must genuinely refetch from their queryFn.
  const invalidate = vi.spyOn(qc, 'invalidateQueries');
  const view = render(
    <QueryClientProvider client={qc}>
      <SseProvider>
        <Probe />
      </SseProvider>
    </QueryClientProvider>,
  );
  return { qc, invalidate, view };
}

/**
 * A genuinely enabled, subscribed query observer (useQuery's underlying engine)
 * whose queryFn reads the current simulated server response.
 */
function activeServerQuery<T>(qc: QueryClient, key: unknown[], fetchFromServer: () => T) {
  let fetches = 0;
  const observer = new QueryObserver<T>(qc, {
    queryKey: key,
    queryFn: async () => {
      fetches += 1;
      return fetchFromServer();
    },
    retry: false,
  });
  const unsubscribe = observer.subscribe(() => {});
  return { observer, unsubscribe, getFetches: () => fetches };
}

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

const deliveryEvent = {
  id: 9,
  message_id: 1,
  channel_id: 1,
  channel_name: 'alpha',
  status: 'success',
  latency_ms: 12,
  error: null,
  created_at: 't',
};

describe('SseProvider', () => {
  beforeEach(() => {
    MockEventSource.instances = [];
    vi.stubGlobal('EventSource', MockEventSource as unknown as typeof EventSource);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('tracks connecting → open and invalidates messages/details on open', () => {
    const { invalidate } = setup();
    expect(screen.getByTestId('status').textContent).toBe('connecting');
    const es = MockEventSource.instances[0];
    expect(es.url).toBe('/api/events');
    expect(es.withCredentials).toBe(true);

    act(() => es.emitOpen());
    expect(screen.getByTestId('status').textContent).toBe('open');
    expect(screen.getByTestId('reconnect').textContent).toBe('0');
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['messages'] });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['message'] });
  });

  it('marks errors as reconnecting and increments reconnectCount on the next open', () => {
    const { invalidate } = setup();
    const es = MockEventSource.instances[0];
    act(() => es.emitOpen());
    invalidate.mockClear();

    act(() => es.emitError());
    expect(screen.getByTestId('status').textContent).toBe('reconnecting');
    expect(invalidate).not.toHaveBeenCalled();

    act(() => es.emitOpen());
    expect(screen.getByTestId('status').textContent).toBe('open');
    expect(screen.getByTestId('reconnect').textContent).toBe('1');
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['messages'] });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['message'] });
  });

  it('batches delivery.updated refreshes and delivers the event to subscribers', () => {
    vi.useFakeTimers();
    const { invalidate } = setup();
    const es = MockEventSource.instances[0];
    act(() => es.emitOpen());
    invalidate.mockClear();

    act(() => {
      es.emit('delivery.updated', deliveryEvent);
      es.emit('delivery.updated', { ...deliveryEvent, id: 10, status: 'failed', error: 'boom' });
    });
    expect(screen.getByTestId('events').textContent).toBe('delivery.updated,delivery.updated');
    expect(invalidate).not.toHaveBeenCalled();

    act(() => {
      vi.advanceTimersByTime(199);
    });
    expect(invalidate).not.toHaveBeenCalled();
    act(() => {
      vi.advanceTimersByTime(1);
    });
    expect(invalidate).toHaveBeenCalledTimes(2);
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['messages'] });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['message'] });
  });

  it('refreshes within 200ms during sustained delivery events and stops bounded follow-ups after they cease', async () => {
    vi.useFakeTimers();
    const { invalidate } = setup();
    const es = MockEventSource.instances[0];
    act(() => es.emitOpen());
    invalidate.mockClear();

    act(() => es.emit('delivery.updated', deliveryEvent));
    await advance(100);
    act(() => es.emit('delivery.updated', deliveryEvent));
    await advance(99);
    act(() => es.emit('delivery.updated', deliveryEvent));
    expect(invalidate).not.toHaveBeenCalled();
    await advance(1);
    expect(invalidate).toHaveBeenCalledTimes(2);

    // 首次刷新后继续每 100ms 发事件，覆盖多轮合并与补拉重排。
    for (let index = 0; index < 10; index += 1) {
      act(() => es.emit('delivery.updated', { ...deliveryEvent, id: 20 + index }));
      await advance(100);
      expect(invalidate).toHaveBeenCalledTimes(2 + Math.floor((index + 1) / 2) * 2);
    }
    expect(screen.getByTestId('events').textContent?.split(',')).toHaveLength(13);

    // 最后一轮首刷后 800ms 仍执行第二次保证补拉，随后收敛。
    await advance(800);
    expect(invalidate).toHaveBeenCalledTimes(14);
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['messages'] });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['message'] });
    await advance(30000);
    expect(invalidate).toHaveBeenCalledTimes(14);
  });

  it('resets a coalesced first refresh on disconnect and cleans up follow-ups on unmount', async () => {
    vi.useFakeTimers();
    const { invalidate, view } = setup();
    const es = MockEventSource.instances[0];
    act(() => es.emitOpen());
    invalidate.mockClear();

    act(() => es.emit('delivery.updated', deliveryEvent));
    await advance(100);
    act(() => es.emit('delivery.updated', deliveryEvent));
    act(() => es.emitError());
    await advance(10000);
    expect(invalidate).not.toHaveBeenCalled();

    act(() => es.emitOpen());
    expect(invalidate).toHaveBeenCalledTimes(2);
    invalidate.mockClear();
    act(() => es.emit('delivery.updated', deliveryEvent));
    await advance(199);
    expect(invalidate).not.toHaveBeenCalled();
    await advance(1);
    expect(invalidate).toHaveBeenCalledTimes(2);

    view.unmount();
    expect(es.closed).toBe(true);
    await advance(30000);
    expect(invalidate).toHaveBeenCalledTimes(2);
  });

  it('performs two guaranteed settlement refreshes and then stops when no query is pending', () => {
    vi.useFakeTimers();
    const { invalidate } = setup();
    const es = MockEventSource.instances[0];
    act(() => es.emitOpen());
    invalidate.mockClear();

    act(() => {
      es.emit('delivery.updated', deliveryEvent);
    });
    act(() => {
      vi.advanceTimersByTime(200);
    });
    expect(invalidate).toHaveBeenCalledTimes(2);
    act(() => {
      vi.advanceTimersByTime(799);
    });
    expect(invalidate).toHaveBeenCalledTimes(2);
    act(() => {
      vi.advanceTimersByTime(1);
    });
    expect(invalidate).toHaveBeenCalledTimes(4);
    act(() => {
      vi.advanceTimersByTime(2000);
    });
    expect(invalidate).toHaveBeenCalledTimes(4);
    act(() => {
      vi.advanceTimersByTime(10000);
    });
    expect(invalidate).toHaveBeenCalledTimes(4);
  });

  it('converges via real enabled query refetch when the server turns final late (no extra SSE, no setQueryData)', async () => {
    vi.useFakeTimers();
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const page = { page: 1, page_size: 10, total: 1, total_pages: 1 };
    let serverStatus = 'async_pending';
    const { observer, unsubscribe, getFetches } = activeServerQuery(qc, ['messages', 'recent'], () => ({
      items: [{ id: 1, uuid: 'uuid-1', status: serverStatus }],
      page,
    }));
    const { invalidate } = setup(qc);
    const es = MockEventSource.instances[0];
    await act(async () => {
      es.emitOpen();
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(observer.getCurrentResult().data).toMatchObject({ items: [{ status: 'async_pending' }] });
    invalidate.mockClear();
    const baseFetches = getFetches();

    act(() => {
      es.emit('delivery.updated', deliveryEvent);
    });
    // Attempt 1 (+200ms): real refetch from server still sees async_pending.
    await advance(200);
    expect(invalidate).toHaveBeenCalledTimes(2);
    expect(getFetches()).toBe(baseFetches + 1);
    expect(observer.getCurrentResult().data).toMatchObject({ items: [{ status: 'async_pending' }] });

    // Attempt 2 (+800ms, t=1s): server still pending -> query stays pending.
    await advance(800);
    expect(invalidate).toHaveBeenCalledTimes(4);
    expect(getFetches()).toBe(baseFetches + 2);

    // Server delivers final status late with NO further SSE event and no manual cache write.
    serverStatus = 'success';
    // Attempt 3 (+2000ms, t=3s) runs because active query is still pending, and fetches final state.
    await advance(2000);
    expect(invalidate).toHaveBeenCalledTimes(6);
    expect(getFetches()).toBe(baseFetches + 3);
    expect(observer.getCurrentResult().data).toMatchObject({ items: [{ status: 'success' }] });

    // Attempt 4 (+4000ms, t=7s) is skipped because the enabled query has settled; no unbounded polling.
    await advance(4000);
    expect(invalidate).toHaveBeenCalledTimes(6);
    expect(getFetches()).toBe(baseFetches + 3);
    await advance(10000);
    expect(invalidate).toHaveBeenCalledTimes(6);
    expect(getFetches()).toBe(baseFetches + 3);
    unsubscribe();
  });

  it('caps settlement refreshes even if an enabled query keeps returning pending from the server', async () => {
    vi.useFakeTimers();
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { unsubscribe, getFetches } = activeServerQuery(qc, ['message', '1'], () => ({
      id: 1,
      uuid: 'uuid-1',
      status: 'async_pending',
      deliveries: [],
    }));
    const { invalidate } = setup(qc);
    const es = MockEventSource.instances[0];
    await act(async () => {
      es.emitOpen();
      await vi.advanceTimersByTimeAsync(0);
    });
    invalidate.mockClear();
    const baseFetches = getFetches();

    act(() => {
      es.emit('delivery.updated', deliveryEvent);
    });
    await advance(200);
    expect(invalidate).toHaveBeenCalledTimes(2);
    expect(getFetches()).toBe(baseFetches + 1);
    await advance(800);
    expect(invalidate).toHaveBeenCalledTimes(4);
    expect(getFetches()).toBe(baseFetches + 2);
    await advance(2000);
    expect(invalidate).toHaveBeenCalledTimes(6);
    expect(getFetches()).toBe(baseFetches + 3);
    await advance(4000);
    expect(invalidate).toHaveBeenCalledTimes(8);
    expect(getFetches()).toBe(baseFetches + 4);
    await advance(30000);
    expect(invalidate).toHaveBeenCalledTimes(8);
    expect(getFetches()).toBe(baseFetches + 4);
    unsubscribe();
  });

  it('reconnect backfill fetches the missed final status from the server via an enabled query', async () => {
    vi.useFakeTimers();
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const page = { page: 1, page_size: 10, total: 1, total_pages: 1 };
    let serverStatus = 'async_pending';
    const { observer, unsubscribe } = activeServerQuery(qc, ['messages', 'recent'], () => ({
      items: [{ id: 1, uuid: 'uuid-1', status: serverStatus }],
      page,
    }));
    setup(qc);
    const es = MockEventSource.instances[0];
    await act(async () => {
      es.emitOpen();
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(observer.getCurrentResult().data).toMatchObject({ items: [{ status: 'async_pending' }] });

    act(() => es.emitError());
    serverStatus = 'success';
    await act(async () => {
      es.emitOpen();
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(observer.getCurrentResult().data).toMatchObject({ items: [{ status: 'success' }] });
    unsubscribe();
  });

  it('cancels pending settlement refreshes on disconnect and restarts on reconnect', () => {
    vi.useFakeTimers();
    const { invalidate } = setup();
    const es = MockEventSource.instances[0];
    act(() => es.emitOpen());
    invalidate.mockClear();

    act(() => {
      es.emit('delivery.updated', deliveryEvent);
    });
    act(() => {
      vi.advanceTimersByTime(200);
    });
    expect(invalidate).toHaveBeenCalledTimes(2);

    act(() => es.emitError());
    act(() => {
      vi.advanceTimersByTime(10000);
    });
    expect(invalidate).toHaveBeenCalledTimes(2);

    act(() => es.emitOpen());
    expect(invalidate).toHaveBeenCalledTimes(4);
    act(() => {
      vi.advanceTimersByTime(10000);
    });
    expect(invalidate).toHaveBeenCalledTimes(4);
  });

  it('clears a pending delivery timer on unmount and closes EventSource', () => {
    vi.useFakeTimers();
    const { invalidate, view } = setup();
    const es = MockEventSource.instances[0];
    act(() => es.emitOpen());
    invalidate.mockClear();

    act(() => {
      es.emit('delivery.updated', { id: 1, status: 'success' });
    });
    view.unmount();
    expect(es.closed).toBe(true);
    act(() => {
      vi.advanceTimersByTime(1000);
    });
    expect(invalidate).not.toHaveBeenCalled();
  });

  it('forwards duplicate message.created events without throwing', () => {
    const { invalidate } = setup();
    const es = MockEventSource.instances[0];
    act(() => es.emitOpen());
    invalidate.mockClear();
    const payload = {
      id: 7,
      uuid: 'uuid-7',
      title: 'dup',
      channel_name: 'alpha',
      channel_type: 'none',
      to: null,
      status: 'pending',
      created_at: 't',
    };
    act(() => {
      es.emit('message.created', payload);
      es.emit('message.created', payload);
    });
    expect(screen.getByTestId('events').textContent).toBe('message.created,message.created');
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['messages'] });
  });
});
