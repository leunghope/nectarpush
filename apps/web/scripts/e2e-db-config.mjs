// Shared E2E database target resolver for the E2E launcher and global-setup.
//
// Contract:
// - Only when ALL THREE dedicated NP_E2E_* database variables are undefined
//   (unset) does E2E default to a fresh temporary SQLite database.
// - Any explicitly set value, including an empty/whitespace string, is treated
//   as configuration to validate, never as "unset".
// - External MySQL/PostgreSQL targets require the exact engine, a disposable
//   e2e/test-named database URL on an explicit host, and explicit confirmation.
//
// Keep error messages free of the database URL (and therefore credentials):
// callers surface these messages before Playwright starts or any DB is touched.

export const E2E_DB_ENV_KEYS = Object.freeze([
  'NP_E2E_EXPECT_ENGINE',
  'NP_E2E_DATABASE_URL',
  'NP_E2E_CONFIRM_TEST_DATABASE',
]);

// Optional round selector used by verify.sh/global-setup so the launcher can
// prove the current E2E URL is the address configured for the current round.
export const E2E_CURRENT_ROUND_ENV = 'NP_E2E_CURRENT_ROUND';

// Dedicated databases used by the non-E2E test/integration/runtime suites.
// An E2E target (and every E2E round target) must not resolve to any of the
// same-engine addresses below.
export const E2E_CROSS_DB_ENV_KEYS = Object.freeze({
  mysql: Object.freeze([
    'NP_TEST_MYSQL_URL',
    'NP_INTEGRATION_MYSQL_URL',
    'NP_RUNTIME_MYSQL_URL',
    'NP_RUNTIME_MYSQL_EMPTY_URL',
  ]),
  postgres: Object.freeze([
    'NP_TEST_POSTGRES_URL',
    'NP_INTEGRATION_POSTGRES_URL',
    'NP_RUNTIME_POSTGRES_URL',
    'NP_RUNTIME_POSTGRES_EMPTY_URL',
  ]),
});

export const E2E_ROUND_URL_PATTERN = /^NP_E2E_(MYSQL|POSTGRES)_URL_R([1-9][0-9]*)$/;

export class E2eDatabaseConfigError extends Error {
  constructor(message) {
    super(message);
    this.name = 'E2eDatabaseConfigError';
  }
}

const ENGINES = new Set(['sqlite', 'mysql', 'postgres']);
const SYSTEM_DATABASES = new Set([
  'mysql',
  'postgres',
  'template0',
  'template1',
  'information_schema',
  'performance_schema',
  'sys',
]);
const DEFAULT_PORTS = Object.freeze({ mysql: '3306', postgres: '5432' });
const LOOPBACK_HOSTS = new Set(['localhost', '127.0.0.1', '::1', '0:0:0:0:0:0:0:1']);

function normalizeIdentityHost(hostname, label) {
  let host = String(hostname).trim().toLowerCase();
  if (host.startsWith('[') && host.endsWith(']')) host = host.slice(1, -1);
  host = host.replace(/\.$/, '');
  if (host === '') {
    throw new E2eDatabaseConfigError(`${label} has no hostname for same-database isolation checking`);
  }
  return LOOPBACK_HOSTS.has(host) ? '127.0.0.1' : host;
}

function normalizeIdentityDatabaseName(databaseName, label) {
  const normalized = String(databaseName).normalize('NFC').trim().toLowerCase();
  if (normalized === '' || normalized.includes('/')) {
    throw new E2eDatabaseConfigError(`${label} has no usable database name for same-database isolation checking`);
  }
  return normalized;
}

function engineForProtocol(protocol) {
  if (protocol === 'mysql:') return 'mysql';
  if (protocol === 'postgres:' || protocol === 'postgresql:') return 'postgres';
  return null;
}

/**
 * Parse and normalize a MySQL/PostgreSQL URL into a comparison identity.
 * Credentials and query parameters are intentionally ignored; errors name the
 * variable only and never echo the URL or its credentials.
 */
