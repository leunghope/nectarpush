import { spawn, spawnSync } from 'node:child_process';
import { createHash, randomUUID } from 'node:crypto';
import {
  accessSync,
  closeSync,
  constants as fsConstants,
  existsSync,
  mkdirSync,
  mkdtempSync,
  openSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  E2E_CROSS_DB_ENV_KEYS,
  E2E_CURRENT_ROUND_ENV,
  E2E_ROUND_URL_PATTERN,
  resolveE2eDatabaseConfig,
} from '../scripts/e2e-db-config.mjs';
import { prepareRootStateDir, removeRootState } from './root-state.mjs';

const HERE = dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = resolve(HERE, '..');
const REPO_ROOT = resolve(HERE, '../../..');
const API_GO_DIR = resolve(REPO_ROOT, 'apps/api-go');
const API_GO_BIN = resolve(API_GO_DIR, 'bin/np');
const WEB_DIST = resolve(WEB_ROOT, 'dist');
const MANIFEST_NAME = '.np-build-manifest.json';
const SESSION_SECRET = 'e2e-session-secret-0123456789abcdef';

type Engine = 'sqlite' | 'mysql' | 'postgres';

interface ManifestFile {
  path: string;
  sha256: string;
  size: number;
}

interface BuildManifest {
  schema: number;
  buildId: string;
  startedAtMs: number;
  finishedAtMs: number;
  files: ManifestFile[];
  digest: string;
  round?: string;
  roundStartedAtMs?: number;
}

interface Target {
  url: string;
  engine: Engine;
  mode: 'sqlite-temp' | 'external';
  databaseName: string;
}

interface Selection {
  source: 'default-sqlite' | 'explicit-sqlite' | 'explicit-external';
  url: string | null;
  engine: Engine;
  mode: 'sqlite-temp' | 'external';
  databaseName: string;
}

interface BinaryInfo {
  path: string;
  sha256: string;
  size: number;
  mtimeMs: number;
  embeddedDigest: boolean;
  embeddedBuildId: boolean;
}

interface ChildState {
  exited: boolean;
  code: number | null;
  signal: string | null;
  error?: Error;
}

// ---------------------------------------------------------------------------
// Error hygiene: never echo a database URL or password in a failing setup.
// ---------------------------------------------------------------------------

function redactSecrets(text: string): string {
  let out = text;
  const raw = process.env.NP_E2E_DATABASE_URL;
  if (raw && raw.trim()) out = out.split(raw).join('<redacted-database-url>');
  const trimmed = raw?.trim();
  if (trimmed && trimmed !== raw) out = out.split(trimmed).join('<redacted-database-url>');
  try {
    const parsed = new URL(trimmed ?? '');
    if (parsed.password) out = out.split(parsed.password).join('<redacted-password>');
    if (parsed.username && parsed.password && trimmed) {
      out = out.split(`${decodeURIComponent(parsed.username)}:${decodeURIComponent(parsed.password)}`).join('<redacted-credentials>');
    }
  } catch {
    // Not a URL (or no credentials): the generic redaction below still applies.
  }
  out = out.replace(/([a-z][a-z0-9+.-]*:\/\/)([^/@\s:]+):([^/@\s]+)@/gi, '$1$2:***@');
  out = out.replace(/((?:password|passwd|pwd)\s*[=:]\s*)([^\s&]+)/gi, '$1***');
  return out;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

// ---------------------------------------------------------------------------
// Environment and artifact policy.
// ---------------------------------------------------------------------------

function workspaceVersion(): string {
  const pkg = JSON.parse(readFileSync(join(REPO_ROOT, 'package.json'), 'utf8')) as { version?: unknown };
  if (typeof pkg.version !== 'string' || !pkg.version.trim()) throw new Error('Missing workspace version in package.json');
  return pkg.version;
}

function loopbackBase(): string {
  const raw = process.env.E2E_BASE_URL?.trim() || 'http://127.0.0.1:3100';
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    throw new Error('E2E_BASE_URL must be a valid http://127.0.0.1:<port> URL');
  }
  if (parsed.protocol !== 'http:' || parsed.hostname !== '127.0.0.1' || !parsed.port) {
    throw new Error(`E2E_BASE_URL must point at the local loopback server (http://127.0.0.1:<port>), got ${parsed.protocol}//${parsed.hostname}`);
  }
  if (parsed.username || parsed.password || parsed.search || parsed.hash || (parsed.pathname !== '/' && parsed.pathname !== '')) {
    throw new Error('E2E_BASE_URL must be a bare loopback origin without credentials, path, query or fragment');
  }
  const port = Number(parsed.port);
  if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error('E2E_BASE_URL has an invalid port');
  return `http://127.0.0.1:${port}`;
}

