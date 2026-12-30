// Shared case matrix for DB-02 regression tests and evidence generation.
// All URLs/credentials here are sentinel test-only values on loopback/invalid
// domains; no real database is contacted by these cases.

export const MYSQL_URL = 'mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/np_e2e_sentinel';
export const POSTGRES_URL = 'postgres://sentinel_user:sentinel_pass@127.0.0.1:5432/np_e2e_sentinel';
export const POSTGRESQL_URL = 'postgresql://sentinel_user:sentinel_pass@127.0.0.1:5432/np_e2e_sentinel';
export const SENTINEL_PASSWORD = 'sentinel_pass';

export const PRODUCTION_ENV_SENTINEL = Object.freeze({
  DATABASE_URL: 'mysql://prod_user:prod_secret_sentinel@prod.example.invalid:3306/np_production',
  SESSION_SECRET: 'prod-session-secret-sentinel',
  ENCRYPTION_KEY: 'prod-encryption-key-sentinel',
  PUBLIC_BASE_URL: 'https://push.example.invalid',
  CORS_ORIGINS: 'https://app.example.invalid',
  COOKIE_SECURE: 'true',
  NP_BUILD_ROUND: 'prod-round-sentinel',
  NP_BUILD_STARTED_AT_MS: '1700000000000',
});

/** Legal configurations: expected selection and launcher exit 0. */
export const SUCCESS_CASES = [
  {
    id: 'default-unset',
    env: {},
    expect: { source: 'default-sqlite', engine: 'sqlite', mode: 'sqlite-temp', databaseName: 'e2e.db' },
  },
  {
    id: 'explicit-sqlite',
    env: { NP_E2E_EXPECT_ENGINE: 'sqlite' },
    expect: { source: 'explicit-sqlite', engine: 'sqlite', mode: 'sqlite-temp', databaseName: 'e2e.db' },
  },
  {
    id: 'explicit-sqlite-trimmed-case',
    env: { NP_E2E_EXPECT_ENGINE: ' SQLite ' },
    expect: { source: 'explicit-sqlite', engine: 'sqlite', mode: 'sqlite-temp', databaseName: 'e2e.db' },
  },
  {
    id: 'explicit-mysql',
    env: {
      NP_E2E_EXPECT_ENGINE: 'mysql',
      NP_E2E_DATABASE_URL: MYSQL_URL,
      NP_E2E_CONFIRM_TEST_DATABASE: '1',
    },
    expect: { source: 'explicit-external', engine: 'mysql', mode: 'external', databaseName: 'np_e2e_sentinel' },
  },
  {
    id: 'explicit-postgres-postgres-scheme',
    env: {
      NP_E2E_EXPECT_ENGINE: 'postgres',
      NP_E2E_DATABASE_URL: POSTGRES_URL,
      NP_E2E_CONFIRM_TEST_DATABASE: '1',
    },
    expect: { source: 'explicit-external', engine: 'postgres', mode: 'external', databaseName: 'np_e2e_sentinel' },
  },
  {
    id: 'explicit-postgres-postgresql-scheme',
    env: {
      NP_E2E_EXPECT_ENGINE: 'postgres',
      NP_E2E_DATABASE_URL: POSTGRESQL_URL,
      NP_E2E_CONFIRM_TEST_DATABASE: '1',
    },
    expect: { source: 'explicit-external', engine: 'postgres', mode: 'external', databaseName: 'np_e2e_sentinel' },
  },
];

