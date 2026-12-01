package handlers

import (
	"fmt"
	"os"
	"strconv"
	"time"
	w "v/pkg/webrtc"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/websocket/v2"
	guuid "github.com/google/uuid"
)

func RoomCreate(c *fiber.Ctx) error {
	return c.Redirect(fmt.Sprintf("/room/%s", guuid.New().String()))
}

func Room(c *fiber.Ctx) error {
	uuid := c.Params("uuid")
	if uuid == "" {
		c.Status(400)
		return nil
	}

	ws := "ws"
	if os.Getenv("ENVIRONMENT") == "PRODUCTION" {
		ws = "wss"
	}

	room := w.GetOrCreateRoom(uuid)
	suuid := room.StreamUUID()
	return c.Render("peer", fiber.Map{
		"RoomWebsocketAddr":   fmt.Sprintf("%s://%s/room/%s/websocket", ws, c.Hostname(), uuid),
		"RoomLink":            fmt.Sprintf("%s://%s/room/%s", c.Protocol(), c.Hostname(), uuid),
		"ChatWebsocketAddr":   fmt.Sprintf("%s://%s/room/%s/chat/websocket", ws, c.Hostname(), uuid),
		"ViewerWebsocketAddr": fmt.Sprintf("%s://%s/room/%s/viewer/websocket", ws, c.Hostname(), uuid),
		"StreamLink":          fmt.Sprintf("%s://%s/stream/%s", c.Protocol(), c.Hostname(), suuid),
		"Type":                "room",
	}, "layouts/main")
}

func RoomWebsocket(c *websocket.Conn) {
	uuid := c.Params("uuid")
	if uuid == "" {
		return
	}

	room := w.AcquireRoom(uuid)
	defer room.Release()
	w.RoomConn(c, room.Peers)
}

func RoomViewerWebsocket(c *websocket.Conn) {
	uuid := c.Params("uuid")
	if uuid == "" {
		return
	}

	room := w.AcquireExistingRoom(uuid)
	if room == nil {
		return
	}
	defer room.Release()
	viewerConn(c, room.Peers)
}

// viewerConn reports the live viewer count once per second. The count is
// incremented when the connection is established and decremented exactly
// once when it ends (clean close, refresh or abnormal drop alike), so the
// number always converges to the real set of connected viewers.
func viewerConn(c *websocket.Conn, p *w.Peers) {
	p.AddViewer()
	defer p.RemoveViewer()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	defer c.Close()

	for range ticker.C {
		err := c.WriteMessage(websocket.TextMessage,
			[]byte(strconv.FormatInt(p.ViewerCount(), 10)))
		if err != nil {
			return
		}
	}
}
