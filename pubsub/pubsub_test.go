package pubsub

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tengen-io/server/db"
)

func TestBroker_FanOutAndUnsubscribe(t *testing.T) {
	b := newBroker()
	topic := Topic("matchmake_requests:u1")

	ch1, off1 := b.subscribe(topic)
	ch2, off2 := b.subscribe(topic)
	require.Equal(t, 2, b.activeSubscriptions())

	ev := Event{Subject: "u1", Event: "matched", Payload: map[string]interface{}{"game": "7"}}
	b.publish(topic, ev)

	assert.Equal(t, ev, <-ch1)
	assert.Equal(t, ev, <-ch2)

	off1()
	assert.Equal(t, 1, b.activeSubscriptions(), "unsubscribed listener must be removed")
	if _, ok := <-ch1; ok {
		t.Fatal("unsubscribed channel must be closed")
	}

	// The surviving subscriber still receives later events.
	b.publish(topic, ev)
	assert.Equal(t, ev, <-ch2)

	off2()
	assert.Equal(t, 0, b.activeSubscriptions())
}

func TestBroker_UnsubscribeIsIdempotent(t *testing.T) {
	b := newBroker()
	ch, off := b.subscribe(Topic("t"))

	off()
	off() // must not panic on a second call

	if _, ok := <-ch; ok {
		t.Fatal("channel must be closed after unsubscribe")
	}
	assert.Equal(t, 0, b.activeSubscriptions())
}

func TestBroker_ResubscribeAfterUnsubscribe(t *testing.T) {
	b := newBroker()
	topic := Topic("t")

	old, offOld := b.subscribe(topic)
	offOld()
	if _, ok := <-old; ok {
		t.Fatal("old subscription channel must be closed")
	}

	newCh, offNew := b.subscribe(topic)
	require.Equal(t, 1, b.activeSubscriptions(), "new subscription replaces the cleaned-up old one")

	ev := Event{Subject: "x"}
	b.publish(topic, ev)
	assert.Equal(t, ev, <-newCh, "new subscription must still receive events")

	offNew()
}

func TestBroker_CloseAllStopsDelivery(t *testing.T) {
	b := newBroker()
	ch1, _ := b.subscribe(Topic("t1"))
	ch2, _ := b.subscribe(Topic("t2"))

	b.closeAll()
	assert.Equal(t, 0, b.activeSubscriptions())
	if _, ok := <-ch1; ok {
		t.Fatal("ch1 must be closed on shutdown")
	}
	if _, ok := <-ch2; ok {
		t.Fatal("ch2 must be closed on shutdown")
	}

	// Publishing after close must be a no-op rather than a panic.
	b.publish(Topic("t1"), Event{})

	// Subscribing after close yields an already-closed channel, no leak.
	ch3, off3 := b.subscribe(Topic("t3"))
	if _, ok := <-ch3; ok {
		t.Fatal("post-shutdown subscription must be closed immediately")
	}
	off3()
}

func TestBroker_PublishNeverBlocksOnSlowSubscriber(t *testing.T) {
	b := newBroker()
	_, off := b.subscribe(Topic("t"))
	defer off()

	for i := 0; i < subscriberBuffer; i++ {
		b.publish(Topic("t"), Event{Event: "buffered"})
	}

	done := make(chan struct{})
	go func() {
		// Buffer is full; these must be dropped, not block the publisher.
		b.publish(Topic("t"), Event{Event: "overflow-1"})
		b.publish(Topic("t"), Event{Event: "overflow-2"})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publish blocked on a full subscriber buffer")
	}
}

