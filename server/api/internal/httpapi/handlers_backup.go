package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/store"
)

const maxBackupImportBytes = 32 << 20 // 32 MiB

func (s *Server) backupSummary(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data:    s.store.BackupSummary(),
	})
}

func (s *Server) exportBackupJSON(w http.ResponseWriter, r *http.Request) {
	includeLogs := !strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("includeLogs")), "false")
	bundle := s.store.ExportBackup(includeLogs)

	encoded, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, model.APIResponse{Success: false, Error: "导出备份编码失败"})
		return
	}
	filename := fmt.Sprintf("smshub-backup-%s.json", time.Now().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if strings.TrimSpace(r.URL.Query().Get("download")) != "0" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

func (s *Server) exportBackupSQLite(w http.ResponseWriter, r *http.Request) {
	tmpDir, err := os.MkdirTemp("", "smshub-sqlite-backup-*")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, model.APIResponse{Success: false, Error: "创建临时目录失败"})
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	filename := fmt.Sprintf("smshub-%s.db", time.Now().Format("20060102-150405"))
	destPath := filepath.Join(tmpDir, filename)
	if err := s.store.SnapshotSQLiteFile(r.Context(), destPath); err != nil {
		writeStoreError(w, err)
		return
	}

	file, err := os.Open(destPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, model.APIResponse{Success: false, Error: "读取数据库快照失败"})
		return
	}
	defer func() { _ = file.Close() }()

	stat, err := file.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, model.APIResponse{Success: false, Error: "读取快照元信息失败"})
		return
	}

	w.Header().Set("Content-Type", "application/x-sqlite3")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", stat.Size()))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

func (s *Server) importBackupJSON(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBackupImportBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, model.APIResponse{Success: false, Error: "备份文件过大（最大支持 32 MB）或读取失败"})
		return
	}

	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	var wrapper struct {
		Mode   string              `json:"mode"`
		Bundle *store.BackupBundle `json:"bundle"`
	}
	var bundle store.BackupBundle
	if err := json.Unmarshal(raw, &wrapper); err == nil && wrapper.Bundle != nil {
		bundle = *wrapper.Bundle
		if strings.TrimSpace(wrapper.Mode) != "" {
			mode = wrapper.Mode
		}
	} else {
		parsed, parseErr := store.ValidateBackupJSON(raw)
		if parseErr != nil {
			writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: parseErr.Error()})
			return
		}
		bundle = parsed
	}

	summary, err := s.store.ImportBackup(bundle, mode)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if restorable, ok := s.vowifi.(interface{ OnBackupRestored() }); ok {
		restorable.OnBackupRestored()
	}
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data:    summary,
	})
}
