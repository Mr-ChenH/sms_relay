package store

import (
	"path/filepath"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestCallTranslationConfigAndTranscriptPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-call-translate.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	saved, err := st.UpdateCallTranslationConfig(model.CallTranslationConfig{
		Enabled:        true,
		AutoStart:      true,
		Provider:       "gemini",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		GeminiAPIKey:   "AIza-secret-1234",
		GeminiModel:    "gemini-2.5-flash",
		OpenAIAPIKey:   "sk-secret-5678",
	})
	if err != nil {
		t.Fatalf("UpdateCallTranslationConfig error: %v", err)
	}
	if saved.GeminiAPIKey != "AIza-secret-1234" || saved.OpenAIAPIKey != "sk-secret-5678" {
		t.Fatalf("expected keys saved, got %+v", saved)
	}

	// Saving again with blank keys must preserve existing secrets
	updated, err := st.UpdateCallTranslationConfig(model.CallTranslationConfig{
		Enabled:        true,
		AutoStart:      false,
		Provider:       "openai",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		ASRModel:       "whisper-large-v3-turbo",
		ChatModel:      "llama-3.3-70b-versatile",
	})
	if err != nil {
		t.Fatalf("second UpdateCallTranslationConfig error: %v", err)
	}
	if updated.GeminiAPIKey != "AIza-secret-1234" || updated.OpenAIAPIKey != "sk-secret-5678" {
		t.Fatalf("blank secret update clobbered saved API keys: %+v", updated)
	}

	// Save a call record and append bilingual transcript segments
	rec := st.SaveCallRecord(model.CallRecord{
		ID:           "call-test-1",
		DeviceID:     "dev-1",
		DeviceName:   "2degrees",
		Channel:      "vowifi",
		Direction:    "outgoing",
		RemoteNumber: "+64800022022",
		State:        "active",
		StartedAt:    time.Now(),
	})
	if _, ok := st.AppendCallTranscript(rec.ID, model.CallTranscriptSegment{
		Speaker:    "remote",
		Original:   "Press 1 for prepay balance.",
		Translated: "按 1 查询预付费余额。",
	}); !ok {
		t.Fatalf("AppendCallTranscript returned ok=false")
	}
	_ = st.Close()

	// Reopen SQLite and verify both config and call transcript persisted cleanly
	st2, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	reloadedCfg := st2.CallTranslationConfig()
	if !reloadedCfg.Enabled || reloadedCfg.AutoStart || reloadedCfg.Provider != "openai" || reloadedCfg.OpenAIAPIKey != "sk-secret-5678" || reloadedCfg.GeminiAPIKey != "AIza-secret-1234" {
		t.Fatalf("reloaded CallTranslationConfig mismatch: %+v", reloadedCfg)
	}
	calls := st2.CallRecords("")
	if len(calls) != 1 || len(calls[0].Transcript) != 1 || calls[0].Transcript[0].Translated != "按 1 查询预付费余额。" {
		t.Fatalf("reloaded CallRecord transcript mismatch: %+v", calls)
	}
}

func TestSaveCallRecordPreservesConcurrentTranscript(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-call-race.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	base := st.SaveCallRecord(model.CallRecord{
		ID:           "call-race-1",
		DeviceID:     "dev-1",
		DeviceName:   "2degrees",
		Channel:      "vowifi",
		Direction:    "outgoing",
		RemoteNumber: "+64800022022",
		State:        "active",
		StartedAt:    time.Now(),
	})
	if _, ok := st.AppendCallTranscript(base.ID, model.CallTranscriptSegment{
		Speaker:    "remote",
		Original:   "Welcome to 2degrees.",
		Translated: "欢迎致电 2degrees。",
	}); !ok {
		t.Fatalf("AppendCallTranscript failed")
	}

	// Simulate a stale snapshot save (e.g. SetMute or hangup) with empty Transcript
	stale := base
	stale.Muted = true
	stale.Transcript = nil
	saved := st.SaveCallRecord(stale)
	if len(saved.Transcript) != 1 || saved.Transcript[0].Original != "Welcome to 2degrees." {
		t.Fatalf("stale SaveCallRecord clobbered transcript: %+v", saved.Transcript)
	}
}

