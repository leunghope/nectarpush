// @vitest-environment node
import { describe, expect, it } from 'vitest';
import {
  assertE2eVerifyRoundIsolation,
  E2E_CURRENT_ROUND_ENV,
  resolveE2eDatabaseConfig,
} from './e2e-db-config.mjs';
import { MYSQL_URL, POSTGRES_URL, SENTINEL_PASSWORD } from './e2e-db-test-cases.mjs';

const MYSQL_SENTINEL = 'mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/np_e2e_sentinel';
const POSTGRES_SENTINEL = 'postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/np_e2e_sentinel';
const MYSQL_ROUNDS = (prefix = 'np_e2e_round') => ({
  NP_E2E_MYSQL_URL_R1: `mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/${prefix}1`,
  NP_E2E_MYSQL_URL_R2: `mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/${prefix}2`,
  NP_E2E_MYSQL_URL_R3: `mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/${prefix}3`,
});
const POSTGRES_ROUNDS = (prefix = 'np_e2e_round') => ({
  NP_E2E_POSTGRES_URL_R1: `postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/${prefix}1`,
  NP_E2E_POSTGRES_URL_R2: `postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/${prefix}2`,
  NP_E2E_POSTGRES_URL_R3: `postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/${prefix}3`,
});
const CROSS_MYSQL = {
  NP_TEST_MYSQL_URL: 'mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/np_test_db',
  NP_INTEGRATION_MYSQL_URL: 'mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/np_integration_db',
  NP_RUNTIME_MYSQL_URL: 'mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/np_runtime_db',
  NP_RUNTIME_MYSQL_EMPTY_URL: 'mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/np_runtime_empty_db',
};
const CROSS_POSTGRES = {
  NP_TEST_POSTGRES_URL: 'postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/np_test_db',
  NP_INTEGRATION_POSTGRES_URL: 'postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/np_integration_db',
  NP_RUNTIME_POSTGRES_URL: 'postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/np_runtime_db',
  NP_RUNTIME_POSTGRES_EMPTY_URL: 'postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/np_runtime_empty_db',
};

function expectRejected(env, pattern) {
  let caught;
  try {
    resolveE2eDatabaseConfig(env);
  } catch (error) {
    caught = error;
  }
  expect(caught, 'configuration should be rejected').toBeInstanceOf(Error);
  if (pattern) expect(caught.message).toMatch(pattern);
  expect(caught.message).not.toContain(SENTINEL_PASSWORD);
  expect(caught.message).not.toContain('sentinel_user');
  expect(caught.message).not.toContain('127.0.0.1');
  expect(caught.message).not.toContain('np_e2e_sentinel');
  return caught;
}

const externalTarget = (engine, url, extra = {}) => ({
  NP_E2E_EXPECT_ENGINE: engine,
  NP_E2E_DATABASE_URL: url,
  NP_E2E_CONFIRM_TEST_DATABASE: '1',
  ...extra,
});

