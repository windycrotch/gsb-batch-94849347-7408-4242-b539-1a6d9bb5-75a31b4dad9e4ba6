window.onload = function() {

  let videoElement = document.querySelector('video');

  // Check that browser supports Media Source Extensions API
  if (!window.MediaSource) {
    console.log("Media Source Extensions API is NOT supported");
    return;
  }

  // The six hexadecimal digit suffix after avc1 is the H.264 profile, flags,
  // and level (respectively, one byte each). See ITU-T H.264 specification.
  const MIME = 'video/mp4; codecs="avc1.640028"';

  // Keep this much video buffered. Anything older is removed so the buffer
  // cannot grow without bound and drift away from the live edge.
  const KEEP_BEHIND = 2.0;   // seconds
  const LIVE_EDGE = 0.2;     // seconds behind the newest buffered frame

  let retries = 0;

  function socketURL() {
    return "ws://" + location.hostname +
      (location.port ? ":" + location.port : "") + "/websocket";
  }

  function connect() {
    let mediaSource = new MediaSource();
    videoElement.loop = false;
    videoElement.src = URL.createObjectURL(mediaSource);
    mediaSource.addEventListener('sourceopen', function(e) {
      start(e.target);
    }, { once: true });
  }

  function start(mediaSource) {
    URL.revokeObjectURL(videoElement.src);

    let sourceBuffer = mediaSource.addSourceBuffer(MIME);

    // Appends must be serialized: appendBuffer throws if called while the
    // previous append is still in progress, which would silently drop a
    // fragment and freeze the picture. Fragments are queued in arrival order.
    let pending = [];
    let stopped = false;

    function appendNext() {
      if (stopped || sourceBuffer.updating || pending.length === 0) {
        return;
      }
      try {
        sourceBuffer.appendBuffer(pending.shift());
      } catch (err) {
        if (err.name === "QuotaExceededError") {
          // Buffer is full. Drop the oldest data and retry shortly.
          trim(true);
          window.setTimeout(appendNext, 100);
        } else {
          console.log("appendBuffer failed:", err);
        }
      }
    }

    function trim(aggressive) {
      let buffered = videoElement.buffered;
      if (buffered.length === 0 || sourceBuffer.updating) {
        return;
      }
      let start = buffered.start(0);
      let keep = aggressive ? 0 : KEEP_BEHIND;
      let cutoff = videoElement.currentTime - keep;
      if (cutoff > start) {
        try { sourceBuffer.remove(start, cutoff); } catch (err) { /* ignore */ }
      }
    }

    sourceBuffer.addEventListener('updateend', function() {
      if (mediaSource.readyState !== "open") {
        return;
      }
      // Stay near the live edge.
      let buffered = videoElement.buffered;
      if (buffered.length > 0) {
        let live = buffered.end(buffered.length - 1);
        if (videoElement.paused ||
            live - videoElement.currentTime > KEEP_BEHIND) {
          videoElement.currentTime = live - LIVE_EDGE;
        }
        if (videoElement.paused) {
          videoElement.play();
        }
      }
      trim(false);
      appendNext();
    });

    let ws = new WebSocket(socketURL());
    ws.binaryType = "arraybuffer";

    // The server delivers an initialization segment first, then media only
    // from a keyframe, so the first append always starts a decodable stream.
    ws.onmessage = function(event) {
      pending.push(event.data);
      appendNext();
    };

    ws.onopen = function() {
      retries = 0;
    };

    // The server drops a viewer that falls too far behind. Reconnect from
    // scratch rather than freezing on an old frame.
    ws.onclose = function() {
      stopped = true;
      if (mediaSource.readyState === "open") {
        try { mediaSource.endOfStream(); } catch (err) { /* ignore */ }
      }
      let delay = Math.min(1000 * Math.pow(2, retries), 10000);
      retries += 1;
      window.setTimeout(connect, delay);
    };
  }

  // A paused player re-seeks to the live edge instead of stalling.
  videoElement.onpause = function() {
    let buffered = videoElement.buffered;
    if (buffered.length > 0) {
      videoElement.currentTime = buffered.end(buffered.length - 1) - LIVE_EDGE;
      videoElement.play();
    }
  };

  connect();
};
