package sdp

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

// mustParse parses data through both entry points and fails on error.
func mustParse(t *testing.T, data string) *Session {
	t.Helper()
	s, err := ParseString(data)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	r, err := NewDecoder(strings.NewReader(data)).Decode()
	if err != nil {
		t.Fatalf("reader Decode: %v", err)
	}
	if !reflect.DeepEqual(s, r) {
		t.Fatalf("string and reader decoders disagree:\n string: %+v\n reader: %+v", s, r)
	}
	return s
}

// TestRoundTripPreservesFields checks that parsing then encoding preserves
// media type, port, protocol, payload numbers, rtpmap/fmtp/rtcp-fb content and
// the session/media transmit modes.
func TestRoundTripPreservesFields(t *testing.T) {
	const data = "v=0\r\n" +
		"o=alice 2890844526 2890842807 IN IP4 192.0.2.1\r\n" +
		"s=Round Trip\r\n" +
		"c=IN IP4 192.0.2.1\r\n" +
		"t=0 0\r\n" +
		"a=recvonly\r\n" +
		"m=audio 49170 RTP/AVP 0 8 96 97\r\n" +
		"a=rtpmap:96 opus/48000/2\r\n" +
		"a=fmtp:96 minptime=10;useinbandfec=1\r\n" +
		"a=rtcp-fb:96 nack\r\n" +
		"a=rtcp-fb:96 nack pli\r\n" +
		"a=fmtp:96 stereo=1\r\n" +
		"m=video 51372 RTP/AVP 100\r\n" +
		"a=rtpmap:100 H264/90000\r\n" +
		"a=fmtp:100 profile-level-id=42c01f\r\n" +
		"a=rtcp-fb:100 ccm fir\r\n" +
		"a=sendonly\r\n"

	sess := mustParse(t, data)

	if sess.Mode != RecvOnly {
		t.Errorf("session mode: got %q, want %q", sess.Mode, RecvOnly)
	}
	if len(sess.Media) != 2 {
		t.Fatalf("media count: got %d, want 2", len(sess.Media))
	}

	audio, video := sess.Media[0], sess.Media[1]

	if audio.Type != "audio" || audio.Port != 49170 || audio.Proto != "RTP/AVP" {
		t.Errorf("audio header: %s %d %s", audio.Type, audio.Port, audio.Proto)
	}
	if audio.Mode != "" {
		t.Errorf("audio mode should be unset, got %q", audio.Mode)
	}
	wantAudioPayloads := []uint8{0, 8, 96, 97}
	if got := payloads(audio); !reflect.DeepEqual(got, wantAudioPayloads) {
		t.Errorf("audio payloads: got %v, want %v", got, wantAudioPayloads)
	}
	opus := audio.FormatByPayload(96)
	if opus == nil || opus.Name != "opus" || opus.ClockRate != 48000 || opus.Channels != 2 {
		t.Errorf("opus format: %+v", opus)
	}
	if got := strings.Join(opus.Params, "|"); got != "minptime=10;useinbandfec=1|stereo=1" {
		t.Errorf("fmtp order: %q", got)
	}
	if got := strings.Join(opus.Feedback, "|"); got != "nack|nack pli" {
		t.Errorf("rtcp-fb order: %q", got)
	}

	if video.Type != "video" || video.Port != 51372 || video.Proto != "RTP/AVP" {
		t.Errorf("video header: %s %d %s", video.Type, video.Port, video.Proto)
	}
	if video.Mode != SendOnly {
		t.Errorf("video mode: got %q, want %q", video.Mode, SendOnly)
	}
	h264 := video.FormatByPayload(100)
	if h264 == nil || h264.Name != "H264" || h264.ClockRate != 90000 {
		t.Fatalf("h264 format: %+v", h264)
	}
	if got := strings.Join(h264.Params, "|"); got != "profile-level-id=42c01f" {
		t.Errorf("h264 fmtp: %q", got)
	}
	if got := strings.Join(h264.Feedback, "|"); got != "ccm fir" {
		t.Errorf("h264 rtcp-fb: %q", got)
	}

	// Encode, re-parse, and require the model to be unchanged.
	out := sess.String()
	again := mustParse(t, out)
	if !reflect.DeepEqual(sess, again) {
		t.Fatalf("model changed after round trip\nfirst:  %+v\nsecond: %+v", sess, again)
	}
	// Encoding the re-parsed session must be byte identical.
	if out2 := again.String(); out2 != out {
		t.Fatalf("encoding not stable:\n%s\n---\n%s", out, out2)
	}
	// The encoded text must still carry every distinctive token.
	for _, want := range []string{
		"m=audio 49170 RTP/AVP 0 8 96 97\r\n",
		"m=video 51372 RTP/AVP 100\r\n",
		"a=rtpmap:96 opus/48000/2\r\n",
		"a=rtpmap:100 H264/90000\r\n",
		"a=fmtp:96 minptime=10;useinbandfec=1\r\n",
		"a=rtcp-fb:96 nack pli\r\n",
		"a=fmtp:100 profile-level-id=42c01f\r\n",
		"a=rtcp-fb:100 ccm fir\r\n",
		"a=recvonly\r\n",
		"a=sendonly\r\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("encoded output missing %q\n%s", want, out)
		}
	}
}

