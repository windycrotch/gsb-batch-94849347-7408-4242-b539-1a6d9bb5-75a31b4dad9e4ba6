package udp

/**
 * server.go - UDP server implementation
 *
 * @author Illarion Kovalchuk <illarion.kovalchuk@gmail.com>
 */

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eric-lindau/udpfacade"
	"github.com/yyyar/gobetween/balance"
	"github.com/yyyar/gobetween/config"
	"github.com/yyyar/gobetween/core"
	"github.com/yyyar/gobetween/discovery"
	"github.com/yyyar/gobetween/healthcheck"
	"github.com/yyyar/gobetween/logging"
	"github.com/yyyar/gobetween/server/modules/access"
	"github.com/yyyar/gobetween/server/scheduler"
	"github.com/yyyar/gobetween/server/udp/session"
	"github.com/yyyar/gobetween/stats"
	"github.com/yyyar/gobetween/utils"
)

const UDP_PACKET_SIZE = 65507
const CLEANUP_EVERY = time.Second * 2

/*
 * How many finalization notifications the server can buffer before the
 * watcher catches up. The periodic cleanup goroutine is always a backstop, so
 * a dropped/backlogged notification never leaks a session, only delays its
 * panel refresh.
 */
const SESSION_CLOSE_QUEUE = 1024

var log = logging.For("udp/server")

/**
 * UDP server implementation
 */
type Server struct {
	/* Server name */
	name string

	/* Server configuration */
	cfg config.Server

	/* Scheduler */
	scheduler *scheduler.Scheduler

	/* Server connection */
	serverConn *net.UDPConn

	/* Flag indicating that server is stopped */
	stopped uint32

	/* Stop channel */
	stop chan bool

	/* Ensures Stop is performed exactly once */
	stopOnce sync.Once

	/* Closed when the full shutdown sequence has finished */
	done chan struct{}

	/* ----- modules ----- */

	/* Access module checks if client is allowed to connect */
	access *access.Access

	/* ----- sessions ----- */
	sessions map[string]*session.Session
	mu       sync.Mutex

	/*
	 * Sessions that have just finalized push themselves here so the server
	 * can remove them and refresh the stats panel immediately, instead of
	 * waiting for the periodic cleanup tick.
	 */
	sessionClosed chan *session.Session

	/* Stops (and marks exit of) the session close watcher */
	watcherStop chan struct{}
	watcherDone chan struct{}
}

/**
 * fire'n'forget connection pool
 */
type connPool struct {
	pool map[string]net.Conn
	mu   sync.RWMutex
}

func newConnPool() *connPool {
	return &connPool{
		pool: make(map[string]net.Conn),
	}
}

func (cp *connPool) get(addr string) net.Conn {
	if cp == nil {
		return nil
	}

	cp.mu.RLock()
	defer cp.mu.RUnlock()
	return cp.pool[addr]
}

func (cp *connPool) put(addr string, conn net.Conn) {
	if cp == nil {
		return
	}

	cp.mu.Lock()
	defer cp.mu.Unlock()
	cp.pool[addr] = conn
}

func (cp *connPool) close() {
	if cp == nil {
		return
	}

	cp.mu.Lock()
	defer cp.mu.Unlock()

	for _, conn := range cp.pool {
		conn.Close()
	}

	cp.pool = nil
}

/**
 * Creates new UDP server
 */
func New(name string, cfg config.Server) (*Server, error) {

	statsHandler := stats.NewHandler(name)
	scheduler := &scheduler.Scheduler{
		Balancer:     balance.New(nil, cfg.Balance),
		Discovery:    discovery.New(cfg.Discovery.Kind, *cfg.Discovery),
		Healthcheck:  healthcheck.New(cfg.Healthcheck.Kind, *cfg.Healthcheck),
		StatsHandler: statsHandler,
	}

	server := &Server{
		name:          name,
		cfg:           cfg,
		scheduler:     scheduler,
		stop:          make(chan bool),
		done:          make(chan struct{}),
		sessions:      make(map[string]*session.Session),
		sessionClosed: make(chan *session.Session, SESSION_CLOSE_QUEUE),
		watcherStop:   make(chan struct{}),
		watcherDone:   make(chan struct{}),
	}

	/* Add access if needed */
	if cfg.Access != nil {
		access, err := access.NewAccess(cfg.Access)
		if err != nil {
			return nil, fmt.Errorf("Could not initialize access restrictions: %v", err)
		}
		server.access = access
	}

	log.Info("Creating UDP server '", name, "': ", cfg.Bind, " ", cfg.Balance, " ", cfg.Discovery.Kind, " ", cfg.Healthcheck.Kind)
	return server, nil
}

