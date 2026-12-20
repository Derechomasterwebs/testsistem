package auth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/db"
)

const (
	UserStatusPending  = "pending"
	UserStatusApproved = "approved"
	UserStatusRejected = "rejected"
)

// User represents a Telegram-authenticated user.
type User struct {
	ID                 int64
	TelegramID         int64
	Username           string
	FirstName          string
	LastName           string
	PhotoURL           string
	Status             string
	CanApproveTelegram bool
	LastLoginAt        *time.Time
	CreatedAt          time.Time
	ReviewedAt         *time.Time
	ReviewedBy         string
}

func (u User) DisplayName() string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name != "" {
		return name
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	return fmt.Sprintf("TG#%d", u.TelegramID)
}

func (u User) TelegramProfileURL() string {
	if strings.TrimSpace(u.Username) != "" {
		return "https://t.me/" + strings.TrimPrefix(strings.TrimSpace(u.Username), "@")
	}
	return fmt.Sprintf("tg://user?id=%d", u.TelegramID)
}

// TelegramWidgetPayload holds fields returned by Telegram Login Widget.
type TelegramWidgetPayload struct {
	ID        int64
	FirstName string
	LastName  string
	Username  string
	PhotoURL  string
	AuthDate  int64
	Hash      string
}

// UserStore manages Telegram users, sessions, OTP codes, and approval workflows.
type UserStore struct {
	db         *db.DB
	sessionTTL time.Duration
	botToken   func() string
	siteURL    func() string
	httpClient *http.Client
}

func NewUserStore(database *db.DB, sessionTTL time.Duration, botTokenFn, siteURLFn func() string) *UserStore {
	if sessionTTL <= 0 {
		sessionTTL = 180 * 24 * time.Hour
	}
	return &UserStore{
		db:         database,
		sessionTTL: sessionTTL,
		botToken:   botTokenFn,
		siteURL:    siteURLFn,
		httpClient: &http.Client{Timeout: 35 * time.Second},
	}
}

// VerifyTelegramWidget validates a Telegram Login Widget payload using HMAC-SHA256
// and rejects auth_date older than 24 hours.
func VerifyTelegramWidget(botToken string, params map[string]string) (TelegramWidgetPayload, error) {
	botToken = strings.TrimSpace(botToken)
	if botToken == "" {
		return TelegramWidgetPayload{}, errors.New("TELEGRAM_BOT_TOKEN no configurado")
	}
	recvHash := strings.TrimSpace(params["hash"])
	if recvHash == "" {
		return TelegramWidgetPayload{}, errors.New("falta hash de Telegram")
	}

	var pairs []string
	for k, v := range params {
		if k == "hash" || v == "" {
			continue
		}
		pairs = append(pairs, k+"="+v)
	}
	sort.Strings(pairs)
	dataCheck := strings.Join(pairs, "\n")

	secretKey := sha256.Sum256([]byte(botToken))
	mac := hmac.New(sha256.New, secretKey[:])
	mac.Write([]byte(dataCheck))
	expectedHex := hex.EncodeToString(mac.Sum(nil))

	if !hmac.Equal([]byte(strings.ToLower(recvHash)), []byte(strings.ToLower(expectedHex))) {
		return TelegramWidgetPayload{}, errors.New("firma de Telegram inválida")
	}

	id, err := strconv.ParseInt(params["id"], 10, 64)
	if err != nil || id <= 0 {
		return TelegramWidgetPayload{}, errors.New("id de Telegram inválido")
	}
	authDate, err := strconv.ParseInt(params["auth_date"], 10, 64)
	if err != nil || authDate <= 0 {
		return TelegramWidgetPayload{}, errors.New("auth_date de Telegram inválido")
	}
	if time.Since(time.Unix(authDate, 0)) > 24*time.Hour {
		return TelegramWidgetPayload{}, errors.New("el inicio de sesión de Telegram ha caducado")
	}

	return TelegramWidgetPayload{
		ID:        id,
		FirstName: strings.TrimSpace(params["first_name"]),
		LastName:  strings.TrimSpace(params["last_name"]),
		Username:  strings.TrimSpace(params["username"]),
		PhotoURL:  strings.TrimSpace(params["photo_url"]),
		AuthDate:  authDate,
		Hash:      recvHash,
	}, nil
}

