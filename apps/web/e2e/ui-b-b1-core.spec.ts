import { expect, test, type APIRequestContext, type Page } from '@playwright/test';
import { BASE, ROOT_STATE, createUser, setOption, storageStateFor } from './helpers';

/**
 * 工作包 B · B1 核心业务正确性（API 接入、令牌、用户权限、保存反馈）与 R2 返工回归。
 * 只使用本地受管服务与隔离数据；不向真实接收方发送消息，不在断言或日志中输出明文令牌。
 */
test.use({ storageState: ROOT_STATE });

/** 应用内切换路由：同一 Route 元素复用组件实例，不触发整页刷新。 */
async function spaNavigate(page: Page, to: string): Promise<void> {
  await page.evaluate((path) => {
    const current = (window.history.state ?? {}) as Record<string, unknown>;
    const idx = typeof current.idx === 'number' ? current.idx + 1 : 1;
    window.history.pushState({ ...current, idx, key: `ui-b-${idx}` }, '', path);
    window.dispatchEvent(new PopStateEvent('popstate', { state: window.history.state }));
  }, to);
}

/** 捕获 CopyButton 实际写入剪贴板的文本（不依赖系统剪贴板权限）。 */
async function captureClipboard(page: Page): Promise<void> {
  await page.addInitScript(() => {
    const store: string[] = [];
    (window as unknown as { __npCopied?: string[] }).__npCopied = store;
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: (text: string) => {
          store.push(text);
          return Promise.resolve();
        },
      },
    });
  });
}

async function copiedTexts(page: Page): Promise<string[]> {
  return page.evaluate(() => (window as unknown as { __npCopied?: string[] }).__npCopied ?? []);
}

async function createNoneChannel(request: APIRequestContext, name: string): Promise<number> {
  const res = await request.post('/api/channels', { data: { type: 'none', name } });
  expect(res.ok(), await res.text()).toBeTruthy();
  return (await res.json()).data.id as number;
}

type Deferred = { promise: Promise<void>; resolve: () => void };

function deferred(): Deferred {
  let resolve: () => void = () => {};
  const promise = new Promise<void>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

test('B1-01 推送设置：状态示例随部署前缀生成，复制内容与展示一致', async ({ page }) => {
  const options = (await (await page.request.get('/api/options')).json()).data.items as { key: string; value: string }[];
  const originalServer = options.find((o) => o.key === 'ServerAddress')?.value ?? '';
  await captureClipboard(page);
  try {
    await setOption(page.request, 'ServerAddress', 'https://push.example.com/nectar');
    await page.goto('/me/push');
    await expect(page.getByRole('heading', { name: '推送设置' })).toBeVisible();

    const status = page.locator('section#status');
    const pre = status.locator('pre.code-block');
    await expect(pre).toContainText('https://push.example.com/nectar/api/messages/{uuid}/status');
    const shown = (await pre.innerText()).trim();
    expect(shown).not.toContain('/push/');
    expect(shown).not.toContain('messageId');

    await status.getByRole('button', { name: '复制' }).click();
    const copied = (await copiedTexts(page)).slice(-1)[0] ?? '';
    expect(copied).toBe(shown);

    const start = page.locator('section#start');
    await expect(start).toContainText('ASYNC_NOT_ALLOWED');
    await expect(start).toContainText('async_pending');
    await expect(start).toContainText('unsaved');

    const asyncRow = page.locator('section#params tr', { hasText: 'async' });
    await expect(asyncRow).toContainText('string');
    const toRow = page.locator('section#params tr', { hasText: '接收目标' });
    await expect(toRow).toContainText('@all');

    await page.goto('/settings/other');
    await expect(page.getByRole('heading', { name: '其他设置' })).toBeVisible();
    await expect(page.getByRole('link', { name: '/docs' })).toHaveCount(0);
  } finally {
    await setOption(page.request, 'ServerAddress', originalServer);
  }
});

test('B1-02 个人令牌：取消零请求，确认后仅本次显示明文', async ({ page }) => {
  await page.request.post('/api/me/token');
  await page.goto('/me');
  const tokenSection = page.locator('section#token');
  await expect(tokenSection.getByTestId('masked-token')).toBeVisible();
  await expect(tokenSection.getByRole('button', { name: '复制' })).toHaveCount(0);
  await expect(tokenSection.getByRole('button', { name: /撤销/ })).toHaveCount(0);

  let posts = 0;
  page.on('request', (r) => {
    if (r.url().endsWith('/api/me/token') && r.method() === 'POST') posts += 1;
  });

  const button = tokenSection.getByRole('button', { name: '重新生成 Token' });
  await button.click();
  const dialog = page.getByRole('dialog', { name: '重新生成个人令牌' });
  await expect(dialog).toContainText('立即失效');
  await dialog.getByRole('button', { name: '取消' }).click();
  await expect(dialog).toHaveCount(0);
  expect(posts).toBe(0);

  await button.click();
  const confirmDialog = page.getByRole('dialog', { name: '重新生成个人令牌' });
  await confirmDialog.getByRole('button', { name: '重新生成' }).click();
  const fresh = tokenSection.getByTestId('new-token');
  await expect(fresh).toBeVisible();
  const value = (await fresh.innerText()).trim();
  expect(/^[a-f0-9]{32}$/.test(value), 'new token format').toBe(true);
  expect(posts).toBe(1);

  await page.goto('/');
  await page.goto('/me');
  await expect(page.locator('section#token').getByTestId('new-token')).toHaveCount(0);
  await expect(page.locator('section#token').getByTestId('masked-token')).toBeVisible();
});

test('B1-02 个人令牌：生成失败保留掩码与可重试状态', async ({ page }) => {
  await page.request.post('/api/me/token');
  await page.route('**/api/me/token', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ success: false, code: 'INTERNAL_ERROR', message: '模拟令牌生成失败' }),
      });
      return;
    }
    await route.continue();
  });
  await page.goto('/me');
  const tokenSection = page.locator('section#token');
  await expect(tokenSection.getByTestId('masked-token')).toBeVisible();
  await tokenSection.getByRole('button', { name: '重新生成 Token' }).click();
  const dialog = page.getByRole('dialog', { name: '重新生成个人令牌' });
  await dialog.getByRole('button', { name: '重新生成' }).click();
  await expect(tokenSection.getByText('模拟令牌生成失败')).toBeVisible();
  await expect(tokenSection.getByTestId('new-token')).toHaveCount(0);
  await expect(tokenSection.getByTestId('masked-token')).toBeVisible();
  await expect(tokenSection.getByRole('button', { name: '重新生成 Token' })).toBeEnabled();
});

