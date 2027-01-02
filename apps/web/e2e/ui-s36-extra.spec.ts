import { mkdir } from 'node:fs/promises';
import { join } from 'node:path';
import { expect, test, type Browser, type Page } from '@playwright/test';
import { BASE, ROOT_STATE } from './helpers';

test.use({ storageState: ROOT_STATE, trace: 'off', screenshot: 'off', video: 'off' });

type View = {
  name: string;
  path: string;
  ready: (page: Page) => Promise<void>;
};

const emptyState = { cookies: [], origins: [] };
const output = process.env.NP_UI_S36_EVIDENCE;

async function captureViews(browser: Browser, views: View[], authenticated: boolean) {
  if (!output) throw new Error('请设置 NP_UI_S36_EVIDENCE 截图目录');
  const base = new URL(BASE);
  expect(['localhost', '127.0.0.1', '[::1]']).toContain(base.hostname);
  await mkdir(output, { recursive: true });

  for (const [width, height] of [[1280, 800], [390, 844]]) {
    for (const theme of ['light', 'dark'] as const) {
      const context = await browser.newContext({
        baseURL: BASE,
        storageState: authenticated ? ROOT_STATE : emptyState,
        viewport: { width, height },
        locale: 'zh-CN',
        extraHTTPHeaders: { 'x-forwarded-for': '10.77.31.1' },
      });
      try {
        await context.route('**/*', async (route) => {
          if (new URL(route.request().url()).origin === base.origin) await route.continue();
          else await route.abort();
        });
        await context.addInitScript((value) => localStorage.setItem('np-theme', value), theme);
        const page = await context.newPage();
        for (const view of views) {
          await page.goto(view.path);
          await view.ready(page);
          await expect(page.locator('html')).toHaveAttribute('data-theme', theme);
          await page.evaluate(() => document.fonts.ready);
          await page.mouse.move(0, 0);
          await page.screenshot({
            path: join(output, 'extra-' + view.name + '-' + width + '-' + theme + '.png'),
            fullPage: true,
            animations: 'disabled',
            maskColor: theme === 'dark' ? '#54534b' : '#cec8ba',
            mask: [page.locator('pre, code, input, textarea, .mono, .webhook-address, #wh-trigger, [data-label="短链"]')],
          });
        }
      } finally {
        await context.close();
      }
    }
  }
}

