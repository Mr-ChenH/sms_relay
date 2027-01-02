package vowifi

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"

	ims "github.com/damonto/ims-go"
	imsvoice "github.com/damonto/ims-go/ims/voice"
)

const (
	tmobileUSEPDG            = "epdg.epc.mnc260.mcc310.pub.3gppnetwork.org"
	attUSEPDG                = "epdg.epc.att.net"
	verizonUSEPDG            = "wo.vzwwo.com"
	defaultPixelIMSUserAgent = "#MANUFACTURE#_#MODEL#*Android #AV#*#BUILD#"
	tmobileUSIMSUserAgent    = "PRD-NG114/1 CPM/OMA2.2 RCS-client/UP_2.3 term-#MANUFACTURE#/#MODEL# client-#MANUFACTURE#/#BUILD# OS-Android/#AV# cc/2.37"
	telloUSIMSUserAgent      = "T-Mobile EPSFB-ePDG-IR94-RTT-ussd #MANUFACTURE#/#MODEL# #BUILD#"
)

// Standard 3GPP TS 33.203 Annex H / AOSP CarrierConfigManager.Ims / Google Pixel baseline
// SIP Security-Client algorithms and mode for VoWiFi (ePDG SWu transport mode).
// NOTE: Do NOT add Rel-15 VoLTE-NAT "UDP-enc-tun" or non-baseline "hmac-sha2-256-128" to the
// global default; strict carrier SBCs/P-CSCFs (such as T-Mobile US / Tello) reject unknown
// mod/alg tokens or oversized 12-entry Security-Client headers with "400 Bad header field: security-client".
var (
	defaultIMSIPSecIntegrityAlgorithms  = []string{"hmac-md5-96", "hmac-sha-1-96"}
	defaultIMSIPSecEncryptionAlgorithms = []string{"null", "aes-cbc"}
	defaultIMSIPSecModes                = []string{"trans"}
)

var (
	carrierOnce         sync.Once
	defaultCarriers     *ims.CarrierProfiles
	carrierEPDGByMCCMNC map[string]string
)

type builtinCarrierVoiceSpec struct {
	GeolocationCountry           string `json:"geolocationCountry,omitempty"`
	QoSPreconditionsSupported    bool   `json:"qosPreconditionsSupported,omitempty"`
	ReliableProvisionalSupported bool   `json:"reliableProvisionalSupported,omitempty"`
	SessionTimer                 bool   `json:"sessionTimer,omitempty"`
}

type builtinCarrierProfileSpec struct {
	MCC                            string                  `json:"mcc"`
	MNC                            string                  `json:"mnc"`
	GID1                           string                  `json:"gid1,omitempty"`
	SPN                            string                  `json:"spn,omitempty"`
	EPDG                           string                  `json:"epdg,omitempty"`
	DHGroups                       []uint16                `json:"dhGroups,omitempty"`
	IKEEncryptionKeyLens           []uint16                `json:"ikeEncryptionKeyLens,omitempty"`
	IKEIntegrity                   []uint16                `json:"ikeIntegrity,omitempty"`
	IKEPRF                         []uint16                `json:"ikePRF,omitempty"`
	ChildEncryptionKeyLens         []uint16                `json:"childEncryptionKeyLens,omitempty"`
	ChildIntegrity                 []uint16                `json:"childIntegrity,omitempty"`
	EnableChildSAMultipleProposals *bool                   `json:"enableChildSAMultipleProposals,omitempty"`
	IMSTransport                   string                  `json:"imsTransport,omitempty"`
	IMSUserAgent                   string                  `json:"imsUserAgent,omitempty"`
	IMSRequestURIFormat            string                  `json:"imsRequestURIFormat,omitempty"`
	IMSGeolocationPIDFRegister     []int                   `json:"imsGeolocationPIDFInSIPRegisterSupport,omitempty"`
	IMSGeolocationPIDFInvite       []int                   `json:"imsGeolocationPIDFInSIPInviteSupport,omitempty"`
	IMSIPSecIntegrityAlgorithms    []string                `json:"imsIPSecIntegrityAlgorithms"`
	IMSIPSecEncryptionAlgorithms   []string                `json:"imsIPSecEncryptionAlgorithms"`
	IMSIPSecModes                  []string                `json:"imsIPSecModes"`
	IMSVoice                       builtinCarrierVoiceSpec `json:"imsVoice"`
}

