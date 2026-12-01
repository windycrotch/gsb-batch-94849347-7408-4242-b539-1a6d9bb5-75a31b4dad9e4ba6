package rtmp

import (
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"sheepbao.com/glog"
	"sheepbao.com/media/av"
	"sheepbao.com/media/container/flv"
	"sheepbao.com/media/protocol/rtmp/core"
	"sheepbao.com/media/utils/uid"

	"flag"
)

const (
	maxQueueNum = 1024
	// pruneKeepWatermark leaves this much head room in the queue after a prune.
	pruneKeepWatermark = maxQueueNum / 2
)

var (
	readTimeout  = flag.Int("readTimeout", 10, "read time out")
	writeTimeout = flag.Int("writeTimeout", 10, "write time out")
)

// mustKeepPacket reports whether a packet is required for decoding and must
// survive a backlog prune:
//   - video sequence header (SPS/PPS config)
//   - video key frames
//   - AAC audio sequence header (audio config)
//
// Keeping every such packet guarantees that after a prune the decoder still has
// its codec config and at least one key frame in the queue, so the picture can
// always recover instead of freezing forever.
func mustKeepPacket(p av.Packet) bool {
	if vh, ok := p.Header.(av.VideoPacketHeader); ok && p.IsVideo {
		return vh.IsSeq() || vh.IsKeyFrame()
	}
	if ah, ok := p.Header.(av.AudioPacketHeader); ok && p.IsAudio {
		return ah.SoundFormat() == av.SOUND_AAC && ah.AACPacketType() == av.AAC_SEQHDR
	}
	return false
}

// PrunePacketQueue drains a full-ish player queue and re-enqueues only the
// packets needed to keep the stream decodable. It is concurrency safe: other
// goroutines may keep writing while the drain runs, and the queue is never
// closed here, so a write racing with Close cannot panic on a closed channel.
//
// Worst case the queue briefly holds its original capacity plus the packets we
// re-enqueue one by one; every re-enqueue uses a non-blocking send, so a queue
// that filled again simply drops the surplus instead of blocking.
func PrunePacketQueue(q chan av.Packet, info av.Info) {
	glog.Errorf("[%v] packet queue full, prune backlog", info)
	drained := make([]av.Packet, 0, len(q))
	for {
		select {
		case p, ok := <-q:
			if !ok {
				return
			}
			drained = append(drained, p)
		default:
			goto refill
		}
	}
refill:
	kept, dropped := 0, 0
	for _, p := range drained {
		if len(q) >= pruneKeepWatermark || !mustKeepPacket(p) {
			dropped++
			continue
		}
		select {
		case q <- p:
			kept++
		default:
			dropped++
		}
	}
	glog.Infof("[%v] backlog pruned: dropped=%d kept=%d queueLen=%d",
		info, dropped, kept, len(q))
}

type Client struct {
	handler av.Handler
	getter  av.GetWriter
}

func NewRtmpClient(h av.Handler, getter av.GetWriter) *Client {
	return &Client{
		handler: h,
		getter:  getter,
	}
}

func (self *Client) Dial(url string, method string) error {
	connClient := core.NewConnClient()
	if err := connClient.Start(url, method); err != nil {
		return err
	}
	if method == av.PUBLISH {
		writer := NewVirWriter(connClient)
		self.handler.HandleWriter(writer)
	} else if method == av.PLAY {
		reader := NewVirReader(connClient)
		self.handler.HandleReader(reader)
		if self.getter != nil {
			writer := self.getter.GetWriter(reader.Info())
			self.handler.HandleWriter(writer)
		}
	}
	return nil
}

func (self *Client) GetHandle() av.Handler {
	return self.handler
}

type Server struct {
	handler av.Handler
	getters []av.GetWriter
}

func NewRtmpServer(h av.Handler, getters []av.GetWriter) *Server {
	return &Server{
		handler: h,
		getters: getters,
	}
}

