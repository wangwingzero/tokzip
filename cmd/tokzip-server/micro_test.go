package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wangwingzero/tokzip/internal/protocol"
)

const (
	microSeries = 2
	microTurns  = 3
	microEvent  = "data: [DONE]\n\n"
)

type microFrame struct {
	WireBytes int64
	RawBytes  int64
	Digest    [sha256.Size]byte
}

func TestMicroRelayBudget(test *testing.T) {
	if os.Getenv("TOKZIP_TEST_MICRO_CHILD") == "1" {
		runMicroRelay(test)
		return
	}
	var input bytes.Buffer
	meta := protocol.RelayMeta{Method: http.MethodPost, Target: "https://api.openai.com/v1/test"}
	for series := range microSeries {
		known := protocol.NewKnownSet(8192)
		recipes := protocol.NewRecipeCache(16, 4*time.Hour)
		payload := append(make([]byte, 0, 8<<20), `{"input":"`...)
		segment := strings.Repeat(string(rune('A'+series)), 512)
		for len(payload) < 7680<<10 {
			payload = strconv.AppendInt(payload, int64(len(payload)), 10)
			payload = append(payload, segment...)
		}
		for turn := range microTurns {
			payload = fmt.Appendf(payload, ` turn %d"}`, turn)
			prepared, err := protocol.PreparePayload(meta, payload, false, nil)
			if err != nil {
				test.Fatal(err)
			}
			frame, sent, stats, err := protocol.EncodeFrameV2(prepared, protocol.EncodeOptions{Known: known, KnownRecipes: recipes})
			if err != nil {
				test.Fatal(err)
			}
			if turn > 0 && (!stats.RecipeDeltaHit || !stats.HeaderDedupHit || len(frame) > 4096) {
				test.Fatalf("expected a small incremental frame, got %+v", stats)
			}
			header := microFrame{WireBytes: int64(len(frame)), RawBytes: int64(len(payload)), Digest: sha256.Sum256(payload)}
			if err := binary.Write(&input, binary.BigEndian, header); err != nil {
				test.Fatal(err)
			}
			input.Write(frame)
			for _, hash := range sent {
				known.Mark(hash)
			}
			recipes.Put(prepared.TextRecipeID, prepared.TextRecipe)
			payload = payload[:len(payload)-2]
		}
	}
	executable, err := os.Executable()
	if err != nil {
		test.Fatal(err)
	}
	child := exec.Command(executable, "-test.run=^"+test.Name()+"$", "-test.v", "-test.timeout=60s")
	child.Env = append(os.Environ(), "TOKZIP_TEST_MICRO_CHILD=1", "GOMEMLIMIT=32MiB", "GOMAXPROCS=1", "GOGC=50")
	child.Stdin = &input
	output, err := child.CombinedOutput()
	if err != nil {
		test.Fatalf("micro relay: %v\n%s", err, output)
	}
	test.Logf("relay child CPU time (including test origin): %s\n%s", child.ProcessState.UserTime()+child.ProcessState.SystemTime(), output)
}

type microOrigin struct {
	frame microFrame
	peak  uint64
}

func (origin *microOrigin) sample() uint64 {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	origin.peak = max(origin.peak, stats.Sys-stats.HeapReleased)
	return stats.TotalAlloc
}

func (origin *microOrigin) RoundTrip(request *http.Request) (*http.Response, error) {
	defer request.Body.Close()
	origin.sample()
	digest := sha256.New()
	count, err := io.Copy(digest, request.Body)
	if err != nil {
		return nil, err
	}
	if request.ContentLength != origin.frame.RawBytes || count != origin.frame.RawBytes || !bytes.Equal(digest.Sum(nil), origin.frame.Digest[:]) {
		return nil, fmt.Errorf("reconstruction mismatch: declared=%d read=%d expected=%d", request.ContentLength, count, origin.frame.RawBytes)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(microEvent)),
	}, nil
}

func runMicroRelay(test *testing.T) {
	if runtime.GOMAXPROCS(0) != 1 || debug.SetMemoryLimit(-1) != 32<<20 || debug.SetGCPercent(50) != 50 {
		test.Fatal("expected GOMAXPROCS=1, GOMEMLIMIT=32MiB and GOGC=50")
	}
	origin := &microOrigin{}
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, fmt.Errorf("network disabled in micro relay test")
	}}
	transport.RegisterProtocol("memory", origin)
	server := NewRelayServerWithLimits(test.Name(), 8<<20, 4*time.Hour, 16, 1, transport, "memory://origin.invalid")
	server.applyRelayLimits(relayLimits{maxInnerMB: 8, noDownlinkGzip: true, responseHeaderTimeout: 180 * time.Second})
	for index := range microSeries * microTurns {
		if err := binary.Read(os.Stdin, binary.BigEndian, &origin.frame); err != nil {
			test.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/v1/relay", io.LimitReader(os.Stdin, origin.frame.WireBytes))
		request.ContentLength = origin.frame.WireBytes
		request.Header.Set("X-Relay-Auth", test.Name())
		request.Header.Set("X-Relay-Accept-Encoding", "gzip")
		response := httptest.NewRecorder()
		before := origin.sample()
		server.handleRelay(response, request)
		allocated := origin.sample() - before
		if response.Code != http.StatusOK || response.Header().Get("X-Relay-Encoding") != "" || response.Body.String() != microEvent {
			test.Fatalf("turn %d: expected plain SSE, got status=%d headers=%v bytes=%d", index, response.Code, response.Header(), response.Body.Len())
		}
		_, cached := server.cache.Stats()
		test.Logf("turn=%d raw=%d wire=%d cached=%d allocated=%d", index, origin.frame.RawBytes, origin.frame.WireBytes, cached, allocated)
		if cached < 7<<20 || cached > 8<<20 {
			test.Fatalf("expected near-capacity 8 MiB cache, got %d bytes", cached)
		}
		if index%microTurns != 0 && allocated > 4<<20 {
			test.Fatalf("incremental relay allocated %d bytes for a %d byte body", allocated, origin.frame.RawBytes)
		}
	}
	test.Logf("sampled Go memory peak (Sys - HeapReleased, not RSS): %.2f MiB", float64(origin.peak)/(1<<20))
	if origin.peak > 64<<20 {
		test.Fatalf("sampled Go memory exceeded half of a 128 MiB container: %d bytes", origin.peak)
	}
}
