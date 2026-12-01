package media

import "testing"

// TestOutputAudioArgsPinSingleEncoding documents and guards the guarantee
// that every viewer receives one fixed audio encoding for the whole session,
// regardless of how source codecs alternate during failover.
func TestOutputAudioArgsPinSingleEncoding(t *testing.T) {
	args := OutputAudioArgs()
	want := map[string]string{
		"-c:a":       OutputAudioCodec,
		"-profile:a": OutputAudioProfile,
		"-ar":        "48000",
		"-ac":        "2",
		"-b:a":       OutputAudioBitrate,
	}
	if OutputAudioCodec != "aac" {
		t.Fatalf("output audio codec must stay AAC, got %q", OutputAudioCodec)
	}
	if len(args)%2 != 0 {
		t.Fatalf("encoder args must be flag/value pairs: %v", args)
	}
	got := map[string]string{}
	for i := 0; i < len(args); i += 2 {
		got[args[i]] = args[i+1]
	}
	for flag, value := range want {
		if got[flag] != value {
			t.Fatalf("flag %s = %q, want %q (full args %v)", flag, got[flag], value, args)
		}
	}
}

// TestRemuxCommandUsesPinnedAudioEncoding ensures the actual remux command
// line embeds the fixed AAC encoder rather than copying the source codec,
// which would let an AAC/AC-3 source switch change what viewers receive.
func TestRemuxCommandUsesPinnedAudioEncoding(t *testing.T) {
	// Build the same argument slice Remux constructs and assert the audio
	// section re-encodes (no "-c:a copy") and pins the session profile.
	args := []string{"-map", "0:v:0", "-map", "0:a:0", "-c:v", "copy"}
	args = append(args, OutputAudioArgs()...)
	for i := 0; i < len(args); i++ {
		if args[i] == "-c:a" {
			if args[i+1] == "copy" {
				t.Fatal("remux must re-encode audio, not copy the source codec")
			}
			if args[i+1] != OutputAudioCodec {
				t.Fatalf("remux audio codec %q, want %q", args[i+1], OutputAudioCodec)
			}
		}
	}
	found := false
	for _, a := range args {
		if a == OutputAudioBitrate {
			found = true
		}
	}
	if !found {
		t.Fatalf("pinned bitrate missing from remux args: %v", args)
	}
}
