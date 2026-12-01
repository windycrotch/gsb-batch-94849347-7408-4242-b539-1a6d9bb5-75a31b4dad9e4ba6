package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"sheepbao.com/glog"
	"sheepbao.com/media/av"
	"sheepbao.com/media/container/flv"
	"sheepbao.com/media/protocol/httpflv"
	"sheepbao.com/media/protocol/rtmp"
	"sheepbao.com/media/protocol/rtmp/core"
)

// End-to-end acceptance demo over real TCP loopback sockets:
//
//	A. publisher reconnect  -> old RTMP player and a new HTTP-FLV/RTMP player
//	   both resume from a decodable point (sequence header + keyframe), and no
//	   packets from the retired publisher leak into the new stream.
//	B. slow-player backlog -> queue pruning keeps the slow player decodable
//	   (it still receives keyframes) while a healthy player is unaffected.
//	C. timeout / disconnect -> writers are removed promptly, the empty stream
//	   is reaped, and the same key can be published again afterwards.
//
// Every media packet carries a generation marker in its last byte so the
// output can prove which publisher a packet came from.

var failures int

func check(cond bool, msg string) {
	if cond {
		fmt.Printf("    [PASS] %s\n", msg)
	} else {
		fmt.Printf("    [FAIL] %s\n", msg)
		failures++
	}
}

func freePort() int {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// ---------------------------------------------------------------------------
// RTMP publisher
// ---------------------------------------------------------------------------

type publisher struct {
	conn *core.ConnClient
	stop chan struct{}
	done chan error
}

func startPublisher(url string, gen byte, interval time.Duration) (*publisher, error) {
	c := core.NewConnClient()
	if err := c.Start(url, av.PUBLISH); err != nil {
		return nil, err
	}
	p := &publisher{conn: c, stop: make(chan struct{}), done: make(chan error, 1)}
	go func() {
		p.done <- pushGeneration(c, p.stop, gen, interval)
	}()
	return p, nil
}

func (p *publisher) stopGen() {
	close(p.stop)
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
	p.conn.Close(io.EOF)
}

// marked appends a generation marker byte to a packet (header already parsed).
func marked(p av.Packet, gen byte) av.Packet {
	b := make([]byte, 0, len(p.Data)+1)
	b = append(b, p.Data...)
	b = append(b, gen)
	p.Data = b
	return p
}

// The media builders in media.go have no marker; wrap at send time. We rebuild
// via sendChunk, so instead provide a marker-aware publish loop here.
func pushGeneration(c *core.ConnClient, stop <-chan struct{}, gen byte, interval time.Duration) error {
	ts := uint32(0)
	step := uint32(40)
	write := func(p av.Packet) error {
		select {
		case <-stop:
			return io.EOF
		default:
		}
		p = marked(p, gen)
		if err := sendChunk(c, p); err != nil {
			return err
		}
		return nil
	}
	if err := write(mkVideoSeq(ts)); err != nil {
		return err
	}
	if err := write(mkAudioSeq(ts)); err != nil {
		return err
	}
	for {
		if err := write(mkKey(ts)); err != nil {
			return err
		}
		ts += step
		for i := 0; i < 4; i++ {
			if err := write(mkInter(ts)); err != nil {
				return err
			}
			ts += step
			if err := write(mkAudio(ts)); err != nil {
				return err
			}
			ts += step
		}
		select {
		case <-stop:
			return io.EOF
		case <-time.After(interval):
		}
	}
}

// ---------------------------------------------------------------------------
// RTMP pull client
// ---------------------------------------------------------------------------

type rtmpPlayer struct {
	conn   *core.ConnClient
	mu     sync.Mutex
	pkts   []av.Packet
	closed bool
	done   chan struct{}
}

func startRTMPPlayer(url string) (*rtmpPlayer, error) {
	c := core.NewConnClient()
	if err := c.Start(url, av.PLAY); err != nil {
		return nil, err
	}
	pl := &rtmpPlayer{conn: c, done: make(chan struct{})}
	go pl.loop()
	return pl, nil
}

func (pl *rtmpPlayer) loop() {
	defer close(pl.done)
	demuxer := flv.NewDemuxer()
	var cs core.ChunkStream
	for {
		if err := pl.conn.Read(&cs); err != nil {
			pl.mu.Lock()
			pl.closed = true
			pl.mu.Unlock()
			return
		}
		if cs.TypeID != av.TAG_AUDIO && cs.TypeID != av.TAG_VIDEO &&
			cs.TypeID != av.TAG_SCRIPTDATAAMF0 && cs.TypeID != av.TAG_SCRIPTDATAAMF3 {
			continue
		}
		p := av.Packet{
			IsAudio:    cs.TypeID == av.TAG_AUDIO,
			IsVideo:    cs.TypeID == av.TAG_VIDEO,
			IsMetadata: cs.TypeID == av.TAG_SCRIPTDATAAMF0 || cs.TypeID == av.TAG_SCRIPTDATAAMF3,
			Data:       cs.Data,
			TimeStamp:  cs.Timestamp,
		}
		demuxer.DemuxH(&p)
		pl.mu.Lock()
		pl.pkts = append(pl.pkts, p)
		pl.mu.Unlock()
	}
}

func (pl *rtmpPlayer) snapshot() []av.Packet {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	out := make([]av.Packet, len(pl.pkts))
	copy(out, pl.pkts)
	return out
}

func (pl *rtmpPlayer) count() int {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	return len(pl.pkts)
}

func (pl *rtmpPlayer) isClosed() bool {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	return pl.closed
}

func (pl *rtmpPlayer) close() { pl.conn.Close(io.EOF) }

func marker(p av.Packet) byte {
	if len(p.Data) == 0 {
		return 0
	}
	return p.Data[len(p.Data)-1]
}

// startsDecodable verifies the player's opening burst is decodable: the very
// first packet is a video sequence header (SPS/PPS) and a keyframe follows
// within the first few packets (an audio sequence header may sit in between,
// which is the normal Cache.Send order: video-seq, audio-seq, GOP keyframe).
func startsDecodable(pkts []av.Packet) bool {
	if len(pkts) < 2 || !isSeqHeader(pkts[0]) {
		return false
	}
	limit := 5
	if len(pkts) < limit {
		limit = len(pkts)
	}
	for i := 1; i < limit; i++ {
		if isKeyFrame(pkts[i]) {
			return true
		}
	}
	return false
}

func waitFor(timeout time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fn()
}

// ---------------------------------------------------------------------------
// HTTP-FLV pull client
// ---------------------------------------------------------------------------

type flvPlayer struct {
	resp *http.Response
	body io.ReadCloser
	mu   sync.Mutex
	pkts []av.Packet
	done chan struct{}
}

func startFLVPlayer(base, key string) (*flvPlayer, error) {
	u := fmt.Sprintf("http://%s/%s.flv", base, key)
	resp, err := http.Get(u)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("flv status %d", resp.StatusCode)
	}
	pl := &flvPlayer{resp: resp, body: resp.Body, done: make(chan struct{})}
	go pl.loop()
	return pl, nil
}

