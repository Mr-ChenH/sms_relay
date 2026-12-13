package modem

import (
	"errors"

	"sms-forwarding/server/api/internal/model"
)

// BuildModemCapabilities constructs the runtime capability snapshot exposed to the API & Web UI.
// Hardware/driver knowledge, runtime AT probe results (SMS/SIM APDU/eSIM), and tri-state unknowns
// are kept distinct instead of unconditionally marking unverified features as supported.
func BuildModemCapabilities(
	driver ModemDriver,
	modelName string,
	directUSB bool,
	smsSendReady bool,
	smsRecvReady bool,
	smsStorage string,
	smsReadyNote string,
	simAPDUState model.CapabilityState,
	esimState model.CapabilityState,
) model.ModemCapabilities {
	if driver == nil {
		driver = SelectDriver(modelName)
	}
	transport := "esp32_bridge"
	if directUSB {
		transport = "direct_usb"
	}
	if simAPDUState == "" {
		simAPDUState = model.CapabilityUnknown
	}
	if esimState == "" {
		esimState = model.CapabilityUnknown
	}
	voiceState := driver.CellularVoiceState(modelName)
	ussdState := driver.USSDState()
	pingState := driver.DataPingState()
	// VoWiFi depends on SIM EAP-AKA APDU access AND carrier/IMS eligibility:
	// hardware-unsupported if SIM APDU probe failed, otherwise unknown until carrier/VoWiFi status confirms.
	vowifiState := model.CapabilityUnknown
	if simAPDUState == model.CapabilityUnsupported {
		vowifiState = model.CapabilityUnsupported
	}
	return model.ModemCapabilities{
		Transport:          transport,
		Driver:             driver.Name(),
		HardwarePower:      !directUSB,
		HardwareReset:      !directUSB,
		SoftReset:          len(driver.SoftResetCommands()) > 0,
		SMSReceive:         smsRecvReady,
		SMSSend:            smsSendReady,
		SMSStorage:         smsStorage,
		SMSReadyNote:       smsReadyNote,
		CellularVoice:      voiceState == model.CapabilitySupported,
		CellularVoiceState: voiceState,
		USSD:               ussdState == model.CapabilitySupported,
		USSDState:          ussdState,
		DataPing:           pingState == model.CapabilitySupported,
		DataPingState:      pingState,
		SIMAPDU:            simAPDUState == model.CapabilitySupported,
		SIMAPDUState:       simAPDUState,
		ESIM:               esimState == model.CapabilitySupported,
		ESIMState:          esimState,
		VoWiFi:             simAPDUState == model.CapabilitySupported,
		VoWiFiState:        vowifiState,
	}
}

type smsSubmitOutcome int

const (
	smsOutcomeNotSubmitted smsSubmitOutcome = iota
	smsOutcomeExplicitlyRejected
	smsOutcomeSubmitted
	smsOutcomePartialSubmitted
	smsOutcomeAmbiguousTimeout
	smsOutcomeTransportDisconnected
)

type smsSendError struct {
	outcome smsSubmitOutcome
	err     error
}

func (e *smsSendError) Error() string {
	return e.err.Error()
}

func (e *smsSendError) Unwrap() error {
	return e.err
}

func (e *smsSendError) AllowSMSChannelFallback() bool {
	return e.outcome == smsOutcomeNotSubmitted || e.outcome == smsOutcomeExplicitlyRejected
}

func (e *smsSendError) IsSMSOutcomeUnconfirmed() bool {
	return e.outcome == smsOutcomePartialSubmitted ||
		e.outcome == smsOutcomeAmbiguousTimeout ||
		e.outcome == smsOutcomeTransportDisconnected
}

// allowSMSChannelFallback returns true ONLY when the failed send attempt is proven
// not to have been submitted (or was explicitly rejected by SMSC before any segment succeeded).
// Unknown outcomes (CMS 332 timeout, partial multipart submission, serial disconnect) fail closed
// to prevent duplicate SMS delivery / double billing.
func allowSMSChannelFallback(err error) bool {
	if err == nil {
		return false
	}
	var checker interface {
		AllowSMSChannelFallback() bool
	}
	if errors.As(err, &checker) {
		return checker.AllowSMSChannelFallback()
	}
	return false
}

// isUnconfirmedSMSError returns true when an SMS send attempt may already have been
// transmitted to the carrier but confirmation was lost, timed out, or partially submitted.
func isUnconfirmedSMSError(err error) bool {
	if err == nil {
		return false
	}
	var checker interface {
		IsSMSOutcomeUnconfirmed() bool
	}
	if errors.As(err, &checker) {
		return checker.IsSMSOutcomeUnconfirmed()
	}
	return false
}