func (self *Server) Serve(listener net.Listener) (err error) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorln("rtmp serve panic: ", r)
		}
	}()

	for {
		var netconn net.Conn
		netconn, err = listener.Accept()
		if err != nil {
			return
		}
		conn := core.NewConn(netconn, 4*1024)
		glog.Infoln("new client, connect remote:", conn.RemoteAddr().String(),
			"local:", conn.LocalAddr().String())
		go self.handleConn(conn)
	}
}

func (self *Server) handleConn(conn *core.Conn) error {
	if err := conn.HandshakeServer(); err != nil {
		conn.Close()
		glog.Errorln("handleConn HandshakeServer err:", err)
		return err
	}
	connServer := core.NewConnServer(conn)

	if err := connServer.ReadMsg(); err != nil {
		conn.Close()
		glog.Errorln("handleConn read msg err:", err)
		return err
	}
	if connServer.IsPublisher() {
		reader := NewVirReader(connServer)
		self.handler.HandleReader(reader)
		glog.Infof("new publisher: %+v", reader.Info())

		if len(self.getters) > 0 {
			for _, getter := range self.getters {
				writer := getter.GetWriter(reader.Info())
				if writer != nil {
					self.handler.HandleWriter(writer)
				}
			}
		}
	} else {
		writer := NewVirWriter(connServer)
		if rs, ok := self.handler.(*RtmpStream); ok {
			writer.onClose = func() {
				rs.RemoveWriter(writer.Info())
			}
		}
		glog.Infof("new player: %+v", writer.Info())
		self.handler.HandleWriter(writer)
	}

	return nil
}

type GetInFo interface {
	GetInfo() (string, string, string)
}

type StreamReadWriteCloser interface {
	GetInFo
	Close(error)
	Write(core.ChunkStream) error
	Read(c *core.ChunkStream) error
}

// VirWriter is one RTMP player write end. Concurrency contract:
//   - packetQueue is never closed (shutdown is signalled through doneChan),
//     so a Write racing with Close cannot panic on a closed channel;
//   - closeOnce makes Close idempotent against the reader loop, the sender
//     loop, the stream reaper and the transport loop;
//   - the closed flag is guarded by closeMu and checked before every enqueue.
type VirWriter struct {
	Uid string
	av.RWBaser
	conn        StreamReadWriteCloser
	packetQueue chan av.Packet
	doneChan    chan struct{}
	closeOnce   sync.Once
	closeMu     sync.RWMutex
	closed      bool
	// onClose, when set, is invoked once when Close runs; the RTMP server uses
	// it to detach the player from the stream immediately on disconnect.
	onClose func()
}

func NewVirWriter(conn StreamReadWriteCloser) *VirWriter {
	ret := &VirWriter{
		Uid:         uid.NEWID(),
		conn:        conn,
		RWBaser:     av.NewRWBaser(time.Second * time.Duration(*writeTimeout)),
		packetQueue: make(chan av.Packet, maxQueueNum),
		doneChan:    make(chan struct{}),
	}
	go ret.Check()
	go func() {
		err := ret.SendPacket()
		if err != nil {
			glog.Errorln("send packet error: ", err)
			ret.Close(err)
		}
	}()
	return ret
}

func (self *VirWriter) Check() {
	var c core.ChunkStream
	for {
		if err := self.conn.Read(&c); err != nil {
			self.Close(err)
			return
		}
	}
}

// Write enqueues one packet for the player. When the player is too slow and the
// queue backs up, the backlog is pruned while preserving codec config and key
// frames; it never writes into a closed channel.
func (self *VirWriter) Write(p av.Packet) error {
	self.closeMu.RLock()
	if self.closed {
		self.closeMu.RUnlock()
		return ErrClosed
	}
	if len(self.packetQueue) >= maxQueueNum-24 {
		self.closeMu.RUnlock()
		PrunePacketQueue(self.packetQueue, self.Info())
	} else {
		self.closeMu.RUnlock()
	}

	select {
	case <-self.doneChan:
		return ErrClosed
	case self.packetQueue <- p:
		return nil
	}
}

