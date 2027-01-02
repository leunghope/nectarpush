import { mkdir } from 'node:fs/promises';
import { join } from 'node:path';
import { expect, test } from '@playwright/test';

// 本地隔离 E2E 数据。代码、令牌及输入值统一遮盖后才保存截图。
const routes = [
  ['workbench', '/'], ['message-new', '/messages/new'],
  ['channels', '/channels'], ['channel-new', '/channels/new'],
  ['webhooks', '/webhooks'], ['webhook-new', '/webhooks/new'],
  ['users', '/users'], ['user-new', '/users/new'],
  ['profile', '/me'], ['push', '/me/push'], ['settings', '/settings'],
  ['other', '/settings/other'], ['about', '/about'], ['notfound', '/no-such-page'],
] as const;

test('S3-S6 主要页面在明暗与桌面手机下加载并保留脱敏截图', async ({ page }) => {
  test.setTimeout(120_000);
  const output = process.env.NP_UI_S36_EVIDENCE;
  if (output) await mkdir(output, { recursive: true });
  for (const [name, route] of routes) {
    for (const [width, height] of [[1280, 800], [390, 844]]) {
      for (const theme of ['light', 'dark']) {
        await page.setViewportSize({ width, height });
        await page.addInitScript((value) => localStorage.setItem('np-theme', value), theme);
        await page.goto(route);
        await expect(page.locator('h1').first()).toBeVisible();
        await expect(page.locator('html')).toHaveAttribute('data-theme', theme);
        await page.evaluate(() => document.fonts.ready);
        await page.mouse.move(0, 0);
        if (output) await page.screenshot({
          path: join(output, name + '-' + width + '-' + theme + '.png'), fullPage: true,
          animations: 'disabled', maskColor: theme === 'dark' ? '#54534b' : '#cec8ba',
          mask: [page.locator('pre, code, input, textarea, .mono')],
        });
      }
    }
  }
});

test('S3-S6 手机主旅程无页面溢出，控件尺寸及明暗文字对比可用', async ({ page }) => {
  test.setTimeout(120_000);
  const results: unknown[] = [];
  for (const [name, route] of routes) {
    for (const theme of ['light', 'dark']) {
      await page.setViewportSize({ width: 390, height: 844 });
      await page.addInitScript((value) => localStorage.setItem('np-theme', value), theme);
      await page.goto(route);
      await expect(page.locator('h1').first()).toBeVisible();
      await expect(page.locator('html')).toHaveAttribute('data-theme', theme);
      const result = await page.evaluate(() => {
        const values = (s: string) => (s.match(/[0-9.]+/g) || []).map(Number);
        const lum = (rgb: number[]) => rgb.slice(0, 3).map(n => n / 255).map(n => n <= 0.04045 ? n / 12.92 : ((n + 0.055) / 1.055) ** 2.4).reduce((a, n, i) => a + n * [0.2126, 0.7152, 0.0722][i], 0);
        const bg = (el: Element | null): number[] => {
          if (!el) return [255, 255, 255];
          const rgba = values(getComputedStyle(el).backgroundColor);
          return rgba.length === 4 && rgba[3] === 0 ? bg(el.parentElement) : rgba;
        };
        const visible = (el: Element) => { const r = el.getBoundingClientRect(); return r.width > 0 && r.height > 0 && getComputedStyle(el).visibility !== 'hidden'; };
        const texts = [...document.querySelectorAll('h1, .page-head p, .data-table th, .field-label')].filter(visible).map(el => {
          const a = lum(values(getComputedStyle(el).color)); const b = lum(bg(el));
          return { name: el.tagName + '.' + el.className, ratio: (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05) };
        });
        const controls = [...document.querySelectorAll('.page .btn, .auth-shell .btn, .page .input, .auth-shell .input, .page .select, .page .switch')].filter(visible).map(el => {
          const r = el.getBoundingClientRect();
          return { name: el.tagName + '.' + el.className, width: r.width, height: r.height };
        });
        return { viewport: innerWidth, width: document.documentElement.scrollWidth, texts, controls };
      });
      expect(result.width, name + ' ' + theme + ' 页面横向溢出').toBeLessThanOrEqual(result.viewport);
      for (const c of result.texts) expect(c.ratio, name + ' ' + theme + ' ' + c.name).toBeGreaterThanOrEqual(4.5);
      for (const c of result.controls) expect(c.height, name + ' ' + c.name).toBeGreaterThanOrEqual(44);
      results.push({ name, theme, ...result });
    }
  }
  if (process.env.NP_UI_S36_EVIDENCE) {
    const { writeFile } = await import('node:fs/promises');
    await writeFile(join(process.env.NP_UI_S36_EVIDENCE, 'measurements.json'), JSON.stringify(results, null, 2));
  }
});
