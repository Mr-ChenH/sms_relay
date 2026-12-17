package vowifi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sms-forwarding/server/api/internal/model"
)

const (
	vadPreRollFrames      = 12    // 240ms pre-roll before speech onset
	vadOverlapFrames      = 8     // 160ms overlap preserved on max-length split
	vadSoftOverlapFrames  = 6     // 120ms overlap preserved on soft breath-pause split
	vadMinSpeechFrames    = 10    // 200ms minimum voiced speech (catches short prompts & PCMU words)
	vadEndSilenceFrames   = 22    // 440ms silence flush for short phrases / spoken digit sequences ("4... 8... 2... 9")
	vadFastEndSilence     = 16    // 320ms silence flush once >=1.0s of speech is buffered
	vadFastSpeechFrames   = 50    // 1.0s speech threshold enabling 320ms flush
	vadSoftSplitFrames    = 115   // 2.3s clause threshold enabling natural inter-clause breath split
	vadSoftSplitSilence   = 10    // 200ms true silence triggers clean clause split after 2.3s
	vadMaxUtteranceFrame  = 200   // 4.0s hard cap so non-stop IVR menus output continuously without waiting
	vadFirstInterimFrames = 65    // 1.3s active duration before first rolling draft preview
	vadNextInterimFrames  = 85    // 1.7s interval between rolling draft updates
	vadSpeechRMSThresh    = 145.0 // ~-47 dBFS onset floor to capture G.711 PCMU telephony IVR audio cleanly
	vadSustainRatio       = 0.62  // hysteresis sustain ratio (~90 RMS) so soft syllables never fragment speech
	vadIdleNoiseCap       = 140.0 // normal idle frames cannot ratchet noiseFloor into speech levels
	vadMaxNoiseFloor      = 900.0 // ceiling only reachable via 4s zero-modulation flat line-hiss calibration
	streamDeltaMinGap     = 45 * time.Millisecond
	prewarmCooldown       = 45 * time.Second
)

type vadUtterance struct {
	Seq       uint64
	OnsetTime time.Time
	PCM       []byte
	Interim   bool
}

// encodePCM16ToWAV wraps raw 16-bit signed little-endian mono PCM into a standard 44-byte WAV container.
func encodePCM16ToWAV(pcm []byte, sampleRate int) []byte {
	if sampleRate <= 0 {
		sampleRate = BrowserSampleRate
	}
	const numChannels = 1
	const bitsPerSample = 16
	byteRate := uint32(sampleRate * numChannels * bitsPerSample / 8)
	blockAlign := uint16(numChannels * bitsPerSample / 8)
	dataLen := uint32(len(pcm))

	out := make([]byte, 44+len(pcm))
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], 36+dataLen)
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(out[22:24], numChannels)
	binary.LittleEndian.PutUint32(out[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:32], byteRate)
	binary.LittleEndian.PutUint16(out[32:34], blockAlign)
	binary.LittleEndian.PutUint16(out[34:36], bitsPerSample)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], dataLen)
	copy(out[44:], pcm)
	return out
}

func pcm16FrameRMS(frame []byte) float64 {
	n := len(frame) / 2
	if n == 0 {
		return 0
	}
	var sumSq float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(frame[i*2 : i*2+2])))
		sumSq += s * s
	}
	return math.Sqrt(sumSq / float64(n))
}

// vadChunker segments a stream of 20ms PCM16LE frames into low-latency spoken clauses
// using an adaptive noise floor, natural breath-pause splitting, and rolling interim snapshots.
type vadChunker struct {
	preRoll        [][]byte
	recentFrames   [][]byte
	noiseFloor     float64
	active         bool
	seq            uint64
	onsetTime      time.Time
	lastInterimAt  int
	speechFrames   int
	silenceFrames  int
	totalFrames    int
	measuredFrames int
	sumRMS         float64
	minRMS         float64
	maxRMS         float64
	buf            bytes.Buffer
}

func (v *vadChunker) speechThreshold() float64 {
	thresh := vadSpeechRMSThresh
	if v.noiseFloor > 0 {
		adaptive := v.noiseFloor * 1.9
		if adaptive > thresh {
			thresh = adaptive
		}
	}
	return thresh
}

func (v *vadChunker) sustainThreshold() float64 {
	sustain := v.speechThreshold() * vadSustainRatio
	if sustain < 85.0 {
		sustain = 85.0
	}
	return sustain
}

// updateNoiseFloor tracks idle comfort noise without allowing soft speech syllables
// to ratchet the threshold upward and deafen the VAD on G.711 PCMU calls.
func (v *vadChunker) updateNoiseFloor(rms float64) {
	if rms <= 0 {
		return
	}
	if v.noiseFloor == 0 {
		v.noiseFloor = math.Min(rms, vadIdleNoiseCap)
		return
	}
	if rms < v.noiseFloor {
		// Fast downward decay during genuine quiet gaps
		v.noiseFloor = v.noiseFloor*0.72 + rms*0.28
		return
	}
	// Bounded upward adaptation on idle line only (never exceeds vadIdleNoiseCap unless flat-hiss calibrated)
	if v.noiseFloor < vadIdleNoiseCap {
		capped := math.Min(rms, vadIdleNoiseCap)
		v.noiseFloor = math.Min(vadIdleNoiseCap, v.noiseFloor*0.96+capped*0.04)
	}
}

func (v *vadChunker) PushFrame(frame []byte) []byte {
	if u := v.pushUtterance(frame); u != nil {
		return u.PCM
	}
	return nil
}

func (v *vadChunker) Flush() []byte {
	if u := v.flushUtterance(); u != nil {
		return u.PCM
	}
	return nil
}

func (v *vadChunker) pushUtterance(frame []byte) *vadUtterance {
	if len(frame) == 0 {
		return nil
	}
	rms := pcm16FrameRMS(frame)

	if !v.active {
		if rms >= v.speechThreshold() {
			v.active = true
			v.seq++
			v.onsetTime = time.Now()
			v.lastInterimAt = 0
			v.speechFrames = 1
			v.silenceFrames = 0
			v.totalFrames = 0
			v.measuredFrames = 1
			v.sumRMS = rms
			v.minRMS = rms
			v.maxRMS = rms
			v.buf.Reset()
			v.recentFrames = v.recentFrames[:0]
			for _, pr := range v.preRoll {
				v.buf.Write(pr)
				v.totalFrames++
			}
			v.preRoll = v.preRoll[:0]
			v.buf.Write(frame)
			v.totalFrames++
			v.recentFrames = append(v.recentFrames, append([]byte(nil), frame...))
			return nil
		}
		v.updateNoiseFloor(rms)
		cp := append([]byte(nil), frame...)
		v.preRoll = append(v.preRoll, cp)
		if len(v.preRoll) > vadPreRollFrames {
			v.preRoll = v.preRoll[len(v.preRoll)-vadPreRollFrames:]
		}
		return nil
	}

	voiced := rms >= v.sustainThreshold()
	v.buf.Write(frame)
	v.totalFrames++
	v.measuredFrames++
	v.sumRMS += rms
	if rms < v.minRMS {
		v.minRMS = rms
	}
	if rms > v.maxRMS {
		v.maxRMS = rms
	}
	v.recentFrames = append(v.recentFrames, append([]byte(nil), frame...))
	if len(v.recentFrames) > vadOverlapFrames {
		v.recentFrames = v.recentFrames[len(v.recentFrames)-vadOverlapFrames:]
	}
	if voiced {
		v.speechFrames++
		v.silenceFrames = 0
	} else {
		v.silenceFrames++
	}

	endSilence := vadEndSilenceFrames
	if v.speechFrames >= vadFastSpeechFrames {
		endSilence = vadFastEndSilence
	}
	if v.silenceFrames >= endSilence {
		return v.flushLocked(0, false)
	}
	// Soft clause split: once >=3.2s is buffered, a 260ms inter-clause breath pause splits cleanly
	// while keeping 120ms overlap so initial plosives of the next clause are never clipped.
	if v.totalFrames >= vadSoftSplitFrames && v.speechFrames >= vadMinSpeechFrames && v.silenceFrames >= vadSoftSplitSilence {
		return v.flushLocked(vadSoftOverlapFrames, false)
	}
	if v.totalFrames >= vadMaxUtteranceFrame {
		return v.flushLocked(vadOverlapFrames, true)
	}
	return nil
}

