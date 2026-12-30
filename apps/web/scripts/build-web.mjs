// Build the Web app into a fresh dist/ and write .np-build-manifest.json.
//
// `make -C apps/api-go build` validates this manifest (paths, sizes, hashes and
// build-round timestamps) before embedding the output, so an empty, partial,
// stale or tampered dist can never silently pass as a built frontend.
import { spawnSync } from 'node:child_process';
import { createHash, randomUUID } from 'node:crypto';
import {
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
} from 'node:fs';
import { dirname, join, relative, resolve, sep } from 'node:path';
import { fileURLToPath } from 'node:url';

const WEB_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const DIST = resolve(WEB_ROOT, 'dist');
const MANIFEST = '.np-build-manifest.json';
const PLACEHOLDER = '.gitkeep';

function fail(message) {
  throw new Error(`[build-web] ${message}`);
}

function parseRoundStart() {
  const raw = process.env.NP_BUILD_STARTED_AT_MS?.trim();
  if (!raw) return null;
  if (!/^\d+$/.test(raw)) fail(`NP_BUILD_STARTED_AT_MS must be epoch milliseconds, got ${JSON.stringify(process.env.NP_BUILD_STARTED_AT_MS)}`);
  const value = Number(raw);
  if (!Number.isSafeInteger(value) || value <= 0) fail('NP_BUILD_STARTED_AT_MS is out of range');
  return value;
}

function run(command, args) {
  const result = spawnSync(command, args, {
    cwd: WEB_ROOT,
    env: process.env,
    stdio: 'inherit',
    shell: process.platform === 'win32',
  });
  if (result.error) fail(`failed to run ${command}: ${result.error.message}`);
  if (result.status !== 0) fail(`${command} ${args.join(' ')} exited with code ${result.status}`);
}

function listFiles(dir) {
  const files = [];
  const walk = (current) => {
    for (const entry of readdirSync(current, { withFileTypes: true })) {
      const abs = join(current, entry.name);
      if (entry.isSymbolicLink()) fail(`dist must not contain symlinks: ${abs}`);
      if (entry.isDirectory()) {
        walk(abs);
      } else if (entry.isFile()) {
        const rel = relative(dir, abs).split(sep).join('/');
        files.push(rel);
      } else {
        fail(`dist contains a non-regular file: ${abs}`);
      }
    }
  };
  walk(dir);
  return files.sort();
}

function sha256(data) {
  return createHash('sha256').update(data).digest('hex');
}

function validateBuiltDist(root) {
  const payload = [];
  const byPath = new Map();
  for (const rel of listFiles(root)) {
    if (rel === MANIFEST || rel === PLACEHOLDER) continue;
    const data = readFileSync(join(root, ...rel.split('/')));
    if (data.length === 0) fail(`built file ${rel} is empty`);
    const entry = { path: rel, size: data.length, sha256: sha256(data) };
    payload.push(entry);
    byPath.set(rel, entry);
  }
  if (payload.length === 0) fail('dist contains no built files');
  const index = byPath.get('index.html');
  if (!index) fail('dist has no non-empty index.html');
  const html = readFileSync(join(root, 'index.html'), 'utf8');
  if (!html.includes('root')) fail('index.html does not look like the SPA document (missing root mount)');
  const refPattern = /(?:src|href)\s*=\s*["']((?:\.\/|\/)?assets\/[^"'?#]+)["']/gi;
  const refs = [...html.matchAll(refPattern)].map((m) => m[1]);
  if (refs.length === 0) fail('index.html references no built assets/ files');
  for (const ref of refs) {
    const rel = ref.replace(/^\.\//, '').replace(/^\//, '');
    if (!byPath.has(rel)) fail(`index.html references missing or empty asset ${JSON.stringify(rel)}`);
  }
  return payload;
}

function digestFiles(files) {
  const hash = createHash('sha256');
  for (const file of [...files].sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0))) {
    hash.update(`${file.path}\0${file.size}\0${file.sha256}\n`);
  }
  return hash.digest('hex');
}

const roundStart = parseRoundStart();
const round = process.env.NP_BUILD_ROUND?.trim() || '';
const startedAtMs = Date.now();
if (roundStart !== null && startedAtMs < roundStart) {
  fail('system clock predates NP_BUILD_STARTED_AT_MS; refusing to fabricate a build timestamp');
}

try {
  // Never reuse a previous dist: remove it before running tsc/Vite.
  rmSync(DIST, { recursive: true, force: true });
  mkdirSync(DIST, { recursive: true });
  run('pnpm', ['exec', 'tsc', '-b']);
  run('pnpm', ['exec', 'vite', 'build']);

  if (!existsSync(join(DIST, 'index.html'))) fail('Vite build produced no index.html');
  const files = validateBuiltDist(DIST);
  const finishedAtMs = Date.now();
  const manifest = {
    schema: 1,
    buildId: randomUUID(),
    startedAtMs,
    finishedAtMs,
    files,
    digest: digestFiles(files),
  };
  if (round) manifest.round = round;
  if (roundStart !== null) manifest.roundStartedAtMs = roundStart;
  writeFileSync(join(DIST, MANIFEST), `${JSON.stringify(manifest, null, 2)}\n`, 'utf8');
  const totalBytes = files.reduce((sum, f) => sum + f.size, 0);
  console.log(
    `[build-web] built ${files.length} file(s), ${totalBytes} bytes, digest sha256:${manifest.digest}, build ${manifest.buildId}` +
      `${round ? `, round ${round}` : ''} (${finishedAtMs - startedAtMs} ms)`,
  );
} catch (error) {
  // A failed build must not leave a half-built dist that a later step could
  // mistake for fresh output.
  rmSync(DIST, { recursive: true, force: true });
  const message = error instanceof Error ? error.message : String(error);
  console.error(message);
  process.exit(1);
}
