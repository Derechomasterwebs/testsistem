package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime configuration for testserver loaded from environment
// variables (with sensible defaults for self-hosted Debian/Ubuntu installs).
type Config struct {
	ListenAddr       string
	SiteURL          string
	LeyesAPIURL      string
	DataDir          string
	DBPath           string
	PDFCacheDir      string
	UploadsDir       string
	EnvFile          string
	DefaultTokenTTL  time.Duration
	UserSessionTTL   time.Duration
	CookieSecureAuto bool
	RequireUserAuth  bool
	// Telegram auth & bot approvers
	TelegramBotToken      string
	TelegramBotUsername   string
	TelegramPollEnabled   bool
	TelegramNotifyUpdates bool
	// Auto AI generation thresholds & periodic sweep cron
	AIAutoEnabled       bool
	AIExpandThreshold   float64
	AIBatchSize         int
	AIAutoEsquemaOnSave bool
	AICronEnabled       bool
	AICronInterval      time.Duration
	AICronBatchMax      int
}

// Load reads configuration from environment variables. If envPath is provided
// (or /etc/testserver/testserver.env exists), simple KEY=VALUE pairs are loaded
// without overriding variables already set in the process environment.
func Load(envPath string) Config {
	if envPath != "" {
		loadEnvFile(envPath)
	} else if fileExists("/etc/testserver/testserver.env") {
		loadEnvFile("/etc/testserver/testserver.env")
	} else if fileExists(".env") {
		loadEnvFile(".env")
	}

	dataDir := getEnv("DATA_DIR", "/var/lib/testserver")
	dbPath := getEnv("DB_PATH", filepath.Join(dataDir, "tests.db"))
	pdfCacheDir := getEnv("PDF_CACHE_DIR", filepath.Join(dataDir, "cache", "pdf"))
	uploadsDir := getEnv("UPLOADS_DIR", filepath.Join(dataDir, "uploads"))

	siteURL := strings.TrimRight(getEnv("SITE_URL", "https://testmaster.bcloud.es.eu.org"), "/")
	if !strings.HasPrefix(siteURL, "http://") && !strings.HasPrefix(siteURL, "https://") {
		siteURL = "https://" + siteURL
	}
	leyesAPIURL := strings.TrimRight(getEnv("LEYES_API_URL", "https://bcloud.es.eu.org"), "/")
	if !strings.HasPrefix(leyesAPIURL, "http://") && !strings.HasPrefix(leyesAPIURL, "https://") {
		leyesAPIURL = "https://" + leyesAPIURL
	}

	return Config{
		ListenAddr:          getEnv("LISTEN_ADDR", ":8081"),
		SiteURL:             siteURL,
		LeyesAPIURL:         leyesAPIURL,
		DataDir:             dataDir,
		DBPath:              dbPath,
		PDFCacheDir:         pdfCacheDir,
		UploadsDir:          uploadsDir,
		EnvFile:             envPath,
		DefaultTokenTTL:     getEnvDuration("ADMIN_TOKEN_TTL", 72*time.Hour),
		UserSessionTTL:      getEnvDuration("USER_SESSION_TTL", 180*24*time.Hour),
		CookieSecureAuto:    getEnvBool("COOKIE_SECURE_AUTO", true),
		RequireUserAuth:     getEnvBool("REQUIRE_USER_AUTH", true),
		TelegramBotToken:      strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		TelegramBotUsername:   strings.TrimPrefix(strings.TrimSpace(os.Getenv("TELEGRAM_BOT_USERNAME")), "@"),
		TelegramPollEnabled:   getEnvBool("TELEGRAM_POLL_ENABLED", true),
		TelegramNotifyUpdates: getEnvBool("TELEGRAM_NOTIFY_UPDATES", false),
		AIAutoEnabled:       getEnvBool("AI_AUTO_ENABLED", false),
		AIExpandThreshold:   getEnvFloat("AI_EXPAND_THRESHOLD", 0.85),
		AIBatchSize:         getEnvInt("AI_BATCH_SIZE", 10),
		AIAutoEsquemaOnSave: getEnvBool("AI_AUTO_ESQUEMA_ON_SAVE", false),
		AICronEnabled:       getEnvBool("AI_CRON_ENABLED", false),
		AICronInterval:      getEnvDuration("AI_CRON_INTERVAL", 6*time.Hour),
		AICronBatchMax:      getEnvInt("AI_CRON_BATCH_MAX", 3),
	}
}

