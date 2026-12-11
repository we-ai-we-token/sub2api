//go:build unit

package service

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// encodeNB3MinimalPNGHeader builds a valid PNG signature + IHDR chunk (+ optional extra IDAT padding)
// so tests can construct arbitrary dimensions like 8192x8192 in microseconds without huge pixel buffers.
func encodeNB3MinimalPNGHeader(width, height int, extraPadding []byte) string {
	var buf bytes.Buffer
	// 8-byte PNG signature
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	// IHDR chunk length = 13
	_ = binary.Write(&buf, binary.BigEndian, uint32(13))
	ihdr := make([]byte, 4+13)
	copy(ihdr[0:4], "IHDR")
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(width))
	binary.BigEndian.PutUint32(ihdr[8:12], uint32(height))
	ihdr[12] = 8 // bit depth
	ihdr[13] = 6 // RGBA
	ihdr[14] = 0 // compression
	ihdr[15] = 0 // filter
	ihdr[16] = 0 // interlace
	buf.Write(ihdr)
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(ihdr))
	if len(extraPadding) > 0 {
		buf.Write(extraPadding)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func encodeNB3RealPNG(t *testing.T, width, height int, fill color.NRGBA) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	img.SetNRGBA(0, 0, fill)
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func encodeNB3RealJPEG(t *testing.T, width, height int, fill color.NRGBA) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	img.SetNRGBA(0, 0, fill)
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, nil))
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func encodeNB3RealGIF(t *testing.T, width, height int) string {
	t.Helper()
	palette := color.Palette{color.Black, color.White}
	img := image.NewPaletted(image.Rect(0, 0, width, height), palette)
	var buf bytes.Buffer
	require.NoError(t, gif.Encode(&buf, img, nil))
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// injectJPEGApp1Segment inserts an APP1 (0xFFE1) payload right after the JPEG SOI marker (0xFFD8)
// so we can test Stage-2 probing when metadata exceeds the fast-path header window.
func injectJPEGApp1Segment(t *testing.T, jpegBase64 string, payloadLen int) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(jpegBase64)
	require.NoError(t, err)
	require.True(t, len(raw) > 2 && raw[0] == 0xff && raw[1] == 0xd8)

	var out bytes.Buffer
	out.Write(raw[:2]) // SOI
	// Split across multiple 32 KiB APP1 segments (each JPEG segment max is 65533 bytes)
	remaining := payloadLen
	for remaining > 0 {
		chunk := min(remaining, 32000)
		out.Write([]byte{0xff, 0xe1})
		_ = binary.Write(&out, binary.BigEndian, uint16(chunk+2))
		out.Write(bytes.Repeat([]byte{'E'}, chunk))
		remaining -= chunk
	}
	out.Write(raw[2:])
	return base64.StdEncoding.EncodeToString(out.Bytes())
}

func jsonQuoteWithEscapedSlashes(s string) string {
	b, _ := json.Marshal(s)
	return strings.ReplaceAll(string(b), "/", `\/`)
}