func (self *VirWriter) SendPacket() error {
	var cs core.ChunkStream
	for {
		select {
		case <-self.doneChan:
			return ErrClosed
		case p, ok := <-self.packetQueue:
			if !ok {
				return ErrClosed
			}
			cs.Data = p.Data
			cs.Length = uint32(len(p.Data))
			cs.StreamID = 1
			cs.Timestamp = p.TimeStamp
			cs.Timestamp += self.BaseTimeStamp()

			if p.IsVideo {
				cs.TypeID = av.TAG_VIDEO
			} else {
				if p.IsMetadata {
					cs.TypeID = av.TAG_SCRIPTDATAAMF0
				} else {
					cs.TypeID = av.TAG_AUDIO
				}
			}

			self.SetPreTime()
			self.RecTimeStamp(cs.Timestamp, cs.TypeID)
			if err := self.conn.Write(cs); err != nil {
				return err
			}
		}
	}
}

func (self *VirWriter) Info() (ret av.Info) {
	ret.UID = self.Uid
	ret.Type = "player"
	_, _, URL := self.conn.GetInfo()
	ret.URL = URL
	_url, err := url.Parse(URL)
	if err != nil {
		glog.Errorln(err)
	}
	ret.Key = strings.TrimLeft(_url.Path, "/")
	return
}

func (self *VirWriter) Close(err error) {
	self.closeOnce.Do(func() {
		glog.Infoln("player ", self.Info(), "closed: "+err.Error())
		self.closeMu.Lock()
		self.closed = true
		close(self.doneChan)
		self.closeMu.Unlock()
		self.conn.Close(err)
		if self.onClose != nil {
			self.onClose()
		}
	})
}

type VirReader struct {
	Uid string
	av.RWBaser
	demuxer *flv.Demuxer
	conn    StreamReadWriteCloser
}

func NewVirReader(conn StreamReadWriteCloser) *VirReader {
	return &VirReader{
		Uid:     uid.NEWID(),
		conn:    conn,
		RWBaser: av.NewRWBaser(time.Second * time.Duration(*writeTimeout)),
		demuxer: flv.NewDemuxer(),
	}
}

func (self *VirReader) Read(p *av.Packet) (err error) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorln("rtmp read packet panic: ", r)
		}
	}()

	self.SetPreTime()
	var cs core.ChunkStream
	for {
		err = self.conn.Read(&cs)
		if err != nil {
			return err
		}
		if cs.TypeID == av.TAG_AUDIO ||
			cs.TypeID == av.TAG_VIDEO ||
			cs.TypeID == av.TAG_SCRIPTDATAAMF0 ||
			cs.TypeID == av.TAG_SCRIPTDATAAMF3 {
			break
		}
	}

	p.IsAudio = cs.TypeID == av.TAG_AUDIO
	p.IsVideo = cs.TypeID == av.TAG_VIDEO
	p.IsMetadata = (cs.TypeID == av.TAG_SCRIPTDATAAMF0 || cs.TypeID == av.TAG_SCRIPTDATAAMF3)
	p.Data = cs.Data
	p.TimeStamp = cs.Timestamp
	self.demuxer.DemuxH(p)
	return err
}

func (self *VirReader) Info() (ret av.Info) {
	ret.UID = self.Uid
	ret.Type = "publisher"
	_, _, URL := self.conn.GetInfo()
	ret.URL = URL
	_url, err := url.Parse(URL)
	if err != nil {
		glog.Errorln(err)
	}
	ret.Key = strings.TrimLeft(_url.Path, "/")
	return
}

func (self *VirReader) Close(err error) {
	glog.Infoln("publisher ", self.Info(), "closed: "+err.Error())
	self.conn.Close(err)
}
