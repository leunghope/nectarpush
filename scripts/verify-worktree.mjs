// Worktree and generated-artifact guard for scripts/verify.sh.
//
// Default policy: verification requires a clean git-visible worktree. A dirty
// worktree fails before any expensive step, with the dirty paths listed.
//
// Controlled mode: NP_VERIFY_ALLOW_DIRTY=1 (or `before --allow-dirty`) is for
// in-progress review trees. It lists every pre-existing dirty path, snapshots
// their fingerprints, and still fails if verification changes that state (new
// dirty path, content change, deletion, or staging change). Generated build
// artifacts are gitignored, so they never mask dirty source changes.
//
// `check-generated` separately proves the Web dist, generated embed metadata
// and Go binary all belong to the same build round / manifest.
import { execFileSync, spawnSync } from 'node:child_process';
import { existsSync, lstatSync, readFileSync, readlinkSync } from 'node:fs';
import { createHash } from 'node:crypto';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const args = process.argv.slice(2);
const mode = args[0];
const allowDirty = process.env.NP_VERIFY_ALLOW_DIRTY === '1' || args.includes('--allow-dirty');

function git(...gitArgs) {
  return execFileSync('git', ['--no-optional-locks', ...gitArgs], {
    cwd: ROOT,
    encoding: 'utf8',
    maxBuffer: 64 * 1024 * 1024,
  });
}

function fingerprint(path) {
  const full = join(ROOT, path);
  const stat = lstatSync(full, { throwIfNoEntry: false });
  if (!stat) return 'missing';
  if (stat.isSymbolicLink()) return ['link', readlinkSync(full)];
  if (!stat.isFile()) return [stat.mode, stat.size, Math.trunc(stat.mtimeMs)];
  // Sensitive or database-like paths: never hash content into git objects.
  if (/(^|\/)(\.env[^/]*|[^/]*\.(db|sqlite|sqlite3)|node_modules)(\/|$)/.test(path)) {
    return [stat.mode, stat.size, Math.trunc(stat.mtimeMs)];
  }
  return ['sha', git('hash-object', '--no-filters', '--', path).trim()];
}

function snapshot() {
  const status = git('status', '--porcelain=v1', '--no-renames', '--untracked-files=all', '-z');
  const rows = [];
  for (const row of status.split('\0')) {
    if (!row) continue;
    const xy = row.slice(0, 2);
    const path = row.slice(3);
    rows.push({ path, xy, fingerprint: fingerprint(path) });
  }
  rows.sort((a, b) => a.path.localeCompare(b.path));
  return rows;
}

function printDirty(rows, stream = process.stderr) {
  for (const row of rows) stream.write(`[worktree]   ${row.xy} ${row.path}\n`);
}

function before() {
  const rows = snapshot();
  if (rows.length > 0) {
    if (!allowDirty) {
      process.stderr.write(
        `[worktree] FAIL: working tree is dirty (${rows.length} git-visible path(s)); verification requires a clean worktree by default.\n`,
      );
      printDirty(rows, process.stderr);
      process.stderr.write(
        '[worktree] Commit/stash the changes, or use the controlled dirty-tree mode:\n' +
          '[worktree]   NP_VERIFY_ALLOW_DIRTY=1 bash scripts/verify.sh ...\n' +
          '[worktree] Controlled mode lists the dirty paths, snapshots them, and still verifies build artifacts and embedded Web consistency.\n',
      );
      process.exit(1);
    }
    process.stderr.write(
      `[worktree] NP_VERIFY_ALLOW_DIRTY=1 controlled dirty-tree mode: ${rows.length} pre-existing change(s) listed and snapshotted:\n`,
    );
    printDirty(rows, process.stderr);
  } else {
    process.stderr.write('[worktree] working tree clean\n');
  }
  process.stdout.write(JSON.stringify({ allowDirty, rows }) + '\n');
}

