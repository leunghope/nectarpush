import { expect, test } from '@playwright/test';
import { BASE, createUser, storageStateFor } from './helpers';

/** 8 hex chars; keeps all channel fixtures well within the server's 20-char limit. */
function shortSuffix(): string {
  return crypto.randomUUID().replace(/-/g, '').slice(0, 8);
}

/**
 * A1-02 / A1-04 / A1-05 regressions:
 * - SSE disconnect → offline async message → reconnect backfill + final state + stats
 * - list search/filter/pagination/delete-last-page/error retry + detail edit/clear rules
 * - role navigation visibility, guards, selected state, mobile account menu
 */

test('A1-02 断线重连补拉、异步最终状态与今日统计一致（真实后端）', async ({ page }) => {
  const suffix = shortSuffix();
  const channel = `a1-sse-${suffix}`;
  expect(channel.length).toBeLessThanOrEqual(20);
  const created = await page.request.post('/api/channels', {
    data: { type: 'none', name: channel, config: {}, enabled: true },
  });
  expect(created.ok(), await created.text()).toBeTruthy();
  const channelId = (await created.json()).data.id as number;
  const title = `A1 offline ${suffix}`;
  const title2 = `A1 offline2 ${suffix}`;

  await page.route('**/api/events', (route) => route.abort());
  try {
    await page.goto('/');
    await expect(page.getByRole('heading', { name: '工作台' })).toBeVisible();
    await expect(page.locator('.sse-banner[data-sse-status="reconnecting"]')).toContainText('正在自动重连');
    await expect(page.locator('.signal-bar')).toContainText('实时重连中…');
    await expect(page.locator('.live-flag[data-sse-status="open"]')).toHaveCount(0);

    // Create an async message while disconnected; its SSE event is missed.
    const sent = await page.request.post('/api/messages', {
      data: { channel, title, content: 'offline async', async: true },
    });
    expect(sent.ok(), await sent.text()).toBeTruthy();
    expect((await sent.json()).data.status).toBe('async_pending');

    // Reconnect: EventSource retries on its own once the route is removed.
    await page.unroute('**/api/events');
    await expect(page.locator('.live-flag[data-sse-status="open"]')).toBeVisible({ timeout: 15000 });
    await expect(page.locator('.sse-banner[data-sse-status]')).toHaveCount(0);
    await expect(page.locator('.signal-bar')).toContainText('实时已连接');

    const row = page.locator('.message-list .message-row').filter({ hasText: title });
    await expect(row).toHaveCount(1, { timeout: 15000 });
    await expect(row.getByText('全部成功')).toBeVisible({ timeout: 15000 });
    await expect(row).toHaveCount(1);

    // Today's statistics must match the API query for the same local range.
    const since = await page.evaluate(() => {
      const d = new Date();
      d.setHours(0, 0, 0, 0);
      return d.toISOString();
    });
    const count = async (status?: string) => {
      const url = `/api/messages?page=1&page_size=1&since=${encodeURIComponent(since)}${
        status ? `&status=${status}` : ''
      }`;
      const res = await page.request.get(url);
      expect(res.ok(), await res.text()).toBeTruthy();
      return (await res.json()).data.page.total as number;
    };
    const total = await count();
    const success = await count('success');
    const asyncPending = await count('async_pending');
    const failed = await count('failed');
    const rate = total > 0 ? `${((success / total) * 100).toFixed(1)}%` : '—';
    const bar = page.locator('.signal-bar');
    await expect(bar).toContainText(`今日发送 ${total} 条`);
    await expect(bar).toContainText(`成功率 ${rate}`);
    await expect(bar).toContainText(`异步等待 ${asyncPending}`);
    await expect(bar).toContainText(`今日失败 ${failed}`);

    // A second disconnect/backfill cycle keeps records unique and final state settled.
    await page.route('**/api/events', (route) => route.abort());
    await page.reload();
    await expect(page.locator('.sse-banner[data-sse-status="reconnecting"]')).toContainText('正在自动重连');
    const sent2 = await page.request.post('/api/messages', {
      data: { channel, title: title2, content: 'offline async 2', async: true },
    });
    expect(sent2.ok()).toBeTruthy();
    await page.unroute('**/api/events');
    await expect(page.locator('.live-flag[data-sse-status="open"]')).toBeVisible({ timeout: 15000 });
    const row2 = page.locator('.message-list .message-row').filter({ hasText: title2 });
    await expect(row2).toHaveCount(1, { timeout: 15000 });
    await expect(row2.getByText('全部成功')).toBeVisible({ timeout: 15000 });
    await expect(page.locator('.message-list .message-row').filter({ hasText: title })).toHaveCount(1);

    await row2.click();
    await expect(page.getByRole('heading', { name: title2 })).toBeVisible();
    await expect(page.getByText('全部成功').first()).toBeVisible();
    await expect(page.locator('.data-table tbody tr').first()).toContainText('成功');

    // The list page reflects the same final status after the settlement refresh.
    await page.goto(`/messages?keyword=${encodeURIComponent(title2)}`);
    const listRow = page.locator('.data-table tbody tr').filter({ hasText: title2 });
    await expect(listRow).toHaveCount(1);
    await expect(listRow.getByText('全部成功')).toBeVisible();
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
    await page.request.delete(`/api/channels/${channelId}`);
  }
});

