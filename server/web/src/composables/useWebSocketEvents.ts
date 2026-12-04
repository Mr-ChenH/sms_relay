import { onBeforeUnmount, ref } from 'vue'
import type { WsEventEnvelope } from '../types'

export function useWebSocketEvents(
  onEvent: (event: WsEventEnvelope) => void,
  onAuthCheck?: () => Promise<void> | void
) {
  const connected = ref(false)
  let ws: WebSocket | null = null
  let reconnectTimer: number | null = null
  let backoffMs = 500
  let consecutiveFailures = 0
  let stopped = false

  function clearReconnectTimer() {
    if (reconnectTimer !== null) {
      window.clearTimeout(reconnectTimer)
      reconnectTimer = null
    }
  }

  function scheduleReconnect() {
    if (stopped || reconnectTimer !== null) return
    const delay = backoffMs
    backoffMs = Math.min(15000, Math.round(backoffMs * 1.8))
    reconnectTimer = window.setTimeout(() => {
      reconnectTimer = null
      connect()
    }, delay)
  }

  function connect() {
    if (stopped) return
    clearReconnectTimer()
    if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
      return
    }

    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
    const url = `${proto}//${window.location.host}/api/ws/events`
    let socket: WebSocket
    try {
      socket = new WebSocket(url)
    } catch {
      scheduleReconnect()
      return
    }
    ws = socket

    socket.onopen = () => {
      if (ws !== socket) return
      connected.value = true
      backoffMs = 500
      consecutiveFailures = 0
    }

    socket.onmessage = (ev) => {
      if (typeof ev.data !== 'string') return
      try {
        const parsed = JSON.parse(ev.data) as WsEventEnvelope
        if (parsed && typeof parsed.type === 'string') {
          onEvent(parsed)
        }
      } catch {
        // ignore malformed frame
      }
    }

    socket.onerror = () => {
      // onclose will handle backoff reconnect
    }

    socket.onclose = () => {
      if (ws === socket) {
        ws = null
        const wasConnected = connected.value
        connected.value = false
        if (!wasConnected) {
          consecutiveFailures++
          if (consecutiveFailures === 2 && onAuthCheck) {
            void onAuthCheck()
          }
        }
        scheduleReconnect()
      }
    }
  }

  function disconnect() {
    stopped = true
    clearReconnectTimer()
    if (ws) {
      const cur = ws
      ws = null
      try {
        cur.close()
      } catch {
        // ignore
      }
    }
    connected.value = false
  }

  function restart() {
    stopped = false
    backoffMs = 500
    consecutiveFailures = 0
    if (ws) {
      const cur = ws
      ws = null
      try {
        cur.close()
      } catch {
        // ignore
      }
    }
    connect()
  }

  onBeforeUnmount(() => {
    disconnect()
  })

  return {
    connected,
    connect,
    disconnect,
    restart
  }
}
