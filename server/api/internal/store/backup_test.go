package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func TestExportAndFullImportBackupPreservesSecretsAndPersistsToSQLite(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "src.db")
	src, err := NewSQLiteStore(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	dev, err := src.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "c3-test-slot1", Name: "槽1主卡"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := src.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID:          dev.DeviceID,
		TerminalMessageID: "m-1",
		Sender:            "10086",
		Body:              "您的验证码是 889900",
		Timestamp:         time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	svc, err := src.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type:    "hermes",
		Name:    "Hermes 主机",
		BaseURL: "http://hermes.local:8644",
		Config:  map[string]string{"secret": "super-secret-key-123"},
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt, err := src.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID,
		Name:      "QQBot 通知",
		Config:    map[string]string{"route": "smshub"},
		Enabled:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.CreateRoutingRule(model.CreateRoutingRuleRequest{
		Name:      "全部转发",
		TargetIDs: []string{tgt.ID},
		Enabled:   true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.UpdateMCPSettings(model.UpdateMCPSettingsRequest{
		Enabled:    true,
		AllowWrite: true,
		Token:      "smshub_mcp_fixed_token_xyz",
	}); err != nil {
		t.Fatal(err)
	}

	bundle := src.ExportBackup(true)
	if bundle.Format != BackupFormatName || bundle.Version != BackupFormatVersion {
		t.Fatalf("unexpected bundle header: %+v", bundle)
	}
	if len(bundle.Data.SMS) != 1 || len(bundle.Data.AppriseServices) != 1 {
		t.Fatalf("unexpected bundle data counts: sms=%d services=%d", len(bundle.Data.SMS), len(bundle.Data.AppriseServices))
	}

	// Restore into a fresh destination SQLite store
	dstPath := filepath.Join(t.TempDir(), "dst.db")
	dst, err := NewSQLiteStore(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := dst.ImportBackup(bundle, "full")
	if err != nil {
		t.Fatal(err)
	}
	if summary.SMS != 1 || summary.Devices != 1 || summary.NotifyServices != 1 || !summary.MCPEnabled {
		t.Fatalf("unexpected restored summary: %+v", summary)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open destination SQLite from disk to prove full persistence
	reopened, err := NewSQLiteStore(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	devs := reopened.Devices()
	if len(devs) != 1 || devs[0].Name != "槽1主卡" || devs[0].Status != "offline" {
		t.Fatalf("reopened devices = %+v, want offline restored device", devs)
	}
	svcs := reopened.AppriseServices()
	if len(svcs) != 1 || svcs[0].Config["secret"] != "super-secret-key-123" {
		t.Fatalf("reopened services = %+v, secret not preserved", svcs)
	}
	mcp := reopened.MCPSettings()
	if !mcp.Enabled || !mcp.AllowWrite || mcp.Token != "smshub_mcp_fixed_token_xyz" {
		t.Fatalf("reopened MCP settings = %+v", mcp)
	}
	smsList := reopened.SMS("", 1, 10)
	if smsList.Total != 1 || smsList.Items[0].Sender != "10086" {
		t.Fatalf("reopened SMS = %+v", smsList)
	}
}

func TestImportBackupConfigOnlyPreservesDestinationSMS(t *testing.T) {
	src := newEsimTaskTestStore(t)
	if _, err := src.UpdateMCPSettings(model.UpdateMCPSettingsRequest{
		Enabled:    true,
		AllowWrite: false,
		Token:      "smshub_mcp_cfg_only",
	}); err != nil {
		t.Fatal(err)
	}
	bundle := src.ExportBackup(false)

	dst := newEsimTaskTestStore(t)
	dev, _ := dst.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "dst-dev", Name: "新机设备"})
	_, _, _ = dst.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID:          dev.DeviceID,
		TerminalMessageID: "dst-m1",
		Sender:            "95588",
		Body:              "保留这条本地短信",
		Timestamp:         time.Now(),
	})

	if _, err := dst.ImportBackup(bundle, "config_only"); err != nil {
		t.Fatal(err)
	}
	if dst.SMS("", 1, 10).Total != 1 {
		t.Fatalf("config_only import overwrote destination SMS")
	}
	if dst.MCPSettings().Token != "smshub_mcp_cfg_only" {
		t.Fatalf("config_only import failed to restore MCP settings")
	}
}

func TestSnapshotSQLiteFileCreatesStandaloneValidDatabase(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "live.db")
	src, err := NewSQLiteStore(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	_, err = src.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type:    "hermes",
		Name:    "Hermes Snap",
		BaseURL: "http://hermes.local:8644",
		Config:  map[string]string{"secret": "snap-secret"},
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	snapPath := filepath.Join(t.TempDir(), "snapshot.db")
	if err := src.SnapshotSQLiteFile(context.Background(), snapPath); err != nil {
		t.Fatal(err)
	}

	snapStore, err := NewSQLiteStore(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	defer snapStore.Close()

	svcs := snapStore.AppriseServices()
	if len(svcs) != 1 || svcs[0].Name != "Hermes Snap" || svcs[0].Config["secret"] != "snap-secret" {
		t.Fatalf("snapshot services = %+v", svcs)
	}
}
