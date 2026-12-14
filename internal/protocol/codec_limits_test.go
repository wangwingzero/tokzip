package protocol

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestPreparePayloadRequiresLosslessRepresentation(test *testing.T) {
	for _, sample := range []struct {
		name    string
		headers map[string][]string
		body    string
	}{
		{name: "non-UTF8 value", headers: map[string][]string{"X-Label": {"valid", "caf\xe9"}}},
		{name: "non-UTF8 key", headers: map[string][]string{"X-\xe9": {"valid"}}},
		{name: "literal marker", body: `{"text":"` + BlobMarkerHead + strings.Repeat("a", 64) + `"}`},
		{name: "short marker", body: BlobMarkerHead},
	} {
		test.Run(sample.name, func(test *testing.T) {
			payload, err := PreparePayload(RelayMeta{Headers: sample.headers}, []byte(sample.body), false, nil)
			if err == nil || payload != nil {
				test.Fatal("expected direct fallback instead of a lossy frame")
			}
		})
	}
	meta := RelayMeta{Headers: map[string][]string{"X-Label": {"café", "中文"}}}
	payload, err := PreparePayload(meta, []byte("valid"), true, nil)
	if err != nil {
		test.Fatal(err)
	}
	frame, _, _, err := EncodeFrameV2(payload, EncodeOptions{})
	if err != nil {
		test.Fatal(err)
	}
	decoded, body, missing, err := DecodeAndReconstructV2(frame, nil, nil)
	if err != nil || len(missing.Missing) != 0 || !bytes.Equal(body, []byte("valid")) || strings.Join(decoded.Headers["X-Label"], ",") != "café,中文" {
		test.Fatalf("valid UTF-8 failed to round-trip: %v", err)
	}
}

func TestEncodeFrameV2RejectsExcessBlobCount(test *testing.T) {
	payload, err := PreparePayload(RelayMeta{}, nil, false, nil)
	if err != nil {
		test.Fatal(err)
	}
	payload.BlobHashes = make([][32]byte, 100_001)
	for index := range payload.BlobHashes {
		payload.BlobHashes[index] = payload.HeaderHash
	}
	if frame, _, _, err := EncodeFrameV2(payload, EncodeOptions{}); !errors.Is(err, ErrFrameTooLarge) || frame != nil {
		test.Fatal("encoder emitted a blob count that its decoder rejects")
	}
}

func TestEncodeFrameV2CountsAllInnerFields(test *testing.T) {
	payload, err := PreparePayload(RelayMeta{}, nil, false, nil)
	if err != nil {
		test.Fatal(err)
	}
	const blockSize = 1 << 20
	pool := make([]byte, blockSize+128)
	known := NewKnownSet(256)
	for index := range 128 {
		pool[blockSize+index-1] = byte(index + 1)
		blob := pool[index : index+blockSize]
		hash := sha256.Sum256(blob)
		payload.BlobHashes = append(payload.BlobHashes, hash)
		payload.AllChunks[hash] = blob
		known.Mark(hash)
	}
	if frame, _, _, err := EncodeFrameV2(payload, EncodeOptions{}); !errors.Is(err, ErrFrameTooLarge) || frame != nil {
		test.Fatalf("128 MiB of chunks plus metadata should exceed the inner limit: %v", err)
	}
	if _, _, _, err := EncodeFrameV2(payload, EncodeOptions{Known: known}); err != nil {
		test.Fatalf("cached bytes must not count toward the frame limit: %v", err)
	}
}

func TestWireWriterRejectsOnlyBytesBeyondLimit(test *testing.T) {
	var wire bytes.Buffer
	writer := wireWriter{dst: &wire, remaining: 4}
	for _, part := range []string{"ab", "cd"} {
		if _, err := writer.Write([]byte(part)); err != nil {
			test.Fatal(err)
		}
	}
	if _, err := writer.Write([]byte("e")); !errors.Is(err, ErrFrameTooLarge) || wire.String() != "abcd" {
		test.Fatalf("write beyond the limit was not rejected: %v", err)
	}
}