func TestGeminiNB3_DetectImageDimensionsFromRawJSONBase64(t *testing.T) {
	png1024 := encodeNB3RealPNG(t, 1024, 1024, color.NRGBA{R: 0xff, A: 0xff})
	png2336 := encodeNB3MinimalPNGHeader(2336, 1752, []byte("layer-2k"))
	png8192 := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{0xab}, 32*1024))
	jpeg640 := encodeNB3RealJPEG(t, 640, 360, color.NRGBA{G: 0xff, A: 0xff})
	jpegBigEXIF := injectJPEGApp1Segment(t, jpeg640, 48*1024)
	webpVP8X := encodeOpenAIImageTestWebPVP8X(2336, 1752)
	webpVP8 := encodeOpenAIImageTestWebPVP8(1280, 720)
	webpVP8L := encodeOpenAIImageTestWebPVP8L(640, 480)

	// Confirm JPEG base64 actually starts with '/' so \/ escaping is genuinely exercised.
	require.Contains(t, jpeg640[:8], "/", "JPEG base64 must contain '/' to exercise Review Focus #1")

	// Construct a PNG whose base64 contains '/' (0x3f -> '/' in base64) in the first bytes after signature.
	pngWithSlash := encodeNB3MinimalPNGHeader(1023, 1023, bytes.Repeat([]byte{0xff}, 12))
	require.Contains(t, pngWithSlash, "/", "PNG test payload must contain '/'")

	t.Run("real PNG 1024x1024, 2336x1752, 8192x8192 headers", func(t *testing.T) {
		dim, ok := detectImageDimensionsFromRawJSONBase64(`"` + png1024 + `"`)
		require.True(t, ok)
		require.Equal(t, "1024x1024", dim)

		dim, ok = detectImageDimensionsFromRawJSONBase64(`"` + png2336 + `"`)
		require.True(t, ok)
		require.Equal(t, "2336x1752", dim)

		dim, ok = detectImageDimensionsFromRawJSONBase64(`"` + png8192 + `"`)
		require.True(t, ok)
		require.Equal(t, "8192x8192", dim)
	})

	t.Run("JPEG, large EXIF JPEG, and GIF", func(t *testing.T) {
		dim, ok := detectImageDimensionsFromRawJSONBase64(`"` + jpeg640 + `"`)
		require.True(t, ok)
		require.Equal(t, "640x360", dim)

		dim, ok = detectImageDimensionsFromRawJSONBase64(`"` + jpegBigEXIF + `"`)
		require.True(t, ok)
		require.Equal(t, "640x360", dim)

		gif320 := encodeNB3RealGIF(t, 320, 240)
		dim, ok = detectImageDimensionsFromRawJSONBase64(`"` + gif320 + `"`)
		require.True(t, ok)
		require.Equal(t, "320x240", dim)
	})

	t.Run("WebP VP8X, VP8, VP8L and unpadded VP8L", func(t *testing.T) {
		dim, ok := detectImageDimensionsFromRawJSONBase64(`"` + webpVP8X + `"`)
		require.True(t, ok)
		require.Equal(t, "2336x1752", dim)

		dim, ok = detectImageDimensionsFromRawJSONBase64(`"` + webpVP8 + `"`)
		require.True(t, ok)
		require.Equal(t, "1280x720", dim)

		dim, ok = detectImageDimensionsFromRawJSONBase64(`"` + webpVP8L + `"`)
		require.True(t, ok)
		require.Equal(t, "640x480", dim)

		dim, ok = detectImageDimensionsFromRawJSONBase64(`"` + strings.TrimRight(webpVP8L, "=") + `"`)
		require.True(t, ok)
		require.Equal(t, "640x480", dim)
	})

	t.Run("Review Focus #1: JSON backslash-escaped slashes and whitespace in base64 prefix", func(t *testing.T) {
		escapedJPEG := jsonQuoteWithEscapedSlashes(jpeg640)
		require.Contains(t, escapedJPEG, `\/`)
		dim, ok := detectImageDimensionsFromRawJSONBase64(escapedJPEG)
		require.True(t, ok)
		require.Equal(t, "640x360", dim)

		escapedPNG := jsonQuoteWithEscapedSlashes(pngWithSlash)
		require.Contains(t, escapedPNG, `\/`)
		dim, ok = detectImageDimensionsFromRawJSONBase64(escapedPNG)
		require.True(t, ok)
		require.Equal(t, "1023x1023", dim)

		// Also verify JSON unicode escapes for '/' (both lowercase and uppercase hex),
		// unicode whitespace escape, and embedded escaped newlines/tabs/spaces
		// to exercise parseHex4 (a-f & A-F) and extractBase64PrefixFromRawJSON case 'u'.
		escSlashLower := "\\" + "u002f"
		escSlashUpper := "\\" + "u002F"
		escSpace := "\\" + "u0020"
		require.Equal(t, 6, len(escSlashLower))
		require.Equal(t, 6, len(escSlashUpper))
		require.Equal(t, 6, len(escSpace))

		unicodeHead := strings.Replace(jpeg640[:16], "/", escSlashLower, 1)
		unicodeHead = strings.ReplaceAll(unicodeHead, "/", escSlashUpper)
		require.NotContains(t, unicodeHead, "/")
		require.Contains(t, unicodeHead, escSlashLower)
		require.Contains(t, unicodeHead, escSlashUpper)

		unicodeEscapedJPEG := `"` + unicodeHead + escSpace + `\n\r\t ` + strings.ReplaceAll(jpeg640[16:], "/", `\/`) + `"`
		require.Contains(t, unicodeEscapedJPEG, escSpace)
		require.True(t, json.Valid([]byte(unicodeEscapedJPEG)))
		dim, ok = detectImageDimensionsFromRawJSONBase64(unicodeEscapedJPEG)
		require.True(t, ok)
		require.Equal(t, "640x360", dim)

		// Stage-2 large EXIF JPEG with \/ JSON escaping exercises slow path at full 1 MiB window.
		escapedBigEXIF := jsonQuoteWithEscapedSlashes(jpegBigEXIF)
		require.Contains(t, escapedBigEXIF, `\/`)
		dim, ok = detectImageDimensionsFromRawJSONBase64(escapedBigEXIF)
		require.True(t, ok)
		require.Equal(t, "640x360", dim)

		// Data URI with escaped slash in MIME type.
		escapedDataURI := `"data:image\/jpeg;base64,` + strings.ReplaceAll(jpeg640, "/", `\/`) + `"`
		dim, ok = detectImageDimensionsFromRawJSONBase64(escapedDataURI)
		require.True(t, ok)
		require.Equal(t, "640x360", dim)
	})

	t.Run("truncated pseudo-PNG and malformed inputs return false without panic", func(t *testing.T) {
		for _, bad := range []string{
			`"` + geminiTestPNG + `"`,
			geminiTestPNG,
			``,
			`""`,
			`"   "`,
			`null`,
			`"`,
			`"\"`,
			`"\u002"`,
			`"\u00ZZaaaa"`,
			`"data:image/png;base64"`,
			`"not-an-image-at-all"`,
		} {
			dim, ok := detectImageDimensionsFromRawJSONBase64(bad)
			require.False(t, ok, "input=%q should fail cleanly", bad)
			require.Empty(t, dim)
		}
	})
}

