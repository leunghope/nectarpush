import { expect, test, type Page } from '@playwright/test';
import { mkdir, writeFile } from 'node:fs/promises';
import { join } from 'node:path';

// 固定脱敏数据，仅替换浏览器读请求。截图仍使用同轮 Go 静态托管的真实 Web。
const rows = [
  ['每日服务运行报告', 'success', '运维通知', '@all'],
  ['支付网关响应超时，需要检查上游服务', 'failed', '告警 Webhook', '值班工程师'],
  ['发布完成 · NectarPush 例行更新', 'partial', '团队群组', '@all'],
  ['夜间巡检任务已加入投递队列', 'async_pending', '运维通知', ''],
  ['数据库备份完成', 'success', '运维通知', ''],
  ['容量预警：日志存储使用率达到阈值', 'pending', '告警 Webhook', '值班工程师'],
  ['每周质量回顾与待办汇总', 'success', '团队群组', '@all'],
  ['这是一条用于检查超长中文标题与英文标识 NectarPushDeliveryReport 共同显示的消息', 'failed', '告警 Webhook', 'very-long-recipient-name@example.invalid'],
  ['证书有效期提醒', 'success', '运维通知', ''],
  ['项目协作摘要', 'success', '团队群组', '@all'],
  ['下一页消息', 'success', '运维通知', ''],
  ['投递回顾', 'success', '团队群组', '@all'],
].map(([title, status, channel_name, to], i) => ({
  id: 9001 + i, uuid: (9001 + i).toString(16).padStart(32, '0'), title, status, channel_name, to,
  channel_id: channel_name === '运维通知' ? 201 : channel_name === '告警 Webhook' ? 202 : 203,
  created_at: new Date(Date.UTC(2027, 0, 2, 2, 32 - i * 3)).toISOString(),
  description: '', content: '仅用于界面验证的合成内容', user_id: 1,
}));

type MockMode = { value: string; wait?: Promise<void> };
async function mockMessages(page: Page, mode: MockMode = { value: 'normal' }) {
  await page.addInitScript(() => {
    // 截图固定连接状态。SSE 的真实行为由 A1 与现有 SSE 测试独立覆盖。
    class QuietEventSource extends EventTarget {
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      constructor() { super(); setTimeout(() => this.onopen?.(), 0); }
      close() {}
    }
    Object.defineProperty(window, 'EventSource', { value: QuietEventSource, configurable: true });
  });
  await page.route((url) => url.pathname === '/api/channels', async (route) => {
    const items = ['运维通知', '告警 Webhook', '团队群组'].map((name, i) => ({
      id: 201 + i, name, type: 'none', enabled: true, description: '', param: {}, user_id: 1,
    }));
    await route.fulfill({ json: { success: true, data: { items, page: { page: 1, page_size: 100, total: 3, total_pages: 1 } } } });
  });
  await page.route('**/api/messages?**', async (route) => {
    if (route.request().method() !== 'GET') return route.fallback();
    const url = new URL(route.request().url());
    if (mode.wait) await mode.wait;
    if (mode.value === 'error') return route.fulfill({ status: 503, json: { success: false, message: '服务暂不可用，请稍后重试' } });
    const keyword = url.searchParams.get('keyword') || '';
    const filtered = mode.value === 'empty' ? [] : rows.filter((r) =>
      (!keyword || r.title.includes(keyword)) &&
      (!url.searchParams.get('status') || r.status === url.searchParams.get('status')) &&
      (!url.searchParams.get('channel') || r.channel_name === url.searchParams.get('channel')));
    const pageNum = Number(url.searchParams.get('page') || 1);
    const pageSize = Number(url.searchParams.get('page_size') || 10);
    await route.fulfill({ json: { success: true, data: {
      items: filtered.slice((pageNum - 1) * pageSize, pageNum * pageSize),
      page: { page: pageNum, page_size: pageSize, total: filtered.length, total_pages: Math.ceil(filtered.length / pageSize) },
    } } });
  });
}

test.afterEach(async ({ page }, info) => {
  if (info.status === info.expectedStatus || !process.env.NP_UI_EVIDENCE_DIR) return;
  const root = page.locator('.messages-page');
  if (await root.count()) {
    await root.screenshot({ path: join(process.env.NP_UI_EVIDENCE_DIR, 'failure-state.png'), animations: 'disabled' });
    await writeFile(join(process.env.NP_UI_EVIDENCE_DIR, 'failure-state.txt'), await root.innerText());
  }
});