func payloads(m *Media) []uint8 {
	p := make([]uint8, len(m.Format))
	for i, f := range m.Format {
		p[i] = f.Payload
	}
	return p
}

// TestKnownPayloadWithoutRtpmap verifies that well-known payload types keep
// their static name and clock rate even without an explicit rtpmap attribute,
// across a parse/encode/parse cycle.
func TestKnownPayloadWithoutRtpmap(t *testing.T) {
	const data = "v=0\r\n" +
		"o=- 1 1 IN IP4 127.0.0.1\r\n" +
		"s=-\r\n" +
		"t=0 0\r\n" +
		"m=audio 1 RTP/AVP 0 8\r\n" +
		"m=video 2 RTP/AVP 34\r\n"

	sess := mustParse(t, data)
	want := []struct {
		payload   uint8
		name      string
		clockRate int
	}{
		{0, "PCMU", 8000},
		{8, "PCMA", 8000},
		{34, "H263", 90000},
	}
	got := append(append([]*Format{}, sess.Media[0].Format...), sess.Media[1].Format...)
	for i, w := range want {
		if got[i].Payload != w.payload || got[i].Name != w.name || got[i].ClockRate != w.clockRate {
			t.Errorf("format %d: got {%d %q %d}, want {%d %q %d}",
				i, got[i].Payload, got[i].Name, got[i].ClockRate,
				w.payload, w.name, w.clockRate)
		}
	}

	again := mustParse(t, sess.String())
	if !reflect.DeepEqual(sess, again) {
		t.Fatalf("known payloads lost after round trip: %+v vs %+v", sess, again)
	}
}

// TestUnknownPayloadNotDropped verifies that payload types without a static
// mapping, and payload types whose descriptor differs from the static one,
// survive encoding.
func TestUnknownPayloadNotDropped(t *testing.T) {
	const data = "v=0\r\n" +
		"o=- 1 1 IN IP4 127.0.0.1\r\n" +
		"s=-\r\n" +
		"t=0 0\r\n" +
		"m=audio 1 RTP/AVP 35 96 127 0\r\n" +
		"a=rtpmap:35 CUSTOM/1234\r\n" +
		"a=rtpmap:96 OPUS/48000/2\r\n" +
		"a=rtpmap:127 X/90000\r\n" +
		"a=rtpmap:0 PCMU/16000\r\n" // static payload with a non-static clock rate

	sess := mustParse(t, data)
	out := sess.String()
	for _, want := range []string{
		"a=rtpmap:35 CUSTOM/1234\r\n",
		"a=rtpmap:96 OPUS/48000/2\r\n",
		"a=rtpmap:127 X/90000\r\n",
		"a=rtpmap:0 PCMU/16000\r\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("encoded output dropped %q\n%s", want, out)
		}
	}

	again := mustParse(t, out)
	if !reflect.DeepEqual(sess, again) {
		t.Fatalf("unknown payloads lost after round trip: %+v vs %+v", sess, again)
	}
}

// TestStreamDecoderErrors checks that bad streaming input yields an error that
// names the offending line and never yields a partially decoded session.
func TestStreamDecoderErrors(t *testing.T) {
	const good = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"

	tests := []struct {
		name string
		data string
		line int
	}{
		{
			name: "overlong line",
			data: good + "i=" + strings.Repeat("x", maxLineSize) + "\r\n",
			line: 5,
		},
		{
			name: "illegal field",
			data: good + "z\r\n",
			line: 5,
		},
		{
			name: "unknown field letter",
			data: good + "x=foo\r\n",
			line: 5,
		},
		{
			name: "format error in media",
			data: good + "m=audio\r\n",
			line: 5,
		},
		{
			name: "format error in rtpmap",
			data: good + "m=audio 1 RTP/AVP 97\r\na=rtpmap:97\r\n",
			line: 6,
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			sess, err := NewDecoder(strings.NewReader(tc.data)).Decode()
			if err == nil {
				t.Fatalf("expected error, got session %+v", sess)
			}
			if sess != nil {
				t.Errorf("partial session returned with error: %+v", sess)
			}
			if !strings.Contains(err.Error(), "line "+itoa(tc.line)) {
				t.Errorf("error %q does not mention line %d", err, tc.line)
			}
		})
	}
}