test('B-R2-01 个人令牌：读取失败时禁止生成并提供重新读取', async ({ page }) => {
  let fail = true;
  await page.route('**/api/me/push', async (route) => {
    if (route.request().method() === 'GET' && fail) {
      await route.fulfill({
        status: 422,
        contentType: 'application/json',
        body: JSON.stringify({ success: false, code: 'VALIDATION_FAILED', message: '模拟令牌状态读取失败' }),
      });
      return;
    }
    await route.continue();
  });
  let posts = 0;
  page.on('request', (r) => {
    if (r.url().endsWith('/api/me/token') && r.method() === 'POST') posts += 1;
  });

  await page.goto('/me');
  const tokenSection = page.locator('section#token');
  await expect(tokenSection.getByText(/令牌状态读取失败/)).toBeVisible();
  await expect(tokenSection.getByRole('button', { name: /生成.*Token/ })).toBeDisabled();
  await expect(tokenSection.getByText(/已禁止生成或重新生成/)).toBeVisible();
  expect(posts).toBe(0);

  fail = false;
  await tokenSection.getByRole('button', { name: '重新读取令牌状态' }).click();
  await expect(tokenSection.getByRole('button', { name: /生成.*Token/ })).toBeEnabled();
  await expect(
    tokenSection.getByTestId('masked-token').or(tokenSection.getByText('尚未生成')),
  ).toBeVisible();
});

test('B-R2-01 个人令牌：确认不存在才直接首次生成，刚生成后再次生成仍需确认', async ({ page }) => {
  const payload = {
    success: true,
    message: '',
    data: {
      username: 'root',
      default_channel: null,
      token_masked: null,
      push_endpoint: 'http://127.0.0.1:3100/push/root',
      examples: {},
    },
  };
  await page.route('**/api/me/push', async (route) => {
    if (route.request().method() === 'GET') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(payload) });
      return;
    }
    await route.continue();
  });
  let posts = 0;
  page.on('request', (r) => {
    if (r.url().endsWith('/api/me/token') && r.method() === 'POST') posts += 1;
  });

  await page.goto('/me');
  const tokenSection = page.locator('section#token');
  await expect(tokenSection.getByText('尚未生成')).toBeVisible();
  // 同步连续点击两次：只允许产生一次 POST
  await page.evaluate(() => {
    const buttons = Array.from(document.querySelectorAll('section#token button')) as HTMLButtonElement[];
    const target = buttons.find((b) => (b.textContent ?? '').includes('Token'));
    target?.click();
    target?.click();
  });
  await expect(tokenSection.getByTestId('new-token')).toBeVisible();
  await expect.poll(() => posts).toBe(1);

  const again = tokenSection.getByRole('button', { name: '重新生成 Token' });
  await expect(again).toBeVisible();
  await again.click();
  const dialog = page.getByRole('dialog', { name: '重新生成个人令牌' });
  await expect(dialog).toBeVisible();
  await dialog.getByRole('button', { name: '取消' }).click();
  await expect(dialog).toHaveCount(0);
  expect(posts).toBe(1);
});

test('B-R3-01 个人令牌：生成后跨页重入仍受确认保护，取消不产生第二次 POST', async ({ page }) => {
  const gate = deferred();
  let getCount = 0;
  const payload = (masked: string | null) => ({
    success: true,
    message: '',
    data: {
      username: 'root',
      default_channel: null,
      token_masked: masked,
      push_endpoint: 'http://127.0.0.1:3100/push/root',
      examples: {},
    },
  });
  await page.route('**/api/me/push', async (route) => {
    if (route.request().method() !== 'GET') {
      await route.continue();
      return;
    }
    getCount += 1;
    if (getCount === 1) {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(payload(null)) });
      return;
    }
    // 生成后的掩码读取暂缓，模拟旧的空缓存仍在但重新读取未完成
    await gate.promise;
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(payload('abcd••••••••wxyz')) });
  });
  let posts = 0;
  page.on('request', (r) => {
    if (r.url().endsWith('/api/me/token') && r.method() === 'POST') posts += 1;
  });

  try {
    await page.goto('/me');
    const tokenSection = page.locator('section#token');
    await expect(tokenSection.getByText('尚未生成')).toBeVisible();
    await tokenSection.getByRole('button', { name: '生成新 Token' }).click();
    await expect(tokenSection.getByTestId('new-token')).toBeVisible();
    await expect.poll(() => posts).toBe(1);
    await expect.poll(() => getCount).toBeGreaterThanOrEqual(2);

    // 掩码 GET 仍未完成时，通过 SPA 离开再返回个人设置
    await spaNavigate(page, '/');
    await expect(page.getByRole('heading', { name: '工作台' })).toBeVisible();
    await spaNavigate(page, '/me');
    const tokenSection2 = page.locator('section#token');
    await expect(tokenSection2.getByTestId('new-token')).toHaveCount(0);
    await expect(tokenSection2.getByText('尚未生成')).toHaveCount(0);
    await expect(tokenSection2.getByText('正在读取令牌状态…')).toBeVisible();
    const again = tokenSection2.getByRole('button', { name: '重新生成 Token' });
    await expect(again).toBeEnabled();
    await again.click();
    const dialog = page.getByRole('dialog', { name: '重新生成个人令牌' });
    await expect(dialog).toBeVisible();
    await dialog.getByRole('button', { name: '取消' }).click();
    await expect(dialog).toHaveCount(0);
    expect(posts).toBe(1);

    gate.resolve();
    await expect(tokenSection2.getByTestId('masked-token')).toBeVisible();
  } finally {
    gate.resolve();
    await page.unroute('**/api/me/push');
  }
});

