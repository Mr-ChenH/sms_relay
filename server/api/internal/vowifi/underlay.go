package vowifi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	ims "github.com/damonto/ims-go"
)

var (
	// RFC 2544 benchmark block (198.18.0.0/15), universally used by Clash / Mihomo / Sing-box / Surge Fake-IP DNS.
	fakeIPPrefix  = netip.MustParsePrefix("198.18.0.0/15")
	testNet1      = netip.MustParsePrefix("192.0.2.0/24")
	testNet2      = netip.MustParsePrefix("198.51.100.0/24")
	testNet3      = netip.MustParsePrefix("203.0.113.0/24")
	cgnatFakePool = netip.MustParsePrefix("240.0.0.0/4")
)

func isFakeOrBogonIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() {
		return true
	}
	if addr.Is4() {
		if fakeIPPrefix.Contains(addr) || testNet1.Contains(addr) || testNet2.Contains(addr) || testNet3.Contains(addr) || cgnatFakePool.Contains(addr) {
			return true
		}
	}
	return false
}

type socks5Endpoint struct {
	address  string
	username string
	password string
}

// parseSOCKS5ProxyURL parses an optional SOCKS5 proxy address (e.g. "socks5://127.0.0.1:7890" or "127.0.0.1:7890").
func parseSOCKS5ProxyURL(raw string) (*socks5Endpoint, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		s = "socks5://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("代理地址格式无效: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	switch scheme {
	case "socks5", "socks5h", "socks":
	case "http", "https":
		return nil, errors.New("Wi-Fi Calling 依赖 IKEv2 UDP 500/4500 隧道，HTTP 代理不支持 UDP 转发，请改用 socks5:// 地址（如 Clash/v2rayN/Sing-box 混合端口 socks5://127.0.0.1:7890）")
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q，请使用 socks5://host:port", u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	portStr := strings.TrimSpace(u.Port())
	if host == "" || portStr == "" {
		return nil, errors.New("SOCKS5 代理必须包含主机与端口，例如 socks5://127.0.0.1:7890")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("SOCKS5 代理端口无效: %q", portStr)
	}
	ep := &socks5Endpoint{
		address: net.JoinHostPort(host, strconv.Itoa(port)),
	}
	if u.User != nil {
		ep.username = u.User.Username()
		ep.password, _ = u.User.Password()
	}
	return ep, nil
}

// vowifiUnderlay implements ims.Underlay with automatic Fake-IP/bogon DNS bypass (DoH)
// and optional pure-Go RFC 1928 SOCKS5 TCP + UDP ASSOCIATE tunneling.
type vowifiUnderlay struct {
	socks5 *socks5Endpoint
}

var _ ims.Underlay = (*vowifiUnderlay)(nil)

func newVoWiFiUnderlay(proxyURL string) (*vowifiUnderlay, error) {
	ep, err := parseSOCKS5ProxyURL(proxyURL)
	if err != nil {
		return nil, err
	}
	return &vowifiUnderlay{socks5: ep}, nil
}

func (u *vowifiUnderlay) LocalIP() netip.Addr {
	return netip.Addr{}
}

func (u *vowifiUnderlay) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	host = strings.TrimSpace(host)
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr.Unmap()}, nil
	}

	// When routing through SOCKS5, always resolve via DoH over the SOCKS5 tunnel
	// so carrier GeoDNS returns target-country ePDG IPs and avoids local Fake-IP hijack.
	if u.socks5 != nil {
		qNet := network
		if qNet == "" || qNet == "ip" {
			qNet = "ip4"
		}
		addrs, err := dohLookupNetIP(ctx, u.DialContext, qNet, host)
		if err != nil {
			return nil, fmt.Errorf("通过 SOCKS5 代理 DoH 解析 ePDG 域名 %s 失败: %w", host, err)
		}
		log.Printf("vowifi: resolved %s via SOCKS5 DoH -> %v", host, addrs)
		return addrs, nil
	}

	sysAddrs, sysErr := net.DefaultResolver.LookupNetIP(ctx, network, host)
	clean := make([]netip.Addr, 0, len(sysAddrs))
	hadFake := false
	for _, a := range sysAddrs {
		a = a.Unmap()
		if isFakeOrBogonIP(a) {
			hadFake = true
			continue
		}
		clean = append(clean, a)
	}
	if len(clean) > 0 {
		return clean, nil
	}

	// System DNS returned Fake-IP (198.18.0.0/15), bogon (127.0.0.1), or failed:
	// query public DoH servers to obtain authentic 3GPP ePDG IP addresses.
	directDial := (&net.Dialer{Timeout: 8 * time.Second}).DialContext
	dohAddrs, dohErr := dohLookupNetIP(ctx, directDial, network, host)
	if dohErr == nil && len(dohAddrs) > 0 {
		if hadFake {
			log.Printf("vowifi: bypassed Fake-IP/bogon DNS (%v) for %s -> real ePDG IPs %v", sysAddrs, host, dohAddrs)
		} else {
			log.Printf("vowifi: resolved %s via fallback DoH -> %v", host, dohAddrs)
		}
		return dohAddrs, nil
	}
	if hadFake {
		return nil, fmt.Errorf("本机 DNS 返回代理虚拟地址 (%v)，且无法通过 DoH 获取真实 ePDG IP: %v", sysAddrs, dohErr)
	}
	if sysErr != nil {
		return nil, sysErr
	}
	return nil, dohErr
}

