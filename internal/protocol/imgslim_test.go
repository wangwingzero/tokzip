package protocol

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand"
	"strings"
	"testing"
)

func checkInlineRoundTrip(test *testing.T, original []byte, slim bool, wantBlobs int) {
	test.Helper()
	text, blobs, slimmed, err := ExtractAndSlimInlineImages(original, slim, NewSlimCache(1024*1024))
	if err != nil {
		test.Fatal(err)
	}
	if len(blobs) != wantBlobs || slimmed != 0 {
		test.Errorf("got %d blobs, %d slimmed; want %d blobs, none slimmed", len(blobs), slimmed, wantBlobs)
	}
	body, missing := BuildReconstructedBody([][]byte{text}, func(hash [32]byte) ([]byte, bool) {
		for _, blob := range blobs {
			if blob.Hash == hash {
				return blob.Data, true
			}
		}
		return nil, false
	})
	if len(missing) != 0 || body.TotalLen != int64(len(original)) || !bytes.Equal(body.Bytes(), original) {
		test.Errorf("reconstruction changed the JSON: %d missing, length %d, want %d", len(missing), body.TotalLen, len(original))
	}
	reader := body.NewReader()
	defer reader.Close()
	streamed, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(streamed, original) {
		test.Errorf("stream changed the JSON: length %d, want %d; err=%v", len(streamed), len(original), err)
	}
}

func TestInlineBase64PreservesSpelling(test *testing.T) {
	for _, sample := range []struct {
		name  string
		tail  string
		blobs int
	}{
		{"full_quantum", "", 1},
		{"one_byte", "AA==", 1},
		{"two_bytes", "AAA=", 1},
		{"unpadded_one_byte", "AA", 0},
		{"unpadded_two_bytes", "AAA", 0},
		{"nonzero_pad_bits_one_byte", "AB==", 0},
		{"nonzero_pad_bits_two_bytes", "AAB=", 0},
		{"escaped_slash", `\/AAA`, 0},
	} {
		test.Run(sample.name, func(test *testing.T) {
			encoded := strings.Repeat("A", 256) + sample.tail
			original := []byte(`{"inlineData":{"mimeType":"image/png","data":"` + encoded + `"}}`)
			checkInlineRoundTrip(test, original, false, sample.blobs)
		})
	}
}

func TestInlineMixedFieldNames(test *testing.T) {
	original := []byte(fmt.Sprintf(`[{"inlineDataUrl":"inline_data"},{"inline_data": {"data":"%s", "mime_type":"image/png"}},{"inlineData":{"mimeType":"image/jpeg","data":"%s"}},{"inline":"inlineData"}]`, strings.Repeat("A", 256), strings.Repeat("B", 256)))
	checkInlineRoundTrip(test, original, false, 2)
}

func TestInlinePreservesExifOrientation(test *testing.T) {
	photo := makeLargeNoisyJPEG(test, 1100, 800)
	if len(photo) <= SlimJPEGMin {
		test.Fatalf("JPEG fixture too small: %d", len(photo))
	}
	const jfif = "\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"
	const exif = "\xff\xe1\x00\x22Exif\x00\x00II\x2a\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00%c\x00\x00\x00\x00\x00\x00\x00"
	for _, orientation := range []int{6, 8} {
		test.Run(fmt.Sprint(orientation), func(test *testing.T) {
			header := "\xff\xd8" + jfif + fmt.Sprintf(exif, orientation)
			oriented := append([]byte(header), photo[2:]...)
			encoded := base64.StdEncoding.EncodeToString(oriented)
			original := []byte(`{"inlineData":{"mimeType":"image/jpeg","data":"` + encoded + `"}}`)
			checkInlineRoundTrip(test, original, true, 1)
		})
	}
}

type genericImage struct {
	image.Image
}

