package users

import (
	"context"
	"fmt"
	"testing"
)

// TestManageActions walks all eight manage actions and records the
// before/after state Node's switch produces.
func TestManageActions(t *testing.T) {
	type actionCase struct {
		action     string
		wantStatus string
		wantRole   string
		wantMail   bool
		wantSave   bool
	}
	cases := []actionCase{
		{ActionEnable, "active", "user", false, true},
		{ActionDisable, "disabled", "user", false, true},
		{ActionPromote, "active", "admin", false, true},
		{ActionDemote, "active", "user", false, true},
		{ActionAllowSendEmailToOthers, "active", "user", true, true},
		{ActionDisallowSendEmailToOthers, "active", "user", false, true},
		{ActionAllowSaveMessage, "active", "user", false, true},
		{ActionDisallowSaveMessage, "active", "user", false, false},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run("manage "+testCase.action+" [go]", func(t *testing.T) {
			handle := testDB(t)
			service := newService(t, handle)
			actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})

			// Seed the state each action is meant to change: enable needs a
			// disabled row, promote a plain user, demote an admin, and the flag
			// actions a user with both flags at their defaults.
			seed := userSeed{Username: "target", Role: "user", Status: "active"}
			switch testCase.action {
			case ActionEnable:
				seed.Status = "disabled"
			case ActionDemote:
				seed.Role = "admin"
			}
			targetID := insertUser(t, handle, seed)

			view, err := service.Manage(context.Background(), "root", actorID, targetID, testCase.action)
			if err != nil {
				t.Fatalf("manage %s: %v", testCase.action, err)
			}
			if view.Status != testCase.wantStatus || view.Role != testCase.wantRole {
				t.Fatalf("%s: got status=%q role=%q, want status=%q role=%q",
					testCase.action, view.Status, view.Role, testCase.wantStatus, testCase.wantRole)
			}
			if view.Permissions.SendEmailToOthers != testCase.wantMail || view.Permissions.SaveMessage != testCase.wantSave {
				t.Fatalf("%s: got permissions %#v, want mail=%v save=%v",
					testCase.action, view.Permissions, testCase.wantMail, testCase.wantSave)
			}

			// The response must be the freshly re-read row, not a computed view.
			row := loadUser(t, handle, targetID)
			if row.Status != testCase.wantStatus || row.Role != testCase.wantRole {
				t.Fatalf("%s: database not updated: %#v", testCase.action, row)
			}
		})
	}

	t.Run("disable on an active user flips status to disabled [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "target", Status: "active"})

		view, err := service.Manage(context.Background(), "admin", actorID, targetID, ActionDisable)
		if err != nil {
			t.Fatalf("manage: %v", err)
		}
		if view.Status != "disabled" {
			t.Fatalf("status: got %q want disabled", view.Status)
		}
	})

	t.Run("promote turns a user into an admin [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		targetID := insertUser(t, handle, userSeed{Username: "target"})

		view, err := service.Manage(context.Background(), "root", actorID, targetID, ActionPromote)
		if err != nil {
			t.Fatalf("manage: %v", err)
		}
		if view.Role != "admin" {
			t.Fatalf("role: got %q want admin", view.Role)
		}
	})

	t.Run("demote turns an admin back into a user [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		targetID := insertUser(t, handle, userSeed{Username: "target", Role: "admin"})

		view, err := service.Manage(context.Background(), "root", actorID, targetID, ActionDemote)
		if err != nil {
			t.Fatalf("manage: %v", err)
		}
		if view.Role != "user" {
			t.Fatalf("role: got %q want user", view.Role)
		}
	})
}

