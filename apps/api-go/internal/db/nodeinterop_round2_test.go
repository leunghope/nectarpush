package db

// Round-2 replacement for the retired nodeinterop migration test.
//
// The old build-tagged test compared the three embedded SQLite migrations with
// the live Prisma schema directory. That directory was removed together with
// the Node backend, so this file pins the same guarantee against Git-baseline
// constants: raw bytes, SHA-256, Git blob SHA-1, and the Prisma-format
// _prisma_migrations rows that a baseline Node database can hand to the Go
// migrator. The fixed values were measured from baseline commit
// cc8ad10ef453f833ebfc78a4f14b43b080e8b97c; the tests never generate their
// expected values from the implementation under test.

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
)

type round2BaselineMigration struct {
	name    string
	size    int
	sha256  string
	gitBlob string
}

// Baseline apps/api/prisma/migrations/<name>/migration.sql, measured with
// git show HEAD:<path> | sha256sum and git ls-tree HEAD apps/api/prisma/migrations.
var round2BaselineMigrations = []round2BaselineMigration{
	{
		name:    initMigration,
		size:    4587,
		sha256:  "4d117ebf4066025bf8975c28e5f073259949b1aad6a2b35fa637470847a3fd2f",
		gitBlob: "989d286a81e18ef8915d815e8ce47604eb172465",
	},
	{
		name:    oauthMigration,
		size:    2957,
		sha256:  "0007fd909dbd22ba42861ec7d5897cc6e7af81c950b811fd59ceee17444717d9",
		gitBlob: "6c03f7c606013d2a537298c5febc8d5334fda20e",
	},
	{
		name:    webhookMigration,
		size:    475,
		sha256:  "8e1d5b14c811fb13e54af8f5da7724155798b40d66b586fbd7d130c2f04f0721",
		gitBlob: "fe65596c324e0b07ee3ec828fa7e726a9658de0a",
	},
}

func round2GitBlobSHA1(data []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// TestRound2NodeInteropEmbeddedMigrationsMatchBaseline maps the retired
// TestEmbeddedMigrationsMatchPrisma to independent fixed samples of the three
// Prisma migration files: byte length, SHA-256, and Git blob object ID.
func TestRound2NodeInteropEmbeddedMigrationsMatchBaseline(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) != len(round2BaselineMigrations) {
		t.Fatalf("got %d embedded migrations, want %d", len(migrations), len(round2BaselineMigrations))
	}
	for i, want := range round2BaselineMigrations {
		got := migrations[i]
		if got.Name != want.name {
			t.Errorf("migration[%d] name = %q, want baseline %q", i, got.Name, want.name)
		}
		raw := []byte(got.SQL)
		if len(raw) != want.size {
			t.Errorf("%s: raw length = %d, want baseline %d", want.name, len(raw), want.size)
		}
		sum := sha256.Sum256(raw)
		gotSHA := hex.EncodeToString(sum[:])
		if gotSHA != want.sha256 {
			t.Errorf("%s: SHA-256 = %s, want baseline %s", want.name, gotSHA, want.sha256)
		}
		if got.Checksum != want.sha256 {
			t.Errorf("%s: embedded Checksum = %s, want baseline %s", want.name, got.Checksum, want.sha256)
		}
		gotBlob := round2GitBlobSHA1(raw)
		if gotBlob != want.gitBlob {
			t.Errorf("%s: Git blob = %s, want baseline %s", want.name, gotBlob, want.gitBlob)
		}
	}
}

type round2PrismaLedgerSeed struct {
	id       string
	name     string
	checksum string
	started  int64
	finished int64
}

// TestRound2NodeInteropResumePrismaThreeMigrationLedger checks that a database
// fully migrated and recorded by the retired Node backend (all three Prisma
// migrations, completed rows, Prisma-style timestamps) is accepted as-is and
// left byte-for-byte untouched by the Go migrator.
func TestRound2NodeInteropResumePrismaThreeMigrationLedger(t *testing.T) {
	handle := openMigrateTestDB(t)
	ctx := t.Context()
	if _, err := handle.ExecContext(ctx, prismaMigrationsDDL); err != nil {
		t.Fatalf("create baseline _prisma_migrations: %v", err)
	}

	migrations := mustMigrations(t)
	if len(migrations) != 3 {
		t.Fatalf("got %d embedded migrations, want 3", len(migrations))
	}
	// Apply the raw migration SQL directly, exactly as the Prisma baseline did,
	// then record the three completed Prisma ledger rows.
	for _, migration := range migrations {
		if _, err := handle.ExecContext(ctx, migration.SQL); err != nil {
			t.Fatalf("apply baseline SQL %s: %v", migration.Name, err)
		}
	}
	seed := []round2PrismaLedgerSeed{
		{
			id:       "aaaaaaaa-1111-4111-8111-000000000001",
			name:     initMigration,
			checksum: checksumInit,
			started:  1731000000000,
			finished: 1731000000123,
		},
		{
			id:       "bbbbbbbb-2222-4222-8222-000000000002",
			name:     oauthMigration,
			checksum: checksumOAuth,
			started:  1731000001000,
			finished: 1731000001456,
		},
		{
			id:       "cccccccc-3333-4333-8333-000000000003",
			name:     webhookMigration,
			checksum: checksumWebhook,
			started:  1731000002000,
			finished: 1731000002789,
		},
	}
	for _, row := range seed {
		if _, err := handle.ExecContext(ctx, `INSERT INTO "_prisma_migrations"
			(id, checksum, migration_name, started_at, finished_at, applied_steps_count)
			VALUES (?, ?, ?, ?, ?, 1)`,
			row.id, row.checksum, row.name, row.started, row.finished); err != nil {
			t.Fatalf("seed Prisma ledger row %s: %v", row.name, err)
		}
	}
	before := loadBookkeeping(t, handle)
	if len(before) != 3 {
		t.Fatalf("seeded %d ledger rows, want 3", len(before))
	}

	status := mustInspect(t, handle)
	if status.Applied != 3 || status.Pending != 0 || len(status.PendingNames) != 0 {
		t.Fatalf("InspectMigrations on full Prisma ledger = %+v, want Applied=3 Pending=0", status)
	}
	if len(status.Unknown) != 0 || len(status.Interrupted) != 0 {
		t.Fatalf("full Prisma ledger flagged: unknown=%v interrupted=%v", status.Unknown, status.Interrupted)
	}
	for range 2 {
		after := mustApply(t, handle)
		if after.Applied != 3 || after.Pending != 0 {
			t.Fatalf("ApplyMigrations on full Prisma ledger = %+v, want Applied=3 Pending=0", after)
		}
		got := loadBookkeeping(t, handle)
		if len(got) != len(before) {
			t.Fatalf("ledger row count changed: got %d, want %d", len(got), len(before))
		}
		for i := range before {
			if got[i] != before[i] {
				t.Errorf("Prisma ledger row %d changed:\n got %+v\nwant %+v", i, got[i], before[i])
			}
		}
	}
}

