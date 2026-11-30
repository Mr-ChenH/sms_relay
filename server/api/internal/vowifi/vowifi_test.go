package vowifi

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	imsvoice "github.com/damonto/ims-go/ims/voice"
)

type fakeRTPEndpoint struct {
	mu      sync.Mutex
	media   imsvoice.NegotiatedMedia
	inbound chan []byte
	written [][]byte
}

func newFakeRTPEndpoint(media imsvoice.NegotiatedMedia) *fakeRTPEndpoint {
	return &fakeRTPEndpoint{
		media:   media,
		inbound: make(chan []byte, 32),
	}
}

func (f *fakeRTPEndpoint) Media() imsvoice.NegotiatedMedia {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.media
}

func (f *fakeRTPEndpoint) ReadRTP(ctx context.Context) ([]byte, error) {
	select {
	case pkt := <-f.inbound:
		return pkt, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *fakeRTPEndpoint) WriteRTP(_ context.Context, data []byte) error {
	f.mu.Lock()
	f.written = append(f.written, append([]byte(nil), data...))
	f.mu.Unlock()
	return nil
}

func (f *fakeRTPEndpoint) writtenPackets() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]byte, len(f.written))
	copy(out, f.written)
	return out
}

func sinePCM16LE16k(frames int) []byte {
	total := frames * BrowserFrameSamples
	buf := make([]byte, total*2)
	for i := 0; i < total; i++ {
		val := int16(math.Sin(2*math.Pi*440*float64(i)/float64(BrowserSampleRate)) * 12000)
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(val))
	}
	return buf
}

func TestDefaultCarrierProfilesValid(t *testing.T) {
	profiles := DefaultCarrierProfiles()
	if profiles == nil {
		t.Fatal("expected non-nil default carrier profiles")
	}
	raw, err := profiles.MarshalJSON()
	if err != nil || len(raw) < 10 {
		t.Fatalf("expected valid carrier profile JSON, got len=%d err=%v", len(raw), err)
	}
}

