package serialmux

import (
	"io"
	"sort"
	"strconv"
	"strings"
)

const DefaultBaudRate = 115200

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