func (u *vowifiUnderlay) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if u.socks5 == nil {
		return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, address)
	}
	return u.socks5.dialTCP(ctx, address)
}

func (u *vowifiUnderlay) ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error) {
	if u.socks5 == nil {
		return (&net.ListenConfig{}).ListenPacket(ctx, network, address)
	}
	return u.socks5.openUDPAssociate(ctx)
}

type dohJSONResponse struct {
	Status int `json:"Status"`
	Answer []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

func dohLookupNetIP(
	ctx context.Context,
	dialContext func(context.Context, string, string) (net.Conn, error),
	network, host string,
) ([]netip.Addr, error) {
	wantV4 := network == "" || network == "ip" || network == "ip4"
	wantV6 := network == "ip6"

	endpoints := []string{
		"https://dns.google/resolve",
		"https://cloudflare-dns.com/dns-query",
		"https://223.5.5.5/resolve",
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = dialContext
	tr.DialTLSContext = nil
	client := &http.Client{
		Transport: tr,
		Timeout:   8 * time.Second,
	}
	defer tr.CloseIdleConnections()

	qTypes := make([]int, 0, 2)
	if wantV4 {
		qTypes = append(qTypes, 1) // A
	}
	if wantV6 {
		qTypes = append(qTypes, 28) // AAAA
	}

	var lastErr error
	for _, ep := range endpoints {
		var collected []netip.Addr
		seen := make(map[netip.Addr]struct{})
		for _, qt := range qTypes {
			reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			reqURL := fmt.Sprintf("%s?name=%s&type=%d", ep, url.QueryEscape(strings.TrimSuffix(host, ".")), qt)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
			if err != nil {
				cancel()
				lastErr = err
				continue
			}
			req.Header.Set("Accept", "application/dns-json")
			resp, err := client.Do(req)
			if err != nil {
				cancel()
				lastErr = err
				continue
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			_ = resp.Body.Close()
			cancel()
			if readErr != nil {
				lastErr = readErr
				continue
			}
			if resp.StatusCode != http.StatusOK {
				lastErr = fmt.Errorf("DoH %s HTTP %d", ep, resp.StatusCode)
				continue
			}
			var parsed dohJSONResponse
			if err := json.Unmarshal(body, &parsed); err != nil {
				lastErr = err
				continue
			}
			for _, ans := range parsed.Answer {
				if ans.Type != 1 && ans.Type != 28 {
					continue
				}
				ip, err := netip.ParseAddr(strings.TrimSpace(ans.Data))
				if err != nil {
					continue
				}
				ip = ip.Unmap()
				if isFakeOrBogonIP(ip) {
					continue
				}
				if _, dup := seen[ip]; !dup {
					seen[ip] = struct{}{}
					collected = append(collected, ip)
				}
			}
		}
		if len(collected) > 0 {
			return collected, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no valid ePDG A/AAAA records found for %s", host)
}

// ---- Pure-Go RFC 1928 SOCKS5 CONNECT + UDP ASSOCIATE ----

func (ep *socks5Endpoint) handshake(ctx context.Context) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", ep.address)
	if err != nil {
		return nil, fmt.Errorf("连接 SOCKS5 代理 %s 失败: %w", ep.address, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(12 * time.Second))
	}

	methods := []byte{0x05, 0x01, 0x00}
	if ep.username != "" || ep.password != "" {
		methods = []byte{0x05, 0x02, 0x00, 0x02}
	}
	if _, err := conn.Write(methods); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var greetResp [2]byte
	if _, err := io.ReadFull(conn, greetResp[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if greetResp[0] != 0x05 {
		_ = conn.Close()
		return nil, fmt.Errorf("代理 %s 不是有效的 SOCKS5 服务", ep.address)
	}
	switch greetResp[1] {
	case 0x00:
		// No authentication required
	case 0x02:
		if len(ep.username) > 255 || len(ep.password) > 255 {
			_ = conn.Close()
			return nil, errors.New("SOCKS5 用户名或密码过长")
		}
		authBuf := make([]byte, 0, 3+len(ep.username)+len(ep.password))
		authBuf = append(authBuf, 0x01, byte(len(ep.username)))
		authBuf = append(authBuf, ep.username...)
		authBuf = append(authBuf, byte(len(ep.password)))
		authBuf = append(authBuf, ep.password...)
		if _, err := conn.Write(authBuf); err != nil {
			_ = conn.Close()
			return nil, err
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			_ = conn.Close()
			return nil, err
		}
		if authResp[1] != 0x00 {
			_ = conn.Close()
			return nil, errors.New("SOCKS5 代理账号或密码鉴权失败")
		}
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 代理要求不支持的认证方式 (0x%02x)", greetResp[1])
	}
	return conn, nil
}

func (ep *socks5Endpoint) dialTCP(ctx context.Context, targetAddr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid target port %q", portStr)
	}

	conn, err := ep.handshake(ctx)
	if err != nil {
		return nil, err
	}

	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00) // VER=5, CMD=CONNECT, RSV=0
	req = appendSOCKS5Addr(req, host, port)
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if _, _, err := readSOCKS5Reply(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func (ep *socks5Endpoint) openUDPAssociate(ctx context.Context) (net.PacketConn, error) {
	ctrlConn, err := ep.handshake(ctx)
	if err != nil {
		return nil, err
	}

	// Send CMD=0x03 (UDP ASSOCIATE) with 0.0.0.0:0
	req := []byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
	if _, err := ctrlConn.Write(req); err != nil {
		_ = ctrlConn.Close()
		return nil, err
	}
	relayHost, relayPort, err := readSOCKS5Reply(ctrlConn)
	if err != nil {
		_ = ctrlConn.Close()
		return nil, fmt.Errorf("SOCKS5 UDP ASSOCIATE 握手失败（请确认代理软件与节点已开启 UDP 转发）: %w", err)
	}
	_ = ctrlConn.SetDeadline(time.Time{})

	relayUDP, err := resolveRelayUDPAddr(ctrlConn, relayHost, relayPort)
	if err != nil {
		_ = ctrlConn.Close()
		return nil, err
	}

	udpNet := "udp"
	var localBind *net.UDPAddr
	if relayUDP.IP.To4() != nil {
		udpNet = "udp4"
		if relayUDP.IP.IsLoopback() {
			localBind = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}
		}
	}
	udpConn, err := net.ListenUDP(udpNet, localBind)
	if err != nil {
		_ = ctrlConn.Close()
		return nil, err
	}

	pc := &socks5PacketConn{
		ctrlConn: ctrlConn,
		udpConn:  udpConn,
		relay:    relayUDP,
	}
	// RFC 1928: UDP association terminates as soon as the TCP control connection closes.
	go func() {
		var scratch [16]byte
		for {
			if _, err := ctrlConn.Read(scratch[:]); err != nil {
				_ = pc.Close()
				return
			}
		}
	}()
	return pc, nil
}

func resolveRelayUDPAddr(ctrlConn net.Conn, relayHost string, relayPort int) (*net.UDPAddr, error) {
	if relayPort < 1 || relayPort > 65535 {
		return nil, fmt.Errorf("SOCKS5 返回无效的 UDP 中继端口 %d", relayPort)
	}
	ip := net.ParseIP(relayHost)
	if ip == nil {
		resolved, err := net.ResolveIPAddr("ip", relayHost)
		if err != nil {
			return nil, err
		}
		ip = resolved.IP
	}
	// Clash / Mihomo / Sing-box / v2rayN commonly reply with BND.ADDR = 0.0.0.0 or ::
	// meaning the UDP relay listens on the same IP as the SOCKS5 TCP server.
	if ip.IsUnspecified() {
		if tcpAddr, ok := ctrlConn.RemoteAddr().(*net.TCPAddr); ok && tcpAddr != nil {
			ip = tcpAddr.IP
		}
	}
	return &net.UDPAddr{IP: ip, Port: relayPort}, nil
}

type socks5PacketConn struct {
	ctrlConn  net.Conn
	udpConn   *net.UDPConn
	relay     *net.UDPAddr
	closeOnce sync.Once
}

func (c *socks5PacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	buf := make([]byte, len(p)+512)
	for {
		n, _, err := c.udpConn.ReadFromUDP(buf)
		if err != nil {
			return 0, nil, err
		}
		if n < 10 || buf[0] != 0x00 || buf[1] != 0x00 || buf[2] != 0x00 {
			// Ignore malformed or fragmented datagrams per RFC 1928 §7.
			continue
		}
		srcAddr, hdrLen, ok := parseSOCKS5UDPHeader(buf[:n])
		if !ok || hdrLen > n {
			continue
		}
		payload := buf[hdrLen:n]
		copied := copy(p, payload)
		return copied, srcAddr, nil
	}
}

func (c *socks5PacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	var host string
	var port int
	switch a := addr.(type) {
	case *net.UDPAddr:
		host = a.IP.String()
		port = a.Port
	default:
		h, pStr, err := net.SplitHostPort(addr.String())
		if err != nil {
			return 0, err
		}
		pv, err := strconv.Atoi(pStr)
		if err != nil {
			return 0, err
		}
		host = h
		port = pv
	}

	pkt := make([]byte, 0, 24+len(p))
	pkt = append(pkt, 0x00, 0x00, 0x00) // RSV=0x0000, FRAG=0x00
	pkt = appendSOCKS5Addr(pkt, host, port)
	pkt = append(pkt, p...)

	if _, err := c.udpConn.WriteToUDP(pkt, c.relay); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *socks5PacketConn) Close() error {
	var retErr error
	c.closeOnce.Do(func() {
		err1 := c.udpConn.Close()
		err2 := c.ctrlConn.Close()
		retErr = errors.Join(err1, err2)
	})
	return retErr
}

func (c *socks5PacketConn) LocalAddr() net.Addr                { return c.udpConn.LocalAddr() }
func (c *socks5PacketConn) SetDeadline(t time.Time) error      { return c.udpConn.SetDeadline(t) }
func (c *socks5PacketConn) SetReadDeadline(t time.Time) error  { return c.udpConn.SetReadDeadline(t) }
func (c *socks5PacketConn) SetWriteDeadline(t time.Time) error { return c.udpConn.SetWriteDeadline(t) }

func appendSOCKS5Addr(dst []byte, host string, port int) []byte {
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			dst = append(dst, 0x01)
			dst = append(dst, ip4...)
		} else {
			dst = append(dst, 0x04)
			dst = append(dst, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			host = host[:255]
		}
		dst = append(dst, 0x03, byte(len(host)))
		dst = append(dst, host...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(port))
	return append(dst, portBytes[:]...)
}

func readSOCKS5Reply(r io.Reader) (string, int, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return "", 0, err
	}
	if head[0] != 0x05 {
		return "", 0, fmt.Errorf("unexpected SOCKS version 0x%02x", head[0])
	}
	if head[1] != 0x00 {
		return "", 0, fmt.Errorf("SOCKS5 reply error 0x%02x (%s)", head[1], socks5ReplyMessage(head[1]))
	}
	var host string
	switch head[3] {
	case 0x01:
		var ip4 [4]byte
		if _, err := io.ReadFull(r, ip4[:]); err != nil {
			return "", 0, err
		}
		host = net.IP(ip4[:]).String()
	case 0x04:
		var ip6 [16]byte
		if _, err := io.ReadFull(r, ip6[:]); err != nil {
			return "", 0, err
		}
		host = net.IP(ip6[:]).String()
	case 0x03:
		var dlen [1]byte
		if _, err := io.ReadFull(r, dlen[:]); err != nil {
			return "", 0, err
		}
		dom := make([]byte, int(dlen[0]))
		if _, err := io.ReadFull(r, dom); err != nil {
			return "", 0, err
		}
		host = string(dom)
	default:
		return "", 0, fmt.Errorf("unsupported SOCKS5 ATYP 0x%02x", head[3])
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(r, portBuf[:]); err != nil {
		return "", 0, err
	}
	return host, int(binary.BigEndian.Uint16(portBuf[:])), nil
}

func parseSOCKS5UDPHeader(pkt []byte) (*net.UDPAddr, int, bool) {
	if len(pkt) < 10 {
		return nil, 0, false
	}
	atyp := pkt[3]
	switch atyp {
	case 0x01:
		if len(pkt) < 10 {
			return nil, 0, false
		}
		ip := net.IPv4(pkt[4], pkt[5], pkt[6], pkt[7])
		port := int(binary.BigEndian.Uint16(pkt[8:10]))
		return &net.UDPAddr{IP: ip, Port: port}, 10, true
	case 0x04:
		if len(pkt) < 22 {
			return nil, 0, false
		}
		ip := make(net.IP, 16)
		copy(ip, pkt[4:20])
		port := int(binary.BigEndian.Uint16(pkt[20:22]))
		return &net.UDPAddr{IP: ip, Port: port}, 22, true
	case 0x03:
		dlen := int(pkt[4])
		if len(pkt) < 5+dlen+2 {
			return nil, 0, false
		}
		host := string(pkt[5 : 5+dlen])
		port := int(binary.BigEndian.Uint16(pkt[5+dlen : 7+dlen]))
		ip := net.ParseIP(host)
		return &net.UDPAddr{IP: ip, Port: port}, 7 + dlen, true
	default:
		return nil, 0, false
	}
}

func socks5ReplyMessage(code byte) string {
	switch code {
	case 0x01:
		return "general SOCKS server failure"
	case 0x02:
		return "connection not allowed by ruleset"
	case 0x03:
		return "network unreachable"
	case 0x04:
		return "host unreachable"
	case 0x05:
		return "connection refused"
	case 0x06:
		return "TTL expired"
	case 0x07:
		return "command not supported (UDP ASSOCIATE 未开启)"
	case 0x08:
		return "address type not supported"
	default:
		return "unknown error"
	}
}
