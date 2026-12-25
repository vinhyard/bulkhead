package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// reply is what came back for one request.
type reply struct {
	raw   []byte
	usage Usage
	// whole is true if the model reported the final usage. Without it nobody
	// knows how long the reply got, so it is charged at its longest.
	whole bool
	added time.Duration // from the first byte's arrival to its passing on
	err   error         // the connection to the model broke
}

// relay passes a reply on piece by piece as it arrives, and reads the usage on
// its way. It reads to the end even if the guest is gone, because the model
// bills the reply either way. hide removes the API key, which only a fault on the
// model's side could put there: the model itself never sees it.
func relay(w http.ResponseWriter, from *http.Response, stream bool, patience time.Duration, hide func([]byte) []byte) reply {
	var r reply
	guest := http.NewResponseController(w)
	lines := bufio.NewReaderSize(from.Body, 1<<16)
	gone := false
	for first := true; ; first = false {
		line, err := lines.ReadBytes('\n')
		arrived := time.Now()
		r.raw = append(r.raw, line...)
		if stream && from.StatusCode == http.StatusOK {
			r.read(line)
		}
		if !gone && len(line) > 0 {
			guest.SetWriteDeadline(time.Now().Add(patience))
			_, werr := w.Write(hide(line))
			// An empty line ends an event. Waiting for more would stall the guest.
			if werr == nil && (len(bytes.TrimSpace(line)) == 0 || err != nil) {
				werr = guest.Flush()
			}
			gone = werr != nil
		}
		if first {
			r.added = time.Since(arrived)
		}
		if err != nil {
			if err != io.EOF {
				r.err = err
			}
			break
		}
	}
	guest.SetWriteDeadline(time.Now().Add(patience)) // for the end of the reply
	if !stream && from.StatusCode == http.StatusOK {
		var message struct{ Usage *Usage }
		if json.Unmarshal(r.raw, &message) == nil && message.Usage != nil {
			r.usage, r.whole = *message.Usage, true
		}
	}
	return r
}

// read takes the usage from one line of an event stream. The first event has
// the size of the prompt, and the last ones the size of the reply.
func (r *reply) read(line []byte) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok || !bytes.Contains(data, []byte(`"usage"`)) {
		return
	}
	var event struct {
		Type    string
		Message struct{ Usage json.RawMessage }
		Usage   json.RawMessage
	}
	if json.Unmarshal(data, &event) != nil {
		return
	}
	// Each is read over the one before, so what an event leaves out stays.
	switch event.Type {
	case "message_start":
		if len(event.Message.Usage) > 0 {
			json.Unmarshal(event.Message.Usage, &r.usage)
		}
	case "message_delta":
		if len(event.Usage) > 0 && json.Unmarshal(event.Usage, &r.usage) == nil {
			r.whole = true
		}
	}
}

// spelled is the text of a streamed reply put back together. A secret that the
// model repeats arrives in pieces, which no search of the raw reply can find.
func spelled(raw []byte) string {
	var all strings.Builder
	for line := range bytes.Lines(raw) {
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		var event struct {
			Delta struct {
				Text     string
				Thinking string
				Input    string `json:"partial_json"`
			}
		}
		if json.Unmarshal(data, &event) == nil {
			all.WriteString(event.Delta.Text + event.Delta.Thinking + event.Delta.Input)
		}
	}
	return all.String()
}
