package store

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
)

const callTranslationMetaKey = "call_translation_settings"

func defaultCallTranslationConfig() model.CallTranslationConfig {
	return model.CallTranslationConfig{
		Enabled:        true,
		AutoStart:      true,
		Provider:       "openai",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		OpenAIBaseURL:  "https://api.openai.com/v1",
		ASRModel:       "whisper-1",
		ChatModel:      "gpt-4o-mini",
		GeminiBaseURL:  "https://generativelanguage.googleapis.com",
		GeminiModel:    "gemini-2.5-flash",
	}
}

func normalizeCallTranslationConfig(in model.CallTranslationConfig) model.CallTranslationConfig {
	def := defaultCallTranslationConfig()
	out := in
	out.Provider = strings.ToLower(strings.TrimSpace(out.Provider))
	if out.Provider != "gemini" {
		out.Provider = "openai"
	}
	out.SourceLanguage = strings.TrimSpace(out.SourceLanguage)
	if out.SourceLanguage == "" {
		out.SourceLanguage = def.SourceLanguage
	}
	out.TargetLanguage = strings.TrimSpace(out.TargetLanguage)
	if out.TargetLanguage == "" {
		out.TargetLanguage = def.TargetLanguage
	}
	out.OpenAIBaseURL = strings.TrimRight(strings.TrimSpace(out.OpenAIBaseURL), "/")
	if out.OpenAIBaseURL == "" {
		out.OpenAIBaseURL = def.OpenAIBaseURL
	}
	out.OpenAIAPIKey = strings.TrimSpace(out.OpenAIAPIKey)
	out.ASRModel = strings.TrimSpace(out.ASRModel)
	if out.ASRModel == "" {
		out.ASRModel = def.ASRModel
	}
	out.ChatBaseURL = strings.TrimRight(strings.TrimSpace(out.ChatBaseURL), "/")
	out.ChatAPIKey = strings.TrimSpace(out.ChatAPIKey)
	out.ChatModel = strings.TrimSpace(out.ChatModel)
	out.GeminiBaseURL = strings.TrimRight(strings.TrimSpace(out.GeminiBaseURL), "/")
	if out.GeminiBaseURL == "" {
		out.GeminiBaseURL = def.GeminiBaseURL
	}
	out.GeminiAPIKey = strings.TrimSpace(out.GeminiAPIKey)
	out.GeminiModel = strings.TrimSpace(out.GeminiModel)
	if out.GeminiModel == "" {
		out.GeminiModel = def.GeminiModel
	}
	out.ProxyURL = strings.TrimSpace(out.ProxyURL)
	out.HasOpenAIAPIKey = false
	out.HasChatAPIKey = false
	out.HasGeminiAPIKey = false
	out.HasProxyPassword = false
	return out
}

func ValidateCallTranslationURLs(cfg model.CallTranslationConfig) error {
	checkHTTP := func(field, raw string, allowEmpty bool) error {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			if allowEmpty {
				return nil
			}
			return fmt.Errorf("%s 不能为空", field)
		}
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("%s 必须是有效的 http:// 或 https:// 地址", field)
		}
		return nil
	}
	if err := checkHTTP("OpenAI Base URL", cfg.OpenAIBaseURL, false); err != nil {
		return err
	}
	if err := checkHTTP("Chat Base URL", cfg.ChatBaseURL, true); err != nil {
		return err
	}
	if err := checkHTTP("Gemini Base URL", cfg.GeminiBaseURL, false); err != nil {
		return err
	}
	if raw := strings.TrimSpace(cfg.ProxyURL); raw != "" {
		u, err := url.Parse(raw)
		scheme := ""
		if u != nil {
			scheme = strings.ToLower(u.Scheme)
		}
		if err != nil || u == nil || u.Host == "" || (scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h") {
			return fmt.Errorf("API 代理地址必须是有效的 http/https/socks5 URL")
		}
	}
	return nil
}

// PreserveMaskedProxyPassword keeps the stored proxy password only when the scheme, host,
// and username match the existing URL and the incoming password is the redacted placeholder "***".
func PreserveMaskedProxyPassword(incoming, existing string) string {
	return preserveMaskedProxyPassword(incoming, existing)
}