function parseDatabaseIdentity(rawUrl, expectedEngine, label) {
  const text = typeof rawUrl === 'string' ? rawUrl.trim() : '';
  if (text === '') {
    throw new E2eDatabaseConfigError(`${label} is blank; cannot verify E2E database isolation`);
  }
  let parsed;
  try {
    parsed = new URL(text);
  } catch {
    throw new E2eDatabaseConfigError(`${label} is not a valid URL; refusing to continue without same-database isolation verification`);
  }
  const schemeEngine = engineForProtocol(parsed.protocol);
  if (schemeEngine === null || schemeEngine !== expectedEngine) {
    throw new E2eDatabaseConfigError(
      `${label} does not use the expected ${expectedEngine} URL protocol; refusing to continue without same-database isolation verification`,
    );
  }
  if (!parsed.hostname) {
    throw new E2eDatabaseConfigError(`${label} has no explicit hostname for same-database isolation checking`);
  }
  const rawPort = parsed.port || DEFAULT_PORTS[expectedEngine];
  const portNumber = Number(rawPort);
  if (!Number.isInteger(portNumber) || portNumber < 1 || portNumber > 65535) {
    throw new E2eDatabaseConfigError(`${label} has an invalid port for same-database isolation checking`);
  }
  let rawDatabaseName;
  try {
    rawDatabaseName = decodeURIComponent(parsed.pathname.replace(/^\/+/, '').replace(/\/+$/, ''));
  } catch {
    throw new E2eDatabaseConfigError(`${label} has an invalid database name encoding for same-database isolation checking`);
  }
  const host = normalizeIdentityHost(parsed.hostname, label);
  const databaseName = normalizeIdentityDatabaseName(rawDatabaseName, label);
  return {
    key: `${expectedEngine}|${host}|${portNumber}|${databaseName}`,
    engine: expectedEngine,
    host,
    port: String(portNumber),
    databaseName,
  };
}

function readCurrentRound(env) {
  const raw = env[E2E_CURRENT_ROUND_ENV];
  if (raw === undefined) return null;
  const text = String(raw).trim();
  if (!/^[1-9][0-9]*$/.test(text)) {
    throw new E2eDatabaseConfigError(
      `${E2E_CURRENT_ROUND_ENV} must be a positive integer when set; refusing ambiguous E2E round database selection`,
    );
  }
  return text;
}

function collectRoundTargets(env, engine) {
  const roundUrls = [];
  for (const key of Object.keys(env)) {
    const match = E2E_ROUND_URL_PATTERN.exec(key);
    if (!match || match[1].toLowerCase() !== engine) continue;
    const raw = env[key];
    if (raw === undefined || String(raw).trim() === '') continue;
    roundUrls.push({ key, identity: parseDatabaseIdentity(raw, engine, key) });
  }
  roundUrls.sort((left, right) => left.key.localeCompare(right.key));
  return roundUrls;
}

function crossDatabaseKeysFor(engine) {
  return E2E_CROSS_DB_ENV_KEYS[engine] ?? [];
}

/**
 * Core same-database isolation assertion for one external E2E target.
 * Checks the target against same-engine test/integration/runtime databases and
 * every same-engine E2E round address; also validates all round addresses are
 * mutually distinct and distinct from the non-E2E suites.
 */
