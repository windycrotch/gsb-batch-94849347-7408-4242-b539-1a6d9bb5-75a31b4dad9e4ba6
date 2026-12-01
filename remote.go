// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main

import (
	"bytes"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/yutopp/go-rtmp"
	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

// remoteWriteTimeout bounds every write to a remote server. go-rtmp v0.0.7
// writes through an internal scheduler channel with context.Background(); when
// the peer has gone away the scheduler loop exits and a further write blocks on
// that channel forever instead of returning an error. Without a bound the
// single inbound message loop would hang, no endpoint could ever be deactivated
// and teardown would stall. The timeout turns a dead peer into an ordinary
// write error that the managedEndpoint can isolate.
const remoteWriteTimeout = 5 * time.Second

type Remote struct {
	name string

	Client *rtmp.ClientConn
	Stream *rtmp.Stream

	closeOnce sync.Once
}

func (e *Remote) Name() string { return e.name }

func DialRemote(h *Handler, host, path, key string) (*Remote, error) {

	up := h.ConnMsg.Command
	connMsg := rtmpmsg.NetConnectionConnectCommand{
		App:            path,
		Type:           up.Type,
		FlashVer:       up.FlashVer,
		TCURL:          "rtmp://" + host + "/" + path,
		Fpad:           up.Fpad,
		Capabilities:   up.Capabilities,
		AudioCodecs:    up.AudioCodecs,
		VideoCodecs:    up.VideoCodecs,
		VideoFunction:  up.VideoFunction,
		ObjectEncoding: up.ObjectEncoding,
	}

	u, err := url.Parse("rtmp://" + host)
	if err != nil {
		return nil, err
	}
	if u.Port() == "" {
		host += ":1935"
	}

	client, err := rtmp.Dial("rtmp", host, &rtmp.ConnConfig{})
	if err != nil {
		return nil, err
	}
	// From here on every error path must release the dialed connection,
	// otherwise a rejected remote leaks a TCP connection and its reader
	// goroutine.
	cleanup := true
	defer func() {
		if cleanup {
			_ = client.Close()
		}
	}()

	err = client.Connect(&rtmpmsg.NetConnectionConnect{
		Command: connMsg,
	})
	if err != nil {
		return nil, err
	}

	stream, err := client.CreateStream(&rtmpmsg.NetConnectionCreateStream{}, 128)
	if err != nil {
		return nil, err
	}

	err = stream.Publish(&rtmpmsg.NetStreamPublish{
		CommandObject:  nil,
		PublishingName: key,
		PublishingType: h.PubMsg.PublishingType,
	})
	if err != nil {
		return nil, err
	}

	cleanup = false
	return &Remote{
		name:   "remote(" + host + "/" + path + ")",
		Client: client,
		Stream: stream,
	}, nil
}

// Close releases the remote connection exactly once. go-rtmp's own Conn.Close
// is idempotent, but the once guard makes the guarantee explicit for callers
// that may race deactivation against teardown.
func (e *Remote) Close() {
	e.closeOnce.Do(func() {
		if e.Stream != nil {
			_ = e.Stream.Close()
		}
		if e.Client != nil {
			_ = e.Client.Close()
		}
	})
}

func (e *Remote) writeWithTimeout(chunkStreamID int, timestamp uint32, msg rtmpmsg.Message) error {
	// The client's own read loop observes the peer going away and records the
	// cause. Check it first so a dead remote is isolated immediately instead of
	// only after go-rtmp's internal 64-entry write queue fills up.
	if err := e.Client.LastError(); err != nil {
		return fmt.Errorf("remote connection lost: %w", err)
	}

	type result struct{ err error }
	done := make(chan result, 1)

	go func() {
		err := e.Stream.Write(chunkStreamID, timestamp, msg)
		done <- result{err: err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			return r.err
		}
		// The scheduler accepts writes into a buffer even after its loop has
		// exited, so a nil result does not prove the peer is alive. Re-check.
		if err := e.Client.LastError(); err != nil {
			return fmt.Errorf("remote connection lost: %w", err)
		}
		return nil
	case <-time.After(remoteWriteTimeout):
		// The writer goroutine may stay stuck inside go-rtmp's scheduler; the
		// managedEndpoint guarantees it is never written again, and Close
		// tears the underlying connection down. Returning here keeps the
		// inbound message loop (and the other endpoints) alive.
		return fmt.Errorf("remote write timed out after %s (peer likely gone)", remoteWriteTimeout)
	}
}

func (e *Remote) WriteAudio(timestamp uint32, payload []byte) error {
	return e.writeWithTimeout(5, timestamp, &rtmpmsg.AudioMessage{
		Payload: bytes.NewReader(payload),
	})
}

func (e *Remote) WriteVideo(timestamp uint32, payload []byte) error {
	return e.writeWithTimeout(6, timestamp, &rtmpmsg.VideoMessage{
		Payload: bytes.NewReader(payload),
	})
}

func (e *Remote) WriteSetFrame(timestamp uint32, data *rtmpmsg.DataMessage) error {
	return e.writeWithTimeout(8, timestamp, data)
}
