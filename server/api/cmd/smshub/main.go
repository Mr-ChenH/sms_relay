package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"sms-forwarding/server/api/internal/httpapi"
	"sms-forwarding/server/api/internal/lpa"
	"sms-forwarding/server/api/internal/mcpserver"
	"sms-forwarding/server/api/internal/modem"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
	"sms-forwarding/server/api/internal/vowifi"
)

func runHealthcheck(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = "8080"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/api/health")
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return 0
	}
	return 1
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe local /api/health endpoint and exit")
	flag.Parse()

	bindCfg := httpapi.ResolveBindConfig()
	addr := bindCfg.ListenAddr
	if *healthcheck {
		os.Exit(runHealthcheck(addr))
	}

	timezone, err := configureTimezone()
	if err != nil {
		log.Fatal(err)
	}
	_, offset := time.Now().Zone()
	log.Printf("server timezone=%s offset=%+03d:%02d", timezone, offset/3600, abs(offset%3600)/60)

	dbPath := os.Getenv("SMS_HUB_DB_PATH")
	if dbPath == "" {
		wd, err := os.Getwd()
		if err != nil {
			log.Fatal(err)
		}
		if filepath.Base(wd) == "api" {
			dbPath = filepath.Join("..", "data", "smshub.db")
		} else {
			dbPath = filepath.Join("data", "smshub.db")
		}
	}

	serialPorts := strings.TrimSpace(os.Getenv("SMS_HUB_SERIAL_PORTS"))
	if serialPorts == "" {
		serialPorts = "auto"
	}

	s, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			log.Printf("sqlite close warning: %v", closeErr)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	modemMgr := modem.NewManager(s, modem.Config{SerialPorts: serialPorts})
	s.SetCommandCreatedHook(modemMgr.DispatchCommand)
	lpaRunner := lpa.NewRunner(modemMgr, s)
	vowifiMgr := vowifi.NewManager(s, modemMgr)

	// Initialize HTTP API and register SMS/event notification hooks BEFORE starting modem/VoWiFi loops
	// so inbound SMS arriving during startup never miss immediate dispatch wakeup.
	notifier := notify.NewClient()
	api := httpapi.New(s, notifier, lpaRunner)
	defer api.Close()
	api.SetBridgeController(modemMgr)
	api.SetVoWiFiController(vowifiMgr)

	modemMgr.Start(ctx)
	vowifiMgr.Start(ctx)

	s.EnsureMCPDefaults(os.Getenv("SMS_HUB_MCP_TOKEN"), os.Getenv("SMS_HUB_MCP_ALLOW_WRITE") == "true")
	mcpAPI := mcpserver.New(s, mcpserver.Config{
		ConfigProvider: func() mcpserver.Config {
			cfg := s.MCPSettings()
			if !cfg.Enabled {
				return mcpserver.Config{}
			}
			return mcpserver.Config{
				Token:      cfg.Token,
				AllowWrite: cfg.AllowWrite,
			}
		},
		USSD: vowifiMgr,
	})
	rootMux := http.NewServeMux()
	rootMux.Handle("/mcp", mcpAPI.Handler())
	rootMux.Handle("/", api.Handler())
	rootHandler := http.Handler(rootMux)
	if cfg := s.MCPSettings(); cfg.Enabled && cfg.Token != "" {
		log.Printf("MCP enabled at /mcp (write=%t)", cfg.AllowWrite)
	}

	go runSubscriptionReminders(ctx, s, notifier)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           rootHandler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("sms hub api listening on %s, db=%s, serial_ports=%s", addr, dbPath, serialPorts)
		if serveErr := httpSrv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			log.Printf("http server error: %v", serveErr)
			stop()
		}
	case <-ctx.Done():
		log.Printf("shutdown signal received, stopping HTTP, VoWiFi, and USB bridges gracefully...")
		api.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		_ = httpSrv.Shutdown(shutdownCtx)
		cancel()
		// Allow modemMgr and vowifiMgr background loops (already canceled via ctx) to finish closing ports/tunnels
		time.Sleep(250 * time.Millisecond)
	}
}

