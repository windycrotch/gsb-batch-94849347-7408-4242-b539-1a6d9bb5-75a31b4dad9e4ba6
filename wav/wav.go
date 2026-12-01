// Copyright 2018 The ZikiChombo Authors. All rights reserved.  Use of this source
// code is governed by a license that can be found in the License file.

package wav

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"zikichombo.org/sound"
	"zikichombo.org/sound/sample"
)

// ErrClosed is returned when operating on a Decoder or Encoder
// whose underlying file has already been closed.
var ErrClosed = errors.New("wav: operation on closed file")

// ErrSaveInProgress is returned by Save when another Save to the
// same path is currently in progress.
var ErrSaveInProgress = errors.New("wav: save already in progress for path")

var saveState = struct {
	sync.Mutex
	inflight map[string]struct{}
}{inflight: make(map[string]struct{})}

func FormFormat(v sound.Form, codec sample.Codec) *Format {
	return NewFormat(v.Channels(), v.SampleRate(), codec)
}

// Save encodes src to a WAV file at path.
//
// Save truncates any previous file at path, so retrying a save after
// a failure never mixes old and new data.  If any step fails, the
// incomplete file is removed so that path never presents a seemingly
// complete but inconsistent WAV file.
//
// Concurrent saves to the same path are rejected: one caller proceeds
// and the others receive ErrSaveInProgress, so the resulting file is
// never an interleaved mix of two streams.
func Save(src sound.Source, path string) error {
	key, err := filepath.Abs(path)
	if err != nil {
		key = filepath.Clean(path)
	}
	saveState.Lock()
	if _, ok := saveState.inflight[key]; ok {
		saveState.Unlock()
		return fmt.Errorf("%w: %s", ErrSaveInProgress, path)
	}
	saveState.inflight[key] = struct{}{}
	saveState.Unlock()
	defer func() {
		saveState.Lock()
		delete(saveState.inflight, key)
		saveState.Unlock()
	}()

	format := FormFormat(src, sample.SFloat32L)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(path)
		}
	}()
	enc, err := NewEncoder(format, f)
	if err != nil {
		return err
	}
	buf := make([]float64, 1024*src.Channels())
	for {
		n, rerr := src.Receive(buf)
		if n > 0 {
			// Per the sound.Source contract, n frames of a short
			// read are compacted in the prefix buf[:n*Channels()].
			if serr := enc.Send(buf[:n*src.Channels()]); serr != nil {
				return serr
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
		if n == 0 {
			return errors.New("wav: source returned no frames and no error")
		}
	}
	if err := enc.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func Load(path string) (*Decoder, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	dec, e := NewDecoder(f)
	if e != nil {
		f.Close()
		return nil, e
	}
	return dec, e
}