func TestGeminiNB3_ImageOutputCounter_ThoughtAndSVGAndLayers(t *testing.T) {
	png1024A := encodeNB3MinimalPNGHeader(1024, 1024, []byte("thought-a"))
	png1024B := encodeNB3MinimalPNGHeader(1024, 1024, []byte("thought-b"))
	png2336Final := encodeNB3MinimalPNGHeader(2336, 1752, []byte("final-2k"))
	png8192Final := encodeNB3MinimalPNGHeader(8192, 8192, []byte("final-8k"))
	svgPayload := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1024" height="1024"></svg>`))

	t.Run("thought PNGs skipped and only final PNG counted with its dimensions", func(t *testing.T) {
		payload := []byte(geminiImageResponse(
			`{"thought":true,"inlineData":{"mimeType":"image/png","data":"` + png1024A + `"}},` +
				`{"thought":true,"inlineData":{"mimeType":"image/png","data":"` + png1024B + `"}},` +
				`{"inlineData":{"mimeType":"image/png","data":"` + png2336Final + `"}}`,
		))
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, payload)

		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"2336x1752"}, observedGeminiImageOutputSizes(c))
		require.Equal(t, 1, countGeminiImageOutputs(payload))
	})

	t.Run("thought PNG only with no final image counts as 0", func(t *testing.T) {
		payload := []byte(geminiImageResponse(
			`{"thought":true,"inlineData":{"mimeType":"image/png","data":"` + png1024A + `"}}`,
		))
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, payload)

		require.Equal(t, 0, observedGeminiImageOutputs(c))
		require.Empty(t, observedGeminiImageOutputSizes(c))
		require.Equal(t, 0, countGeminiImageOutputs(payload))
	})

	t.Run("6 raster layers: 1 JPEG + 5 RGBA PNG all 2336x1752", func(t *testing.T) {
		jpegBase := encodeNB3RealJPEG(t, 2336, 1752, color.NRGBA{R: 0x33, G: 0x66, B: 0x99, A: 0xff})
		parts := []string{
			`{"inlineData":{"mimeType":"image/jpeg","data":"` + jpegBase + `"}}`,
		}
		for i := 1; i <= 5; i++ {
			layer := encodeNB3MinimalPNGHeader(2336, 1752, []byte{byte('L'), byte(i)})
			parts = append(parts, `{"inlineData":{"mimeType":"image/png","data":"`+layer+`"}}`)
		}
		payload := []byte(geminiImageResponse(strings.Join(parts, ",")))

		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, payload)

		require.Equal(t, 6, observedGeminiImageOutputs(c))
		sizes := observedGeminiImageOutputSizes(c)
		require.Len(t, sizes, 6)
		for _, sz := range sizes {
			require.Equal(t, "2336x1752", sz)
		}
		require.Equal(t, 6, countGeminiImageOutputs(payload))
	})

	t.Run("SVG_LAYERING combinations and Review Focus #3", func(t *testing.T) {
		// [svg, png] -> 1, sizes = [png dim]
		svgAndPNG := []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/svg+xml; charset=utf-8","data":"` + svgPayload + `"}},` +
				`{"inlineData":{"mimeType":"image/png","data":"` + png2336Final + `"}}`,
		))
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, svgAndPNG)
		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"2336x1752"}, observedGeminiImageOutputSizes(c))
		require.Equal(t, 1, countGeminiImageOutputs(svgAndPNG))

		// [png] -> 1
		pngOnly := []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png; charset=binary","data":"` + png2336Final + `"}}`,
		))
		c = newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, pngOnly)
		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"2336x1752"}, observedGeminiImageOutputSizes(c))

		// pure [svg] -> 1, no raster sizes
		svgOnly := []byte(geminiImageResponse(
			`{"inline_data":{"mime_type":"IMAGE/SVG+XML; charset=utf-8","data":"` + svgPayload + `"}}`,
		))
		c = newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, svgOnly)
		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Empty(t, observedGeminiImageOutputSizes(c))
		require.Equal(t, 1, countGeminiImageOutputs(svgOnly))

		// Review Focus #3: [thought PNG (1024x1024), final SVG] -> count=1, observedGeminiImageOutputSizes is EMPTY!
		thoughtPNGAndFinalSVG := []byte(geminiImageResponse(
			`{"thought":true,"inlineData":{"mimeType":"image/png","data":"` + png1024A + `"}},` +
				`{"inlineData":{"mimeType":"image/svg+xml","data":"` + svgPayload + `"}}`,
		))
		c = newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, thoughtPNGAndFinalSVG)
		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Empty(t, observedGeminiImageOutputSizes(c))
		require.Equal(t, 1, countGeminiImageOutputs(thoughtPNGAndFinalSVG))

		// [thought PNG, svg, final PNG] -> count=1, sizes=[final PNG]
		thoughtSVGFinal := []byte(geminiImageResponse(
			`{"thought":true,"inlineData":{"mimeType":"image/png","data":"` + png1024A + `"}},` +
				`{"inlineData":{"mimeType":"image/svg+xml","data":"` + svgPayload + `"}},` +
				`{"inlineData":{"mimeType":"image/png","data":"` + png8192Final + `"}}`,
		))
		c = newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, thoughtSVGFinal)
		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"8192x8192"}, observedGeminiImageOutputSizes(c))
	})

	t.Run("whitespace-only long data (>256 bytes) is not counted, while leading long whitespace + PNG counts and detects dimensions", func(t *testing.T) {
		longWhitespace := strings.Repeat(" \\t\\n\\r\\u0020", 40)
		require.Greater(t, len(longWhitespace), 256)

		payload := []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"` + longWhitespace + `"}}`,
		))
		require.True(t, json.Valid(payload), "long whitespace payload must be valid JSON so observePayload enters long-string scan")
		wsDataRes := gjson.GetBytes(payload, "candidates.0.content.parts.0.inlineData.data")
		require.Greater(t, len(wsDataRes.Raw), 256)
		require.False(t, hasNonWhitespaceRawJSONString(wsDataRes.Raw, wsDataRes.Type))

		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, payload)
		require.Equal(t, 0, observedGeminiImageOutputs(c))
		require.Empty(t, observedGeminiImageOutputSizes(c))
		require.Equal(t, 0, countGeminiImageOutputs(payload))

		// Positive case: >256B leading JSON whitespace followed by real PNG base64 exits early and counts/probes accurately.
		payloadWithImage := []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"` + longWhitespace + png2336Final + `"}}`,
		))
		require.True(t, json.Valid(payloadWithImage))
		imgDataRes := gjson.GetBytes(payloadWithImage, "candidates.0.content.parts.0.inlineData.data")
		require.Greater(t, len(imgDataRes.Raw), 256)
		require.True(t, hasNonWhitespaceRawJSONString(imgDataRes.Raw, imgDataRes.Type))

		c2 := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c2)
		observeGeminiImageOutputs(c2, payloadWithImage)
		require.Equal(t, 1, observedGeminiImageOutputs(c2))
		require.Equal(t, []string{"2336x1752"}, observedGeminiImageOutputSizes(c2))
		require.Equal(t, 1, countGeminiImageOutputs(payloadWithImage))
	})

	t.Run("final layers with thoughtSignature, escaped slashes, and mixed fileData are counted accurately", func(t *testing.T) {
		jpeg640 := encodeNB3RealJPEG(t, 640, 360, color.NRGBA{B: 0xff, A: 0xff})
		escapedJPEGData := strings.ReplaceAll(jpeg640, "/", `\/`)
		require.Contains(t, escapedJPEGData, `\/`)

		payload := []byte(geminiImageResponse(
			`{"thought":false,"thoughtSignature":"sig-layer-1","inlineData":{"mimeType":"image/jpeg","data":"` + escapedJPEGData + `"}},` +
				`{"thought_signature":"sig-layer-2","fileData":{"mimeType":"image/png","fileUri":"https://example.test/layer2.png"}}`,
		))
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, payload)

		require.Equal(t, 2, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"640x360"}, observedGeminiImageOutputSizes(c))
		require.Equal(t, 2, countGeminiImageOutputs(payload))

		// nil / uninitialized context must safely return nil
		require.Nil(t, observedGeminiImageOutputSizes(nil))
		require.Nil(t, observedGeminiImageOutputSizes(newGeminiImageTestContext(t)))
	})
}

