package vowifi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ims "github.com/damonto/ims-go"
	"github.com/damonto/ims-go/ims/registration"
	"github.com/damonto/ims-go/ims/security"
	imssession "github.com/damonto/ims-go/ims/session"
	imssip "github.com/damonto/ims-go/ims/sip"
	imsvoice "github.com/damonto/ims-go/ims/voice"
	usim "github.com/damonto/wwan-go/sim"
	usimcard "github.com/damonto/wwan-go/sim/card"
	"github.com/damonto/wwan-go/sim/simfile"

	"sms-forwarding/server/api/internal/model"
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

	specs := buildBuiltinCarrierProfileSpecs()
	if len(specs) < 40 {
		t.Fatalf("expected expanded builtin carrier profile catalog, got %d entries", len(specs))
	}
	seenKeys := make(map[string]struct{}, len(specs))
	foundTello240 := false
	foundTello260 := false
	foundO2Legacy := false
	foundUnicomSHA1 := false

	for i, spec := range specs {
		key := strings.Join([]string{spec.MCC, spec.MNC, strings.ToUpper(spec.GID1), strings.ToUpper(spec.SPN)}, "|")
		if _, dup := seenKeys[key]; dup {
			t.Fatalf("duplicate carrier profile selector key[%d]: %s", i, key)
		}
		seenKeys[key] = struct{}{}

		if !slices.Equal(spec.IMSIPSecModes, []string{"trans"}) {
			t.Fatalf("profile %s modes = %v, want strictly [trans] (no UDP-enc-tun)", key, spec.IMSIPSecModes)
		}
		if slices.Contains(spec.IMSIPSecIntegrityAlgorithms, "hmac-sha2-256-128") {
			t.Fatalf("profile %s integrity = %v, must not include non-baseline hmac-sha2-256-128", key, spec.IMSIPSecIntegrityAlgorithms)
		}
		for _, field := range [][]uint16{spec.IKEPRF, spec.IKEIntegrity, spec.ChildIntegrity} {
			if slices.Contains(field, uint16(1)) {
				t.Fatalf("profile %s contains prohibited IKE/ESP MD5 transform ID 1: %v", key, field)
			}
		}

		if spec.MCC == "310" && spec.MNC == "240" && spec.GID1 == "6941" {
			foundTello240 = true
			if spec.EPDG != tmobileUSEPDG || spec.IMSUserAgent != telloUSIMSUserAgent {
				t.Fatalf("unexpected Tello 310-240 profile: %+v", spec)
			}
		}
		if spec.MCC == "310" && spec.MNC == "260" && spec.GID1 == "6941" {
			foundTello260 = true
			if spec.EPDG != tmobileUSEPDG || spec.IMSUserAgent != telloUSIMSUserAgent {
				t.Fatalf("unexpected Tello 310-260 profile: %+v", spec)
			}
		}
		if spec.MCC == "234" && spec.MNC == "10" && spec.GID1 == "" {
			foundO2Legacy = slices.Equal(spec.IMSIPSecIntegrityAlgorithms, []string{"hmac-md5-96"}) &&
				slices.Equal(spec.IMSIPSecEncryptionAlgorithms, []string{"null"})
		}
		if spec.MCC == "460" && spec.MNC == "01" && spec.GID1 == "" {
			foundUnicomSHA1 = slices.Equal(spec.IMSIPSecIntegrityAlgorithms, []string{"hmac-sha-1-96"}) &&
				slices.Equal(spec.IMSIPSecEncryptionAlgorithms, []string{"null", "aes-cbc"})
		}
	}

	if !foundTello240 || !foundTello260 {
		t.Fatalf("expected explicit Tello GID1=6941 profiles for 310-240 (%v) and 310-260 (%v)", foundTello240, foundTello260)
	}
	if !foundO2Legacy {
		t.Fatal("expected O2 UK / giffgaff (234-10) legacy MD5+null profile")
	}
	if !foundUnicomSHA1 {
		t.Fatal("expected China Unicom (460-01) SHA1 profile")
	}

	var roundTrip []map[string]any
	if err := json.Unmarshal(raw, &roundTrip); err != nil || len(roundTrip) != len(specs) {
		t.Fatalf("expected JSON round-trip count=%d, got %d err=%v", len(specs), len(roundTrip), err)
	}
}

