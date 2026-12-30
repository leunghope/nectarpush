package dbbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
)

// This file contains an independent 931-row, 8-table SQLite fixture used by
// the cross-engine migration tests (R-02 / R-03.3 / DB-03). Its shape and
// values intentionally mirror the command-level fixture in
// apps/api-go/cmd/np/round2_fixture_test.go so the internal/dbbackup and
// cmd/np evidence layers exercise the same data volume and edge values.
//
// The fixture is a test artifact: every token, address and hash is fake.
const cross931SpecialText = "蜂鸟🚀 emoji 👩‍👩‍👧‍👦 | quotes \"double\" 'single' `backtick` \\backslash\nnewline\ttab <tag>&amp; 100% + plus"

const (
	cross931BigUserID       = int64(9007199254740993) // 2^53 + 1, beyond float64 integer precision
	cross931BigChannelID    = int64(9007199254740991) // 2^53 - 1
	cross931BigMessageID    = int64(9007199254740993)
	cross931BigDeliveryID   = int64(9007199254740997) // 2^53 + 5
	cross931BigLatencyMs    = int64(9007199254740999) // 2^53 + 7
	cross931BigWebhookID    = int64(9007199254740995) // 2^53 + 3
	cross931BigEmailCodeID  = int64(9007199254740991)
	cross931BigOAuthBinding = int64(9007199254740989)
	cross931MessageRows     = 599 // plus one big-ID message = 600 rows
	cross931DeliveryRows    = 299 // plus one big-ID delivery = 300 rows
	cross931MessagePad      = 46
)

var cross931CreatedAtBase = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC).UnixMilli()

var cross931ExpectedCounts = map[string]int64{
	"User":            6,
	"Channel":         6,
	"Message":         600,
	"MessageDelivery": 300,
	"Webhook":         5,
	"Option":          4,
	"EmailCode":       5,
	"OAuthBinding":    5,
}

// cross931ExpectedDigests pins the canonical per-table digests for the seven
// tables whose rows are fully deterministic. The User table contains the root
// row seeded with a salted scrypt hash, so its digest is verified by
// source/target equality instead of a constant across separate runs.
var cross931ExpectedDigests = map[string]string{
	"Channel":         "a668302e1638e0f940dfd63bf7f09ea4ca87a51e3f7c74da71352c336235a520",
	"Option":          "bbe9363c014d41963a0ab3940078fe9fe3d1a2eb55c57e3a9a78b78bbc3afdc7",
	"Webhook":         "61a30741f68a1c5090d4b9fd4a0a43fd8a329103791adbf13210563a8032c02e",
	"EmailCode":       "d02077a07d1c3db9a6276b74afe522ecb3f535b107ba82c81998ba1ec204d23e",
	"OAuthBinding":    "95fdddce283cc93f7d091376a0fdfb4ef77dd8300fabe1ff1e2c9e9a86a75c83",
	"Message":         "615d2e83ba279ad2920c3761ec1d97d48ea4656d66095c432928470f9d9ff4b6",
	"MessageDelivery": "86e103e9c6f3dd645075b7fc71016c90da96a730c4498c7bf931330e4ed5dc4c",
}

// cross931BuildSQLiteSource creates the 931-row, 8-table SQLite source and
// returns its path.
func cross931BuildSQLiteSource(t *testing.T, ctx context.Context) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cross931-source.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir cross931 source dir: %v", err)
	}
	handle, engine, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open cross931 sqlite source: %v", err)
	}
	if engine != db.EngineSQLite {
		_ = handle.Close()
		t.Fatalf("open cross931 source returned engine %q, want sqlite", engine)
	}
	if _, err := db.ApplyMigrations(ctx, handle); err != nil {
		_ = handle.Close()
		t.Fatalf("migrate cross931 sqlite source: %v", err)
	}
	if err := db.SeedRoot(ctx, handle, apihttp.HashPassword); err != nil {
		_ = handle.Close()
		t.Fatalf("seed cross931 sqlite source: %v", err)
	}
	if err := cross931InsertRows(t, ctx, handle); err != nil {
		_ = handle.Close()
		t.Fatalf("populate cross931 sqlite source: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close cross931 sqlite source: %v", err)
	}
	return path
}

