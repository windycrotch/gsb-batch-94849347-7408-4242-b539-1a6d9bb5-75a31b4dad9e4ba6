package chat

import (
	"sync"
	"sync/atomic"
)

// Hub fans chat messages out to the connected clients of one room. It is
// stopped when the owning room is cleaned up; after Stop, pending and future
// register/unregister/broadcast sends from clients never block, and every
// remaining client's Send channel is closed exactly once (all closes happen
// inside Run's goroutine).
type Hub struct {
	clients    map[*Client]bool
	broadcast  chan []byte
	register   chan *Client
	unregister chan *Client
	done       chan struct{}
	stopOnce   sync.Once
	count      int64
}

func NewHub() *Hub {
	return &Hub{
		broadcast:  make(chan []byte),
		register:   make(chan *Client),
		unregister: make(chan *Client),
		clients:    make(map[*Client]bool),
		done:       make(chan struct{}),
	}
}

// Stop shuts the hub down. It is idempotent. Run will close every registered
// client's Send channel and then return.
func (h *Hub) Stop() {
	h.stopOnce.Do(func() {
		close(h.done)
	})
}

// Done is closed once Stop has been called. Clients select on it so they
// never block forever on a hub that is gone.
func (h *Hub) Done() <-chan struct{} {
	return h.done
}

// ClientCount returns the number of currently registered clients.
func (h *Hub) ClientCount() int64 {
	return atomic.LoadInt64(&h.count)
}

func (h *Hub) Run() {
	for {
		select {
		case <-h.done:
			for client := range h.clients {
				close(client.Send)
				delete(h.clients, client)
			}
			atomic.StoreInt64(&h.count, 0)
			return
		case client := <-h.register:
			h.clients[client] = true
			atomic.AddInt64(&h.count, 1)
		case client := <-h.unregister:
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.Send)
				atomic.AddInt64(&h.count, -1)
			}
		case message := <-h.broadcast:
			for client := range h.clients {
				select {
				case client.Send <- message:
				default:
					// A client that is not draining its queue must
					// not stall the broadcast for everyone else:
					// drop it from the set instead.
					close(client.Send)
					delete(h.clients, client)
					atomic.AddInt64(&h.count, -1)
				}
			}
		}
	}
}
