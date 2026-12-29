import { expect, test } from '@playwright/test';
import { ROOT_STATE } from './helpers';

test.use({ storageState: ROOT_STATE });

test('通道改名同步关联，删除受保护，历史重发不会误投同名通道', async ({ request }) => {
  const create = async (name: string) => {
    const response = await request.post('/api/channels', { data: { type: 'none', name } });
    expect(response.status()).toBe(200);
    return (await response.json()).data.id as number;
  };
  const name = 'link-before';
  const renamed = 'link-after';
  const id = await create(name);
  const path = '/api/channels/' + id;
  const current = (await (await request.get('/api/me')).json()).data.default_channel;
  const setDefault = async (value: string | null) => {
    expect((await request.patch('/api/me', { data: { default_channel: value } })).status()).toBe(200);
  };
  await setDefault(name);
  const webhook = await request.post('/api/webhooks', {
    data: { name, target_channel: name, extract_rule: {}, construct_rule: { title: 'link' } },
  });
  expect(webhook.status()).toBe(200);
  const hook = '/api/webhooks/' + (await webhook.json()).data.id;
  const sent = await request.post('/api/messages', { data: { channel: name, title: 'link-before' } });
  const uuid = (await sent.json()).data.uuid;
  const list = (await (await request.get('/api/messages?keyword=link-before')).json()).data.items;
  const resend = '/api/messages/' + list.find((m: { uuid: string }) => m.uuid === uuid).id + '/resend';
  expect((await request.patch(path, { data: { name: renamed } })).status()).toBe(200);
  expect((await (await request.get('/api/me')).json()).data.default_channel).toBe(renamed);
  expect((await (await request.get(hook)).json()).data.target_channel).toBe(renamed);
  expect((await request.post(resend)).status()).toBe(200);
  expect((await request.delete(path)).status()).toBe(422);
  await setDefault(null);
  expect((await (await request.get('/api/me')).json()).data.default_channel).toBeNull();
  expect((await request.delete(path)).status()).toBe(422);
  expect((await request.delete(hook)).status()).toBe(200);
  const group = await request.post('/api/channels', { data: { type: 'group', name: 'link-group', config: { other: String(id) } } });
  expect(group.status()).toBe(200);
  expect((await request.delete(path)).status()).toBe(422);
  expect((await request.delete('/api/channels/' + (await group.json()).data.id)).status()).toBe(200);
  expect((await request.delete(path)).status()).toBe(200);
  await create(name);
  expect((await request.post(resend)).status()).toBe(404);
  if (current) await setDefault(current);
});