function after() {
  let beforeState;
  try {
    beforeState = JSON.parse(readFileSync(0, 'utf8'));
  } catch (error) {
    process.stderr.write(`[worktree] FAIL: cannot parse before-snapshot: ${error instanceof Error ? error.message : String(error)}\n`);
    process.exit(1);
  }
  const beforeRows = Array.isArray(beforeState.rows) ? beforeState.rows : [];
  const current = snapshot();
  const beforeMap = new Map(beforeRows.map((row) => [row.path, JSON.stringify(row)]));
  const currentMap = new Map(current.map((row) => [row.path, JSON.stringify(row)]));
  const changes = [];
  for (const path of [...new Set([...beforeMap.keys(), ...currentMap.keys()])].sort()) {
    if (beforeMap.get(path) !== currentMap.get(path)) {
      changes.push({
        path,
        before: beforeMap.has(path) ? JSON.parse(beforeMap.get(path)) : null,
        after: currentMap.has(path) ? JSON.parse(currentMap.get(path)) : null,
      });
    }
  }
  if (changes.length > 0) {
    process.stderr.write(`[worktree] FAIL: verification changed git-visible state for ${changes.length} path(s):\n`);
    for (const change of changes) {
      const beforeDesc = change.before ? `${change.before.xy}:${JSON.stringify(change.before.fingerprint)}` : 'absent';
      const afterDesc = change.after ? `${change.after.xy}:${JSON.stringify(change.after.fingerprint)}` : 'absent';
      process.stderr.write(`[worktree]   ${change.path} (before=${beforeDesc} after=${afterDesc})\n`);
    }
    process.stderr.write('[worktree] Modified files were left untouched. Restore them or update the expected dirty baseline.\n');
    process.exit(1);
  }
  process.stderr.write(
    `[worktree] git-visible state unchanged during verification (${current.length} pre-existing dirty path(s), mode=${beforeState.allowDirty ? 'controlled-dirty' : 'strict-clean'})\n`,
  );
}

function fail(message) {
  process.stderr.write(`[worktree] FAIL: ${message}\n`);
  process.exit(1);
}