type mockRegCard struct {
	imsi string
	mcc  string
	mnc  string
}

func (c mockRegCard) IMSI() string { return c.imsi }
func (c mockRegCard) MCC() string  { return c.mcc }
func (c mockRegCard) MNC() string  { return c.mnc }
func (c mockRegCard) AKA(context.Context, []byte, []byte) (usim.AKAResult, error) {
	return usim.AKAResult{
		RES: []byte("01234567"),
		CK:  bytes.Repeat([]byte{0x11}, 16),
		IK:  bytes.Repeat([]byte{0x22}, 16),
	}, nil
}

type mockSIPTransport struct {
	local   net.Addr
	remote  net.Addr
	readCh  chan []byte
	onWrite func([]byte)
}

func (t *mockSIPTransport) LocalAddr() net.Addr  { return t.local }
func (t *mockSIPTransport) RemoteAddr() net.Addr { return t.remote }
func (t *mockSIPTransport) Close() error         { return nil }

func (t *mockSIPTransport) WritePacket(_ context.Context, data []byte) error {
	if t.onWrite != nil {
		t.onWrite(append([]byte(nil), data...))
	}
	return nil
}

func (t *mockSIPTransport) ReadPacket(ctx context.Context) ([]byte, net.Addr, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case pkt := <-t.readCh:
		return pkt, t.remote, nil
	}
}

