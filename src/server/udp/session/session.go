package session

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yyyar/gobetween/core"
	"github.com/yyyar/gobetween/logging"
	"github.com/yyyar/gobetween/server/scheduler"
)

const (
	UDP_PACKET_SIZE   = 65507
	MAX_PACKETS_QUEUE = 10000
)

var log = logging.For("udp/server/session")
var bufPool = sync.Pool{
	New: func() interface{} {
		return make([]byte, UDP_PACKET_SIZE)
	},
}

type packet struct {
	// pointer to object that has to be returned to buf pool
	payload []byte
	// length of the usable part of buffer
	len int
}

func (p packet) buf() []byte {
	if p.payload == nil {
		return nil
	}

	return p.payload[0:p.len]
}

func (p packet) release() {
	if p.payload == nil {
		return
	}
	bufPool.Put(p.payload)
}

type Session struct {
	//counters
	sent uint64
	recv uint64

	//session config
	cfg Config

	clientAddr *net.UDPAddr

	//connection to backend
	conn    net.Conn
	backend core.Backend

	//communication
	out chan packet

	/*
	 * shutdown is closed exactly once when the session has to finish, no matter
	 * which teardown path triggered it (client idle, backend idle/read failure,
	 * max requests/responses, explicit replacement or server stop).
	 */
	shutdown chan struct{}

	/*
	 * finalize performs the actual resource release exactly once: it closes the
	 * backend connection, releases queued buffers and decrements the scheduler
	 * connection counter. All teardown paths converge on it, so the counter can
	 * never be decremented twice and never goes negative.
	 */
	finalize sync.Once

	//closed is set to 1 when shutdown has been requested
	closed uint32

	/*
	 * onClose, if set, is invoked exactly once after the session has
	 * finalized (connection closed and scheduler counter decremented),
	 * letting the server observe teardown immediately instead of polling.
	 */
	onClose func(*Session)

	//scheduler
	scheduler *scheduler.Scheduler
}

func NewSession(clientAddr *net.UDPAddr, conn net.Conn, backend core.Backend, scheduler *scheduler.Scheduler, cfg Config, onClose func(*Session)) *Session {

	s := &Session{
		cfg:        cfg,
		clientAddr: clientAddr,
		conn:       conn,
		backend:    backend,
		scheduler:  scheduler,
		out:        make(chan packet, MAX_PACKETS_QUEUE),
		shutdown:   make(chan struct{}),
		onClose:    onClose,
	}

	// Account for the backend connection held by this session exactly once.
	scheduler.IncrementConnection(backend)

	go s.writeLoop()

	return s
}

/**
 * Key is the per-client address key the server indexes sessions by.
 */
func (s *Session) Key() string {
	return s.clientAddr.String()
}

/**
 * writeLoop serializes writes to the backend connection and owns the client
 * idle timeout. It exits when shutdown is requested, after which finalize()
 * takes care of all resource release.
 */
func (s *Session) writeLoop() {

	var idleC <-chan time.Time
	var idleTimer *time.Timer

	if s.cfg.ClientIdleTimeout > 0 {
		idleTimer = time.NewTimer(s.cfg.ClientIdleTimeout)
		idleC = idleTimer.C
	}

	defer s.Close()

	for {
		select {

		case <-idleC:
			// client idle timeout reached
			return

		case <-s.shutdown:
			if idleTimer != nil {
				idleTimer.Stop()
			}
			return

		case pkt := <-s.out:
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
			}

			if pkt.payload == nil {
				panic("Program error, output channel should not be closed here")
			}

			n, err := s.conn.Write(pkt.buf())
			pkt.release()

			if err != nil {
				log.Errorf("Could not write data to udp connection: %v", err)
				return
			}

			if n != pkt.len {
				log.Errorf("Short write error: should write %d bytes, but %d written", pkt.len, n)
				return
			}

			s.scheduler.IncrementTx(s.backend, uint(n))

			if s.cfg.MaxRequests > 0 && atomic.AddUint64(&s.sent, 1) >= s.cfg.MaxRequests {
				log.Debugf("Reached max requests %d, closing session", s.cfg.MaxRequests)
				return
			}

			if idleTimer != nil {
				idleTimer.Reset(s.cfg.ClientIdleTimeout)
			}
		}
	}
}

func (s *Session) Write(buf []byte) error {
	if atomic.LoadUint32(&s.closed) == 1 {
		return fmt.Errorf("Closed session")
	}

	dup := bufPool.Get().([]byte)
	n := copy(dup, buf)

	select {
	case s.out <- packet{dup, n}:
	case <-s.shutdown:
		bufPool.Put(dup)
		return fmt.Errorf("Closed session")
	default:
		// output queue is full, drop the packet instead of blocking the
		// main server read loop
		bufPool.Put(dup)
	}

	return nil
}

/**
 * ListenResponses waits for responses from backend, and sends them back to client address via
 * server connection, so that client is not confused with source host:port of the
 * packet it receives
 */
func (s *Session) ListenResponses(sendTo *net.UDPConn) {

	go func() {
		b := make([]byte, UDP_PACKET_SIZE)

		// Any exit path (backend idle timeout, read error, max responses,
		// write to client failure) must finalize the session exactly once.
		defer s.Close()

		for {

			if s.cfg.BackendIdleTimeout > 0 {
				s.conn.SetReadDeadline(time.Now().Add(s.cfg.BackendIdleTimeout))
			}

			n, err := s.conn.Read(b)

			if err != nil {
				if err, ok := err.(net.Error); ok && err.Timeout() {
					log.Debug("Backend idle timeout reached, closing session")
					return
				}

				if atomic.LoadUint32(&s.closed) == 0 {
					log.Errorf("Failed to read from backend: %v", err)
				}
				return
			}

			s.scheduler.IncrementRx(s.backend, uint(n))

			m, err := sendTo.WriteToUDP(b[0:n], s.clientAddr)

			if err != nil {
				log.Errorf("Could not send backend response to client: %v", err)
				return
			}

			if m != n {
				return
			}

			if s.cfg.MaxResponses > 0 && atomic.AddUint64(&s.recv, 1) >= s.cfg.MaxResponses {
				log.Debugf("Reached max responses %d, closing session", s.cfg.MaxResponses)
				return
			}
		}
	}()
}

func (s *Session) IsDone() bool {
	return atomic.LoadUint32(&s.closed) == 1
}

/**
 * Close requests session teardown. It is safe to call it concurrently and any
 * number of times from any goroutine: only the first call has an effect, and
 * resource release (connection close + scheduler counter decrement) happens
 * exactly once.
 */
func (s *Session) Close() {
	s.finalize.Do(func() {
		atomic.StoreUint32(&s.closed, 1)
		close(s.shutdown)
		s.conn.Close()

		// Drain packets that may still be queued and return their buffers.
		// Only one goroutine can be here thanks to finalize.
		for {
			select {
			case pkt := <-s.out:
				pkt.release()
			default:
				s.scheduler.DecrementConnection(s.backend)
				if s.onClose != nil {
					s.onClose(s)
				}
				return
			}
		}
	})
}
