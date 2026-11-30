package httpapi

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

type wsEventEnvelope struct {
	Type    string      `json:"type"`
	Payload interface{} `json:"payload,omitempty"`
	TS      string      `json:"ts"`
}

type eventHub struct {
	mu     sync.RWMutex
	closed bool
	nextID uint64
	subs   map[uint64]chan []byte
}

func newEventHub() *eventHub {
	return &eventHub{
		subs: make(map[uint64]chan []byte),
	}
}

func (h *eventHub) Subscribe() (<-chan []byte, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan []byte, 64)
	if h.closed {
		close(ch)
		return ch, func() {}
	}
	id := h.nextID
	h.nextID++
	h.subs[id] = ch

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			if existing, ok := h.subs[id]; ok {
				delete(h.subs, id)
				close(existing)
			}
			h.mu.Unlock()
		})
	}
	return ch, unsub
}

func (h *eventHub) Publish(eventType string, payload interface{}) {
	h.mu.RLock()
	if h.closed || len(h.subs) == 0 {
		h.mu.RUnlock()
		return
	}
	raw, err := json.Marshal(wsEventEnvelope{
		Type:    eventType,
		Payload: payload,
		TS:      time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		h.mu.RUnlock()
		return
	}
	for _, ch := range h.subs {
		select {
		case ch <- raw:
		default:
			// Drop oldest queued message if a slow tab falls behind
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- raw:
			default:
			}
		}
	}
	h.mu.RUnlock()
}

func (h *eventHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for id, ch := range h.subs {
		delete(h.subs, id)
		close(ch)
	}
}

func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request) {
	ws, err := s.upgradeWebSocket(w, r)
	if err != nil {
		return
	}
	defer ws.Close()

	ch, unsub := s.events.Subscribe()
	defer unsub()

	hello, _ := json.Marshal(wsEventEnvelope{
		Type: "connected",
		TS:   time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err := ws.WriteText(hello); err != nil {
		return
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()

	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-done:
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if err := ws.WriteText(msg); err != nil {
				return
			}
		case <-pingTicker.C:
			if err := ws.Ping(); err != nil {
				return
			}
		}
	}
}