// peekInterim snapshots an in-progress utterance so the UI can display live rolling draft subtitles
// while the remote speaker is still talking.
func (v *vadChunker) peekInterim() *vadUtterance {
	if !v.active || v.speechFrames < 28 {
		return nil
	}
	// Skip zero-modulation flat constant hiss before calibrated
	if v.measuredFrames > 40 {
		avgRMS := v.sumRMS / float64(v.measuredFrames)
		if avgRMS < 900 && (v.maxRMS-v.minRMS) < 45 {
			return nil
		}
	}
	due := false
	if v.lastInterimAt == 0 {
		due = v.totalFrames >= vadFirstInterimFrames
	} else {
		due = (v.totalFrames - v.lastInterimAt) >= vadNextInterimFrames
	}
	if !due {
		return nil
	}
	v.lastInterimAt = v.totalFrames
	cp := append([]byte(nil), v.buf.Bytes()...)
	return &vadUtterance{
		Seq:       v.seq,
		OnsetTime: v.onsetTime,
		PCM:       cp,
		Interim:   true,
	}
}

func (v *vadChunker) flushUtterance() *vadUtterance {
	if !v.active {
		return nil
	}
	return v.flushLocked(0, false)
}

func (v *vadChunker) flushLocked(overlapFrames int, hitMaxCap bool) *vadUtterance {
	seq := v.seq
	onset := v.onsetTime
	speech := v.speechFrames
	measured := v.measuredFrames
	avgRMS := 0.0
	if measured > 0 {
		avgRMS = v.sumRMS / float64(measured)
	}
	rmsSpread := v.maxRMS - v.minRMS
	raw := append([]byte(nil), v.buf.Bytes()...)

	// Preserve a short overlap in preRoll when splitting continuous speech at soft or hard boundaries.
	v.preRoll = v.preRoll[:0]
	if overlapFrames > 0 && len(v.recentFrames) > 0 {
		keep := v.recentFrames
		if len(keep) > overlapFrames {
			keep = keep[len(keep)-overlapFrames:]
		}
		v.preRoll = append(v.preRoll, keep...)
	}
	v.recentFrames = v.recentFrames[:0]
	v.active = false
	v.lastInterimAt = 0
	v.speechFrames = 0
	v.silenceFrames = 0
	v.totalFrames = 0
	v.measuredFrames = 0
	v.sumRMS = 0
	v.minRMS = 0
	v.maxRMS = 0
	v.buf.Reset()

	// Detect flat zero-modulation constant line noise that hit the max cap: calibrate noiseFloor and discard.
	if hitMaxCap && avgRMS < 900 && rmsSpread < 45 {
		v.noiseFloor = math.Min(vadMaxNoiseFloor, avgRMS)
		return nil
	}
	if speech < vadMinSpeechFrames || len(raw) == 0 {
		return nil
	}
	return &vadUtterance{
		Seq:       seq,
		OnsetTime: onset,
		PCM:       raw,
		Interim:   false,
	}
}

var (
	translationTransportMu   sync.Mutex
	translationTransportPool = make(map[string]*http.Transport)
	translationPrewarmLast   = make(map[string]time.Time)
)

func sharedTranslationTransport(proxyURL string) (*http.Transport, error) {
	key := strings.TrimSpace(proxyURL)
	var parsed *url.URL
	if key != "" {
		var err error
		parsed, err = url.Parse(key)
		if err != nil {
			return nil, fmt.Errorf("翻译代理地址格式无效: %w", err)
		}
	}

	translationTransportMu.Lock()
	defer translationTransportMu.Unlock()
	if tr, ok := translationTransportPool[key]; ok {
		return tr, nil
	}
	if len(translationTransportPool) >= 8 {
		for k, old := range translationTransportPool {
			old.CloseIdleConnections()
			delete(translationTransportPool, k)
			break
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 24
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 90 * time.Second
	tr.TLSHandshakeTimeout = 6 * time.Second
	tr.ForceAttemptHTTP2 = true
	if parsed != nil {
		tr.Proxy = http.ProxyURL(parsed)
	}
	translationTransportPool[key] = tr
	return tr, nil
}

func isLocalOrPrivateEndpoint(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".internal") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return false
}

func effectiveProxyForEndpoint(targetURL, proxyURL string) string {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" || isLocalOrPrivateEndpoint(targetURL) {
		return ""
	}
	return trimmed
}

func buildTranslationHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	tr, err := sharedTranslationTransport(proxyURL)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, nil
}

func buildEndpointHTTPClient(targetURL, proxyURL string, timeout time.Duration) (*http.Client, error) {
	return buildTranslationHTTPClient(effectiveProxyForEndpoint(targetURL, proxyURL), timeout)
}

func resolveProviderEndpointClients(cfg model.CallTranslationConfig, asrTimeout, chatTimeout time.Duration) (asrClient, chatClient *http.Client, err error) {
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), "gemini") {
		base := strings.TrimRight(strings.TrimSpace(cfg.GeminiBaseURL), "/")
		if base == "" {
			base = "https://generativelanguage.googleapis.com"
		}
		c, err := buildEndpointHTTPClient(base, cfg.ProxyURL, chatTimeout)
		return c, c, err
	}
	asrBase := strings.TrimRight(strings.TrimSpace(cfg.OpenAIBaseURL), "/")
	if asrBase == "" {
		asrBase = "https://api.openai.com/v1"
	}
	chatBase := strings.TrimRight(strings.TrimSpace(cfg.ChatBaseURL), "/")
	if chatBase == "" {
		chatBase = asrBase
	}
	asrClient, err = buildEndpointHTTPClient(asrBase, cfg.ProxyURL, asrTimeout)
	if err != nil {
		return nil, nil, err
	}
	chatClient, err = buildEndpointHTTPClient(chatBase, cfg.ProxyURL, chatTimeout)
	if err != nil {
		return nil, nil, err
	}
	return asrClient, chatClient, nil
}