function goEnv(base: NodeJS.ProcessEnv = process.env): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = { ...base };
  // The developer shell may export a stale GOROOT; let the go binary locate its own toolchain.
  delete env.GOROOT;
  return env;
}

function buildEnv(roundStart: number, roundLabel: string): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = {
    ...process.env,
    NP_BUILD_STARTED_AT_MS: String(roundStart),
    NP_BUILD_ROUND: roundLabel,
  };
  delete env.GOROOT;
  delete env.NP_E2E_PREBUILT;
  delete env.DATABASE_URL;
  delete env.SESSION_SECRET;
  delete env.ENCRYPTION_KEY;
  delete env.APP_VERSION;
  delete env.npm_package_version;
  return env;
}

function isPrebuiltMode(): boolean {
  const raw = process.env.NP_E2E_PREBUILT?.trim();
  if (raw === undefined || raw === '' || raw === '0') return false;
  if (raw === '1') return true;
  throw new Error(`NP_E2E_PREBUILT must be "1" (prebuilt), "0" or unset (fresh build); got ${JSON.stringify(raw)}`);
}

function assertNoInheritedEnvironment(): void {
  const forbidden = ['DATABASE_URL', 'SESSION_SECRET', 'ENCRYPTION_KEY', 'PUBLIC_BASE_URL', 'CORS_ORIGINS', 'COOKIE_SECURE'];
  const present = forbidden.filter((key) => (process.env[key] ?? '').trim() !== '');
  if (present.length > 0) {
    throw new Error(
      `E2E refuses to inherit ${present.join(', ')}; the launcher only accepts the dedicated NP_E2E_* variables and never falls back to DATABASE_URL or production runtime configuration`,
    );
  }
}

export function resolveE2eDatabaseSelection(env: NodeJS.ProcessEnv = process.env): Selection {
  return resolveE2eDatabaseConfig(env);
}

// ---------------------------------------------------------------------------
// Builds and embedded-artifact validation.
// ---------------------------------------------------------------------------

function runCommand(command: string, args: string[], cwd: string, env: NodeJS.ProcessEnv): void {
  const result = spawnSync(command, args, { cwd, env, stdio: 'inherit' });
  if (result.error) throw new Error(redactSecrets(`failed to run ${command} ${args.join(' ')}: ${result.error.message}`));
  if (result.status !== 0) throw new Error(redactSecrets(`${command} ${args.join(' ')} exited with code ${result.status ?? 'null'}`));
}

function runGenmetaVerify(extraArgs: string[]): void {
  const result = spawnSync('go', ['run', './internal/web/genmeta', 'verify', '--source', '../web/dist', ...extraArgs], {
    cwd: API_GO_DIR,
    env: goEnv(),
    encoding: 'utf8',
    maxBuffer: 32 * 1024 * 1024,
  });
  if (result.error || result.status !== 0) {
    const detail = `${result.stderr ?? ''}${result.stdout ?? ''}${result.error?.message ?? ''}`.trim();
    throw new Error(redactSecrets(`embedded Web build check failed: ${detail || `exit ${result.status}`}`));
  }
  for (const line of `${result.stdout ?? ''}`.trim().split('\n')) {
    if (line.trim()) console.log(line);
  }
}

