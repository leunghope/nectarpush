import { randomBytes } from 'node:crypto';
import { expect, test, type Page, type Route } from '@playwright/test';
import type { Channel, User } from '@nectarpush/shared';

// 用 API 替身稳定控制延迟与失败，所有 API 请求均拦截，无需凭据。
test.use({ storageState: { cookies: [], origins: [] }, trace: 'off', screenshot: 'off', video: 'off' });

type Write = { path: string; body: Record<string, unknown> };

function deferred() {
  let resolve = () => {};
  const promise = new Promise<void>((done) => { resolve = done; });
  return { promise, resolve };
}

function makeUser(id: number, username: string): User {
  return {
    id, username, display_name: username + ' 显示名', role: 'user', status: 'active',
    permissions: { send_email_to_others: false, save_message: true },
    must_change_password: false, deleted_at: null, created_at: '2027-01-01T00:00:00Z',
    email: null, default_channel: null,
  };
}

async function spaNavigate(page: Page, path: string) {
  await page.evaluate((to) => {
    const state = window.history.state ?? {};
    const idx = (state.idx ?? 0) + 1;
    window.history.pushState({ ...state, idx, key: 's1-' + idx }, '', to);
    window.dispatchEvent(new PopStateEvent('popstate', { state: window.history.state }));
  }, path);
}

async function mockForms(page: Page) {
  const users = new Map([[11, makeUser(11, 's1_alpha')], [12, makeUser(12, 's1_beta')]]);
  const channels = new Map<number, Channel>([21, 22].map((id): [number, Channel] => [id, {
    id, name: 's1_saved_' + id, type: 'none', description: '', enabled: true,
    config: {}, created_at: '2027-01-01T00:00:00Z',
  }]));
  const mock = {
    writes: [] as Write[],
    userPatchGate: undefined as Promise<void> | undefined,
    userPatchStatus: 200,
  };
  const ok = (route: Route, data: unknown) => route.fulfill({ json: { success: true, data } });
  await page.route('**/api/**', async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    const method = request.method();
    if (method !== 'GET') mock.writes.push({ path, body: request.postDataJSON() ?? {} });
    if (path === '/api/me') return ok(route, { ...makeUser(1, 's1_actor'), role: 'root' });
    if (path === '/api/public/branding') return ok(route, { site_name: 'S1 表单回归', site_name_en: 'NectarPush', icon: '' });
    if (path === '/api/public/announcement') return ok(route, { content: '' });
    if (path === '/api/events') return route.fulfill({ contentType: 'text/event-stream', body: ': s1\n\n' });
    if (path === '/api/channels/types') return ok(route, { items: [{
      type: 'none', display_name: '模拟通道', status: 'core', hidden: false,
      capabilities: { title: false, content: false, description: false, url: false, markdown: false, to: false, to_mode: 'none' },
      config_schema: { fields: [] },
    }] });
    if (/^\/api\/users\/\d+\/oauth$/.test(path)) return ok(route, { items: [] });
    const userMatch = path.match(/^\/api\/users\/(\d+)$/);
    if (userMatch) {
      const id = Number(userMatch[1]);
      const user = users.get(id)!;
      if (method === 'GET') return ok(route, user);
      if (method === 'PATCH') {
        const body = request.postDataJSON();
        await mock.userPatchGate;
        if (mock.userPatchStatus !== 200) return route.fulfill({ status: 422, json: { success: false, message: 'S1 模拟保存失败' } });
        const saved = {
          ...user, username: body.username, display_name: body.display_name,
          must_change_password: body.password ? true : user.must_change_password,
        };
        users.set(id, saved);
        // 与真实 PATCH 一致，返回完整 UserEnvelope.data，不回显密码。
        return ok(route, saved);
      }
    }
    const channelMatch = path.match(/^\/api\/channels\/(\d+)$/);
    if (channelMatch) {
      if (method === 'GET') return ok(route, channels.get(Number(channelMatch[1])));
      if (method === 'PATCH') return route.fulfill({ status: 422, json: { success: false, message: 'S1 模拟保存失败' } });
    }
    // 未声明的接口直接中止，避免意外访问真实 API。
    return route.abort();
  });
  return mock;
}