func boolPtr(v bool) *bool {
	return &v
}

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

func standardCarrierProfile(mcc, mnc, epdg, country string) builtinCarrierProfileSpec {
	return builtinCarrierProfileSpec{
		MCC:                          mcc,
		MNC:                          mnc,
		EPDG:                         epdg,
		IMSTransport:                 "tcp",
		IMSUserAgent:                 defaultPixelIMSUserAgent,
		IMSIPSecIntegrityAlgorithms:  append([]string(nil), defaultIMSIPSecIntegrityAlgorithms...),
		IMSIPSecEncryptionAlgorithms: append([]string(nil), defaultIMSIPSecEncryptionAlgorithms...),
		IMSIPSecModes:                append([]string(nil), defaultIMSIPSecModes...),
		IMSVoice: builtinCarrierVoiceSpec{
			GeolocationCountry:           country,
			ReliableProvisionalSupported: true,
			SessionTimer:                 true,
		},
	}
}

func tmobileUSCarrierProfile(mcc, mnc, gid1, userAgent string) builtinCarrierProfileSpec {
	return builtinCarrierProfileSpec{
		MCC:                            mcc,
		MNC:                            mnc,
		GID1:                           gid1,
		EPDG:                           tmobileUSEPDG,
		DHGroups:                       []uint16{14},
		IKEEncryptionKeyLens:           []uint16{128, 256},
		IKEIntegrity:                   []uint16{5, 12},
		IKEPRF:                         []uint16{2, 4, 5},
		ChildEncryptionKeyLens:         []uint16{128, 256, 192},
		ChildIntegrity:                 []uint16{5, 12},
		EnableChildSAMultipleProposals: boolPtr(false),
		IMSTransport:                   "tcp",
		IMSUserAgent:                   userAgent,
		IMSRequestURIFormat:            "sip",
		IMSGeolocationPIDFRegister:     []int{4, 2},
		IMSGeolocationPIDFInvite:       []int{4, 2},
		IMSIPSecIntegrityAlgorithms:    append([]string(nil), defaultIMSIPSecIntegrityAlgorithms...),
		IMSIPSecEncryptionAlgorithms:   append([]string(nil), defaultIMSIPSecEncryptionAlgorithms...),
		IMSIPSecModes:                  append([]string(nil), defaultIMSIPSecModes...),
		IMSVoice: builtinCarrierVoiceSpec{
			GeolocationCountry:           "US",
			ReliableProvisionalSupported: true,
			SessionTimer:                 true,
		},
	}
}