// PrewarmCallTranslation establishes warm TCP+TLS+HTTP/2 connections in the shared transport pool
// during call dialing/ringing so the first spoken sentence incurs zero handshake latency.
func PrewarmCallTranslation(parent context.Context, cfg model.CallTranslationConfig) {
	if ValidateCallTranslationConfig(cfg) != nil {
		return
	}
	type prewarmTarget struct {
		url        string
		headerName string
		headerVal  string
	}
	var targets []prewarmTarget
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), "gemini") {
		base := strings.TrimRight(strings.TrimSpace(cfg.GeminiBaseURL), "/")
		if base == "" {
			base = "https://generativelanguage.googleapis.com"
		}
		targets = append(targets, prewarmTarget{
			url:        base + "/v1beta/models",
			headerName: "x-goog-api-key",
			headerVal:  strings.TrimSpace(cfg.GeminiAPIKey),
		})
	} else {
		asrBase := strings.TrimRight(strings.TrimSpace(cfg.OpenAIBaseURL), "/")
		if asrBase == "" {
			asrBase = "https://api.openai.com/v1"
		}
		asrKey := strings.TrimSpace(cfg.OpenAIAPIKey)
		targets = append(targets, prewarmTarget{
			url:        asrBase + "/models",
			headerName: "Authorization",
			headerVal:  "Bearer " + asrKey,
		})
		if chatBase := strings.TrimRight(strings.TrimSpace(cfg.ChatBaseURL), "/"); chatBase != "" && !strings.EqualFold(chatBase, asrBase) {
			chatKey := strings.TrimSpace(cfg.ChatAPIKey)
			if chatKey == "" {
				chatKey = asrKey
			}
			targets = append(targets, prewarmTarget{
				url:        chatBase + "/models",
				headerName: "Authorization",
				headerVal:  "Bearer " + chatKey,
			})
		}
	}
	now := time.Now()
	for _, target := range targets {
		effProxy := effectiveProxyForEndpoint(target.url, cfg.ProxyURL)
		cacheKey := effProxy + "|" + target.url
		translationTransportMu.Lock()
		if last, ok := translationPrewarmLast[cacheKey]; ok && now.Sub(last) < prewarmCooldown {
			translationTransportMu.Unlock()
			continue
		}
		if len(translationPrewarmLast) >= 32 {
			for k := range translationPrewarmLast {
				delete(translationPrewarmLast, k)
				break
			}
		}
		translationPrewarmLast[cacheKey] = now
		translationTransportMu.Unlock()

		go func(t prewarmTarget, pxy string) {
			client, err := buildTranslationHTTPClient(pxy, 4*time.Second)
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(parent, 4*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodHead, t.url, nil)
			if err != nil {
				return
			}
			if t.headerName != "" && t.headerVal != "" {
				req.Header.Set(t.headerName, t.headerVal)
			}
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}(target, effProxy)
	}
}

func ValidateCallTranslationConfig(cfg model.CallTranslationConfig) error {
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "gemini":
		if strings.TrimSpace(cfg.GeminiAPIKey) == "" {
			return errors.New("请先在「实时翻译」标签页配置 Gemini API Key")
		}
	default:
		if strings.TrimSpace(cfg.OpenAIAPIKey) == "" {
			return errors.New("请先在「实时翻译」标签页配置 OpenAI 兼容 API Key")
		}
	}
	return nil
}

func targetLanguageLabel(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "", "zh", "zh-cn", "zh_cn", "zh-hans":
		return "简体中文"
	case "zh-tw", "zh_tw", "zh-hant":
		return "繁体中文"
	case "en", "en-us", "en-gb":
		return "English"
	case "ja", "jp":
		return "日本語"
	case "ko", "kr":
		return "한국어"
	default:
		return code
	}
}

func isLikelyASRHallucination(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(strings.Trim(trimmed, ".!?,。！？，… "))
	if lower == "" {
		return true
	}
	switch lower {
	case "thank you", "thanks", "thanks for watching", "thank you for watching",
		"you", "bye", "bye-bye", "goodbye", "subtitles by", "amara.org",
		"music", "[music]", "(music)", "silence", "[silence]", "谢谢观看", "感谢观看":
		return true
	}
	return false
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

// parseGeminiBilingualStream incrementally extracts ORIG / TRAN lines (or fallback JSON) from
// partial or complete Gemini output during SSE streaming.
func parseGeminiBilingualStream(raw string) (orig string, trans string, isNone bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		} else {
			return "", "", true
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	if s == "" {
		return "", "", true
	}
	upper := strings.ToUpper(s)
	if upper == "NONE" || (len(upper) <= 4 && strings.HasPrefix("NONE", upper)) {
		return "", "", true
	}

	// Support JSON fallback if a model or proxy returns {"original":...,"translated":...}
	if strings.HasPrefix(s, "{") {
		var parsed struct {
			Original   string `json:"original"`
			Translated string `json:"translated"`
		}
		if err := json.Unmarshal([]byte(extractJSONObject(s)), &parsed); err == nil {
			o := strings.TrimSpace(parsed.Original)
			t := strings.TrimSpace(parsed.Translated)
			if o == "" && t == "" {
				return "", "", true
			}
			return o, t, false
		}
		return "", "", false
	}

	// Incremental two-line format:
	// ORIG: <verbatim transcript>
	// TRAN: <translation>
	origIdx := strings.Index(upper, "ORIG:")
	tranIdx := -1
	if idx := strings.Index(upper, "\nTRAN:"); idx >= 0 {
		tranIdx = idx + 1
	} else if strings.HasPrefix(upper, "TRAN:") {
		tranIdx = 0
	}

	if origIdx >= 0 {
		origStart := origIdx + len("ORIG:")
		if tranIdx > origIdx {
			orig = strings.TrimSpace(s[origStart:tranIdx])
			trans = strings.TrimSpace(s[tranIdx+len("TRAN:"):])
		} else {
			// Guard against trailing partial "\nTR" before "TRAN:" finishes streaming
			candidate := s[origStart:]
			if nl := strings.LastIndexByte(candidate, '\n'); nl >= 0 {
				tailUpper := strings.ToUpper(strings.TrimSpace(candidate[nl+1:]))
				if tailUpper != "" && strings.HasPrefix("TRAN:", tailUpper) {
					candidate = candidate[:nl]
				}
			}
			orig = strings.TrimSpace(candidate)
		}
		if strings.EqualFold(orig, "NONE") {
			orig = ""
		}
		if strings.EqualFold(trans, "NONE") {
			trans = ""
		}
		if orig == "" && trans == "" {
			return "", "", true
		}
		return orig, trans, false
	}

	if tranIdx >= 0 {
		trans = strings.TrimSpace(s[tranIdx+len("TRAN:"):])
		return "", trans, trans == ""
	}

	// Suppress incomplete prefix tokens like "OR" / "ORI" before "ORIG:" arrives
	if len(upper) < 5 && strings.HasPrefix("ORIG:", upper) {
		return "", "", true
	}
	return s, "", false
}

func translateAudioSegment(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	wavData []byte,
	recentContext []string,
) (string, string, error) {
	return translateAudioSegmentStreaming(ctx, client, cfg, wavData, recentContext, nil)
}

func translateAudioSegmentStreaming(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	wavData []byte,
	recentContext []string,
	onDelta func(orig, trans string),
) (string, string, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), "gemini") {
		if onDelta != nil {
			return translateWAVWithGeminiStreaming(ctx, client, cfg, wavData, recentContext, onDelta)
		}
		return translateWAVWithGemini(ctx, client, cfg, wavData, recentContext)
	}
	return translateWAVWithOpenAIStreaming(ctx, client, cfg, wavData, recentContext, onDelta)
}

