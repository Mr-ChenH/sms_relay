package vowifi

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	imsvoice "github.com/damonto/ims-go/ims/voice"
	"github.com/damonto/ims-go/ims/voice/codec/amr/amrnb"
	"github.com/damonto/ims-go/ims/voice/codec/amr/amrwb"
	"github.com/damonto/ims-go/ims/voice/codec/pcmu"
)

const (
	BrowserSampleRate   = 16000
	BrowserFrameSamples = 320 // 20ms @ 16kHz mono
	BrowserFrameBytes   = BrowserFrameSamples * 2
)

// RTPMediaEndpoint abstracts *imsvoice.Call so audio transcoding can be unit-tested cleanly.
type RTPMediaEndpoint interface {
	Media() imsvoice.NegotiatedMedia
	ReadRTP(ctx context.Context) ([]byte, error)
	WriteRTP(ctx context.Context, data []byte) error
}

// CallAudioBridge bridges browser WebSocket pcm16le@16000 frames <-> IMS RTP packets.
type CallAudioBridge struct {
	endpoint RTPMediaEndpoint
	muted    atomic.Bool

	micMu  sync.Mutex
	micBuf []int16 // 16kHz mono ring/FIFO capped to ~240ms to keep latency low

	subMu  sync.RWMutex
	nextID uint64
	subs   map[uint64]chan []byte

	stopOnce sync.Once
	done     chan struct{}
}

func NewCallAudioBridge(endpoint RTPMediaEndpoint) *CallAudioBridge {
	return &CallAudioBridge{
		endpoint: endpoint,
		micBuf:   make([]int16, 0, BrowserFrameSamples*12),
		subs:     make(map[uint64]chan []byte),
		done:     make(chan struct{}),
	}
}

func (b *CallAudioBridge) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		select {
		case <-b.done:
			cancel()
		case <-parent.Done():
			cancel()
		}
	}()
	go b.rxLoop(ctx)
	go b.txLoop(ctx)
}

func (b *CallAudioBridge) Stop() {
	b.stopOnce.Do(func() {
		close(b.done)
		b.subMu.Lock()
		for id, ch := range b.subs {
			delete(b.subs, id)
			close(ch)
		}
		b.subMu.Unlock()
	})
}

func (b *CallAudioBridge) SetMuted(muted bool) {
	b.muted.Store(muted)
}

// PushMicPCM16LE ingests raw little-endian signed 16-bit 16kHz mono PCM bytes from a browser client.
func (b *CallAudioBridge) PushMicPCM16LE(raw []byte) {
	nSamples := len(raw) / 2
	if nSamples == 0 || b.muted.Load() {
		return
	}
	b.micMu.Lock()
	defer b.micMu.Unlock()

	maxSamples := BrowserFrameSamples * 10 // Cap jitter buffer at 200ms so speech never lags
	if len(b.micBuf)+nSamples > maxSamples {
		drop := (len(b.micBuf) + nSamples) - maxSamples
		if drop >= len(b.micBuf) {
			b.micBuf = b.micBuf[:0]
		} else {
			copy(b.micBuf, b.micBuf[drop:])
			b.micBuf = b.micBuf[:len(b.micBuf)-drop]
		}
	}
	for i := 0; i < nSamples; i++ {
		sample := int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
		b.micBuf = append(b.micBuf, sample)
	}
}

// Subscribe registers a listener receiving 640-byte (20ms) pcm16le@16000 speaker frames.
func (b *CallAudioBridge) Subscribe() (<-chan []byte, func()) {
	b.subMu.Lock()
	defer b.subMu.Unlock()

	ch := make(chan []byte, 24)
	select {
	case <-b.done:
		close(ch)
		return ch, func() {}
	default:
	}

	id := b.nextID
	b.nextID++
	b.subs[id] = ch

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.subMu.Lock()
			if existing, ok := b.subs[id]; ok {
				delete(b.subs, id)
				close(existing)
			}
			b.subMu.Unlock()
		})
	}
	return ch, unsub
}

