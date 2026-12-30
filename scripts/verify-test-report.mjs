#!/usr/bin/env node
// Validate `go test -json` output for scripts/verify.sh.
//
// The gate is deliberately explicit: required leaves must be registered and
// PASS (not SKIP, not absent, not zero-case). A package that fails to build or
// any test/package failure fails the gate even when every listed leaf passed.
import { readFileSync, writeFileSync, mkdirSync } from 'node:fs';
import { dirname, resolve } from 'node:path';

function parseArgs(argv) {
  const out = { input: '', mode: 'sqlite', db: false, tls: false, out: '' };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === '--input') out.input = argv[++i] ?? '';
    else if (arg === '--mode') out.mode = argv[++i] ?? '';
    else if (arg === '--db') out.db = ['1', 'true', 'yes'].includes((argv[++i] ?? '').toLowerCase());
    else if (arg === '--tls') out.tls = ['1', 'true', 'yes'].includes((argv[++i] ?? '').toLowerCase());
    else if (arg === '--out') out.out = argv[++i] ?? '';
    else if (arg === '-h' || arg === '--help') {
      console.log('usage: verify-test-report.mjs --input <go-test-json> [--mode sqlite|real] [--db 1] [--tls 1] [--out report.json]');
      process.exit(0);
    } else {
      console.error(`[test-report] unknown argument: ${arg}`);
      process.exit(2);
    }
  }
  if (!out.input) {
    console.error('[test-report] --input is required');
    process.exit(2);
  }
  if (!['sqlite', 'real'].includes(out.mode)) {
    console.error(`[test-report] --mode must be sqlite or real, got ${JSON.stringify(out.mode)}`);
    process.exit(2);
  }
  if (out.mode === 'sqlite' && (out.db || out.tls)) {
    console.error('[test-report] --db/--tls require --mode real');
    process.exit(2);
  }
  return out;
}

const args = parseArgs(process.argv.slice(2));
const PKG_DB = 'internal/db';
const PKG_BACKUP = 'internal/dbbackup';

const SQLITE_DB = [
  'TestMigrateEmbeddedFileChecksums',
  'TestMigrateInjectedFailureRollsBack',
  'TestRound2NodeInteropEmbeddedMigrationsMatchBaseline',
  'TestRound2SQLiteUnknownVersionRejected',
  'TestRound2SQLiteChecksumDriftAndUnfinishedRejected',
  'TestRound2SQLiteRecoveryRejectsNonInterruptedStates',
  'TestRound2SQLiteKillRecoveryAndRetry',
  'TestRound2SQLiteFailureRollsBackWholeTransactionAndRetries',
  'TestRound2RecoveryObjectExtraction',
];

// SQLite-only backup tests that execute without any remote database variables.
// The cross-engine acceptance tests (TestBackupRestoreAcrossEngines, .../sqlite)
// are gated on a complete remote test plan and are required in --mode real
// (where the sqlite subtest runs alongside mysql/postgres), not here.
const SQLITE_BACKUP = [
  'TestExportAndImportAPIBasics',
  'TestExportRejectsInvalidSource',
  'TestLargeTableRoundTripSQLite',
  'TestLegacyV1ImportGate',
  // Legacy manifest parsing/validation and its import gate are SQLite-only and
  // run in the regular `go test ./...` pass.
  'TestParseLegacyManifest',
  'TestValidateLegacyManifest',
  'TestLegacyManifestImportGate',
  // Air-gapped backup preflight contract: missing remote variables and wrong
  // engine/unsafe targets must refuse before touching any server.
  'TestBackupPreflightRequiresAllRemoteVariables',
  'TestBackupPreflightRejectsWrongEngineUnsafeTargets',
];

// CLI-level regression gates for legacy manifest policy, credential
// redaction, restore/backup and data migration. Every leaf below is
// deterministic and passes with no remote database env.
const CLI_SQLITE = [
  'TestRound2CLILegacyV1Policy',
  'TestCommandDatabaseErrorsDoNotLeakSyntheticCredentials',
  'TestRound2CLIDoesNotLeakDynamicCredentials',
  'TestRound2CLIBackupRefusalsAndVerification',
  'TestRound2BackupAndRestoreFourGroups',
  'TestRound2BackupFileReaderErrorsAndResourceRelease',
  'TestRound2CLIRestoreRejectsInvalidBackupsBeforeTarget',
  'TestRound2CLIRestorePreflightAndSafetySnapshots',
  'TestRound2CLIRestoreImportStatesAndSnapshotRecovery',
  'TestRound2CLIRestoreApplyMigrationFailureKeepsSnapshot',
  'TestRound2CLIMigrateDataPreflightAndSameSource',
  'TestRound2CLIMigrateDataSpoolPermissionsAndCleanup',
  'TestRound2CLIMigrateDataSuccess',
  'TestRound2CLIMigrateDataImportStatesAndSnapshotRecovery',
  'TestRound2CLIMigrateDataApplyMigrationFailureKeepsSnapshot',
];