func makeSlimTestPNG(t testing.TB, w, h int) []byte {
	t.Helper()
	rng := rand.New(rand.NewSource(42))
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(rng.Intn(256)),
				G: uint8(rng.Intn(256)),
				B: uint8(rng.Intn(256)),
				A: uint8(128 + rng.Intn(128)),
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertCacheInvariants(t *testing.T, c *SlimCache) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.curBytes > c.maxBytes {
		t.Fatalf("curBytes %d > maxBytes %d", c.curBytes, c.maxBytes)
	}
	inList := make(map[*list.Element]bool, c.ll.Len())
	var sumBytes int64
	var origCount int
	var b64Count int
	for el := c.ll.Front(); el != nil; el = el.Next() {
		inList[el] = true
		nd := el.Value.(*slimNode)
		sumBytes += int64(len(nd.res.raw))
		if nd.hasOrigKey {
			origCount++
			if got, ok := c.items[nd.key]; !ok || got != el {
				t.Fatalf("items missing or mismatched for live node")
			}
		}
		b64Count += len(nd.b64Keys)
		for _, bk := range nd.b64Keys {
			if got, ok := c.b64Index[bk]; !ok || got != el {
				t.Fatalf("b64Index missing or mismatched for live node")
			}
		}
	}
	if sumBytes != c.curBytes {
		t.Fatalf("curBytes %d != sum of live nodes %d", c.curBytes, sumBytes)
	}
	if len(c.items) != origCount {
		t.Fatalf("len(items)=%d != live origCount=%d", len(c.items), origCount)
	}
	if len(c.b64Index) != b64Count {
		t.Fatalf("len(b64Index)=%d != live b64Count=%d", len(c.b64Index), b64Count)
	}
	for k, el := range c.items {
		if !inList[el] {
			t.Fatalf("dangling items key %x", k[:4])
		}
	}
	for k, el := range c.b64Index {
		if !inList[el] {
			t.Fatalf("dangling b64Index key %x", k[:4])
		}
	}
}

func TestSlimCacheB64HitMatchesCold(t *testing.T) {
	pngBytes := makeSlimTestPNG(t, 420, 320)
	if len(pngBytes) <= SlimPNGMin {
		t.Fatalf("PNG fixture too small: %d", len(pngBytes))
	}
	encoded := base64.StdEncoding.EncodeToString(pngBytes)
	smallEncoded := strings.Repeat("A", 256)
	payload := []byte(fmt.Sprintf(
		`[{"inlineData":{"mimeType":"image/png","data":"%s"}},{"inlineData":{"mimeType":"image/png","data":"%s"}}]`,
		encoded, smallEncoded,
	))

	for _, slim := range []bool{false, true} {
		t.Run(fmt.Sprintf("slim=%v", slim), func(t *testing.T) {
			wantText, wantBlobs, wantSlimmed, err := ExtractAndSlimInlineImages(payload, slim, nil)
			if err != nil {
				t.Fatal(err)
			}
			if slim && wantSlimmed != 1 {
				t.Fatalf("expected 1 slimmed PNG, got %d", wantSlimmed)
			}

			cache := NewSlimCache(8 * 1024 * 1024)
			for pass := 1; pass <= 2; pass++ {
				gotText, gotBlobs, gotSlimmed, err := ExtractAndSlimInlineImages(payload, slim, cache)
				if err != nil {
					t.Fatalf("pass %d err: %v", pass, err)
				}
				if gotSlimmed != wantSlimmed || !bytes.Equal(gotText, wantText) || len(gotBlobs) != len(wantBlobs) {
					t.Fatalf("pass %d mismatch: slimmed %d vs %d, blobs %d vs %d", pass, gotSlimmed, wantSlimmed, len(gotBlobs), len(wantBlobs))
				}
				for i := range wantBlobs {
					if gotBlobs[i].Hash != wantBlobs[i].Hash || !bytes.Equal(gotBlobs[i].Data, wantBlobs[i].Data) {
						t.Fatalf("pass %d blob %d mismatch", pass, i)
					}
				}
				assertCacheInvariants(t, cache)
			}
			if len(cache.b64Index) != 2 {
				t.Fatalf("expected 2 b64Index entries, got %d", len(cache.b64Index))
			}
		})
	}

	// Verify warm b64Index hit skips the large PNG decode allocation.
	warm := NewSlimCache(8 * 1024 * 1024)
	largePayload := []byte(`{"inlineData":{"mimeType":"image/png","data":"` + encoded + `"}}`)
	if _, _, _, err := ExtractAndSlimInlineImages(largePayload, true, warm); err != nil {
		t.Fatal(err)
	}
	coldAllocs := testing.AllocsPerRun(5, func() {
		_, _, _, _ = ExtractAndSlimInlineImages(largePayload, true, nil)
	})
	warmAllocs := testing.AllocsPerRun(20, func() {
		_, _, _, _ = ExtractAndSlimInlineImages(largePayload, true, warm)
	})
	if warmAllocs >= coldAllocs {
		t.Fatalf("expected warm allocs < cold allocs, got warm=%.1f cold=%.1f", warmAllocs, coldAllocs)
	}
}