func (b *CallAudioBridge) broadcastPCM16(pcm16k []int16) {
	if len(pcm16k) == 0 {
		return
	}
	b.subMu.RLock()
	if len(b.subs) == 0 {
		b.subMu.RUnlock()
		return
	}
	buf := encodePCM16LE(pcm16k)
	for _, ch := range b.subs {
		select {
		case ch <- buf:
		default:
		}
	}
	b.subMu.RUnlock()
}

func (b *CallAudioBridge) popMicFrame(dst []int16) bool {
	b.micMu.Lock()
	defer b.micMu.Unlock()
	if b.muted.Load() || len(b.micBuf) < BrowserFrameSamples {
		clear(dst)
		return false
	}
	copy(dst, b.micBuf[:BrowserFrameSamples])
	copy(b.micBuf, b.micBuf[BrowserFrameSamples:])
	b.micBuf = b.micBuf[:len(b.micBuf)-BrowserFrameSamples]
	return true
}

func (b *CallAudioBridge) txLoop(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	var (
		wbEnc        *amrwb.Encoder
		wbEncMode    amrwb.Mode = -1
		nbEnc        *amrnb.Encoder
		nbEncMode    amrnb.Mode = -1
		seq                     = randomUint16()
		ts                      = randomUint32()
		ssrc                    = randomNonZeroUint32()
		firstFrame              = true
		pcm16k                  = make([]int16, BrowserFrameSamples)
		pcm8k                   = make([]int16, amrnb.FrameSamples)
		codecScratch            = make([]byte, 0, 160)
	)

	for {
		select {
		case <-ctx.Done():
			return
		case <-b.done:
			return
		case <-ticker.C:
			media := b.endpoint.Media()
			if media.Codec == "" && media.ClockRate == 0 {
				continue
			}
			hasAudio := b.popMicFrame(pcm16k)
			if !hasAudio && b.muted.Load() {
				// Advance RTP timestamp across muted silence without burning AMR-WB encoder CPU
				if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(string(media.Codec))), "AMR-WB") ||
					strings.EqualFold(strings.TrimSpace(string(media.Codec)), "AMRWB") {
					ts += 320
				} else {
					ts += 160
				}
				firstFrame = true
				continue
			}

			codecName := strings.ToUpper(strings.TrimSpace(string(media.Codec)))
			var (
				rtpPayload []byte
				frameTicks uint32 = 320
				err        error
			)

			switch codecName {
			case "AMR-WB", "AMRWB":
				targetMode := pickAMRWBMode(media.ModeSet)
				if wbEnc == nil || wbEncMode != targetMode {
					wbEnc, err = amrwb.NewEncoder(amrwb.Config{Mode: targetMode})
					if err != nil {
						continue
					}
					wbEncMode = targetMode
				}
				frame, encErr := wbEnc.Encode(codecScratch[:0], pcm16k)
				if encErr != nil {
					continue
				}
				codecScratch = frame.Data[:0]
				rtpPayload, err = (imsvoice.AMRPayloadCodec{Media: media}).Marshal(imsvoice.AMRPayload{
					CMR: imsvoice.AMRNoModeRequest,
					Frames: []imsvoice.AMRFrame{{
						FrameType: int(frame.Mode),
						Quality:   frame.Quality,
						Data:      frame.Data,
					}},
				})
				frameTicks = 320

			case "AMR":
				targetMode := pickAMRNBMode(media.ModeSet)
				if nbEnc == nil || nbEncMode != targetMode {
					nbEnc, err = amrnb.NewEncoder(amrnb.Config{Mode: targetMode})
					if err != nil {
						continue
					}
					nbEncMode = targetMode
				}
				downsample16kTo8k(pcm16k, pcm8k)
				frame, encErr := nbEnc.Encode(codecScratch[:0], pcm8k)
				if encErr != nil {
					continue
				}
				codecScratch = frame.Data[:0]
				rtpPayload, err = (imsvoice.AMRPayloadCodec{Media: media}).Marshal(imsvoice.AMRPayload{
					CMR: imsvoice.AMRNoModeRequest,
					Frames: []imsvoice.AMRFrame{{
						FrameType: int(frame.Mode),
						Quality:   frame.Quality,
						Data:      frame.Data,
					}},
				})
				frameTicks = 160

			case "PCMU":
				downsample16kTo8k(pcm16k, pcm8k)
				rtpPayload = pcmu.AppendEncode(nil, pcm8k)
				frameTicks = 160

			default:
				continue
			}

			if err != nil || len(rtpPayload) == 0 {
				continue
			}

			wire, err := (imsvoice.RTPPacket{
				PayloadType:    media.PayloadType,
				SequenceNumber: seq,
				Timestamp:      ts,
				SSRC:           ssrc,
				Marker:         firstFrame,
				Payload:        rtpPayload,
			}).MarshalBinary()
			if err != nil {
				continue
			}
			if writeErr := b.endpoint.WriteRTP(ctx, wire); writeErr == nil {
				firstFrame = false
				seq++
			}
			ts += frameTicks
		}
	}
}