func abs(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func runSubscriptionReminders(ctx context.Context, s *store.Store, notifier *notify.Client) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	check := func() {
		handledRuns := make(map[string]struct{})
		for _, sub := range s.ClaimDueEsimSubscriptions(time.Now()) {
			if sub.Type == "sms_keepalive" || sub.Type == "data_keepalive" {
				run, err := s.StartKeepaliveRun(sub)
				if err != nil {
					_, _ = notifySubscription(ctx, s, notifier, sub.TargetIDs, "eSIM 保活失败", fmt.Sprintf("%s / %s 无法启动保活任务：%v", sub.DeviceName, sub.ProfileName, err))
					s.CompleteEsimSubscriptionReminder(sub.ID, false)
					continue
				}
				if run.Stage == "failed" {
					handledRuns[run.ID] = struct{}{}
					notified, attempted := notifySubscription(ctx, s, notifier, run.TargetIDs, "eSIM 保活失败", fmt.Sprintf("%s / %s：%s", sub.DeviceName, sub.ProfileName, run.Error))
					if notified || attempted == 0 {
						s.MarkKeepaliveRunNotified(run.ID)
					} else {
						s.RecordKeepaliveNotificationAttempt(run.ID, false)
					}
					s.CompleteEsimSubscriptionReminder(sub.ID, false)
				}
				continue
			}
			body := fmt.Sprintf("%s / %s 到达充值提醒时间。%s", sub.DeviceName, sub.ProfileName, sub.RechargeAmount)
			notified, _ := notifySubscription(ctx, s, notifier, sub.TargetIDs, "eSIM 订阅提醒", body)
			s.CompleteEsimSubscriptionReminder(sub.ID, notified)
		}

		for _, run := range s.AdvanceKeepaliveRuns() {
			if _, seen := handledRuns[run.ID]; seen {
				continue
			}
			success := run.Stage == "completed"
			title := "eSIM 保活完成"
			var body string
			if run.KeepaliveType == "data_keepalive" {
				if run.OriginalICCID == run.TargetICCID {
					body = fmt.Sprintf("已通过当前 Profile 完成蜂窝流量 Ping 保活。结果：%s", run.SMSResult)
				} else {
					body = fmt.Sprintf("已完成蜂窝流量 Ping 保活，并自动切回原 Profile %s。结果：%s", run.OriginalICCID, run.SMSResult)
				}
			} else {
				if run.VoWiFiShortcut {
					body = fmt.Sprintf("保活短信已通过常驻 VoWiFi 免切卡发送到 %s。结果：%s", run.Phone, run.SMSResult)
				} else if run.OriginalICCID == run.TargetICCID {
					body = fmt.Sprintf("保活短信已通过当前 Profile 发送到 %s。结果：%s", run.Phone, run.SMSResult)
				} else {
					body = fmt.Sprintf("保活短信已发送到 %s，并已恢复原 Profile %s。结果：%s", run.Phone, run.OriginalICCID, run.SMSResult)
				}
			}
			if !success {
				title = "eSIM 保活失败"
				body = run.Error
			}
			notified, attempted := notifySubscription(ctx, s, notifier, run.TargetIDs, title, body)
			if notified || attempted == 0 {
				s.MarkKeepaliveRunNotified(run.ID)
			} else {
				s.RecordKeepaliveNotificationAttempt(run.ID, false)
			}
			s.CompleteEsimSubscriptionReminder(run.SubscriptionID, success && (notified || attempted == 0))
		}
	}
	// Allow USB bridges and Resident VoWiFi tunnels to finish initial cold-boot registration
	// before evaluating due keepalives so VoWiFi-backed lines run zero-switch over IMS.
	select {
	case <-ctx.Done():
		return
	case <-time.After(25 * time.Second):
	}
	check()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

func notifySubscription(ctx context.Context, s *store.Store, notifier *notify.Client, targetIDs []string, title, body string) (notified bool, attempted int) {
	for _, target := range s.SubscriptionAppriseTargets(targetIDs) {
		service, ok := s.FindAppriseService(target.ServiceID)
		if !ok || !service.Enabled {
			continue
		}
		attempted++
		message := notify.Message{
			Event: "esim.subscription",
			Tags:  target.Tags,
			Title: title,
			Body:  body,
			Type:  "info",
		}
		timeout := time.Duration(service.NotifyTimeoutSeconds) * time.Second
		result := notifier.Send(ctx, service.Type, service.BaseURL, timeout, service.Config, target.Config, message)
		notified = notified || result.OK
		status := "failed"
		if result.OK {
			status = "success"
		}
		s.UpdateAppriseTargetStatus(target.ID, status, result.Message)
	}
	return notified, attempted
}
