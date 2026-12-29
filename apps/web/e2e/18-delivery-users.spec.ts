import { expect, test } from '@playwright/test';
import { createUser, ROOT_STATE } from './helpers';

test.use({ storageState: ROOT_STATE });

test('HTTP 200 投递失败时工作台和新消息页保留草稿，重发也不误报成功', async ({ page }) => {
  const channel = 'delivery-failure';
  const created = await page.request.post('/api/channels', { data: { type: 'client', name: channel, config: { secret: crypto.randomUUID() } } });
  expect(created.ok()).toBeTruthy();
  const seed = await page.request.post('/api/messages', { data: { title: '重发样本', channel } });
  expect(seed.status()).toBe(200);
  expect(await seed.json()).toMatchObject({ success: false, data: { status: 'failed' } });
  const uuid = (await seed.json()).data.uuid;
  const list = await page.request.get('/api/messages?keyword=' + encodeURIComponent('重发样本'));
  const original = (await list.json()).data.items.find((item: { uuid: string }) => item.uuid === uuid);
  expect(original).toBeTruthy();

  for (const [path, prefix, label] of [['/', 'wb', '发送消息'], ['/messages/new', 'nm', '发送']]) {
    await page.goto(path);
    await page.locator('#' + prefix + '-channel').selectOption(channel);
    const content = page.locator('#' + prefix + '-content');
    await content.fill('保留这份草稿');
    await page.getByRole('button', { name: label, exact: true }).click();
    await expect(page.getByText('客户端未连接')).toBeVisible();
    await expect(content).toHaveValue('保留这份草稿');
    await expect(page.getByText('消息已发送')).toHaveCount(0);
  }
  await page.goto('/messages/' + original.id);
  await page.getByRole('button', { name: '重新发送' }).click();
  await expect(page.locator('.toast-error').filter({ hasText: '客户端未连接' })).toBeVisible();
  await expect(page.getByText('已重新发送')).toHaveCount(0);
});

test('已注销用户仅保留恢复入口并明确提示资源不可恢复', async ({ page }) => {
  const name = 'restore-e2e';
  const id = await createUser(page.request, name, 'restore-e2e-test');
  await page.goto('/users');
  const search = page.getByLabel('搜索用户');
  await search.fill(name);
  await page.getByRole('row').filter({ hasText: name }).getByRole('button', { name: '删除' }).click();
  const dialog = page.getByRole('dialog', { name: '删除用户' });
  await expect(dialog).toContainText('恢复账号也无法找回');
  await dialog.getByRole('button', { name: '确认删除' }).click();
  await expect(page.getByText('用户已删除')).toBeVisible();
  await page.getByRole('switch', { name: '显示已注销用户' }).click();
  await search.fill('deleted_' + id);
  const row = page.getByRole('row').filter({ hasText: 'deleted_' + id });
  await expect(row.getByRole('button', { name: '恢复' })).toBeVisible();
  await expect(row.getByRole('link')).toHaveCount(0);
  await row.getByRole('button', { name: '恢复' }).click();
  await expect(page.getByText(/用户已恢复，请重置密码/)).toBeVisible();
  await expect(row.getByRole('link', { name: '编辑' })).toBeVisible();
});