test('S2-00 消息样板固定数据与七种视口明暗截图', async ({ page }) => {
  test.setTimeout(120_000);
  await mockMessages(page);
  const output = process.env.NP_UI_EVIDENCE_DIR || (process.env.NP_RUN_EVIDENCE && join(process.env.NP_RUN_EVIDENCE, 'messages-shots'));
  if (output) await mkdir(output, { recursive: true });
  for (const [width, height] of [[1440, 900], [1280, 800], [1024, 768], [768, 1024], [480, 900], [390, 844], [360, 800]]) {
    for (const theme of ['light', 'dark']) {
      await page.setViewportSize({ width, height });
      await page.addInitScript((theme) => localStorage.setItem('np-theme', theme), theme);
      await page.goto('/messages');
      await expect(page.getByRole('heading', { name: '消息列表', exact: true })).toBeVisible();
      await expect(page.getByText('每日服务运行报告', { exact: true })).toBeVisible();
      await expect(page.locator('.sse-banner[data-sse-status]')).toHaveCount(0);
      await page.evaluate(() => document.fonts.ready);
      await page.mouse.move(0, 0);
      if (output) await page.screenshot({ path: join(output, width + '-' + theme + '.png'), fullPage: true, animations: 'disabled' });
    }
  }
});

test('S2-01 搜索筛选分页、菜单键盘与错误空态恢复', async ({ page }) => {
  const mode: MockMode = { value: 'normal' };
  await page.addInitScript(() => localStorage.setItem('np-theme', 'light'));
  await mockMessages(page, mode);
  await page.goto('/messages');
  await expect(page.getByText('每日服务运行报告', { exact: true })).toBeVisible();
  await page.getByLabel('按状态筛选').selectOption('failed');
  await expect(page).toHaveURL(/status=failed/);
  await expect(page.locator('tbody tr')).toHaveCount(2);
  await expect(page.getByLabel('按通道筛选').getByRole('option', { name: '运维通知', exact: true })).toHaveCount(1);
  await page.getByLabel('按通道筛选').selectOption('运维通知');
  await expect(page.getByText('没有找到匹配的消息', { exact: true })).toBeVisible();
  await page.getByRole('button', { name: '清除筛选', exact: true }).first().click();
  await page.getByRole('searchbox', { name: '搜索消息', exact: true }).fill('数据库');
  await expect(page.locator('tbody tr')).toHaveCount(1);
  await expect(page.getByText('数据库备份完成', { exact: true })).toBeVisible();
  await page.getByRole('button', { name: '清除筛选', exact: true }).first().click();
  await page.getByLabel('下一页', { exact: true }).click();
  await expect(page).toHaveURL(/page=2/);
  await expect(page.getByText('下一页消息', { exact: true })).toBeVisible();
  await page.getByLabel('按状态筛选').selectOption('success');
  await expect(page).not.toHaveURL(/page=2/);
  const summary = page.locator('.messages-more summary');
  await summary.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('button', { name: '清空我的消息', exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(page.locator('.messages-more')).not.toHaveAttribute('open', '');
  await expect(summary).toBeFocused();
  await summary.click();
  await page.getByRole('button', { name: '清空我的消息', exact: true }).click();
  const dialog = page.getByRole('dialog', { name: '清空我的消息' });
  await expect(dialog).toContainText('不受当前筛选');
  // Escape must return focus even after it has actually moved into the dialog.
  await expect(dialog.getByRole('button', { name: '取消', exact: true })).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(dialog).toHaveCount(0);
  await expect(summary).toBeFocused();
  await page.setViewportSize({ width: 390, height: 844 });
  await summary.click();
  await page.getByRole('button', { name: '清空我的消息', exact: true }).click();
  const cancel = dialog.getByRole('button', { name: '取消', exact: true });
  await expect(cancel).toBeFocused();
  await cancel.click();
  await expect(dialog).toHaveCount(0);
  await expect(summary).toBeFocused();
  mode.value = 'error';
  await page.getByRole('button', { name: '刷新', exact: true }).click();
  await expect(page.getByRole('alert')).toContainText('加载失败');
  if (process.env.NP_UI_EVIDENCE_DIR) await page.screenshot({ path: join(process.env.NP_UI_EVIDENCE_DIR, 'state-error-390-light.png'), fullPage: true });
  mode.value = 'normal';
  await page.getByRole('button', { name: '重试', exact: true }).click();
  await expect(page.getByRole('alert')).toHaveCount(0);
  mode.value = 'empty';
  await page.goto('/messages');
  await expect(page.getByText('还没有消息', { exact: true })).toBeVisible();
  await expect(page.getByRole('link', { name: '新建消息', exact: true }).last()).toBeVisible();
  if (process.env.NP_UI_EVIDENCE_DIR) await page.screenshot({ path: join(process.env.NP_UI_EVIDENCE_DIR, 'state-empty-390-light.png'), fullPage: true });
  mode.value = 'normal';
  let release: () => void = () => {};
  mode.wait = new Promise<void>((resolve) => { release = resolve; });
  await page.goto('/messages');
  await expect(page.getByRole('status', { name: '正在加载消息' })).toBeVisible();
  if (process.env.NP_UI_EVIDENCE_DIR) await page.screenshot({ path: join(process.env.NP_UI_EVIDENCE_DIR, 'state-loading-390-light.png'), fullPage: true });
  release();
  mode.wait = undefined;
  await expect(page.getByText('每日服务运行报告', { exact: true })).toBeVisible();
});

test('S2-02 样板明暗文字对比度、触控尺寸及窄屏内容边界', async ({ page }) => {
  await mockMessages(page);
  const evidence: unknown[] = [];
  for (const theme of ['light', 'dark']) {
    await page.addInitScript((theme) => localStorage.setItem('np-theme', theme), theme);
    for (const width of [1440, 1024, 768, 480, 390, 360]) {
      await page.setViewportSize({ width, height: 900 });
      await page.goto('/messages');
      await expect(page.getByText('每日服务运行报告', { exact: true })).toBeVisible();
      await page.evaluate(() => document.fonts.ready);
      const result = await page.locator('.messages-page').evaluate((root) => {
        const parse = (value: string) => (value.match(/[0-9.]+/g) || []).map(Number);
        const luminance = (rgb: number[]) => rgb.slice(0, 3).map((n) => n / 255).map((n) => n <= 0.04045 ? n / 12.92 : Math.pow((n + 0.055) / 1.055, 2.4)).reduce((v, n, i) => v + n * [0.2126, 0.7152, 0.0722][i], 0);
        const background = (el: Element | null): number[] => {
          if (!el) return [255, 255, 255];
          const rgb = parse(getComputedStyle(el).backgroundColor);
          return rgb.length === 4 && rgb[3] === 0 ? background(el.parentElement) : rgb;
        };
        const contrasts = Array.from(root.querySelectorAll('h1, label, th, .messages-uuid, .messages-result, .badge, .messages-view a, .messages-create, .messages-time, .messages-target-value')).filter((el) => el.getBoundingClientRect().height > 1).map((el) => {
          const style = getComputedStyle(el);
          const a = luminance(parse(style.color)); const b = luminance(background(el));
          return { selector: el.className || el.tagName, ratio: (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05) };
        });
        const controls = Array.from(root.querySelectorAll('button, summary, .messages-view a, .messages-create, input, select')).map((el) => el.getBoundingClientRect()).filter((r) => r.width > 0 && r.height > 0).map((r) => ({ width: r.width, height: r.height }));
        return { contrasts, controls, pageWidth: document.documentElement.scrollWidth, viewport: innerWidth };
      });
      expect(result.pageWidth, theme + ' ' + width + ' 页面不得横向溢出').toBeLessThanOrEqual(result.viewport);
      for (const c of result.contrasts) expect(c.ratio, theme + ' ' + c.selector).toBeGreaterThanOrEqual(4.5);
      for (const c of result.controls) { expect(c.height).toBeGreaterThanOrEqual(44); expect(c.width).toBeGreaterThanOrEqual(44); }
      evidence.push({ theme, width, ...result });
    }
  }
  const output = process.env.NP_UI_EVIDENCE_DIR;
  if (output) await writeFile(join(output, 'measurements.json'), JSON.stringify(evidence, null, 2));
});