test('S3-S6 真实数据页面的多状态视觉覆盖', async ({ browser, page }) => {
  test.setTimeout(180_000);
  test.skip(!output, '设置 NP_UI_S36_EVIDENCE 后生成截图');
  const base = new URL(BASE);
  expect(['localhost', '127.0.0.1', '[::1]']).toContain(base.hostname);
  const suffix = crypto.randomUUID().replace(/-/g, '').slice(0, 8);
  const firstName = 's36a-' + suffix;
  const secondName = 's36b-' + suffix;
  const groupName = 's36g-' + suffix;
  const webhookName = 's36w-' + suffix;
  const username = 's36' + suffix;

  async function createChannel(name: string) {
    const response = await page.request.post('/api/channels', {
      data: { type: 'none', name, config: {}, enabled: true },
    });
    expect(response.status()).toBe(200);
    return (await response.json()).data.id as number;
  }

  const firstId = await createChannel(firstName);
  const secondId = await createChannel(secondName);
  const group = await page.request.post('/api/channels', {
    data: { type: 'group', name: groupName, config: { other: firstId + ',' + secondId }, enabled: true },
  });
  expect(group.status()).toBe(200);
  const disable = await page.request.patch('/api/channels/' + secondId, {
    data: { status_only: true, enabled: false },
  });
  expect(disable.status()).toBe(200);

  const webhook = await page.request.post('/api/webhooks', {
    data: { name: webhookName, target_channel: firstName, extract_rule: {}, construct_rule: { title: '视觉测试' } },
  });
  expect(webhook.status()).toBe(200);
  const webhookId = (await webhook.json()).data.id as number;
  const user = await page.request.post('/api/users', {
    data: { username, password: crypto.randomUUID().slice(0, 16), role: 'user' },
  });
  expect(user.status()).toBe(200);
  const userId = (await user.json()).data.id as number;

  const title = 'S36 visual ' + suffix;
  const sent = await page.request.post('/api/messages', {
    data: { channel: groupName, title, content: '视觉测试消息' },
  });
  expect(sent.status()).toBe(200);
  const sentData = (await sent.json()).data as { uuid: string; status: string };
  expect(sentData.status).toBe('partial');
  const list = await page.request.get('/api/messages?keyword=' + encodeURIComponent(title) + '&page_size=10');
  expect(list.status()).toBe(200);
  const items = (await list.json()).data.items as Array<{ id: number; uuid: string }>;
  const message = items.find((item) => item.uuid === sentData.uuid);
  expect(message).toBeDefined();

  const views: View[] = [
    { name: 'message-partial', path: '/messages/' + message!.id, ready: async (p) => {
      await expect(p.getByRole('heading', { name: '投递明细' })).toBeVisible();
      const rows = p.locator('.data-table tbody tr');
      await expect(rows.filter({ hasText: firstName }).getByText('成功', { exact: true })).toBeVisible();
      await expect(rows.filter({ hasText: secondName }).getByText('失败', { exact: true })).toBeVisible();
    } },
    { name: 'channels-populated', path: '/channels', ready: async (p) => {
      await expect(p.getByRole('heading', { name: '消息通道' })).toBeVisible();
      await expect(p.getByText(firstName, { exact: true }).first()).toBeVisible();
      await expect(p.getByText(secondName, { exact: true }).first()).toBeVisible();
    } },
    { name: 'webhooks-populated', path: '/webhooks', ready: async (p) => {
      await expect(p.getByRole('heading', { name: 'Webhook', exact: true })).toBeVisible();
      await expect(p.getByRole('row').filter({ hasText: webhookName })).toBeVisible();
    } },
    { name: 'webhook-edit', path: '/webhooks/' + webhookId + '/edit', ready: async (p) => {
      await expect(p.getByRole('heading', { name: '编辑 Webhook' })).toBeVisible();
      await expect(p.locator('#wh-name')).toHaveValue(webhookName);
      await expect(p.locator('#wh-trigger')).toBeVisible();
    } },
    { name: 'user-edit', path: '/users/' + userId + '/edit', ready: async (p) => {
      await expect(p.getByRole('heading', { name: '编辑用户' })).toBeVisible();
      await expect(p.locator('#u-username')).toHaveValue(username);
      await expect(p.getByRole('heading', { name: '权限与状态' })).toBeVisible();
    } },
  ];
  await captureViews(browser, views, true);
});

test('S3-S6 匿名认证与公开消息空状态视觉覆盖', async ({ browser }) => {
  test.setTimeout(180_000);
  test.skip(!output, '设置 NP_UI_S36_EVIDENCE 后生成截图');
  const views: View[] = [
    { name: 'login', path: '/login', ready: async (p) => { await expect(p.getByRole('heading', { name: '欢迎回来' })).toBeVisible(); } },
    { name: 'register', path: '/register', ready: async (p) => { await expect(p.getByRole('heading', { name: '创建账号' })).toBeVisible(); } },
    { name: 'reset', path: '/reset', ready: async (p) => { await expect(p.getByRole('heading', { name: '找回密码' })).toBeVisible(); } },
    { name: 'reset-confirm', path: '/reset/confirm', ready: async (p) => { await expect(p.getByRole('heading', { name: '设置新密码' })).toBeVisible(); } },
    { name: 'oauth-error', path: '/oauth/callback?error=access_denied', ready: async (p) => {
      await expect(p.getByRole('heading', { name: '无法完成登录' })).toBeVisible();
      await expect(p.getByRole('alert')).toBeVisible();
    } },
    { name: 'public-missing', path: '/message/00000000-0000-4000-8000-000000000000', ready: async (p) => {
      await expect(p.locator('.empty').getByRole('heading', { name: '消息不存在或已删除' })).toBeVisible();
    } },
  ];
  await captureViews(browser, views, false);
});
