package protocol

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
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
