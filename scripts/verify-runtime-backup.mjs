#!/usr/bin/env node
// Independent verifier for R-04.2: runtime-account logical backup + restore
// into brand-new empty databases, with per-table count/digest reconciliation.
// Invoked by scripts/verify-runtime-backup.sh (argument and env-file contract
// lives there). No third-party dependencies; Node >= 20 built-ins only.

import { spawnSync } from 'node:child_process';
import { createHash, randomBytes, randomInt } from 'node:crypto';
import {
  appendFileSync, existsSync, lstatSync, mkdirSync, readFileSync, renameSync,
  statSync, symlinkSync, writeFileSync,
} from 'node:fs';
import { dirname, join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { gunzipSync } from 'node:zlib';

const ROOT_DIR = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const LOOPBACK = new Set(['127.0.0.1', 'localhost', '::1']);
const LEDGER_TABLE = '_nectarpush_migrations';
const BACKUP_FORMAT = 'nectarpush-logical-backup';
const SEED_BASE_NOTE = 'synthetic seed rows inserted via runtime DML before the pre-backup snapshot';

// Frozen backup contract: table order, columns (name, kind), nullable columns.
// Must stay in lockstep with apps/api-go/internal/dbbackup/contract.go.
const TABLES = [
  { name: 'User', cols: [
    ['id', 'integer'], ['username', 'text'], ['displayName', 'text'], ['passwordHash', 'text'],
    ['role', 'text'], ['status', 'text'], ['email', 'text'], ['defaultChannel', 'text'],
    ['accessToken', 'text'], ['mustChangePassword', 'boolean'], ['allowSendEmailToOthers', 'boolean'],
    ['allowSaveMessage', 'boolean'], ['sessionsRevokedAt', 'timestamp'], ['deletedAt', 'timestamp'],
    ['createdAt', 'timestamp'],
  ], nullable: new Set(['passwordHash', 'email', 'defaultChannel', 'accessToken', 'sessionsRevokedAt', 'deletedAt']) },
  { name: 'Channel', cols: [
    ['id', 'integer'], ['ownerId', 'integer'], ['name', 'text'], ['type', 'text'],
    ['description', 'text'], ['enabled', 'boolean'], ['config', 'text'], ['accessToken', 'text'],
    ['createdAt', 'timestamp'],
  ], nullable: new Set(['description', 'accessToken']) },
  { name: 'Option', cols: [
    ['key', 'text'], ['value', 'text'],
  ], nullable: new Set() },
  { name: 'Webhook', cols: [
    ['id', 'integer'], ['ownerId', 'integer'], ['name', 'text'], ['link', 'text'],
    ['targetChannel', 'text'], ['enabled', 'boolean'], ['extractRule', 'text'],
    ['constructRule', 'text'], ['createdAt', 'timestamp'],
  ], nullable: new Set() },
  { name: 'EmailCode', cols: [
    ['id', 'integer'], ['email', 'text'], ['code', 'text'], ['purpose', 'text'],
    ['token', 'text'], ['used', 'boolean'], ['expiresAt', 'timestamp'], ['createdAt', 'timestamp'],
  ], nullable: new Set(['token']) },
  { name: 'OAuthBinding', cols: [
    ['id', 'integer'], ['userId', 'integer'], ['provider', 'text'], ['oauthId', 'text'],
    ['createdAt', 'timestamp'],
  ], nullable: new Set() },
  { name: 'Message', cols: [
    ['id', 'integer'], ['ownerId', 'integer'], ['uuid', 'text'], ['title', 'text'],
    ['description', 'text'], ['content', 'text'], ['url', 'text'], ['channelName', 'text'],
    ['channelType', 'text'], ['to', 'text'], ['renderMode', 'text'], ['status', 'text'],
    ['channelId', 'integer'], ['createdAt', 'timestamp'],
  ], nullable: new Set(['title', 'description', 'content', 'url', 'to', 'channelId']) },
  { name: 'MessageDelivery', cols: [
    ['id', 'integer'], ['messageId', 'integer'], ['channelId', 'integer'], ['channelName', 'text'],
    ['status', 'text'], ['latencyMs', 'integer'], ['error', 'text'], ['createdAt', 'timestamp'],
  ], nullable: new Set(['channelId', 'latencyMs', 'error']) },
];
const TABLE_NAMES = TABLES.map((t) => t.name);
const EXPECTED_INVENTORY = [...TABLE_NAMES, LEDGER_TABLE].sort();

let MYSQL_BIN = 'mysql';
let PSQL_BIN = 'psql';
let logPath = null;

// ---------------------------------------------------------------- redaction

class Redactor {
  constructor() { this.secrets = []; }
  add(value) {
    if (typeof value !== 'string' || value.length < 3) return;
    if (!this.secrets.includes(value)) this.secrets.push(value);
    this.secrets.sort((a, b) => b.length - a.length);
  }
  redact(text) {
    let out = String(text ?? '');
    for (const secret of this.secrets) out = out.split(secret).join('[redacted]');
    // Belt and braces: strip any userinfo password in URL-shaped text.
    out = out.replace(/([a-z][a-z0-9+.-]*:\/\/[^/\s:@]+):[^@\s/]*@/gi, '$1:***@');
    return out;
  }
}
const REDACT = new Redactor();

function sanitizeText(value, max = 4000) {
  let out = REDACT.redact(String(value ?? ''));
  if (out.length > max) out = `${out.slice(0, max)}\n…[truncated ${out.length - max} chars]`;
  return out;
}

function firstLine(value) {
  const line = String(value ?? '').split(/\r?\n/).map((s) => s.trim()).find((s) => s.length > 0);
  return line ? line.slice(0, 400) : '';
}

function sha256Hex(data) {
  return createHash('sha256').update(data).digest('hex');
}

function log(message) {
  const line = `[${new Date().toISOString()}] ${REDACT.redact(String(message))}\n`;
  if (logPath) {
    try { appendFileSync(logPath, line); } catch { /* console remains best effort */ }
  }
  process.stdout.write(line);
}

// ------------------------------------------------------------- child procs

const SAFE_ENV_KEYS = ['PATH', 'HOME', 'TMPDIR', 'LANG', 'LC_ALL', 'LC_CTYPE', 'TZ', 'USER', 'LOGNAME'];

function baseEnv() {
  const out = {};
  for (const key of SAFE_ENV_KEYS) {
    if (typeof process.env[key] === 'string') out[key] = process.env[key];
  }
  return out;
}

function buildEnv() {
  const out = { ...process.env };
  for (const key of Object.keys(out)) {
    if (key.startsWith('NP_') || key === 'MYSQL_PWD' || key === 'PGPASSWORD' || key === 'PGOPTIONS'
      || key === 'DATABASE_URL' || key === 'SESSION_SECRET' || key === 'ENCRYPTION_KEY') {
      delete out[key];
    }
  }
  // A stale host GOROOT (seen here: GOROOT=1.25.6 while `go` on PATH is
  // 1.27.4) makes compile/version mismatch. Let the chosen go binary resolve
  // its own GOROOT, and keep the build cache out of sandbox-readonly homes.
  delete out.GOROOT;
  if (!out.GOCACHE) out.GOCACHE = '/tmp/np-go-build-cache';
  if (!out.GOTMPDIR) out.GOTMPDIR = '/tmp';
  return out;
}

function spawnRaw(bin, args, { env, cwd, timeout = 120000 } = {}) {
  const res = spawnSync(bin, args, {
    env: env ?? baseEnv(),
    cwd,
    encoding: 'utf8',
    maxBuffer: 64 * 1024 * 1024,
    timeout,
  });
  if (res.error) throw new Error(`${bin} could not be executed (${res.error.code || 'spawn error'})`);
  return { status: res.status, signal: res.signal ?? null, stdout: res.stdout ?? '', stderr: res.stderr ?? '' };
}

// --------------------------------------------------------------- arguments

function parseArgs(argv) {
  const opts = {
    fixtureEnv: '/tmp/np2-final-v7/fixture.env',
    tlsEnv: '/tmp/np2-final-v7/tls/tls.env',
    outRoot: '/tmp/np2-final-v7/runtime-backup',
    mysqlBin: null,
    psqlBin: null,
    npBin: null,
    skipBuild: false,
    requireEmptySource: false,
  };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    const next = () => {
      if (i + 1 >= argv.length) throw new Error(`missing value for ${arg}`);
      i += 1;
      return argv[i];
    };
    if (arg === '--fixture-env') opts.fixtureEnv = next();
    else if (arg.startsWith('--fixture-env=')) opts.fixtureEnv = arg.slice('--fixture-env='.length);
    else if (arg === '--tls-env') opts.tlsEnv = next();
    else if (arg.startsWith('--tls-env=')) opts.tlsEnv = arg.slice('--tls-env='.length);
    else if (arg === '--out-root') opts.outRoot = next();
    else if (arg.startsWith('--out-root=')) opts.outRoot = arg.slice('--out-root='.length);
    else if (arg === '--mysql-bin') opts.mysqlBin = next();
    else if (arg === '--psql-bin') opts.psqlBin = next();
    else if (arg === '--np-bin') opts.npBin = next();
    else if (arg === '--skip-build') opts.skipBuild = true;
    else if (arg === '--require-empty-source') opts.requireEmptySource = true;
    else if (arg === '-h' || arg === '--help') {
      process.stdout.write('Usage: bash scripts/verify-runtime-backup.sh [options]  (see --help)\n');
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  return opts;
}

// ------------------------------------------------------------------- URLs

function parseUrl(raw, engine, label) {
  let url;
  try { url = new URL(raw); } catch { throw new Error(`${label}: invalid database URL`); }
  const allowed = engine === 'mysql' ? ['mysql:'] : ['postgres:', 'postgresql:'];
  if (!allowed.includes(url.protocol)) {
    throw new Error(`${label}: unexpected URL protocol ${url.protocol} for ${engine}`);
  }
  if (!url.username) throw new Error(`${label}: database URL has no username`);
  const host = url.hostname.replace(/^\[|\]$/g, '');
  if (!LOOPBACK.has(host)) throw new Error(`${label}: non-loopback host refused (${host})`);
  const database = decodeURIComponent(url.pathname.replace(/^\//, ''));
  if (!database) throw new Error(`${label}: database URL has no database name`);
  REDACT.add(raw);
  REDACT.add(url.password);
  try { REDACT.add(decodeURIComponent(url.password)); } catch { /* malformed escape: raw still redacted */ }
  return {
    raw,
    u: url,
    engine,
    host,
    port: url.port || (engine === 'mysql' ? '3306' : '5432'),
    user: decodeURIComponent(url.username),
    password: decodeURIComponent(url.password),
    database,
  };
}

function withDb(parsed, name) {
  if (!/^[A-Za-z0-9_$-]+$/.test(name)) throw new Error('unsafe database name');
  const copy = new URL(parsed.raw);
  copy.pathname = `/${name}`;
  return { ...parsed, raw: copy.toString(), u: copy, database: name };
}

function redactedUrl(parsed) {
  const url = new URL(parsed.raw);
  const userinfo = `${url.username}${url.password ? ':***' : ''}`;
  return `${url.protocol}//${userinfo}@${url.host}${url.pathname}${url.search}`;
}

function mysqlSslArgs(parsed) {
  const tls = parsed.u.searchParams.get('tls');
  if (tls === null || tls === '' || tls === 'false' || tls === '0' || tls === 'disabled') return ['--ssl-mode=DISABLED'];
  if (tls === 'true' || tls === '1') return ['--ssl-mode=VERIFY_IDENTITY'];
  if (tls === 'skip-verify') return ['--ssl-mode=REQUIRED'];
  throw new Error(`mysql TLS mode "${tls}" is not supported by this verifier (plaintext fixtures expected)`);
}

// ------------------------------------------------------------- SQL clients

function mysqlTry(parsed, sql, timeout = 30000) {
  const args = [
    '--protocol=TCP', '--host', parsed.host, '--port', String(parsed.port), '--user', parsed.user,
    ...mysqlSslArgs(parsed),
    '--batch', '--skip-column-names', '--raw', '--default-character-set=utf8mb4',
    '--database', parsed.database, '-e', sql,
  ];
  const res = spawnRaw(MYSQL_BIN, args, { env: { ...baseEnv(), MYSQL_PWD: parsed.password }, timeout });
  return { status: res.status, signal: res.signal, stdout: res.stdout, stderr: res.stderr };
}

function mysqlQuery(parsed, sql) {
  const res = mysqlTry(parsed, sql);
  if (res.status !== 0) {
    throw new Error(`mysql query failed (exit ${res.status}): ${firstLine(REDACT.redact(res.stderr || res.stdout))}`);
  }
  return res.stdout;
}

function pgTry(parsed, sql, timeout = 30000) {
  const url = new URL(parsed.raw);
  url.password = '';
  const args = [
    '--no-psqlrc', '--set=ON_ERROR_STOP=1', '--tuples-only', '--no-align',
    '--dbname', url.toString(), '--command', sql,
  ];
  const env = {
    ...baseEnv(),
    PGPASSWORD: parsed.password,
    PGCONNECT_TIMEOUT: '10',
    PGCLIENTENCODING: 'UTF8',
    PGOPTIONS: '-c standard_conforming_strings=on',
  };
  const res = spawnRaw(PSQL_BIN, args, { env, timeout });
  return { status: res.status, signal: res.signal, stdout: res.stdout, stderr: res.stderr };
}

function pgQuery(parsed, sql) {
  const res = pgTry(parsed, sql);
  if (res.status !== 0) {
    throw new Error(`postgres query failed (exit ${res.status}): ${firstLine(REDACT.redact(res.stderr || res.stdout))}`);
  }
  return res.stdout;
}

function query(engine, conn, sql) {
  return engine === 'mysql' ? mysqlQuery(conn, sql) : pgQuery(conn, sql);
}

function sqlIdent(engine, name) {
  return engine === 'mysql'
    ? `\`${String(name).replace(/`/g, '``')}\``
    : `"${String(name).replace(/"/g, '""')}"`;
}

function sqlLiteral(engine, value) {
  if (value === null) return 'NULL';
  if (typeof value === 'boolean') return value ? 'TRUE' : 'FALSE';
  if (typeof value === 'number') {
    if (!Number.isSafeInteger(value)) throw new Error('seed contains a non-integer numeric value');
    return String(value);
  }
  if (typeof value === 'string') {
    if (engine === 'mysql') return `'${value.replace(/\\/g, '\\\\').replace(/'/g, "''")}'`;
    return `'${value.replace(/'/g, "''")}'`;
  }
  throw new Error('unsupported seed value type');
}

function parseJsonLines(text, label) {
  const lines = String(text).split(/\r?\n/);
  while (lines.length > 0 && lines[lines.length - 1] === '') lines.pop();
  const out = [];
  for (let i = 0; i < lines.length; i += 1) {
    const line = lines[i];
    if (line === '') throw new Error(`${label}: unexpected empty output line ${i + 1}`);
    try { out.push(JSON.parse(line)); } catch { throw new Error(`${label}: invalid JSON on output line ${i + 1}`); }
  }
  return out;
}

// ------------------------------------------------------ schema and snapshots

function validateRowValues(engine, spec, values) {
  if (!Array.isArray(values)) throw new Error(`${engine} ${spec.name}: row values are not an array`);
  if (values.length !== spec.cols.length) {
    throw new Error(`${engine} ${spec.name}: expected ${spec.cols.length} columns, got ${values.length}`);
  }
  for (let i = 0; i < spec.cols.length; i += 1) {
    const [name, kind] = spec.cols[i];
    const value = values[i];
    if (value === null) {
      if (!spec.nullable.has(name)) throw new Error(`${engine} ${spec.name}.${name}: unexpected NULL in non-nullable column`);
      continue;
    }
    if (kind === 'boolean') {
      if (typeof value !== 'boolean') throw new Error(`${engine} ${spec.name}.${name}: expected boolean`);
    } else if (kind === 'text') {
      if (typeof value !== 'string') throw new Error(`${engine} ${spec.name}.${name}: expected string`);
    } else {
      if (typeof value !== 'number' || !Number.isSafeInteger(value)) throw new Error(`${engine} ${spec.name}.${name}: expected safe integer`);
    }
  }
}

function getIdentity(engine, conn) {
  if (engine === 'mysql') {
    const out = mysqlQuery(conn, 'SELECT JSON_ARRAY(CURRENT_USER(), VERSION(), @@port, DATABASE(), @@sql_mode)');
    const arr = parseJsonLines(out, 'mysql identity')[0];
    if (!Array.isArray(arr) || arr.length !== 5) throw new Error('mysql identity query returned unexpected shape');
    return { account: String(arr[0]), version: String(arr[1]), port: Number(arr[2]), database: String(arr[3]), sqlMode: String(arr[4]) };
  }
  const out = pgQuery(conn, "SELECT json_build_array(current_user, current_setting('server_version'), current_setting('port'), current_database())::text");
  const arr = parseJsonLines(out, 'postgres identity')[0];
  if (!Array.isArray(arr) || arr.length !== 4) throw new Error('postgres identity query returned unexpected shape');
  return { account: String(arr[0]), version: String(arr[1]), port: Number(arr[2]), database: String(arr[3]) };
}

function baseAccount(account) { return String(account).split('@')[0]; }

function serverUptime(engine, adminConn) {
  try {
    if (engine === 'mysql') {
      const out = mysqlQuery(adminConn, "SHOW GLOBAL STATUS LIKE 'Uptime'");
      const line = out.split(/\r?\n/).find((l) => l.startsWith('Uptime\t'));
      return line ? { uptimeSeconds: Number(line.split('\t')[1]) } : null;
    }
    const out = pgQuery(adminConn, "SELECT json_build_array(EXTRACT(EPOCH FROM (now() - pg_postmaster_start_time()))::bigint, pg_postmaster_start_time()::text)::text");
    const arr = parseJsonLines(out, 'postgres uptime')[0];
    return { uptimeSeconds: Number(arr[0]), postmasterStartTime: String(arr[1]) };
  } catch { return null; }
}

function listTables(engine, conn) {
  const sql = engine === 'mysql'
    ? 'SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() ORDER BY table_name'
    : "SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename";
  return query(engine, conn, sql).split(/\r?\n/).map((s) => s.trim()).filter(Boolean).sort();
}

function countAllTables(engine, conn) {
  const sql = engine === 'mysql'
    ? 'SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()'
    : "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog', 'information_schema')";
  return Number(query(engine, conn, sql).trim());
}

function countLedger(engine, conn) {
  return Number(query(engine, conn, `SELECT COUNT(*) FROM ${sqlIdent(engine, LEDGER_TABLE)}`).trim());
}

function inventoryEqual(a, b) {
  const sa = [...a].sort();
  const sb = [...b].sort();
  return sa.length === sb.length && sa.every((v, i) => v === sb[i]);
}

function schemaSnapshot(engine, conn) {
  const sql = engine === 'mysql'
    ? 'SELECT JSON_ARRAY(table_name, column_name, column_type, is_nullable, column_default, extra) FROM information_schema.columns WHERE table_schema = DATABASE() ORDER BY table_name, ordinal_position'
    : `SELECT json_build_array(table_name, column_name, data_type, is_nullable, column_default, is_identity)::text FROM information_schema.columns WHERE table_schema = 'public' ORDER BY table_name, ordinal_position`;
  const rows = parseJsonLines(query(engine, conn, sql), `${engine} schema`);
  const canonical = rows.map((row) => JSON.stringify(row));
  const business = canonical.filter((_, i) => rows[i][0] !== LEDGER_TABLE);
  return {
    digest: sha256Hex(canonical.join('\n')),
    businessDigest: sha256Hex(business.join('\n')),
    rowCount: rows.length,
    tableCount: new Set(rows.map((row) => row[0])).size,
  };
}

function dataSnapshot(engine, conn) {
  const tables = {};
  const rowsByTable = {};
  let totalRows = 0;
  for (const spec of TABLES) {
    let sql;
    if (engine === 'mysql') {
      const exprs = spec.cols.map(([name, kind]) => {
        const col = sqlIdent(engine, name);
        return kind === 'boolean'
          // MySQL CASE coerces TRUE/FALSE to integers, which JSON_ARRAY
          // renders as 1/0. Cast the literal JSON booleans instead so the
          // canonical row matches PostgreSQL's JSON booleans.
          ? `CAST(CASE WHEN ${col} IS NULL THEN NULL WHEN ${col} THEN 'true' ELSE 'false' END AS JSON)`
          : col;
      });
      sql = `SELECT JSON_ARRAY(${exprs.join(', ')}) FROM ${sqlIdent(engine, spec.name)}`;
    } else {
      const exprs = spec.cols.map(([name]) => sqlIdent(engine, name));
      sql = `SELECT json_build_array(${exprs.join(', ')})::text FROM ${sqlIdent(engine, spec.name)}`;
    }
    const rows = parseJsonLines(query(engine, conn, sql), `${engine} ${spec.name} rows`);
    const canonical = [];
    for (const row of rows) {
      validateRowValues(engine, spec, row);
      canonical.push(JSON.stringify(row));
    }
    canonical.sort();
    tables[spec.name] = { columns: spec.cols.map(([name]) => name), count: rows.length, digest: sha256Hex(canonical.join('\n')) };
    rowsByTable[spec.name] = rows;
    totalRows += rows.length;
  }
  const datasetDigest = sha256Hex(TABLES.map((spec) => `${spec.name}:${tables[spec.name].count}:${tables[spec.name].digest}`).join('\n'));
  return { tables, rowsByTable, totalRows, datasetDigest };
}

function captureState(engine, conn) {
  const inventory = listTables(engine, conn);
  const schema = schemaSnapshot(engine, conn);
  const data = dataSnapshot(engine, conn);
  const ledgerRowCount = countLedger(engine, conn);
  return { capturedAt: new Date().toISOString(), inventory, schema, ledgerRowCount, data };
}

function stateEvidence(state) {
  return {
    capturedAt: state.capturedAt,
    inventory: [...state.inventory].sort(),
    ledgerRowCount: state.ledgerRowCount,
    schema: {
      digest: state.schema.digest,
      businessDigest: state.schema.businessDigest,
      rowCount: state.schema.rowCount,
      tableCount: state.schema.tableCount,
    },
    totalRows: state.data.totalRows,
    datasetDigest: state.data.datasetDigest,
    tables: Object.fromEntries(TABLES.map((spec) => [spec.name, {
      count: state.data.tables[spec.name].count,
      digest: state.data.tables[spec.name].digest,
    }])),
  };
}

// -------------------------------------------------------------------- seed

function buildSeed() {
  const now = Date.now();
  const idBase = now * 1000 + randomInt(0, 1000);
  const tag = `rb${now.toString(36)}${randomBytes(3).toString('hex')}`;
  const tricky = "O'Brien \"quoted\" \\ slash\nline2\ttab 中文 🚀";
  const u1 = idBase + 1;
  const u2 = idBase + 2;
  const u3 = idBase + 3;
  const c1 = idBase + 11;
  const c2 = idBase + 12;
  const w1 = idBase + 21;
  const w2 = idBase + 22;
  const ec1 = idBase + 31;
  const ec2 = idBase + 32;
  const ob1 = idBase + 41;
  const ob2 = idBase + 42;
  const m1 = idBase + 51;
  const m2 = idBase + 52;
  const m3 = idBase + 53;
  const d1 = idBase + 61;
  const d2 = idBase + 62;
  const d3 = idBase + 63;
  const ts = now;

  const rows = {
    User: [
      [u1, `${tag}_admin`, 'Admin "One"', 'seed-password-hash-not-a-secret', 'admin', 'active', `${tag}_admin@example.test`, `${tag}_default`, 'seed-access-token-not-a-secret-1', true, false, true, null, null, ts - 5000],
      [u2, `${tag}_user`, "User O'Brien", null, 'user', 'disabled', null, null, null, false, true, false, ts - 1000, ts - 500, ts - 4000],
      [u3, `${tag}_unicode`, tricky, 'seed-password-hash-3', 'user', 'active', `${tag}_unicode@example.test`, null, null, false, false, true, null, null, ts - 3000],
    ],
    Channel: [
      [c1, u1, `${tag}_tg`, 'telegram', `description ${tricky}`, true, JSON.stringify({ botToken: 'seed-bot-token-not-a-secret', chatId: '-100123', note: tricky }), 'seed-channel-access-token-1', ts - 2900],
      [c2, u2, `${tag}_hook`, 'webhook', null, false, '{}', null, ts - 2800],
    ],
    Option: [
      [`${tag}_site_name`, `雀跃推送 ${tricky}`],
      [`${tag}_limits`, JSON.stringify({ max: 3, enabled: true, note: tricky })],
      [`${tag}_empty`, ''],
    ],
    Webhook: [
      [w1, u1, `${tag}_wh1`, `https://example.test/hook/${tag}/a?x=1&y=2`, `${tag}_tg`, true, JSON.stringify({ title: '$.title', note: tricky }), JSON.stringify({ content: '{{title}}' }), ts - 2700],
      [w2, u2, `${tag}_wh2`, `https://example.test/hook/${tag}/b`, `${tag}_hook`, false, '{}', '{}', ts - 2600],
    ],
    EmailCode: [
      [ec1, `${tag}_admin@example.test`, '123456', 'login', 'seed-email-token-1', false, ts + 60000, ts - 2500],
      [ec2, `other+${tag}@example.test`, '654321', 'reset', null, true, ts + 120000, ts - 2400],
    ],
    OAuthBinding: [
      [ob1, u1, 'github', `${tag}-gh-1`, ts - 2300],
      [ob2, u2, 'google', `${tag}-g-2`, ts - 2200],
    ],
    Message: [
      [m1, u1, `${tag}-msg-1`, `Title ${tricky}`, 'desc-1', `content line1\nline2 ${tricky}`, `https://example.test/m/1?q=${tag}&a=b`, `${tag}_tg`, 'telegram', null, 'markdown', 'sent', c1, ts - 2100],
      [m2, u2, `${tag}-msg-2`, null, null, null, null, `${tag}_hook`, 'webhook', null, 'text', 'failed', null, ts - 2000],
      [m3, u3, `${tag}-msg-3`, '', '', '', '', `${tag}_tg`, 'telegram', '', 'markdown', 'pending', c1, ts - 1900],
    ],
    MessageDelivery: [
      [d1, m1, c1, `${tag}_tg`, 'success', 0, null, ts - 1800],
      [d2, m1, c1, `${tag}_tg`, 'failed', 1234, `error ${tricky}`, ts - 1700],
      [d3, m2, null, `${tag}_hook`, 'skipped', null, null, ts - 1600],
    ],
  };
  const expectedRows = {};
  for (const spec of TABLES) {
    expectedRows[spec.name] = rows[spec.name].length;
    for (const row of rows[spec.name]) validateRowValues('seed', spec, row);
  }
  return { idBase, tag, tricky, rows, expectedRows, totalRows: Object.values(expectedRows).reduce((a, b) => a + b, 0) };
}

function buildSeedSql(engine, seed) {
  const parts = [engine === 'mysql' ? 'START TRANSACTION;' : 'BEGIN;'];
  for (const spec of TABLES) {
    const cols = spec.cols.map(([name]) => sqlIdent(engine, name)).join(', ');
    const tuples = seed.rows[spec.name].map((row) => `(${row.map((v) => sqlLiteral(engine, v)).join(', ')})`).join(',\n');
    parts.push(`INSERT INTO ${sqlIdent(engine, spec.name)} (${cols}) VALUES\n${tuples};`);
  }
  parts.push('COMMIT;');
  return `${parts.join('\n')}\n`;
}

function verifySeedRows(engine, rowsByTable, seed) {
  let checked = 0;
  let present = 0;
  const mismatches = [];
  for (const spec of TABLES) {
    const rows = rowsByTable[spec.name] ?? [];
    const byPk = new Map();
    for (const row of rows) byPk.set(`${typeof row[0]}:${String(row[0])}`, row);
    for (const expected of seed.rows[spec.name]) {
      checked += 1;
      const actual = byPk.get(`${typeof expected[0]}:${String(expected[0])}`);
      if (!actual) {
        mismatches.push({ table: spec.name, pk: expected[0], problem: 'missing' });
      } else if (JSON.stringify(actual) !== JSON.stringify(expected)) {
        mismatches.push({ table: spec.name, pk: expected[0], problem: 'value mismatch', expected, actual });
      } else {
        present += 1;
      }
    }
  }
  return {
    ok: mismatches.length === 0 && present === checked,
    checked,
    present,
    mismatches: mismatches.slice(0, 10),
  };
}

// -------------------------------------------------------------- comparisons

function compareStates(before, after) {
  const differences = [];
  for (const spec of TABLES) {
    const b = before.data.tables[spec.name];
    const a = after.data.tables[spec.name];
    if (b.count !== a.count || b.digest !== a.digest) {
      differences.push({
        table: spec.name,
        before: { count: b.count, digest: b.digest },
        after: { count: a.count, digest: a.digest },
      });
    }
  }
  return {
    ok: differences.length === 0 && before.data.datasetDigest === after.data.datasetDigest,
    comparedTables: TABLES.length,
    differences,
    datasetDigestBefore: before.data.datasetDigest,
    datasetDigestAfter: after.data.datasetDigest,
  };
}

function archiveMatchesSource(archive, sourceState) {
  const tables = {};
  const differences = [];
  for (const spec of TABLES) {
    const s = sourceState.data.tables[spec.name];
    const a = archive.tables[spec.name];
    const match = s.count === a.count && s.digest === a.digest;
    tables[spec.name] = {
      source: { count: s.count, digest: s.digest },
      archive: { count: a.count, digest: a.digest },
      match,
    };
    if (!match) differences.push(spec.name);
  }
  return {
    ok: differences.length === 0 && archive.datasetDigest === sourceState.data.datasetDigest,
    differences,
    datasetDigest: { source: sourceState.data.datasetDigest, archive: archive.datasetDigest },
    tables,
  };
}

function reconcile(sourceState, archive, targetState) {
  const tables = {};
  const differences = [];
  let ok = true;
  for (const spec of TABLES) {
    const s = sourceState.data.tables[spec.name];
    const a = archive.tables[spec.name];
    const t = targetState.data.tables[spec.name];
    const match = s.count === a.count && a.count === t.count && s.digest === a.digest && a.digest === t.digest;
    tables[spec.name] = {
      source: { count: s.count, digest: s.digest },
      archive: { count: a.count, digest: a.digest },
      target: { count: t.count, digest: t.digest },
      match,
    };
    if (!match) { ok = false; differences.push(spec.name); }
  }
  const datasetDigest = {
    source: sourceState.data.datasetDigest,
    archive: archive.datasetDigest,
    target: targetState.data.datasetDigest,
  };
  const digestsEqual = datasetDigest.source === datasetDigest.archive && datasetDigest.archive === datasetDigest.target;
  return { ok: ok && digestsEqual, differences, datasetDigest, tables };
}

// ------------------------------------------------------------- archive parse

function parseArchive(engine, archivePath, archiveRel) {
  const fileBuf = readFileSync(archivePath);
  const file = {
    path: archiveRel,
    sizeBytes: fileBuf.length,
    sha256: sha256Hex(fileBuf),
    gzipMagic: fileBuf.length >= 2 && fileBuf[0] === 0x1f && fileBuf[1] === 0x8b,
  };
  const raw = gunzipSync(fileBuf);
  file.uncompressedBytes = raw.length;
  if (raw.length === 0 || raw[raw.length - 1] !== 0x0a) throw new Error('uncompressed stream does not end with a newline');
  const footerPrevNl = raw.lastIndexOf(0x0a, raw.length - 2);
  if (footerPrevNl < 0) throw new Error('cannot locate footer separator');
  const footerStart = footerPrevNl + 1;
  const body = raw.subarray(0, footerStart);
  let footer;
  try { footer = JSON.parse(raw.subarray(footerStart).toString('utf8')); } catch { throw new Error('footer is not valid JSON'); }
  const bodyText = body.toString('utf8');
  if (!bodyText.endsWith('\n')) throw new Error('JSONL body does not end with a newline');
  const bodyLines = bodyText.slice(0, -1).split('\n');
  if (bodyLines.some((line) => line === '')) throw new Error('JSONL body contains an empty line');
  const records = [];
  for (let i = 0; i < bodyLines.length; i += 1) {
    try { records.push(JSON.parse(bodyLines[i])); } catch { throw new Error(`invalid JSON on body line ${i + 1}`); }
  }
  if (records.length < 1) throw new Error('JSONL body has no header record');
  const header = records[0];
  if (!header || header.type !== 'header') throw new Error('first record is not a header');
  if (header.format !== BACKUP_FORMAT || header.version !== 2) throw new Error('unexpected header format/version');
  if (header.engine !== engine) throw new Error(`header engine ${header.engine} does not match ${engine}`);
  if (!Number.isSafeInteger(header.createdAt)) throw new Error('header createdAt is not an integer millisecond timestamp');

  let index = 1;
  const tables = {};
  const rowsByTable = {};
  let totalRows = 0;
  for (const spec of TABLES) {
    const tableRecord = records[index];
    index += 1;
    if (!tableRecord || tableRecord.type !== 'table' || tableRecord.name !== spec.name) {
      throw new Error(`expected table record for ${spec.name}`);
    }
    if (!Array.isArray(tableRecord.columns) || tableRecord.columns.length !== spec.cols.length
      || tableRecord.columns.some((name, i) => name !== spec.cols[i][0])) {
      throw new Error(`column order/content mismatch for ${spec.name}`);
    }
    const rows = [];
    const canonical = [];
    while (index < records.length && records[index] && records[index].type === 'row') {
      const rowRecord = records[index];
      index += 1;
      if (rowRecord.table !== spec.name) throw new Error(`row record table mismatch near ${spec.name}`);
      validateRowValues(engine, spec, rowRecord.values);
      rows.push(rowRecord.values);
      canonical.push(JSON.stringify(rowRecord.values));
    }
    canonical.sort();
    tables[spec.name] = {
      columns: spec.cols.map(([name]) => name),
      count: rows.length,
      digest: sha256Hex(canonical.join('\n')),
    };
    rowsByTable[spec.name] = rows;
    totalRows += rows.length;
  }
  if (index !== records.length) throw new Error('unexpected trailing records before footer');
  if (!footer || footer.type !== 'footer' || footer.format !== BACKUP_FORMAT || footer.version !== 2) {
    throw new Error('unexpected footer shape/format');
  }
  if (!Number.isSafeInteger(footer.tables) || !Number.isSafeInteger(footer.rows)) {
    throw new Error('footer totals are not integers');
  }
  const computedSha256 = sha256Hex(body);
  const checksumOk = typeof footer.sha256 === 'string' && footer.sha256.toLowerCase() === computedSha256;
  const datasetDigest = sha256Hex(TABLES.map((spec) => `${spec.name}:${tables[spec.name].count}:${tables[spec.name].digest}`).join('\n'));
  return {
    file,
    header: {
      format: header.format,
      version: header.version,
      engine: header.engine,
      createdAt: header.createdAt,
    },
    footer: {
      format: footer.format,
      version: footer.version,
      tables: footer.tables,
      rows: footer.rows,
      sha256: footer.sha256,
      computedSha256,
      checksumOk,
    },
    tables,
    rowsByTable,
    totalRows,
    datasetDigest,
  };
}

// --------------------------------------------------------- DDL probe checks

function probeSpecs(engine) {
  if (engine === 'mysql') {
    return [
      { name: 'create-table', sql: 'CREATE TABLE `np_runtime_ddl_probe` (`id` INT PRIMARY KEY)' },
      { name: 'alter-table', sql: 'ALTER TABLE `Option` ADD COLUMN `np_runtime_probe` INT' },
      { name: 'create-database', sql: 'CREATE DATABASE `np_runtime_probe_db`' },
    ];
  }
  return [
    { name: 'create-table', sql: 'CREATE TABLE "np_runtime_ddl_probe" ("id" BIGINT PRIMARY KEY)' },
    { name: 'alter-table', sql: 'ALTER TABLE "Option" ADD COLUMN "np_runtime_probe" BIGINT' },
    { name: 'create-schema', sql: 'CREATE SCHEMA "np_runtime_probe_schema"' },
  ];
}

function runDdlProbes(engine, conn, phase, baseline, eng, ctx) {
  const section = { phase, startedAt: new Date().toISOString(), probes: [], objectsAbsent: null, schemaUnchanged: null, inventoryUnchanged: null };
  eng.ddlDenial = eng.ddlDenial ?? {};
  eng.ddlDenial[phase] = section;
  const deniedPattern = /(denied|permission|must be owner|access denied)/i;
  for (const probe of probeSpecs(engine)) {
    const res = engine === 'mysql' ? mysqlTry(conn, probe.sql) : pgTry(conn, probe.sql);
    const error = sanitizeText(res.stderr || res.stdout, 2000);
    const denied = res.status !== 0 && deniedPattern.test(error);
    section.probes.push({ name: probe.name, statement: probe.sql, exitCode: res.status, denied, error });
    check(ctx, `ddl.${phase}.${probe.name}.denied`, denied,
      `${probe.name} refused (exit ${res.status}): ${firstLine(error) || 'no error text'}`);
  }

  const objectChecks = [];
  if (engine === 'mysql') {
    const q = (sql) => Number(mysqlQuery(conn, sql).trim());
    objectChecks.push({ name: 'probe-table-absent', count: q("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'np_runtime_ddl_probe'") });
    objectChecks.push({ name: 'probe-column-absent', count: q("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'Option' AND column_name = 'np_runtime_probe'") });
    objectChecks.push({ name: 'probe-database-absent', count: q("SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = 'np_runtime_probe_db'") });
  } else {
    const q = (sql) => Number(pgQuery(conn, sql).trim());
    objectChecks.push({ name: 'probe-table-absent', count: q("SELECT COUNT(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'np_runtime_ddl_probe'") });
    objectChecks.push({ name: 'probe-column-absent', count: q("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'Option' AND column_name = 'np_runtime_probe'") });
    objectChecks.push({ name: 'probe-schema-absent', count: q("SELECT COUNT(*) FROM pg_namespace WHERE nspname = 'np_runtime_probe_schema'") });
  }
  for (const checkItem of objectChecks) {
    check(ctx, `ddl.${phase}.${checkItem.name}`, checkItem.count === 0,
      `${phase}: ${checkItem.name} count ${checkItem.count} === 0`);
  }
  section.objectsAbsent = { ok: objectChecks.every((item) => item.count === 0), checks: objectChecks };

  const afterSchema = schemaSnapshot(engine, conn);
  const afterInventory = listTables(engine, conn);
  const schemaSame = afterSchema.digest === baseline.schema.digest;
  section.schemaUnchanged = { ok: schemaSame, before: baseline.schema.digest, after: afterSchema.digest };
  check(ctx, `ddl.${phase}.schema-unchanged`, schemaSame, `${phase}: source schema digest unchanged after DDL probes`);
  const inventorySame = inventoryEqual(baseline.inventory, afterInventory);
  section.inventoryUnchanged = { ok: inventorySame, before: baseline.inventory, after: afterInventory };
  check(ctx, `ddl.${phase}.inventory-unchanged`, inventorySame, `${phase}: source table inventory unchanged after DDL probes`);
  section.finishedAt = new Date().toISOString();
  return section;
}

// -------------------------------------------------------------- engine work

function runEngine(engine, cfg, seed, runDir, npBin, ctx) {
  const eng = { engine, ok: false, startedAt: new Date().toISOString() };
  ctx.evidence.engines[engine] = eng;
  log(`=== ${engine}: begin ===`);

  const adminBase = engine === 'mysql' ? cfg.adminMysql : cfg.adminPostgres;
  const adminConn = withDb(adminBase, engine === 'mysql' ? 'mysql' : 'postgres');
  const rt = engine === 'mysql' ? cfg.runtimeMysql : cfg.runtimePostgres;
  const rtIdentity = getIdentity(engine, rt);
  const adminIdentity = getIdentity(engine, adminConn);
  const sourceUptime = serverUptime(engine, adminConn);
  eng.source = {
    engine,
    urlRedacted: redactedUrl(rt),
    endpoint: { host: rt.host, port: Number(rt.port), database: rt.database, user: rt.user },
    identity: rtIdentity,
    server: sourceUptime,
  };
  eng.restoreAdmin = {
    urlRedacted: redactedUrl(adminBase),
    endpoint: { host: adminBase.host, port: Number(adminBase.port), database: adminBase.database, user: adminBase.user },
    identity: adminIdentity,
    server: sourceUptime,
  };
  check(ctx, `${engine}.source.identity-runtime`, baseAccount(rtIdentity.account) !== baseAccount(adminIdentity.account),
    `runtime identity ${rtIdentity.account} differs from restore/admin identity ${adminIdentity.account}`);
  if (engine === 'mysql') {
    check(ctx, `${engine}.source.sql-mode`, !/NO_BACKSLASH_ESCAPES/i.test(rtIdentity.sqlMode || ''),
      'runtime MySQL sql_mode does not enable NO_BACKSLASH_ESCAPES (seed literal escaping assumption)');
  }

  // ---- runtime privilege audit (never log credential hashes)
  if (engine === 'mysql') {
    const rawGrants = mysqlQuery(rt, 'SHOW GRANTS');
    const grants = rawGrants.split(/\r?\n/).map((s) => s.trim()).filter(Boolean).map((g) => {
      const idx = g.toUpperCase().indexOf(' IDENTIFIED ');
      return idx >= 0 ? g.slice(0, idx).trim() : g;
    });
    const joined = grants.join('\n').toLowerCase();
    const issues = [];
    if (joined.includes('all privileges')) issues.push('ALL PRIVILEGES present');
    for (const word of [' create', ' alter', ' drop', 'grant option', 'super']) {
      if (joined.includes(word)) issues.push(`forbidden keyword '${word.trim()}'`);
    }
    for (const word of ['select', 'insert', 'update', 'delete']) {
      if (!joined.includes(word)) issues.push(`missing DML '${word}'`);
    }
    eng.source.privileges = { type: 'mysql-grants', grants, issues, dmlOnly: issues.length === 0 };
    check(ctx, `${engine}.source.grants-dml-only`, issues.length === 0,
      issues.length ? `runtime MySQL grants are not DML-only: ${issues.join('; ')}` : 'runtime MySQL grants are USAGE + SELECT/INSERT/UPDATE/DELETE only (no DDL/admin)');
  } else {
    const out = pgQuery(rt, `SELECT json_build_array(current_user, has_database_privilege(current_user, current_database(), 'CREATE'), has_schema_privilege(current_user, 'public', 'CREATE'), has_schema_privilege(current_user, 'public', 'USAGE'), pg_get_userbyid(c.relowner) = current_user, has_table_privilege(current_user, c.oid, 'SELECT'), has_table_privilege(current_user, c.oid, 'INSERT'), has_table_privilege(current_user, c.oid, 'UPDATE'), has_table_privilege(current_user, c.oid, 'DELETE'), has_table_privilege(current_user, c.oid, 'TRUNCATE'))::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relname = 'Option'`);
    const arr = parseJsonLines(out, 'postgres privileges')[0];
    if (!Array.isArray(arr) || arr.length !== 10) throw new Error('postgres privileges query returned unexpected shape');
    const [account, dbCreate, schemaCreate, schemaUsage, tableOwner, sel, ins, upd, del, trunc] = arr;
    const issues = [];
    if (dbCreate) issues.push('CREATE on database');
    if (schemaCreate) issues.push('CREATE on schema public');
    if (tableOwner) issues.push('owns Option table');
    if (trunc) issues.push('TRUNCATE on Option');
    if (!schemaUsage) issues.push('missing USAGE on schema public');
    for (const [label, value] of [['SELECT', sel], ['INSERT', ins], ['UPDATE', upd], ['DELETE', del]]) {
      if (!value) issues.push(`missing ${label} on Option`);
    }
    eng.source.privileges = {
      type: 'postgres-catalog', account,
      databaseCreate: dbCreate, schemaCreate, schemaUsage, optionTableOwner: tableOwner,
      select: sel, insert: ins, update: upd, delete: del, truncate: trunc,
      issues, leastPrivilege: issues.length === 0,
    };
    check(ctx, `${engine}.source.privileges-least-privilege`, issues.length === 0,
      issues.length ? `runtime PG privileges are not least-privilege: ${issues.join('; ')}` : 'runtime PG privileges: schema USAGE + DML only on Option; no CREATE/ownership/TRUNCATE');
  }

  // ---- baseline schema/inventory and pre-seed snapshot
  const baselineSchema = schemaSnapshot(engine, rt);
  const baselineInventory = listTables(engine, rt);
  const baseline = { schema: baselineSchema, inventory: baselineInventory };
  check(ctx, `${engine}.source.inventory`, inventoryEqual(EXPECTED_INVENTORY, baselineInventory),
    `source inventory is exactly 8 business tables + ${LEDGER_TABLE} (${baselineInventory.length} tables)`);
  const preSeed = captureState(engine, rt);
  const preCounts = Object.fromEntries(TABLES.map((spec) => [spec.name, preSeed.data.tables[spec.name].count]));
  const preTotal = preSeed.data.totalRows;
  eng.source.preseed = {
    capturedAt: preSeed.capturedAt,
    totalRows: preTotal,
    tables: preCounts,
    schemaDigest: preSeed.schema.digest,
    ledgerRowCount: preSeed.ledgerRowCount,
  };
  if (cfg.requireEmptySource) {
    check(ctx, `${engine}.source.initially-empty`, preTotal === 0,
      `runtime source business tables are empty before seeding (${preTotal} rows)`);
  }

  // ---- DDL denial probes, before any seed/backup work
  runDdlProbes(engine, rt, 'before-backup', baseline, eng, ctx);

  // ---- seed via runtime DML
  const seedSql = buildSeedSql(engine, seed);
  const seedRel = `seed/${engine}-seed.sql`;
  writeFileSync(join(runDir, seedRel), seedSql, { mode: 0o600 });
  const seedRes = engine === 'mysql' ? mysqlTry(rt, seedSql, 60000) : pgTry(rt, seedSql, 60000);
  eng.seed = {
    idBase: seed.idBase,
    tag: seed.tag,
    note: SEED_BASE_NOTE,
    expectedRows: seed.expectedRows,
    totalRows: seed.totalRows,
    sqlArtifact: { path: seedRel, bytes: Buffer.byteLength(seedSql, 'utf8'), sha256: sha256Hex(Buffer.from(seedSql, 'utf8')) },
    execution: { exitCode: seedRes.status, stdout: sanitizeText(seedRes.stdout, 2000), stderr: sanitizeText(seedRes.stderr, 2000) },
    preSeedCounts: preCounts,
    preSeedTotalRows: preTotal,
  };
  check(ctx, `${engine}.seed.executed`, seedRes.status === 0,
    `seed INSERTs executed through the runtime account (exit ${seedRes.status})${seedRes.status === 0 ? '' : ': ' + firstLine(REDACT.redact(seedRes.stderr))}`);

  // ---- source snapshot immediately before backup
  const sourceBefore = captureState(engine, rt);
  eng.source.beforeBackup = stateEvidence(sourceBefore);
  const postCounts = Object.fromEntries(TABLES.map((spec) => [spec.name, sourceBefore.data.tables[spec.name].count]));
  const deltaIssues = [];
  for (const spec of TABLES) {
    const expected = preCounts[spec.name] + seed.expectedRows[spec.name];
    if (postCounts[spec.name] !== expected) deltaIssues.push(`${spec.name}: expected ${expected}, got ${postCounts[spec.name]}`);
  }
  eng.seed.postSeedCounts = postCounts;
  eng.seed.rowDeltas = { ok: deltaIssues.length === 0, issues: deltaIssues };
  check(ctx, `${engine}.seed.row-deltas`, deltaIssues.length === 0,
    deltaIssues.length ? deltaIssues.join('; ') : 'post-seed row counts equal pre-seed counts + expected seeded rows for all 8 tables');
  const sourceSeedRows = verifySeedRows(engine, sourceBefore.data.rowsByTable, seed);
  eng.seed.rowsVerifiedInSource = sourceSeedRows;
  check(ctx, `${engine}.seed.rows-exact-in-source`, sourceSeedRows.ok,
    `all ${sourceSeedRows.checked} seeded rows round-trip exactly through runtime DML (quotes, backslash, newline, tab, unicode, JSON, NULL, FALSE, 0)`);
  check(ctx, `${engine}.source.schema-after-seed`, sourceBefore.schema.digest === baselineSchema.digest,
    'source schema unchanged by runtime seed DML');

  // ---- backup
  const archiveRel = `archives/${engine}.jsonl.gz`;
  const archivePath = join(runDir, archiveRel);
  if (existsSync(archivePath)) throw new Error('archive path already exists in fresh run directory');
  eng.backup = {
    command: `${npBin === join(runDir, 'bin', 'np') ? 'bin/np' : npBin} backup --out ${archiveRel} --db ${redactedUrl(rt)}`,
    startedAt: new Date().toISOString(),
  };
  log(`${engine}: np backup -> ${archiveRel} (runtime account)`);
  const bres = spawnRaw(npBin, ['backup', '--out', archivePath, '--db', rt.raw], { env: baseEnv(), cwd: runDir, timeout: 180000 });
  eng.backup.exitCode = bres.status;
  eng.backup.signal = bres.signal;
  eng.backup.stdout = sanitizeText(bres.stdout, 2000);
  eng.backup.stderr = sanitizeText(bres.stderr, 2000);
  eng.backup.finishedAt = new Date().toISOString();
  check(ctx, `${engine}.backup.exit-zero`, bres.status === 0,
    `np backup exited ${bres.status}${bres.status === 0 ? '' : ': ' + firstLine(REDACT.redact(bres.stderr))}`);
  const stdoutMatch = /^backup written\nsha256: ([0-9a-f]{64})\n$/.exec(bres.stdout);
  eng.backup.stdoutFormat = stdoutMatch ? 'expected' : 'unexpected';
  check(ctx, `${engine}.backup.stdout-format`, stdoutMatch !== null,
    'np backup stdout is exactly `backup written` plus the reported sha256 line');
  const reportedSha = stdoutMatch[1];
  eng.backup.reportedSha256 = reportedSha;
  check(ctx, `${engine}.backup.stderr-empty`, (bres.stderr || '').trim() === '', 'np backup wrote no stderr');
  check(ctx, `${engine}.backup.archive-exists`, existsSync(archivePath), 'archive file exists after backup');
  const archiveFileBuf = readFileSync(archivePath);
  eng.backup.archive = {
    path: archiveRel,
    sizeBytes: archiveFileBuf.length,
    sha256: sha256Hex(archiveFileBuf),
    gzipMagic: archiveFileBuf.length >= 2 && archiveFileBuf[0] === 0x1f && archiveFileBuf[1] === 0x8b,
  };
  check(ctx, `${engine}.backup.reported-sha256`, eng.backup.archive.sha256 === reportedSha,
    'file sha256 equals the sha256 reported by np backup');
  check(ctx, `${engine}.backup.gzip-magic`, eng.backup.archive.gzipMagic, 'archive starts with gzip magic 1f 8b');

  // ---- source unchanged after backup
  const sourceAfter = captureState(engine, rt);
  eng.source.afterBackup = stateEvidence(sourceAfter);
  const unchanged = compareStates(sourceBefore, sourceAfter);
  const schemaSame = sourceBefore.schema.digest === sourceAfter.schema.digest;
  const inventorySame = inventoryEqual(sourceBefore.inventory, sourceAfter.inventory);
  const ledgerSame = sourceBefore.ledgerRowCount === sourceAfter.ledgerRowCount;
  eng.source.unchanged = {
    ok: unchanged.ok && schemaSame && inventorySame && ledgerSame,
    tables: unchanged,
    schemaEqual: schemaSame,
    inventoryEqual: inventorySame,
    ledgerBefore: sourceBefore.ledgerRowCount,
    ledgerAfter: sourceAfter.ledgerRowCount,
    ledgerEqual: ledgerSame,
  };
  check(ctx, `${engine}.source.unchanged-data`, unchanged.ok,
    unchanged.ok ? 'source unchanged by np backup: row counts, per-table digests and dataset digest identical' : `source data changed during backup: ${unchanged.differences.map((d) => d.table).join(', ')}`);
  check(ctx, `${engine}.source.unchanged-schema`, schemaSame && inventorySame,
    'source schema digest and table inventory unchanged by np backup');
  check(ctx, `${engine}.source.unchanged-ledger`, ledgerSame,
    `source migration ledger row count unchanged by np backup (${sourceBefore.ledgerRowCount} -> ${sourceAfter.ledgerRowCount})`);

  // ---- DDL probes after backup/source check
  runDdlProbes(engine, rt, 'after-backup', { schema: sourceBefore.schema, inventory: sourceBefore.inventory }, eng, ctx);

  // ---- independent archive parse
  let archive;
  try {
    archive = parseArchive(engine, archivePath, archiveRel);
  } catch (err) {
    check(ctx, `${engine}.archive.parseable`, false, `independent archive parse failed: ${sanitizeText(err.message, 1000)}`);
  }
  check(ctx, `${engine}.archive.parseable`, true, 'archive parsed independently (gzip + strict v2 JSONL)');
  eng.archive = {
    file: { ...archive.file, reportedSha256: reportedSha },
    header: archive.header,
    footer: archive.footer,
    tables: archive.tables,
    totalRows: archive.totalRows,
    datasetDigest: archive.datasetDigest,
  };
  check(ctx, `${engine}.archive.footer-checksum`, archive.footer.checksumOk,
    'footer sha256 equals SHA-256 of uncompressed bytes before the footer line');
  check(ctx, `${engine}.archive.header`, archive.header.engine === engine && archive.header.format === BACKUP_FORMAT && archive.header.version === 2,
    `header identifies engine ${engine}, format ${BACKUP_FORMAT}, version 2`);
  check(ctx, `${engine}.archive.eight-tables`, archive.footer.tables === TABLES.length && Object.keys(archive.tables).length === TABLES.length,
    'archive contains exactly 8 business tables in frozen contract order');
  check(ctx, `${engine}.archive.footer-rows`, archive.footer.rows === archive.totalRows,
    `footer row total ${archive.footer.rows} equals parsed rows ${archive.totalRows}`);
  check(ctx, `${engine}.archive.all-tables-nonempty`, TABLES.every((spec) => archive.tables[spec.name].count > 0),
    'every business table has at least one archived row');
  const archiveMatch = archiveMatchesSource(archive, sourceBefore);
  eng.archiveMatchesSource = archiveMatch;
  check(ctx, `${engine}.archive.matches-source`, archiveMatch.ok,
    archiveMatch.ok ? 'archive counts, per-table digests and dataset digest match source snapshot immediately before backup' : `archive differs from source in: ${archiveMatch.differences.join(', ')}`);
  const archiveSeedRows = verifySeedRows(engine, archive.rowsByTable, seed);
  eng.seed.rowsVerifiedInArchive = archiveSeedRows;
  check(ctx, `${engine}.seed.rows-exact-in-archive`, archiveSeedRows.ok,
    `all ${archiveSeedRows.checked} seeded rows present with exact values in independently parsed archive`);

  // ---- create a brand-new empty target database
  let targetName = null;
  for (let attempt = 0; attempt < 8; attempt += 1) {
    const candidate = `np_rb_${engine === 'mysql' ? 'mysql' : 'pg'}_${randomBytes(6).toString('hex')}`;
    if (cfg.reservedDatabases.includes(candidate)) continue;
    const exists = engine === 'mysql'
      ? Number(mysqlQuery(adminConn, `SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = ${sqlLiteral('mysql', candidate)}`).trim())
      : Number(pgQuery(adminConn, `SELECT COUNT(*) FROM pg_database WHERE datname = ${sqlLiteral('postgres', candidate)}`).trim());
    if (exists === 0) { targetName = candidate; break; }
  }
  if (!targetName) throw new Error('could not allocate a fresh target database name');
  const targetConn = withDb(adminBase, targetName);
  const targetCreatedAt = new Date().toISOString();
  const createSql = engine === 'mysql'
    ? `CREATE DATABASE ${sqlIdent(engine, targetName)} CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci`
    : `CREATE DATABASE ${sqlIdent(engine, targetName)} ENCODING 'UTF8' TEMPLATE template0`;
  eng.target = {
    database: targetName,
    endpoint: { host: targetConn.host, port: Number(targetConn.port), user: targetConn.user },
    urlRedacted: redactedUrl(targetConn),
    createdBy: adminIdentity.account,
    createdAt: targetCreatedAt,
    createSql,
    retained: true,
  };
  log(`${engine}: creating fresh empty target database ${targetName}`);
  const createRes = engine === 'mysql' ? mysqlTry(adminConn, createSql) : pgTry(adminConn, createSql);
  eng.target.createExitCode = createRes.status;
  eng.target.createStderr = sanitizeText(createRes.stderr, 2000);
  if (createRes.status === 0) {
    const resource = {
      engine,
      database: targetName,
      endpoint: eng.target.endpoint,
      createdBy: adminIdentity.account,
      createdAt: targetCreatedAt,
      purpose: 'fresh empty restore target',
      runId: ctx.runId,
      retained: true,
    };
    ctx.evidence.resources.newDatabases.push(resource);
    eng.target.resource = resource;
  }
  check(ctx, `${engine}.target.created`, createRes.status === 0,
    `new target database ${targetName} created on loopback fixture server by ${adminIdentity.account}`);
  const targetIdentity = getIdentity(engine, targetConn);
  eng.target.identity = targetIdentity;
  check(ctx, `${engine}.target.identity-not-runtime`, baseAccount(targetIdentity.account) !== baseAccount(rtIdentity.account),
    `target restore identity ${targetIdentity.account} differs from runtime account ${rtIdentity.account}`);
  const targetInventoryBefore = listTables(engine, targetConn);
  const targetCountBefore = countAllTables(engine, targetConn);
  eng.target.beforeRestore = { capturedAt: new Date().toISOString(), inventory: targetInventoryBefore, tableCount: targetCountBefore };
  check(ctx, `${engine}.target.empty-before-restore`, targetInventoryBefore.length === 0 && targetCountBefore === 0,
    `fresh target has 0 tables before restore (list=${targetInventoryBefore.length}, count=${targetCountBefore})`);

  // ---- restore archive into the fresh target (admin/migration identity)
  eng.restore = {
    command: `${npBin === join(runDir, 'bin', 'np') ? 'bin/np' : npBin} restore --in ${archiveRel} --db ${redactedUrl(targetConn)}`,
    targetDatabase: targetName,
    startedAt: new Date().toISOString(),
  };
  log(`${engine}: np restore ${archiveRel} -> ${targetName}`);
  const rres = spawnRaw(npBin, ['restore', '--in', archivePath, '--db', targetConn.raw], { env: baseEnv(), cwd: runDir, timeout: 180000 });
  eng.restore.exitCode = rres.status;
  eng.restore.signal = rres.signal;
  eng.restore.stdout = sanitizeText(rres.stdout, 2000);
  eng.restore.stderr = sanitizeText(rres.stderr, 2000);
  eng.restore.finishedAt = new Date().toISOString();
  check(ctx, `${engine}.restore.exit-zero`, rres.status === 0,
    `np restore exited ${rres.status}${rres.status === 0 ? '' : ': ' + firstLine(REDACT.redact(rres.stderr))}`);
  check(ctx, `${engine}.restore.stdout`, rres.stdout === 'restore completed\n', 'np restore stdout is exactly `restore completed`');
  check(ctx, `${engine}.restore.stderr-empty`, (rres.stderr || '').trim() === '', 'np restore wrote no stderr');

  // ---- post-restore reconciliation
  const targetAfter = captureState(engine, targetConn);
  eng.target.afterRestore = stateEvidence(targetAfter);
  const targetInventory = targetAfter.inventory;
  eng.target.inventory = targetInventory;
  check(ctx, `${engine}.restore.target-inventory`, inventoryEqual(EXPECTED_INVENTORY, targetInventory),
    `restored target inventory is exactly 8 business tables + ${LEDGER_TABLE}`);
  const businessSchemaSame = targetAfter.schema.businessDigest === sourceBefore.schema.businessDigest;
  eng.target.schema = {
    businessEqual: businessSchemaSame,
    fullEqual: targetAfter.schema.digest === sourceBefore.schema.digest,
    source: { digest: sourceBefore.schema.digest, businessDigest: sourceBefore.schema.businessDigest },
    target: { digest: targetAfter.schema.digest, businessDigest: targetAfter.schema.businessDigest },
  };
  check(ctx, `${engine}.restore.target-schema-business`, businessSchemaSame,
    'restored business-table schema digest equals source schema');
  check(ctx, `${engine}.restore.target-ledger-present`, targetAfter.ledgerRowCount > 0,
    `restored target migration ledger has ${targetAfter.ledgerRowCount} rows (embedded migrations applied by np restore)`);
  const rec = reconcile(sourceBefore, archive, targetAfter);
  eng.reconcile = { ...rec, sourceUnchanged: eng.source.unchanged.ok };
  check(ctx, `${engine}.restore.reconcile`, rec.ok,
    rec.ok ? 'restored target matches source and archive for all 8 tables (row counts, per-table digests, dataset digest)' : `reconcile mismatch in: ${rec.differences.join(', ')}`);
  const targetSeedRows = verifySeedRows(engine, targetAfter.data.rowsByTable, seed);
  eng.seed.rowsVerifiedInTarget = targetSeedRows;
  check(ctx, `${engine}.seed.rows-exact-in-target`, targetSeedRows.ok,
    `all ${targetSeedRows.checked} seeded rows present with exact values in restored target`);

  eng.ok = true;
  eng.finishedAt = new Date().toISOString();
  log(`=== ${engine}: PASS ===`);
  return eng;
}

// ------------------------------------------------------- config + env files

function loadConfig(opts) {
  const env = process.env;
  const runtimeMysqlRaw = env.NP_RUNTIME_MYSQL_URL || '';
  const runtimePostgresRaw = env.NP_RUNTIME_POSTGRES_URL || '';
  const adminMysqlRaw = env.NP_DB_ADMIN_MYSQL_URL || env.NP_INTEGRATION_MYSQL_URL || '';
  const adminPostgresRaw = env.NP_DB_ADMIN_POSTGRES_URL || env.NP_INTEGRATION_POSTGRES_URL || '';
  const missing = [];
  if (!runtimeMysqlRaw) missing.push('NP_RUNTIME_MYSQL_URL');
  if (!runtimePostgresRaw) missing.push('NP_RUNTIME_POSTGRES_URL');
  if (!adminMysqlRaw) missing.push('NP_DB_ADMIN_MYSQL_URL|NP_INTEGRATION_MYSQL_URL');
  if (!adminPostgresRaw) missing.push('NP_DB_ADMIN_POSTGRES_URL|NP_INTEGRATION_POSTGRES_URL');
  if (missing.length > 0) throw new Error(`missing required environment variable(s): ${missing.join(', ')}`);

  const runtimeMysql = parseUrl(runtimeMysqlRaw, 'mysql', 'NP_RUNTIME_MYSQL_URL');
  const runtimePostgres = parseUrl(runtimePostgresRaw, 'postgres', 'NP_RUNTIME_POSTGRES_URL');
  const adminMysql = parseUrl(adminMysqlRaw, 'mysql', env.NP_DB_ADMIN_MYSQL_URL ? 'NP_DB_ADMIN_MYSQL_URL' : 'NP_INTEGRATION_MYSQL_URL');
  const adminPostgres = parseUrl(adminPostgresRaw, 'postgres', env.NP_DB_ADMIN_POSTGRES_URL ? 'NP_DB_ADMIN_POSTGRES_URL' : 'NP_INTEGRATION_POSTGRES_URL');
  // Fail fast on unsupported MySQL TLS URL modes before any work starts.
  mysqlSslArgs(runtimeMysql);
  mysqlSslArgs(adminMysql);

  const reserved = new Set();
  for (const [key, value] of Object.entries(env)) {
    if (!key.startsWith('NP_') || typeof value !== 'string') continue;
    if (!/^[a-z][a-z0-9+.-]*:\/\//i.test(value)) continue;
    try {
      const u = new URL(value);
      if (u.pathname && u.pathname.length > 1) reserved.add(decodeURIComponent(u.pathname.slice(1)));
    } catch { /* not a URL; ignore */ }
  }
  return {
    runtimeMysql,
    runtimePostgres,
    adminMysql,
    adminPostgres,
    runtimeKeys: { mysql: 'NP_RUNTIME_MYSQL_URL', postgres: 'NP_RUNTIME_POSTGRES_URL' },
    adminKeys: {
      mysql: env.NP_DB_ADMIN_MYSQL_URL ? 'NP_DB_ADMIN_MYSQL_URL' : 'NP_INTEGRATION_MYSQL_URL',
      postgres: env.NP_DB_ADMIN_POSTGRES_URL ? 'NP_DB_ADMIN_POSTGRES_URL' : 'NP_INTEGRATION_POSTGRES_URL',
    },
    reservedDatabases: [...reserved].sort(),
    requireEmptySource: opts.requireEmptySource,
  };
}

function describeConfig(cfg) {
  return {
    runtimeEndpoints: { mysql: redactedUrl(cfg.runtimeMysql), postgres: redactedUrl(cfg.runtimePostgres) },
    adminEndpoints: { mysql: redactedUrl(cfg.adminMysql), postgres: redactedUrl(cfg.adminPostgres) },
    envKeysUsed: { runtime: cfg.runtimeKeys, admin: cfg.adminKeys },
    reservedDatabases: cfg.reservedDatabases,
    loopbackOnly: true,
    requireEmptySource: cfg.requireEmptySource,
    note: 'credentials redacted; endpoints are loopback-only (127.0.0.1/localhost/::1)',
  };
}

function statInfo(filePath) {
  const st = statSync(filePath);
  return {
    path: resolve(filePath),
    sizeBytes: st.size,
    mtime: new Date(st.mtimeMs).toISOString(),
    mtimeMs: st.mtimeMs,
    ino: st.ino,
  };
}

function envFilesStable(before, after) {
  const keys = ['fixtureEnv', 'tlsEnv'];
  return keys.every((key) => before[key] && after[key]
    && before[key].sizeBytes === after[key].sizeBytes
    && before[key].mtimeMs === after[key].mtimeMs
    && before[key].ino === after[key].ino);
}

// ------------------------------------------------------------ worktree/build

function worktreeInfo() {
  const info = { root: ROOT_DIR, head: null, dirty: null, dirtyPathCount: null };
  try {
    const head = spawnRaw('git', ['rev-parse', 'HEAD'], { cwd: ROOT_DIR });
    if (head.status === 0) info.head = head.stdout.trim();
    const status = spawnRaw('git', ['status', '--porcelain'], { cwd: ROOT_DIR });
    if (status.status === 0) {
      const lines = status.stdout.split(/\r?\n/).filter((line) => line.length > 0);
      info.dirtyPathCount = lines.length;
      info.dirty = lines.length > 0;
    }
  } catch (err) {
    info.error = sanitizeText(err.message, 500);
  }
  return info;
}

function readPackageVersion() {
  try {
    return JSON.parse(readFileSync(join(ROOT_DIR, 'package.json'), 'utf8')).version || '0.0.0';
  } catch { return '0.0.0'; }
}

function checkTools(ctx, opts) {
  const tools = {};
  const goBin = process.env.NP_GO_BIN || 'go';
  const goVersion = spawnRaw(goBin, ['version'], { env: buildEnv() });
  tools.go = { bin: goBin, version: sanitizeText((goVersion.stdout || goVersion.stderr).trim(), 500) };
  check(ctx, 'tools.go', goVersion.status === 0, `go toolchain available: ${firstLine(tools.go.version)}`);
  const mysqlBin = opts.mysqlBin || process.env.NP_MYSQL_BIN || (existsSync('/tmp/np-mysql/bin/mysql') ? '/tmp/np-mysql/bin/mysql' : 'mysql');
  const psqlBin = opts.psqlBin || process.env.NP_PG_PSQL || (existsSync('/tmp/np-pg/bin/psql') ? '/tmp/np-pg/bin/psql' : 'psql');
  for (const [engine, bin] of [['mysql', mysqlBin], ['postgres', psqlBin]]) {
    let res;
    try {
      res = spawnRaw(bin, ['--version'], { env: baseEnv() });
    } catch (err) {
      check(ctx, `tools.${engine}.client`, false, `${engine} client not executable: ${sanitizeText(err.message, 500)}`);
    }
    tools[engine] = { bin, version: sanitizeText((res.stdout || res.stderr).trim(), 500) };
    check(ctx, `tools.${engine}.client`, res.status === 0, `${engine} CLI available: ${firstLine(tools[engine].version)}`);
  }
  return { goBin, mysqlBin, psqlBin, tools };
}

function buildBinary(goBin, runDir, packageVersion) {
  const npPath = join(runDir, 'bin', 'np');
  const args = ['build', '-trimpath', '-ldflags', `-s -w -X main.defaultVersion=${packageVersion}`, '-o', npPath, './cmd/np'];
  const startedAt = new Date().toISOString();
  const res = spawnRaw(goBin, args, { env: buildEnv(), cwd: join(ROOT_DIR, 'apps/api-go'), timeout: 300000 });
  const logRel = 'logs/build.log';
  writeFileSync(join(runDir, logRel), `$ ${goBin} ${args.join(' ')}\n${res.stdout}${res.stderr}`, 'utf8');
  return { npPath, args, logRel, startedAt, finishedAt: new Date().toISOString(), status: res.status };
}

// --------------------------------------------------------------- evidence io

function mdEscape(value) {
  return String(value ?? '').replace(/\|/g, '\\|').replace(/\r?\n/g, ' ');
}

function code(value) {
  return `\`${String(value ?? '').replace(/`/g, '\\`')}\``;
}

function buildMarkdown(e) {
  const lines = [];
  lines.push('# R-04.2 runtime-account logical backup + restore evidence', '');
  lines.push(`- **Verdict: ${e.verdict}**`);
  lines.push(`- Run: ${code(e.run.id)} — ${code(e.run.dir)}`);
  lines.push(`- Task: ${e.task}`);
  lines.push(`- Started / finished (UTC): ${e.startedAt} / ${e.finishedAt}`);
  if (e.run.envFilesStart) {
    lines.push(`- Fixture env: ${code(e.run.fixtureEnv)} (mtime ${e.run.envFilesStart.fixtureEnv.mtime}, ${e.run.envFilesStart.fixtureEnv.sizeBytes} bytes)`);
    lines.push(`- TLS/runtime env: ${code(e.run.tlsEnv)} (mtime ${e.run.envFilesStart.tlsEnv.mtime}, ${e.run.envFilesStart.tlsEnv.sizeBytes} bytes)`);
  }
  if (e.run.envFilesEnd) lines.push(`- Env files unchanged during run: ${e.run.envFilesStable ? 'yes' : 'NO'}`);
  lines.push(`- Require empty source: ${e.run.requireEmptySource ? 'yes' : 'no'}`);
  lines.push('');

  if (e.environment) {
    lines.push('## Environment and binary', '');
    lines.push(`- Node: ${code(e.environment.node)}; package version: ${code(e.environment.packageVersion)}`);
    lines.push(`- Worktree: ${code(e.environment.root)}; HEAD ${code(e.environment.worktree.head ?? 'null')}; dirty paths: ${e.environment.worktree.dirtyPathCount ?? 'unknown'}`);
    if (e.environment.binary) {
      const b = e.environment.binary;
      lines.push(`- np binary: ${b.source}; ${code(b.sha256 ?? 'n/a')}; ${b.sizeBytes ?? '?'} bytes; ${code(b.pathRel ?? b.path ?? '')}`);
      if (b.command) lines.push(`- Build command: ${code(b.command)}; exit ${b.buildExitCode}; log ${code(b.log)}`);
    }
    if (e.config) {
      lines.push(`- Runtime endpoints: MySQL ${code(e.config.runtimeEndpoints.mysql)}; PostgreSQL ${code(e.config.runtimeEndpoints.postgres)}`);
      lines.push(`- Admin endpoints: MySQL ${code(e.config.adminEndpoints.mysql)}; PostgreSQL ${code(e.config.adminEndpoints.postgres)}`);
      lines.push(`- Env keys used: runtime ${code(JSON.stringify(e.config.envKeysUsed.runtime))}; admin ${code(JSON.stringify(e.config.envKeysUsed.admin))}`);
    }
    lines.push('');
  }

  if (e.seed) {
    lines.push('## Synthetic seed', '');
    lines.push(`- Seed id base: ${e.seed.idBase}; tag: ${code(e.seed.tag)}; rows: ${e.seed.totalRows} (${JSON.stringify(e.seed.expectedRows)})`);
    lines.push(`- ${e.seed.note}`);
    lines.push('');
  }

  if (e.resources && e.resources.newDatabases) {
    lines.push('## New target databases (retained)', '');
    if (e.resources.newDatabases.length === 0) lines.push('- none');
    for (const r of e.resources.newDatabases) {
      lines.push(`- ${r.engine}: ${code(r.database)} on ${code(`${r.endpoint.host}:${r.endpoint.port}`)}; created by ${code(r.createdBy)} at ${r.createdAt}; retained=${r.retained}`);
    }
    lines.push('');
  }

  for (const engine of ['mysql', 'postgres']) {
    const eng = e.engines?.[engine];
    if (!eng) continue;
    lines.push(`## ${engine}`, '');
    lines.push(`- Engine PASS: ${eng.ok}`);
    if (eng.error) lines.push(`- Error: ${code(eng.error)}`);
    if (eng.source) {
      lines.push(`- Source runtime URL: ${code(eng.source.urlRedacted)}`);
      lines.push(`- Runtime identity: ${code(eng.source.identity.account)}; server version ${code(eng.source.identity.version)}; server uptime ${eng.source.server ? `${eng.source.server.uptimeSeconds}s` : 'unknown'}`);
      lines.push(`- Restore/admin identity: ${code(eng.restoreAdmin.identity.account)}; database ${code(eng.restoreAdmin.endpoint.database)}`);
      if (eng.source.privileges) {
        if (eng.source.privileges.type === 'mysql-grants') {
          lines.push(`- Grants (credential hash stripped): ${eng.source.privileges.grants.map(code).join('; ')}`);
        } else {
          const p = eng.source.privileges;
          lines.push(`- Privileges: dbCreate=${p.databaseCreate}, schemaCreate=${p.schemaCreate}, schemaUsage=${p.schemaUsage}, tableOwner=${p.optionTableOwner}, select=${p.select}, insert=${p.insert}, update=${p.update}, delete=${p.delete}, truncate=${p.truncate}; issues: ${p.issues.length ? p.issues.join('; ') : 'none'}`);
        }
      }
      lines.push(`- Pre-seed business rows: ${eng.source.preseed?.totalRows ?? '?'}; pre-seed counts: ${JSON.stringify(eng.source.preseed?.tables ?? {})}`);
    }
    if (eng.seed) {
      lines.push(`- Seed: ${eng.seed.totalRows} rows across 8 tables; SQL artifact ${code(eng.seed.sqlArtifact.path)} (${eng.seed.sqlArtifact.bytes} bytes, sha256 ${code(eng.seed.sqlArtifact.sha256)}); execution exit ${eng.seed.execution.exitCode}`);
      lines.push(`- Seed exact-row checks: source=${eng.seed.rowsVerifiedInSource?.ok} (${eng.seed.rowsVerifiedInSource?.present}/${eng.seed.rowsVerifiedInSource?.checked}), archive=${eng.seed.rowsVerifiedInArchive?.ok}, target=${eng.seed.rowsVerifiedInTarget?.ok}`);
      if (eng.seed.rowsVerifiedInSource && !eng.seed.rowsVerifiedInSource.ok) lines.push(`- Seed source mismatches: ${code(JSON.stringify(eng.seed.rowsVerifiedInSource.mismatches))}`);
    }
    if (eng.ddlDenial) {
      lines.push('', `### DDL denial (${engine})`, '', '| Phase | Probe | Exit | Denied | Error |', '| --- | --- | --- | --- | --- |');
      for (const phase of Object.keys(eng.ddlDenial)) {
        for (const p of eng.ddlDenial[phase].probes ?? []) {
          lines.push(`| ${phase} | ${p.name} | ${p.exitCode} | ${p.denied} | ${mdEscape(firstLine(p.error))} |`);
        }
        const oa = eng.ddlDenial[phase].objectsAbsent;
        if (oa) lines.push(`| ${phase} | objects absent | - | ${oa.ok} | ${oa.checks.map((c) => `${c.name}=${c.count}`).join(', ')} |`);
      }
      lines.push('');
    }
    if (eng.archive) {
      lines.push(`### Archive (${engine})`, '');
      lines.push(`- File: ${code(eng.archive.file.path)}; ${eng.archive.file.sizeBytes} bytes; sha256 ${code(eng.archive.file.sha256)}; gzip magic=${eng.archive.file.gzipMagic}`);
      lines.push(`- CLI reported sha256 matches file: ${eng.archive.file.sha256 === eng.archive.file.reportedSha256}`);
      lines.push(`- Header: engine=${eng.archive.header.engine}, format=${eng.archive.header.format}, version=${eng.archive.header.version}, createdAt=${eng.archive.header.createdAt}`);
      lines.push(`- Footer: tables=${eng.archive.footer.tables}, rows=${eng.archive.footer.rows}, checksumOk=${eng.archive.footer.checksumOk}, sha256=${code(eng.archive.footer.sha256 ?? '')}, computed=${code(eng.archive.footer.computedSha256 ?? '')}`);
      lines.push(`- Parsed total rows: ${eng.archive.totalRows}; dataset digest: ${code(eng.archive.datasetDigest)}`);
      lines.push('', '| Table | Count | Digest |', '| --- | --- | --- |');
      for (const spec of TABLES) {
        const t = eng.archive.tables[spec.name];
        lines.push(`| ${spec.name} | ${t.count} | ${code(t.digest)} |`);
      }
      lines.push('');
    }
    if (eng.source?.beforeBackup && eng.source?.afterBackup && eng.source?.unchanged) {
      lines.push(`### Source unchanged by backup (${engine})`, '');
      lines.push(`- Result: ${eng.source.unchanged.ok}; dataset digest before ${code(eng.source.unchanged.tables.datasetDigestBefore)}; after ${code(eng.source.unchanged.tables.datasetDigestAfter)}; schema equal=${eng.source.unchanged.schemaEqual}; inventory equal=${eng.source.unchanged.inventoryEqual}; ledger ${eng.source.unchanged.ledgerBefore}->${eng.source.unchanged.ledgerAfter}`);
      lines.push('', '| Table | Before count | Before digest | After count | After digest | Equal |', '| --- | --- | --- | --- | --- | --- |');
      for (const spec of TABLES) {
        const b = eng.source.beforeBackup.tables[spec.name];
        const a = eng.source.afterBackup.tables[spec.name];
        lines.push(`| ${spec.name} | ${b.count} | ${code(b.digest)} | ${a.count} | ${code(a.digest)} | ${b.count === a.count && b.digest === a.digest} |`);
      }
      lines.push('');
    }
    if (eng.target) {
      lines.push(`### New target and restore (${engine})`, '');
      lines.push(`- Target database: ${code(eng.target.database)}; endpoint ${code(`${eng.target.endpoint.host}:${eng.target.endpoint.port}`)}; created by ${code(eng.target.createdBy)}; retained=${eng.target.retained}`);
      lines.push(`- Identity on target: ${code(eng.target.identity?.account ?? '?')}; empty before restore: ${eng.target.beforeRestore?.tableCount === 0 && eng.target.beforeRestore?.inventory?.length === 0}`);
      lines.push(`- Restore command: ${code(eng.restore?.command ?? '')}; exit ${eng.restore?.exitCode}; stdout ${code(JSON.stringify(eng.restore?.stdout ?? ''))}`);
      lines.push(`- Restored inventory: ${(eng.target.inventory ?? []).join(', ')}; ledger rows: ${eng.target.afterRestore?.ledgerRowCount}; business schema equal: ${eng.target.schema?.businessEqual}; full schema equal: ${eng.target.schema?.fullEqual}`);
    }
    if (eng.reconcile) {
      lines.push(`### Restore reconcile (${engine})`, '');
      lines.push(`- Result: ${eng.reconcile.ok}; dataset digests: source ${code(eng.reconcile.datasetDigest.source)}; archive ${code(eng.reconcile.datasetDigest.archive)}; target ${code(eng.reconcile.datasetDigest.target)}`);
      lines.push('', '| Table | Source count | Source digest | Archive count | Archive digest | Target count | Target digest | Match |', '| --- | --- | --- | --- | --- | --- | --- | --- |');
      for (const spec of TABLES) {
        const r = eng.reconcile.tables[spec.name];
        lines.push(`| ${spec.name} | ${r.source.count} | ${code(r.source.digest)} | ${r.archive.count} | ${code(r.archive.digest)} | ${r.target.count} | ${code(r.target.digest)} | ${r.match} |`);
      }
      lines.push('');
    }
  }

  if (e.crossEngine) {
    lines.push('## Cross-engine comparison', '');
    lines.push(`- Same synthetic seed in both engines yields identical per-table counts/digests: ${e.crossEngine.ok}`);
    lines.push('');
  }

  if (e.residualLimits) {
    lines.push('## Residual limits', '');
    for (const item of e.residualLimits) lines.push(`- ${item}`);
    lines.push('');
  }

  const failed = (e.assertions ?? []).filter((a) => !a.ok);
  lines.push('## Assertions', '');
  lines.push(`- Total: ${(e.assertions ?? []).length}; passed: ${(e.assertions ?? []).length - failed.length}; failed: ${failed.length}`);
  for (const f of failed) lines.push(`- FAIL ${code(f.id)}: ${f.message}`);
  lines.push('');
  lines.push(`Structured evidence: ${code(join(e.run.dir, 'evidence.json'))}`);
  return `${lines.join('\n')}\n`;
}

// -------------------------------------------------------------------- checks

function addCheck(ctx, id, ok, message, { fatal = true } = {}) {
  const rec = { id, ok: !!ok, message: REDACT.redact(String(message ?? '')) };
  ctx.assertions.push(rec);
  log(`${rec.ok ? 'ok' : 'FAIL'} ${id}: ${rec.message}`);
  if (!rec.ok && fatal) {
    const err = new Error(rec.message);
    err.isCheckFailure = true;
    throw err;
  }
  return rec.ok;
}

function check(ctx, id, ok, message) { return addCheck(ctx, id, ok, message); }
function noteCheck(ctx, id, ok, message) { return addCheck(ctx, id, ok, message, { fatal: false }); }

// --------------------------------------------------------------------- main

function makeRunId() {
  return `${new Date().toISOString().replace(/[-:]/g, '').replace(/\.\d+Z$/, 'Z')}-${randomBytes(3).toString('hex')}`;
}

function updateLatest(outRoot, runDir) {
  const target = relative(outRoot, runDir);
  try {
    let exists = false;
    try {
      const st = lstatSync(join(outRoot, 'latest'));
      if (!st.isSymbolicLink()) throw new Error('latest exists and is not a symlink');
      exists = true;
    } catch (err) {
      if (err.code !== 'ENOENT') throw err;
    }
    void exists;
    const tmp = join(outRoot, `.latest-${process.pid}-${randomBytes(3).toString('hex')}`);
    symlinkSync(target, tmp, 'dir');
    renameSync(tmp, join(outRoot, 'latest'));
  } catch (err) {
    log(`note: could not update latest symlink (${REDACT.redact(err.message)})`);
  }
  try { writeFileSync(join(outRoot, 'latest-run.txt'), `${target}\n`, 'utf8'); } catch (err) {
    log(`note: could not write latest-run.txt (${REDACT.redact(err.message)})`);
  }
}

function main() {
  let opts;
  try {
    opts = parseArgs(process.argv.slice(2));
  } catch (err) {
    process.stderr.write(`ERROR: ${REDACT.redact(err.message)}\n`);
    process.exit(2);
  }
  const outRoot = resolve(opts.outRoot);
  const runsDir = join(outRoot, 'runs');
  mkdirSync(runsDir, { recursive: true });
  let runId = null;
  let runDir = null;
  for (let attempt = 0; attempt < 10; attempt += 1) {
    const candidate = makeRunId();
    const candidateDir = join(runsDir, candidate);
    try {
      mkdirSync(candidateDir);
      runId = candidate;
      runDir = candidateDir;
      break;
    } catch (err) {
      if (err.code !== 'EEXIST') throw err;
    }
  }
  if (!runDir) throw new Error('could not allocate a unique run directory');
  for (const sub of ['bin', 'archives', 'seed', 'logs']) mkdirSync(join(runDir, sub), { recursive: true });
  logPath = join(runDir, 'logs', 'run.log');

  const startedAt = new Date().toISOString();
  const evidence = {
    schemaVersion: 1,
    kind: 'runtime-backup-restore-evidence',
    task: 'R-04.2 runtime-account logical backup + fresh-target restore reconciliation',
    verdict: 'FAIL',
    startedAt,
    finishedAt: null,
    run: {
      id: runId,
      dir: runDir,
      outRoot,
      fixtureEnv: resolve(opts.fixtureEnv),
      tlsEnv: resolve(opts.tlsEnv),
      requireEmptySource: opts.requireEmptySource,
      log: 'logs/run.log',
      script: 'scripts/verify-runtime-backup.sh',
      helper: 'scripts/verify-runtime-backup.mjs',
      command: `bash scripts/verify-runtime-backup.sh --fixture-env ${resolve(opts.fixtureEnv)} --tls-env ${resolve(opts.tlsEnv)} --out-root ${outRoot}${opts.requireEmptySource ? ' --require-empty-source' : ''}${opts.skipBuild ? ' --skip-build --np-bin ' + (opts.npBin ?? '') : ''}`,
    },
    environment: null,
    config: null,
    seed: null,
    resources: { newDatabases: [], note: 'Target databases are intentionally retained for audit; no cleanup/drop/reset is performed by this verifier.' },
    engines: {},
    crossEngine: null,
    residualLimits: [
      'Scope is the runtime-account logical backup + restore-reconcile path on loopback test fixtures only; no production, container, CI or external-channel validation.',
      'Connections follow fixture URLs: plaintext loopback (tls=false / sslmode=disable). TLS certificate/hostname verification is separate evidence owned by tls01.',
      'Restore deliberately uses the fixture admin/migration identity; the least-privilege runtime account is never granted DDL and is used only for source snapshots, seed DML and np backup.',
      'Seed rows are synthetic and are inserted through the runtime account INSERT grant before the pre-backup snapshot; "source unchanged" is measured from that post-seed state and pre-seed row counts are recorded.',
      'Archive integrity is validated positively (gzip CRC, footer SHA-256, strict 8-table JSONL, np read-back). A corrupt/tampered-archive rejection test is not part of this evidence.',
      'Target databases created by this run are retained; no cleanup, drop, or reset is performed.',
      'Operational concerns outside this script: credential rotation/revocation, archive retention/off-host storage, encryption-at-rest, and backup scheduling/failure alerting.',
    ],
    assertions: [],
  };
  const ctx = { assertions: [], evidence, runId, runDir, outRoot };
  let topError = null;
  let npBin = null;

  try {
    let envStart;
    try {
      envStart = { fixtureEnv: statInfo(opts.fixtureEnv), tlsEnv: statInfo(opts.tlsEnv) };
    } catch (err) {
      throw new Error(`cannot stat env files: ${REDACT.redact(err.message)}`);
    }
    evidence.run.envFilesStart = envStart;
    log(`run ${runId} starting; out-root ${outRoot}`);
    log(`fixture env mtime ${envStart.fixtureEnv.mtime}; tls/runtime env mtime ${envStart.tlsEnv.mtime}`);

    const cfg = loadConfig(opts);
    evidence.config = describeConfig(cfg);
    check(ctx, 'config.loaded', true, 'runtime and admin/fixture database URLs loaded from sourced env files; loopback-only enforced');
    evidence.environment = {
      root: ROOT_DIR,
      node: process.version,
      platform: process.platform,
      packageVersion: readPackageVersion(),
      worktree: worktreeInfo(),
    };
    log(`worktree HEAD ${evidence.environment.worktree.head ?? 'null'}; dirty paths ${evidence.environment.worktree.dirtyPathCount ?? 'unknown'}`);

    const tools = checkTools(ctx, opts);
    MYSQL_BIN = tools.mysqlBin;
    PSQL_BIN = tools.psqlBin;
    evidence.environment.tools = tools.tools;

    const packageVersion = evidence.environment.packageVersion;
    if (opts.skipBuild) {
      if (!opts.npBin) throw new Error('--skip-build requires --np-bin');
      const provided = resolve(opts.npBin);
      if (!existsSync(provided)) throw new Error('--np-bin path does not exist');
      const buf = readFileSync(provided);
      evidence.binary = {
        source: 'provided (development only; --skip-build)',
        path: provided,
        pathRel: relative(ROOT_DIR, provided),
        sizeBytes: buf.length,
        sha256: sha256Hex(buf),
      };
      npBin = provided;
      check(ctx, 'binary.provided', true, 'using provided np binary (development mode; final evidence must use a fresh build)');
    } else {
      const build = buildBinary(tools.goBin, runDir, packageVersion);
      evidence.binary = {
        source: 'built-from-worktree',
        command: `go ${build.args.join(' ')}`,
        log: build.logRel,
        buildExitCode: build.status,
        buildStartedAt: build.startedAt,
        buildFinishedAt: build.finishedAt,
      };
      check(ctx, 'build.succeeded', build.status === 0, `fresh go build of apps/api-go/cmd/np succeeded (exit ${build.status})`);
      const buf = readFileSync(build.npPath);
      const modRes = spawnRaw(tools.goBin, ['version', '-m', build.npPath], { env: buildEnv() });
      evidence.binary.path = build.npPath;
      evidence.binary.pathRel = relative(runDir, build.npPath);
      evidence.binary.sizeBytes = buf.length;
      evidence.binary.sha256 = sha256Hex(buf);
      evidence.binary.goVersionM = sanitizeText(modRes.stdout, 6000);
      npBin = build.npPath;
      check(ctx, 'binary.sha256-recorded', /^[0-9a-f]{64}$/.test(evidence.binary.sha256), 'fresh np binary sha256 recorded');
    }
    log(`np binary ready: ${npBin === join(runDir, 'bin', 'np') ? 'bin/np' : npBin} (${evidence.binary.sha256})`);

    const seed = buildSeed();
    evidence.seed = {
      idBase: seed.idBase,
      tag: seed.tag,
      expectedRows: seed.expectedRows,
      totalRows: seed.totalRows,
      note: SEED_BASE_NOTE,
    };

    for (const engine of ['mysql', 'postgres']) {
      try {
        runEngine(engine, cfg, seed, runDir, npBin, ctx);
        addCheck(ctx, `${engine}.completed`, true, `${engine} backup/restore verification completed`, { fatal: false });
      } catch (err) {
        const eng = evidence.engines[engine] ?? (evidence.engines[engine] = { engine, startedAt: new Date().toISOString() });
        eng.ok = false;
        eng.error = sanitizeText(err.message, 2000);
        eng.finishedAt = new Date().toISOString();
        addCheck(ctx, `${engine}.completed`, false, `${engine} aborted: ${eng.error}`, { fatal: false });
        log(`=== ${engine}: FAIL (${eng.error}) ===`);
      }
    }

    const envEnd = { fixtureEnv: statInfo(opts.fixtureEnv), tlsEnv: statInfo(opts.tlsEnv) };
    evidence.run.envFilesEnd = envEnd;
    evidence.run.envFilesStable = envFilesStable(envStart, envEnd);
    check(ctx, 'config.env-files-stable', evidence.run.envFilesStable,
      evidence.run.envFilesStable ? 'fixture.env and tls.env unchanged (size, mtime, inode) throughout the run' : 'fixture.env or tls.env changed during the run; evidence is not tied to a stable fixture snapshot');

    const m = evidence.engines.mysql;
    const p = evidence.engines.postgres;
    if (m?.ok && p?.ok) {
      const tables = {};
      let ok = true;
      for (const spec of TABLES) {
        const name = spec.name;
        const ms = m.source.beforeBackup.tables[name];
        const ps = p.source.beforeBackup.tables[name];
        const ma = m.archive.tables[name];
        const pa = p.archive.tables[name];
        const mt = m.reconcile.tables[name].target;
        const pt = p.reconcile.tables[name].target;
        const sourceEqual = ms.count === ps.count && ms.digest === ps.digest;
        const archiveEqual = ma.count === pa.count && ma.digest === pa.digest;
        const targetEqual = mt.count === pt.count && mt.digest === pt.digest;
        tables[name] = { sourceEqual, archiveEqual, targetEqual };
        if (!sourceEqual || !archiveEqual || !targetEqual) ok = false;
      }
      evidence.crossEngine = {
        ok,
        note: 'same synthetic seed rows inserted into both engines; per-table counts and canonical digests are expected to be identical across MySQL and PostgreSQL',
        tables,
      };
      check(ctx, 'cross-engine.identical-tables', ok,
        ok ? 'MySQL and PostgreSQL source/archive/target counts and per-table digests are identical for the same seed' : 'cross-engine digest comparison differed');
    } else {
      evidence.crossEngine = { skipped: true, reason: 'one or both engines did not complete' };
    }
  } catch (err) {
    topError = REDACT.redact(err.message);
    addCheck(ctx, 'run.completed', false, `run aborted: ${topError}`, { fatal: false });
    log(`FAIL run aborted: ${topError}`);
  } finally {
    if (!topError) addCheck(ctx, 'run.completed', true, 'verifier reached evidence finalization', { fatal: false });
    evidence.finishedAt = new Date().toISOString();
    evidence.assertions = ctx.assertions;
    evidence.verdict = (ctx.assertions.length > 0
      && ctx.assertions.every((a) => a.ok)
      && evidence.engines.mysql?.ok === true
      && evidence.engines.postgres?.ok === true) ? 'PASS' : 'FAIL';
    const evidenceJsonPath = join(runDir, 'evidence.json');
    const evidenceMdPath = join(runDir, 'evidence.md');
    writeFileSync(evidenceJsonPath, `${JSON.stringify(evidence, null, 2)}\n`, 'utf8');
    try {
      writeFileSync(evidenceMdPath, buildMarkdown(evidence), 'utf8');
    } catch (err) {
      log(`note: could not write evidence.md (${REDACT.redact(err.message)})`);
    }
    updateLatest(outRoot, runDir);
    const failed = evidence.assertions.filter((a) => !a.ok);
    log(`verdict ${evidence.verdict}; assertions total=${evidence.assertions.length} failed=${failed.length}`);
    log(`evidence: ${evidenceJsonPath}`);
    log(`evidence: ${evidenceMdPath}`);
    if (failed.length > 0) {
      for (const f of failed) log(`failed ${f.id}: ${f.message}`);
    }
    process.exitCode = evidence.verdict === 'PASS' ? 0 : 1;
  }
}

main();
