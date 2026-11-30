all: armv6l armv7l

armv6l: pkged.go
	mkdir -p armv6l
	GOARCH=arm GOARM=6 GOOS=linux go build -v -o armv6l/berrymse -ldflags="-w -s"

armv7l: pkged.go
	mkdir -p armv7l
	GOARCH=arm GOARM=7 GOOS=linux go build -v -o armv7l/berrymse -ldflags="-w -s"

pkged.go: web/**
	pkger

# Local verification. Does not require a camera or a Raspberry Pi.
test:
	go test ./...

race:
	go test -race ./...

# In-process end-to-end check: connects real websocket viewers and asserts
# keyframe start, monotonic sequence/decode time, isolation of disconnects
# and a fresh timeline on reconnect.
selftest:
	go run . -selftest

# Run locally replaying an H.264 Annex B file instead of /dev/video0.
# Usage: make run FILE=sample.264
run:
	go run . -source "$(FILE)"

clean:
	rm -rf armv6l armv7l pkged.go

.PHONY: all armv6l armv7l test race selftest run
.PHONY: clean
