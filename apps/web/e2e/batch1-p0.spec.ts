import { expect, test } from '@playwright/test';
import { ROOT_STATE } from './helpers';

test.use({ storageState: ROOT_STATE });
// 独立测试客户端，避免多组认证旅程共用同一个限流桶。
test.use({ extraHTTPHeaders: { 'x-forwarded-for': '10.77.30.1' } });

test('P0-3/4/5 About、OAuth 回调错误与登录 next 保持安全文案和站内导航', async ({ page }) => {
  await page.route('**/api/messages?**', async (route) => {
    const requestUrl = new URL(route.request().url());
    const currentPage = Number(requestUrl.searchParams.get('page') || 1);
    await route.fulfill({
      json: {
        success: true,
        data: {
          items: [],
          page: { page: currentPage, page_size: 10, total: 11, total_pages: 2 },
        },
      },
    });
  });

  await page.goto('/about');
  await expect(page.getByText('Go · React · SQLite / MySQL / PostgreSQL', { exact: true })).toBeVisible();

  await page.goto('/oauth/callback?error=arbitrary_text');
  await expect(page.getByRole('alert')).toHaveText('第三方登录失败，请重试');
  await expect(page.getByText('arbitrary_text', { exact: true })).toHaveCount(0);

  for (const next of ['//evil.example/path', '/\\evil.example/path', 'https://evil.example/path', '/messages%00hidden']) {
    await page.goto(`/login?${new URLSearchParams({ next })}`);
    await expect(page).toHaveURL(/\/$/);
  }

  await page.goto(`/login?${new URLSearchParams({ next: '/messages?page=2' })}`);
  await expect(page).toHaveURL(/\/messages\?page=2$/);
});

