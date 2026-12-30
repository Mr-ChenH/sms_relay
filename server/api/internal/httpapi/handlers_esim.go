package httpapi

import (
	"net/http"
	"runtime"
	"strings"

	"sms-forwarding/server/api/internal/model"
)

func (s *Server) esimCapabilities(w http.ResponseWriter, _ *http.Request) {
	supported := false
	reason := "LPA runner is not configured"
	if s.lpaRunner != nil {
		if err := s.lpaRunner.Available(); err != nil {
			reason = err.Error()
		} else {
			supported = true
			reason = ""
		}
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]interface{}{
		"profileDownload": supported,
		"platform":        runtime.GOOS,
		"reason":          reason,
	}})
}

func (s *Server) esimProfiles(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.EsimProfiles()})
}

func (s *Server) updateEsimProfile(w http.ResponseWriter, r *http.Request) {
	var req model.UpdateEsimProfileRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	profile, err := s.store.UpdateEsimProfile(strings.TrimSpace(r.PathValue("id")), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if req.CellularAnchor != nil {
		if hook, ok := s.vowifi.(interface{ ClearManualAnchorOverride(deviceID string) }); ok {
			hook.ClearManualAnchorOverride(profile.DeviceID)
		}
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: profile})
}

func (s *Server) deleteEsimProfile(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteEsimProfile(strings.TrimSpace(r.PathValue("id"))); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}

func (s *Server) esimTasks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.EsimTasks()})
}

func (s *Server) createEsimTask(w http.ResponseWriter, r *http.Request) {
	var req model.CreateEsimTaskRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if s.lpaRunner == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "LPA runner is not configured"})
		return
	}
	if err := s.lpaRunner.Available(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	task, err := s.store.CreateEsimTask(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	device, ok := s.store.FindDevice(task.DeviceID)
	if !ok || strings.TrimSpace(device.DeviceID) == "" {
		_ = s.store.UpdateEsimTask(task.ID, "failed", "无法解析终端插槽 ID", 0)
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "terminal slot ID is unavailable"})
		return
	}
	if err := s.lpaRunner.Start(task.ID, device.DeviceID, strings.TrimSpace(req.ActivationCode), strings.TrimSpace(req.ConfirmationCode)); err != nil {
		_ = s.store.UpdateEsimTask(task.ID, "failed", "无法启动 LPA："+err.Error(), 0)
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: task})
}

func (s *Server) esimSubscriptions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.EsimSubscriptions()})
}

func (s *Server) createEsimSubscription(w http.ResponseWriter, r *http.Request) {
	var req model.CreateEsimSubscriptionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	sub, err := s.store.CreateEsimSubscription(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: sub})
}

func (s *Server) updateEsimSubscription(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req model.UpdateEsimSubscriptionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	sub, err := s.store.UpdateEsimSubscription(id, req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: sub})
}

func (s *Server) deleteEsimSubscription(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteEsimSubscription(strings.TrimSpace(r.PathValue("id"))); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}
