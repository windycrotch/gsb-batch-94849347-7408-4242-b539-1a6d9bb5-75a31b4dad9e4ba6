package httpflv

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"sheepbao.com/glog"
	"sheepbao.com/media/av"
	"sheepbao.com/media/protocol/amf"
	"sheepbao.com/media/protocol/rtmp"
	"sheepbao.com/media/utils/pio"
	"sheepbao.com/media/utils/uid"
)

type Server struct {
	handler av.Handler
}

type stream struct {
	Key string `json:"key"`
	Id  string `json:"id"`
}

type streams struct {
	Publishers []stream `json:"publishers"`
	Players    []stream `json:"players"`
}

func NewServer(h av.Handler) *Server {
	return &Server{
		handler: h,
	}
}

func (self *Server) Serve(l net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		self.handleConn(w, r)
	})
	mux.HandleFunc("/streams", func(w http.ResponseWriter, r *http.Request) {
		self.getStream(w, r)
	})
	http.Serve(l, mux)
	return nil
}

func (s *Server) getStream(w http.ResponseWriter, r *http.Request) {
	rtmpStream := s.handler.(*rtmp.RtmpStream)
	if rtmpStream == nil {
		return
	}
	msgs := new(streams)
	for item := range rtmpStream.GetStreams().IterBuffered() {
		if s, ok := item.Val.(*rtmp.Stream); ok {
			if s.GetReader() != nil {
				msg := stream{item.Key, s.GetReader().Info().UID}
				msgs.Publishers = append(msgs.Publishers, msg)
			}
		}
	}

	for item := range rtmpStream.GetStreams().IterBuffered() {
		ws := item.Val.(*rtmp.Stream).GetWs()
		for s := range ws.IterBuffered() {
			if pw, ok := s.Val.(*rtmp.PackWriterCloser); ok {
				if pw.GetWriter() != nil {
					msg := stream{item.Key, pw.GetWriter().Info().UID}
					msgs.Players = append(msgs.Players, msg)
				}
			}
		}
	}
	resp, _ := json.Marshal(msgs)
	w.Header().Set("Content-Type", "application/json")
	w.Write(resp)

}

func (self *Server) handleConn(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorln("http flv handleConn panic: ", r)
		}
	}()

	url := r.URL.String()
	u := r.URL.Path
	if pos := strings.LastIndex(u, "."); pos < 0 || u[pos:] != ".flv" {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	path := strings.TrimSuffix(strings.TrimLeft(u, "/"), ".flv")
	paths := strings.SplitN(path, "/", 2)
	glog.Infoln("url:", u, "path:", path, "paths:", paths)

	if len(paths) != 2 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	w.Header().Set("Access-Control-Allow-Origin", "*")
	writer := NewFLVWriter(paths[0], paths[1], url, w)

	self.handler.HandleWriter(writer)
	writer.Wait()
	// Release the write end from the stream on every exit path (client
	// disconnect, publisher close, reaper timeout). Close is idempotent and
	// the map removal is idempotent too.
	writer.Close(errors.New("http-flv connection closed"))
	if rs, ok := self.handler.(*rtmp.RtmpStream); ok {
		rs.RemoveWriter(writer.Info())
	}
	glog.Infoln("http-flv connection done: ", writer.Info())
}

const (
	headerLen   = 11
	maxQueueNum = 1024
)

// FLVWriter is one HTTP-FLV player write end. It shares the same concurrency
// contract as rtmp.VirWriter: packetQueue is never closed (shutdown goes
// through closedChan), Close is idempotent via closeOnce, and backlog pruning
// always preserves codec config and key frames.
type FLVWriter struct {
	Uid string
	av.RWBaser
	app, title, url string
	buf             []byte
	ctx             http.ResponseWriter
	packetQueue     chan av.Packet
	closedChan      chan struct{}
	// senderDone is closed once the SendPacket goroutine has fully stopped.
	// The HTTP handler waits on it before returning, so net/http never flushes
	// or recycles the ResponseWriter while the sender goroutine is still
	// writing to it (concurrent ResponseWriter use is illegal).
	senderDone chan struct{}
	// writeMu serializes every write to the underlying ResponseWriter.
	writeMu   sync.Mutex
	closeOnce sync.Once
	closeMu   sync.RWMutex
	closed    bool
}

