package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/db"
)

const (
	// AdminCookieName is the HttpOnly session cookie name used for /admin.
	AdminCookieName = "test_admin_session"
	// UserCookieName is the HttpOnly session cookie name used for Telegram users.
	UserCookieName = "test_user_session"
	// DefaultTTL is the default lifetime for CLI-generated admin access tokens.
	DefaultTTL = 72 * time.Hour
)

var (
	ErrInvalidToken = errors.New("token inválido, caducado o revocado")
	ErrNotFound     = errors.New("token no encontrado")
)

// TokenInfo describes a stored admin token without exposing its raw secret.
type TokenInfo struct {
	ID         int64
	Label      string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
}

func (t TokenInfo) IsActive(now time.Time) bool {
	return t.RevokedAt == nil && now.Before(t.ExpiresAt)
}

// Store manages ephemeral CLI-generated admin access tokens in SQLite.
type Store struct {
	db *db.DB
}

func NewStore(database *db.DB) *Store {
	return &Store{db: database}
}

// Create generates a cryptographically random ephemeral token, stores only its
// SHA-256 hash, and returns the raw token plus its metadata.
func (s *Store) Create(ctx context.Context, ttl time.Duration, label string) (string, TokenInfo, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		return "", TokenInfo{}, fmt.Errorf("generate token: %w", err)
	}
	rawToken := "tm_" + base64.RawURLEncoding.EncodeToString(rawBytes)
	hash := hashSecret(rawToken)

	now := time.Now().UTC()
	exp := now.Add(ttl)
	label = strings.TrimSpace(label)

	var id int64
	err := s.db.WithWriteLock(func() error {
		res, err := s.db.SQL().ExecContext(
			ctx,
			`INSERT INTO admin_tokens(token_hash, label, created_at, expires_at) VALUES(?, ?, ?, ?)`,
			hash, label, now.Format(time.RFC3339), exp.Format(time.RFC3339),
		)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return "", TokenInfo{}, err
	}

	return rawToken, TokenInfo{
		ID:        id,
		Label:     label,
		CreatedAt: now,
		ExpiresAt: exp,
	}, nil
}

// Validate checks a raw token against stored SHA-256 hashes in constant time.
func (s *Store) Validate(ctx context.Context, rawToken string) (TokenInfo, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" || len(rawToken) > 256 {
		return TokenInfo{}, ErrInvalidToken
	}
	targetHash := hashSecret(rawToken)
	now := time.Now().UTC()

	var (
		info       TokenInfo
		storedHash string
		createdStr string
		expiresStr string
		lastUsed   sql.NullString
		revoked    sql.NullString
	)
	err := s.db.SQL().QueryRowContext(
		ctx,
		`SELECT id, token_hash, label, created_at, expires_at, last_used_at, revoked_at
		 FROM admin_tokens WHERE token_hash = ?`,
		targetHash,
	).Scan(&info.ID, &storedHash, &info.Label, &createdStr, &expiresStr, &lastUsed, &revoked)
	if err != nil {
		return TokenInfo{}, ErrInvalidToken
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(targetHash)) != 1 {
		return TokenInfo{}, ErrInvalidToken
	}
	info.CreatedAt, _ = time.Parse(time.RFC3339, createdStr)
	info.ExpiresAt, _ = time.Parse(time.RFC3339, expiresStr)
	if revoked.Valid && revoked.String != "" {
		return TokenInfo{}, ErrInvalidToken
	}
	if !now.Before(info.ExpiresAt) {
		return TokenInfo{}, ErrInvalidToken
	}
	if lastUsed.Valid && lastUsed.String != "" {
		if t, err := time.Parse(time.RFC3339, lastUsed.String); err == nil {
			info.LastUsedAt = &t
		}
	}

	nowStr := now.Format(time.RFC3339)
	_ = s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(ctx, `UPDATE admin_tokens SET last_used_at = ? WHERE id = ?`, nowStr, info.ID)
		return err
	})
	info.LastUsedAt = &now
	return info, nil
}

// List returns active (or all) admin tokens.
func (s *Store) List(ctx context.Context, includeInactive bool) ([]TokenInfo, error) {
	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT id, label, created_at, expires_at, last_used_at, revoked_at
		 FROM admin_tokens ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := time.Now().UTC()
	var out []TokenInfo
	for rows.Next() {
		var (
			info       TokenInfo
			createdStr string
			expiresStr string
			lastUsed   sql.NullString
			revoked    sql.NullString
		)
		if err := rows.Scan(&info.ID, &info.Label, &createdStr, &expiresStr, &lastUsed, &revoked); err != nil {
			return nil, err
		}
		info.CreatedAt, _ = time.Parse(time.RFC3339, createdStr)
		info.ExpiresAt, _ = time.Parse(time.RFC3339, expiresStr)
		if lastUsed.Valid && lastUsed.String != "" {
			if t, err := time.Parse(time.RFC3339, lastUsed.String); err == nil {
				info.LastUsedAt = &t
			}
		}
		if revoked.Valid && revoked.String != "" {
			if t, err := time.Parse(time.RFC3339, revoked.String); err == nil {
				info.RevokedAt = &t
			}
		}
		if includeInactive || info.IsActive(now) {
			out = append(out, info)
		}
	}
	return out, rows.Err()
}

// Revoke revokes a single token by ID.
func (s *Store) Revoke(ctx context.Context, id int64) error {
	nowStr := time.Now().UTC().Format(time.RFC3339)
	var affected int64
	err := s.db.WithWriteLock(func() error {
		res, err := s.db.SQL().ExecContext(
			ctx,
			`UPDATE admin_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
			nowStr, id,
		)
		if err != nil {
			return err
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeAll revokes every currently active admin token.
func (s *Store) RevokeAll(ctx context.Context) (int64, error) {
	nowStr := time.Now().UTC().Format(time.RFC3339)
	var affected int64
	err := s.db.WithWriteLock(func() error {
		res, err := s.db.SQL().ExecContext(
			ctx,
			`UPDATE admin_tokens SET revoked_at = ? WHERE revoked_at IS NULL`,
			nowStr,
		)
		if err != nil {
			return err
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	return affected, err
}

func hashSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
