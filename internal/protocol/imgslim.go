package protocol

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"sync"
)

const (
	MaxSlimSide    = 1400
	SlimPNGMin     = 100 * 1024
	SlimJPEGMin    = 140 * 1024
	SlimJPEGQual   = 78
	BlobMarkerHead = "__AGY_BLOB_SHA256__:"
)

var canonicalInlineBase64 = base64.StdEncoding.Strict()

type slimResult struct {
	mime string
	raw  []byte
}

// SlimCache caches deterministic image conversions keyed by original image SHA-256
// and a secondary base64-key index keyed by sha256(slimBit || mime || 0x00 || b64data).
type SlimCache struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	ll       *list.List
	items    map[[32]byte]*list.Element
	b64Index map[[32]byte]*list.Element
}

type slimNode struct {
	hasOrigKey bool
	key        [32]byte
	b64Keys    [][32]byte
	blobHash   [32]byte
	didSlim    bool
	res        slimResult
}

type slimCacheEntry struct {
	res      slimResult
	blobHash [32]byte
	didSlim  bool
}

func NewSlimCache(maxBytes int64) *SlimCache {
	return &SlimCache{
		maxBytes: maxBytes,
		ll:       list.New(),
		items:    make(map[[32]byte]*list.Element),
		b64Index: make(map[[32]byte]*list.Element),
	}
}

func (s *SlimCache) get(key [32]byte) (slimCacheEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[key]
	if !ok {
		return slimCacheEntry{}, false
	}
	s.ll.MoveToFront(el)
	nd := el.Value.(*slimNode)
	return slimCacheEntry{res: nd.res, blobHash: nd.blobHash, didSlim: nd.didSlim}, true
}

func (s *SlimCache) getB64(b64Key [32]byte) (slimCacheEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.b64Index[b64Key]
	if !ok {
		return slimCacheEntry{}, false
	}
	s.ll.MoveToFront(el)
	nd := el.Value.(*slimNode)
	return slimCacheEntry{res: nd.res, blobHash: nd.blobHash, didSlim: nd.didSlim}, true
}

func (s *SlimCache) attachB64(origKey, b64Key [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[origKey]
	if !ok {
		return
	}
	s.linkB64KeyLocked(el, b64Key)
	s.ll.MoveToFront(el)
}

func (s *SlimCache) linkB64KeyLocked(el *list.Element, b64Key [32]byte) {
	if prev, ok := s.b64Index[b64Key]; ok {
		if prev == el {
			return
		}
		pnd := prev.Value.(*slimNode)
		for i, k := range pnd.b64Keys {
			if k == b64Key {
				pnd.b64Keys = append(pnd.b64Keys[:i], pnd.b64Keys[i+1:]...)
				break
			}
		}
		if !pnd.hasOrigKey && len(pnd.b64Keys) == 0 {
			s.curBytes -= int64(len(pnd.res.raw))
			s.ll.Remove(prev)
		}
	}
	nd := el.Value.(*slimNode)
	for _, k := range nd.b64Keys {
		if k == b64Key {
			s.b64Index[b64Key] = el
			return
		}
	}
	nd.b64Keys = append(nd.b64Keys, b64Key)
	s.b64Index[b64Key] = el
}

func (s *SlimCache) unlinkAllB64KeysLocked(nd *slimNode, el *list.Element) {
	for _, bk := range nd.b64Keys {
		if cur, ok := s.b64Index[bk]; ok && cur == el {
			delete(s.b64Index, bk)
		}
	}
	nd.b64Keys = nd.b64Keys[:0]
}

func (s *SlimCache) evictLocked() {
	for s.curBytes > s.maxBytes && s.ll.Len() > 0 {
		back := s.ll.Back()
		nd := back.Value.(*slimNode)
		if nd.hasOrigKey {
			delete(s.items, nd.key)
		}
		s.unlinkAllB64KeysLocked(nd, back)
		s.curBytes -= int64(len(nd.res.raw))
		s.ll.Remove(back)
	}
}

func (s *SlimCache) put(key, b64Key [32]byte, res slimResult, blobHash [32]byte, didSlim bool) {
	if int64(len(res.raw)) > s.maxBytes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		old := el.Value.(*slimNode)
		if old.didSlim != didSlim || old.res.mime != res.mime || !bytes.Equal(old.res.raw, res.raw) {
			s.unlinkAllB64KeysLocked(old, el)
		}
		s.curBytes -= int64(len(old.res.raw))
		old.res = res
		old.blobHash = blobHash
		old.didSlim = didSlim
		s.curBytes += int64(len(res.raw))
		s.linkB64KeyLocked(el, b64Key)
		s.ll.MoveToFront(el)
	} else {
		nd := &slimNode{
			hasOrigKey: true,
			key:        key,
			blobHash:   blobHash,
			didSlim:    didSlim,
			res:        res,
		}
		el := s.ll.PushFront(nd)
		s.items[key] = el
		s.linkB64KeyLocked(el, b64Key)
		s.curBytes += int64(len(res.raw))
	}
	s.evictLocked()
}

