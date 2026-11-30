package vowifi

import (
	"log"
	"sync"

	ims "github.com/damonto/ims-go"
	imsvoice "github.com/damonto/ims-go/ims/voice"
)

var (
	carrierOnce     sync.Once
	defaultCarriers *ims.CarrierProfiles
)

// PureGoVoiceCodecs offers wideband AMR-WB (16kHz), AMR-NB (8kHz), PCMU (8kHz),
// and RFC 4733 DTMF telephone-event using 100% pure-Go codecs (no CGO / WASM required).
func PureGoVoiceCodecs() []imsvoice.AudioCodecConfig {
	return []imsvoice.AudioCodecConfig{
		{Name: imsvoice.CodecAMRWB, PayloadTypes: []int{104}, ClockRate: 16000, OctetAlign: false},
		{Name: imsvoice.CodecAMRWB, PayloadTypes: []int{105}, ClockRate: 16000, OctetAlign: true},
		{Name: imsvoice.CodecAMR, PayloadTypes: []int{102}, ClockRate: 8000, ModeSet: "0,2,4,7", OctetAlign: false},
		{Name: imsvoice.CodecAMR, PayloadTypes: []int{103}, ClockRate: 8000, OctetAlign: true},
		{Name: imsvoice.CodecPCMU, PayloadTypes: []int{0}, ClockRate: 8000},
		{Name: imsvoice.CodecTelephoneEvent, PayloadTypes: []int{110}, ClockRate: 16000},
		{Name: imsvoice.CodecTelephoneEvent, PayloadTypes: []int{101}, ClockRate: 8000},
	}
}

// DefaultCarrierProfiles returns built-in VoWiFi ePDG/IMS carrier profiles for common
// UK, US, HK, EU, APAC, and CN operators (including giffgaff/O2 UK, Vodafone, Three, EE,
// T-Mobile/Ultra/Mint, AT&T, Verizon, ClubSIM/CSL, 3HK, SmarTone, CMHK, KPN/Simyo, Drei/educom, etc.).
// Unlisted carriers automatically fall back to 3GPP standard epdg.epc.mncXXX.mccYYY.pub.3gppnetwork.org.
func DefaultCarrierProfiles() *ims.CarrierProfiles {
	carrierOnce.Do(func() {
		var cp ims.CarrierProfiles
		if err := cp.UnmarshalJSON([]byte(builtinCarrierProfilesJSON)); err != nil {
			log.Printf("vowifi: builtin carrier profile parse warning: %v", err)
			return
		}
		defaultCarriers = &cp
	})
	return defaultCarriers
}

const builtinCarrierProfilesJSON = `[
  {
    "mcc": "234",
    "mnc": "10",
    "epdg": "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "GB", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "234",
    "mnc": "15",
    "epdg": "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "GB", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "234",
    "mnc": "20",
    "epdg": "epdg.epc.mnc020.mcc234.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "GB", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "234",
    "mnc": "30",
    "epdg": "epdg.epc.mnc030.mcc234.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "GB", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "234",
    "mnc": "33",
    "epdg": "epdg.epc.mnc030.mcc234.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "GB", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "310",
    "mnc": "260",
    "epdg": "epdg.epc.mnc260.mcc310.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsGeolocationPIDFInSIPRegisterSupport": [2],
    "imsGeolocationPIDFInSIPInviteSupport": [2],
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "US", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "310",
    "mnc": "240",
    "epdg": "epdg.epc.mnc260.mcc310.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsGeolocationPIDFInSIPRegisterSupport": [2],
    "imsGeolocationPIDFInSIPInviteSupport": [2],
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "US", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "310",
    "mnc": "410",
    "epdg": "epdg.epc.att.net",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "US", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "311",
    "mnc": "480",
    "epdg": "wo.vzwwo.com",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "US", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "454",
    "mnc": "00",
    "epdg": "epdg.epc.mnc000.mcc454.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "HK", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "454",
    "mnc": "19",
    "epdg": "epdg.epc.mnc000.mcc454.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "HK", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "454",
    "mnc": "03",
    "epdg": "epdg.epc.mnc003.mcc454.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "HK", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "454",
    "mnc": "06",
    "epdg": "epdg.epc.mnc006.mcc454.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "HK", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "454",
    "mnc": "12",
    "epdg": "epdg.epc.mnc012.mcc454.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "HK", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "204",
    "mnc": "08",
    "epdg": "epdg.epc.mnc008.mcc204.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "NL", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "232",
    "mnc": "05",
    "epdg": "epdg.epc.mnc005.mcc232.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "AT", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "232",
    "mnc": "10",
    "epdg": "epdg.epc.mnc010.mcc232.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "AT", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "515",
    "mnc": "66",
    "epdg": "epdg.epc.mnc066.mcc515.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "PH", "reliableProvisionalSupported": true, "sessionTimer": true }
  },
  {
    "mcc": "460",
    "mnc": "00",
    "epdg": "epdg.epc.mnc000.mcc460.pub.3gppnetwork.org",
    "imsTransport": "tcp",
    "imsIPSecIntegrityAlgorithms": ["hmac-sha-1-96", "hmac-sha2-256-128", "hmac-md5-96"],
    "imsIPSecEncryptionAlgorithms": ["aes-cbc", "null"],
    "imsIPSecModes": ["trans", "UDP-enc-tun"],
    "imsVoice": { "geolocationCountry": "CN", "reliableProvisionalSupported": true, "sessionTimer": true }
  }
]`
