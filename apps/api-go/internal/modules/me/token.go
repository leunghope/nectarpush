package me

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// IssueToken implements POST /api/me/token (me.service.ts issueToken).
//
// The plaintext is 32 hex characters, returned exactly once; only its AES
// ciphertext is stored, so rotating the token invalidates the previous one
// immediately (the push endpoint looks the token up by decrypting the stored
// value). Nothing else about the account changes.
func (s *Service) IssueToken(ctx context.Context, userID int64) (TokenResult, error) {
	token, err := s.randomHex(16)
	if err != nil {
		return TokenResult{}, err
	}
	encrypted, err := s.cfg.Encrypt(token)
	if err != nil {
		return TokenResult{}, err
	}
	if err := s.q.SetUserAccessToken(ctx, db.SetUserAccessTokenParams{
		AccessToken: encrypted,
		ID:          userID,
	}); err != nil {
		return TokenResult{}, err
	}
	return TokenResult{Token: token}, nil
}
