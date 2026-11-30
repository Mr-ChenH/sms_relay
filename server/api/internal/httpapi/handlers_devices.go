package httpapi

import (
	"net/http"
	"strings"

	"sms-forwarding/server/api/internal/model"
)

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "ok"}})
}

func (s *Server) dashboard(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.Dashboard()})
}

func (s *Server) publicConfig(w http.ResponseWriter, r *http.Request) {
	baseURL := s.publicBaseURL
	if baseURL == "" {
		baseURL = inferredBaseURL(r)
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{
		"apiBaseUrl":  baseURL,
		"serialPorts": s.serialPortsSpec,
	}})
}

func (s *Server) listBridges(w http.ResponseWriter, _ *http.Request) {
	items := []model.BridgeStatus{}
	if s.bridges != nil {
		if list := s.bridges.Bridges(); list != nil {
			items = list
		}
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: items})
}

func (s *Server) rescanBridges(w http.ResponseWriter, r *http.Request) {
	items := []model.BridgeStatus{}
	if s.bridges != nil {
		if list := s.bridges.Rescan(r.Context()); list != nil {
			items = list
		}
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: items})
}

func (s *Server) devices(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.Devices()})
}

func (s *Server) updateDevice(w http.ResponseWriter, r *http.Request) {
	var req model.UpdateDeviceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	device, err := s.store.UpdateDevice(strings.TrimSpace(r.PathValue("id")), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: device})
}

func (s *Server) deleteDevice(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteDevice(strings.TrimSpace(r.PathValue("id"))); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}

func (s *Server) commands(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.Commands()})
}

func (s *Server) createCommand(w http.ResponseWriter, r *http.Request) {
	var req model.CreateDeviceCommandRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	cmd, err := s.store.CreateDeviceCommand(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: cmd})
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	deviceID := strings.TrimSpace(r.URL.Query().Get("deviceId"))
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.LogsByDevice(deviceID)})
}

func (s *Server) clearLogs(w http.ResponseWriter, _ *http.Request) {
	s.store.ClearLogs()
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "cleared"}})
}

func (s *Server) audit(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.Audit()})
}
