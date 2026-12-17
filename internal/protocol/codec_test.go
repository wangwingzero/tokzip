package protocol

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	mathrand "math/rand/v2"
	"strings"
	"testing"
	"time"
)

func benchmarkNoise(width, height int) []byte {
	noise := make([]byte, width*height*3)
	seed := sha256.Sum256([]byte(fmt.Sprintf("tokzip:%dx%d", width, height)))
	_, _ = mathrand.NewChaCha8(seed).Read(noise)
	return noise
}

func makeLargeNoisyPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	noise := benchmarkNoise(w, h)
	idx := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			base := uint8(((x / 8) + (y / 8)) % 256)
			if y%32 < 4 && x%16 < 12 {
				base = 20
			}
			r := uint8((int(base) + int(noise[idx]%35)) & 0xff)
			g := uint8((int(base) + int(noise[idx+1]%35)) & 0xff)
			b := uint8((int(base) + int(noise[idx+2]%35)) & 0xff)
			idx += 3
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeLargeNoisyJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	noise := benchmarkNoise(w, h)
	idx := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			base := uint8(235 - ((x + y) % 20))
			r := uint8((int(base) + int(noise[idx]%18)) & 0xff)
			g := uint8((int(base) + int(noise[idx+1]%18)) & 0xff)
			b := uint8((int(base) + int(noise[idx+2]%18)) & 0xff)
			idx += 3
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 96}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeRealisticPayload(t *testing.T, imgs [][]byte, mime string, turnMsg string) []byte {
	t.Helper()
	para := strings.Repeat("分布式系统长上下文内容寻址去重与增量传输规范：通过 FastCDC 变长切块、Header 块级复用以及最长连续子段 Recipe 差分算法，在不修改上层语义的前提下消除多轮对话中的重复上传。", 3500)
	parts := make([]map[string]any, 0, len(imgs)+2)
	parts = append(parts, map[string]any{"text": para})
	for _, im := range imgs {
		parts = append(parts, map[string]any{
			"inlineData": map[string]any{
				"mimeType": mime,
				"data":     base64.StdEncoding.EncodeToString(im),
			},
		})
	}
	parts = append(parts, map[string]any{"text": turnMsg})

	doc := map[string]any{
		"model":   "gemini-test",
		"project": "demo-proj",
		"request": map[string]any{
			"contents": []any{
				map[string]any{
					"role":  "user",
					"parts": parts,
				},
			},
		},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMultiTurnFastCDCAndSlim(t *testing.T) {
	imgs := make([][]byte, 16)
	for i := range imgs {
		if i < 4 {
			imgs[i] = makeLargeNoisyPNG(t, 760+i*10, 580+i*10)
		} else {
			imgs[i] = imgs[i%4]
		}
	}

	turn1Raw := makeRealisticPayload(t, imgs, "image/png", "请审核第1轮架构设计文档")
	turn2Raw := makeRealisticPayload(t, imgs, "image/png", "请继续补充第2轮：针对并发调度模块和内存上限再写一条工程约束，保持简明。")
	if len(turn1Raw) < 4*1024*1024 {
		t.Fatalf("expected >4MB test payload, got %d bytes", len(turn1Raw))
	}

	serverCache := NewChunkCache(64*1024*1024, time.Hour)
	serverRecipes := NewRecipeCache(64, time.Hour)
	clientKnown := NewKnownSet(65536)
	clientRecipes := NewRecipeCache(64, time.Hour)
	slimCache := NewSlimCache(32 * 1024 * 1024)

	meta := RelayMeta{
		Method: "POST",
		Target: "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse",
		Headers: map[string][]string{
			"Content-Type":  {"application/json"},
			"Authorization": {"Bearer very-long-test-token-value-for-header-dedup-0123456789"},
		},
	}

	// Turn 1 in satellite mode (image slimming ON)
	prep1, err := PreparePayload(meta, turn1Raw, true, slimCache)
	if err != nil {
		t.Fatal(err)
	}
	frame1, sent1, st1, err := EncodeFrameV2(prep1, EncodeOptions{Known: clientKnown, KnownRecipes: clientRecipes})
	if err != nil {
		t.Fatal(err)
	}
	if st1.SlimmedImgs == 0 {
		t.Fatalf("expected at least 1 slimmed image, got 0")
	}
	if len(frame1) > len(turn1Raw)*30/100 {
		t.Fatalf("expected Turn 1 wire size <=30%% of raw (%d), got %d", len(turn1Raw), len(frame1))
	}
	t.Logf("Turn 1 (satellite v2): raw=%d B -> wire=%d B (slimmed=%d)",
		len(turn1Raw), len(frame1), st1.SlimmedImgs)

	_, body1, mr1, err := DecodeAndReconstructV2(frame1, serverCache, serverRecipes)
	if err != nil || mr1.BaseMissing || len(mr1.Missing) > 0 {
		t.Fatalf("decode turn 1 failed: err=%v mr=%+v", err, mr1)
	}
	for _, h := range sent1 {
		clientKnown.Mark(h)
	}
	clientRecipes.Put(prep1.TextRecipeID, prep1.TextRecipe)

	var parsed1 map[string]any
	if err := json.Unmarshal(body1, &parsed1); err != nil {
		t.Fatalf("reconstructed Turn 1 JSON invalid: %v", err)
	}

	// Turn 2 in satellite mode v2 (Recipe Prefix Delta + Header Dedup + FastCDC)
	prep2, err := PreparePayload(meta, turn2Raw, true, slimCache)
	if err != nil {
		t.Fatal(err)
	}
	frame2, sent2, st2, err := EncodeFrameV2(prep2, EncodeOptions{Known: clientKnown, KnownRecipes: clientRecipes})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Turn 2 (satellite v2): raw=%d B -> wire=%d B (hit=%d, new=%d, delta=%v, hdrDedup=%v)",
		len(turn2Raw), len(frame2), st2.ReusedChunks, st2.NewChunks, st2.RecipeDeltaHit, st2.HeaderDedupHit)
	if !st2.RecipeDeltaHit || !st2.HeaderDedupHit {
		t.Fatalf("expected both RecipeDeltaHit and HeaderDedupHit in Turn 2, got %+v", st2)
	}
	if len(frame2) >= 2048 {
		t.Fatalf("expected Turn 2 v2 delta frame <2KB, got %d bytes", len(frame2))
	}
	decMeta2, body2, mr2, err := DecodeAndReconstructV2(frame2, serverCache, serverRecipes)
	if err != nil || mr2.BaseMissing || len(mr2.Missing) > 0 {
		t.Fatalf("decode turn 2 failed: err=%v mr=%+v", err, mr2)
	}
	if len(decMeta2.Headers["Authorization"]) == 0 || decMeta2.Headers["Authorization"][0] != meta.Headers["Authorization"][0] {
		t.Fatalf("header dedup reconstruction mismatch: %+v", decMeta2.Headers)
	}
	for _, h := range sent2 {
		clientKnown.Mark(h)
	}
	clientRecipes.Put(prep2.TextRecipeID, prep2.TextRecipe)
	if !bytes.Contains(body2, []byte("针对并发调度模块和内存上限再写一条工程约束")) {
		t.Fatalf("Turn 2 message lost after reconstruction")
	}

	// Turn 3 after server full wipe (both ChunkCache AND RecipeCache cleared!) -> BaseMissing + chunk self-heal
	serverCache.Clear()
	serverRecipes.Clear()
	_, _, mr3, err := DecodeAndReconstructV2(frame2, serverCache, serverRecipes)
	if err != nil {
		t.Fatal(err)
	}
	if !mr3.BaseMissing {
		t.Fatalf("expected BaseMissing=true after server recipe cache wipe")
	}
	clientRecipes.Clear()
	if len(mr3.Missing) > 0 {
		clientKnown.Forget(mr3.Missing)
	}
	// Client retries with DisableDelta=true; server then returns full list of missing data chunks
	retryFrame1, _, _, err := EncodeFrameV2(prep2, EncodeOptions{Known: clientKnown, KnownRecipes: clientRecipes, ForcedMissing: mr3.Missing, DisableDelta: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _, mr3b, err := DecodeAndReconstructV2(retryFrame1, serverCache, serverRecipes)
	if err != nil {
		t.Fatal(err)
	}
	if mr3b.BaseMissing || len(mr3b.Missing) == 0 {
		t.Fatalf("expected missing data chunks on retry pass 2, got %+v", mr3b)
	}
	clientKnown.Forget(mr3b.Missing)
	healFrame, _, _, err := EncodeFrameV2(prep2, EncodeOptions{Known: clientKnown, KnownRecipes: clientRecipes, ForcedMissing: mr3b.Missing, DisableDelta: true})
	if err != nil {
		t.Fatal(err)
	}
	_, healedBody, mrAfter, err := DecodeAndReconstructV2(healFrame, serverCache, serverRecipes)
	if err != nil || mrAfter.BaseMissing || len(mrAfter.Missing) != 0 {
		t.Fatalf("self-heal decode failed: err=%v mr=%+v", err, mrAfter)
	}
	if !bytes.Equal(healedBody, body2) {
		t.Fatalf("healed body mismatch")
	}

	// Metered lossless verification
	meteredCache := NewChunkCache(64*1024*1024, time.Hour)
	meteredRecipes := NewRecipeCache(64, time.Hour)
	meteredKnown := NewKnownSet(65536)
	prepM, err := PreparePayload(meta, turn1Raw, false, slimCache)
	if err != nil {
		t.Fatal(err)
	}
	frameM, _, _, err := EncodeFrameV2(prepM, EncodeOptions{Known: meteredKnown})
	if err != nil {
		t.Fatal(err)
	}
	_, bodyM, mrM, err := DecodeAndReconstructV2(frameM, meteredCache, meteredRecipes)
	if err != nil || mrM.BaseMissing || len(mrM.Missing) != 0 {
		t.Fatalf("metered decode err=%v mr=%+v", err, mrM)
	}
	if !bytes.Equal(bodyM, turn1Raw) {
		t.Fatalf("metered lossless mode altered payload bytes! orig=%d got=%d", len(turn1Raw), len(bodyM))
	}
	t.Logf("Metered 100%% lossless byte-for-byte verified (%d bytes)", len(bodyM))
}

func TestOversizedJPEGSlimming(t *testing.T) {
	bigJPG := makeLargeNoisyJPEG(t, 2000, 1400)
	if len(bigJPG) <= SlimJPEGMin {
		t.Fatalf("expected >%dB test JPEG, got %dB", SlimJPEGMin, len(bigJPG))
	}
	payload := makeRealisticPayload(t, [][]byte{bigJPG}, "image/jpeg", "read jpeg")
	slimCache := NewSlimCache(16 * 1024 * 1024)
	meta := RelayMeta{Method: "POST", Target: "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent"}

	prep, err := PreparePayload(meta, payload, true, slimCache)
	if err != nil {
		t.Fatal(err)
	}
	if prep.SlimmedImgs != 1 {
		t.Fatalf("expected 1 slimmed JPEG, got %d", prep.SlimmedImgs)
	}
	frame, _, _, err := EncodeFrameV2(prep, EncodeOptions{Known: NewKnownSet(1000)})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("JPEG slimming: raw=%d B -> wire=%d B (origJPG=%d B)",
		len(payload), len(frame), len(bigJPG))
	if len(frame) >= len(payload)*50/100 {
		t.Fatalf("expected slimmed JPEG frame <50%% of raw payload (%d), got %d", len(payload), len(frame))
	}
}

func TestRecipeSubsliceDeltaWithChangingPrefix(t *testing.T) {
	// Real agent requests vary requestId / key order at chunk #0 on every turn.
	sharedMiddle := strings.Repeat("这是一个用于模拟长上下文连续段落的标准化工程基准测试文本片段，具有固定长度与唯一内容。\n", 20000)
	t1Raw := []byte(fmt.Sprintf(`{"requestId":"req-0001","model":"gemini-test","request":{"contents":[{"text":%q},{"text":"turn-1-tail"}]}}`, sharedMiddle))
	t2Raw := []byte(fmt.Sprintf(`{"model":"gemini-test","requestId":"req-9999-diff-prefix","request":{"contents":[{"text":%q},{"text":"turn-2-tail"}]}}`, sharedMiddle))

	sCache := NewChunkCache(32*1024*1024, time.Hour)
	sRecipes := NewRecipeCache(32, time.Hour)
	cKnown := NewKnownSet(65536)
	cRecipes := NewRecipeCache(32, time.Hour)
	slim := NewSlimCache(8 * 1024 * 1024)

	meta := RelayMeta{Method: "POST", Target: "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent"}

	p1, err := PreparePayload(meta, t1Raw, false, slim)
	if err != nil {
		t.Fatal(err)
	}
	f1, s1, _, err := EncodeFrameV2(p1, EncodeOptions{Known: cKnown, KnownRecipes: cRecipes})
	if err != nil {
		t.Fatal(err)
	}
	_, b1, mr1, err := DecodeAndReconstructV2(f1, sCache, sRecipes)
	if err != nil || mr1.BaseMissing || len(mr1.Missing) > 0 || !bytes.Equal(b1, t1Raw) {
		t.Fatalf("t1 failed: err=%v mr=%+v", err, mr1)
	}
	for _, h := range s1 {
		cKnown.Mark(h)
	}
	cRecipes.Put(p1.TextRecipeID, p1.TextRecipe)

	p2, err := PreparePayload(meta, t2Raw, false, slim)
	if err != nil {
		t.Fatal(err)
	}
	f2, _, st2, err := EncodeFrameV2(p2, EncodeOptions{Known: cKnown, KnownRecipes: cRecipes})
	if err != nil {
		t.Fatal(err)
	}
	if !st2.RecipeDeltaHit {
		t.Fatalf("expected RecipeDeltaHit=true despite changed prefix chunk #0, got %+v", st2)
	}
	if len(f2) > 25*1024 {
		t.Fatalf("expected small subslice delta frame, got %d bytes", len(f2))
	}
	_, b2, mr2, err := DecodeAndReconstructV2(f2, sCache, sRecipes)
	if err != nil || mr2.BaseMissing || len(mr2.Missing) > 0 || !bytes.Equal(b2, t2Raw) {
		t.Fatalf("t2 subslice reconstruct failed: err=%v mr=%+v", err, mr2)
	}
	t.Logf("Subslice delta (changed prefix): raw=%d B -> wire=%d B (hit=%d new=%d)",
		len(t2Raw), len(f2), st2.ReusedChunks, st2.NewChunks)

	// Clear server recipes and ensure BaseMissing triggers cleanly
	sRecipes.Clear()
	_, _, mrWipe, err := DecodeAndReconstructV2(f2, sCache, sRecipes)
	if err != nil || !mrWipe.BaseMissing {
		t.Fatalf("expected BaseMissing=true after recipe wipe, got err=%v mr=%+v", err, mrWipe)
	}
}

func TestBuildReconstructedBodyChunkBoundariesAndStreamingBase64(t *testing.T) {
	// Test blobs larger than the 12KB streaming base64 window, plus edge-case sizes mod 3 (0, 1, 2).
	blobs := [][]byte{
		bytes.Repeat([]byte("A"), 1),
		bytes.Repeat([]byte("BC"), 1),
		bytes.Repeat([]byte("DEF"), 1),
		make([]byte, 30001),
		make([]byte, 30002),
		make([]byte, 30000),
	}
	for i := 3; i < len(blobs); i++ {
		if _, err := rand.Read(blobs[i]); err != nil {
			t.Fatal(err)
		}
	}

	blobMap := make(map[[32]byte][]byte)
	var hashes [][32]byte
	for _, b := range blobs {
		h := sha256.Sum256(b)
		blobMap[h] = b
		hashes = append(hashes, h)
	}
	lookup := func(h [32]byte) ([]byte, bool) {
		v, ok := blobMap[h]
		return v, ok
	}

	// Include normal markers, consecutive markers, false/nested markers, and truncated marker at EOF.
	var doc bytes.Buffer
	doc.WriteString(`{"prefix":"__AGY_BLOB_NOT_A_MARKER","nested":"`)
	doc.WriteString(BlobMarkerHead)
	doc.WriteString(BlobMarkerHead + hex32(hashes[0]))
	doc.WriteString(`","badhex":"` + BlobMarkerHead + strings.Repeat("z", 64) + `","items":[`)
	for i, h := range hashes {
		if i > 0 {
			doc.WriteByte(',')
		}
		doc.WriteString(`"` + BlobMarkerHead + hex32(h) + `"`)
	}
	doc.WriteString(`],"eof_partial":"` + BlobMarkerHead + `short"}`)
	fullText := doc.Bytes()

	// Reference output from single-slice RestoreBlobs.
	expected, missRef, err := RestoreBlobs(fullText, lookup)
	if err != nil || len(missRef) != 0 {
		t.Fatalf("reference RestoreBlobs failed: err=%v miss=%d", err, len(missRef))
	}

	// Verify against every adversarial chunk split size, including 1-byte and marker-boundary sizes.
	for _, step := range []int{1, 2, 3, 5, 7, 19, 20, 21, 63, 64, 83, 84, 85, 137, 1024} {
		var parts [][]byte
		for off := 0; off < len(fullText); off += step {
			end := off + step
			if end > len(fullText) {
				end = len(fullText)
			}
			parts = append(parts, fullText[off:end])
		}
		body, miss := BuildReconstructedBody(parts, lookup)
		if len(miss) != 0 {
			t.Fatalf("step=%d unexpected missing=%d", step, len(miss))
		}
		if body.TotalLen != int64(len(expected)) {
			t.Fatalf("step=%d TotalLen=%d want=%d", step, body.TotalLen, len(expected))
		}
		if !bytes.Equal(body.Bytes(), expected) {
			t.Fatalf("step=%d Bytes() mismatch", step)
		}
		// Stream with odd read buffer size (777 bytes) to stress partial b64Buf drains.
		rc := body.NewReader()
		var streamed bytes.Buffer
		buf := make([]byte, 777)
		for {
			n, rerr := rc.Read(buf)
			if n > 0 {
				streamed.Write(buf[:n])
			}
			if rerr != nil {
				break
			}
		}
		_ = rc.Close()
		if !bytes.Equal(streamed.Bytes(), expected) {
			t.Fatalf("step=%d NewReader() streamed mismatch (got %d want %d)", step, streamed.Len(), len(expected))
		}
	}
}

func TestHeaderOnlyDedupExcludedFromBodyChunks(t *testing.T) {
	meta := RelayMeta{
		Method:  "POST",
		Target:  "https://example.test/v1/usage",
		Headers: map[string][]string{"Authorization": {"Bearer header-only-test"}},
	}
	first, err := PreparePayload(meta, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, sent1, st1, err := EncodeFrameV2(first, EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent1) != 1 || st1.HeaderDedupHit || st1.NewChunks != 0 || st1.ReusedChunks != 0 {
		t.Fatalf("unexpected first header-only stats: sent=%d stats=%+v", len(sent1), st1)
	}

	known := NewKnownSet(16)
	for _, h := range sent1 {
		known.Mark(h)
	}
	second, err := PreparePayload(meta, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame2, sent2, st2, err := EncodeFrameV2(second, EncodeOptions{Known: known})
	if err != nil {
		t.Fatal(err)
	}
	if len(frame2) == 0 || len(sent2) != 0 {
		t.Fatalf("unexpected second header-only frame: frame=%d sent=%d", len(frame2), len(sent2))
	}
	if !st2.HeaderDedupHit || st2.NewChunks != 0 || st2.ReusedChunks != 0 {
		t.Fatalf("header-only dedup must not count as body chunks: %+v", st2)
	}
}

func TestHeaderAndBodyHashOverlapCountsBodyChunk(t *testing.T) {
	meta := RelayMeta{
		Method:  "POST",
		Target:  "https://example.test/v1/usage",
		Headers: map[string][]string{"Authorization": {"Bearer overlap-test"}},
	}
	headerJSON, err := json.Marshal(meta.Headers)
	if err != nil {
		t.Fatal(err)
	}
	first, err := PreparePayload(meta, headerJSON, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.TextRecipe) != 1 || first.HeaderHash != first.TextRecipe[0] {
		t.Fatalf("test setup must overlap header and body hash: header=%x recipe=%x", first.HeaderHash, first.TextRecipe)
	}
	_, sent1, st1, err := EncodeFrameV2(first, EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent1) != 1 || st1.HeaderDedupHit || st1.NewChunks != 1 || st1.ReusedChunks != 0 {
		t.Fatalf("unexpected overlap first stats: sent=%d stats=%+v", len(sent1), st1)
	}

	known := NewKnownSet(16)
	for _, h := range sent1 {
		known.Mark(h)
	}
	second, err := PreparePayload(meta, headerJSON, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, sent2, st2, err := EncodeFrameV2(second, EncodeOptions{Known: known})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent2) != 0 || !st2.HeaderDedupHit || st2.NewChunks != 0 || st2.ReusedChunks != 1 {
		t.Fatalf("unexpected overlap second stats: sent=%d stats=%+v", len(sent2), st2)
	}
}