func TestGeminiNB3_ImageOutputCounter_StreamShapesAndDuplicateImages(t *testing.T) {
	imgA := encodeNB3MinimalPNGHeader(1024, 1024, []byte("image-A"))
	imgB := encodeNB3MinimalPNGHeader(2336, 1752, []byte("image-B"))
	svgA := base64.StdEncoding.EncodeToString([]byte(`<svg id="a"></svg>`))

	t.Run("single-chunk SSE with 6 images preserves count and deterministic order", func(t *testing.T) {
		dims := [][2]int{{1024, 1024}, {2048, 2048}, {2336, 1752}, {4096, 4096}, {5440, 3060}, {8192, 8192}}
		wantSizes := make([]string, 0, len(dims))
		parts := make([]string, 0, len(dims))
		for i, d := range dims {
			b64 := encodeNB3MinimalPNGHeader(d[0], d[1], []byte{byte(i)})
			parts = append(parts, `{"inlineData":{"mimeType":"image/png","data":"`+b64+`"}}`)
			wantSizes = append(wantSizes, strings.TrimSpace(
				[]string{"1024x1024", "2048x2048", "2336x1752", "4096x4096", "5440x3060", "8192x8192"}[i],
			))
		}
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, []byte(geminiImageResponse(strings.Join(parts, ","))))

		require.Equal(t, 6, observedGeminiImageOutputs(c))
		require.Equal(t, wantSizes, observedGeminiImageOutputSizes(c))
	})

	t.Run("incremental SSE across multiple chunks", func(t *testing.T) {
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)

		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+imgA+`"}}`,
		)))
		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+imgB+`"}}`,
		)))
		observeGeminiImageOutputs(c, []byte(geminiImageResponse(`{"text":"done"}`)))

		require.Equal(t, 2, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"1024x1024", "2336x1752"}, observedGeminiImageOutputSizes(c))
	})

	t.Run("cumulative SSE does not double count", func(t *testing.T) {
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)

		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+imgA+`"}}`,
		)))
		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+imgA+`"}},`+
				`{"inlineData":{"mimeType":"image/png","data":"`+imgB+`"}}`,
		)))

		require.Equal(t, 2, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"1024x1024", "2336x1752"}, observedGeminiImageOutputSizes(c))
	})

	t.Run("Review Focus #2: two byte-identical images in same chunk and cumulative resend", func(t *testing.T) {
		dupChunk := []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"` + imgA + `"}},` +
				`{"inlineData":{"mimeType":"image/png","data":"` + imgA + `"}}`,
		))

		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, dupChunk)
		require.Equal(t, 2, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"1024x1024", "1024x1024"}, observedGeminiImageOutputSizes(c))

		// Cumulative resend of the identical 2-image chunk must still be 2 (neither 1 nor 4).
		observeGeminiImageOutputs(c, dupChunk)
		require.Equal(t, 2, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"1024x1024", "1024x1024"}, observedGeminiImageOutputSizes(c))

		// Growing cumulative stream: [A] -> [A, A] -> 2.
		c2 := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c2)
		observeGeminiImageOutputs(c2, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+imgA+`"}}`,
		)))
		require.Equal(t, 1, observedGeminiImageOutputs(c2))
		observeGeminiImageOutputs(c2, dupChunk)
		require.Equal(t, 2, observedGeminiImageOutputs(c2))
		require.Equal(t, []string{"1024x1024", "1024x1024"}, observedGeminiImageOutputSizes(c2))
	})

	t.Run("incremental SVG chunk followed by raster preview chunk yields 1", func(t *testing.T) {
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)

		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/svg+xml","data":"`+svgA+`"}}`,
		)))
		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Empty(t, observedGeminiImageOutputSizes(c))

		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+imgA+`"}}`,
		)))
		require.Equal(t, 1, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"1024x1024"}, observedGeminiImageOutputSizes(c))
	})

	t.Run("large payloads (>1536B) distinguish middle differences and deduplicate identical resends", func(t *testing.T) {
		pad1 := bytes.Repeat([]byte{'X'}, 2400)
		pad2 := bytes.Repeat([]byte{'X'}, 2400)
		pad2[1200] = 'Y' // differs right in the middle 512B window
		largeA := encodeNB3MinimalPNGHeader(4096, 4096, pad1)
		largeB := encodeNB3MinimalPNGHeader(4096, 4096, pad2)
		require.Greater(t, len(largeA), 1536)
		require.Equal(t, len(largeA), len(largeB))

		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+largeA+`"}}`,
		)))
		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+largeA+`"}}`,
		)))
		require.Equal(t, 1, observedGeminiImageOutputs(c))

		observeGeminiImageOutputs(c, []byte(geminiImageResponse(
			`{"inlineData":{"mimeType":"image/png","data":"`+largeB+`"}}`,
		)))
		require.Equal(t, 2, observedGeminiImageOutputs(c))
		require.Equal(t, []string{"4096x4096", "4096x4096"}, observedGeminiImageOutputSizes(c))
	})

	t.Run("duplicate fileData URIs in same chunk, cumulative resend, and cross-chunk escaped vs unescaped stay exact", func(t *testing.T) {
		dupFileChunk := []byte(geminiImageResponse(
			`{"fileData":{"mimeType":"image/png","fileUri":"https://example.test/same.png"}},` +
				`{"file_data":{"mime_type":"image/png","file_uri":"https:\/\/example.test\/same.png"}}`,
		))
		require.True(t, json.Valid(dupFileChunk))
		c := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c)
		observeGeminiImageOutputs(c, dupFileChunk)
		require.Equal(t, 2, observedGeminiImageOutputs(c))
		require.Empty(t, observedGeminiImageOutputSizes(c))

		observeGeminiImageOutputs(c, dupFileChunk)
		require.Equal(t, 2, observedGeminiImageOutputs(c))

		// Cross-chunk deduplication: chunk 1 unescaped URI, chunk 2 JSON-escaped URI -> same fingerprint, count stays 1.
		chunkUnescaped := []byte(geminiImageResponse(
			`{"fileData":{"mimeType":"image/png","fileUri":"https://example.test/same.png"}}`,
		))
		chunkEscaped := []byte(geminiImageResponse(
			`{"file_data":{"mime_type":"image/png","file_uri":"https:\/\/example.test\/same.png"}}`,
		))
		require.True(t, json.Valid(chunkUnescaped))
		require.True(t, json.Valid(chunkEscaped))

		c2 := newGeminiImageTestContext(t)
		beginGeminiImageOutputObservation(c2)
		observeGeminiImageOutputs(c2, chunkUnescaped)
		require.Equal(t, 1, observedGeminiImageOutputs(c2))
		observeGeminiImageOutputs(c2, chunkEscaped)
		require.Equal(t, 1, observedGeminiImageOutputs(c2))
	})
}

