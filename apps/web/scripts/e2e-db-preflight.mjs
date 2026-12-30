#!/usr/bin/env node
// Preflight isolation gate for verify.sh before any build, Playwright launch or
// database operation. Validates every declared external E2E round target:
// disposable database name, pairwise-distinct rounds and no overlap with
// same-engine NP_TEST/NP_INTEGRATION/NP_RUNTIME databases.
import { assertE2eVerifyRoundIsolation } from './e2e-db-config.mjs';

function parseArgs(argv) {
  let engines = 'mysql,postgres';
  let rounds = 3;
  for (let index = 0; index < argv.length; index += 1) {
    const arg = argv[index];
    if (arg === '--engines') {
      engines = argv[index + 1] ?? '';
      index += 1;
    } else if (arg === '--rounds') {
      rounds = Number(argv[index + 1]);
      index += 1;
    } else {
      throw new Error(`unknown argument ${JSON.stringify(arg)}; expected --engines <csv> and --rounds <n>`);
    }
  }
  return { engines: engines.split(',').map((engine) => engine.trim()).filter(Boolean), rounds };
}

let options;
try {
  options = parseArgs(process.argv.slice(2));
  assertE2eVerifyRoundIsolation(process.env, options);
} catch (error) {
  console.error(`[e2e-preflight] ${error instanceof Error ? error.message : String(error)}`);
  process.exit(1);
}
const external = options.engines.filter((engine) => engine === 'mysql' || engine === 'postgres');
console.log(
  `[e2e-preflight] ok engines=${external.length > 0 ? external.join(',') : 'none'} rounds=${options.rounds}`,
);