// UpsertTelegramUser creates a new pending user or updates profile fields of an existing one.
func (s *UserStore) UpsertTelegramUser(ctx context.Context, p TelegramWidgetPayload) (User, bool, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	created := false
	err := s.db.WithWriteLock(func() error {
		var exists int
		err := s.db.SQL().QueryRowContext(ctx, `SELECT 1 FROM users WHERE telegram_id = ?`, p.ID).Scan(&exists)
		if err == sql.ErrNoRows {
			created = true
			_, err = s.db.SQL().ExecContext(
				ctx,
				`INSERT INTO users(telegram_id, username, first_name, last_name, photo_url, status, created_at, last_login_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
				p.ID, p.Username, p.FirstName, p.LastName, p.PhotoURL, UserStatusPending, now, now,
			)
			return err
		}
		if err != nil {
			return err
		}
		_, err = s.db.SQL().ExecContext(
			ctx,
			`UPDATE users SET username = ?, first_name = ?, last_name = ?, photo_url = ?, last_login_at = ?
			 WHERE telegram_id = ?`,
			p.Username, p.FirstName, p.LastName, p.PhotoURL, now, p.ID,
		)
		return err
	})
	if err != nil {
		return User{}, false, err
	}
	u, err := s.GetByTelegramID(ctx, p.ID)
	if err != nil {
		return User{}, false, err
	}
	if created {
		go s.NotifyApproversPendingUser(context.Background(), u)
	}
	return u, created, nil
}

// GetByTelegramID loads a user by their Telegram numeric ID.
func (s *UserStore) GetByTelegramID(ctx context.Context, tgID int64) (User, error) {
	row := s.db.SQL().QueryRowContext(
		ctx,
		`SELECT id, telegram_id, username, first_name, last_name, photo_url, status, can_approve_telegram, last_login_at, created_at, reviewed_at, reviewed_by
		 FROM users WHERE telegram_id = ?`,
		tgID,
	)
	return scanUser(row)
}

// GetByID loads a user by internal ID.
func (s *UserStore) GetByID(ctx context.Context, id int64) (User, error) {
	row := s.db.SQL().QueryRowContext(
		ctx,
		`SELECT id, telegram_id, username, first_name, last_name, photo_url, status, can_approve_telegram, last_login_at, created_at, reviewed_at, reviewed_by
		 FROM users WHERE id = ?`,
		id,
	)
	return scanUser(row)
}

// ListUsers returns all users ordered with pending first, then newest.
func (s *UserStore) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.SQL().QueryContext(
		ctx,
		`SELECT id, telegram_id, username, first_name, last_name, photo_url, status, can_approve_telegram, last_login_at, created_at, reviewed_at, reviewed_by
		 FROM users
		 ORDER BY CASE status WHEN 'pending' THEN 0 WHEN 'approved' THEN 1 ELSE 2 END, created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetStatus approves or rejects a user and records reviewer metadata.
func (s *UserStore) SetStatus(ctx context.Context, userID int64, status, reviewedBy string) (User, error) {
	if status != UserStatusApproved && status != UserStatusRejected && status != UserStatusPending {
		return User{}, fmt.Errorf("estado inválido: %s", status)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	err := s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(
			ctx,
			`UPDATE users SET status = ?, reviewed_at = ?, reviewed_by = ? WHERE id = ?`,
			status, now, reviewedBy, userID,
		)
		if err != nil {
			return err
		}
		if status == UserStatusRejected {
			_, _ = s.db.SQL().ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = ?`, userID)
		}
		return nil
	})
	if err != nil {
		return User{}, err
	}
	return s.GetByID(ctx, userID)
}

// SetCanApprove enables or disables Telegram bot approval rights for a user.
func (s *UserStore) SetCanApprove(ctx context.Context, userID int64, canApprove bool) error {
	flag := 0
	if canApprove {
		flag = 1
	}
	return s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(ctx, `UPDATE users SET can_approve_telegram = ? WHERE id = ?`, flag, userID)
		return err
	})
}

// CreateSession issues a new HttpOnly session token for an approved user.
func (s *UserStore) CreateSession(ctx context.Context, userID int64) (string, time.Time, error) {
	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		return "", time.Time{}, err
	}
	raw := "tu_" + base64.RawURLEncoding.EncodeToString(rawBytes)
	hash := hashSecret(raw)
	now := time.Now().UTC()
	exp := now.Add(s.sessionTTL)
	err := s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(
			ctx,
			`INSERT INTO user_sessions(user_id, token_hash, created_at, expires_at) VALUES(?, ?, ?, ?)`,
			userID, hash, now.Format(time.RFC3339), exp.Format(time.RFC3339),
		)
		return err
	})
	return raw, exp, err
}

// ValidateSession returns the associated approved user if the session is valid.
func (s *UserStore) ValidateSession(ctx context.Context, rawToken string) (User, error) {
	u, _, _, err := s.ValidateSessionWithRenew(ctx, rawToken)
	return u, err
}

// ValidateSessionWithRenew checks the session token and transparently extends
// its expiration when less than half of sessionTTL remains (avoiding DB writes
// on every page view).
func (s *UserStore) ValidateSessionWithRenew(ctx context.Context, rawToken string) (User, time.Time, bool, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return User{}, time.Time{}, false, ErrInvalidToken
	}
	hash := hashSecret(rawToken)
	var userID int64
	var expStr string
	err := s.db.SQL().QueryRowContext(
		ctx,
		`SELECT user_id, expires_at FROM user_sessions WHERE token_hash = ?`,
		hash,
	).Scan(&userID, &expStr)
	if err != nil {
		return User{}, time.Time{}, false, ErrInvalidToken
	}
	exp, err := time.Parse(time.RFC3339, expStr)
	now := time.Now().UTC()
	if err != nil || !now.Before(exp) {
		return User{}, time.Time{}, false, ErrInvalidToken
	}
	u, err := s.GetByID(ctx, userID)
	if err != nil || u.Status != UserStatusApproved {
		return User{}, time.Time{}, false, ErrInvalidToken
	}
	renewed := false
	if time.Until(exp) < s.sessionTTL/2 {
		newExp := now.Add(s.sessionTTL)
		_ = s.db.WithWriteLock(func() error {
			_, e := s.db.SQL().ExecContext(
				ctx,
				`UPDATE user_sessions SET expires_at = ? WHERE token_hash = ?`,
				newExp.Format(time.RFC3339), hash,
			)
			return e
		})
		exp = newExp
		renewed = true
	}
	return u, exp, renewed, nil
}

// CleanupExpiredAuth deletes expired sessions and used/expired OTP/magic codes.
func (s *UserStore) CleanupExpiredAuth(ctx context.Context) {
	now := time.Now().UTC().Format(time.RFC3339)
	_ = s.db.WithWriteLock(func() error {
		_, _ = s.db.SQL().ExecContext(ctx, `DELETE FROM user_sessions WHERE expires_at < ?`, now)
		_, _ = s.db.SQL().ExecContext(ctx, `DELETE FROM telegram_login_codes WHERE expires_at < ? OR used_at IS NOT NULL`, now)
		return nil
	})
}

// DeleteSession invalidates a single user session token.
func (s *UserStore) DeleteSession(ctx context.Context, rawToken string) error {
	if strings.TrimSpace(rawToken) == "" {
		return nil
	}
	hash := hashSecret(rawToken)
	return s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(ctx, `DELETE FROM user_sessions WHERE token_hash = ?`, hash)
		return err
	})
}

// RevokeUserSessions deletes every active session for a given user.
func (s *UserStore) RevokeUserSessions(ctx context.Context, userID int64) error {
	return s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = ?`, userID)
		return err
	})
}

// CreateLoginOTP creates a 6-digit one-time login code valid for 10 minutes
// triggered by a user sending /start or /login to the Telegram bot.
func (s *UserStore) CreateLoginOTP(ctx context.Context, p TelegramWidgetPayload) (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	code := fmt.Sprintf("%06d", n.Int64())
	if err := s.insertLoginSecret(ctx, code, p); err != nil {
		return "", err
	}
	return code, nil
}

// CreateLoginMagicToken creates a single-use cryptographic token for 1-click
// login links sent by the Telegram bot (valid for 10 minutes).
func (s *UserStore) CreateLoginMagicToken(ctx context.Context, p TelegramWidgetPayload) (string, error) {
	rawBytes := make([]byte, 24)
	if _, err := rand.Read(rawBytes); err != nil {
		return "", err
	}
	tok := "ml_" + base64.RawURLEncoding.EncodeToString(rawBytes)
	if err := s.insertLoginSecret(ctx, tok, p); err != nil {
		return "", err
	}
	return tok, nil
}

func (s *UserStore) insertLoginSecret(ctx context.Context, raw string, p TelegramWidgetPayload) error {
	hash := hashSecret(raw)
	exp := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	return s.db.WithWriteLock(func() error {
		_, err := s.db.SQL().ExecContext(
			ctx,
			`INSERT INTO telegram_login_codes(code_hash, telegram_id, username, first_name, last_name, expires_at)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			hash, p.ID, p.Username, p.FirstName, p.LastName, exp,
		)
		return err
	})
}

// ConsumeLoginOTP verifies a 6-digit code, marks it used, and upserts the user.
func (s *UserStore) ConsumeLoginOTP(ctx context.Context, code string) (User, error) {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return User{}, errors.New("código inválido (debe tener 6 dígitos)")
	}
	return s.consumeLoginSecret(ctx, code)
}

// ConsumeLoginMagicToken verifies a 1-click magic link token from Telegram.
func (s *UserStore) ConsumeLoginMagicToken(ctx context.Context, tok string) (User, error) {
	tok = strings.TrimSpace(tok)
	if !strings.HasPrefix(tok, "ml_") || len(tok) < 20 {
		return User{}, errors.New("enlace de acceso inválido")
	}
	return s.consumeLoginSecret(ctx, tok)
}

func (s *UserStore) consumeLoginSecret(ctx context.Context, raw string) (User, error) {
	hash := hashSecret(raw)
	var (
		id        int64
		tgID      int64
		username  string
		firstName string
		lastName  string
		expStr    string
		usedAt    sql.NullString
	)
	err := s.db.SQL().QueryRowContext(
		ctx,
		`SELECT id, telegram_id, username, first_name, last_name, expires_at, used_at
		 FROM telegram_login_codes WHERE code_hash = ?`,
		hash,
	).Scan(&id, &tgID, &username, &firstName, &lastName, &expStr, &usedAt)
	if err != nil {
		return User{}, errors.New("código o enlace inválido o inexistente")
	}
	if usedAt.Valid && usedAt.String != "" {
		return User{}, errors.New("este código o enlace ya fue utilizado")
	}
	exp, err := time.Parse(time.RFC3339, expStr)
	if err != nil || !time.Now().UTC().Before(exp) {
		return User{}, errors.New("el código o enlace ha caducado; solicita uno nuevo en el bot")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var affected int64
	_ = s.db.WithWriteLock(func() error {
		res, err := s.db.SQL().ExecContext(
			ctx,
			`UPDATE telegram_login_codes SET used_at = ? WHERE id = ? AND used_at IS NULL`,
			now, id,
		)
		if err == nil {
			affected, _ = res.RowsAffected()
		}
		return err
	})
	if affected == 0 {
		return User{}, errors.New("este código o enlace ya fue utilizado")
	}
	u, _, err := s.UpsertTelegramUser(ctx, TelegramWidgetPayload{
		ID:        tgID,
		Username:  username,
		FirstName: firstName,
		LastName:  lastName,
	})
	return u, err
}

// NotifyApproversPendingUser sends a Telegram message with Approve/Reject inline
// buttons to every user flagged with can_approve_telegram = 1.
func (s *UserStore) NotifyApproversPendingUser(ctx context.Context, pending User) {
	token := s.botToken()
	if token == "" {
		return
	}
	rows, err := s.db.SQL().QueryContext(ctx, `SELECT telegram_id FROM users WHERE can_approve_telegram = 1`)
	if err != nil {
		return
	}
	defer rows.Close()
	var approvers []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			approvers = append(approvers, id)
		}
	}
	if len(approvers) == 0 {
		return
	}
	text := formatUserCardTG("🔔 *Nueva solicitud de acceso*", pending)
	markup := approverInlineKeyboard(pending)
	for _, chatID := range approvers {
		_ = s.sendTelegramMessage(ctx, token, chatID, text, markup)
	}
}

// BroadcastApprovedUsers sends an optional notification message via Telegram
// to every approved user.
func (s *UserStore) BroadcastApprovedUsers(ctx context.Context, text string) {
	token := s.botToken()
	if token == "" || strings.TrimSpace(text) == "" {
		return
	}
	rows, err := s.db.SQL().QueryContext(ctx, `SELECT telegram_id FROM users WHERE status = 'approved'`)
	if err != nil {
		return
	}
	defer rows.Close()
	var targets []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			targets = append(targets, id)
		}
	}
	for _, chatID := range targets {
		_ = s.sendTelegramMessage(ctx, token, chatID, text, nil)
	}
}

func formatUserCardTG(header string, u User) string {
	userStr := "sin @username"
	if strings.TrimSpace(u.Username) != "" {
		userStr = "@" + escapeTG(u.Username)
	}
	fullName := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if fullName == "" {
		fullName = "(sin nombre)"
	}
	return fmt.Sprintf("%s\n• *Nombre:* %s\n• *Usuario:* %s\n• *ID Telegram:* `%d`\n• *ID interno:* `#%d`\n• *Fecha:* %s",
		header, escapeTG(fullName), userStr, u.TelegramID, u.ID, u.CreatedAt.Format("02/01/2006 15:04"))
}

func approverInlineKeyboard(u User) map[string]any {
	return map[string]any{
		"inline_keyboard": [][]map[string]string{
			{
				{"text": "✅ Aprobar", "callback_data": fmt.Sprintf("approve:%d", u.ID)},
				{"text": "❌ Rechazar", "callback_data": fmt.Sprintf("reject:%d", u.ID)},
			},
			{
				{"text": "👤 Ver perfil en Telegram", "url": u.TelegramProfileURL()},
			},
		},
	}
}

// StartTelegramBotPolling runs long-polling against the Telegram Bot API to handle
// /start, /login (issues 6-digit OTP) and approver inline buttons / commands.
func (s *UserStore) StartTelegramBotPolling(ctx context.Context) {
	var offset int64
	log.Printf("[telegram] polling iniciado")
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		token := s.botToken()
		if token == "" {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}
		updates, nextOffset, err := s.getUpdates(ctx, token, offset)
		if err != nil {
			log.Printf("[telegram] error getUpdates: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		offset = nextOffset
		for _, upd := range updates {
			s.handleUpdate(ctx, token, upd)
		}
	}
}

type tgUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		From struct {
			ID        int64  `json:"id"`
			Username  string `json:"username"`
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
		} `json:"from"`
		Text string `json:"text"`
	} `json:"message"`
	CallbackQuery *struct {
		ID   string `json:"id"`
		Data string `json:"data"`
		From struct {
			ID        int64  `json:"id"`
			Username  string `json:"username"`
			FirstName string `json:"first_name"`
		} `json:"from"`
		Message *struct {
			MessageID int64 `json:"message_id"`
			Chat      struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

func (s *UserStore) handleUpdate(ctx context.Context, token string, upd tgUpdate) {
	if upd.CallbackQuery != nil {
		cb := upd.CallbackQuery
		approver, err := s.GetByTelegramID(ctx, cb.From.ID)
		if err != nil || !approver.CanApproveTelegram {
			_ = s.answerCallback(ctx, token, cb.ID, "No tienes permisos para aprobar usuarios.")
			return
		}
		action, idStr, ok := strings.Cut(cb.Data, ":")
		if !ok {
			return
		}
		targetID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			return
		}
		var newStatus, label string
		switch action {
		case "approve":
			newStatus = UserStatusApproved
			label = "✅ Aprobado"
		case "reject":
			newStatus = UserStatusRejected
			label = "❌ Rechazado"
		default:
			return
		}
		target, err := s.SetStatus(ctx, targetID, newStatus, "tg:"+approver.DisplayName())
		if err != nil {
			_ = s.answerCallback(ctx, token, cb.ID, "Error actualizando usuario.")
			return
		}
		_ = s.answerCallback(ctx, token, cb.ID, label+" "+target.DisplayName())
		if cb.Message != nil {
			_ = s.sendTelegramMessage(ctx, token, cb.Message.Chat.ID,
				fmt.Sprintf("%s: %s (`%d`) por %s", label, escapeTG(target.DisplayName()), target.TelegramID, escapeTG(approver.DisplayName())), nil)
		}
		// Notify the user
		if newStatus == UserStatusApproved {
			_ = s.sendTelegramMessage(ctx, token, target.TelegramID,
				fmt.Sprintf("✅ Tu acceso ha sido *aprobado*. Ya puedes entrar en %s/login", s.siteURL()), nil)
		} else {
			_ = s.sendTelegramMessage(ctx, token, target.TelegramID,
				"❌ Tu solicitud de acceso ha sido rechazada.", nil)
		}
		return
	}

	if upd.Message == nil {
		return
	}
	msg := upd.Message
	text := strings.TrimSpace(msg.Text)
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return
	}
	cmd := strings.ToLower(fields[0])
	if strings.Contains(cmd, "@") {
		cmd = strings.SplitN(cmd, "@", 2)[0]
	}

	switch cmd {
	case "/start", "/login":
		p := TelegramWidgetPayload{
			ID:        msg.From.ID,
			Username:  msg.From.Username,
			FirstName: msg.From.FirstName,
			LastName:  msg.From.LastName,
		}
		code, err := s.CreateLoginOTP(ctx, p)
		if err != nil {
			_ = s.sendTelegramMessage(ctx, token, msg.Chat.ID, "No se pudo generar el acceso ahora. Inténtalo de nuevo.", nil)
			return
		}
		magicTok, err := s.CreateLoginMagicToken(ctx, p)
		_, _, _ = s.UpsertTelegramUser(ctx, p)
		var markup any
		reply := fmt.Sprintf("🔐 Tu código de acceso es: `%s`\nCaduca en 10 minutos.\nIntrodúcelo en: %s/login", code, s.siteURL())
		if err == nil {
			magicURL := fmt.Sprintf("%s/auth/telegram/magic?token=%s", s.siteURL(), magicTok)
			reply = fmt.Sprintf("🔐 Pulsa el botón para entrar directamente o usa el código `%s` (caduca en 10 min).\n\nUna vez dentro, tu sesión permanecerá abierta hasta 6 meses en ese navegador.", code)
			markup = map[string]any{
				"inline_keyboard": [][]map[string]string{
					{{"text": "🚀 Entrar con 1 clic", "url": magicURL}},
				},
			}
		}
		_ = s.sendTelegramMessage(ctx, token, msg.Chat.ID, reply, markup)

	case "/pendientes":
		approver, err := s.GetByTelegramID(ctx, msg.From.ID)
		if err != nil || !approver.CanApproveTelegram {
			_ = s.sendTelegramMessage(ctx, token, msg.Chat.ID, "No tienes permisos de aprobador.", nil)
			return
		}
		users, err := s.ListUsers(ctx)
		if err != nil {
			return
		}
		count := 0
		for _, u := range users {
			if u.Status != UserStatusPending {
				continue
			}
			count++
			_ = s.sendTelegramMessage(ctx, token, msg.Chat.ID,
				formatUserCardTG("⏳ *Solicitud pendiente*", u), approverInlineKeyboard(u))
		}
		if count == 0 {
			_ = s.sendTelegramMessage(ctx, token, msg.Chat.ID, "No hay solicitudes pendientes.", nil)
		}
	}
}

func (s *UserStore) getUpdates(ctx context.Context, token string, offset int64) ([]tgUpdate, int64, error) {
	url := fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates?timeout=25&offset=%d", token, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, offset, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, offset, err
	}
	defer resp.Body.Close()
	var payload struct {
		OK     bool       `json:"ok"`
		Result []tgUpdate `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, offset, err
	}
	next := offset
	for _, u := range payload.Result {
		if u.UpdateID >= next {
			next = u.UpdateID + 1
		}
	}
	return payload.Result, next, nil
}

func (s *UserStore) sendTelegramMessage(ctx context.Context, token string, chatID int64, text string, replyMarkup any) error {
	body := map[string]any{
		"chat_id":    chatID,
		"text":       text,
		"parse_mode": "Markdown",
	}
	if replyMarkup != nil {
		body["reply_markup"] = replyMarkup
	}
	b, _ := json.Marshal(body)
	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (s *UserStore) answerCallback(ctx context.Context, token, callbackID, text string) error {
	body := map[string]any{"callback_query_id": callbackID, "text": text}
	b, _ := json.Marshal(body)
	url := fmt.Sprintf("https://api.telegram.org/bot%s/answerCallbackQuery", token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

// SendDocument uploads a local file (e.g. a generated PDF) to a Telegram chat.
func (s *UserStore) SendDocument(ctx context.Context, chatID int64, filePath, filename, caption string) error {
	token := s.botToken()
	if token == "" {
		return errors.New("TELEGRAM_BOT_TOKEN no configurado")
	}
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if strings.TrimSpace(caption) != "" {
		_ = mw.WriteField("caption", caption)
	}
	part, err := mw.CreateFormFile("document", filename)
	if err != nil {
		return err
	}
	if _, err := io.Copy(part, f); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}

	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendDocument", token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("Telegram sendDocument HTTP %d: %s", resp.StatusCode, string(msg))
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(r rowScanner) (User, error) {
	var (
		u          User
		canApprove int
		lastLogin  sql.NullString
		createdStr string
		reviewed   sql.NullString
	)
	err := r.Scan(&u.ID, &u.TelegramID, &u.Username, &u.FirstName, &u.LastName, &u.PhotoURL, &u.Status, &canApprove, &lastLogin, &createdStr, &reviewed, &u.ReviewedBy)
	if err != nil {
		return User{}, err
	}
	u.CanApproveTelegram = canApprove == 1
	u.CreatedAt, _ = time.Parse(time.RFC3339, createdStr)
	if lastLogin.Valid && lastLogin.String != "" {
		if t, err := time.Parse(time.RFC3339, lastLogin.String); err == nil {
			u.LastLoginAt = &t
		}
	}
	if reviewed.Valid && reviewed.String != "" {
		if t, err := time.Parse(time.RFC3339, reviewed.String); err == nil {
			u.ReviewedAt = &t
		}
	}
	return u, nil
}

func escapeTG(s string) string {
	r := strings.NewReplacer("_", "\\_", "*", "\\*", "`", "\\`", "[", "\\[")
	return r.Replace(s)
}