// testConfig builds a real Postgres connection config from .env.test. The
// DbPubSub integration tests are skipped when no database is configured.
func testConfig(t *testing.T) db.PostgresDBConfig {
	t.Helper()
	_ = godotenv.Load("../.env.test")

	host := os.Getenv("TENGEN_DB_HOST")
	if host == "" {
		t.Skip("TENGEN_DB_HOST not set; skipping DbPubSub integration test")
	}

	port, err := strconv.Atoi(os.Getenv("TENGEN_DB_PORT"))
	require.NoError(t, err)

	return db.PostgresDBConfig{
		Host:     host,
		Port:     port,
		User:     os.Getenv("TENGEN_DB_USER"),
		Password: os.Getenv("TENGEN_DB_PASSWORD"),
		Database: os.Getenv("TENGEN_DB_DATABASE"),
	}
}

// TestDbPubSub_EndToEnd drives a real Postgres LISTEN/NOTIFY round trip and
// exercises the full subscribe -> deliver -> unsubscribe -> resubscribe ->
// shutdown lifecycle, asserting no listener leaks.
func TestDbPubSub_EndToEnd(t *testing.T) {
	cfg := testConfig(t)
	connStr := cfg.Url()

	sqlxDB, err := db.NewPostgresDb(cfg)
	require.NoError(t, err)
	defer sqlxDB.Close()

	ps := NewDbPubSub(connStr)
	ps.Start()
	defer ps.Stop()

	subject := "ps_e2e_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	topic := MkTopic(TopicCategoryMatchmakeRequests, subject)

	sendNotify := func(game string) {
		payload, merr := json.Marshal(Event{Subject: subject, Event: "matched", Payload: map[string]interface{}{"game": game}})
		require.NoError(t, merr)
		_, qerr := sqlxDB.Exec("SELECT pg_notify($1, $2)", string(TopicCategoryMatchmakeRequests), string(payload))
		require.NoError(t, qerr)
	}

	// The pq listener establishes its LISTEN asynchronously. Retry until the
	// notification is delivered so a slow initial connection cannot flake the
	// test, without weakening what is asserted (a real NOTIFY round trip).
	waitEvent := func(ch <-chan Event, want string) Event {
		deadline := time.Now().Add(8 * time.Second)
		for {
			sendNotify(want)
			select {
			case ev, ok := <-ch:
				if !ok {
					t.Fatalf("channel closed waiting for %s", want)
				}
				return ev
			case <-time.After(300 * time.Millisecond):
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for NOTIFY %s", want)
				}
			}
		}
	}

	// First subscription receives a real Postgres notification.
	ch1, off1 := ps.Subscribe(topic)
	require.Equal(t, 1, ps.ActiveSubscriptions())

	ev := waitEvent(ch1, "game-1")
	assert.Equal(t, subject, ev.Subject)
	assert.Equal(t, "matched", ev.Event)
	assert.Equal(t, "game-1", ev.Payload["game"])

	// Tear down the old subscription and open a new one for the same player.
	off1()
	require.Equal(t, 0, ps.ActiveSubscriptions())
	if _, ok := <-ch1; ok {
		t.Fatal("old subscription channel must close on unsubscribe")
	}

	ch2, off2 := ps.Subscribe(topic)
	require.Equal(t, 1, ps.ActiveSubscriptions())

	ev2 := waitEvent(ch2, "game-2")
	assert.Equal(t, "game-2", ev2.Payload["game"], "new subscription must receive subsequent events")

	// Shutdown must close every subscriber channel and leave zero listeners.
	// Stop also waits for the LISTEN goroutine, so a hang here would fail the
	// test and expose a leaked goroutine.
	off2()
	ps.Stop()
	require.Equal(t, 0, ps.ActiveSubscriptions())
	if _, ok := <-ch2; ok {
		t.Fatal("subscriber channel must close on pubsub shutdown")
	}

	// Stop is idempotent.
	ps.Stop()
}

// TestDbPubSub_StopWithoutStart ensures Stop is safe when Start was never
// called (e.g. a process that only publishes and never listens).
func TestDbPubSub_StopWithoutStart(t *testing.T) {
	cfg := testConfig(t)
	ps := NewDbPubSub(cfg.Url())

	done := make(chan struct{})
	go func() {
		ps.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop blocked even though Start was never called")
	}
}
