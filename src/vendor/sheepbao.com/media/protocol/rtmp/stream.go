package rtmp

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"sheepbao.com/glog"
	"sheepbao.com/media/av"
	"sheepbao.com/media/protocol/rtmp/cache"
	"sheepbao.com/media/utils/cmap"
)

var (
	EmptyID = ""
)

// defaultCheckAliveInterval is how often the stream reaper scans every stream.
var defaultCheckAliveInterval = 5 * time.Second

// ErrClosed is returned by writers whose connection has already been closed.
var ErrClosed = errors.New("writer closed")

type RtmpStream struct {
	streams cmap.ConcurrentMap

	// checkIntervalNanos controls the reaper scan period (atomic). It is
	// per-instance so tests (or operators) can shorten it without racing
	// other RtmpStream instances.
	checkIntervalNanos int64

	// keyLocks serializes registration (publisher reconnect / player join)
	// per stream key, so two concurrent reconnects cannot both swap the
	// stream and lose players in the process.
	keyLocksMu sync.Mutex
	keyLocks   map[string]*sync.Mutex
}

func NewRtmpStream() *RtmpStream {
	ret := &RtmpStream{
		streams:            cmap.New(),
		checkIntervalNanos: int64(defaultCheckAliveInterval),
		keyLocks:           make(map[string]*sync.Mutex),
	}
	go ret.CheckAlive()
	return ret
}

// SetCheckAliveInterval changes the reaper scan period for this stream only.
func (rs *RtmpStream) SetCheckAliveInterval(d time.Duration) {
	atomic.StoreInt64(&rs.checkIntervalNanos, int64(d))
}

func (rs *RtmpStream) checkAliveInterval() time.Duration {
	return time.Duration(atomic.LoadInt64(&rs.checkIntervalNanos))
}

func (rs *RtmpStream) keyLock(key string) *sync.Mutex {
	rs.keyLocksMu.Lock()
	l, ok := rs.keyLocks[key]
	if !ok {
		l = &sync.Mutex{}
		rs.keyLocks[key] = l
	}
	rs.keyLocksMu.Unlock()
	return l
}

// HandleReader registers a publisher (RTMP push entry).
//
// Reconnect semantics: when a different publisher pushes the same stream key,
// the old transport is stopped, its reader is closed and a brand new Stream is
// installed under the key. Existing players are migrated onto the new stream
// and will be re-initialized from the new publisher's codec config + GOP, so
// packets of the old publisher can never be mixed into the new stream.
func (rs *RtmpStream) HandleReader(r av.ReadCloser) {
	info := r.Info()
	lock := rs.keyLock(info.Key)
	lock.Lock()
	defer lock.Unlock()

	s := NewStream()
	if inserted := rs.streams.SetIfAbsent(info.Key, s); !inserted {
		item, ok := rs.streams.Get(info.Key)
		if !ok {
			// It can only have disappeared because the reaper removed it in
			// between; install our fresh stream then.
			rs.streams.SetIfAbsent(info.Key, s)
			item, _ = rs.streams.Get(info.Key)
		}
		s = item.(*Stream)
		if oldID := s.ID(); oldID != EmptyID && oldID != info.UID {
			// Same key, different publisher: build a fresh stream and swap it
			// in, migrating the existing players.
			ns := NewStream()
			ns.AdoptWriters(s)
			rs.streams.Set(info.Key, ns)
			s.StopTransport(errors.New("publisher replaced by reconnect"))
			// Wait for the old transport goroutine to fully exit before the
			// migrated players are driven by the new stream, so the two
			// transports can never touch the same writers concurrently.
			s.waitStopped()
			s = ns
		}
	}
	s.AttachReaderAndStart(r)
}

// HandleWriter registers a player (RTMP pull / HTTP-FLV entry).
//
// The lookup is repeated after AddWriter so that a publisher reconnect that
// swaps the stream object in the tiny window between the Get and AddWriter can
// never strand the new player on an already retired stream.
func (rs *RtmpStream) HandleWriter(w av.WriteCloser) {
	info := w.Info()
	lock := rs.keyLock(info.Key)
	lock.Lock()
	defer lock.Unlock()

	s := NewStream()
	if inserted := rs.streams.SetIfAbsent(info.Key, s); !inserted {
		item, ok := rs.streams.Get(info.Key)
		if !ok {
			rs.streams.SetIfAbsent(info.Key, s)
			item, _ = rs.streams.Get(info.Key)
		}
		s = item.(*Stream)
	}
	s.AddWriter(w)

	// Re-check the registered stream: a reconnect swap or a reaper removal may
	// have changed it while we were joining.
	cur, ok := rs.streams.Get(info.Key)
	switch {
	case !ok:
		// The empty placeholder stream was reaped; register it again.
		rs.streams.SetIfAbsent(info.Key, s)
	case cur.(*Stream) != s:
		// The stream was replaced while we were joining: leave the retired
		// stream and join the current one.
		s.RemoveWriter(info.UID)
		cur.(*Stream).AddWriter(w)
	}
}