/**
 * Returns current server configuration
 */
func (this *Server) Cfg() config.Server {
	return this.cfg
}

/**
 * Starts server
 */
func (this *Server) Start() error {

	// Start listening
	if err := this.listen(); err != nil {
		return fmt.Errorf("Could not start listening UDP: %v", err)
	}

	this.scheduler.StatsHandler.Start()
	this.scheduler.Start()
	this.serve()

	go this.watchClosedSessions()

	go func() {

		ticker := time.NewTicker(CLEANUP_EVERY)

		for {
			select {
			case <-ticker.C:
				this.cleanup()
				/* handle server stop */
			case <-this.stop:
				log.Info("Stopping ", this.name)
				atomic.StoreUint32(&this.stopped, 1)

				ticker.Stop()

				/*
				 * Stop accepting new packets first, so no new sessions can be
				 * created while we are tearing the existing ones down.
				 */
				this.serverConn.Close()

				/*
				 * Finalize every live session exactly once while holding the
				 * session lock. Each finalization decrements the backend
				 * connection counter synchronously through the still-running
				 * scheduler, so all counters are drained before it stops.
				 */
				this.mu.Lock()
				for k, s := range this.sessions {
					delete(this.sessions, k)
					s.Close()
				}
				this.mu.Unlock()

				/* Stop the close watcher now that no session can finalize */
				close(this.watcherStop)
				<-this.watcherDone

				/* Stop stats first, then the scheduler that feeds it */
				this.scheduler.StatsHandler.Stop()
				this.scheduler.Stop()
				<-this.scheduler.Done()

				close(this.done)
				return
			}
		}
	}()

	return nil
}

/**
 * watchClosedSessions removes finalized sessions immediately and refreshes
 * the stats panel session count as soon as a session releases its backend
 * connection, rather than waiting for the periodic cleanup tick.
 */
func (this *Server) watchClosedSessions() {
	defer close(this.watcherDone)

	for {
		select {
		case <-this.watcherStop:
			return
		case s := <-this.sessionClosed:
			this.handleSessionClosed(s)
		}
	}
}

/**
 * handleSessionClosed removes the finalized session unless it has already
 * been replaced by a newer session for the same client, then republishes the
 * current session count to the stats panel.
 */
func (this *Server) handleSessionClosed(s *session.Session) {
	this.mu.Lock()
	defer this.mu.Unlock()

	key := s.Key()
	if cur, ok := this.sessions[key]; ok && cur == s {
		delete(this.sessions, key)
	}

	this.reportConnectionsLocked()
}

/**
 * Start accepting connections
 */
func (this *Server) listen() error {
	listenAddr, err := net.ResolveUDPAddr("udp", this.cfg.Bind)
	if err != nil {
		return fmt.Errorf("Failed to resolve udp address %v : %v", this.cfg.Bind, err)
	}

	this.serverConn, err = net.ListenUDP("udp", listenAddr)

	if err != nil {
		return fmt.Errorf("Failed to create listening udp socket: %v", err)
	}

	return nil
}

/**
 * Start serving
 */