type geminiCandidateEnvelope struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text    string `json:"text"`
				Thought bool   `json:"thought"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
}

func extractNonThoughtGeminiText(env geminiCandidateEnvelope) string {
	if len(env.Candidates) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, p := range env.Candidates[0].Content.Parts {
		if p.Thought {
			continue
		}
		sb.WriteString(p.Text)
	}
	return sb.String()
}

func buildGeminiGenerationConfig(modelName string, jsonMode bool) map[string]interface{} {
	genCfg := map[string]interface{}{
		"temperature": 0.1,
	}
	if jsonMode {
		genCfg["responseMimeType"] = "application/json"
	}
	// Disable thinking tokens on Gemini 2.5 Flash variants to minimize live subtitle latency and cost.
	lower := strings.ToLower(modelName)
	if strings.Contains(lower, "2.5-flash") || strings.Contains(lower, "flash-lite") {
		genCfg["thinkingConfig"] = map[string]int{"thinkingBudget": 0}
	}
	return genCfg
}

func callGeminiGenerate(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	parts []map[string]interface{},
	jsonMode bool,
) (string, string, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.GeminiBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://generativelanguage.googleapis.com"
	}
	modelName := strings.TrimSpace(cfg.GeminiModel)
	if modelName == "" {
		modelName = "gemini-2.5-flash"
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", baseURL, url.PathEscape(modelName))

	reqPayload := map[string]interface{}{
		"contents": []map[string]interface{}{
			{
				"role":  "user",
				"parts": parts,
			},
		},
		"generationConfig": buildGeminiGenerationConfig(modelName, jsonMode),
	}
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return "", modelName, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", modelName, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", strings.TrimSpace(cfg.GeminiAPIKey))

	resp, err := client.Do(req)
	if err != nil {
		return "", modelName, fmt.Errorf("Gemini 请求失败: %w", err)
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", modelName, fmt.Errorf("Gemini HTTP %d: %s", resp.StatusCode, compactAPIError(respBytes))
	}

	var gemResp geminiCandidateEnvelope
	if err := json.Unmarshal(respBytes, &gemResp); err != nil {
		return "", modelName, fmt.Errorf("解析 Gemini 响应失败: %w", err)
	}
	return strings.TrimSpace(extractNonThoughtGeminiText(gemResp)), modelName, nil
}

func callGeminiStream(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	parts []map[string]interface{},
	onAccumulated func(text string),
) (string, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.GeminiBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://generativelanguage.googleapis.com"
	}
	modelName := strings.TrimSpace(cfg.GeminiModel)
	if modelName == "" {
		modelName = "gemini-2.5-flash"
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:streamGenerateContent?alt=sse", baseURL, url.PathEscape(modelName))

	reqPayload := map[string]interface{}{
		"contents": []map[string]interface{}{
			{
				"role":  "user",
				"parts": parts,
			},
		},
		"generationConfig": buildGeminiGenerationConfig(modelName, false),
	}
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("x-goog-api-key", strings.TrimSpace(cfg.GeminiAPIKey))

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Gemini 流式请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return "", fmt.Errorf("Gemini HTTP %d: %s", resp.StatusCode, compactAPIError(respBytes))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "text/event-stream") {
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		trimmed := bytes.TrimSpace(respBytes)
		var acc strings.Builder
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var arr []geminiCandidateEnvelope
			if err := json.Unmarshal(trimmed, &arr); err != nil {
				return "", fmt.Errorf("解析 Gemini 响应数组失败: %w", err)
			}
			for _, item := range arr {
				acc.WriteString(extractNonThoughtGeminiText(item))
			}
		} else {
			var single geminiCandidateEnvelope
			if err := json.Unmarshal(trimmed, &single); err != nil {
				return "", fmt.Errorf("解析 Gemini 响应失败: %w", err)
			}
			acc.WriteString(extractNonThoughtGeminiText(single))
		}
		full := strings.TrimSpace(acc.String())
		if onAccumulated != nil && full != "" {
			onAccumulated(full)
		}
		return full, nil
	}

	reader := bufio.NewReaderSize(resp.Body, 32*1024)
	var acc strings.Builder
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if payload == "[DONE]" {
					break
				}
				if payload != "" {
					var chunk geminiCandidateEnvelope
					if json.Unmarshal([]byte(payload), &chunk) == nil {
						if piece := extractNonThoughtGeminiText(chunk); piece != "" {
							acc.WriteString(piece)
							if onAccumulated != nil {
								onAccumulated(acc.String())
							}
						}
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return acc.String(), fmt.Errorf("读取 Gemini 流失败: %w", readErr)
		}
	}
	return strings.TrimSpace(acc.String()), nil
}

func translateWAVWithGeminiStreaming(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	wavData []byte,
	recentContext []string,
	onDelta func(orig, trans string),
) (string, string, error) {
	dstLabel := targetLanguageLabel(cfg.TargetLanguage)
	srcHint := "auto-detect"
	if s := strings.TrimSpace(cfg.SourceLanguage); s != "" && !strings.EqualFold(s, "auto") {
		srcHint = s
	}
	ctxHint := ""
	if len(recentContext) > 0 {
		ctxHint = "\nPrevious lines for context:\n" + strings.Join(recentContext, "\n")
	}
	prompt := fmt.Sprintf(
		`Listen to this phone call / IVR audio segment (expected source language: %s).
Transcribe accurately and translate naturally into %s.
Preserve all phone numbers, verification codes, amounts, and IVR keypad menu options (e.g. "按 1 查询余额").
If the audio is only silence, ringtone, beep, or unintelligible noise, output ONLY:
NONE
Otherwise output ONLY two lines in this exact plain-text format (no markdown, no extra text):
ORIG: <verbatim transcript>
TRAN: <%s translation>%s`,
		srcHint, dstLabel, dstLabel, ctxHint,
	)

	parts := []map[string]interface{}{
		{"text": prompt},
		{
			"inline_data": map[string]string{
				"mime_type": "audio/wav",
				"data":      base64.StdEncoding.EncodeToString(wavData),
			},
		},
	}

	rawText, err := callGeminiStream(ctx, client, cfg, parts, func(acc string) {
		if onDelta == nil {
			return
		}
		orig, trans, isNone := parseGeminiBilingualStream(acc)
		if isNone || (orig == "" && trans == "") {
			return
		}
		if isLikelyASRHallucination(orig) && trans == "" {
			return
		}
		onDelta(orig, trans)
	})
	if err != nil {
		return "", "", err
	}
	orig, trans, isNone := parseGeminiBilingualStream(rawText)
	if isNone || (isLikelyASRHallucination(orig) && trans == "") {
		return "", "", nil
	}
	if isLikelyASRHallucination(orig) {
		return "", "", nil
	}
	return orig, trans, nil
}

func translateWAVWithGemini(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	wavData []byte,
	recentContext []string,
) (string, string, error) {
	dstLabel := targetLanguageLabel(cfg.TargetLanguage)
	srcHint := "auto-detect"
	if s := strings.TrimSpace(cfg.SourceLanguage); s != "" && !strings.EqualFold(s, "auto") {
		srcHint = s
	}
	ctxHint := ""
	if len(recentContext) > 0 {
		ctxHint = "\nPrevious call lines for context:\n" + strings.Join(recentContext, "\n")
	}
	prompt := fmt.Sprintf(
		`Listen to this phone call / IVR audio segment (expected source language: %s).
Transcribe accurately and translate naturally into %s.
Preserve all phone numbers, verification codes, amounts, and IVR keypad menu options (e.g. "按 1 查询余额").
If the audio is only silence, ringtone, beep, or unintelligible noise, return {"original":"","translated":""}.
Respond ONLY with valid JSON: {"original":"<verbatim transcript>","translated":"<%s translation>"}.%s`,
		srcHint, dstLabel, dstLabel, ctxHint,
	)

	parts := []map[string]interface{}{
		{"text": prompt},
		{
			"inline_data": map[string]string{
				"mime_type": "audio/wav",
				"data":      base64.StdEncoding.EncodeToString(wavData),
			},
		},
	}
	rawText, _, err := callGeminiGenerate(ctx, client, cfg, parts, true)
	if err != nil {
		return "", "", err
	}
	if rawText == "" {
		return "", "", nil
	}
	var parsed struct {
		Original   string `json:"original"`
		Translated string `json:"translated"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(rawText)), &parsed); err != nil {
		if isLikelyASRHallucination(rawText) {
			return "", "", nil
		}
		return rawText, rawText, nil
	}
	orig := strings.TrimSpace(parsed.Original)
	trans := strings.TrimSpace(parsed.Translated)
	if isLikelyASRHallucination(orig) && trans == "" {
		return "", "", nil
	}
	return orig, trans, nil
}