test('A1-04 列表筛选返回、删除末页、错误重试、搜索提示与详情编辑清空规则（真实后端）', async ({ page }) => {
  const suffix = shortSuffix();
  const listChannel = `a1-list-${suffix}`;
  const editChannel = `a1-edit-${suffix}`;
  expect(listChannel.length).toBeLessThanOrEqual(20);
  expect(editChannel.length).toBeLessThanOrEqual(20);
  const editTitle = `A1EditTitle ${suffix}`;

  const listCh = await page.request.post('/api/channels', {
    data: { type: 'none', name: listChannel, config: {}, enabled: true },
  });
  expect(listCh.ok(), await listCh.text()).toBeTruthy();
  const listChId = (await listCh.json()).data.id as number;
  const editCh = await page.request.post('/api/channels', {
    data: { type: 'client', name: editChannel, config: { secret: crypto.randomUUID() }, enabled: true },
  });
  expect(editCh.ok(), await editCh.text()).toBeTruthy();
  const editChId = (await editCh.json()).data.id as number;

  try {
    for (let i = 1; i <= 11; i += 1) {
      const sent = await page.request.post('/api/messages', {
        data: { channel: listChannel, title: `A1List-${suffix}-${i}`, content: `body-${i}` },
      });
      expect(sent.ok(), await sent.text()).toBeTruthy();
    }

    const listUrl = `/messages?channel=${encodeURIComponent(listChannel)}`;
    await page.goto(listUrl);
    await expect(page.getByRole('heading', { name: '消息列表' })).toBeVisible();
    // Scope to the list region: topbar global search also has aria-label "搜索消息".
    await expect(page.locator('#main-content').getByLabel('搜索消息', { exact: true })).toHaveAttribute(
      'placeholder',
      '搜索标题、描述或内容',
    );
    await expect(page.locator('.data-table tbody tr')).toHaveCount(10);
    await expect(page.getByText('共 11 条 · 第 1 页')).toBeVisible();

    // Title opens the detail and back preserves the filter URL.
    const firstRow = page.locator('.data-table tbody tr').first();
    const firstTitle = (await firstRow.locator('a.title-link').innerText()).trim();
    await firstRow.locator('a.title-link').click();
    await expect(page).toHaveURL(/\/messages\/\d+$/);
    await expect(page.getByRole('heading', { name: firstTitle })).toBeVisible();
    await page.getByRole('link', { name: '返回列表' }).click();
    await expect(page).toHaveURL(/channel=/);
    await expect(page.locator('.data-table tbody tr')).toHaveCount(10);

    // Page 2 → filter change resets to page 1.
    await page.getByRole('button', { name: '2', exact: true }).click();
    await expect(page).toHaveURL(/page=2/);
    await expect(page.locator('.data-table tbody tr')).toHaveCount(1);
    await page.getByLabel('按状态筛选').selectOption('failed');
    await expect(page).not.toHaveURL(/page=2/);
    await expect(page.getByText('没有找到匹配的消息')).toBeVisible();

    // Keyword searches content/description, not UUID.
    await page.goto(`${listUrl}&keyword=body-7`);
    await expect(page.locator('.data-table tbody tr')).toHaveCount(1);
    await expect(page.locator('.data-table tbody tr').first()).toContainText(`A1List-${suffix}-7`);
    const items = (await (await page.request.get(`/api/messages?channel=${encodeURIComponent(listChannel)}&page_size=20`)).json()).data
      .items as Array<{ id: number; uuid: string; title: string | null }>;
    const msg7 = items.find((m) => m.title === `A1List-${suffix}-7`);
    expect(msg7).toBeTruthy();
    await page.goto(`${listUrl}&keyword=${encodeURIComponent(msg7!.uuid)}`);
    await expect(page.getByText('没有找到匹配的消息')).toBeVisible();

    // Deleting the only item on page 2 returns to a valid page.
    await page.goto(listUrl);
    await page.getByRole('button', { name: '2', exact: true }).click();
    await expect(page.locator('.data-table tbody tr')).toHaveCount(1);
    await page.locator('.data-table tbody tr a.title-link').first().click();
    await expect(page).toHaveURL(/\/messages\/\d+$/);
    await page.getByRole('button', { name: '删除消息' }).click();
    const deleteDialog = page.getByRole('dialog', { name: '删除消息' });
    await deleteDialog.getByRole('button', { name: '删除', exact: true }).click();
    await expect(page).not.toHaveURL(/page=2/);
    await expect(page.locator('.data-table tbody tr')).toHaveCount(10);
    await expect(page.getByText('共 10 条 · 第 1 页')).toBeVisible();

    // Request failure has an explicit retry path.
    let failList = true;
    const listPattern = /\/api\/messages\?/;
    await page.route(listPattern, async (route) => {
      if (failList && route.request().method() === 'GET') {
        await route.fulfill({
          status: 400,
          contentType: 'application/json',
          body: JSON.stringify({ success: false, message: 'stub list failed', code: 'VALIDATION_FAILED' }),
        });
        return;
      }
      await route.continue();
    });
    await page.goto(listUrl);
    await expect(page.getByText('加载失败：stub list failed')).toBeVisible();
    await expect(page.getByRole('button', { name: '重试' })).toBeVisible();
    failList = false;
    await page.getByRole('button', { name: '重试' }).click();
    await expect(page.locator('.data-table tbody tr')).toHaveCount(10);
    await page.unroute(listPattern);

    // Detail editing: cancel/reopen, background poll must not overwrite the draft.
    const editRes = await page.request.post('/api/messages', {
      data: {
        channel: editChannel,
        title: editTitle,
        description: 'A1EditDesc',
        content: 'A1EditContent',
        url: 'https://example.com/a',
      },
    });
    expect(editRes.status()).toBe(200);
    expect((await editRes.json()).success).toBe(false);
    const editList = (await (
      await page.request.get(`/api/messages?keyword=${encodeURIComponent(editTitle)}&page_size=20`)
    ).json()).data.items as Array<{ id: number }>;
    const editId = editList[0].id;

    await page.goto(`/messages/${editId}`);
    await expect(page.getByRole('heading', { name: editTitle })).toBeVisible();
    await expect(page.getByText(/「重新发送」会创建新消息记录/)).toBeVisible();

    await page.getByRole('button', { name: '编辑' }).click();
    await expect(page.getByRole('button', { name: '重新发送' })).toBeDisabled();
    await expect(page.getByText('当前正在编辑，未保存的修改不会用于重新发送或重试；请先保存或取消。')).toBeVisible();
    await page.locator('#m-title').fill('Cancelled title');
    await page.getByRole('button', { name: '取消' }).click();
    await expect(page.getByRole('heading', { name: editTitle })).toBeVisible();
    await page.getByRole('button', { name: '编辑' }).click();
    await expect(page.locator('#m-title')).toHaveValue(editTitle);
    await page.getByRole('button', { name: '取消' }).click();

    const detailData = (await (await page.request.get(`/api/messages/${editId}`)).json()).data as Record<string, unknown>;
    let pollCount = 0;
    const detailPattern = new RegExp(`/api/messages/${editId}$`);
    await page.route(detailPattern, async (route) => {
      if (route.request().method() === 'GET') {
        pollCount += 1;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ success: true, data: { ...detailData, status: 'pending' } }),
        });
        return;
      }
      await route.continue();
    });
    await page.reload();
    await expect(page.getByRole('heading', { name: editTitle })).toBeVisible();
    await page.getByRole('button', { name: '编辑' }).click();
    await page.locator('#m-title').fill('Draft kept');
    const pollsAfterDraft = pollCount;
    await expect.poll(() => pollCount, { timeout: 8000 }).toBeGreaterThan(pollsAfterDraft);
    await expect(page.locator('#m-title')).toHaveValue('Draft kept');
    await page.getByRole('button', { name: '取消' }).click();
    await page.unroute(detailPattern);
    await page.reload();
    await expect(page.getByRole('heading', { name: editTitle })).toBeVisible();

    // Clear fields with explicit empty strings; URL cannot be cleared.
    await page.getByRole('button', { name: '编辑' }).click();
    await page.locator('#m-title').fill('');
    await page.locator('#m-desc').fill('');
    await page.locator('#m-content').fill('');
    await page.locator('#m-url').fill('');
    await page.getByRole('button', { name: '保存', exact: true }).click();
    await expect(page.getByText('跳转链接不支持清空：服务端校验不接受空 URL，请保留原值。')).toBeVisible();
    await expect(page.locator('.toast-success').filter({ hasText: '已保存' })).toHaveCount(0);
    const unchanged = (await (await page.request.get(`/api/messages/${editId}`)).json()).data;
    expect(unchanged.title).toBe(editTitle);
    expect(unchanged.url).toBe('https://example.com/a');

    await page.locator('#m-url').fill('https://example.com/a');
    await page.getByRole('button', { name: '保存', exact: true }).click();
    await expect(page.locator('.toast-success')).toContainText('已保存');
    await page.reload();
    await expect(page.getByRole('heading', { name: '（无标题）' })).toBeVisible();
    await expect(page.getByText('无正文内容')).toBeVisible();
    await expect(page.getByText('A1EditDesc')).toHaveCount(0);
    const cleared = (await (await page.request.get(`/api/messages/${editId}`)).json()).data;
    expect(cleared.title).toBe('');
    expect(cleared.description).toBe('');
    expect(cleared.content).toBe('');
    expect(cleared.url).toBe('https://example.com/a');

    // Clear scope confirmation explains that filters do not narrow the delete.
    await page.goto('/messages');
    await page.locator('.messages-more summary').click();
    await page.getByRole('button', { name: '清空我的消息', exact: true }).click();
    const ownDialog = page.getByRole('dialog', { name: '清空我的消息' });
    await expect(ownDialog).toContainText(
      '将删除你本人拥有的全部消息记录（不受当前筛选、关键词或分页影响），不会影响其他用户。此操作不可撤销。',
    );
    await ownDialog.getByRole('button', { name: '取消' }).click();
    await page.locator('.messages-more summary').click();
    await page.getByRole('button', { name: '清空全部用户消息', exact: true }).click();
    const allDialog = page.getByRole('dialog', { name: '清空全部用户的消息' });
    await expect(allDialog).toContainText('全部用户');
    await expect(allDialog).toContainText(
      '将删除全部用户的消息记录（含投递明细），不会受当前筛选、关键词或分页影响。此操作不可撤销，仅超级管理员可执行。',
    );
    await allDialog.getByRole('button', { name: '取消' }).click();
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
    await page.request.delete(`/api/channels/${editChId}`);
    await page.request.delete(`/api/channels/${listChId}`);
  }
});