describe('E2E same-database isolation', () => {
  it.each([
    ['mysql', MYSQL_URL, 'NP_TEST_MYSQL_URL'],
    ['mysql', MYSQL_URL, 'NP_INTEGRATION_MYSQL_URL'],
    ['mysql', MYSQL_URL, 'NP_RUNTIME_MYSQL_URL'],
    ['mysql', MYSQL_URL, 'NP_RUNTIME_MYSQL_EMPTY_URL'],
    ['postgres', POSTGRES_URL, 'NP_TEST_POSTGRES_URL'],
    ['postgres', POSTGRES_URL, 'NP_INTEGRATION_POSTGRES_URL'],
    ['postgres', POSTGRES_URL, 'NP_RUNTIME_POSTGRES_URL'],
    ['postgres', POSTGRES_URL, 'NP_RUNTIME_POSTGRES_EMPTY_URL'],
  ])('rejects %s target equal to %s', (engine, targetUrl, crossKey) => {
    const env = externalTarget(engine, targetUrl, { [crossKey]: targetUrl });
    expectRejected(env, new RegExp(`same ${engine} database as ${crossKey}`));
  });

  it.each([
    ['mysql', MYSQL_URL, MYSQL_ROUNDS(), 'R1'],
    ['postgres', POSTGRES_URL, POSTGRES_ROUNDS(), 'R1'],
  ])('rejects %s duplicate round addresses (%s)', (engine, targetUrl, rounds) => {
    const duplicate = rounds[`NP_E2E_${engine.toUpperCase()}_URL_R2`];
    const env = externalTarget(engine, targetUrl, {
      ...rounds,
      [`NP_E2E_${engine.toUpperCase()}_URL_R2`]: duplicate,
      [`NP_E2E_${engine.toUpperCase()}_URL_R1`]: duplicate,
    });
    expectRejected(env, /resolve to the same (mysql|postgres) database after normalization/);
  });

  it.each([
    [
      'host loopback alias',
      'mysql',
      'mysql://u:p@127.0.0.1:3306/np_e2e_target',
      { NP_TEST_MYSQL_URL: 'mysql://other:pw@localhost:3306/np_e2e_target' },
    ],
    [
      'IPv6 loopback alias',
      'mysql',
      'mysql://u:p@[::1]:3306/np_e2e_target',
      { NP_INTEGRATION_MYSQL_URL: 'mysql://other:pw@127.0.0.1:3306/np_e2e_target' },
    ],
    [
      'default MySQL port',
      'mysql',
      'mysql://u:p@127.0.0.1/np_e2e_target',
      { NP_RUNTIME_MYSQL_URL: 'mysql://other:pw@127.0.0.1:3306/np_e2e_target' },
    ],
    [
      'postgres/postgresql scheme and default port',
      'postgres',
      'postgresql://u:p@localhost/np_e2e_target',
      { NP_TEST_POSTGRES_URL: 'postgres://other:pw@127.0.0.1:5432/NP_E2E_TARGET' },
    ],
    [
      'percent-encoded database name',
      'postgres',
      'postgres://u:p@127.0.0.1:5432/np%5Fe2e%5Ftarget',
      { NP_RUNTIME_POSTGRES_URL: 'postgres://other:pw@127.0.0.1:5432/np_e2e_target' },
    ],
    [
      'cross-suite alias and case',
      'mysql',
      'mysql://u:p@localhost/np_e2e_target',
      { NP_RUNTIME_MYSQL_URL: 'mysql://runtime:pw@127.0.0.1:3306/NP_E2E_TARGET' },
    ],
  ])('detects same database across %s', (_name, engine, targetUrl, extra) => {
    const env = externalTarget(engine, targetUrl, {
      ...(engine === 'mysql' ? CROSS_MYSQL : CROSS_POSTGRES),
      ...extra,
    });
    expectRejected(env);
  });

  it('normalizes the current round address before comparing it to NP_E2E_DATABASE_URL', () => {
    const env = {
      ...externalTarget('mysql', 'mysql://u:p@localhost/np_e2e_round1'),
      ...MYSQL_ROUNDS(),
      ...CROSS_MYSQL,
      NP_E2E_MYSQL_URL_R1: 'mysql://other:pw@127.0.0.1:3306/np_e2e_round1',
      [E2E_CURRENT_ROUND_ENV]: '1',
    };
    expect(resolveE2eDatabaseConfig(env).engine).toBe('mysql');
  });

  it('accepts an independent target when all ten fixture databases and three rounds are distinct', () => {
    const mysqlEnv = {
      ...externalTarget('mysql', 'mysql://u:p@127.0.0.1:3306/np_e2e_r1'),
      ...MYSQL_ROUNDS('np_e2e_r'),
      ...CROSS_MYSQL,
      [E2E_CURRENT_ROUND_ENV]: '1',
    };
    const mysqlSelection = resolveE2eDatabaseConfig(mysqlEnv);
    expect(mysqlSelection.engine).toBe('mysql');
    expect(mysqlSelection.mode).toBe('external');

    const postgresEnv = {
      ...externalTarget('postgres', 'postgres://u:p@127.0.0.1:5432/np_e2e_r1'),
      ...POSTGRES_ROUNDS('np_e2e_r'),
      ...CROSS_POSTGRES,
      [E2E_CURRENT_ROUND_ENV]: '1',
    };
    const postgresSelection = resolveE2eDatabaseConfig(postgresEnv);
    expect(postgresSelection.engine).toBe('postgres');
    expect(postgresSelection.mode).toBe('external');
  });

  it.each([
    ['mysql', MYSQL_URL, MYSQL_ROUNDS()],
    ['postgres', POSTGRES_URL, POSTGRES_ROUNDS()],
  ])('requires an explicit round only when the %s target matches a declared round', (engine, url, rounds) => {
    const env = externalTarget(engine, url, rounds);
    expect(resolveE2eDatabaseConfig(env).engine).toBe(engine);

    const matching = { ...env, [`NP_E2E_${engine.toUpperCase()}_URL_R1`]: url };
    expectRejected(matching, /NP_E2E_CURRENT_ROUND/);
    expect(resolveE2eDatabaseConfig({ ...matching, [E2E_CURRENT_ROUND_ENV]: '1' }).engine).toBe(engine);
  });

  it('accepts the current round matching its own round variable and rejects a mismatch', () => {
    const okEnv = {
      ...externalTarget('postgres', POSTGRES_ROUNDS().NP_E2E_POSTGRES_URL_R2),
      ...POSTGRES_ROUNDS(),
      ...CROSS_POSTGRES,
      [E2E_CURRENT_ROUND_ENV]: '2',
    };
    expect(resolveE2eDatabaseConfig(okEnv).engine).toBe('postgres');

    const mismatchEnv = { ...okEnv, [E2E_CURRENT_ROUND_ENV]: '1' };
    expectRejected(mismatchEnv, /NP_E2E_CURRENT_ROUND=1 requires NP_E2E_DATABASE_URL to match NP_E2E_POSTGRES_URL_R1/);

    const missingEnv = { ...okEnv, [E2E_CURRENT_ROUND_ENV]: '9' };
    expectRejected(missingEnv, /NP_E2E_CURRENT_ROUND=9 is set but NP_E2E_POSTGRES_URL_R9 is missing or blank/);

    const invalidEnv = { ...okEnv, [E2E_CURRENT_ROUND_ENV]: '0' };
    expectRejected(invalidEnv, /NP_E2E_CURRENT_ROUND must be a positive integer/);
  });

  it('rejects a round address colliding with a non-E2E suite even when the current target is independent', () => {
    const env = {
      ...externalTarget('mysql', 'mysql://u:p@127.0.0.1:3306/np_e2e_target'),
      ...MYSQL_ROUNDS(),
      ...CROSS_MYSQL,
      NP_E2E_MYSQL_URL_R2: CROSS_MYSQL.NP_TEST_MYSQL_URL,
    };
    expectRejected(env, /NP_E2E_MYSQL_URL_R2 resolves to the same mysql database as NP_TEST_MYSQL_URL/);
  });

  it('rejects malformed same-engine test/runtime URLs and round URLs (fail closed)', () => {
    const malformedCross = {
      ...externalTarget('mysql', MYSQL_URL),
      ...CROSS_MYSQL,
      NP_RUNTIME_MYSQL_URL: 'not-a-database-url',
    };
    expectRejected(malformedCross, /NP_RUNTIME_MYSQL_URL is not a valid URL/);

    const malformedRound = {
      ...externalTarget('mysql', MYSQL_URL),
      ...CROSS_MYSQL,
      NP_E2E_MYSQL_URL_R2: 'mysql://u:p@127.0.0.1:3306/np_e2e_extra/path',
    };
    expectRejected(malformedRound, /NP_E2E_MYSQL_URL_R2 has no usable database name/);
  });

  it('ignores cross-suite and round variables for SQLite selections', () => {
    const env = {
      NP_E2E_EXPECT_ENGINE: 'sqlite',
      ...CROSS_MYSQL,
      ...MYSQL_ROUNDS(),
      NP_E2E_MYSQL_URL_R1: CROSS_MYSQL.NP_TEST_MYSQL_URL,
      [E2E_CURRENT_ROUND_ENV]: '1',
    };
    expect(resolveE2eDatabaseConfig(env)).toMatchObject({
      source: 'explicit-sqlite',
      engine: 'sqlite',
      mode: 'sqlite-temp',
    });
    expect(resolveE2eDatabaseConfig(CROSS_MYSQL)).toMatchObject({
      source: 'default-sqlite',
      engine: 'sqlite',
      mode: 'sqlite-temp',
    });
  });
});