func (s *SlimCache) putB64(b64Key [32]byte, res slimResult, blobHash [32]byte, didSlim bool) {
	if int64(len(res.raw)) > s.maxBytes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.b64Index[b64Key]; ok {
		old := el.Value.(*slimNode)
		if !old.hasOrigKey {
			s.curBytes -= int64(len(old.res.raw))
			old.res = res
			old.blobHash = blobHash
			old.didSlim = didSlim
			s.curBytes += int64(len(res.raw))
		}
		s.ll.MoveToFront(el)
	} else {
		nd := &slimNode{
			blobHash: blobHash,
			didSlim:  didSlim,
			res:      res,
		}
		el := s.ll.PushFront(nd)
		s.linkB64KeyLocked(el, b64Key)
		s.curBytes += int64(len(res.raw))
	}
	s.evictLocked()
}

func computeOrigKey(mime string, raw []byte) [32]byte {
	var sep [1]byte
	h := sha256.New()
	_, _ = io.WriteString(h, mime)
	h.Write(sep[:])
	h.Write(raw)
	var key [32]byte
	h.Sum(key[:0])
	return key
}

func computeB64Key(slimImages bool, mimeVal, dataVal []byte) [32]byte {
	var slimBit [1]byte
	if slimImages {
		slimBit[0] = 1
	}
	var sep [1]byte
	h := sha256.New()
	h.Write(slimBit[:])
	h.Write(mimeVal)
	h.Write(sep[:])
	h.Write(dataVal)
	var key [32]byte
	h.Sum(key[:0])
	return key
}

type BlobPart struct {
	Hash [32]byte
	Data []byte
}

// ExtractAndSlimInlineImages scans JSON for inlineData/inline_data base64 media payloads,
// unpacks base64 into binary BlobParts (saving ~25% immediately), and optionally slims
// oversized PNG (>100KB) and JPEG (>140KB) images deterministically in satellite mode.
func ExtractAndSlimInlineImages(jsonBytes []byte, slimImages bool, cache *SlimCache) ([]byte, []BlobPart, int, error) {
	if len(jsonBytes) == 0 || !bytes.Contains(jsonBytes, []byte("inline")) {
		return jsonBytes, nil, 0, nil
	}

	var out bytes.Buffer
	growHint := len(jsonBytes) / 2
	if growHint > 64*1024 {
		growHint = 64 * 1024
	}
	out.Grow(growHint)
	var blobs []BlobPart
	seen := make(map[[32]byte]struct{})
	slimmed := 0

	i := 0
	n := len(jsonBytes)
	for i < n {
		idx := findNextInlineObject(jsonBytes, i)
		if idx < 0 {
			out.Write(jsonBytes[i:])
			break
		}
		objStart := findObjectStart(jsonBytes, idx)
		if objStart < i {
			out.Write(jsonBytes[i : idx+1])
			i = idx + 1
			continue
		}
		objEnd := findObjectEnd(jsonBytes, objStart)
		if objEnd < 0 {
			out.Write(jsonBytes[i:])
			break
		}

		out.Write(jsonBytes[i:objStart])
		objSlice := jsonBytes[objStart : objEnd+1]

		newObj, blob, didSlim, ok := transformInlineObj(objSlice, slimImages, cache)
		if !ok {
			out.Write(objSlice)
		} else {
			out.Write(newObj)
			if didSlim {
				slimmed++
			}
			if _, exists := seen[blob.Hash]; !exists {
				seen[blob.Hash] = struct{}{}
				blobs = append(blobs, blob)
			}
		}
		i = objEnd + 1
	}

	return out.Bytes(), blobs, slimmed, nil
}

func findNextInlineObject(body []byte, from int) int {
	const prefix = `"inline`
	for from < len(body) {
		next := bytes.Index(body[from:], []byte(prefix))
		if next < 0 {
			return -1
		}
		start := from + next
		from = start + len(prefix)
		if bytes.HasPrefix(body[from:], []byte(`Data"`)) || bytes.HasPrefix(body[from:], []byte(`_data"`)) {
			return start
		}
	}
	return -1
}