test('A1-05 角色导航可见性、直接访问守卫、选中态与移动账户菜单', async ({ page, browser }) => {
  const suffix = shortSuffix();
  const userTag = suffix.slice(-6);
  const userName = `a1u${userTag}`;
  const adminName = `a1a${userTag}`;
  const userPass = 'A1UserPass123';
  const adminPass = 'A1AdminPass123';
  await createUser(page.request, userName, userPass, 'user');
  await createUser(page.request, adminName, adminPass, 'admin');
  const userState = await storageStateFor(userName, userPass);
  const adminState = await storageStateFor(adminName, adminPass);
  const userCtx = await browser.newContext({ baseURL: BASE, storageState: userState });
  const adminCtx = await browser.newContext({ baseURL: BASE, storageState: adminState });
  const userPage = await userCtx.newPage();
  const adminPage = await adminCtx.newPage();

  try {
    // user: no admin group
    await userPage.goto('/');
    await expect(userPage.getByRole('heading', { name: '工作台' })).toBeVisible();
    const userNav = (await userPage.locator('.rail-nav .nav-item').allInnerTexts()).map((s) => s.trim());
    expect(userNav).toEqual(
      expect.arrayContaining(['工作台', '消息', '通道', 'Webhook', '个人设置', '推送设置']),
    );
    expect(userNav).not.toContain('用户管理');
    expect(userNav).not.toContain('系统设置');
    expect(userNav).not.toContain('其他设置');
    expect((await userPage.locator('.rail-nav .nav-label').allInnerTexts()).map((s) => s.trim())).toEqual([
      '工作',
      '连接',
      '账户',
    ]);

    // admin: users visible, settings (root-only) hidden
    await adminPage.goto('/');
    await expect(adminPage.getByRole('heading', { name: '工作台' })).toBeVisible();
    const adminNav = (await adminPage.locator('.rail-nav .nav-item').allInnerTexts()).map((s) => s.trim());
    expect(adminNav).toEqual(expect.arrayContaining(['用户管理', '个人设置', '推送设置']));
    expect(adminNav).not.toContain('系统设置');
    expect(adminNav).not.toContain('其他设置');
    expect((await adminPage.locator('.rail-nav .nav-label').allInnerTexts()).map((s) => s.trim())).toEqual([
      '工作',
      '连接',
      '账户',
      '管理',
    ]);

    // root: everything visible
    await page.goto('/');
    await expect(page.getByRole('heading', { name: '工作台' })).toBeVisible();
    const rootNav = (await page.locator('.rail-nav .nav-item').allInnerTexts()).map((s) => s.trim());
    expect(rootNav).toEqual(
      expect.arrayContaining(['用户管理', '系统设置', '其他设置']),
    );

    // Direct-access guards remain authoritative.
    await userPage.goto('/users');
    await expect(userPage.getByText('无权访问')).toBeVisible();
    await userPage.goto('/settings/other');
    await expect(userPage.getByText('无权访问')).toBeVisible();
    await adminPage.goto('/settings');
    await expect(adminPage.getByText('无权访问')).toBeVisible();
    await adminPage.goto('/settings/other');
    await expect(adminPage.getByText('无权访问')).toBeVisible();
    await page.goto('/settings/other');
    await expect(page.getByRole('heading', { name: '其他设置' })).toBeVisible();
    await expect(page.locator('.nav-item[href="/settings/other"]')).toHaveClass(/active/);
    await expect(page.locator('.nav-item[href="/settings"]')).not.toHaveClass(/active/);
    await adminPage.goto('/messages/new');
    await expect(adminPage.locator('.nav-item[href="/messages"]')).toHaveClass(/active/);

    // Mobile account trigger has an accessible name and all paths work.
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/');
    const trigger = page.locator('.rail-mobile-tools .account-trigger');
    await expect(trigger).toBeVisible();
    await expect(trigger).toHaveAttribute('aria-label', /账户菜单/);
    await trigger.click();
    await page.getByRole('menuitem', { name: '个人设置' }).click();
    await expect(page).toHaveURL(/\/me$/);
    await expect(page.getByRole('heading', { name: '个人设置' })).toBeVisible();

    await page.goto('/');
    await trigger.click();
    await page.getByRole('menuitem', { name: '推送设置' }).click();
    await expect(page).toHaveURL(/\/me\/push$/);

    await page.goto('/');
    const fromUrl = new URL(page.url());
    await trigger.click();
    await page.getByRole('menuitem', { name: '退出登录' }).click();
    // Guard preserves intended destination in `next`; pathname must be /login.
    await page.waitForURL((u) => u.pathname === '/login');
    const loginUrl = new URL(page.url());
    expect(loginUrl.pathname).toBe('/login');
    const nextParam = loginUrl.searchParams.get('next');
    if (nextParam !== null) {
      expect(nextParam.startsWith('/') && !nextParam.startsWith('//')).toBe(true);
      const nextUrl = new URL(nextParam, loginUrl.origin);
      expect(nextUrl.origin).toBe(loginUrl.origin);
      expect(nextUrl.pathname).toBe(fromUrl.pathname);
    }
    await expect(page.getByRole('heading', { name: '欢迎回来' })).toBeVisible();
    expect((await page.request.get('/api/me')).status()).toBe(401);
  } finally {
    await userCtx.close();
    await adminCtx.close();
  }
});