function checkGenerated() {
  const distDir = join(ROOT, 'apps/web/dist');
  const manifestPath = join(distDir, '.np-build-manifest.json');
  if (!existsSync(manifestPath)) fail(`Web build manifest missing: ${manifestPath}; rebuild with pnpm --filter web build in this round`);
  let manifest;
  try {
    manifest = JSON.parse(readFileSync(manifestPath, 'utf8'));
  } catch (error) {
    fail(`cannot parse ${manifestPath}: ${error instanceof Error ? error.message : String(error)}`);
  }
  if (manifest?.schema !== 1 || typeof manifest.digest !== 'string' || !/^[0-9a-f]{64}$/.test(manifest.digest)) {
    fail('Web build manifest has invalid schema or digest');
  }
  if (typeof manifest.buildId !== 'string' || !manifest.buildId) fail('Web build manifest has no buildId');
  if (!Array.isArray(manifest.files) || manifest.files.length === 0) fail('Web build manifest lists no built files');
  if (!manifest.files.some((file) => file?.path === 'index.html')) fail('Web build manifest does not list index.html');
  const expectedRound = process.env.NP_VERIFY_EXPECT_ROUND ?? '';
  if (expectedRound && manifest.round !== expectedRound) {
    fail(`Web build manifest round is ${JSON.stringify(manifest.round ?? '')}, expected this verification round ${JSON.stringify(expectedRound)}; refusing stale artifacts`);
  }
  const expectedStartedAtRaw = process.env.NP_VERIFY_EXPECT_ROUND_STARTED_AT_MS ?? '';
  let expectedStartedAt = -1;
  if (expectedStartedAtRaw) {
    if (!/^[0-9]{13}$/.test(expectedStartedAtRaw)) {
      fail(`NP_VERIFY_EXPECT_ROUND_STARTED_AT_MS must be a 13-digit epoch-millisecond timestamp, got ${JSON.stringify(expectedStartedAtRaw)}`);
    }
    expectedStartedAt = Number(expectedStartedAtRaw);
    if (manifest.roundStartedAtMs !== expectedStartedAt) {
      fail(
        `Web build manifest roundStartedAtMs is ${JSON.stringify(manifest.roundStartedAtMs ?? null)}, expected current round start ${expectedStartedAt}; refusing stale artifacts`,
      );
    }
  }

  // Re-run the authoritative manifest verifier (hash/size/round/mtime checks).
  const genmeta = spawnSync(
    'go',
    [
      'run',
      './internal/web/genmeta',
      'verify',
      '--source',
      '../web/dist',
      ...(expectedRound ? ['--round', expectedRound] : []),
      ...(expectedStartedAt >= 0 ? ['--not-older-than', String(expectedStartedAt)] : []),
    ],
    {
    cwd: join(ROOT, 'apps/api-go'),
    env: (() => {
      const env = { ...process.env };
      delete env.GOROOT;
      return env;
    })(),
    encoding: 'utf8',
    maxBuffer: 32 * 1024 * 1024,
    },
  );
  if (genmeta.error || genmeta.status !== 0) {
    const detail = `${genmeta.stderr ?? ''}${genmeta.stdout ?? ''}${genmeta.error?.message ?? ''}`.trim();
    fail(`genmeta verify failed: ${detail || `exit ${genmeta.status}`}`);
  }
  const genmetaLine = (genmeta.stdout ?? '').trim().split('\n').pop() ?? '';
  if (!genmetaLine.includes(`sha256:${manifest.digest}`)) {
    fail(`genmeta verify output does not confirm manifest digest ${manifest.digest}: ${genmetaLine}`);
  }

  // Generated embed metadata must carry the exact same digest/build/count.
  const embedMetaPath = join(ROOT, 'apps/api-go/internal/web/embedmeta_gen.go');
  if (!existsSync(embedMetaPath)) fail(`generated embed metadata missing: ${embedMetaPath}; rebuild with make -C apps/api-go build`);
  const embedMeta = readFileSync(embedMetaPath, 'utf8');
  const digestMatch = /WebDigest:\s*"([0-9a-f]{64})"/.exec(embedMeta);
  const buildMatch = /BuildID:\s*"([^"]+)"/.exec(embedMeta);
  const filesMatch = /Files:\s*(\d+)/.exec(embedMeta);
  if (!digestMatch || digestMatch[1] !== manifest.digest) {
    fail(`embedmeta_gen.go WebDigest ${digestMatch?.[1] ?? '<missing>'} does not match Web manifest digest ${manifest.digest}; rebuild in this round`);
  }
  if (!buildMatch || buildMatch[1] !== manifest.buildId) {
    fail(`embedmeta_gen.go BuildID ${buildMatch?.[1] ?? '<missing>'} does not match Web manifest buildId ${manifest.buildId}; rebuild in this round`);
  }
  if (!filesMatch || Number(filesMatch[1]) !== manifest.files.length) {
    fail(`embedmeta_gen.go Files ${filesMatch?.[1] ?? '<missing>'} does not match manifest file count ${manifest.files.length}; rebuild in this round`);
  }
  if (typeof manifest.round === 'string' && manifest.round) {
    if (!embedMeta.includes(`Round:`) || !embedMeta.includes(`"${manifest.round}"`)) {
      fail(`embedmeta_gen.go does not record manifest round ${JSON.stringify(manifest.round)}; rebuild in this round`);
    }
  }

  // The Go binary must actually embed the current Web build (digest and buildId
  // are present in embedded build metadata; a stale binary cannot contain them).
  const binaryPath = join(ROOT, 'apps/api-go/bin/np');
  if (!existsSync(binaryPath)) fail(`Go binary missing: ${binaryPath}; rebuild with make -C apps/api-go build`);
  const binary = readFileSync(binaryPath);
  if (binary.length === 0) fail(`Go binary is empty: ${binaryPath}`);
  if (!binary.includes(Buffer.from(manifest.digest, 'utf8'))) {
    fail(`Go binary ${binaryPath} does not contain current Web digest ${manifest.digest}; stale binary refused`);
  }
  if (!binary.includes(Buffer.from(manifest.buildId, 'utf8'))) {
    fail(`Go binary ${binaryPath} does not contain current Web buildId ${manifest.buildId}; stale binary refused`);
  }
  const binarySha = createHash('sha256').update(binary).digest('hex');
  process.stdout.write(
    `[worktree] generated artifacts consistent: manifest=${manifestPath} digest=sha256:${manifest.digest} buildId=${manifest.buildId} round=${JSON.stringify(manifest.round ?? '')} roundStartedAtMs=${manifest.roundStartedAtMs ?? '<none>'} files=${manifest.files.length} binarySha256=${binarySha} binaryBytes=${binary.length} genmeta="${genmetaLine}"\n`,
  );
}

if (mode === 'before') before();
else if (mode === 'after') after();
else if (mode === 'check-generated') checkGenerated();
else {
  process.stderr.write('usage: verify-worktree.mjs before [--allow-dirty] | after | check-generated\n');
  process.exit(2);
}