func findObjectStart(b []byte, keyIdx int) int {
	j := keyIdx + len(`"inlineData"`)
	if keyIdx+len(`"inline_data"`) <= len(b) && string(b[keyIdx:keyIdx+len(`"inline_data"`)]) == `"inline_data"` {
		j = keyIdx + len(`"inline_data"`)
	}
	for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\r' || b[j] == '\n') {
		j++
	}
	if j >= len(b) || b[j] != ':' {
		return -1
	}
	j++
	for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\r' || b[j] == '\n') {
		j++
	}
	if j >= len(b) || b[j] != '{' {
		return -1
	}
	return j
}

func findObjectEnd(b []byte, openBrace int) int {
	depth := 0
	for k := openBrace; k < len(b); k++ {
		switch b[k] {
		case '"':
			end := skipJSONString(b, k)
			if end < 0 {
				return -1
			}
			k = end
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return k
			}
		}
	}
	return -1
}

func transformInlineObj(obj []byte, slimImages bool, cache *SlimCache) ([]byte, BlobPart, bool, bool) {
	mimeKey, mimeVal, mimeValStart, mimeValEnd := findStringField(obj, "mimeType", "mime_type")
	dataKey, dataVal, dataValStart, dataValEnd := findStringField(obj, "data", "")
	if mimeKey == "" || dataKey == "" || len(dataVal) < 256 || len(dataVal)%4 != 0 {
		return nil, BlobPart{}, false, false
	}

	var newMime string
	var raw []byte
	var bh [32]byte
	didSlim := false
	var b64Key [32]byte

	if cache != nil {
		b64Key = computeB64Key(slimImages, mimeVal, dataVal)
		if cached, ok := cache.getB64(b64Key); ok {
			newMime = cached.res.mime
			raw = cached.res.raw
			bh = cached.blobHash
			didSlim = cached.didSlim
			goto buildMarker
		}
	}

	{
		raw = make([]byte, canonicalInlineBase64.DecodedLen(len(dataVal)))
		decodedLen, err := canonicalInlineBase64.Decode(raw, dataVal)
		if err != nil || canonicalInlineBase64.EncodedLen(decodedLen) != len(dataVal) {
			return nil, BlobPart{}, false, false
		}
		raw = raw[:decodedLen]

		newMime = string(mimeVal)
		isPNG := newMime == "image/png" && len(raw) > SlimPNGMin
		isJPEG := (newMime == "image/jpeg" || newMime == "image/jpg") && len(raw) > SlimJPEGMin

		if slimImages && (isPNG || isJPEG) && !jpegHasExif(raw) {
			origHash := computeOrigKey(newMime, raw)
			if cache != nil {
				if cached, ok := cache.get(origHash); ok {
					if cached.res.mime != newMime || !bytes.Equal(cached.res.raw, raw) {
						didSlim = true
					}
					if didSlim == cached.didSlim {
						cache.attachB64(origHash, b64Key)
					}
					newMime = cached.res.mime
					raw = cached.res.raw
					bh = cached.blobHash
					goto buildMarker
				}
			}
			if conv, ok := slimImageToJPEG(raw, isPNG); ok && len(conv) < (len(raw)*72)/100 {
				res := slimResult{mime: "image/jpeg", raw: conv}
				bh = sha256.Sum256(conv)
				didSlim = true
				if cache != nil {
					cache.put(origHash, b64Key, res, bh, true)
				}
				newMime = res.mime
				raw = res.raw
				goto buildMarker
			}
			bh = sha256.Sum256(raw)
			if cache != nil {
				cache.put(origHash, b64Key, slimResult{mime: newMime, raw: raw}, bh, false)
			}
			goto buildMarker
		}

		bh = sha256.Sum256(raw)
		if cache != nil {
			cache.putB64(b64Key, slimResult{mime: newMime, raw: raw}, bh, false)
		}
	}

buildMarker:
	marker := BlobMarkerHead + hex32(bh)

	var nb bytes.Buffer
	nb.Grow(len(newMime) + len(marker) + 64)
	if mimeValStart < dataValStart {
		nb.Write(obj[:mimeValStart])
		nb.WriteString(newMime)
		nb.Write(obj[mimeValEnd:dataValStart])
		nb.WriteString(marker)
		nb.Write(obj[dataValEnd:])
	} else {
		nb.Write(obj[:dataValStart])
		nb.WriteString(marker)
		nb.Write(obj[dataValEnd:mimeValStart])
		nb.WriteString(newMime)
		nb.Write(obj[mimeValEnd:])
	}
	return nb.Bytes(), BlobPart{Hash: bh, Data: raw}, didSlim, true
}