// Real-database CLI gates: the `np` binary migrates the 931-row, 8-table
// SQLite fixture into fresh MySQL and PostgreSQL targets through both
// `backup`/`restore` and `migrate-data`, including refusal, insert-failure
// rollback with retained safety snapshot, recovery and final digest equality.
const CLI_REAL = [
  'TestRound2CrossEngine931CLIBackupRestore/mysql',
  'TestRound2CrossEngine931CLIBackupRestore/postgres',
  'TestRound2CrossEngine931CLIMigrateData/mysql',
  'TestRound2CrossEngine931CLIMigrateData/postgres',
];

// Real database leaves. The integration URL/account is disposable and may
// create fresh databases; runtime/TLS fixtures are provisioned separately.
const DB_REAL = [
  'TestDialectIntegration/mysql',
  'TestDialectIntegration/postgres',
  'TestRuntimeLeastPrivilege/mysql',
  'TestRuntimeLeastPrivilege/postgres',
  'TestRound2RemoteMigrationHistorySafety/mysql',
  'TestRound2RemoteMigrationHistorySafety/postgres',
  'TestRound2RemoteRolledBackRetrySemantics/mysql',
  'TestRound2RemoteRolledBackRetrySemantics/postgres',
  'TestRound2RemoteMySQLPartialDDLAndRecovery',
  'TestRound2RemotePostgresFailureRollsBackAndRetries',
  'TestRound2RemoteMySQLServerErrorClassification',
  'TestRound2RemoteMySQLKillRecovery',
  'TestRound2RemotePostgresKillRecovery',
];

const BACKUP_REAL = [
  'TestBackupRestoreAcrossEngines/sqlite',
  'TestBackupRestoreAcrossEngines/mysql',
  'TestBackupRestoreAcrossEngines/postgres',
  'TestImportRefusesNonEmptyTargetWithoutReset/sqlite',
  'TestImportRefusesNonEmptyTargetWithoutReset/mysql',
  'TestImportRefusesNonEmptyTargetWithoutReset/postgres',
  'TestRound2NonAtomicImportStates/sqlite/invalid_target_schema_rejected_before_writes',
  'TestRound2NonAtomicImportStates/sqlite/before_commit_failure_preserves_target',
  'TestRound2NonAtomicImportStates/sqlite/insert_failure_after_partial_writes_preserves_target',
  'TestRound2NonAtomicImportStates/sqlite/commit_error_after_real_commit_reports_commit_unknown_and_recovers',
  'TestRound2NonAtomicImportStates/sqlite/commit_error_after_rollback_reports_commit_unknown',
  'TestRound2NonAtomicImportStates/sqlite/rollback_failure_reports_unknown_and_preserves_cause',
  'TestRound2NonAtomicImportStates/mysql/invalid_target_schema_rejected_before_writes',
  'TestRound2NonAtomicImportStates/mysql/before_commit_failure_preserves_target',
  'TestRound2NonAtomicImportStates/mysql/insert_failure_after_partial_writes_preserves_target',
  'TestRound2NonAtomicImportStates/mysql/commit_error_after_real_commit_reports_commit_unknown_and_recovers',
  'TestRound2NonAtomicImportStates/mysql/commit_error_after_rollback_reports_commit_unknown',
  'TestRound2NonAtomicImportStates/mysql/rollback_failure_reports_unknown_and_preserves_cause',
  'TestRound2NonAtomicImportStates/mysql/mysql_post_commit_alter_failure_reports_committed_incomplete',
  'TestRound2NonAtomicImportStates/postgres/invalid_target_schema_rejected_before_writes',
  'TestRound2NonAtomicImportStates/postgres/before_commit_failure_preserves_target',
  'TestRound2NonAtomicImportStates/postgres/insert_failure_after_partial_writes_preserves_target',
  'TestRound2NonAtomicImportStates/postgres/commit_error_after_real_commit_reports_commit_unknown_and_recovers',
  'TestRound2NonAtomicImportStates/postgres/commit_error_after_rollback_reports_commit_unknown',
  'TestRound2NonAtomicImportStates/postgres/rollback_failure_reports_unknown_and_preserves_cause',
  'TestRound2ExportRejectsInvalidSourceOnRealEngines/sqlite',
  'TestRound2ExportRejectsInvalidSourceOnRealEngines/mysql',
  'TestRound2ExportRejectsInvalidSourceOnRealEngines/postgres',
  'TestLegacyV1ImportGateAcrossEngines/sqlite',
  'TestLegacyV1ImportGateAcrossEngines/mysql',
  'TestLegacyV1ImportGateAcrossEngines/postgres',
  'TestRound2CrossEngine931StrictV2Reset/mysql',
  'TestRound2CrossEngine931StrictV2Reset/postgres',
  'TestRound2CrossEngine931LegacyV1/mysql',
  'TestRound2CrossEngine931LegacyV1/postgres',
];

