//go:build windows

package serialmux

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	modkernel32         = windows.NewLazySystemDLL("kernel32.dll")
	procGetCommState    = modkernel32.NewProc("GetCommState")
	procSetCommState    = modkernel32.NewProc("SetCommState")
	procSetCommTimeouts = modkernel32.NewProc("SetCommTimeouts")
	procSetupComm       = modkernel32.NewProc("SetupComm")
	procPurgeComm       = modkernel32.NewProc("PurgeComm")
)

type winDCB struct {
	DCBlength  uint32
	BaudRate   uint32
	Flags      uint32
	wReserved  uint16
	XonLim     uint16
	XoffLim    uint16
	ByteSize   byte
	Parity     byte
	StopBits   byte
	XonChar    byte
	XoffChar   byte
	ErrorChar  byte
	EofChar    byte
	EvtChar    byte
	wReserved1 uint16
}

type winCommTimeouts struct {
	ReadIntervalTimeout         uint32
	ReadTotalTimeoutMultiplier  uint32
	ReadTotalTimeoutConstant    uint32
	WriteTotalTimeoutMultiplier uint32
	WriteTotalTimeoutConstant   uint32
}

const (
	dcbFlagBinary    = 0x00000001
	dcbFlagDtrEnable = 0x00000010 // DTR=1, RTS=0: signals host ready to ESP32-C3 HWCDC without triggering reset
	purgeTxAbort     = 0x0001
	purgeRxAbort     = 0x0002
	purgeTxClear     = 0x0004
	purgeRxClear     = 0x0008
)

type winUSBPortMeta struct {
	kind         PortKind
	usbDeviceKey string
	usbSerial    string
}

