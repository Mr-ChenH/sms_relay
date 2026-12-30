package httpapi

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
)

func (s *Server) sms(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	deviceID := strings.TrimSpace(r.URL.Query().Get("deviceId"))
	iccid := strings.TrimSpace(r.URL.Query().Get("iccid"))
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	sender := strings.TrimSpace(r.URL.Query().Get("sender"))
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.SMSFilteredWithSenderAndICCID(query, deviceID, iccid, category, sender, page, pageSize)})
}

func (s *Server) deleteSMS(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteSMS(strings.TrimSpace(r.PathValue("id"))); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}

func (s *Server) sendSMS(w http.ResponseWriter, r *http.Request) {
	var req model.SendSMSRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.DeviceID) == "" || strings.TrimSpace(req.Phone) == "" || strings.TrimSpace(req.Body) == "" {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: "deviceId, phone and body are required"})
		return
	}
	result, err := s.store.CreateSendSMSTask(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: result})
}

func (s *Server) dispatchSMS(parent context.Context, sms model.SMSMessage) {
	if parent.Err() != nil {
		return
	}
	tasks := s.store.SMSDeliveryTasks(sms.ID)
	type pendingJob struct {
		target  model.AppriseTarget
		service model.AppriseService
	}
	var jobs []pendingJob

	if len(tasks) > 0 {
		for _, task := range tasks {
			if task.Status != "pending" {
				continue
			}
			target, ok := s.store.FindAppriseTarget(task.TargetID)
			if !ok || !target.Enabled {
				if err := s.store.RecordSMSDeliveryResult(sms.ID, task.TargetID, "skipped", "通知目标已停用或删除"); err != nil {
					log.Printf("persist sms delivery skip failed sms=%s target=%s: %v", sms.ID, task.TargetID, err)
				}
				continue
			}
			service, ok := s.store.FindAppriseService(target.ServiceID)
			if !ok || !service.Enabled {
				if err := s.store.RecordSMSDeliveryResult(sms.ID, task.TargetID, "skipped", "通知服务未启用"); err != nil {
					log.Printf("persist sms delivery skip failed sms=%s target=%s: %v", sms.ID, task.TargetID, err)
				}
				continue
			}
			jobs = append(jobs, pendingJob{target: target, service: service})
		}
	} else {
		targets := s.store.RoutedAppriseTargets(sms)
		if len(targets) == 0 {
			s.store.UpdateSMSDeliveryStatus(sms.ID, "success", "已入库")
			return
		}
		for _, target := range targets {
			service, ok := s.store.FindAppriseService(target.ServiceID)
			if !ok || !service.Enabled {
				if err := s.store.RecordSMSDeliveryResult(sms.ID, target.ID, "skipped", "通知服务未启用"); err != nil {
					log.Printf("persist sms delivery skip failed sms=%s target=%s: %v", sms.ID, target.ID, err)
				}
				continue
			}
			jobs = append(jobs, pendingJob{target: target, service: service})
		}
	}

	if len(jobs) > 0 {
		select {
		case s.smsNotifySem <- struct{}{}:
			defer func() { <-s.smsNotifySem }()
		case <-parent.Done():
			return
		}

		var wg sync.WaitGroup
		for _, job := range jobs {
			wg.Add(1)
			go func(svc model.AppriseService, tgt model.AppriseTarget) {
				defer wg.Done()
				if parent.Err() != nil {
					return
				}
				title, body, _ := store.RenderAppriseMessage(tgt, sms)
				smsCtx := &notify.SMSContext{
					ID:         sms.ID,
					DeviceID:   sms.DeviceID,
					DeviceName: sms.DeviceName,
					Sender:     sms.Sender,
					Recipient:  sms.Recipient,
					Body:       sms.Body,
					Tag:        sms.Tag,
					Timestamp:  sms.Timestamp.In(time.Local).Format(time.RFC3339),
				}
				res := s.notifyTargetWithEvent(parent, svc, tgt, title, body, "sms.received", smsCtx)
				if !res.OK && parent.Err() != nil {
					// Graceful shutdown interrupted this in-flight request: keep task "pending" so next startup resumes it.
					return
				}
				status := "success"
				errMsg := ""
				if !res.OK {
					status = "failed"
					errMsg = fmt.Sprintf("%s: %s", tgt.Name, res.Message)
				}
				s.store.UpdateAppriseTargetStatus(tgt.ID, status, res.Message)
				if err := s.store.RecordSMSDeliveryResult(sms.ID, tgt.ID, status, errMsg); err != nil {
					log.Printf("persist sms delivery result failed sms=%s target=%s status=%s: %v", sms.ID, tgt.ID, status, err)
				}
			}(job.service, job.target)
		}
		wg.Wait()
	}

	// Recompute aggregate delivery outcome across all persisted tasks (preserving prior successes across restarts)
	finalTasks := s.store.SMSDeliveryTasks(sms.ID)
	attempted := 0
	succeeded := 0
	pendingCount := 0
	firstErr := ""
	for _, task := range finalTasks {
		switch task.Status {
		case "success":
			attempted++
			succeeded++
		case "failed":
			attempted++
			if firstErr == "" {
				firstErr = task.LastError
			}
		case "pending":
			attempted++
			pendingCount++
		}
	}
	if attempted == 0 {
		s.store.UpdateSMSDeliveryStatus(sms.ID, "success", "已入库（通知服务未启用）")
		return
	}
	if succeeded == attempted {
		s.store.UpdateSMSDeliveryStatus(sms.ID, "success", fmt.Sprintf("已转发 (%d/%d 通道)", succeeded, attempted))
		return
	}
	if pendingCount > 0 {
		s.store.UpdateSMSDeliveryStatus(sms.ID, "retrying", fmt.Sprintf("等待恢复继续转发 (%d/%d 成功，%d 待重试)", succeeded, attempted, pendingCount))
		return
	}
	s.store.UpdateSMSDeliveryStatus(sms.ID, "failed", fmt.Sprintf("转发异常 (%d/%d 成功) · %s", succeeded, attempted, firstErr))
}
