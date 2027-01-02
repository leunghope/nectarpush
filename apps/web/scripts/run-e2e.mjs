#!/usr/bin/env node
// Single E2E launcher for every entry point:
//   pnpm --filter web e2e           -> fresh build of Web + Go, then Playwright
//   pnpm --filter web e2e:evidence  -> same fresh round + evidence artifacts
//   pnpm --filter web e2e:go        -> explicitly prebuilt artifacts (verify.sh
//                                      calls this after its own same-round build)
//
// In fresh modes any inherited NP_E2E_PREBUILT is ignored/overridden so a
// previous round's artifacts can never be reused by an ordinary E2E run.
//
// `--check-config` validates the resolved mode, port and database target and
// exits 0 without building, launching Playwright or touching any database.
import { spawnSync } from 'node:child_process';
import { accessSync, constants as fsConstants, existsSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { resolveE2eDatabaseConfig } from './e2e-db-config.mjs';

const HERE = dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = resolve(HERE, '..');
const REPO_ROOT = resolve(WEB_ROOT, '../..');
const API_GO_BIN = resolve(REPO_ROOT, 'apps/api-go/bin/np');
const WEB_DIST = resolve(WEB_ROOT, 'dist');

function fail(message) {
  console.error(`[e2e-launcher] ${message}`);
  process.exit(1);
}

function resolveMode() {
  const lifecycle = process.env.npm_lifecycle_event ?? '';
  if (lifecycle === 'e2e:go') return 'prebuilt';
  if (lifecycle === 'e2e' || lifecycle === 'e2e:evidence') return 'fresh';
  const configured = process.env.NP_E2E_MODE?.trim().toLowerCase();
  if (!configured) return 'fresh';
  if (configured === 'prebuilt' || configured === 'go') return 'prebuilt';
  if (configured === 'fresh' || configured === 'e2e') return 'fresh';
  fail(`unknown NP_E2E_MODE=${JSON.stringify(process.env.NP_E2E_MODE)}; expected fresh or prebuilt`);
}

const mode = resolveMode();
const lifecycle = process.env.npm_lifecycle_event ?? '';
const env = { ...process.env };

// Never inherit production database/secret/runtime configuration into E2E.
delete env.DATABASE_URL;
delete env.SESSION_SECRET;
delete env.ENCRYPTION_KEY;
delete env.APP_VERSION;
delete env.npm_package_version;
delete env.PUBLIC_BASE_URL;
delete env.CORS_ORIGINS;
delete env.COOKIE_SECURE;
delete env.NP_BUILD_ROUND;
delete env.NP_BUILD_STARTED_AT_MS;

// Resolve and validate the E2E database target BEFORE port/artifact checks,
// any build, Playwright launch or database operation. Only when all three
// dedicated NP_E2E_* database variables are undefined does E2E default to a
// fresh temporary SQLite database; any explicitly set value (including empty
// or whitespace) must satisfy the contract or fail closed here.
let database;
try {
  database = resolveE2eDatabaseConfig(env);
} catch (error) {
  fail(error instanceof Error ? error.message : String(error));
}
// Pass the canonical selection to global-setup (which validates again).
env.NP_E2E_EXPECT_ENGINE = database.engine;
if (database.mode === 'external') {
  env.NP_E2E_DATABASE_URL = database.url;
  env.NP_E2E_CONFIRM_TEST_DATABASE = '1';
} else {
  delete env.NP_E2E_DATABASE_URL;
  delete env.NP_E2E_CONFIRM_TEST_DATABASE;
}

let port = 3100;
const rawPort = env.NP_E2E_PORT?.trim();
if (rawPort) {
  if (!/^\d+$/.test(rawPort)) fail(`NP_E2E_PORT must be an integer 1-65535, got ${JSON.stringify(rawPort)}`);
  port = Number(rawPort);
  if (!Number.isInteger(port) || port < 1 || port > 65535) fail(`NP_E2E_PORT must be an integer 1-65535, got ${JSON.stringify(rawPort)}`);
}

const base = `http://127.0.0.1:${port}`;
env.E2E_BASE_URL = base;
env.E2E_PORT = String(port);
env.NP_E2E_PREBUILT = mode === 'prebuilt' ? '1' : '0';
if (lifecycle === 'e2e:evidence') env.NP_EVIDENCE = '1';

const rawArgs = process.argv.slice(2);
const checkConfigOnly = rawArgs.includes('--check-config');
const args = rawArgs.filter((arg) => arg !== '--check-config');
const databaseSummary = `source=${database.source} engine=${database.engine} dbMode=${database.mode} database=${database.databaseName}`;
if (checkConfigOnly) {
  console.log(`[e2e-launcher] check-config ok mode=${mode} base=${base} ${databaseSummary}`);
  process.exit(0);
}

const manager = join(REPO_ROOT, 'scripts/lifecycle.py');
if (!env.NP_RUN_ID || (mode === 'fresh' && env.NP_RUN_PURPOSE !== 'e2e')) {
  const supervised = spawnSync('python3', [
    '-B', manager, 'run', '--purpose', mode === 'fresh' ? 'e2e' : 'test',
    '--', process.execPath, fileURLToPath(import.meta.url), ...rawArgs,
  ], { stdio: 'inherit' });
  if (supervised.error) fail(supervised.error.message);
  process.exit(supervised.status ?? 73);
}
if (spawnSync('python3', ['-B', manager, 'check'], { env, stdio: 'inherit' }).status !== 0) {
  fail('resource ownership check failed');
}

if (mode === 'prebuilt') {
  const missing = [];
  if (!existsSync(join(WEB_DIST, 'index.html'))) missing.push('apps/web/dist/index.html');
  if (!existsSync(join(WEB_DIST, '.np-build-manifest.json'))) missing.push('apps/web/dist/.np-build-manifest.json');
  if (!existsSync(API_GO_BIN)) {
    missing.push('apps/api-go/bin/np');
  } else {
    try {
      accessSync(API_GO_BIN, fsConstants.X_OK);
    } catch {
      missing.push('apps/api-go/bin/np (not executable)');
    }
  }
  if (missing.length > 0) {
    fail(
      `prebuilt mode (e2e:go) requires existing artifacts but found missing: ${missing.join(', ')}; ` +
        'e2e:go never builds — run `pnpm --filter web build` and `make -C apps/api-go build` first',
    );
  }
}

const cli = join(WEB_ROOT, 'node_modules/@playwright/test/cli.js');
if (!existsSync(cli)) fail(`Playwright CLI not found at ${cli}; run pnpm install first`);

console.log(
  `[e2e-launcher] mode=${mode} base=${base} ${databaseSummary}${mode === 'prebuilt' ? ' (prebuilt artifacts; no build)' : ' (global-setup rebuilds Web + Go in this round)'}`,
);
const result = spawnSync(process.execPath, [cli, 'test', ...args], {
  cwd: WEB_ROOT,
  env,
  stdio: 'inherit',
});
if (result.error) fail(`failed to start Playwright: ${result.error.message}`);
if (result.signal) {
  console.error(`[e2e-launcher] Playwright terminated by signal ${result.signal}`);
  process.exit(1);
}
process.exit(result.status ?? 1);
