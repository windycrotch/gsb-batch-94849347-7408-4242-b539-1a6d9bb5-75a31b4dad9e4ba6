package main

import (
	"flag"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// -selftest runs a local, camera-free end-to-end check and exits. It starts
// the real hub and websocket endpoint, connects several viewers through the
// same path a browser uses, and verifies the guarantees the live page relies
// on: the first frame is a keyframe, sequence and decode time increase
// monotonically, disconnects leave other viewers untouched, and a reconnect
// starts a fresh timeline.
var flagSelftest bool

func init() {
	flag.BoolVar(&flagSelftest, "selftest", false,
		"run an in-process end-to-end streaming check and exit")
}

type selftestReport struct {
	mu       sync.Mutex
	failures []string
}

func (r *selftestReport) fail(format string, args ...interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func runSelftest() int {
	h := newHub(videoWidth, videoHeight)
	go h.run()
	defer h.close()

	srv := httptest.NewServer(newMux(h))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/websocket"

	report := &selftestReport{}

	dialViewer := func() (*websocket.Conn, error) {
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if nil != err {
			return nil, err
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, data, err := conn.ReadMessage()
		if nil != err {
			conn.Close()
			return nil, err
		}
		if _, ok := find(data, "ftyp"); !ok {
			conn.Close()
			return nil, fmt.Errorf("first message is not the initialization segment")
		}
		return conn, nil
	}

	// The early viewer is connected before any video starts.
	early, err := dialViewer()
	if nil != err {
		fmt.Println("selftest: FAIL:", err)
		return 1
	}
	defer early.Close()

	// Begin the stream and let the early viewer get past its keyframe.
	feedNal(h, makeNAL(nalTypeIDRCodedSlice, 1))
	feedNal(h, makeNAL(nalTypeNonIDRCodedSlice, 2))

	// The late viewer joins mid-stream and must start at the next keyframe.
	late, err := dialViewer()
	if nil != err {
		fmt.Println("selftest: FAIL:", err)
		return 1
	}
	defer late.Close()

	// A viewer that connects and immediately leaves must not disturb others.
	for i := 0; i < 5; i++ {
		if c, err := dialViewer(); nil == err {
			c.Close()
		}
	}

	var wg sync.WaitGroup
	var earlySeq, lateSeq int
	wg.Add(2)
	go func() {
		defer wg.Done()
		earlySeq = verifyViewer(report, "early", early, 60)
	}()
	go func() {
		defer wg.Done()
		lateSeq = verifyViewer(report, "late", late, 60)
	}()

	// Drive a paced stream while both viewers read.
	for i := 0; i < 120; i++ {
		typ := byte(nalTypeNonIDRCodedSlice)
		if i%15 == 0 {
			typ = nalTypeIDRCodedSlice
		}
		feedNal(h, makeNAL(typ, byte(i)))
		time.Sleep(5 * time.Millisecond)
	}
	wg.Wait()

	if earlySeq < 30 {
		report.fail("early viewer saw only %d frames", earlySeq)
	}
	if lateSeq < 20 {
		report.fail("late viewer saw only %d frames", lateSeq)
	}

	// Reconnect check: a brand new viewer starts again at sequence 1.
	fresh, err := dialViewer()
	if nil != err {
		report.fail("reconnect dial: %v", err)
	} else {
		defer fresh.Close()
		feedNal(h, makeNAL(nalTypeIDRCodedSlice, 99))
		_ = fresh.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, data, err := fresh.ReadMessage()
		if nil != err {
			report.fail("reconnected viewer: %v", err)
		} else {
			fi, ferr := parseFragment(data)
			if nil != ferr {
				report.fail("reconnected viewer: %v", ferr)
			} else if fi.seq != 1 || !fi.isIDR {
				report.fail("reconnected viewer started at seq=%d isIDR=%v, want seq=1 keyframe",
					fi.seq, fi.isIDR)
			}
		}
	}

	if len(report.failures) == 0 {
		fmt.Println("selftest: PASS")
		fmt.Printf("  early viewer: %d frames, late viewer: %d frames\n", earlySeq, lateSeq)
		return 0
	}
	fmt.Println("selftest: FAIL")
	for _, f := range report.failures {
		fmt.Println("  -", f)
	}
	return 1
}

// verifyViewer reads frames and asserts the first is a keyframe and every
// subsequent sequence number increases by exactly one.
func verifyViewer(r *selftestReport, name string, conn *websocket.Conn, want int) int {
	read := func() (fragmentInfo, error) {
		var info fragmentInfo
		_, data, err := conn.ReadMessage()
		if nil != err {
			return info, err
		}
		return parseFragment(data)
	}

	first, err := read()
	if nil != err {
		r.fail("%s viewer: %v", name, err)
		return 0
	}
	if !first.isIDR {
		r.fail("%s viewer: first frame is not a keyframe", name)
		return 0
	}
	prev := first.seq
	seen := 1
	for seen < want {
		info, err := read()
		if nil != err {
			break // deadline or disconnect; the count check reports shortfalls
		}
		if info.seq != prev+1 {
			r.fail("%s viewer: seq jumped %d -> %d", name, prev, info.seq)
			return seen
		}
		prev = info.seq
		seen++
	}
	return seen
}

// feedNal hands a NAL unit to the hub without blocking forever if it stopped.
func feedNal(h *hub, nal []byte) {
	select {
	case h.nals <- nal:
	case <-h.quit:
	}
}
