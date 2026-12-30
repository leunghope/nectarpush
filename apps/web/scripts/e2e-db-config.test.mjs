// @vitest-environment node
import { describe, expect, it } from 'vitest';
import { resolveE2eDatabaseConfig } from './e2e-db-config.mjs';
import {
  INVALID_CASES,
  MYSQL_URL,
  SENTINEL_PASSWORD,
  SUCCESS_CASES,
} from './e2e-db-test-cases.mjs';

describe('resolveE2eDatabaseConfig (DB-02 contract)', () => {
  it.each(SUCCESS_CASES)('accepts $id', ({ env, expect: expected }) => {
    const selection = resolveE2eDatabaseConfig(env);
    expect(selection).toMatchObject(expected);
    if (expected.mode === 'external') {
      expect(selection.url).toBe(env.NP_E2E_DATABASE_URL.trim());
    } else {
      expect(selection.url).toBeNull();
    }
  });

  it('defaults only when all three variables are undefined, not merely falsy', () => {
    expect(
      resolveE2eDatabaseConfig({
        NP_E2E_EXPECT_ENGINE: undefined,
        NP_E2E_DATABASE_URL: undefined,
        NP_E2E_CONFIRM_TEST_DATABASE: undefined,
      }),
    ).toEqual({
      source: 'default-sqlite',
      engine: 'sqlite',
      mode: 'sqlite-temp',
      url: null,
      databaseName: 'e2e.db',
    });
  });

  it('trims a legal external URL before returning it', () => {
    const selection = resolveE2eDatabaseConfig({
      NP_E2E_EXPECT_ENGINE: 'mysql',
      NP_E2E_DATABASE_URL: `  ${MYSQL_URL}  `,
      NP_E2E_CONFIRM_TEST_DATABASE: '1',
    });
    expect(selection).toEqual({
      source: 'explicit-external',
      engine: 'mysql',
      mode: 'external',
      url: MYSQL_URL,
      databaseName: 'np_e2e_sentinel',
    });
  });

  it.each(INVALID_CASES)('rejects $id', ({ env, error }) => {
    let caught;
    try {
      resolveE2eDatabaseConfig(env);
    } catch (err) {
      caught = err;
    }
    expect(caught, 'configuration should be rejected').toBeInstanceOf(Error);
    expect(caught.message).toMatch(error);
    expect(caught.message).not.toContain(SENTINEL_PASSWORD);
    expect(caught.message).not.toContain('prod_secret_sentinel');
  });

  it('never echoes credentials for invalid external targets', () => {
    const badUrl = 'mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/np_production';
    let message = '';
    try {
      resolveE2eDatabaseConfig({
        NP_E2E_EXPECT_ENGINE: 'mysql',
        NP_E2E_DATABASE_URL: badUrl,
        NP_E2E_CONFIRM_TEST_DATABASE: '1',
      });
    } catch (err) {
      message = err.message;
    }
    expect(message).toMatch(/must include "e2e" or "test"/);
    expect(message).not.toContain('sentinel_pass');
    expect(message).not.toContain(badUrl);
  });
});