test('A-R2-01 列表滚动恢复、损坏缓存容错与不同筛选不串用位置（真实后端）', async ({ page }) => {
  const suffix = shortSuffix();
  const channel = `a1-scroll-${suffix}`;
  expect(channel.length).toBeLessThanOrEqual(20);
  const created = await page.request.post('/api/channels', {
    data: { type: 'none', name: channel, config: {}, enabled: true },
  });
  expect(created.ok(), await created.text()).toBeTruthy();
  const channelId = (await created.json()).data.id as number;
  const pageErrors: string[] = [];
  page.on('pageerror', (err) => pageErrors.push(err.message));

  try {
    for (let i = 1; i <= 12; i += 1) {
      const sent = await page.request.post('/api/messages', {
        data: { channel, title: `A1Scroll-${suffix}-${i}`, content: `scroll-${i}` },
      });
      expect(sent.ok(), await sent.text()).toBeTruthy();
    }
    const listUrl = `/messages?channel=${encodeURIComponent(channel)}`;
    await page.setViewportSize({ width: 1280, height: 480 });
    await page.goto(listUrl);
    await expect(page.locator('.data-table tbody tr')).toHaveCount(10);

    // Corrupt cache must not throw and is cleaned up.
    await page.evaluate(() => sessionStorage.setItem('np-messages-list-scroll', '{bad json'));
    await page.reload();
    await expect(page.locator('.data-table tbody tr')).toHaveCount(10);
    await expect
      .poll(() => page.evaluate(() => sessionStorage.getItem('np-messages-list-scroll')))
      .toBeNull();

    // Returning from detail restores the saved scroll offset.
    await page.evaluate(() => {
      document.documentElement.style.scrollBehavior = 'auto';
      window.scrollTo(0, document.documentElement.scrollHeight);
    });
    const savedY = await page.evaluate(() => window.scrollY);
    expect(savedY).toBeGreaterThan(50);
    await page.locator('.data-table tbody tr').last().locator('a.title-link').click();
    await expect(page).toHaveURL(/\/messages\/\d+$/);
    await page.getByRole('link', { name: '返回列表' }).click();
    await expect(page).toHaveURL(/channel=/);
    await expect(page.locator('.data-table tbody tr')).toHaveCount(10);
    await expect
      .poll(() => page.evaluate(() => window.scrollY), { timeout: 5000 })
      .toBeGreaterThanOrEqual(Math.max(0, savedY - 30));

    // A cached position from another filter must not be applied.
    await page.evaluate(() =>
      sessionStorage.setItem(
        'np-messages-list-scroll',
        JSON.stringify({ search: '?channel=another-filter', y: 400 }),
      ),
    );
    await page.goto(listUrl);
    await expect(page.locator('.data-table tbody tr')).toHaveCount(10);
    await expect.poll(() => page.evaluate(() => window.scrollY)).toBe(0);
    expect(pageErrors).toEqual([]);
  } finally {
    await page.request.delete(`/api/channels/${channelId}`);
  }
});

