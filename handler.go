// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sync"
	"time"

	"github.com/yutopp/go-rtmp"
	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

type Handler struct {
	rtmp.DefaultHandler

	ConnMsg *rtmpmsg.NetConnectionConnect
	PubMsg  *rtmpmsg.NetStreamPublish
	Url     *url.URL

	Time int64

	Endpoints []*managedEndpoint

	HandleFunc func(h *Handler) error

	HooksOnClose []func()

	teardownOnce sync.Once

	// fatalErr is set when the session has to end with an observable error
	// (currently: every endpoint became unavailable).
	fatalMu  sync.Mutex
	fatalErr error
}

func (h *Handler) Logln(a ...interface{}) {
	fmt.Println(append([]any{h.Time}, a...)...)
}

// AddEndpoint wraps and registers a fully established endpoint. Endpoints are
// added one by one as they are established; an endpoint that fails to establish
// is never added, so it cannot slow down or break the remaining ones.
func (h *Handler) AddEndpoint(ep Endpoint) {
	name := endpointName(ep, len(h.Endpoints))
	h.Logln("Endpoint", name, "established.")
	h.Endpoints = append(h.Endpoints, wrapEndpoint(name, ep, h.Logln))
}

func endpointName(ep Endpoint, idx int) string {
	if n, ok := ep.(interface{ Name() string }); ok && n.Name() != "" {
		return n.Name()
	}
	return fmt.Sprint(idx)
}

// failEndpoint deactivates a single endpoint after a write failure so that it
// can never be written again, while every other endpoint keeps receiving the
// stream. When no endpoint remains active the session is marked for shutdown
// with an observable error instead of continuing silently with nowhere to send.
func (h *Handler) failEndpoint(ep *managedEndpoint, cause error) {
	ep.deactivate(cause)
	h.Logln("Endpoint", ep.name, "deactivated after write failure:", cause)

	if h.activeEndpointCount() == 0 {
		h.setFatal(fmt.Errorf("all endpoints unavailable; last failure of %q: %w", ep.name, cause))
		h.Logln("All endpoints unavailable - session will terminate.")
	}
}

func (h *Handler) activeEndpointCount() int {
	n := 0
	for _, ep := range h.Endpoints {
		if ep.isActive() {
			n++
		}
	}
	return n
}

func (h *Handler) setFatal(err error) {
	h.fatalMu.Lock()
	defer h.fatalMu.Unlock()
	if h.fatalErr == nil {
		h.fatalErr = err
	}
}

// FatalError returns the session-terminating error once every endpoint has
// failed, or nil while the session can still continue.
func (h *Handler) FatalError() error {
	h.fatalMu.Lock()
	defer h.fatalMu.Unlock()
	return h.fatalErr
}

// dispatch writes one media/metadata frame to every active endpoint. A failure
// on one endpoint only deactivates that endpoint; others still receive the
// frame. If the write leaves no active endpoint, the fatal error is returned so
// the RTMP connection shuts down observably.
func (h *Handler) dispatch(write func(ep Endpoint) error) error {
	for _, ep := range h.Endpoints {
		err := ep.write(write)
		if err == nil {
			continue
		}
		if errors.Is(err, errEndpointDeactivated) {
			// Already deactivated by an earlier failure or by teardown; it must
			// simply never be written again.
			continue
		}
		h.failEndpoint(ep, err)
	}

	return h.FatalError()
}

func (h *Handler) OnConnect(timestamp uint32, cmd *rtmpmsg.NetConnectionConnect) (err error) {
	h.ConnMsg = cmd
	h.Url, err = url.Parse(cmd.Command.TCURL)
	if err != nil {
		return err
	}

	return nil
}

func (h *Handler) OnPublish(_ *rtmp.StreamContext, _ uint32, cmd *rtmpmsg.NetStreamPublish) error {
	h.PubMsg = cmd
	h.Time = time.Now().UnixMicro()

	if err := h.HandleFunc(h); err != nil {
		h.Logln(err)
		return err
	}

	return nil
}

func (h *Handler) OnAudio(timestamp uint32, payload io.Reader) error {
	p, err := io.ReadAll(payload)
	if err != nil {
		return err
	}

	return h.dispatch(func(ep Endpoint) error { return ep.WriteAudio(timestamp, p) })
}

func (h *Handler) OnVideo(timestamp uint32, payload io.Reader) error {
	p, err := io.ReadAll(payload)
	if err != nil {
		return err
	}

	return h.dispatch(func(ep Endpoint) error { return ep.WriteVideo(timestamp, p) })
}

func (h *Handler) OnSetDataFrame(timestamp uint32, data *rtmpmsg.NetStreamSetDataFrame) error {
	msg := &rtmpmsg.DataMessage{
		Name:     "@setDataFrame",
		Encoding: rtmpmsg.EncodingTypeAMF0,
		Body:     bytes.NewReader(data.Payload),
	}
	return h.dispatch(func(ep Endpoint) error { return ep.WriteSetFrame(timestamp, msg) })
}

// teardown closes every established endpoint exactly once and runs the
// afterClose hooks exactly once. It is safe to invoke repeatedly and from
// interleaving goroutines (e.g. a write failure racing the client disconnect).
func (h *Handler) teardown() {
	h.teardownOnce.Do(func() {
		for _, ep := range h.Endpoints {
			ep.Close()
		}
		h.Logln("Closed.")
		for _, hook := range h.HooksOnClose {
			hook()
		}
	})
}

// Close keeps the exported API used by earlier code paths; all real work is
// idempotent inside teardown.
func (h *Handler) Close() {
	h.teardown()
}

func (h *Handler) OnClose() {
	h.teardown()
}
