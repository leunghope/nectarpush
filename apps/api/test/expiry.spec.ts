import { expect, it } from 'vitest';
import { expirySweep } from '../src/common/expiry';

it('reclaims expired keys on a later write without changing unexpired windows', () => {
  const entries = new Map<string, number>();
  const sweep = expirySweep(entries, (expiry) => expiry);
  for (let minute = 0; minute < 120; minute++) {
    const now = minute * 60_000;
    sweep(now);
    for (let i = 0; i < 100; i++) entries.set(`${minute}-${i}`, now + 180_000);
    expect(entries.size).toBeLessThanOrEqual(300);
    if (minute >= 2) expect(entries.has(`${minute - 2}-0`)).toBe(true);
  }
  sweep(123 * 60_000);
  expect(entries.size).toBe(0);
});
