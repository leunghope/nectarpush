// @vitest-environment node
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import {
  INVALID_CASES,
  SENTINEL_PASSWORD,
  SUCCESS_CASES,
} from './e2e-db-test-cases.mjs';

const ORIGINAL_TMPDIR = process.env.TMPDIR;
const SANDBOX_TMP = mkdtempSync(join(tmpdir(), 'np-db02-global-setup-'));
process.env.TMPDIR = SANDBOX_TMP;

const { default: globalSetup, resolveE2eDatabaseSelection } = await import('../e2e/global-setup.ts');
const {
  ROOT_STATE,
  ROOT_STATE_DIR,
  prepareRootStateDir,
  secureRootStateFile,
  removeRootState,
} = await import('../e2e/root-state.mjs');

const EVIDENCE_FILE = join(SANDBOX_TMP, 'runtime-evidence.json');
const MANAGED_KEYS = [
  'NP_E2E_EXPECT_ENGINE',
  'NP_E2E_DATABASE_URL',
  'NP_E2E_CONFIRM_TEST_DATABASE',
  'DATABASE_URL',
  'SESSION_SECRET',
  'ENCRYPTION_KEY',
  'PUBLIC_BASE_URL',
  'CORS_ORIGINS',
  'COOKIE_SECURE',
  'NP_E2E_PREBUILT',
  'NP_E2E_EXPECT_BUILD_STARTED_AT_MS',
  'NP_E2E_EXPECT_BUILD_ROUND',
  'NP_E2E_EVIDENCE_FILE',
  'E2E_BASE_URL',
  'NP_API_RUNTIME',
  'npm_lifecycle_event',
  'TMPDIR',
];

let savedEnv;

beforeEach(() => {
  savedEnv = Object.fromEntries(MANAGED_KEYS.map((key) => [key, process.env[key]]));
});

afterEach(() => {
  for (const key of MANAGED_KEYS) {
    if (savedEnv[key] === undefined) delete process.env[key];
    else process.env[key] = savedEnv[key];
  }
});

afterAll(() => {
  if (ORIGINAL_TMPDIR === undefined) delete process.env.TMPDIR;
  else process.env.TMPDIR = ORIGINAL_TMPDIR;
  rmSync(SANDBOX_TMP, { recursive: true, force: true });
});

// Guard environment: if DB config validation ever regresses, global-setup must
// fail in prebuilt artifact/round checks before any build, temp DB or server.
function applyGuard(envObj) {
  for (const key of MANAGED_KEYS) delete process.env[key];
  process.env.TMPDIR = SANDBOX_TMP;
  process.env.NP_E2E_PREBUILT = '1';
  process.env.NP_E2E_EXPECT_BUILD_STARTED_AT_MS = '1';
  process.env.NP_E2E_EXPECT_BUILD_ROUND = 'db02-guard-round';
  process.env.NP_E2E_EVIDENCE_FILE = EVIDENCE_FILE;
  for (const [key, value] of Object.entries(envObj)) process.env[key] = value;
}

function assertNoRuntimeArtifacts() {
  expect(existsSync(EVIDENCE_FILE), 'evidence file must not be written on config failure').toBe(false);
  expect(readdirSync(SANDBOX_TMP), 'no temp run/database directory may be created').toEqual([]);
}

async function captureSetupError() {
  try {
    await globalSetup();
  } catch (error) {
    return error;
  }
  throw new Error('expected globalSetup to reject');
}

describe('global-setup database config (DB-02)', () => {
  it.each(SUCCESS_CASES)('resolves $id through the global-setup selector', ({ env, expect: expected }) => {
    expect(resolveE2eDatabaseSelection(env)).toMatchObject(expected);
  });

  it('defaults from process.env only when all three dedicated variables are unset', () => {
    applyGuard({});
    expect(resolveE2eDatabaseSelection()).toMatchObject({
      source: 'default-sqlite',
      engine: 'sqlite',
      mode: 'sqlite-temp',
      databaseName: 'e2e.db',
    });

    process.env.NP_E2E_EXPECT_ENGINE = 'sqlite';
    expect(resolveE2eDatabaseSelection()).toMatchObject({
      source: 'explicit-sqlite',
      engine: 'sqlite',
      mode: 'sqlite-temp',
    });
  });

  it.each(INVALID_CASES)('globalSetup rejects $id before any build, temp DB or server', async ({ env, error }) => {
    applyGuard(env);
    const failure = await captureSetupError();
    expect(failure).toBeInstanceOf(Error);
    expect(failure.message).toMatch(error);
    expect(failure.message).not.toContain(SENTINEL_PASSWORD);
    expect(failure.message).not.toContain('prod_secret_sentinel');
    assertNoRuntimeArtifacts();
  });

  it('still refuses inherited runtime DATABASE_URL instead of treating it as an E2E URL', async () => {
    applyGuard({
      DATABASE_URL: 'mysql://prod_user:prod_secret_sentinel@prod.example.invalid:3306/np_production',
    });
    const failure = await captureSetupError();
    expect(failure).toBeInstanceOf(Error);
    expect(failure.message).toMatch(/E2E refuses to inherit DATABASE_URL/);
    expect(failure.message).not.toContain('prod_secret_sentinel');
    assertNoRuntimeArtifacts();
  });

  it('keeps the E2E root session state inside a current-user-only directory', () => {
    prepareRootStateDir();
    expect(statSync(ROOT_STATE_DIR).mode & 0o777).toBe(0o700);
    expect(statSync(ROOT_STATE_DIR).isDirectory()).toBe(true);
    expect(ROOT_STATE.startsWith(`${ROOT_STATE_DIR}/`)).toBe(true);
    expect(existsSync(ROOT_STATE)).toBe(false);
    removeRootState();
    expect(existsSync(ROOT_STATE_DIR)).toBe(false);
  });

  it('removes a stale session file and restricts the fresh cookie file to its owner', () => {
    prepareRootStateDir();
    symlinkSync('/etc/hosts', ROOT_STATE);
    prepareRootStateDir();
    expect(existsSync(ROOT_STATE)).toBe(false);
    // Playwright creates the file 0644; auth.setup.ts calls this immediately.
    // The 0700 parent directory already blocks other users in the meantime.
    writeFileSync(ROOT_STATE, '{"cookies":[]}', { mode: 0o644 });
    secureRootStateFile();
    expect(statSync(ROOT_STATE).mode & 0o777).toBe(0o600);
    expect(readFileSync(ROOT_STATE, 'utf8')).toBe('{"cookies":[]}');
    removeRootState();
  });

  it('refuses a symlinked E2E state directory', () => {
    const target = join(SANDBOX_TMP, 'symlink-target');
    symlinkSync(target, ROOT_STATE_DIR);
    try {
      expect(() => prepareRootStateDir()).toThrow(/must be a real private directory/);
    } finally {
      rmSync(ROOT_STATE_DIR, { force: true });
    }
  });
});
