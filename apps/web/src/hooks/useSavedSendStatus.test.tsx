import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, renderHook, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { ReactNode } from 'react';
import type { SendOutcomeInfo } from './sendMessage';
const mocks = vi.hoisted(() => ({ get: vi.fn(), call: vi.fn() }));
vi.mock('@/api/client', () => ({ api: { GET: mocks.get }, call: mocks.call }));
import { useSavedSendStatus } from './useSavedSendStatus';
const info: SendOutcomeInfo = { saved: true, uuid: 'saved-uuid', status: 'async_pending', detailId: null, message: '' };
describe('saved send status', () => {
  let qc: QueryClient;
  beforeEach(() => {
    vi.clearAllMocks();
    qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  });
  afterEach(() => qc.clear());
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>;
  it.each(['success', 'partial', 'failed'] as const)('settles to %s by exact UUID when internal id lookup failed', async (status) => {
    mocks.call.mockResolvedValue({ uuid: info.uuid, status });
    const hook = renderHook(() => useSavedSendStatus(info), { wrapper });
    await waitFor(() => expect(hook.result.current.status).toBe(status));
    expect(mocks.get).toHaveBeenCalledWith('/api/messages/{uuid}/status', expect.objectContaining({ params: { path: { uuid: info.uuid } } }));
  });
  it('never reuses the previous message terminal state for a new identity', async () => {
    mocks.call.mockResolvedValueOnce({ uuid: info.uuid, status: 'failed' }).mockReturnValue(new Promise(() => {}));
    const hook = renderHook((value) => useSavedSendStatus(value), { wrapper, initialProps: info });
    await waitFor(() => expect(hook.result.current.status).toBe('failed'));
    act(() => hook.rerender({ ...info, uuid: 'next-uuid' }));
    expect(hook.result.current.status).toBeUndefined();
  });
  it('does not query unsaved messages', () => {
    renderHook(() => useSavedSendStatus({ ...info, saved: false, uuid: 'unsaved' }), { wrapper });
    expect(mocks.get).not.toHaveBeenCalled();
  });
});
