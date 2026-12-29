// Compare Git-visible changes without touching the index or restoring user files.
import { execFileSync } from 'node:child_process';
import { lstatSync, readFileSync, readlinkSync } from 'node:fs';

function git(...args) {
  return execFileSync('git', ['--no-optional-locks', ...args], {
    encoding: 'utf8', maxBuffer: 32 * 1024 * 1024,
  });
}

function fingerprint(path) {
  const stat = lstatSync(path, { throwIfNoEntry: false });
  if (!stat) return 'missing';
  if (stat.isSymbolicLink()) return ['link', readlinkSync(path)];
  if (!stat.isFile() || /(^|\/)(\.env[^/]*|[^/]*\.db|dist|node_modules)(\/|$)/.test(path)) {
    return [stat.mode, stat.size, stat.mtimeMs];
  }
  return [stat.mode, git('hash-object', '--no-filters', '--', path).trim()];
}

function snapshot() {
  // A path can stay ' M' or '??' even as its contents change.
  const status = git('status', '--porcelain=v1', '--no-renames', '--untracked-files=all', '-z');
  const files = new Map();
  for (const row of status.split('\0')) {
    if (!row) continue;
    const path = row.slice(3);
    const staged = row[0] === ' ' || row[0] === '?' ? '' : git('--literal-pathspecs', 'ls-files', '-s', '-z', '--', path);
    files.set(path, JSON.stringify([row.slice(0, 2), staged, fingerprint(path)]));
  }
  return files;
}

const current = snapshot();
if (process.argv[2] === 'before') {
  // Build tools recreate these directories. Do not let them erase tracked edits.
  for (const path of current.keys()) {
    if (/^apps\/(api|web)\/dist\/|^apps\/api-go\/internal\/web\/(dist\/|embedmeta_gen\.go$)/.test(path)) {
      console.error('构建目录存在未提交改动，请先保留到安全位置：', JSON.stringify(path));
      process.exitCode = 1;
    }
  }
  process.stdout.write(JSON.stringify([...current]));
} else if (process.argv[2] === 'after') {
  const before = new Map(JSON.parse(readFileSync(0, 'utf8')));
  for (const path of new Set([...before.keys(), ...current.keys()])) {
    if (before.get(path) !== current.get(path)) {
      console.error('验证期间工作区发生变化，文件已保留：', JSON.stringify(path));
      process.exitCode = 1;
    }
  }
} else {
  throw new Error('expected before or after');
}
