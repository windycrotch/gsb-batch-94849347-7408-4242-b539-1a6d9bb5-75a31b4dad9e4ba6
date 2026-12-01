package handlers

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	fws "github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/template/html"
	gows "github.com/gofiber/websocket/v2"

	w "v/pkg/webrtc"
)

// startTestServer boots the real routes on a loopback listener and returns
// the base URL plus a cleanup function.
func startTestServer(t *testing.T) (string, func()) {
	t.Helper()

	resetRooms(t)

	engine := html.New("../../views", ".html")
	app := fiber.New(fiber.Config{Views: engine, DisableStartupMessage: true})

	app.Get("/room/create", RoomCreate)
	app.Get("/room/:uuid", Room)
	app.Get("/room/:uuid/websocket", gows.New(RoomWebsocket))
	app.Get("/room/:uuid/chat/websocket", gows.New(RoomChatWebsocket))
	app.Get("/room/:uuid/viewer/websocket", gows.New(RoomViewerWebsocket))
	app.Get("/stream/:suuid", Stream)
	app.Get("/stream/:suuid/websocket", gows.New(StreamWebsocket))
	app.Get("/stream/:suuid/chat/websocket", gows.New(StreamChatWebsocket))
	app.Get("/stream/:suuid/viewer/websocket", gows.New(StreamViewerWebsocket))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = app.Listener(ln) }()

	return "http://" + ln.Addr().String(), func() {
		_ = app.Shutdown()
		resetRooms(t)
	}
}

func resetRooms(t *testing.T) {
	t.Helper()
	w.RoomsLock.Lock()
	for _, room := range w.Rooms {
		room.Hub.Stop()
	}
	w.Rooms = map[string]*w.Room{}
	w.Streams = map[string]*w.Room{}
	w.RoomsLock.Unlock()
}

func httpGet(t *testing.T, url string) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body %s: %v", url, err)
	}
	return resp.StatusCode, string(body)
}

func dialWS(t *testing.T, base, path string) *fws.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(base, "http") + path
	conn, _, err := fws.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	return conn
}

// readUntil reads messages until one equals want. Any connection error or
// timeout fails the test.
func readUntil(t *testing.T, conn *fws.Conn, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for message %q", want)
		}
		conn.SetReadDeadline(time.Now().Add(remaining))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read error while waiting for %q: %v", want, err)
		}
		if string(msg) == want {
			return
		}
	}
}

