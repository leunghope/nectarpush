#!/usr/bin/env node
// Provision fresh, empty databases for scripts/verify.sh's real-database gate
// and for the three per-engine E2E rounds (DB-03 / CI-01).
//
// Inputs (never printed):
//   NP_DB_ADMIN_MYSQL_URL     admin URL, e.g. mysql://root:...@127.0.0.1:3306/mysql?tls=false
//   NP_DB_ADMIN_POSTGRES_URL  admin URL, e.g. postgresql://postgres:...@127.0.0.1:5432/postgres?sslmode=disable
// Fallback: NP_INTEGRATION_MYSQL_URL / NP_INTEGRATION_POSTGRES_URL (same credentials;
// the database path in the URL is ignored and replaced).
//
// The admin account needs DROP/CREATE DATABASE (MySQL: DROP/CREATE USER and
// GRANT; PostgreSQL: DROP/CREATE ROLE and CREATE DATABASE) on the target server.
// Databases are dropped and recreated on every invocation; only names with the
// fixed prefix below are touched. The three E2E round databases per engine
// (6 total) each get their own randomly-named-in-prefix login and a fresh random
// password, scoped to that database only, so per-round credentials are
// independent. The four harness databases behind NP_INTEGRATION_* / NP_TEST_*
// reuse the existing provisioning admin identity because the Go real-DB tests
// create and drop fresh isolated databases inside them; granting equivalent
// privileges to per-database fixture logins would require new authorization and
// is intentionally not done. The generated env file contains test-only
// credentials and is written atomically with mode 0600. Passwords and
// connection strings are never printed. An optional --identity-out file records
// non-secret identity fingerprints for evidence, including which URLs use
// dedicated logins and which are harness-admin URLs.
import { spawnSync } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { chmodSync, mkdirSync, renameSync, writeFileSync, existsSync } from 'node:fs';
import { dirname, resolve } from 'node:path';

function parseArgs(argv) {
  const out = { envOut: '', identityOut: '', e2eRounds: 3, engines: ['mysql', 'postgres'], prefix: 'np_verify' };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === '--env-out') out.envOut = argv[++i] ?? '';
    else if (arg === '--identity-out') out.identityOut = argv[++i] ?? '';
    else if (arg === '--e2e-rounds') out.e2eRounds = Number(argv[++i]);
    else if (arg === '--engines') out.engines = String(argv[++i] ?? '').split(',').map((s) => s.trim()).filter(Boolean);
    else if (arg === '--prefix') out.prefix = argv[++i] ?? '';
    else if (arg === '-h' || arg === '--help') {
      console.log('usage: verify-db-fixture.mjs --env-out <file> [--identity-out <file>] [--e2e-rounds 3] [--engines mysql,postgres] [--prefix np_verify]');
      process.exit(0);
    } else {
      console.error(`[db-fixture] unknown argument: ${arg}`);
      process.exit(2);
    }
  }
  if (!out.envOut) {
    console.error('[db-fixture] --env-out is required');
    process.exit(2);
  }
  if (!Number.isInteger(out.e2eRounds) || out.e2eRounds < 1 || out.e2eRounds > 9) {
    console.error('[db-fixture] --e2e-rounds must be 1..9');
    process.exit(2);
  }
  if (!/^[a-z][a-z0-9_]{1,16}$/.test(out.prefix)) {
    console.error('[db-fixture] --prefix must match ^[a-z][a-z0-9_]{1,16}$');
    process.exit(2);
  }
  if (!out.engines.length || out.engines.some((e) => !['mysql', 'postgres'].includes(e))) {
    console.error('[db-fixture] --engines must be a subset of mysql,postgres');
    process.exit(2);
  }
  return out;
}

