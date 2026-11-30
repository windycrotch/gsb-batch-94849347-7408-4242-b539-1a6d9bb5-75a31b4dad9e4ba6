# 🍓 BerryMSE

Simple low-latency live video streaming from a Raspberry Pi&trade; via the [Media Source Extensions API](//developer.mozilla.org/en-US/docs/Web/API/Media_Source_Extensions_API).

Note: As of March 2020, Safari on iOS devices still does not support this API (excluding iOS 13 on iPad devices, which do support the API).

## Overview

H.264 Network Abstraction Layer (NAL) units are read from `/dev/video0`, a
Video4Linux2 compatible camera interface. Each unit corresponds to one frame.
Frames are packaged into MPEG-4 ISO BMFF (ISO/IEC 14496-12) compliant
fragments and sent via a websocket to the browser client. The client appends
each received buffer to the media source for playback.

## Quickstart

This demo requires a Raspberry Pi with Camera Module (USB Video Class devices
not currently supported). As it uses the Video4Linux2 interface to access the
camera, the Broadcom v4l2 driver must be installed and the camera must be
enabled in `/boot/config.txt`.

To fetch dependencies:

    GOOS=linux go get -v ./...
    go get github.com/markbates/pkger/cmd/pkger

To build:

    make

To run, copy the appropriate `berrymse` executable to the Raspberry Pi and run:

	./berrymse -l <raspberry pi ip address>:2020

For example:

    ./berrymse -l 192.168.2.1:2020

The Raspberry Pi Zero uses the `armv6l/berrymse` executable. Other models use
the `armv7l/berrymse` executable.

The webpage will show a live video stream with approximately 200ms of latency.
The browser will buffer frames, providing a lookback window.

## Streaming behavior

Each viewer gets its own playback timeline:

* **Keyframe start.** A viewer receives no video until the first H.264 IDR
  (keyframe). Frames that depend on a keyframe the viewer has not received are
  never sent, so a newly opened page does not sit black or stall on an old
  frame.
* **Monotonic fragments.** Once video starts, each fragment's `mfhd` sequence
  number and `tfdt` decode time increase strictly. They never repeat or go
  backwards.
* **Fresh reconnects.** Reconnecting is a new playback: sequence numbers and
  keyframe state restart at the beginning. Frames from the old connection are
  never mixed into the new one.
* **Safe disconnects.** Closing a page stops writes to that viewer and releases
  the connection. Removing the same viewer twice is harmless, and one viewer
  leaving (or falling too far behind) never affects the others.

## Local verification

The full server/websocket path runs without a camera by replaying an H.264
Annex B file with `-source` (the default remains `/dev/video0`):

    go run . -source sample.264 -l localhost:2020

Tests and an in-process end-to-end check:

    make test       # unit + websocket integration tests
    make race       # same, with the race detector
    make selftest   # connects real websocket viewers and checks the guarantees above

`make selftest` is also `go run . -selftest`.

The `-l` flag and static page assets (`/`, `/demo.js`, `/demo.css`) behave as
before.

> Note: in disk mode (no generated `pkged.go`) the static assets are resolved
> through the Go module containing the current directory, as `pkger` always
> has. Run the server from the module root, or build the packaged Raspberry Pi
> binaries with `make` (which embeds the assets via `pkger`), for the page to
> load.


