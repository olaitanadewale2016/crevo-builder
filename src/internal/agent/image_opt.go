package agent

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"strings"
	"sync"

	"crevo-builder/internal/models"
)

const (
	// Keep total inline base64 across up to 20 vision images compact so proxies that estimate
	// tokens from payload bytes (and official Anthropic/OpenAI/Gemini vision limits) succeed reliably.
	defaultVisionTotalBase64Budget = 2400 * 1024 // ~2.4 MB base64 (~1.8 MB raw)
	retryVisionTotalBase64Budget   = 750 * 1024  // ~750 KB base64 fallback when provider flags prompt size
)

func visionCompressionSettings(imageCount int) (maxDim int, quality int, skipBelowBytes int) {
	switch {
	case imageCount >= 11:
		return 896, 66, 64 * 1024
	case imageCount >= 5:
		return 1024, 72, 96 * 1024
	default:
		return 1280, 78, 160 * 1024
	}
}

func compositeOverWhite(c color.Color) color.RGBA {
	r, g, b, a := c.RGBA()
	// RGBA() returns alpha-premultiplied 16-bit channels in [0, 65535].
	// Compositing premultiplied color over opaque white is channel + (65535 - a).
	invA := uint32(65535) - a
	or := r + invA
	og := g + invA
	ob := b + invA
	if or > 65535 {
		or = 65535
	}
	if og > 65535 {
		og = 65535
	}
	if ob > 65535 {
		ob = 65535
	}
	return color.RGBA{
		R: uint8(or >> 8),
		G: uint8(og >> 8),
		B: uint8(ob >> 8),
		A: 255,
	}
}

func flattenToOpaqueRGBA(src image.Image) *image.RGBA {
	bounds := src.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 {
		w = 1
	}
	if h <= 0 {
		h = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dst.SetRGBA(x, y, compositeOverWhite(src.At(bounds.Min.X+x, bounds.Min.Y+y)))
		}
	}
	return dst
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func resizeImageBilinear(src image.Image, dstW, dstH int) *image.RGBA {
	bounds := src.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 1, 1))
	}
	if dstW <= 0 {
		dstW = 1
	}
	if dstH <= 0 {
		dstH = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xScale := float64(srcW) / float64(dstW)
	yScale := float64(srcH) / float64(dstH)

	for dy := 0; dy < dstH; dy++ {
		sy := (float64(dy)+0.5)*yScale - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y0 >= srcH {
			y0 = srcH - 1
		}
		if y1 >= srcH {
			y1 = srcH - 1
		}
		fy := sy - float64(y0)
		if fy < 0 {
			fy = 0
		}

		for dx := 0; dx < dstW; dx++ {
			sx := (float64(dx)+0.5)*xScale - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x0 >= srcW {
				x0 = srcW - 1
			}
			if x1 >= srcW {
				x1 = srcW - 1
			}
			fx := sx - float64(x0)
			if fx < 0 {
				fx = 0
			}

			c00 := compositeOverWhite(src.At(bounds.Min.X+x0, bounds.Min.Y+y0))
			c10 := compositeOverWhite(src.At(bounds.Min.X+x1, bounds.Min.Y+y0))
			c01 := compositeOverWhite(src.At(bounds.Min.X+x0, bounds.Min.Y+y1))
			c11 := compositeOverWhite(src.At(bounds.Min.X+x1, bounds.Min.Y+y1))

			w00 := (1 - fx) * (1 - fy)
			w10 := fx * (1 - fy)
			w01 := (1 - fx) * fy
			w11 := fx * fy

			r := float64(c00.R)*w00 + float64(c10.R)*w10 + float64(c01.R)*w01 + float64(c11.R)*w11
			g := float64(c00.G)*w00 + float64(c10.G)*w10 + float64(c01.G)*w01 + float64(c11.G)*w11
			b := float64(c00.B)*w00 + float64(c10.B)*w10 + float64(c01.B)*w01 + float64(c11.B)*w11

			dst.SetRGBA(dx, dy, color.RGBA{
				R: clampByte(r),
				G: clampByte(g),
				B: clampByte(b),
				A: 255,
			})
		}
	}

	return dst
}

