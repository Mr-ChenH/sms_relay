package vowifi

import (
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
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"sms-forwarding/server/api/internal/model"
)

const (
	vadPreRollFrames     = 15    // 300ms pre-roll before speech onset
	vadOverlapFrames     = 10    // 200ms overlap preserved on 8s max-length flush
	vadMinSpeechFrames   = 22    // 440ms voiced speech minimum to filter clicks/DTMF beeps
	vadEndSilenceFrames  = 30    // 600ms silence triggers snappy IVR sentence flush
	vadMaxUtteranceFrame = 400   // 8.0s hard cap so long IVR menus stream continuously
	vadSpeechRMSThresh   = 300.0 // minimum ~-40 dBFS floor in int16 scale
	vadMaxNoiseFloor     = 1100.0
)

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

// vadChunker segments a stream of 20ms PCM16LE frames into natural spoken utterances
// using an adaptive noise floor to avoid burning API credits on noisy phone lines.
type vadChunker struct {
	preRoll        [][]byte
	recentFrames   [][]byte
	noiseFloor     float64
	active         bool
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
		adaptive := v.noiseFloor * 2.2
		if adaptive > thresh {
			thresh = adaptive
		}
	}
	return thresh
}

func (v *vadChunker) updateNoiseFloor(rms float64) {
	if rms <= 0 {
		return
	}
	if v.noiseFloor == 0 {
		v.noiseFloor = rms
	} else {
		v.noiseFloor = v.noiseFloor*0.92 + rms*0.08
	}
	if v.noiseFloor > vadMaxNoiseFloor {
		v.noiseFloor = vadMaxNoiseFloor
	}
}

func (v *vadChunker) PushFrame(frame []byte) []byte {
	if len(frame) == 0 {
		return nil
	}
	rms := pcm16FrameRMS(frame)
	voiced := rms >= v.speechThreshold()

	if !v.active {
		if voiced {
			v.active = true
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
		v.updateNoiseFloor(rms)
	}

	if v.silenceFrames >= vadEndSilenceFrames {
		return v.flushLocked(false)
	}
	if v.totalFrames >= vadMaxUtteranceFrame {
		return v.flushLocked(true)
	}
	return nil
}

func (v *vadChunker) Flush() []byte {
	if !v.active {
		return nil
	}
	return v.flushLocked(false)
}

func (v *vadChunker) flushLocked(hitMaxCap bool) []byte {
	speech := v.speechFrames
	measured := v.measuredFrames
	avgRMS := 0.0
	if measured > 0 {
		avgRMS = v.sumRMS / float64(measured)
	}
	rmsSpread := v.maxRMS - v.minRMS
	raw := append([]byte(nil), v.buf.Bytes()...)

	// Preserve a short overlap in preRoll when splitting continuous speech at the 8s cap.
	v.preRoll = v.preRoll[:0]
	if hitMaxCap && len(v.recentFrames) > 0 {
		v.preRoll = append(v.preRoll, v.recentFrames...)
	}
	v.recentFrames = v.recentFrames[:0]
	v.active = false
	v.speechFrames = 0
	v.silenceFrames = 0
	v.totalFrames = 0
	v.measuredFrames = 0
	v.sumRMS = 0
	v.minRMS = 0
	v.maxRMS = 0
	v.buf.Reset()

	// Detect flat steady background line noise that hit the 8s cap: calibrate noiseFloor and discard.
	if hitMaxCap && avgRMS < 900 && rmsSpread < 80 {
		v.noiseFloor = math.Min(vadMaxNoiseFloor, avgRMS)
		return nil
	}
	if speech < vadMinSpeechFrames || len(raw) == 0 {
		return nil
	}
	return raw
}

func buildTranslationHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if raw := strings.TrimSpace(proxyURL); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("翻译代理地址格式无效: %w", err)
		}
		tr.Proxy = http.ProxyURL(parsed)
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, nil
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