func findStringField(obj []byte, name1, name2 string) (key string, val []byte, valStart, valEnd int) {
	depth := 0
	i := 0
	n := len(obj)
	for i < n {
		ch := obj[i]
		if ch == '{' {
			depth++
			i++
			continue
		}
		if ch == '}' {
			depth--
			i++
			continue
		}
		if ch == '"' && depth == 1 {
			ks := i + 1
			ke := skipJSONString(obj, i)
			if ke < 0 {
				return "", nil, 0, 0
			}
			k := string(obj[ks:ke])
			j := ke + 1
			for j < n && (obj[j] == ' ' || obj[j] == '\t' || obj[j] == '\r' || obj[j] == '\n') {
				j++
			}
			if j < n && obj[j] == ':' {
				j++
				for j < n && (obj[j] == ' ' || obj[j] == '\t' || obj[j] == '\r' || obj[j] == '\n') {
					j++
				}
				if j < n && obj[j] == '"' && (k == name1 || (name2 != "" && k == name2)) {
					vs := j + 1
					ve := skipJSONString(obj, j)
					if ve >= vs {
						return k, obj[vs:ve], vs, ve
					}
				}
			}
			i = ke + 1
			continue
		}
		i++
	}
	return "", nil, 0, 0
}

func skipJSONString(b []byte, openQuote int) int {
	for k := openQuote + 1; k < len(b); {
		q := bytes.IndexByte(b[k:], '"')
		if q < 0 {
			return -1
		}
		bs := bytes.IndexByte(b[k:k+q], '\\')
		if bs < 0 {
			return k + q
		}
		k += bs + 2
	}
	return -1
}

const fullBlobMarkerLen = len(BlobMarkerHead) + 64

type bodySegment struct {
	raw  []byte
	blob []byte
}

// ReconstructedBody streams a reconstructed payload directly from immutable text/blob
// chunks without materializing a contiguous multi-megabyte JSON buffer in RAM.
type ReconstructedBody struct {
	segments []bodySegment
	TotalLen int64
}

func (b *ReconstructedBody) NewReader() io.ReadCloser {
	if b == nil || b.TotalLen == 0 {
		return io.NopCloser(bytes.NewReader(nil))
	}
	return &bodySegmentReader{segments: b.segments}
}

func (b *ReconstructedBody) Bytes() []byte {
	if b == nil || b.TotalLen == 0 {
		return nil
	}
	out := make([]byte, b.TotalLen)
	off := 0
	for _, seg := range b.segments {
		if len(seg.blob) == 0 {
			off += copy(out[off:], seg.raw)
			continue
		}
		encLen := base64.StdEncoding.EncodedLen(len(seg.blob))
		base64.StdEncoding.Encode(out[off:off+encLen], seg.blob)
		off += encLen
	}
	return out[:off]
}

type bodySegmentReader struct {
	mu       sync.Mutex
	segments []bodySegment
	idx      int
	off      int
	b64Buf   []byte
	b64Start int
	b64End   int
}

func (r *bodySegmentReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.segments = nil
	r.b64Buf = nil
	r.b64Start = 0
	r.b64End = 0
	return nil
}

func (r *bodySegmentReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	const rawBlobChunk = 12 * 1024 // divisible by 3 -> exact 16KB Base64 without mid-stream padding
	total := 0
	for len(p) > 0 {
		if r.b64Start < r.b64End {
			n := copy(p, r.b64Buf[r.b64Start:r.b64End])
			r.b64Start += n
			total += n
			p = p[n:]
			continue
		}
		if r.idx >= len(r.segments) {
			if total > 0 {
				return total, nil
			}
			return 0, io.EOF
		}
		seg := r.segments[r.idx]
		if len(seg.blob) == 0 {
			n := copy(p, seg.raw[r.off:])
			r.off += n
			total += n
			p = p[n:]
			if r.off >= len(seg.raw) {
				r.idx++
				r.off = 0
			}
			continue
		}
		if r.b64Buf == nil {
			r.b64Buf = make([]byte, base64.StdEncoding.EncodedLen(rawBlobChunk))
		}
		rem := len(seg.blob) - r.off
		if rem > rawBlobChunk {
			rem = rawBlobChunk
		}
		encLen := base64.StdEncoding.EncodedLen(rem)
		base64.StdEncoding.Encode(r.b64Buf[:encLen], seg.blob[r.off:r.off+rem])
		r.off += rem
		if r.off >= len(seg.blob) {
			r.idx++
			r.off = 0
		}
		r.b64Start = 0
		r.b64End = encLen
	}
	return total, nil
}

func longestMarkerPrefixSuffix(b []byte, marker []byte) int {
	maxK := len(marker) - 1
	if len(b) < maxK {
		maxK = len(b)
	}
	for k := maxK; k > 0; k-- {
		if bytes.Equal(b[len(b)-k:], marker[:k]) {
			return k
		}
	}
	return 0
}