func callOpenAIASR(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	wavData []byte,
	filename string,
	includeLanguage bool,
) (string, error) {
	asrBase := strings.TrimRight(strings.TrimSpace(cfg.OpenAIBaseURL), "/")
	if asrBase == "" {
		asrBase = "https://api.openai.com/v1"
	}
	asrModel := strings.TrimSpace(cfg.ASRModel)
	if asrModel == "" {
		asrModel = "whisper-1"
	}

	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(wavData); err != nil {
		return "", err
	}
	_ = mw.WriteField("model", asrModel)
	_ = mw.WriteField("response_format", "json")
	if includeLanguage {
		if src := strings.TrimSpace(cfg.SourceLanguage); src != "" && !strings.EqualFold(src, "auto") {
			_ = mw.WriteField("language", src)
		}
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	asrReq, err := http.NewRequestWithContext(ctx, http.MethodPost, asrBase+"/audio/transcriptions", &mpBuf)
	if err != nil {
		return "", err
	}
	asrReq.Header.Set("Content-Type", mw.FormDataContentType())
	asrReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cfg.OpenAIAPIKey))

	asrResp, err := client.Do(asrReq)
	if err != nil {
		return "", fmt.Errorf("语音识别请求失败: %w", err)
	}
	defer asrResp.Body.Close()
	asrBody, _ := io.ReadAll(io.LimitReader(asrResp.Body, 1<<20))
	if asrResp.StatusCode < 200 || asrResp.StatusCode >= 300 {
		return "", fmt.Errorf("语音识别 HTTP %d: %s", asrResp.StatusCode, compactAPIError(asrBody))
	}

	var trOut struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(asrBody, &trOut); err != nil {
		return "", fmt.Errorf("解析识别响应失败: %w", err)
	}
	return strings.TrimSpace(trOut.Text), nil
}

func translateWAVWithOpenAIStreaming(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	wavData []byte,
	recentContext []string,
	onDelta func(orig, trans string),
) (string, string, error) {
	original, err := callOpenAIASR(ctx, client, cfg, wavData, "segment.wav", true)
	if err != nil {
		return "", "", err
	}
	if isLikelyASRHallucination(original) {
		return "", "", nil
	}
	// Push recognized English to live subtitles immediately (0ms wait for LLM translation!)
	if onDelta != nil {
		onDelta(original, "")
	}

	// Step 2: OpenAI-compatible /chat/completions translation (SSE streaming when onDelta != nil)
	chatModel := strings.TrimSpace(cfg.ChatModel)
	if chatModel == "" {
		return original, "", nil
	}
	var transDelta func(string)
	if onDelta != nil {
		transDelta = func(partialTrans string) {
			onDelta(original, partialTrans)
		}
	}
	translated, err := translateTextWithOpenAIChatStreaming(ctx, client, cfg, original, recentContext, transDelta)
	if err != nil {
		// Preserve recognized English text even if translation step briefly errors.
		return original, "", err
	}
	return original, translated, nil
}

func translateTextWithOpenAIChat(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	text string,
	recentContext []string,
) (string, error) {
	return translateTextWithOpenAIChatStreaming(ctx, client, cfg, text, recentContext, nil)
}