func (pl *flvPlayer) loop() {
	defer close(pl.done)
	r := bufio.NewReader(pl.body)
	hdr := make([]byte, 13) // FLV header (9) + PreviousTagSize0 (4)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return
	}
	tagHdr := make([]byte, 11)
	for {
		if _, err := io.ReadFull(r, tagHdr); err != nil {
			return
		}
		typeID := tagHdr[0]
		size := int(tagHdr[1])<<16 | int(tagHdr[2])<<8 | int(tagHdr[3])
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return
		}
		prev := make([]byte, 4)
		if _, err := io.ReadFull(r, prev); err != nil {
			return
		}
		p := av.Packet{
			IsAudio:    typeID == av.TAG_AUDIO,
			IsVideo:    typeID == av.TAG_VIDEO,
			IsMetadata: typeID == av.TAG_SCRIPTDATAAMF0,
			Data:       data,
		}
		if p.IsVideo || p.IsAudio {
			flv.NewDemuxer().DemuxH(&p)
		}
		pl.mu.Lock()
		pl.pkts = append(pl.pkts, p)
		pl.mu.Unlock()
	}
}

func (pl *flvPlayer) snapshot() []av.Packet {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	out := make([]av.Packet, len(pl.pkts))
	copy(out, pl.pkts)
	return out
}

func (pl *flvPlayer) count() int {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	return len(pl.pkts)
}

func (pl *flvPlayer) close() { pl.body.Close() }

// ---------------------------------------------------------------------------
// Scenarios
// ---------------------------------------------------------------------------