func (b *CallAudioBridge) rxLoop(ctx context.Context) {
	var (
		wbDec       = amrwb.NewDecoder()
		nbDec       = amrnb.NewDecoder()
		pkt         imsvoice.RTPPacket
		pcmDst      = make([]int16, 0, BrowserFrameSamples*2)
		pcm16Up     = make([]int16, BrowserFrameSamples)
		lastGood16k = make([]int16, BrowserFrameSamples)
		plcScratch  = make([]int16, BrowserFrameSamples)
		haveGood    bool
		haveSeq     bool
		lastSeq     uint16
		lastSSRC    uint32
		prev8k      int16
	)

	emitGood16k := func(samples []int16) {
		if len(samples) == BrowserFrameSamples {
			copy(lastGood16k, samples)
			haveGood = true
		}
		b.broadcastPCM16(samples)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-b.done:
			return
		default:
		}

		raw, err := b.endpoint.ReadRTP(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			select {
			case <-b.done:
				return
			case <-ctx.Done():
				return
			case <-time.After(25 * time.Millisecond):
				continue
			}
		}
		if err := pkt.UnmarshalBinary(raw); err != nil {
			continue
		}

		media := b.endpoint.Media()
		if media.DTMF != nil && pkt.PayloadType == media.DTMF.PayloadType {
			continue
		}

		if haveSeq && pkt.SSRC == lastSSRC {
			delta := int16(pkt.SequenceNumber - lastSeq)
			if delta <= 0 {
				// Drop duplicate or late out-of-order RTP packets
				continue
			}
			if delta > 1 && delta <= 6 && haveGood {
				// Smooth decay to zero across lost RTP frames (avoids 50Hz cyclic waveform buzz)
				missing := int(delta - 1)
				lastSample := int32(lastGood16k[len(lastGood16k)-1])
				for m := 0; m < missing; m++ {
					for i := range plcScratch {
						lastSample = (lastSample * 245) >> 8
						plcScratch[i] = int16(lastSample)
					}
					b.broadcastPCM16(plcScratch)
				}
			}
		}
		haveSeq = true
		lastSeq = pkt.SequenceNumber
		lastSSRC = pkt.SSRC

		codecForPkt := media
		if media.RemoteFormat.Codec != "" && pkt.PayloadType == media.RemoteFormat.PayloadType {
			codecForPkt.AudioFormat = media.RemoteFormat
		}
		codecName := strings.ToUpper(strings.TrimSpace(string(codecForPkt.Codec)))

		switch codecName {
		case "AMR-WB", "AMRWB":
			amrPkt, decErr := (imsvoice.AMRPayloadCodec{Media: codecForPkt}).Unmarshal(pkt.Payload)
			if decErr != nil {
				continue
			}
			for _, frame := range amrPkt.Frames {
				samples, fErr := wbDec.Decode(pcmDst[:0], amrwb.Frame{
					Mode:    amrwb.Mode(frame.FrameType),
					Quality: frame.Quality,
					Data:    frame.Data,
				})
				if fErr != nil || len(samples) == 0 {
					continue
				}
				pcmDst = samples[:0]
				emitGood16k(samples)
			}

		case "AMR":
			amrPkt, decErr := (imsvoice.AMRPayloadCodec{Media: codecForPkt}).Unmarshal(pkt.Payload)
			if decErr != nil {
				continue
			}
			for _, frame := range amrPkt.Frames {
				samples8k, fErr := nbDec.Decode(pcmDst[:0], amrnb.Frame{
					Mode:    amrnb.Mode(frame.FrameType),
					Quality: frame.Quality,
					Data:    frame.Data,
				})
				if fErr != nil || len(samples8k) == 0 {
					continue
				}
				pcmDst = samples8k[:0]
				out := upsample8kTo16k(samples8k, pcm16Up, &prev8k)
				emitGood16k(out)
			}

		case "PCMU":
			samples8k := pcmu.AppendDecode(pcmDst[:0], pkt.Payload)
			if len(samples8k) == 0 {
				continue
			}
			pcmDst = samples8k[:0]
			out := upsample8kTo16k(samples8k, pcm16Up, &prev8k)
			emitGood16k(out)
		}
	}
}

