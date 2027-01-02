/** Pure helpers for the messages list scroll restoration cache. */

export const SCROLL_KEY = 'np-messages-list-scroll';

export type StoredScroll = {
  search: string;
  y: number;
};

/**
 * Parse the cached scroll state defensively: malformed JSON, wrong shapes,
 * negative / non-finite offsets all fall back to "no restore".
 */
export function parseStoredScroll(raw: string | null): StoredScroll | null {
  if (!raw) return null;
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    const record = parsed as Record<string, unknown>;
    const search = record.search;
    const y = record.y;
    if (typeof search !== 'string' || typeof y !== 'number') return null;
    if (!Number.isFinite(y) || y < 0) return null;
    return { search, y };
  } catch {
    return null;
  }
}

export function serializeScroll(search: string, y: number): string | null {
  if (!Number.isFinite(y) || y < 0) return null;
  return JSON.stringify({ search, y });
}

export function shouldRestoreScroll(saved: StoredScroll | null, search: string): saved is StoredScroll {
  return !!saved && saved.search === search;
}

export function clampScrollY(y: number, scrollHeight: number, innerHeight: number): number {
  const max = Math.max(0, scrollHeight - innerHeight);
  return Math.min(Math.max(0, y), max);
}
