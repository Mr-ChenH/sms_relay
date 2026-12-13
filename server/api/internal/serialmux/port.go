package serialmux

import (
	"io"
	"sort"
	"strconv"
	"strings"
)

const DefaultBaudRate = 115200

// PortKind identifies whether a serial port belongs to an Espressif USB bridge,
// a direct USB cellular modem (e.g. ML307R/ML307A), or an unknown/manual port.
type PortKind int

const (
	PortKindUnknown PortKind = iota
	PortKindEspressif
	PortKindModemUSB
)

// ClassifyPort inspects host OS USB metadata (sysfs on Linux, Registry on Windows)
// to determine whether portName is a known Espressif bridge or direct cellular modem.
func ClassifyPort(name string) PortKind {
	return classifySystemPort(strings.TrimSpace(name))
}

// PortUSBDeviceKey returns a canonical identifier for the physical parent USB device
// of a serial port (e.g. sysfs USB device path on Linux), or "" if unavailable.
// Multiple composite ttyUSB/COM interfaces belonging to the same physical modem share the same key.
func PortUSBDeviceKey(name string) string {
	return systemPortUSBDeviceKey(strings.TrimSpace(name))
}

func classifyUSBVendorID(vid string) PortKind {
	switch strings.ToLower(strings.TrimSpace(vid)) {
	case "303a": // Espressif ESP32-C3/S3 native USB CDC
		return PortKindEspressif
	case "2ecc", // China Mobile OneMO / ASR (ML307R, ML307A, ML307, ML302, ML305)
		"2dee", // MeiG / ML307 variant
		"19d1", // Eigencomm EC618/EC718 (ML307C, Air780E, Cat.1)
		"05c6", // Qualcomm MDM9x07/MDM9207 (YUGA CLM920 NC3 and standard Qualcomm LTE USB modems)
		"257a", // Shanghai Yuga (CLM920 series custom VID)
		"2c7c", // Quectel 4G/LTE USB modems
		"1e0e", // SIMCom 4G/LTE USB modems
		"1782": // Unisoc / Spreadtrum LTE USB modems
		return PortKindModemUSB
	default:
		return PortKindUnknown
	}
}

// isNonATUSBInterface blocks known non-AT composite interfaces (Diagnostics / NMEA / QMI / RNDIS)
// by (VID, PID, bInterfaceNumber/MI_xx) BEFORE the port is ever opened. Opening or writing
// ESC/AT probe bytes to Qualcomm DM/Diag or QMI interfaces can trigger a modem firmware watchdog reset.
func isNonATUSBInterface(vid, pid, ifaceNum string) bool {
	v := strings.ToLower(strings.TrimSpace(vid))
	p := strings.ToLower(strings.TrimSpace(pid))
	mi := strings.ToLower(strings.TrimSpace(ifaceNum))
	if mi == "" {
		return false
	}
	if len(mi) == 1 {
		mi = "0" + mi
	}
	switch {
	case v == "05c6" && p == "9025":
		// Qualcomm MDM9x07 (YUGA CLM920 NC3):
		// 00=Diagnostics (DM), 01=NMEA, 02=AT Command Port, 03=Modem, 04=QMI/RMNET
		return mi == "00" || mi == "01" || mi == "04"
	case v == "2ecc" && p == "3012":
		// CMIOT ML307R/ML307A/ML307B:
		// 00/01=RNDIS/ECM, 02=AT, 03=AT, 04=Diagnostics
		return mi == "00" || mi == "01" || mi == "04"
	default:
		return false
	}
}

// isNonATInterfaceDesc filters out obvious diagnostic/logging/NMEA composite
// interfaces exposed alongside AT ports on direct USB cellular modems.
func isNonATInterfaceDesc(desc string) bool {
	lower := strings.ToLower(strings.TrimSpace(desc))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, " at") || strings.HasPrefix(lower, "at ") || strings.Contains(lower, "at port") || strings.Contains(lower, "modem") {
		return false
	}
	for _, kw := range []string{"diag", "nmea", "qdloader", "dump", "ap log", "cp log", "debug", "gps", "rndis", "ecm", "adb"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// ListPorts returns candidate serial port names on the current host OS.
func ListPorts() ([]string, error) {
	ports, err := listSystemPorts()
	if err != nil {
		return nil, err
	}
	sortPorts(ports)
	return ports, nil
}

// OpenPort opens a raw 8N1 serial port suitable for full-duplex binary mux framing.
// Note: when Read returns (0, nil), it indicates a brief read poll timeout with no data yet.
func OpenPort(name string, baud int) (io.ReadWriteCloser, error) {
	if baud <= 0 {
		baud = DefaultBaudRate
	}
	return openSystemPort(strings.TrimSpace(name), baud)
}

func sortPorts(ports []string) {
	sort.Slice(ports, func(i, j int) bool {
		a, b := ports[i], ports[j]
		if strings.HasPrefix(strings.ToUpper(a), "COM") && strings.HasPrefix(strings.ToUpper(b), "COM") {
			na, errA := strconv.Atoi(a[3:])
			nb, errB := strconv.Atoi(b[3:])
			if errA == nil && errB == nil {
				return na < nb
			}
		}
		return a < b
	})
}