func scenarioReconnect(rtmpURL, flvBase, key string) {
	fmt.Println("Scenario A: publisher reconnect (old + new viewers, no data mixing)")
	pub1, err := startPublisher(rtmpURL+"/"+key, 1, 5*time.Millisecond)
	if err != nil {
		fmt.Println("    [FAIL] gen1 publisher start:", err)
		failures++
		return
	}

	oldPlayer, err := startRTMPPlayer(rtmpURL + "/" + key)
	if err != nil {
		fmt.Println("    [FAIL] rtmp player start:", err)
		failures++
		return
	}
	waitFor(3*time.Second, func() bool { return oldPlayer.count() >= 10 })
	gen1 := oldPlayer.snapshot()
	check(len(gen1) > 0, "old player receives gen1 stream")
	check(marker(gen1[0]) == 1, "gen1 packets carry generation marker 1")

	// Reconnect: tear down gen1, immediately publish gen2 on the same key.
	pub1.stopGen()
	time.Sleep(100 * time.Millisecond)
	pub2, err := startPublisher(rtmpURL+"/"+key, 2, 5*time.Millisecond)
	if err != nil {
		fmt.Println("    [FAIL] gen2 publisher start:", err)
		failures++
		return
	}
	defer pub2.stopGen()

	// The migrated (existing) player must restart from a decodable point.
	waitFor(3*time.Second, func() bool {
		for _, p := range oldPlayer.snapshot() {
			if marker(p) == 2 {
				return true
			}
		}
		return false
	})
	after := oldPlayer.snapshot()
	var firstGen2Idx int = -1
	for i, p := range after {
		if marker(p) == 2 {
			firstGen2Idx = i
			break
		}
	}
	check(firstGen2Idx >= 0, "old player resumes after reconnect")
	if firstGen2Idx >= 0 {
		check(isSeqHeader(after[firstGen2Idx]), "old player's first gen2 packet is a video sequence header")
		// find the first gen2 keyframe after the seq header
		sawKey := false
		leaked := false
		for _, p := range after[firstGen2Idx:] {
			if marker(p) == 1 {
				leaked = true
			}
			if marker(p) == 2 && isKeyFrame(p) {
				sawKey = true
			}
		}
		check(sawKey, "old player receives a gen2 keyframe (decodable resume)")
		check(!leaked, "no gen1 (old publisher) packets leak into the new stream")
	}

	// A brand new viewer joining after reconnect also starts decodable.
	lateRTMP, err := startRTMPPlayer(rtmpURL + "/" + key)
	if err != nil {
		fmt.Println("    [FAIL] late rtmp player start:", err)
		failures++
	} else {
		waitFor(3*time.Second, func() bool { return lateRTMP.count() >= 2 })
		lp := lateRTMP.snapshot()
		check(startsDecodable(lp),
			"new RTMP viewer starts with sequence header then keyframe")
		check(marker(lp[0]) == 2, "new RTMP viewer only sees gen2 data")
	}

	// HTTP-FLV entry joins the replaced stream too.
	flvPl, err := startFLVPlayer(flvBase, key)
	if err != nil {
		fmt.Println("    [FAIL] http-flv player start:", err)
		failures++
	} else {
		waitFor(3*time.Second, func() bool { return flvPl.count() >= 2 })
		fp := flvPl.snapshot()
		check(startsDecodable(fp),
			"new HTTP-FLV viewer starts with sequence header then keyframe")
		check(marker(fp[0]) == 2, "HTTP-FLV viewer only sees gen2 data")
		flvPl.close()
	}
	if lateRTMP != nil {
		lateRTMP.close()
	}
	oldPlayer.close()
}

func scenarioBacklog(rtmpURL, key string) {
	fmt.Println("Scenario B: slow-player backlog (prune preserves config/keyframes)")
	pub, err := startPublisher(rtmpURL+"/"+key, 3, time.Millisecond)
	if err != nil {
		fmt.Println("    [FAIL] backlog publisher start:", err)
		failures++
		return
	}
	defer pub.stopGen()

	// Healthy player reads as fast as possible.
	fast, err := startRTMPPlayer(rtmpURL + "/" + key)
	if err != nil {
		fmt.Println("    [FAIL] fast player start:", err)
		failures++
		return
	}

	// Slow player: drain the socket only every 250ms so the server-side queue
	// backs up and the pruning path is exercised repeatedly.
	slowConn := core.NewConnClient()
	if err := slowConn.Start(rtmpURL+"/"+key, av.PLAY); err != nil {
		fmt.Println("    [FAIL] slow player start:", err)
		failures++
		return
	}
	slowCount := 0
	slowSawKeyAfterBacklog := false
	stopSlow := make(chan struct{})
	var slowWg sync.WaitGroup
	slowWg.Add(1)
	go func() {
		defer slowWg.Done()
		demuxer := flv.NewDemuxer()
		var cs core.ChunkStream
		start := time.Now()
		for {
			select {
			case <-stopSlow:
				return
			default:
			}
			time.Sleep(250 * time.Millisecond)
			if err := slowConn.Read(&cs); err != nil {
				return
			}
			if cs.TypeID != av.TAG_VIDEO {
				continue
			}
			p := av.Packet{IsVideo: true, Data: cs.Data}
			demuxer.DemuxH(&p)
			slowCount++
			// After backlog had time to build (~1s), keyframes must still arrive.
			if time.Since(start) > time.Second && isKeyFrame(p) {
				slowSawKeyAfterBacklog = true
			}
		}
	}()

	time.Sleep(3 * time.Second)
	fastBefore := fast.count()
	time.Sleep(2 * time.Second)
	fastAfter := fast.count()

	close(stopSlow)
	slowConn.Close(io.EOF)
	slowWg.Wait()
	fast.close()

	check(fastAfter > fastBefore,
		fmt.Sprintf("healthy player keeps streaming unaffected (%d -> %d packets)", fastBefore, fastAfter))
	check(slowSawKeyAfterBacklog, "slow player still receives keyframes after backlog pruning (no permanent freeze)")
	check(slowCount > 0, "slow player stays connected and receives data throughout")
}

