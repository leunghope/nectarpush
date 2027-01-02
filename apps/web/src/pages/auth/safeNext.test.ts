import { describe, expect, it } from 'vitest';
import { safeNext } from './safeNext';

describe('safeNext', () => {
  it.each([
    null,
    '',
    '//evil.com',
    '/\\evil.com',
    '/\t/evil.com',
    '/\r\n/evil.com',
    'https://evil.com',
    'javascript:alert(1)',
    '/%2f%2fevil.com',
    '/%2fevil.com',
    '/%252f%252fevil.com',
    '/login',
    '/login/',
    '/login?next=/',
    '/%6cogin',
    ' /messages',
  ])('rejects unsafe destination %s', (raw) => {
    expect(safeNext(raw)).toBe('/');
  });

  it.each([
    ['/messages?page=2&status=failed', '/messages?page=2&status=failed'],
    ['/messages?keyword=a%20b#top', '/messages?keyword=a%20b#top'],
    ['/channels/1/edit', '/channels/1/edit'],
  ])('preserves safe destination %s', (raw, expected) => {
    expect(safeNext(raw)).toBe(expected);
  });
});
