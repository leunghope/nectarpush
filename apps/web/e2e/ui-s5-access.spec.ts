import { expect, test, type Page } from '@playwright/test';

// 所有 API 均由本地替身处理，未知请求直接中止。
test.use({ storageState: { cookies: [], origins: [] }, trace: 'off', screenshot: 'off', video: 'off' });

const actor = {
  id: 1, username: 's5_root', display_name: '管理员', role: 'root', status: 'active',
  permissions: { send_email_to_others: false, save_message: true },
  must_change_password: false, deleted_at: null, created_at: '2027-01-01T00:00:00Z',
  email: null, default_channel: null,
};

async function mockApi(page: Page, authenticated = false) {
  await page.route('**/*', (route) => {
    const host = new URL(route.request().url()).hostname;
    return ['127.0.0.1', 'localhost', '[::1]'].includes(host) ? route.continue() : route.abort();
  });
  await page.route('**/api/**', async (route) => {
    const path = new URL(route.request().url()).pathname;
    const ok = (data: unknown) => route.fulfill({ json: { success: true, data } });
    if (path === '/api/me') {
      return authenticated ? ok(actor) : route.fulfill({ status: 401, json: { success: false, message: '未登录' } });
    }
    if (path === '/api/public/branding') return ok({ site_name: 'S5 测试', site_name_en: 'NectarPush', icon: '' });
    if (path === '/api/public/announcement') return ok({ content: '' });
    if (path === '/api/auth/oauth/providers') return ok({ items: [] });
    if (path === '/api/public/turnstile-sitekey') return ok({ enabled: false, site_key: '' });
    if (path === '/api/events') return route.fulfill({ contentType: 'text/event-stream', body: ': s5\n\n' });
    if (path === '/api/users') return ok({ items: [{ ...actor, id: 2, username: 's5_user', role: 'user' }], page: { page: 1, total: 1, total_pages: 1, page_size: 10 } });
    if (path === '/api/messages/s5-public') return ok({ uuid: 's5-public', title: '长标题'.repeat(60), content: '内容'.repeat(120), render_mode: 'text', created_at: '2027-01-01T00:00:00Z', url: '' });
    return route.abort();
  });
}

test.beforeEach(async ({ baseURL }) => {
  const host = new URL(baseURL ?? 'http://127.0.0.1:3100').hostname;
  expect(['127.0.0.1', 'localhost', '[::1]']).toContain(host);
});

test('登录空表单键盘提交时关联错误，修正字段后移除对应标记', async ({ page }) => {
  await mockApi(page);
  await page.goto('/login');
  const username = page.getByLabel('用户名');
  const password = page.getByLabel('密码', { exact: true });
  await username.press('Enter');
  await expect(page.getByRole('alert')).toContainText('请输入用户名和密码');
  await expect(username).toHaveAttribute('aria-invalid', 'true');
  await expect(password).toHaveAttribute('aria-describedby', 'auth-form-error');
  await username.fill('s5_user');
  await expect(username).not.toHaveAttribute('aria-invalid', 'true');
  await expect(password).toHaveAttribute('aria-invalid', 'true');
});

test('重置密码不一致时标记确认字段，可用键盘切换密码可见性', async ({ page }) => {
  await mockApi(page);
  await page.goto('/reset/confirm');
  await page.getByLabel('邮箱').fill('s5@example.test');
  await page.locator('#token').fill('local-test-token');
  await page.locator('#new-password').fill('local-test-password');
  await page.getByLabel('确认新密码').fill('different-password');
  await page.getByLabel('确认新密码').press('Enter');
  await expect(page.getByRole('alert')).toContainText('两次输入的新密码不一致');
  await expect(page.getByLabel('确认新密码')).toHaveAttribute('aria-describedby', 'auth-form-error');
  const toggle = page.getByRole('button', { name: '显示', exact: true });
  await toggle.focus();
  await page.keyboard.press('Enter');
  await expect(page.locator('#new-password')).toHaveAttribute('type', 'text');
});

test('用户列表的数据单元格包含对应表头', async ({ page }) => {
  await mockApi(page, true);
  await page.goto('/users');
  const table = page.locator('table.responsive-table');
  const row = table.locator('tbody tr').filter({ hasText: 's5_user' });
  await expect(row.locator('td')).toHaveCount(6);
  for (const label of ['用户名', '邮箱', '角色', '状态', '创建时间', '操作']) {
    await expect(row.locator('td[data-label="' + label + '"]')).toHaveCount(1);
  }
  await expect(row.locator('.record-title')).toHaveAttribute('data-label', '用户名');
  await expect(row.locator('.record-status')).toHaveAttribute('data-label', '状态');
  await expect(row.locator('.record-actions')).toHaveAttribute('data-label', '操作');
});

test('窄屏公开消息长文本和认证输入组不造成页面横向溢出', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 720 });
  await mockApi(page);
  await page.goto('/message/s5-public');
  await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  await page.goto('/register');
  await expect(page.getByRole('button', { name: '获取验证码' })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
});