func buildBuiltinCarrierProfileSpecs() []builtinCarrierProfileSpec {
	profiles := make([]builtinCarrierProfileSpec, 0, 56)

	// UK operators (O2/giffgaff, Vodafone, Three, EE)
	o2 := standardCarrierProfile("234", "10", "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org", "GB")
	o2.IKEPRF = []uint16{2, 5, 4, 6, 7}
	// Telefonica O2 UK / giffgaff legacy SBC requires explicit MD5 + null transport capability.
	o2.IMSIPSecIntegrityAlgorithms = []string{"hmac-md5-96"}
	o2.IMSIPSecEncryptionAlgorithms = []string{"null"}
	profiles = append(profiles, o2)

	profiles = append(profiles, standardCarrierProfile("234", "15", "epdg.epc.mnc015.mcc234.pub.3gppnetwork.org", "GB"))

	threeUK := standardCarrierProfile("234", "20", "epdg.epc.mnc020.mcc234.pub.3gppnetwork.org", "GB")
	// Three UK ePDG expects HMAC-SHA1-96 (IKE transform ID 2) for IKE_SA_INIT.
	threeUK.IKEIntegrity = []uint16{2}
	profiles = append(profiles, threeUK)

	for _, mnc := range []string{"30", "33"} {
		ee := standardCarrierProfile("234", mnc, "epdg.epc.mnc030.mcc234.pub.3gppnetwork.org", "GB")
		ee.IKEPRF = []uint16{2, 5, 4, 6, 7}
		profiles = append(profiles, ee)
	}

	// US T-Mobile & MVNOs (Tello, Ultra Mobile, Mint Mobile, Metro, Google Fi, Ting, US Mobile GSM)
	// Official Google Pixel CarrierSettings PLMN table routes all 20 T-Mobile US PLMNs to mnc260.mcc310.
	tmobilePLMNs := [][2]string{
		{"310", "026"},
		{"310", "160"},
		{"310", "200"},
		{"310", "210"},
		{"310", "220"},
		{"310", "230"},
		{"310", "240"},
		{"310", "250"},
		{"310", "260"},
		{"310", "270"},
		{"310", "300"},
		{"310", "310"},
		{"310", "490"},
		{"310", "530"},
		{"310", "640"},
		{"310", "660"},
		{"310", "800"},
		{"311", "490"},
		{"311", "882"},
		{"312", "250"},
	}
	for _, plmn := range tmobilePLMNs {
		profiles = append(profiles, tmobileUSCarrierProfile(plmn[0], plmn[1], "", tmobileUSIMSUserAgent))
	}
	// Tello US MVNO explicit GID1=6941 override (matches official Pixel tello_us CarrierSettings).
	profiles = append(profiles,
		tmobileUSCarrierProfile("310", "240", "6941", telloUSIMSUserAgent),
		tmobileUSCarrierProfile("310", "260", "6941", telloUSIMSUserAgent),
	)

	// US AT&T & MVNOs (Cricket, FirstNet, Consumer Cellular, Red Pocket GSMA)
	attPLMNs := [][2]string{
		{"310", "030"},
		{"310", "150"},
		{"310", "170"},
		{"310", "280"},
		{"310", "380"},
		{"310", "410"},
		{"310", "560"},
		{"310", "950"},
		{"311", "180"},
		{"313", "100"},
	}
	for _, plmn := range attPLMNs {
		att := standardCarrierProfile(plmn[0], plmn[1], attUSEPDG, "US")
		att.IMSGeolocationPIDFRegister = []int{4, 2}
		att.IMSGeolocationPIDFInvite = []int{4, 2}
		profiles = append(profiles, att)
	}

	// US Verizon & MVNOs (Visible, US Mobile Warp, TracFone)
	for _, plmn := range [][2]string{{"311", "480"}, {"310", "004"}, {"310", "012"}} {
		vzw := standardCarrierProfile(plmn[0], plmn[1], verizonUSEPDG, "US")
		profiles = append(profiles, vzw)
	}

	// Hong Kong operators (CSL/ClubSIM, 3HK, SmarTone, CMHK)
	profiles = append(profiles,
		standardCarrierProfile("454", "00", "epdg.epc.mnc000.mcc454.pub.3gppnetwork.org", "HK"),
		standardCarrierProfile("454", "19", "epdg.epc.mnc000.mcc454.pub.3gppnetwork.org", "HK"),
		standardCarrierProfile("454", "03", "epdg.epc.mnc003.mcc454.pub.3gppnetwork.org", "HK"),
		standardCarrierProfile("454", "06", "epdg.epc.mnc006.mcc454.pub.3gppnetwork.org", "HK"),
		standardCarrierProfile("454", "12", "epdg.epc.mnc012.mcc454.pub.3gppnetwork.org", "HK"),
	)

	// Europe & APAC operators (KPN/Simyo NL, Drei/educom AT, DITO/Smart PH, 2degrees NZ)
	profiles = append(profiles,
		standardCarrierProfile("204", "08", "epdg.epc.mnc008.mcc204.pub.3gppnetwork.org", "NL"),
		standardCarrierProfile("232", "05", "epdg.epc.mnc005.mcc232.pub.3gppnetwork.org", "AT"),
		standardCarrierProfile("232", "10", "epdg.epc.mnc010.mcc232.pub.3gppnetwork.org", "AT"),
		standardCarrierProfile("515", "66", "epdg.epc.mnc066.mcc515.pub.3gppnetwork.org", "PH"),
		standardCarrierProfile("530", "24", "epdg.epc.mnc024.mcc530.pub.3gppnetwork.org", "NZ"),
	)

	// Mainland China operators (CMCC, China Unicom, China Telecom, China Broadnet)
	for _, mnc := range []string{"00", "02", "04", "07", "08"} {
		profiles = append(profiles, standardCarrierProfile("460", mnc, "epdg.epc.mnc000.mcc460.pub.3gppnetwork.org", "CN"))
	}
	for _, mnc := range []string{"01", "06", "09"} {
		cu := standardCarrierProfile("460", mnc, "epdg.epc.mnc001.mcc460.pub.3gppnetwork.org", "CN")
		// China Unicom legacy SBC requires SHA-1 without MD5.
		cu.IMSIPSecIntegrityAlgorithms = []string{"hmac-sha-1-96"}
		cu.IMSIPSecEncryptionAlgorithms = []string{"null", "aes-cbc"}
		profiles = append(profiles, cu)
	}
	for _, mnc := range []string{"03", "05", "11"} {
		ct := standardCarrierProfile("460", mnc, "epdg.epc.mnc011.mcc460.pub.3gppnetwork.org", "CN")
		ct.IMSVoice.QoSPreconditionsSupported = true
		profiles = append(profiles, ct)
	}
	profiles = append(profiles, standardCarrierProfile("460", "15", "epdg.epc.mnc015.mcc460.pub.3gppnetwork.org", "CN"))

	return profiles
}