func (rs *RtmpStream) GetStreams() cmap.ConcurrentMap {
	return rs.streams
}

// RemoveWriter detaches a player write end from its stream. It is called when
// a player connection closes (HTTP-FLV request returns, RTMP conn read error)
// so the write end is released immediately instead of waiting for the reaper;
// it is idempotent and safe when the stream has already been replaced/reaped.
func (rs *RtmpStream) RemoveWriter(info av.Info) {
	if item, ok := rs.streams.Get(info.Key); ok {
		item.(*Stream).RemoveWriter(info.UID)
	}
}

// CheckAlive is the stream reaper goroutine. Every interval it closes timed-out
// publishers/players, removes their write ends from the stream and, once a
// stream has neither publisher nor player, removes the stream itself so the
// same key can be published again afterwards.
func (rs *RtmpStream) CheckAlive() {
	for {
		time.Sleep(rs.checkAliveInterval())
		for item := range rs.streams.IterBuffered() {
			v := item.Val.(*Stream)
			if v.CheckAlive() == 0 {
				// Only reap the stream if it is still the one registered under
				// this key; a reconnect may have swapped in a fresh stream.
				if cur, ok := rs.streams.Get(item.Key); ok && cur.(*Stream) == v {
					rs.streams.Pop(item.Key)
					glog.Infof("reap empty stream: %s", item.Key)
				}
			}
		}
	}
}

// PackWriterCloser wraps one player write end.
type PackWriterCloser struct {
	// init is true once the player has received the cached codec config/GOP.
	initMu sync.RWMutex
	init   bool
	w      av.WriteCloser
}

func (p *PackWriterCloser) GetWriter() av.WriteCloser {
	return p.w
}

func (p *PackWriterCloser) isInited() bool {
	p.initMu.RLock()
	defer p.initMu.RUnlock()
	return p.init
}

func (p *PackWriterCloser) markInited() {
	p.initMu.Lock()
	p.init = true
	p.initMu.Unlock()
}

func (p *PackWriterCloser) resetInited() {
	p.initMu.Lock()
	p.init = false
	p.initMu.Unlock()
}

// Stream holds one publisher, its replay cache and all current players for a
// single stream key. Every mutable field is guarded by lock; the cmap holding
// the players only ever stores/removes pointers, so map membership itself does
// not need extra locking.
type Stream struct {
	lock    sync.RWMutex
	isStart bool
	cache   *cache.Cache
	r       av.ReadCloser
	ws      cmap.ConcurrentMap

	// stopOnce/done track the transport goroutine lifecycle so a reconnect can
	// wait until the retired transport has fully exited.
	stopOnce sync.Once
	done     chan struct{}
}

func NewStream() *Stream {
	return &Stream{
		cache: cache.NewCache(),
		ws:    cmap.New(),
		done:  make(chan struct{}),
	}
}

// ID returns the UID of the current publisher, or EmptyID when there is none.
func (s *Stream) ID() string {
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.r != nil {
		return s.r.Info().UID
	}
	return EmptyID
}

func (s *Stream) GetReader() av.ReadCloser {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.r
}

func (s *Stream) GetWs() cmap.ConcurrentMap {
	return s.ws
}

// AdoptWriters moves every player from src onto s (used when a reconnecting
// publisher replaces the stream). Players are marked un-initialized so the new
// stream re-sends codec config + a keyframe before live packets.
func (s *Stream) AdoptWriters(src *Stream) {
	for item := range src.ws.IterBuffered() {
		v := item.Val.(*PackWriterCloser)
		src.ws.Remove(item.Key)
		if v.w != nil {
			v.w.CalcBaseTimestamp()
			v.resetInited()
			s.AddWriter(v.w)
		}
	}
}

// AttachReaderAndStart binds the publisher and launches its transport loop.
func (s *Stream) AttachReaderAndStart(r av.ReadCloser) {
	s.lock.Lock()
	s.r = r
	s.isStart = true
	s.lock.Unlock()
	go s.transport()
}

// AddWriter joins a player. It is idempotent on the player UID: re-adding the
// same write end never creates a duplicate entry.
func (s *Stream) AddWriter(w av.WriteCloser) {
	info := w.Info()
	pw := &PackWriterCloser{w: w}
	s.ws.Set(info.UID, pw)
}

