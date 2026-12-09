// This file sends the output of a sandbox daemon to the log of the service.

package sandlock

import (
	"bytes"
	"log/slog"
)

// maxLogLineBytes cuts a daemon log line. The daemon is in the sandbox, so a
// sandbox controls what it prints.
const maxLogLineBytes = 4 << 10 // 4 KiB

// logWriter logs each line it gets with the ID of the sandbox.
type logWriter struct {
	sandboxID string
	// pending is a line that has no line end yet.
	pending []byte
}

func (w *logWriter) Write(data []byte) (int, error) {
	written := len(data)
	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n')
		if end < 0 {
			w.pending = appendCapped(w.pending, data)
			break
		}
		w.pending = appendCapped(w.pending, data[:end])
		if len(w.pending) > 0 {
			slog.Debug("sandbox daemon", "sandbox_id", w.sandboxID, "line", string(w.pending))
		}
		w.pending = w.pending[:0]
		data = data[end+1:]
	}
	return written, nil
}

func appendCapped(line, data []byte) []byte {
	if room := maxLogLineBytes - len(line); len(data) > room {
		data = data[:max(room, 0)]
	}
	return append(line, data...)
}