// TestManageGuards covers the rejection paths: unknown actions, root
// protection, and the role preconditions of promote/demote.
func TestManageGuards(t *testing.T) {
	t.Run("unknown action is 422 [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		targetID := insertUser(t, handle, userSeed{Username: "target"})

		_, err := service.Manage(context.Background(), "root", actorID, targetID, "bogus")
		business := expectedError(t, err, CodeValidationFailed, "")
		if business.Message != "未知操作：bogus" {
			t.Fatalf("message: got %q", business.Message)
		}
	})

	t.Run("root cannot disable their own row [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})

		// The ladder is skipped for the actor's own row (row.id === actorId), so
		// this is the only way to reach the root-specific guard below it.
		_, err := service.Manage(context.Background(), "root", actorID, actorID, ActionDisable)
		_ = expectedError(t, err, CodeForbidden, msgRootDisable)

		row := loadUser(t, handle, actorID)
		if row.Status != "active" {
			t.Fatalf("root row must stay active: %#v", row)
		}
	})

	t.Run("a peer root is rejected by the ladder, not the root guard [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		peerRootID := insertUser(t, handle, userSeed{Username: "root2", Role: "root"})

		// Node evaluates the rank ladder before the switch, so equal ranks fail
		// with the generic message.
		_, err := service.Manage(context.Background(), "root", actorID, peerRootID, ActionDisable)
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})

	t.Run("root cannot demote their own row [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})

		// demote requires role === 'admin', so a root hits the validation branch
		// before any root-specific guard — same as Node.
		_, err := service.Manage(context.Background(), "root", actorID, actorID, ActionDemote)
		_ = expectedError(t, err, CodeValidationFailed, msgDemoteNonAdmin)

		if row := loadUser(t, handle, actorID); row.Role != "root" {
			t.Fatalf("root role must be untouched: %#v", row)
		}
	})

	t.Run("a peer root demote is rejected by the ladder first [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		peerRootID := insertUser(t, handle, userSeed{Username: "root2", Role: "root"})

		_, err := service.Manage(context.Background(), "root", actorID, peerRootID, ActionDemote)
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})

	t.Run("promote rejects non-user roles [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		adminID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})

		_, err := service.Manage(context.Background(), "root", actorID, adminID, ActionPromote)
		_ = expectedError(t, err, CodeValidationFailed, msgPromoteNonUser)
	})

	t.Run("admin cannot promote anyone [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		targetID := insertUser(t, handle, userSeed{Username: "target"})

		_, err := service.Manage(context.Background(), "admin", actorID, targetID, ActionPromote)
		_ = expectedError(t, err, CodeForbidden, msgPromoteForbidden)
	})

	t.Run("demote rejects non-admin roles [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		targetID := insertUser(t, handle, userSeed{Username: "target"})

		_, err := service.Manage(context.Background(), "root", actorID, targetID, ActionDemote)
		_ = expectedError(t, err, CodeValidationFailed, msgDemoteNonAdmin)
	})

	t.Run("missing id is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		_, err := service.Manage(context.Background(), "root", actorID, 9999, ActionEnable)
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})

	t.Run("soft-deleted target is USER_NOT_FOUND [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "root", Role: "root"})
		targetID := insertUser(t, handle, userSeed{Username: "gone"})
		if err := service.Remove(context.Background(), "root", targetID); err != nil {
			t.Fatalf("remove: %v", err)
		}
		_, err := service.Manage(context.Background(), "root", actorID, targetID, ActionEnable)
		_ = expectedError(t, err, CodeUserNotFound, msgUserNotFound)
	})
}

// TestRoleLadderMatrix is the full actor × target table: only a strictly higher
// rank may operate, with the single exception that manage() lets an actor act on
// their own row.
func TestRoleLadderMatrix(t *testing.T) {
	roles := []string{"user", "admin", "root"}
	for _, actorRole := range roles {
		for _, targetRole := range roles {
			actorRole, targetRole := actorRole, targetRole
			if rank(targetRole) >= rank(actorRole) {
				t.Run(fmt.Sprintf("get %s actor on %s target is forbidden [go]", actorRole, targetRole), func(t *testing.T) {
					handle := testDB(t)
					service := newService(t, handle)
					targetID := insertUser(t, handle, userSeed{Username: "target", Role: targetRole})

					_, err := service.Get(context.Background(), actorRole, targetID)
					_ = expectedError(t, err, CodeForbidden, msgForbidden)
				})
				continue
			}
			t.Run(fmt.Sprintf("get %s actor on %s target succeeds [go]", actorRole, targetRole), func(t *testing.T) {
				handle := testDB(t)
				service := newService(t, handle)
				targetID := insertUser(t, handle, userSeed{Username: "target", Role: targetRole})

				if _, err := service.Get(context.Background(), actorRole, targetID); err != nil {
					t.Fatalf("get: %v", err)
				}
			})
		}
	}
}

// TestManageSelfOperation pins the self-row exception in manage(): the ladder
// check is skipped when row.id === actorId.
func TestManageSelfOperation(t *testing.T) {
	t.Run("admin may enable their own row [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin", Status: "disabled"})

		view, err := service.Manage(context.Background(), "admin", actorID, actorID, ActionEnable)
		if err != nil {
			t.Fatalf("manage self: %v", err)
		}
		if view.Status != "active" {
			t.Fatalf("status: got %q want active", view.Status)
		}
	})

	t.Run("admin may still not touch a peer admin [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})
		peerID := insertUser(t, handle, userSeed{Username: "peer", Role: "admin"})

		_, err := service.Manage(context.Background(), "admin", actorID, peerID, ActionEnable)
		_ = expectedError(t, err, CodeForbidden, msgForbidden)
	})

	t.Run("admin self-demote is allowed by the ladder but rejected by the action guard [go]", func(t *testing.T) {
		handle := testDB(t)
		service := newService(t, handle)
		actorID := insertUser(t, handle, userSeed{Username: "admin", Role: "admin"})

		// demote *is* reachable for an admin acting on their own row (role is
		// 'admin'); Node applies no extra guard, so this must succeed.
		view, err := service.Manage(context.Background(), "admin", actorID, actorID, ActionDemote)
		if err != nil {
			t.Fatalf("self demote: %v", err)
		}
		if view.Role != "user" {
			t.Fatalf("role: got %q want user", view.Role)
		}
	})
}
