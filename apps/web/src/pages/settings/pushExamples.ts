/**
 * 推送示例的生成规则。
 *
 * 服务端 `GET /api/me/push` 只保证返回 `examples.curl`，`push_endpoint` 的形如
 * `https://host/prefix/push/{username}`。状态查询是另一个公开接口
 * `GET /api/messages/{uuid}/status`，不能直接在推送地址后面拼路径，也不能用
 * 公开正文接口 `GET /api/messages/{uuid}` 代替。这里只做纯字符串推导，方便单测。
 */

export type PushExampleInput = {
  pushEndpoint: string;
  username?: string | null;
  examples?: Record<string, string> | null;
};

/** 从 `…/push/{username}` 还原服务基址，保留部署前缀（如 `/nectar`）。 */
export function pushServiceBase(pushEndpoint: string, username?: string | null): string {
  const raw = (pushEndpoint ?? '').trim().replace(/\/+$/, '');
  if (!raw) return '';
  if (username) {
    const suffix = `/push/${username}`;
    if (raw.endsWith(suffix)) return raw.slice(0, raw.length - suffix.length);
  }
  const marker = raw.lastIndexOf('/push/');
  if (marker >= 0) return raw.slice(0, marker);
  return raw;
}

/** 状态查询地址：始终是公开的 `GET /api/messages/{uuid}/status`。 */
export function messageStatusUrl(input: PushExampleInput): string {
  const base = pushServiceBase(input.pushEndpoint, input.username);
  if (!base) return '';
  return `${base}/api/messages/{uuid}/status`;
}

/**
 * 可直接复制执行的状态查询命令。服务端若将来提供 `examples.status` 则优先使用，
 * 否则回退到按服务基址生成；示例不含任何真实凭据。
 */
export function messageStatusCommand(input: PushExampleInput): string {
  const provided = input.examples?.status?.trim();
  if (provided) return provided;
  const url = messageStatusUrl(input);
  return url ? `curl "${url}"` : '';
}
