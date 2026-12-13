//go:build linux

package serialmux

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

type linuxTTYMeta struct {
	kind         PortKind
	skipNonAT    bool
	sysfsPresent bool
	usbDeviceKey string
	usbSerial    string
}

// inspectLinuxTTY checks sysfs for known supported USB VIDs/PIDs, interface numbers,
// and parent physical USB device paths.
// If sysfs is unavailable inside an isolated container, sysfsPresent is false
// so explicit container --device passthrough nodes still work.
func inspectLinuxTTY(devPath string) linuxTTYMeta {
	base := filepath.Base(devPath)
	sysDev := filepath.Join("/sys/class/tty", base, "device")
	realDev, err := filepath.EvalSymlinks(sysDev)
	if err != nil {
		return linuxTTYMeta{}
	}

	meta := linuxTTYMeta{sysfsPresent: true}
	var vid, pid, ifaceNum string

	cur := realDev
	for depth := 0; depth < 5; depth++ {
		if ifaceNum == "" {
			if rawIf, iErr := os.ReadFile(filepath.Join(cur, "bInterfaceNumber")); iErr == nil {
				ifaceNum = strings.TrimSpace(string(rawIf))
			}
		}
		if !meta.skipNonAT {
			if ifaceDesc, dErr := os.ReadFile(filepath.Join(cur, "interface")); dErr == nil {
				if isNonATInterfaceDesc(string(ifaceDesc)) {
					meta.skipNonAT = true
				}
			}
		}
		if vid == "" {
			if rawVID, vErr := os.ReadFile(filepath.Join(cur, "idVendor")); vErr == nil {
				vid = strings.TrimSpace(string(rawVID))
				if rawPID, pErr := os.ReadFile(filepath.Join(cur, "idProduct")); pErr == nil {
					pid = strings.TrimSpace(string(rawPID))
				}
				if rawSN, sErr := os.ReadFile(filepath.Join(cur, "serial")); sErr == nil {
					meta.usbSerial = strings.TrimSpace(string(rawSN))
				}
				meta.usbDeviceKey = cur
				break
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur || parent == "/" {
			break
		}
		cur = parent
	}

	if vid == "" {
		if uevent, uErr := os.ReadFile(filepath.Join(realDev, "uevent")); uErr == nil {
			for _, line := range strings.Split(string(uevent), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(strings.ToUpper(line), "PRODUCT=") {
					parts := strings.Split(line[len("PRODUCT="):], "/")
					if len(parts) >= 2 {
						vid = parts[0]
						pid = parts[1]
					}
				}
			}
		}
	}

	meta.kind = classifyUSBVendorID(vid)
	if meta.kind == PortKindModemUSB && isNonATUSBInterface(vid, pid, ifaceNum) {
		meta.skipNonAT = true
	}
	return meta
}

func classifySystemPort(name string) PortKind {
	return inspectLinuxTTY(name).kind
}

func systemPortUSBDeviceKey(name string) string {
	return inspectLinuxTTY(name).usbDeviceKey
}

func systemPortUSBSerial(name string) string {
	return inspectLinuxTTY(name).usbSerial
}

func listSystemPorts() ([]string, error) {
	patterns := []string{"/dev/ttyACM*", "/dev/ttyUSB*"}
	seen := make(map[string]struct{})
	var out []string
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		for _, m := range matches {
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			meta := inspectLinuxTTY(m)
			if meta.sysfsPresent && (meta.kind == PortKindUnknown || (meta.kind == PortKindModemUSB && meta.skipNonAT)) {
				continue
			}
			out = append(out, m)
		}
	}
	return out, nil
}

type linuxSerialPort struct {
	fd        int
	wakeR     int
	wakeW     int
	writeMu   sync.Mutex
	mu        sync.RWMutex
	closed    bool
	closeOnce sync.Once
	ioWG      sync.WaitGroup
}

func baudConstant(baud int) uint32 {
	switch baud {
	case 9600:
		return unix.B9600
	case 19200:
		return unix.B19200
	case 38400:
		return unix.B38400
	case 57600:
		return unix.B57600
	case 230400:
		return unix.B230400
	case 460800:
		return unix.B460800
	case 921600:
		return unix.B921600
	default:
		return unix.B115200
	}
}

func openSystemPort(name string, baud int) (io.ReadWriteCloser, error) {
	fd, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0666)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	// Acquire exclusive advisory TTY lock BEFORE altering termios or flushing buffers
	if err := unix.IoctlSetInt(fd, unix.TIOCEXCL, 0); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("TIOCEXCL %s (port busy): %w", name, err)
	}

	termios, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("TCGETS %s: %w", name, err)
	}
	speed := baudConstant(baud)
	termios.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON | unix.IXOFF | unix.IXANY
	termios.Oflag &^= unix.OPOST
	termios.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	termios.Cflag &^= unix.CSIZE | unix.PARENB | unix.CSTOPB | unix.CRTSCTS | unix.CBAUD
	termios.Cflag |= unix.CS8 | unix.CREAD | unix.CLOCAL | speed
	termios.Ispeed = speed
	termios.Ospeed = speed
	termios.Cc[unix.VMIN] = 0
	termios.Cc[unix.VTIME] = 0

	if err := unix.IoctlSetTermios(fd, unix.TCSETS, termios); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("TCSETS %s: %w", name, err)
	}

	// Assert DTR=1, RTS=0 for ESP32-C3 USB CDC without pulsing bootloader reset
	if modemBits, err := unix.IoctlGetInt(fd, unix.TIOCMGET); err == nil {
		modemBits = (modemBits | unix.TIOCM_DTR) &^ unix.TIOCM_RTS
		_ = unix.IoctlSetPointerInt(fd, unix.TIOCMSET, modemBits)
	}
	_ = unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIOFLUSH)

	var wakePipe [2]int
	if err := unix.Pipe2(wakePipe[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		_ = unix.IoctlSetInt(fd, unix.TIOCNXCL, 0)
		_ = unix.Close(fd)
		return nil, fmt.Errorf("pipe2 %s: %w", name, err)
	}

	return &linuxSerialPort{fd: fd, wakeR: wakePipe[0], wakeW: wakePipe[1]}, nil
}

