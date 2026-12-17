package vowifi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
)

func makePCMFrame(amplitude int16) []byte {
	frame := make([]byte, BrowserFrameBytes)
	for i := 0; i < BrowserFrameSamples; i++ {
		val := amplitude
		if i%2 == 1 {
			val = -amplitude
		}
		binary.LittleEndian.PutUint16(frame[i*2:i*2+2], uint16(val))
	}
	return frame
}

func TestEncodePCM16ToWAV(t *testing.T) {
	pcm := makePCMFrame(1200)
	wav := encodePCM16ToWAV(pcm, 16000)
	if len(wav) != 44+len(pcm) {
		t.Fatalf("wav length = %d, want %d", len(wav), 44+len(pcm))
	}
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || string(wav[36:40]) != "data" {
		t.Fatalf("invalid WAV header markers")
	}
	if sr := binary.LittleEndian.Uint32(wav[24:28]); sr != 16000 {
		t.Fatalf("sampleRate = %d, want 16000", sr)
	}
	if dataLen := binary.LittleEndian.Uint32(wav[40:44]); int(dataLen) != len(pcm) {
		t.Fatalf("dataLen = %d, want %d", dataLen, len(pcm))
	}
}

func TestVADChunkerSegmentsSpeechAndFiltersShortClicks(t *testing.T) {
	quiet := makePCMFrame(10)
	voiced := makePCMFrame(1800)

	var v vadChunker
	// 1. Short click (6 frames < vadMinSpeechFrames) followed by silence must be ignored
	for i := 0; i < 6; i++ {
		if out := v.PushFrame(voiced); out != nil {
			t.Fatalf("unexpected flush during short click")
		}
	}
	for i := 0; i < vadEndSilenceFrames+2; i++ {
		if out := v.PushFrame(quiet); out != nil {
			t.Fatalf("short click must be discarded, got %d bytes", len(out))
		}
	}

	// 2. Normal speech (30 voiced frames) preceded by quiet pre-roll and followed by end silence must flush
	for i := 0; i < 10; i++ {
		_ = v.PushFrame(quiet)
	}
	for i := 0; i < 30; i++ {
		if out := v.PushFrame(voiced); out != nil {
			t.Fatalf("unexpected early flush at frame %d", i)
		}
	}
	var flushed []byte
	for i := 0; i < vadEndSilenceFrames+2; i++ {
		if out := v.PushFrame(quiet); out != nil {
			flushed = out
			break
		}
	}
	if len(flushed) == 0 {
		t.Fatalf("expected voiced utterance to flush after silence")
	}
	// Must include pre-roll + voiced + trailing silence
	minExpected := (10 + 30 + vadEndSilenceFrames) * BrowserFrameBytes
	if len(flushed) < minExpected {
		t.Fatalf("flushed bytes = %d, want >= %d", len(flushed), minExpected)
	}

	// 3. Flush on hangup emits pending speech
	for i := 0; i < vadMinSpeechFrames+2; i++ {
		_ = v.PushFrame(voiced)
	}
	if tail := v.Flush(); len(tail) == 0 {
		t.Fatalf("expected Flush() to emit trailing speech segment")
	}
}