// DefaultCarrierProfiles returns built-in VoWiFi ePDG/IMS carrier profiles for common
// UK, US (including Tello & all T-Mobile/AT&T/Verizon PLMNs), HK, EU, APAC, NZ, and CN operators.
// Unlisted carriers automatically fall back to 3GPP standard epdg.epc.mncXXX.mccYYY.pub.3gppnetwork.org
// and TS 33.203 transport-mode Security-Client capabilities.
func DefaultCarrierProfiles() *ims.CarrierProfiles {
	carrierOnce.Do(func() {
		specs := buildBuiltinCarrierProfileSpecs()
		epdgIndex := make(map[string]string, len(specs)*2)
		for _, spec := range specs {
			if spec.GID1 != "" || spec.SPN != "" || strings.TrimSpace(spec.EPDG) == "" {
				continue
			}
			mcc := strings.TrimSpace(spec.MCC)
			mnc := strings.TrimSpace(spec.MNC)
			epdgIndex[mcc+"-"+mnc] = spec.EPDG
			if len(mnc) == 2 {
				epdgIndex[mcc+"-0"+mnc] = spec.EPDG
			}
		}
		carrierEPDGByMCCMNC = epdgIndex

		raw, err := json.Marshal(specs)
		if err != nil {
			log.Printf("vowifi: builtin carrier profile marshal warning: %v", err)
			return
		}
		var cp ims.CarrierProfiles
		if err := cp.UnmarshalJSON(raw); err != nil {
			log.Printf("vowifi: builtin carrier profile parse warning: %v", err)
			return
		}
		defaultCarriers = &cp
	})
	return defaultCarriers
}

func builtinCarrierEPDG(mcc, mnc string) string {
	_ = DefaultCarrierProfiles()
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	if mcc == "" || mnc == "" {
		return ""
	}
	if epdg, ok := carrierEPDGByMCCMNC[fmt.Sprintf("%s-%s", mcc, mnc)]; ok {
		return epdg
	}
	return ""
}
