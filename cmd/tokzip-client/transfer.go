package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wangwingzero/tokzip/internal/protocol"
)

const maxRequestBytes = 64 << 20

var errNotSubmitted = errors.New("relay request not submitted")

func readForRelay(source io.Reader, length int64) ([]byte, error) {
	if length > 0 && length <= maxRequestBytes {
		data := make([]byte, length)
		_, err := io.ReadFull(source, data)
		return data, err
	}
	return io.ReadAll(io.LimitReader(source, maxRequestBytes+1))
}

func decodeUpload(data []byte) ([]byte, error) {
	decoder, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	return readForRelay(decoder, -1)
}

type countingReader struct {
	source io.Reader
	read   atomic.Int64
	eof    atomic.Bool
}

func (counter *countingReader) Read(buffer []byte) (int, error) {
	count, err := counter.source.Read(buffer)
	counter.read.Add(int64(count))
	if errors.Is(err, io.EOF) {
		counter.eof.Store(true)
	}
	return count, err
}

// streamBodyGuard serializes reads from a streaming server request body and
// lets the handler stop and wait for any in-flight Transport writeLoop read
// before returning to net/http.
type streamBodyGuard struct {
	mu      sync.Mutex
	src     io.Reader
	aborted bool
	active  int
	idle    chan struct{}
}

func newStreamBodyGuard(src io.Reader) *streamBodyGuard {
	idle := make(chan struct{})
	close(idle)
	return &streamBodyGuard{src: src, idle: idle}
}

func (guard *streamBodyGuard) Read(p []byte) (int, error) {
	guard.mu.Lock()
	if guard.aborted {
		guard.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if guard.active == 0 {
		guard.idle = make(chan struct{})
	}
	guard.active++
	guard.mu.Unlock()
	n, err := guard.src.Read(p)
	guard.mu.Lock()
	guard.active--
	if guard.active == 0 {
		close(guard.idle)
	}
	guard.mu.Unlock()
	return n, err
}

func (guard *streamBodyGuard) waitIdle() {
	guard.mu.Lock()
	idle := guard.idle
	guard.mu.Unlock()
	select {
	case <-idle:
	case <-time.After(time.Second):
	}
}

func (guard *streamBodyGuard) Detach() {
	guard.mu.Lock()
	guard.aborted = true
	guard.mu.Unlock()
	guard.waitIdle()
}

func (guard *streamBodyGuard) Abort(controller *http.ResponseController) {
	guard.mu.Lock()
	guard.aborted = true
	guard.mu.Unlock()
	if controller != nil {
		_ = controller.SetReadDeadline(time.Now())
	}
	guard.waitIdle()
}

type relayResult struct {
	response *http.Response
	stats    protocol.EncodedStats
	lane     string
	bypass   string
}

func postRelayWithHeal(ctx context.Context, relay *relayRuntime, prep *protocol.PreparedPayload) (relayResult, error) {
	var result relayResult
	options := protocol.EncodeOptions{Known: relay.known, KnownRecipes: relay.knownRecipes}
	sent := make(map[[32]byte]struct{})
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		frame, hashes, stats, err := protocol.EncodeFrameV2(prep, options)
		if err != nil {
			result.bypass = "direct-enc-err"
			return result, nil
		}
		var client *http.Client
		if len(frame) > FastLaneMaxFrameBytes {
			client = relay.nextBulkClient()
			result.lane = "bulk"
		} else {
			client = relay.nextFastClient()
			result.lane = "fast"
		}
		if client == nil {
			return result, errNotSubmitted
		}
		frameID := rand.Text()
		response, wire, err := submitFrame(ctx, client, relay.profile, frame, frameID)
		result.stats.WireBytes += wire
		if err != nil {
			return result, err
		}
		if response.StatusCode == http.StatusRequestEntityTooLarge && response.Header.Get("X-TokZip-Bypass") == "1" && response.Header.Get("X-TokZip-Frame") == frameID {
			_ = response.Body.Close()
			result.bypass = "direct-relay-limit"
			return result, nil
		}
		for _, hash := range hashes {
			sent[hash] = struct{}{}
		}
		if response.StatusCode != http.StatusPreconditionRequired || response.Header.Get("X-TokZip-Missing") != "1" {
			result.response = response
			if response.StatusCode == http.StatusPreconditionRequired {
				relay.known.ForgetAll()
				relay.knownRecipes.Clear()
				stats.WireBytes = result.stats.WireBytes
				result.stats = stats
				return result, nil
			}
			stats.NewChunks, stats.ReusedChunks = protocol.BodyChunkCounts(prep, sent)
			_, headerSent := sent[prep.HeaderHash]
			stats.HeaderDedupHit = !headerSent
			stats.WireBytes = result.stats.WireBytes
			result.stats = stats
			if response.StatusCode >= 400 {
				return result, nil
			}
			for hash := range sent {
				relay.known.Mark(hash)
			}
			if len(prep.TextRecipe) >= protocol.MinDeltaPrefix {
				relay.knownRecipes.Put(prep.TextRecipeID, prep.TextRecipe)
			}
			return result, nil
		}
		var missing protocol.MissingResp
		decodeErr := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&missing)
		_ = response.Body.Close()
		if decodeErr != nil || (!missing.BaseMissing && len(missing.Missing) == 0) {
			return result, errNotSubmitted
		}
		relay.known.Forget(missing.Missing)
		if missing.BaseMissing {
			relay.knownRecipes.Clear()
		}
		if attempt == 1 || missing.BaseMissing {
			options = protocol.EncodeOptions{
				Known:        relay.known,
				KnownRecipes: relay.knownRecipes,
				DisableDelta: true,
			}
		} else {
			options.ForcedMissing = missing.Missing
		}
	}
	return result, errNotSubmitted
}

