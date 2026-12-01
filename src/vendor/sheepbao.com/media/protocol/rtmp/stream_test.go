package rtmp

import (
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"sheepbao.com/media/av"
	"sheepbao.com/media/container/flv"
	"sheepbao.com/media/protocol/rtmp/core"
)

func TestMain(m *testing.M) {
	// glog registers -logtostderr in its own init; send its output to stderr
	// instead of temp files during the tests.
	_ = flag.Set("logtostderr", "true")
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// Test doubles
// ---------------------------------------------------------------------------

type fakeReader struct {
	info    av.Info
	packets chan av.Packet
	closeCh chan struct{}
	once    sync.Once
	mu      sync.Mutex
	preTime time.Time
}

func newFakeReader(uid, key string) *fakeReader {
	return &fakeReader{
		info:    av.Info{UID: uid, Key: key, URL: "rtmp://127.0.0.1/" + key, Type: "publisher"},
		packets: make(chan av.Packet, 256),
		closeCh: make(chan struct{}),
		preTime: time.Now(),
	}
}

func (r *fakeReader) Info() av.Info { return r.info }

func (r *fakeReader) Read(p *av.Packet) error {
	r.mu.Lock()
	r.preTime = time.Now()
	r.mu.Unlock()
	select {
	case pkt, ok := <-r.packets:
		if !ok {
			return io.EOF
		}
		*p = pkt
		return nil
	case <-r.closeCh:
		return io.EOF
	}
}

func (r *fakeReader) Close(error) {
	r.once.Do(func() { close(r.closeCh) })
}

func (r *fakeReader) Alive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Since(r.preTime) < 250*time.Millisecond
}

func (r *fakeReader) send(p av.Packet) {
	select {
	case r.packets <- p:
	case <-r.closeCh:
	}
}

func (r *fakeReader) isClosed() bool {
	select {
	case <-r.closeCh:
		return true
	default:
		return false
	}
}

type fakeWriter struct {
	info    av.Info
	mu      sync.Mutex
	packets []av.Packet
	closed  bool
	frozen  bool // a frozen client accepts packets but never refreshes liveness
	once    sync.Once
	preTime time.Time
	baseTs  uint32
}

func newFakeWriter(uid, key string, interval bool) *fakeWriter {
	return &fakeWriter{
		info:    av.Info{UID: uid, Key: key, URL: "http://127.0.0.1/" + key, Type: "player", Inter: interval},
		preTime: time.Now(),
	}
}

func (w *fakeWriter) Info() av.Info { return w.info }

func (w *fakeWriter) Write(p av.Packet) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	if !w.frozen {
		w.preTime = time.Now()
	}
	w.packets = append(w.packets, p)
	return nil
}

func (w *fakeWriter) Close(error) {
	w.once.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
	})
}

func (w *fakeWriter) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *fakeWriter) Alive() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Since(w.preTime) < 400*time.Millisecond
}

func (w *fakeWriter) CalcBaseTimestamp() {
	w.mu.Lock()
	w.baseTs = 1
	w.mu.Unlock()
}

func (w *fakeWriter) freeze() {
	w.mu.Lock()
	w.frozen = true
	w.mu.Unlock()
}

func (w *fakeWriter) snapshot() []av.Packet {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]av.Packet, len(w.packets))
	copy(out, w.packets)
	return out
}

func (w *fakeWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.packets)
}

// fakeConn implements StreamReadWriteCloser for VirWriter tests.
type fakeConn struct {
	url       string
	readCh    chan error
	writeGate chan struct{} // non-nil: Write blocks until closed (slow client)
	writeMu   sync.Mutex
	written   []core.ChunkStream
	closed    bool
}

func (c *fakeConn) GetInfo() (string, string, string) {
	return "app", "test", c.url
}

func (c *fakeConn) Close(error) { c.closed = true }

func (c *fakeConn) Write(cs core.ChunkStream) error {
	if c.writeGate != nil {
		<-c.writeGate
	}
	c.writeMu.Lock()
	c.written = append(c.written, cs)
	c.writeMu.Unlock()
	return nil
}

func (c *fakeConn) Read(*core.ChunkStream) error {
	if err, ok := <-c.readCh; ok {
		return err
	}
	return io.EOF
}

// ---------------------------------------------------------------------------
// Packet builders (valid FLV tag headers so the demuxer populates Header)
// ---------------------------------------------------------------------------