func TestCallTranslationURLValidationAndOrphanedChatKey(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-call-validate.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.UpdateCallTranslationConfig(model.CallTranslationConfig{
		Enabled:       true,
		Provider:      "openai",
		OpenAIBaseURL: "file:///etc/passwd",
	}); err == nil {
		t.Fatalf("expected non-http OpenAIBaseURL to be rejected")
	}
	if _, err := st.UpdateCallTranslationConfig(model.CallTranslationConfig{
		Enabled:  true,
		Provider: "openai",
		ProxyURL: "ftp://proxy.local:21",
	}); err == nil {
		t.Fatalf("expected non-http/socks5 ProxyURL to be rejected")
	}

	// Save separate ChatBaseURL + ChatAPIKey, then clear ChatBaseURL with blank ChatAPIKey
	if _, err := st.UpdateCallTranslationConfig(model.CallTranslationConfig{
		Enabled:       true,
		Provider:      "openai",
		OpenAIBaseURL: "https://api.groq.com/openai/v1",
		OpenAIAPIKey:  "gsk-primary",
		ChatBaseURL:   "https://api.deepseek.com/v1",
		ChatAPIKey:    "sk-separate-chat",
		ProxyURL:      "http://user:s3cr3t@127.0.0.1:7890",
	}); err != nil {
		t.Fatalf("initial save failed: %v", err)
	}

	// Changing proxy host with masked password "***" must NOT leak old password
	if got := PreserveMaskedProxyPassword("http://user:***@other-host:7890", "http://user:s3cr3t@127.0.0.1:7890"); got != "http://user:***@other-host:7890" {
		t.Fatalf("expected masked password NOT to be copied to a different host, got %q", got)
	}
	if got := PreserveMaskedProxyPassword("http://user:***@127.0.0.1:7890", "http://user:s3cr3t@127.0.0.1:7890"); got != "http://user:s3cr3t@127.0.0.1:7890" {
		t.Fatalf("expected masked password to be preserved for matching host/user, got %q", got)
	}

	cleared, err := st.UpdateCallTranslationConfig(model.CallTranslationConfig{
		Enabled:       true,
		Provider:      "openai",
		OpenAIBaseURL: "https://api.groq.com/openai/v1",
		ChatBaseURL:   "",
		ChatAPIKey:    "",
	})
	if err != nil {
		t.Fatalf("clear ChatBaseURL failed: %v", err)
	}
	if cleared.ChatAPIKey != "" {
		t.Fatalf("expected orphaned ChatAPIKey to be cleared when ChatBaseURL is emptied, got %q", cleared.ChatAPIKey)
	}
	if cleared.OpenAIAPIKey != "gsk-primary" {
		t.Fatalf("expected primary OpenAIAPIKey to remain preserved, got %q", cleared.OpenAIAPIKey)
	}
}