func makeBudgetFrame(test *testing.T, version byte, contents []byte) []byte {
	test.Helper()
	var frame bytes.Buffer
	frame.WriteString(FrameMagic)
	frame.WriteByte(version)
	frame.WriteByte(CodecFlate)
	compressor, err := flate.NewWriter(&frame, flate.BestSpeed)
	if err != nil {
		test.Fatal(err)
	}
	if _, err := compressor.Write(contents); err != nil {
		test.Fatal(err)
	}
	if err := compressor.Close(); err != nil {
		test.Fatal(err)
	}
	return frame.Bytes()
}

func TestDecodeStreamV2LimitedExactSize(test *testing.T) {
	original := bytes.Repeat([]byte("shared text\n"), 4096)
	for _, version := range []byte{FrameVersionV1, FrameVersion} {
		var frame []byte
		if version == FrameVersionV1 {
			var inner bytes.Buffer
			hash := sha256.Sum256(original)
			writeU32(&inner, 2)
			inner.WriteString("{}")
			writeU32(&inner, 0)
			writeU32(&inner, 1)
			inner.Write(hash[:])
			writeU32(&inner, 1)
			inner.Write(hash[:])
			writeU32(&inner, uint32(len(original)))
			inner.Write(original)
			frame = makeBudgetFrame(test, version, inner.Bytes())
		} else {
			payload, err := PreparePayload(RelayMeta{}, original, false, nil)
			if err != nil {
				test.Fatal(err)
			}
			frame, _, _, err = EncodeFrameV2(payload, EncodeOptions{})
			if err != nil {
				test.Fatal(err)
			}
		}
		inflated := flate.NewReader(bytes.NewReader(frame[6:]))
		size, err := io.Copy(io.Discard, inflated)
		inflated.Close()
		if err != nil {
			test.Fatal(err)
		}
		_, body, missing, wire, err := DecodeStreamV2Limited(bytes.NewReader(frame), nil, nil, size)
		if err != nil || missing.BaseMissing || len(missing.Missing) != 0 || wire != int64(len(frame)) || !bytes.Equal(body.Bytes(), original) {
			test.Fatalf("v%d failed at exact limit: err=%v, wire=%d, size=%d", version, err, wire, size)
		}
		_, body, _, _, err = DecodeStreamV2Limited(bytes.NewReader(frame), nil, nil, size-1)
		if !errors.Is(err, ErrFrameTooLarge) || body != nil {
			test.Fatalf("v%d exceeded limit without a size error: %v", version, err)
		}
	}
}

func TestDecodeStreamV2LimitedChecksDeclarationsBeforeReading(test *testing.T) {
	var inner bytes.Buffer
	check := func(name string, allowance int) {
		test.Run(name, func(test *testing.T) {
			frame := makeBudgetFrame(test, FrameVersion, inner.Bytes())
			_, _, _, _, err := DecodeStreamV2Limited(bytes.NewReader(frame), nil, nil, int64(inner.Len()+allowance))
			if !errors.Is(err, ErrFrameTooLarge) {
				test.Fatalf("expected declared size to exceed the budget before reading contents, got %v", err)
			}
		})
	}
	writeU32(&inner, 9<<20)
	check("meta", (8<<20)-4)
	inner.Reset()
	writeU32(&inner, (16<<20)+1)
	check("metadata hard limit", 32<<20)
	inner.Reset()
	writeU32(&inner, 2)
	inner.WriteString("{}")
	inner.Write(make([]byte, 32))
	beforeBlobs := inner.Len()
	writeU32(&inner, 3)
	check("blob hashes", 95)
	inner.Truncate(beforeBlobs)
	writeU32(&inner, 0)
	beforeDelta := inner.Len()
	inner.WriteByte(2)
	inner.Write(make([]byte, 32))
	writeU32(&inner, 0)
	writeU32(&inner, 0)
	writeU32(&inner, 3)
	check("head hashes", 95)
	inner.Truncate(beforeDelta)
	inner.WriteByte(0)
	beforeTail := inner.Len()
	writeU32(&inner, 3)
	check("tail hashes", 95)
	inner.Truncate(beforeTail)
	writeU32(&inner, 0)
	writeU32(&inner, 2)
	check("chunk count", 71)
	inner.Write(make([]byte, 32))
	writeU32(&inner, 1024)
	check("chunk data and remaining header", 1024+35)
	inner.Truncate(inner.Len() - 4)
	writeU32(&inner, (64<<20)+1)
	check("chunk hard limit", 96<<20)
}
