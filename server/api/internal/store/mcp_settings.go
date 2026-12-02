package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
)

const mcpSettingsMetaKey = "mcp_settings"

func generateMCPToken() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("smshub_mcp_%d", time.Now().UnixNano())
	}
	return "smshub_mcp_" + hex.EncodeToString(buf)
}

func (s *Store) dbSaveMCPSettingsLocked() {
	if s.db == nil {
		return
	}
	raw, err := json.Marshal(s.mcpSettings)
	if err != nil {
		return
	}
	_, _ = s.db.Exec(
		`INSERT INTO store_meta(key, int_value, text_value) VALUES (?, 0, ?) ON CONFLICT(key) DO UPDATE SET text_value = excluded.text_value`,
		mcpSettingsMetaKey,
		string(raw),
	)
}

func (s *Store) EnsureMCPDefaults(envToken string, envAllowWrite bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	envToken = strings.TrimSpace(envToken)
	if s.mcpSettings.Token == "" && envToken != "" {
		s.mcpSettings = model.MCPSettings{
			Enabled:    true,
			Token:      envToken,
			AllowWrite: envAllowWrite,
			UpdatedAt:  time.Now(),
		}
		s.dbSaveMCPSettingsLocked()
	}
}

func (s *Store) MCPSettings() model.MCPSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mcpSettings
}

func (s *Store) UpdateMCPSettings(req model.UpdateMCPSettingsRequest) (model.MCPSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	token := s.mcpSettings.Token
	if req.RegenerateToken {
		token = generateMCPToken()
	} else if trimmed := strings.TrimSpace(req.Token); trimmed != "" {
		token = trimmed
	}
	if req.Enabled && token == "" {
		token = generateMCPToken()
	}

	s.mcpSettings = model.MCPSettings{
		Enabled:    req.Enabled,
		Token:      token,
		AllowWrite: req.AllowWrite,
		UpdatedAt:  time.Now(),
	}
	s.dbSaveMCPSettingsLocked()
	s.appendAuditLocked(model.AuditLog{
		ID:               s.nextIDStringLocked("audit"),
		Actor:            "admin",
		DeviceName:       "-",
		Action:           "update_mcp_settings",
		ParameterSummary: fmt.Sprintf("enabled=%t, allowWrite=%t, rotated=%t", s.mcpSettings.Enabled, s.mcpSettings.AllowWrite, req.RegenerateToken),
		Result:           "success",
		CreatedAt:        s.mcpSettings.UpdatedAt,
	})
	s.dbSaveNextIDLocked()
	return s.mcpSettings, nil
}