func TestTranslateWAVWithOpenAIMockServer(t *testing.T) {
	var sawAudio, sawChat bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test-openai" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			sawAudio = true
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.FormValue("model") != "whisper-1" {
				http.Error(w, "unexpected model", http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer f.Close()
			data, _ := io.ReadAll(f)
			if len(data) < 44 || string(data[:4]) != "RIFF" {
				http.Error(w, "invalid wav", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"Press 1 to check your balance."}`))
		case "/v1/chat/completions":
			sawChat = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"按 1 查询余额。"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := model.CallTranslationConfig{
		Enabled:        true,
		Provider:       "openai",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		OpenAIBaseURL:  srv.URL + "/v1",
		OpenAIAPIKey:   "sk-test-openai",
		ASRModel:       "whisper-1",
		ChatModel:      "gpt-4o-mini",
	}
	wav := encodePCM16ToWAV(makePCMFrame(1000), 16000)
	orig, trans, err := translateAudioSegment(context.Background(), srv.Client(), cfg, wav, nil)
	if err != nil {
		t.Fatalf("translateAudioSegment(openai) error = %v", err)
	}
	if !sawAudio || !sawChat {
		t.Fatalf("expected both audio and chat endpoints called, sawAudio=%v sawChat=%v", sawAudio, sawChat)
	}
	if orig != "Press 1 to check your balance." || trans != "按 1 查询余额。" {
		t.Fatalf("unexpected result: orig=%q trans=%q", orig, trans)
	}
}

func TestTranslateWAVWithGeminiMockServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "AIza-test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !strings.Contains(r.URL.Path, "/v1beta/models/gemini-2.5-flash:generateContent") {
			http.NotFound(w, r)
			return
		}
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"original\":\"Your verification code is 4829.\",\"translated\":\"您的验证码是 4829。\"}"}]}}]}`))
	}))
	defer srv.Close()

	cfg := model.CallTranslationConfig{
		Enabled:        true,
		Provider:       "gemini",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		GeminiBaseURL:  srv.URL,
		GeminiAPIKey:   "AIza-test-key",
		GeminiModel:    "gemini-2.5-flash",
	}
	wav := encodePCM16ToWAV(makePCMFrame(1000), 16000)
	orig, trans, err := translateAudioSegment(context.Background(), srv.Client(), cfg, wav, []string{"Welcome to 2degrees."})
	if err != nil {
		t.Fatalf("translateAudioSegment(gemini) error = %v", err)
	}
	if orig != "Your verification code is 4829." || trans != "您的验证码是 4829。" {
		t.Fatalf("unexpected gemini result: orig=%q trans=%q", orig, trans)
	}

	// Verify connection test helper against the same mock
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	testRes := TestCallTranslationConfig(ctx, cfg)
	if !testRes.OK {
		t.Fatalf("expected TestCallTranslationConfig OK, got %+v", testRes)
	}
}

func TestHallucinationFilter(t *testing.T) {
	if !isLikelyASRHallucination("Thank you.") || !isLikelyASRHallucination("  Thanks for watching! ") {
		t.Fatalf("expected common Whisper silence hallucinations to be filtered")
	}
	if isLikelyASRHallucination("Press 1 for account balance.") {
		t.Fatalf("real IVR speech must not be filtered")
	}
}

func TestVADChunkerAdaptiveNoiseFloorAndOverlap(t *testing.T) {
	steadyNoise := makePCMFrame(450)
	voiced := makePCMFrame(1800)
	quiet := makePCMFrame(20)

	var v vadChunker
	// 1. Steady background hiss hitting the 8s cap must be discarded AND raise noiseFloor
	for i := 0; i < vadMaxUtteranceFrame+5; i++ {
		if out := v.PushFrame(steadyNoise); out != nil {
			t.Fatalf("steady flat noise at frame %d should have been discarded, got %d bytes", i, len(out))
		}
	}
	if v.noiseFloor < 400 {
		t.Fatalf("expected noiseFloor calibrated to ~450, got %v", v.noiseFloor)
	}
	// After calibration, steadyNoise must no longer activate speech
	for i := 0; i < 40; i++ {
		_ = v.PushFrame(steadyNoise)
	}
	if v.active {
		t.Fatalf("steady noise after calibration should not trigger active speech")
	}

	// 2. Real loud speech above calibrated threshold still flushes and preserves 200ms overlap at 8s cap
	var v2 vadChunker
	var firstChunk []byte
	for i := 0; i < vadMaxUtteranceFrame+10; i++ {
		// Modulate amplitude slightly so it looks like real speech (spread > 80)
		amp := int16(1800)
		if i%5 == 0 {
			amp = 1200
		}
		if out := v2.PushFrame(makePCMFrame(amp)); out != nil {
			firstChunk = out
			break
		}
	}
	if len(firstChunk) == 0 {
		t.Fatalf("expected continuous speech to flush at 8s cap")
	}
	if len(v2.preRoll) != vadOverlapFrames {
		t.Fatalf("expected %d overlap frames preserved in preRoll, got %d", vadOverlapFrames, len(v2.preRoll))
	}
	// Follow with short speech + quiet to ensure second segment also flushes cleanly
	for i := 0; i < vadMinSpeechFrames+5; i++ {
		_ = v2.PushFrame(voiced)
	}
	var secondChunk []byte
	for i := 0; i < vadEndSilenceFrames+2; i++ {
		if out := v2.PushFrame(quiet); out != nil {
			secondChunk = out
			break
		}
	}
	if len(secondChunk) == 0 {
		t.Fatalf("expected follow-up utterance after 8s cap to flush")
	}
}