function readManifest(): BuildManifest {
  const path = join(WEB_DIST, MANIFEST_NAME);
  if (!existsSync(path)) {
    throw new Error(`apps/web/dist/${MANIFEST_NAME} is missing — the Web build artifact is incomplete; rebuild with pnpm --filter web build`);
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(readFileSync(path, 'utf8'));
  } catch (error) {
    throw new Error(`apps/web/dist/${MANIFEST_NAME} is not valid JSON: ${errorMessage(error)}`);
  }
  const m = parsed as Partial<BuildManifest>;
  if (
    m.schema !== 1 ||
    typeof m.buildId !== 'string' ||
    typeof m.digest !== 'string' ||
    !/^[a-f0-9]{64}$/.test(m.digest) ||
    typeof m.startedAtMs !== 'number' ||
    typeof m.finishedAtMs !== 'number' ||
    !Array.isArray(m.files)
  ) {
    throw new Error(`apps/web/dist/${MANIFEST_NAME} has an unexpected structure; rebuild the Web app`);
  }
  return m as BuildManifest;
}

function freshBuild(roundStart: number, roundLabel: string): BuildManifest {
  console.log(`[e2e-runtime] fresh build round ${roundLabel}: deleting previous apps/web/dist and apps/api-go/bin/np`);
  rmSync(WEB_DIST, { recursive: true, force: true });
  rmSync(API_GO_BIN, { force: true });
  const env = buildEnv(roundStart, roundLabel);
  runCommand('pnpm', ['--filter', 'web', 'build'], REPO_ROOT, env);
  runCommand('make', ['-C', 'apps/api-go', 'build'], REPO_ROOT, env);
  runGenmetaVerify(['--not-older-than', String(roundStart), '--round', roundLabel]);
  const manifest = readManifest();
  if (manifest.round !== roundLabel || manifest.roundStartedAtMs !== roundStart) {
    throw new Error(
      `built Web manifest does not belong to this E2E round (manifest round=${JSON.stringify(manifest.round)}, roundStartedAtMs=${String(manifest.roundStartedAtMs)}; expected ${roundLabel}/${roundStart})`,
    );
  }
  return manifest;
}

function prebuiltArtifacts(): BuildManifest {
  if (!existsSync(join(WEB_DIST, 'index.html'))) {
    throw new Error('prebuilt E2E artifact missing: apps/web/dist/index.html (e2e:go never builds; run pnpm --filter web build first)');
  }
  if (!existsSync(API_GO_BIN)) {
    throw new Error('prebuilt E2E artifact missing: apps/api-go/bin/np (e2e:go never builds; run make -C apps/api-go build first)');
  }
  try {
    accessSync(API_GO_BIN, fsConstants.X_OK);
  } catch {
    throw new Error(`${API_GO_BIN} is not executable — rebuild the Go binary with make -C apps/api-go build`);
  }
  const expectedStartRaw = process.env.NP_E2E_EXPECT_BUILD_STARTED_AT_MS?.trim();
  const expectedRound = process.env.NP_E2E_EXPECT_BUILD_ROUND?.trim() ?? '';
  if ((expectedStartRaw !== undefined && expectedStartRaw !== '') || expectedRound !== '') {
    if (!expectedStartRaw || !expectedRound) {
      throw new Error('NP_E2E_EXPECT_BUILD_STARTED_AT_MS and NP_E2E_EXPECT_BUILD_ROUND must be provided together');
    }
    if (!/^\d+$/.test(expectedStartRaw)) throw new Error('NP_E2E_EXPECT_BUILD_STARTED_AT_MS must be epoch milliseconds');
    runGenmetaVerify(['--not-older-than', expectedStartRaw, '--round', expectedRound]);
    const manifest = readManifest();
    if (manifest.roundStartedAtMs !== Number(expectedStartRaw) || manifest.round !== expectedRound) {
      throw new Error('prebuilt Web dist does not belong to the build round this verification run expects; refusing cross-round PREBUILT artifacts');
    }
    return manifest;
  }
  runGenmetaVerify([]);
  return readManifest();
}