func TestCallTranslationBackupExportImport(t *testing.T) {
	db1 := filepath.Join(t.TempDir(), "src.db")
	st1, err := NewSQLiteStore(db1)
	if err != nil {
		t.Fatal(err)
	}
	defer st1.Close()

	if _, err := st1.UpdateCallTranslationConfig(model.CallTranslationConfig{
		Enabled:        true,
		AutoStart:      true,
		Provider:       "gemini",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		GeminiAPIKey:   "AIza-backup-key",
		GeminiModel:    "gemini-2.5-flash",
	}); err != nil {
		t.Fatalf("UpdateCallTranslationConfig failed: %v", err)
	}
	rec := st1.SaveCallRecord(model.CallRecord{
		ID:           "call-bkp-1",
		DeviceID:     "dev-1",
		DeviceName:   "2degrees",
		Channel:      "vowifi",
		Direction:    "outgoing",
		RemoteNumber: "+64800022022",
		State:        "ended",
		StartedAt:    time.Now(),
	})
	st1.AppendCallTranscript(rec.ID, model.CallTranscriptSegment{
		Speaker:    "remote",
		Original:   "Press 2 for support.",
		Translated: "按 2 转人工客服。",
	})

	bkp := st1.ExportBackup(true)
	if bkp.Data.CallTranslation.GeminiAPIKey != "AIza-backup-key" {
		t.Fatalf("ExportBackup missing CallTranslation config: %+v", bkp.Data.CallTranslation)
	}

	db2 := filepath.Join(t.TempDir(), "dst.db")
	st2, err := NewSQLiteStore(db2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	if _, err := st2.ImportBackup(bkp, "full"); err != nil {
		t.Fatalf("ImportBackup failed: %v", err)
	}
	restored := st2.CallTranslationConfig()
	if !restored.Enabled || restored.Provider != "gemini" || restored.GeminiAPIKey != "AIza-backup-key" {
		t.Fatalf("ImportBackup did not restore CallTranslation config: %+v", restored)
	}
	calls := st2.CallRecords("")
	if len(calls) != 1 || len(calls[0].Transcript) != 1 || calls[0].Transcript[0].Translated != "按 2 转人工客服。" {
		t.Fatalf("ImportBackup did not restore CallRecord transcript: %+v", calls)
	}
}

func TestResolveCallTranslationConfigDoesNotLeakKeysAcrossHosts(t *testing.T) {
	existing := model.CallTranslationConfig{
		Enabled:       true,
		Provider:      "openai",
		OpenAIBaseURL: "https://api.groq.com/openai/v1",
		OpenAIAPIKey:  "gsk-groq-secret",
		ChatBaseURL:   "https://api.deepseek.com/v1",
		ChatAPIKey:    "sk-deepseek-secret",
		GeminiBaseURL: "https://generativelanguage.googleapis.com",
		GeminiAPIKey:  "AIza-google-secret",
	}

	// Switching OpenAI host (e.g. Groq -> SiliconFlow) with blank key must NOT carry over Groq key
	switchedHost := ResolveCallTranslationConfig(model.CallTranslationConfig{
		Enabled:       true,
		Provider:      "openai",
		OpenAIBaseURL: "https://api.siliconflow.cn/v1",
		OpenAIAPIKey:  "",
		ChatBaseURL:   "https://other-chat.example.com/v1",
		ChatAPIKey:    "***",
		GeminiBaseURL: "https://gemini-proxy.example.com",
		GeminiAPIKey:  "",
	}, existing)
	if switchedHost.OpenAIAPIKey != "" || switchedHost.ChatAPIKey != "" || switchedHost.GeminiAPIKey != "" {
		t.Fatalf("secrets leaked across different hosts: %+v", switchedHost)
	}

	// Keeping the same host with blank/masked keys preserves stored secrets
	sameHost := ResolveCallTranslationConfig(model.CallTranslationConfig{
		Enabled:       true,
		Provider:      "openai",
		OpenAIBaseURL: "https://api.groq.com/openai/v1",
		ChatBaseURL:   "https://api.deepseek.com/v1",
		GeminiBaseURL: "https://generativelanguage.googleapis.com",
	}, existing)
	if sameHost.OpenAIAPIKey != "gsk-groq-secret" || sameHost.ChatAPIKey != "sk-deepseek-secret" || sameHost.GeminiAPIKey != "AIza-google-secret" {
		t.Fatalf("same-host secrets should be preserved: %+v", sameHost)
	}
}

func TestSaveCallRecordAt300SegmentCapAndCloneIsolation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "smshub-call-cap.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	base := st.SaveCallRecord(model.CallRecord{
		ID:           "call-cap-1",
		DeviceID:     "dev-1",
		DeviceName:   "2degrees",
		Channel:      "vowifi",
		Direction:    "outgoing",
		RemoteNumber: "+64800022022",
		State:        "active",
		StartedAt:    time.Now(),
	})

	var staleAt300 model.CallRecord
	for i := 1; i <= 301; i++ {
		rec, ok := st.AppendCallTranscript(base.ID, model.CallTranscriptSegment{
			Speaker:    "remote",
			Original:   "line",
			Translated: "译文",
		})
		if !ok {
			t.Fatalf("AppendCallTranscript failed at %d", i)
		}
		if i == 300 {
			staleAt300 = rec
		}
	}
	latestBefore := st.CallRecords("")[0].Transcript[299].ID

	// Save stale 300-segment snapshot: must NOT roll back segment #301
	staleAt300.Muted = true
	afterSave := st.SaveCallRecord(staleAt300)
	if len(afterSave.Transcript) != 300 || afterSave.Transcript[299].ID != latestBefore {
		t.Fatalf("stale 300-segment SaveCallRecord overwrote newest transcript: got %q want %q", afterSave.Transcript[299].ID, latestBefore)
	}

	// Mutating returned slice must not mutate store internal slice
	afterSave.Transcript[0].Original = "MUTATED"
	reRead := st.CallRecords("")[0]
	if reRead.Transcript[0].Original == "MUTATED" {
		t.Fatalf("mutating returned CallRecord.Transcript mutated internal store slice")
	}
}
