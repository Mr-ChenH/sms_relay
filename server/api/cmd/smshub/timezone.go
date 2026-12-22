package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	_ "time/tzdata"
)

const (
	defaultHubTimezone = "Asia/Shanghai"
	systemZoneinfoDir  = "/usr/share/zoneinfo"
)

func configureTimezone() (string, error) {
	name := strings.TrimSpace(os.Getenv("SMS_HUB_TIMEZONE"))
	if name == "" {
		name = strings.TrimSpace(os.Getenv("TZ"))
	}
	name = strings.TrimPrefix(name, ":")
	if name == "" {
		name = defaultHubTimezone
	}

	if isLocaltimeAlias(name) {
		if runtime.GOOS == "windows" {
			_ = os.Unsetenv("TZ")
			if locName := strings.TrimSpace(time.Local.String()); locName != "" {
				return locName, nil
			}
			return "Local", nil
		}
		return configureSystemLocaltime("/etc/localtime", "/etc/timezone", systemZoneinfoDir)
	}

	if strings.HasPrefix(name, "/") {
		if extracted := extractZoneinfoNameFromPath(name); extracted != "" {
			name = extracted
		}
	}

	location, err := time.LoadLocation(name)
	if err != nil {
		return "", fmt.Errorf("invalid TZ %q: %w", name, err)
	}
	time.Local = location
	_ = os.Setenv("TZ", name)
	return name, nil
}

func isLocaltimeAlias(name string) bool {
	return strings.EqualFold(name, "local") ||
		strings.EqualFold(name, "localtime") ||
		name == "/etc/localtime"
}

func configureSystemLocaltime(localtimePath, etcTimezonePath, zoneinfoRoot string) (string, error) {
	if resolved := detectSymlinkZoneinfoName(localtimePath); resolved != "" {
		if loc, err := time.LoadLocation(resolved); err == nil {
			time.Local = loc
			_ = os.Setenv("TZ", resolved)
			return resolved, nil
		}
	}

	localtimeRaw, readErr := os.ReadFile(localtimePath)
	if readErr == nil && len(localtimeRaw) > 0 {
		if candidate := readEtcTimezoneCandidate(etcTimezonePath); candidate != "" {
			if zoneMatchesBytes(zoneinfoRoot, candidate, localtimeRaw) {
				if loc, err := time.LoadLocation(candidate); err == nil {
					time.Local = loc
					_ = os.Setenv("TZ", candidate)
					return candidate, nil
				}
			}
		}
		if matched := matchZoneinfoByBytes(zoneinfoRoot, localtimeRaw); matched != "" {
			if loc, err := time.LoadLocation(matched); err == nil {
				time.Local = loc
				_ = os.Setenv("TZ", matched)
				return matched, nil
			}
		}
		loc, tzErr := time.LoadLocationFromTZData("Local", localtimeRaw)
		if tzErr != nil {
			return "", fmt.Errorf("invalid localtime data at %q: %w", localtimePath, tzErr)
		}
		time.Local = loc
		_ = os.Unsetenv("TZ")
		return "Local", nil
	}

	if candidate := readEtcTimezoneCandidate(etcTimezonePath); candidate != "" {
		if loc, err := time.LoadLocation(candidate); err == nil {
			time.Local = loc
			_ = os.Setenv("TZ", candidate)
			return candidate, nil
		}
	}

	loc, err := time.LoadLocation(defaultHubTimezone)
	if err != nil {
		return "", err
	}
	time.Local = loc
	_ = os.Setenv("TZ", defaultHubTimezone)
	return defaultHubTimezone, nil
}

func detectSymlinkZoneinfoName(localtimePath string) string {
	if target, err := filepath.EvalSymlinks(localtimePath); err == nil {
		if zone := extractZoneinfoNameFromPath(target); zone != "" {
			return zone
		}
	}
	if target, err := os.Readlink(localtimePath); err == nil {
		if zone := extractZoneinfoNameFromPath(target); zone != "" {
			return zone
		}
	}
	return ""
}

func readEtcTimezoneCandidate(etcTimezonePath string) string {
	if etcTimezonePath == "" {
		return ""
	}
	raw, err := os.ReadFile(etcTimezonePath)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(strings.Split(string(raw), "\n")[0])
	if line == "" || strings.HasPrefix(line, "#") {
		return ""
	}
	return line
}

func zoneMatchesBytes(zoneinfoRoot, zone string, want []byte) bool {
	if zoneinfoRoot == "" || zone == "" || strings.Contains(zone, "..") {
		return false
	}
	candidate, err := os.ReadFile(filepath.Join(zoneinfoRoot, filepath.FromSlash(zone)))
	return err == nil && bytes.Equal(candidate, want)
}

func matchZoneinfoByBytes(zoneinfoRoot string, want []byte) string {
	if zoneinfoRoot == "" || len(want) == 0 {
		return ""
	}
	info, err := os.Stat(zoneinfoRoot)
	if err != nil || !info.IsDir() {
		return ""
	}
	wantLen := int64(len(want))
	var best string
	_ = filepath.WalkDir(zoneinfoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, err := filepath.Rel(zoneinfoRoot, path)
		if err != nil || rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if relSlash == "posix" || relSlash == "right" || relSlash == "SystemV" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(relSlash, ".tab") || strings.HasSuffix(relSlash, ".list") || relSlash == "localtime" || relSlash == "posixrules" {
			return nil
		}
		fi, err := d.Info()
		if err != nil || fi.Size() != wantLen {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(raw, want) {
			return nil
		}
		// Prefer standard Area/City IANA names (e.g. Europe/London) over legacy single-segment aliases (e.g. GB).
		if strings.Contains(relSlash, "/") && !strings.HasPrefix(relSlash, "Etc/") {
			best = relSlash
			return fs.SkipAll
		}
		if best == "" {
			best = relSlash
		}
		return nil
	})
	return best
}

func extractZoneinfoNameFromPath(path string) string {
	normalized := filepath.ToSlash(strings.TrimSpace(path))
	const marker = "/zoneinfo/"
	idx := strings.LastIndex(normalized, marker)
	if idx < 0 {
		return ""
	}
	zone := strings.Trim(normalized[idx+len(marker):], "/")
	if zone == "" || strings.HasPrefix(zone, "posix/") || strings.HasPrefix(zone, "right/") {
		zone = strings.TrimPrefix(strings.TrimPrefix(zone, "posix/"), "right/")
	}
	return zone
}