func (this *Server) serve() {

	cfg := session.Config{
		MaxRequests:        this.cfg.Udp.MaxRequests,
		MaxResponses:       this.cfg.Udp.MaxResponses,
		ClientIdleTimeout:  utils.ParseDurationOrDefault(*this.cfg.ClientIdleTimeout, 0),
		BackendIdleTimeout: utils.ParseDurationOrDefault(*this.cfg.BackendIdleTimeout, 0),
		Transparent:        this.cfg.Udp.Transparent,
	}

	var cp *connPool
	if cfg.MaxRequests == 1 {
		cp = newConnPool()
	}

	// Main loop goroutine - reads incoming data and decides what to do
	go func() {

		defer cp.close()

		buf := make([]byte, UDP_PACKET_SIZE)
		for {
			n, clientAddr, err := this.serverConn.ReadFromUDP(buf)

			if err != nil {
				if atomic.LoadUint32(&this.stopped) == 1 {
					return
				}

				log.Error("Failed to read from UDP: ", err)

				continue
			}

			/*
			 * The socket may deliver buffered packets after shutdown has
			 * started; do not create new sessions for them.
			 */
			if atomic.LoadUint32(&this.stopped) == 1 {
				return
			}

			if this.access != nil {
				if !this.access.Allows(&clientAddr.IP) {
					log.Debug("Client disallowed to connect: ", clientAddr.IP)
					continue
				}
			}

			//special case for single request mode
			if cfg.MaxRequests == 1 {
				err := this.fireAndForget(cp, clientAddr, buf[:n])

				if err != nil {
					log.Errorf("Error sending data to backend: %v ", err)
				}

				continue
			}

			this.proxy(cfg, clientAddr, buf[:n])

		}
	}()
}

/**
 * Safely remove connections that have marked themself as done
 */
func (this *Server) cleanup() {
	this.mu.Lock()
	defer this.mu.Unlock()

	for k, s := range this.sessions {
		if s.IsDone() {
			delete(this.sessions, k)
		}

	}

	this.reportConnectionsLocked()
}

/*
 * reportConnectionsLocked pushes the current session count to the stats
 * handler. Caller must hold this.mu. The send is guarded by the stopped flag
 * because the stats handler closes its channels on shutdown and a late send
 * would panic.
 */
func (this *Server) reportConnectionsLocked() {
	if atomic.LoadUint32(&this.stopped) == 1 {
		return
	}

	select {
	case this.scheduler.StatsHandler.Connections <- uint(len(this.sessions)):
	default:
		/*
		 * The stats handler consumes every value but may be busy; leaving the
		 * previous observed value is preferable to blocking the session lock.
		 */
	}
}

/**
 * Elect and connect to backend
 */
func (this *Server) electAndConnect(pool *connPool, clientAddr *net.UDPAddr) (net.Conn, *core.Backend, error) {
	backend, err := this.scheduler.TakeBackend(core.UdpContext{
		ClientAddr: *clientAddr,
	})

	if err != nil {
		return nil, nil, fmt.Errorf("Could not elect backend for clientAddr %v: %v", clientAddr, err)
	}

	host := backend.Host
	port := backend.Port

	addrStr := host + ":" + port

	conn := pool.get(addrStr)
	if conn != nil {
		return conn, backend, nil
	}

	addr, err := net.ResolveUDPAddr("udp", addrStr)
	if err != nil {
		return nil, nil, fmt.Errorf("Could not resolve udp address %s: %v", addrStr, err)
	}

	if this.cfg.Udp.Transparent {
		conn, err = udpfacade.DialUDPFrom(clientAddr, addr)
		if err != nil {
			return nil, nil, fmt.Errorf("Could not dial UDP addr %v from %v: %v", addr, clientAddr, err)
		}
	} else {
		conn, err = net.DialUDP("udp", nil, addr)
		if err != nil {
			return nil, nil, fmt.Errorf("Could not dial UDP addr %v: %v", addr, err)
		}
	}

	pool.put(addrStr, conn)

	return conn, backend, nil
}

/**
 * Get or create session
 */