test.beforeEach(async ({ baseURL }) => {
  const host = new URL(baseURL ?? 'http://127.0.0.1:3100').hostname;
  expect(['127.0.0.1', 'localhost', '[::1]'].includes(host), 'S1 用例仅允许本机服务').toBe(true);
});

test('S1 用户草稿按 ID 隔离，A → B → A 与编辑转新建无串写', async ({ page }) => {
  const mock = await mockForms(page);
  await page.goto('/users/11/edit');
  await expect(page.locator('#u-username')).toHaveValue('s1_alpha');
  await page.locator('#u-username').fill('alpha_draft');
  await page.locator('#u-display').fill('A 草稿');
  await page.locator('#u-password').fill(randomBytes(8).toString('hex'));
  await spaNavigate(page, '/users/12/edit');
  await expect(page.locator('#u-username')).toHaveValue('s1_beta');
  await expect(page.locator('#u-display')).toHaveValue('s1_beta 显示名');
  expect((await page.locator('#u-password').inputValue()).length === 0).toBe(true);
  await expect(page.getByText('未保存更改', { exact: true })).toHaveCount(0);
  await page.getByRole('button', { name: '保存用户', exact: true }).click();
  await expect.poll(() => mock.writes.length).toBe(1);
  expect(mock.writes[0].path).toBe('/api/users/12');
  expect(mock.writes[0].body.username === 's1_beta' && mock.writes[0].body.password === undefined).toBe(true);
  await spaNavigate(page, '/users/11/edit');
  await expect(page.locator('#u-username')).toHaveValue('s1_alpha');
  await spaNavigate(page, '/users/new');
  await expect(page.locator('#u-username')).toHaveValue('');
  await expect(page.locator('#u-display')).toHaveValue('');
  expect((await page.locator('#u-password').inputValue()).length === 0).toBe(true);
});

test('S1 用户提交值冻结，新编辑保留未保存标识，二次保存清除标识', async ({ page }) => {
  const mock = await mockForms(page);
  const gate = deferred();
  mock.userPatchGate = gate.promise;
  const firstPassword = randomBytes(8).toString('hex');
  const nextPassword = randomBytes(8).toString('hex');
  try {
    await page.goto('/users/11/edit');
    await expect(page.locator('#u-username')).toHaveValue('s1_alpha');
    await page.locator('#u-username').fill('saved_first');
    await page.locator('#u-display').fill('首次提交');
    await page.locator('#u-password').fill(firstPassword);
    await page.getByRole('button', { name: '保存用户', exact: true }).click();
    await expect.poll(() => mock.writes.length).toBe(1);
    await page.locator('#u-username').fill('saved_next');
    await page.locator('#u-display').fill('后续编辑');
    await page.locator('#u-password').fill(nextPassword);
    expect(mock.writes[0].body.username === 'saved_first' && mock.writes[0].body.display_name === '首次提交' && mock.writes[0].body.password === firstPassword).toBe(true);
    gate.resolve();
    await expect(page.getByRole('button', { name: '保存用户', exact: true })).toBeEnabled();
    await expect(page.locator('#u-username')).toHaveValue('saved_next');
    await expect(page.locator('#u-display')).toHaveValue('后续编辑');
    expect(await page.locator('#u-password').inputValue() === nextPassword).toBe(true);
    await expect(page.getByText('未保存更改', { exact: true })).toBeVisible();
    await page.getByRole('button', { name: '保存用户', exact: true }).click();
    await expect.poll(() => mock.writes.length).toBe(2);
    await expect(page.getByText('未保存更改', { exact: true })).toHaveCount(0);
    expect((await page.locator('#u-password').inputValue()).length === 0).toBe(true);
  } finally {
    gate.resolve();
  }
});

