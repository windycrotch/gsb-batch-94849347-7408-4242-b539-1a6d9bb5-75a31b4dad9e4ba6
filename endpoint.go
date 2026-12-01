// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main

import (
	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

// Endpoint is a sink for one copy of the inbound stream: either a remote RTMP
// server or a local recording file.
//
// Implementations are always wrapped in a managedEndpoint, which guarantees:
//   - after a write failure the endpoint is deactivated and never written again;
//   - Close is invoked exactly once even when failure handling races teardown;
//   - writes cannot reach an already closed connection or file.
type Endpoint interface {
	WriteAudio(timestamp uint32, payload []byte) error
	WriteVideo(timestamp uint32, payload []byte) error
	WriteSetFrame(timestamp uint32, data *rtmpmsg.DataMessage) error
	Close()
}