func (this *Server) getOrCreateSession(cfg session.Config, clientAddr *net.UDPAddr) (*session.Session, error) {
	key := clientAddr.String()

	this.mu.Lock()
	defer this.mu.Unlock()

	/* Do not create sessions once shutdown has started */
	if atomic.LoadUint32(&this.stopped) == 1 {
		return nil, fmt.Errorf("Server is stopped")
	}

	s, ok := this.sessions[key]

	//session exists and is not done yet
	if ok && !s.IsDone() {
		return s, nil
	}

	/*
	 * A done-but-not-yet-cleaned session exists for this client. Finalize it
	 * synchronously while still holding the session lock: its backend
	 * connection counter is released before the new session can increment
	 * one, so the same client can never hold two counts at once and the old
	 * session cannot subtract the new session's count afterwards.
	 */
	if ok {
		s.Close()
		delete(this.sessions, key)
	}

	conn, backend, err := this.electAndConnect(nil, clientAddr)
	if err != nil {
		return nil, fmt.Errorf("Could not elect/connect to backend: %v", err)
	}

	s = session.NewSession(clientAddr, conn, *backend, this.scheduler, cfg, this.enqueueSessionClosed)
	if !cfg.Transparent {
		s.ListenResponses(this.serverConn)
	}

	this.sessions[key] = s

	this.reportConnectionsLocked()

	return s, nil
}

/*
 * enqueueSessionClosed is the onClose callback handed to every session. It
 * never blocks the finalizing goroutine: a full notification queue simply
 * drops the event because the periodic cleanup goroutine will still remove
 * the session and refresh the panel.
 */
func (this *Server) enqueueSessionClosed(s *session.Session) {
	if atomic.LoadUint32(&this.stopped) == 1 {
		return
	}

	select {
	case this.sessionClosed <- s:
	default:
	}
}

/**
 * Get the session and send data via chosen session
 */
func (this *Server) proxy(cfg session.Config, clientAddr *net.UDPAddr, buf []byte) {

	s, err := this.getOrCreateSession(cfg, clientAddr)
	if err != nil {
		log.Error(err)
		return
	}

	err = s.Write(buf)
	if err != nil {
		log.Errorf("Could not write data to UDP 'session' %v: %v", s, err)
		return
	}

}

/**
 * Omit creating session, just send one packet of data
 */
func (this *Server) fireAndForget(pool *connPool, clientAddr *net.UDPAddr, buf []byte) error {

	conn, backend, err := this.electAndConnect(pool, clientAddr)
	if err != nil {
		return fmt.Errorf("Could not elect or connect to backend: %v", err)
	}

	n, err := conn.Write(buf)
	if err != nil {
		return fmt.Errorf("Could not write data to %v: %v", clientAddr, err)
	}

	if n != len(buf) {
		return fmt.Errorf("Failed to send full packet, expected size %d, actually sent %d", len(buf), n)
	}

	this.scheduler.IncrementTx(*backend, uint(n))

	return nil

}

/**
 * Stop, dropping all connections. Safe to call multiple times.
 */
func (this *Server) Stop() {
	this.stopOnce.Do(func() {
		this.stop <- true
	})
}

/**
 * Done returns a channel closed when the server has fully stopped: all
 * sessions have been finalized and the scheduler loop has exited.
 */
func (this *Server) Done() <-chan struct{} {
	return this.done
}

/**
 * IsStopped reports whether the server has begun (or completed) shutdown.
 */
func (this *Server) IsStopped() bool {
	return atomic.LoadUint32(&this.stopped) == 1
}

/**
 * Addr returns the address the server is listening on.
 */
func (this *Server) Addr() net.Addr {
	if this.serverConn == nil {
		return nil
	}
	return this.serverConn.LocalAddr()
}

/**
 * Name returns the server name (also used as its stats handler key).
 */
func (this *Server) Name() string {
	return this.name
}

/**
 * Scheduler exposes the scheduler, mainly for observability in tests.
 */
func (this *Server) Scheduler() *scheduler.Scheduler {
	return this.scheduler
}

/**
 * ActiveSessions returns the session count currently shown on the stats
 * panel, read race-safely from the stats handler.
 */
func (this *Server) ActiveSessions() uint {
	return this.scheduler.StatsHandler.ActiveConnections()
}

/**
 * SessionCount returns the number of sessions currently tracked by the
 * server, including sessions whose finalization has not yet been cleaned up.
 */
func (this *Server) SessionCount() int {
	this.mu.Lock()
	defer this.mu.Unlock()
	return len(this.sessions)
}
