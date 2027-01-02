import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { bootstrapAuth } from '@/lib/auth';
import { OAuthCallbackPage } from './OAuthCallbackPage';

vi.mock('@/lib/auth', () => ({ bootstrapAuth: vi.fn() }));

function renderPage(entry: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <OAuthCallbackPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe('OAuthCallbackPage', () => {
  beforeEach(() => {
    vi.mocked(bootstrapAuth).mockReset();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('shows the cancellation message for access_denied', () => {
    renderPage('/oauth/callback?oauth_error=access_denied');

    expect(screen.getByRole('alert')).toHaveTextContent('你已取消授权');
  });

  it('shows the expired-state message for state_mismatch', () => {
    renderPage('/oauth/callback?error=state_mismatch');

    expect(screen.getByRole('alert')).toHaveTextContent('授权状态已过期，请重新发起');
  });

  it.each([
    ['/oauth/callback?error=arbitrary_injected_text', 'arbitrary_injected_text'],
    ['/oauth/callback?oauth_error=unknown_slug', 'unknown_slug'],
  ])('maps unknown callback errors to safe text', (entry, originalError) => {
    renderPage(entry);

    expect(screen.getByRole('alert')).toHaveTextContent('第三方登录失败，请重试');
    expect(document.body.textContent).not.toContain(originalError);
  });

  it('shows a safe message when bootstrapAuth rejects without an error parameter', async () => {
    vi.mocked(bootstrapAuth).mockRejectedValue(new Error('private failure detail'));
    renderPage('/oauth/callback');

    await waitFor(() => {
      expect(screen.getByRole('alert')).toHaveTextContent('第三方登录失败，请重试');
    });
  });
});