describe('assertE2eVerifyRoundIsolation (verify.sh preflight)', () => {
  const fullRounds = () => ({
    ...MYSQL_ROUNDS('np_e2e_round'),
    ...POSTGRES_ROUNDS('np_e2e_round'),
  });
  const fullCross = () => ({ ...CROSS_MYSQL, ...CROSS_POSTGRES });

  it('accepts a fully distinct three-round three-engine fixture set', () => {
    expect(() =>
      assertE2eVerifyRoundIsolation({ ...fullRounds(), ...fullCross() }, { engines: ['mysql', 'postgres'], rounds: 3 }),
    ).not.toThrow();
  });

  it('rejects duplicate round addresses and rounds colliding with NP_TEST/NP_RUNTIME', () => {
    expect(() =>
      assertE2eVerifyRoundIsolation(
        {
          ...fullRounds(),
          ...fullCross(),
          NP_E2E_MYSQL_URL_R2: 'mysql://u:p@localhost:3306/np_e2e_round1',
        },
        { engines: ['mysql', 'postgres'], rounds: 3 },
      ),
    ).toThrow(/NP_E2E_MYSQL_URL_R1 and NP_E2E_MYSQL_URL_R2 resolve to the same mysql database/);

    expect(() =>
      assertE2eVerifyRoundIsolation(
        {
          ...fullRounds(),
          ...fullCross(),
          NP_E2E_POSTGRES_URL_R3: 'postgres://u:p@127.0.0.1:5432/np_runtime_db',
        },
        { engines: ['mysql', 'postgres'], rounds: 3 },
      ),
    ).toThrow(/NP_E2E_POSTGRES_URL_R3 resolves to the same postgres database as NP_RUNTIME_POSTGRES_URL/);
  });

  it('rejects missing or non-disposable round targets before any DB work', () => {
    const missing = { ...fullRounds(), ...fullCross() };
    delete missing.NP_E2E_POSTGRES_URL_R2;
    expect(() =>
      assertE2eVerifyRoundIsolation(missing, { engines: ['mysql', 'postgres'], rounds: 3 }),
    ).toThrow(/NP_E2E_POSTGRES_URL_R2 is required/);

    expect(() =>
      assertE2eVerifyRoundIsolation(
        {
          ...fullRounds(),
          ...fullCross(),
          NP_E2E_MYSQL_URL_R1: 'mysql://u:p@127.0.0.1:3306/np_production',
        },
        { engines: ['mysql', 'postgres'], rounds: 3 },
      ),
    ).toThrow(/must include "e2e" or "test"/);
  });

  it('skips engines without external rounds (SQLite-only verify)', () => {
    expect(() => assertE2eVerifyRoundIsolation({ ...fullCross() }, { engines: ['sqlite'], rounds: 3 })).not.toThrow();
  });
});
