//go:build !linux
// +build !linux

package main

import (
	"errors"
)

var errNoCamera = errors.New("camera capture requires a Linux Video4Linux2 device")

// newCameraSource is unavailable off Linux. Use -source to replay a file.
func newCameraSource(h *hub, path string) (*source, error) {
	return nil, errNoCamera
}
