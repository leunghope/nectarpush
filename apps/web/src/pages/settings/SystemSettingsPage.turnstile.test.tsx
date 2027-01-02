import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { SystemSettingsPage } from './SystemSettingsPage';

type Patch = { key: string; value: string };

function response(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

function setup({ enabled = false, configured = false, failSecret = false, failEnable = false, pauseSite = false } = {}) {
  const values: Record<string, string> = {
    TurnstileCheckEnabled: String(enabled),
    TurnstileSiteKey: enabled || configured ? 'existing-site' : '',
    TurnstileSecretKey: enabled || configured ? 'existing-secret' : '',
  };
  const patches: Patch[] = [];
  let releaseSite: (() => void) | undefined;
  const siteGate = new Promise<void>((resolve) => { releaseSite = resolve; });
  let shouldFailSecret = failSecret;
  let shouldFailEnable = failEnable;

  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = input instanceof Request ? input : new Request(input, init);
    const path = new URL(request.url).pathname;
    if (path === '/api/options' && request.method === 'GET') {
      return response({ success: true, data: { items: Object.entries(values).map(([key, value]) => ({
        key,
        value: key === 'TurnstileSecretKey' ? '' : value,
        sensitive: key === 'TurnstileSecretKey',
        configured: Boolean(value),
      })) } });
    }
    if (path === '/api/options/oauth2/callback' && request.method === 'GET') {
      return response({ success: true, data: { base_url: '', source: 'none' } });
    }
    if (path === '/api/options' && request.method === 'PATCH') {
      const patch = await request.json() as Patch;
      patches.push(patch);
      if (patch.key === 'TurnstileSiteKey' && pauseSite) await siteGate;
      if (patch.key === 'TurnstileSecretKey' && shouldFailSecret) {
        shouldFailSecret = false;
        return response({ success: false, message: '测试失败信息' }, 422);
      }
      if (patch.key === 'TurnstileCheckEnabled' && patch.value === 'true' && shouldFailEnable) {
        shouldFailEnable = false;
        return response({ success: false, message: '启用失败' }, 422);
      }
      if (patch.key === 'TurnstileCheckEnabled' && patch.value === 'true'
        && (!values.TurnstileSiteKey || !values.TurnstileSecretKey)) {
        return response({ success: false, message: '缺少密钥' }, 422);
      }
      values[patch.key] = patch.value;
      return response({ success: true, data: { updated: true } });
    }
    return response({ success: false, message: '未找到' }, 404);
  }));

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(<QueryClientProvider client={client}><MemoryRouter><SystemSettingsPage /></MemoryRouter></QueryClientProvider>);
  return { patches, releaseSite: () => releaseSite?.() };
}

async function editKeys() {
  fireEvent.change(await screen.findByLabelText('Turnstile Site Key'), { target: { value: 'site-example' } });
  fireEvent.change(screen.getByLabelText('Turnstile Secret Key'), { target: { value: 'secret-example' } });
}

afterEach(() => vi.unstubAllGlobals());

describe('Turnstile 设置保存', () => {
  it('首次启用时先保存两个密钥，再启用开关', async () => {
    const { patches } = setup();
    await editKeys();
    fireEvent.click(screen.getByRole('switch', { name: '人机验证：关闭' }));
    fireEvent.click(screen.getByTestId('settings-save-turnstile'));
    await waitFor(() => expect(patches.map(({ key }) => key)).toEqual([
      'TurnstileSiteKey', 'TurnstileSecretKey', 'TurnstileCheckEnabled',
    ]));
    await waitFor(() => expect(screen.getByTestId('settings-save-turnstile')).toBeDisabled());
  });

  it('密钥保存失败时阻止启用，显示逐项结果并允许重试', async () => {
    const { patches } = setup({ failSecret: true });
    await editKeys();
    fireEvent.click(screen.getByRole('switch', { name: '人机验证：关闭' }));
    fireEvent.click(screen.getByTestId('settings-save-turnstile'));
    const alert = await screen.findByRole('alert');
    expect(within(alert).getByText('已生效：Turnstile Site Key')).toBeInTheDocument();
    expect(within(alert).getByText('失败：Turnstile Secret Key')).toBeInTheDocument();
    expect(within(alert).getByText('未提交：人机验证')).toBeInTheDocument();
    expect(alert).not.toHaveTextContent('测试失败信息');
    expect(patches.map(({ key }) => key)).toEqual(['TurnstileSiteKey', 'TurnstileSecretKey']);
    fireEvent.click(screen.getByTestId('settings-save-turnstile'));
    await waitFor(() => expect(patches.map(({ key }) => key)).toEqual([
      'TurnstileSiteKey', 'TurnstileSecretKey', 'TurnstileSecretKey', 'TurnstileCheckEnabled',
    ]));
  });

  it('保存期间的新编辑保留为未保存内容', async () => {
    const { patches, releaseSite } = setup({ pauseSite: true });
    await editKeys();
    fireEvent.click(screen.getByRole('switch', { name: '人机验证：关闭' }));
    fireEvent.click(screen.getByTestId('settings-save-turnstile'));
    await waitFor(() => expect(patches).toHaveLength(1));
    fireEvent.change(screen.getByLabelText('Turnstile Site Key'), { target: { value: 'later-edit' } });
    releaseSite();
    await waitFor(() => expect(patches).toHaveLength(3));
    await waitFor(() => expect(screen.getByTestId('settings-save-turnstile')).toBeEnabled());
    expect(screen.getByLabelText('Turnstile Site Key')).toHaveValue('later-edit');
    expect(patches[0].value).toBe('site-example');
  });

  it('启用失败时保留已保存密钥，重试只提交开关', async () => {
    const { patches } = setup({ failEnable: true });
    await editKeys();
    fireEvent.click(screen.getByRole('switch', { name: '人机验证：关闭' }));
    fireEvent.click(screen.getByTestId('settings-save-turnstile'));
    const alert = await screen.findByRole('alert');
    expect(within(alert).getByText('已生效：Turnstile Site Key、Turnstile Secret Key')).toBeInTheDocument();
    expect(within(alert).getByText('失败：人机验证')).toBeInTheDocument();
    fireEvent.click(screen.getByTestId('settings-save-turnstile'));
    await waitFor(() => expect(patches.map(({ key }) => key)).toEqual([
      'TurnstileSiteKey', 'TurnstileSecretKey', 'TurnstileCheckEnabled', 'TurnstileCheckEnabled',
    ]));
  });

  it('已有密钥时可以只启用开关', async () => {
    const { patches } = setup({ configured: true });
    fireEvent.click(await screen.findByRole('switch', { name: '人机验证：关闭' }));
    fireEvent.click(screen.getByTestId('settings-save-turnstile'));
    await waitFor(() => expect(patches.map(({ key }) => key)).toEqual(['TurnstileCheckEnabled']));
  });

  it('关闭验证并修改密钥时先关闭开关', async () => {
    const { patches } = setup({ enabled: true });
    await screen.findByLabelText('Turnstile Site Key');
    fireEvent.change(screen.getByLabelText('Turnstile Site Key'), { target: { value: 'replacement-site' } });
    fireEvent.click(screen.getByRole('switch', { name: '人机验证：开启' }));
    fireEvent.click(screen.getByTestId('settings-save-turnstile'));
    await waitFor(() => expect(patches.map(({ key }) => key)).toEqual([
      'TurnstileCheckEnabled', 'TurnstileSiteKey',
    ]));
  });
});