test('B-R3-01 个人令牌：生成后掩码读取失败时禁止直接生成并可重新读取', async ({ page }) => {
  let getCount = 0;
  const payload = (masked: string | null) => ({
    success: true,
    message: '',
    data: {
      username: 'root',
      default_channel: null,
      token_masked: masked,
      push_endpoint: 'http://127.0.0.1:3100/push/root',
      examples: {},
    },
  });
  await page.route('**/api/me/push', async (route) => {
    if (route.request().method() !== 'GET') {
      await route.continue();
      return;
    }
    getCount += 1;
    if (getCount === 1) {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(payload(null)) });
      return;
    }
    if (getCount === 2) {
      await route.fulfill({
        status: 422,
        contentType: 'application/json',
        body: JSON.stringify({ success: false, code: 'VALIDATION_FAILED', message: '模拟令牌状态读取失败' }),
      });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(payload('abcd••••••••wxyz')) });
  });
  let posts = 0;
  page.on('request', (r) => {
    if (r.url().endsWith('/api/me/token') && r.method() === 'POST') posts += 1;
  });

  await page.goto('/me');
  const tokenSection = page.locator('section#token');
  await expect(tokenSection.getByText('尚未生成')).toBeVisible();
  await tokenSection.getByRole('button', { name: '生成新 Token' }).click();
  await expect(tokenSection.getByTestId('new-token')).toBeVisible();
  await expect.poll(() => posts).toBe(1);

  await expect(tokenSection.getByText(/令牌状态读取失败/)).toBeVisible();
  await expect(tokenSection.getByRole('button', { name: /生成.*Token/ })).toBeDisabled();
  await expect(tokenSection.getByRole('button', { name: '重新读取令牌状态' })).toBeVisible();
  expect(posts).toBe(1);

  await tokenSection.getByRole('button', { name: '重新读取令牌状态' }).click();
  await expect(tokenSection.getByText(/令牌状态读取失败/)).toHaveCount(0);
  await expect(tokenSection.getByRole('button', { name: '重新生成 Token' })).toBeEnabled();
  expect(posts).toBe(1);
});

test('B1-03 通道令牌：轮换确认说明通道，刷新后不展示旧明文', async ({ page }) => {
  const suffix = Date.now().toString().slice(-6);
  const nameA = `ui-b-a-${suffix}`;
  const nameB = `ui-b-b-${suffix}`;
  const idA = await createNoneChannel(page.request, nameA);
  const idB = await createNoneChannel(page.request, nameB);

  try {
    await page.goto(`/channels/${idA}/edit`);
    await expect(page.getByRole('heading', { name: '配置消息通道' })).toBeVisible();

    let posts = 0;
    page.on('request', (r) => {
      if (r.url().includes(`/api/channels/${idA}/token`) && r.method() === 'POST') posts += 1;
    });

    const rotate = page.getByRole('button', { name: '重新生成' });
    await rotate.click();
    const dialog = page.getByRole('dialog', { name: '重新生成通道令牌' });
    await expect(dialog).toContainText(nameA);
    await expect(dialog).toContainText('立即失效');
    await dialog.getByRole('button', { name: '取消' }).click();
    await expect(dialog).toHaveCount(0);
    expect(posts).toBe(0);

    await rotate.click();
    const confirmDialog = page.getByRole('dialog', { name: '重新生成通道令牌' });
    await confirmDialog.getByRole('button', { name: '重新生成' }).click();
    const issued = page.getByTestId('issued-token');
    await expect(issued).toBeVisible();
    const value = (await issued.innerText()).trim();
    expect(/^[a-f0-9]{32}$/.test(value), 'channel token format').toBe(true);
    await expect(page.locator('.alert-success').getByRole('button', { name: '复制' })).toBeVisible();
    expect(posts).toBe(1);

    await page.reload();
    await expect(page.getByRole('heading', { name: '配置消息通道' })).toBeVisible();
    await expect(page.getByTestId('issued-token')).toHaveCount(0);

    await page.goto(`/channels/${idB}/edit`);
    await expect(page.getByRole('heading', { name: '配置消息通道' })).toBeVisible();
    await expect(page.getByTestId('issued-token')).toHaveCount(0);
  } finally {
    await page.request.delete(`/api/channels/${idA}`);
    await page.request.delete(`/api/channels/${idB}`);
  }
});

test('B1-03 通道令牌：轮换失败保留表单与可重试状态', async ({ page }) => {
  const suffix = Date.now().toString().slice(-6);
  const name = `ui-b-f-${suffix}`;
  const id = await createNoneChannel(page.request, name);
  try {
    await page.route('**/api/channels/*/token', async (route) => {
      if (route.request().method() === 'POST') {
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({ success: false, code: 'INTERNAL_ERROR', message: '模拟轮换失败' }),
        });
        return;
      }
      await route.continue();
    });
    await page.goto(`/channels/${id}/edit`);
    await expect(page.getByRole('heading', { name: '配置消息通道' })).toBeVisible();
    await page.locator('#ch-desc').fill('保留说明');
    await page.getByRole('button', { name: '重新生成' }).click();
    const dialog = page.getByRole('dialog', { name: '重新生成通道令牌' });
    await dialog.getByRole('button', { name: '重新生成' }).click();
    await expect(page.getByText('模拟轮换失败').first()).toBeVisible();
    await expect(page.getByTestId('issued-token')).toHaveCount(0);
    await expect(page.locator('#ch-desc')).toHaveValue('保留说明');
    await expect(page.getByRole('button', { name: '重新生成' })).toBeEnabled();
  } finally {
    await page.request.delete(`/api/channels/${id}`);
  }
});