// BuildReconstructedBody scans text chunks in-place (handling blob markers that straddle
// FastCDC chunk boundaries) and returns a zero-copy streaming ReconstructedBody with exact TotalLen.
func BuildReconstructedBody(textParts [][]byte, lookup func([32]byte) ([]byte, bool)) (*ReconstructedBody, [][32]byte) {
	marker := []byte(BlobMarkerHead)
	body := &ReconstructedBody{
		segments: make([]bodySegment, 0, len(textParts)),
	}
	var missing [][32]byte
	seenMissing := make(map[[32]byte]struct{})
	addMissing := func(h [32]byte) {
		if _, dup := seenMissing[h]; !dup {
			seenMissing[h] = struct{}{}
			missing = append(missing, h)
		}
	}
	emitRaw := func(b []byte, clone bool) {
		if len(b) == 0 {
			return
		}
		if clone {
			b = append([]byte(nil), b...)
		}
		body.segments = append(body.segments, bodySegment{raw: b})
		body.TotalLen += int64(len(b))
	}

	var pending []byte
	for _, part := range textParts {
		if len(part) == 0 {
			continue
		}
		for len(pending) > 0 && len(part) > 0 {
			take := fullBlobMarkerLen
			if take > len(part) {
				take = len(part)
			}
			bridge := make([]byte, 0, len(pending)+take)
			bridge = append(bridge, pending...)
			bridge = append(bridge, part[:take]...)
			part = part[take:]
			pending = nil

			pos := 0
			for pos < len(bridge) {
				rel := bytes.Index(bridge[pos:], marker)
				if rel < 0 {
					k := longestMarkerPrefixSuffix(bridge[pos:], marker)
					emitRaw(bridge[pos:len(bridge)-k], true)
					if k > 0 {
						pending = append([]byte(nil), bridge[len(bridge)-k:]...)
					}
					break
				}
				absPos := pos + rel
				emitRaw(bridge[pos:absPos], true)
				hexStart := absPos + len(marker)
				if hexStart+64 > len(bridge) {
					if len(part) > 0 {
						need := hexStart + 64 - len(bridge)
						if need > len(part) {
							need = len(part)
						}
						bridge = append(bridge, part[:need]...)
						part = part[need:]
						pos = absPos
						continue
					}
					pending = append([]byte(nil), bridge[absPos:]...)
					break
				}
				if h, ok := parseHex32(bridge[hexStart : hexStart+64]); ok {
					if raw, found := lookup(h); found {
						if len(raw) > 0 {
							body.segments = append(body.segments, bodySegment{blob: raw})
							body.TotalLen += int64(base64.StdEncoding.EncodedLen(len(raw)))
						}
					} else {
						addMissing(h)
					}
					pos = hexStart + 64
				} else {
					emitRaw(bridge[absPos:hexStart], true)
					pos = hexStart
				}
			}
		}
		if len(part) == 0 {
			continue
		}

		pos := 0
		for pos < len(part) {
			rel := bytes.Index(part[pos:], marker)
			if rel < 0 {
				k := longestMarkerPrefixSuffix(part[pos:], marker)
				emitRaw(part[pos:len(part)-k], false)
				if k > 0 {
					pending = append([]byte(nil), part[len(part)-k:]...)
				}
				break
			}
			absPos := pos + rel
			emitRaw(part[pos:absPos], false)
			hexStart := absPos + len(marker)
			if hexStart+64 > len(part) {
				pending = append([]byte(nil), part[absPos:]...)
				break
			}
			if h, ok := parseHex32(part[hexStart : hexStart+64]); ok {
				if raw, found := lookup(h); found {
					if len(raw) > 0 {
						body.segments = append(body.segments, bodySegment{blob: raw})
						body.TotalLen += int64(base64.StdEncoding.EncodedLen(len(raw)))
					}
				} else {
					addMissing(h)
				}
				pos = hexStart + 64
			} else {
				emitRaw(part[absPos:hexStart], false)
				pos = hexStart
			}
		}
	}
	emitRaw(pending, true)
	return body, missing
}

// RestoreBlobs replaces blob SHA-256 markers inside transformed JSON
// back with Base64-encoded binary data from lookup using exact-size allocation.
func RestoreBlobs(jsonBytes []byte, lookup func([32]byte) ([]byte, bool)) ([]byte, [][32]byte, error) {
	marker := []byte(BlobMarkerHead)
	if !bytes.Contains(jsonBytes, marker) {
		return jsonBytes, nil, nil
	}
	body, missing := BuildReconstructedBody([][]byte{jsonBytes}, lookup)
	if len(missing) > 0 {
		return nil, missing, nil
	}
	return body.Bytes(), nil, nil
}

