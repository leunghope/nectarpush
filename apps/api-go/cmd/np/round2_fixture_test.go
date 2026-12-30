package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
)

// Synthetic fixture content. These are deliberately hostile-to-encoders text
// values (quotes, backslashes, newlines, HTML, CJK, emoji, ZWJ sequence) and
// clearly fake tokens; no real credential or production data is involved.
const round2SpecialText = "蜂鸟🚀 emoji 👩‍👩‍👧‍👦 | quotes \"double\" 'single' `backtick` \\backslash\nnewline\ttab <tag>&amp; 100% + plus"

const (
	round2BigUserID         = int64(9007199254740993) // 2^53 + 1, beyond float64 integer precision
	round2BigChannelID      = int64(9007199254740991) // 2^53 - 1
	round2BigMessageID      = int64(9007199254740993)
	round2BigDeliveryID     = int64(9007199254740997) // 2^53 + 5
	round2BigLatencyMs      = int64(9007199254740999) // 2^53 + 7
	round2BigWebhookID      = int64(9007199254740995) // 2^53 + 3
	round2BigEmailCodeID    = int64(9007199254740991)
	round2BigOAuthBinding   = int64(9007199254740989)
	round2LargeMessageRows  = 599 // plus one big-ID message = 600 rows
	round2LargeDeliveryRows = 299 // plus one big-ID delivery = 300 rows
	round2MessagePadRepeat  = 46
)

var round2CreatedAtBase = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC).UnixMilli()

func round2OpenWriteSQLite(t *testing.T, ctx context.Context, path string) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir fixture dir: %v", err)
	}
	handle, _, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open sqlite fixture: %v", err)
	}
	if _, err := db.ApplyMigrations(ctx, handle); err != nil {
		_ = handle.Close()
		t.Fatalf("migrate sqlite fixture: %v", err)
	}
	return handle
}

// round2BuildSmallFixture creates a migrated SQLite database seeded with root
// only: seven of the eight application tables legitimately contain zero rows.
func round2BuildSmallFixture(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	handle, _, err := db.OpenDatabaseWithEngine(path)
	if err != nil {
		t.Fatalf("open small fixture: %v", err)
	}
	if _, err := db.ApplyMigrations(ctx, handle); err != nil {
		_ = handle.Close()
		t.Fatalf("migrate small fixture: %v", err)
	}
	if err := db.SeedRoot(ctx, handle, apihttp.HashPassword); err != nil {
		_ = handle.Close()
		t.Fatalf("seed small fixture: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close small fixture: %v", err)
	}
}

