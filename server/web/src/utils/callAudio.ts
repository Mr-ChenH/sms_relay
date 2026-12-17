export interface AudioBridgeStatus {
  connected: boolean
  micActive: boolean
  micLevel: number
  error: string
}

const TARGET_SAMPLE_RATE = 16000
const FRAME_SAMPLES = 320 // 20ms @ 16kHz
const MAX_WS_BUFFERED_BYTES = 6400

const DTMF_FREQS: Record<string, [number, number]> = {
  '1': [697, 1209],
  '2': [697, 1336],
  '3': [697, 1477],
  A: [697, 1633],
  '4': [770, 1209],
  '5': [770, 1336],
  '6': [770, 1477],
  B: [770, 1633],
  '7': [852, 1209],
  '8': [852, 1336],
  '9': [852, 1477],
  C: [852, 1633],
  '*': [941, 1209],
  '0': [941, 1336],
  '#': [941, 1477],
  D: [941, 1633]
}

const WORKLET_SOURCE = `
class SmsHubCallProcessor extends AudioWorkletProcessor {
  constructor() {
    super()
    this.ringSize = 16000 // 1000ms @ 16kHz
    this.ring = new Float32Array(this.ringSize)
    this.writePos = 0
    this.readPos = 0
    this.buffered = 0
    this.primed = false
    this.muted = false
    this.upCarry = new Float32Array(640)
    this.upCarryLen = 0
    this.inPhase = 0

    this.port.onmessage = (ev) => {
      const msg = ev.data
      if (!msg) return
      if (msg.type === 'mute') {
        this.muted = !!msg.muted
        return
      }
      if (msg.type === 'play' && msg.pcm instanceof ArrayBuffer) {
        const view = new DataView(msg.pcm)
        const count = msg.pcm.byteLength >> 1
        if (this.buffered + count > 9600) {
          // Cap jitter queue to 600ms by advancing readPos smoothly to 220ms
          const drop = (this.buffered + count) - 3520
          this.readPos = (this.readPos + drop) % this.ringSize
          this.buffered = Math.max(0, this.buffered - drop)
        }
        for (let i = 0; i < count; i++) {
          this.ring[this.writePos] = view.getInt16(i * 2, true) / 32768
          this.writePos = (this.writePos + 1) % this.ringSize
        }
        this.buffered += count
        // Prime with 100ms (1600 samples) jitter cushion for overseas IPSec VoWiFi tunnels
        if (!this.primed && this.buffered >= 1600) {
          this.primed = true
        }
      }
    }
  }

  process(inputs, outputs) {
    // 1. Continuous jitter-buffered speaker output (supports any hardware sampleRate)
    const outCh = outputs[0] && outputs[0][0]
    if (outCh) {
      if (!this.primed || this.buffered < 2) {
        outCh.fill(0)
        if (this.buffered === 0) this.primed = false
      } else {
        const baseStep = 16000 / sampleRate
        // Gentle 0.4% catch-up only when jitter buffer exceeds 240ms (3840 samples)
        const step = this.buffered > 3840 ? baseStep * 1.004 : baseStep
        for (let i = 0; i < outCh.length; i++) {
          if (this.buffered < 2) {
            outCh[i] = 0
            this.primed = false
            continue
          }
          const idx0 = Math.floor(this.readPos) % this.ringSize
          const idx1 = (idx0 + 1) % this.ringSize
          const frac = this.readPos - Math.floor(this.readPos)
          outCh[i] = this.ring[idx0] + (this.ring[idx1] - this.ring[idx0]) * frac
          const prevFloor = Math.floor(this.readPos)
          this.readPos += step
          const advanced = Math.floor(this.readPos) - prevFloor
          if (advanced > 0) {
            this.buffered = Math.max(0, this.buffered - advanced)
            if (this.readPos >= this.ringSize) {
              this.readPos -= this.ringSize
            }
          }
        }
      }
    }

    // 2. Anti-aliased microphone capture -> 20ms (320 samples @ 16kHz) PCM16LE frames
    const inCh = inputs[0] && inputs[0][0]
    if (inCh && inCh.length > 0 && !this.muted) {
      const ratio = sampleRate / 16000
      let peak = 0
      if (Math.abs(ratio - 1) < 0.001) {
        for (let i = 0; i < inCh.length; i++) {
          const s = inCh[i]
          const a = Math.abs(s)
          if (a > peak) peak = a
          this.upCarry[this.upCarryLen++] = s
        }
      } else {
        const taps = Math.max(2, Math.min(6, Math.round(ratio)))
        while (this.inPhase < inCh.length) {
          const center = Math.floor(this.inPhase)
          let acc = 0
          let count = 0
          for (let k = 0; k < taps; k++) {
            const idx = center - k
            if (idx >= 0 && idx < inCh.length) {
              acc += inCh[idx]
              count++
            }
          }
          const s = count > 0 ? acc / count : inCh[Math.min(center, inCh.length - 1)]
          const a = Math.abs(s)
          if (a > peak) peak = a
          this.upCarry[this.upCarryLen++] = s
          this.inPhase += ratio
        }
        this.inPhase -= inCh.length
      }

      while (this.upCarryLen >= 320) {
        const pcm16 = new Int16Array(320)
        for (let i = 0; i < 320; i++) {
          const clamped = Math.max(-1, Math.min(1, this.upCarry[i]))
          pcm16[i] = clamped < 0 ? clamped * 0x8000 : clamped * 0x7fff
        }
        const rem = this.upCarryLen - 320
        if (rem > 0) {
          this.upCarry.copyWithin(0, 320, this.upCarryLen)
        }
        this.upCarryLen = rem
        this.port.postMessage({ type: 'uplink', pcm: pcm16.buffer, peak }, [pcm16.buffer])
      }
    }
    return true
  }
}
registerProcessor('smshub-call-processor', SmsHubCallProcessor)
`

