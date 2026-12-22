package model

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// CurrentClockInfo returns the current server timestamp formatted in time.Local,
// the active IANA timezone name (falling back to the effective env var or UTC offset),
// and the formatted UTC offset string (for example "UTC+08:00").
func CurrentClockInfo(now time.Time) (serverTime, timezone, utcOffset string) {
	localNow := now.In(time.Local)
	serverTime = localNow.Format(time.RFC3339Nano)
	_, offsetSec := localNow.Zone()
	sign := "+"
	absSec := offsetSec
	if absSec < 0 {
		sign = "-"
		absSec = -absSec
	}
	utcOffset = fmt.Sprintf("UTC%s%02d:%02d", sign, absSec/3600, (absSec%3600)/60)

	timezone = strings.TrimSpace(localNow.Location().String())
	if timezone == "" || strings.EqualFold(timezone, "Local") {
		// Inspect ONLY the effective timezone env var (SMS_HUB_TIMEZONE takes precedence over TZ)
		// so setting SMS_HUB_TIMEZONE=localtime never erroneously reports a stale TZ=Asia/Shanghai.
		effectiveEnv := strings.TrimSpace(os.Getenv("SMS_HUB_TIMEZONE"))
		if effectiveEnv == "" {
			effectiveEnv = strings.TrimSpace(os.Getenv("TZ"))
		}
		cleaned := strings.TrimPrefix(effectiveEnv, ":")
		if cleaned != "" &&
			!strings.EqualFold(cleaned, "Local") &&
			!strings.EqualFold(cleaned, "localtime") &&
			cleaned != "/etc/localtime" &&
			!strings.HasPrefix(cleaned, "/") {
			timezone = cleaned
		}
	}
	if timezone == "" || strings.EqualFold(timezone, "Local") {
		timezone = utcOffset
	}
	return serverTime, timezone, utcOffset
}