// round2BuildLargeFixture creates a migrated SQLite database containing all
// eight tables, with zero-row coverage supplied by the small fixture and large
// volume (~1 MiB JSONL) supplied here.
func round2BuildLargeFixture(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	handle := round2OpenWriteSQLite(t, ctx, path)
	defer func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close large fixture: %v", err)
		}
	}()
	if err := db.SeedRoot(ctx, handle, apihttp.HashPassword); err != nil {
		t.Fatalf("seed large fixture: %v", err)
	}
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin fixture tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	bobDeleted := round2CreatedAtBase + 1234
	carolDeleted := round2CreatedAtBase + 2345
	daveRevoked := round2CreatedAtBase + 3456

	// The oauthProvider/oauthId single-binding columns were moved to
	// OAuthBinding by migration 20261113035000_oauth_bindings.sql, so the
	// fixture must target the final (post-migration) User shape.
	userStmt, err := tx.PrepareContext(ctx, `INSERT INTO "User" ("id","username","displayName","passwordHash","role","status","email","defaultChannel","accessToken","mustChangePassword","allowSendEmailToOthers","allowSaveMessage","sessionsRevokedAt","deletedAt","createdAt") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare user insert: %v", err)
	}
	defer func() { _ = userStmt.Close() }()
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
		{2, "alice", "Alice 蜂鸟 🚀", "$2a$10$fixture-not-a-real-bcrypt-hash-alice", "alice@example.test", "email", nil, false, true, false, nil, nil, round2CreatedAtBase + 100},
		{3, "bob-🚀", "Bob " + round2SpecialText, nil, nil, nil, "fixture-access-token-bob", true, false, true, round2CreatedAtBase + 200, nil, round2CreatedAtBase + 201},
		{4, `carol"quoted`, "Carol " + round2SpecialText, "$2a$10$fixture-not-a-real-bcrypt-hash-carol", "carol+tag@example.test", nil, nil, false, false, true, nil, carolDeleted, round2CreatedAtBase + 300},
		{5, `dave'backslash\`, "Dave " + round2SpecialText, nil, "dave@example.test", "telegram", nil, false, true, true, daveRevoked, bobDeleted, round2CreatedAtBase + 400},
		{round2BigUserID, "bigint-user", "大整数用户 9007199254740993", "$2a$10$fixture-not-a-real-bcrypt-hash-big", "big@example.test", nil, "fixture-access-token-big", false, true, true, nil, nil, round2CreatedAtBase + 500},
	}
	for _, u := range users {
		if _, err := userStmt.ExecContext(ctx, u.id, u.username, u.displayName, u.passwordHash, "user", "active", u.email, u.defaultChannel, u.accessToken, u.mustChange, u.allowMail, u.allowSave, u.sessionsRevokedAt, u.deletedAt, u.createdAt); err != nil {
			t.Fatalf("insert user %d: %v", u.id, err)
		}
	}

	channelStmt, err := tx.PrepareContext(ctx, `INSERT INTO "Channel" ("id","ownerId","name","type","description","enabled","config","accessToken","createdAt") VALUES (?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare channel insert: %v", err)
	}
	defer func() { _ = channelStmt.Close() }()
	type channelRow struct {
		id, ownerID                      int64
		name, ctype                      string
		description, config, accessToken any
		enabled                          bool
		createdAt                        int64
	}
	channels := []channelRow{
		{1, 1, "Email 主通道", "email", round2SpecialText, `{"host":"smtp.example.test","port":587,"banner":"蜂鸟🚀 <tag> & \"quotes\""}`, "fixture-channel-token-1", true, round2CreatedAtBase + 11},
		{2, 2, "bob-channel-🚀", "telegram", nil, `{"botToken":"fixture-not-real","chatId":"-100123"}`, nil, false, round2CreatedAtBase + 12},
		{3, 3, `channel-"quoted"`, "webhook", round2SpecialText, `{}`, nil, true, round2CreatedAtBase + 13},
		{4, 5, "dave-discord", "discord", nil, `{"webhook":"https://example.test/hook"}`, "fixture-channel-token-4", true, round2CreatedAtBase + 14},
		{5, round2BigUserID, "big-owner-email", "email", "Big owner channel", `{"host":"smtp.example.test"}`, nil, true, round2CreatedAtBase + 15},
		{round2BigChannelID, 4, "big-channel-id", "bark", nil, `{"key":"fixture-bark"}`, nil, true, round2CreatedAtBase + 16},
	}
	for _, c := range channels {
		if _, err := channelStmt.ExecContext(ctx, c.id, c.ownerID, c.name, c.ctype, c.description, c.enabled, c.config, c.accessToken, c.createdAt); err != nil {
			t.Fatalf("insert channel %d: %v", c.id, err)
		}
	}

	messageStmt, err := tx.PrepareContext(ctx, `INSERT INTO "Message" ("id","ownerId","uuid","title","description","content","url","channelName","channelType","to","renderMode","status","channelId","createdAt") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare message insert: %v", err)
	}
	defer func() { _ = messageStmt.Close() }()
	ownerIDs := []int64{1, 2, 3, 4, 5, round2BigUserID}
	channelIDs := []int64{1, 2, 3, 4, 5, round2BigChannelID}
	channelTypes := []string{"email", "telegram", "webhook", "discord", "email", "bark"}
	renderModes := []string{"markdown", "html", "text"}
	statuses := []string{"pending", "sent", "failed"}
	pad := strings.Repeat("蜂鸟推送 payload-🚀 ", round2MessagePadRepeat)
	insertMessage := func(id int64, idx int) error {
		owner := ownerIDs[idx%len(ownerIDs)]
		var title, description, url, to any
		if idx%5 != 0 {
			title = fmt.Sprintf("标题 %d 🚀 \"quoted\" <b>", idx)
		}
		if idx%3 != 0 {
			description = fmt.Sprintf("desc-%d: %s", idx, round2SpecialText)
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
		content := fmt.Sprintf("消息 %04d %s %s", idx, round2SpecialText, pad)
		uuid := fmt.Sprintf("uuid-%04d-蜂鸟-🚀", idx)
		_, err := messageStmt.ExecContext(ctx, id, owner, uuid, title, description, content, url, channelName, channelType, to, renderModes[idx%len(renderModes)], statuses[idx%len(statuses)], channelID, round2CreatedAtBase+1000+int64(idx))
		return err
	}
	for i := 1; i <= round2LargeMessageRows; i++ {
		if err := insertMessage(int64(i), i); err != nil {
			t.Fatalf("insert message %d: %v", i, err)
		}
	}
	if err := insertMessage(round2BigMessageID, round2LargeMessageRows+1); err != nil {
		t.Fatalf("insert big message: %v", err)
	}

	deliveryStmt, err := tx.PrepareContext(ctx, `INSERT INTO "MessageDelivery" ("id","messageId","channelId","channelName","status","latencyMs","error","createdAt") VALUES (?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare delivery insert: %v", err)
	}
	defer func() { _ = deliveryStmt.Close() }()
	deliveryStatuses := []string{"pending", "sent", "failed"}
	insertDelivery := func(id, messageID int64, idx int) error {
		status := deliveryStatuses[idx%len(deliveryStatuses)]
		var latency any
		if idx%4 != 0 {
			latency = int64(5 + idx*7)
		}
		var errText any
		if status == "failed" {
			errText = fmt.Sprintf("投递失败 %d: %s", idx, round2SpecialText)
		}
		var channelID any
		channelName := "通道-无"
		if idx%5 != 0 {
			cid := channelIDs[idx%len(channelIDs)]
			channelID = cid
			channelName = fmt.Sprintf("通道-%d-🚀", cid)
		}
		_, err := deliveryStmt.ExecContext(ctx, id, messageID, channelID, channelName, status, latency, errText, round2CreatedAtBase+5000+int64(idx))
		return err
	}
	for i := 1; i <= round2LargeDeliveryRows; i++ {
		// Two deliveries per message for the first messages, mirroring the
		// R-03.1 reproduction shape (MessageDelivery is the last table).
		messageID := int64((i + 1) / 2)
		if err := insertDelivery(int64(i), messageID, i); err != nil {
			t.Fatalf("insert delivery %d: %v", i, err)
		}
	}
	if err := insertDelivery(round2BigDeliveryID, round2BigMessageID, round2LargeDeliveryRows+1); err != nil {
		t.Fatalf("insert big delivery: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "MessageDelivery" SET "latencyMs" = ? WHERE "id" = ?`, round2BigLatencyMs, round2BigDeliveryID); err != nil {
		t.Fatalf("set big latency: %v", err)
	}

	webhookStmt, err := tx.PrepareContext(ctx, `INSERT INTO "Webhook" ("id","ownerId","name","link","targetChannel","enabled","extractRule","constructRule","createdAt") VALUES (?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare webhook insert: %v", err)
	}
	defer func() { _ = webhookStmt.Close() }()
	webhooks := []struct {
		id, ownerID                                   int64
		name, link, targetChannel, extract, construct string
		enabled                                       bool
		createdAt                                     int64
	}{
		{1, 1, "Hook 一", "https://example.test/hook/1?x=蜂鸟", "Email 主通道", `{"title":"$.title","body":"$.content"}`, `{"subject":"[蜂鸟] $title"}`, true, round2CreatedAtBase + 21},
		{2, 2, "Hook 🚀 \"quoted\"", "https://example.test/hook/2?x=<tag>&y=" + "a", "bob-channel-🚀", `{"rule":"蜂鸟🚀"}`, `{}`, false, round2CreatedAtBase + 22},
		{3, 3, "Hook 三", "https://example.test/hook/3", `channel-"quoted"`, `{"a":"` + round2SpecialText + `"}`, `{"b":"` + round2SpecialText + `"}`, true, round2CreatedAtBase + 23},
		{4, 5, "Hook 四", "https://example.test/hook/4", "dave-discord", `{}`, `{"emoji":"👩‍👩‍👧‍👦"}`, true, round2CreatedAtBase + 24},
		{round2BigWebhookID, round2BigUserID, "Hook big", "https://example.test/hook/big", "big-owner-email", `{"big":true}`, `{"n":9007199254740993}`, true, round2CreatedAtBase + 25},
	}
	for _, w := range webhooks {
		if _, err := webhookStmt.ExecContext(ctx, w.id, w.ownerID, w.name, w.link, w.targetChannel, w.enabled, w.extract, w.construct, w.createdAt); err != nil {
			t.Fatalf("insert webhook %d: %v", w.id, err)
		}
	}

	optionStmt, err := tx.PrepareContext(ctx, `INSERT INTO "Option" ("key","value") VALUES (?,?)`)
	if err != nil {
		t.Fatalf("prepare option insert: %v", err)
	}
	defer func() { _ = optionStmt.Close() }()
	options := [][2]string{
		{"site.name", "蜂鸟推送 🚀 <NectarPush>"},
		{"site.banner", round2SpecialText},
		{"custom.emoji", "👩‍👩‍👧‍👦"},
		{`quote"key\with'special`, `value "quoted" \ backslash` + "\n" + "second line"},
	}
	for _, o := range options {
		if _, err := optionStmt.ExecContext(ctx, o[0], o[1]); err != nil {
			t.Fatalf("insert option %q: %v", o[0], err)
		}
	}

	emailStmt, err := tx.PrepareContext(ctx, `INSERT INTO "EmailCode" ("id","email","code","purpose","token","used","expiresAt","createdAt") VALUES (?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare email code insert: %v", err)
	}
	defer func() { _ = emailStmt.Close() }()
	emailCodes := []struct {
		id                   int64
		email, code, purpose string
		token                any
		used                 bool
		expiresAt, createdAt int64
	}{
		{1, "alice@example.test", "123456", "login", "fixture-email-token-1", false, round2CreatedAtBase + 60000, round2CreatedAtBase + 31},
		{2, "bob@example.test", "654321", "reset-password", nil, true, round2CreatedAtBase + 60001, round2CreatedAtBase + 32},
		{3, "carol+tag@example.test", "000000", "verify-email", "fixture-email-token-3", false, round2CreatedAtBase + 60002, round2CreatedAtBase + 33},
		{4, "dave@example.test", "蜂鸟-code", "login", nil, true, round2CreatedAtBase + 60003, round2CreatedAtBase + 34},
		{round2BigEmailCodeID, "big@example.test", "9007199254740993", "verify-email", "fixture-email-token-big", false, round2CreatedAtBase + 60004, round2CreatedAtBase + 35},
	}
	for _, e := range emailCodes {
		if _, err := emailStmt.ExecContext(ctx, e.id, e.email, e.code, e.purpose, e.token, e.used, e.expiresAt, e.createdAt); err != nil {
			t.Fatalf("insert email code %d: %v", e.id, err)
		}
	}

	oauthStmt, err := tx.PrepareContext(ctx, `INSERT INTO "OAuthBinding" ("id","userId","provider","oauthId","createdAt") VALUES (?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare oauth insert: %v", err)
	}
	defer func() { _ = oauthStmt.Close() }()
	oauths := []struct {
		id, userID      int64
		provider, oauth string
		createdAt       int64
	}{
		{1, 2, "github", "gh-alice-🚀", round2CreatedAtBase + 41},
		{2, 3, "google", "g-bob-" + round2SpecialText, round2CreatedAtBase + 42},
		{3, 4, "github", "gh-carol", round2CreatedAtBase + 43},
		{4, 5, "google", "g-dave-" + round2SpecialText, round2CreatedAtBase + 44},
		{round2BigOAuthBinding, round2BigUserID, "github", "gh-big-9007199254740993", round2CreatedAtBase + 45},
	}
	for _, o := range oauths {
		if _, err := oauthStmt.ExecContext(ctx, o.id, o.userID, o.provider, o.oauth, o.createdAt); err != nil {
			t.Fatalf("insert oauth binding %d: %v", o.id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit fixture tx: %v", err)
	}
}

// round2BackupCLI runs `np backup` and fails the test on a non-zero exit.
func round2BackupCLI(t *testing.T, ws *round2Workspace, sourceDB, outPath string) round2CLIResult {
	t.Helper()
	res := round2RunCLI(t, ws, nil, "backup", "--db", sourceDB, "--out", outPath)
	if res.Code != 0 {
		t.Fatalf("np backup failed: exit=%d stderr=%s", res.Code, res.Stderr)
	}
	return res
}

// round2GzipFile compresses src to dst; it mirrors an operator compressing a
// plain JSONL backup before storing or transferring it.
func round2GzipFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read backup for gzip: %v", err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Name = ""
	zw.ModTime = time.Unix(0, 0).UTC()
	if _, err := zw.Write(data); err != nil {
		t.Fatalf("gzip backup: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	if err := os.WriteFile(dst, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write gzip backup: %v", err)
	}
}

// round2SplitV2Lines returns the raw lines of a v2 JSONL backup plus the
// decoded JSON objects, for controlled mutation in negative tests.
func round2SplitV2Lines(t *testing.T, path string) ([][]byte, []map[string]any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	rawLines := bytes.Split(data, []byte("\n"))
	objects := make([]map[string]any, 0, len(rawLines))
	for i, line := range rawLines {
		var obj map[string]any
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&obj); err != nil {
			t.Fatalf("decode backup line %d: %v", i+1, err)
		}
		objects = append(objects, obj)
	}
	return rawLines, objects
}

// round2WriteV1FromV2 writes a legacy v1 backup: header version changed to 1,
// footer dropped, all table headers and row lines preserved verbatim. If
// dropLastRecord is true, the last complete-json row line is removed (the
// R-03.1 complete-record-boundary truncation).
func round2WriteV1FromV2(t *testing.T, v2Path, v1Path string, dropLastRecord bool) (originalRows, keptRows int, droppedLine []byte) {
	t.Helper()
	rawLines, objects := round2SplitV2Lines(t, v2Path)
	if len(objects) < 3 || objects[0]["type"] != "header" || objects[len(objects)-1]["type"] != "footer" {
		t.Fatalf("v2 backup does not have expected header/footer")
	}
	body := rawLines[:len(rawLines)-1] // drop footer
	headerLine, objects := body[0], objects[:len(objects)-1]
	if objects[0]["type"] != "header" {
		t.Fatalf("first line is not header")
	}
	var header map[string]any
	if err := json.Unmarshal(headerLine, &header); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	header["version"] = json.Number("1")
	// Preserve the field order and shape closely enough; JSON key order is
	// irrelevant to Parse.
	newHeader, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("encode v1 header: %v", err)
	}
	lines := make([][]byte, 0, len(body))
	lines = append(lines, newHeader)
	lines = append(lines, body[1:]...)

	for _, obj := range objects[1:] {
		if obj["type"] == "row" {
			originalRows++
		}
	}
	if dropLastRecord {
		for i := len(lines) - 1; i >= 1; i-- {
			if objects[i]["type"] == "row" {
				droppedLine = append([]byte(nil), lines[i]...)
				lines = append(lines[:i], lines[i+1:]...)
				break
			}
		}
		if droppedLine == nil {
			t.Fatalf("no row line to drop")
		}
	}
	var out bytes.Buffer
	for _, line := range lines {
		out.Write(line)
		out.WriteByte('\n')
	}
	if err := os.WriteFile(v1Path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write v1 backup: %v", err)
	}
	keptRows = originalRows
	if dropLastRecord {
		keptRows = originalRows - 1
	}
	return originalRows, keptRows, droppedLine
}

// round2WriteV1Variant drops trailing table headers/records from a v2 backup
// to build v1 files with missing final table(s), rows removed, etc.
func round2WriteV1WithoutLastTable(t *testing.T, v2Path, v1Path string) {
	t.Helper()
	rawLines, objects := round2SplitV2Lines(t, v2Path)
	body := rawLines[:len(rawLines)-1]
	objects = objects[:len(objects)-1]
	// Last table in the contract is MessageDelivery; remove its table header
	// and row lines.
	cut := len(body)
	for i := len(body) - 1; i >= 0; i-- {
		if objects[i]["type"] == "table" {
			if objects[i]["name"] != "MessageDelivery" {
				t.Fatalf("last table is %v, expected MessageDelivery", objects[i]["name"])
			}
			cut = i
			break
		}
	}
	if cut == len(body) {
		t.Fatalf("no table header found")
	}
	headerLine := body[0]
	var header map[string]any
	if err := json.Unmarshal(headerLine, &header); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	header["version"] = json.Number("1")
	newHeader, _ := json.Marshal(header)
	lines := [][]byte{newHeader}
	lines = append(lines, body[1:cut]...)
	var out bytes.Buffer
	for _, line := range lines {
		out.Write(line)
		out.WriteByte('\n')
	}
	if err := os.WriteFile(v1Path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write v1 without last table: %v", err)
	}
}

// round2WriteV1HeaderOnly writes only the v1 header and the eight table
// headers (no rows anywhere).
func round2WriteV1HeaderOnly(t *testing.T, v2Path, v1Path string) {
	t.Helper()
	rawLines, objects := round2SplitV2Lines(t, v2Path)
	headerLine := rawLines[0]
	var header map[string]any
	if err := json.Unmarshal(headerLine, &header); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	header["version"] = json.Number("1")
	newHeader, _ := json.Marshal(header)
	lines := [][]byte{newHeader}
	count := 0
	for i := 1; i < len(objects)-1; i++ {
		if objects[i]["type"] == "table" {
			lines = append(lines, rawLines[i])
			count++
		}
	}
	if count != 8 {
		t.Fatalf("expected 8 table headers, got %d", count)
	}
	var out bytes.Buffer
	for _, line := range lines {
		out.Write(line)
		out.WriteByte('\n')
	}
	if err := os.WriteFile(v1Path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write v1 header-only: %v", err)
	}
}

// round2CopyFile copies src to dst with 0600 permissions.
func round2CopyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read for copy: %v", err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write copy: %v", err)
	}
}