// TestRound2NodeInteropResumePrismaPartialLedger checks the upgrade window in
// which a Node database has completed only the first two Prisma migrations:
// the Go migrator must preserve those rows and append exactly the pending
// webhook migration with its baseline checksum.
func TestRound2NodeInteropResumePrismaPartialLedger(t *testing.T) {
	handle := openMigrateTestDB(t)
	ctx := t.Context()
	if _, err := handle.ExecContext(ctx, prismaMigrationsDDL); err != nil {
		t.Fatalf("create baseline _prisma_migrations: %v", err)
	}
	migrations := mustMigrations(t)
	if len(migrations) != 3 {
		t.Fatalf("got %d embedded migrations, want 3", len(migrations))
	}
	for _, migration := range migrations[:2] {
		if _, err := handle.ExecContext(ctx, migration.SQL); err != nil {
			t.Fatalf("apply baseline SQL %s: %v", migration.Name, err)
		}
	}
	seed := []round2PrismaLedgerSeed{
		{
			id:       "dddddddd-1111-4111-8111-000000000001",
			name:     initMigration,
			checksum: checksumInit,
			started:  1731001000000,
			finished: 1731001000456,
		},
		{
			id:       "eeeeeeee-2222-4222-8222-000000000002",
			name:     oauthMigration,
			checksum: checksumOAuth,
			started:  1731001001000,
			finished: 1731001001789,
		},
	}
	for _, row := range seed {
		if _, err := handle.ExecContext(ctx, `INSERT INTO "_prisma_migrations"
			(id, checksum, migration_name, started_at, finished_at, applied_steps_count)
			VALUES (?, ?, ?, ?, ?, 1)`,
			row.id, row.checksum, row.name, row.started, row.finished); err != nil {
			t.Fatalf("seed Prisma ledger row %s: %v", row.name, err)
		}
	}
	before := loadBookkeeping(t, handle)
	if len(before) != 2 {
		t.Fatalf("seeded %d ledger rows, want 2", len(before))
	}

	status := mustInspect(t, handle)
	if status.Applied != 2 || status.Pending != 1 ||
		len(status.PendingNames) != 1 || status.PendingNames[0] != webhookMigration {
		t.Fatalf("InspectMigrations on partial Prisma ledger = %+v, want Applied=2 Pending=[%s]", status, webhookMigration)
	}

	after := mustApply(t, handle)
	if after.Applied != 3 || after.Pending != 0 {
		t.Fatalf("ApplyMigrations on partial Prisma ledger = %+v, want Applied=3 Pending=0", after)
	}
	rows := loadBookkeeping(t, handle)
	if len(rows) != 3 {
		t.Fatalf("after resume got %d ledger rows, want 3", len(rows))
	}
	for i := range before {
		if rows[i] != before[i] {
			t.Errorf("historical Prisma row %d changed:\n got %+v\nwant %+v", i, rows[i], before[i])
		}
	}
	added := rows[2]
	if added.MigrationName != webhookMigration || added.Checksum != checksumWebhook {
		t.Errorf("appended ledger row = %+v, want name=%s checksum=%s", added, webhookMigration, checksumWebhook)
	}
	if added.ID == "" || !added.FinishedAt.Valid || !added.StartedAt.Valid ||
		added.RolledBackAt.Valid || added.Logs.Valid ||
		!added.AppliedStepsCount.Valid || added.AppliedStepsCount.Int64 != 1 {
		t.Errorf("appended ledger row is not a completed one-step Prisma row: %+v", added)
	}

	// A second Go start must be a no-op and must not rewrite the appended row.
	again := mustApply(t, handle)
	if again.Applied != 3 || again.Pending != 0 {
		t.Fatalf("second ApplyMigrations = %+v, want Applied=3 Pending=0", again)
	}
	final := loadBookkeeping(t, handle)
	if len(final) != 3 {
		t.Fatalf("after idempotent resume got %d ledger rows, want 3", len(final))
	}
	for i := range rows {
		if final[i] != rows[i] {
			t.Errorf("ledger row %d rewritten on idempotent resume:\n got %+v\nwant %+v", i, final[i], rows[i])
		}
	}
}