func jpegHasExif(raw []byte) bool {
	return bytes.HasPrefix(raw, []byte("\xff\xd8")) && bytes.Contains(raw, []byte("Exif\x00\x00"))
}

func slimImageToJPEG(raw []byte, expectPNG bool) ([]byte, bool) {
	var img image.Image
	var err error
	if expectPNG {
		img, err = png.Decode(bytes.NewReader(raw))
	} else {
		img, err = jpeg.Decode(bytes.NewReader(raw))
	}
	if err != nil {
		// Fallback to generic decode
		img, _, err = image.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, false
		}
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, false
	}

	var dst *image.RGBA
	maxDim := w
	if h > maxDim {
		maxDim = h
	}
	if maxDim > MaxSlimSide {
		nw := w * MaxSlimSide / maxDim
		nh := h * MaxSlimSide / maxDim
		if nw < 1 {
			nw = 1
		}
		if nh < 1 {
			nh = 1
		}
		dst = resizeBilinearOverWhite(img, nw, nh)
	} else {
		dst = flattenOverWhite(img)
	}

	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: SlimJPEGQual}); err != nil {
		return nil, false
	}
	return out.Bytes(), true
}

func flattenOverWhite(src image.Image) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	switch s := src.(type) {
	case *image.RGBA:
		for y := 0; y < h; y++ {
			so := y * s.Stride
			do := y * dst.Stride
			for x := 0; x < w; x++ {
				sp := so + x*4
				dp := do + x*4
				c := blendWhiteRGBA(s.Pix[sp], s.Pix[sp+1], s.Pix[sp+2], s.Pix[sp+3])
				dst.Pix[dp] = c.R
				dst.Pix[dp+1] = c.G
				dst.Pix[dp+2] = c.B
				dst.Pix[dp+3] = c.A
			}
		}
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			so := y * s.Stride
			do := y * dst.Stride
			for x := 0; x < w; x++ {
				sp := so + x*4
				dp := do + x*4
				c := blendWhiteNRGBA(s.Pix[sp], s.Pix[sp+1], s.Pix[sp+2], s.Pix[sp+3])
				dst.Pix[dp] = c.R
				dst.Pix[dp+1] = c.G
				dst.Pix[dp+2] = c.B
				dst.Pix[dp+3] = c.A
			}
		}
	case *image.YCbCr:
		minX, minY := b.Min.X, b.Min.Y
		for y := 0; y < h; y++ {
			sy := minY + y
			do := y * dst.Stride
			for x := 0; x < w; x++ {
				sx := minX + x
				yi := s.YOffset(sx, sy)
				ci := s.COffset(sx, sy)
				r, g, bl := color.YCbCrToRGB(s.Y[yi], s.Cb[ci], s.Cr[ci])
				dp := do + x*4
				dst.Pix[dp] = r
				dst.Pix[dp+1] = g
				dst.Pix[dp+2] = bl
				dst.Pix[dp+3] = 255
			}
		}
	default:
		for y := 0; y < h; y++ {
			do := y * dst.Stride
			for x := 0; x < w; x++ {
				c := blendWhite(src.At(b.Min.X+x, b.Min.Y+y))
				dp := do + x*4
				dst.Pix[dp] = c.R
				dst.Pix[dp+1] = c.G
				dst.Pix[dp+2] = c.B
				dst.Pix[dp+3] = c.A
			}
		}
	}
	return dst
}

