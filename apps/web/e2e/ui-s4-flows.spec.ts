import { expect, test } from '@playwright/test';

test('通道测试明确使用已保存配置，取消零请求，确认仅向本地替身发送', async ({ page }) => {
  const name = 'local-ui-s4-channel';
  const created = await page.request.post('/api/channels', { data: { type: 'none', name } });
  expect(created.ok()).toBeTruthy();
  const id = (await created.json()).data.id as number;
  let calls = 0;
  await page.route('**/api/channels/' + id + '/test', async (route) => {
    calls++;
    await route.fulfill({ json: { success: true, data: { success: true, latency_ms: 1, message: '本地模拟成功' } } });
  });
  try {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/channels');
    const row = page.locator('tr').filter({ hasText: name });
    await expect(row.getByText('已启用')).toBeVisible();
    await row.getByRole('button', { name: '测试', exact: true }).click();
    const dialog = page.getByRole('dialog', { name: '确认测试发送' });
    await expect(dialog).toContainText('已保存');
    await expect(dialog).toContainText('真实发送');
    await dialog.getByRole('button', { name: '取消' }).click();
    expect(calls).toBe(0);
    await row.getByRole('button', { name: '测试', exact: true }).click();
    await dialog.getByRole('button', { name: '确认测试' }).click();
    await expect.poll(() => calls).toBe(1);
    await page.goto('/channels/' + id + '/edit');
    await page.getByRole('button', { name: /测试发送/ }).click();
    await expect(dialog).toContainText('未保存的配置不会用于本次测试');
    await dialog.getByRole('button', { name: '取消' }).click();
    expect(calls).toBe(1);
    await page.getByRole('button', { name: /测试发送/ }).click();
    await expect(dialog).toBeVisible();
    await page.evaluate(() => {
      history.pushState({ ...(history.state ?? {}), key: 'ui-s4-leave' }, '', '/webhooks');
      window.dispatchEvent(new PopStateEvent('popstate', { state: history.state }));
    });
    await expect(page.getByRole('heading', { name: 'Webhook', exact: true })).toBeVisible();
    await dialog.getByRole('button', { name: '确认测试' }).click();
    await expect(dialog).toHaveCount(0);
    expect(calls).toBe(1);
    await page.goto('/channels/' + id + '/edit');
    await page.getByRole('button', { name: '重新生成', exact: true }).click();
    const rotate = page.getByRole('dialog', { name: '重新生成通道令牌' });
    await expect(rotate).toBeVisible();
    let rotations = 0;
    await page.route('**/api/channels/' + id + '/token', async (route) => {
      rotations++;
      await route.fulfill({ json: { success: true, data: {} } });
    });
    await page.evaluate(() => {
      history.pushState({ ...(history.state ?? {}), key: 'ui-s4-leave-token' }, '', '/webhooks');
      window.dispatchEvent(new PopStateEvent('popstate', { state: history.state }));
    });
    await rotate.getByRole('button', { name: '重新生成', exact: true }).click();
    expect(rotations).toBe(0);
    await page.unroute('**/api/channels/' + id + '/token');
    let releaseRotation = () => {};
    const responseGate = new Promise<void>((resolve) => { releaseRotation = resolve; });
    await page.route('**/api/channels/' + id + '/token', async (route) => {
      rotations++;
      await responseGate;
      await route.fulfill({ json: { success: true, data: { access_token: 'temporary-local-only' } } });
    });
    await page.goto('/channels/' + id + '/edit');
    await page.getByRole('button', { name: '重新生成', exact: true }).click();
    await rotate.getByRole('button', { name: '重新生成', exact: true }).click();
    await expect.poll(() => rotations).toBe(1);
    await page.evaluate(() => {
      history.pushState({ ...(history.state ?? {}), key: 'ui-s4-rotate-inflight' }, '', '/webhooks');
      window.dispatchEvent(new PopStateEvent('popstate', { state: history.state }));
    });
    releaseRotation();
    await expect(page.getByText(/本次不展示明文/)).toBeVisible();
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
    await page.request.delete('/api/channels/' + id);
  }
});

test('Webhook 目标、状态和完整地址复制在手机可用', async ({ page }) => {
  const channelName = 'ui-s4-hook';
  const channelRes = await page.request.post('/api/channels', { data: { type: 'none', name: channelName } });
  expect(channelRes.ok()).toBeTruthy();
  const channelId = (await channelRes.json()).data.id as number;
  const created = await page.request.post('/api/webhooks', {
    data: { name: 'local-ui-s4-webhook', target_channel: channelName, extract_rule: {}, construct_rule: { title: 'local' } },
  });
  expect(created.ok()).toBeTruthy();
  const id = (await created.json()).data.id as number;
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: {
      writeText: (value: string) => { (window as unknown as { copied: string }).copied = value; return Promise.resolve(); },
    } });
  });
  try {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/webhooks');
    await expect(page.getByText(/触发链接免鉴权/)).toBeVisible();
    const row = page.locator('tr').filter({ hasText: 'local-ui-s4-webhook' });
    await expect(row.getByText(channelName)).toBeVisible();
    await expect(row.getByText('已启用')).toBeVisible();
    await row.getByRole('button', { name: '复制 local-ui-s4-webhook 的完整触发地址' }).click();
    await expect.poll(() => page.evaluate(() => (window as unknown as { copied: string }).copied)).toContain('/webhook/');
    await expect(row.getByRole('status')).toHaveText('已复制');
    await page.goto('/webhooks/' + id + '/edit');
    await expect(page.getByText(/触发链接免鉴权/)).toBeVisible();
    await expect(page.getByText(/任何持有此地址的人都可以触发消息/)).toBeVisible();
    await page.goto('/webhooks');
    await row.getByRole('button', { name: '删除', exact: true }).click();
    const dialog = page.getByRole('dialog', { name: '删除 Webhook' });
    let deletes = 0;
    await page.route('**/api/webhooks/' + id, async (route) => {
      if (route.request().method() === 'DELETE') deletes++;
      await route.fallback();
    });
    await page.evaluate(() => {
      history.pushState({ ...(history.state ?? {}), key: 'ui-s4-hook-leave' }, '', '/channels');
      window.dispatchEvent(new PopStateEvent('popstate', { state: history.state }));
    });
    await dialog.getByRole('button', { name: '删除', exact: true }).click();
    await expect(dialog).toHaveCount(0);
    expect(deletes).toBe(0);
  } finally {
    await page.request.delete('/api/webhooks/' + id);
    await page.request.delete('/api/channels/' + channelId);
  }
});