var sharedDemuxer = flv.NewDemuxer()

func buildPacket(isVideo bool, data []byte, ts uint32) av.Packet {
	p := av.Packet{IsVideo: isVideo, IsAudio: !isVideo, Data: data, TimeStamp: ts}
	if err := sharedDemuxer.DemuxH(&p); err != nil {
		panic(err)
	}
	return p
}

func videoSeqPacket(ts uint32) av.Packet {
	// 0x17 = keyframe+AVC, 0x00 = AVC sequence header (SPS/PPS config)
	return buildPacket(true, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01, 0x64, 0x00, 0x1e, 0xff}, ts)
}

func keyPacket(ts uint32) av.Packet {
	// 0x17 = keyframe, 0x01 = AVC NALU
	return buildPacket(true, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 0x65, 0x88, 0x80, 0x40}, ts)
}

func interPacket(ts uint32) av.Packet {
	// 0x27 = inter frame, 0x01 = AVC NALU
	return buildPacket(true, []byte{0x27, 0x01, 0x00, 0x00, 0x00, 0x41, 0x9a, 0x02}, ts)
}

func audioSeqPacket(ts uint32) av.Packet {
	// 0xaf = AAC, second byte 0x00 = AAC sequence header (audio config)
	return buildPacket(false, []byte{0xaf, 0x00, 0x12, 0x10}, ts)
}

func audioRawPacket(ts uint32) av.Packet {
	return buildPacket(false, []byte{0xaf, 0x01, 0x21, 0x10, 0x05}, ts)
}

func isVideoSeq(p av.Packet) bool {
	vh, ok := p.Header.(av.VideoPacketHeader)
	return ok && vh.IsSeq()
}

func isKey(p av.Packet) bool {
	vh, ok := p.Header.(av.VideoPacketHeader)
	return ok && vh.IsKeyFrame() && !vh.IsSeq()
}

func waitUntil(timeout time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fn()
}

// ---------------------------------------------------------------------------
// Scenario 1: publisher reconnect
// ---------------------------------------------------------------------------

func TestReconnectMigratesPlayersAndResendsConfig(t *testing.T) {
	rs := NewRtmpStream()
	r1 := newFakeReader("pub1", "live/test")
	rs.HandleReader(r1)

	w1 := newFakeWriter("player1", "live/test", false)
	rs.HandleWriter(w1)

	r1.send(videoSeqPacket(0))
	r1.send(keyPacket(40))
	r1.send(interPacket(80))
	if !waitUntil(2*time.Second, func() bool { return w1.count() == 3 }) {
		t.Fatalf("first generation delivery failed: %d packets", w1.count())
	}

	// Reconnect: a different publisher takes over the same stream key.
	r2 := newFakeReader("pub2", "live/test")
	rs.HandleReader(r2)

	if !waitUntil(2*time.Second, r1.isClosed) {
		t.Fatal("old publisher was not closed after reconnect")
	}
	item, ok := rs.GetStreams().Get("live/test")
	if !ok {
		t.Fatal("stream missing after reconnect")
	}
	s := item.(*Stream)
	if s.ID() != "pub2" {
		t.Fatalf("stream still bound to old publisher: %s", s.ID())
	}
	if s.GetWs().Count() != 1 {
		t.Fatalf("existing player lost during migration: ws=%d", s.GetWs().Count())
	}

	// The migrated player must be re-initialized from the new stream: the next
	// video packet it sees has to be a sequence header, followed by a keyframe.
	r2.send(videoSeqPacket(0))
	r2.send(keyPacket(40))
	r2.send(interPacket(80))
	if !waitUntil(2*time.Second, func() bool { return w1.count() == 6 }) {
		t.Fatalf("post-reconnect delivery failed: %d packets", w1.count())
	}
	got := w1.snapshot()
	if !isVideoSeq(got[3]) {
		t.Fatal("migrated player did not receive new codec config first")
	}
	if !isKey(got[4]) {
		t.Fatal("migrated player did not receive a keyframe after codec config")
	}

	// Old publisher packets must never reach players after the swap: drain any
	// stale packet and ensure nothing new arrives from the retired transport.
	r1.send(interPacket(999))
	time.Sleep(100 * time.Millisecond)
	if w1.count() != 6 {
		t.Fatalf("retired publisher data leaked into the new stream: %d packets", w1.count())
	}

	// A brand new viewer joining the replaced stream starts decodable too.
	w2 := newFakeWriter("player2", "live/test", false)
	rs.HandleWriter(w2)
	r2.send(interPacket(120)) // triggers cache delivery to the newcomer
	if !waitUntil(2*time.Second, func() bool { return w2.count() >= 2 }) {
		t.Fatalf("new viewer got nothing after joining: %d", w2.count())
	}
	got2 := w2.snapshot()
	if !isVideoSeq(got2[0]) || !isKey(got2[1]) {
		t.Fatalf("new viewer must start with config+keyframe, got seq=%v key=%v",
			isVideoSeq(got2[0]), isKey(got2[1]))
	}
}