// TLS tests have one subtest per engine; each subtest asserts GOOD, BAD_CA,
// BAD_HOST and PLAIN against real servers. Requiring the engine leaf is
// therefore equivalent to requiring all four TLS cases for that engine.
const TLS_REAL = ['TestTLSVerificationIntegration/mysql', 'TestTLSVerificationIntegration/postgres'];

const groups = [
  { name: 'sqlite', pkg: PKG_DB, leaves: SQLITE_DB, active: true },
  { name: 'sqliteBackup', pkg: PKG_BACKUP, leaves: SQLITE_BACKUP, active: true },
  { name: 'cli', pkg: 'cmd/np', leaves: CLI_SQLITE, active: args.mode === 'sqlite' },
  { name: 'cliReal', pkg: 'cmd/np', leaves: CLI_REAL, active: args.mode === 'real' && args.db },
  { name: 'db', pkg: PKG_DB, leaves: DB_REAL, active: args.mode === 'real' && args.db },
  { name: 'backup', pkg: PKG_BACKUP, leaves: BACKUP_REAL, active: args.mode === 'real' && args.db },
  { name: 'tls', pkg: PKG_DB, leaves: TLS_REAL, active: args.mode === 'real' && args.tls },
];

const raw = readFileSync(args.input, 'utf8');
const lines = raw.split(/\r?\n/);
const tests = new Map(); // `${pkg}|${test}` -> { package, test, action }
const packages = new Map(); // pkg -> action
const failures = [];
const skipCounts = new Map();
const parseErrors = [];
let testsPassed = 0;
let testsFailed = 0;
let testsSkipped = 0;
let packagesPassed = 0;
let packagesFailed = 0;

for (let i = 0; i < lines.length; i += 1) {
  const line = lines[i].trim();
  if (!line) continue;
  let event;
  try {
    event = JSON.parse(line);
  } catch {
    parseErrors.push({ line: i + 1, text: line.slice(0, 240) });
    continue;
  }
  if (typeof event !== 'object' || event === null) continue;
  if (event.Action === 'build-fail') {
    failures.push({ kind: 'build-fail', package: event.Package ?? event.ImportPath ?? '<unknown>', test: null });
    continue;
  }
  if (event.Test) {
    if (event.Action === 'pass' || event.Action === 'fail' || event.Action === 'skip') {
      const key = `${event.Package}|${event.Test}`;
      tests.set(key, { package: event.Package, test: event.Test, action: event.Action });
    }
  } else if (event.Package) {
    if (event.Action === 'pass' || event.Action === 'fail' || event.Action === 'skip') {
      packages.set(event.Package, event.Action);
    }
  }
}

for (const row of tests.values()) {
  if (row.action === 'pass') testsPassed += 1;
  else if (row.action === 'fail') {
    testsFailed += 1;
    failures.push({ kind: 'test-fail', package: row.package, test: row.test });
  } else if (row.action === 'skip') {
    testsSkipped += 1;
    skipCounts.set(row.package, (skipCounts.get(row.package) ?? 0) + 1);
  }
}
for (const [pkg, action] of packages) {
  if (action === 'pass') packagesPassed += 1;
  else if (action === 'fail') {
    packagesFailed += 1;
    failures.push({ kind: 'package-fail', package: pkg, test: null });
  }
}
for (const parseError of parseErrors) failures.push({ kind: 'non-json-line', ...parseError });

