// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main

import (
	"sync"

	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

// errEndpointDeactivated is returned when a write reaches an endpoint that has
// already been deactivated by a previous write failure or closed during teardown.
// Callers treat it as a no-op rather than a new failure: such an endpoint must
// never be written to again.
var errEndpointDeactivated = newEndpointError("endpoint is already deactivated")

type endpointError struct {
	msg string
}

func newEndpointError(msg string) *endpointError { return &endpointError{msg: msg} }

func (e *endpointError) Error() string { return e.msg }

// managedEndpoint guards a concrete Endpoint so that:
//   - a write failure deactivates the endpoint atomically and every later write
//     is rejected without touching the underlying endpoint;
//   - Close is idempotent and happens exactly once even when deactivation and
//     teardown interleave concurrently;
//   - a write racing with Close can never reach an already closed file or
//     connection.
type managedEndpoint struct {
	name string
	ep   Endpoint
	log  func(a ...any)

	mu      sync.Mutex
	active  bool // true while the endpoint may accept writes
	closed  bool // true once the underlying endpoint has been closed
	lastErr error
}

func wrapEndpoint(name string, ep Endpoint, log func(a ...any)) *managedEndpoint {
	return &managedEndpoint{
		name:   name,
		ep:     ep,
		log:    log,
		active: true,
	}
}

// deactivate marks the endpoint as no longer writable. It is safe to call
// repeatedly and concurrently with Close.
func (m *managedEndpoint) deactivate(cause error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.active {
		return
	}
	m.active = false
	m.lastErr = cause
}

func (m *managedEndpoint) isActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// write runs fn against the underlying endpoint while holding the guard.
// If fn fails, the endpoint is deactivated (but not closed: teardown owns the
// lifecycle, so a failed endpoint still gets its single Close later) and the
// error is returned. Writes after deactivation or during/after close are
// rejected without touching the underlying endpoint.
func (m *managedEndpoint) write(fn func(Endpoint) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return errEndpointDeactivated
	}
	if !m.active {
		return errEndpointDeactivated
	}

	if err := fn(m.ep); err != nil {
		m.active = false
		m.lastErr = err
		return err
	}
	return nil
}

func (m *managedEndpoint) WriteAudio(timestamp uint32, payload []byte) error {
	return m.write(func(ep Endpoint) error { return ep.WriteAudio(timestamp, payload) })
}

func (m *managedEndpoint) WriteVideo(timestamp uint32, payload []byte) error {
	return m.write(func(ep Endpoint) error { return ep.WriteVideo(timestamp, payload) })
}

func (m *managedEndpoint) WriteSetFrame(timestamp uint32, data *rtmpmsg.DataMessage) error {
	return m.write(func(ep Endpoint) error { return ep.WriteSetFrame(timestamp, data) })
}

// Close deactivates and then closes the underlying endpoint exactly once.
// It is safe to call multiple times and concurrently with writes.
func (m *managedEndpoint) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.active = false
	ep := m.ep
	m.mu.Unlock()

	// Close without holding the lock: an underlying Close that blocks must not
	// stall writers, and writers are already rejected once m.closed is set.
	ep.Close()

	if m.log != nil {
		m.log("Endpoint", m.name, "closed.")
	}
}
