package main

import (
	"flag"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStaticAssetsServed checks that the existing page resources are still
// reachable through the same routes the server exposes.
func TestStaticAssetsServed(t *testing.T) {
	h := newHub(videoWidth, videoHeight)
	go h.run()
	defer h.close()

	srv := httptest.NewServer(newMux(h))
	defer srv.Close()

	cases := map[string]string{
		"/":           "<!DOCTYPE html>",
		"/index.html": "BerryMSE",
		"/demo.js":    "MediaSource",
		"/demo.css":   "", // presence is enough
	}
	for path, want := range cases {
		resp, err := srv.Client().Get(srv.URL + path)
		if nil != err {
			t.Fatalf("GET %s: %v", path, err)
		}
		body := make([]byte, 4096)
		n, _ := resp.Body.Read(body)
		resp.Body.Close()

		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: status %d", path, resp.StatusCode)
		}
		if want != "" && !strings.Contains(string(body[:n]), want) {
			t.Fatalf("GET %s: body does not contain %q", path, want)
		}
	}
}

// TestListenFlagExists guards the documented -l flag.
func TestListenFlagExists(t *testing.T) {
	f := flag.Lookup("l")
	if f == nil {
		t.Fatal("-l flag is not registered")
	}
	if f.DefValue != "localhost:2020" {
		t.Fatalf("-l default = %q, want localhost:2020", f.DefValue)
	}
}