function assertE2eTargetIsolation(selection, targetLabel, env, currentRound = readCurrentRound(env)) {
  const engine = selection.engine;
  if (engine !== 'mysql' && engine !== 'postgres') return null;
  const target = parseDatabaseIdentity(selection.url, engine, targetLabel);
  const currentKey = currentRound === null ? null : `NP_E2E_${engine.toUpperCase()}_URL_R${currentRound}`;

  if (currentKey !== null) {
    const currentRaw = env[currentKey];
    if (currentRaw === undefined || String(currentRaw).trim() === '') {
      throw new E2eDatabaseConfigError(
        `${E2E_CURRENT_ROUND_ENV}=${currentRound} is set but ${currentKey} is missing or blank; refusing E2E database selection`,
      );
    }
    const currentIdentity = parseDatabaseIdentity(currentRaw, engine, currentKey);
    if (currentIdentity.key !== target.key) {
      throw new E2eDatabaseConfigError(
        `${E2E_CURRENT_ROUND_ENV}=${currentRound} requires ${targetLabel} to match ${currentKey} after normalization; refusing mismatched E2E round database`,
      );
    }
  }

  for (const crossKey of crossDatabaseKeysFor(engine)) {
    const raw = env[crossKey];
    if (raw === undefined || String(raw).trim() === '') continue;
    const crossIdentity = parseDatabaseIdentity(raw, engine, crossKey);
    if (crossIdentity.key === target.key) {
      throw new E2eDatabaseConfigError(
        `${targetLabel} resolves to the same ${engine} database as ${crossKey} after normalization; ` +
          'E2E databases must be isolated from test/integration/runtime databases',
      );
    }
  }

  const roundTargets = collectRoundTargets(env, engine);
  const seenRounds = new Map();
  for (const roundTarget of roundTargets) {
    const previousKey = seenRounds.get(roundTarget.identity.key);
    if (previousKey !== undefined) {
      throw new E2eDatabaseConfigError(
        `${previousKey} and ${roundTarget.key} resolve to the same ${engine} database after normalization; ` +
          'every E2E round must use an isolated database',
      );
    }
    seenRounds.set(roundTarget.identity.key, roundTarget.key);
    if (roundTarget.identity.key === target.key && roundTarget.key !== currentKey) {
      throw new E2eDatabaseConfigError(
        `${targetLabel} resolves to the same ${engine} database as ${roundTarget.key} after normalization; ` +
          `set ${E2E_CURRENT_ROUND_ENV} to the matching round or use an independent database`,
      );
    }
    for (const crossKey of crossDatabaseKeysFor(engine)) {
      const raw = env[crossKey];
      if (raw === undefined || String(raw).trim() === '') continue;
      const crossIdentity = parseDatabaseIdentity(raw, engine, crossKey);
      if (crossIdentity.key === roundTarget.identity.key) {
        throw new E2eDatabaseConfigError(
          `${roundTarget.key} resolves to the same ${engine} database as ${crossKey} after normalization; ` +
            'every E2E round must be isolated from test/integration/runtime databases',
        );
      }
    }
  }
  return target;
}

/**
 * Public assertion for a resolved E2E database selection. SQLite selections
 * are unaffected; external selections are checked against same-engine
 * NP_TEST/NP_INTEGRATION/NP_RUNTIME addresses and the declared E2E rounds.
 */
export function assertE2eDatabaseIsolation(selection, env = process.env) {
  if (!selection || selection.mode !== 'external') return;
  assertE2eTargetIsolation(selection, 'NP_E2E_DATABASE_URL', env);
}

/**
 * verify.sh preflight: validate every declared E2E round URL before any build
 * or database work. Each round must be a disposable target, rounds must be
 * pairwise distinct, and no round may resolve to a same-engine
 * NP_TEST/NP_INTEGRATION/NP_RUNTIME database.
 */
export function assertE2eVerifyRoundIsolation(env = process.env, { engines = ['mysql', 'postgres'], rounds = 3 } = {}) {
  if (!Number.isInteger(rounds) || rounds < 1) {
    throw new E2eDatabaseConfigError('E2E round count must be a positive integer for round isolation checking');
  }
  const normalizedEngines = Array.from(new Set(engines.map((engine) => String(engine).trim().toLowerCase()))).filter(
    (engine) => engine === 'mysql' || engine === 'postgres',
  );
  for (const engine of normalizedEngines) {
    for (let round = 1; round <= rounds; round += 1) {
      const key = `NP_E2E_${engine.toUpperCase()}_URL_R${round}`;
      const raw = env[key];
      if (raw === undefined || String(raw).trim() === '') {
        throw new E2eDatabaseConfigError(
          `${key} is required when verify.sh runs external ${engine} E2E rounds; refusing before build or database work`,
        );
      }
      const synthetic = {
        NP_E2E_EXPECT_ENGINE: engine,
        NP_E2E_DATABASE_URL: String(raw).trim(),
        NP_E2E_CONFIRM_TEST_DATABASE: '1',
      };
      const selection = resolveE2eDatabaseConfig(synthetic);
      assertE2eTargetIsolation(selection, key, env, String(round));
    }
  }
}