function inspectBinary(manifest: BuildManifest): BinaryInfo {
  if (!existsSync(API_GO_BIN)) throw new Error(`Go binary is missing: ${API_GO_BIN}; run make -C apps/api-go build`);
  const stat = statSync(API_GO_BIN);
  const bytes = readFileSync(API_GO_BIN);
  const embeddedDigest = bytes.includes(Buffer.from(manifest.digest, 'utf8'));
  const embeddedBuildId = bytes.includes(Buffer.from(manifest.buildId, 'utf8'));
  if (!embeddedDigest || !embeddedBuildId) {
    throw new Error(
      `Go binary ${API_GO_BIN} does not embed the current Web build (missing digest ${manifest.digest} or build ${manifest.buildId}); stale binary refused — rebuild with make -C apps/api-go build in this round`,
    );
  }
  return {
    path: API_GO_BIN,
    sha256: createHash('sha256').update(bytes).digest('hex'),
    size: stat.size,
    mtimeMs: Math.trunc(stat.mtimeMs),
    embeddedDigest,
    embeddedBuildId,
  };
}

// ---------------------------------------------------------------------------
// Independent database probe.
// ---------------------------------------------------------------------------

function buildProbe(runDir: string): string {
  const probeBin = join(runDir, 'npe2eprobe');
  const result = spawnSync('go', ['build', '-o', probeBin, './cmd/npe2eprobe'], {
    cwd: API_GO_DIR,
    env: goEnv(),
    encoding: 'utf8',
    maxBuffer: 32 * 1024 * 1024,
  });
  if (result.error || result.status !== 0) {
    const detail = `${result.stderr ?? ''}${result.stdout ?? ''}${result.error?.message ?? ''}`.trim();
    throw new Error(redactSecrets(`failed to build the independent E2E database probe: ${detail || `exit ${result.status}`}`));
  }
  return probeBin;
}

function probeEnvironment(target: Target, roundToken: string): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = {
    PATH: process.env.PATH ?? '',
    HOME: process.env.HOME ?? '',
    TMPDIR: process.env.TMPDIR ?? tmpdir(),
    LANG: process.env.LANG ?? 'C.UTF-8',
    NP_E2E_DATABASE_URL: target.url,
    NP_E2E_EXPECT_ENGINE: target.engine,
    NP_E2E_CONFIRM_TEST_DATABASE: '1',
    NP_E2E_ROUND_TOKEN: roundToken,
  };
  if (target.engine === 'mysql' || target.engine === 'postgres') {
    // The Go probe re-verifies same-database isolation before opening any
    // connection, so it needs the same non-E2E suite and round addresses.
    for (const key of E2E_CROSS_DB_ENV_KEYS[target.engine]) {
      const value = process.env[key];
      if (value !== undefined) env[key] = value;
    }
    for (const key of Object.keys(process.env)) {
      if (!E2E_ROUND_URL_PATTERN.test(key)) continue;
      const value = process.env[key];
      if (value !== undefined) env[key] = value;
    }
    const currentRound = process.env[E2E_CURRENT_ROUND_ENV];
    if (currentRound !== undefined) env[E2E_CURRENT_ROUND_ENV] = currentRound;
  }
  return env;
}

type ProbeResult = Record<string, unknown>;

function probeCall(probeBin: string, command: 'preflight' | 'reconcile', env: NodeJS.ProcessEnv): ProbeResult {
  const result = spawnSync(probeBin, [command], {
    cwd: REPO_ROOT,
    env,
    encoding: 'utf8',
    maxBuffer: 32 * 1024 * 1024,
  });
  let parsed: ProbeResult | undefined;
  const stdout = (result.stdout ?? '').trim();
  if (stdout) {
    try {
      const candidate = JSON.parse(stdout) as unknown;
      if (candidate && typeof candidate === 'object' && !Array.isArray(candidate)) {
        parsed = candidate as ProbeResult;
      }
    } catch {
      // Fall back to scanning individual lines for a JSON object.
    }
  }
  if (!parsed) {
    const lines = stdout.split('\n').filter(Boolean);
    for (let i = lines.length - 1; i >= 0; i -= 1) {
      try {
        const candidate = JSON.parse(lines[i]) as unknown;
        if (candidate && typeof candidate === 'object' && !Array.isArray(candidate)) {
          parsed = candidate as ProbeResult;
          break;
        }
      } catch {
        // Ignore non-JSON lines (if any) and keep looking.
      }
    }
  }
  const expectedStatus = command === 'preflight' ? 'ready' : 'verified';
  if (result.status === 0 && parsed?.status === expectedStatus) return parsed;
  const parts: string[] = [];
  if (parsed && typeof parsed.message === 'string') parts.push(parsed.message);
  if (parsed && Array.isArray(parsed.failedChecks)) {
    parts.push(parsed.failedChecks.map((item) => (typeof item === 'string' ? item : JSON.stringify(item))).join('; '));
  }
  if (parts.length === 0 && (result.stderr ?? '').trim()) parts.push((result.stderr ?? '').trim());
  if (parts.length === 0 && (result.stdout ?? '').trim()) parts.push((result.stdout ?? '').trim());
  if (parts.length === 0 && result.error) parts.push(result.error.message);
  throw new Error(
    redactSecrets(`E2E database ${command} failed (exit ${result.status ?? 'null'}): ${parts.join(' ')}`),
  );
}

