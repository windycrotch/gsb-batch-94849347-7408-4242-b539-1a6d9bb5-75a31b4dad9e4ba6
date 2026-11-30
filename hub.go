package main

import (
	"bytes"
	"sync"

	"github.com/gorilla/websocket"
)

const (
	nalTypeNonIDRCodedSlice = 1
	nalTypeIDRCodedSlice    = 5

	// clientSendBuffer bounds how far a single viewer may fall behind before
	// the server drops that viewer. At roughly 30 fps this is about one
	// second of video.
	clientSendBuffer = 30
)

// client is the state of a single viewer connection.
//
// seq and haveIDR are owned exclusively by the hub goroutine (the only place
// that reads or writes them). That single-writer discipline is what makes the
// per-viewer sequence numbers and keyframe state race-free even when many
// viewers register, disconnect and reconnect at the same time.
type client struct {
	hub      *hub
	conn     *websocket.Conn
	send     chan []byte
	done     chan struct{}
	stopOnce sync.Once

	seq     int  // sequence number of the next fragment (decode time = 330*seq)
	haveIDR bool // has a decodable starting keyframe been sent to this viewer?
}

// newClient creates a viewer that starts at the very beginning of a fresh
// playback timeline: fragment sequence 1, no keyframe yet.
func newClient(h *hub, conn *websocket.Conn) *client {
	return &client{
		hub:  h,
		conn: conn,
		send: make(chan []byte, clientSendBuffer),
		done: make(chan struct{}),
		seq:  1,
	}
}

// enqueue hands a message to the viewer's writer. It never blocks the hub,
// and it never closes the send channel, so a concurrent stop can never turn
// into a "send on closed channel" panic. A stopped viewer or a full queue
// reports false and the caller retires the viewer.
func (c *client) enqueue(msg []byte) bool {
	select {
	case <-c.done:
		return false
	default:
	}

	select {
	case c.send <- msg:
		return true
	case <-c.done:
		return false
	default:
		return false
	}
}

// stop retires a viewer exactly once. It asks the writer goroutine to exit
// and releases the connection. Repeated or concurrent calls are safe, which
// is what makes duplicate unregister requests harmless.
func (c *client) stop() {
	c.stopOnce.Do(func() {
		close(c.done)
		if c.conn != nil {
			_ = c.conn.Close()
		}
	})
}

// hub maintains the set of active viewers and fans NAL units out to them as
// MP4 fragments. All mutable state is confined to the goroutine running run().
type hub struct {
	clients    map[*client]struct{}
	nals       chan []byte
	register   chan *client
	unregister chan *client
	query      chan chan int
	quit       chan struct{}
	quitOnce   sync.Once
	width      uint16
	height     uint16
}

func newHub(width, height uint16) *hub {
	return &hub{
		clients:    make(map[*client]struct{}),
		nals:       make(chan []byte),
		register:   make(chan *client),
		unregister: make(chan *client),
		query:      make(chan chan int),
		quit:       make(chan struct{}),
		width:      width,
		height:     height,
	}
}

// viewerCount reports the number of registered viewers. The map is only ever
// read by the run goroutine, so the count is requested through it.
func (h *hub) viewerCount() int {
	out := make(chan int, 1)
	select {
	case h.query <- out:
		return <-out
	case <-h.quit:
		return 0
	}
}

// close retires every viewer and stops the run loop. It is idempotent.
func (h *hub) close() {
	h.quitOnce.Do(func() {
		close(h.quit)
	})
}

// retire asks the hub to unregister c. If the hub has already stopped it does
// nothing, so a late viewer cleanup can never block or panic.
func (h *hub) retire(c *client) {
	select {
	case <-h.quit:
		c.stop()
	case h.unregister <- c:
	}
}

// attach registers c, or reports false if the hub has already stopped.
func (h *hub) attach(c *client) bool {
	select {
	case <-h.quit:
		c.stop()
		return false
	case h.register <- c:
		return true
	}
}

// run serializes registration, removal and video fan-out.
func (h *hub) run() {
	for {
		select {
		case <-h.quit:
			for c := range h.clients {
				c.stop()
				delete(h.clients, c)
			}
			return
		case c := <-h.register:
			h.add(c)
		case c := <-h.unregister:
			h.remove(c)
		case out := <-h.query:
			out <- len(h.clients)
		case nal, ok := <-h.nals:
			if !ok {
				// Stop selecting on a closed source instead of spinning.
				h.nals = nil
				continue
			}
			h.broadcast(nal)
		}
	}
}

// add registers a viewer and sends it the initialization segment (ftyp+moov).
// No video is sent until a keyframe arrives.
func (h *hub) add(c *client) {
	h.clients[c] = struct{}{}

	var init bytes.Buffer
	writeFTYP(&init)
	writeMOOV(&init, h.width, h.height)
	if !c.enqueue(init.Bytes()) {
		h.remove(c)
	}
}

// remove retires a viewer. It is idempotent: removing the same viewer twice,
// removing an unknown viewer, or removing one already dropped for being slow
// is safe and never panics.
func (h *hub) remove(c *client) {
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
	}
	c.stop()
}

// broadcast packages one NAL unit for every viewer that is allowed to receive
// it. A viewer waits for a keyframe; thereafter each fragment it receives gets
// the next sequence number and a correspondingly increasing decode time.
func (h *hub) broadcast(nal []byte) {
	nal = trimStartCode(nal)
	if len(nal) == 0 {
		return
	}

	nalType := nal[0] & 0x1f
	if nalType != nalTypeIDRCodedSlice && nalType != nalTypeNonIDRCodedSlice {
		return
	}
	isIDR := nalType == nalTypeIDRCodedSlice

	for c := range h.clients {
		if !c.haveIDR {
			if !isIDR {
				// Never send a frame that depends on a keyframe the viewer
				// has not received yet.
				continue
			}
			c.haveIDR = true
		}

		var frag bytes.Buffer
		writeMOOF(&frag, c.seq, nal)
		writeMDAT(&frag, nal)

		if !c.enqueue(frag.Bytes()) {
			// Queue full or viewer already gone. Retire just this viewer;
			// every other viewer keeps its own stream untouched.
			h.remove(c)
			continue
		}
		c.seq++
	}
}

// trimStartCode removes an Annex B start code, accepting both the four byte
// and the three byte form. Misparsing these silently dropped whole frames in
// the original implementation.
func trimStartCode(b []byte) []byte {
	if len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 1 {
		return b[4:]
	}
	if len(b) >= 3 && b[0] == 0 && b[1] == 0 && b[2] == 1 {
		return b[3:]
	}
	return b
}