func TestSlimCacheSlimIsolation(t *testing.T) {
	pngBytes := makeSlimTestPNG(t, 420, 320)
	if len(pngBytes) <= SlimPNGMin {
		t.Fatalf("PNG fixture too small: %d", len(pngBytes))
	}
	encoded := base64.StdEncoding.EncodeToString(pngBytes)
	payload := []byte(`{"inlineData":{"mimeType":"image/png","data":"` + encoded + `"}}`)

	for _, order := range []struct {
		name  string
		steps []bool
	}{
		{"false_then_true_then_false", []bool{false, true, false}},
		{"true_then_false_then_true", []bool{true, false, true}},
	} {
		t.Run(order.name, func(t *testing.T) {
			cache := NewSlimCache(8 * 1024 * 1024)
			for i, slim := range order.steps {
				text, blobs, slimmed, err := ExtractAndSlimInlineImages(payload, slim, cache)
				if err != nil {
					t.Fatal(err)
				}
				assertCacheInvariants(t, cache)
				if slim {
					if slimmed != 1 || !bytes.Contains(text, []byte(`"mimeType":"image/jpeg"`)) {
						t.Fatalf("step %d (slim=true): expected slimmed jpeg, got slimmed=%d text=%s", i, slimmed, text)
					}
					if bytes.Equal(blobs[0].Data, pngBytes) {
						t.Fatalf("step %d (slim=true): returned unslimmed bytes", i)
					}
				} else {
					if slimmed != 0 || !bytes.Contains(text, []byte(`"mimeType":"image/png"`)) {
						t.Fatalf("step %d (slim=false): expected unslimmed png, got slimmed=%d text=%s", i, slimmed, text)
					}
					if !bytes.Equal(blobs[0].Data, pngBytes) {
						t.Fatalf("step %d (slim=false): returned modified bytes", i)
					}
				}
			}
		})
	}
}

func TestSlimCacheEvictionClearsBothIndexes(t *testing.T) {
	cache := NewSlimCache(250)
	h1 := sha256.Sum256([]byte("img1"))
	b1a := sha256.Sum256([]byte("b1a"))
	b1b := sha256.Sum256([]byte("b1b"))
	h2 := sha256.Sum256([]byte("img2"))
	b2 := sha256.Sum256([]byte("b2"))
	b3 := sha256.Sum256([]byte("b3"))

	r1 := bytes.Repeat([]byte{1}, 100)
	r2 := bytes.Repeat([]byte{2}, 100)
	r3 := bytes.Repeat([]byte{3}, 100)

	cache.put(h1, b1a, slimResult{mime: "image/jpeg", raw: r1}, sha256.Sum256(r1), true)
	cache.attachB64(h1, b1b) // second b64Key mapped to same origHash
	assertCacheInvariants(t, cache)

	cache.putB64(b3, slimResult{mime: "image/png", raw: r3}, sha256.Sum256(r3), false)
	assertCacheInvariants(t, cache)

	// Adding r2 pushes total to 300 > 250, evicting h1 (and both b1a, b1b).
	cache.put(h2, b2, slimResult{mime: "image/jpeg", raw: r2}, sha256.Sum256(r2), true)
	assertCacheInvariants(t, cache)

	if _, ok := cache.get(h1); ok {
		t.Fatalf("expected h1 evicted from items")
	}
	if _, ok := cache.getB64(b1a); ok {
		t.Fatalf("expected b1a evicted from b64Index")
	}
	if _, ok := cache.getB64(b1b); ok {
		t.Fatalf("expected b1b evicted from b64Index")
	}
	if _, ok := cache.getB64(b3); !ok {
		t.Fatalf("expected b3 retained in b64Index")
	}
	if _, ok := cache.get(h2); !ok {
		t.Fatalf("expected h2 retained in items")
	}
	if _, ok := cache.getB64(b2); !ok {
		t.Fatalf("expected b2 retained in b64Index")
	}

	// Overwriting h2 with different didSlim/mime must unlink stale b64Keys.
	b2New := sha256.Sum256([]byte("b2new"))
	cache.put(h2, b2New, slimResult{mime: "image/png", raw: r2}, sha256.Sum256(r2), false)
	assertCacheInvariants(t, cache)
	if _, ok := cache.getB64(b2); ok {
		t.Fatalf("expected stale b2 unlinked after metadata change")
	}
	if _, ok := cache.getB64(b2New); !ok {
		t.Fatalf("expected b2New linked")
	}
}

