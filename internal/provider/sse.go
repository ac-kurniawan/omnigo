package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"
)

// sseDoneSentinel ends an OpenAI-shaped stream. ReadSSE consumes it instead of
// handing it to the caller's decoder.
const sseDoneSentinel = "[DONE]"

// MaxSSELine is the longest SSE line a scan accepts. A reasoning delta arrives
// as one line and a long one runs past a few megabytes; a smaller bound ends the
// stream with "token too long" wherever that delta happened to be.
const MaxSSELine = 50 * 1024 * 1024

// ReadSSE walks an SSE feed and hands each complete event to consume with its
// event type (empty when the feed names none) and its data payload. A comment
// line is skipped, multiple data lines join with a newline, and the [DONE]
// sentinel is consumed here rather than passed on. label names the provider in
// a read error.
//
// A translator that re-frames an upstream stream uses this so framing behaves
// the same on every wire.
//
// The data slice handed to consume aliases a reused buffer: consume must
// finish with it (decode/copy) before returning and must not retain it.
var sseLineBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 64*1024)
		return &buf
	},
}

var sseDoneBytes = []byte(sseDoneSentinel)

var (
	sseDataPrefix = []byte("data:")
	sseDone       = []byte("[DONE]")
)

// finishReasonKey is the exact bytes of the finish_reason field name, so the
// completeness scan can skip the JSON decode of every content chunk.
var finishReasonKey = []byte(`"finish_reason"`)

// sseCompletionSignal is the chunk shape the completeness scan needs. Only
// choices are decoded; everything else (usage, id, model) is ignored, so a
// provider's extra fields never affect the check.
type sseCompletionSignal struct {
	Choices []struct {
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
}

func ReadSSE(ctx context.Context, reader io.Reader, label string, consume func(eventType string, data []byte) error) error {
	bufp := sseLineBufferPool.Get().(*[]byte)
	defer func() {
		// Pooled buffers outlive the stream; drop scanned upstream text.
		clear((*bufp)[:cap(*bufp)])
		sseLineBufferPool.Put(bufp)
	}()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer((*bufp)[:0], MaxSSELine)
	var eventType string
	var data []byte
	flush := func() error {
		// A whitespace-only data field is a keepalive, not a payload: upstreams
		// send bare "data:" lines to hold the connection open, and handing that
		// to a decoder would fail the whole stream as malformed.
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, sseDoneBytes) {
			data = data[:0]
			eventType = ""
			return nil
		}
		// Payload bytes reach the decoder untouched (only the blank/[DONE]
		// checks use the trimmed view). Capture before resetting the
		// accumulator; consume decodes synchronously per its contract.
		payload := data
		typeName := eventType
		data = data[:0]
		eventType = ""
		return consume(typeName, payload)
	}
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		switch string(field) {
		case "event":
			eventType = string(bytes.TrimSpace(value))
		case "data":
			if len(data) > 0 {
				data = append(data, '\n')
			}
			// The protocol removes exactly one space after the colon; the rest
			// of the line is payload and reaches the decoder untouched.
			data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%s: read SSE stream: %w", label, err)
	}
	return flush()
}

// WriteSSEChunk writes one JSON chunk as an SSE data frame.
func WriteSSEChunk(w io.Writer, chunk map[string]any) error {
	data, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", data)
	return err
}

// First returns the first non-nil value, or nil when every value is nil.
func First(values ...any) any {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

// FirstPresent returns the first present, non-nil field named by keys.
func FirstPresent(object map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if value, ok := object[key]; ok && value != nil {
			return value, true
		}
	}
	return nil, false
}

// NumberAsInt reads a JSON number as an int. Every caller reads a count or an
// index, so a negative value and any non-numeric type report false.
func NumberAsInt(value any) (int, bool) {
	switch number := value.(type) {
	case float64:
		if number < 0 {
			return 0, false
		}
		return int(number), true
	case json.Number:
		parsed, err := number.Int64()
		if err != nil || parsed < 0 {
			return 0, false
		}
		return int(parsed), true
	case int:
		return number, number >= 0
	case int64:
		return int(number), number >= 0
	default:
		return 0, false
	}
}

// RandomID returns 12 random bytes as hex, for a synthesized id. A failing
// entropy source falls back to the clock rather than an empty id.
func RandomID() string {
	value := make([]byte, 12)
	if _, err := rand.Read(value); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return hex.EncodeToString(value)
}

// CompletionSignal reports whether one SSE line ends a Chat Completions
// stream: either a [DONE] sentinel or a chunk whose choices carry a non-empty
// finish_reason. Only data lines count; comments and other fields never
// complete a stream. The JSON decode runs only on lines that contain the
// field, so content chunks (which carry a null finish_reason) are not decoded.
func CompletionSignal(line []byte) bool {
	payload, ok := bytes.CutPrefix(line, sseDataPrefix)
	if !ok {
		return false
	}
	payload = bytes.TrimSpace(payload)
	if bytes.Equal(payload, sseDoneBytes) {
		return true
	}
	if !bytes.Contains(payload, finishReasonKey) {
		return false
	}
	var chunk sseCompletionSignal
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return false
	}
	for _, c := range chunk.Choices {
		if c.FinishReason != nil && *c.FinishReason != "" {
			return true
		}
	}
	return false
}
