package smsc

import (
	"errors"
	"strings"
	"unicode"
)

// CleanPhone strips formatting characters (spaces, hyphens, parentheses, dots)
// and validates an E.164 or national numeric phone/SMSC address.
func CleanPhone(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("phone number is empty")
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i, r := range trimmed {
		switch {
		case r == '+' && b.Len() == 0 && i == 0:
			b.WriteRune('+')
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case unicode.IsSpace(r) || r == '-' || r == '(' || r == ')' || r == '.':
			continue
		default:
			return "", errors.New("phone number contains invalid characters")
		}
	}
	cleaned := b.String()
	digits := strings.TrimPrefix(cleaned, "+")
	if len(digits) < 3 || len(digits) > 20 {
		return "", errors.New("phone number length must be between 3 and 20 digits")
	}
	return cleaned, nil
}

// Resolve determines the best SMSC address using a 3-tier priority:
//  1. Explicit profile SMSC configured by the user in SMS Hub
//  2. Live AT+CSCA? address reported by the modem/SIM
//  3. Built-in carrier SMSC lookup by IMSI MCC/MNC prefix
func Resolve(profileSMSC, modemCSCA, imsi string) (smsc string, source string) {
	return ResolveWithProvider(profileSMSC, modemCSCA, "", imsi)
}

// ResolveWithProvider determines the best SMSC address using a 4-tier priority:
//  1. Explicit profile SMSC configured by the user in SMS Hub ("profile")
//  2. Live AT+CSCA? address reported by the modem/SIM ("modem_csca")
//  3. MVNO / Carrier brand match from eSIM SPN / ProfileName ("provider_dict")
//  4. Built-in carrier SMSC lookup by IMSI MCC/MNC prefix ("imsi_dict")
func ResolveWithProvider(profileSMSC, modemCSCA, providerHint, imsi string) (smsc string, source string) {
	if cleaned, err := CleanPhone(profileSMSC); err == nil {
		return cleaned, "profile"
	}
	if cleaned, err := CleanPhone(modemCSCA); err == nil {
		return cleaned, "modem_csca"
	}
	if byProvider := LookupByProvider(providerHint, imsi); byProvider != "" {
		return byProvider, "provider_dict"
	}
	if byIMSI := LookupByIMSI(imsi); byIMSI != "" {
		return byIMSI, "imsi_dict"
	}
	return "", ""
}

// LookupByProvider resolves MVNO-specific SMSC numbers where an MVNO shares its host MNO's IMSI
// prefix (e.g. giffgaff & Tesco Mobile both share O2 UK's 23410 IMSI but require distinct SMSCs).
func LookupByProvider(providerHint, imsi string) string {
	hint := strings.ToLower(strings.TrimSpace(providerHint))
	if hint == "" {
		return ""
	}
	imsiDigits := strings.TrimSpace(imsi)
	switch {
	case strings.Contains(hint, "giffgaff"):
		return "+447802002606"
	case strings.Contains(hint, "tesco"):
		return "+447802092035"
	case strings.Contains(hint, "educom") || strings.Contains(hint, "drei"):
		return "+4366000660"
	case strings.Contains(hint, "simyo") || (strings.Contains(hint, "kpn") && strings.HasPrefix(imsiDigits, "204")):
		return "+31653131313"
	case strings.Contains(hint, "dito"):
		return "+639910000005"
	case strings.Contains(hint, "mtx"):
		return "+352691000999"
	case strings.Contains(hint, "lebara") && strings.HasPrefix(imsiDigits, "234"):
		return "+447785016005"
	case strings.Contains(hint, "ultra") || strings.Contains(hint, "tello") || strings.Contains(hint, "mint"):
		return "+12063130004"
	case strings.Contains(hint, "redpocket") || strings.Contains(hint, "h2o"):
		return "+13123149810"
	case strings.Contains(hint, "club sim") || strings.Contains(hint, "clubsim") || strings.Contains(hint, "csl"):
		return "+85290008000"
	default:
		return ""
	}
}

// AlternateSMSCs returns secondary SMSC candidates for shared MNO/MVNO IMSI prefixes
// (such as UK 23410 where giffgaff/O2-PAYG uses +447802002606 and O2-Contract uses +447802000332).
func AlternateSMSCs(imsi, primary string) []string {
	digits := strings.TrimSpace(imsi)
	if strings.HasPrefix(digits, "23410") {
		candidates := []string{"+447802002606", "+447802000332"}
		out := make([]string, 0, len(candidates))
		for _, c := range candidates {
			if c != primary {
				out = append(out, c)
			}
		}
		return out
	}
	return nil
}

type prefixEntry struct {
	prefix string
	smsc   string
}