// listSupportedUSBPortMeta returns uppercase COM port metadata (e.g. "COM6") registered
// under HKLM\SYSTEM\CurrentControlSet\Enum\USB\VID_* for supported Espressif bridges
// and direct USB cellular modems (e.g. ML307R/ML307A/CLM920), skipping obvious non-AT
// diagnostic/logging/NMEA interfaces and grouping composite interfaces by physical ContainerID.
func listSupportedUSBPortMeta() (map[string]winUSBPortMeta, bool) {
	usbKey, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Enum\USB`, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, false
	}
	defer usbKey.Close()

	hwIDs, err := usbKey.ReadSubKeyNames(0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	}

	// Build a lookup from composite ParentIdPrefix -> parent USB SerialNumber for non-MI parent keys.
	parentSerialByPrefix := make(map[string]string)
	for _, hwID := range hwIDs {
		upperHW := strings.ToUpper(hwID)
		if !strings.HasPrefix(upperHW, "VID_") || strings.Contains(upperHW, "&MI_") || len(upperHW) < 8 {
			continue
		}
		if classifyUSBVendorID(upperHW[4:8]) == PortKindUnknown {
			continue
		}
		hwKey, openErr := registry.OpenKey(usbKey, hwID, registry.ENUMERATE_SUB_KEYS)
		if openErr != nil {
			continue
		}
		instances, _ := hwKey.ReadSubKeyNames(0)
		for _, inst := range instances {
			if instKey, iErr := registry.OpenKey(hwKey, inst, registry.QUERY_VALUE); iErr == nil {
				if prefix, _, pErr := instKey.GetStringValue("ParentIdPrefix"); pErr == nil && strings.TrimSpace(prefix) != "" {
					if !strings.Contains(inst, "&") {
						parentSerialByPrefix[strings.ToUpper(strings.TrimSpace(prefix))] = strings.TrimSpace(inst)
					}
				}
				_ = instKey.Close()
			}
		}
		_ = hwKey.Close()
	}

	out := make(map[string]winUSBPortMeta)
	for _, hwID := range hwIDs {
		upperHW := strings.ToUpper(hwID)
		if !strings.HasPrefix(upperHW, "VID_") || len(upperHW) < 8 {
			continue
		}
		vid := upperHW[4:8]
		pid := ""
		if idx := strings.Index(upperHW, "PID_"); idx >= 0 && len(upperHW) >= idx+8 {
			pid = upperHW[idx+4 : idx+8]
		}
		mi := ""
		if idx := strings.Index(upperHW, "MI_"); idx >= 0 && len(upperHW) >= idx+5 {
			mi = upperHW[idx+3 : idx+5]
		}
		kind := classifyUSBVendorID(vid)
		if kind == PortKindUnknown {
			continue
		}
		if kind == PortKindModemUSB && isNonATUSBInterface(vid, pid, mi) {
			continue
		}
		hwKey, openErr := registry.OpenKey(usbKey, hwID, registry.ENUMERATE_SUB_KEYS)
		if openErr != nil {
			continue
		}
		instances, _ := hwKey.ReadSubKeyNames(0)
		for _, inst := range instances {
			containerID := ""
			if instKey, iErr := registry.OpenKey(hwKey, inst, registry.QUERY_VALUE); iErr == nil {
				friendly, _, _ := instKey.GetStringValue("FriendlyName")
				desc, _, _ := instKey.GetStringValue("DeviceDesc")
				cid, _, _ := instKey.GetStringValue("ContainerID")
				containerID = strings.TrimSpace(cid)
				_ = instKey.Close()
				if kind == PortKindModemUSB && (isNonATInterfaceDesc(friendly) || isNonATInterfaceDesc(desc)) {
					continue
				}
			}
			paramKey, pErr := registry.OpenKey(hwKey, inst+`\Device Parameters`, registry.QUERY_VALUE)
			if pErr != nil {
				continue
			}
			if portName, _, vErr := paramKey.GetStringValue("PortName"); vErr == nil {
				if trimmed := strings.ToUpper(strings.TrimSpace(portName)); trimmed != "" {
					usbKeyStr := buildWindowsUSBDeviceKey(vid, pid, inst, containerID)
					usbSerial := extractWindowsUSBSerial(inst, parentSerialByPrefix)
					out[trimmed] = winUSBPortMeta{
						kind:         kind,
						usbDeviceKey: usbKeyStr,
						usbSerial:    usbSerial,
					}
				}
			}
			_ = paramKey.Close()
		}
		_ = hwKey.Close()
	}
	return out, true
}

func buildWindowsUSBDeviceKey(vid, pid, inst, containerID string) string {
	cid := strings.ToLower(strings.TrimSpace(containerID))
	if cid != "" && cid != "{00000000-0000-0000-ffff-ffffffffffff}" {
		return "win-container:" + cid
	}
	// Composite USB child instances have the form "<parentPrefix>&<ifIdx>" (e.g. "6&5bcaa4a&0&0002").
	// Stripping the trailing interface segment groups all MI_xx interfaces of the same physical device.
	upperInst := strings.ToUpper(strings.TrimSpace(inst))
	if parts := strings.Split(upperInst, "&"); len(parts) >= 4 {
		return "win-parent:" + strings.ToLower(vid+"_"+pid+":"+strings.Join(parts[:len(parts)-1], "&"))
	}
	if upperInst != "" {
		return "win-inst:" + strings.ToLower(vid+"_"+pid+":"+upperInst)
	}
	return ""
}

func extractWindowsUSBSerial(inst string, parentSerialByPrefix map[string]string) string {
	trimmed := strings.TrimSpace(inst)
	if trimmed == "" {
		return ""
	}
	// Non-composite USB device with real hardware serial has no '&' in its instance ID.
	if !strings.Contains(trimmed, "&") {
		return trimmed
	}
	parts := strings.Split(strings.ToUpper(trimmed), "&")
	if len(parts) >= 3 {
		prefix := strings.Join(parts[:len(parts)-1], "&")
		if sn, ok := parentSerialByPrefix[prefix]; ok {
			return sn
		}
	}
	return ""
}

func classifySystemPort(name string) PortKind {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return PortKindUnknown
	}
	ports, ok := listSupportedUSBPortMeta()
	if !ok {
		return PortKindUnknown
	}
	if meta, exists := ports[upper]; exists {
		return meta.kind
	}
	return PortKindUnknown
}

func systemPortUSBDeviceKey(name string) string {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return ""
	}
	ports, ok := listSupportedUSBPortMeta()
	if !ok {
		return ""
	}
	if meta, exists := ports[upper]; exists {
		return meta.usbDeviceKey
	}
	return ""
}

func systemPortUSBSerial(name string) string {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return ""
	}
	ports, ok := listSupportedUSBPortMeta()
	if !ok {
		return ""
	}
	if meta, exists := ports[upper]; exists {
		return meta.usbSerial
	}
	return ""
}

func listSystemPorts() ([]string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DEVICEMAP\SERIALCOMM`, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer key.Close()

	names, err := key.ReadValueNames(0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	supportedPorts, hasVIDFilter := listSupportedUSBPortMeta()

	seen := make(map[string]struct{}, len(names))
	ports := make([]string, 0, len(names))
	for _, devName := range names {
		upperDev := strings.ToUpper(devName)
		// Never auto-probe Bluetooth virtual modems or legacy motherboard ISA ports
		if strings.Contains(upperDev, "BTHMODEM") || strings.HasPrefix(upperDev, `\DEVICE\SERIAL`) {
			continue
		}
		val, _, valErr := key.GetStringValue(devName)
		if valErr != nil {
			continue
		}
		val = strings.TrimSpace(val)
		if val == "" {
			continue
		}
		upperPort := strings.ToUpper(val)
		if hasVIDFilter {
			if _, isSupported := supportedPorts[upperPort]; !isSupported {
				continue
			}
		}
		if _, ok := seen[upperPort]; !ok {
			seen[upperPort] = struct{}{}
			ports = append(ports, val)
		}
	}
	return ports, nil
}

type winSerialPort struct {
	handle    windows.Handle
	readEvent windows.Handle
	writeMu   sync.Mutex
	writeEvt  windows.Handle
	closeOnce sync.Once
	closed    bool
	mu        sync.RWMutex
	ioWG      sync.WaitGroup
}

func openSystemPort(name string, baud int) (io.ReadWriteCloser, error) {
	devPath := name
	if !strings.HasPrefix(devPath, `\\.\`) {
		devPath = `\\.\` + devPath
	}
	pathPtr, err := windows.UTF16PtrFromString(devPath)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	_, _, _ = procSetupComm.Call(uintptr(h), 8192, 8192)

	var dcb winDCB
	dcb.DCBlength = uint32(unsafe.Sizeof(dcb))
	if r1, _, e1 := procGetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb))); r1 == 0 {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("GetCommState %s: %w", name, e1)
	}
	dcb.BaudRate = uint32(baud)
	dcb.Flags = dcbFlagBinary | dcbFlagDtrEnable
	dcb.ByteSize = 8
	dcb.Parity = 0
	dcb.StopBits = 0
	if r1, _, e1 := procSetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb))); r1 == 0 {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("SetCommState %s: %w", name, e1)
	}

	timeouts := winCommTimeouts{
		ReadIntervalTimeout:         5,
		ReadTotalTimeoutMultiplier:  0,
		ReadTotalTimeoutConstant:    50,
		WriteTotalTimeoutMultiplier: 0,
		WriteTotalTimeoutConstant:   1000,
	}
	if r1, _, e1 := procSetCommTimeouts.Call(uintptr(h), uintptr(unsafe.Pointer(&timeouts))); r1 == 0 {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("SetCommTimeouts %s: %w", name, e1)
	}
	_, _, _ = procPurgeComm.Call(uintptr(h), purgeRxClear|purgeTxClear|purgeRxAbort|purgeTxAbort)

	readEvt, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	writeEvt, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(readEvt)
		_ = windows.CloseHandle(h)
		return nil, err
	}

	return &winSerialPort{
		handle:    h,
		readEvent: readEvt,
		writeEvt:  writeEvt,
	}, nil
}

func (p *winSerialPort) Read(buf []byte) (int, error) {
	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return 0, io.EOF
	}
	p.ioWG.Add(1)
	h := p.handle
	evt := p.readEvent
	p.mu.RUnlock()
	defer p.ioWG.Done()

	_ = windows.ResetEvent(evt)
	var ov windows.Overlapped
	ov.HEvent = evt
	var done uint32
	err := windows.ReadFile(h, buf, &done, &ov)
	if err != nil {
		if !errors.Is(err, windows.ERROR_IO_PENDING) {
			return 0, err
		}
		waitStatus, waitErr := windows.WaitForSingleObject(evt, 200)
		if waitErr != nil {
			_ = windows.CancelIoEx(h, &ov)
			_ = windows.GetOverlappedResult(h, &ov, &done, true)
			return 0, waitErr
		}
		if waitStatus == uint32(windows.WAIT_TIMEOUT) {
			_ = windows.CancelIoEx(h, &ov)
			if resErr := windows.GetOverlappedResult(h, &ov, &done, true); resErr == nil && done > 0 {
				return int(done), nil
			}
			return 0, nil
		}
		if err := windows.GetOverlappedResult(h, &ov, &done, true); err != nil {
			if errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
				return 0, io.EOF
			}
			return 0, err
		}
	}
	return int(done), nil
}

func (p *winSerialPort) Write(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return 0, io.ErrClosedPipe
	}
	p.ioWG.Add(1)
	h := p.handle
	evt := p.writeEvt
	p.mu.RUnlock()
	defer p.ioWG.Done()

	_ = windows.ResetEvent(evt)
	var ov windows.Overlapped
	ov.HEvent = evt
	var done uint32
	err := windows.WriteFile(h, buf, &done, &ov)
	if err != nil {
		if !errors.Is(err, windows.ERROR_IO_PENDING) {
			return int(done), err
		}
		waitStatus, waitErr := windows.WaitForSingleObject(evt, 2000)
		if waitErr != nil {
			_ = windows.CancelIoEx(h, &ov)
			_ = windows.GetOverlappedResult(h, &ov, &done, true)
			return int(done), waitErr
		}
		if waitStatus == uint32(windows.WAIT_TIMEOUT) {
			_ = windows.CancelIoEx(h, &ov)
			if resErr := windows.GetOverlappedResult(h, &ov, &done, true); resErr == nil && int(done) == len(buf) {
				return int(done), nil
			}
			return int(done), errors.New("serial write timed out")
		}
		if err := windows.GetOverlappedResult(h, &ov, &done, true); err != nil {
			return int(done), err
		}
	}
	return int(done), nil
}

func (p *winSerialPort) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		h := p.handle
		p.mu.Unlock()
		_, _, _ = procPurgeComm.Call(uintptr(h), purgeRxAbort|purgeTxAbort)
		_ = windows.CancelIoEx(h, nil)
		p.ioWG.Wait()
		closeErr = windows.CloseHandle(h)
		_ = windows.CloseHandle(p.readEvent)
		_ = windows.CloseHandle(p.writeEvt)
	})
	return closeErr
}
