/** Pure helpers for the workbench "today" statistics. */

/** ISO timestamp of local midnight for the day containing `now`. */
export function localDayStartIso(now: Date = new Date()): string {
  const start = new Date(now.getTime());
  start.setHours(0, 0, 0, 0);
  return start.toISOString();
}

/** Delay until just after the next local midnight (at least 1 second). */
export function msUntilNextLocalDay(now: Date = new Date()): number {
  const next = new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1, 0, 0, 0, 50);
  return Math.max(1000, next.getTime() - now.getTime());
}

/** 成功率 = 全部成功的消息数 / 今日消息总数；无消息时显示占位符。 */
export function successRateText(success: number, total: number): string {
  if (total <= 0) return '—';
  return `${((success / total) * 100).toFixed(1)}%`;
}
