import { expect, test, type Page } from '@playwright/test';

/**
 * A1-01 / A1-03 regressions:
 * - target combinations and disabled-channel states against a local channel stub
 * - preview validation shares the same rules as the primary button / shortcut
 * - failed sends keep input, slow sends submit once, async acceptance is not success
 * - resend creates a new persisted record and keeps the original
 */

type StubChannel = {
  id: number;
  name: string;
  type: string;
  enabled: boolean;
  config: Record<string, string>;
  created_at: string;
};

function stubChannels(): StubChannel[] {
  const created = '2026-12-31T00:00:00Z';
  return [
    // Disabled first: the console must skip it instead of auto-selecting it.
    { id: 3, name: 'stub-off', type: 'none', enabled: false, config: {}, created_at: created },
    { id: 1, name: 'stub-a', type: 'none', enabled: true, config: {}, created_at: created },
    { id: 2, name: 'stub-b', type: 'none', enabled: true, config: {}, created_at: created },
    { id: 4, name: 'stub-group', type: 'group', enabled: true, config: { other: '1,2' }, created_at: created },
    { id: 5, name: 'stub-mail', type: 'email', enabled: true, config: { account_id: 'me@example.com' }, created_at: created },
  ];
}

async function routeStubChannels(page: Page) {
  type Mode = 'ok' | 'all-disabled' | 'empty' | 'error' | 'loading';
  const state: { mode: Mode; release: (() => void) | null } = { mode: 'ok', release: null };
  const sentBodies: Array<Record<string, unknown>> = [];

  await page.route('**/api/channels', async (route) => {
    const url = new URL(route.request().url());
    if (url.pathname !== '/api/channels' || route.request().method() !== 'GET') {
      await route.continue();
      return;
    }
    if (state.mode === 'loading') {
      await new Promise<void>((resolve) => {
        state.release = resolve;
      });
    }
    if (state.mode === 'error') {
      await route.fulfill({
        status: 400,
        contentType: 'application/json',
        body: JSON.stringify({ success: false, message: 'stub channels failed', code: 'VALIDATION_FAILED' }),
      });
      return;
    }
    let items = stubChannels();
    if (state.mode === 'all-disabled') items = items.map((c) => ({ ...c, enabled: false }));
    if (state.mode === 'empty') items = [];
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        success: true,
        data: {
          items,
          page: { page: 1, page_size: Math.max(items.length, 1), total: items.length, total_pages: items.length ? 1 : 0 },
        },
      }),
    });
  });

  await page.route('**/api/messages', async (route) => {
    const req = route.request();
    if (req.method() !== 'POST') {
      await route.continue();
      return;
    }
    sentBodies.push((req.postDataJSON() ?? {}) as Record<string, unknown>);
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        success: true,
        message: '发送成功',
        data: { uuid: `stub-${sentBodies.length}`, status: 'success' },
      }),
    });
  });

  return { state, sentBodies };
}