func stringPointsInto(sub, backing string) bool {
	if len(sub) == 0 || len(backing) == 0 {
		return false
	}
	subPtr := uintptr(unsafe.Pointer(unsafe.StringData(sub)))
	basePtr := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	inRange := subPtr >= basePtr && subPtr < basePtr+uintptr(len(backing))
	runtime.KeepAlive(sub)
	runtime.KeepAlive(backing)
	return inRange
}

func TestGeminiNB3_ImageOutputCounter_NormalizeMediaMIMETypeDetachesBackingBuffer(t *testing.T) {
	png1024 := encodeNB3MinimalPNGHeader(1024, 1024, []byte("detach-check"))
	svgPayload := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))

	// Build a large heap-allocated JSON string (>1 MiB) simulating a 40-300 MB candidates.Raw payload.
	const padSize = 1 << 20
	cases := []struct {
		rawMIME  string
		wantMIME string
	}{
		{rawMIME: "image/png", wantMIME: "image/png"},
		{rawMIME: "image/jpeg", wantMIME: "image/jpeg"},
		{rawMIME: "image/webp", wantMIME: "image/webp"},
		{rawMIME: "image/gif", wantMIME: "image/gif"},
		{rawMIME: "image/svg+xml", wantMIME: "image/svg+xml"},
		{rawMIME: "image/png; charset=binary", wantMIME: "image/png"},
		{rawMIME: "IMAGE/SVG+XML; charset=utf-8", wantMIME: "image/svg+xml"},
		{rawMIME: "image/avif", wantMIME: "image/avif"},
		{rawMIME: "application/octet-stream; param=1", wantMIME: "application/octet-stream"},
	}

	var sb strings.Builder
	sb.Grow(padSize + 2048)
	sb.WriteString(`{"candidates":[{"content":{"parts":[`)
	for i, tc := range cases {
		if i > 0 {
			sb.WriteByte(',')
		}
		data := png1024
		if tc.wantMIME == "image/svg+xml" {
			data = svgPayload
		}
		sb.WriteString(fmt.Sprintf(`{"inlineData":{"mimeType":%q,"data":%q}}`, tc.rawMIME, data))
	}
	sb.WriteString(`]}}],"padding":"`)
	sb.WriteString(strings.Repeat("A", padSize))
	sb.WriteString(`"}`)
	largeJSON := sb.String()
	require.True(t, json.Valid([]byte(largeJSON)))

	for i, tc := range cases {
		part := gjson.Get(largeJSON, fmt.Sprintf("candidates.0.content.parts.%d", i))
		rawFromGJSON := part.Get("inlineData.mimeType").String()
		require.Equal(t, tc.rawMIME, rawFromGJSON)
		// Prove gjson actually sliced into largeJSON (so this test is non-vacuous).
		require.True(t, stringPointsInto(rawFromGJSON, largeJSON), "expected gjson slice for %q to point into largeJSON", tc.rawMIME)

		got := normalizeGeminiMediaMIMEType(rawFromGJSON)
		require.Equal(t, tc.wantMIME, got)
		require.False(t, stringPointsInto(got, largeJSON), "normalized MIME %q must not pin largeJSON backing buffer", tc.rawMIME)

		if isGeminiInlineImageMIMEType(tc.wantMIME) || isGeminiSVGImageMIMEType(tc.wantMIME) {
			obs, ok := extractGeminiPartImage(part)
			require.True(t, ok, "expected part %d (%q) to be extracted", i, tc.rawMIME)
			require.Equal(t, tc.wantMIME, obs.fp.mimeType)
			require.False(t, stringPointsInto(obs.fp.mimeType, largeJSON), "fingerprint mimeType for %q must not pin largeJSON", tc.rawMIME)
		}
	}

	// Empty / whitespace / param-only inputs normalize to empty string cleanly.
	require.Equal(t, "", normalizeGeminiMediaMIMEType(""))
	require.Equal(t, "", normalizeGeminiMediaMIMEType("   "))
	require.Equal(t, "", normalizeGeminiMediaMIMEType("; charset=utf-8"))
}