func resizeBilinearOverWhite(src image.Image, nw, nh int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	x0s := make([]int, nw)
	x1s := make([]int, nw)
	fxs := make([]float64, nw)
	swm1 := float64(sw - 1)
	nwm1 := float64(max1(nw - 1))
	for x := 0; x < nw; x++ {
		sx := float64(x) * swm1 / nwm1
		x0 := int(sx)
		x1 := x0 + 1
		if x1 >= sw {
			x1 = sw - 1
		}
		x0s[x] = x0
		x1s[x] = x1
		fxs[x] = sx - float64(x0)
	}
	shm1 := float64(sh - 1)
	nhm1 := float64(max1(nh - 1))

	switch s := src.(type) {
	case *image.RGBA:
		for y := 0; y < nh; y++ {
			sy := float64(y) * shm1 / nhm1
			y0 := int(sy)
			y1 := y0 + 1
			if y1 >= sh {
				y1 = sh - 1
			}
			fy := sy - float64(y0)
			r0 := y0 * s.Stride
			r1 := y1 * s.Stride
			do := y * dst.Stride
			for x := 0; x < nw; x++ {
				fx := fxs[x]
				ox0 := x0s[x] * 4
				ox1 := x1s[x] * 4
				p00, p10 := r0+ox0, r0+ox1
				p01, p11 := r1+ox0, r1+ox1
				c00 := blendWhiteRGBA(s.Pix[p00], s.Pix[p00+1], s.Pix[p00+2], s.Pix[p00+3])
				c10 := blendWhiteRGBA(s.Pix[p10], s.Pix[p10+1], s.Pix[p10+2], s.Pix[p10+3])
				c01 := blendWhiteRGBA(s.Pix[p01], s.Pix[p01+1], s.Pix[p01+2], s.Pix[p01+3])
				c11 := blendWhiteRGBA(s.Pix[p11], s.Pix[p11+1], s.Pix[p11+2], s.Pix[p11+3])
				dp := do + x*4
				dst.Pix[dp] = bilerp(c00.R, c10.R, c01.R, c11.R, fx, fy)
				dst.Pix[dp+1] = bilerp(c00.G, c10.G, c01.G, c11.G, fx, fy)
				dst.Pix[dp+2] = bilerp(c00.B, c10.B, c01.B, c11.B, fx, fy)
				dst.Pix[dp+3] = 255
			}
		}
	case *image.NRGBA:
		for y := 0; y < nh; y++ {
			sy := float64(y) * shm1 / nhm1
			y0 := int(sy)
			y1 := y0 + 1
			if y1 >= sh {
				y1 = sh - 1
			}
			fy := sy - float64(y0)
			r0 := y0 * s.Stride
			r1 := y1 * s.Stride
			do := y * dst.Stride
			for x := 0; x < nw; x++ {
				fx := fxs[x]
				ox0 := x0s[x] * 4
				ox1 := x1s[x] * 4
				p00, p10 := r0+ox0, r0+ox1
				p01, p11 := r1+ox0, r1+ox1
				c00 := blendWhiteNRGBA(s.Pix[p00], s.Pix[p00+1], s.Pix[p00+2], s.Pix[p00+3])
				c10 := blendWhiteNRGBA(s.Pix[p10], s.Pix[p10+1], s.Pix[p10+2], s.Pix[p10+3])
				c01 := blendWhiteNRGBA(s.Pix[p01], s.Pix[p01+1], s.Pix[p01+2], s.Pix[p01+3])
				c11 := blendWhiteNRGBA(s.Pix[p11], s.Pix[p11+1], s.Pix[p11+2], s.Pix[p11+3])
				dp := do + x*4
				dst.Pix[dp] = bilerp(c00.R, c10.R, c01.R, c11.R, fx, fy)
				dst.Pix[dp+1] = bilerp(c00.G, c10.G, c01.G, c11.G, fx, fy)
				dst.Pix[dp+2] = bilerp(c00.B, c10.B, c01.B, c11.B, fx, fy)
				dst.Pix[dp+3] = 255
			}
		}
	case *image.YCbCr:
		minX, minY := b.Min.X, b.Min.Y
		for y := 0; y < nh; y++ {
			sy := float64(y) * shm1 / nhm1
			y0 := int(sy)
			y1 := y0 + 1
			if y1 >= sh {
				y1 = sh - 1
			}
			fy := sy - float64(y0)
			sy0, sy1 := minY+y0, minY+y1
			do := y * dst.Stride
			for x := 0; x < nw; x++ {
				fx := fxs[x]
				sx0, sx1 := minX+x0s[x], minX+x1s[x]
				yi00, ci00 := s.YOffset(sx0, sy0), s.COffset(sx0, sy0)
				yi10, ci10 := s.YOffset(sx1, sy0), s.COffset(sx1, sy0)
				yi01, ci01 := s.YOffset(sx0, sy1), s.COffset(sx0, sy1)
				yi11, ci11 := s.YOffset(sx1, sy1), s.COffset(sx1, sy1)
				r00, g00, b00 := color.YCbCrToRGB(s.Y[yi00], s.Cb[ci00], s.Cr[ci00])
				r10, g10, b10 := color.YCbCrToRGB(s.Y[yi10], s.Cb[ci10], s.Cr[ci10])
				r01, g01, b01 := color.YCbCrToRGB(s.Y[yi01], s.Cb[ci01], s.Cr[ci01])
				r11, g11, b11 := color.YCbCrToRGB(s.Y[yi11], s.Cb[ci11], s.Cr[ci11])
				dp := do + x*4
				dst.Pix[dp] = bilerp(r00, r10, r01, r11, fx, fy)
				dst.Pix[dp+1] = bilerp(g00, g10, g01, g11, fx, fy)
				dst.Pix[dp+2] = bilerp(b00, b10, b01, b11, fx, fy)
				dst.Pix[dp+3] = 255
			}
		}
	default:
		for y := 0; y < nh; y++ {
			sy := float64(y) * shm1 / nhm1
			y0 := int(sy)
			y1 := y0 + 1
			if y1 >= sh {
				y1 = sh - 1
			}
			fy := sy - float64(y0)
			do := y * dst.Stride
			for x := 0; x < nw; x++ {
				x0 := x0s[x]
				x1 := x1s[x]
				fx := fxs[x]
				c00 := blendWhite(src.At(b.Min.X+x0, b.Min.Y+y0))
				c10 := blendWhite(src.At(b.Min.X+x1, b.Min.Y+y0))
				c01 := blendWhite(src.At(b.Min.X+x0, b.Min.Y+y1))
				c11 := blendWhite(src.At(b.Min.X+x1, b.Min.Y+y1))
				dp := do + x*4
				dst.Pix[dp] = bilerp(c00.R, c10.R, c01.R, c11.R, fx, fy)
				dst.Pix[dp+1] = bilerp(c00.G, c10.G, c01.G, c11.G, fx, fy)
				dst.Pix[dp+2] = bilerp(c00.B, c10.B, c01.B, c11.B, fx, fy)
				dst.Pix[dp+3] = 255
			}
		}
	}
	return dst
}