test('A1-01 目标组合、停用通道状态与预览校验（本地替身）', async ({ page }) => {
  const { state, sentBodies } = await routeStubChannels(page);

  try {
    await page.goto('/');
    await expect(page.getByRole('heading', { name: '工作台' })).toBeVisible();
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');
    await expect(page.locator('#wb-channel option[value="stub-off"]')).toBeDisabled();
    await expect(page.locator('#wb-channel option[value="stub-off"]')).toContainText('已停用');

    // empty target -> selected channel only
    await expect(page.locator('#wb-target-scope')).toContainText('仅发送到所选通道「stub-a」');

    // a|b with a duplicate: warning shown, server-side non-dedup preserved
    await page.locator('#wb-to').fill('stub-a|stub-a');
    await expect(page.locator('#wb-target-scope')).toContainText('按目标选择器发送到 2 个通道');
    await expect(page.locator('#wb-target-scope')).toContainText('会被重复投递 2 次');
    await expect(page.locator('#wb-target-scope')).toContainText('服务端不会去重');
    await page.locator('#wb-title').fill('Stub duplicate target');
    await page.locator('#wb-content').fill('dup body');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect.poll(() => sentBodies.length).toBe(1);
    expect(sentBodies[0].to).toBe('stub-a|stub-a');

    // @all broadcast scope excludes disabled channels and warns about group overlap
    await page.locator('#wb-to').fill('@all');
    await expect(page.locator('#wb-target-scope')).toContainText('广播到全部启用通道（4 个）');
    await expect(page.locator('#wb-target-scope')).toContainText('已停用通道不参与：stub-off');
    await expect(page.locator('#wb-target-scope')).toContainText('重复投递');

    // A-R3-06: group selected directly with EMPTY `to` -> group fan-out wording.
    await page.locator('#wb-channel').selectOption('stub-group');
    await page.locator('#wb-to').fill('');
    await expect(page.locator('#wb-target-scope')).toContainText(
      '仅发送到所选群组通道「stub-group」（群组会扇出到其 2 个子通道）',
    );
    await page.locator('#wb-title').fill('Stub group empty target');
    await page.locator('#wb-content').fill('group body');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect.poll(() => sentBodies.length).toBe(2);
    expect(sentBodies[1].channel).toBe('stub-group');
    expect(sentBodies[1].to).toBeUndefined();
    await expect(page.getByRole('button', { name: '发送消息' })).toBeEnabled();

    // Explicit `to=stub-group` -> selector summary, expands to 2 delivery targets.
    // Successful send clears the form; refill title and content so this send issues a real POST.
    await expect(page.locator('#wb-title')).toHaveValue('');
    await expect(page.locator('#wb-content')).toHaveValue('');
    await page.locator('#wb-channel').selectOption('stub-a');
    await page.locator('#wb-to').fill('stub-group');
    await page.locator('#wb-title').fill('Stub group selector');
    await page.locator('#wb-content').fill('selector body');
    await expect(page.locator('#wb-target-scope')).toContainText('按目标选择器发送到 1 个通道：stub-group');
    await expect(page.locator('#wb-target-scope')).toContainText('展开群组后共 2 个投递目标');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect.poll(() => sentBodies.length).toBe(3);
    expect(sentBodies[2].channel).toBe('stub-a');
    expect(sentBodies[2].to).toBe('stub-group');
    await expect(page.getByRole('button', { name: '发送消息' })).toBeEnabled();

    // Group plus one of its children overlaps -> duplicate delivery warning.
    await page.locator('#wb-to').fill('stub-group|stub-a');
    await expect(page.locator('#wb-target-scope')).toContainText('会被重复投递 2 次');
    await expect(page.locator('#wb-target-scope')).toContainText('群组「stub-group」');
    await expect(page.locator('#wb-target-scope')).toContainText('通道「stub-a」');

    // invalid targets never trigger a POST
    const sentBeforeInvalid = sentBodies.length;
    await page.locator('#wb-to').fill('missing');
    await expect(page.locator('#wb-target-scope')).toContainText('不存在的通道「missing」');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect.poll(() => sentBodies.length).toBe(sentBeforeInvalid);
    await page.locator('#wb-to').fill('stub-off');
    await expect(page.locator('#wb-target-scope')).toContainText('已停用');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect.poll(() => sentBodies.length).toBe(sentBeforeInvalid);

    // keyboard shortcut follows the same validation
    await page.locator('#wb-to').fill('missing');
    await page.locator('#wb-content').focus();
    await page.keyboard.press('Control+Enter');
    await expect(page.locator('#wb-target-scope')).toContainText('不存在的通道「missing」');
    await expect.poll(() => sentBodies.length).toBe(sentBeforeInvalid);

    // 非邮件通道按通道名解释邮箱形目标，邮件通道才解释为收件人。
    await page.locator('#wb-to').fill('other@example.com');
    await expect(page.locator('#wb-target-scope')).toContainText('不存在的通道「other@example.com」');
    await page.locator('#wb-channel').selectOption('stub-mail');
    await page.locator('#wb-to').fill('me@example.com');
    await expect(page.locator('#wb-target-scope')).toContainText('发送到绑定邮箱 me@example.com');
    await page.locator('#wb-to').fill('other@example.com');
    await expect(page.locator('#wb-target-scope')).toContainText('向他人发送邮件');
    await expect(page.locator('#wb-target-scope')).toContainText('频率限制');

    // full-screen preview: summary + validation error visible + no POST
    await page.goto('/messages/new');
    await expect(page.locator('#nm-channel')).toHaveValue('stub-a');
    await page.locator('#nm-title').fill('Stub preview title');
    await page.locator('#nm-content').fill('preview body');
    await page.locator('#nm-format').selectOption('code');
    await page.locator('#nm-to').fill('missing');
    await page.getByRole('button', { name: '全屏预览' }).click();
    await expect(page.getByRole('heading', { name: '预览消息' })).toBeVisible();
    await expect(page.getByText('Stub preview title').first()).toBeVisible();
    await expect(page.getByText('代码').first()).toBeVisible();
    await expect(page.getByText('stub-a').first()).toBeVisible();
    const sentBeforePreview = sentBodies.length;
    await page.getByRole('button', { name: '确认发送' }).click();
    await expect(page.getByText('不存在的通道「missing」').first()).toBeVisible();
    await expect.poll(() => sentBodies.length).toBe(sentBeforePreview);
    await page.getByRole('button', { name: '返回编辑' }).click();
    await expect(page.locator('#nm-content')).toHaveValue('preview body');
    await expect(page.getByText('不存在的通道「missing」').first()).toBeVisible();
    await page.getByRole('button', { name: '发送', exact: true }).click();
    await expect.poll(() => sentBodies.length).toBe(sentBeforePreview);

    // loading state: option visible, select disabled until released
    state.mode = 'loading';
    await page.goto('/', { waitUntil: 'domcontentloaded' });
    await expect(page.locator('#wb-channel')).toBeDisabled();
    await expect(page.locator('#wb-channel')).toContainText('正在加载通道…');
    await expect.poll(() => state.release !== null).toBe(true);
    state.mode = 'ok';
    const release = state.release;
    state.release = null;
    release?.();
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');

    // request failure: explicit retry recovers
    state.mode = 'error';
    await page.goto('/');
    await expect(page.getByText('通道列表加载失败：stub channels failed')).toBeVisible();
    await expect(page.getByRole('button', { name: '重试' })).toBeVisible();
    state.mode = 'ok';
    await page.getByRole('button', { name: '重试' }).click();
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');

    // all disabled: no silent selection, send disabled, enable entry offered
    state.mode = 'all-disabled';
    await page.goto('/');
    await expect(page.getByText('全部通道均已停用，请先启用至少一个通道后再发送。')).toBeVisible();
    await expect(page.locator('#wb-channel')).toHaveValue('');
    await expect(page.getByRole('link', { name: '前往通道管理' })).toBeVisible();
    await expect(page.getByRole('button', { name: '发送消息' })).toBeDisabled();

    // no channels: create entry offered
    state.mode = 'empty';
    await page.goto('/');
    await expect(page.getByText('还没有可用通道，请先创建一个通道再发送消息。')).toBeVisible();
    await expect(page.getByRole('link', { name: '创建通道' })).toBeVisible();
    await expect(page.locator('#wb-channel')).toBeDisabled();
    await expect(page.getByRole('button', { name: '发送消息' })).toBeDisabled();
  } finally {
    state.release?.();
  }
});

