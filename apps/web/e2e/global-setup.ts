import { execFileSync, spawn } from 'node:child_process';
import {
  accessSync,
  closeSync,
  constants as fsConstants,
  existsSync,
  mkdtempSync,
  openSync,
  readFileSync,
  rmSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = dirname(fileURLToPath(import.meta.url));

// HERE is apps/web/e2e, so the repository root is three levels up.
const REPO_ROOT = resolve(HERE, '../../..');
const API_DIR = resolve(REPO_ROOT, 'apps/api');
// T5.0: the Go replacement for apps/api/dist/main.js. Built by
// `cd apps/api-go && make build` (stage 5 / T5.1 owns that target).
const API_GO_BIN = resolve(REPO_ROOT, 'apps/api-go/bin/np');
const WEB_DIST = resolve(HERE, '../dist');
const PORT = 3100;
const BASE = `http://127.0.0.1:${PORT}`;

/** Which backend the e2e suite drives: the NestJS build (default) or the Go binary. */
type ApiRuntime = 'node' | 'go';

/**
 * NP_API_RUNTIME selects the backend under test. Unset or `node` keeps the
 * historical NestJS path byte-for-byte; `go` boots apps/api-go/bin/np instead.
 * Anything else is a typo, not a reason to silently fall back to Node.
 */
function apiRuntime(): ApiRuntime {
  const raw = process.env.NP_API_RUNTIME?.trim().toLowerCase();
  if (!raw || raw === 'node') return 'node';
  if (raw === 'go') return 'go';
  throw new Error(
    `NP_API_RUNTIME must be "node" or "go" (got ${JSON.stringify(process.env.NP_API_RUNTIME)})`,
  );
}

// Use the workspace version even when apps/api is absent.
function workspaceVersion(): string {
  const pkg = JSON.parse(readFileSync(join(REPO_ROOT, 'package.json'), 'utf8')) as {
    version?: unknown;
  };
  if (typeof pkg.version !== 'string' || !pkg.version.trim()) {
    throw new Error('Missing workspace version in package.json');
  }
  return pkg.version;
}

/** Last lines of the Go server log, injected into the health-check error. */
function logTail(path: string, lines = 40): string {
  try {
    return readFileSync(path, 'utf8').split('\n').slice(-lines).join('\n').trimEnd();
  } catch {
    return '';
  }
}

async function waitForHealth(timeoutMs = 40_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`${BASE}/api/health`);
      if (res.ok) return;
    } catch {
      /* not up yet */
    }
    await new Promise((r) => setTimeout(r, 400));
  }
  throw new Error('API did not become healthy on ' + BASE);
}

async function assertPortFree(): Promise<void> {
  try {
    const res = await fetch(`${BASE}/api/health`, { signal: AbortSignal.timeout(700) });
    if (res.ok) {
      throw new Error(
        `port ${PORT} already serves a NectarPush instance — stop it before running E2E ` +
          `(stale servers would reuse an old database and leak test data)`,
      );
    }
  } catch (err) {
    if (err instanceof Error && err.message.includes('already serves')) throw err;
    /* connection refused / timeout: port is free */
  }
}

/**
 * Boots the real API against a temporary SQLite database. The Node API's
 * SeedService creates root/123456 (must_change_password) on first boot — exactly
 * the state J1 expects. (The Go runtime must reproduce that first-boot seed;
 * without it auth.setup cannot log in.)
 *
 * Both runtimes share the temporary directory, the environment and the teardown;
 * only the process that gets spawned differs. See NP_API_RUNTIME above.
 */
