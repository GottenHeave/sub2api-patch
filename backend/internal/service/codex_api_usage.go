package service

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"io"
	"math"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const codexAPIObservationLimit = 8 << 20

// CodexAPIUsageObserver observes a copy of response bytes without changing relay
// behavior. Observation limits affect accounting availability, never delivery.
type CodexAPIUsageObserver struct {
	stream     bool
	encoding   string
	buffer     []byte
	data       []byte
	event      string
	discard    bool
	result     *OpenAIForwardResult
	finished   bool
	resourceID string
	onResource func(string)

	errorEvent  []byte
	failedEvent []byte

	startedAt    time.Time
	ttftMode     string
	firstTokenMs *int
}

func (s *OpenAIGatewayService) NewCodexAPIUsageObserver(ctx context.Context, contentType, contentEncoding string, start time.Time) *CodexAPIUsageObserver {
	observer := NewCodexAPIUsageObserver(contentType, contentEncoding)
	observer.startedAt = start
	observer.ttftMode = s.openAITTFTMode(ctx)
	return observer
}

func NewCodexAPIUsageObserver(contentType, contentEncoding string) *CodexAPIUsageObserver {
	return &CodexAPIUsageObserver{
		stream:   strings.EqualFold(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]), "text/event-stream"),
		encoding: strings.ToLower(strings.TrimSpace(contentEncoding)),
	}
}

func (o *CodexAPIUsageObserver) Write(p []byte) (int, error) {
	n := len(p)
	if o.finished {
		return n, nil
	}
	if !o.stream || o.encoding != "" && o.encoding != "identity" {
		if !o.discard && len(p) <= codexAPIObservationLimit-len(o.buffer) {
			o.buffer = append(o.buffer, p...)
		} else {
			o.discard, o.buffer = true, nil
		}
		return n, nil
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			i = len(p)
		}
		if len(p[:i]) <= codexAPIObservationLimit-len(o.buffer)-len(o.data) && !o.discard {
			o.buffer = append(o.buffer, p[:i]...)
		} else {
			o.discard, o.data = true, nil
			if len(bytes.Trim(p[:i], "\r")) > 0 || len(o.buffer) > 0 {
				o.buffer = []byte{1}
			}
		}
		if i == len(p) {
			break
		}
		o.line(bytes.TrimSuffix(o.buffer, []byte{'\r'}))
		o.buffer = nil
		p = p[i+1:]
	}
	return n, nil
}

func (o *CodexAPIUsageObserver) line(line []byte) {
	if len(line) == 0 {
		if !o.discard {
			o.observe(o.data, o.event)
		}
		o.data, o.event, o.discard = nil, "", false
		return
	}
	if o.discard {
		return
	}
	field, value, _ := bytes.Cut(line, []byte{':'})
	value = bytes.TrimPrefix(value, []byte{' '})
	switch string(field) {
	case "event":
		o.event = string(value)
	case "data":
		if len(o.data) > 0 {
			o.data = append(o.data, '\n')
		}
		o.data = append(o.data, value...)
	}
}

func (o *CodexAPIUsageObserver) observe(body []byte, event string) {
	if !gjson.ValidBytes(body) {
		return
	}
	if o.stream {
		eventType := effectiveOpenAISSEEventType(body, event)
		if o.firstTokenMs == nil && !o.startedAt.IsZero() && openAIStreamDataStartsTTFT(string(body), eventType, false, o.ttftMode) {
			ms := int(time.Since(o.startedAt).Milliseconds())
			o.firstTokenMs = &ms
		}
		if !openAIStreamEventTypeIsTerminal(eventType) {
			return
		}
		if eventType == "error" || eventType == "response.failed" {
			failure := bytes.Clone(body)
			// The name may only be on the event line; keep it with the data.
			if gjson.GetBytes(failure, "type").String() == "" {
				failure, _ = sjson.SetBytes(failure, "type", eventType)
			}
			if eventType == "error" {
				o.errorEvent = failure
			} else {
				o.failedEvent = failure
			}
		}
	}
	root := gjson.ParseBytes(body)
	if response := root.Get("response"); response.IsObject() {
		root = response
	}
	id := root.Get("id").String()
	if id != "" && id != o.resourceID && o.onResource != nil {
		o.onResource(id)
	}
	o.resourceID = id
	result := &OpenAIForwardResult{
		FirstTokenMs:                o.firstTokenMs,
		ResponseID:                  extractOpenAIResponseIDFromJSONBytes(body),
		ImageCount:                  extractOpenAIImagesBillableCountFromJSONBytes(body),
		UpstreamResponseModel:       root.Get("model").String(),
		UpstreamResponseServiceTier: root.Get("service_tier").String(),
	}
	if result.ImageCount > 0 {
		o.result = result
	}
	usage := root.Get("usage")
	// Missing, empty and malformed usage must not become a fabricated zero bill.
	for _, name := range []string{"input_tokens", "output_tokens"} {
		v := usage.Get(name)
		if v.Type != gjson.Number || v.Float() < 0 || v.Float() >= float64(math.MaxInt) || math.Trunc(v.Float()) != v.Float() {
			return
		}
	}
	parsed, ok := extractOpenAIUsageFromJSONBytes(body)
	if !ok {
		return
	}
	result.Usage = parsed
	o.result = result
}