func cross931InsertRows(t *testing.T, ctx context.Context, handle *sql.DB) error {
	t.Helper()
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	bobDeleted := cross931CreatedAtBase + 1234
	carolDeleted := cross931CreatedAtBase + 2345
	daveRevoked := cross931CreatedAtBase + 3456

	insert := func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}

	users := []struct {
		id                    int64
		username, displayName string
		passwordHash          any
		email, defaultChannel any
		accessToken           any
		mustChange, allowMail bool
		allowSave             bool
		sessionsRevokedAt     any
		deletedAt             any
		createdAt             int64
	}{
		{2, "alice", "Alice 蜂鸟 🚀", "$2a$10$fixture-not-a-real-bcrypt-hash-alice", "alice@example.test", "email", nil, false, true, false, nil, nil, cross931CreatedAtBase + 100},
		{3, "bob-🚀", "Bob " + cross931SpecialText, nil, nil, nil, "fixture-access-token-bob", true, false, true, cross931CreatedAtBase + 200, nil, cross931CreatedAtBase + 201},
		{4, `carol"quoted`, "Carol " + cross931SpecialText, "$2a$10$fixture-not-a-real-bcrypt-hash-carol", "carol+tag@example.test", nil, nil, false, false, true, nil, carolDeleted, cross931CreatedAtBase + 300},
		{5, `dave'backslash\`, "Dave " + cross931SpecialText, nil, "dave@example.test", "telegram", nil, false, true, true, daveRevoked, bobDeleted, cross931CreatedAtBase + 400},
		{cross931BigUserID, "bigint-user", "大整数用户 9007199254740993", "$2a$10$fixture-not-a-real-bcrypt-hash-big", "big@example.test", nil, "fixture-access-token-big", false, true, true, nil, nil, cross931CreatedAtBase + 500},
	}
	for _, u := range users {
		if err := insert(`INSERT INTO "User" ("id","username","displayName","passwordHash","role","status","email","defaultChannel","accessToken","mustChangePassword","allowSendEmailToOthers","allowSaveMessage","sessionsRevokedAt","deletedAt","createdAt") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			u.id, u.username, u.displayName, u.passwordHash, "user", "active", u.email, u.defaultChannel, u.accessToken, u.mustChange, u.allowMail, u.allowSave, u.sessionsRevokedAt, u.deletedAt, u.createdAt); err != nil {
			return fmt.Errorf("insert user %d: %w", u.id, err)
		}
	}

	type channelRow struct {
		id, ownerID                      int64
		name, ctype                      string
		description, config, accessToken any
		enabled                          bool
		createdAt                        int64
	}
	channels := []channelRow{
		{1, 1, "Email 主通道", "email", cross931SpecialText, `{"host":"smtp.example.test","port":587,"banner":"蜂鸟🚀 <tag> & \"quotes\""}`, "fixture-channel-token-1", true, cross931CreatedAtBase + 11},
		{2, 2, "bob-channel-🚀", "telegram", nil, `{"botToken":"fixture-not-real","chatId":"-100123"}`, nil, false, cross931CreatedAtBase + 12},
		{3, 3, `channel-"quoted"`, "webhook", cross931SpecialText, `{}`, nil, true, cross931CreatedAtBase + 13},
		{4, 5, "dave-discord", "discord", nil, `{"webhook":"https://example.test/hook"}`, "fixture-channel-token-4", true, cross931CreatedAtBase + 14},
		{5, cross931BigUserID, "big-owner-email", "email", "Big owner channel", `{"host":"smtp.example.test"}`, nil, true, cross931CreatedAtBase + 15},
		{cross931BigChannelID, 4, "big-channel-id", "bark", nil, `{"key":"fixture-bark"}`, nil, true, cross931CreatedAtBase + 16},
	}
	for _, c := range channels {
		if err := insert(`INSERT INTO "Channel" ("id","ownerId","name","type","description","enabled","config","accessToken","createdAt") VALUES (?,?,?,?,?,?,?,?,?)`,
			c.id, c.ownerID, c.name, c.ctype, c.description, c.enabled, c.config, c.accessToken, c.createdAt); err != nil {
			return fmt.Errorf("insert channel %d: %w", c.id, err)
		}
	}

	ownerIDs := []int64{1, 2, 3, 4, 5, cross931BigUserID}
	channelIDs := []int64{1, 2, 3, 4, 5, cross931BigChannelID}
	channelTypes := []string{"email", "telegram", "webhook", "discord", "email", "bark"}
	renderModes := []string{"markdown", "html", "text"}
	statuses := []string{"pending", "sent", "failed"}
	pad := strings.Repeat("蜂鸟推送 payload-🚀 ", cross931MessagePad)
	insertMessage := func(id int64, idx int) error {
		owner := ownerIDs[idx%len(ownerIDs)]
		var title, description, url, to any
		if idx%5 != 0 {
			title = fmt.Sprintf("标题 %d 🚀 \"quoted\" <b>", idx)
		}
		if idx%3 != 0 {
			description = fmt.Sprintf("desc-%d: %s", idx, cross931SpecialText)
		}
		if idx%4 != 0 {
			url = fmt.Sprintf("https://example.test/msg/%d?a=1&b=蜂鸟", idx)
		}
		if idx%6 != 0 {
			to = fmt.Sprintf("recipient-%d@example.test", idx)
		}
		var channelID any
		channelName := "通道-无"
		channelType := "email"
		if idx%17 != 0 {
			cid := channelIDs[idx%len(channelIDs)]
			channelID = cid
			channelName = fmt.Sprintf("通道-%d-🚀", cid)
			channelType = channelTypes[idx%len(channelTypes)]
		}
		content := fmt.Sprintf("消息 %04d %s %s", idx, cross931SpecialText, pad)
		uuid := fmt.Sprintf("uuid-%04d-蜂鸟-🚀", idx)
		return insert(`INSERT INTO "Message" ("id","ownerId","uuid","title","description","content","url","channelName","channelType","to","renderMode","status","channelId","createdAt") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, owner, uuid, title, description, content, url, channelName, channelType, to, renderModes[idx%len(renderModes)], statuses[idx%len(statuses)], channelID, cross931CreatedAtBase+1000+int64(idx))
	}
	for i := 1; i <= cross931MessageRows; i++ {
		if err := insertMessage(int64(i), i); err != nil {
			return fmt.Errorf("insert message %d: %w", i, err)
		}
	}
	if err := insertMessage(cross931BigMessageID, cross931MessageRows+1); err != nil {
		return fmt.Errorf("insert big message: %w", err)
	}

	deliveryStatuses := []string{"pending", "sent", "failed"}
	insertDelivery := func(id, messageID int64, idx int) error {
		status := deliveryStatuses[idx%len(deliveryStatuses)]
		var latency any
		if idx%4 != 0 {
			latency = int64(5 + idx*7)
		}
		var errText any
		if status == "failed" {
			errText = fmt.Sprintf("投递失败 %d: %s", idx, cross931SpecialText)
		}
		var channelID any
		channelName := "通道-无"
		if idx%5 != 0 {
			cid := channelIDs[idx%len(channelIDs)]
			channelID = cid
			channelName = fmt.Sprintf("通道-%d-🚀", cid)
		}
		return insert(`INSERT INTO "MessageDelivery" ("id","messageId","channelId","channelName","status","latencyMs","error","createdAt") VALUES (?,?,?,?,?,?,?,?)`,
			id, messageID, channelID, channelName, status, latency, errText, cross931CreatedAtBase+5000+int64(idx))
	}
	for i := 1; i <= cross931DeliveryRows; i++ {
		messageID := int64((i + 1) / 2)
		if err := insertDelivery(int64(i), messageID, i); err != nil {
			return fmt.Errorf("insert delivery %d: %w", i, err)
		}
	}
	if err := insertDelivery(cross931BigDeliveryID, cross931BigMessageID, cross931DeliveryRows+1); err != nil {
		return fmt.Errorf("insert big delivery: %w", err)
	}
	if err := insert(`UPDATE "MessageDelivery" SET "latencyMs" = ? WHERE "id" = ?`, cross931BigLatencyMs, cross931BigDeliveryID); err != nil {
		return fmt.Errorf("set big delivery latency: %w", err)
	}

	webhooks := []struct {
		id, ownerID                                   int64
		name, link, targetChannel, extract, construct string
		enabled                                       bool
		createdAt                                     int64
	}{
		{1, 1, "Hook 一", "https://example.test/hook/1?x=蜂鸟", "Email 主通道", `{"title":"$.title","body":"$.content"}`, `{"subject":"[蜂鸟] $title"}`, true, cross931CreatedAtBase + 21},
		{2, 2, "Hook 🚀 \"quoted\"", "https://example.test/hook/2?x=<tag>&y=" + "a", "bob-channel-🚀", `{"rule":"蜂鸟🚀"}`, `{}`, false, cross931CreatedAtBase + 22},
		{3, 3, "Hook 三", "https://example.test/hook/3", `channel-"quoted"`, `{"a":"` + cross931SpecialText + `"}`, `{"b":"` + cross931SpecialText + `"}`, true, cross931CreatedAtBase + 23},
		{4, 5, "Hook 四", "https://example.test/hook/4", "dave-discord", `{}`, `{"emoji":"👩‍👩‍👧‍👦"}`, true, cross931CreatedAtBase + 24},
		{cross931BigWebhookID, cross931BigUserID, "Hook big", "https://example.test/hook/big", "big-owner-email", `{"big":true}`, `{"n":9007199254740993}`, true, cross931CreatedAtBase + 25},
	}
	for _, w := range webhooks {
		if err := insert(`INSERT INTO "Webhook" ("id","ownerId","name","link","targetChannel","enabled","extractRule","constructRule","createdAt") VALUES (?,?,?,?,?,?,?,?,?)`,
			w.id, w.ownerID, w.name, w.link, w.targetChannel, w.enabled, w.extract, w.construct, w.createdAt); err != nil {
			return fmt.Errorf("insert webhook %d: %w", w.id, err)
		}
	}

	options := [][2]string{
		{"site.name", "蜂鸟推送 🚀 <NectarPush>"},
		{"site.banner", cross931SpecialText},
		{"custom.emoji", "👩‍👩‍👧‍👦"},
		{`quote"key\with'special`, `value "quoted" \ backslash` + "\n" + "second line"},
	}
	for _, o := range options {
		if err := insert(`INSERT INTO "Option" ("key","value") VALUES (?,?)`, o[0], o[1]); err != nil {
			return fmt.Errorf("insert option %q: %w", o[0], err)
		}
	}

	emailCodes := []struct {
		id                   int64
		email, code, purpose string
		token                any
		used                 bool
		expiresAt, createdAt int64
	}{
		{1, "alice@example.test", "123456", "login", "fixture-email-token-1", false, cross931CreatedAtBase + 60000, cross931CreatedAtBase + 31},
		{2, "bob@example.test", "654321", "reset-password", nil, true, cross931CreatedAtBase + 60001, cross931CreatedAtBase + 32},
		{3, "carol+tag@example.test", "000000", "verify-email", "fixture-email-token-3", false, cross931CreatedAtBase + 60002, cross931CreatedAtBase + 33},
		{4, "dave@example.test", "蜂鸟-code", "login", nil, true, cross931CreatedAtBase + 60003, cross931CreatedAtBase + 34},
		{cross931BigEmailCodeID, "big@example.test", "9007199254740993", "verify-email", "fixture-email-token-big", false, cross931CreatedAtBase + 60004, cross931CreatedAtBase + 35},
	}
	for _, e := range emailCodes {
		if err := insert(`INSERT INTO "EmailCode" ("id","email","code","purpose","token","used","expiresAt","createdAt") VALUES (?,?,?,?,?,?,?,?)`,
			e.id, e.email, e.code, e.purpose, e.token, e.used, e.expiresAt, e.createdAt); err != nil {
			return fmt.Errorf("insert email code %d: %w", e.id, err)
		}
	}

	oauths := []struct {
		id, userID      int64
		provider, oauth string
		createdAt       int64
	}{
		{1, 2, "github", "gh-alice-🚀", cross931CreatedAtBase + 41},
		{2, 3, "google", "g-bob-" + cross931SpecialText, cross931CreatedAtBase + 42},
		{3, 4, "github", "gh-carol", cross931CreatedAtBase + 43},
		{4, 5, "google", "g-dave-" + cross931SpecialText, cross931CreatedAtBase + 44},
		{cross931BigOAuthBinding, cross931BigUserID, "github", "gh-big-9007199254740993", cross931CreatedAtBase + 45},
	}
	for _, o := range oauths {
		if err := insert(`INSERT INTO "OAuthBinding" ("id","userId","provider","oauthId","createdAt") VALUES (?,?,?,?,?)`,
			o.id, o.userID, o.provider, o.oauth, o.createdAt); err != nil {
			return fmt.Errorf("insert oauth binding %d: %w", o.id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit fixture transaction: %w", err)
	}
	return nil
}

type cross931Dump struct {
	Rows        map[string][][]any
	Counts      map[string]int64
	Digests     map[string]string
	TotalRows   int64
	TotalDigest string
}

func cross931DumpFromHandle(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) cross931Dump {
	t.Helper()
	dump := cross931Dump{
		Rows:    make(map[string][][]any, len(appTables)),
		Counts:  make(map[string]int64, len(appTables)),
		Digests: make(map[string]string, len(appTables)),
	}
	totalHash := sha256.New()
	for _, table := range appTables {
		rows := queryRowsNormalized(t, ctx, handle, engine, table)
		if rows == nil {
			rows = [][]any{}
		}
		tableHash := sha256.New()
		for _, row := range rows {
			line, err := json.Marshal(row)
			if err != nil {
				t.Fatalf("marshal %s row: %v", table, err)
			}
			_, _ = tableHash.Write(line)
			_, _ = tableHash.Write([]byte("\n"))
		}
		sum := hex.EncodeToString(tableHash.Sum(nil))
		dump.Rows[table] = rows
		dump.Counts[table] = int64(len(rows))
		dump.Digests[table] = sum
		dump.TotalRows += int64(len(rows))
		_, _ = fmt.Fprintf(totalHash, "%s|%d|%s\n", table, len(rows), sum)
	}
	dump.TotalDigest = hex.EncodeToString(totalHash.Sum(nil))
	return dump
}

func cross931LogDump(t *testing.T, label, engine string, dump cross931Dump) {
	t.Helper()
	for _, table := range appTables {
		t.Logf("CROSS931 evidence test=%s label=%s engine=%s table=%s rows=%d digest=%s",
			t.Name(), label, engine, table, dump.Counts[table], dump.Digests[table])
	}
	t.Logf("CROSS931 evidence test=%s label=%s engine=%s total_rows=%d total_digest=%s",
		t.Name(), label, engine, dump.TotalRows, dump.TotalDigest)
}

func cross931AssertExpected(t *testing.T, label string, dump cross931Dump) {
	t.Helper()
	var total int64
	for _, table := range appTables {
		want, ok := cross931ExpectedCounts[table]
		if !ok {
			t.Fatalf("%s: expected count missing for table %s", label, table)
		}
		if dump.Counts[table] != want {
			t.Fatalf("%s: table %s rows = %d, want %d", label, table, dump.Counts[table], want)
		}
		if wantDigest, ok := cross931ExpectedDigests[table]; ok && dump.Digests[table] != wantDigest {
			t.Fatalf("%s: table %s digest = %s, want %s", label, table, dump.Digests[table], wantDigest)
		}
		total += want
	}
	if total != 931 {
		t.Fatalf("%s: expected fixture total = %d, want 931", label, total)
	}
	if dump.TotalRows != 931 {
		t.Fatalf("%s: dump rows = %d, want 931", label, dump.TotalRows)
	}
}

func cross931AssertDumpsEqual(t *testing.T, label string, want, got cross931Dump) {
	t.Helper()
	for _, table := range appTables {
		if want.Counts[table] != got.Counts[table] {
			t.Fatalf("%s: table %s row count mismatch: want %d, got %d", label, table, want.Counts[table], got.Counts[table])
		}
		if want.Digests[table] != got.Digests[table] {
			for i := range want.Rows[table] {
				if i >= len(got.Rows[table]) || !reflect.DeepEqual(want.Rows[table][i], got.Rows[table][i]) {
					t.Fatalf("%s: table %s row %d differs (want digest %s, got %s)", label, table, i, want.Digests[table], got.Digests[table])
				}
			}
			t.Fatalf("%s: table %s digest mismatch without a row diff", label, table)
		}
		if !reflect.DeepEqual(want.Rows[table], got.Rows[table]) {
			t.Fatalf("%s: table %s rows differ despite equal digests", label, table)
		}
	}
	if want.TotalRows != got.TotalRows || want.TotalDigest != got.TotalDigest {
		t.Fatalf("%s: total mismatch: want rows=%d digest=%s, got rows=%d digest=%s",
			label, want.TotalRows, want.TotalDigest, got.TotalRows, got.TotalDigest)
	}
}

func cross931MaxIDs(dump cross931Dump) map[string]int64 {
	result := make(map[string]int64, len(autoIncrementTables))
	for _, table := range autoIncrementTables {
		var max int64
		for _, row := range dump.Rows[table] {
			if id, ok := row[0].(int64); ok && id > max {
				max = id
			}
		}
		result[table] = max
	}
	return result
}

func cross931AssertSequences(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine, maxIDs map[string]int64) {
	t.Helper()
	actual := readSequenceSnapshot(t, ctx, handle, engine)
	for _, table := range autoIncrementTables {
		maxID := maxIDs[table]
		got := actual[table]
		switch engine {
		case db.EngineSQLite:
			if maxID == 0 {
				if got.Exists {
					t.Fatalf("sqlite_sequence %s = %d, want absent for empty table", table, got.Value)
				}
			} else if !got.Exists || got.Value != maxID {
				t.Fatalf("sqlite_sequence %s = %+v, want seq %d", table, got, maxID)
			}
		case db.EngineMySQL:
			wantNext := maxID + 1
			if maxID == 0 {
				wantNext = 1
			}
			if !got.Exists || got.NextID != wantNext {
				t.Fatalf("MySQL AUTO_INCREMENT %s = %+v, want next %d", table, got, wantNext)
			}
		case db.EnginePostgres:
			if maxID == 0 {
				if !got.Exists || got.Value != 1 || got.Called {
					t.Fatalf("PG sequence %s = %+v, want last_value=1 is_called=false for empty table", table, got)
				}
			} else {
				exact := got.Exists && got.Value == maxID && got.Called
				restarted := got.Exists && got.Value == maxID+1 && !got.Called
				if !exact && !restarted {
					t.Fatalf("PG sequence %s = %+v, want last_value=%d is_called=true or last_value=%d is_called=false", table, got, maxID, maxID+1)
				}
			}
		}
		t.Logf("CROSS931 evidence test=%s engine=%s sequence_table=%s max_id=%d state=%+v", t.Name(), engine, table, maxID, got)
	}
}

func cross931AssertGeneratedIDs(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine, maxIDs map[string]int64) {
	t.Helper()
	probes := []struct {
		table   string
		columns []string
		values  []any
	}{
		{
			"User",
			[]string{"username", "displayName", "role", "status", "mustChangePassword", "allowSendEmailToOthers", "allowSaveMessage", "createdAt"},
			[]any{"probe-next-user", "Probe", "user", "active", false, false, true, fixtureCreatedAt},
		},
		{
			"Channel",
			[]string{"ownerId", "name", "type", "enabled", "config", "createdAt"},
			[]any{cross931BigUserID, "probe-next-channel", "email", true, "{}", fixtureCreatedAt},
		},
		{
			"Webhook",
			[]string{"ownerId", "name", "link", "targetChannel", "enabled", "extractRule", "constructRule", "createdAt"},
			[]any{cross931BigUserID, "probe-next-hook", "https://example.com/probe-next-hook", "primary", true, "{}", "{}", fixtureCreatedAt},
		},
		{
			"EmailCode",
			[]string{"email", "code", "purpose", "used", "expiresAt", "createdAt"},
			[]any{"probe@example.com", "654321", "login", false, fixtureCreatedAt + 3600000, fixtureCreatedAt},
		},
		{
			"OAuthBinding",
			[]string{"userId", "provider", "oauthId", "createdAt"},
			[]any{int64(2), "probe", "probe-oauth", fixtureCreatedAt},
		},
		{
			"Message",
			[]string{"ownerId", "uuid", "channelName", "channelType", "renderMode", "status", "createdAt"},
			[]any{cross931BigUserID, "probe-next-message", "primary", "email", "markdown", "pending", fixtureCreatedAt},
		},
		{
			"MessageDelivery",
			[]string{"messageId", "channelName", "status", "createdAt"},
			[]any{cross931BigMessageID, "primary", "pending", fixtureCreatedAt},
		},
	}
	for _, probe := range probes {
		quoted := make([]string, len(probe.columns))
		marks := make([]string, len(probe.columns))
		for i, column := range probe.columns {
			quoted[i] = quoteIdent(engine, column)
			marks[i] = placeholder(engine, i+1)
		}
		insert := "INSERT INTO " + quoteIdent(engine, probe.table) + " (" + joinStrings(quoted, ", ") +
			") VALUES (" + joinStrings(marks, ", ") + ")"
		want := maxIDs[probe.table] + 1
		var got int64
		switch engine {
		case db.EnginePostgres:
			if err := handle.QueryRowContext(ctx, insert+" RETURNING "+quoteIdent(engine, "id"), probe.values...).Scan(&got); err != nil {
				t.Fatalf("insert probe into %s: %v", probe.table, err)
			}
		default:
			result, err := handle.ExecContext(ctx, insert, probe.values...)
			if err != nil {
				t.Fatalf("insert probe into %s: %v", probe.table, err)
			}
			got, err = result.LastInsertId()
			if err != nil {
				t.Fatalf("last insert id for %s: %v", probe.table, err)
			}
		}
		if got != want {
			t.Fatalf("generated id for %s probe = %d, want %d", probe.table, got, want)
		}
	}
}

// cross931LegacyV1Archive converts a strict version 2 archive produced from
// the 931-row fixture into a complete version 1 archive: the header version
// becomes 1 and the footer line is dropped, while all data records stay
// byte-identical.
func cross931LegacyV1Archive(t *testing.T, strictV2 []byte) []byte {
	t.Helper()
	trimmed := bytes.TrimSuffix(strictV2, []byte("\n"))
	lines := bytes.Split(trimmed, []byte("\n"))
	if len(lines) < 3 {
		t.Fatalf("strict v2 archive has only %d lines", len(lines))
	}
	var header map[string]any
	decoder := json.NewDecoder(bytes.NewReader(lines[0]))
	decoder.UseNumber()
	if err := decoder.Decode(&header); err != nil {
		t.Fatalf("decode strict v2 header: %v", err)
	}
	if header["type"] != "header" {
		t.Fatalf("strict v2 first record type = %v, want header", header["type"])
	}
	if version, ok := header["version"].(json.Number); !ok || version.String() != "2" {
		t.Fatalf("strict v2 header version = %v, want 2", header["version"])
	}
	var footer map[string]any
	if err := json.Unmarshal(lines[len(lines)-1], &footer); err != nil {
		t.Fatalf("decode strict v2 footer: %v", err)
	}
	if footer["type"] != "footer" {
		t.Fatalf("strict v2 last record type = %v, want footer", footer["type"])
	}
	header["version"] = json.Number("1")
	newHeader, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("encode legacy v1 header: %v", err)
	}
	legacyLines := make([][]byte, 0, len(lines)-1)
	legacyLines = append(legacyLines, newHeader)
	legacyLines = append(legacyLines, lines[1:len(lines)-1]...)
	result := bytes.Join(legacyLines, []byte("\n"))
	result = append(result, '\n')
	parsed, err := Parse(bytes.NewReader(result))
	if err != nil {
		t.Fatalf("parse converted legacy v1 archive: %v", err)
	}
	if !parsed.Legacy || parsed.Header.Version != 1 {
		t.Fatalf("converted archive legacy=%t version=%d, want legacy v1", parsed.Legacy, parsed.Header.Version)
	}
	for _, table := range appTables {
		if len(parsed.Rows[table]) != int(cross931ExpectedCounts[table]) {
			t.Fatalf("converted legacy v1 %s rows = %d, want %d", table, len(parsed.Rows[table]), cross931ExpectedCounts[table])
		}
	}
	return result
}

func cross931LegacyManifest(t *testing.T, legacy []byte, dump cross931Dump) *LegacyManifest {
	t.Helper()
	counts := make(map[string]int, len(appTables))
	for _, table := range appTables {
		counts[table] = int(dump.Counts[table])
	}
	return legacyManifestForArchive(t, legacy, counts)
}

func cross931SourceDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read cross931 source for digest: %v", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
