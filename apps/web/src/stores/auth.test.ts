import { afterEach, beforeEach, expect, it } from 'vitest';
import type { User } from '@nectarpush/shared';
import { queryClient } from '@/api/queryClient';
import { call, callVoid } from '@/api/client';
import { useAuthStore } from './auth';

const me: User = {
  id: 1, username: 'alice', display_name: 'Alice', role: 'user', status: 'active',
  must_change_password: false, deleted_at: null, created_at: '2026-01-01T00:00:00Z',
  permissions: { send_email_to_others: false, save_message: true },
};
const key = ['channels', 'brief'];

beforeEach(() => {
  useAuthStore.getState().setAuthenticated(me);
  queryClient.setQueryData(key, ['private']);
});

afterEach(() => useAuthStore.getState().markAnonymous());

it('保留同一用户的缓存，切换账号时清空', () => {
  const { setAuthenticated } = useAuthStore.getState();
  setAuthenticated({ ...me });
  expect(queryClient.getQueryData(key)).toEqual(['private']);
  setAuthenticated({ ...me, id: 2, username: 'bob' });
  expect(queryClient.getQueryData(key)).toBeUndefined();
});

it('退出登录清空缓存', () => {
  useAuthStore.getState().markAnonymous();
  expect(queryClient.getQueryData(key)).toBeUndefined();
});

it.each([
  [401, 'UNAUTHORIZED', 'anonymous'],
  [403, 'PASSWORD_CHANGE_REQUIRED', 'must_change_password'],
] as const)('收到 %i 时清空受保护数据', async (status, code, expected) => {
  const response = new Response(null, { status });
  const request = Promise.resolve({ response, error: { code } });
  await expect(status === 401 ? call(request) : callVoid(request)).rejects.toMatchObject({ status, code });
  expect(useAuthStore.getState().status).toBe(expected);
  expect(queryClient.getQueryData(key)).toBeUndefined();
});