test('B-R2-04 通道令牌：手动输入不随通道切换残留或提交', async ({ page }) => {
  const suffix = Date.now().toString().slice(-6);
  const nameA = `ui-b-m-${suffix}`;
  const nameB = `ui-b-n-${suffix}`;
  const idA = await createNoneChannel(page.request, nameA);
  const idB = await createNoneChannel(page.request, nameB);
  try {
    await page.goto(`/channels/${idA}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameA);
    await page.locator('#ch-token').fill('manual-token-of-channel-a');

    await spaNavigate(page, `/channels/${idB}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameB);
    await expect(page.locator('#ch-token')).toHaveValue('');

    const reqP = page.waitForRequest(
      (r) => r.method() === 'PATCH' && r.url().endsWith(`/api/channels/${idB}`),
    );
    await page.getByRole('button', { name: '保存配置' }).click();
    const req = await reqP;
    const body = req.postDataJSON() as { token?: string; name?: string };
    expect(body.name).toBe(nameB);
    expect(body.token).toBeUndefined();
    await expect(page).toHaveURL(/\/channels$/);
  } finally {
    await page.request.delete(`/api/channels/${idA}`);
    await page.request.delete(`/api/channels/${idB}`);
  }
});

test('B-R2-04 通道令牌：轮换响应晚到不污染切换后的通道，返回后不展示旧明文', async ({ page }) => {
  const suffix = Date.now().toString().slice(-6);
  const nameA = `ui-b-r-${suffix}`;
  const nameB = `ui-b-s-${suffix}`;
  const idA = await createNoneChannel(page.request, nameA);
  const idB = await createNoneChannel(page.request, nameB);
  const gate = deferred();
  const captured = deferred();
  await page.route(`**/api/channels/${idA}/token`, async (route) => {
    if (route.request().method() === 'POST') {
      captured.resolve();
      await gate.promise;
    }
    await route.continue();
  });
  try {
    await page.goto(`/channels/${idA}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameA);
    await page.getByRole('button', { name: '重新生成' }).click();
    const dialog = page.getByRole('dialog', { name: '重新生成通道令牌' });
    await dialog.getByRole('button', { name: '重新生成' }).click();
    await captured.promise;

    await spaNavigate(page, `/channels/${idB}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameB);
    gate.resolve();
    await expect(page.getByText(/令牌已重新生成/).first()).toBeVisible();
    await expect(page.getByTestId('issued-token')).toHaveCount(0);

    await spaNavigate(page, `/channels/${idA}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameA);
    await expect(page.getByTestId('issued-token')).toHaveCount(0);
  } finally {
    gate.resolve();
    await page.unroute(`**/api/channels/${idA}/token`);
    await page.request.delete(`/api/channels/${idA}`);
    await page.request.delete(`/api/channels/${idB}`);
  }
});

test('B-R3-02 通道令牌：A→B→A 后放行旧响应不展示旧明文且保留新草稿', async ({ page }) => {
  const suffix = Date.now().toString().slice(-6);
  const nameA = `ui-b-t-${suffix}`;
  const nameB = `ui-b-u-${suffix}`;
  const idA = await createNoneChannel(page.request, nameA);
  const idB = await createNoneChannel(page.request, nameB);
  const gate = deferred();
  const captured = deferred();
  await page.route(`**/api/channels/${idA}/token`, async (route) => {
    if (route.request().method() === 'POST') {
      captured.resolve();
      await gate.promise;
    }
    await route.continue();
  });
  try {
    await page.goto(`/channels/${idA}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameA);
    await page.getByRole('button', { name: '重新生成' }).click();
    const dialog = page.getByRole('dialog', { name: '重新生成通道令牌' });
    await dialog.getByRole('button', { name: '重新生成' }).click();
    await captured.promise;

    await spaNavigate(page, `/channels/${idB}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameB);
    await spaNavigate(page, `/channels/${idA}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameA);
    await page.locator('#ch-token').fill('new-draft-token');

    gate.resolve();
    await expect(page.getByText(/令牌已重新生成/).first()).toBeVisible();
    await expect(page.getByTestId('issued-token')).toHaveCount(0);
    await expect(page.locator('#ch-token')).toHaveValue('new-draft-token');
  } finally {
    gate.resolve();
    await page.unroute(`**/api/channels/${idA}/token`);
    await page.request.delete(`/api/channels/${idA}`);
    await page.request.delete(`/api/channels/${idB}`);
  }
});

test('B-R3-02 通道令牌：确认文案使用已保存的通道名，不使用未保存草稿名', async ({ page }) => {
  const suffix = Date.now().toString().slice(-6);
  const nameA = `ui-b-v-${suffix}`;
  const idA = await createNoneChannel(page.request, nameA);
  let posts = 0;
  page.on('request', (r) => {
    if (r.method() === 'POST' && r.url().endsWith(`/api/channels/${idA}/token`)) posts += 1;
  });
  try {
    await page.goto(`/channels/${idA}/edit`);
    await expect(page.locator('#ch-name')).toHaveValue(nameA);
    await page.locator('#ch-name').fill(`${nameA}-draft`);
    await page.getByRole('button', { name: '重新生成' }).click();
    const dialog = page.getByRole('dialog', { name: '重新生成通道令牌' });
    await expect(dialog).toContainText(`通道「${nameA}」`);
    await expect(dialog).not.toContainText(`${nameA}-draft`);
    await expect(dialog).toContainText('未保存的名称修改不会改变轮换目标');
    await dialog.getByRole('button', { name: '取消' }).click();
    await expect(dialog).toHaveCount(0);
    expect(posts).toBe(0);

    // 正常轮换仍保留一次性明文展示与复制
    await page.getByRole('button', { name: '重新生成' }).click();
    const confirmDialog = page.getByRole('dialog', { name: '重新生成通道令牌' });
    await confirmDialog.getByRole('button', { name: '重新生成' }).click();
    await expect(page.getByTestId('issued-token')).toBeVisible();
    await expect(page.locator('.alert-success').getByRole('button', { name: '复制' })).toBeVisible();
    expect(posts).toBe(1);
  } finally {
    await page.request.delete(`/api/channels/${idA}`);
  }
});

