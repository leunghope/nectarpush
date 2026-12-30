// Private location for the Playwright root session state. The file contains a
// live root cookie, so keep it inside a current-user-only directory and create
// the file with owner-only permissions even on hosts with a shared /tmp.
import { chmodSync, lstatSync, mkdirSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const uid = typeof process.getuid === 'function' ? process.getuid() : 'default';
export const ROOT_STATE_DIR = join(tmpdir(), `nectarpush-e2e-state-${uid}`);
export const ROOT_STATE = join(ROOT_STATE_DIR, 'root.json');

/** Create/chmod the private state directory and drop any stale state file. */
export function prepareRootStateDir() {
  let info = null;
  try {
    info = lstatSync(ROOT_STATE_DIR);
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
  }
  if (info && (info.isSymbolicLink() || !info.isDirectory())) {
    throw new Error(`E2E root state path ${ROOT_STATE_DIR} must be a real private directory`);
  }
  mkdirSync(ROOT_STATE_DIR, { recursive: true, mode: 0o700 });
  info = lstatSync(ROOT_STATE_DIR);
  if (info.isSymbolicLink() || !info.isDirectory()) {
    throw new Error(`E2E root state path ${ROOT_STATE_DIR} must be a real private directory`);
  }
  chmodSync(ROOT_STATE_DIR, 0o700);
  rmSync(ROOT_STATE, { force: true });
}

/** Restrict the storage-state file written by auth.setup.ts to its owner. */
export function secureRootStateFile() {
  chmodSync(ROOT_STATE, 0o600);
}

/** Remove the root session file and its private directory after a run. */
export function removeRootState() {
  rmSync(ROOT_STATE, { force: true });
  rmSync(ROOT_STATE_DIR, { recursive: true, force: true });
}