test('S1 用户逐字段推进已保存基线，单独的新显示名编辑保持未保存', async ({ page }) => {
  const mock = await mockForms(page);
  const gate = deferred();
  mock.userPatchGate = gate.promise;
  try {
    await page.goto('/users/11/edit');
    await expect(page.locator('#u-username')).toHaveValue('s1_alpha');
    await page.locator('#u-username').fill(' saved_first ');
    await page.locator('#u-display').fill('已提交显示名');
    await page.getByRole('button', { name: '保存用户', exact: true }).click();
    await expect.poll(() => mock.writes.length).toBe(1);
    await page.locator('#u-display').fill('后续单字段编辑');
    gate.resolve();
    await expect(page.getByRole('button', { name: '保存用户', exact: true })).toBeEnabled();
    await expect(page.locator('#u-username')).toHaveValue('saved_first');
    await expect(page.locator('#u-display')).toHaveValue('后续单字段编辑');
    await expect(page.getByText('未保存更改', { exact: true })).toBeVisible();
    await page.locator('#u-display').fill('已提交显示名');
    await expect(page.getByText('未保存更改', { exact: true })).toHaveCount(0);
    await page.locator('#u-username').fill('s1_alpha');
    await expect(page.getByText('未保存更改', { exact: true })).toBeVisible();
  } finally {
    gate.resolve();
  }
});

test('S1 用户保存失败保留全部输入与未保存标识', async ({ page }) => {
  const mock = await mockForms(page);
  mock.userPatchStatus = 422;
  const password = randomBytes(8).toString('hex');
  await page.goto('/users/11/edit');
  await expect(page.locator('#u-username')).toHaveValue('s1_alpha');
  await page.locator('#u-username').fill('failed_draft');
  await page.locator('#u-display').fill('失败后保留');
  await page.locator('#u-password').fill(password);
  await page.getByRole('button', { name: '保存用户', exact: true }).click();
  await expect(page.getByText('S1 模拟保存失败', { exact: true })).toBeVisible();
  await expect(page.locator('#u-username')).toHaveValue('failed_draft');
  await expect(page.locator('#u-display')).toHaveValue('失败后保留');
  expect(await page.locator('#u-password').inputValue() === password).toBe(true);
  await expect(page.getByText('未保存更改', { exact: true })).toBeVisible();
  expect(mock.writes.length).toBe(1);
});

for (const responseStatus of [200, 422]) {
  test('S1 用户旧访问响应不污染 A → B → A 新草稿，状态 ' + responseStatus, async ({ page }) => {
    const mock = await mockForms(page);
    const gate = deferred();
    mock.userPatchGate = gate.promise;
    mock.userPatchStatus = responseStatus;
    const password = randomBytes(8).toString('hex');
    try {
      await page.goto('/users/11/edit');
      await expect(page.locator('#u-username')).toHaveValue('s1_alpha');
      await page.locator('#u-display').fill('旧访问提交');
      await page.getByRole('button', { name: '保存用户', exact: true }).click();
      await expect.poll(() => mock.writes.length).toBe(1);
      await spaNavigate(page, '/users/12/edit');
      await expect(page.locator('#u-username')).toHaveValue('s1_beta');
      await spaNavigate(page, '/users/11/edit');
      await expect(page.locator('#u-username')).toHaveValue('s1_alpha');
      await page.locator('#u-display').fill('新访问草稿');
      await page.locator('#u-password').fill(password);
      const response = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/users/11' && r.request().method() === 'PATCH');
      gate.resolve();
      await response;
      await expect(page.locator('#u-display')).toHaveValue('新访问草稿');
      expect(await page.locator('#u-password').inputValue() === password).toBe(true);
      await expect(page.getByText('未保存更改', { exact: true })).toBeVisible();
      await expect(page.getByText('S1 模拟保存失败', { exact: true })).toHaveCount(0);
      expect(mock.writes[0].path).toBe('/api/users/11');
    } finally {
      gate.resolve();
    }
  });
}

test('S1 手填令牌确认已保存目标，重复点击一次确认，取消零请求', async ({ page }) => {
  const mock = await mockForms(page);
  await page.goto('/channels/21/edit');
  await expect(page.locator('#ch-name')).toHaveValue('s1_saved_21');
  await page.locator('#ch-name').fill('未保存新名');
  await page.locator('#ch-token').fill(randomBytes(16).toString('hex'));
  await page.getByRole('button', { name: '保存配置', exact: true }).evaluate((button: HTMLButtonElement) => { button.click(); button.click(); });
  const dialog = page.getByRole('dialog', { name: '替换通道令牌' });
  await expect(page.getByRole('dialog')).toHaveCount(1);
  await expect(dialog).toContainText('s1_saved_21');
  await expect(dialog).not.toContainText('未保存新名');
  await expect(dialog).toContainText('立即失效');
  await expect(dialog).toContainText('401');
  await dialog.getByRole('button', { name: '取消', exact: true }).click();
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await expect(page.getByRole('button', { name: '保存配置', exact: true })).toBeEnabled();
  expect(mock.writes.length).toBe(0);
  await expect(page.locator('#ch-name')).toHaveValue('未保存新名');
  expect((await page.locator('#ch-token').inputValue()).length > 0).toBe(true);
});