// Carrier SMSC table ordered from longest IMSI prefix (6-digit MCC+MNC) to 5-digit MCC+MNC.
// Primarily covers roaming/overseas eSIMs whose EF_SMSP is commonly blank on provisioning.
var imsiSMSCTable = []prefixEntry{
	// United States — T-Mobile US & MVNOs (Ultra Mobile PayGo, Tello, Mint, Metro, Google Fi, Lycamobile US)
	{"310160", "+12063130004"},
	{"310200", "+12063130004"},
	{"310210", "+12063130004"},
	{"310220", "+12063130004"},
	{"310230", "+12063130004"},
	{"310240", "+12063130004"},
	{"310250", "+12063130004"},
	{"310260", "+12063130004"},
	{"310270", "+12063130004"},
	{"310310", "+12063130004"},
	{"310490", "+12063130004"},
	{"310580", "+12063130004"},
	{"310660", "+12063130004"},
	{"310800", "+12063130004"},
	{"311490", "+12063130004"},
	{"311882", "+12063130004"},

	// United States — AT&T & MVNOs (H2O, RedPocket GSMA, Cricket, Consumer Cellular)
	{"310070", "+13123149810"},
	{"310150", "+13123149810"},
	{"310170", "+13123149810"},
	{"310280", "+13123149810"},
	{"310380", "+13123149810"},
	{"310410", "+13123149810"},
	{"310560", "+13123149810"},
	{"310680", "+13123149810"},
	{"311180", "+13123149810"},

	// United States — Verizon Wireless & MVNOs (Visible, US Mobile Warp)
	{"311480", "+19037029920"},

	// Canada — Rogers / Bell / Telus
	{"302720", "+17057969300"},
	{"302610", "+16475800172"},
	{"302220", "+16475800172"},

	// United Kingdom — giffgaff / O2 Pay & Go (+447802002606), Vodafone / Lebara, Three, EE
	{"23410", "+447802002606"},
	{"23415", "+447785016005"},
	{"23420", "+447782000800"},
	{"23430", "+447958879879"},
	{"23433", "+447973100973"},

	// Hong Kong — CSL / Club SIM, 3HK, SmarTone, CMHK
	{"45400", "+85290008000"},
	{"45403", "+85293020000"},
	{"45404", "+85293020000"},
	{"45406", "+85290100000"},
	{"45412", "+85292040000"},
	{"45419", "+85290008000"},

	// Macau — CTM, China Telecom Macau
	{"45501", "+85366001818"},
	{"45504", "+85366001818"},
	{"45502", "+85366130000"},
	{"45507", "+85366130000"},

	// Philippines — Globe, Smart, DITO
	{"51502", "+639170000130"},
	{"51503", "+639180000101"},
	{"51566", "+639910000005"},

	// Singapore — Singtel, StarHub, M1
	{"52501", "+6596845999"},
	{"52505", "+6598540020"},
	{"52503", "+6596842100"},

	// Japan — NTT Docomo, SoftBank, Rakuten
	{"44010", "+81903101652"},
	{"44020", "+819066519300"},
	{"44011", "+817085811999"},

	// Australia — Telstra, Optus, Vodafone AU
	{"50501", "+61418706700"},
	{"50502", "+61411990001"},
	{"50503", "+61415011501"},

	// New Zealand — Spark, One NZ, 2degrees
	{"53005", "+64273190008"},
	{"53001", "+6421600600"},
	{"53024", "+64220227672"},

	// Europe — Germany, Netherlands (KPN/Simyo), Austria (Drei/educom, A1), Luxembourg (POST/MTX), Estonia
	{"26201", "+491710760000"},
	{"26202", "+491722270333"},
	{"26203", "+491760000443"},
	{"20404", "+316540881000"},
	{"20408", "+31653131313"},
	{"23201", "+436640501"},
	{"23205", "+4366000660"},
	{"23210", "+4366000660"},
	{"27001", "+352621100020"},
	{"27077", "+352691000999"},
	{"24801", "+3725099000"},
	{"24802", "+37256100020"},
	{"24803", "+3725509911"},

	// China Mainland — China Unicom
	{"46001", "+8613010112500"},
	{"46006", "+8613010112500"},
	{"46009", "+8613010112500"},
}

// LookupByIMSI returns a known carrier SMSC number for the given IMSI, or "" if unknown.
func LookupByIMSI(imsi string) string {
	digits := strings.TrimSpace(imsi)
	if len(digits) < 5 {
		return ""
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return ""
		}
	}
	for _, entry := range imsiSMSCTable {
		if strings.HasPrefix(digits, entry.prefix) {
			return entry.smsc
		}
	}
	return ""
}
