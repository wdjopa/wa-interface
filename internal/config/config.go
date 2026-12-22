// Package config loads wa-interface settings from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	DatabaseURL           string
	Listen                string
	PublicURL             string
	AdminKey              string
	SignupCode            string
	AllowPrivateWebhooks  bool
	EventRetentionDays    int
	DefaultRatePerMinute  int
	DeviceName            string
	LogLevel              string
	WhatsmeowLogLevel     string
	MaxMediaBytes         int64
	PairTokenTTLMinutes   int
	WebhookMaxAttempts    int
	WebhookTimeoutSeconds int

	OpenSignup           bool // anyone (human or AI agent) can create an account
	MaxNumbersUnverified int  // self-service account nobody has claimed yet
	MaxNumbersVerified   int  // self-service account with a WhatsApp, email or Google identity
	GoogleClientID       string
	GoogleClientSecret   string
	SMTPHost             string
	SMTPPort             int
	SMTPUser             string
	SMTPPassword         string
	SMTPFrom             string
}

func Load() (*Config, error) {
	c := &Config{
		DatabaseURL:           os.Getenv("WAI_DATABASE_URL"),
		Listen:                env("WAI_LISTEN", ":8080"),
		PublicURL:             strings.TrimRight(env("WAI_PUBLIC_URL", "http://localhost:8080"), "/"),
		AdminKey:              os.Getenv("WAI_ADMIN_KEY"),
		SignupCode:            os.Getenv("WAI_SIGNUP_CODE"),
		AllowPrivateWebhooks:  envBool("WAI_ALLOW_PRIVATE_WEBHOOKS", false),
		EventRetentionDays:    envInt("WAI_EVENT_RETENTION_DAYS", 30),
		DefaultRatePerMinute:  envInt("WAI_DEFAULT_RATE_PER_MINUTE", 20),
		DeviceName:            env("WAI_DEVICE_NAME", "wa-interface"),
		LogLevel:              env("WAI_LOG_LEVEL", "info"),
		WhatsmeowLogLevel:     env("WAI_WHATSMEOW_LOG_LEVEL", "WARN"),
		MaxMediaBytes:         int64(envInt("WAI_MAX_MEDIA_MB", 64)) * 1024 * 1024,
		PairTokenTTLMinutes:   envInt("WAI_PAIR_TOKEN_TTL_MINUTES", 30),
		WebhookMaxAttempts:    envInt("WAI_WEBHOOK_MAX_ATTEMPTS", 10),
		WebhookTimeoutSeconds: envInt("WAI_WEBHOOK_TIMEOUT_SECONDS", 15),

		OpenSignup:           envBool("WAI_OPEN_SIGNUP", true),
		MaxNumbersUnverified: envInt("WAI_MAX_NUMBERS_UNVERIFIED", 1),
		MaxNumbersVerified:   envInt("WAI_MAX_NUMBERS_VERIFIED", 5),
		GoogleClientID:       env("WAI_GOOGLE_CLIENT_ID", ""),
		GoogleClientSecret:   env("WAI_GOOGLE_CLIENT_SECRET", ""),
		SMTPHost:             env("WAI_SMTP_HOST", ""),
		SMTPPort:             envInt("WAI_SMTP_PORT", 587),
		SMTPUser:             env("WAI_SMTP_USER", ""),
		SMTPPassword:         os.Getenv("WAI_SMTP_PASSWORD"),
		SMTPFrom:             env("WAI_SMTP_FROM", ""),
	}
	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("WAI_DATABASE_URL is required")
	}
	if c.AdminKey != "" && len(c.AdminKey) < 24 {
		return nil, fmt.Errorf("WAI_ADMIN_KEY must be at least 24 characters")
	}
	if c.SignupCode != "" && len(c.SignupCode) < 8 {
		return nil, fmt.Errorf("WAI_SIGNUP_CODE must be at least 8 characters")
	}
	return c, nil
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(k string, def bool) bool {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