// ---------------------------------------------------------------------------
// Scenario 2: backlog pruning keeps the stream decodable
// ---------------------------------------------------------------------------

func TestPrunePreservesConfigAndKeyframes(t *testing.T) {
	q := make(chan av.Packet, maxQueueNum)
	q <- videoSeqPacket(0)
	q <- audioSeqPacket(0)
	q <- keyPacket(40)
	for i := 0; i < maxQueueNum-10; i++ {
		q <- interPacket(uint32(80 + i*40))
	}
	q <- keyPacket(40000)
	if len(q) < maxQueueNum-24 {
		t.Fatalf("test setup did not fill the queue: %d", len(q))
	}

	PrunePacketQueue(q, av.Info{Key: "live/test"})

	var kept []av.Packet
	for len(q) > 0 {
		kept = append(kept, <-q)
	}
	if len(kept) == 0 {
		t.Fatal("prune dropped every packet, picture would freeze forever")
	}
	if len(kept) > pruneKeepWatermark {
		t.Fatalf("prune did not free enough space: %d", len(kept))
	}
	hasSeq, hasKey, hasAudioSeq := false, false, false
	for _, p := range kept {
		if isVideoSeq(p) {
			hasSeq = true
			continue
		}
		if isKey(p) {
			hasKey = true
			continue
		}
		if ah, ok := p.Header.(av.AudioPacketHeader); ok &&
			ah.SoundFormat() == av.SOUND_AAC && ah.AACPacketType() == av.AAC_SEQHDR {
			hasAudioSeq = true
			continue
		}
		t.Fatalf("prune kept a non-decodable packet: video=%v audio=%v metadata=%v",
			p.IsVideo, p.IsAudio, p.IsMetadata)
	}
	if !hasSeq || !hasKey || !hasAudioSeq {
		t.Fatalf("prune lost decoder essentials: videoSeq=%v key=%v audioSeq=%v",
			hasSeq, hasKey, hasAudioSeq)
	}
}

func TestVirWriterBacklogDoesNotPanicAndCloseIsIdempotent(t *testing.T) {
	conn := &fakeConn{
		url:       "rtmp://127.0.0.1/live/test",
		readCh:    make(chan error, 1),
		writeGate: make(chan struct{}), // sender is stuck: queue will back up
	}
	vw := NewVirWriter(conn)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 3*maxQueueNum; i++ {
			if i%50 == 0 {
				if err := vw.Write(keyPacket(uint32(i))); err != nil {
					return
				}
			} else if err := vw.Write(interPacket(uint32(i))); err != nil {
				return
			}
		}
	}()
	if !waitUntil(3*time.Second, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}) {
		t.Fatal("Write blocked forever while queue was backing up")
	}

	// Unblock the sender and close; repeated closes must not panic.
	close(conn.writeGate)
	vw.Close(io.EOF)
	vw.Close(io.EOF)
	vw.Close(io.EOF)

	if err := vw.Write(interPacket(1)); err == nil {
		t.Fatal("Write after Close must return an error")
	}
}

// ---------------------------------------------------------------------------
// Scenario 3: timeout cleanup, reaping and re-publish under the same key
// ---------------------------------------------------------------------------

