import { describe, expect, it } from 'vitest';
import { localDayStartIso, msUntilNextLocalDay, successRateText } from './workbenchStats';

describe('workbenchStats', () => {
  it('computes the local midnight boundary for the given day', () => {
    const afternoon = new Date(2026, 11, 31, 13, 11, 23, 456);
    expect(localDayStartIso(afternoon)).toBe(new Date(2026, 11, 31, 0, 0, 0, 0).toISOString());
    const nextDay = new Date(2027, 0, 1, 0, 0, 1, 0);
    expect(localDayStartIso(nextDay)).toBe(new Date(2027, 0, 1, 0, 0, 0, 0).toISOString());
  });

  it('schedules the rollover shortly after local midnight', () => {
    const now = new Date(2026, 11, 31, 23, 59, 59, 0);
    const delay = msUntilNextLocalDay(now);
    expect(delay).toBeGreaterThanOrEqual(1000);
    expect(delay).toBeLessThanOrEqual(2000);
    expect(msUntilNextLocalDay(new Date(2026, 11, 31, 0, 0, 0, 0))).toBeGreaterThan(86_000_000);
  });

  it('formats the success rate and uses a dash for an empty day', () => {
    expect(successRateText(0, 0)).toBe('—');
    expect(successRateText(1, 4)).toBe('25.0%');
    expect(successRateText(2, 3)).toBe('66.7%');
  });
});
