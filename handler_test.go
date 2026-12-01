// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

type fakeEndpoint struct {
	name string

	mu              sync.Mutex
	audioWrites     int
	videoWrites     int
	setFrameWrites  int
	closed          int
	writeAfterClose int
	failAudio       bool
	failVideo       bool
}

func (f *fakeEndpoint) Name() string { return f.name }

func (f *fakeEndpoint) WriteAudio(_ uint32, _ []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed > 0 {
		f.writeAfterClose++
		return errors.New("write on closed endpoint")
	}
	f.audioWrites++
	if f.failAudio {
		return errors.New("audio write failure")
	}
	return nil
}

func (f *fakeEndpoint) WriteVideo(_ uint32, _ []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed > 0 {
		f.writeAfterClose++
		return errors.New("write on closed endpoint")
	}
	f.videoWrites++
	if f.failVideo {
		return errors.New("video write failure")
	}
	return nil
}

func (f *fakeEndpoint) WriteSetFrame(_ uint32, _ *rtmpmsg.DataMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed > 0 {
		f.writeAfterClose++
		return errors.New("write on closed endpoint")
	}
	f.setFrameWrites++
	return nil
}

func (f *fakeEndpoint) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
}

func (f *fakeEndpoint) snapshot() (audio, video, setFrame, closed, afterClose int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.audioWrites, f.videoWrites, f.setFrameWrites, f.closed, f.writeAfterClose
}

func newTestHandler() *Handler {
	return &Handler{Time: 1}
}

// A single failing endpoint is deactivated while the healthy endpoint keeps
// receiving every frame; the failed endpoint is never written again.
func TestDispatchIsolatesSingleEndpointFailure(t *testing.T) {
	h := newTestHandler()
	bad := &fakeEndpoint{name: "bad", failAudio: true}
	good := &fakeEndpoint{name: "good"}
	h.AddEndpoint(bad)
	h.AddEndpoint(good)

	// First frame: bad fails and is deactivated, good still receives it.
	if err := h.OnAudio(0, bytes.NewReader(nil)); err != nil {
		t.Fatalf("session must continue while an endpoint remains: %v", err)
	}
	// Later frames: bad is skipped entirely, good keeps receiving.
	for i := 0; i < 4; i++ {
		if err := h.OnAudio(0, bytes.NewReader(nil)); err != nil {
			t.Fatalf("unexpected session error: %v", err)
		}
		if err := h.OnVideo(0, bytes.NewReader(nil)); err != nil {
			t.Fatalf("unexpected session error: %v", err)
		}
	}

	badA, badV, _, badClosed, badAfter := bad.snapshot()
	goodA, goodV, _, goodClosed, goodAfter := good.snapshot()

	if badA != 1 {
		t.Fatalf("failed endpoint must be written only once, got %d", badA)
	}
	if badV != 0 {
		t.Fatalf("deactivated endpoint must never receive video, got %d", badV)
	}
	if goodA != 5 || goodV != 4 {
		t.Fatalf("healthy endpoint must keep receiving frames, got audio=%d video=%d", goodA, goodV)
	}
	if badClosed != 0 || goodClosed != 0 {
		t.Fatalf("deactivation must not close endpoints before teardown")
	}
	if badAfter != 0 || goodAfter != 0 {
		t.Fatalf("no endpoint may be written after close")
	}
	if h.FatalError() != nil {
		t.Fatalf("session should not be fatal with a healthy endpoint left")
	}
}

// Once every endpoint has failed, dispatch returns an observable error instead
// of silently continuing with nowhere to send.
func TestDispatchFailsWhenAllEndpointsUnavailable(t *testing.T) {
	h := newTestHandler()
	first := &fakeEndpoint{name: "first", failVideo: true}
	second := &fakeEndpoint{name: "second", failVideo: true}
	h.AddEndpoint(first)
	h.AddEndpoint(second)

	if err := h.OnVideo(0, bytes.NewReader(nil)); err == nil {
		t.Fatal("expected observable fatal error when all endpoints fail")
	}
	if h.FatalError() == nil {
		t.Fatal("FatalError must be set once all endpoints are unavailable")
	}
}

// Teardown closes every established endpoint exactly once and afterClose hooks
// run exactly once, even across repeated/interleaved OnClose calls.
func TestTeardownClosesOnceAndHooksOnce(t *testing.T) {
	h := newTestHandler()
	a := &fakeEndpoint{name: "a"}
	b := &fakeEndpoint{name: "b"}
	h.AddEndpoint(a)
	h.AddEndpoint(b)

	var hookCalls int32
	h.HooksOnClose = append(h.HooksOnClose, func() { atomic.AddInt32(&hookCalls, 1) })
	h.HooksOnClose = append(h.HooksOnClose, func() { atomic.AddInt32(&hookCalls, 1) })

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.teardown()
			h.OnClose()
			h.Close()
		}()
	}
	wg.Wait()

	for _, ep := range []*fakeEndpoint{a, b} {
		_, _, _, closed, _ := ep.snapshot()
		if closed != 1 {
			t.Fatalf("endpoint %s must close exactly once, got %d", ep.name, closed)
		}
	}
	if got := atomic.LoadInt32(&hookCalls); got != 2 {
		t.Fatalf("afterClose hooks must run once each, got %d calls", got)
	}
}

// Writes racing with Close must never reach an already closed endpoint.
func TestConcurrentWritesAndCloseNeverHitClosedEndpoint(t *testing.T) {
	h := newTestHandler()
	ep := &fakeEndpoint{name: "race"}
	h.AddEndpoint(ep)

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = h.OnAudio(0, bytes.NewReader(nil))
			_ = h.OnVideo(0, bytes.NewReader(nil))
			_ = h.OnSetDataFrame(0, &rtmpmsg.NetStreamSetDataFrame{})
		}()
		go func() {
			defer wg.Done()
			h.teardown()
		}()
	}
	wg.Wait()

	_, _, _, closed, afterClose := ep.snapshot()
	if closed != 1 {
		t.Fatalf("endpoint must close exactly once, got %d", closed)
	}
	if afterClose != 0 {
		t.Fatalf("no write may reach a closed endpoint, got %d", afterClose)
	}
}

// Directly exercising the guard: a write after a manual Close is rejected
// without touching the underlying endpoint.
func TestManagedEndpointRejectsWritesAfterClose(t *testing.T) {
	ep := &fakeEndpoint{name: "guarded"}
	m := wrapEndpoint("guarded", ep, func(...any) {})
	m.Close()
	m.Close() // idempotent

	if err := m.WriteAudio(0, nil); !errors.Is(err, errEndpointDeactivated) {
		t.Fatalf("expected errEndpointDeactivated, got %v", err)
	}
	if err := m.WriteVideo(0, nil); !errors.Is(err, errEndpointDeactivated) {
		t.Fatalf("expected errEndpointDeactivated, got %v", err)
	}
	if err := m.WriteSetFrame(0, nil); !errors.Is(err, errEndpointDeactivated) {
		t.Fatalf("expected errEndpointDeactivated, got %v", err)
	}

	a, v, s, closed, afterClose := ep.snapshot()
	if a != 0 || v != 0 || s != 0 {
		t.Fatal("closed endpoint must never be written")
	}
	if closed != 1 {
		t.Fatalf("Close must happen once, got %d", closed)
	}
	if afterClose != 0 {
		t.Fatalf("no write may reach a closed endpoint, got %d", afterClose)
	}
}