test('B1-04 用户入口按角色层级显示，管理员不能操作同级或更高角色', async ({ page, browser }) => {
  const suffix = Date.now().toString().slice(-5);
  const adminName = `b1a-${suffix}`;
  const peerName = `b1p-${suffix}`;
  const userName = `b1u-${suffix}`;
  const adminPass = 'UiBAdminPass1';
  const peerPass = 'UiBPeerPass1';
  const userPass = 'UiBUserPass1';
  await createUser(page.request, adminName, adminPass, 'admin');
  await createUser(page.request, peerName, peerPass, 'admin');
  await createUser(page.request, userName, userPass, 'user');

  await page.goto('/users');
  const search = page.getByLabel('搜索用户');
  await search.fill('root');
  const rootRow = page.getByRole('row').filter({ hasText: 'root' });
  await expect(rootRow).toHaveCount(1);
  await expect(rootRow.getByRole('button', { name: '停用' })).toHaveCount(0);
  await expect(rootRow.getByRole('button', { name: '删除' })).toHaveCount(0);

  await search.fill(userName);
  const userRow = page.getByRole('row').filter({ hasText: userName });
  await expect(userRow).toHaveCount(1);
  await expect(userRow.getByRole('link', { name: '编辑' })).toBeVisible();
  await expect(userRow.getByRole('button', { name: '删除' })).toBeVisible();
  await expect(userRow.getByRole('button', { name: '停用' })).toBeVisible();

  const adminState = await storageStateFor(adminName, adminPass, '10.77.30.2');
  const adminCtx = await browser.newContext({ baseURL: BASE, storageState: adminState });
  const adminPage = await adminCtx.newPage();
  try {
    await adminPage.goto('/users');
    const adminSearch = adminPage.getByLabel('搜索用户');
    await adminSearch.fill(peerName);
    const peerRow = adminPage.getByRole('row').filter({ hasText: peerName });
    await expect(peerRow).toHaveCount(1);
    await expect(peerRow.getByRole('link', { name: '编辑' })).toHaveCount(0);
    await expect(peerRow.getByRole('button', { name: '删除' })).toHaveCount(0);
    await expect(peerRow.getByRole('button', { name: '停用' })).toHaveCount(0);

    await adminSearch.fill(userName);
    const targetRow = adminPage.getByRole('row').filter({ hasText: userName });
    await expect(targetRow).toHaveCount(1);
    await expect(targetRow.getByRole('link', { name: '编辑' })).toBeVisible();

    await adminPage.goto('/users/new');
    const roleSelect = adminPage.locator('#u-role');
    await expect(roleSelect).toBeDisabled();
    await expect(roleSelect.locator('option')).toHaveCount(1);
    await expect(roleSelect.locator('option')).toHaveText('普通用户');

    const me = await (await page.request.get('/api/me')).json();
    const rootId = me.data.id as number;
    const denied = await adminCtx.request.patch(`/api/users/${rootId}`, { data: { display_name: 'x' } });
    expect(denied.status()).toBe(403);
  } finally {
    await adminCtx.close();
  }
});

test('B-R2-05 管理员本人与已注销用户的操作边界', async ({ page, browser }) => {
  const suffix = Date.now().toString().slice(-5);
  const adminName = `b1s-${suffix}`;
  const peerName = `b1d-${suffix}`;
  const userName = `b1r-${suffix}`;
  const adminPass = 'UiBSelfPass1';
  const peerPass = 'UiBDelePass1';
  const userPass = 'UiBRestPass1';
  await createUser(page.request, adminName, adminPass, 'admin');
  const peerId = await createUser(page.request, peerName, peerPass, 'admin');
  const userId = await createUser(page.request, userName, userPass, 'user');

  expect((await page.request.delete(`/api/users/${peerId}`)).ok()).toBeTruthy();
  expect((await page.request.delete(`/api/users/${userId}`)).ok()).toBeTruthy();

  await page.goto('/users');
  await page.getByRole('switch', { name: '显示已注销用户' }).click();
  await page.getByLabel('搜索用户').fill(`deleted_${peerId}`);
  const deletedPeerRoot = page.getByRole('row').filter({ hasText: `deleted_${peerId}` });
  await expect(deletedPeerRoot).toHaveCount(1);
  await expect(deletedPeerRoot.getByRole('button', { name: '恢复' })).toBeVisible();

  const adminState = await storageStateFor(adminName, adminPass, '10.77.30.3');
  const adminCtx = await browser.newContext({ baseURL: BASE, storageState: adminState });
  const adminPage = await adminCtx.newPage();
  try {
    const me = await (await adminCtx.request.get('/api/me')).json();
    const ownId = me.data.id as number;

    await adminPage.goto('/users');
    const adminSearch = adminPage.getByLabel('搜索用户');
    await adminSearch.fill(adminName);
    const ownRow = adminPage.getByRole('row').filter({ hasText: adminName });
    await expect(ownRow).toHaveCount(1);
    await expect(ownRow.getByRole('link', { name: '编辑' })).toHaveCount(0);
    await expect(ownRow.getByRole('button', { name: '删除' })).toHaveCount(0);
    await expect(ownRow.getByRole('button', { name: '停用' })).toBeVisible();
    await expect(ownRow).toContainText('本人');

    await adminPage.goto(`/users/${ownId}/edit`);
    await expect(adminPage.getByText(/不能查看或编辑权限不低于自己的用户/)).toBeVisible();

    await adminPage.goto('/users');
    await adminPage.getByRole('switch', { name: '显示已注销用户' }).click();
    const search2 = adminPage.getByLabel('搜索用户');
    await search2.fill(`deleted_${peerId}`);
    const deletedPeer = adminPage.getByRole('row').filter({ hasText: `deleted_${peerId}` });
    await expect(deletedPeer).toHaveCount(1);
    await expect(deletedPeer.getByRole('button', { name: '恢复' })).toHaveCount(0);

    await search2.fill(`deleted_${userId}`);
    const deletedUser = adminPage.getByRole('row').filter({ hasText: `deleted_${userId}` });
    await expect(deletedUser).toHaveCount(1);
    await expect(deletedUser.getByRole('button', { name: '恢复' })).toBeVisible();
  } finally {
    await adminCtx.close();
  }
});

