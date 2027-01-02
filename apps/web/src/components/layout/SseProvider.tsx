import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from 'react';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import type { MessageDelivery, MessageSummary } from '@nectarpush/shared';
import { useSse, type SseStatus } from '@/hooks/useSse';

export type SseEvent =
  | { type: 'message.created'; payload: MessageSummary }
  | { type: 'delivery.updated'; payload: MessageDelivery & { message_id?: number } };

type Listener = (event: SseEvent) => void;

type SseContextValue = {
  status: SseStatus;
  subscribe: (listener: Listener) => () => void;
  /** Increments on every reconnect (not the first successful open). */
  reconnectCount: number;
};

export const SSE_STATUS_TEXT: Record<SseStatus, string> = {
  connecting: '实时连接中…',
  open: '实时已连接',
  reconnecting: '实时重连中…',
};

/** Banner copy for non-open states; `null` means no banner. */
export function sseBannerText(status: SseStatus): string | null {
  if (status === 'connecting') return '正在连接实时更新…';
  if (status === 'reconnecting') return '实时连接已断开，正在自动重连…恢复后将自动补拉断线期间的消息';
  return null;
}

/**
 * Gaps before refresh attempts. The delivery path performs up to 4 bounded
 * attempts (first two always, later ones only while an active query still
 * reports pending/async_pending); reconnect backfill performs 1 immediate
 * refresh plus bounded follow-ups under the same pending check.
 */
const REFRESH_GAPS = [200, 800, 2000, 4000] as const;
const MAX_REFRESH_ATTEMPTS = REFRESH_GAPS.length;

function queryDataHasPending(data: unknown): boolean {
  if (!data || typeof data !== 'object') return false;
  const record = data as { status?: unknown; items?: unknown };
  if (record.status === 'pending' || record.status === 'async_pending') return true;
  const items = record.items;
  if (!Array.isArray(items)) return false;
  return items.some((item) => {
    if (!item || typeof item !== 'object') return false;
    const status = (item as { status?: unknown }).status;
    return status === 'pending' || status === 'async_pending';
  });
}

/** True while any active messages/message query still carries a non-final status. */
function hasPendingActiveQueries(qc: QueryClient): boolean {
  return qc.getQueryCache().getAll().some((query) => {
    if (query.getObserversCount() === 0) return false;
    const key = query.queryKey;
    if (key[0] !== 'messages' && key[0] !== 'message') return false;
    return queryDataHasPending(query.state.data);
  });
}

const SseContext = createContext<SseContextValue>({
  status: 'connecting',
  subscribe: () => () => {},
  reconnectCount: 0,
});

/** Single shared SSE connection for the authenticated app. */
export function SseProvider({ children, enabled = true }: { children: ReactNode; enabled?: boolean }) {
  const listeners = useRef<Set<Listener>>(new Set());
  const qc = useQueryClient();
  const [reconnectCount, setReconnectCount] = useState(0);
  const refreshTimer = useRef<number | null>(null);
  const deliveryRefreshPending = useRef(false);

  const cancelRefresh = useCallback(() => {
    deliveryRefreshPending.current = false;
    if (refreshTimer.current !== null) {
      window.clearTimeout(refreshTimer.current);
      refreshTimer.current = null;
    }
  }, []);

  const invalidateMessages = useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['messages'] });
  }, [qc]);

  const invalidateMessagesAndDetails = useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['messages'] });
    void qc.invalidateQueries({ queryKey: ['message'] });
  }, [qc]);

  /**
   * Bounded settlement refresh: `attemptsDone` refreshes already happened and
   * `forcedRemaining` upcoming attempts skip the pending-state check. Later
   * attempts only run while an active query still reports a non-final status,
   * so a late final-status write converges without unbounded polling.
   */
  const scheduleRefresh = useCallback(
    (attemptsDone: number, forcedRemaining: number) => {
      cancelRefresh();
      let index = attemptsDone;
      let forced = forcedRemaining;
      const run = () => {
        if (index >= MAX_REFRESH_ATTEMPTS) return;
        refreshTimer.current = window.setTimeout(() => {
          refreshTimer.current = null;
          deliveryRefreshPending.current = false;
          if (forced <= 0 && !hasPendingActiveQueries(qc)) return;
          if (forced > 0) forced -= 1;
          invalidateMessagesAndDetails();
          index += 1;
          run();
        }, REFRESH_GAPS[index]);
      };
      run();
    },
    [cancelRefresh, invalidateMessagesAndDetails, qc],
  );

  useEffect(() => cancelRefresh, [cancelRefresh]);

  const status = useSse(
    {
      onMessageCreated: (payload) => {
        listeners.current.forEach((l) => l({ type: 'message.created', payload }));
        invalidateMessages();
      },
      onDeliveryUpdated: (payload) => {
        listeners.current.forEach((l) => l({ type: 'delivery.updated', payload }));
        // 本轮首次刷新固定在首个事件后 200ms，后续事件合并到同一轮。
        if (deliveryRefreshPending.current) return;
        // Two guaranteed attempts cover the broadcast-before-final-status race;
        // further attempts are bounded and stop once queries settle.
        scheduleRefresh(0, 2);
        deliveryRefreshPending.current = true;
      },
      onOpen: ({ reconnected }) => {
        // Backfill on every open (covers a failed first connect too); a
        // reconnect additionally tells mounted pages to reset local overlays.
        cancelRefresh();
        invalidateMessagesAndDetails();
        if (reconnected) setReconnectCount((n) => n + 1);
        // One immediate backfill above; follow-ups only while still pending.
        scheduleRefresh(1, 0);
      },
    },
    enabled,
  );

  // Disconnecting cancels pending settlement refreshes; reconnect starts fresh.
  useEffect(() => {
    if (status !== 'open') cancelRefresh();
  }, [status, cancelRefresh]);

  const subscribe = useCallback((listener: Listener) => {
    listeners.current.add(listener);
    return () => {
      listeners.current.delete(listener);
    };
  }, []);

  return (
    <SseContext.Provider value={{ status, subscribe, reconnectCount }}>
      {children}
    </SseContext.Provider>
  );
}

export const useSseContext = (): SseContextValue => useContext(SseContext);
