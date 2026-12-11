// Package hub fans out pre-encoded messages to connected clients.
//
// Publish never blocks: a subscriber whose buffer is full is dropped (its
// channel is closed). A dropped client reconnects and resumes from its last
// seen event ID, so dropping is always safe and never stalls the writer.
package hub

import "sync"

const subBuffer = 1024

type Sub struct {
	C <-chan []byte
	c chan []byte
}

type Hub struct {
	mu   sync.Mutex
	subs map[*Sub]struct{}
}

func New() *Hub {
	return &Hub{subs: map[*Sub]struct{}{}}
}

func (h *Hub) Subscribe() *Sub {
	c := make(chan []byte, subBuffer)
	s := &Sub{C: c, c: c}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

func (h *Hub) Unsubscribe(s *Sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[s]; ok {
		delete(h.subs, s)
		close(s.c)
	}
}

func (h *Hub) Publish(msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		select {
		case s.c <- msg:
		default:
			delete(h.subs, s)
			close(s.c)
		}
	}
}