test('A1-03 失败保留输入、预览错误、慢请求单次提交、异步受理与重发新记录', async ({ page }) => {
  const suffix = crypto.randomUUID().replace(/-/g, '').slice(0, 8);
  const failChannel = `a1-fail-${suffix}`;
  const okChannel = `a1-ok-${suffix}`;
  expect(failChannel.length).toBeLessThanOrEqual(20);
  expect(okChannel.length).toBeLessThanOrEqual(20);
  const failTitle = `A1 fail ${suffix}`;

  const failRes = await page.request.post('/api/channels', {
    data: { type: 'client', name: failChannel, config: { secret: crypto.randomUUID() }, enabled: true },
  });
  expect(failRes.ok(), await failRes.text()).toBeTruthy();
  const failId = (await failRes.json()).data.id as number;
  const okRes = await page.request.post('/api/channels', {
    data: { type: 'none', name: okChannel, config: {}, enabled: true },
  });
  expect(okRes.ok(), await okRes.text()).toBeTruthy();
  const okId = (await okRes.json()).data.id as number;

  let slowPosts = 0;
  await page.route('**/api/messages', async (route) => {
    const req = route.request();
    if (req.method() !== 'POST') {
      await route.continue();
      return;
    }
    const body = (req.postDataJSON() ?? {}) as { title?: string };
    if (body.title === `A1 slow send ${suffix}`) {
      slowPosts += 1;
      await new Promise((resolve) => setTimeout(resolve, 600));
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          message: '发送成功',
          data: { uuid: 'a'.repeat(32), status: 'success' },
        }),
      });
      return;
    }
    await route.continue();
  });

  try {
    // HTTP 200 business failure keeps the draft and offers a detail path.
    await page.goto('/');
    await expect(page.locator('#wb-channel')).toBeEnabled();
    await page.locator('#wb-channel').selectOption(failChannel);
    await page.locator('#wb-title').fill(failTitle);
    await page.locator('#wb-content').fill('保留这份草稿');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect(page.getByRole('alert').filter({ hasText: '客户端未连接' })).toBeVisible();
    await expect(page.locator('#wb-content')).toHaveValue('保留这份草稿');
    await expect(page.locator('.toast-success')).toHaveCount(0);
    await expect(page.getByRole('link', { name: '查看详情' })).toBeVisible();

    // Full-screen preview shows validation errors and preserves the draft.
    await page.goto('/messages/new');
    await expect(page.locator('#nm-channel')).toBeEnabled();
    await page.locator('#nm-channel').selectOption(failChannel);
    await page.locator('#nm-title').fill('A1 preview draft');
    await page.locator('#nm-content').fill('preview body');
    await page.locator('#nm-to').fill('no-such-channel');
    await page.getByRole('button', { name: '全屏预览' }).click();
    await expect(page.getByRole('heading', { name: '预览消息' })).toBeVisible();
    await page.getByRole('button', { name: '确认发送' }).click();
    await expect(page.getByText('不存在的通道「no-such-channel」').first()).toBeVisible();
    await page.getByRole('button', { name: '返回编辑' }).click();
    await expect(page.locator('#nm-content')).toHaveValue('preview body');
    await expect(page.getByText('不存在的通道「no-such-channel」').first()).toBeVisible();

    // Slow request: rapid double click + shortcut submit exactly once.
    await page.goto('/');
    await expect(page.locator('#wb-channel')).toBeEnabled();
    await page.locator('#wb-channel').selectOption(okChannel);
    await page.locator('#wb-title').fill(`A1 slow send ${suffix}`);
    await page.locator('#wb-content').fill('slow body');
    await page.evaluate(() => {
      const button = Array.from(document.querySelectorAll('button')).find((b) =>
        b.textContent?.includes('发送消息'),
      );
      button?.click();
      button?.click();
      const compose = document.querySelector('section.compose');
      compose?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', ctrlKey: true, bubbles: true }));
    });
    await expect(page.locator('#wb-title')).toBeDisabled();
    await expect(page.locator('#wb-content')).toBeDisabled();
    await expect(page.locator('#wb-to')).toBeDisabled();
    await expect(page.locator('#wb-channel')).toBeDisabled();
    await expect(page.locator('.toast-success')).toContainText('消息已发送', { timeout: 5000 });
    expect(slowPosts).toBe(1);
    await expect(page.locator('#wb-content')).toBeEnabled();

    // Async acceptance is "accepted", never reported as delivered success; once the
    // server delivers, the stale pending notice is replaced/withdrawn for this uuid.
    await page.goto('/');
    await expect(page.locator('#wb-channel')).toBeEnabled();
    await page.locator('#wb-channel').selectOption(okChannel);
    await page.getByRole('switch', { name: '异步投递' }).click();
    await page.locator('#wb-title').fill(`A1 async ${suffix}`);
    await page.locator('#wb-content').fill('async body');

    // Briefly hold status GETs (POST still goes straight to real Go) so acceptance UI is deterministic.
    let holdAsyncReads = true;
    let releaseGate!: () => void;
    const gate = new Promise<void>((resolve) => {
      releaseGate = resolve;
    });
    const gateTimeout = setTimeout(() => releaseGate(), 3000);
    // Only hold status-refresh GETs; let resolveDetailId's page_size=100 lookup finish so `deliver` resolves.
    const statusQueryPredicate = (url: URL) =>
      url.pathname === '/api/messages' || /^\/api\/messages\/\d+$/.test(url.pathname);
    await page.route(statusQueryPredicate, async (route) => {
      const url = new URL(route.request().url());
      const isDetailLookup = url.searchParams.get('page_size') === '100';
      if (route.request().method() === 'GET' && !isDetailLookup && holdAsyncReads) {
        await gate;
      }
      await route.continue();
    });
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect(page.locator('.toast-info')).toContainText('已提交异步发送');
    await expect(page.locator('.toast-success')).toHaveCount(0);
    await expect(page.getByText('消息已受理，投递尚未完成；请稍后查看最终状态。')).toBeVisible();
    holdAsyncReads = false;
    clearTimeout(gateTimeout);
    releaseGate();
    await page.unroute(statusQueryPredicate);

    await expect(
      page.locator('.message-list .message-row').filter({ hasText: `A1 async ${suffix}` }).getByText('全部成功'),
    ).toBeVisible({ timeout: 15000 });
    await expect(page.getByText(/投递尚未完成/)).toHaveCount(0, { timeout: 10000 });

    // Resend creates a new record when persistence is enabled; original stays.
    const listUrl = `/api/messages?keyword=${encodeURIComponent(failTitle)}&page_size=20`;
    const beforeItems = (await (await page.request.get(listUrl)).json()).data.items as Array<{
      id: number;
      uuid: string;
    }>;
    expect(beforeItems.length).toBeGreaterThanOrEqual(1);
    const original = beforeItems[0];
    await page.goto(`/messages/${original.id}`);
    await expect(page.getByRole('heading', { name: failTitle })).toBeVisible();
    await expect(page.getByText(/「重新发送」会创建新消息记录/)).toBeVisible();
    await page.getByRole('button', { name: '重新发送' }).click();
    await expect(page.locator('.toast-error')).toContainText('客户端未连接');
    await expect(page.getByRole('link', { name: '查看新消息' })).toBeVisible();
    await expect
      .poll(
        async () => {
          const res = await page.request.get(listUrl);
          return ((await res.json()).data.items as Array<{ id: number }>).length;
        },
        { timeout: 10000 },
      )
      .toBe(beforeItems.length + 1);
    const afterItems = (await (await page.request.get(listUrl)).json()).data.items as Array<{
      id: number;
      uuid: string;
    }>;
    expect(afterItems.some((m) => m.id === original.id && m.uuid === original.uuid)).toBe(true);
    expect(afterItems.some((m) => m.uuid !== original.uuid)).toBe(true);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
    await page.request.delete(`/api/channels/${failId}`);
    await page.request.delete(`/api/channels/${okId}`);
  }
});

