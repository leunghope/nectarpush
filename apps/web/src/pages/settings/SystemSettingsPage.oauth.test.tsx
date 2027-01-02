import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { useAuthStore } from '@/stores/auth';
import { useUIStore } from '@/stores/ui';
import { SystemSettingsPage } from './SystemSettingsPage';

const CONFIGURED_GITHUB = {
  id: 'github',
  display_name: 'GitHub',
  enabled: true,
  authorize_url: 'https://github.com/login/oauth/authorize',
  token_url: 'https://github.com/login/oauth/access_token',
  userinfo_url: 'https://api.github.com/user',
  client_id: 'cid-123',
  scope: 'read:user user:email',
  map_username: 'login',
  map_email: 'email',
  icon: '',
  discovery_url: '',
  has_secret: true,
};

const CONFIGURED_CUSTOM = {
  id: 'authentik',
  display_name: '公司 SSO',
  enabled: true,
  authorize_url: '',
  token_url: '',
  userinfo_url: '',
  client_id: 'oidc-cid',
  scope: 'openid profile email',
  map_username: 'preferred_username',
  map_email: '',
  icon: '',
  discovery_url: 'https://sso.example.com/.well-known/openid-configuration',
  has_secret: true,
};

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <SystemSettingsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe('SystemSettingsPage OAuth2 provider preservation', () => {
  beforeEach(() => {
    useAuthStore.setState({
      status: 'authenticated',
      user: {
        id: 1,
        username: 'root',
        display_name: 'root',
        role: 'root',
        status: 'active',
        permissions: { send_email_to_others: true, save_message: true },
        must_change_password: false,
        deleted_at: null,
        created_at: '2026-11-01T00:00:00Z',
      },
    });
    useUIStore.setState({ toasts: [] });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  function stubOptionsFetch(initialProviders: Record<string, unknown>[], patches: Array<Record<string, unknown>>) {
    let currentValue = JSON.stringify(initialProviders);
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const req = input instanceof Request ? input : new Request(input, init);
        const url = new URL(req.url);
        if (url.pathname === '/api/options' && req.method === 'GET') {
          return jsonResponse({
            success: true,
            data: {
              items: [
                { key: 'OAuth2Providers', value: currentValue, sensitive: false, configured: true },
              ],
            },
          });
        }
        if (url.pathname === '/api/options/oauth2/callback' && req.method === 'GET') {
          return jsonResponse({
            success: true,
            data: { base_url: 'https://push.example.com', source: 'server_address' },
          });
        }
        if (url.pathname === '/api/options' && req.method === 'PATCH') {
          const body = (await req.json()) as Record<string, unknown>;
          patches.push(body);
          if (body.key === 'OAuth2Providers' && typeof body.value === 'string') {
            const incoming = JSON.parse(body.value) as Array<Record<string, unknown>>;
            currentValue = JSON.stringify(
              incoming.map((p) => ({
                ...p,
                has_secret: Boolean(p.client_secret) || initialProviders.some((old) => old.id === p.id && old.has_secret),
                client_secret: undefined,
              })),
            );
          }
          return jsonResponse({ success: true, data: { updated: true } });
        }
        return jsonResponse({ success: false, message: 'not found' }, 404);
      }),
    );
  }

  it('saves non-secret display name, enabled toggle, and discovery URL edits without requiring Client Secret', async () => {
    const patches: Array<Record<string, unknown>> = [];
    stubOptionsFetch([CONFIGURED_GITHUB, CONFIGURED_CUSTOM], patches);

    renderPage();

    // Wait for provider blocks to load
    const githubToggle = await screen.findByRole('button', { name: /GitHub 登录 · 已配置/ });
    fireEvent.click(githubToggle);
    const nameInputs = screen.getAllByLabelText('显示名称');
    fireEvent.change(nameInputs[0], { target: { value: 'GitHub 企业版' } });

    const oauthSave = screen.getByTestId('settings-save-oauth');
    await waitFor(() => expect(oauthSave).toBeEnabled());
    fireEvent.click(oauthSave);

    await waitFor(() => expect(patches).toHaveLength(1));
    expect(patches[0].key).toBe('OAuth2Providers');
    const sent1 = JSON.parse(String(patches[0].value)) as Array<Record<string, unknown>>;
    expect(sent1[0].display_name).toBe('GitHub 企业版');
    expect('client_secret' in sent1[0]).toBe(false);
    expect('has_secret' in sent1[0]).toBe(false);
    expect(screen.queryByText(/未通过校验/)).not.toBeInTheDocument();

    // Toggle enabled switch and save
    const enableSwitch = await screen.findByRole('switch', { name: /GitHub 企业版启用/ });
    fireEvent.click(enableSwitch);
    await waitFor(() => expect(oauthSave).toBeEnabled());
    fireEvent.click(oauthSave);

    await waitFor(() => expect(patches).toHaveLength(2));
    const sent2 = JSON.parse(String(patches[1].value)) as Array<Record<string, unknown>>;
    expect(sent2[0].enabled).toBe(false);
    expect('client_secret' in sent2[0]).toBe(false);
    expect('has_secret' in sent2[0]).toBe(false);

    // Edit discovery URL on custom OIDC provider and save
    fireEvent.click(screen.getByRole('button', { name: /自定义 OIDC · authentik · 已配置/ }));
    fireEvent.change(screen.getByLabelText(/发现端点（OIDC）/), {
      target: { value: 'https://sso2.example.com/.well-known/openid-configuration' },
    });
    await waitFor(() => expect(oauthSave).toBeEnabled());
    fireEvent.click(oauthSave);

    await waitFor(() => expect(patches).toHaveLength(3));
    const sent3 = JSON.parse(String(patches[2].value)) as Array<Record<string, unknown>>;
    expect(sent3[1].discovery_url).toBe('https://sso2.example.com/.well-known/openid-configuration');
    expect('client_secret' in sent3[1]).toBe(false);
    expect('has_secret' in sent3[1]).toBe(false);
  });

  it('blocks saving when a configured provider is deleted and re-added without a secret', async () => {
    const patches: Array<Record<string, unknown>> = [];
    stubOptionsFetch([CONFIGURED_GITHUB], patches);

    renderPage();

    await screen.findByRole('button', { name: /GitHub 登录 · 已配置/ });
    fireEvent.click(screen.getByRole('button', { name: '删除 GitHub' }));
    fireEvent.click(screen.getByRole('button', { name: '删除' }));

    fireEvent.click(screen.getByRole('button', { name: '添加 GitHub 登录' }));
    fireEvent.change(screen.getByLabelText('Client ID'), { target: { value: 'new-cid' } });

    const oauthSave = screen.getByTestId('settings-save-oauth');
    await waitFor(() => expect(oauthSave).toBeEnabled());
    fireEvent.click(oauthSave);

    await waitFor(() => {
      expect(screen.getByText('OAuth2 提供方配置未通过校验，请先修正表单中的错误')).toBeInTheDocument();
    });
    expect(screen.getByText('请填写 Client Secret')).toBeInTheDocument();
    expect(patches).toHaveLength(0);
  });
});
