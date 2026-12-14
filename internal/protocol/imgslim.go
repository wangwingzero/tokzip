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

// SlimCache caches deterministic image conversions keyed by original image SHA-256.
type SlimCache struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	ll       *list.List
	items    map[[32]byte]*list.Element
}

type slimNode struct {
	key [32]byte
	res slimResult
}

func NewSlimCache(maxBytes int64) *SlimCache {
	return &SlimCache{
		maxBytes: maxBytes,
		ll:       list.New(),
		items:    make(map[[32]byte]*list.Element),
	}
}

func (s *SlimCache) get(key [32]byte) (slimResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[key]
	if !ok {
		return slimResult{}, false
	}
	s.ll.MoveToFront(el)
	return el.Value.(*slimNode).res, true
}

func (s *SlimCache) put(key [32]byte, res slimResult) {
	if int64(len(res.raw)) > s.maxBytes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		old := el.Value.(*slimNode)
		s.curBytes -= int64(len(old.res.raw))
		old.res = res
		s.curBytes += int64(len(res.raw))
		s.ll.MoveToFront(el)
	} else {
		el := s.ll.PushFront(&slimNode{key: key, res: res})
		s.items[key] = el
		s.curBytes += int64(len(res.raw))
	}
	for s.curBytes > s.maxBytes && s.ll.Len() > 0 {
		back := s.ll.Back()
		nd := back.Value.(*slimNode)
		delete(s.items, nd.key)
		s.curBytes -= int64(len(nd.res.raw))
		s.ll.Remove(back)
	}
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
	out.Grow(len(jsonBytes) / 2)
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
	inStr := false
	esc := false
	for k := openBrace; k < len(b); k++ {
		ch := b[k]
		if inStr {
			if esc {
				esc = false
			} else if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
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

	raw := make([]byte, canonicalInlineBase64.DecodedLen(len(dataVal)))
	decodedLen, err := canonicalInlineBase64.Decode(raw, dataVal)
	if err != nil || canonicalInlineBase64.EncodedLen(decodedLen) != len(dataVal) {
		return nil, BlobPart{}, false, false
	}
	raw = raw[:decodedLen]

	newMime := string(mimeVal)
	didSlim := false
	isPNG := newMime == "image/png" && len(raw) > SlimPNGMin
	isJPEG := (newMime == "image/jpeg" || newMime == "image/jpg") && len(raw) > SlimJPEGMin

	if slimImages && (isPNG || isJPEG) && !jpegHasExif(raw) {
		origHash := sha256.Sum256(raw)
		if cache != nil {
			if cached, ok := cache.get(origHash); ok {
				if cached.mime != newMime || !bytes.Equal(cached.raw, raw) {
					didSlim = true
				}
				newMime = cached.mime
				raw = cached.raw
				goto buildMarker
			}
		}
		if conv, ok := slimImageToJPEG(raw, isPNG); ok && len(conv) < (len(raw)*72)/100 {
			res := slimResult{mime: "image/jpeg", raw: conv}
			if cache != nil {
				cache.put(origHash, res)
			}
			newMime = res.mime
			raw = res.raw
			didSlim = true
		} else if cache != nil {
			cache.put(origHash, slimResult{mime: newMime, raw: raw})
		}
	}

buildMarker:
	bh := sha256.Sum256(raw)
	marker := BlobMarkerHead + hex32(bh)

	var nb bytes.Buffer
	nb.Grow(len(mimeVal) + len(marker) + 64)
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
	esc := false
	for k := openQuote + 1; k < len(b); k++ {
		if esc {
			esc = false
			continue
		}
		if b[k] == '\\' {
			esc = true
			continue
		}
		if b[k] == '"' {
			return k
		}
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
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dst.SetRGBA(x, y, blendWhite(src.At(b.Min.X+x, b.Min.Y+y)))
		}
	}
	return dst
}

func resizeBilinearOverWhite(src image.Image, nw, nh int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		sy := float64(y) * float64(sh-1) / float64(max1(nh-1))
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < nw; x++ {
			sx := float64(x) * float64(sw-1) / float64(max1(nw-1))
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			fx := sx - float64(x0)

			c00 := blendWhite(src.At(b.Min.X+x0, b.Min.Y+y0))
			c10 := blendWhite(src.At(b.Min.X+x1, b.Min.Y+y0))
			c01 := blendWhite(src.At(b.Min.X+x0, b.Min.Y+y1))
			c11 := blendWhite(src.At(b.Min.X+x1, b.Min.Y+y1))

			r := bilerp(c00.R, c10.R, c01.R, c11.R, fx, fy)
			g := bilerp(c00.G, c10.G, c01.G, c11.G, fx, fy)
			bl := bilerp(c00.B, c10.B, c01.B, c11.B, fx, fy)
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: bl, A: 255})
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