async function routeStubChannelsOnly(page: Page) {
  await page.route('**/api/channels', async (route) => {
    const url = new URL(route.request().url());
    if (url.pathname !== '/api/channels' || route.request().method() !== 'GET') {
      await route.continue();
      return;
    }
    const items = stubChannels();
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        success: true,
        data: {
          items,
          page: { page: 1, page_size: items.length, total: items.length, total_pages: 1 },
        },
      }),
    });
  });
}

test('A-R2-02 未保存与已保存的部分成功反馈一致（本地替身）', async ({ page }) => {
  let responseMode: 'unsaved' | 'saved' = 'unsaved';
  await routeStubChannelsOnly(page);
  await page.route('**/api/messages**', async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (url.pathname === '/api/messages' && req.method() === 'POST') {
      const body =
        responseMode === 'unsaved'
          ? { success: true, message: '', data: { uuid: 'unsaved', status: 'partial' } }
          : { success: true, message: '', data: { uuid: 'saved-partial-uuid', status: 'partial' } };
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
      return;
    }
    if (url.pathname === '/api/messages' && req.method() === 'GET') {
      if (responseMode === 'saved' && url.searchParams.get('page_size') === '100') {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            success: true,
            data: {
              items: [
                {
                  id: 77,
                  uuid: 'saved-partial-uuid',
                  title: 'saved partial',
                  channel_name: 'stub-a',
                  channel_type: 'none',
                  to: null,
                  status: 'partial',
                  created_at: '2026-12-31T00:00:00Z',
                },
              ],
              page: { page: 1, page_size: 100, total: 1, total_pages: 1 },
            },
          }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: { items: [], page: { page: 1, page_size: 10, total: 0, total_pages: 0 } },
        }),
      });
      return;
    }
    await route.continue();
  });
  try {
    // unsaved partial on the workbench: no saved wording, no history links
    await page.goto('/');
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');
    await page.locator('#wb-title').fill('unsaved partial');
    await page.locator('#wb-content').fill('body');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect(page.locator('.toast-warning')).toContainText('未保存记录，不会出现在消息历史中');
    await expect(page.getByText('部分通道发送失败，本次发送未保存记录，不会出现在消息历史中。')).toBeVisible();
    await expect(page.getByText('消息已保存')).toHaveCount(0);
    await expect(page.getByRole('link', { name: '查看详情' })).toHaveCount(0);
    await expect(page.getByRole('link', { name: '查看消息列表' })).toHaveCount(0);

    // unsaved partial on new message: stays on page, no detail/list link
    await page.goto('/messages/new');
    await expect(page.locator('#nm-channel')).toHaveValue('stub-a');
    await page.locator('#nm-title').fill('unsaved partial new');
    await page.locator('#nm-content').fill('body');
    await page.getByRole('button', { name: '发送', exact: true }).click();
    await expect(page.locator('.toast-warning')).toContainText('未保存记录，不会出现在消息历史中');
    await expect(page.getByText('部分通道发送失败，且未保存记录，不会出现在消息历史中。')).toBeVisible();
    await expect(page).toHaveURL(/\/messages\/new$/);
    await expect(page.getByText('消息已保存')).toHaveCount(0);
    await expect(page.getByRole('link', { name: '查看详情' })).toHaveCount(0);

    // saved partial: explicit saved wording + numeric detail link
    responseMode = 'saved';
    await page.goto('/');
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');
    await page.locator('#wb-title').fill('saved partial');
    await page.locator('#wb-content').fill('body');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect(page.locator('.toast-warning')).toContainText('部分通道发送失败，请在消息详情中查看');
    await expect(page.getByText('部分通道发送失败，消息已保存；请查看失败项并重试。')).toBeVisible();
    await expect(page.getByRole('link', { name: '查看详情' })).toHaveAttribute('href', '/messages/77');
    await expect(page.locator('a[href*="saved-partial-uuid"]')).toHaveCount(0);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('A-R2-05 提交期间锁定编辑，失败保留输入（本地替身）', async ({ page }) => {
  let release: (() => void) | null = null;
  let mode: 'success' | 'failed' = 'success';
  let postAttempts = 0;
  await routeStubChannelsOnly(page);
  await page.route('**/api/messages**', async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (url.pathname === '/api/messages' && req.method() === 'POST') {
      postAttempts += 1;
      await new Promise<void>((resolve) => {
        release = resolve;
      });
      const body =
        mode === 'success'
          ? { success: true, message: '发送成功', data: { uuid: 'c'.repeat(32), status: 'success' } }
          : { success: false, message: '客户端未连接', data: { uuid: 'd'.repeat(32), status: 'failed' } };
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
      return;
    }
    if (url.pathname === '/api/messages' && req.method() === 'GET') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          data: { items: [], page: { page: 1, page_size: 10, total: 0, total_pages: 0 } },
        }),
      });
      return;
    }
    await route.continue();
  });
  try {
    // workbench: fields locked during the pending request, cleared only after success
    await page.goto('/');
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');
    await page.locator('#wb-title').fill('lock title');
    await page.locator('#wb-content').fill('lock body');
    await page.locator('#wb-to').fill('stub-b');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect.poll(() => release !== null).toBe(true);
    await expect(page.locator('#wb-title')).toBeDisabled();
    await expect(page.locator('#wb-content')).toBeDisabled();
    await expect(page.locator('#wb-to')).toBeDisabled();
    await expect(page.locator('#wb-channel')).toBeDisabled();
    await expect(page.locator('#wb-title')).toHaveValue('lock title');
    await expect(page.locator('#wb-content')).toHaveValue('lock body');
    const r1 = release!;
    release = null;
    r1();
    await expect(page.locator('.toast-success')).toContainText('消息已发送');
    await expect(page.locator('#wb-content')).toBeEnabled();
    await expect(page.locator('#wb-content')).toHaveValue('');

    // new message: failure keeps the draft and re-enables editing (inline alert, no duplicate toast)
    mode = 'failed';
    await page.goto('/messages/new');
    await expect(page.locator('#nm-channel')).toHaveValue('stub-a');
    await page.locator('#nm-title').fill('nm lock title');
    await page.locator('#nm-content').fill('nm lock body');
    await page.locator('#nm-to').fill('stub-b');
    const postsBeforeNm = postAttempts;
    await page.getByRole('button', { name: '发送', exact: true }).click();
    await expect.poll(() => release !== null).toBe(true);
    await expect(page.locator('#nm-title')).toBeDisabled();
    await expect(page.locator('#nm-content')).toBeDisabled();
    await expect(page.locator('#nm-to')).toBeDisabled();
    await expect(page.locator('#nm-channel')).toBeDisabled();
    await expect(page.getByRole('button', { name: '全屏预览' })).toBeDisabled();
    const r2 = release!;
    release = null;
    r2();
    await expect(page.getByRole('alert').filter({ hasText: '客户端未连接' })).toBeVisible();
    await expect(page.locator('.toast-error')).toHaveCount(0);
    await expect(page.locator('.toast-success')).toHaveCount(0);
    await expect(page.locator('#nm-content')).toBeEnabled();
    await expect(page.locator('#nm-content')).toHaveValue('nm lock body');
    await expect(page.locator('#nm-title')).toBeEnabled();
    await expect(page.locator('#nm-title')).toHaveValue('nm lock title');
    await expect(page.locator('#nm-to')).toBeEnabled();
    await expect(page.locator('#nm-to')).toHaveValue('stub-b');
    await expect(page.locator('#nm-channel')).toBeEnabled();
    await expect(page.getByRole('button', { name: '全屏预览' })).toBeEnabled();
    expect(postAttempts - postsBeforeNm).toBe(1);
  } finally {
    release?.();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('A-R2-06 已保存但无法解析内部 ID 时保留 UUID 追踪后备（本地替身）', async ({ page }) => {
  const uuid = 'b'.repeat(32);
  let postMode: 'success' | 'failed' = 'success';
  await routeStubChannelsOnly(page);
  await page.route('**/api/messages**', async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (url.pathname === '/api/messages' && req.method() === 'POST') {
      const body =
        postMode === 'success'
          ? { success: true, message: '发送成功', data: { uuid, status: 'success' } }
          : { success: false, message: '客户端未连接', data: { uuid, status: 'failed' } };
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
      return;
    }
    if (url.pathname === '/api/messages' && req.method() === 'GET') {
      await route.fulfill({
        status: 400,
        contentType: 'application/json',
        body: JSON.stringify({ success: false, message: 'lookup unavailable', code: 'VALIDATION_FAILED' }),
      });
      return;
    }
    await route.continue();
  });
  try {
    const fallbackText =
      '暂未定位到内部消息 ID；请在消息列表中按标题、描述或内容查找（关键词搜索不支持 UUID）。';

    // workbench saved success + lookup failure: UUID fallback + generic list link
    await page.goto('/');
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');
    await page.locator('#wb-title').fill('tracking success');
    await page.locator('#wb-content').fill('body');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect(page.locator('.toast-success')).toContainText('消息已发送');
    await expect(page.getByText('公开 UUID：')).toBeVisible();
    await expect(page.locator('.alert').filter({ hasText: uuid })).toBeVisible();
    await expect(page.getByText(fallbackText)).toBeVisible();
    await expect(page.getByRole('link', { name: '查看消息列表' })).toHaveAttribute('href', '/messages');
    await expect(page.locator(`a[href*="${uuid}"]`)).toHaveCount(0);

    // new message saved success + lookup failure: stays on page with fallback
    await page.goto('/messages/new');
    await expect(page.locator('#nm-channel')).toHaveValue('stub-a');
    await page.locator('#nm-title').fill('tracking new');
    await page.locator('#nm-content').fill('body');
    await page.getByRole('button', { name: '发送', exact: true }).click();
    await expect(page.locator('.toast-success')).toContainText('消息已发送');
    await expect(page).toHaveURL(/\/messages\/new$/);
    await expect(page.getByText(fallbackText)).toBeVisible();
    await expect(page.getByRole('link', { name: '查看消息列表' })).toHaveAttribute('href', '/messages');

    // workbench saved business failure + lookup failure: error + UUID fallback, no UUID URL
    postMode = 'failed';
    await page.goto('/');
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');
    await page.locator('#wb-title').fill('tracking failed');
    await page.locator('#wb-content').fill('body');
    await page.getByRole('button', { name: '发送消息' }).click();
    await expect(page.getByRole('alert').filter({ hasText: '客户端未连接' })).toBeVisible();
    await expect(page.getByRole('alert').filter({ hasText: uuid })).toBeVisible();
    await expect(page.getByRole('link', { name: '查看消息列表' })).toHaveAttribute('href', '/messages');
    await expect(page.locator(`a[href*="${uuid}"]`)).toHaveCount(0);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('A-R3-01 异步受理与终态提示按同一消息身份收敛、收敛后停止补拉（本地替身）', async ({ page }) => {
  const targetId = 424242;
  const otherId = 424241;
  const targetUuid = 'a1r3target000000000000000000000001';
  let targetStatus: 'async_pending' | 'success' = 'async_pending';
  let otherStatus: 'async_pending' | 'success' = 'async_pending';
  let detailGets = 0;
  const postBodies: Array<Record<string, unknown>> = [];

  await routeStubChannelsOnly(page);
  // Keep SSE disconnected so UI updates must come from enabled query refetches, not SSE.
  await page.route('**/api/events', (route) => route.abort());

  const item = (id: number, uuid: string, title: string, status: string) => ({
    id,
    uuid,
    title,
    channel_name: 'stub-a',
    channel_type: 'none',
    to: null,
    status,
    created_at: '2026-12-31T06:00:00.000Z',
  });
  const summaryItems = () => [
    item(targetId, targetUuid, 'a-r3-target', targetStatus),
    item(otherId, 'a1r3other0000000000000000000000002', 'a-r3-other', otherStatus),
  ];

  await page.route('**/api/messages**', async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (req.method() === 'POST' && url.pathname === '/api/messages') {
      postBodies.push((req.postDataJSON() ?? {}) as Record<string, unknown>);
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          success: true,
          message: '已受理',
          data: { uuid: targetUuid, status: 'async_pending' },
        }),
      });
      return;
    }
    if (req.method() === 'GET') {
      if (url.pathname === `/api/messages/${targetId}`) {
        detailGets += 1;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            success: true,
            data: {
              ...item(targetId, targetUuid, 'a-r3-target', targetStatus),
              description: null,
              content: 'body',
              url: null,
              render_mode: 'markdown',
              deliveries: [],
            },
          }),
        });
        return;
      }
      if (url.pathname === '/api/messages') {
        const pageSize = Number(url.searchParams.get('page_size')) || 10;
        const isStat = pageSize === 1;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            success: true,
            data: {
              items: isStat ? [] : summaryItems(),
              page: { page: 1, page_size: pageSize, total: isStat ? 0 : 2, total_pages: isStat ? 0 : 1 },
            },
          }),
        });
        return;
      }
    }
    await route.continue();
  });

  try {
    await page.goto('/');
    await expect(page.getByRole('heading', { name: '工作台' })).toBeVisible();
    await expect(page.locator('#wb-channel')).toHaveValue('stub-a');
    await page.getByRole('switch', { name: '异步投递' }).click();
    await page.locator('#wb-title').fill('a-r3-target');
    await page.locator('#wb-content').fill('async body');
    await page.getByRole('button', { name: '发送消息' }).click();

    await expect(page.locator('.toast-info')).toContainText('已提交异步发送');
    await expect(page.locator('.toast-success')).toHaveCount(0);
    await expect(page.getByText('消息已受理，投递尚未完成；请稍后查看最终状态。')).toBeVisible();
    expect(postBodies.length).toBe(1);
    expect(postBodies[0].async).toBe(true);

    // Another message finishes on the server while this one is still async_pending.
    otherStatus = 'success';
    const detailGetsBeforeWindow = detailGets;
    await page.waitForTimeout(1400);
    expect(detailGets).toBeGreaterThan(detailGetsBeforeWindow); // real enabled queries did refetch
    await expect(page.getByText('消息已受理，投递尚未完成；请稍后查看最终状态。')).toBeVisible();
    await expect(page.locator('.toast-info')).toContainText('已提交异步发送');

    // Now only THIS message's server result turns final (no SSE emitted).
    targetStatus = 'success';
    await expect(page.getByText('该消息已完成投递（全部成功）。')).toBeVisible({ timeout: 8000 });
    await expect(page.getByText(/投递尚未完成/)).toHaveCount(0, { timeout: 8000 });
    await expect(page.locator('.toast-info')).toHaveCount(0);

    // Bounded convergence: detail polling stops once final state is read.
    const settledDetailGets = detailGets;
    await page.waitForTimeout(2200);
    expect(detailGets).toBe(settledDetailGets);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});