func (p *linuxSerialPort) Read(buf []byte) (int, error) {
	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return 0, io.EOF
	}
	p.ioWG.Add(1)
	fd := p.fd
	wakeR := p.wakeR
	p.mu.RUnlock()
	defer p.ioWG.Done()

	fds := []unix.PollFd{
		{Fd: int32(fd), Events: unix.POLLIN},
		{Fd: int32(wakeR), Events: unix.POLLIN},
	}
	nPoll, err := unix.Poll(fds, 200)
	if err != nil {
		if errors.Is(err, unix.EINTR) {
			return 0, nil
		}
		return 0, err
	}
	if nPoll == 0 {
		return 0, nil
	}
	if fds[1].Revents != 0 {
		return 0, io.EOF
	}
	if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
		return 0, io.EOF
	}
	n, readErr := unix.Read(fd, buf)
	if readErr != nil {
		if errors.Is(readErr, unix.EAGAIN) || errors.Is(readErr, unix.EWOULDBLOCK) {
			return 0, nil
		}
		return 0, readErr
	}
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (p *linuxSerialPort) Write(buf []byte) (int, error) {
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
	fd := p.fd
	wakeR := p.wakeR
	p.mu.RUnlock()
	defer p.ioWG.Done()

	written := 0
	for written < len(buf) {
		fds := []unix.PollFd{
			{Fd: int32(fd), Events: unix.POLLOUT},
			{Fd: int32(wakeR), Events: unix.POLLIN},
		}
		nPoll, err := unix.Poll(fds, 2000)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return written, err
		}
		if nPoll == 0 {
			return written, errors.New("serial write timed out")
		}
		if fds[1].Revents != 0 {
			return written, io.ErrClosedPipe
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return written, io.ErrClosedPipe
		}
		n, wErr := unix.Write(fd, buf[written:])
		if n > 0 {
			written += n
		}
		if wErr != nil {
			if errors.Is(wErr, unix.EAGAIN) || errors.Is(wErr, unix.EWOULDBLOCK) {
				continue
			}
			return written, wErr
		}
	}
	return written, nil
}

func (p *linuxSerialPort) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		fd := p.fd
		wakeR := p.wakeR
		wakeW := p.wakeW
		p.mu.Unlock()
		_, _ = unix.Write(wakeW, []byte{1})
		p.ioWG.Wait()
		_ = unix.IoctlSetInt(fd, unix.TIOCNXCL, 0)
		closeErr = unix.Close(fd)
		_ = unix.Close(wakeR)
		_ = unix.Close(wakeW)
	})
	return closeErr
}