const args = parseArgs(process.argv.slice(2));
const allowRemote = process.env.NP_FIXTURE_ALLOW_REMOTE === '1';
const loopback = new Set(['127.0.0.1', 'localhost', '::1', '[::1]']);
const shellQuote = (value) => `'${String(value).replace(/'/g, `'\\''`)}'`;
const identOk = (name) => /^[a-z][a-z0-9_]*$/.test(name) && Buffer.byteLength(name) <= 64;

function fail(message) {
  console.error(`[db-fixture] FAIL: ${message}`);
  process.exit(1);
}

function parseAdminUrl(raw, engine) {
  let url;
  try {
    url = new URL(raw);
  } catch {
    fail(`${engine} admin URL is not a valid URL`);
  }
  const allowed = engine === 'mysql' ? ['mysql:'] : ['postgres:', 'postgresql:'];
  if (!allowed.includes(url.protocol)) fail(`${engine} admin URL must use ${allowed.join('/')} protocol`);
  if (!url.username) fail(`${engine} admin URL has no username`);
  if (!url.hostname) fail(`${engine} admin URL has no host`);
  if (!loopback.has(url.hostname) && !allowRemote) {
    fail(`${engine} admin URL is not loopback (${url.hostname}); refusing destructive fixture unless NP_FIXTURE_ALLOW_REMOTE=1`);
  }
  return url;
}

function withDatabase(url, name) {
  const copy = new URL(url.toString());
  copy.pathname = `/${name}`;
  return copy.toString();
}

function withCredentials(url, credential) {
  const copy = new URL(url.toString());
  copy.username = credential.user;
  copy.password = credential.password;
  return copy.toString();
}

function sha256Hex(value) {
  return createHash('sha256').update(value).digest('hex');
}

function runClient(bin, args, env, label) {
  const result = spawnSync(bin, args, { env, encoding: 'utf8', maxBuffer: 16 * 1024 * 1024 });
  if (result.error) fail(`${label}: cannot run ${bin}: ${result.error.message}`);
  if (result.status !== 0) {
    const detail = `${result.stderr ?? ''}${result.stdout ?? ''}`.trim().split('\n').slice(-4).join(' | ');
    fail(`${label}: ${bin} exited ${result.status}: ${detail.replace(/\/\/[^@/\s]+@/g, '//<redacted>@')}`);
  }
  return (result.stdout ?? '').trim();
}

function mysqlExec(adminUrl, sql, database) {
  const bin = process.env.NP_MYSQL_BIN || 'mysql';
  const env = { ...process.env, MYSQL_PWD: decodeURIComponent(adminUrl.password) };
  const target = withDatabase(adminUrl, database);
  const parsed = new URL(target);
  const args = [
    '--protocol=TCP',
    '--host', parsed.hostname.replace(/^\[|\]$/g, ''),
    '--port', parsed.port || '3306',
    '--user', decodeURIComponent(parsed.username),
    '--batch',
    '--skip-column-names',
    '--default-character-set=utf8mb4',
    '-e', sql,
  ];
  return runClient(bin, args, env, 'mysql admin');
}

function postgresExec(adminUrl, sql, database) {
  const bin = process.env.NP_PG_PSQL || 'psql';
  const target = new URL(withDatabase(adminUrl, database));
  const password = decodeURIComponent(target.password);
  target.password = '';
  const env = { ...process.env, PGPASSWORD: password, PGCONNECT_TIMEOUT: '10' };
  const args = ['--no-psqlrc', '--set=ON_ERROR_STOP=1', '--tuples-only', '--no-align', '--dbname', target.toString(), '--command', sql];
  return runClient(bin, args, env, 'postgres admin');
}

const mysqlAdminRaw = process.env.NP_DB_ADMIN_MYSQL_URL || process.env.NP_INTEGRATION_MYSQL_URL || '';
const postgresAdminRaw = process.env.NP_DB_ADMIN_POSTGRES_URL || process.env.NP_INTEGRATION_POSTGRES_URL || '';
const wantMysql = args.engines.includes('mysql');
const wantPostgres = args.engines.includes('postgres');
if (wantMysql && !mysqlAdminRaw) fail('NP_DB_ADMIN_MYSQL_URL (or NP_INTEGRATION_MYSQL_URL) is required for the mysql fixture');
if (wantPostgres && !postgresAdminRaw) fail('NP_DB_ADMIN_POSTGRES_URL (or NP_INTEGRATION_POSTGRES_URL) is required for the postgres fixture');

const mysqlAdmin = wantMysql ? parseAdminUrl(mysqlAdminRaw, 'mysql') : null;
const postgresAdmin = wantPostgres ? parseAdminUrl(postgresAdminRaw, 'postgres') : null;

const names = [];
const addName = (name) => {
  if (!identOk(name)) fail(`unsafe generated database name: ${name}`);
  names.push(name);
  return name;
};

function accountForDatabase(dbName) {
  const prefix = `${args.prefix}_`;
  if (!dbName.startsWith(prefix)) fail(`database name does not match the fixture prefix: ${dbName}`);
  const rest = dbName.slice(prefix.length);
  let short;
  if (rest === 'integration_mysql') short = 'int_m';
  else if (rest === 'test_mysql') short = 'test_m';
  else if (rest === 'integration_pg') short = 'int_p';
  else if (rest === 'test_pg') short = 'test_p';
  else if (/^e2e_mysql_r[1-9][0-9]*$/.test(rest)) short = rest.replace('e2e_mysql', 'e2e_m');
  else if (/^e2e_pg_r[1-9][0-9]*$/.test(rest)) short = rest.replace('e2e_pg', 'e2e_p');
  else fail(`internal error: no fixture account mapping for ${dbName}`);
  const user = `${args.prefix}_${short}`;
  if (!identOk(user) || Buffer.byteLength(user) > 32) fail(`unsafe generated fixture account for ${dbName}`);
  return user;
}

if (wantMysql) {
  addName(`${args.prefix}_integration_mysql`);
  addName(`${args.prefix}_test_mysql`);
  for (let round = 1; round <= args.e2eRounds; round += 1) addName(`${args.prefix}_e2e_mysql_r${round}`);
}
if (wantPostgres) {
  addName(`${args.prefix}_integration_pg`);
  addName(`${args.prefix}_test_pg`);
  for (let round = 1; round <= args.e2eRounds; round += 1) addName(`${args.prefix}_e2e_pg_r${round}`);
}
if (new Set(names).size !== names.length) fail('internal error: duplicate generated database names');

const harnessNames = names.filter((name) => !/_e2e_/.test(name));
const e2eNames = names.filter((name) => /_e2e_/.test(name));

// One independent login and random password per E2E round database. The
// account name is deterministic for a fixture prefix (only lowercase ASCII),
// while the credential secret is freshly generated on every invocation.
// Passwords are hex-only to avoid URL/SQL quoting surprises and are never
// printed. The four harness databases (NP_INTEGRATION_* / NP_TEST_*) keep the
// existing provisioning admin identity because Go's real-DB tests create and
// drop isolated np2_* databases through those URLs; least-privilege per-database
// logins there would require new administrative authorization, which this
// fixture intentionally does not grant.
const credentials = new Map();
const accountFingerprints = new Set();
const credentialFingerprints = new Set();
for (const name of e2eNames) {
  const user = accountForDatabase(name);
  const password = randomBytes(24).toString('hex');
  const credential = {
    user,
    password,
    accountFingerprint: sha256Hex(`account\n${user}`),
    credentialFingerprint: sha256Hex(`credential\n${user}\n${password}`),
  };
  if (accountFingerprints.has(credential.accountFingerprint)) fail('internal error: duplicate fixture account');
  if (credentialFingerprints.has(credential.credentialFingerprint)) fail('internal error: duplicate fixture credential');
  accountFingerprints.add(credential.accountFingerprint);
  credentialFingerprints.add(credential.credentialFingerprint);
  credentials.set(name, credential);
}
const adminCredentials = {};
for (const [engine, admin] of [['mysql', mysqlAdmin], ['postgres', postgresAdmin]]) {
  if (!admin) continue;
  const user = decodeURIComponent(admin.username);
  const password = decodeURIComponent(admin.password);
  if (!user) fail(`internal error: ${engine} admin URL has no username`);
  adminCredentials[engine] = {
    user,
    password,
    accountFingerprint: sha256Hex(`account\n${user}`),
    credentialFingerprint: sha256Hex(`credential\n${user}\n${password}`),
  };
}
const pgIdent = (value) => `"${String(value).replace(/"/g, '""')}"`;

