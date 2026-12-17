package protocol

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

const (
	FrameMagic     = "AGYW"
	FrameVersionV1 = 1
	FrameVersion   = 2
	CodecFlate     = 1
	MinDeltaPrefix = 4
	MaxWireBytes   = 64 << 20
	MaxInnerBytes  = 128 << 20
	maxMetaBytes   = 16 << 20
	maxChunkBytes  = 64 << 20
	maxBlobCount   = 100_000
	maxRecipeCount = 1_000_000
	maxNewChunks   = 1_000_000
	chunkHeaderLen = sha256.Size + 4
)

var ErrFrameTooLarge = errors.New("frame exceeds size limit")

type RelayMeta struct {
	Method  string              `json:"method"`
	Target  string              `json:"target"`
	Headers map[string][]string `json:"headers,omitempty"`
}

type MissingResp struct {
	Missing     [][32]byte `json:"missing"`
	BaseMissing bool       `json:"base_missing,omitempty"`
}

type EncodedStats struct {
	RawBodyBytes   int
	NewChunks      int
	ReusedChunks   int
	WireBytes      int
	SlimmedImgs    int
	RecipeDeltaHit bool
	HeaderDedupHit bool
}

// BodyChunkCounts returns unique request-body chunks that were sent and reused.
func BodyChunkCounts(p *PreparedPayload, sent map[[32]byte]struct{}) (newChunks, reusedChunks int) {
	bodyChunks := make(map[[32]byte]struct{}, len(p.BlobHashes)+len(p.TextRecipe))
	for _, h := range p.BlobHashes {
		bodyChunks[h] = struct{}{}
	}
	for _, h := range p.TextRecipe {
		bodyChunks[h] = struct{}{}
	}
	for h := range bodyChunks {
		if _, ok := sent[h]; ok {
			newChunks++
		} else {
			reusedChunks++
		}
	}
	return newChunks, reusedChunks
}

type PreparedPayload struct {
	Meta         RelayMeta
	HeaderBytes  []byte
	HeaderHash   [32]byte
	TextRecipe   [][32]byte
	TextRecipeID [32]byte
	BlobHashes   [][32]byte
	AllChunks    map[[32]byte][]byte
	RawBodyBytes int
	SlimmedImgs  int
}

