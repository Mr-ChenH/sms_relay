package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HermesPayload is the structured JSON payload posted to Hermes Agent's Webhook gateway.
type HermesPayload struct {
	Event     string      `json:"event"`
	Source    string      `json:"source"`
	RequestID string      `json:"request_id"`
	Timestamp string      `json:"timestamp"`
	Title     string      `json:"title,omitempty"`
	Body      string      `json:"body"`
	Recipient string      `json:"recipient,omitempty"`
	Tags      []string    `json:"tags,omitempty"`
	SMS       *SMSContext `json:"sms,omitempty"`
}

type HermesProvider struct{}

func NewHermesProvider() *HermesProvider {
	return &HermesProvider{}
}

func (p *HermesProvider) Spec() ProviderSpec {
	return ProviderSpec{
		Type:           "hermes",
		Name:           "Hermes Agent",
		Description:    "通过 Hermes Webhook 网关推送至 QQBot 等对话渠道，并与 MCP 反向控制协同工作",
		DefaultBaseURL: "http://192.168.1.50:8644",
		BaseURLLabel:   "Hermes Webhook 地址",
		BaseURLHelp:    "填写运行 Hermes Agent 的主机与端口（无需包含 /webhooks/... 路径）",
		ServiceFields: []FieldSpec{
			{
				Key:         "secret",
				Label:       "Webhook 密钥（Secret）",
				Type:        "password",
				Required:    false,
				Placeholder: "与 Hermes 路由密钥一致（自动附带 X-Gitlab-Token 与 HMAC-SHA256 签名）",
				Help:        "局域网跨机监听时 Hermes 要求配置密钥，保存后自动脱敏。",
			},
		},
		TargetFields: []FieldSpec{
			{
				Key:         "route",
				Label:       "Webhook 路由名（Route）",
				Type:        "text",
				Required:    true,
				Default:     "smshub",
				Placeholder: "smshub",
				Help:        "推送目标路径为 POST /webhooks/<路由名>",
			},
			{
				Key:         "recipient",
				Label:       "QQBot 目标 ID（可选）",
				Type:        "text",
				Required:    false,
				Placeholder: "留空则使用 Hermes 默认 QQBOT_HOME_CHANNEL",
			},
		},
	}
}

func (p *HermesProvider) ValidateService(baseURL string, _ map[string]string) error {
	baseURL = normalizeBaseURL(baseURL)
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		return errors.New("Hermes baseUrl must start with http:// or https://")
	}
	return nil
}

func (p *HermesProvider) ValidateTarget(config map[string]string) error {
	route := strings.Trim(strings.TrimSpace(config["route"]), "/")
	if route == "" {
		return errors.New("Hermes webhook route name is required")
	}
	return nil
}

func (p *HermesProvider) FormatTargetSummary(serviceName string, targetConfig map[string]string) string {
	route := strings.Trim(strings.TrimSpace(targetConfig["route"]), "/")
	if route == "" {
		route = "smshub"
	}
	recipient := strings.TrimSpace(targetConfig["recipient"])
	if recipient == "" {
		recipient = "默认通道"
	}
	return fmt.Sprintf("%s / POST /webhooks/%s · 目标: %s", serviceName, route, recipient)
}

func (p *HermesProvider) Check(ctx context.Context, httpClient *http.Client, baseURL string, _ map[string]string) Result {
	baseURL = normalizeBaseURL(baseURL)
	reqCtx, cancel := context.WithTimeout(ctx, defaultCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/health", nil)
	if err != nil {
		return Result{OK: false, Message: err.Error()}
	}
	req.Header.Set("Accept", "application/json")
	res, err := httpClient.Do(req)
	if err != nil {
		return Result{OK: false, Message: err.Error()}
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return Result{OK: true, StatusCode: res.StatusCode, Message: "Hermes Webhook 网关在线"}
	}
	return Result{OK: false, StatusCode: res.StatusCode, Message: fmt.Sprintf("Hermes health returned HTTP %d", res.StatusCode)}
}

func (p *HermesProvider) Send(ctx context.Context, httpClient *http.Client, baseURL string, timeout time.Duration, serviceConfig, targetConfig map[string]string, msg Message) Result {
	baseURL = normalizeBaseURL(baseURL)
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	route := strings.Trim(strings.TrimSpace(targetConfig["route"]), "/")
	if route == "" {
		return Result{OK: false, Message: "Hermes webhook route name is required"}
	}
	if strings.TrimSpace(msg.Body) == "" {
		return Result{OK: false, Message: "notification body is required"}
	}

	eventName := strings.TrimSpace(msg.Event)
	if eventName == "" {
		if msg.SMS != nil {
			eventName = "sms.received"
		} else {
			eventName = "notification"
		}
	}
	requestID := strings.TrimSpace(msg.RequestID)
	if requestID == "" {
		requestID = fmt.Sprintf("smshub-%d", time.Now().UnixNano())
	}

	payload, err := json.Marshal(HermesPayload{
		Event:     eventName,
		Source:    "sms-hub",
		RequestID: requestID,
		Timestamp: time.Now().Format(time.RFC3339),
		Title:     msg.Title,
		Body:      msg.Body,
		Recipient: strings.TrimSpace(targetConfig["recipient"]),
		Tags:      msg.Tags,
		SMS:       msg.SMS,
	})
	if err != nil {
		return Result{OK: false, Message: err.Error()}
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint := baseURL + "/webhooks/" + url.PathEscape(route)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return Result{OK: false, Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Webhook-Event", eventName)
	req.Header.Set("X-Request-ID", requestID)
	req.Header.Set("X-GitHub-Delivery", requestID)
	if secret := strings.TrimSpace(serviceConfig["secret"]); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(payload)
		signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		req.Header.Set("X-Hub-Signature-256", signature)
		req.Header.Set("X-Webhook-Signature", signature)
		req.Header.Set("X-Gitlab-Token", secret)
	}

	res, err := httpClient.Do(req)
	if err != nil {
		return Result{OK: false, Message: err.Error()}
	}
	defer res.Body.Close()

	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return Result{OK: true, StatusCode: res.StatusCode, Message: "sent"}
	}
	detailBytes, _ := io.ReadAll(io.LimitReader(res.Body, 256))
	detail := strings.TrimSpace(string(detailBytes))
	if detail != "" {
		return Result{OK: false, StatusCode: res.StatusCode, Message: fmt.Sprintf("Hermes returned HTTP %d: %s", res.StatusCode, detail)}
	}
	return Result{OK: false, StatusCode: res.StatusCode, Message: fmt.Sprintf("Hermes returned HTTP %d", res.StatusCode)}
}