func waitForState(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func roomGone(uuid string) func() bool {
	return func() bool {
		w.RoomsLock.RLock()
		defer w.RoomsLock.RUnlock()
		_, roomOK := w.Rooms[uuid]
		_, streamOK := w.Streams[w.StreamUUID(uuid)]
		return !roomOK && !streamOK
	}
}

func getRoom(uuid string) *w.Room {
	w.RoomsLock.RLock()
	defer w.RoomsLock.RUnlock()
	return w.Rooms[uuid]
}

func TestViewerCountTracksConnectionLifecycle(t *testing.T) {
	base, cleanup := startTestServer(t)
	defer cleanup()

	status, _ := httpGet(t, base+"/room/abc")
	if status != 200 {
		t.Fatalf("room page status %d, want 200", status)
	}

	v1 := dialWS(t, base, "/room/abc/viewer/websocket")
	readUntil(t, v1, "1", 5*time.Second)

	v2 := dialWS(t, base, "/room/abc/viewer/websocket")
	readUntil(t, v2, "2", 5*time.Second)

	// Closing one viewer must drop the count back to 1 on the other.
	if err := v1.Close(); err != nil {
		t.Fatalf("close v1: %v", err)
	}
	readUntil(t, v2, "1", 10*time.Second)

	// The stream page must exist while the room is alive.
	suuid := w.StreamUUID("abc")
	status, body := httpGet(t, base+"/stream/"+suuid)
	if status != 200 || !strings.Contains(body, `id="viewer-count"`) {
		t.Fatalf("stream page should be live while room exists (status %d)", status)
	}

	// Last viewer leaving must clean up the room and its stream mapping.
	if err := v2.Close(); err != nil {
		t.Fatalf("close v2: %v", err)
	}
	waitForState(t, "room and stream to be cleaned up", roomGone("abc"))

	// The old stream address now serves the "no such stream" page again.
	status, body = httpGet(t, base+"/stream/"+suuid)
	if status != 200 || !strings.Contains(body, "There is no stream") {
		t.Fatalf("expected no-stream page after cleanup (status %d)", status)
	}
}

func TestViewerCountConvergesAfterAbnormalClose(t *testing.T) {
	base, cleanup := startTestServer(t)
	defer cleanup()

	httpGet(t, base+"/room/abnormal")

	v1 := dialWS(t, base, "/room/abnormal/viewer/websocket")
	v2 := dialWS(t, base, "/room/abnormal/viewer/websocket")
	readUntil(t, v2, "2", 5*time.Second)

	// Simulate a tab crash: drop the TCP connection without a close frame.
	_ = v1.UnderlyingConn().Close()

	readUntil(t, v2, "1", 10*time.Second)

	if err := v2.Close(); err != nil {
		t.Fatalf("close v2: %v", err)
	}
	waitForState(t, "room cleanup after abnormal disconnect", roomGone("abnormal"))
}

func TestChatDisconnectAndBroadcastLiveness(t *testing.T) {
	base, cleanup := startTestServer(t)
	defer cleanup()

	httpGet(t, base+"/room/chatter")

	c1 := dialWS(t, base, "/room/chatter/chat/websocket")
	c2 := dialWS(t, base, "/room/chatter/chat/websocket")

	waitForState(t, "both chat clients registered", func() bool {
		room := getRoom("chatter")
		return room != nil && room.Hub.ClientCount() == 2
	})

	if err := c1.WriteMessage(fws.TextMessage, []byte("hello")); err != nil {
		t.Fatalf("write c1: %v", err)
	}
	readUntil(t, c1, "hello", 5*time.Second)
	readUntil(t, c2, "hello", 5*time.Second)

	// One client disconnects; it must be removed from the broadcast set.
	if err := c2.Close(); err != nil {
		t.Fatalf("close c2: %v", err)
	}
	waitForState(t, "disconnected client removed from hub", func() bool {
		room := getRoom("chatter")
		return room != nil && room.Hub.ClientCount() == 1
	})

	// Broadcasting must still work for the remaining client (not stuck).
	if err := c1.WriteMessage(fws.TextMessage, []byte("still here")); err != nil {
		t.Fatalf("write c1 after disconnect: %v", err)
	}
	readUntil(t, c1, "still here", 5*time.Second)

	// Last chat connection leaving cleans the room up.
	if err := c1.Close(); err != nil {
		t.Fatalf("close c1: %v", err)
	}
	waitForState(t, "room cleanup after last chat client leaves", roomGone("chatter"))
}

func TestRecreatedRoomStartsFromScratch(t *testing.T) {
	base, cleanup := startTestServer(t)
	defer cleanup()

	httpGet(t, base+"/room/reborn")
	v1 := dialWS(t, base, "/room/reborn/viewer/websocket")
	readUntil(t, v1, "1", 5*time.Second)
	if err := v1.Close(); err != nil {
		t.Fatalf("close v1: %v", err)
	}
	waitForState(t, "first room to be cleaned up", roomGone("reborn"))

	// Visiting the same address again must produce a brand new room whose
	// viewer count starts at zero, not a resurrected stale one.
	httpGet(t, base+"/room/reborn")
	v2 := dialWS(t, base, "/room/reborn/viewer/websocket")
	readUntil(t, v2, "1", 5*time.Second)
	if err := v2.Close(); err != nil {
		t.Fatalf("close v2: %v", err)
	}
	waitForState(t, "second room to be cleaned up", roomGone("reborn"))
}

func TestStreamPageMissingForUnknownStream(t *testing.T) {
	base, cleanup := startTestServer(t)
	defer cleanup()

	status, body := httpGet(t, base+"/stream/"+w.StreamUUID("never-created"))
	if status != 200 {
		t.Fatalf("status %d, want 200", status)
	}
	if !strings.Contains(body, "There is no stream") {
		t.Fatal("expected the no-stream page for an unknown stream id")
	}
}

func TestConcurrentViewerAndRoomPageAccess(t *testing.T) {
	base, cleanup := startTestServer(t)
	defer cleanup()

	const viewers = 6
	conns := make([]*fws.Conn, 0, viewers)
	for i := 0; i < viewers; i++ {
		// Interleave page loads with websocket connections; both entry
		// points share the same room state.
		httpGet(t, base+"/room/race")
		conns = append(conns, dialWS(t, base, "/room/race/viewer/websocket"))
	}

	readUntil(t, conns[viewers-1], fmt.Sprintf("%d", viewers), 10*time.Second)

	// Disconnect half of them, count must converge to the other half.
	for i := 0; i < viewers/2; i++ {
		_ = conns[i].Close()
	}
	readUntil(t, conns[viewers-1], fmt.Sprintf("%d", viewers-viewers/2), 10*time.Second)

	for i := viewers / 2; i < viewers; i++ {
		_ = conns[i].Close()
	}
	waitForState(t, "room cleanup after all viewers leave", roomGone("race"))
}