/** Illegal configurations: must fail closed with zero DB operations. */
export const INVALID_CASES = [
  {
    id: 'confirm-only',
    env: { NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /confirmation alone is not a valid external database configuration/,
  },
  {
    id: 'explicit-empty-engine',
    env: { NP_E2E_EXPECT_ENGINE: '' },
    error: /NP_E2E_EXPECT_ENGINE is set but blank/,
  },
  {
    id: 'whitespace-engine',
    env: { NP_E2E_EXPECT_ENGINE: '   ' },
    error: /NP_E2E_EXPECT_ENGINE is set but blank/,
  },
  {
    id: 'explicit-empty-url',
    env: { NP_E2E_DATABASE_URL: '' },
    error: /NP_E2E_DATABASE_URL is set but blank/,
  },
  {
    id: 'whitespace-url',
    env: { NP_E2E_DATABASE_URL: '   ' },
    error: /NP_E2E_DATABASE_URL is set but blank/,
  },
  {
    id: 'explicit-empty-confirm',
    env: { NP_E2E_CONFIRM_TEST_DATABASE: '' },
    error: /NP_E2E_CONFIRM_TEST_DATABASE must be exactly "1"/,
  },
  {
    id: 'whitespace-confirm',
    env: { NP_E2E_CONFIRM_TEST_DATABASE: '   ' },
    error: /NP_E2E_CONFIRM_TEST_DATABASE must be exactly "1"/,
  },
  {
    id: 'sqlite-with-blank-url',
    env: { NP_E2E_EXPECT_ENGINE: 'sqlite', NP_E2E_DATABASE_URL: '' },
    error: /NP_E2E_DATABASE_URL is set but blank/,
  },
  {
    id: 'sqlite-with-whitespace-url',
    env: { NP_E2E_EXPECT_ENGINE: 'sqlite', NP_E2E_DATABASE_URL: '  ' },
    error: /NP_E2E_DATABASE_URL is set but blank/,
  },
  {
    id: 'sqlite-with-url',
    env: { NP_E2E_EXPECT_ENGINE: 'sqlite', NP_E2E_DATABASE_URL: MYSQL_URL },
    error: /NP_E2E_DATABASE_URL is not allowed when NP_E2E_EXPECT_ENGINE=sqlite/,
  },
  {
    id: 'sqlite-with-confirm',
    env: { NP_E2E_EXPECT_ENGINE: 'sqlite', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /NP_E2E_CONFIRM_TEST_DATABASE must not be set when NP_E2E_EXPECT_ENGINE=sqlite/,
  },
  {
    id: 'sqlite-with-url-and-confirm',
    env: { NP_E2E_EXPECT_ENGINE: 'sqlite', NP_E2E_DATABASE_URL: MYSQL_URL, NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /NP_E2E_DATABASE_URL is not allowed when NP_E2E_EXPECT_ENGINE=sqlite/,
  },
  {
    id: 'missing-engine-with-url',
    env: { NP_E2E_DATABASE_URL: MYSQL_URL, NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /NP_E2E_EXPECT_ENGINE is required when any E2E database variable is set/,
  },
  {
    id: 'missing-engine-with-url-no-confirm',
    env: { NP_E2E_DATABASE_URL: MYSQL_URL },
    error: /NP_E2E_EXPECT_ENGINE is required when any E2E database variable is set/,
  },
  {
    id: 'missing-engine-with-confirm-and-blank-url',
    env: { NP_E2E_DATABASE_URL: '', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /NP_E2E_DATABASE_URL is set but blank/,
  },
  {
    id: 'unsupported-engine',
    env: { NP_E2E_EXPECT_ENGINE: 'oracle' },
    error: /NP_E2E_EXPECT_ENGINE must be one of sqlite, mysql, or postgres/,
  },
  {
    id: 'mysql-missing-url',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /NP_E2E_DATABASE_URL is required for NP_E2E_EXPECT_ENGINE=mysql/,
  },
  {
    id: 'postgres-missing-url',
    env: { NP_E2E_EXPECT_ENGINE: 'postgres' },
    error: /NP_E2E_DATABASE_URL is required for NP_E2E_EXPECT_ENGINE=postgres/,
  },
  {
    id: 'mysql-missing-confirm',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: MYSQL_URL },
    error: /NP_E2E_CONFIRM_TEST_DATABASE=1 is required before using the explicit external mysql E2E database/,
  },
  {
    id: 'postgres-missing-confirm',
    env: { NP_E2E_EXPECT_ENGINE: 'postgres', NP_E2E_DATABASE_URL: POSTGRES_URL },
    error: /NP_E2E_CONFIRM_TEST_DATABASE=1 is required before using the explicit external postgres E2E database/,
  },
  {
    id: 'mysql-confirm-zero',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: MYSQL_URL, NP_E2E_CONFIRM_TEST_DATABASE: '0' },
    error: /NP_E2E_CONFIRM_TEST_DATABASE must be exactly "1"/,
  },
  {
    id: 'mysql-confirm-yes',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: MYSQL_URL, NP_E2E_CONFIRM_TEST_DATABASE: 'yes' },
    error: /NP_E2E_CONFIRM_TEST_DATABASE must be exactly "1"/,
  },
  {
    id: 'mysql-invalid-url',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'not-a-url', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /NP_E2E_DATABASE_URL is not a valid URL/,
  },
  {
    id: 'mysql-file-url',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'file:///tmp/np_e2e.db', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /NP_E2E_DATABASE_URL must not be a file: URL/,
  },
  {
    id: 'mysql-https-url',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'https://127.0.0.1:3306/np_e2e_sentinel', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /does not match NP_E2E_EXPECT_ENGINE=mysql/,
  },
  {
    id: 'postgres-with-mysql-url',
    env: { NP_E2E_EXPECT_ENGINE: 'postgres', NP_E2E_DATABASE_URL: MYSQL_URL, NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /does not match NP_E2E_EXPECT_ENGINE=postgres/,
  },
  {
    id: 'mysql-with-postgres-url',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: POSTGRES_URL, NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /does not match NP_E2E_EXPECT_ENGINE=mysql/,
  },
  {
    id: 'mysql-missing-host',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'mysql:///np_e2e_sentinel', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /must include an explicit hostname/,
  },
  {
    id: 'mysql-missing-database-name',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'mysql://sentinel_user:sentinel_pass@127.0.0.1:3306/', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /must include an explicit disposable database name/,
  },
  {
    id: 'mysql-multi-segment-database-name',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'mysql://root@127.0.0.1:3306/np_e2e_sentinel/extra', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /must include an explicit disposable database name/,
  },
  {
    id: 'mysql-system-database',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'mysql://root@127.0.0.1:3306/mysql', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /is a system database and cannot be used for E2E/,
  },
  {
    id: 'postgres-system-database',
    env: { NP_E2E_EXPECT_ENGINE: 'postgres', NP_E2E_DATABASE_URL: 'postgres://root@127.0.0.1:5432/postgres', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /is a system database and cannot be used for E2E/,
  },
  {
    id: 'mysql-production-like-database',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'mysql://root@127.0.0.1:3306/np_production', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /must include "e2e" or "test"/,
  },
  {
    id: 'postgres-production-like-database',
    env: { NP_E2E_EXPECT_ENGINE: 'postgres', NP_E2E_DATABASE_URL: 'postgres://root@127.0.0.1:5432/np_prod_main', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /must include "e2e" or "test"/,
  },
  {
    id: 'mysql-unknown-protocol',
    env: { NP_E2E_EXPECT_ENGINE: 'mysql', NP_E2E_DATABASE_URL: 'ftp://127.0.0.1/np_e2e_sentinel', NP_E2E_CONFIRM_TEST_DATABASE: '1' },
    error: /protocol ftp: does not match NP_E2E_EXPECT_ENGINE=mysql/,
  },
];

/** Launcher-level env-stripping/port cases expressed as synthetic invalid cases. */
export const PRODUCTION_ENV_DEFAULT_CASE = {
  id: 'production-env-stripped-default-unset',
  env: { ...PRODUCTION_ENV_SENTINEL },
  expect: { source: 'default-sqlite', engine: 'sqlite', mode: 'sqlite-temp', databaseName: 'e2e.db' },
};

export const PRODUCTION_ENV_DOES_NOT_SUPPLY_URL_CASE = {
  id: 'production-database-url-does-not-supply-e2e-url',
  env: {
    ...PRODUCTION_ENV_SENTINEL,
    NP_E2E_EXPECT_ENGINE: 'mysql',
    NP_E2E_CONFIRM_TEST_DATABASE: '1',
  },
  error: /NP_E2E_DATABASE_URL is required for NP_E2E_EXPECT_ENGINE=mysql/,
};

export const INVALID_PORT_CASE = {
  id: 'invalid-port-still-rejected',
  env: { NP_E2E_PORT: 'not-a-port' },
  error: /NP_E2E_PORT must be an integer 1-65535/,
};