const versions = {};
if (wantMysql) {
  versions.mysql = mysqlExec(mysqlAdmin, 'SELECT VERSION()', 'mysql');
  for (const name of names.filter((n) => n.includes('_mysql'))) {
    if (harnessNames.includes(name)) {
      // Harness database: keep the existing provisioning admin identity used by
      // the Go real-DB tests; remove any stale dedicated account left by an
      // earlier fixture layout for this exact generated name.
      const stale = accountForDatabase(name);
      const sql = [
        `DROP DATABASE IF EXISTS \`${name}\``,
        `DROP USER IF EXISTS '${stale}'@'127.0.0.1'`,
        `DROP USER IF EXISTS '${stale}'@'localhost'`,
        `CREATE DATABASE \`${name}\` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci`,
      ].join('; ');
      mysqlExec(mysqlAdmin, sql, 'mysql');
      continue;
    }
    const credential = credentials.get(name);
    const sql = [
      `DROP DATABASE IF EXISTS \`${name}\``,
      `DROP USER IF EXISTS '${credential.user}'@'127.0.0.1'`,
      `DROP USER IF EXISTS '${credential.user}'@'localhost'`,
      `CREATE DATABASE \`${name}\` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci`,
      `CREATE USER '${credential.user}'@'127.0.0.1' IDENTIFIED BY '${credential.password}'`,
      `CREATE USER '${credential.user}'@'localhost' IDENTIFIED BY '${credential.password}'`,
      `GRANT ALL PRIVILEGES ON \`${name}\`.* TO '${credential.user}'@'127.0.0.1'`,
      `GRANT ALL PRIVILEGES ON \`${name}\`.* TO '${credential.user}'@'localhost'`,
    ].join('; ');
    mysqlExec(mysqlAdmin, sql, 'mysql');
  }
}
if (wantPostgres) {
  versions.postgres = postgresExec(postgresAdmin, 'SHOW server_version', 'postgres');
  for (const name of names.filter((n) => n.includes('_pg'))) {
    if (harnessNames.includes(name)) {
      // Harness database: keep the existing provisioning admin identity used by
      // the Go real-DB tests; remove any stale dedicated role left by an
      // earlier fixture layout for this exact generated name.
      const stale = accountForDatabase(name);
      const adminRole = adminCredentials.postgres.user;
      postgresExec(postgresAdmin, `DROP DATABASE IF EXISTS ${pgIdent(name)} WITH (FORCE)`, 'postgres');
      postgresExec(postgresAdmin, `DROP ROLE IF EXISTS ${pgIdent(stale)}`, 'postgres');
      postgresExec(postgresAdmin, `CREATE DATABASE ${pgIdent(name)} ENCODING 'UTF8' TEMPLATE template0 OWNER ${pgIdent(adminRole)}`, 'postgres');
      postgresExec(postgresAdmin, `REVOKE CONNECT ON DATABASE ${pgIdent(name)} FROM PUBLIC`, 'postgres');
      postgresExec(postgresAdmin, `GRANT CONNECT ON DATABASE ${pgIdent(name)} TO ${pgIdent(adminRole)}`, 'postgres');
      continue;
    }
    const credential = credentials.get(name);
    postgresExec(postgresAdmin, `DROP DATABASE IF EXISTS "${name}" WITH (FORCE)`, 'postgres');
    postgresExec(postgresAdmin, `DROP ROLE IF EXISTS "${credential.user}"`, 'postgres');
    postgresExec(postgresAdmin, `CREATE ROLE "${credential.user}" LOGIN PASSWORD '${credential.password}'`, 'postgres');
    postgresExec(postgresAdmin, `CREATE DATABASE "${name}" ENCODING 'UTF8' TEMPLATE template0 OWNER "${credential.user}"`, 'postgres');
    postgresExec(postgresAdmin, `REVOKE CONNECT ON DATABASE "${name}" FROM PUBLIC`, 'postgres');
    postgresExec(postgresAdmin, `GRANT CONNECT ON DATABASE "${name}" TO "${credential.user}"`, 'postgres');
  }
}

