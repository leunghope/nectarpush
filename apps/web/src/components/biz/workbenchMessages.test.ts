import { describe, expect, it } from 'vitest';
import type { MessageSummary } from '@nectarpush/shared';
import { isPendingMessageStatus, mergeRecentMessages, resolveTrackedSendStatus } from './workbenchMessages';

function msg(id: number, status: MessageSummary['status'] = 'success'): MessageSummary {
  return {
    id,
    uuid: `uuid-${id}`,
    title: `t${id}`,
    channel_name: 'alpha',
    channel_type: 'none',
    to: null,
    status,
    created_at: '2026-12-31T05:00:00.000Z',
  };
}

describe('mergeRecentMessages', () => {
  it('keeps exactly the latest 10 rows in descending id order from 12 live events', () => {
    const live = Array.from({ length: 12 }, (_, i) => msg(12 - i, 'async_pending'));
    const merged = mergeRecentMessages([], live);
    expect(merged.map((m) => m.id)).toEqual([12, 11, 10, 9, 8, 7, 6, 5, 4, 3]);
  });

  it('deduplicates repeated events and ignores stale live rows older than the server page', () => {
    const base = Array.from({ length: 10 }, (_, i) => msg(12 - i));
    const live = [msg(12), msg(12), msg(2), msg(1)];
    const merged = mergeRecentMessages(base, live);
    expect(merged.map((m) => m.id)).toEqual([12, 11, 10, 9, 8, 7, 6, 5, 4, 3]);
    expect(new Set(merged.map((m) => m.id)).size).toBe(10);
  });

  it('prefers the authoritative server row when live has the same id', () => {
    const base = [msg(5, 'success')];
    const live = [msg(5, 'pending')];
    const merged = mergeRecentMessages(base, live);
    expect(merged).toHaveLength(1);
    expect(merged[0].status).toBe('success');
  });

  it('overlays only newer live rows above the server page', () => {
    const base = Array.from({ length: 10 }, (_, i) => msg(12 - i));
    const merged = mergeRecentMessages(base, [msg(13, 'pending'), msg(2)]);
    expect(merged.map((m) => m.id)).toEqual([13, 12, 11, 10, 9, 8, 7, 6, 5, 4]);
  });

  it('does not resurrect a stale live row once the server page moved past it', () => {
    // Deleted newest row (12) is absent from the refreshed page; live is empty
    // after the refresh, so only server rows remain.
    const refreshed = Array.from({ length: 10 }, (_, i) => msg(11 - i));
    const merged = mergeRecentMessages(refreshed, []);
    expect(merged.map((m) => m.id)).toEqual([11, 10, 9, 8, 7, 6, 5, 4, 3, 2]);
    expect(merged.some((m) => m.id === 12)).toBe(false);
  });
});

describe('resolveTrackedSendStatus', () => {
  const pendingSend = { uuid: 'uuid-9', detailId: 9, status: 'async_pending' as const, saved: true };

  it('keeps pending when only a different message completes', () => {
    const items = [msg(9, 'async_pending'), msg(10, 'success')];
    expect(isPendingMessageStatus(resolveTrackedSendStatus(pendingSend, items))).toBe(true);
    expect(resolveTrackedSendStatus(pendingSend, items)).toBe('async_pending');
  });

  it('stays pending when a detail response belongs to another uuid', () => {
    const detail = { id: 9, uuid: 'uuid-other', status: 'success' as const };
    expect(resolveTrackedSendStatus(pendingSend, [], detail)).toBe('async_pending');
  });

  it('reads the final status of the matching message identity from server queries', () => {
    const detail = { id: 9, uuid: 'uuid-9', status: 'success' as const };
    expect(resolveTrackedSendStatus(pendingSend, [], detail)).toBe('success');
    expect(resolveTrackedSendStatus(pendingSend, [msg(9, 'partial')])).toBe('partial');
    expect(resolveTrackedSendStatus(pendingSend, [msg(9, 'failed')])).toBe('failed');
  });

  it('prefers a final status over a stale pending snapshot for the same uuid', () => {
    const staleDetail = { id: 9, uuid: 'uuid-9', status: 'async_pending' as const };
    expect(resolveTrackedSendStatus(pendingSend, [msg(9, 'success')], staleDetail)).toBe('success');
  });

  it('never tracks unsaved sends from list or detail data', () => {
    const unsaved = { uuid: 'unsaved', detailId: null, status: 'async_pending' as const, saved: false };
    expect(resolveTrackedSendStatus(unsaved, [msg(1, 'success')], { id: 1, uuid: 'unsaved', status: 'success' })).toBe(
      'async_pending',
    );
  });
});