test('B-R2-05 权限操作被拒后选择框、徽标与开关保持真实值', async ({ page }) => {
  const suffix = Date.now().toString().slice(-5);
  const userName = `b1x-${suffix}`;
  const userId = await createUser(page.request, userName, 'UiBRejectPass1', 'user');
  await page.route(`**/api/users/${userId}/manage`, async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({
        status: 403,
        contentType: 'application/json',
        body: JSON.stringify({ success: false, code: 'FORBIDDEN', message: '模拟无权操作' }),
      });
      return;
    }
    await route.continue();
  });
  let rejects = 0;
  page.on('request', (r) => {
    if (r.method() === 'POST' && r.url().endsWith(`/api/users/${userId}/manage`)) rejects += 1;
  });

  await page.goto(`/users/${userId}/edit`);
  await expect(page.getByRole('heading', { name: '编辑用户' })).toBeVisible();

  const roleSelect = page.getByRole('combobox', { name: '角色' });
  await expect(roleSelect).toHaveValue('user');
  await roleSelect.selectOption('admin');
  await expect.poll(() => rejects).toBe(1);
  await expect(roleSelect).toHaveValue('user');
  await expect(page.locator('.kv').first()).toContainText('普通用户');

  const statusRow = page.locator('.setting-row', { hasText: '账号状态' });
  const statusSwitch = statusRow.getByRole('switch');
  await expect(statusSwitch).toHaveAttribute('aria-checked', 'true');
  await statusSwitch.click();
  const dialog = page.getByRole('dialog', { name: '停用用户' });
  await dialog.getByRole('button', { name: '停用' }).click();
  await expect.poll(() => rejects).toBe(2);
  await expect(statusSwitch).toHaveAttribute('aria-checked', 'true');

  const emailRow = page.locator('.setting-row', { hasText: '向他人的邮箱发送消息' });
  const emailSwitch = emailRow.getByRole('switch');
  await expect(emailSwitch).toHaveAttribute('aria-checked', 'false');
  await emailSwitch.click();
  await expect.poll(() => rejects).toBe(3);
  await expect(emailSwitch).toHaveAttribute('aria-checked', 'false');
});

test('B1-05 个人资料未保存提示不误报，保存后消失', async ({ page }) => {
  await page.goto('/me');
  const profile = page.locator('section#profile');
  await expect(profile.getByText('未保存更改')).toHaveCount(0);
  const display = page.locator('#me-display');
  const original = await display.inputValue();

  await display.fill(`${original}·tmp`);
  await expect(profile.getByText('未保存更改')).toBeVisible();
  await display.fill(original);
  await expect(profile.getByText('未保存更改')).toHaveCount(0);

  await display.fill(`${original}·tmp`);
  const saved = page.waitForResponse((r) => r.url().endsWith('/api/me') && r.request().method() === 'PATCH');
  await profile.getByRole('button', { name: '保存资料' }).click();
  expect((await saved).ok()).toBeTruthy();
  await expect(profile.getByText('未保存更改')).toHaveCount(0);

  await display.fill(original);
  const restored = page.waitForResponse((r) => r.url().endsWith('/api/me') && r.request().method() === 'PATCH');
  await profile.getByRole('button', { name: '保存资料' }).click();
  expect((await restored).ok()).toBeTruthy();
});

test('B-R2-02 个人资料：保存期间继续编辑不丢失，失败保留输入', async ({ page }) => {
  await page.goto('/me');
  const profile = page.locator('section#profile');
  const display = page.locator('#me-display');
  const original = await display.inputValue();

  const gate = deferred();
  const captured = deferred();
  let mode: 'gate' | 'fail' | 'pass' = 'gate';
  await page.route('**/api/me', async (route) => {
    if (route.request().method() === 'PATCH') {
      if (mode === 'gate') {
        captured.resolve();
        await gate.promise;
        await route.continue();
        return;
      }
      if (mode === 'fail') {
        await route.fulfill({
          status: 422,
          contentType: 'application/json',
          body: JSON.stringify({ success: false, code: 'VALIDATION_FAILED', message: '模拟资料保存失败' }),
        });
        return;
      }
    }
    await route.continue();
  });

  try {
    await display.fill(`${original}·a`);
    await profile.getByRole('button', { name: '保存资料' }).click();
    await captured.promise;
    // 等待响应期间继续编辑
    await display.fill(`${original}·b`);
    const respP = page.waitForResponse((r) => r.url().endsWith('/api/me') && r.request().method() === 'PATCH');
    gate.resolve();
    expect((await respP).ok()).toBeTruthy();

    await expect(display).toHaveValue(`${original}·b`);
    await expect(profile.getByText('未保存更改')).toBeVisible();
    const me = await (await page.request.get('/api/me')).json();
    expect(me.data.display_name).toBe(`${original}·a`);

    mode = 'fail';
    await profile.getByRole('button', { name: '保存资料' }).click();
    await expect(profile.getByText('模拟资料保存失败')).toBeVisible();
    await expect(display).toHaveValue(`${original}·b`);
    await expect(profile.getByText('未保存更改')).toBeVisible();
  } finally {
    gate.resolve();
    await page.unroute('**/api/me');
    await page.request.patch('/api/me', { data: { display_name: original } });
  }
});

