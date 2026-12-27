package modem

import (
	"strings"

	"sms-forwarding/server/api/internal/model"
)

// ModemDriver encapsulates model-specific AT command dialects and hardware capabilities
// so SlotSession does not accumulate ad-hoc model string checks across every feature.
type ModemDriver interface {
	Name() string
	ICCIDCommands() []string
	SoftResetCommands() []string
	SupportsDataPing() bool
	DataPingState() model.CapabilityState
	SupportsCellularVoice(modelName string) bool
	CellularVoiceState(modelName string) model.CapabilityState
	USSDState() model.CapabilityState
	BlockedATCommandReason(upperCompactCmd, modelName string) string
}

// SelectDriver resolves the best-matching driver for a detected ATI / AT+CGMM modem model.
func SelectDriver(modelName string) ModemDriver {
	upper := strings.ToUpper(strings.TrimSpace(modelName))
	switch {
	case strings.Contains(upper, "ML307") || strings.Contains(upper, "ML302") || strings.Contains(upper, "ML305") || strings.Contains(upper, "CMIOT"):
		return ml307Driver{}
	case strings.Contains(upper, "CLM920") || strings.Contains(upper, "YUGA"):
		return clm920Driver{}
	case strings.Contains(upper, "QUECTEL") || strings.HasPrefix(upper, "EC20") || strings.HasPrefix(upper, "EC25") ||
		strings.HasPrefix(upper, "EG25") || strings.HasPrefix(upper, "EC200") || strings.HasPrefix(upper, "BG95") || strings.HasPrefix(upper, "BG96"):
		return quectelDriver{}
	case strings.Contains(upper, "SIMCOM") || strings.HasPrefix(upper, "SIM7") || strings.HasPrefix(upper, "A76"):
		return simcomDriver{}
	default:
		return genericDriver{}
	}
}

type ml307Driver struct{}

func (ml307Driver) Name() string { return "ml307" }

func (ml307Driver) ICCIDCommands() []string {
	return []string{"AT+MCCID", "AT+ICCID", "AT+CCID"}
}

func (ml307Driver) SoftResetCommands() []string {
	return []string{"AT+MREBOOT", "AT+CFUN=1,1"}
}

func (ml307Driver) SupportsDataPing() bool { return true }

func (ml307Driver) DataPingState() model.CapabilityState { return model.CapabilitySupported }

func (ml307Driver) CellularVoiceState(modelName string) model.CapabilityState {
	upper := strings.ToUpper(strings.TrimSpace(modelName))
	// ML307R-DL / ML307A / ML307B variants support VoLTE voice; ML307R-DC (and bare ML307R) are data-only.
	if strings.Contains(upper, "ML307R-DL") || strings.Contains(upper, "ML307A") || strings.Contains(upper, "ML307B") {
		return model.CapabilitySupported
	}
	if strings.Contains(upper, "ML307R") {
		return model.CapabilityUnsupported
	}
	return model.CapabilityUnknown
}

func (d ml307Driver) SupportsCellularVoice(modelName string) bool {
	return d.CellularVoiceState(modelName) == model.CapabilitySupported
}

func (ml307Driver) USSDState() model.CapabilityState { return model.CapabilitySupported }

func (ml307Driver) BlockedATCommandReason(upperCompactCmd, modelName string) string {
	if strings.HasPrefix(upperCompactCmd, "AT+CLAC") && strings.Contains(strings.ToUpper(modelName), "ML307") {
		return "已拦截高危指令 AT+CLAC：ML307 (ASR1602) 固件执行 AT+CLAC 会触发底层死机锁死，请直接发送具体 AT 指令"
	}
	return ""
}

type clm920Driver struct{}

func (clm920Driver) Name() string { return "clm920" }

func (clm920Driver) ICCIDCommands() []string {
	return []string{"AT+CCID", "AT+ICCID", "AT+MCCID"}
}

func (clm920Driver) SoftResetCommands() []string {
	return []string{"AT+CFUN=1,1"}
}

func (clm920Driver) SupportsDataPing() bool { return false }

func (clm920Driver) DataPingState() model.CapabilityState { return model.CapabilityUnsupported }

// CLM920 voice support varies across firmware/hardware sub-variants; keep tri-state unknown until verified.
func (clm920Driver) CellularVoiceState(_ string) model.CapabilityState {
	return model.CapabilityUnknown
}