func pickAMRWBMode(modeSet string) amrwb.Mode {
	if strings.TrimSpace(modeSet) == "" {
		return amrwb.Mode2385
	}
	best := amrwb.Mode(-1)
	for _, part := range strings.Split(modeSet, ",") {
		if v, err := strconv.Atoi(strings.TrimSpace(part)); err == nil {
			m := amrwb.Mode(v)
			if amrwb.ValidMode(m) && m > best {
				best = m
			}
		}
	}
	if best < 0 {
		return amrwb.Mode1265
	}
	return best
}

func pickAMRNBMode(modeSet string) amrnb.Mode {
	if strings.TrimSpace(modeSet) == "" {
		return amrnb.Mode1220
	}
	best := amrnb.Mode(-1)
	for _, part := range strings.Split(modeSet, ",") {
		if v, err := strconv.Atoi(strings.TrimSpace(part)); err == nil {
			m := amrnb.Mode(v)
			if m >= amrnb.Mode475 && m <= amrnb.Mode1220 && m > best {
				best = m
			}
		}
	}
	if best < 0 {
		return amrnb.Mode1220
	}
	return best
}

func downsample16kTo8k(src16k, dst8k []int16) {
	n := min(len(dst8k), len(src16k)/2)
	for i := 0; i < n; i++ {
		dst8k[i] = int16((int32(src16k[2*i]) + int32(src16k[2*i+1])) / 2)
	}
}

func upsample8kTo16k(src8k, dst16k []int16, prev *int16) []int16 {
	needed := len(src8k) * 2
	if cap(dst16k) < needed {
		dst16k = make([]int16, needed)
	} else {
		dst16k = dst16k[:needed]
	}
	n := len(src8k)
	if n == 0 {
		return dst16k
	}
	p0 := int32(*prev)
	for i := 0; i < n; i++ {
		var pm1 int32
		if i == 0 {
			pm1 = p0
		} else {
			pm1 = int32(src8k[i-1])
		}
		p1 := int32(src8k[i])
		var p2 int32
		if i+1 < n {
			p2 = int32(src8k[i+1])
		} else {
			p2 = p1
		}
		// 4-tap Catmull-Rom midpoint interpolation + light de-clicking reduces 4-8kHz PCMU imaging hiss
		mid := (-pm1 + 9*p0 + 9*p1 - p2 + 8) >> 4
		if mid > 32767 {
			mid = 32767
		} else if mid < -32768 {
			mid = -32768
		}
		dst16k[2*i] = int16(mid)
		dst16k[2*i+1] = int16(p1)
		p0 = p1
	}
	*prev = int16(p0)
	return dst16k
}

func encodePCM16LE(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(s))
	}
	return out
}

func randomUint16() uint16 {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint16(b[:])
}

func randomUint32() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

func randomNonZeroUint32() uint32 {
	if v := randomUint32(); v != 0 {
		return v
	}
	return 0x534d5301
}
