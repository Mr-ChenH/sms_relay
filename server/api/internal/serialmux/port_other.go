//go:build !windows && !linux

package serialmux

import (
	"errors"
	"io"
	"path/filepath"
)

func classifySystemPort(_ string) PortKind {
	return PortKindUnknown
}

func systemPortUSBDeviceKey(_ string) string {
	return ""
}

func systemPortUSBSerial(_ string) string {
	return ""
}

func listSystemPorts() ([]string, error) {
	matches, _ := filepath.Glob("/dev/cu.usbmodem*")
	return matches, nil
}

func openSystemPort(name string, _ int) (io.ReadWriteCloser, error) {
	return nil, errors.New("native serial port opening is only implemented on Linux and Windows: " + name)
}