func ComputeRecipeID(hashes [][32]byte) [32]byte {
	h := sha256.New()
	for _, x := range hashes {
		h.Write(x[:])
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func PreparePayload(meta RelayMeta, rawBody []byte, slimImages bool, slimCache *SlimCache) (*PreparedPayload, error) {
	if bytes.Contains(rawBody, []byte(BlobMarkerHead)) {
		return nil, errors.New("request contains a reserved blob marker")
	}
	for name, values := range meta.Headers {
		if !utf8.ValidString(name) {
			return nil, errors.New("non-UTF-8 header name")
		}
		for _, value := range values {
			if !utf8.ValidString(value) {
				return nil, errors.New("non-UTF-8 header value")
			}
		}
	}
	allChunks := make(map[[32]byte][]byte)

	hdrJSON, err := json.Marshal(meta.Headers)
	if err != nil {
		return nil, err
	}
	hdrHash := sha256.Sum256(hdrJSON)
	allChunks[hdrHash] = hdrJSON

	trimmed, blobs, slimmed, err := ExtractAndSlimInlineImages(rawBody, slimImages, slimCache)
	if err != nil {
		return nil, err
	}

	blobHashes := make([][32]byte, 0, len(blobs))
	for _, bl := range blobs {
		blobHashes = append(blobHashes, bl.Hash)
		if _, ok := allChunks[bl.Hash]; !ok {
			allChunks[bl.Hash] = bl.Data
		}
	}

	textChunks := ChunkBytes(trimmed)
	textRecipe := make([][32]byte, 0, len(textChunks))
	for _, ch := range textChunks {
		textRecipe = append(textRecipe, ch.Hash)
		if _, ok := allChunks[ch.Hash]; !ok {
			allChunks[ch.Hash] = ch.Data
		}
	}

	return &PreparedPayload{
		Meta:         RelayMeta{Method: meta.Method, Target: meta.Target},
		HeaderBytes:  hdrJSON,
		HeaderHash:   hdrHash,
		TextRecipe:   textRecipe,
		TextRecipeID: ComputeRecipeID(textRecipe),
		BlobHashes:   blobHashes,
		AllChunks:    allChunks,
		RawBodyBytes: len(rawBody),
		SlimmedImgs:  slimmed,
	}, nil
}

type EncodeOptions struct {
	Known         *KnownSet
	KnownRecipes  *RecipeCache
	ForcedMissing [][32]byte
	DisableDelta  bool
}

// EncodeFrame serializes PreparedPayload into a Protocol v2 AGYW frame with
// Recipe Prefix Delta and Header Hash deduplication.
func EncodeFrame(p *PreparedPayload, remoteKnown *KnownSet, forcedMissing [][32]byte) ([]byte, [][32]byte, EncodedStats, error) {
	return EncodeFrameV2(p, EncodeOptions{
		Known:         remoteKnown,
		ForcedMissing: forcedMissing,
	})
}

func EncodeFrameV2(p *PreparedPayload, opts EncodeOptions) ([]byte, [][32]byte, EncodedStats, error) {
	if len(p.BlobHashes) > maxBlobCount || len(p.TextRecipe) > maxRecipeCount || len(opts.ForcedMissing) > maxNewChunks {
		return nil, nil, EncodedStats{}, ErrFrameTooLarge
	}
	metaJSON, err := json.Marshal(p.Meta)
	if err != nil {
		return nil, nil, EncodedStats{}, err
	}
	if len(metaJSON) > maxMetaBytes {
		return nil, nil, EncodedStats{}, ErrFrameTooLarge
	}

	var forceSet map[[32]byte]struct{}
	if len(opts.ForcedMissing) > 0 {
		forceSet = make(map[[32]byte]struct{}, len(opts.ForcedMissing))
		for _, h := range opts.ForcedMissing {
			forceSet[h] = struct{}{}
		}
	}

	var sentHashes [][32]byte
	seenSent := make(map[[32]byte]struct{})

	considerHash := func(h [32]byte) bool {
		if _, dup := seenSent[h]; dup {
			return false
		}
		if forceSet != nil {
			if _, need := forceSet[h]; !need {
				return false
			}
			seenSent[h] = struct{}{}
			sentHashes = append(sentHashes, h)
			return true
		}
		if opts.Known != nil && opts.Known.Has(h) {
			return false
		}
		seenSent[h] = struct{}{}
		sentHashes = append(sentHashes, h)
		return true
	}

	// Header chunk deduplication
	hdrSent := considerHash(p.HeaderHash)
	hdrDedupHit := !hdrSent

	for _, h := range p.BlobHashes {
		considerHash(h)
	}
	for _, h := range p.TextRecipe {
		considerHash(h)
	}
	for _, h := range opts.ForcedMissing {
		if _, dup := seenSent[h]; !dup {
			if _, exists := p.AllChunks[h]; exists {
				seenSent[h] = struct{}{}
				sentHashes = append(sentHashes, h)
			}
		}
	}

	// Longest contiguous subslice delta against client's known remote recipes (handles changing chunk #0)
	var baseRecipeID [32]byte
	var dstStart, srcStart, matchLen int
	deltaFlag := byte(0)
	if !opts.DisableDelta && opts.KnownRecipes != nil && len(p.TextRecipe) >= MinDeltaPrefix {
		if bid, ds, ss, ml := opts.KnownRecipes.FindBestRun(p.TextRecipe, MinDeltaPrefix); ml >= MinDeltaPrefix {
			baseRecipeID = bid
			dstStart = ds
			srcStart = ss
			matchLen = ml
			deltaFlag = 2
		}
	}
	if srcStart > maxRecipeCount-matchLen || len(sentHashes) > maxNewChunks {
		return nil, nil, EncodedStats{}, ErrFrameTooLarge
	}

	var headHashes, tailHashes [][32]byte
	if deltaFlag == 2 {
		headHashes = p.TextRecipe[:dstStart]
		tailHashes = p.TextRecipe[dstStart+matchLen:]
	} else {
		tailHashes = p.TextRecipe
	}

	var inner bytes.Buffer
	writeU32(&inner, uint32(len(metaJSON)))
	inner.Write(metaJSON)
	inner.Write(p.HeaderHash[:])

	writeU32(&inner, uint32(len(p.BlobHashes)))
	for _, h := range p.BlobHashes {
		inner.Write(h[:])
	}

	inner.WriteByte(deltaFlag)
	switch deltaFlag {
	case 1:
		inner.Write(baseRecipeID[:])
		writeU32(&inner, uint32(matchLen))
		writeU32(&inner, uint32(len(tailHashes)))
		for _, h := range tailHashes {
			inner.Write(h[:])
		}
	case 2:
		inner.Write(baseRecipeID[:])
		writeU32(&inner, uint32(srcStart))
		writeU32(&inner, uint32(matchLen))
		writeU32(&inner, uint32(len(headHashes)))
		for _, h := range headHashes {
			inner.Write(h[:])
		}
		writeU32(&inner, uint32(len(tailHashes)))
		for _, h := range tailHashes {
			inner.Write(h[:])
		}
	default:
		writeU32(&inner, uint32(len(tailHashes)))
		for _, h := range tailHashes {
			inner.Write(h[:])
		}
	}

	writeU32(&inner, uint32(len(sentHashes)))
	innerSize := int64(inner.Len()) + int64(len(sentHashes))*chunkHeaderLen
	for _, hash := range sentHashes {
		dataSize := len(p.AllChunks[hash])
		innerSize += int64(dataSize)
		if dataSize > maxChunkBytes || innerSize > MaxInnerBytes {
			return nil, nil, EncodedStats{}, ErrFrameTooLarge
		}
	}

	var frame bytes.Buffer
	frame.WriteString(FrameMagic)
	frame.WriteByte(FrameVersion)
	frame.WriteByte(CodecFlate)

	output := &wireWriter{dst: &frame, remaining: MaxWireBytes - frame.Len()}
	fw, err := flate.NewWriter(output, 6)
	if err != nil {
		return nil, nil, EncodedStats{}, err
	}
	if _, err := fw.Write(inner.Bytes()); err != nil {
		return nil, nil, EncodedStats{}, err
	}
	var chunkHeader [chunkHeaderLen]byte
	for _, hash := range sentHashes {
		data := p.AllChunks[hash]
		copy(chunkHeader[:], hash[:])
		binary.BigEndian.PutUint32(chunkHeader[sha256.Size:], uint32(len(data)))
		if _, err := fw.Write(chunkHeader[:]); err != nil {
			return nil, nil, EncodedStats{}, err
		}
		if _, err := fw.Write(data); err != nil {
			return nil, nil, EncodedStats{}, err
		}
	}
	if err := fw.Close(); err != nil {
		return nil, nil, EncodedStats{}, err
	}

	newChunks, reusedChunks := BodyChunkCounts(p, seenSent)
	stats := EncodedStats{
		RawBodyBytes:   p.RawBodyBytes,
		NewChunks:      newChunks,
		ReusedChunks:   reusedChunks,
		WireBytes:      frame.Len(),
		SlimmedImgs:    p.SlimmedImgs,
		RecipeDeltaHit: deltaFlag != 0,
		HeaderDedupHit: hdrDedupHit,
	}
	return frame.Bytes(), sentHashes, stats, nil
}

type wireWriter struct {
	dst       io.Writer
	remaining int
}

func (writer *wireWriter) Write(data []byte) (int, error) {
	if len(data) > writer.remaining {
		return 0, ErrFrameTooLarge
	}
	written, err := writer.dst.Write(data)
	writer.remaining -= written
	return written, err
}

// DecodeAndReconstruct parses both v1 and v2 AGYW frames, caches chunks & recipes in RAM,
// and returns MissingResp when any chunk/header/base-recipe needs 428 retransmission.
func DecodeAndReconstruct(frameBytes []byte, cache *ChunkCache) (RelayMeta, []byte, [][32]byte, error) {
	meta, body, mr, err := DecodeAndReconstructV2(frameBytes, cache, nil)
	return meta, body, mr.Missing, err
}

func DecodeAndReconstructV2(frameBytes []byte, cache *ChunkCache, recipes *RecipeCache) (RelayMeta, []byte, MissingResp, error) {
	meta, body, mr, _, err := DecodeStreamV2(bytes.NewReader(frameBytes), cache, recipes)
	if err != nil || mr.BaseMissing || len(mr.Missing) > 0 {
		return meta, nil, mr, err
	}
	return meta, body.Bytes(), MissingResp{}, nil
}

type streamCountingReader struct {
	r io.Reader
	n int64
}

func (c *streamCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// DecodeStreamV2 streams and decompresses an AGYW v1/v2 frame directly from wire without
// buffering the compressed frame or uncompressed inner payload in RAM, and returns a
// zero-copy ReconstructedBody ready for streaming upstream upload.
func DecodeStreamV2(raw io.Reader, cache *ChunkCache, recipes *RecipeCache) (RelayMeta, *ReconstructedBody, MissingResp, int64, error) {
	return DecodeStreamV2Limited(raw, cache, recipes, MaxInnerBytes)
}

func DecodeStreamV2Limited(raw io.Reader, cache *ChunkCache, recipes *RecipeCache, maxInnerBytes int64) (RelayMeta, *ReconstructedBody, MissingResp, int64, error) {
	cr := &streamCountingReader{r: raw}
	var hdr [6]byte
	if _, err := io.ReadFull(cr, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return RelayMeta{}, nil, MissingResp{}, cr.n, errors.New("frame too short")
		}
		return RelayMeta{}, nil, MissingResp{}, cr.n, err
	}
	if string(hdr[:4]) != FrameMagic {
		return RelayMeta{}, nil, MissingResp{}, cr.n, errors.New("invalid magic")
	}
	ver := hdr[4]
	if ver != FrameVersionV1 && ver != FrameVersion {
		return RelayMeta{}, nil, MissingResp{}, cr.n, fmt.Errorf("unsupported version %d", ver)
	}
	if hdr[5] != CodecFlate {
		return RelayMeta{}, nil, MissingResp{}, cr.n, fmt.Errorf("unsupported codec %d", hdr[5])
	}

	brWire := bufio.NewReaderSize(cr, 16*1024)
	fr := flate.NewReader(brWire)
	defer func() {
		_ = fr.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(cr, 64*1024))
	}()
	if maxInnerBytes <= 0 || maxInnerBytes > MaxInnerBytes {
		maxInnerBytes = MaxInnerBytes
	}
	reader := frameReader{
		source:    bufio.NewReaderSize(io.LimitReader(fr, maxInnerBytes+1), 32*1024),
		remaining: maxInnerBytes,
	}
	metaBuf, err := reader.readBytes(maxMetaBytes, 0)
	if err != nil {
		return RelayMeta{}, nil, MissingResp{}, cr.n, fmt.Errorf("flate decode: %w", err)
	}
	var meta RelayMeta
	if err := json.Unmarshal(metaBuf, &meta); err != nil {
		return RelayMeta{}, nil, MissingResp{}, cr.n, err
	}
	metaBuf = nil

	var hasHdrHash bool
	var hdrHash [32]byte
	if ver == FrameVersion {
		if err := reader.readInto(hdrHash[:]); err != nil {
			return RelayMeta{}, nil, MissingResp{}, cr.n, err
		}
		hasHdrHash = true
	}

	blobHashes, err := reader.readHashes(maxBlobCount)
	if err != nil {
		return RelayMeta{}, nil, MissingResp{}, cr.n, err
	}

	var deltaFlag byte
	var baseRecipeID [32]byte
	var prefixLen uint32
	var srcStart, matchLen uint32
	var headHashes, tailHashes [][32]byte
	recipeLimit := uint32(min(maxInnerBytes/sha256.Size, maxRecipeCount))

	if ver == FrameVersion {
		var flag [1]byte
		if err := reader.readInto(flag[:]); err != nil {
			return RelayMeta{}, nil, MissingResp{}, cr.n, err
		}
		deltaFlag = flag[0]
		if deltaFlag == 1 || deltaFlag == 2 {
			if err := reader.readInto(baseRecipeID[:]); err != nil {
				return RelayMeta{}, nil, MissingResp{}, cr.n, err
			}
		}
		switch deltaFlag {
		case 1:
			prefixLen, err = reader.readCount(recipeLimit, 0)
			if err != nil {
				return RelayMeta{}, nil, MissingResp{}, cr.n, err
			}
		case 2:
			srcStart, err = reader.readCount(maxRecipeCount, 0)
			if err != nil {
				return RelayMeta{}, nil, MissingResp{}, cr.n, err
			}
			matchLen, err = reader.readCount(min(recipeLimit, maxRecipeCount-srcStart), 0)
			if err != nil {
				return RelayMeta{}, nil, MissingResp{}, cr.n, err
			}
			headHashes, err = reader.readHashes(recipeLimit - matchLen)
			if err != nil {
				return RelayMeta{}, nil, MissingResp{}, cr.n, err
			}
		}
	}

	tailHashes, err = reader.readHashes(recipeLimit - prefixLen - matchLen - uint32(len(headHashes)))
	if err != nil {
		return RelayMeta{}, nil, MissingResp{}, cr.n, err
	}

	newCount, err := reader.readCount(maxNewChunks, chunkHeaderLen)
	if err != nil {
		return RelayMeta{}, nil, MissingResp{}, cr.n, err
	}

	mapHint := int(newCount)
	if mapHint > 1024 {
		mapHint = 1024
	}
	localChunks := make(map[[32]byte][]byte, mapHint)
	for i := uint32(0); i < newCount; i++ {
		var h [32]byte
		if err := reader.readInto(h[:]); err != nil {
			return RelayMeta{}, nil, MissingResp{}, cr.n, err
		}
		data, err := reader.readBytes(maxChunkBytes, int64(newCount-i-1)*chunkHeaderLen)
		if err != nil {
			return RelayMeta{}, nil, MissingResp{}, cr.n, err
		}
		actual := sha256.Sum256(data)
		if actual != h {
			return RelayMeta{}, nil, MissingResp{}, cr.n, errors.New("chunk sha256 mismatch")
		}
		if cache != nil {
			data = cache.PutOwned(h, data)
		}
		localChunks[h] = data
	}
	trailing, err := io.Copy(io.Discard, reader.source)
	if trailing > reader.remaining {
		return RelayMeta{}, nil, MissingResp{}, cr.n, ErrFrameTooLarge
	}
	if err != nil {
		return RelayMeta{}, nil, MissingResp{}, cr.n, err
	}
	if trailing != 0 {
		return RelayMeta{}, nil, MissingResp{}, cr.n, errors.New("trailing frame data")
	}

	lookup := func(h [32]byte) ([]byte, bool) {
		if d, ok := localChunks[h]; ok {
			return d, true
		}
		if cache != nil {
			return cache.Get(h)
		}
		return nil, false
	}

	var mr MissingResp
	seenMissing := make(map[[32]byte]struct{})
	addMissing := func(h [32]byte) {
		if _, dup := seenMissing[h]; !dup {
			seenMissing[h] = struct{}{}
			mr.Missing = append(mr.Missing, h)
		}
	}

	if hasHdrHash {
		if hdrRaw, ok := lookup(hdrHash); ok {
			var hdrMap map[string][]string
			if err := json.Unmarshal(hdrRaw, &hdrMap); err != nil {
				return RelayMeta{}, nil, MissingResp{}, cr.n, fmt.Errorf("invalid header json: %w", err)
			}
			meta.Headers = hdrMap
		} else {
			addMissing(hdrHash)
		}
	}

	var textHashes [][32]byte
	switch deltaFlag {
	case 1:
		if recipes == nil {
			mr.BaseMissing = true
		} else {
			baseHashes, ok := recipes.Get(baseRecipeID)
			if !ok || uint32(len(baseHashes)) < prefixLen {
				mr.BaseMissing = true
			} else {
				textHashes = make([][32]byte, 0, int(prefixLen)+len(tailHashes))
				textHashes = append(textHashes, baseHashes[:prefixLen]...)
				textHashes = append(textHashes, tailHashes...)
			}
		}
	case 2:
		if recipes == nil {
			mr.BaseMissing = true
		} else {
			baseHashes, ok := recipes.Get(baseRecipeID)
			if !ok || uint64(srcStart)+uint64(matchLen) > uint64(len(baseHashes)) {
				mr.BaseMissing = true
			} else {
				textHashes = make([][32]byte, 0, len(headHashes)+int(matchLen)+len(tailHashes))
				textHashes = append(textHashes, headHashes...)
				textHashes = append(textHashes, baseHashes[srcStart:srcStart+matchLen]...)
				textHashes = append(textHashes, tailHashes...)
			}
		}
	default:
		textHashes = tailHashes
	}

	for _, bh := range blobHashes {
		if _, ok := lookup(bh); !ok {
			addMissing(bh)
		}
	}

	var textParts [][]byte
	if !mr.BaseMissing {
		if len(mr.Missing) == 0 {
			textParts = make([][]byte, 0, len(textHashes))
		}
		for _, th := range textHashes {
			part, ok := lookup(th)
			if !ok {
				addMissing(th)
				textParts = nil
				continue
			}
			if len(mr.Missing) == 0 {
				textParts = append(textParts, part)
			}
		}
	}

	if mr.BaseMissing || len(mr.Missing) > 0 {
		return meta, nil, mr, cr.n, nil
	}

	body, missingBlobs := BuildReconstructedBody(textParts, lookup)
	if len(missingBlobs) > 0 {
		for _, h := range missingBlobs {
			addMissing(h)
		}
		return meta, nil, mr, cr.n, nil
	}

	if recipes != nil && len(textHashes) >= MinDeltaPrefix {
		recipes.Put(ComputeRecipeID(textHashes), textHashes)
	}
	return meta, body, MissingResp{}, cr.n, nil
}

func SanitizeRequestHeaders(h http.Header) map[string][]string {
	out := make(map[string][]string, len(h))
	for k, vv := range h {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "connection" || lk == "proxy-connection" ||
			lk == "content-length" || lk == "content-encoding" || lk == "transfer-encoding" {
			continue
		}
		cp := make([]string, len(vv))
		copy(cp, vv)
		out[k] = cp
	}
	return out
}

func writeU32(w *bytes.Buffer, v uint32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	w.Write(b[:])
}

type frameReader struct {
	source    *bufio.Reader
	remaining int64
}

func (reader *frameReader) readInto(data []byte) error {
	if int64(len(data)) > reader.remaining {
		return ErrFrameTooLarge
	}
	reader.remaining -= int64(len(data))
	_, err := io.ReadFull(reader.source, data)
	return err
}

func (reader *frameReader) readCount(limit uint32, itemSize int64) (uint32, error) {
	var field [4]byte
	if err := reader.readInto(field[:]); err != nil {
		return 0, err
	}
	count := binary.BigEndian.Uint32(field[:])
	if count > limit || int64(count)*itemSize > reader.remaining {
		return 0, ErrFrameTooLarge
	}
	return count, nil
}

func (reader *frameReader) readBytes(limit uint32, reserved int64) ([]byte, error) {
	size, err := reader.readCount(limit, 1)
	if err != nil {
		return nil, err
	}
	if int64(size) > reader.remaining-reserved {
		return nil, ErrFrameTooLarge
	}
	data := make([]byte, size)
	return data, reader.readInto(data)
}

func (reader *frameReader) readHashes(limit uint32) ([][32]byte, error) {
	count, err := reader.readCount(limit, sha256.Size)
	if err != nil {
		return nil, err
	}
	hashes := make([][32]byte, count)
	for index := range hashes {
		if err := reader.readInto(hashes[index][:]); err != nil {
			return nil, err
		}
	}
	return hashes, nil
}