func TestBuildIMSClientConfigDoesNotShadowCarrierIPSecAndEmitsCleanSecurityClient(t *testing.T) {
	imei := resolveDeviceIMEI("353918115845943")

	// 1. Default buildIMSClientConfig must NOT populate global IPsec algorithm slices,
	//    otherwise ims-go's withIMSProfile skips per-carrier rules (like O2 UK 234-10 or China Unicom 460-01).
	primaryCfg, err := buildIMSClientConfig(model.VoWiFiConfig{}, imei)
	if err != nil {
		t.Fatalf("buildIMSClientConfig error: %v", err)
	}
	if len(primaryCfg.IMS.IPSecIntegrityAlgorithms) != 0 ||
		len(primaryCfg.IMS.IPSecEncryptionAlgorithms) != 0 ||
		len(primaryCfg.IMS.IPSecModes) != 0 {
		t.Fatalf("expected empty global IPsec slices so DefaultCarrierProfiles are not shadowed, got alg=%v ealg=%v mod=%v",
			primaryCfg.IMS.IPSecIntegrityAlgorithms, primaryCfg.IMS.IPSecEncryptionAlgorithms, primaryCfg.IMS.IPSecModes)
	}
	if primaryCfg.Terminal.Type != "Smartphone" || primaryCfg.Terminal.HardwareSKU == "" {
		t.Fatalf("expected complete TerminalInfo fields for User-Agent rendering, got %+v", primaryCfg.Terminal)
	}

	// 2. Fallback config (used only when an unlisted MCC-MNC is missing from DefaultCarrierProfiles)
	//    must emit strictly TS 33.203 4-mechanism trans-mode Security-Client headers accepted by T-Mobile/Tello SBCs.
	fallbackCfg, err := buildIMSClientConfigWithFallback(model.VoWiFiConfig{}, imei, true)
	if err != nil {
		t.Fatalf("buildIMSClientConfigWithFallback error: %v", err)
	}
	if !slices.Equal(fallbackCfg.IMS.IPSecIntegrityAlgorithms, []string{"hmac-md5-96", "hmac-sha-1-96"}) ||
		!slices.Equal(fallbackCfg.IMS.IPSecEncryptionAlgorithms, []string{"null", "aes-cbc"}) ||
		!slices.Equal(fallbackCfg.IMS.IPSecModes, []string{"trans"}) {
		t.Fatalf("unexpected fallback IPsec config: alg=%v ealg=%v mod=%v",
			fallbackCfg.IMS.IPSecIntegrityAlgorithms, fallbackCfg.IMS.IPSecEncryptionAlgorithms, fallbackCfg.IMS.IPSecModes)
	}

	// 3. Simulate a strict T-Mobile US / Tello P-CSCF that returns "400 Bad header field: security-client"
	//    if Security-Client contains UDP-enc-tun, hmac-sha2-256-128, or more than 4 mechanisms,
	//    and verify our initial REGISTER passes cleanly!
	inspectedCh := make(chan string, 1)
	tr := &mockSIPTransport{
		local:  &net.TCPAddr{IP: net.IPv4(10, 20, 30, 2), Port: 41234},
		remote: &net.TCPAddr{IP: net.IPv4(10, 20, 30, 1), Port: 5060},
		readCh: make(chan []byte, 4),
	}
	tr.onWrite = func(raw []byte) {
		req, parseReqErr := imssip.ParseMessage(raw)
		if parseReqErr != nil {
			return
		}
		secClient := req.Header("Security-Client")
		select {
		case inspectedCh <- secClient:
		default:
		}

		var parsed security.Params
		parseErr := parsed.UnmarshalText([]byte(secClient))
		bad := parseErr != nil ||
			len(parsed) != 4 ||
			strings.Contains(secClient, "UDP-enc-tun") ||
			strings.Contains(secClient, "hmac-sha2-256-128")

		var resp imssip.Message
		if bad {
			resp = imssip.NewResponse(400, "Bad header field: security-client")
		} else {
			resp = imssip.NewResponse(403, "Forbidden - REG09 Missing E911")
		}
		resp.Headers.Set("Via", req.Header("Via"))
		resp.Headers.Set("From", req.Header("From"))
		resp.Headers.Set("To", req.Header("To")+";tag=srvtag1")
		resp.Headers.Set("Call-ID", req.Header("Call-ID"))
		resp.Headers.Set("CSeq", req.Header("CSeq"))
		resp.Headers.Set("Content-Length", "0")
		wire, err := resp.MarshalBinary()
		if err == nil {
			tr.readCh <- wire
		}
	}

	testLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stack, err := imssession.Open(imssession.Config{Transport: "tcp", Logger: testLogger}, tr)
	if err != nil {
		t.Fatalf("imssession.Open error: %v", err)
	}
	defer stack.Close()

	reg, err := registration.New(registration.Config{
		Logger:                    testLogger,
		IMEI:                      imei,
		UserAgent:                 "T-Mobile EPSFB-ePDG-IR94-RTT-ussd Samsung/SM-S911U1 UP1A.231005.007",
		IPSecIntegrityAlgorithms:  fallbackCfg.IMS.IPSecIntegrityAlgorithms,
		IPSecEncryptionAlgorithms: fallbackCfg.IMS.IPSecEncryptionAlgorithms,
		IPSecModes:                fallbackCfg.IMS.IPSecModes,
		GeolocationPIDFRegister:   []int{4, 2},
		GeolocationCountry:        "US",
	}, stack, mockRegCard{imsi: "310240123456789", mcc: "310", mnc: "240"})
	if err != nil {
		t.Fatalf("registration.New error: %v", err)
	}
	defer reg.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	regErr := reg.Establish(ctx)
	if regErr == nil || strings.Contains(regErr.Error(), "400 Bad header field: security-client") {
		t.Fatalf("strict P-CSCF rejected Security-Client with 400: err=%v", regErr)
	}
	if !strings.Contains(regErr.Error(), "403") {
		t.Fatalf("expected P-CSCF to accept Security-Client and reach E911 403 check, got: %v", regErr)
	}

	select {
	case hdr := <-inspectedCh:
		if len(hdr) > 520 {
			t.Fatalf("expected compact 4-entry Security-Client (<520 bytes), got %d bytes: %s", len(hdr), hdr)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for captured Security-Client header")
	}

	// Verify US E911 403 translation gives actionable Tello/T-Mobile E911 guidance.
	translated := translateVoWiFiError(regErr, "310-240")
	if !strings.Contains(translated, "E911") || !strings.Contains(translated, "Tello") {
		t.Fatalf("expected Tello E911 guidance for US 403/REG09 error, got: %s", translated)
	}
}

func TestEPDGDisplayAndNorthAmericaPLMNMapping(t *testing.T) {
	if got := mccMncFromIMSI("310240123456789"); got != "310-240" {
		t.Fatalf("mccMncFromIMSI(310240...) = %q, want 310-240", got)
	}
	if got := mccMncFromIMSI("312250123456789"); got != "312-250" {
		t.Fatalf("mccMncFromIMSI(312250...) = %q, want 312-250", got)
	}
	if got := defaultEPDGDisplay("310240123456789"); got != tmobileUSEPDG {
		t.Fatalf("defaultEPDGDisplay(Tello 310-240) = %q, want %q", got, tmobileUSEPDG)
	}
	if got := defaultEPDGDisplay("312250123456789"); got != tmobileUSEPDG {
		t.Fatalf("defaultEPDGDisplay(T-Mobile 312-250) = %q, want %q", got, tmobileUSEPDG)
	}
	if got := defaultEPDGDisplay("310410123456789"); got != attUSEPDG {
		t.Fatalf("defaultEPDGDisplay(AT&T 310-410) = %q, want %q", got, attUSEPDG)
	}
	if got := defaultEPDGDisplay("311480123456789"); got != verizonUSEPDG {
		t.Fatalf("defaultEPDGDisplay(Verizon 311-480) = %q, want %q", got, verizonUSEPDG)
	}
	if got := defaultEPDGDisplay("530240123456789"); got != "epdg.epc.mnc024.mcc530.pub.3gppnetwork.org" {
		t.Fatalf("defaultEPDGDisplay(2degrees 530-24) = %q", got)
	}
	if got := defaultEPDGDisplay("655010123456789"); got != "epdg.epc.mnc001.mcc655.pub.3gppnetwork.org" {
		t.Fatalf("defaultEPDGDisplay(unlisted 655-01) = %q", got)
	}
}

type unlistedPLMNReader struct {
	closed atomic.Bool
}

func (r *unlistedPLMNReader) ListApplications(context.Context) ([]usimcard.Application, error) {
	if r.closed.Load() {
		return nil, errors.New("reader already closed")
	}
	return []usimcard.Application{
		{AID: []byte{0xA0, 0x00, 0x00, 0x00, 0x87, 0x10, 0x02}, Label: "USIM"},
	}, nil
}

func (r *unlistedPLMNReader) FileAttributes(_ context.Context, file usimcard.FileRef) (usimcard.FileAttributes, error) {
	if r.closed.Load() {
		return usimcard.FileAttributes{}, errors.New("reader already closed")
	}
	switch strings.ToUpper(hex.EncodeToString(file.Path)) {
	case "2FE2":
		return usimcard.FileAttributes{FileStructure: simfile.StructureTransparent, FileType: simfile.FileTypeWorkingEF, FileSize: 10}, nil
	case "6F07":
		return usimcard.FileAttributes{FileStructure: simfile.StructureTransparent, FileType: simfile.FileTypeWorkingEF, FileSize: 9}, nil
	case "6FAD":
		return usimcard.FileAttributes{FileStructure: simfile.StructureTransparent, FileType: simfile.FileTypeWorkingEF, FileSize: 4}, nil
	default:
		return usimcard.FileAttributes{}, errors.New("file not found")
	}
}

func (r *unlistedPLMNReader) ReadTransparent(_ context.Context, req usimcard.TransparentRead) ([]byte, error) {
	if r.closed.Load() {
		return nil, errors.New("reader already closed")
	}
	switch strings.ToUpper(hex.EncodeToString(req.File.Path)) {
	case "2FE2":
		return []byte{0x98, 0x68, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xF0}, nil
	case "6F07":
		// Unlisted test PLMN 001-01 (IMSI 001010123456789)
		return []byte{0x08, 0x09, 0x10, 0x10, 0x10, 0x32, 0x54, 0x76, 0x98}, nil
	case "6FAD":
		return []byte{0x00, 0x00, 0x00, 0x02}, nil
	default:
		return nil, errors.New("file not found")
	}
}

func (r *unlistedPLMNReader) ReadRecord(context.Context, usimcard.RecordRead) ([]byte, error) {
	return nil, errors.New("not found")
}

func (r *unlistedPLMNReader) Authenticate3G(context.Context, usimcard.AuthenticateRequest) ([]byte, error) {
	return nil, errors.New("unused in config probe")
}

func (r *unlistedPLMNReader) SMSPPDownload(context.Context, usimcard.SMSPPDownloadRequest) (usimcard.SMSPPDownloadResponse, error) {
	return usimcard.SMSPPDownloadResponse{}, errors.New("unused")
}

func (r *unlistedPLMNReader) Close() error {
	r.closed.Store(true)
	return nil
}

func TestUnlistedCarrierFallbackPreservesSIMReaderAndAppliesTS33203IPSec(t *testing.T) {
	imei := resolveDeviceIMEI("353918115845943")
	rawReader := &unlistedPLMNReader{}

	// Pass 1: primary config detects unlisted 001-01 PLMN without closing underlying SIM reader.
	cfg1, err := buildIMSClientConfig(model.VoWiFiConfig{EPDG: "127.0.0.1:1"}, imei)
	if err != nil {
		t.Fatal(err)
	}
	client1, err := ims.New(nonClosingUSIMReader{Reader: rawReader}, cfg1)
	if err != nil {
		t.Fatal(err)
	}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel1()
	err1 := client1.Connect(ctx1)
	_ = client1.Close()
	if !isMissingCarrierProfileIPSecError(err1) {
		t.Fatalf("expected missing carrier profile IPsec trigger for unlisted 001-01, got: %v", err1)
	}
	if rawReader.closed.Load() {
		t.Fatal("expected nonClosingUSIMReader to preserve underlying SIM reader across fallback rebuild")
	}

	// Pass 2: fallback config passes SIM setup & normalization cleanly on the preserved reader
	// (only failing later when dialing unreachable 127.0.0.1:1 IKE UDP endpoint).
	cfg2, err := buildIMSClientConfigWithFallback(model.VoWiFiConfig{EPDG: "invalid.epdg.invalid"}, imei, true)
	if err != nil {
		t.Fatal(err)
	}
	client2, err := ims.New(nonClosingUSIMReader{Reader: rawReader}, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	err2 := client2.Connect(ctx2)
	_ = client2.Close()
	if isMissingCarrierProfileIPSecError(err2) {
		t.Fatalf("fallback config must not fail with missing IPsec algorithms: %v", err2)
	}
	if rawReader.closed.Load() {
		t.Fatal("expected underlying SIM reader to remain open until Manager calls rawReader.Close()")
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

type stubVoWiFiStore struct {
	mu           sync.Mutex
	dev          model.Device
	cfg          model.VoWiFiConfig
	hasCfg       bool
	keepaliveRun bool
	lastStatus   string
}

func (s *stubVoWiFiStore) Devices() []model.Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []model.Device{s.dev}
}

func (s *stubVoWiFiStore) FindDevice(id string) (model.Device, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == s.dev.ID || id == s.dev.DeviceID {
		return s.dev, true
	}
	return model.Device{}, false
}

func (s *stubVoWiFiStore) VoWiFiConfigs() []model.VoWiFiConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasCfg {
		return nil
	}
	return []model.VoWiFiConfig{s.cfg}
}

func (s *stubVoWiFiStore) FindVoWiFiConfig(deviceID string) (model.VoWiFiConfig, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasCfg && s.cfg.DeviceID == deviceID {
		return s.cfg, true
	}
	return model.VoWiFiConfig{}, false
}

func (s *stubVoWiFiStore) UpsertVoWiFiConfig(req model.VoWiFiConfig) (model.VoWiFiConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = req
	s.hasCfg = true
	return req, nil
}

func (s *stubVoWiFiStore) UpdateDeviceVoWiFiRuntime(_ string, status, _ string) {
	s.mu.Lock()
	s.lastStatus = status
	s.mu.Unlock()
}

func (s *stubVoWiFiStore) CallRecords(string) []model.CallRecord { return nil }
func (s *stubVoWiFiStore) NextCallID() string                    { return "call-1" }
func (s *stubVoWiFiStore) SaveCallRecord(rec model.CallRecord) model.CallRecord {
	return rec
}
func (s *stubVoWiFiStore) AppendCallTranscript(string, model.CallTranscriptSegment) (model.CallRecord, bool) {
	return model.CallRecord{}, false
}
func (s *stubVoWiFiStore) DeleteCallRecord(string) error { return nil }
func (s *stubVoWiFiStore) CallTranslationConfig() model.CallTranslationConfig {
	return model.CallTranslationConfig{}
}
func (s *stubVoWiFiStore) EmitTransientEvent(string, interface{}) {}
func (s *stubVoWiFiStore) HasActiveKeepaliveRun(string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keepaliveRun
}
func (s *stubVoWiFiStore) StoreTerminalSMS(req model.TerminalSMSRequest) (model.SMSMessage, bool, error) {
	return model.SMSMessage{DeviceID: req.DeviceID, ICCID: req.ICCID}, true, nil
}
func (s *stubVoWiFiStore) StoreTerminalLogs(model.TerminalLogRequest) error { return nil }

func TestRegisteredClientAndReconcileEnforceDeviceOnlineAndICCIDMatch(t *testing.T) {
	st := &stubVoWiFiStore{
		dev: model.Device{
			ID:       "dev-100",
			DeviceID: "c3-test-slot1",
			Status:   "online",
			ICCID:    "8901000000000000001F",
		},
		cfg:    model.VoWiFiConfig{DeviceID: "dev-100", Enabled: true},
		hasCfg: true,
	}
	mgr := NewManager(st, nil)
	dummyClient := &ims.Client{}
	canceled := false
	runner := &deviceRunner{
		deviceRecID: "dev-100",
		terminalID:  "c3-test-slot1",
		authICCID:   "8901000000000000001",
		client:      dummyClient,
		running:     true,
		cancelFn:    func() { canceled = true },
		state: model.VoWiFiStateSnapshot{
			DeviceID: "dev-100",
			Status:   "registered",
			Active:   true,
		},
	}
	mgr.runners["dev-100"] = runner

	// Normalized trailing-'F' ICCID matches while online.
	if got := mgr.registeredClientForDevice("dev-100"); got != dummyClient {
		t.Fatalf("expected active registered client while online with matching ICCID, got %v", got)
	}

	// Switching device ICCID immediately disqualifies the old IMS client from being used for SMS/Voice.
	st.mu.Lock()
	st.dev.ICCID = "8901000000000000002"
	st.keepaliveRun = true
	st.mu.Unlock()
	if got := mgr.registeredClientForDevice("dev-100"); got != nil {
		t.Fatalf("expected nil client when device ICCID switched to another profile, got %v", got)
	}

	// Clear uninitialized zero-struct ims.Client pointer before invoking stopRunner lifecycle teardown.
	runner.mu.Lock()
	runner.client = nil
	runner.mu.Unlock()

	// handleProfileSwitched synchronously tears down the old runner and suppresses reconnect during active keepalive.
	mgr.handleProfileSwitched("c3-test-slot1", "8901000000000000002")
	runner.mu.Lock()
	stillActive := runner.state.Active || runner.running || runner.client != nil || runner.authICCID != ""
	runner.mu.Unlock()
	if !canceled || stillActive {
		t.Fatalf("expected handleProfileSwitched to tear down runner synchronously: canceled=%v stillActive=%v", canceled, stillActive)
	}

	// Re-arm runner and simulate physical modem going offline: reconcileEnabledConfigs must tear down the tunnel.
	canceledOff := false
	runner.mu.Lock()
	runner.running = true
	runner.authICCID = "8901000000000000002"
	runner.cancelFn = func() { canceledOff = true }
	runner.state.Active = true
	runner.state.Status = "registered"
	runner.mu.Unlock()

	st.mu.Lock()
	st.dev.Status = "offline"
	st.keepaliveRun = false
	st.mu.Unlock()

	mgr.reconcileEnabledConfigs()
	runner.mu.Lock()
	afterOffActive := runner.state.Active || runner.running || runner.client != nil
	afterOffStatus := runner.state.Status
	runner.mu.Unlock()
	if !canceledOff || afterOffActive || afterOffStatus != "offline" {
		t.Fatalf("expected offline device to stop VoWiFi tunnel: canceled=%v active=%v status=%q", canceledOff, afterOffActive, afterOffStatus)
	}
}