func max1(v int) int {
	if v <= 0 {
		return 1
	}
	return v
}

func blendWhiteRGBA(r, g, b, a uint8) color.RGBA {
	if a == 255 {
		return color.RGBA{R: r, G: g, B: b, A: 255}
	}
	if a == 0 {
		return color.RGBA{R: 255, G: 255, B: 255, A: 255}
	}
	invA := uint32(0xffff) - uint32(a)*0x101
	return color.RGBA{
		R: uint8((uint32(r)*0x101 + invA) >> 8),
		G: uint8((uint32(g)*0x101 + invA) >> 8),
		B: uint8((uint32(b)*0x101 + invA) >> 8),
		A: 255,
	}
}

func blendWhiteNRGBA(r, g, b, a uint8) color.RGBA {
	if a == 255 {
		return color.RGBA{R: r, G: g, B: b, A: 255}
	}
	if a == 0 {
		return color.RGBA{R: 255, G: 255, B: 255, A: 255}
	}
	a32 := uint32(a)
	r16 := (uint32(r) * 0x101 * a32) / 0xff
	g16 := (uint32(g) * 0x101 * a32) / 0xff
	b16 := (uint32(b) * 0x101 * a32) / 0xff
	invA := uint32(0xffff) - a32*0x101
	return color.RGBA{
		R: uint8((r16 + invA) >> 8),
		G: uint8((g16 + invA) >> 8),
		B: uint8((b16 + invA) >> 8),
		A: 255,
	}
}

func blendWhite(c color.Color) color.RGBA {
	r16, g16, b16, a16 := c.RGBA()
	if a16 == 0xffff {
		return color.RGBA{R: uint8(r16 >> 8), G: uint8(g16 >> 8), B: uint8(b16 >> 8), A: 255}
	}
	if a16 == 0 {
		return color.RGBA{R: 255, G: 255, B: 255, A: 255}
	}
	invA := 0xffff - a16
	return color.RGBA{
		R: uint8((r16 + invA) >> 8),
		G: uint8((g16 + invA) >> 8),
		B: uint8((b16 + invA) >> 8),
		A: 255,
	}
}

func bilerp(c00, c10, c01, c11 uint8, fx, fy float64) uint8 {
	top := float64(c00)*(1-fx) + float64(c10)*fx
	bot := float64(c01)*(1-fx) + float64(c11)*fx
	val := top*(1-fy) + bot*fy
	if val < 0 {
		return 0
	}
	if val > 255 {
		return 255
	}
	return uint8(val + 0.5)
}

func hex32(h [32]byte) string {
	const hexchars = "0123456789abcdef"
	var out [64]byte
	for i, v := range h {
		out[i*2] = hexchars[v>>4]
		out[i*2+1] = hexchars[v&0x0f]
	}
	return string(out[:])
}

func parseHex32(b []byte) ([32]byte, bool) {
	var h [32]byte
	if len(b) != 64 {
		return h, false
	}
	for i := 0; i < 32; i++ {
		hi, ok1 := unhex(b[i*2])
		lo, ok2 := unhex(b[i*2+1])
		if !ok1 || !ok2 {
			return h, false
		}
		h[i] = (hi << 4) | lo
	}
	return h, true
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