function packageSuffix(pkg) {
  return pkg.endsWith(`/${PKG_DB}`) || pkg.endsWith(`/${PKG_BACKUP}`) ? pkg.slice(pkg.lastIndexOf('/', pkg.lastIndexOf('/') - 1) + 1) : pkg;
}
function testRow(leaf) {
  const matches = [];
  for (const row of tests.values()) {
    if (row.test === leaf) matches.push(row);
  }
  // Prefer the expected package when the leaf name happens to be reused.
  return matches;
}

const required = [];
const missing = [];
const skippedRequired = [];
const groupResults = {};
for (const group of groups) {
  if (!group.active) {
    groupResults[group.name] = { active: false, required: group.leaves.length, passed: 0 };
    continue;
  }
  let passed = 0;
  for (const leaf of group.leaves) {
    const key = `${PKG_DB}|${group.pkg}|${leaf}`;
    required.push(key);
    const rows = testRow(leaf).filter((row) => row.package === group.pkg || row.package.endsWith(`/${group.pkg}`));
    const row = rows.find((r) => r.action === 'pass') ?? rows[0];
    if (!row) {
      missing.push({ group: group.name, package: group.pkg, leaf });
    } else if (row.action === 'skip') {
      skippedRequired.push({ group: group.name, package: group.pkg, leaf });
    } else if (row.action === 'pass') {
      passed += 1;
    }
    // fail is already captured in failures.
  }
  groupResults[group.name] = { active: true, required: group.leaves.length, passed };
}

// Only packages whose group is active in this mode must appear in the test
// input; tls-only real mode does not run cmd/np and must not report it absent.
const requiredPackages = [...new Set(groups.filter((group) => group.active).map((group) => group.pkg))];
for (const pkg of requiredPackages) {
  const entries = [...packages.entries()].filter(([name]) => name === pkg || name.endsWith(`/${pkg}`));
  if (entries.length === 0) failures.push({ kind: 'required-package-absent', package: pkg, test: null });
}

const requiredTotal = Object.values(groupResults).reduce((sum, g) => sum + (g.active ? g.required : 0), 0);
const requiredPassed = Object.values(groupResults).reduce((sum, g) => sum + (g.active ? g.passed : 0), 0);
const ok = failures.length === 0 && missing.length === 0 && skippedRequired.length === 0 && requiredTotal > 0;

const report = {
  ok,
  mode: args.mode,
  dbRequired: args.mode === 'real' && args.db,
  tlsRequired: args.mode === 'real' && args.tls,
  input: resolve(args.input),
  requiredTotal,
  requiredPassed,
  groups: groupResults,
  missing,
  skippedRequired,
  failures,
  totals: {
    testsPassed,
    testsFailed,
    testsSkipped,
    packagesPassed,
    packagesFailed,
    packagesSeen: packages.size,
    skippedByPackage: Object.fromEntries(skipCounts),
  },
};

if (args.out) {
  mkdirSync(dirname(resolve(args.out)), { recursive: true });
  writeFileSync(args.out, `${JSON.stringify(report, null, 2)}\n`, 'utf8');
}

const groupSummary = Object.entries(groupResults)
  .map(([name, g]) => `${name}=${g.passed}/${g.active ? g.required : 'off'}`)
  .join(' ');
console.log(
  `[test-report] ${ok ? 'PASS' : 'FAIL'} required leaves=${requiredPassed}/${requiredTotal} (${groupSummary}) tests: pass=${testsPassed} fail=${testsFailed} skip=${testsSkipped} packages: pass=${packagesPassed} fail=${packagesFailed}`,
);
if (missing.length > 0) {
  console.error(`[test-report] missing required leaves (${missing.length}):`);
  for (const item of missing) console.error(`[test-report]   ${item.package} ${item.leaf} [${item.group}]`);
}
if (skippedRequired.length > 0) {
  console.error(`[test-report] required leaves were SKIPPED (${skippedRequired.length}):`);
  for (const item of skippedRequired) console.error(`[test-report]   ${item.package} ${item.leaf} [${item.group}]`);
}
if (failures.length > 0) {
  console.error(`[test-report] failures (${failures.length}):`);
  for (const item of failures) {
    console.error(`[test-report]   ${item.kind} ${item.package}${item.test ? ` ${item.test}` : ''}${item.text ? `: ${item.text}` : ''}`);
  }
}
process.exit(ok ? 0 : 1);
