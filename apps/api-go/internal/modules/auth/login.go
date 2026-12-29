package auth

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Login implements POST /api/auth/login (auth.service.ts login).
//
// The returned db.User is the row the handler needs to sign a session cookie;
// Node performs a second findFirst({username, deletedAt: null}) after the
// service call and carries on only when it finds a row. Returning the row this
// function already read is the same thing for a request-scoped read, and it
// also keeps the cookie's user id and the response body's user id identical
// even if another request deletes the account between the two queries.
func (s *Service) Login(ctx context.Context, input LoginInput) (LoginResult, db.User, error) {
	if err := validateLogin(input); err != nil {
		return LoginResult{}, db.User{}, err
	}
	settings, err := s.settings(ctx)
	if err != nil {
		return LoginResult{}, db.User{}, err
	}
	if !settings.Bool("PasswordLoginEnabled") {
		return LoginResult{}, db.User{}, newError(CodeForbidden, msgPasswordLoginDisabled)
	}

	user, err := s.userByUsername(ctx, input.Username)
	if err != nil {
		return LoginResult{}, db.User{}, err
	}
	// `!user?.passwordHash || !verifyPassword(...)`: an account without a
	// password (OAuth-only) and a wrong password are the same answer. A
	// malformed stored hash makes verifyPassword return false in Node, so the
	// Go helper's error is collapsed into the same branch here.
	if !user.PasswordHash.Valid || user.PasswordHash.String == "" {
		return LoginResult{}, db.User{}, newError(CodeUnauthorized, msgInvalidCredentials)
	}
	matches, verifyErr := s.cfg.VerifyPassword(input.Password, user.PasswordHash.String)
	if verifyErr != nil || !matches {
		return LoginResult{}, db.User{}, newError(CodeUnauthorized, msgInvalidCredentials)
	}
	// The disabled check sits after the password check on purpose: a disabled
	// account still has to prove the password before it learns it is banned.
	if user.Status == "disabled" {
		return LoginResult{}, db.User{}, newError(CodeUserDisabled, msgUserDisabled)
	}
	return LoginResult{User: toView(user), MustChangePassword: user.MustChangePassword}, user, nil
}

// userByUsername loads a non-deleted account, mapping a miss to the login
// failure so callers never learn whether the username exists.
func (s *Service) userByUsername(ctx context.Context, username string) (db.User, error) {
	user, err := s.q.GetUserByUsername(ctx, username)
	if err != nil {
		if isNoRows(err) {
			return db.User{}, newError(CodeUnauthorized, msgInvalidCredentials)
		}
		return db.User{}, err
	}
	return user, nil
}