func TestAudioBridgeAMRWBTranscodeLoopback(t *testing.T) {
	media := imsvoice.NegotiatedMedia{
		AudioFormat: imsvoice.AudioFormat{
			Codec:       imsvoice.CodecAMRWB,
			PayloadType: 104,
			ClockRate:   16000,
			OctetAlign:  true,
		},
	}
	ep := newFakeRTPEndpoint(media)
	bridge := NewCallAudioBridge(ep)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer bridge.Stop()

	subCh, unsub := bridge.Subscribe()
	defer unsub()

	bridge.PushMicPCM16LE(sinePCM16LE16k(3))
	bridge.Start(ctx)

	deadline := time.Now().Add(400 * time.Millisecond)
	for len(ep.writtenPackets()) < 2 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	pkts := ep.writtenPackets()
	if len(pkts) == 0 {
		t.Fatal("expected AMR-WB RTP packets to be encoded and written")
	}

	// Feed encoded RTP packet back into ReadRTP and verify 16kHz PCM16LE output
	ep.inbound <- pkts[0]
	select {
	case pcmBytes := <-subCh:
		if len(pcmBytes) != BrowserFrameBytes {
			t.Fatalf("expected %d PCM bytes (20ms @ 16kHz), got %d", BrowserFrameBytes, len(pcmBytes))
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for decoded AMR-WB PCM frame")
	}
}

func TestAudioBridgePCMU8kResampleLoopback(t *testing.T) {
	media := imsvoice.NegotiatedMedia{
		AudioFormat: imsvoice.AudioFormat{
			Codec:       imsvoice.CodecPCMU,
			PayloadType: 0,
			ClockRate:   8000,
		},
	}
	ep := newFakeRTPEndpoint(media)
	bridge := NewCallAudioBridge(ep)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer bridge.Stop()

	subCh, unsub := bridge.Subscribe()
	defer unsub()

	bridge.PushMicPCM16LE(sinePCM16LE16k(2))
	bridge.Start(ctx)

	deadline := time.Now().Add(300 * time.Millisecond)
	for len(ep.writtenPackets()) < 1 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	pkts := ep.writtenPackets()
	if len(pkts) == 0 {
		t.Fatal("expected PCMU RTP packet to be written")
	}

	ep.inbound <- pkts[0]
	select {
	case pcmBytes := <-subCh:
		if len(pcmBytes) != BrowserFrameBytes {
			t.Fatalf("expected upsampled %d PCM bytes, got %d", BrowserFrameBytes, len(pcmBytes))
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for decoded PCMU PCM frame")
	}
}

func TestFakeIPAndSOCKS5Parsing(t *testing.T) {
	if !isFakeOrBogonIP(netip.MustParseAddr("198.18.56.179")) {
		t.Fatal("expected 198.18.56.179 (Clash Fake-IP) to be flagged as fake/bogon")
	}
	if !isFakeOrBogonIP(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("expected 127.0.0.1 to be flagged as bogon")
	}
	if isFakeOrBogonIP(netip.MustParseAddr("87.194.9.8")) {
		t.Fatal("expected O2 UK ePDG 87.194.9.8 to be accepted as authentic public IP")
	}

	ep, err := parseSOCKS5ProxyURL("127.0.0.1:7890")
	if err != nil || ep == nil || ep.address != "127.0.0.1:7890" {
		t.Fatalf("expected bare host:port to normalize as SOCKS5, got ep=%+v err=%v", ep, err)
	}
	if _, err := parseSOCKS5ProxyURL("http://127.0.0.1:7890"); err == nil {
		t.Fatal("expected http:// proxy URL to be rejected with UDP explanation")
	}

	msg := translateVoWiFiError(errors.New("connecting swu via 87.194.9.8:500: connecting swu session: context deadline exceeded"), "234-10")
	if !strings.Contains(msg, "英国") || !strings.Contains(msg, "giffgaff") {
		t.Fatalf("expected UK Geo-IP guidance in translated error, got: %s", msg)
	}
}

func TestSOCKS5UDPAssociateLoopback(t *testing.T) {
	// Start a mock target "ePDG" UDP echo server
	targetConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer targetConn.Close()
	targetAddr := targetConn.LocalAddr().(*net.UDPAddr)
	go func() {
		var buf [512]byte
		n, peer, err := targetConn.ReadFromUDP(buf[:])
		if err == nil {
			_, _ = targetConn.WriteToUDP(append([]byte("ACK:"), buf[:n]...), peer)
		}
	}()

	// Start a minimal RFC 1928 SOCKS5 UDP ASSOCIATE relay (returning 0.0.0.0 like Clash/Sing-box)
	relayUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer relayUDP.Close()
	relayPort := relayUDP.LocalAddr().(*net.UDPAddr).Port

	go func() {
		var buf [1024]byte
		n, clientUDP, err := relayUDP.ReadFromUDP(buf[:])
		if err != nil || n < 10 {
			return
		}
		dstAddr, hdrLen, ok := parseSOCKS5UDPHeader(buf[:n])
		if !ok {
			return
		}
		_, _ = relayUDP.WriteToUDP(buf[hdrLen:n], dstAddr)
		rn, srcAddr, err := relayUDP.ReadFromUDP(buf[:])
		if err != nil {
			return
		}
		resp := appendSOCKS5Addr([]byte{0x00, 0x00, 0x00}, srcAddr.IP.String(), srcAddr.Port)
		resp = append(resp, buf[:rn]...)
		_, _ = relayUDP.WriteToUDP(resp, clientUDP)
	}()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var greet [3]byte
		if _, err := io.ReadFull(conn, greet[:]); err != nil {
			return
		}
		_, _ = conn.Write([]byte{0x05, 0x00})
		var req [10]byte
		if _, err := io.ReadFull(conn, req[:]); err != nil {
			return
		}
		// Reply with BND.ADDR = 0.0.0.0:<relayPort>
		reply := []byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, byte(relayPort >> 8), byte(relayPort)}
		_, _ = conn.Write(reply)
		_, _ = io.Copy(io.Discard, conn)
	}()

	underlay, err := newVoWiFiUnderlay("socks5://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	pc, err := underlay.ListenPacket(context.Background(), "udp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	_ = pc.SetDeadline(time.Now().Add(2 * time.Second))
	payload := []byte("IKE_SA_INIT")
	if _, err := pc.WriteTo(payload, targetAddr); err != nil {
		t.Fatal(err)
	}
	var rx [128]byte
	n, from, err := pc.ReadFrom(rx[:])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rx[:n], []byte("ACK:IKE_SA_INIT")) {
		t.Fatalf("unexpected SOCKS5 UDP reply payload %q", string(rx[:n]))
	}
	if from.String() != targetAddr.String() {
		t.Fatalf("expected source addr %s, got %s", targetAddr, from)
	}
}
