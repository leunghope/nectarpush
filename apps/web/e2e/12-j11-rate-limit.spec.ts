import { expect, test, type APIRequestContext, type APIResponse } from '@playwright/test';
import { BASE } from './helpers';

/**
 * J11j — 登录失败限流（PRD NFR 限流：认证关键操作 20 次/20 分钟）。
 *
 * 本 E2E 进程由 e2e/global-setup.ts 固定 TRUST_PROXY=true，因此这里只验证
 * “可信反向代理”部署下的代理语义：X-Forwarded-For 参与分桶，同一客户端
 * 20 次失败登录后第 21 次被限流，不同 XFF 客户端互不影响，全新 XFF 仍有新桶。
 *
 * TRUST_PROXY 未设/非 true 值（同一桶，伪造 XFF 不能绕过）、真实默认限流桶
 * （/api 300/1min、/push 与 /webhook 60/3min）、静态资源不计数以及
 * Retry-After/RATE_LIMITED 的完整断言由 Go 真实子进程回归覆盖：
 * apps/api-go/internal/http/round2_ratelimit_realprocess_test.go。
 * 旧 Node 子进程代理断言已随 Node 后端退休，本 spec 不再引用或依赖
 * 任何旧 Node 测试文件；下方断言均直接打在真实 Go 服务上。
 */
const SYNTHETIC_LOGIN = { username: 'qa-nobody', password: 'wrong-password' };

async function failedLogin(ctx: APIRequestContext, xff: string): Promise<APIResponse> {
  return ctx.post('/api/auth/login', {
    headers: { 'x-forwarded-for': xff },
    data: SYNTHETIC_LOGIN,
  });
}

async function expectRateLimited(res: APIResponse, label: string): Promise<void> {
  expect(res.status(), label).toBe(429);
  const retryAfter = res.headers()['retry-after'];
  expect(retryAfter, `${label}: Retry-After header`).toBeTruthy();
  const seconds = Number(retryAfter);
  expect(Number.isFinite(seconds), `${label}: Retry-After must be numeric`).toBe(true);
  expect(seconds, `${label}: Retry-After > 0`).toBeGreaterThan(0);
  expect(seconds, `${label}: Retry-After within the 20 minute critical window`).toBeLessThanOrEqual(20 * 60);
  const body = await res.json();
  expect(body.success, `${label}: success=false`).toBe(false);
  expect(body.code, `${label}: RATE_LIMITED`).toBe('RATE_LIMITED');
}

test('J11j 登录失败限流阈值与代理语义（TRUST_PROXY=true）', async ({ playwright }) => {
  const ctx = await playwright.request.newContext({ baseURL: BASE });
  try {
    // 每次执行使用独立转发客户端 IP，避免同一服务进程上的重跑/重试命中已打满的桶。
    const run = (Date.now() % 200) + 20;
    const clientA = `10.77.${run}.1`;
    const clientB = `10.77.${run}.2`;
    const clientC = `10.77.${run}.3`;

    // 两个不同的可信客户端各用 20 次失败登录：都在阈值内，互不干扰。
    for (let i = 1; i <= 20; i += 1) {
      const a = await failedLogin(ctx, clientA);
      expect(a.status(), `client A attempt ${i}`).toBe(401);
      const b = await failedLogin(ctx, clientB);
      expect(b.status(), `client B attempt ${i}`).toBe(401);
    }

    // 各自第 21 次命中自己的桶：429 + Retry-After + RATE_LIMITED。
    await expectRateLimited(await failedLogin(ctx, clientA), 'client A attempt 21');
    await expectRateLimited(await failedLogin(ctx, clientB), 'client B attempt 21');

    // 另一个可信客户端仍是新桶，证明限流键是转发客户端 IP 而不是全局/loopback。
    const fresh = await failedLogin(ctx, clientC);
    expect(fresh.status(), 'fresh forwarded client C attempt 1').toBe(401);
  } finally {
    await ctx.dispose();
  }
});