func TestOpenAIConnectionTestRejectsChatOnlyEndpoint(t *testing.T) {
	// Simulate a Chat-only API (e.g. DeepSeek) where /audio/transcriptions returns 404
	chatOnlySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"测试"}}]}`))
			return
		}
		http.Error(w, `{"error":{"message":"audio transcriptions not supported"}}`, http.StatusNotFound)
	}))
	defer chatOnlySrv.Close()

	cfg := model.CallTranslationConfig{
		Enabled:        true,
		Provider:       "openai",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		OpenAIBaseURL:  chatOnlySrv.URL + "/v1",
		OpenAIAPIKey:   "sk-chat-only",
		ASRModel:       "whisper-1",
		ChatModel:      "deepseek-chat",
	}
	res := TestCallTranslationConfig(context.Background(), cfg)
	if res.OK {
		t.Fatalf("expected TestCallTranslationConfig to fail when /audio/transcriptions returns 404, got OK: %+v", res)
	}
	if !strings.Contains(res.Detail, "语音识别") {
		t.Fatalf("expected ASR error explanation, got %+v", res)
	}

	// Now verify a full mock supporting both ASR + Chat passes
	fullSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			_, _ = w.Write([]byte(`{"text":""}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"请按 1 继续"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fullSrv.Close()
	cfg.OpenAIBaseURL = fullSrv.URL + "/v1"
	okRes := TestCallTranslationConfig(context.Background(), cfg)
	if !okRes.OK {
		t.Fatalf("expected full ASR+Chat mock to pass TestCallTranslationConfig, got %+v", okRes)
	}
}

func TestCallTranslatorManualPauseCancelsInFlightRequest(t *testing.T) {
	reqStarted := make(chan struct{}, 1)
	releaseSrv := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		select {
		case reqStarted <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-releaseSrv:
		case <-time.After(10 * time.Second):
		}
	}))
	defer func() {
		close(releaseSrv)
		slowSrv.Close()
	}()

	bridge := NewCallAudioBridge(nil)
	defer bridge.Stop()

	cfg := model.CallTranslationConfig{
		Enabled:        true,
		Provider:       "gemini",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		GeminiBaseURL:  slowSrv.URL,
		GeminiAPIKey:   "AIza-cancel-test",
		GeminiModel:    "gemini-2.5-flash",
	}
	errReported := make(chan string, 1)
	sess, err := startCallTranslator(context.Background(), "call-cancel", bridge, cfg, nil, nil, func(msg string) {
		select {
		case errReported <- msg:
		default:
		}
	})
	if err != nil {
		t.Fatalf("startCallTranslator failed: %v", err)
	}

	makeSamples := func(amp int16) []int16 {
		out := make([]int16, BrowserFrameSamples)
		for i := range out {
			if i%2 == 0 {
				out[i] = amp
			} else {
				out[i] = -amp
			}
		}
		return out
	}

	// Push an utterance so workerLoop enters the slow HTTP request
	voiced := makeSamples(1800)
	quiet := makeSamples(10)
	for i := 0; i < vadMinSpeechFrames+5; i++ {
		bridge.broadcastPCM16(voiced)
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < vadEndSilenceFrames+2; i++ {
		bridge.broadcastPCM16(quiet)
		time.Sleep(time.Millisecond)
	}

	select {
	case <-reqStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for translator HTTP request to start")
	}

	startStop := time.Now()
	sess.Stop(false)
	select {
	case <-sess.doneCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("manual pause Stop(false) did not cancel in-flight request promptly")
	}
	if elapsed := time.Since(startStop); elapsed > time.Second {
		t.Fatalf("manual pause took too long to abort: %v", elapsed)
	}
	select {
	case msg := <-errReported:
		t.Fatalf("manual pause should not report cancellation as an error, got %q", msg)
	default:
	}
}