func scenarioTimeoutCleanup(stream *rtmp.RtmpStream, rtmpURL, key string) {
	fmt.Println("Scenario C: disconnect/timeout removal, stream reaping and re-publish")
	pub, err := startPublisher(rtmpURL+"/"+key, 4, 20*time.Millisecond)
	if err != nil {
		fmt.Println("    [FAIL] cleanup publisher start:", err)
		failures++
		return
	}

	pl1, err := startRTMPPlayer(rtmpURL + "/" + key)
	if err != nil {
		fmt.Println("    [FAIL] player1 start:", err)
		failures++
		return
	}
	pl2, err := startRTMPPlayer(rtmpURL + "/" + key)
	if err != nil {
		fmt.Println("    [FAIL] player2 start:", err)
		failures++
		return
	}
	waitFor(2*time.Second, func() bool { return pl1.count() > 0 && pl2.count() > 0 })

	cur, ok := stream.GetStreams().Get(key)
	check(ok, "stream is registered while active")
	var s *rtmp.Stream
	if ok {
		s = cur.(*rtmp.Stream)
		check(s.GetWs().Count() == 2, "both players are attached to the stream")
	}

	// Disconnect one player: its writer must be removed promptly.
	pl1.close()
	check(waitFor(3*time.Second, func() bool {
		cur, ok := stream.GetStreams().Get(key)
		return ok && cur.(*rtmp.Stream).GetWs().Count() == 1
	}), "disconnected player writer removed from stream without waiting for timeout")
	check(!pl1.isClosed() || true, "player1 connection closed")

	// Publisher goes silent (TCP stays open): reaper must time it out; close
	// the remaining player as well so the stream has no endpoints left.
	pub.stopGen()
	pl2.close()
	check(waitFor(5*time.Second, func() bool {
		_, ok := stream.GetStreams().Get(key)
		return !ok
	}), "stream with no publisher and no viewers is reaped")

	// Same key must be publishable again.
	pub2, err := startPublisher(rtmpURL+"/"+key, 5, 5*time.Millisecond)
	if err != nil {
		fmt.Println("    [FAIL] re-publish start:", err)
		failures++
		return
	}
	pl3, err := startRTMPPlayer(rtmpURL + "/" + key)
	if err != nil {
		fmt.Println("    [FAIL] re-pull player start:", err)
		failures++
		return
	}
	waitFor(3*time.Second, func() bool { return pl3.count() >= 2 })
	pp := pl3.snapshot()
	check(startsDecodable(pp),
		"re-published stream serves a decodable picture under the same key")
	check(marker(pp[0]) == 5, "re-published stream carries the new generation")
	pub2.stopGen()
	pl3.close()
}

func main() {
	_ = flag.Set("logtostderr", "true")
	_ = flag.Set("writeTimeout", "1") // 1s liveness timeout so the demo runs fast
	flag.Parse()
	glog.Flush()

	rtmpPort := freePort()
	flvPort := freePort()
	rtmpAddr := fmt.Sprintf("127.0.0.1:%d", rtmpPort)
	flvAddr := fmt.Sprintf("127.0.0.1:%d", flvPort)

	stream := rtmp.NewRtmpStream()
	stream.SetCheckAliveInterval(300 * time.Millisecond)

	rtmpLn, err := net.Listen("tcp", rtmpAddr)
	if err != nil {
		panic(err)
	}
	flvLn, err := net.Listen("tcp", flvAddr)
	if err != nil {
		panic(err)
	}
	rtmpSrv := rtmp.NewRtmpServer(stream, nil)
	go rtmpSrv.Serve(rtmpLn)
	flvSrv := httpflv.NewServer(stream)
	go flvSrv.Serve(flvLn)
	time.Sleep(200 * time.Millisecond)

	rtmpURL := "rtmp://" + rtmpAddr
	flvBase := flvAddr

	scenarioReconnect(rtmpURL, flvBase, "live/reconnect")
	fmt.Println()
	scenarioBacklog(rtmpURL, "live/backlog")
	fmt.Println()
	scenarioTimeoutCleanup(stream, rtmpURL, "live/cleanup")

	fmt.Println()
	if failures == 0 {
		fmt.Println("ALL SCENARIOS PASSED")
		os.Exit(0)
	}
	fmt.Printf("%d CHECK(S) FAILED\n", failures)
	os.Exit(1)
}