func translateTextWithOpenAIChatStreaming(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	text string,
	recentContext []string,
	onTransDelta func(partial string),
) (string, error) {
	chatBase := strings.TrimRight(strings.TrimSpace(cfg.ChatBaseURL), "/")
	if chatBase == "" {
		chatBase = strings.TrimRight(strings.TrimSpace(cfg.OpenAIBaseURL), "/")
	}
	if chatBase == "" {
		chatBase = "https://api.openai.com/v1"
	}
	chatKey := strings.TrimSpace(cfg.ChatAPIKey)
	if chatKey == "" {
		chatKey = strings.TrimSpace(cfg.OpenAIAPIKey)
	}
	chatModel := strings.TrimSpace(cfg.ChatModel)
	if chatModel == "" {
		chatModel = "gpt-4o-mini"
	}
	dstLabel := targetLanguageLabel(cfg.TargetLanguage)
	sysPrompt := fmt.Sprintf(
		"你是实时电话同传口译员。将对方说的话准确、极简地直译为%s。保留所有数字、验证码、金额和按键提示（如“按 1 查询余额”）。只输出译文，严禁任何解释或引号。",
		dstLabel,
	)
	userContent := text
	if len(recentContext) > 0 {
		userContent = "前文：\n" + strings.Join(recentContext, "\n") + "\n\n当前句：\n" + text
	}

	useStream := onTransDelta != nil
	payload := map[string]interface{}{
		"model":       chatModel,
		"temperature": 0.1,
		"stream":      useStream,
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": userContent},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatBase+"/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if useStream {
		req.Header.Set("Accept", "text/event-stream")
	}
	req.Header.Set("Authorization", "Bearer "+chatKey)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("文本翻译请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return "", fmt.Errorf("文本翻译 HTTP %d: %s", resp.StatusCode, compactAPIError(respBytes))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !useStream || !strings.Contains(ct, "text/event-stream") {
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var out struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(respBytes, &out); err != nil {
			return "", fmt.Errorf("解析翻译响应失败: %w", err)
		}
		if len(out.Choices) == 0 {
			return "", errors.New("翻译接口未返回内容")
		}
		content := strings.TrimSpace(out.Choices[0].Message.Content)
		if onTransDelta != nil && content != "" {
			onTransDelta(content)
		}
		return content, nil
	}

	reader := bufio.NewReaderSize(resp.Body, 32*1024)
	var sb strings.Builder
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data == "[DONE]" {
					break
				}
				if data != "" {
					var chunk struct {
						Choices []struct {
							Delta struct {
								Content string `json:"content"`
							} `json:"delta"`
							Message struct {
								Content string `json:"content"`
							} `json:"message"`
						} `json:"choices"`
					}
					if json.Unmarshal([]byte(data), &chunk) == nil && len(chunk.Choices) > 0 {
						piece := chunk.Choices[0].Delta.Content
						if piece == "" {
							piece = chunk.Choices[0].Message.Content
						}
						if piece != "" {
							sb.WriteString(piece)
							if onTransDelta != nil {
								onTransDelta(strings.TrimSpace(sb.String()))
							}
						}
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return strings.TrimSpace(sb.String()), fmt.Errorf("读取翻译流失败: %w", readErr)
		}
	}
	return strings.TrimSpace(sb.String()), nil
}

func compactAPIError(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > 220 {
		s = s[:220] + "..."
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
}

// TestCallTranslationConfig verifies connectivity, credentials, and sample translation output.
func TestCallTranslationConfig(ctx context.Context, cfg model.CallTranslationConfig) model.CallTranslationTestResult {
	res := model.CallTranslationTestResult{
		Provider:       cfg.Provider,
		SampleOriginal: "Welcome to 2degrees. Press 1 to check your balance.",
	}
	if err := ValidateCallTranslationConfig(cfg); err != nil {
		res.Detail = err.Error()
		return res
	}
	asrClient, chatClient, err := resolveProviderEndpointClients(cfg, 15*time.Second, 20*time.Second)
	if err != nil {
		res.Detail = err.Error()
		return res
	}
	testCtx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()

	start := time.Now()
	if strings.EqualFold(cfg.Provider, "gemini") {
		parts := []map[string]interface{}{
			{"text": fmt.Sprintf("Translate to %s only, no extra commentary: %s", targetLanguageLabel(cfg.TargetLanguage), res.SampleOriginal)},
		}
		translated, modelName, err := callGeminiGenerate(testCtx, chatClient, cfg, parts, false)
		res.LatencyMS = time.Since(start).Milliseconds()
		if err != nil {
			res.Detail = err.Error()
			return res
		}
		res.OK = true
		res.SampleTranslated = translated
		res.Detail = fmt.Sprintf("Gemini (%s) 连通正常", modelName)
		return res
	}

	// OpenAI-compatible test: probe /audio/transcriptions with a tiny 0.5s WAV first so
	// Chat-only endpoints (which 404 on Whisper ASR) are caught immediately before a real call.
	probePCM := make([]byte, BrowserSampleRate) // 0.5s @ 16kHz 16-bit mono silence
	probeWAV := encodePCM16ToWAV(probePCM, BrowserSampleRate)
	if _, err := callOpenAIASR(testCtx, asrClient, cfg, probeWAV, "probe.wav", false); err != nil {
		res.LatencyMS = time.Since(start).Milliseconds()
		res.Detail = fmt.Sprintf("语音识别接口 (/audio/transcriptions) 测试失败: %v", err)
		return res
	}
	if strings.TrimSpace(cfg.ChatModel) != "" {
		translated, err := translateTextWithOpenAIChat(testCtx, chatClient, cfg, res.SampleOriginal, nil)
		res.LatencyMS = time.Since(start).Milliseconds()
		if err != nil {
			res.Detail = fmt.Sprintf("语音识别接口已通过，但文本翻译接口 (/chat/completions) 失败: %v", err)
			return res
		}
		res.OK = true
		res.SampleTranslated = translated
		res.Detail = fmt.Sprintf("OpenAI 兼容语音识别 (%s) 与翻译 (%s) 均连通正常", cfg.ASRModel, cfg.ChatModel)
		return res
	}
	res.LatencyMS = time.Since(start).Milliseconds()
	res.OK = true
	res.Detail = fmt.Sprintf("OpenAI 兼容语音识别接口 (%s) 连通正常（未填 Chat 模型，通话将仅显示原文）", cfg.ASRModel)
	return res
}

type chatTranslationJob struct {
	seq       uint64
	segID     string
	orig      string
	recentCtx []string
	ts        time.Time
}

type callTranslatorSession struct {
	callID     string
	bridge     *CallAudioBridge
	cfg        model.CallTranslationConfig
	asrClient  *http.Client
	chatClient *http.Client
	onLive     func(model.CallTranscriptLiveEvent)
	onSegment  func(model.CallTranscriptSegment)
	onError    func(string)

	workerCtx      context.Context
	workerCancel   context.CancelFunc
	activeFinalSeq atomic.Uint64
	finalBusy      atomic.Bool

	interimMu          sync.Mutex
	interimSeq         uint64
	interimCancel      context.CancelFunc
	interimBackoffUnix atomic.Int64
	interimBusy        atomic.Bool

	draftMu    sync.Mutex
	draftTrans map[uint64]string

	recentMu sync.RWMutex
	recent   []string

	stopOnce   sync.Once
	flushFinal bool
	stopCh     chan struct{}
	doneCh     chan struct{}
}

func startCallTranslator(
	parent context.Context,
	callID string,
	bridge *CallAudioBridge,
	cfg model.CallTranslationConfig,
	onLive func(model.CallTranscriptLiveEvent),
	onSegment func(model.CallTranscriptSegment),
	onError func(string),
) (*callTranslatorSession, error) {
	if bridge == nil {
		return nil, errors.New("当前通话不支持音频流订阅")
	}
	if err := ValidateCallTranslationConfig(cfg); err != nil {
		return nil, err
	}
	asrClient, chatClient, err := resolveProviderEndpointClients(cfg, 15*time.Second, 25*time.Second)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(callID) == "" {
		callID = "call"
	}
	PrewarmCallTranslation(parent, cfg)

	workerCtx, workerCancel := context.WithCancel(parent)
	s := &callTranslatorSession{
		callID:       callID,
		bridge:       bridge,
		cfg:          cfg,
		asrClient:    asrClient,
		chatClient:   chatClient,
		onLive:       onLive,
		onSegment:    onSegment,
		onError:      onError,
		workerCtx:    workerCtx,
		workerCancel: workerCancel,
		draftTrans:   make(map[uint64]string),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	subCh, unsub := bridge.Subscribe()
	chunkCh := make(chan vadUtterance, 12)
	interimCh := make(chan vadUtterance, 1)

	var wg sync.WaitGroup
	go s.vadLoop(parent, subCh, unsub, chunkCh, interimCh)
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.interimLoop(interimCh)
	}()
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), "gemini") {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.geminiWorkerLoop(chunkCh)
		}()
	} else {
		chatCh := make(chan chatTranslationJob, 16)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(chatCh)
			s.openaiASRLoop(chunkCh, chatCh)
		}()
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.openaiChatWorkerLoop(chatCh)
			}()
		}
	}
	go func() {
		wg.Wait()
		s.workerCancel()
		close(s.doneCh)
	}()
	return s, nil
}

func (s *callTranslatorSession) segmentID(seq uint64) string {
	return fmt.Sprintf("%s-seg-%d", s.callID, seq)
}

// resolveOrStoreDraftTrans preserves an already-rendered Chinese draft translation across
// re-recognition passes (Interim #2 or Final ASR) so the subtitle never blinks back to blank
// while waiting for the first new translation token.
func (s *callTranslatorSession) resolveOrStoreDraftTrans(seq uint64, trans string) string {
	s.draftMu.Lock()
	defer s.draftMu.Unlock()
	if trans != "" {
		s.draftTrans[seq] = trans
		return trans
	}
	return s.draftTrans[seq]
}

func (s *callTranslatorSession) clearDraftTrans(seq uint64) {
	s.draftMu.Lock()
	delete(s.draftTrans, seq)
	s.draftMu.Unlock()
}

func (s *callTranslatorSession) cancelInterimUpTo(seq uint64) {
	for {
		old := s.activeFinalSeq.Load()
		if seq <= old || s.activeFinalSeq.CompareAndSwap(old, seq) {
			break
		}
	}
	s.interimMu.Lock()
	if s.interimCancel != nil && s.interimSeq <= seq {
		s.interimCancel()
		s.interimCancel = nil
	}
	s.interimMu.Unlock()
}

func (s *callTranslatorSession) recentSnapshot() []string {
	s.recentMu.RLock()
	defer s.recentMu.RUnlock()
	if len(s.recent) == 0 {
		return nil
	}
	return append([]string(nil), s.recent...)
}

func (s *callTranslatorSession) pushRecent(orig string) {
	if orig == "" {
		return
	}
	s.recentMu.Lock()
	s.recent = append(s.recent, orig)
	if len(s.recent) > 2 {
		s.recent = s.recent[len(s.recent)-2:]
	}
	s.recentMu.Unlock()
}

// Stop terminates live translation. When flushFinal is false (manual pause), any in-flight
// request and queued chunks are cancelled immediately. When flushFinal is true (call hangup),
// the final spoken utterance is given a brief 6s drain window before cancellation.
func (s *callTranslatorSession) Stop(flushFinal bool) {
	s.stopOnce.Do(func() {
		s.flushFinal = flushFinal
		s.interimMu.Lock()
		if s.interimCancel != nil {
			s.interimCancel()
			s.interimCancel = nil
		}
		s.interimMu.Unlock()
		close(s.stopCh)
		if !flushFinal {
			s.workerCancel()
			return
		}
		go func() {
			timer := time.NewTimer(6 * time.Second)
			defer timer.Stop()
			select {
			case <-s.doneCh:
			case <-timer.C:
				s.workerCancel()
			}
		}()
	})
}

