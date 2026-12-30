export type E2eDatabaseEngine = 'sqlite' | 'mysql' | 'postgres';
export type E2eDatabaseMode = 'sqlite-temp' | 'external';
export type E2eDatabaseSource = 'default-sqlite' | 'explicit-sqlite' | 'explicit-external';

export interface E2eDatabaseSelection {
  source: E2eDatabaseSource;
  engine: E2eDatabaseEngine;
  mode: E2eDatabaseMode;
  url: string | null;
  databaseName: string;
}

export declare const E2E_DB_ENV_KEYS: readonly [
  'NP_E2E_EXPECT_ENGINE',
  'NP_E2E_DATABASE_URL',
  'NP_E2E_CONFIRM_TEST_DATABASE',
];

export declare const E2E_CURRENT_ROUND_ENV: 'NP_E2E_CURRENT_ROUND';

export declare const E2E_CROSS_DB_ENV_KEYS: Readonly<
  Record<'mysql' | 'postgres', readonly string[]>
>;

export declare const E2E_ROUND_URL_PATTERN: RegExp;

export declare class E2eDatabaseConfigError extends Error {}

export declare function resolveE2eDatabaseConfig(
  env?: Readonly<Record<string, string | undefined>>,
): E2eDatabaseSelection;

export declare function assertE2eDatabaseIsolation(
  selection: E2eDatabaseSelection | null | undefined,
  env?: Readonly<Record<string, string | undefined>>,
): void;

export declare function assertE2eVerifyRoundIsolation(
  env?: Readonly<Record<string, string | undefined>>,
  options?: { engines?: readonly string[]; rounds?: number },
): void;
