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
// of a serial port (e.g. sysfs USB device path on Linux, ContainerID/parent on Windows), or "" if unavailable.
// Multiple composite ttyUSB/COM interfaces belonging to the same physical modem share the same key.
func PortUSBDeviceKey(name string) string {
	return systemPortUSBDeviceKey(strings.TrimSpace(name))
}

// PortUSBSerial returns the physical USB device serial number if it is reliable and unique,
// or "" if missing or a known generic placeholder (such as "0123456789ABCDEF").
func PortUSBSerial(name string) string {
	sn := strings.TrimSpace(systemPortUSBSerial(strings.TrimSpace(name)))
	if !isReliableUSBSerial(sn) {
		return ""
	}
	return sn
}

func isReliableUSBSerial(sn string) bool {
	s := strings.TrimSpace(sn)
	if len(s) < 8 {
		return false
	}
	lower := strings.ToLower(s)
	// Reject well-known factory placeholder serials shipped identically across all units of a modem model.
	for _, bad := range []string{
		"0123456789abcdef",
		"1234567890abcdef",
		"0123456789",
		"1234567890",
		"12345678",
		"200806006809080000", // CMIOT ML307B/ML307R generic factory USB serial
		"arom0123456789",
		"default",
		"unknown",
		"none",
	} {
		if lower == bad || strings.Contains(lower, "0123456789") {
			return false
		}
	}
	// Reject strings consisting of a single repeated character (e.g. "00000000", "ffffffff").
	allSame := true
	first := lower[0]
	for i := 1; i < len(lower); i++ {
		if lower[i] != first {
			allSame = false
			break
		}
	}
	return !allSame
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
