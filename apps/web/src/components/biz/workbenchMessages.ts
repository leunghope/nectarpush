import type { MessageStatus, MessageSummary } from '@nectarpush/shared';

/**
 * Merge the authoritative server page with the short-lived SSE overlay.
 *
 * - Server rows win (fresh statuses); duplicate SSE events never duplicate rows.
 * - Only genuinely newer live rows (id > newest server id) are overlaid, so old
 *   or deleted records cannot be resurrected at the top of the list.
 * - Final order is always descending by numeric message id, capped at `limit`.
 */
export function mergeRecentMessages(
  base: MessageSummary[],
  live: MessageSummary[],
  limit = 10,
): MessageSummary[] {
  const baseIds = new Set(base.map((m) => m.id));
  const maxBaseId = base.reduce((max, m) => Math.max(max, m.id), 0);
  const overlay = live.filter((m) => !baseIds.has(m.id) && m.id > maxBaseId);
  const byId = new Map<number, MessageSummary>();
  for (const item of [...overlay, ...base]) {
    if (!byId.has(item.id)) byId.set(item.id, item);
  }
  return Array.from(byId.values())
    .sort((a, b) => b.id - a.id)
    .slice(0, limit);
}

/** Non-final message statuses that should keep settlement tracking active. */
export function isPendingMessageStatus(status: MessageStatus | undefined | null): boolean {
  return status === 'pending' || status === 'async_pending';
}

/**
 * Resolve the latest server-observed status for ONE specific send.
 *
 * Identity rules:
 * - Unsaved results have no server record and are never replaced from list data.
 * - Both detail and list rows must match the message `uuid` (and numeric `id`
 *   when `detailId` is known), so another message completing never settles or
 *   withdraws this message's acceptance notice.
 * - Only server-fetched query data (`serverItems` / `detail`) is consulted;
 *   optimistic/SSE overlay rows must not be passed in as a status source.
 */
export function resolveTrackedSendStatus(
  lastSend: { uuid: string; detailId: number | null; status: MessageStatus; saved: boolean },
  serverItems: MessageSummary[],
  detail?: { id: number; uuid: string; status: MessageStatus } | null,
): MessageStatus {
  if (!lastSend.saved) return lastSend.status;

  const matches = (row: { id: number; uuid: string }) =>
    row.uuid === lastSend.uuid && (lastSend.detailId === null || row.id === lastSend.detailId);
  const detailRow = detail && matches(detail) ? detail : undefined;
  const listRow = serverItems.find(matches);

  // Final status observed by either enabled query wins over an in-flight pending view.
  if (detailRow && !isPendingMessageStatus(detailRow.status)) return detailRow.status;
  if (listRow && !isPendingMessageStatus(listRow.status)) return listRow.status;
  if (detailRow) return detailRow.status;
  if (listRow) return listRow.status;
  return lastSend.status;
}
