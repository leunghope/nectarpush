/** Sweep on writes. Idle processes need no timer, and live entries keep their original TTL. */
export function expirySweep<T>(entries: Map<string, T>, expiresAt: (entry: T) => number) {
  let nextSweep = 0;
  return (now: number) => {
    if (now < nextSweep) return;
    nextSweep = now + 60_000;
    for (const [key, value] of entries) {
      if (expiresAt(value) <= now) entries.delete(key);
    }
  };
}