test('B-R3-04 个人资料：仅保存显示名时不清空后续邮箱验证码', async ({ page }) => {
  const options = (await (await page.request.get('/api/options')).json()).data.items as {
    key: string;
    value: string;
  }[];
  const originalServer = options.find((o) => o.key === 'SMTPServer')?.value ?? '';
  const originalAccount = options.find((o) => o.key === 'SMTPAccount')?.value ?? '';
  await setOption(page.request, 'SMTPServer', '127.0.0.1');
  await setOption(page.request, 'SMTPAccount', 'qa@example.com');

  await page.goto('/me');
  const profile = page.locator('section#profile');
  const display = page.locator('#me-display');
  const email = page.locator('#me-email');
  const codeInput = page.locator('#me-email-code');
  const originalDisplay = await display.inputValue();

  const gate = deferred();
  const captured = deferred();
  await page.route('**/api/me', async (route) => {
    if (route.request().method() === 'PATCH') {
      captured.resolve();
      await gate.promise;
    }
    await route.continue();
  });

  try {
    await display.fill(`${originalDisplay}·n`);
    await profile.getByRole('button', { name: '保存资料' }).click();
    await captured.promise;

    // 等待响应期间修改邮箱并输入模拟验证码
    await email.fill('root-r3@example.com');
    await expect(codeInput).toBeVisible();
    await codeInput.fill('123456');

    const respP = page.waitForResponse((r) => r.url().endsWith('/api/me') && r.request().method() === 'PATCH');
    gate.resolve();
    expect((await respP).ok()).toBeTruthy();

    // 仅保存显示名的请求不会清空后续邮箱与验证码
    await expect(email).toHaveValue('root-r3@example.com');
    await expect(codeInput).toBeVisible();
    await expect(codeInput).toHaveValue('123456');
    await expect(profile.getByText('未保存更改')).toBeVisible();

    // 下一次提交仍按原规则校验：未验证的模拟验证码被服务端拒绝
    await page.unroute('**/api/me');
    await profile.getByRole('button', { name: '保存资料' }).click();
    await expect(profile.getByText('验证码无效或已过期')).toBeVisible();
    await expect(email).toHaveValue('root-r3@example.com');
    await expect(codeInput).toHaveValue('123456');
  } finally {
    gate.resolve();
    await page.unroute('**/api/me');
    await page.request.patch('/api/me', { data: { display_name: originalDisplay } });
    await setOption(page.request, 'SMTPServer', originalServer);
    await setOption(page.request, 'SMTPAccount', originalAccount);
  }
});

test('B1-05 系统设置逐项提交：第二项失败时区分已生效、失败与未提交', async ({ page }) => {
  await page.goto('/settings');
  const general = page.locator('section#general');
  const nameInput = general.locator('input').first();
  const englishInput = general.locator('input').nth(1);
  const serverInput = general.locator('input').nth(3);
  const originalName = await nameInput.inputValue();
  const originalEnglish = await englishInput.inputValue();
  const originalServer = await serverInput.inputValue();

  const patched: Array<{ key?: string; value?: string }> = [];
  page.on('request', (r) => {
    if (r.method() === 'PATCH' && r.url().endsWith('/api/options')) {
      patched.push(r.postDataJSON() as { key?: string; value?: string });
    }
  });

  let failEnglish = true;
  await page.route('**/api/options', async (route) => {
    const req = route.request();
    if (req.method() === 'PATCH' && failEnglish) {
      const body = req.postDataJSON() as { key?: string };
      if (body.key === 'SiteEnglishName') {
        failEnglish = false;
        await route.fulfill({
          status: 422,
          contentType: 'application/json',
          body: JSON.stringify({ success: false, code: 'VALIDATION_FAILED', message: '模拟第二项失败' }),
        });
        return;
      }
    }
    await route.continue();
  });

  try {
    await nameInput.fill(`${originalName} B1`);
    await englishInput.fill(`${originalEnglish} B1`);
    await serverInput.fill(`${originalServer} B1`);
    const saveBtn = page.getByTestId('settings-save-general');
    await saveBtn.click();
    const outcome = general.locator('.section-error');
    await expect(outcome).toContainText('已生效：站点名称');
    await expect(outcome).toContainText('失败：站点英文名');
    await expect(outcome).toContainText('未提交：服务器地址');
    await expect(serverInput).toHaveValue(`${originalServer} B1`);
    expect(patched.map((p) => p.key)).toEqual(['SystemName', 'SiteEnglishName']);

    await saveBtn.click();
    await expect(page.getByText('已保存：通用')).toBeVisible();
    // 重试只提交剩余两项，不重复提交已成功的站点名称
    expect(patched.map((p) => p.key)).toEqual(['SystemName', 'SiteEnglishName', 'SiteEnglishName', 'ServerAddress']);
  } finally {
    await page.unroute('**/api/options');
    await setOption(page.request, 'SystemName', originalName);
    await setOption(page.request, 'SiteEnglishName', originalEnglish);
    await setOption(page.request, 'ServerAddress', originalServer);
  }
});

