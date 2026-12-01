package handlers

import (
	"v/pkg/chat"
	w "v/pkg/webrtc"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/websocket/v2"
)

func RoomChat(c *fiber.Ctx) error {
	return c.Render("chat", fiber.Map{}, "layouts/main")
}

func RoomChatWebsocket(c *websocket.Conn) {
	uuid := c.Params("uuid")
	if uuid == "" {
		return
	}

	room := w.AcquireExistingRoom(uuid)
	if room == nil || room.Hub == nil {
		return
	}
	defer room.Release()
	chat.PeerChatConn(c.Conn, room.Hub)
}

func StreamChatWebsocket(c *websocket.Conn) {
	suuid := c.Params("suuid")
	if suuid == "" {
		return
	}

	room := w.AcquireStream(suuid)
	if room == nil || room.Hub == nil {
		return
	}
	defer room.Release()
	chat.PeerChatConn(c.Conn, room.Hub)
}