func sameOriginHost(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil || ua == nil || ub == nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func preserveHostScopedSecret(incoming, existing, nextURL, existingURL string) string {
	trimmed := strings.TrimSpace(incoming)
	if trimmed == "" || trimmed == "***" || strings.Contains(trimmed, "•••") {
		if !sameOriginHost(nextURL, existingURL) {
			return ""
		}
		return strings.TrimSpace(existing)
	}
	return trimmed
}

// ResolveCallTranslationConfig normalizes incoming settings and safely preserves masked secrets
// only when the target service scheme+host matches the previously stored URL.
func ResolveCallTranslationConfig(req, existing model.CallTranslationConfig) model.CallTranslationConfig {
	if existing.Provider == "" && existing.UpdatedAt.IsZero() {
		existing = defaultCallTranslationConfig()
	} else {
		existing = normalizeCallTranslationConfig(existing)
	}
	next := normalizeCallTranslationConfig(req)
	next.OpenAIAPIKey = preserveHostScopedSecret(req.OpenAIAPIKey, existing.OpenAIAPIKey, next.OpenAIBaseURL, existing.OpenAIBaseURL)
	if next.ChatBaseURL == "" && strings.TrimSpace(req.ChatAPIKey) == "" {
		// Clearing separate ChatBaseURL without supplying a new ChatAPIKey reverts cleanly to primary OpenAIAPIKey.
		next.ChatAPIKey = ""
	} else {
		nextChatHost := next.ChatBaseURL
		if nextChatHost == "" {
			nextChatHost = next.OpenAIBaseURL
		}
		existingChatHost := existing.ChatBaseURL
		if existingChatHost == "" {
			existingChatHost = existing.OpenAIBaseURL
		}
		next.ChatAPIKey = preserveHostScopedSecret(req.ChatAPIKey, existing.ChatAPIKey, nextChatHost, existingChatHost)
	}
	next.GeminiAPIKey = preserveHostScopedSecret(req.GeminiAPIKey, existing.GeminiAPIKey, next.GeminiBaseURL, existing.GeminiBaseURL)
	next.ProxyURL = preserveMaskedProxyPassword(next.ProxyURL, existing.ProxyURL)
	if next.AutoStart {
		next.Enabled = true
	}
	return next
}

func (s *Store) dbSaveCallTranslationLocked() {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(s.callTranslation)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(
		`INSERT INTO store_meta(key, int_value, text_value) VALUES (?, 0, ?) ON CONFLICT(key) DO UPDATE SET text_value = excluded.text_value`,
		callTranslationMetaKey,
		string(raw),
	)
}

func (s *Store) CallTranslationConfig() model.CallTranslationConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.callTranslation.Provider == "" && s.callTranslation.UpdatedAt.IsZero() {
		return defaultCallTranslationConfig()
	}
	return normalizeCallTranslationConfig(s.callTranslation)
}

func (s *Store) UpdateCallTranslationConfig(req model.CallTranslationConfig) (model.CallTranslationConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := ResolveCallTranslationConfig(req, s.callTranslation)
	if err := ValidateCallTranslationURLs(next); err != nil {
		return model.CallTranslationConfig{}, wrapStoreErr(ErrValidation, err.Error())
	}
	next.UpdatedAt = time.Now()

	s.callTranslation = next
	s.dbSaveCallTranslationLocked()
	s.appendAuditLocked(model.AuditLog{
		ID:               s.nextIDStringLocked("audit"),
		Actor:            "admin",
		DeviceName:       "-",
		Action:           "update_call_translation_config",
		ParameterSummary: fmt.Sprintf("enabled=%t, autoStart=%t, provider=%s, src=%s, dst=%s", next.Enabled, next.AutoStart, next.Provider, next.SourceLanguage, next.TargetLanguage),
		Result:           "success",
		CreatedAt:        next.UpdatedAt,
	})
	s.dbSaveNextIDLocked()
	return next, nil
}
