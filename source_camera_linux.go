//go:build linux
// +build linux

package main

import (
	"io"
	"log"

	"github.com/thinkski/go-v4l2"
)

// newCameraSource opens the first Video4Linux2 camera and streams H.264.
func newCameraSource(h *hub, path string) (*source, error) {
	dev, err := v4l2.Open(path)
	if nil != err {
		return nil, err
	}

	// Set pixel format
	if err := dev.SetPixelFormat(
		videoWidth,
		videoHeight,
		v4l2.V4L2_PIX_FMT_H264,
	); nil != err {
		dev.Close()
		return nil, err
	}

	// Set bitrate
	if err := dev.SetBitrate(1500000); nil != err {
		dev.Close()
		return nil, err
	}

	// Ask the driver to repeat SPS/PPS at each group-of-pictures boundary, so
	// that a viewer joining mid-stream can start at the next keyframe with the
	// parameter sets it needs. Not every device supports this; if it fails the
	// stream still works using the parameter sets embedded in the moov box.
	if err := dev.SetRepeatSequenceHeader(true); nil != err {
		log.Printf("warning: cannot repeat sequence headers: %v", err)
	}

	return &source{
		hub:    h,
		reader: &cameraReader{device: dev},
		start:  dev.Start,
		cleanup: func() {
			dev.Stop()
			dev.Close()
		},
	}, nil
}

// cameraReader adapts the v4l2 zero-copy buffer channel to nalReader.
type cameraReader struct {
	device *v4l2.Device
}

func (r *cameraReader) ReadNAL() ([]byte, error) {
	b, ok := <-r.device.C
	if !ok {
		return nil, io.EOF
	}

	// Copy out of the driver buffer before handing it off, because the buffer
	// is re-enqueued as soon as it is released.
	nal := make([]byte, len(b.Data))
	copy(nal, b.Data)

	if err := b.Release(); nil != err {
		return nil, err
	}
	return nal, nil
}