func (o *CodexAPIUsageObserver) ResultForEndpoint(target string, completed bool) (*OpenAIForwardResult, bool) {
	result, observed := o.Result()
	if completed && strings.HasSuffix(target, "/alpha/search") {
		if !observed {
			result, observed = &OpenAIForwardResult{}, true
		}
		result.WebSearchCalls = 1
	}
	return result, observed
}

// Failures returns the error and response.failed events seen in a stream.
func (o *CodexAPIUsageObserver) Failures() [][]byte {
	_, _ = o.Result()
	var events [][]byte
	for _, event := range [][]byte{o.errorEvent, o.failedEvent} {
		if event != nil {
			events = append(events, event)
		}
	}
	return events
}

func (o *CodexAPIUsageObserver) ResourceID() string {
	_, _ = o.Result()
	return o.resourceID
}

func (o *CodexAPIUsageObserver) OnResource(callback func(string)) {
	o.onResource = callback
}

func (o *CodexAPIUsageObserver) Result() (*OpenAIForwardResult, bool) {
	if o.finished {
		return o.result, o.result != nil
	}
	o.finished = true
	if o.encoding != "" && o.encoding != "identity" {
		if o.discard {
			return nil, false
		}
		var reader io.Reader
		var closeReader func()
		switch o.encoding {
		case "gzip":
			r, err := gzip.NewReader(bytes.NewReader(o.buffer))
			if err != nil {
				return nil, false
			}
			reader, closeReader = r, func() { _ = r.Close() }
		case "deflate":
			r, err := zlib.NewReader(bytes.NewReader(o.buffer))
			if err != nil {
				return nil, false
			}
			reader, closeReader = r, func() { _ = r.Close() }
		case "br":
			reader = brotli.NewReader(bytes.NewReader(o.buffer))
		case "zstd":
			r, err := zstd.NewReader(bytes.NewReader(o.buffer), zstd.WithDecoderMaxMemory(codexAPIObservationLimit), zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil, false
			}
			reader, closeReader = r, r.Close
		default:
			return nil, false
		}
		if closeReader != nil {
			defer closeReader()
		}
		// Buffered decoding cannot recover event arrival times; leave timing disabled.
		decoded := NewCodexAPIUsageObserver("application/json", "")
		decoded.stream = o.stream
		decoded.onResource = o.onResource
		n, err := io.Copy(decoded, io.LimitReader(reader, 4*codexAPIObservationLimit+1))
		o.buffer = nil
		if err != nil || n > 4*codexAPIObservationLimit {
			return nil, false
		}
		o.result, _ = decoded.Result()
		o.resourceID = decoded.ResourceID()
		o.errorEvent, o.failedEvent = decoded.errorEvent, decoded.failedEvent
	} else if o.stream {
		if len(o.buffer) > 0 {
			o.line(bytes.TrimSuffix(o.buffer, []byte{'\r'}))
		}
		o.line(nil)
	} else if !o.discard {
		o.observe(o.buffer, "")
	}
	o.buffer, o.data = nil, nil
	return o.result, o.result != nil
}
