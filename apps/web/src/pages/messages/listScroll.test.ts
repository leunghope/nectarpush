import { describe, expect, it } from 'vitest';
import {
  clampScrollY,
  parseStoredScroll,
  serializeScroll,
  shouldRestoreScroll,
} from './listScroll';

describe('listScroll', () => {
  it('parses valid cached scroll state', () => {
    expect(parseStoredScroll('{"search":"?channel=a","y":120}')).toEqual({
      search: '?channel=a',
      y: 120,
    });
  });

  it('returns null for missing, malformed or invalid cache values', () => {
    expect(parseStoredScroll(null)).toBeNull();
    expect(parseStoredScroll('{bad json')).toBeNull();
    expect(parseStoredScroll('null')).toBeNull();
    expect(parseStoredScroll('[]')).toBeNull();
    expect(parseStoredScroll('123')).toBeNull();
    expect(parseStoredScroll('{"search":"?a=1","y":"120"}')).toBeNull();
    expect(parseStoredScroll('{"search":1,"y":120}')).toBeNull();
    expect(parseStoredScroll('{"search":"?a=1","y":-1}')).toBeNull();
  });

  it('serializes only finite non-negative positions', () => {
    expect(serializeScroll('?a=1', -5)).toBeNull();
    expect(serializeScroll('?a=1', Number.NaN)).toBeNull();
    expect(serializeScroll('?a=1', 42)).toBe('{"search":"?a=1","y":42}');
    expect(parseStoredScroll(serializeScroll('?a=1', 42))).toEqual({ search: '?a=1', y: 42 });
  });

  it('restores only for the exact same query string', () => {
    const saved = { search: '?channel=a', y: 80 };
    expect(shouldRestoreScroll(saved, '?channel=a')).toBe(true);
    expect(shouldRestoreScroll(saved, '?channel=a&status=failed')).toBe(false);
    expect(shouldRestoreScroll(saved, '')).toBe(false);
    expect(shouldRestoreScroll(null, '?channel=a')).toBe(false);
  });

  it('clamps restored offsets to the scrollable range', () => {
    expect(clampScrollY(300, 1000, 500)).toBe(300);
    expect(clampScrollY(900, 1000, 500)).toBe(500);
    expect(clampScrollY(-20, 1000, 500)).toBe(0);
    expect(clampScrollY(80, 400, 500)).toBe(0);
  });
});
