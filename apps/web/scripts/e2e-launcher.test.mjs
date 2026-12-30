// @vitest-environment node
import { spawnSync } from 'node:child_process';
import { existsSync, mkdtempSync, readdirSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { afterAll, describe, expect, it } from 'vitest';
import {
  INVALID_CASES,
  INVALID_PORT_CASE,
  PRODUCTION_ENV_DEFAULT_CASE,
  PRODUCTION_ENV_DOES_NOT_SUPPLY_URL_CASE,
  SENTINEL_PASSWORD,
  SUCCESS_CASES,
} from './e2e-db-test-cases.mjs';

const HERE = fileURLToPath(new URL('.', import.meta.url));
const LAUNCHER = resolve(HERE, 'run-e2e.mjs');
const WEB_ROOT = resolve(HERE, '..');
const TEST_TMP_BASE = mkdtempSync(join(tmpdir(), 'np-db02-launcher-'));

afterAll(() => {
  rmSync(TEST_TMP_BASE, { recursive: true, force: true });
});

function runLauncher(id, extraEnv, { checkConfig = false } = {}) {
  const tmpDir = mkdtempSync(join(TEST_TMP_BASE, `${id.replace(/[^a-z0-9-]/gi, '-')}-`));
  const evidenceFile = join(tmpDir, 'runtime-evidence.json');
  const env = {
    PATH: process.env.PATH ?? '',
    HOME: process.env.HOME ?? '',
    TMPDIR: tmpDir,
    LANG: 'C.UTF-8',
    ...extraEnv,
    NP_E2E_EVIDENCE_FILE: evidenceFile,
  };
  const args = [LAUNCHER, ...(checkConfig ? ['--check-config'] : [])];
  const result = spawnSync(process.execPath, args, {
    cwd: WEB_ROOT,
    env,
    encoding: 'utf8',
    timeout: 20000,
  });
  if (result.error) throw result.error;
  return {
    status: result.status,
    stdout: result.stdout ?? '',
    stderr: result.stderr ?? '',
    tmpDir,
    evidenceFile,
  };
}

function parseCheckConfig(stdout) {
  const match = stdout.match(
    /\[e2e-launcher\] check-config ok mode=(\S+) base=(\S+) source=(\S+) engine=(\S+) dbMode=(\S+) database=(\S+)/,
  );
  if (!match) throw new Error(`unexpected --check-config output: ${JSON.stringify(stdout)}`);
  return {
    mode: match[1],
    base: match[2],
    source: match[3],
    engine: match[4],
    dbMode: match[5],
    database: match[6],
  };
}

function assertNoDbOrPlaywrightArtifacts(run) {
  expect(existsSync(run.evidenceFile), 'evidence file must not be written before validation').toBe(false);
  expect(readdirSync(run.tmpDir), 'no temp run/database directory may be created').toEqual([]);
}

describe('run-e2e launcher database config (DB-02)', () => {
  it.each(SUCCESS_CASES)('accepts $id in --check-config dry-run without touching a database', ({ id, env, expect: expected }) => {
    const run = runLauncher(id, env, { checkConfig: true });
    expect(run.status, run.stderr).toBe(0);
    expect(run.stderr).toBe('');
    expect(run.stdout).not.toContain(SENTINEL_PASSWORD);
    expect(parseCheckConfig(run.stdout)).toEqual({
      mode: 'fresh',
      base: 'http://127.0.0.1:3100',
      source: expected.source,
      engine: expected.engine,
      dbMode: expected.mode,
      database: expected.databaseName,
    });
    assertNoDbOrPlaywrightArtifacts(run);
  });

  it.each([...INVALID_CASES, PRODUCTION_ENV_DOES_NOT_SUPPLY_URL_CASE, INVALID_PORT_CASE])(
    'rejects $id with non-zero process exit before Playwright or any database operation',
    ({ id, env, error }) => {
      const run = runLauncher(id, env);
      expect(run.status, 'launcher must exit non-zero').toBe(1);
      expect(run.stderr).toMatch(/^\[e2e-launcher\] /m);
      expect(run.stderr).toMatch(error);
      expect(run.stderr).not.toContain(SENTINEL_PASSWORD);
      expect(run.stderr).not.toContain('prod_secret_sentinel');
      expect(run.stdout, 'Playwright/global-setup must never be reached').not.toContain('[e2e-launcher] mode=');
      assertNoDbOrPlaywrightArtifacts(run);
    },
  );

  it('strips production environment and still defaults to SQLite only when all three E2E variables are unset', () => {
    const run = runLauncher(PRODUCTION_ENV_DEFAULT_CASE.id, PRODUCTION_ENV_DEFAULT_CASE.env, { checkConfig: true });
    expect(run.status, run.stderr).toBe(0);
    expect(parseCheckConfig(run.stdout)).toEqual({
      mode: 'fresh',
      base: 'http://127.0.0.1:3100',
      source: 'default-sqlite',
      engine: 'sqlite',
      dbMode: 'sqlite-temp',
      database: 'e2e.db',
    });
    for (const secret of [
      'prod_secret_sentinel',
      'prod-session-secret-sentinel',
      'prod-encryption-key-sentinel',
      'prod.example.invalid',
    ]) {
      expect(run.stdout).not.toContain(secret);
      expect(run.stderr).not.toContain(secret);
    }
    assertNoDbOrPlaywrightArtifacts(run);
  });

  it('keeps explicit non-SQLite SQLite-style blank confirmation rejected (no silent SQLite default)', () => {
    // A confirmation variable alone previously slipped through the old launcher check.
    const run = runLauncher('confirm-only-launcher', { NP_E2E_CONFIRM_TEST_DATABASE: '1' });
    expect(run.status).toBe(1);
    expect(run.stderr).toMatch(/confirmation alone is not a valid external database configuration/);
    assertNoDbOrPlaywrightArtifacts(run);
  });

  it('keeps explicit MySQL config requiring a dedicated URL even when DATABASE_URL is inherited', () => {
    const run = runLauncher('prod-url-not-used', {
      DATABASE_URL: 'mysql://prod_user:prod_secret_sentinel@prod.example.invalid:3306/np_production',
      NP_E2E_EXPECT_ENGINE: 'mysql',
      NP_E2E_CONFIRM_TEST_DATABASE: '1',
    });
    expect(run.status).toBe(1);
    expect(run.stderr).toMatch(/NP_E2E_DATABASE_URL is required for NP_E2E_EXPECT_ENGINE=mysql/);
    expect(run.stderr).not.toContain('prod_secret_sentinel');
    assertNoDbOrPlaywrightArtifacts(run);
  });
});
