package main

import (
	"flag"
	"io"
	"io/ioutil"
	"log"
	"time"
)

// Optional local verification aid: replay an H.264 Annex B file instead of
// reading from a camera. This lets the full server/websocket/browser path be
// exercised on machines without /dev/video0.
var flagSource string

func init() {
	flag.StringVar(
		&flagSource, "source", "",
		"replay H.264 Annex B NAL units from this file instead of /dev/video0",
	)
}

// nalReader yields Annex B NAL units (start code included) one at a time.
type nalReader interface {
	// ReadNAL blocks until the next NAL unit is available. It returns io.EOF
	// when the stream ends.
	ReadNAL() ([]byte, error)
}

// source pumps NAL units from a camera or file into the hub.
type source struct {
	hub     *hub
	reader  nalReader
	start   func() error // optional: bring the device online before reading
	cleanup func()
}

func (s *source) run() {
	if s.cleanup != nil {
		defer s.cleanup()
	}
	if s.start != nil {
		if err := s.start(); nil != err {
			log.Printf("source failed to start: %v", err)
			return
		}
	}

	for {
		nal, err := s.reader.ReadNAL()
		if err != nil {
			if err != io.EOF {
				log.Printf("source stopped: %v", err)
			}
			return
		}
		select {
		case s.hub.nals <- nal:
		case <-s.hub.quit:
			return
		}
	}
}

// newFileSource replays NAL units from disk at approximately video rate.
func newFileSource(h *hub, path string) (*source, error) {
	r, err := newFileReader(path, 33*time.Millisecond)
	if err != nil {
		return nil, err
	}
	return &source{hub: h, reader: r}, nil
}

type fileReader struct {
	nals     [][]byte
	interval time.Duration
	i        int
}

func newFileReader(path string, interval time.Duration) (*fileReader, error) {
	data, err := ioutil.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return &fileReader{
		nals:     splitAnnexB(data),
		interval: interval,
	}, nil
}

func (r *fileReader) ReadNAL() ([]byte, error) {
	if r.i >= len(r.nals) {
		return nil, io.EOF
	}

	nal := make([]byte, 0, len(r.nals[r.i])+4)
	nal = append(nal, 0, 0, 0, 1)
	nal = append(nal, r.nals[r.i]...)
	r.i++

	if r.interval > 0 {
		time.Sleep(r.interval)
	}
	return nal, nil
}

// splitAnnexB returns the NAL unit payloads in data, without start codes.
func splitAnnexB(data []byte) [][]byte {
	var nals [][]byte

	start, scLen := findStartCode(data, 0)
	if start < 0 {
		return nals
	}

	for {
		body := start + scLen
		next, _ := findStartCode(data, body)
		if next < 0 {
			if body < len(data) {
				nals = append(nals, data[body:])
			}
			return nals
		}
		if next > body {
			nals = append(nals, data[body:next])
		}
		start, scLen = next, scLenAt(data, next)
	}
}

// findStartCode returns the offset and length of the first Annex B start code
// at or after from, or (-1, 0) if there is none.
func findStartCode(b []byte, from int) (int, int) {
	for i := from; i+2 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 {
			if b[i+2] == 1 {
				return i, 3
			}
			if i+3 < len(b) && b[i+2] == 0 && b[i+3] == 1 {
				return i, 4
			}
		}
	}
	return -1, 0
}

// scLenAt reports the start code length at offset i, which must be a valid
// start code as returned by findStartCode.
func scLenAt(b []byte, i int) int {
	if b[i+2] == 1 {
		return 3
	}
	return 4
}
