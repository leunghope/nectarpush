// Build the T4.5 fixture db: seed db + root allowed to skip the password gate +
// channels whose upstream is the local fake server.
//
//   node scripts/go-parity/channels-test-fixture.cjs <seed.db> <out.db>
//
// NP_UPSTREAM_BASE overrides the base URL written into the channel configs
// (default http://127.0.0.1:3279, which is what cases/channels-test.txt and
// channels-test-upstream.cjs agree on).
const { DatabaseSync } = require('node:sqlite');
const fs = require('node:fs');
const path = require('node:path');

const [, , SEED, OUT] = process.argv;
const UPSTREAM = process.env.NP_UPSTREAM_BASE || 'http://127.0.0.1:3279';

if (!SEED || !OUT) {
  console.error('usage: node channels-test-fixture.cjs <seed.db> <out.db>');
  process.exit(2);
}
if (path.resolve(SEED) === path.resolve(OUT)) {
  console.error('[fixture] base and output are the same file');
  process.exit(2);
}
if (!fs.existsSync(SEED)) {
  console.error(`[fixture] seed database not found: ${SEED}`);
  process.exit(2);
}

fs.mkdirSync(path.dirname(path.resolve(OUT)), { recursive: true });
fs.copyFileSync(SEED, OUT);

const db = new DatabaseSync(OUT);

// A real instance where the owner already changed their password.
db.prepare('UPDATE User SET mustChangePassword = 0 WHERE username = ?').run('root');
const root = db.prepare('SELECT id FROM User WHERE username = ?').get('root');
if (!root) {
  console.error('[fixture] seed database has no root user');
  process.exit(2);
}

// Own the rows this fixture inserts so re-running it is deterministic even when
// the output file already contains channels.
db.prepare('DELETE FROM Channel WHERE name LIKE ?').run('ct-%');

const insert = db.prepare(
  'INSERT INTO Channel (ownerId, name, type, description, enabled, config, accessToken, createdAt) VALUES (?, ?, ?, ?, ?, ?, NULL, ?)',
);
const now = Date.now();

// 1: webhook success
insert.run(root.id, 'ct-webhook', 'webhook', '', 1, JSON.stringify({ url: `${UPSTREAM}/hook`, other: '' }), now);
// 2: webhook upstream 500 -> success:false but HTTP 200
insert.run(root.id, 'ct-webhook-fail', 'webhook', '', 1, JSON.stringify({ url: `${UPSTREAM}/hook-fail`, other: '' }), now);
// 3: bark success (posts to <base>/push; the Push Key lives in `secret`)
insert.run(root.id, 'ct-bark', 'bark', '', 1, JSON.stringify({ url: UPSTREAM, secret: 'dk-1' }), now);
// 4: one_bot success (posts to <base>/send_msg; the QQ id lives in `account_id`)
insert.run(
  root.id,
  'ct-onebot',
  'one_bot',
  '',
  1,
  JSON.stringify({ url: UPSTREAM, account_id: '10001', target_type: 'private' }),
  now,
);
// 5: disabled channel -> 403 CHANNEL_DISABLED
insert.run(root.id, 'ct-disabled', 'webhook', '', 0, JSON.stringify({ url: `${UPSTREAM}/hook` }), now);
// 6: webhook with no url -> adapter config error, success:false
insert.run(root.id, 'ct-nourl', 'webhook', '', 1, JSON.stringify({ other: '' }), now);
// 7: group whose children are channel 1 -> fan-out, aggregated message
insert.run(root.id, 'ct-group', 'group', '', 1, JSON.stringify({ other: '1' }), now);

const rows = db.prepare('SELECT id, name, type FROM Channel ORDER BY id').all();
db.exec('PRAGMA wal_checkpoint(TRUNCATE);');
db.close();

console.log(JSON.stringify(rows, null, 2));
console.log(`[fixture] wrote ${OUT}`);