func optimizeSingleVisionImage(img models.ImageAttachment, maxDim, quality, skipBelowBytes int) models.ImageAttachment {
	if img.DataBase64 == "" {
		return img
	}
	rawBytes, err := base64.StdEncoding.DecodeString(img.DataBase64)
	if err != nil || len(rawBytes) == 0 {
		return img
	}
	if len(rawBytes) <= skipBelowBytes && strings.EqualFold(img.MimeType, "image/jpeg") {
		return img
	}

	decoded, _, decErr := image.Decode(bytes.NewReader(rawBytes))
	if decErr != nil {
		return img
	}

	bounds := decoded.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return img
	}

	longest := srcW
	if srcH > longest {
		longest = srcH
	}

	var outImg *image.RGBA
	if maxDim > 0 && longest > maxDim {
		scale := float64(maxDim) / float64(longest)
		dstW := int(float64(srcW)*scale + 0.5)
		dstH := int(float64(srcH)*scale + 0.5)
		outImg = resizeImageBilinear(decoded, dstW, dstH)
	} else {
		outImg = flattenToOpaqueRGBA(decoded)
	}

	var buf bytes.Buffer
	if encErr := jpeg.Encode(&buf, outImg, &jpeg.Options{Quality: quality}); encErr != nil || buf.Len() == 0 {
		return img
	}

	// Only replace if the optimized JPEG is genuinely smaller than the original payload
	if buf.Len() < len(rawBytes) {
		img.MimeType = "image/jpeg"
		img.DataBase64 = base64.StdEncoding.EncodeToString(buf.Bytes())
	}
	return img
}

func runVisionImagePass(images []models.ImageAttachment, maxDim, quality, skipBelowBytes int) []models.ImageAttachment {
	if len(images) == 0 {
		return images
	}
	out := make([]models.ImageAttachment, len(images))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup

	for idx, img := range images {
		wg.Add(1)
		go func(i int, target models.ImageAttachment) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = optimizeSingleVisionImage(target, maxDim, quality, skipBelowBytes)
		}(idx, img)
	}
	wg.Wait()
	return out
}

func totalVisionBase64Bytes(images []models.ImageAttachment) int {
	total := 0
	for _, img := range images {
		total += len(img.DataBase64)
	}
	return total
}

// optimizeVisionImages downscales and JPEG-compresses the in-memory AI vision copies
// (never mutating stored R2 assets) so up to 20 large screenshots fit cleanly within
// both official multimodal token budgets and proxy request-size estimators.
func optimizeVisionImages(images []models.ImageAttachment, maxTotalBase64Bytes int) []models.ImageAttachment {
	if len(images) == 0 {
		return images
	}
	maxDim, quality, skipBelow := visionCompressionSettings(len(images))
	out := runVisionImagePass(images, maxDim, quality, skipBelow)

	if maxTotalBase64Bytes > 0 && totalVisionBase64Bytes(out) > maxTotalBase64Bytes {
		out = runVisionImagePass(out, 680, 56, 28*1024)
	}
	if maxTotalBase64Bytes > 0 && totalVisionBase64Bytes(out) > maxTotalBase64Bytes {
		out = runVisionImagePass(out, 540, 48, 16*1024)
	}
	return out
}

// compactVisionImagesForRetry aggressively compresses vision images when an upstream
// provider rejects the prompt as too large for its token/body limit.
func compactVisionImagesForRetry(images []models.ImageAttachment) []models.ImageAttachment {
	if len(images) == 0 {
		return nil
	}
	out := runVisionImagePass(images, 512, 48, 12*1024)
	if totalVisionBase64Bytes(out) <= retryVisionTotalBase64Budget {
		return out
	}

	// Still above retry budget: keep as many images as fit inside the compact cap
	trimmed := make([]models.ImageAttachment, 0, len(out))
	used := 0
	for _, img := range out {
		if used+len(img.DataBase64) > retryVisionTotalBase64Budget && len(trimmed) > 0 {
			break
		}
		used += len(img.DataBase64)
		trimmed = append(trimmed, img)
	}
	return trimmed
}

func messagesHaveImages(messages []models.Message) bool {
	for i := range messages {
		if len(messages[i].Images) > 0 {
			return true
		}
	}
	return false
}

func clearMessageImages(messages []models.Message) {
	for i := range messages {
		if len(messages[i].Images) > 0 {
			messages[i].Images = nil
		}
	}
}

func compactMessageImages(messages []models.Message) (imageCount int, base64Bytes int) {
	for i := range messages {
		if len(messages[i].Images) > 0 {
			messages[i].Images = compactVisionImagesForRetry(messages[i].Images)
			imageCount += len(messages[i].Images)
			base64Bytes += totalVisionBase64Bytes(messages[i].Images)
		}
	}
	return imageCount, base64Bytes
}

// isPromptPayloadTooLargeError detects provider rejections specifically caused by
// oversized image/prompt payloads (including third-party proxy 402 pre-flight estimators
// that say "Your prompt requires approximately X tokens... Please reduce your prompt size").
func isPromptPayloadTooLargeError(errStr string) bool {
	lower := strings.ToLower(errStr)
	return strings.Contains(lower, "reduce your prompt size") ||
		strings.Contains(lower, "prompt requires approximately") ||
		strings.Contains(lower, "payload too large") ||
		strings.Contains(lower, "request too large") ||
		strings.Contains(lower, "entity too large") ||
		strings.Contains(lower, "413") ||
		strings.Contains(lower, "too many images") ||
		strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "input is too long") ||
		(strings.Contains(lower, "image") && (strings.Contains(lower, "too large") || strings.Contains(lower, "exceeds")))
}