func (s *callTranslatorSession) vadLoop(
	parent context.Context,
	subCh <-chan []byte,
	unsub func(),
	chunkCh chan vadUtterance,
	interimCh chan vadUtterance,
) {
	defer func() {
		unsub()
		close(interimCh)
		close(chunkCh)
	}()
	var chunker vadChunker
	enqueueLatest := func(u *vadUtterance) {
		if u == nil || len(u.PCM) == 0 {
			return
		}
		s.cancelInterimUpTo(u.Seq)
		for {
			select {
			case chunkCh <- *u:
				return
			default:
				// Evict the oldest queued chunk so live subtitles always track the most recent speech.
				select {
				case evicted := <-chunkCh:
					s.clearDraftTrans(evicted.Seq)
					if s.onLive != nil {
						s.onLive(model.CallTranscriptLiveEvent{
							CallID:    s.callID,
							SegmentID: s.segmentID(evicted.Seq),
							Clear:     true,
						})
					}
				default:
				}
			}
		}
	}
	tryEnqueueInterim := func(u *vadUtterance) {
		if u == nil || len(u.PCM) == 0 || s.onLive == nil || s.interimBusy.Load() {
			return
		}
		// Final utterances always get 100% priority over speculative interim drafts
		if s.finalBusy.Load() || len(chunkCh) > 0 {
			return
		}
		if backoff := s.interimBackoffUnix.Load(); backoff > 0 && time.Now().UnixNano() < backoff {
			return
		}
		select {
		case interimCh <- *u:
		default:
		}
	}
	for {
		select {
		case <-parent.Done():
			if s.workerCtx.Err() == nil {
				enqueueLatest(chunker.flushUtterance())
			}
			return
		case <-s.stopCh:
			if s.flushFinal && s.workerCtx.Err() == nil {
				enqueueLatest(chunker.flushUtterance())
			}
			return
		case frame, ok := <-subCh:
			if !ok {
				if s.workerCtx.Err() == nil {
					enqueueLatest(chunker.flushUtterance())
				}
				return
			}
			if u := chunker.pushUtterance(frame); u != nil {
				enqueueLatest(u)
			} else if interim := chunker.peekInterim(); interim != nil {
				tryEnqueueInterim(interim)
			}
		}
	}
}

func (s *callTranslatorSession) interimLoop(interimCh <-chan vadUtterance) {
	var interimRev int
	var lastSeq uint64
	var lastInterimOrig string
	for u := range interimCh {
		if s.workerCtx.Err() != nil || u.Seq <= s.activeFinalSeq.Load() || s.finalBusy.Load() {
			continue
		}
		if u.Seq != lastSeq {
			lastSeq = u.Seq
			interimRev = 0
			lastInterimOrig = ""
		}
		s.interimBusy.Store(true)
		reqCtx, cancel := context.WithTimeout(s.workerCtx, 8*time.Second)
		s.interimMu.Lock()
		if u.Seq <= s.activeFinalSeq.Load() {
			s.interimMu.Unlock()
			cancel()
			s.interimBusy.Store(false)
			continue
		}
		s.interimSeq = u.Seq
		s.interimCancel = cancel
		s.interimMu.Unlock()

		wav := encodePCM16ToWAV(u.PCM, BrowserSampleRate)
		segID := s.segmentID(u.Seq)
		var lastEmit time.Time
		emitInterim := func(orig, trans string, force bool) {
			if s.onLive == nil || u.Seq <= s.activeFinalSeq.Load() || s.workerCtx.Err() != nil {
				return
			}
			effectiveTrans := s.resolveOrStoreDraftTrans(u.Seq, trans)
			if orig == "" && effectiveTrans == "" {
				return
			}
			now := time.Now()
			if !force && !lastEmit.IsZero() && now.Sub(lastEmit) < streamDeltaMinGap {
				return
			}
			lastEmit = now
			if interimRev < 90 {
				interimRev++
			}
			ts := u.OnsetTime
			if ts.IsZero() {
				ts = now
			}
			s.onLive(model.CallTranscriptLiveEvent{
				CallID:    s.callID,
				SegmentID: segID,
				Segment: &model.CallTranscriptSegment{
					ID:         segID,
					Speaker:    "remote",
					Original:   orig,
					Translated: effectiveTrans,
					Partial:    true,
					Revision:   interimRev,
					Timestamp:  ts,
				},
			})
		}

		var orig, trans string
		var err error
		if !strings.EqualFold(strings.TrimSpace(s.cfg.Provider), "gemini") {
			// In OpenAI mode, run ASR first and skip redundant LLM calls if ASR text didn't change.
			orig, err = callOpenAIASR(reqCtx, s.asrClient, s.cfg, wav, "interim.wav", true)
			if err == nil && !isLikelyASRHallucination(orig) {
				if orig == lastInterimOrig {
					cancel()
					s.interimMu.Lock()
					if s.interimSeq == u.Seq {
						s.interimCancel = nil
					}
					s.interimMu.Unlock()
					s.interimBusy.Store(false)
					continue
				}
				lastInterimOrig = orig
				emitInterim(orig, "", false)
				if strings.TrimSpace(s.cfg.ChatModel) != "" {
					trans, err = translateTextWithOpenAIChatStreaming(reqCtx, s.chatClient, s.cfg, orig, s.recentSnapshot(), func(pt string) {
						emitInterim(orig, pt, false)
					})
				}
			} else if err == nil {
				orig = ""
			}
		} else {
			orig, trans, err = translateAudioSegmentStreaming(reqCtx, s.chatClient, s.cfg, wav, s.recentSnapshot(), func(o, t string) {
				emitInterim(o, t, false)
			})
		}
		cancel()
		s.interimMu.Lock()
		if s.interimSeq == u.Seq {
			s.interimCancel = nil
		}
		s.interimMu.Unlock()
		s.interimBusy.Store(false)

		if err != nil {
			// Back off interim previews for 30s on HTTP 429 rate-limit without alarming the user.
			if strings.Contains(err.Error(), "HTTP 429") {
				s.interimBackoffUnix.Store(time.Now().Add(30 * time.Second).UnixNano())
			}
			continue
		}
		emitInterim(orig, trans, true)
	}
}