func NewFLVWriter(app, title, url string, ctx http.ResponseWriter) *FLVWriter {
	ret := &FLVWriter{
		Uid:         uid.NEWID(),
		app:         app,
		title:       title,
		url:         url,
		ctx:         ctx,
		RWBaser:     av.NewRWBaser(time.Second * 10),
		closedChan:  make(chan struct{}),
		senderDone:  make(chan struct{}),
		buf:         make([]byte, headerLen),
		packetQueue: make(chan av.Packet, maxQueueNum),
	}

	ret.writeMu.Lock()
	ret.ctx.Write([]byte{0x46, 0x4c, 0x56, 0x01, 0x05, 0x00, 0x00, 0x00, 0x09})
	pio.PutI32BE(ret.buf[:4], 0)
	ret.ctx.Write(ret.buf[:4])
	ret.writeMu.Unlock()
	go func() {
		defer close(ret.senderDone)
		err := ret.SendPacket()
		if err != nil {
			glog.Errorln("SendPacket error:", err)
			ret.Close(err)
		}
	}()
	return ret
}

func (self *FLVWriter) Write(p av.Packet) error {
	self.closeMu.RLock()
	if self.closed {
		self.closeMu.RUnlock()
		return rtmp.ErrClosed
	}
	if len(self.packetQueue) >= maxQueueNum-24 {
		self.closeMu.RUnlock()
		rtmp.PrunePacketQueue(self.packetQueue, self.Info())
	} else {
		self.closeMu.RUnlock()
	}

	select {
	case <-self.closedChan:
		return rtmp.ErrClosed
	case self.packetQueue <- p:
		return nil
	}
}

func (self *FLVWriter) SendPacket() error {
	for {
		select {
		case <-self.closedChan:
			return rtmp.ErrClosed
		case p, ok := <-self.packetQueue:
			if !ok {
				return rtmp.ErrClosed
			}
			self.RWBaser.SetPreTime()
			h := self.buf[:headerLen]
			typeID := av.TAG_VIDEO
			if !p.IsVideo {
				if p.IsMetadata {
					var err error
					typeID = av.TAG_SCRIPTDATAAMF0
					p.Data, err = amf.MetaDataReform(p.Data, amf.DEL)
					if err != nil {
						return err
					}
				} else {
					typeID = av.TAG_AUDIO
				}
			}
			dataLen := len(p.Data)
			timestamp := p.TimeStamp
			timestamp += self.BaseTimeStamp()
			self.RWBaser.RecTimeStamp(timestamp, uint32(typeID))

			preDataLen := dataLen + headerLen
			timestampbase := timestamp & 0xffffff
			timestampExt := timestamp >> 24 & 0xff

			pio.PutU8(h[0:1], uint8(typeID))
			pio.PutI24BE(h[1:4], int32(dataLen))
			pio.PutI24BE(h[4:7], int32(timestampbase))
			pio.PutU8(h[7:8], uint8(timestampExt))

			// All ResponseWriter access is serialized: the HTTP handler only
			// returns after this goroutine signals senderDone.
			self.writeMu.Lock()
			if _, err := self.ctx.Write(h); err != nil {
				self.writeMu.Unlock()
				return err
			}

			if _, err := self.ctx.Write(p.Data); err != nil {
				self.writeMu.Unlock()
				return err
			}

			pio.PutI32BE(h[:4], int32(preDataLen))
			if _, err := self.ctx.Write(h[:4]); err != nil {
				self.writeMu.Unlock()
				return err
			}
			self.writeMu.Unlock()
		}
	}
}

// Wait blocks until the writer is closed and the sender goroutine has fully
// stopped touching the ResponseWriter, so the HTTP handler can then safely
// return control to net/http.
func (self *FLVWriter) Wait() {
	<-self.closedChan
	<-self.senderDone
}

func (self *FLVWriter) Close(err error) {
	self.closeOnce.Do(func() {
		glog.Infoln("http flv closed: ", err)
		self.closeMu.Lock()
		self.closed = true
		close(self.closedChan)
		self.closeMu.Unlock()
	})
}

func (self *FLVWriter) Info() (ret av.Info) {
	ret.UID = self.Uid
	ret.Type = "http-flv"
	ret.URL = self.url
	ret.Key = self.app + "/" + self.title
	ret.Inter = true
	return
}