func translateAudioSegment(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	wavData []byte,
	recentContext []string,
) (string, string, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), "gemini") {
		return translateWAVWithGemini(ctx, client, cfg, wavData, recentContext)
	}
	return translateWAVWithOpenAI(ctx, client, cfg, wavData, recentContext)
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

	genCfg := map[string]interface{}{
		"temperature": 0.1,
	}
	if jsonMode {
		genCfg["responseMimeType"] = "application/json"
	}
	// Disable thinking tokens on Gemini 2.5 Flash variants to minimize live subtitle latency and cost.
	if strings.Contains(strings.ToLower(modelName), "2.5-flash") {
		genCfg["thinkingConfig"] = map[string]int{"thinkingBudget": 0}
	}

	reqPayload := map[string]interface{}{
		"contents": []map[string]interface{}{
			{
				"role":  "user",
				"parts": parts,
			},
		},
		"generationConfig": genCfg,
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

	var gemResp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(respBytes, &gemResp); err != nil {
		return "", modelName, fmt.Errorf("解析 Gemini 响应失败: %w", err)
	}
	if len(gemResp.Candidates) == 0 {
		return "", modelName, nil
	}
	var sb strings.Builder
	for _, p := range gemResp.Candidates[0].Content.Parts {
		if p.Thought {
			continue
		}
		sb.WriteString(p.Text)
	}
	return strings.TrimSpace(sb.String()), modelName, nil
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

func translateWAVWithOpenAI(
	ctx context.Context,
	client *http.Client,
	cfg model.CallTranslationConfig,
	wavData []byte,
	recentContext []string,
) (string, string, error) {
	original, err := callOpenAIASR(ctx, client, cfg, wavData, "segment.wav", true)
	if err != nil {
		return "", "", err
	}
	if isLikelyASRHallucination(original) {
		return "", "", nil
	}

	// Step 2: OpenAI-compatible /chat/completions translation (optional if chatModel empty)
	chatModel := strings.TrimSpace(cfg.ChatModel)
	if chatModel == "" {
		return original, "", nil
	}
	translated, err := translateTextWithOpenAIChat(ctx, client, cfg, original, recentContext)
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
		"你是实时电话口译员。将对方说的话准确、简洁地翻译为%s。保留所有数字、验证码、金额和语音按键提示（如“按 1 查询余额”）。只输出译文，不要加任何解释或引号。",
		dstLabel,
	)
	userContent := text
	if len(recentContext) > 0 {
		userContent = "前文参考：\n" + strings.Join(recentContext, "\n") + "\n\n当前需翻译：\n" + text
	}

	payload := map[string]interface{}{
		"model":       chatModel,
		"temperature": 0.1,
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
	req.Header.Set("Authorization", "Bearer "+chatKey)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("文本翻译请求失败: %w", err)
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("文本翻译 HTTP %d: %s", resp.StatusCode, compactAPIError(respBytes))
	}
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
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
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
	client, err := buildTranslationHTTPClient(cfg.ProxyURL, 15*time.Second)
	if err != nil {
		res.Detail = err.Error()
		return res
	}
	defer client.CloseIdleConnections()
	testCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	start := time.Now()
	if strings.EqualFold(cfg.Provider, "gemini") {
		parts := []map[string]interface{}{
			{"text": fmt.Sprintf("Translate to %s only, no extra commentary: %s", targetLanguageLabel(cfg.TargetLanguage), res.SampleOriginal)},
		}
		translated, modelName, err := callGeminiGenerate(testCtx, client, cfg, parts, false)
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
	if _, err := callOpenAIASR(testCtx, client, cfg, probeWAV, "probe.wav", false); err != nil {
		res.LatencyMS = time.Since(start).Milliseconds()
		res.Detail = fmt.Sprintf("语音识别接口 (/audio/transcriptions) 测试失败: %v", err)
		return res
	}
	if strings.TrimSpace(cfg.ChatModel) != "" {
		translated, err := translateTextWithOpenAIChat(testCtx, client, cfg, res.SampleOriginal, nil)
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

type callTranslatorSession struct {
	bridge    *CallAudioBridge
	cfg       model.CallTranslationConfig
	client    *http.Client
	onSegment func(model.CallTranscriptSegment)
	onError   func(string)

	workerCtx    context.Context
	workerCancel context.CancelFunc
	stopOnce     sync.Once
	flushFinal   bool
	stopCh       chan struct{}
	doneCh       chan struct{}
}

func startCallTranslator(
	parent context.Context,
	bridge *CallAudioBridge,
	cfg model.CallTranslationConfig,
	onSegment func(model.CallTranscriptSegment),
	onError func(string),
) (*callTranslatorSession, error) {
	if bridge == nil {
		return nil, errors.New("当前通话不支持音频流订阅")
	}
	if err := ValidateCallTranslationConfig(cfg); err != nil {
		return nil, err
	}
	client, err := buildTranslationHTTPClient(cfg.ProxyURL, 20*time.Second)
	if err != nil {
		return nil, err
	}
	workerCtx, workerCancel := context.WithCancel(parent)
	s := &callTranslatorSession{
		bridge:       bridge,
		cfg:          cfg,
		client:       client,
		onSegment:    onSegment,
		onError:      onError,
		workerCtx:    workerCtx,
		workerCancel: workerCancel,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	subCh, unsub := bridge.Subscribe()
	chunkCh := make(chan []byte, 4)

	go s.vadLoop(parent, subCh, unsub, chunkCh)
	go s.workerLoop(chunkCh)
	return s, nil
}

// Stop terminates live translation. When flushFinal is false (manual pause), any in-flight
// request and queued chunks are cancelled immediately. When flushFinal is true (call hangup),
// the final spoken utterance is given a brief 6s drain window before cancellation.
func (s *callTranslatorSession) Stop(flushFinal bool) {
	s.stopOnce.Do(func() {
		s.flushFinal = flushFinal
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

func (s *callTranslatorSession) vadLoop(parent context.Context, subCh <-chan []byte, unsub func(), chunkCh chan []byte) {
	defer func() {
		unsub()
		close(chunkCh)
	}()
	var chunker vadChunker
	enqueueLatest := func(pcm []byte) {
		if len(pcm) == 0 {
			return
		}
		for {
			select {
			case chunkCh <- pcm:
				return
			default:
				// Evict the oldest queued chunk so live subtitles always track the most recent speech.
				select {
				case <-chunkCh:
				default:
				}
			}
		}
	}
	for {
		select {
		case <-parent.Done():
			if s.workerCtx.Err() == nil {
				enqueueLatest(chunker.Flush())
			}
			return
		case <-s.stopCh:
			if s.flushFinal && s.workerCtx.Err() == nil {
				enqueueLatest(chunker.Flush())
			}
			return
		case frame, ok := <-subCh:
			if !ok {
				if s.workerCtx.Err() == nil {
					enqueueLatest(chunker.Flush())
				}
				return
			}
			if pcm := chunker.PushFrame(frame); len(pcm) > 0 {
				enqueueLatest(pcm)
			}
		}
	}
}

func (s *callTranslatorSession) workerLoop(chunkCh <-chan []byte) {
	defer func() {
		s.workerCancel()
		if s.client != nil {
			s.client.CloseIdleConnections()
		}
		close(s.doneCh)
	}()
	var recent []string
	for pcm := range chunkCh {
		if s.workerCtx.Err() != nil {
			return
		}
		wav := encodePCM16ToWAV(pcm, BrowserSampleRate)
		reqCtx, cancel := context.WithTimeout(s.workerCtx, 18*time.Second)
		orig, trans, err := translateAudioSegment(reqCtx, s.client, s.cfg, wav, recent)
		cancel()
		if s.workerCtx.Err() != nil {
			return
		}
		if err != nil {
			if orig != "" {
				// ASR succeeded even though translation failed: keep original text + show error
				if s.onSegment != nil {
					s.onSegment(model.CallTranscriptSegment{
						Speaker:   "remote",
						Original:  orig,
						Error:     err.Error(),
						Timestamp: time.Now(),
					})
				}
			} else if s.onError != nil {
				s.onError(err.Error())
			}
			continue
		}
		if orig == "" && trans == "" {
			continue
		}
		if orig != "" {
			recent = append(recent, orig)
			if len(recent) > 2 {
				recent = recent[len(recent)-2:]
			}
		}
		if s.onSegment != nil {
			s.onSegment(model.CallTranscriptSegment{
				Speaker:    "remote",
				Original:   orig,
				Translated: trans,
				Timestamp:  time.Now(),
			})
		}
	}
}