func TestTimeoutReapAndRepublishSameKey(t *testing.T) {
	rs := NewRtmpStream()
	rs.SetCheckAliveInterval(100 * time.Millisecond)
	r1 := newFakeReader("pub1", "live/reap")
	rs.HandleReader(r1)
	w1 := newFakeWriter("player1", "live/reap", false)
	rs.HandleWriter(w1)
	r1.send(videoSeqPacket(0))
	if !waitUntil(2*time.Second, func() bool { return w1.count() == 1 }) {
		t.Fatal("delivery before idle period failed")
	}

	// Everything goes silent: reaper must close both ends and remove the stream.
	if !waitUntil(3*time.Second, func() bool {
		_, ok := rs.GetStreams().Get("live/reap")
		return !ok
	}) {
		t.Fatal("dead stream was not reaped")
	}
	if !r1.isClosed() {
		t.Fatal("timed-out publisher was not closed")
	}

	// Same key must be publishable again.
	r2 := newFakeReader("pub2", "live/reap")
	rs.HandleReader(r2)
	w2 := newFakeWriter("player2", "live/reap", false)
	rs.HandleWriter(w2)
	r2.send(videoSeqPacket(0))
	r2.send(keyPacket(40))
	if !waitUntil(2*time.Second, func() bool { return w2.count() == 2 }) {
		t.Fatalf("re-published stream does not deliver: %d", w2.count())
	}
	got := w2.snapshot()
	if !isVideoSeq(got[0]) || !isKey(got[1]) {
		t.Fatal("re-published stream does not start decodable")
	}
}

func TestTimedOutWriterRemovedWhileStreamStaysAlive(t *testing.T) {
	rs := NewRtmpStream()
	rs.SetCheckAliveInterval(100 * time.Millisecond)
	r := newFakeReader("pub1", "live/keep")
	rs.HandleReader(r)

	// Publisher keeps flowing so it stays alive...
	stop := make(chan struct{})
	go func() {
		i := uint32(0)
		for {
			select {
			case <-stop:
				return
			default:
				r.send(interPacket(i))
				i++
				time.Sleep(20 * time.Millisecond)
			}
		}
	}()
	defer close(stop)

	// ...while this player never makes progress and times out immediately.
	dead := newFakeWriter("ghost", "live/keep", false)
	dead.freeze()
	rs.HandleWriter(dead)

	if !waitUntil(3*time.Second, func() bool {
		item, ok := rs.GetStreams().Get("live/keep")
		return ok && item.(*Stream).GetWs().Count() == 0
	}) {
		t.Fatal("timed-out player was not removed from the stream")
	}
	item, ok := rs.GetStreams().Get("live/keep")
	if !ok || item.(*Stream).GetReader() == nil {
		t.Fatal("healthy stream was reaped because of a dead player")
	}
	if !dead.isClosed() {
		t.Fatal("timed-out player write end was not closed/released")
	}
}

// ---------------------------------------------------------------------------
// Concurrency stress: joins, leaves, reconnects and reaper at the same time
// ---------------------------------------------------------------------------

func TestConcurrentJoinLeaveAndReconnect(t *testing.T) {
	rs := NewRtmpStream()
	rs.SetCheckAliveInterval(100 * time.Millisecond)
	r := newFakeReader("pub0", "live/busy")
	rs.HandleReader(r)

	stop := make(chan struct{})
	feed := func(rd *fakeReader) {
		go func() {
			i := uint32(0)
			for {
				select {
				case <-stop:
					return
				case <-rd.closeCh:
					return
				default:
					rd.send(interPacket(i))
					i++
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}
	feed(r)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				w := newFakeWriter(fmt.Sprintf("w-%d-%d", g, j), "live/busy", false)
				rs.HandleWriter(w)
				time.Sleep(time.Duration(1+(g+j)%4) * time.Millisecond)
				w.Close(io.EOF)
				rs.RemoveWriter(w.info)
			}
		}(g)
	}

	for j := 0; j < 6; j++ {
		time.Sleep(15 * time.Millisecond)
		nr := newFakeReader(fmt.Sprintf("pub-%d", j+1), "live/busy")
		rs.HandleReader(nr)
		r = nr
		feed(nr)
	}

	wg.Wait()

	// Final state must be coherent: one live publisher, no phantom players.
	item, ok := rs.GetStreams().Get("live/busy")
	if !ok {
		t.Fatal("stream vanished under concurrent churn")
	}
	final := item.(*Stream)
	if final.GetReader() == nil {
		t.Fatal("final publisher missing")
	}
	if n := final.GetWs().Count(); n != 0 {
		t.Fatalf("%d phantom writers left in stream", n)
	}
}