/**
 * Resolve the E2E database selection from an environment object.
 *
 * @param {NodeJS.ProcessEnv} [env]
 * @returns {{
 *   source: 'default-sqlite' | 'explicit-sqlite' | 'explicit-external',
 *   engine: 'sqlite' | 'mysql' | 'postgres',
 *   mode: 'sqlite-temp' | 'external',
 *   url: string | null,
 *   databaseName: string,
 * }}
 */
export function resolveE2eDatabaseConfig(env = process.env) {
  const engineSet = env.NP_E2E_EXPECT_ENGINE !== undefined;
  const urlSet = env.NP_E2E_DATABASE_URL !== undefined;
  const confirmSet = env.NP_E2E_CONFIRM_TEST_DATABASE !== undefined;

  // Default to a fresh temporary SQLite DB only when all three dedicated
  // variables are absent. Explicit empty/whitespace values are NOT absent.
  if (!engineSet && !urlSet && !confirmSet) {
    return {
      source: 'default-sqlite',
      engine: 'sqlite',
      mode: 'sqlite-temp',
      url: null,
      databaseName: 'e2e.db',
    };
  }

  if (confirmSet && env.NP_E2E_CONFIRM_TEST_DATABASE !== '1') {
    throw new E2eDatabaseConfigError(
      `NP_E2E_CONFIRM_TEST_DATABASE must be exactly "1" (got ${JSON.stringify(env.NP_E2E_CONFIRM_TEST_DATABASE)}); ` +
        'unset it, or set it to 1 only for an explicit disposable MySQL/PostgreSQL E2E database',
    );
  }

  const rawUrl = urlSet ? (env.NP_E2E_DATABASE_URL ?? '') : '';
  if (urlSet && rawUrl.trim() === '') {
    throw new E2eDatabaseConfigError(
      'NP_E2E_DATABASE_URL is set but blank; unset it for SQLite or provide an explicit disposable MySQL/PostgreSQL URL ' +
        '(explicit blank values are rejected, not treated as unset)',
    );
  }

  const rawEngine = engineSet ? (env.NP_E2E_EXPECT_ENGINE ?? '') : '';
  if (engineSet && rawEngine.trim() === '') {
    throw new E2eDatabaseConfigError(
      'NP_E2E_EXPECT_ENGINE is set but blank; unset all NP_E2E_* database variables for SQLite or set an explicit ' +
        'sqlite/mysql/postgres engine (explicit blank values are rejected, not treated as unset)',
    );
  }

  if (!engineSet) {
    if (confirmSet && !urlSet) {
      throw new E2eDatabaseConfigError(
        'NP_E2E_CONFIRM_TEST_DATABASE is set without NP_E2E_EXPECT_ENGINE or NP_E2E_DATABASE_URL; ' +
          'confirmation alone is not a valid external database configuration',
      );
    }
    throw new E2eDatabaseConfigError(
      'NP_E2E_EXPECT_ENGINE is required when any E2E database variable is set; use sqlite, mysql, or postgres ' +
        '(the SQLite default applies only when all three variables are unset)',
    );
  }

  const engine = rawEngine.trim().toLowerCase();
  if (!ENGINES.has(engine)) {
    throw new E2eDatabaseConfigError(
      `NP_E2E_EXPECT_ENGINE must be one of sqlite, mysql, or postgres (got ${JSON.stringify(rawEngine)})`,
    );
  }

  if (engine === 'sqlite') {
    if (urlSet) {
      throw new E2eDatabaseConfigError(
        'NP_E2E_DATABASE_URL is not allowed when NP_E2E_EXPECT_ENGINE=sqlite; explicit SQLite always uses a fresh ' +
          'temporary database (unset NP_E2E_DATABASE_URL, or unset all three variables to use the default)',
      );
    }
    if (confirmSet) {
      throw new E2eDatabaseConfigError(
        'NP_E2E_CONFIRM_TEST_DATABASE must not be set when NP_E2E_EXPECT_ENGINE=sqlite; confirmation applies only ' +
          'to explicit external MySQL/PostgreSQL E2E databases',
      );
    }
    return {
      source: 'explicit-sqlite',
      engine: 'sqlite',
      mode: 'sqlite-temp',
      url: null,
      databaseName: 'e2e.db',
    };
  }

  if (!urlSet) {
    throw new E2eDatabaseConfigError(
      `NP_E2E_DATABASE_URL is required for NP_E2E_EXPECT_ENGINE=${engine}; refusing to fall back to SQLite or to DATABASE_URL`,
    );
  }

  let parsed;
  try {
    parsed = new URL(rawUrl.trim());
  } catch {
    throw new E2eDatabaseConfigError('NP_E2E_DATABASE_URL is not a valid URL');
  }

  if (parsed.protocol === 'file:') {
    throw new E2eDatabaseConfigError(
      'NP_E2E_DATABASE_URL must not be a file: URL; external E2E databases must be reachable MySQL/PostgreSQL servers',
    );
  }

  const expectedScheme = engine === 'mysql' ? 'mysql:' : 'postgres:';
  const allowedSchemes = engine === 'postgres' ? ['postgres:', 'postgresql:'] : [expectedScheme];
  if (!allowedSchemes.includes(parsed.protocol)) {
    throw new E2eDatabaseConfigError(
      `NP_E2E_DATABASE_URL protocol ${parsed.protocol} does not match NP_E2E_EXPECT_ENGINE=${engine} ` +
        `(expected ${allowedSchemes.join(' or ')})`,
    );
  }

  if (!parsed.hostname) {
    throw new E2eDatabaseConfigError('NP_E2E_DATABASE_URL must include an explicit hostname for the E2E database server');
  }

  let databaseName;
  try {
    databaseName = decodeURIComponent(parsed.pathname.replace(/^\/+/, ''));
  } catch {
    throw new E2eDatabaseConfigError('NP_E2E_DATABASE_URL has an invalid database name encoding');
  }
  if (databaseName === '' || databaseName.includes('/')) {
    throw new E2eDatabaseConfigError('NP_E2E_DATABASE_URL must include an explicit disposable database name in its path');
  }
  if (SYSTEM_DATABASES.has(databaseName.toLowerCase())) {
    throw new E2eDatabaseConfigError(
      `NP_E2E_DATABASE_URL database name ${JSON.stringify(databaseName)} is a system database and cannot be used for E2E`,
    );
  }
  if (!/(e2e|test)/i.test(databaseName)) {
    throw new E2eDatabaseConfigError(
      `NP_E2E_DATABASE_URL database name ${JSON.stringify(databaseName)} must include "e2e" or "test"; ` +
        'production-like databases are refused',
    );
  }

  if (!confirmSet || env.NP_E2E_CONFIRM_TEST_DATABASE !== '1') {
    throw new E2eDatabaseConfigError(
      `NP_E2E_CONFIRM_TEST_DATABASE=1 is required before using the explicit external ${engine} E2E database; ` +
        'confirmation is mandatory',
    );
  }

  const selection = {
    source: 'explicit-external',
    engine,
    mode: 'external',
    url: rawUrl.trim(),
    databaseName,
  };
  // Enforce same-database isolation before returning a usable selection.
  assertE2eDatabaseIsolation(selection, env);
  return selection;
}