func submitFrame(ctx context.Context, client *http.Client, profile RelayProfile, frame []byte, frameID string) (*http.Response, int, error) {
	var acquiring, connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { acquiring.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
	upload := &countingReader{source: bytes.NewReader(frame)}
	request, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, profile.RelayURL, upload)
	if err != nil {
		return nil, 0, errNotSubmitted
	}
	request.Header.Set("Content-Type", "application/octet-stream")
	request.Header.Set("X-Relay-Auth", profile.RelayPSK)
	request.Header.Set("X-TokZip-Frame", frameID)
	request.Header.Set("X-Relay-Accept-Encoding", "gzip")
	request.ContentLength = int64(len(frame))
	response, err := client.Do(request)
	wire := int(upload.read.Load())
	if err != nil && acquiring.Load() && !connected.Load() && wire == 0 {
		return nil, 0, errNotSubmitted
	}
	return response, wire, err
}

type streamResult struct {
	status    int
	committed bool
	wire      int64
	raw       int64
	err       error
}

func (stream streamResult) reason() string {
	if stream.err != nil {
		return "stream-error"
	}
	return ""
}

func (app *ClientApp) finishStream(stream streamResult) {
	if stream.err != nil {
		app.streamErrors.Add(1)
		if stream.committed {
			panic(http.ErrAbortHandler)
		}
	}
}

func forwardResponse(writer http.ResponseWriter, response *http.Response, method string, relay bool) (result streamResult) {
	result.status = response.StatusCode
	hasBody := method != http.MethodHead && result.status >= 200 && result.status != 204 && result.status != 205 && result.status != 304
	compressed := hasBody && relay && strings.EqualFold(response.Header.Get("X-Relay-Encoding"), "gzip")
	counter := &countingReader{source: response.Body}
	defer func() { result.wire = counter.read.Load() }()
	var source io.Reader = counter
	if compressed {
		decoder, err := gzip.NewReader(counter)
		if err != nil {
			result.status = http.StatusBadGateway
			result.err = err
			http.Error(writer, "invalid compressed relay response", result.status)
			return result
		}
		defer decoder.Close()
		source = decoder
	}
	for name, values := range response.Header {
		switch strings.ToLower(name) {
		case "connection", "transfer-encoding", "x-relay-encoding", "x-tokzip-missing", "x-tokzip-bypass", "x-tokzip-frame", "x-tokzip-relay-error":
			continue
		case "content-length":
			if compressed {
				continue
			}
		}
		for _, value := range values {
			writer.Header().Add(name, value)
		}
	}
	writer.WriteHeader(result.status)
	result.committed = true
	if !hasBody {
		return result
	}
	controller := http.NewResponseController(writer)
	flush := func() error {
		err := controller.Flush()
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		return err
	}
	buffer := make([]byte, 8192)
	for result.err = flush(); result.err == nil; {
		count, readErr := source.Read(buffer)
		if count > 0 {
			written, writeErr := writer.Write(buffer[:count])
			result.raw += int64(written)
			if writeErr != nil {
				result.err = writeErr
				break
			}
			if written != count {
				result.err = io.ErrShortWrite
				break
			}
			result.err = flush()
		}
		if readErr != nil {
			if readErr != io.EOF {
				result.err = readErr
			}
			break
		}
	}
	return result
}
