package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/db"
)

func TestAdminTokensLifecycle(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	store := NewStore(d)
	ctx := context.Background()
	raw, info, err := store.Create(ctx, time.Hour, "cli-test")
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	if !strings.HasPrefix(raw, "tm_") {
		t.Fatalf("unexpected token prefix: %s", raw)
	}
	got, err := store.Validate(ctx, raw)
	if err != nil || got.ID != info.ID {
		t.Fatalf("validate failed: %v", err)
	}
	if err := store.Revoke(ctx, info.ID); err != nil {
		t.Fatalf("revoke failed: %v", err)
	}
	if _, err := store.Validate(ctx, raw); err == nil {
		t.Fatalf("expected revoked token to fail validation")
	}
}

func TestVerifyTelegramWidget(t *testing.T) {
	botToken := "123456:ABCDEF_test_token"
	nowStr := strconv.FormatInt(time.Now().Unix(), 10)
	params := map[string]string{
		"id":         "987654321",
		"first_name": "Manuel",
		"username":   "manueltest",
		"auth_date":  nowStr,
	}
	var pairs []string
	for k, v := range params {
		pairs = append(pairs, k+"="+v)
	}
	sort.Strings(pairs)
	secretKey := sha256.Sum256([]byte(botToken))
	mac := hmac.New(sha256.New, secretKey[:])
	mac.Write([]byte(strings.Join(pairs, "\n")))
	params["hash"] = hex.EncodeToString(mac.Sum(nil))

	payload, err := VerifyTelegramWidget(botToken, params)
	if err != nil {
		t.Fatalf("expected valid signature, got: %v", err)
	}
	if payload.ID != 987654321 || payload.Username != "manueltest" {
		t.Fatalf("unexpected payload: %+v", payload)
	}

	params["first_name"] = "Tampered"
	if _, err := VerifyTelegramWidget(botToken, params); err == nil {
		t.Fatalf("expected tampered payload to fail")
	}
}

func TestTelegramMagicLinkAndSlidingSession(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "tg.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	ctx := context.Background()
	us := NewUserStore(d, 2*time.Hour, func() string { return "" }, func() string { return "https://example.com" })

	p := TelegramWidgetPayload{ID: 424242, Username: "alice", FirstName: "Alice"}
	tok, err := us.CreateLoginMagicToken(ctx, p)
	if err != nil {
		t.Fatalf("create magic token: %v", err)
	}
	u, err := us.ConsumeLoginMagicToken(ctx, tok)
	if err != nil {
		t.Fatalf("consume magic token: %v", err)
	}
	if _, err := us.ConsumeLoginMagicToken(ctx, tok); err == nil {
		t.Fatalf("expected single-use magic token to fail on reuse")
	}

	if _, err := us.SetStatus(ctx, u.ID, UserStatusApproved, "test"); err != nil {
		t.Fatalf("approve user: %v", err)
	}
	sess, _, err := us.CreateSession(ctx, u.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// Force expiry below half TTL to trigger sliding renewal
	soon := time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
	_ = d.WithWriteLock(func() error {
		_, err := d.SQL().ExecContext(ctx, `UPDATE user_sessions SET expires_at = ?`, soon)
		return err
	})
	_, newExp, renewed, err := us.ValidateSessionWithRenew(ctx, sess)
	if err != nil {
		t.Fatalf("validate session: %v", err)
	}
	if !renewed || time.Until(newExp) < 90*time.Minute {
		t.Fatalf("expected sliding renewal, got renewed=%v exp=%v", renewed, newExp)
	}
}