func (clm920Driver) SupportsCellularVoice(_ string) bool { return false }

func (clm920Driver) USSDState() model.CapabilityState { return model.CapabilityUnknown }

func (clm920Driver) BlockedATCommandReason(_, _ string) string { return "" }

type quectelDriver struct{}

func (quectelDriver) Name() string { return "quectel" }

func (quectelDriver) ICCIDCommands() []string {
	return []string{"AT+QCCID", "AT+CCID", "AT+ICCID"}
}

func (quectelDriver) SoftResetCommands() []string {
	return []string{"AT+CFUN=1,1"}
}

func (quectelDriver) SupportsDataPing() bool { return false }

func (quectelDriver) DataPingState() model.CapabilityState { return model.CapabilityUnsupported }

func (quectelDriver) CellularVoiceState(modelName string) model.CapabilityState {
	upper := strings.ToUpper(strings.TrimSpace(modelName))
	if strings.Contains(upper, "EC20CEFAG") || strings.Contains(upper, "EC20CEFA") || strings.Contains(upper, "EC20CEFILG") {
		return model.CapabilitySupported
	}
	if strings.Contains(upper, "EC20CFD") || strings.Contains(upper, "EC20CEFD") ||
		strings.Contains(upper, "EC20CEHCLG-CB") || strings.Contains(upper, "EC20CEHDLG-CB") {
		return model.CapabilityUnsupported
	}
	return model.CapabilityUnknown
}

func (d quectelDriver) SupportsCellularVoice(modelName string) bool {
	return d.CellularVoiceState(modelName) == model.CapabilitySupported
}

func (quectelDriver) USSDState() model.CapabilityState { return model.CapabilityUnknown }

func (quectelDriver) BlockedATCommandReason(_, _ string) string { return "" }

type simcomDriver struct{}

func (simcomDriver) Name() string { return "simcom" }

func (simcomDriver) ICCIDCommands() []string {
	return []string{"AT+ICCID", "AT+CCID"}
}

func (simcomDriver) SoftResetCommands() []string {
	return []string{"AT+CFUN=1,1"}
}

func (simcomDriver) SupportsDataPing() bool { return false }

func (simcomDriver) DataPingState() model.CapabilityState { return model.CapabilityUnsupported }

func (simcomDriver) CellularVoiceState(_ string) model.CapabilityState {
	return model.CapabilityUnknown
}

func (simcomDriver) SupportsCellularVoice(_ string) bool { return false }

func (simcomDriver) USSDState() model.CapabilityState { return model.CapabilityUnknown }

func (simcomDriver) BlockedATCommandReason(_, _ string) string { return "" }

type genericDriver struct{}

func (genericDriver) Name() string { return "generic" }

func (genericDriver) ICCIDCommands() []string {
	return []string{"AT+CCID", "AT+ICCID", "AT+QCCID", "AT+MCCID"}
}

func (genericDriver) SoftResetCommands() []string {
	return []string{"AT+CFUN=1,1"}
}

func (genericDriver) SupportsDataPing() bool { return false }

func (genericDriver) DataPingState() model.CapabilityState { return model.CapabilityUnsupported }

// Generic driver is intentionally conservative: unverified modems are reported as unknown/false,
// while explicitly recognized data-only or VoLTE-voice models are classified accurately.
func (genericDriver) CellularVoiceState(modelName string) model.CapabilityState {
	upper := strings.ToUpper(strings.TrimSpace(modelName))
	if strings.Contains(upper, "AIR780EHV") || strings.Contains(upper, "AIR780EPV") ||
		strings.Contains(upper, "AIR780EHM") || strings.Contains(upper, "AIR724") {
		return model.CapabilitySupported
	}
	if strings.Contains(upper, "AIR780E") || strings.Contains(upper, "ME906E") || strings.Contains(upper, "LT4112") {
		return model.CapabilityUnsupported
	}
	return model.CapabilityUnknown
}

func (d genericDriver) SupportsCellularVoice(modelName string) bool {
	return d.CellularVoiceState(modelName) == model.CapabilitySupported
}

func (genericDriver) USSDState() model.CapabilityState { return model.CapabilityUnknown }

func (genericDriver) BlockedATCommandReason(_, _ string) string { return "" }
