package httpapi

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID         = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsMaxFrameSize = 256 * 1024
	wsReadTimeout  = 90 * time.Second
)

const (
	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA
)

// wsConn is a minimal RFC 6455 server WebSocket connection using Go's standard library.
type wsConn struct {
	conn      net.Conn
	rw        *bufio.ReadWriter
	writeMu   sync.Mutex
	closeOnce sync.Once
}

func (s *Server) upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !s.isRequestOriginAllowed(r) {
		http.Error(w, "forbidden websocket origin", http.StatusForbidden)
		return nil, errors.New("forbidden websocket origin")
	}
	if !headerTokenContains(r.Header, "Connection", "upgrade") || !headerTokenContains(r.Header, "Upgrade", "websocket") {
		http.Error(w, "not a websocket upgrade request", http.StatusBadRequest)
		return nil, errors.New("not a websocket upgrade request")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "response writer does not support hijacking", http.StatusInternalServerError)
		return nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}

	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := fmt.Sprintf(
		"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		accept,
	)
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	return &wsConn{conn: conn, rw: rw}, nil
}

func (c *wsConn) ReadMessage() (opcode byte, payload []byte, err error) {
	var msgBuf []byte
	var msgOp byte

	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		var hdr [2]byte
		if _, err := io.ReadFull(c.rw, hdr[:]); err != nil {
			return 0, nil, err
		}
		fin := hdr[0]&0x80 != 0
		op := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)

		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.rw, ext[:]); err != nil {
				return 0, nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.rw, ext[:]); err != nil {
				return 0, nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		if length > wsMaxFrameSize || uint64(len(msgBuf))+length > wsMaxFrameSize {
			return 0, nil, errors.New("websocket message exceeds max size")
		}

		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(c.rw, maskKey[:]); err != nil {
				return 0, nil, err
			}
		}

		frame := make([]byte, length)
		if length > 0 {
			if _, err := io.ReadFull(c.rw, frame); err != nil {
				return 0, nil, err
			}
			if masked {
				for i := range frame {
					frame[i] ^= maskKey[i%4]
				}
			}
		}

		switch op {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, frame)
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			_ = c.writeFrame(wsOpClose, nil)
			return wsOpClose, nil, io.EOF
		case wsOpText, wsOpBinary:
			msgOp = op
			msgBuf = append(msgBuf[:0], frame...)
			if fin {
				return msgOp, msgBuf, nil
			}
		case wsOpContinuation:
			if msgOp == 0 {
				return 0, nil, errors.New("unexpected continuation frame")
			}
			msgBuf = append(msgBuf, frame...)
			if fin {
				return msgOp, msgBuf, nil
			}
		default:
			return 0, nil, fmt.Errorf("unsupported websocket opcode %d", op)
		}
	}
}

func (c *wsConn) WriteText(data []byte) error {
	return c.writeFrame(wsOpText, data)
}

func (c *wsConn) WriteBinary(data []byte) error {
	return c.writeFrame(wsOpBinary, data)
}

func (c *wsConn) Ping() error {
	return c.writeFrame(wsOpPing, nil)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	hdrLen := 2
	n := len(payload)
	switch {
	case n < 126:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	if _, err := c.rw.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.rw.Write(payload); err != nil {
			return err
		}
	}
	return c.rw.Flush()
}

func (c *wsConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		_ = c.writeFrame(wsOpClose, nil)
		err = c.conn.Close()
	})
	return err
}

func headerTokenContains(h http.Header, key, want string) bool {
	for _, val := range h.Values(key) {
		for _, token := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(token), want) {
				return true
			}
		}
	}
	return false
}