func TestGeminiNB3_ExtractGeminiUsage_MultipleImageEntriesAndExplicitZero(t *testing.T) {
	t.Run("sums multiple IMAGE modality entries", func(t *testing.T) {
		raw := []byte(`{"usageMetadata":{"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":10},{"modality":"IMAGE","tokenCount":1120},{"modality":"IMAGE","tokenCount":1120}]}}`)
		got := extractGeminiUsage(raw)
		require.NotNil(t, got)
		require.Equal(t, 2240, got.ImageOutputTokens)
	})

	t.Run("explicit IMAGE tokenCount 0 with no other counters returns non-nil", func(t *testing.T) {
		raw := []byte(`{"usageMetadata":{"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":0}]}}`)
		got := extractGeminiUsage(raw)
		require.NotNil(t, got)
		require.Equal(t, 0, got.ImageOutputTokens)
	})

	t.Run("IMAGE modality missing tokenCount with no other counters returns nil", func(t *testing.T) {
		raw := []byte(`{"usageMetadata":{"candidatesTokensDetails":[{"modality":"IMAGE"}]}}`)
		require.Nil(t, extractGeminiUsage(raw))

		rawNull := []byte(`{"usageMetadata":{"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":null}]}}`)
		require.Nil(t, extractGeminiUsage(rawNull))
	})

	t.Run("valid IMAGE entry followed by missing tokenCount IMAGE entry and vice versa preserve sum", func(t *testing.T) {
		raw := []byte(`{"usageMetadata":{"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120},{"modality":"IMAGE"}]}}`)
		got := extractGeminiUsage(raw)
		require.NotNil(t, got)
		require.Equal(t, 1120, got.ImageOutputTokens)

		rawReverse := []byte(`{"usageMetadata":{"candidatesTokensDetails":[{"modality":"IMAGE"},{"modality":"IMAGE","tokenCount":1120}]}}`)
		gotReverse := extractGeminiUsage(rawReverse)
		require.NotNil(t, gotReverse)
		require.Equal(t, 1120, gotReverse.ImageOutputTokens)
	})
}