// Verify the four main fixtures are genuinely empty before publishing URLs.
if (wantMysql) {
  for (const name of [`${args.prefix}_integration_mysql`, `${args.prefix}_test_mysql`]) {
    const count = mysqlExec(mysqlAdmin, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='${name}'`, 'mysql');
    if (count !== '0') fail(`fresh mysql database ${name} is not empty (tables=${count})`);
  }
}
if (wantPostgres) {
  for (const name of [`${args.prefix}_integration_pg`, `${args.prefix}_test_pg`]) {
    const count = postgresExec(postgresAdmin, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='public'`, name);
    if (count !== '0') fail(`fresh postgres database ${name} is not empty (public tables=${count})`);
  }
}

const lines = [
  '# Generated by scripts/verify-db-fixture.sh. Contains test-only credentials; mode 0600.',
  `# provisioned_at=${new Date().toISOString()}`,
  '# Re-run scripts/verify-db-fixture.sh to obtain a new set of empty databases.',
];
const exportsMap = {};
if (wantMysql) {
  const intUrl = withDatabase(mysqlAdmin, `${args.prefix}_integration_mysql`);
  const testUrl = withDatabase(mysqlAdmin, `${args.prefix}_test_mysql`);
  lines.push(`export NP_INTEGRATION_MYSQL_URL=${shellQuote(intUrl)}`);
  lines.push(`export NP_TEST_MYSQL_URL=${shellQuote(testUrl)}`);
  exportsMap.NP_INTEGRATION_MYSQL_URL = intUrl;
  exportsMap.NP_TEST_MYSQL_URL = testUrl;
  for (let round = 1; round <= args.e2eRounds; round += 1) {
    const key = `NP_E2E_MYSQL_URL_R${round}`;
    const value = withCredentials(withDatabase(mysqlAdmin, `${args.prefix}_e2e_mysql_r${round}`), credentials.get(`${args.prefix}_e2e_mysql_r${round}`));
    lines.push(`export ${key}=${shellQuote(value)}`);
    exportsMap[key] = value;
  }
}
if (wantPostgres) {
  const intUrl = withDatabase(postgresAdmin, `${args.prefix}_integration_pg`);
  const testUrl = withDatabase(postgresAdmin, `${args.prefix}_test_pg`);
  lines.push(`export NP_INTEGRATION_POSTGRES_URL=${shellQuote(intUrl)}`);
  lines.push(`export NP_TEST_POSTGRES_URL=${shellQuote(testUrl)}`);
  exportsMap.NP_INTEGRATION_POSTGRES_URL = intUrl;
  exportsMap.NP_TEST_POSTGRES_URL = testUrl;
  for (let round = 1; round <= args.e2eRounds; round += 1) {
    const key = `NP_E2E_POSTGRES_URL_R${round}`;
    const value = withCredentials(withDatabase(postgresAdmin, `${args.prefix}_e2e_pg_r${round}`), credentials.get(`${args.prefix}_e2e_pg_r${round}`));
    lines.push(`export ${key}=${shellQuote(value)}`);
    exportsMap[key] = value;
  }
}

