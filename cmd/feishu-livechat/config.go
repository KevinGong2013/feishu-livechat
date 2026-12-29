package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// persistedConfig is the standalone service configuration stored in
// config.json. Secrets live in this file (mode 0600), the same way init
// writes them to feishu-livechat.env.
type persistedConfig struct {
	FeishuAppID            string `json:"feishu_app_id,omitempty"`
	FeishuAppSecret        string `json:"feishu_app_secret,omitempty"`
	FeishuChatID           string `json:"feishu_chat_id,omitempty"`
	FeishuLark             bool   `json:"feishu_lark,omitempty"`
	FeishuCardHint         string `json:"feishu_card_hint,omitempty"`
	LivechatJWTSecret      string `json:"livechat_jwt_secret,omitempty"`
	LivechatAllowedOrigins string `json:"livechat_allowed_origins,omitempty"`
	LivechatWebhookURL     string `json:"livechat_webhook_url,omitempty"`
	LivechatWebhookSecret  string `json:"livechat_webhook_secret,omitempty"`
	LivechatBotToken       string `json:"livechat_bot_token,omitempty"`
}

type adminFile struct {
	PasswordHash  string `json:"password_hash,omitempty"`
	SessionSecret string `json:"session_secret"`
}

func dataDir() string {
	return env("LIVECHAT_DATA_DIR", "./data")
}

func configPath() string {
	if p := env("LIVECHAT_CONFIG_PATH", ""); p != "" {
		return p
	}
	return filepath.Join(dataDir(), "config.json")
}

func adminPath() string {
	return filepath.Join(filepath.Dir(configPath()), "admin.json")
}

func readJSONFile(path string, dest any) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil
	}
	return json.Unmarshal(b, dest)
}

func writeJSONFile(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".feishu-livechat-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func loadPersistedConfig() (persistedConfig, error) {
	var c persistedConfig
	if err := readJSONFile(configPath(), &c); err != nil {
		return persistedConfig{}, fmt.Errorf("read %s: %w", configPath(), err)
	}
	return c, nil
}

func savePersistedConfig(c persistedConfig) error {
	return writeJSONFile(configPath(), c)
}

func loadAdminFile() (adminFile, error) {
	var a adminFile
	if err := readJSONFile(adminPath(), &a); err != nil {
		return adminFile{}, fmt.Errorf("read %s: %w", adminPath(), err)
	}
	return a, nil
}

func saveAdminFile(a adminFile) error {
	return writeJSONFile(adminPath(), a)
}

// overlayEnv copies environment variables onto c. Real environment values
// (including those loaded from feishu-livechat.env) win over the file, so
// env-only deployments keep working unchanged.
func overlayEnv(c persistedConfig) persistedConfig {
	if v := env("FEISHU_APP_ID", ""); v != "" {
		c.FeishuAppID = v
	}
	if v := env("FEISHU_APP_SECRET", ""); v != "" {
		c.FeishuAppSecret = v
	}
	if v := env("FEISHU_CHAT_ID", ""); v != "" {
		c.FeishuChatID = v
	}
	if env("FEISHU_LARK", "") == "1" {
		c.FeishuLark = true
	}
	if v := env("FEISHU_CARD_HINT", ""); v != "" {
		c.FeishuCardHint = v
	}
	if v := env("LIVECHAT_JWT_SECRET", ""); v != "" {
		c.LivechatJWTSecret = v
	}
	if v := env("LIVECHAT_ALLOWED_ORIGINS", ""); v != "" {
		c.LivechatAllowedOrigins = v
	}
	if v := webhookURL(); v != "" {
		c.LivechatWebhookURL = v
	}
	if v := env("LIVECHAT_WEBHOOK_SECRET", ""); v != "" {
		c.LivechatWebhookSecret = v
	}
	if v := env("LIVECHAT_BOT_TOKEN", ""); v != "" {
		c.LivechatBotToken = v
	}
	return c
}