func TestGeminiThinkingConfigAndThoughtPartFiltering(t *testing.T) {
	var sawThinkingBudgetZero bool
	var sawLegacyThinkingConfig bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		genCfg, _ := body["generationConfig"].(map[string]interface{})
		if strings.Contains(r.URL.Path, "gemini-2.5-flash") {
			if tc, ok := genCfg["thinkingConfig"].(map[string]interface{}); ok {
				if budget, ok := tc["thinkingBudget"].(float64); ok && budget == 0 {
					sawThinkingBudgetZero = true
				}
			}
		} else if strings.Contains(r.URL.Path, "gemini-2.0-flash") {
			if _, ok := genCfg["thinkingConfig"]; ok {
				sawLegacyThinkingConfig = true
			}
		}
		w.Header().Set("Content-Type", "application/json")
		// Return a thought part BEFORE the real JSON answer part
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"thought":true,"text":"Let me listen carefully to the menu..."},{"text":"{\"original\":\"Press 3 to top up.\",\"translated\":\"按 3 进行充值。\"}"}]}}]}`))
	}))
	defer srv.Close()

	wav := encodePCM16ToWAV(makePCMFrame(1000), 16000)

	cfg25 := model.CallTranslationConfig{
		Enabled:        true,
		Provider:       "gemini",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		GeminiBaseURL:  srv.URL,
		GeminiAPIKey:   "AIza-test",
		GeminiModel:    "gemini-2.5-flash",
	}
	orig, trans, err := translateAudioSegment(context.Background(), srv.Client(), cfg25, wav, nil)
	if err != nil {
		t.Fatalf("gemini-2.5-flash failed: %v", err)
	}
	if !sawThinkingBudgetZero {
		t.Fatalf("expected gemini-2.5-flash request to set thinkingConfig.thinkingBudget=0")
	}
	if orig != "Press 3 to top up." || trans != "按 3 进行充值。" {
		t.Fatalf("expected thought part skipped, got orig=%q trans=%q", orig, trans)
	}

	cfg20 := cfg25
	cfg20.GeminiModel = "gemini-2.0-flash"
	if _, _, err := translateAudioSegment(context.Background(), srv.Client(), cfg20, wav, nil); err != nil {
		t.Fatalf("gemini-2.0-flash failed: %v", err)
	}
	if sawLegacyThinkingConfig {
		t.Fatalf("gemini-2.0-flash must NOT send thinkingConfig")
	}
}

func TestLowLatencyVADSoftClauseSplitAndInterimPreview(t *testing.T) {
	quiet := makePCMFrame(15)
	var v vadChunker

	var sawInterim bool
	for i := 0; i < vadSoftSplitFrames+2; i++ {
		amp := int16(1700)
		if i%4 == 0 {
			amp = 1100
		}
		if out := v.pushUtterance(makePCMFrame(amp)); out != nil {
			t.Fatalf("unexpected final flush before breath pause at frame %d", i)
		}
		if interim := v.peekInterim(); interim != nil {
			sawInterim = true
			if !interim.Interim || len(interim.PCM) == 0 {
				t.Fatalf("invalid interim snapshot: %+v", interim)
			}
		}
	}
	if !sawInterim {
		t.Fatalf("expected rolling interim preview during continuous >1.4s speech")
	}

	// A 260ms inter-clause breath pause (13 frames < vadEndSilenceFrames) must trigger a clean soft clause split
	// AND preserve vadSoftOverlapFrames in preRoll so the next clause's initial consonant is not clipped.
	var flushed *vadUtterance
	for i := 0; i < vadSoftSplitSilence; i++ {
		if out := v.pushUtterance(quiet); out != nil {
			flushed = out
			break
		}
	}
	if flushed == nil || len(flushed.PCM) == 0 {
		t.Fatalf("expected soft clause split after %d-frame breath pause", vadSoftSplitSilence)
	}
	if len(v.preRoll) != vadSoftOverlapFrames {
		t.Fatalf("expected %d overlap frames preserved on soft split, got %d", vadSoftOverlapFrames, len(v.preRoll))
	}

	// Verify spoken digit sequences ("4 ... [340ms pause] ... 8") stay grouped in one utterance instead of splitting
	var digitVAD vadChunker
	voiced := makePCMFrame(1600)
	for i := 0; i < 18; i++ { // 360ms digit "four"
		_ = digitVAD.pushUtterance(voiced)
	}
	for i := 0; i < 17; i++ { // 340ms inter-digit pause (< 480ms base end-silence)
		if out := digitVAD.pushUtterance(quiet); out != nil {
			t.Fatalf("340ms inter-digit pause prematurely split verification code at frame %d", i)
		}
	}
	for i := 0; i < 18; i++ { // 360ms digit "eight"
		_ = digitVAD.pushUtterance(voiced)
	}
	if fullCode := digitVAD.flushUtterance(); fullCode == nil {
		t.Fatalf("expected combined spoken digits to flush cleanly")
	}

	// Verify draft Chinese translation never blinks back to blank during re-recognition
	s := &callTranslatorSession{draftTrans: make(map[uint64]string)}
	if got := s.resolveOrStoreDraftTrans(1, "欢迎致电 2degrees"); got != "欢迎致电 2degrees" {
		t.Fatalf("unexpected stored draft: %q", got)
	}
	if got := s.resolveOrStoreDraftTrans(1, ""); got != "欢迎致电 2degrees" {
		t.Fatalf("empty re-recognition delta wiped existing Chinese draft: got %q", got)
	}
	if got := s.resolveOrStoreDraftTrans(1, "欢迎致电 2degrees，按 1"); got != "欢迎致电 2degrees，按 1" {
		t.Fatalf("new streaming token failed to update draft: got %q", got)
	}
}

func TestOpenAIInstantASRDeltaAndSSEChatStreaming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"Press 1 for balance."}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`data: {"choices":[{"delta":{"content":"按 1 "}}]}`,
				`data: {"choices":[{"delta":{"content":"查询余额。"}}]}`,
				`data: [DONE]`,
			}
			for _, line := range chunks {
				_, _ = io.WriteString(w, line+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := model.CallTranslationConfig{
		Enabled:        true,
		Provider:       "openai",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		OpenAIBaseURL:  srv.URL + "/v1",
		OpenAIAPIKey:   "sk-sse-test",
		ASRModel:       "whisper-large-v3-turbo",
		ChatModel:      "llama-3.3-70b-versatile",
	}

	type deltaPair struct {
		orig  string
		trans string
	}
	var deltas []deltaPair
	wav := encodePCM16ToWAV(makePCMFrame(1200), 16000)
	orig, trans, err := translateAudioSegmentStreaming(context.Background(), srv.Client(), cfg, wav, nil, func(o, tr string) {
		deltas = append(deltas, deltaPair{orig: o, trans: tr})
	})
	if err != nil {
		t.Fatalf("translateAudioSegmentStreaming(openai) failed: %v", err)
	}
	if orig != "Press 1 for balance." || trans != "按 1 查询余额。" {
		t.Fatalf("unexpected final output: orig=%q trans=%q", orig, trans)
	}
	if len(deltas) < 3 {
		t.Fatalf("expected instant ASR delta + 2 SSE chat deltas, got %+v", deltas)
	}
	if deltas[0].orig != "Press 1 for balance." || deltas[0].trans != "" {
		t.Fatalf("first delta must push English ASR immediately before translation finishes, got %+v", deltas[0])
	}
	if deltas[1].trans != "按 1" || deltas[len(deltas)-1].trans != "按 1 查询余额。" {
		t.Fatalf("unexpected SSE translation progression: %+v", deltas)
	}
}

func TestGeminiSSEStreamingAndTwoLineParser(t *testing.T) {
	if o, tr, isNone := parseGeminiBilingualStream("NO"); !isNone || o != "" || tr != "" {
		t.Fatalf("partial NONE prefix must be suppressed, got o=%q tr=%q isNone=%v", o, tr, isNone)
	}
	if o, tr, isNone := parseGeminiBilingualStream("ORIG: Code 8391\nTR"); isNone || o != "Code 8391" || tr != "" {
		t.Fatalf("partial TRAN tag must not leak into orig, got o=%q tr=%q isNone=%v", o, tr, isNone)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, ":streamGenerateContent") || r.URL.Query().Get("alt") != "sse" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		events := []string{
			`data: {"candidates":[{"content":{"parts":[{"thought":true,"text":"thinking..."}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"text":"ORIG: Your code "}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"text":"is 8391.\nTR"}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"text":"AN: 您的验证码"}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"text":"是 8391。"}]}}]}`,
		}
		for _, ev := range events {
			_, _ = io.WriteString(w, ev+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	cfg := model.CallTranslationConfig{
		Enabled:        true,
		Provider:       "gemini",
		SourceLanguage: "en",
		TargetLanguage: "zh-CN",
		GeminiBaseURL:  srv.URL,
		GeminiAPIKey:   "AIza-stream-test",
		GeminiModel:    "gemini-2.5-flash",
	}

	var seenOrigOnly, seenPartialZh bool
	wav := encodePCM16ToWAV(makePCMFrame(1200), 16000)
	orig, trans, err := translateAudioSegmentStreaming(context.Background(), srv.Client(), cfg, wav, nil, func(o, tr string) {
		if strings.HasPrefix(o, "Your code") && tr == "" {
			seenOrigOnly = true
		}
		if tr == "您的验证码" {
			seenPartialZh = true
		}
	})
	if err != nil {
		t.Fatalf("translateAudioSegmentStreaming(gemini) failed: %v", err)
	}
	if !seenOrigOnly || !seenPartialZh {
		t.Fatalf("expected progressive SSE deltas (seenOrigOnly=%v seenPartialZh=%v)", seenOrigOnly, seenPartialZh)
	}
	if orig != "Your code is 8391." || trans != "您的验证码是 8391。" {
		t.Fatalf("unexpected final Gemini stream result: orig=%q trans=%q", orig, trans)
	}
}

func TestPCMULowAmplitudeIVRSpeechNeverRatchetsNoiseFloorDeaf(t *testing.T) {
	var v vadChunker
	silence := makePCMFrame(18)

	// Simulate 5 consecutive low-amplitude G.711 PCMU IVR menu items (RMS 105..280, well below the old 300 threshold)
	for item := 0; item < 5; item++ {
		for i := 0; i < 10; i++ {
			_ = v.PushFrame(silence)
		}
		var flushed []byte
		for f := 0; f < 45; f++ {
			amp := int16(240)
			if f%3 == 1 {
				amp = 105 // soft syllable sustained via hysteresis
			} else if f%5 == 0 {
				amp = 285
			}
			if out := v.PushFrame(makePCMFrame(amp)); out != nil {
				flushed = out
			}
		}
		for s := 0; s < vadEndSilenceFrames+2 && flushed == nil; s++ {
			if out := v.PushFrame(silence); out != nil {
				flushed = out
			}
		}
		if len(flushed) == 0 {
			t.Fatalf("PCMU low-amplitude IVR sentence #%d was swallowed (noiseFloor=%v thresh=%v)", item+1, v.noiseFloor, v.speechThreshold())
		}
		if v.noiseFloor > vadIdleNoiseCap {
			t.Fatalf("noiseFloor ratcheted into speech range: %v > %v", v.noiseFloor, vadIdleNoiseCap)
		}
	}
}

func TestDecoupledASRLoopNeverBlockedBySlowChatAndLANProxyBypass(t *testing.T) {
	if got := effectiveProxyForEndpoint("http://172.16.0.20:8000/v1", "http://127.0.0.1:7890"); got != "" {
		t.Fatalf("expected private LAN NAS endpoint to bypass proxy, got %q", got)
	}
	if got := effectiveProxyForEndpoint("https://api.openai.com/v1", "http://127.0.0.1:7890"); got != "http://127.0.0.1:7890" {
		t.Fatalf("expected external endpoint to use proxy, got %q", got)
	}

	var asrCount atomic.Int32
	chatGate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			n := asrCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"text":"Menu option %d"}`, n)
		case "/v1/chat/completions":
			// Block Chat LLM until all 3 English sentences have already appeared on screen!
			<-chatGate
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"菜单选项译文"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bridge := NewCallAudioBridge(nil)
	defer bridge.Stop()

	cfg := model.CallTranslationConfig{
		Enabled:       true,
		Provider:      "openai",
		OpenAIBaseURL: srv.URL + "/v1",
		OpenAIAPIKey:  "local",
		ASRModel:      "faster-whisper-large-v3-turbo",
		ChatModel:     "slow-thinking-model",
	}

	var mu sync.Mutex
	liveOrigs := make(map[string]bool)
	allEnglishShown := make(chan struct{})
	finalDone := make(chan struct{})
	var finalCount int

	sess, err := startCallTranslator(
		context.Background(),
		"call-decouple",
		bridge,
		cfg,
		func(ev model.CallTranscriptLiveEvent) {
			if ev.Segment == nil {
				return
			}
			mu.Lock()
			if strings.HasPrefix(ev.Segment.Original, "Menu option ") {
				liveOrigs[ev.Segment.Original] = true
				if len(liveOrigs) == 3 {
					select {
					case <-allEnglishShown:
					default:
						close(allEnglishShown)
					}
				}
			}
			mu.Unlock()
		},
		func(seg model.CallTranscriptSegment) {
			mu.Lock()
			finalCount++
			if finalCount == 3 {
				close(finalDone)
			}
			mu.Unlock()
		},
		nil,
	)
	if err != nil {
		t.Fatalf("startCallTranslator failed: %v", err)
	}
	defer sess.Stop(false)

	makeSamples := func(amp int16) []int16 {
		out := make([]int16, BrowserFrameSamples)
		for i := range out {
			if i%2 == 0 {
				out[i] = amp
			} else {
				out[i] = -amp
			}
		}
		return out
	}
	voiced := makeSamples(500)
	quiet := makeSamples(10)

	// Push 3 consecutive spoken menu items while Chat LLM is completely blocked
	for item := 0; item < 3; item++ {
		for f := 0; f < vadMinSpeechFrames+4; f++ {
			bridge.broadcastPCM16(voiced)
			time.Sleep(time.Millisecond)
		}
		for s := 0; s < vadEndSilenceFrames+2; s++ {
			bridge.broadcastPCM16(quiet)
			time.Sleep(time.Millisecond)
		}
	}

	select {
	case <-allEnglishShown:
	case <-time.After(3 * time.Second):
		t.Fatalf("ASR loop was blocked by slow Chat LLM; only saw %d/3 live English sentences", len(liveOrigs))
	}

	// Now unblock slow Chat LLM and verify all 3 translations complete cleanly
	close(chatGate)
	select {
	case <-finalDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for parallel Chat workers to finalize all 3 segments")
	}
}
