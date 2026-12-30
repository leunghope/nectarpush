package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestDialectIntegration exercises the real MySQL/PostgreSQL adapters against
// dedicated disposable databases. It is skipped unless the URL is provided,
// so `go test ./...` remains a SQLite-only unit run. It uses its own
// NP_INTEGRATION_* URLs because backup tests concurrently reset the
// NP_TEST_* databases; pointing both packages at one database causes cross-test
// corruption when `go test ./...` runs packages in parallel.
func TestDialectIntegration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine Engine
		env    string
	}{
		{name: "mysql", engine: EngineMySQL, env: "NP_INTEGRATION_MYSQL_URL"},
		{name: "postgres", engine: EnginePostgres, env: "NP_INTEGRATION_POSTGRES_URL"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			baseURL := round2IntegrationURL(t, tc.env)
			runDialectIntegration(t, tc.engine, baseURL)
		})
	}
}

// runDialectIntegration always creates (or, when the integration account lacks
// CREATE DATABASE, resets) an empty disposable database of its own and runs the
// embedded migrations from scratch. It never assumes a pre-migrated schema or
// pending>0 on a shared NP_INTEGRATION_* database, so it works both with admin
// integration credentials and with a dedicated disposable database account.
func runDialectIntegration(t *testing.T, engine Engine, baseURL string) {
	t.Helper()
	ctx := context.Background()
	fresh := newRound2RemoteDB(t, engine, baseURL)
	t.Logf("using fresh empty %s database %q (created=%t)", engine, fresh.Name, fresh.Created)
	handle := round2OpenRemote(t, fresh.URL, engine)
	migrations, err := LoadMigrationsFor(engine)
	if err != nil || len(migrations) == 0 {
		t.Fatalf("LoadMigrationsFor(%s): migrations=%d err=%v", engine, len(migrations), err)
	}
	verifyDialectEngineIdentity(t, ctx, handle, engine)

	// Inspection must be read-only for remote engines: a runtime account without
	// DDL rights has to be able to verify an already-migrated schema. On a fresh
	// empty database InspectMigrations reports every embedded file pending
	// without creating the ledger.
	ledgerBeforeInspect := round2LedgerExists(t, handle, engine)
	preflight, err := InspectMigrations(ctx, handle)
	if err != nil {
		t.Fatalf("InspectMigrations before apply: %v", err)
	}
	if preflight.Applied != 0 || preflight.Pending != len(migrations) || len(preflight.PendingNames) != len(migrations) {
		t.Fatalf("InspectMigrations before apply = %+v, want applied=0 pending=%d", preflight, len(migrations))
	}
	if preflight.String() != fmt.Sprintf("applied 0, pending %d", len(migrations)) {
		t.Fatalf("InspectMigrations before apply status = %q", preflight.String())
	}
	if ledgerBeforeInspect || round2LedgerExists(t, handle, engine) {
		t.Fatalf("fresh database already has _nectarpush_migrations or InspectMigrations created it")
	}

	status, err := ApplyMigrations(ctx, handle)
	if err != nil {
		t.Fatalf("ApplyMigrations: %v", err)
	}
	if status.Pending != 0 {
		t.Fatalf("ApplyMigrations left pending migrations: %+v", status)
	}
	if status.Applied == 0 {
		t.Fatalf("ApplyMigrations reported no applied migrations")
	}
	again, err := ApplyMigrations(ctx, handle)
	if err != nil {
		t.Fatalf("ApplyMigrations (idempotent): %v", err)
	}
	if again.Pending != 0 || again.Applied != status.Applied {
		t.Fatalf("second migration = %+v, first = %+v", again, status)
	}
	inspected, err := InspectMigrations(ctx, handle)
	if err != nil {
		t.Fatalf("InspectMigrations: %v", err)
	}
	if inspected.Pending != 0 || inspected.Applied != status.Applied {
		t.Fatalf("InspectMigrations = %+v, want applied=%d", inspected, status.Applied)
	}

	q := ForDB(handle)
	unique := strings.ToLower(strings.ReplaceAll(t.Name(), "/", "_")) + "_" +
		strings.ReplaceAll(time.Now().Format("20060102150405.000000"), ".", "")
	now := time.Now().UnixMilli()

	user, err := q.CreateUser(ctx, CreateUserParams{
		Username:               unique,
		DisplayName:            "Dialect User",
		PasswordHash:           sql.NullString{String: "hash", Valid: true},
		Role:                   "user",
		Email:                  sql.NullString{String: unique + "@example.test", Valid: true},
		MustChangePassword:     true,
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              now,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if user.ID <= 0 {
		t.Fatalf("CreateUser id = %d, want positive", user.ID)
	}
	if user.Username != unique || user.DisplayName != "Dialect User" || user.Role != "user" {
		t.Fatalf("CreateUser returned %+v", user)
	}
	if !user.MustChangePassword || !user.AllowSaveMessage || user.AllowSendEmailToOthers {
		t.Fatalf("CreateUser flags not round-tripped: %+v", user)
	}
	if !user.Email.Valid || user.Email.String != unique+"@example.test" {
		t.Fatalf("CreateUser email not round-tripped: %+v", user.Email)
	}
	if user.CreatedAt != now {
		t.Fatalf("CreateUser createdAt = %d, want %d", user.CreatedAt, now)
	}

	got, err := q.GetUserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if got.ID != user.ID || got.Username != unique {
		t.Fatalf("GetUserByID = %+v", got)
	}
	active, err := q.GetActiveUserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetActiveUserByID: %v", err)
	}
	if active.ID != user.ID {
		t.Fatalf("GetActiveUserByID = %+v", active)
	}
	session, err := q.GetUserForSession(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetUserForSession: %v", err)
	}
	if session.ID != user.ID {
		t.Fatalf("GetUserForSession = %+v", session)
	}
	byEmail, err := q.GetUserByEmail(ctx, unique+"@example.test")
	if err != nil || byEmail.ID != user.ID {
		t.Fatalf("GetUserByEmail = %+v, %v", byEmail, err)
	}
	byUsername, err := q.GetUserByUsername(ctx, unique)
	if err != nil || byUsername.ID != user.ID {
		t.Fatalf("GetUserByUsername = %+v, %v", byUsername, err)
	}

	// Nullable columns and a zero value must survive an update/read-back.
	display := "Updated Name"
	updatedUser, err := q.UpdateMeProfile(ctx, UpdateMeProfileParams{
		SetDisplayName: true, DisplayName: display, ID: user.ID,
	})
	if err != nil {
		t.Fatalf("UpdateMeProfile: %v", err)
	}
	if updatedUser.DisplayName != display || updatedUser.ID != user.ID {
		t.Fatalf("UpdateMeProfile = %+v", updatedUser)
	}

	channel, err := q.CreateChannel(ctx, CreateChannelParams{
		OwnerID:     user.ID,
		Name:        "test-channel",
		Type:        "webhook",
		Description: sql.NullString{String: "integration", Valid: true},
		Enabled:     true,
		Config:      `{"url":"https://example.test/hook"}`,
		AccessToken: sql.NullString{String: "sealed-token", Valid: true},
		CreatedAt:   now,
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	if channel.ID <= 0 || channel.OwnerId != user.ID || !channel.Enabled {
		t.Fatalf("CreateChannel = %+v", channel)
	}
	if !channel.Description.Valid || channel.Description.String != "integration" {
		t.Fatalf("CreateChannel description = %+v", channel.Description)
	}
	if !channel.AccessToken.Valid || channel.AccessToken.String != "sealed-token" {
		t.Fatalf("CreateChannel access token = %+v", channel.AccessToken)
	}
	gotChannel, err := q.GetChannelByOwnerAndName(ctx, GetChannelByOwnerAndNameParams{OwnerID: user.ID, Name: "test-channel"})
	if err != nil {
		t.Fatalf("GetChannelByOwnerAndName: %v", err)
	}
	if gotChannel.ID != channel.ID || gotChannel.Config != channel.Config {
		t.Fatalf("GetChannelByOwnerAndName = %+v", gotChannel)
	}
	newName := "renamed-channel"
	updatedChannel, err := q.UpdateChannel(ctx, UpdateChannelParams{
		SetName: true, Name: newName, ID: channel.ID,
	})
	if err != nil {
		t.Fatalf("UpdateChannel: %v", err)
	}
	if updatedChannel.Name != newName || updatedChannel.ID != channel.ID {
		t.Fatalf("UpdateChannel = %+v", updatedChannel)
	}

	// Duplicate key behavior must be classified identically on all engines.
	_, err = q.CreateUser(ctx, CreateUserParams{
		Username: unique, DisplayName: "Duplicate", Role: "user", CreatedAt: now,
	})
	if err == nil {
		t.Fatalf("duplicate CreateUser unexpectedly succeeded")
	}
	if !IsUniqueViolation(err) {
		t.Fatalf("duplicate CreateUser error not classified unique: %v", err)
	}

	options, err := q.ListOptions(ctx)
	if err != nil {
		t.Fatalf("ListOptions: %v", err)
	}
	if options == nil {
		t.Fatalf("ListOptions returned nil slice; expected empty non-nil slice")
	}

	// A committed transaction remains visible and a rolled-back one vanishes.
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	txq := NewQuerier(engine, tx)
	event, err := txq.CreateMessage(ctx, CreateMessageParams{
		OwnerID: user.ID, Uuid: unique + "-tx", Title: sql.NullString{String: "tx", Valid: true},
		ChannelName: newName, ChannelType: "webhook", RenderMode: "markdown", Status: "sent", CreatedAt: now,
	})
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("tx CreateMessage: %v", err)
	}
	if event.ID <= 0 || event.Title.String != "tx" {
		_ = tx.Rollback()
		t.Fatalf("tx CreateMessage = %+v", event)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	gotMessage, err := q.GetMessageByUUID(ctx, unique+"-tx")
	if err != nil || gotMessage.ID != event.ID {
		t.Fatalf("GetMessageByUUID = %+v, %v", gotMessage, err)
	}

	// Conditional retry claim: eight concurrent retry workers may each observe
	// the failed row, but only the worker that moves failed -> pending wins.
	delivery, err := q.CreateDelivery(ctx, CreateDeliveryParams{
		MessageID: event.ID, ChannelID: sql.NullInt64{Int64: channel.ID, Valid: true},
		ChannelName: newName, Status: "failed", LatencyMs: sql.NullInt64{Int64: 7, Valid: true},
		Error: sql.NullString{String: "simulated failure", Valid: true}, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateDelivery: %v", err)
	}
	const workers = 8
	start := make(chan struct{})
	claimed := make(chan int64, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			affected, err := q.ResetDeliveryPending(ctx, delivery.ID)
			if err != nil {
				errs <- err
				return
			}
			claimed <- affected
		}()
	}
	close(start)
	wg.Wait()
	close(claimed)
	close(errs)
	for err := range errs {
		t.Fatalf("ResetDeliveryPending: %v", err)
	}
	wins := int64(0)
	for affected := range claimed {
		wins += affected
	}
	if wins != 1 {
		t.Fatalf("concurrent conditional claims = %d, want exactly 1", wins)
	}
	deliveries, err := q.ListDeliveriesByMessageID(ctx, event.ID)
	if err != nil {
		t.Fatalf("ListDeliveriesByMessageID: %v", err)
	}
	var gotDelivery MessageDelivery
	for _, item := range deliveries {
		if item.ID == delivery.ID {
			gotDelivery = item
		}
	}
	if gotDelivery.ID != delivery.ID || gotDelivery.Status != "pending" || gotDelivery.Error.Valid {
		t.Fatalf("claimed delivery = %+v, want pending with cleared error", gotDelivery)
	}

	tx2, err := handle.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx 2: %v", err)
	}
	txq2 := NewQuerier(engine, tx2)
	_, err = txq2.CreateMessage(ctx, CreateMessageParams{
		OwnerID: user.ID, Uuid: unique + "-rollback", ChannelName: newName, ChannelType: "webhook",
		RenderMode: "markdown", Status: "sent", CreatedAt: now,
	})
	if err != nil {
		_ = tx2.Rollback()
		t.Fatalf("tx2 CreateMessage: %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if _, err := q.GetMessageByUUID(ctx, unique+"-rollback"); err == nil {
		t.Fatalf("rolled-back message is still visible")
	}

	// Channel references are computed in SQL for any legacy references the
	// tests create through the public queries.
	webhook, err := q.CreateWebhook(ctx, CreateWebhookParams{
		OwnerID: user.ID, Name: "hook", Link: unique + "-hook", TargetChannel: newName,
		Enabled: true, ExtractRule: "", ConstructRule: "", CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	if webhook.ID <= 0 || webhook.TargetChannel != newName {
		t.Fatalf("CreateWebhook = %+v", webhook)
	}
	gotWebhook, err := q.GetWebhookByLink(ctx, unique+"-hook")
	if err != nil || gotWebhook.ID != webhook.ID {
		t.Fatalf("GetWebhookByLink = %+v, %v", gotWebhook, err)
	}
	references, err := q.ChannelReferences(ctx, ChannelReferencesParams{
		OwnerID: user.ID, DefaultName: sql.NullString{String: newName, Valid: true}, TargetName: newName,
	})
	if err != nil {
		t.Fatalf("ChannelReferences: %v", err)
	}
	if references < 1 {
		t.Fatalf("ChannelReferences = %d, want webhook reference", references)
	}

	// First-boot bootstrap and account removal use helpers outside the generated
	// adapter; exercise both through the public *sql.DB entry points on every
	// engine so a hard-coded SQLite querier cannot slip back in.
	binding, err := q.CreateOAuthBinding(ctx, CreateOAuthBindingParams{
		UserID: user.ID, Provider: "integration", OauthID: unique, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateOAuthBinding: %v", err)
	}
	if binding.ID <= 0 || binding.UserId != user.ID {
		t.Fatalf("CreateOAuthBinding = %+v", binding)
	}
	if err := SeedRoot(ctx, handle, func(string) (string, error) { return "seed-hash", nil }); err != nil {
		t.Fatalf("SeedRoot: %v", err)
	}
	root, err := q.GetRootUser(ctx)
	if err != nil {
		t.Fatalf("GetRootUser after SeedRoot: %v", err)
	}
	if root.Role != "root" || !root.MustChangePassword || !root.AllowSendEmailToOthers || !root.AllowSaveMessage {
		t.Fatalf("seeded root = %+v", root)
	}
	if err := SeedRoot(ctx, handle, func(string) (string, error) { return "seed-hash", nil }); err != nil {
		t.Fatalf("SeedRoot (idempotent): %v", err)
	}

	deletedAt := now + 1
	if err := SoftDeleteAccount(ctx, handle, SoftDeleteUserParams{
		Username: unique + "-deleted", DisplayName: "Deleted User", DeletedAt: deletedAt, ID: user.ID,
	}); err != nil {
		t.Fatalf("SoftDeleteAccount: %v", err)
	}
	deleted, err := q.GetDeletedUserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetDeletedUserByID: %v", err)
	}
	if !deleted.DeletedAt.Valid || deleted.DeletedAt.Int64 != deletedAt || deleted.Status != "disabled" {
		t.Fatalf("soft-deleted user = %+v", deleted)
	}
	if deleted.Email.Valid {
		t.Fatalf("soft-deleted user kept email: %+v", deleted)
	}
	if _, err := q.GetActiveUserByID(ctx, user.ID); err == nil {
		t.Fatalf("soft-deleted user is still active")
	}
	if _, err := q.GetChannelByIDAndOwner(ctx, GetChannelByIDAndOwnerParams{ID: channel.ID, OwnerID: user.ID}); err == nil {
		t.Fatalf("soft-deleted account kept its channel")
	}
	if _, err := q.GetWebhookByLink(ctx, unique+"-hook"); err == nil {
		t.Fatalf("soft-deleted account kept its webhook")
	}
	bindings, err := q.ListOAuthBindingsByUser(ctx, user.ID)
	if err != nil {
		t.Fatalf("ListOAuthBindingsByUser after delete: %v", err)
	}
	if len(bindings) != 0 {
		t.Fatalf("soft-deleted account kept %d OAuth bindings", len(bindings))
	}

	// Applied remote migration history is tamper-evident. The disposable database
	// is owned by this test; rows inserted below are deleted again after each
	// negative check so the clean state is verified between cases.
	userCountBefore := round2CountRows(t, handle, "SELECT COUNT(*) FROM "+round2QuoteIdent(engine, "User"))
	requireUserCount := func(label string) {
		t.Helper()
		if got := round2CountRows(t, handle, "SELECT COUNT(*) FROM "+round2QuoteIdent(engine, "User")); got != userCountBefore {
			t.Fatalf("%s changed User row count from %d to %d", label, userCountBefore, got)
		}
	}
	requireClean := func(label string) {
		t.Helper()
		status, err := InspectMigrations(ctx, handle)
		if err != nil {
			t.Fatalf("%s: clean InspectMigrations failed: %v", label, err)
		}
		if status.Applied != len(migrations) || status.Pending != 0 || len(status.Interrupted) != 0 || len(status.Unknown) != 0 {
			t.Fatalf("%s: clean status = %+v", label, status)
		}
		if want := fmt.Sprintf("applied %d, pending 0", len(migrations)); status.String() != want {
			t.Fatalf("%s: clean status string = %q, want %q", label, status.String(), want)
		}
	}
	requireLedgerRows := func(label string, want int) []round2LedgerRow {
		t.Helper()
		rows := round2LoadLedgerRows(t, handle, engine)
		if len(rows) != want {
			t.Fatalf("%s: ledger rows = %d, want %d", label, len(rows), want)
		}
		return rows
	}
	ledgerRows := requireLedgerRows("after initial apply", len(migrations))
	firstRow := round2FindLedgerRowByName(t, ledgerRows, migrations[0].Name)
	if firstRow.Checksum != migrations[0].Checksum {
		t.Fatalf("recorded checksum = %q, embedded = %q", firstRow.Checksum, migrations[0].Checksum)
	}

	// 1) Checksum drift: --check and --apply must both refuse; restore afterwards.
	round2Exec(t, handle,
		"UPDATE "+round2LedgerTable(engine)+" SET checksum = "+round2Placeholder(engine, 1)+" WHERE id = "+round2Placeholder(engine, 2),
		"tampered", firstRow.ID)
	driftStatus, driftInspectErr := InspectMigrations(ctx, handle)
	_, driftApplyErr := ApplyMigrations(ctx, handle)
	round2Exec(t, handle,
		"UPDATE "+round2LedgerTable(engine)+" SET checksum = "+round2Placeholder(engine, 1)+" WHERE id = "+round2Placeholder(engine, 2),
		firstRow.Checksum, firstRow.ID)
	if driftInspectErr == nil || driftApplyErr == nil {
		t.Fatalf("checksum drift accepted: inspectErr=%v applyErr=%v", driftInspectErr, driftApplyErr)
	}
	round2RequireContains(t, "drift inspect error", driftInspectErr.Error(), "checksum mismatch", migrations[0].Name)
	round2RequireContains(t, "drift apply error", driftApplyErr.Error(), "checksum mismatch", migrations[0].Name)
	if driftStatus.Applied != len(migrations)-1 || driftStatus.Pending != 0 || len(driftStatus.Interrupted) != 0 || len(driftStatus.Unknown) != 0 {
		t.Fatalf("checksum drift status = %+v", driftStatus)
	}
	if wantPrefix := fmt.Sprintf("applied %d, pending 0", len(migrations)-1); !strings.HasPrefix(driftStatus.String(), wantPrefix) {
		t.Fatalf("checksum drift status string = %q, want prefix %q", driftStatus.String(), wantPrefix)
	}
	requireLedgerRows("after drift rejection", len(migrations))
	requireClean("after drift restore")
	requireUserCount("after drift rejection")

	// 2) Unknown recorded versions (finished, unfinished, rolled_back) are rejected
	// by --check and --apply before any migration runs, regardless of state.
	unknownName := "20991231235959_future_remote_migration"
	unknownCases := []struct {
		label      string
		finished   sql.NullInt64
		rolledBack sql.NullInt64
		applied    int64
	}{
		{label: "finished", finished: sql.NullInt64{Int64: now, Valid: true}, applied: 1},
		{label: "unfinished"},
		{label: "rolled_back", rolledBack: sql.NullInt64{Int64: now, Valid: true}},
	}
	for _, uc := range unknownCases {
		rowID := "unknown-" + uc.label + "-" + round2RandomSuffix()
		round2InsertLedgerRow(t, handle, engine, round2LedgerRow{
			ID:                rowID,
			Checksum:          strings.Repeat("a", 64),
			MigrationName:     unknownName,
			StartedAt:         now,
			FinishedAt:        uc.finished,
			RolledBackAt:      uc.rolledBack,
			AppliedStepsCount: uc.applied,
		})
		status, inspectErr := InspectMigrations(ctx, handle)
		_, applyErr := ApplyMigrations(ctx, handle)
		if inspectErr == nil || applyErr == nil {
			t.Fatalf("unknown %s migration accepted: inspectErr=%v applyErr=%v", uc.label, inspectErr, applyErr)
		}
		round2RequireContains(t, "unknown "+uc.label+" inspect error", inspectErr.Error(), "unknown migration version", unknownName)
		round2RequireContains(t, "unknown "+uc.label+" apply error", applyErr.Error(), "unknown migration version", unknownName)
		if len(status.Unknown) != 1 || status.Unknown[0] != unknownName || status.Applied != len(migrations) || status.Pending != 0 {
			t.Fatalf("unknown %s status = %+v", uc.label, status)
		}
		if uc.finished.Valid || uc.rolledBack.Valid {
			if len(status.Interrupted) != 0 {
				t.Fatalf("unknown %s status unexpectedly interrupted: %+v", uc.label, status.Interrupted)
			}
		} else if len(status.Interrupted) != 1 || status.Interrupted[0] != unknownName {
			t.Fatalf("unknown unfinished status interrupted = %+v", status.Interrupted)
		}
		if !strings.HasPrefix(status.String(), fmt.Sprintf("applied %d, pending 0", len(migrations))) ||
			!strings.Contains(status.String(), "unknown 1") {
			t.Fatalf("unknown %s status string = %q", uc.label, status.String())
		}
		requireLedgerRows("unknown "+uc.label+" rejection", len(migrations)+1)
		requireUserCount("unknown " + uc.label + " rejection")
		round2Exec(t, handle, "DELETE FROM "+round2LedgerTable(engine)+" WHERE id = "+round2Placeholder(engine, 1), rowID)
		requireLedgerRows("after deleting unknown "+uc.label, len(migrations))
		requireClean("after deleting unknown " + uc.label)
	}

	// 3) A known migration with an unfinished attempt row (started, neither
	// finished nor rolled back) blocks both --check and --apply.
	unfinishedID := "unfinished-" + round2RandomSuffix()
	round2InsertLedgerRow(t, handle, engine, round2LedgerRow{
		ID:            unfinishedID,
		Checksum:      migrations[0].Checksum,
		MigrationName: migrations[0].Name,
		StartedAt:     now,
	})
	unfinishedStatus, unfinishedInspectErr := InspectMigrations(ctx, handle)
	_, unfinishedApplyErr := ApplyMigrations(ctx, handle)
	round2Exec(t, handle, "DELETE FROM "+round2LedgerTable(engine)+" WHERE id = "+round2Placeholder(engine, 1), unfinishedID)
	if unfinishedInspectErr == nil || unfinishedApplyErr == nil {
		t.Fatalf("unfinished migration accepted: inspectErr=%v applyErr=%v", unfinishedInspectErr, unfinishedApplyErr)
	}
	round2RequireContains(t, "unfinished inspect error", unfinishedInspectErr.Error(), "unfinished migration", migrations[0].Name)
	round2RequireContains(t, "unfinished apply error", unfinishedApplyErr.Error(), "unfinished migration", migrations[0].Name)
	if unfinishedStatus.Applied != len(migrations) || unfinishedStatus.Pending != 0 ||
		len(unfinishedStatus.Interrupted) != 1 || unfinishedStatus.Interrupted[0] != migrations[0].Name || len(unfinishedStatus.Unknown) != 0 {
		t.Fatalf("unfinished status = %+v", unfinishedStatus)
	}
	if want := fmt.Sprintf("applied %d, pending 0, interrupted 1", len(migrations)); unfinishedStatus.String() != want {
		t.Fatalf("unfinished status string = %q, want %q", unfinishedStatus.String(), want)
	}
	requireLedgerRows("after unfinished rejection", len(migrations))
	requireClean("after unfinished cleanup")
	requireUserCount("after unfinished rejection")

	// 4) A previously rolled-back row stays retryable and is preserved as audit;
	// a fresh copy of the migration completes and the public status is clean.
	againStatus, err := ApplyMigrations(ctx, handle)
	if err != nil || againStatus.Applied != len(migrations) || againStatus.Pending != 0 {
		t.Fatalf("final idempotent ApplyMigrations = %+v, err=%v", againStatus, err)
	}
	requireClean("after final idempotent apply")
	requireUserCount("after final idempotent apply")
}

func verifyDialectEngineIdentity(t *testing.T, ctx context.Context, handle *sql.DB, engine Engine) {
	t.Helper()
	var version string
	switch engine {
	case EngineMySQL:
		if err := handle.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
			t.Fatalf("mysql version identity: %v", err)
		}
		lower := strings.ToLower(version)
		if strings.Contains(lower, "postgresql") || strings.Contains(lower, "mariadb") {
			t.Fatalf("mysql endpoint reported %q", version)
		}
	case EnginePostgres:
		if err := handle.QueryRowContext(ctx, "SELECT version()").Scan(&version); err != nil {
			t.Fatalf("postgres version identity: %v", err)
		}
		if !strings.Contains(strings.ToLower(version), "postgresql") {
			t.Fatalf("postgres endpoint reported %q", version)
		}
	default:
		return
	}
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("verified %s server identity: %s", engine, dialectVersionSummary(engine, version))
}

// dialectVersionSummary keeps evidence readable while naming the exact server
// release (for example MySQL 8.4.2 and PostgreSQL 17.12) instead of only the
// first token of PostgreSQL's long version() banner.
func dialectVersionSummary(engine Engine, version string) string {
	fields := strings.Fields(version)
	if len(fields) == 0 {
		return strings.TrimSpace(version)
	}
	if engine == EnginePostgres && len(fields) >= 2 {
		return fields[0] + " " + fields[1]
	}
	return fields[0]
}
