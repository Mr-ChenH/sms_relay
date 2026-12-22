package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/store"
)

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	serverTime, tzName, utcOffset := model.CurrentClockInfo(time.Now())
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data: map[string]string{
			"status":     "ok",
			"serverTime": serverTime,
			"timezone":   tzName,
			"utcOffset":  utcOffset,
		},
	})
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	deviceID := strings.TrimSpace(r.URL.Query().Get("deviceId"))
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.DashboardForDevice(deviceID)})
}

func (s *Server) publicConfig(w http.ResponseWriter, r *http.Request) {
	baseURL := s.publicBaseURL
	if baseURL == "" {
		baseURL = s.inferredBaseURL(r)
	}
	serverTime, tzName, utcOffset := model.CurrentClockInfo(time.Now())
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{
		"apiBaseUrl":  baseURL,
		"serialPorts": s.serialPortsSpec,
		"serverTime":  serverTime,
		"timezone":    tzName,
		"utcOffset":   utcOffset,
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

func (s *Server) powerBridgeSlot(w http.ResponseWriter, r *http.Request) {
	if s.bridges == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "USB 桥接管理器未启用"})
		return
	}
	bridgeID := strings.TrimSpace(r.PathValue("bridgeId"))
	slotNum, err := strconv.Atoi(strings.TrimSpace(r.PathValue("slot")))
	if bridgeID == "" || err != nil || slotNum <= 0 {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: "无效的 bridgeId 或槽位编号"})
		return
	}
	var req struct {
		PowerOn *bool  `json:"powerOn"`
		Action  string `json:"action"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	var powerOn bool
	switch {
	case req.PowerOn != nil:
		powerOn = *req.PowerOn
	case strings.EqualFold(strings.TrimSpace(req.Action), "on") || strings.EqualFold(strings.TrimSpace(req.Action), "poweron"):
		powerOn = true
	case strings.EqualFold(strings.TrimSpace(req.Action), "off") || strings.EqualFold(strings.TrimSpace(req.Action), "poweroff"):
		powerOn = false
	default:
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: "请指定 powerOn (true/false) 或 action (on/off)"})
		return
	}

	slotStatus, err := s.bridges.PowerSlot(r.Context(), bridgeID, slotNum, powerOn)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrValidation) {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusBadGateway, model.APIResponse{
			Success: false,
			Error:   err.Error(),
			Data:    map[string]interface{}{"slot": slotStatus, "bridges": s.bridges.Bridges()},
		})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data: map[string]interface{}{
			"slot":    slotStatus,
			"bridges": s.bridges.Bridges(),
		},
	})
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
		cmdType := strings.TrimSpace(req.Type)
		if errors.Is(err, store.ErrNotFound) && s.bridges != nil && (cmdType == "modem_poweron" || cmdType == "modem_poweroff") {
			if bridgeID, slotNum, ok := s.bridges.FindBridgeSlotByDeviceID(req.DeviceID); ok {
				powerOn := cmdType == "modem_poweron"
				slotStatus, pwrErr := s.bridges.PowerSlot(r.Context(), bridgeID, slotNum, powerOn)
				if pwrErr != nil {
					recorded, recErr := s.store.RecordBridgePowerCommand(slotStatus.DeviceID, cmdType, req.Payload, "failed", pwrErr.Error())
					if recErr != nil {
						writeJSON(w, http.StatusBadGateway, model.APIResponse{
							Success: false,
							Error:   fmt.Sprintf("%s（且操作记录保存失败: %v）", pwrErr.Error(), recErr),
						})
						return
					}
					writeJSON(w, http.StatusBadGateway, model.APIResponse{Success: false, Error: pwrErr.Error(), Data: recorded})
					return
				}
				resultMsg := "槽位已重新上电并恢复在线"
				actionLabel := "已开机"
				if !powerOn {
					resultMsg = "槽位已手动关机断电 (EN=LOW, TX=LOW)"
					actionLabel = "已关机"
				}
				recorded, recErr := s.store.RecordBridgePowerCommand(slotStatus.DeviceID, cmdType, req.Payload, "succeeded", resultMsg)
				if recErr != nil {
					writeJSON(w, http.StatusInternalServerError, model.APIResponse{
						Success: false,
						Error:   fmt.Sprintf("%s (%s)，操作记录保存失败: %v", actionLabel, slotStatus.DeviceID, recErr),
					})
					return
				}
				writeJSON(w, http.StatusCreated, model.APIResponse{
					Success: true,
					Data:    recorded,
				})
				return
			}
		}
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