let cachedWorkletUrl: string | null = null
function getWorkletModuleUrl(): string {
  if (!cachedWorkletUrl) {
    const blob = new Blob([WORKLET_SOURCE], { type: 'application/javascript' })
    cachedWorkletUrl = URL.createObjectURL(blob)
  }
  return cachedWorkletUrl
}

function getAudioContextConstructor(): typeof AudioContext | null {
  return window.AudioContext || (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext || null
}

export class BrowserCallAudio {
  private ws: WebSocket | null = null
  private ctx: AudioContext | null = null
  private toneCtx: AudioContext | null = null
  private mediaStream: MediaStream | null = null
  private sourceNode: MediaStreamAudioSourceNode | null = null
  private workletNode: AudioWorkletNode | null = null
  private speakerFilterOut: AudioNode | null = null
  private fallbackSpeakerNode: ScriptProcessorNode | null = null
  private fallbackProcessor: ScriptProcessorNode | null = null
  private spkRing = new Float32Array(16000)
  private spkWritePos = 0
  private spkReadPos = 0
  private spkBuffered = 0
  private spkPrimed = false
  private spkLastSample = 0
  private ringTimer: number | null = null
  private ringIncoming: boolean | null = null
  private wsReconnectTimer: number | null = null
  private wsReconnectAttempts = 0
  private statusCb: ((s: AudioBridgeStatus) => void) | null = null
  private currentCallId = ''
  private attachSeq = 0
  private muted = false
  private lastMeterUpdateMs = 0
  private status: AudioBridgeStatus = {
    connected: false,
    micActive: false,
    micLevel: 0,
    error: ''
  }

  onStatusChange(cb: (s: AudioBridgeStatus) => void) {
    this.statusCb = cb
    cb({ ...this.status })
  }

  get activeCallId(): string {
    return this.currentCallId
  }

  setMuted(muted: boolean) {
    this.muted = muted
    if (this.mediaStream) {
      this.mediaStream.getAudioTracks().forEach((track) => {
        track.enabled = !muted
      })
    }
    if (this.workletNode) {
      this.workletNode.port.postMessage({ type: 'mute', muted })
    }
    if (muted) {
      this.updateStatus({ micLevel: 0 })
    }
  }

  async attachCall(callId: string, withMicrophone = true): Promise<void> {
    if (!callId) return
    if (this.currentCallId === callId && this.ws && this.ws.readyState <= WebSocket.OPEN) {
      return
    }
    this.detachCall()
    const seq = ++this.attachSeq
    this.currentCallId = callId
    this.muted = false
    this.stopRingtone()

    const AudioCtx = getAudioContextConstructor()
    if (!AudioCtx) {
      this.updateStatus({ error: '当前浏览器不支持 Web Audio API' })
      return
    }

    let ctx: AudioContext
    try {
      ctx = new AudioCtx({ sampleRate: TARGET_SAMPLE_RATE })
    } catch {
      try {
        ctx = new AudioCtx()
      } catch (err) {
        this.currentCallId = ''
        this.updateStatus({
          connected: false,
          micActive: false,
          error: err instanceof Error ? `音频初始化失败：${err.message}` : '音频初始化失败'
        })
        return
      }
    }
    this.ctx = ctx
    if (ctx.state === 'suspended') {
      await ctx.resume().catch(() => undefined)
    }
    if (seq !== this.attachSeq || this.currentCallId !== callId) {
      void ctx.close().catch(() => undefined)
      return
    }
    this.resetFallbackRing()
    const speakerDest = this.createVoiceCleanFilterChain(ctx)
    this.speakerFilterOut = speakerDest

    // Try initializing duplex AudioWorkletNode (supported on localhost & HTTPS)
    if (ctx.audioWorklet && typeof AudioWorkletNode !== 'undefined') {
      try {
        await ctx.audioWorklet.addModule(getWorkletModuleUrl())
        if (seq !== this.attachSeq || this.currentCallId !== callId) {
          return
        }
        const node = new AudioWorkletNode(ctx, 'smshub-call-processor', {
          numberOfInputs: 1,
          numberOfOutputs: 1,
          outputChannelCount: [1]
        })
        node.port.onmessage = (ev) => {
          const data = ev.data as { type?: string; pcm?: ArrayBuffer; peak?: number } | undefined
          if (!data || data.type !== 'uplink' || !data.pcm) return
          const now = performance.now()
          if (now - this.lastMeterUpdateMs >= 100) {
            this.lastMeterUpdateMs = now
            this.updateStatus({
              micActive: true,
              micLevel: this.muted ? 0 : Math.min(100, Math.round((data.peak || 0) * 180))
            })
          }
          if (!this.muted && this.ws && this.ws.readyState === WebSocket.OPEN && this.ws.bufferedAmount <= MAX_WS_BUFFERED_BYTES) {
            this.ws.send(data.pcm)
          }
        }
        node.connect(speakerDest)
        this.workletNode = node
      } catch {
        // Gracefully fall back to continuous ring-buffered ScriptProcessor speaker path
        this.workletNode = null
      }
    }
    if (!this.workletNode) {
      this.attachFallbackSpeaker(ctx, speakerDest)
    }

    const openAudioSocket = () => {
      if (seq !== this.attachSeq || this.currentCallId !== callId) return
      const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
      const wsUrl = `${proto}//${window.location.host}/api/admin/calls/audio?callId=${encodeURIComponent(callId)}`
      const ws = new WebSocket(wsUrl)
      ws.binaryType = 'arraybuffer'
      this.ws = ws

      ws.onopen = () => {
        if (seq === this.attachSeq && this.ws === ws) {
          this.wsReconnectAttempts = 0
          this.updateStatus({ connected: true, error: this.status.error === '语音 WebSocket 通道异常' ? '' : this.status.error })
        }
      }
      ws.onmessage = (ev) => {
        if (seq !== this.attachSeq || !(ev.data instanceof ArrayBuffer)) return
        this.playPCM16LE(ev.data)
      }
      ws.onerror = () => {
        if (seq === this.attachSeq && this.ws === ws) {
          this.updateStatus({ error: '语音 WebSocket 通道异常' })
        }
      }
      ws.onclose = () => {
        if (this.ws !== ws) return
        this.ws = null
        this.updateStatus({ connected: false })
        if (seq === this.attachSeq && this.currentCallId === callId && this.wsReconnectAttempts < 5) {
          const delay = Math.min(8000, 600 * Math.pow(1.8, this.wsReconnectAttempts))
          this.wsReconnectAttempts++
          this.wsReconnectTimer = window.setTimeout(() => {
            this.wsReconnectTimer = null
            openAudioSocket()
          }, delay)
        }
      }
    }
    openAudioSocket()

    if (!withMicrophone) return

    if (!navigator.mediaDevices?.getUserMedia) {
      this.updateStatus({
        micActive: false,
        error: window.isSecureContext
          ? '当前浏览器未提供麦克风采集接口（仍可收听对方语音）'
          : '非 HTTPS 局域网连接下浏览器限制麦克风权限（仍可收听对方语音，建议使用 localhost 或 HTTPS）'
      })
      return
    }

    try {
      const stream = await navigator.mediaDevices.getUserMedia({
        audio: {
          channelCount: 1,
          sampleRate: TARGET_SAMPLE_RATE,
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true
        }
      })
      if (seq !== this.attachSeq || this.currentCallId !== callId || !this.ctx) {
        stream.getTracks().forEach((t) => t.stop())
        return
      }
      stream.getAudioTracks().forEach((t) => {
        t.enabled = !this.muted
      })
      this.mediaStream = stream
      this.sourceNode = this.ctx.createMediaStreamSource(stream)

      if (this.workletNode) {
        this.sourceNode.connect(this.workletNode)
      } else {
        this.attachFallbackCapture(this.ctx, this.sourceNode)
      }
      this.updateStatus({ micActive: true, error: '' })
    } catch (err) {
      if (seq !== this.attachSeq) return
      this.updateStatus({
        micActive: false,
        error: err instanceof Error ? `麦克风未授权（仍可收听对方语音）：${err.message}` : '麦克风不可用（仍可收听对方语音）'
      })
    }
  }

  private attachFallbackCapture(ctx: AudioContext, source: MediaStreamAudioSourceNode) {
    const processor = ctx.createScriptProcessor(1024, 1, 1)
    this.fallbackProcessor = processor
    const inRate = ctx.sampleRate
    let carry: number[] = []

    processor.onaudioprocess = (event) => {
      if (this.muted || !this.ws || this.ws.readyState !== WebSocket.OPEN) return
      const input = event.inputBuffer.getChannelData(0)
      const resampled = resampleFloatTo16k(input, inRate)

      let peak = 0
      for (let i = 0; i < resampled.length; i++) {
        const abs = Math.abs(resampled[i])
        if (abs > peak) peak = abs
        carry.push(resampled[i])
      }
      const now = performance.now()
      if (now - this.lastMeterUpdateMs >= 100) {
        this.lastMeterUpdateMs = now
        this.updateStatus({ micActive: true, micLevel: Math.min(100, Math.round(peak * 180)) })
      }

      while (carry.length >= FRAME_SAMPLES) {
        const slice = carry.splice(0, FRAME_SAMPLES)
        const pcm16 = new Int16Array(FRAME_SAMPLES)
        for (let i = 0; i < FRAME_SAMPLES; i++) {
          const s = Math.max(-1, Math.min(1, slice[i]))
          pcm16[i] = s < 0 ? s * 0x8000 : s * 0x7fff
        }
        if (this.ws.bufferedAmount <= MAX_WS_BUFFERED_BYTES) {
          this.ws.send(pcm16.buffer)
        }
      }
    }

    const zeroGain = ctx.createGain()
    zeroGain.gain.value = 0
    source.connect(processor)
    processor.connect(zeroGain)
    zeroGain.connect(ctx.destination)
  }

  detachCall() {
    this.attachSeq++
    this.currentCallId = ''
    this.muted = false
    this.wsReconnectAttempts = 0
    if (this.wsReconnectTimer !== null) {
      window.clearTimeout(this.wsReconnectTimer)
      this.wsReconnectTimer = null
    }
    this.stopRingtone()
    if (this.workletNode) {
      this.workletNode.port.onmessage = null
      this.workletNode.disconnect()
      this.workletNode = null
    }
    if (this.fallbackSpeakerNode) {
      this.fallbackSpeakerNode.onaudioprocess = null
      this.fallbackSpeakerNode.disconnect()
      this.fallbackSpeakerNode = null
    }
    if (this.speakerFilterOut) {
      this.speakerFilterOut.disconnect()
      this.speakerFilterOut = null
    }
    this.resetFallbackRing()
    if (this.fallbackProcessor) {
      this.fallbackProcessor.disconnect()
      this.fallbackProcessor.onaudioprocess = null
      this.fallbackProcessor = null
    }
    if (this.sourceNode) {
      this.sourceNode.disconnect()
      this.sourceNode = null
    }
    if (this.mediaStream) {
      this.mediaStream.getTracks().forEach((t) => t.stop())
      this.mediaStream = null
    }
    if (this.ws) {
      try {
        this.ws.close()
      } catch {
        // ignore
      }
      this.ws = null
    }
    if (this.ctx) {
      void this.ctx.close().catch(() => undefined)
      this.ctx = null
    }
    this.updateStatus({ connected: false, micActive: false, micLevel: 0, error: '' })
  }

  dispose() {
    this.detachCall()
    if (this.toneCtx) {
      void this.toneCtx.close().catch(() => undefined)
      this.toneCtx = null
    }
  }

  private ensureToneContext(): AudioContext | null {
    if (this.ctx && this.ctx.state === 'running') {
      return this.ctx
    }
    if (!this.toneCtx || this.toneCtx.state === 'closed') {
      const AudioCtx = getAudioContextConstructor()
      if (!AudioCtx) return null
      this.toneCtx = new AudioCtx()
    }
    if (this.toneCtx.state === 'suspended') {
      void this.toneCtx.resume().catch(() => undefined)
    }
    return this.toneCtx
  }

  playKeypadTone(key: string) {
    const freqs = DTMF_FREQS[key.toUpperCase()]
    if (!freqs) return
    try {
      const ctx = this.ensureToneContext()
      if (!ctx) return
      const osc1 = ctx.createOscillator()
      const osc2 = ctx.createOscillator()
      const gain = ctx.createGain()
      osc1.frequency.value = freqs[0]
      osc2.frequency.value = freqs[1]
      gain.gain.setValueAtTime(0.06, ctx.currentTime)
      gain.gain.exponentialRampToValueAtTime(0.001, ctx.currentTime + 0.11)
      osc1.connect(gain)
      osc2.connect(gain)
      gain.connect(ctx.destination)
      osc1.start()
      osc2.start()
      const stopAt = ctx.currentTime + 0.12
      osc1.stop(stopAt)
      osc2.stop(stopAt)
      osc1.onended = () => {
        osc1.disconnect()
        osc2.disconnect()
        gain.disconnect()
      }
    } catch {
      // ignore if browser blocks autoplay before user gesture
    }
  }

  startRingtone(incoming: boolean) {
    if (this.ringTimer !== null) {
      if (this.ringIncoming === incoming) return
      this.stopRingtone()
    }
    this.ringIncoming = incoming
    const pulse = () => {
      try {
        const ctx = this.ensureToneContext()
        if (!ctx) return
        const osc1 = ctx.createOscillator()
        const osc2 = ctx.createOscillator()
        const gain = ctx.createGain()
        osc1.frequency.value = incoming ? 480 : 440
        osc2.frequency.value = incoming ? 620 : 480
        gain.gain.setValueAtTime(0.05, ctx.currentTime)
        gain.gain.exponentialRampToValueAtTime(0.001, ctx.currentTime + (incoming ? 0.65 : 0.9))
        osc1.connect(gain)
        osc2.connect(gain)
        gain.connect(ctx.destination)
        osc1.start()
        osc2.start()
        const dur = incoming ? 0.68 : 0.95
        osc1.stop(ctx.currentTime + dur)
        osc2.stop(ctx.currentTime + dur)
        osc1.onended = () => {
          osc1.disconnect()
          osc2.disconnect()
          gain.disconnect()
        }
      } catch {
        // ignore autoplay restrictions
      }
    }
    pulse()
    this.ringTimer = window.setInterval(pulse, incoming ? 1800 : 3000)
  }

  stopRingtone() {
    if (this.ringTimer !== null) {
      window.clearInterval(this.ringTimer)
      this.ringTimer = null
    }
    this.ringIncoming = null
  }

  private resetFallbackRing() {
    this.spkWritePos = 0
    this.spkReadPos = 0
    this.spkBuffered = 0
    this.spkPrimed = false
    this.spkLastSample = 0
  }

  // Band-limits telephony speaker output (85 Hz - 4100 Hz) to strip G.711 PCMU quantization hiss,
  // 8kHz->16kHz ultrasonic mirror images, and low-frequency hum for clean earpiece-like clarity.
  private createVoiceCleanFilterChain(ctx: AudioContext): AudioNode {
    try {
      const hp = ctx.createBiquadFilter()
      hp.type = 'highpass'
      hp.frequency.value = 85
      hp.Q.value = 0.707

      const lp = ctx.createBiquadFilter()
      lp.type = 'lowpass'
      lp.frequency.value = 4100
      lp.Q.value = 0.707

      hp.connect(lp)
      lp.connect(ctx.destination)
      return hp
    } catch {
      return ctx.destination
    }
  }

  // Continuous ring-buffered speaker playback for non-HTTPS LAN environments where AudioWorklet is unavailable.
  // Eliminates the 50x/sec createBufferSource micro-gap clicking and overlapping double-voice bugs.
  private attachFallbackSpeaker(ctx: AudioContext, dest: AudioNode) {
    const spk = ctx.createScriptProcessor(1024, 0, 1)
    const outRate = ctx.sampleRate || TARGET_SAMPLE_RATE
    const ringSize = this.spkRing.length

    spk.onaudioprocess = (ev) => {
      const outCh = ev.outputBuffer.getChannelData(0)
      if (!this.spkPrimed || this.spkBuffered < 2) {
        for (let i = 0; i < outCh.length; i++) {
          this.spkLastSample *= 0.92
          outCh[i] = Math.abs(this.spkLastSample) < 1e-5 ? 0 : this.spkLastSample
        }
        if (this.spkBuffered === 0) this.spkPrimed = false
        return
      }
      const baseStep = TARGET_SAMPLE_RATE / outRate
      const step = this.spkBuffered > 3840 ? baseStep * 1.004 : baseStep
      for (let i = 0; i < outCh.length; i++) {
        if (this.spkBuffered < 2) {
          this.spkLastSample *= 0.92
          outCh[i] = this.spkLastSample
          this.spkPrimed = false
          continue
        }
        const idx0 = Math.floor(this.spkReadPos) % ringSize
        const idx1 = (idx0 + 1) % ringSize
        const frac = this.spkReadPos - Math.floor(this.spkReadPos)
        const s = this.spkRing[idx0] + (this.spkRing[idx1] - this.spkRing[idx0]) * frac
        outCh[i] = s
        this.spkLastSample = s
        const prevFloor = Math.floor(this.spkReadPos)
        this.spkReadPos += step
        const advanced = Math.floor(this.spkReadPos) - prevFloor
        if (advanced > 0) {
          this.spkBuffered = Math.max(0, this.spkBuffered - advanced)
          if (this.spkReadPos >= ringSize) {
            this.spkReadPos -= ringSize
          }
        }
      }
    }
    spk.connect(dest)
    this.fallbackSpeakerNode = spk
  }

  private playPCM16LE(buf: ArrayBuffer) {
    if (!this.ctx || buf.byteLength < 2) return
    if (this.ctx.state === 'suspended') {
      void this.ctx.resume().catch(() => undefined)
    }

    if (this.workletNode) {
      this.workletNode.port.postMessage({ type: 'play', pcm: buf }, [buf])
      return
    }

    // Push into continuous jitter ring buffer consumed by attachFallbackSpeaker
    const view = new DataView(buf)
    const count = buf.byteLength >> 1
    const ringSize = this.spkRing.length
    if (this.spkBuffered + count > 9600) {
      const drop = (this.spkBuffered + count) - 3520
      this.spkReadPos = (this.spkReadPos + drop) % ringSize
      this.spkBuffered = Math.max(0, this.spkBuffered - drop)
    }
    for (let i = 0; i < count; i++) {
      this.spkRing[this.spkWritePos] = view.getInt16(i * 2, true) / 32768
      this.spkWritePos = (this.spkWritePos + 1) % ringSize
    }
    this.spkBuffered += count
    if (!this.spkPrimed && this.spkBuffered >= 1600) {
      this.spkPrimed = true
    }
  }

  private updateStatus(patch: Partial<AudioBridgeStatus>) {
    this.status = { ...this.status, ...patch }
    if (this.statusCb) {
      this.statusCb({ ...this.status })
    }
  }
}

function resampleFloatTo16k(input: Float32Array, inRate: number): Float32Array {
  if (inRate === TARGET_SAMPLE_RATE) return input
  const ratio = inRate / TARGET_SAMPLE_RATE
  const outLen = Math.round(input.length / ratio)
  const out = new Float32Array(outLen)
  const taps = Math.max(2, Math.min(6, Math.round(ratio)))
  for (let i = 0; i < outLen; i++) {
    const center = Math.floor(i * ratio)
    let sum = 0
    let count = 0
    for (let k = 0; k < taps; k++) {
      const idx = center - k
      if (idx >= 0 && idx < input.length) {
        sum += input[idx]
        count++
      }
    }
    out[i] = count > 0 ? sum / count : (input[Math.min(center, input.length - 1)] ?? 0)
  }
  return out
}