test('S1 手填令牌确认后读取最新编辑，一次 PATCH 且失败保留', async ({ page }) => {
  const mock = await mockForms(page);
  const token = randomBytes(16).toString('hex');
  await page.goto('/channels/21/edit');
  await expect(page.locator('#ch-name')).toHaveValue('s1_saved_21');
  await page.locator('#ch-token').fill(randomBytes(16).toString('hex'));
  await page.getByRole('button', { name: '保存配置', exact: true }).click();
  const dialog = page.getByRole('dialog', { name: '替换通道令牌' });
  await expect(dialog).toBeVisible();
  // 构造确认尚未结束时，表单收到新编辑的边界。
  await page.locator('#ch-name').fill('确认期间新名');
  await page.locator('#ch-desc').fill('确认期间说明');
  await page.locator('#ch-token').fill(token);
  expect(mock.writes.length).toBe(0);
  await dialog.getByRole('button', { name: '替换并保存', exact: true }).click();
  await expect(page.getByText('S1 模拟保存失败', { exact: true })).toBeVisible();
  await expect(page.getByRole('dialog')).toHaveCount(0);
  expect(mock.writes.length).toBe(1);
  const write = mock.writes[0];
  expect(write.path).toBe('/api/channels/21');
  expect(write.body.name === '确认期间新名' && write.body.description === '确认期间说明' && write.body.token === token).toBe(true);
  expect(await page.locator('#ch-token').inputValue() === token).toBe(true);
  await expect(page.locator('#ch-name')).toHaveValue('确认期间新名');
});

test('S1 重新生成取消零请求，令牌留空保存零确认', async ({ page }) => {
  const mock = await mockForms(page);
  await page.goto('/channels/21/edit');
  await expect(page.locator('#ch-name')).toHaveValue('s1_saved_21');
  await page.getByRole('button', { name: '重新生成', exact: true }).click();
  const dialog = page.getByRole('dialog', { name: '重新生成通道令牌' });
  await expect(dialog).toContainText('s1_saved_21');
  await expect(dialog).toContainText('立即失效');
  await dialog.getByRole('button', { name: '取消', exact: true }).click();
  await expect(page.getByRole('dialog')).toHaveCount(0);
  expect(mock.writes.length).toBe(0);
  await page.locator('#ch-desc').fill('普通配置修改');
  await page.getByRole('button', { name: '保存配置', exact: true }).click();
  await expect(page.getByText('S1 模拟保存失败', { exact: true })).toBeVisible();
  await expect(page.getByRole('dialog')).toHaveCount(0);
  expect(mock.writes.length).toBe(1);
  expect(mock.writes[0].body.token === undefined).toBe(true);
});

test('S1 手填令牌确认期间 A → B → A 后确认零请求', async ({ page }) => {
  const mock = await mockForms(page);
  await page.goto('/channels/21/edit');
  await expect(page.locator('#ch-name')).toHaveValue('s1_saved_21');
  await page.locator('#ch-token').fill(randomBytes(16).toString('hex'));
  await page.getByRole('button', { name: '保存配置', exact: true }).click();
  const dialog = page.getByRole('dialog', { name: '替换通道令牌' });
  await expect(dialog).toBeVisible();
  await spaNavigate(page, '/channels/22/edit');
  await expect(page.locator('#ch-name')).toHaveValue('s1_saved_22');
  await spaNavigate(page, '/channels/21/edit');
  await expect(page.locator('#ch-name')).toHaveValue('s1_saved_21');
  await dialog.getByRole('button', { name: '替换并保存', exact: true }).click();
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await expect(page.getByRole('button', { name: '保存配置', exact: true })).toBeEnabled();
  expect(mock.writes.length).toBe(0);
});