func TestSlimCacheOrigKeySeparatesMimeTypes(t *testing.T) {
	src := makeLargeNoisyJPEG(t, 1300, 1000)
	img, err := jpeg.Decode(bytes.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: SlimJPEGQual}); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	if len(raw) <= SlimJPEGMin {
		t.Fatalf("re-encoded JPEG too small: %d", len(raw))
	}
	if computeOrigKey("image/jpeg", raw) == computeOrigKey("image/jpg", raw) {
		t.Fatalf("origKey collided across image/jpeg and image/jpg")
	}

	encoded := base64.StdEncoding.EncodeToString(raw)
	cache := NewSlimCache(8 * 1024 * 1024)

	jpegPayload := []byte(`{"inlineData":{"mimeType":"image/jpeg","data":"` + encoded + `"}}`)
	text1, blobs1, slimmed1, err := ExtractAndSlimInlineImages(jpegPayload, true, cache)
	if err != nil {
		t.Fatal(err)
	}
	if slimmed1 != 0 || !bytes.Contains(text1, []byte(`"mimeType":"image/jpeg"`)) || !bytes.Equal(blobs1[0].Data, raw) {
		t.Fatalf("image/jpeg unexpected result: slimmed=%d text=%s", slimmed1, text1)
	}

	jpgPayload := []byte(`{"inlineData":{"mimeType":"image/jpg","data":"` + encoded + `"}}`)
	text2, blobs2, slimmed2, err := ExtractAndSlimInlineImages(jpgPayload, true, cache)
	if err != nil {
		t.Fatal(err)
	}
	if slimmed2 != 0 || !bytes.Contains(text2, []byte(`"mimeType":"image/jpg"`)) || !bytes.Equal(blobs2[0].Data, raw) {
		t.Fatalf("image/jpg collided with image/jpeg: slimmed=%d text=%s", slimmed2, text2)
	}
	assertCacheInvariants(t, cache)
	if len(cache.items) != 2 || len(cache.b64Index) != 2 {
		t.Fatalf("expected 2 items and 2 b64Index entries, got items=%d b64=%d", len(cache.items), len(cache.b64Index))
	}
}

func TestSlimCacheLinkB64StealsOnlyKeyNoOrphan(t *testing.T) {
	cache := NewSlimCache(1024)
	bk := sha256.Sum256([]byte("shared-b64"))
	r1 := bytes.Repeat([]byte{1}, 120)
	cache.putB64(bk, slimResult{mime: "image/png", raw: r1}, sha256.Sum256(r1), false)
	assertCacheInvariants(t, cache)
	if cache.ll.Len() != 1 || cache.curBytes != int64(len(r1)) {
		t.Fatalf("unexpected initial state: len=%d curBytes=%d", cache.ll.Len(), cache.curBytes)
	}

	h2 := sha256.Sum256([]byte("orig-2"))
	r2 := bytes.Repeat([]byte{2}, 80)
	cache.put(h2, bk, slimResult{mime: "image/jpeg", raw: r2}, sha256.Sum256(r2), true)
	assertCacheInvariants(t, cache)
	if cache.ll.Len() != 1 || cache.curBytes != int64(len(r2)) {
		t.Fatalf("orphan node leaked: len=%d curBytes=%d (want len=1 curBytes=%d)", cache.ll.Len(), cache.curBytes, len(r2))
	}
	got, ok := cache.getB64(bk)
	if !ok || !bytes.Equal(got.res.raw, r2) || !got.didSlim {
		t.Fatalf("expected bk to point to h2 entry, got ok=%v didSlim=%v", ok, got.didSlim)
	}
}