func (c Config) EnsureDirs() error {
	dirs := []string{
		c.DataDir,
		filepath.Dir(c.DBPath),
		c.PDFCacheDir,
		c.UploadsDir,
	}
	for _, d := range dirs {
		if d == "" || d == "." {
			continue
		}
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	return nil
}

// ApplyOverrides merges string key/value pairs (from SQLite app_config) onto c.
func (c *Config) ApplyOverrides(ov map[string]string) {
	if v := strings.TrimSpace(ov["site_url"]); v != "" {
		v = strings.TrimRight(v, "/")
		if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
			v = "https://" + v
		}
		c.SiteURL = v
	}
	if v := strings.TrimSpace(ov["leyes_api_url"]); v != "" {
		v = strings.TrimRight(v, "/")
		if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
			v = "https://" + v
		}
		c.LeyesAPIURL = v
	}
	if v, ok := ov["require_user_auth"]; ok && v != "" {
		c.RequireUserAuth = parseBool(v, c.RequireUserAuth)
	}
	if v := strings.TrimSpace(ov["telegram_bot_token"]); v != "" {
		c.TelegramBotToken = v
	} else if ov["__clear_telegram_token"] == "1" {
		c.TelegramBotToken = ""
	}
	if v := strings.TrimPrefix(strings.TrimSpace(ov["telegram_bot_username"]), "@"); v != "" {
		c.TelegramBotUsername = v
	}
	if v, ok := ov["telegram_poll_enabled"]; ok && v != "" {
		c.TelegramPollEnabled = parseBool(v, c.TelegramPollEnabled)
	}
	if v, ok := ov["telegram_notify_updates"]; ok && v != "" {
		c.TelegramNotifyUpdates = parseBool(v, c.TelegramNotifyUpdates)
	}
	if v, ok := ov["ai_auto_enabled"]; ok && v != "" {
		c.AIAutoEnabled = parseBool(v, c.AIAutoEnabled)
	}
	if v, ok := ov["ai_auto_esquema_on_save"]; ok && v != "" {
		c.AIAutoEsquemaOnSave = parseBool(v, c.AIAutoEsquemaOnSave)
	}
	if v, ok := ov["ai_cron_enabled"]; ok && v != "" {
		c.AICronEnabled = parseBool(v, c.AICronEnabled)
	}
	if d, err := time.ParseDuration(strings.TrimSpace(ov["ai_cron_interval"])); err == nil && d >= 15*time.Minute {
		c.AICronInterval = d
	}
	if n, err := strconv.Atoi(strings.TrimSpace(ov["ai_cron_batch_max"])); err == nil && n >= 1 && n <= 20 {
		c.AICronBatchMax = n
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(ov["ai_expand_threshold"]), 64); err == nil && f >= 0.5 && f <= 1.0 {
		c.AIExpandThreshold = f
	}
	if n, err := strconv.Atoi(strings.TrimSpace(ov["ai_batch_size"])); err == nil && n >= 1 && n <= 50 {
		c.AIBatchSize = n
	}
}

func loadEnvFile(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if k != "" && os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvFloat(key string, fallback float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		return fallback
	}
	return f
}

func getEnvBool(key string, fallback bool) bool {
	return parseBool(os.Getenv(key), fallback)
}

func parseBool(raw string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return fallback
	}
	switch v {
	case "1", "true", "yes", "on", "si", "sí":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}