func envLockedKeys() []string {
	var keys []string
	for _, k := range []string{
		"FEISHU_APP_ID", "FEISHU_APP_SECRET", "FEISHU_CHAT_ID", "FEISHU_LARK", "FEISHU_CARD_HINT",
		"LIVECHAT_JWT_SECRET", "LIVECHAT_ALLOWED_ORIGINS",
		"LIVECHAT_GROK_WEBHOOK_URL", "LIVECHAT_WEBHOOK_URL", "LIVECHAT_WEBHOOK_SECRET", "LIVECHAT_BOT_TOKEN",
	} {
		if env(k, "") != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

func (c persistedConfig) livechatReady() error {
	var missing []string
	if c.FeishuAppID == "" {
		missing = append(missing, "FEISHU_APP_ID")
	}
	if c.FeishuAppSecret == "" {
		missing = append(missing, "FEISHU_APP_SECRET")
	}
	if c.FeishuChatID == "" {
		missing = append(missing, "FEISHU_CHAT_ID")
	}
	if c.LivechatJWTSecret == "" {
		missing = append(missing, "LIVECHAT_JWT_SECRET")
	}
	if len(missing) > 0 {
		return fmt.Errorf("not configured: %s", strings.Join(missing, ", "))
	}
	if len(c.LivechatJWTSecret) < 32 {
		return fmt.Errorf("LIVECHAT_JWT_SECRET must be at least 32 bytes")
	}
	return nil
}

func (c persistedConfig) configured() bool {
	return c.livechatReady() == nil
}

// applyEnvFallback fills unset process environment variables from
// config.json so token/setup keep working after a web setup. Existing
// environment values are left alone.
func applyEnvFallback() error {
	c, err := loadPersistedConfig()
	if err != nil {
		return err
	}
	set := func(k, v string) {
		if v == "" {
			return
		}
		if _, ok := os.LookupEnv(k); !ok {
			_ = os.Setenv(k, v)
		}
	}
	set("FEISHU_APP_ID", c.FeishuAppID)
	set("FEISHU_APP_SECRET", c.FeishuAppSecret)
	set("FEISHU_CHAT_ID", c.FeishuChatID)
	if c.FeishuLark {
		set("FEISHU_LARK", "1")
	}
	set("FEISHU_CARD_HINT", c.FeishuCardHint)
	set("LIVECHAT_JWT_SECRET", c.LivechatJWTSecret)
	set("LIVECHAT_ALLOWED_ORIGINS", c.LivechatAllowedOrigins)
	set("LIVECHAT_WEBHOOK_URL", c.LivechatWebhookURL)
	set("LIVECHAT_WEBHOOK_SECRET", c.LivechatWebhookSecret)
	set("LIVECHAT_BOT_TOKEN", c.LivechatBotToken)
	return nil
}

type maskedConfig struct {
	FeishuAppID              string   `json:"feishu_app_id"`
	HasFeishuAppSecret       bool     `json:"has_feishu_app_secret"`
	FeishuChatID             string   `json:"feishu_chat_id"`
	FeishuLark               bool     `json:"feishu_lark"`
	FeishuCardHint           string   `json:"feishu_card_hint"`
	HasLivechatJWTSecret     bool     `json:"has_livechat_jwt_secret"`
	LivechatAllowedOrigins   string   `json:"livechat_allowed_origins"`
	LivechatWebhookURL       string   `json:"livechat_webhook_url"`
	HasLivechatWebhookSecret bool     `json:"has_livechat_webhook_secret"`
	HasLivechatBotToken      bool     `json:"has_livechat_bot_token"`
	Configured               bool     `json:"configured"`
	EnvLocked                []string `json:"env_locked,omitempty"`
}

func maskConfig(c persistedConfig) maskedConfig {
	return maskedConfig{
		FeishuAppID:              c.FeishuAppID,
		HasFeishuAppSecret:       c.FeishuAppSecret != "",
		FeishuChatID:             c.FeishuChatID,
		FeishuLark:               c.FeishuLark,
		FeishuCardHint:           c.FeishuCardHint,
		HasLivechatJWTSecret:     c.LivechatJWTSecret != "",
		LivechatAllowedOrigins:   c.LivechatAllowedOrigins,
		LivechatWebhookURL:       c.LivechatWebhookURL,
		HasLivechatWebhookSecret: c.LivechatWebhookSecret != "",
		HasLivechatBotToken:      c.LivechatBotToken != "",
		Configured:               c.configured(),
		EnvLocked:                envLockedKeys(),
	}
}

// configUpdate is a partial write. Nil means "leave unchanged". For secret
// fields, a pointer to "" also means leave unchanged so the UI can submit
// a blank password box.
type configUpdate struct {
	FeishuAppID            *string `json:"feishu_app_id"`
	FeishuAppSecret        *string `json:"feishu_app_secret"`
	FeishuChatID           *string `json:"feishu_chat_id"`
	FeishuLark             *bool   `json:"feishu_lark"`
	FeishuCardHint         *string `json:"feishu_card_hint"`
	LivechatJWTSecret      *string `json:"livechat_jwt_secret"`
	LivechatAllowedOrigins *string `json:"livechat_allowed_origins"`
	LivechatWebhookURL     *string `json:"livechat_webhook_url"`
	LivechatWebhookSecret  *string `json:"livechat_webhook_secret"`
	LivechatBotToken       *string `json:"livechat_bot_token"`
}

func applyUpdate(cur persistedConfig, u configUpdate) persistedConfig {
	set := func(dst *string, src *string, secret bool) {
		if src == nil {
			return
		}
		v := strings.TrimSpace(*src)
		if secret && v == "" {
			return
		}
		*dst = v
	}
	set(&cur.FeishuAppID, u.FeishuAppID, false)
	set(&cur.FeishuAppSecret, u.FeishuAppSecret, true)
	set(&cur.FeishuChatID, u.FeishuChatID, false)
	if u.FeishuLark != nil {
		cur.FeishuLark = *u.FeishuLark
	}
	set(&cur.FeishuCardHint, u.FeishuCardHint, false)
	set(&cur.LivechatJWTSecret, u.LivechatJWTSecret, true)
	set(&cur.LivechatAllowedOrigins, u.LivechatAllowedOrigins, false)
	set(&cur.LivechatWebhookURL, u.LivechatWebhookURL, false)
	set(&cur.LivechatWebhookSecret, u.LivechatWebhookSecret, true)
	set(&cur.LivechatBotToken, u.LivechatBotToken, true)
	return cur
}
