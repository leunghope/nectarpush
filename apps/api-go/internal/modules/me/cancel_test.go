// VD-10 regression tests: request cancellation / client disconnect during
// PATCH /api/me (password change). The contract under test is not "the write
// always wins" or "the write always rolls back"; it is that the outcome is
// always an all-or-nothing commit of the single UPDATE, so a client that lost
// the response can still decide which password is current by logging in.
//
//   - deterministic unit test: cancelling the context while the password is
//     being hashed (before the UPDATE runs) must leave the row untouched.
//   - HTTP-level probe: a real connection that sends the complete PATCH and
//     then closes must leave either the old or the new credential valid, never
//     both, never neither, and the display name must agree with that outcome.
//
// The HTTP probe is timing dependent by nature (whether the close is observed
// before or after the commit), so it only asserts the invariant; it does not
// assert which side wins.
package me_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/me"
)

// TestUpdateMeCanceledDuringHashingLeavesPasswordUnchanged [go] is the
// deterministic half of VD-10: the request context is cancelled from inside
// the password-hashing hook, i.e. after every validation and the old-password
// check have passed but before UpdateMeProfile runs. The UPDATE must fail with
// the cancelled context and nothing may be written.
func TestUpdateMeCanceledDuringHashingLeavesPasswordUnchanged(t *testing.T) {
	handle := newTestDB(t)
	const (
		username  = "vd10-cancel-service"
		oldPass   = "old-pass-vd10"
		newPass   = "new-pass-vd10"
		beforeDsp = "Before Cancel"
		afterDsp  = "After Cancel"
	)
	user := seedUser(t, handle, userSpec{
		username: username, password: oldPass, role: "user",
		displayName: beforeDsp, mustChangePassword: true,
	})

	var beforeHash sql.NullString
	if err := handle.QueryRow(`SELECT "passwordHash" FROM "User" WHERE id = ?`, user.ID).Scan(&beforeHash); err != nil {
		t.Fatalf("read password hash: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hashed := false
	svc := me.New(handle, me.Config{
		HashPassword: func(password string) (string, error) {
			hashed = true
			cancel() // the client went away while scrypt was running
			return apihttp.HashPassword(password)
		},
		VerifyPassword: apihttp.VerifyPassword,
	})

	oldInput, newInput, displayInput := oldPass, newPass, afterDsp
	_, err := svc.Update(ctx, user.ID, me.UpdateInput{
		OldPassword: &oldInput,
		Password:    &newInput,
		DisplayName: &displayInput,
	})
	if err == nil {
		t.Fatal("Update returned nil error with a cancelled context; expected the UPDATE to fail")
	}
	if !hashed {
		t.Fatal("HashPassword hook was not reached; the cancellation point was not exercised")
	}

	var (
		afterHash     sql.NullString
		displayName   string
		mustChangePwd bool
	)
	if err := handle.QueryRow(
		`SELECT "passwordHash", "displayName", "mustChangePassword" FROM "User" WHERE id = ?`, user.ID,
	).Scan(&afterHash, &displayName, &mustChangePwd); err != nil {
		t.Fatalf("read user after cancelled update: %v", err)
	}
	if afterHash != beforeHash {
		t.Error("password hash changed after a cancelled update")
	}
	if displayName != beforeDsp {
		t.Errorf("displayName = %q, want %q (the single UPDATE must not have run)", displayName, beforeDsp)
	}
	if !mustChangePwd {
		t.Error("mustChangePassword was cleared although the update was cancelled before the UPDATE")
	}
}

// TestUpdateMeDisconnectedClientLeavesConsistentCredential [go] is the
// HTTP-level half of VD-10. A real TCP connection sends the complete PATCH
// request with a session cookie and then closes without reading the response.
// Whatever the server decides to do, the account must be left with exactly one
// working credential and a display name that matches the credential outcome:
//
//	new password logs in  -> display name is the new one
//	old password logs in  -> display name is still the old one
//
// A partial write (for example the display name updated but the password not)
// breaks that equivalence and fails the test.
func TestUpdateMeDisconnectedClientLeavesConsistentCredential(t *testing.T) {
	delays := []struct {
		name     string
		username string
		delay    time.Duration
	}{
		{"immediate-close", "vd10-a", 0},
		{"close-after-100ms", "vd10-b", 100 * time.Millisecond},
	}
	for _, tc := range delays {
		t.Run(tc.name, func(t *testing.T) {
			handle := newTestDB(t)
			username := tc.username
			oldPass := "old-pass-" + tc.username
			newPass := "new-pass-" + tc.username
			const (
				beforeDsp = "Before Disconnect"
				afterDsp  = "After Disconnect"
			)
			user := seedUser(t, handle, userSpec{
				username: username, password: oldPass, role: "user",
				displayName: beforeDsp, mustChangePassword: true,
			})

			server := newAPI(t, handle)
			c := newClient(t, server)
			c.mustLogin(username, oldPass)
			serverURL, err := neturl.Parse(server.URL)
			if err != nil {
				t.Fatalf("parse server url: %v", err)
			}
			cookie := ""
			for _, ck := range c.http.Jar.Cookies(serverURL) {
				if ck.Name == "np_session" {
					cookie = ck.Value
				}
			}
			if cookie == "" {
				t.Fatal("login did not yield an np_session cookie")
			}

			// Snapshot the stored hash BEFORE the request so the logged
			// hashChanged value means "the password commit happened", not
			// "the hash changed since our first read after the disconnect".
			var beforeHash sql.NullString
			if err := handle.QueryRow(`SELECT "passwordHash" FROM "User" WHERE id = ?`, user.ID).Scan(&beforeHash); err != nil {
				t.Fatalf("read password hash before the request: %v", err)
			}

			body := fmt.Sprintf(`{"old_password":%q,"password":%q,"display_name":%q}`, oldPass, newPass, afterDsp)
			raw := fmt.Sprintf(
				"PATCH /api/me HTTP/1.1\r\nHost: %s\r\nCookie: np_session=%s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
				strings.TrimPrefix(server.URL, "http://"), cookie, len(body), body,
			)
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatalf("dial test server: %v", err)
			}
			if _, err := io.WriteString(conn, raw); err != nil {
				t.Fatalf("write raw PATCH: %v", err)
			}
			if tc.delay > 0 {
				time.Sleep(tc.delay)
			}
			_ = conn.Close() // the client never waits for the response

			// Wait for the handler to settle: poll the stored hash for up to
			// 3 s, then give any in-flight handler another 500 ms.
			deadline := time.Now().Add(3 * time.Second)
			changed := false
			for {
				var hash sql.NullString
				if err := handle.QueryRow(`SELECT "passwordHash" FROM "User" WHERE id = ?`, user.ID).Scan(&hash); err != nil {
					t.Fatalf("read hash: %v", err)
				}
				if hash.String != beforeHash.String {
					changed = true
					break
				}
				if time.Now().After(deadline) {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			time.Sleep(500 * time.Millisecond)

			var displayName string
			if err := handle.QueryRow(`SELECT "displayName" FROM "User" WHERE id = ?`, user.ID).Scan(&displayName); err != nil {
				t.Fatalf("read display name: %v", err)
			}

			oldStatus := newClient(t, server).login(username, oldPass).status
			newStatus := newClient(t, server).login(username, newPass).status

			switch {
			case newStatus == 200 && oldStatus == 401:
				if displayName != afterDsp {
					t.Errorf("new password works but displayName = %q, want %q (partial write)", displayName, afterDsp)
				}
			case oldStatus == 200 && newStatus == 401:
				if displayName != beforeDsp {
					t.Errorf("old password still works but displayName = %q, want %q (partial write)", displayName, beforeDsp)
				}
			default:
				t.Errorf("inconsistent credential state after disconnect: old login=%d new login=%d (want exactly one 200)", oldStatus, newStatus)
			}
			t.Logf("disconnect delay=%v hashChanged=%v oldLogin=%d newLogin=%d displayName=%q", tc.delay, changed, oldStatus, newStatus, displayName)
		})
	}
}