export default async function globalSetup(): Promise<() => Promise<void>> {
  if (!existsSync(join(WEB_DIST, 'index.html'))) {
    throw new Error('apps/web/dist is missing — run `pnpm --filter web build` first');
  }

  const runtime = apiRuntime();
  const version = runtime === 'go' ? workspaceVersion() : undefined;

  if (runtime === 'node' && !existsSync(join(API_DIR, 'dist/main.js'))) {
    throw new Error('apps/api/dist is missing — run `pnpm --filter api build` first');
  }
  if (runtime === 'go') {
    if (!existsSync(API_GO_BIN)) {
      throw new Error(
        `NP_API_RUNTIME=go but the Go binary is missing: ${API_GO_BIN}\n` +
          `build it first: pnpm --filter web build && make -C apps/api-go build`,
      );
    }
    try {
      accessSync(API_GO_BIN, fsConstants.X_OK);
    } catch {
      throw new Error(`${API_GO_BIN} is not executable — rebuild it with \`cd apps/api-go && make build\``);
    }
  }

  await assertPortFree();

  const dir = mkdtempSync(join(tmpdir(), 'np-web-e2e-'));
  const dbFile = join(dir, 'e2e.db');
  const env: NodeJS.ProcessEnv = {
    ...process.env,
    DATABASE_URL: `file:${dbFile}`,
    PORT: String(PORT),
    SERVER_ADDRESS: BASE,
    SESSION_SECRET: 'e2e-session-secret-0123456789abcdef',
    NODE_ENV: 'production',
    // E2E 模拟"部署在可信反向代理之后"的生产形态：各 spec 用 X-Forwarded-For
    // 隔离限流桶（Q-09）。默认 TRUST_PROXY=false 时伪造 XFF 不换桶的行为由
    // apps/api/test/proxy.int.spec.ts 的真实 main.js 集成测试覆盖。
    TRUST_PROXY: 'true',
    // 整个套件共用一个 API 进程，默认 300/min 桶会被页面加载与 API 调用打满；
    // 仅放宽 default 桶，critical（登录/注册/验证码）与 push 阈值保持生产值。
    RATE_LIMIT_DEFAULT_MAX: '5000',
  };

  // The Go runtime writes to a log file instead of /dev/null: a boot failure
  // (bad DATABASE_URL, failed migration in T5.2, port race) must be diagnosable
  // from the setup error rather than a 40s timeout with no output.
  let logFd: number | undefined;
  let logPath: string | undefined;
  let startError: Error | undefined;

  let child: ReturnType<typeof spawn>;
  if (runtime === 'node') {
    execFileSync('npx', ['prisma', 'migrate', 'deploy'], { cwd: API_DIR, env, stdio: 'pipe' });

    child = spawn(process.execPath, [join(API_DIR, 'dist/main.js')], {
      cwd: API_DIR,
      env,
      stdio: 'ignore',
    });
  } else {
    // Go applies its own migrations at boot (stage 5 / T5.2), so the prisma CLI
    // must not run here — the migration ledger has to be written by the binary
    // that is actually under test.
    logPath = join(dir, 'api-go.log');
    logFd = openSync(logPath, 'a');

    child = spawn(API_GO_BIN, [], {
      cwd: dir,
      // Check the version embedded by the build, even under pnpm.
      env: { ...env, APP_VERSION: undefined, npm_package_version: undefined },
      stdio: ['ignore', logFd, logFd],
    });
    // spawn() reports ENOENT/EACCES asynchronously; without a listener Node
    // throws an unhandled 'error' event that hides the real cause.
    child.once('error', (err) => {
      startError = err instanceof Error ? err : new Error(String(err));
    });
  }
  child.unref();

  try {
    await waitForHealth();
    if (runtime === 'go') {
      const res = await fetch(`${BASE}/api/version`, { signal: AbortSignal.timeout(5000) });
      const body = (await res.json()) as { data?: { version?: string } };
      if (!res.ok || body.data?.version !== version) {
        throw new Error('Go /api/version does not match the workspace version');
      }
    }
  } catch (err) {
    child.kill('SIGTERM');
    if (logFd !== undefined) {
      closeSync(logFd);
      logFd = undefined;
    }
    if (startError) {
      throw new Error(`failed to start ${API_GO_BIN}: ${startError.message}`);
    }
    if (logPath) {
      const tail = logTail(logPath);
      throw new Error(`${(err as Error).message}\n--- ${logPath} ---\n${tail}`);
    }
    throw err;
  }

  return async () => {
    await new Promise<void>((resolve) => {
      if (child.exitCode !== null || child.signalCode !== null) return resolve();
      const force = setTimeout(() => {
        child.kill('SIGKILL');
        resolve();
      }, 3_000);
      child.once('exit', () => {
        clearTimeout(force);
        resolve();
      });
      child.kill('SIGTERM');
    });
    if (logFd !== undefined) {
      closeSync(logFd);
      logFd = undefined;
    }
    rmSync(dir, { recursive: true, force: true });
  };
}