// openaiASRLoop runs fast speech-to-text continuously without ever blocking on slower Chat LLM calls,
// guaranteeing every spoken sentence in an IVR menu or conversation is transcribed and displayed immediately.
func (s *callTranslatorSession) openaiASRLoop(chunkCh <-chan vadUtterance, chatCh chan<- chatTranslationJob) {
	hasChat := strings.TrimSpace(s.cfg.ChatModel) != ""
	for u := range chunkCh {
		if s.workerCtx.Err() != nil {
			return
		}
		s.finalBusy.Store(true)
		s.cancelInterimUpTo(u.Seq)
		wav := encodePCM16ToWAV(u.PCM, BrowserSampleRate)
		segID := s.segmentID(u.Seq)
		ts := u.OnsetTime
		if ts.IsZero() {
			ts = time.Now()
		}

		reqCtx, cancel := context.WithTimeout(s.workerCtx, 15*time.Second)
		orig, err := callOpenAIASR(reqCtx, s.asrClient, s.cfg, wav, "segment.wav", true)
		cancel()
		s.finalBusy.Store(false)
		if s.workerCtx.Err() != nil {
			return
		}
		if err != nil {
			s.clearDraftTrans(u.Seq)
			if s.onLive != nil {
				s.onLive(model.CallTranscriptLiveEvent{
					CallID:    s.callID,
					SegmentID: segID,
					Clear:     true,
				})
			}
			if s.onError != nil {
				s.onError(err.Error())
			}
			continue
		}
		if isLikelyASRHallucination(orig) {
			s.clearDraftTrans(u.Seq)
			if s.onLive != nil {
				s.onLive(model.CallTranscriptLiveEvent{
					CallID:    s.callID,
					SegmentID: segID,
					Clear:     true,
				})
			}
			continue
		}

		prevCtx := s.recentSnapshot()
		s.pushRecent(orig)

		if !hasChat {
			s.clearDraftTrans(u.Seq)
			if s.onSegment != nil {
				s.onSegment(model.CallTranscriptSegment{
					ID:        segID,
					Speaker:   "remote",
					Original:  orig,
					Revision:  1000000,
					Timestamp: ts,
				})
			}
			continue
		}

		// Show recognized English on screen IMMEDIATELY (preserving any draft Chinese if present)
		if s.onLive != nil {
			s.onLive(model.CallTranscriptLiveEvent{
				CallID:    s.callID,
				SegmentID: segID,
				Segment: &model.CallTranscriptSegment{
					ID:         segID,
					Speaker:    "remote",
					Original:   orig,
					Translated: s.resolveOrStoreDraftTrans(u.Seq, ""),
					Partial:    true,
					Revision:   101,
					Timestamp:  ts,
				},
			})
		}

		job := chatTranslationJob{
			seq:       u.Seq,
			segID:     segID,
			orig:      orig,
			recentCtx: prevCtx,
			ts:        ts,
		}
		select {
		case <-s.workerCtx.Done():
			return
		case chatCh <- job:
		}
	}
}

func (s *callTranslatorSession) openaiChatWorkerLoop(chatCh <-chan chatTranslationJob) {
	for job := range chatCh {
		if s.workerCtx.Err() != nil {
			return
		}
		rev := 200
		var lastEmit time.Time
		emitTrans := func(partialTrans string) {
			if s.onLive == nil || s.workerCtx.Err() != nil {
				return
			}
			effectiveTrans := s.resolveOrStoreDraftTrans(job.seq, partialTrans)
			if effectiveTrans == "" {
				return
			}
			now := time.Now()
			if rev > 200 && !lastEmit.IsZero() && now.Sub(lastEmit) < streamDeltaMinGap {
				return
			}
			lastEmit = now
			rev++
			s.onLive(model.CallTranscriptLiveEvent{
				CallID:    s.callID,
				SegmentID: job.segID,
				Segment: &model.CallTranscriptSegment{
					ID:         job.segID,
					Speaker:    "remote",
					Original:   job.orig,
					Translated: effectiveTrans,
					Partial:    true,
					Revision:   rev,
					Timestamp:  job.ts,
				},
			})
		}

		reqCtx, cancel := context.WithTimeout(s.workerCtx, 25*time.Second)
		trans, err := translateTextWithOpenAIChatStreaming(reqCtx, s.chatClient, s.cfg, job.orig, job.recentCtx, emitTrans)
		cancel()
		s.clearDraftTrans(job.seq)
		if s.workerCtx.Err() != nil {
			return
		}
		if err != nil {
			if s.onSegment != nil {
				s.onSegment(model.CallTranscriptSegment{
					ID:        job.segID,
					Speaker:   "remote",
					Original:  job.orig,
					Error:     err.Error(),
					Revision:  1000000,
					Timestamp: job.ts,
				})
			}
			continue
		}
		if s.onSegment != nil {
			s.onSegment(model.CallTranscriptSegment{
				ID:         job.segID,
				Speaker:    "remote",
				Original:   job.orig,
				Translated: trans,
				Revision:   1000000,
				Timestamp:  job.ts,
			})
		}
	}
}

func (s *callTranslatorSession) geminiWorkerLoop(chunkCh <-chan vadUtterance) {
	for u := range chunkCh {
		if s.workerCtx.Err() != nil {
			return
		}
		s.finalBusy.Store(true)
		s.cancelInterimUpTo(u.Seq)
		wav := encodePCM16ToWAV(u.PCM, BrowserSampleRate)
		segID := s.segmentID(u.Seq)
		ts := u.OnsetTime
		if ts.IsZero() {
			ts = time.Now()
		}

		rev := 100
		var lastEmit time.Time
		emitDelta := func(orig, trans string) {
			if s.onLive == nil || s.workerCtx.Err() != nil {
				return
			}
			effectiveTrans := s.resolveOrStoreDraftTrans(u.Seq, trans)
			if orig == "" && effectiveTrans == "" {
				return
			}
			now := time.Now()
			if rev > 100 && !lastEmit.IsZero() && now.Sub(lastEmit) < streamDeltaMinGap {
				return
			}
			lastEmit = now
			rev++
			s.onLive(model.CallTranscriptLiveEvent{
				CallID:    s.callID,
				SegmentID: segID,
				Segment: &model.CallTranscriptSegment{
					ID:         segID,
					Speaker:    "remote",
					Original:   orig,
					Translated: effectiveTrans,
					Partial:    true,
					Revision:   rev,
					Timestamp:  ts,
				},
			})
		}

		reqCtx, cancel := context.WithTimeout(s.workerCtx, 18*time.Second)
		orig, trans, err := translateAudioSegmentStreaming(reqCtx, s.chatClient, s.cfg, wav, s.recentSnapshot(), emitDelta)
		cancel()
		s.finalBusy.Store(false)
		s.clearDraftTrans(u.Seq)
		if s.workerCtx.Err() != nil {
			return
		}
		if err != nil {
			if orig != "" {
				// ASR succeeded even though translation failed: keep original text + show error
				if s.onSegment != nil {
					s.onSegment(model.CallTranscriptSegment{
						ID:        segID,
						Speaker:   "remote",
						Original:  orig,
						Error:     err.Error(),
						Revision:  1000000,
						Timestamp: ts,
					})
				}
			} else {
				if s.onLive != nil {
					s.onLive(model.CallTranscriptLiveEvent{
						CallID:    s.callID,
						SegmentID: segID,
						Clear:     true,
					})
				}
				if s.onError != nil {
					s.onError(err.Error())
				}
			}
			continue
		}
		if orig == "" && trans == "" {
			if s.onLive != nil {
				s.onLive(model.CallTranscriptLiveEvent{
					CallID:    s.callID,
					SegmentID: segID,
					Clear:     true,
				})
			}
			continue
		}
		s.pushRecent(orig)
		if s.onSegment != nil {
			s.onSegment(model.CallTranscriptSegment{
				ID:         segID,
				Speaker:    "remote",
				Original:   orig,
				Translated: trans,
				Revision:   1000000,
				Timestamp:  ts,
			})
		}
	}
}

func mergeLiveTranscriptSegments(persisted []model.CallTranscriptSegment, live map[string]model.CallTranscriptSegment) []model.CallTranscriptSegment {
	if len(live) == 0 {
		return persisted
	}
	seen := make(map[string]int, len(persisted))
	out := make([]model.CallTranscriptSegment, len(persisted))
	copy(out, persisted)
	for i, seg := range out {
		seen[seg.ID] = i
	}
	var extras []model.CallTranscriptSegment
	for id, seg := range live {
		if idx, exists := seen[id]; exists {
			// Persisted final segment always wins over partial live draft
			if out[idx].Partial && seg.Revision > out[idx].Revision {
				out[idx] = seg
			}
			continue
		}
		extras = append(extras, seg)
	}
	sort.Slice(extras, func(i, j int) bool {
		return extras[i].Timestamp.Before(extras[j].Timestamp)
	})
	return append(out, extras...)
}