func TestPixelFastPathsMatchGeneric(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	rect := image.Rect(3, 5, 35, 29)

	rgba := image.NewRGBA(rect)
	nrgba := image.NewNRGBA(rect)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			a := uint8(rng.Intn(256))
			if (x+y)%7 == 0 {
				a = 0
			} else if (x+y)%5 == 0 {
				a = 255
			}
			// Valid premultiplied RGBA
			r := uint8(rng.Intn(int(a) + 1))
			g := uint8(rng.Intn(int(a) + 1))
			b := uint8(rng.Intn(int(a) + 1))
			rgba.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: a})
			nrgba.SetNRGBA(x, y, color.NRGBA{
				R: uint8(rng.Intn(256)),
				G: uint8(rng.Intn(256)),
				B: uint8(rng.Intn(256)),
				A: a,
			})
		}
	}

	makeYCbCr := func(ratio image.YCbCrSubsampleRatio) *image.YCbCr {
		img := image.NewYCbCr(rect, ratio)
		for i := range img.Y {
			img.Y[i] = uint8(rng.Intn(256))
		}
		for i := range img.Cb {
			img.Cb[i] = uint8(rng.Intn(256))
			img.Cr[i] = uint8(rng.Intn(256))
		}
		return img
	}

	cases := []struct {
		name string
		img  image.Image
	}{
		{"RGBA", rgba},
		{"NRGBA", nrgba},
		{"YCbCr444", makeYCbCr(image.YCbCrSubsampleRatio444)},
		{"YCbCr422", makeYCbCr(image.YCbCrSubsampleRatio422)},
		{"YCbCr420", makeYCbCr(image.YCbCrSubsampleRatio420)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotFlat := flattenOverWhite(tc.img)
			wantFlat := flattenOverWhite(genericImage{tc.img})
			if !bytes.Equal(gotFlat.Pix, wantFlat.Pix) {
				t.Fatalf("flattenOverWhite mismatch for %s", tc.name)
			}

			for _, sz := range [][2]int{{17, 13}, {1, 1}, {48, 36}} {
				gotRes := resizeBilinearOverWhite(tc.img, sz[0], sz[1])
				wantRes := resizeBilinearOverWhite(genericImage{tc.img}, sz[0], sz[1])
				if !bytes.Equal(gotRes.Pix, wantRes.Pix) {
					t.Fatalf("resizeBilinearOverWhite(%dx%d) mismatch for %s", sz[0], sz[1], tc.name)
				}
			}
		})
	}
}

func BenchmarkExtractInlineImages(bench *testing.B) {
	image := `{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat("A", 32*1024) + `"}}`
	for _, count := range []int{8, 16, 32, 64, 128} {
		bench.Run(fmt.Sprint(count), func(bench *testing.B) {
			payload := []byte("[" + strings.Repeat(image+",", count-1) + image + "]")
			bench.SetBytes(int64(len(payload)))
			bench.ReportAllocs()
			for bench.Loop() {
				text, blobs, _, err := ExtractAndSlimInlineImages(payload, false, nil)
				if err != nil || len(blobs) != 1 || bytes.Count(text, []byte(BlobMarkerHead)) != count {
					bench.Fatal("incorrect inline image extraction")
				}
			}
		})
	}
}

func BenchmarkExtractInlineImagesWarmCache(bench *testing.B) {
	image := `{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat("A", 32*1024) + `"}}`
	for _, count := range []int{8, 16, 32, 64, 128} {
		bench.Run(fmt.Sprint(count), func(bench *testing.B) {
			payload := []byte("[" + strings.Repeat(image+",", count-1) + image + "]")
			cache := NewSlimCache(16 * 1024 * 1024)
			if _, _, _, err := ExtractAndSlimInlineImages(payload, false, cache); err != nil {
				bench.Fatal(err)
			}
			bench.SetBytes(int64(len(payload)))
			bench.ReportAllocs()
			for bench.Loop() {
				text, blobs, _, err := ExtractAndSlimInlineImages(payload, false, cache)
				if err != nil || len(blobs) != 1 || bytes.Count(text, []byte(BlobMarkerHead)) != count {
					bench.Fatal("incorrect inline image extraction")
				}
			}
		})
	}
}

func BenchmarkExtractInlineImagesSlimWarmCache(bench *testing.B) {
	pngBytes := makeSlimTestPNG(bench, 420, 320)
	encoded := base64.StdEncoding.EncodeToString(pngBytes)
	item := `{"inlineData":{"mimeType":"image/png","data":"` + encoded + `"}}`
	for _, count := range []int{4, 16, 26} {
		bench.Run(fmt.Sprint(count), func(bench *testing.B) {
			payload := []byte("[" + strings.Repeat(item+",", count-1) + item + "]")
			cache := NewSlimCache(64 * 1024 * 1024)
			_, _, slimmed, err := ExtractAndSlimInlineImages(payload, true, cache)
			if err != nil || slimmed != count {
				bench.Fatalf("warmup failed: slimmed=%d err=%v", slimmed, err)
			}
			bench.SetBytes(int64(len(payload)))
			bench.ReportAllocs()
			for bench.Loop() {
				text, blobs, s, err := ExtractAndSlimInlineImages(payload, true, cache)
				if err != nil || len(blobs) != 1 || s != count || bytes.Count(text, []byte(BlobMarkerHead)) != count {
					bench.Fatal("incorrect slim inline image extraction")
				}
			}
		})
	}
}
