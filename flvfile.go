// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"

	"github.com/yutopp/go-flv"
	flvtag "github.com/yutopp/go-flv/tag"
	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

type FlvFile struct {
	name string

	File *os.File
	Enc  *flv.Encoder

	closeOnce sync.Once
}

func (e *FlvFile) Name() string { return e.name }

func CreateFlvFile(baseDir, filename string) (*FlvFile, error) {
	path := filepath.Join(baseDir, filename+".flv")

	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}

	enc, err := flv.NewEncoder(f, flv.FlagsAudio|flv.FlagsVideo)
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	return &FlvFile{
		name: "recording(" + path + ")",
		File: f,
		Enc:  enc,
	}, nil
}

// Close closes the recording file exactly once. A closed file is never written
// again: managedEndpoint rejects every write once it has been closed. The
// file is flushed to disk before closing so its full content is observable by
// the expiration cleaner and any later reader.
func (e *FlvFile) Close() {
	e.closeOnce.Do(func() {
		_ = e.File.Sync()
		_ = e.File.Close()
	})
}

func (e *FlvFile) WriteAudio(timestamp uint32, payload []byte) error {
	var data flvtag.AudioData
	err := flvtag.DecodeAudioData(bytes.NewReader(payload), &data)
	if err != nil {
		return err
	}

	return e.Enc.Encode(&flvtag.FlvTag{
		TagType:   flvtag.TagTypeAudio,
		Timestamp: timestamp,
		Data:      &data,
	})
}

func (e *FlvFile) WriteVideo(timestamp uint32, payload []byte) error {
	var data flvtag.VideoData
	err := flvtag.DecodeVideoData(bytes.NewReader(payload), &data)
	if err != nil {
		return err
	}

	return e.Enc.Encode(&flvtag.FlvTag{
		TagType:   flvtag.TagTypeVideo,
		Timestamp: timestamp,
		Data:      &data,
	})
}

func (e *FlvFile) WriteSetFrame(timestamp uint32, data *rtmpmsg.DataMessage) error {
	return nil
}