test('A-R2-04 连续推送 12 条只显示最新 10 条且删除后不复活（真实后端）', async ({ page }) => {
  const suffix = shortSuffix();
  const channel = `a1-seq-${suffix}`;
  expect(channel.length).toBeLessThanOrEqual(20);
  const created = await page.request.post('/api/channels', {
    data: { type: 'none', name: channel, config: {}, enabled: true },
  });
  expect(created.ok(), await created.text()).toBeTruthy();
  const channelId = (await created.json()).data.id as number;

  try {
    await page.goto('/');
    await expect(page.getByRole('heading', { name: '工作台' })).toBeVisible();
    for (let i = 1; i <= 12; i += 1) {
      const sent = await page.request.post('/api/messages', {
        data: { channel, title: `A1Seq-${suffix}-${i}`, content: `seq-${i}` },
      });
      expect(sent.ok(), await sent.text()).toBeTruthy();
    }
    await expect(page.locator('.message-list .message-row')).toHaveCount(10, { timeout: 15000 });
    const apiIds = async () => {
      const res = await page.request.get('/api/messages?page=1&page_size=10');
      expect(res.ok(), await res.text()).toBeTruthy();
      return ((await res.json()).data.items as Array<{ id: number; title: string | null }>).map((m) => m.id);
    };
    const uiIds = async () =>
      page
        .locator('.message-list .message-row')
        .evaluateAll((rows) => rows.map((row) => Number((row.getAttribute('href') ?? '').split('/').pop())));

    const expected12 = await apiIds();
    expect(expected12).toHaveLength(10);
    await expect.poll(uiIds).toEqual(expected12);
    expect(new Set(await uiIds()).size).toBe(10);
    await expect(page.locator('.message-list .message-row').first()).toContainText(`A1Seq-${suffix}-12`);

    // Delete the newest row, then trigger a refresh with message 13.
    const deletedId = expected12[0];
    const deleted = await page.request.delete(`/api/messages/${deletedId}`);
    expect(deleted.ok(), await deleted.text()).toBeTruthy();
    const sent13 = await page.request.post('/api/messages', {
      data: { channel, title: `A1Seq-${suffix}-13`, content: 'seq-13' },
    });
    expect(sent13.ok(), await sent13.text()).toBeTruthy();
    await expect(page.locator('.message-list .message-row').first()).toContainText(`A1Seq-${suffix}-13`, {
      timeout: 15000,
    });
    await expect(page.locator('.message-list .message-row')).toHaveCount(10);
    const expected13 = await apiIds();
    expect(expected13).toHaveLength(10);
    expect(expected13).not.toContain(deletedId);
    await expect.poll(uiIds).toEqual(expected13);
    expect(new Set(await uiIds()).size).toBe(10);
    await expect(page.locator('.message-list .message-row').filter({ hasText: `A1Seq-${suffix}-12` })).toHaveCount(0);
  } finally {
    await page.request.delete(`/api/channels/${channelId}`);
  }
});
