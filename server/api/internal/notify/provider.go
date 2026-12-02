package notify

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// FieldSpec describes one provider-specific configuration field used for both
// backend secret redaction/validation and schema-driven frontend form rendering.
type FieldSpec struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Type        string `json:"type"` // "text" | "password" | "url"
	Required    bool   `json:"required"`
	Default     string `json:"default,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	Help        string `json:"help,omitempty"`
}

// ProviderSpec advertises a notification provider's metadata and form schema.
type ProviderSpec struct {
	Type           string      `json:"type"`
	Name           string      `json:"name"`
	Description    string      `json:"description"`
	DefaultBaseURL string      `json:"defaultBaseUrl,omitempty"`
	BaseURLLabel   string      `json:"baseUrlLabel"`
	BaseURLHelp    string      `json:"baseUrlHelp,omitempty"`
	ServiceFields  []FieldSpec `json:"serviceFields"`
	TargetFields   []FieldSpec `json:"targetFields"`
}

// SMSContext carries structured SMS metadata for providers that consume JSON payloads.
type SMSContext struct {
	ID         string `json:"id,omitempty"`
	DeviceID   string `json:"device_id,omitempty"`
	DeviceName string `json:"device_name,omitempty"`
	Sender     string `json:"sender,omitempty"`
	Recipient  string `json:"recipient,omitempty"`
	Body       string `json:"body,omitempty"`
	Tag        string `json:"tag,omitempty"`
	Timestamp  string `json:"timestamp,omitempty"`
}

// Message is the provider-agnostic notification payload passed to any Provider.
type Message struct {
	Event     string      `json:"event,omitempty"`
	RequestID string      `json:"requestId,omitempty"`
	Title     string      `json:"title,omitempty"`
	Body      string      `json:"body"`
	Tags      []string    `json:"tags,omitempty"`
	Type      string      `json:"type,omitempty"`
	SMS       *SMSContext `json:"sms,omitempty"`
}

// Result reports the outcome of a health check or notification delivery attempt.
type Result struct {
	OK         bool   `json:"ok"`
	StatusCode int    `json:"statusCode"`
	Message    string `json:"message"`
}

// Provider is the pluggable interface implemented by every notification channel.
// Adding a new notification provider (e.g. generic Webhook, Bark, Telegram, DingTalk,
// Feishu, SMTP) only requires implementing this interface in a new provider_<name>.go
// file and registering it in NewClient().
type Provider interface {
	Spec() ProviderSpec
	ValidateService(baseURL string, config map[string]string) error
	ValidateTarget(config map[string]string) error
	FormatTargetSummary(serviceName string, targetConfig map[string]string) string
	Check(ctx context.Context, httpClient *http.Client, baseURL string, config map[string]string) Result
	Send(ctx context.Context, httpClient *http.Client, baseURL string, timeout time.Duration, serviceConfig, targetConfig map[string]string, msg Message) Result
}

// SecretKeys returns field keys marked as type="password" for automatic redaction.
func SecretKeys(fields []FieldSpec) []string {
	keys := make([]string, 0, len(fields))
	for _, field := range fields {
		if strings.EqualFold(field.Type, "password") && strings.TrimSpace(field.Key) != "" {
			keys = append(keys, field.Key)
		}
	}
	return keys
}