// TestIncompleteSessionRejected checks that a session missing required fields
// is not reported as a success by either entry point.
func TestIncompleteSessionRejected(t *testing.T) {
	tests := map[string]string{
		"empty":        "",
		"only version": "v=0\r\n",
		"no timing":    "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\n",
		"truncated":    "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\n",
	}
	for name, data := range tests {
		name, data := name, data
		t.Run(name, func(t *testing.T) {
			if _, err := ParseString(data); err == nil {
				t.Fatal("ParseString accepted incomplete session")
			}
			if _, err := NewDecoder(strings.NewReader(data)).Decode(); err == nil {
				t.Fatal("stream Decode accepted incomplete session")
			}
			if _, err := Parse([]byte(data)); err == nil {
				t.Fatal("Parse accepted incomplete session")
			}
		})
	}
}

// TestStringAndStreamAgree checks that the string and stream entry points make
// the same success/failure decision for the same input.
func TestStringAndStreamAgree(t *testing.T) {
	const good = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"
	inputs := []string{
		good,
		"",
		"\n\n",
		good + "\n",
		good + "x=bad\r\n",
		good + "i=" + strings.Repeat("y", maxLineSize+1) + "\r\n",
		good + "m=audio 1 RTP/AVP 97\r\na=rtcp-fb:97\r\n",
		good + "m=audio 1 RTP/AVP 128\r\n",
		good + "m=audio 1 RTP/AVP -1\r\n",
		"v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\n",
	}
	for i, in := range inputs {
		_, e1 := ParseString(in)
		_, e2 := NewDecoder(strings.NewReader(in)).Decode()
		_, e3 := Parse([]byte(in))
		if (e1 == nil) != (e2 == nil) || (e1 == nil) != (e3 == nil) {
			t.Errorf("input %d: inconsistent verdict string=%v reader=%v bytes=%v", i, e1, e2, e3)
		}
		if e1 != nil && e2 != nil && e1.Error() != e2.Error() {
			t.Errorf("input %d: different errors string=%q reader=%q", i, e1, e2)
		}
	}
}

// TestDecoderReadsSuccessiveSessions verifies one decoder can pull several
// concatenated session descriptions from a stream.
func TestDecoderReadsSuccessiveSessions(t *testing.T) {
	data := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=first\r\nt=0 0\r\n\r\n" +
		"v=0\r\no=- 2 2 IN IP4 127.0.0.1\r\ns=second\r\nt=0 0\r\n"

	d := NewDecoder(strings.NewReader(data))
	first, err := d.Decode()
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := d.Decode()
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if first.Name != "first" || second.Name != "second" {
		t.Fatalf("got names %q and %q", first.Name, second.Name)
	}
}

// TestDecodeEncoderOutput checks that the encoder's concatenated output
// (two sessions with no blank separator) can be decoded one session at a
// time by a single decoder.
func TestDecodeEncoderOutput(t *testing.T) {
	sessions := []*Session{
		{
			Origin: &Origin{Username: "a", SessionID: 1, SessionVersion: 1},
			Name:   "first-session",
			Media:  []*Media{{Type: "audio", Port: 1, Proto: "RTP/AVP", Format: []*Format{{Payload: 0}}}},
		},
		{
			Origin: &Origin{Username: "b", SessionID: 2, SessionVersion: 2},
			Name:   "second-session",
			Media:  []*Media{{Type: "video", Port: 2, Proto: "RTP/AVP", Format: []*Format{{Payload: 96, Name: "FOO", ClockRate: 9000}}}},
		},
	}

	var buf bytes.Buffer
	e := NewEncoder(&buf)
	for _, s := range sessions {
		if err := e.Encode(s); err != nil {
			t.Fatal(err)
		}
	}

	d := NewDecoder(bytes.NewReader(buf.Bytes()))
	for i, want := range sessions {
		got, err := d.Decode()
		if err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
		if got.String() != want.String() {
			t.Fatalf("session %d mismatch:\n got: %q\nwant: %q", i, got.String(), want.String())
		}
	}
}