const outPath = resolve(args.envOut);
mkdirSync(dirname(outPath), { recursive: true });
const tmpPath = `${outPath}.tmp-${process.pid}`;
writeFileSync(tmpPath, `${lines.join('\n')}\n`, { encoding: 'utf8', mode: 0o600 });
chmodSync(tmpPath, 0o600);
if (existsSync(outPath)) {
  try { chmodSync(outPath, 0o600); } catch { /* rename below replaces it */ }
}
renameSync(tmpPath, outPath);
chmodSync(outPath, 0o600);

// Smoke-check every generated login against its own database before declaring
// the fixture ready. The check uses the generated URL through the client, so
// it exercises the same password/host/port form the application will use.
function checkMysqlUrl(url, database, label) {
  const bin = process.env.NP_MYSQL_BIN || 'mysql';
  const parsed = new URL(url);
  const env = { ...process.env, MYSQL_PWD: decodeURIComponent(parsed.password) };
  const args = [
    '--protocol=TCP',
    '--host', parsed.hostname.replace(/^\[|\]$/g, ''),
    '--port', parsed.port || '3306',
    '--user', decodeURIComponent(parsed.username),
    '--batch',
    '--skip-column-names',
    '--default-character-set=utf8mb4',
    database,
    '-e', 'SELECT 1',
  ];
  const output = runClient(bin, args, env, label);
  if (output !== '1') fail(`${label}: credential smoke check did not return 1`);
}

