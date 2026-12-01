package gopher

import (
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hewiefreeman/GopherGameServer/core"
)

const testRoomType = "testRoomType"

// freePort reserves and immediately releases a TCP port so the test server can bind it.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("could not reserve a free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// testSettings builds ServerSettings suitable for an in-process test run on a random free port.
func testSettings(t *testing.T, maxConns int, recoveryDir string) *ServerSettings {
	t.Helper()
	return &ServerSettings{
		ServerName:     "!server!",
		MaxConnections: maxConns,

		HostName:  "127.0.0.1",
		HostAlias: "127.0.0.1",
		IP:        "127.0.0.1",
		Port:      freePort(t),

		OriginOnly: false,

		MultiConnect:   false,
		KickDupOnLogin: false,

		UserRoomControl:   true,
		RoomDeleteOnLeave: false, // keep user-owned rooms so recovery can bring them back

		EnableSqlFeatures: false,

		EnableRecovery:   recoveryDir != "",
		RecoveryLocation: recoveryDir,

		AdminLogin:    "admin",
		AdminPassword: "password",
	}
}

// startTestServer starts the gopher server in a goroutine and waits until its listener accepts
// TCP connections. Readiness is established with a raw TCP dial (which succeeds regardless of any
// application-layer handshake rejection) rather than by reading package lifecycle flags, which
// would race with Start. Room types must be registered first.
func startTestServer(t *testing.T, s *ServerSettings) {
	t.Helper()
	go Start(s)
	addr := s.IP + ":" + strconv.Itoa(s.Port)
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		lastErr = err
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("server did not start in time: %v", lastErr)
}

func wsURL(s *ServerSettings) string {
	return "ws://" + s.IP + ":" + strconv.Itoa(s.Port) + "/ws"
}

func dialWS(t *testing.T, s *ServerSettings) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
	return dialer.Dial(wsURL(s), nil)
}

// waitForListener keeps dialing until a websocket connection is established.
func waitForListener(t *testing.T, s *ServerSettings) *websocket.Conn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, _, err := dialWS(t, s)
		if err == nil {
			return conn
		}
		lastErr = err
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("listener never came up: %v", lastErr)
	return nil
}

// dialExpectRejected dials and asserts the HTTP handshake is rejected with the given status code.
func dialExpectRejected(t *testing.T, s *ServerSettings, wantStatus int) {
	t.Helper()
	_, resp, err := dialWS(t, s)
	if err == nil {
		t.Fatal("expected handshake to be rejected, but it succeeded")
	}
	if resp == nil {
		t.Fatalf("expected HTTP response with status %d, got no response: %v", wantStatus, err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("expected status %d, got %d", wantStatus, resp.StatusCode)
	}
}

// loginAs performs the gopher guest/name login over an established connection and blocks until
// the server's login response is received. Waiting for the response matters because the server
// writes it from the session goroutine; issuing another write before that response completes would
// race on the same websocket (gorilla allows only one concurrent writer).
func loginAs(t *testing.T, conn *websocket.Conn, name string) {
	t.Helper()
	msg := map[string]interface{}{
		"a": "li",
		"p": map[string]interface{}{"n": name, "g": true},
	}
	if err := conn.WriteJSON(msg); err != nil {
		t.Fatalf("login write failed: %v", err)
	}
	var resp map[string]interface{}
	if err := conn.ReadJSON(&resp); err != nil {
		t.Fatalf("login read failed: %v", err)
	}
	// Sanity check: the response should be for the login action with no error.
	if wrapper, ok := resp["c"].(map[string]interface{}); ok {
		if wrapper["a"] != "li" {
			t.Fatalf("unexpected login response action: %v", wrapper["a"])
		}
		if _, hasErr := wrapper["e"]; hasErr {
			t.Fatalf("login returned an error: %v", wrapper["e"])
		}
	}
}

// joinRoomOverSocket sends the built-in join-room client action ("j") over the websocket and
// returns the server's response wrapper. Driving the join through the protocol keeps every socket
// write inside the server's single session goroutine, avoiding concurrent-writer races.
func joinRoomOverSocket(t *testing.T, conn *websocket.Conn, roomName string) map[string]interface{} {
	t.Helper()
	msg := map[string]interface{}{
		"a": "j",
		"p": roomName,
	}
	if err := conn.WriteJSON(msg); err != nil {
		t.Fatalf("join-room write failed: %v", err)
	}
	var resp map[string]interface{}
	if err := conn.ReadJSON(&resp); err != nil {
		t.Fatalf("join-room read failed: %v", err)
	}
	wrapper, ok := resp["c"].(map[string]interface{})
	if !ok {
		t.Fatalf("join-room response had unexpected shape: %v", resp)
	}
	return wrapper
}

// ensureRoomType registers the shared test room type. NewRoomType only works while the server is
// stopped, so call this between test server runs.
func ensureRoomType() {
	if _, ok := core.GetRoomTypes()[testRoomType]; !ok {
		core.NewRoomType(testRoomType, false)
	}
}

func snapshotFileCount(t *testing.T, dir string) (finalized int, tmp int) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("could not read recovery dir: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".tmp") {
			tmp++
		}
		if strings.HasPrefix(name, recoveryFilePrefix) && strings.HasSuffix(name, recoveryFileSuffix) {
			finalized++
		}
	}
	return finalized, tmp
}