function sanitizeProbeResult(result: ProbeResult): ProbeResult {
  const copy: ProbeResult = { ...result };
  delete copy.databaseIdentity;
  return copy;
}

function probeActualEngine(result: ProbeResult): string {
  const engine = result.engine;
  if (engine && typeof engine === 'object' && !Array.isArray(engine)) {
    const actual = (engine as Record<string, unknown>).actualEngine;
    if (typeof actual === 'string' && actual) return actual;
  }
  throw new Error('database probe did not report an actual engine');
}

function probeIdentityHash(result: ProbeResult): string {
  const value = result.identityHash ?? result.databaseIdentityHash;
  return typeof value === 'string' ? value : '';
}

// ---------------------------------------------------------------------------
// Server lifecycle.
// ---------------------------------------------------------------------------

function logTail(path: string, lines = 40): string {
  try {
    return readFileSync(path, 'utf8').split('\n').slice(-lines).join('\n').trimEnd();
  } catch {
    return '';
  }
}

async function assertPortFree(base: string): Promise<void> {
  try {
    const res = await fetch(`${base}/api/health`, { signal: AbortSignal.timeout(800) });
    if (res.ok || res.status === 429) {
      throw new Error(`port ${new URL(base).port} already serves a NectarPush instance — stop it before running E2E`);
    }
  } catch (error) {
    if (error instanceof Error && error.message.includes('already serves')) throw error;
  }
}

async function waitForHealth(base: string, logPath: string, state: ChildState, timeoutMs = 40_000): Promise<string> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (state.error) throw new Error(`failed to start ${API_GO_BIN}: ${state.error.message}`);
    if (state.exited) {
      throw new Error(`API process exited before becoming healthy (code=${String(state.code)}, signal=${String(state.signal)})\n--- ${logPath} ---\n${redactSecrets(logTail(logPath))}`);
    }
    try {
      const res = await fetch(`${base}/api/health`, { signal: AbortSignal.timeout(3000) });
      if (res.ok) {
        const body = (await res.json()) as { data?: { database?: string } };
        if (body.data?.database !== 'ok') {
          throw new Error(`health endpoint reports database=${JSON.stringify(body.data?.database)}; expected ok`);
        }
        return res.headers.get('x-nectarpush-database-engine') ?? '';
      }
    } catch (error) {
      const message = errorMessage(error);
      if (message.includes('health endpoint reports') || message.includes('failed to start')) throw error;
    }
    await new Promise((resolveDelay) => setTimeout(resolveDelay, 400));
  }
  throw new Error(`API did not become healthy on ${base}\n--- ${logPath} ---\n${redactSecrets(logTail(logPath))}`);
}

function serverEnvironment(base: string, target: Target): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = {};
  for (const key of ['PATH', 'HOME', 'TMPDIR', 'TMP', 'TEMP', 'LANG', 'LC_ALL', 'LC_CTYPE', 'TZ', 'USER', 'LOGNAME', 'SHELL', 'SYSTEMROOT', 'WINDIR']) {
    const value = process.env[key];
    if (value !== undefined) env[key] = value;
  }
  Object.assign(env, {
    DATABASE_URL: target.url,
    PORT: new URL(base).port,
    SERVER_ADDRESS: base,
    SESSION_SECRET,
    NODE_ENV: 'production',
    TRUST_PROXY: 'true',
    RATE_LIMIT_DEFAULT_MAX: '5000',
  } satisfies NodeJS.ProcessEnv);
  return env;
}