function checkPostgresUrl(url, database, label) {
  const bin = process.env.NP_PG_PSQL || 'psql';
  const parsed = new URL(url);
  const password = decodeURIComponent(parsed.password);
  parsed.password = '';
  const target = new URL(parsed.toString());
  target.pathname = `/${database}`;
  const env = { ...process.env, PGPASSWORD: password, PGCONNECT_TIMEOUT: '10' };
  const args = ['--no-psqlrc', '--set=ON_ERROR_STOP=1', '--tuples-only', '--no-align', '--dbname', target.toString(), '--command', 'SELECT 1'];
  const output = runClient(bin, args, env, label);
  if (output !== '1') fail(`${label}: credential smoke check did not return 1`);
}

if (wantMysql) {
  for (const key of ['NP_INTEGRATION_MYSQL_URL', 'NP_TEST_MYSQL_URL', ...Array.from({ length: args.e2eRounds }, (_, i) => `NP_E2E_MYSQL_URL_R${i + 1}`)]) {
    const dbName = new URL(exportsMap[key]).pathname.slice(1);
    checkMysqlUrl(exportsMap[key], dbName, `mysql credential smoke check ${key}`);
  }
}
if (wantPostgres) {
  for (const key of ['NP_INTEGRATION_POSTGRES_URL', 'NP_TEST_POSTGRES_URL', ...Array.from({ length: args.e2eRounds }, (_, i) => `NP_E2E_POSTGRES_URL_R${i + 1}`)]) {
    const dbName = new URL(exportsMap[key]).pathname.slice(1);
    checkPostgresUrl(exportsMap[key], dbName, `postgres credential smoke check ${key}`);
  }
}

const identities = {};
const allAccountFingerprints = new Set();
const allCredentialFingerprints = new Set();
const e2eAccountFingerprints = new Set();
const e2eCredentialFingerprints = new Set();
const harnessAccountFingerprints = new Set();
const harnessCredentialFingerprints = new Set();
for (const [key, raw] of Object.entries(exportsMap)) {
  const parsed = new URL(raw);
  const database = parsed.pathname.slice(1);
  const engine = parsed.protocol === 'mysql:' ? 'mysql' : 'postgres';
  const isE2E = e2eNames.includes(database);
  const credential = isE2E ? credentials.get(database) : adminCredentials[engine];
  if (!credential) fail(`internal error: no credential metadata for ${key}`);
  const mode = isE2E ? 'dedicated-e2e-round' : 'harness-admin';
  allAccountFingerprints.add(credential.accountFingerprint);
  allCredentialFingerprints.add(credential.credentialFingerprint);
  if (isE2E) {
    e2eAccountFingerprints.add(credential.accountFingerprint);
    e2eCredentialFingerprints.add(credential.credentialFingerprint);
  } else {
    harnessAccountFingerprints.add(credential.accountFingerprint);
    harnessCredentialFingerprints.add(credential.credentialFingerprint);
  }
  identities[key] = {
    engine,
    database,
    credentialMode: mode,
    dedicatedLogin: isE2E,
    accountFingerprint: credential.accountFingerprint,
    credentialFingerprint: credential.credentialFingerprint,
    grantScope: isE2E
      ? (engine === 'mysql' ? `ALL PRIVILEGES ON \`${database}\`.* only` : `OWNER of "${database}" only; CONNECT revoked from PUBLIC`)
      : 'existing provisioning admin identity shared by the fixture harness; Go real-DB tests create/drop isolated np2_* databases inside this URL; no new grants were issued',
  };
}
const identitySummary = {
  generatedAt: new Date().toISOString(),
  prefix: args.prefix,
  engines: args.engines,
  e2eRounds: args.e2eRounds,
  adminVersions: versions,
  databases: names,
  e2eDatabases: e2eNames,
  harnessDatabases: harnessNames,
  identities,
  uniqueAccountFingerprints: allAccountFingerprints.size,
  uniqueCredentialFingerprints: allCredentialFingerprints.size,
  e2eRoundUniqueAccountFingerprints: e2eAccountFingerprints.size,
  e2eRoundUniqueCredentialFingerprints: e2eCredentialFingerprints.size,
  harnessAdminUniqueAccountFingerprints: harnessAccountFingerprints.size,
  harnessAdminUniqueCredentialFingerprints: harnessCredentialFingerprints.size,
  allDatabasesDedicatedLogins: false,
  credentialSmokeChecks: Object.keys(identities).length,
  secretHandling: 'plaintext test credentials exist only in the mode-0600 env file; this identity file contains hashes only',
  note: 'E2E round databases (R1..RN per engine) each have a dedicated login and fresh random 24-byte password scoped to that database only. NP_INTEGRATION_* and NP_TEST_* harness databases reuse the existing provisioning admin identity because Go real-DB tests create/drop fresh isolated databases inside them; granting equivalent privileges to per-database harness logins would be new authorization and is not done. No existing account privileges were widened. Only fingerprint hashes are recorded here.',
};
if (args.identityOut) {
  const identityPath = resolve(args.identityOut);
  mkdirSync(dirname(identityPath), { recursive: true });
  const identityTmp = `${identityPath}.tmp-${process.pid}`;
  writeFileSync(identityTmp, `${JSON.stringify(identitySummary, null, 2)}\n`, { encoding: 'utf8', mode: 0o600 });
  chmodSync(identityTmp, 0o600);
  renameSync(identityTmp, identityPath);
  chmodSync(identityPath, 0o600);
}

