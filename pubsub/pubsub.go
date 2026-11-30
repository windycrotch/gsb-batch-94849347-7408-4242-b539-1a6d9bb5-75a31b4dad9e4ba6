package pubsub

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/lib/pq"
)

type TopicCategory string
type Topic string

const (
	TopicCategoryMatchmakeRequests TopicCategory = "matchmake_requests"
)

// Event is a single matchmaking notification. It is JSON-encoded into the
// Postgres NOTIFY payload and re-decoded by the listening process.
type Event struct {
	Subject string                 `json:"subject"`
	Event   string                 `json:"event"`
	Payload map[string]interface{} `json:"payload"`
}

func MkTopic(category TopicCategory, subject string) Topic {
	return Topic(string(category) + ":" + subject)
}

// subscriberBuffer bounds how many events a single slow subscriber can queue.
// Fan-out is non-blocking: a full buffer drops the event rather than stalling
// the Postgres listener or deadlocking delivery to other subscribers.
const subscriberBuffer = 16

type broker struct {
	mu       sync.Mutex
	channels map[Topic]map[uint64]chan Event
	nextID   uint64
	closed   bool
}

func newBroker() *broker {
	return &broker{channels: make(map[Topic]map[uint64]chan Event)}
}

// subscribe registers a buffered channel for the topic and returns it together
// with an unsubscribe function. unsubscribe is idempotent and safe to call
// after the broker has been closed.
func (b *broker) subscribe(topic Topic) (<-chan Event, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Subscribing after shutdown hands back an already-closed channel so the
	// caller's ranging loop exits immediately instead of leaking a listener.
	if b.closed {
		closed := make(chan Event)
		close(closed)
		return closed, func() {}
	}

	id := b.nextID
	b.nextID++

	ch := make(chan Event, subscriberBuffer)
	subs, ok := b.channels[topic]
	if !ok {
		subs = make(map[uint64]chan Event)
		b.channels[topic] = subs
	}
	subs[id] = ch

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()

			subs, ok := b.channels[topic]
			if !ok {
				return
			}
			if c, ok := subs[id]; ok {
				delete(subs, id)
				close(c)
			}
			if len(subs) == 0 {
				delete(b.channels, topic)
			}
		})
	}

	return ch, unsubscribe
}

// publish fans an event out to every current subscriber of the topic. It never
// blocks and never writes to a closed channel: all channel mutation happens
// under the same lock, and a full subscriber buffer causes a logged drop.
func (b *broker) publish(topic Topic, event Event) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return
	}

	for _, ch := range b.channels[topic] {
		select {
		case ch <- event:
		default:
			log.Printf("pubsub: dropping event for slow subscriber on %s", topic)
		}
	}
}

// activeSubscriptions returns the total number of live subscriber channels.
// Used by tests to prove no listeners leak after unsubscribe/shutdown.
func (b *broker) activeSubscriptions() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	n := 0
	for _, subs := range b.channels {
		n += len(subs)
	}
	return n
}

// closeAll closes every subscriber channel and marks the broker closed so a
// late publish is a no-op rather than a write to a closed channel.
func (b *broker) closeAll() {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return
	}
	b.closed = true

	for topic, subs := range b.channels {
		for _, ch := range subs {
			close(ch)
		}
		delete(b.channels, topic)
	}
}

// DbPubSub bridges Postgres LISTEN/NOTIFY to in-process subscriber channels.
// One goroutine (listen) owns the pq.Listener; each Subscribe is served
// directly by the broker without spawning an extra per-subscription goroutine.
type DbPubSub struct {
	connString string
	broker     *broker

	startOnce sync.Once
	stopOnce  sync.Once
	cancel    context.CancelFunc
	done      chan struct{}
}

func NewDbPubSub(connString string) *DbPubSub {
	return &DbPubSub{
		connString: connString,
		broker:     newBroker(),
		done:       make(chan struct{}),
	}
}

// Start launches the Postgres listener goroutine. It is safe to call once;
// repeated calls do not start additional listeners.
func (d *DbPubSub) Start() {
	d.startOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		d.cancel = cancel
		go d.listen(ctx)
	})
}

// Subscribe returns a channel of events for the topic and an unsubscribe
// function. Callers MUST invoke unsubscribe when finished (defer is typical)
// so the listener is removed. The returned channel is closed either by
// unsubscribe or by Stop, which terminates any ranging goroutine cleanly.
func (d *DbPubSub) Subscribe(topic Topic) (<-chan Event, func()) {
	log.Printf("listening on %s", string(topic))
	return d.broker.subscribe(topic)
}

// Stop cancels the listener and waits for it to exit, then closes all
// subscriber channels. After Stop, Subscribe-derived channels are closed and
// publish becomes a no-op, so nothing writes to a closed channel afterwards.
// It is safe to call Stop even if Start was never invoked, and safe to call
// multiple times.
func (d *DbPubSub) Stop() {
	d.stopOnce.Do(func() {
		if d.cancel != nil {
			d.cancel()
			<-d.done
		}
		d.broker.closeAll()
	})
}

// ActiveSubscriptions exposes the live subscriber count for leak assertions.
func (d *DbPubSub) ActiveSubscriptions() int {
	return d.broker.activeSubscriptions()
}

func (d *DbPubSub) listen(ctx context.Context) {
	defer close(d.done)

	eventChannel := func(ev pq.ListenerEventType, err error) {
		if err != nil {
			log.Printf("pubsub: error on listener channel: %s", err)
		}
	}

	listener := pq.NewListener(d.connString, 100*time.Millisecond, 5*time.Second, eventChannel)
	// Closing the listener unblocks the blocking Notify wait and releases the
	// connection. Defer guarantees it happens on every exit path.
	defer func() {
		if err := listener.Close(); err != nil {
			log.Printf("pubsub: error closing listener: %s", err)
		}
		log.Printf("pubsub: terminating pg listener")
	}()

	if err := listener.Listen(string(TopicCategoryMatchmakeRequests)); err != nil {
		log.Printf("pubsub: could not listen: %s", err)
		return
	}
	log.Println("pubsub: listening for notifications")

	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-listener.Notify:
			if !ok {
				// pq closed the notify channel (e.g. connection teardown).
				return
			}
			if msg == nil {
				// Reconnection heartbeat; nothing to dispatch.
				continue
			}
			d.dispatch(msg.Channel, msg.Extra)
		}
	}
}

func (d *DbPubSub) dispatch(topic string, payload string) {
	var event Event
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		log.Printf("pubsub: unable to unmarshal db event: %s", payload)
		return
	}

	scoped := topic + ":" + event.Subject
	log.Printf("emitting: %s, %+v", scoped, event)
	d.broker.publish(Topic(scoped), event)
}