function manageServer(action: 'track' | 'stop', pid: number, base: string): void {
  const args = action === 'track' ? [action, 'api', String(pid), new URL(base).port] : [action, String(pid)];
  const result = spawnSync('python3', ['-B', resolve(REPO_ROOT, 'scripts/lifecycle.py'), ...args], { stdio: 'inherit' });
  if (result.status !== 0) throw new Error(`E2E resource ${action} failed, retained for review`);
}

function stopServer(child: ReturnType<typeof spawn> | undefined, logFd: number | undefined, base: string): void {
  try {
    if (child?.pid) manageServer('stop', child.pid, base);
  } finally {
    if (logFd !== undefined) closeSync(logFd);
  }
}

async function stopUntrackedChild(child: ReturnType<typeof spawn> | undefined, logFd: number | undefined): Promise<void> {
  try {
    if (child?.pid && child.exitCode === null && child.signalCode === null) {
      await new Promise<void>((resolveExit) => {
        let settled = false;
        const finish = (): void => {
          if (settled) return;
          settled = true;
          clearTimeout(timer);
          resolveExit();
        };
        const timer = setTimeout(() => {
          console.error(`[e2e-runtime] untracked API process ${child.pid} did not exit after SIGTERM; retained for lifecycle audit`);
          finish();
        }, 5000);
        child.once('exit', finish);
        try {
          child.kill('SIGTERM');
        } catch {
          finish();
        }
      });
    }
  } finally {
    if (logFd !== undefined) closeSync(logFd);
  }
}

// ---------------------------------------------------------------------------
// Evidence file.
// ---------------------------------------------------------------------------

function evidencePath(): string | undefined {
  const explicit = process.env.NP_E2E_EVIDENCE_FILE?.trim();
  if (explicit) return resolve(explicit);
  if (process.env.NP_EVIDENCE === '1') return resolve(WEB_ROOT, '.playwright/evidence/runtime-evidence.json');
  return process.env.NP_RUN_EVIDENCE ? join(process.env.NP_RUN_EVIDENCE, 'e2e.json') : undefined;
}

function writeEvidence(path: string | undefined, evidence: Record<string, unknown>): void {
  if (!path) return;
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, `${JSON.stringify(evidence, null, 2)}\n`, 'utf8');
}

// ---------------------------------------------------------------------------
// Global setup.
// ---------------------------------------------------------------------------