test('B-R2-03 系统设置：保存开始时冻结提交值，保存期间的新编辑保留为未保存', async ({ page }) => {
  await page.goto('/settings');
  const general = page.locator('section#general');
  const nameInput = general.locator('input').first();
  const englishInput = general.locator('input').nth(1);
  const originalName = await nameInput.inputValue();
  const originalEnglish = await englishInput.inputValue();

  const gate = deferred();
  const captured = deferred();
  const patched: Array<{ key?: string; value?: string }> = [];
  await page.route('**/api/options', async (route) => {
    const req = route.request();
    if (req.method() === 'PATCH') {
      patched.push(req.postDataJSON() as { key?: string; value?: string });
      if (patched.length === 1) {
        captured.resolve();
        await gate.promise;
      }
    }
    await route.continue();
  });

  try {
    await nameInput.fill(`${originalName} S1`);
    await englishInput.fill(`${originalEnglish} S1`);
    await page.getByTestId('settings-save-general').click();
    await captured.promise;
    // 第一项请求进行中继续编辑第二项
    await englishInput.fill(`${originalEnglish} S2`);
    gate.resolve();
    await expect(page.getByText('已保存：通用')).toBeVisible();
    const englishPayload = patched.find((p) => p.key === 'SiteEnglishName');
    expect(englishPayload?.value).toBe(`${originalEnglish} S1`);
    await expect(englishInput).toHaveValue(`${originalEnglish} S2`);
    await expect(general.getByText('1 项未保存')).toBeVisible();
  } finally {
    gate.resolve();
    await page.unroute('**/api/options');
    await setOption(page.request, 'SystemName', originalName);
    await setOption(page.request, 'SiteEnglishName', originalEnglish);
  }
});

test('B-R3-03 系统设置：敏感项留空保持原值，不产生虚假保存与脏值', async ({ page }) => {
  await setOption(page.request, 'SMTPToken', 'ui-b-placeholder-token');
  const patched: string[] = [];
  page.on('request', (r) => {
    if (r.method() === 'PATCH' && r.url().endsWith('/api/options')) {
      patched.push((r.postDataJSON() as { key?: string }).key ?? '');
    }
  });
  try {
    await page.goto('/settings');
    const smtp = page.locator('section#smtp');
    const tokenInput = smtp.locator('input[type=password]');
    await expect(tokenInput).toHaveAttribute('placeholder', '已配置（留空保持不变）');
    await tokenInput.fill('   ');
    // 留空（含纯空白）表示保持原值：不算未保存改动，保存按钮不可点
    await expect(page.getByTestId('settings-save-smtp')).toBeDisabled();
    await expect(smtp).toContainText('当前已是最新');
    await expect(page.getByText('已保存：邮件 SMTP')).toHaveCount(0);
    expect(patched).not.toContain('SMTPToken');
    const options = (await (await page.request.get('/api/options')).json()).data.items as {
      key: string;
      configured: boolean;
    }[];
    expect(options.find((o) => o.key === 'SMTPToken')?.configured).toBe(true);
  } finally {
    await page.unroute('**/api/options');
    await setOption(page.request, 'SMTPToken', '');
  }
});

test('B1-05 其他设置逐项提交失败后保留输入并可重试', async ({ page }) => {
  await page.goto('/settings/other');
  const notice = page.locator('section#announcement textarea');
  const footer = page.locator('section#footer textarea');
  const originalNotice = await notice.inputValue();
  const originalFooter = await footer.inputValue();

  let failNotice = true;
  await page.route('**/api/options', async (route) => {
    const req = route.request();
    if (req.method() === 'PATCH' && failNotice) {
      const body = req.postDataJSON() as { key?: string };
      if (body.key === 'Notice') {
        failNotice = false;
        await route.fulfill({
          status: 422,
          contentType: 'application/json',
          body: JSON.stringify({ success: false, code: 'VALIDATION_FAILED', message: '模拟公告保存失败' }),
        });
        return;
      }
    }
    await route.continue();
  });

  try {
    await notice.fill(`${originalNotice}·b1`);
    await footer.fill(`${originalFooter}·b1`);
    await page.getByRole('button', { name: '保存其他设置' }).click();
    const alert = page.locator('.alert-error');
    await expect(alert).toContainText('已生效：页脚');
    await expect(alert).toContainText('失败：公告内容');
    await expect(notice).toHaveValue(`${originalNotice}·b1`);

    await page.getByRole('button', { name: '保存其他设置' }).click();
    await expect(page.getByText('其他设置已保存')).toBeVisible();
  } finally {
    await page.unroute('**/api/options');
    await setOption(page.request, 'Notice', originalNotice);
    await setOption(page.request, 'Footer', originalFooter);
  }
});

test('B-R2-03 其他设置：保存开始时冻结提交值，保存期间的新编辑保留为未保存', async ({ page }) => {
  await page.goto('/settings/other');
  const footer = page.locator('section#footer textarea');
  const notice = page.locator('section#announcement textarea');
  const originalFooter = await footer.inputValue();
  const originalNotice = await notice.inputValue();

  const gate = deferred();
  const captured = deferred();
  const patched: Array<{ key?: string; value?: string }> = [];
  await page.route('**/api/options', async (route) => {
    const req = route.request();
    if (req.method() === 'PATCH') {
      patched.push(req.postDataJSON() as { key?: string; value?: string });
      if (patched.length === 1) {
        captured.resolve();
        await gate.promise;
      }
    }
    await route.continue();
  });

  try {
    await footer.fill(`${originalFooter}·f1`);
    await notice.fill(`${originalNotice}·n1`);
    await page.getByRole('button', { name: '保存其他设置' }).click();
    await captured.promise;
    // 第一项（页脚）请求进行中继续编辑公告
    await notice.fill(`${originalNotice}·n2`);
    gate.resolve();
    await expect(page.getByText('其他设置已保存')).toBeVisible();
    const noticePayload = patched.find((p) => p.key === 'Notice');
    expect(noticePayload?.value).toBe(`${originalNotice}·n1`);
    await expect(notice).toHaveValue(`${originalNotice}·n2`);
    await expect(page.getByText('1 项未保存')).toBeVisible();
  } finally {
    gate.resolve();
    await page.unroute('**/api/options');
    await setOption(page.request, 'Notice', originalNotice);
    await setOption(page.request, 'Footer', originalFooter);
  }
});