func TestGeminiNB3_ExtractImageInputSize_DelegatesToForkHelper(t *testing.T) {
	svc := &GeminiMessagesCompatService{}

	require.Equal(t, "8K", svc.extractImageInputSize([]byte(`{"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`)))
	require.Equal(t, "8K", svc.extractImageInputSize([]byte(`{"generation_config":{"image_config":{"image_size":"8K"}}}`)))
	require.Equal(t, "4K", svc.extractImageInputSize([]byte(`{"generationConfig":{"image_config":{"image_size":" 4K "}}}`)))
	require.Equal(t, "", svc.extractImageInputSize([]byte(`not json`)))
}

func TestGeminiNB3_ObservePayload_ZeroCopyAndDetached(t *testing.T) {
	const rawPad = 3 * 1024 * 1024 // base64 后约 4 MiB
	pngUnescaped := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{'A'}, rawPad))
	require.GreaterOrEqual(t, len(pngUnescaped), 4*1024*1024)

	// 0xFF 填充产生大量 '/'，经 jsonQuoteWithEscapedSlashes 转义后含大量 '\/'
	pngWithSlashes := encodeNB3MinimalPNGHeader(8192, 8192, bytes.Repeat([]byte{0xff}, rawPad))
	require.GreaterOrEqual(t, len(pngWithSlashes), 4*1024*1024)
	require.Contains(t, pngWithSlashes[:1024], "/")
	escapedLiteral := jsonQuoteWithEscapedSlashes(pngWithSlashes)
	require.Contains(t, escapedLiteral[:1024], `\/`)

	unescapedPayload := []byte(geminiImageResponse(
		`{"inlineData":{"mimeType":"image/png","data":"` + pngUnescaped + `"}}`,
	))
	escapedPayload := []byte(geminiImageResponse(
		`{"inlineData":{"mimeType":"image/png","data":` + escapedLiteral + `}}`,
	))
	// snake_case inline_data + 带参数和转义斜杠的 MIME（image\/png; charset=binary）
	snakeMIMEPayload := []byte(geminiImageResponse(
		`{"inline_data":{"mime_type":"IMAGE\/PNG; charset=binary","data":` + escapedLiteral + `}}`,
	))

	const maxAllowedBytes uint64 = 128 * 1024
	for _, tc := range []struct {
		name     string
		payload  []byte
		wantMIME string
	}{
		{name: "4MiB unescaped PNG", payload: unescapedPayload, wantMIME: "image/png"},
		{name: "4MiB escaped-slash PNG", payload: escapedPayload, wantMIME: "image/png"},
		{name: "4MiB escaped-slash snake_case MIME", payload: snakeMIMEPayload, wantMIME: "image/png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lastCounter *geminiImageOutputCounter
			allocPerCall := measureAllocBytesPerCall(5, func() {
				counter := &geminiImageOutputCounter{}
				counter.observePayload(tc.payload, true)
				lastCounter = counter
			})
			t.Logf("%s observePayload: alloc=%d B/call (limit < %d B)", tc.name, allocPerCall, maxAllowedBytes)
			require.NotNil(t, lastCounter)
			require.Equal(t, 1, lastCounter.totalCount())
			sizes := lastCounter.outputSizes()
			require.Equal(t, []string{"8192x8192"}, sizes)
			require.Len(t, lastCounter.rasterOrder, 1)
			require.Equal(t, tc.wantMIME, lastCounter.rasterOrder[0].mimeType)

			// 确认落入 counter 的 MIME 与 outputSizes 全部脱离 payload 底层数组
			retained := append([]string{lastCounter.rasterOrder[0].mimeType}, sizes...)
			assertStringsDetachedFromBytes(t, tc.payload, retained)
			require.Lessf(
				t,
				allocPerCall,
				maxAllowedBytes,
				"%s observePayload allocated %d bytes/call (must be < %d)",
				tc.name, allocPerCall, maxAllowedBytes,
			)

			// 同样验证 countGeminiImageOutputs（probeDimensions=false）零拷贝低分配
			countAlloc := measureAllocBytesPerCall(5, func() {
				if n := countGeminiImageOutputs(tc.payload); n != 1 {
					t.Fatalf("expected 1 image, got %d", n)
				}
			})
			require.Lessf(
				t,
				countAlloc,
				maxAllowedBytes,
				"%s countGeminiImageOutputs allocated %d bytes/call (must be < %d)",
				tc.name, countAlloc, maxAllowedBytes,
			)
		})
	}

	// 源码锚定：确认 observePayload / extractGeminiPartImage 走零拷贝视图与 findJSONObjectFieldRaw
	src, err := os.ReadFile("gemini_image_output_accounting_fork.go")
	require.NoError(t, err)
	require.Contains(t, string(src), "unsafe.String(unsafe.SliceData(payload), len(payload))")
	require.Contains(t, string(src), "runtime.KeepAlive(payload)")
	require.Contains(t, string(src), "findJSONObjectFieldRaw(")
	require.NotContains(t, string(src), "gjson.GetBytes(")
	require.NotContains(t, string(src), "hasNonWhitespaceJSONStringContent")
}