const summary = {
  envOut: outPath,
  identityOut: args.identityOut ? resolve(args.identityOut) : '',
  passwordHidden: true,
  adminVersions: versions,
  databases: names,
  mainFixtures: {
    ...(wantMysql ? { NP_INTEGRATION_MYSQL_URL: 'created-empty', NP_TEST_MYSQL_URL: 'created-empty' } : {}),
    ...(wantPostgres ? { NP_INTEGRATION_POSTGRES_URL: 'created-empty', NP_TEST_POSTGRES_URL: 'created-empty' } : {}),
  },
  e2eRounds: args.e2eRounds,
  e2eVariables: Object.keys(exportsMap).filter((k) => k.startsWith('NP_E2E_')),
  e2eDedicatedCredentialIdentities: e2eCredentialFingerprints.size,
  uniqueCredentialIdentities: e2eCredentialFingerprints.size,
  harnessAdminIdentityCount: harnessAccountFingerprints.size,
  allDatabasesDedicatedLogins: false,
  note: 'E2E round databases have dedicated logins; NP_INTEGRATION_*/NP_TEST_* harness databases reuse the existing provisioning admin identity (no new privileges). NP_RUNTIME_* and NP_TLS_* URLs are provisioned separately by scripts/test-db-tls.sh --runtime --env-out (low-privilege runtime accounts and TLS fixtures).',
};
console.log(`[db-fixture] ${wantMysql ? `mysql=${versions.mysql}` : 'mysql=off'} ${wantPostgres ? `postgres=${versions.postgres}` : 'postgres=off'}`);
console.log(`[db-fixture] created ${names.length} empty databases (${names.join(', ')})`);
console.log(`[db-fixture] E2E round dedicated logins: ${e2eCredentialFingerprints.size} unique accounts/credentials (${e2eNames.length} E2E databases); harness databases (${harnessNames.length}) reuse the existing provisioning admin identity (no new privileges)`);
console.log(`[db-fixture] credential smoke checks passed for ${Object.keys(identities).length} URLs`);
console.log(`[db-fixture] env file: ${outPath} (mode 0600, credentials not printed)`);
if (args.identityOut) console.log(`[db-fixture] identity fingerprint file: ${resolve(args.identityOut)} (hashes only)`);
console.log(`[db-fixture] exported variables: ${Object.keys(exportsMap).join(', ')}`);
