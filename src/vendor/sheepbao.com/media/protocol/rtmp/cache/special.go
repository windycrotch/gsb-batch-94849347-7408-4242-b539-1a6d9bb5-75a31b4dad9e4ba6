package cache

import (
	"bytes"
	"log"
	"sync"

	"sheepbao.com/media/av"

	"sheepbao.com/media/protocol/amf"
)

const (
	SetDataFrame string = "@setDataFrame"
	OnMetaData   string = "onMetaData"
)

var setFrameFrame []byte

func init() {
	b := bytes.NewBuffer(nil)
	encoder := &amf.Encoder{}
	if _, err := encoder.Encode(b, SetDataFrame, amf.AMF0); err != nil {
		log.Fatal(err)
	}
	setFrameFrame = b.Bytes()
}

// SpecialCache keeps the latest single packet of a given kind (metadata,
// video/audio sequence header). It is safe for concurrent use: a reconnecting
// publisher and the transport goroutine can read/write it at the same time.
type SpecialCache struct {
	lock sync.RWMutex
	full bool
	p    av.Packet
}

func NewSpecialCache() *SpecialCache {
	return &SpecialCache{}
}

func (self *SpecialCache) Write(p av.Packet) {
	self.lock.Lock()
	self.p = p
	self.full = true
	self.lock.Unlock()
}

func (self *SpecialCache) Send(w av.WriteCloser) error {
	self.lock.RLock()
	if !self.full {
		self.lock.RUnlock()
		return nil
	}
	p := self.p
	self.lock.RUnlock()
	return w.Write(p)
}