// RemoveWriter detaches a player write end without closing it.
func (s *Stream) RemoveWriter(uid string) {
	s.ws.Remove(uid)
}

// transport is the per-publisher forwarding loop. It exits when the publisher
// is replaced or its read fails; on exit the stream cleans itself up while
// staying safe against a concurrent reconnect that has already swapped the
// stream object away.
func (s *Stream) transport() {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorln("rtmp transport panic: ", r)
		}
		s.onTransportExit()
		s.stopOnce.Do(func() { close(s.done) })
	}()

	var p av.Packet
	for {
		s.lock.RLock()
		reader := s.r
		running := s.isStart
		s.lock.RUnlock()
		if !running || reader == nil {
			return
		}

		err := reader.Read(&p)
		if err != nil {
			glog.Infof("[%v] transport read stop: %v", reader.Info(), err)
			s.lock.Lock()
			s.isStart = false
			s.lock.Unlock()
			return
		}

		// Cache codec config / metadata / GOP so late joiners and migrated
		// players always start from a decodable position.
		s.cache.Write(p)
		s.broadcast(p)
	}
}

// broadcast forwards one packet to every current player. A newly joined player
// first receives the full replay cache (metadata + video/audio sequence header
// + latest GOP); write failures remove and close that player exactly once.
func (s *Stream) broadcast(p av.Packet) {
	for item := range s.ws.IterBuffered() {
		v := item.Val.(*PackWriterCloser)
		var err error
		if !v.isInited() {
			if err = s.cache.Send(v.w); err == nil {
				v.markInited()
			}
		} else {
			err = v.w.Write(p)
		}
		if err != nil {
			glog.Errorf("[%s] player write error: %v, remove", v.w.Info(), err)
			s.closeAndRemove(item.Key, v, errors.New("player write error"))
		}
	}
}

// closeAndRemove closes a player and drops it from the map. The map Pop makes
// this idempotent: if another goroutine (reaper, transport) already removed it,
// the Close is skipped so a write end can never be closed twice.
func (s *Stream) closeAndRemove(uid string, pw *PackWriterCloser, err error) {
	if val, ok := s.ws.Pop(uid); ok {
		if got := val.(*PackWriterCloser); got != pw {
			// A new player reused the UID in the meantime; restore it.
			s.ws.Set(uid, val)
			return
		}
		pw.w.Close(err)
	}
}

// StopTransport is called when a reconnecting publisher replaces this stream:
// the old publisher connection is closed and the loop flag is cleared so the
// old transport goroutine drains and exits without touching any player.
func (s *Stream) StopTransport(err error) {
	s.lock.Lock()
	if s.isStart && s.r != nil {
		s.r.Close(err)
	}
	s.isStart = false
	s.lock.Unlock()
}

// waitStopped blocks until the transport goroutine has fully exited.
func (s *Stream) waitStopped() {
	<-s.done
}

func (s *Stream) onTransportExit() {
	s.lock.Lock()
	s.isStart = false
	reader := s.r
	s.lock.Unlock()
	if reader != nil {
		glog.Infof("[%v] transport stopped", reader.Info())
	}
	// HTTP-FLV style players are request scoped and must be released when the
	// publisher goes away; ordinary RTMP players stay joined so a quick
	// publisher reconnect can resume them from the new keyframe.
	for item := range s.ws.IterBuffered() {
		v := item.Val.(*PackWriterCloser)
		if v.w != nil && v.w.Info().IsInterval() {
			s.closeAndRemove(item.Key, v, errors.New("publisher closed"))
			glog.Infof("[%v] interval player closed", v.w.Info())
		}
	}
}

// CheckAlive closes timed-out endpoints and counts the live ones. A return
// value of zero means the stream has neither publisher nor player and may be
// reaped.
func (s *Stream) CheckAlive() (n int) {
	s.lock.RLock()
	reader := s.r
	running := s.isStart
	s.lock.RUnlock()

	if reader != nil && running {
		if reader.Alive() {
			n++
		} else {
			reader.Close(errors.New("read timeout"))
			s.lock.Lock()
			s.isStart = false
			s.lock.Unlock()
			glog.Infof("[%v] publisher read timeout, close", reader.Info())
		}
	}

	for item := range s.ws.IterBuffered() {
		v := item.Val.(*PackWriterCloser)
		if v.w == nil {
			continue
		}
		if !v.w.Alive() {
			glog.Infof("[%v] player timeout, close and remove", v.w.Info())
			s.closeAndRemove(item.Key, v, errors.New("write timeout"))
			continue
		}
		n++
	}
	return
}
