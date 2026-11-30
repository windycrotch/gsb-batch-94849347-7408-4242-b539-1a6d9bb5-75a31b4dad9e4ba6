// BerryMSE: Low-latency live video via Media Source Extensions (MSE)
// Copyright (C) 2020 Chris Hiszpanski
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/gorilla/websocket"
	"github.com/markbates/pkger"
)

// Command line flag parameters
var (
	flagListen string
)

func init() {
	flag.StringVar(
		&flagListen, "l", "localhost:2020", "listen on host:port",
	)
}

const (
	// Video geometry advertised in the initialization segment.
	videoWidth  = 1280
	videoHeight = 720

	// Time allowed to write a message to the peer.
	writeWait = 10 * time.Second

	// Time allowed to read the next pong message from the peer.
	pongWait = 60 * time.Second

	// Send pings to peer with this period. Must be less than pongWait.
	pingPeriod = (pongWait * 9) / 10
)

// Websocket parameters
var upgrader = websocket.Upgrader{
	// Tune read buffers for short acknowledgement messages
	ReadBufferSize: 256,

	// Tune write buffers to comfortably fit most all B and P frames.
	WriteBufferSize: 8192,

	// Allow any origin for demo purposes
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

// Handle websocket client connections
func serveWs(h *hub, w http.ResponseWriter, r *http.Request) {
	// Upgrade websocket connection from HTTP to TCP
	conn, err := upgrader.Upgrade(w, r, nil)
	if nil != err {
		log.Println(err)
		return
	}

	// Instantiate client. Registration is delivered to the hub goroutine,
	// which is the only writer of client state and of the fragment stream.
	c := newClient(h, conn)
	if !h.attach(c) {
		return // server is shutting down
	}

	// Go routine writes new MP4 fragment to client websocket
	go writePump(c)

	// Go routine reads (and discards) peer messages, keeping the connection's
	// read side drained so disconnects and control frames are observed.
	go readPump(c)
}

// readPump consumes client messages and notices when the peer goes away.
func readPump(c *client) {
	defer func() {
		c.hub.retire(c)
	}()

	c.conn.SetReadLimit(512)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		if _, _, err := c.conn.NextReader(); nil != err {
			return
		}
	}
}

// writePump serializes all writes for one viewer. Since the hub never writes
// to the connection directly, a slow or vanished viewer can only ever stall
// or fail its own writer goroutine, never the shared broadcast loop.
func writePump(c *client) {
	ping := time.NewTicker(pingPeriod)
	defer func() {
		ping.Stop()
		c.stop()
		c.hub.retire(c)
	}()

	for {
		select {
		case <-c.done:
			// Hub retired this viewer.
			return

		case frag := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			w, err := c.conn.NextWriter(websocket.BinaryMessage)
			if nil != err {
				return
			}
			if _, err := w.Write(frag); nil != err {
				return
			}
			if err := w.Close(); nil != err {
				return
			}

		case <-ping.C:
			if err := c.conn.WriteControl(
				websocket.PingMessage, nil,
				time.Now().Add(writeWait),
			); nil != err {
				return
			}
		}
	}
}

// newMux wires the websocket endpoint and the embedded static page.
func newMux(h *hub) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/websocket", func(w http.ResponseWriter, r *http.Request) {
		serveWs(h, w, r)
	})
	mux.Handle("/", http.FileServer(pkger.Dir("/web/static")))
	return mux
}

func main() {
	flag.Parse()

	if flagSelftest {
		os.Exit(runSelftest())
	}

	// Parse host:port into host and port
	host, port, err := net.SplitHostPort(flagListen)
	if nil != err {
		log.Fatal(err)
	}

	// One-to-many hub broadcasts NAL units as MP4 fragments to clients
	hub := newHub(videoWidth, videoHeight)
	go hub.run()

	// Open source. A file replay is used when -source is set, otherwise the
	// camera at /dev/video0. This keeps the normal camera behavior unchanged
	// while making the full pipeline runnable on any machine.
	var src *source
	if flagSource != "" {
		src, err = newFileSource(hub, flagSource)
		if nil != err {
			log.Fatal(err)
		}
	} else {
		src, err = newCameraSource(hub, "/dev/video0")
		if nil != err {
			log.Fatal(err)
		}
	}
	go src.run()

	// Start server
	fmt.Printf("Listening on http://%v:%v\n", host, port)
	log.Fatal(http.ListenAndServe(flagListen, newMux(hub)))
}