// TestEncoderWriteFailureDoesNotMix verifies that bytes left over from a failed
// Encode never leak into the next Encode call.
func TestEncoderWriteFailureDoesNotMix(t *testing.T) {
	first := &Session{
		Origin: &Origin{Username: "a", SessionID: 1, SessionVersion: 1},
		Name:   "first-session",
		Media:  []*Media{{Type: "audio", Port: 1, Proto: "RTP/AVP", Format: []*Format{{Payload: 0}}}},
	}
	second := &Session{
		Origin: &Origin{Username: "b", SessionID: 2, SessionVersion: 2},
		Name:   "second-session",
		Media:  []*Media{{Type: "video", Port: 2, Proto: "RTP/AVP", Format: []*Format{{Payload: 96, Name: "FOO", ClockRate: 9000}}}},
	}

	w := &partialWriter{limit: 12}
	e := NewEncoder(w)
	if err := e.Encode(first); err == nil {
		t.Fatal("expected the first Encode to fail")
	}
	if got := e.Bytes(); len(got) != 0 {
		t.Fatalf("encoder retained bytes after failure: %q", got)
	}

	w.received = nil
	if err := e.Encode(second); err != nil {
		t.Fatalf("second Encode: %v", err)
	}
	if got := string(w.received); got != second.String() {
		t.Fatalf("second write contains stale data:\n got: %q\nwant: %q", got, second.String())
	}
	if strings.Contains(string(w.received), "first-session") {
		t.Fatalf("first session leaked into second write: %q", w.received)
	}
}

// partialWriter fails the first Write after accepting limit bytes, then
// swallows everything afterwards.
type partialWriter struct {
	limit    int
	failed   bool
	received []byte
}

func (w *partialWriter) Write(p []byte) (int, error) {
	if w.failed {
		w.received = append(w.received, p...)
		return len(p), nil
	}
	w.failed = true
	n := w.limit
	if n > len(p) {
		n = len(p)
	}
	w.received = append(w.received, p[:n]...)
	return n, errors.New("write failed")
}

// shortWriter always performs a short write without an error.
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) / 2, nil }

func TestEncoderShortWrite(t *testing.T) {
	sess := &Session{Origin: &Origin{Username: "a", SessionID: 1, SessionVersion: 1}, Name: "x"}
	e := NewEncoder(shortWriter{})
	if err := e.Encode(sess); err != io.ErrShortWrite {
		t.Fatalf("got %v, want %v", err, io.ErrShortWrite)
	}
	if len(e.Bytes()) != 0 {
		t.Fatalf("encoder retained bytes after short write: %q", e.Bytes())
	}
}

// TestEncoderReuseOutputsOnlyLatest verifies that reusing an encoder for two
// different sessions yields output that contains only the second session.
func TestEncoderReuseOutputsOnlyLatest(t *testing.T) {
	first := &Session{
		Origin: &Origin{Username: "a", SessionID: 1, SessionVersion: 1},
		Name:   "first-session",
		Media:  []*Media{{Type: "audio", Port: 1, Proto: "RTP/AVP", Format: []*Format{{Payload: 0}}}},
	}
	second := &Session{
		Origin: &Origin{Username: "b", SessionID: 2, SessionVersion: 2},
		Name:   "second-session",
		Media:  []*Media{{Type: "video", Port: 2, Proto: "RTP/AVP", Format: []*Format{{Payload: 96, Name: "FOO", ClockRate: 9000}}}},
	}

	var buf bytes.Buffer
	e := NewEncoder(&buf)
	if err := e.Encode(first); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := e.Encode(second); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != second.String() {
		t.Fatalf("second output:\n got: %q\nwant: %q", got, second.String())
	}
	if strings.Contains(buf.String(), "first-session") || strings.Contains(buf.String(), "o=a 1 1") {
		t.Fatalf("first session mixed into second output: %q", buf.String())
	}

	// An encoder without a writer must also fully replace its buffer.
	e2 := NewEncoder(nil)
	if err := e2.Encode(first); err != nil {
		t.Fatal(err)
	}
	firstOut := string(e2.Bytes())
	if err := e2.Encode(second); err != nil {
		t.Fatal(err)
	}
	if got := string(e2.Bytes()); got != second.String() {
		t.Fatalf("buffer reuse:\n got: %q\nwant: %q", got, second.String())
	}
	if firstOut == string(e2.Bytes()) {
		t.Fatal("buffer did not change between encodes")
	}
}

// TestLineLengthBoundary checks that the string and stream entry points agree
// on exactly which line lengths are accepted.
func TestLineLengthBoundary(t *testing.T) {
	const base = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"
	for _, n := range []int{maxLineSize - 2, maxLineSize - 1, maxLineSize, maxLineSize + 1, maxLineSize + 2} {
		data := base + "i=" + strings.Repeat("a", n-2) + "\r\n"
		_, e1 := ParseString(data)
		_, e2 := NewDecoder(strings.NewReader(data)).Decode()
		if (e1 == nil) != (e2 == nil) {
			t.Errorf("line length %d: string=%v reader=%v", n, e1, e2)
		}
	}
}

// itoa avoids importing strconv just for tests.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