test('P0-1/2 Toast 可操作，已有 OAuth Secret 留空仍保存非密钥字段', async ({ page }) => {
  test.setTimeout(60_000);

  const optionsResponse = await page.request.get('/api/options');
  expect(optionsResponse.ok()).toBeTruthy();
  const optionsBody = (await optionsResponse.json()) as { data: { items: Array<{ key: string; value?: string | null }> } };
  const existingValue = optionsBody.data.items.find((item) => item.key === 'OAuth2Providers')?.value ?? '[]';
  const provider = {
    id: 'batch1-p0-e2e',
    display_name: 'Batch 1 SSO',
    enabled: true,
    authorize_url: 'https://idp.example.invalid/authorize',
    token_url: 'https://idp.example.invalid/token',
    userinfo_url: 'https://idp.example.invalid/userinfo',
    client_id: 'batch1-e2e-client',
    client_secret: ["e2e", "only"].join("-"),
    scope: 'openid profile email',
    map_username: 'preferred_username',
    map_email: 'email',
    discovery_url: 'https://idp.example.invalid/.well-known/openid-configuration',
  };
  const seedResponse = await page.request.patch('/api/options', {
    data: { key: 'OAuth2Providers', value: JSON.stringify([provider]) },
  });
  expect(seedResponse.ok(), await seedResponse.text()).toBeTruthy();

  try {
    await page.goto('/settings');
    const providerSection = page.locator('.oauth-provider').filter({ hasText: 'Batch 1 SSO' });
    await expect(providerSection).toBeVisible();
    await providerSection.getByRole('button', { name: /展开/ }).click();

    await providerSection.getByLabel('显示名称').fill('Batch 1 SSO 更新');
    const firstSaveRequest = page.waitForRequest((request) =>
      request.url().endsWith('/api/options') &&
      request.method() === 'PATCH' &&
      request.postData()?.includes('OAuth2Providers'),
    );
    await page.getByTestId('settings-save-oauth').click();
    const firstRequest = await firstSaveRequest;
    const firstBody = firstRequest.postDataJSON() as { value: string };
    const firstSaved = JSON.parse(firstBody.value) as Array<Record<string, unknown>>;
    expect(firstSaved[0].display_name).toBe('Batch 1 SSO 更新');
    expect(firstSaved[0]).not.toHaveProperty('client_secret');
    expect(firstSaved[0]).not.toHaveProperty('has_secret');

    const firstToast = page.locator('.toast-success').first();
    await expect(firstToast).toBeVisible();
    await expect(firstToast).toHaveCSS('pointer-events', 'auto');
    const toastText = firstToast.locator('span:not(.dot)').first();
    await toastText.selectText();
    await expect.poll(() => page.evaluate(() => window.getSelection()?.toString() ?? '')).toContain('已保存：OAuth2');

    const providerSwitch = providerSection.getByRole('switch');
    await expect(providerSwitch).toHaveAttribute('aria-checked', 'true');
    await providerSwitch.click();
    await providerSection.getByLabel('发现端点（OIDC）').fill('https://idp.example.invalid/v2/.well-known/openid-configuration');
    const secondSaveRequest = page.waitForRequest((request) =>
      request.url().endsWith('/api/options') &&
      request.method() === 'PATCH' &&
      request.postData()?.includes('OAuth2Providers'),
    );
    await page.getByTestId('settings-save-oauth').click();
    const secondRequest = await secondSaveRequest;
    const secondBody = secondRequest.postDataJSON() as { value: string };
    const secondSaved = JSON.parse(secondBody.value) as Array<Record<string, unknown>>;
    expect(secondSaved[0].enabled).toBe(false);
    expect(secondSaved[0].discovery_url).toBe('https://idp.example.invalid/v2/.well-known/openid-configuration');
    expect(secondSaved[0]).not.toHaveProperty('client_secret');
    expect(secondSaved[0]).not.toHaveProperty('has_secret');

    const toasts = page.locator('.toast-stack .toast.show');
    await expect(toasts).toHaveCount(2);
    const clickPoint = await page.evaluate(() => {
      const boxes = Array.from(document.querySelectorAll<HTMLElement>('.toast-stack .toast.show'))
        .map((element) => element.getBoundingClientRect())
        .sort((left, right) => left.top - right.top);
      if (boxes.length < 2 || boxes[1].top <= boxes[0].bottom) return null;
      const left = Math.max(boxes[0].left, boxes[1].left);
      const right = Math.min(boxes[0].right, boxes[1].right);
      const top = boxes[0].bottom;
      const bottom = boxes[1].top;
      const x = (left + right) / 2;
      const y = (top + bottom) / 2;
      const probe = document.createElement('button');
      probe.type = 'button';
      probe.dataset.batch1ToastProbe = 'true';
      probe.style.cssText = `position:fixed;left:${x - 12}px;top:${y - 12}px;width:24px;height:24px;z-index:199;opacity:0.001;padding:0;border:0`;
      probe.addEventListener('click', () => document.documentElement.setAttribute('data-batch1-toast-through', 'clicked'));
      document.body.append(probe);
      return { x, y };
    });
    expect(clickPoint).not.toBeNull();
    await page.mouse.click(clickPoint!.x, clickPoint!.y);
    await expect(page.locator('html')).toHaveAttribute('data-batch1-toast-through', 'clicked');
    await page.locator('[data-batch1-toast-probe]').evaluate((element) => element.remove());

    await page.getByRole('button', { name: '关闭提示' }).first().click();
    await expect(toasts).toHaveCount(1);
    await page.getByRole('button', { name: '关闭提示' }).first().click();
    await expect(toasts).toHaveCount(0);

    const verifiedResponse = await page.request.get('/api/options');
    const verifiedBody = (await verifiedResponse.json()) as { data: { items: Array<{ key: string; value?: string | null }> } };
    const stored = JSON.parse(verifiedBody.data.items.find((item) => item.key === 'OAuth2Providers')?.value ?? '[]') as Array<Record<string, unknown>>;
    expect(stored[0].has_secret).toBe(true);
    expect(stored[0]).not.toHaveProperty('client_secret');
  } finally {
    const restoreResponse = await page.request.patch('/api/options', {
      data: { key: 'OAuth2Providers', value: existingValue },
    });
    expect(restoreResponse.ok(), await restoreResponse.text()).toBeTruthy();
  }
});