export default async function globalSetup(): Promise<() => Promise<void>> {
  const runtime = process.env.NP_API_RUNTIME?.trim().toLowerCase();
  if (runtime && runtime !== 'go') throw new Error('Node backend has been removed; NP_API_RUNTIME must be unset or "go"');

  const startedAt = new Date().toISOString();
  const roundToken = randomUUID();
  const roundLabel = `e2e-${roundToken.slice(0, 8)}`;
  const base = loopbackBase();
  assertNoInheritedEnvironment();
  // Validate the dedicated E2E database configuration before any build, temp
  // directory, process launch or database operation. Only when all three
  // variables are undefined does this default to a fresh temporary SQLite DB;
  // any explicitly set value (including empty/whitespace) must satisfy the
  // contract or fail closed here.
  const selection = resolveE2eDatabaseSelection();
  const expected = selection.engine;
  const prebuilt = isPrebuiltMode();
  const version = workspaceVersion();
  const evidenceFile = evidencePath();
  const buildInfo: Record<string, unknown> = { mode: prebuilt ? 'prebuilt' : 'fresh' };

  // Never inherit a previous run's root storage state; keep it inside a
  // current-user-only directory before auth.setup writes the root cookie.
  prepareRootStateDir();

  // ---- Build / validate artifacts (no database touched yet) ----
  let manifest: BuildManifest;
  let binary: BinaryInfo;
  if (!prebuilt) {
    const roundStart = Date.now();
    buildInfo.round = roundLabel;
    buildInfo.roundStartedAtMs = roundStart;
    manifest = freshBuild(roundStart, roundLabel);
    binary = inspectBinary(manifest);
  } else {
    manifest = prebuiltArtifacts();
    binary = inspectBinary(manifest);
    buildInfo.expectedRound = process.env.NP_E2E_EXPECT_BUILD_ROUND?.trim() || null;
    buildInfo.expectedRoundStartedAtMs = process.env.NP_E2E_EXPECT_BUILD_STARTED_AT_MS?.trim() || null;
  }
  buildInfo.web = {
    buildId: manifest.buildId,
    digest: manifest.digest,
    files: manifest.files.length,
    startedAtMs: manifest.startedAtMs,
    finishedAtMs: manifest.finishedAtMs,
    round: manifest.round ?? null,
    roundStartedAtMs: manifest.roundStartedAtMs ?? null,
  };
  buildInfo.binary = binary;
  console.log(
    `[e2e-runtime] build mode=${prebuilt ? 'prebuilt' : 'fresh'} round=${String(buildInfo.round ?? manifest.round ?? '<none>')} web build=${manifest.buildId} digest=${manifest.digest} binary sha256=${binary.sha256}`,
  );

  const runDir = mkdtempSync(join(tmpdir(), 'np-web-e2e-'));
  let probeBin: string | undefined;
  let child: ReturnType<typeof spawn> | undefined;
  let logFd: number | undefined;
  let trackedPid: number | undefined;
  try {
    const target: Target = {
      ...selection,
      url: selection.url ?? `file:${join(runDir, selection.databaseName)}`,
    };
    const probeEnv = probeEnvironment(target, roundToken);
    probeBin = buildProbe(runDir);
    const preflight = probeCall(probeBin, 'preflight', probeEnv);
    const probeEngine = probeActualEngine(preflight);
    if (probeEngine !== target.engine) {
      throw new Error(`independent database probe detected engine ${probeEngine}, expected ${target.engine}; refusing to start E2E`);
    }
    const identityHash = probeIdentityHash(preflight);
    console.log(
      `[e2e-runtime] database preflight ok mode=${target.mode} engine=${target.engine} probe=${probeEngine} database=${target.databaseName} identity=${identityHash || '<none>'} marker=${String(preflight.markerToken ?? roundToken)}`,
    );

    await assertPortFree(base);

    const env = serverEnvironment(base, target);
    const logPath = join(runDir, 'api-go.log');
    logFd = openSync(logPath, 'a');
    const state: ChildState = { exited: false, code: null, signal: null };
    child = spawn(API_GO_BIN, [], { cwd: runDir, env, stdio: ['ignore', logFd, logFd] });
    const spawned = child;
    spawned.once('error', (error) => {
      state.error = error instanceof Error ? error : new Error(String(error));
    });
    spawned.once('exit', (code, signal) => {
      state.exited = true;
      state.code = code;
      state.signal = signal;
    });
    if (!spawned.pid) throw new Error('E2E server did not start');
    manageServer('track', spawned.pid, base);
    trackedPid = spawned.pid;

    const healthEngine = await waitForHealth(base, logPath, state);
    if (healthEngine !== target.engine) {
      throw new Error(
        `database engine mismatch: expected ${target.engine} (probe=${probeEngine}), server health header reported ${healthEngine || '<missing>'}\n--- ${logPath} ---\n${redactSecrets(logTail(logPath))}`,
      );
    }

    const versionRes = await fetch(`${base}/api/version`, { signal: AbortSignal.timeout(5000) });
    if (!versionRes.ok) throw new Error(`/api/version returned HTTP ${versionRes.status}`);
    const versionBody = (await versionRes.json()) as { data?: { version?: string; commit?: string | null } };
    if (versionBody.data?.version !== version) {
      throw new Error(`/api/version reports ${JSON.stringify(versionBody.data?.version)}, expected workspace version ${JSON.stringify(version)}`);
    }

    const indexRes = await fetch(`${base}/`, { signal: AbortSignal.timeout(5000) });
    if (!indexRes.ok) throw new Error(`Go-served homepage returned HTTP ${indexRes.status}`);
    const indexHtml = await indexRes.text();
    if (!indexHtml.includes('<div id="root"')) throw new Error('Web homepage is not served by the Go binary (missing root mount)');
    const assetMatch = indexHtml.match(/(?:src|href)\s*=\s*["']((?:\/|\.\/)?assets\/[^"'?#]+)["']/i);
    if (!assetMatch) throw new Error('Go-served index.html references no built /assets resource');
    const assetUrl = new URL(assetMatch[1].replace(/^\.\//, ''), `${base}/`).toString();
    const assetRes = await fetch(assetUrl, { signal: AbortSignal.timeout(5000) });
    if (!assetRes.ok) throw new Error(`embedded asset ${assetUrl} returned HTTP ${assetRes.status}`);
    const assetBytes = (await assetRes.arrayBuffer()).byteLength;
    if (assetBytes === 0) throw new Error(`embedded asset ${assetUrl} is empty`);

    const serverInfo = {
      pid: spawned.pid ?? null,
      baseUrl: base,
      version: versionBody.data?.version ?? null,
      healthEngineHeader: healthEngine,
      healthDatabase: 'ok',
      homepageRoot: true,
      assetUrl: new URL(assetUrl).pathname,
      assetBytes,
    };
    console.log(
      `[e2e-runtime] server pid=${serverInfo.pid} base=${base} health=ok version=${serverInfo.version} homepage=root asset=${serverInfo.assetUrl} (${assetBytes} bytes)`,
    );

    const evidence: Record<string, unknown> = {
      schema: 1,
      kind: 'nectarpush-e2e-runtime',
      status: 'running',
      startedAt,
      roundToken,
      mode: prebuilt ? 'prebuilt' : 'fresh',
      baseUrl: base,
      engine: target.engine,
      database: {
        mode: target.mode,
        name: target.databaseName,
        engine: target.engine,
        actualEngine: probeEngine,
        identityHash,
        serverVersion: (preflight.engine as Record<string, unknown> | undefined)?.serverVersion ?? null,
        versionFull: (preflight.engine as Record<string, unknown> | undefined)?.versionFull ?? null,
      },
      build: buildInfo,
      preflight: sanitizeProbeResult(preflight),
      server: serverInfo,
      reconcile: null,
      reconcileError: null,
    };
    writeEvidence(evidenceFile, evidence);
    console.log(`[e2e-runtime] marker=${roundToken}${evidenceFile ? ` evidence=${evidenceFile}` : ''}`);

    return async () => {
      const teardownStartedAt = new Date().toISOString();
      stopServer(spawned, logFd, base);
      logFd = undefined;
      let reconcile: ProbeResult | undefined;
      let reconcileError: string | undefined;
      try {
        reconcile = probeCall(probeBin as string, 'reconcile', probeEnv);
      } catch (error) {
        reconcileError = errorMessage(error);
      }
      const finishedEvidence = {
        ...evidence,
        status: reconcileError ? 'failed' : 'verified',
        finishedAt: teardownStartedAt,
        completedAt: new Date().toISOString(),
        reconcile: reconcile ? sanitizeProbeResult(reconcile) : null,
        reconcileError: reconcileError ?? null,
      };
      writeEvidence(evidenceFile, finishedEvidence);
      removeRootState();
      if (reconcileError) {
        throw new Error(`E2E database write reconciliation failed: ${reconcileError}`);
      }
      const tableCounts = (reconcile?.tableCounts ?? reconcile?.counts ?? {}) as Record<string, unknown>;
      console.log(`[e2e-runtime] reconcile verified marker=${roundToken} counts=${JSON.stringify(tableCounts)}`);
    };
  } catch (error) {
    if (trackedPid !== undefined && child?.pid === trackedPid) {
      stopServer(child, logFd, base);
    } else {
      await stopUntrackedChild(child, logFd);
    }
    logFd = undefined;
    removeRootState();
    if (evidenceFile) {
      try {
        writeEvidence(evidenceFile, {
          schema: 1,
          kind: 'nectarpush-e2e-runtime',
          status: 'failed',
          startedAt,
          completedAt: new Date().toISOString(),
          roundToken,
          mode: prebuilt ? 'prebuilt' : 'fresh',
          baseUrl: base,
          engine: expected || null,
          error: redactSecrets(errorMessage(error)),
          build: buildInfo,
        });
      } catch {
        // do not mask the original setup error
      }
    }
    throw new Error(redactSecrets(errorMessage(error)));
  }
}
