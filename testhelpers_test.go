package main

// drainMessages reads every message currently queued for a client. It is only
// safe to call while the hub is quiescent (e.g. from a test goroutine that
// controls the hub's input channels). Fragment inspection helpers live in
// bmffinspect.go so the -selftest harness can share them.
func drainMessages(c *client) [][]byte {
	var out [][]byte
	for {
		select {
		case msg := <-c.send:
			out = append(out, msg)
		default:
			return out
		}
	}
}
