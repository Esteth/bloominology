package imaging

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
)

type Options struct {
	Width           int
	Height          int
	Quality         int
	SaturationBoost float64
	ContrastBoost   float64
}

// RenderForFrame decodes JPEG/PNG/GIF, applies JPEG EXIF orientation, smart-crops to
// target aspect ratio, resizes with Catmull-Rom interpolation, and encodes baseline JPEG.
func RenderForFrame(raw []byte, opts Options) ([]byte, error) {
	if opts.Width <= 0 || opts.Height <= 0 {
		return nil, fmt.Errorf("invalid target dimensions %dx%d", opts.Width, opts.Height)
	}

	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}

	rgba := toOpaqueRGBA(img)
	if orient := readJPEGExifOrientation(raw); orient > 1 && orient <= 8 {
		rgba = applyOrientation(rgba, orient)
	}

	cropRect := computeSmartCropRect(rgba, opts.Width, opts.Height)
	cropped := cropRGBA(rgba, cropRect)
	resized := resizeCatmullRom(cropped, opts.Width, opts.Height)

	if math.Abs(opts.SaturationBoost-1.0) > 1e-3 || math.Abs(opts.ContrastBoost-1.0) > 1e-3 {
		applyColorAdjustments(resized, opts.SaturationBoost, opts.ContrastBoost)
	}

	q := opts.Quality
	if q < 50 {
		q = 50
	} else if q > 95 {
		q = 95
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, resized, &jpeg.Options{Quality: q}); err != nil {
		return nil, fmt.Errorf("encode jpeg: %w", err)
	}
	return buf.Bytes(), nil
}

func toOpaqueRGBA(src image.Image) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			if a == 0xffff {
				dst.SetRGBA(x, y, color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(bl >> 8), A: 255})
			} else {
				// Composite premultiplied RGBA over white
				inv := 0xffff - a
				dst.SetRGBA(x, y, color.RGBA{
					R: uint8((r + inv) >> 8),
					G: uint8((g + inv) >> 8),
					B: uint8((bl + inv) >> 8),
					A: 255,
				})
			}
		}
	}
	return dst
}

// readJPEGExifOrientation extracts the EXIF Orientation tag (1..8) from a JPEG header.
func readJPEGExifOrientation(data []byte) int {
	if len(data) < 12 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 < len(data) {
		if data[pos] != 0xFF {
			return 1
		}
		marker := data[pos+1]
		if marker == 0xDA || marker == 0xD9 { // SOS or EOI
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		if segLen < 2 || pos+2+segLen > len(data) {
			return 1
		}
		if marker == 0xE1 && segLen >= 16 {
			seg := data[pos+4 : pos+2+segLen]
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				return parseTIFFOrientation(seg[6:])
			}
		}
		pos += 2 + segLen
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(tiff[2:4]) != 42 {
		return 1
	}
	ifdOff := int(bo.Uint32(tiff[4:8]))
	if ifdOff < 8 || ifdOff+2 > len(tiff) {
		return 1
	}
	numEntries := int(bo.Uint16(tiff[ifdOff : ifdOff+2]))
	for i := 0; i < numEntries; i++ {
		off := ifdOff + 2 + i*12
		if off+12 > len(tiff) {
			break
		}
		tag := bo.Uint16(tiff[off : off+2])
		if tag == 0x0112 { // Orientation
			val := int(bo.Uint16(tiff[off+8 : off+10]))
			if val >= 1 && val <= 8 {
				return val
			}
		}
	}
	return 1
}

func applyOrientation(src *image.RGBA, orient int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	var dst *image.RGBA
	switch orient {
	case 2: // Flip horizontal
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(w-1-x, y, src.RGBAAt(x, y))
			}
		}
	case 3: // Rotate 180
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(w-1-x, h-1-y, src.RGBAAt(x, y))
			}
		}
	case 4: // Flip vertical
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(x, h-1-y, src.RGBAAt(x, y))
			}
		}
	case 5: // Transpose
		dst = image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(y, x, src.RGBAAt(x, y))
			}
		}
	case 6: // Rotate 90 CW
		dst = image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(h-1-y, x, src.RGBAAt(x, y))
			}
		}
	case 7: // Transverse
		dst = image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(h-1-y, w-1-x, src.RGBAAt(x, y))
			}
		}
	case 8: // Rotate 270 CW (90 CCW)
		dst = image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.SetRGBA(y, w-1-x, src.RGBAAt(x, y))
			}
		}
	default:
		return src
	}
	return dst
}

func computeSmartCropRect(src *image.RGBA, targetW, targetH int) image.Rectangle {
	srcW, srcH := src.Bounds().Dx(), src.Bounds().Dy()
	targetRatio := float64(targetW) / float64(targetH)
	srcRatio := float64(srcW) / float64(srcH)

	if math.Abs(srcRatio-targetRatio) < 1e-3 {
		return image.Rect(0, 0, srcW, srcH)
	}

	// Downscale grayscale luminance for fast edge-energy analysis
	const maxDim = 160.0
	scale := math.Min(1.0, maxDim/float64(max(srcW, srcH)))
	aw := max(16, int(math.Round(float64(srcW)*scale)))
	ah := max(16, int(math.Round(float64(srcH)*scale)))

	luma := make([]float64, aw*ah)
	for y := 0; y < ah; y++ {
		sy := min(srcH-1, int(float64(y)*float64(srcH)/float64(ah)))
		for x := 0; x < aw; x++ {
			sx := min(srcW-1, int(float64(x)*float64(srcW)/float64(aw)))
			c := src.RGBAAt(sx, sy)
			luma[y*aw+x] = 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
		}
	}

	// Edge magnitude map (simple Sobel-like gradient)
	edges := make([]float64, aw*ah)
	for y := 1; y < ah-1; y++ {
		for x := 1; x < aw-1; x++ {
			gx := luma[y*aw+(x+1)] - luma[y*aw+(x-1)]
			gy := luma[(y+1)*aw+x] - luma[(y-1)*aw+x]
			edges[y*aw+x] = math.Abs(gx) + math.Abs(gy)
		}
	}

	if srcRatio > targetRatio {
		// Wider than target -> crop horizontally
		cropW := clampInt(int(math.Round(float64(srcH)*targetRatio)), 1, srcW)
		winW := clampInt(int(math.Round(float64(ah)*targetRatio)), 1, aw)

		colEnergy := make([]float64, aw)
		for y := 0; y < ah; y++ {
			rowOff := y * aw
			for x := 0; x < aw; x++ {
				colEnergy[x] += edges[rowOff+x]
			}
		}
		prefix := make([]float64, aw+1)
		for x := 0; x < aw; x++ {
			prefix[x+1] = prefix[x] + colEnergy[x]
		}

		maxX := aw - winW
		if maxX <= 0 {
			left := (srcW - cropW) / 2
			return image.Rect(left, 0, left+cropW, srcH)
		}

		bestX := maxX / 2
		bestScore := -1.0
		centerX := float64(maxX) / 2.0
		for x := 0; x <= maxX; x++ {
			energy := prefix[x+winW] - prefix[x]
			dist := math.Abs(float64(x)-centerX) / math.Max(1.0, centerX)
			score := energy * (1.0 + 0.12*(1.0-dist))
			if score > bestScore {
				bestScore = score
				bestX = x
			}
		}

		left := clampInt(int(math.Round((float64(bestX)/float64(maxX))*float64(srcW-cropW))), 0, srcW-cropW)
		return image.Rect(left, 0, left+cropW, srcH)
	}

	// Taller than target -> crop vertically (upper-third preference for portraits)
	cropH := clampInt(int(math.Round(float64(srcW)/targetRatio)), 1, srcH)
	winH := clampInt(int(math.Round(float64(aw)/targetRatio)), 1, ah)

	rowEnergy := make([]float64, ah)
	for y := 0; y < ah; y++ {
		rowOff := y * aw
		sum := 0.0
		for x := 0; x < aw; x++ {
			sum += edges[rowOff+x]
		}
		rowEnergy[y] = sum
	}
	prefix := make([]float64, ah+1)
	for y := 0; y < ah; y++ {
		prefix[y+1] = prefix[y] + rowEnergy[y]
	}

	maxY := ah - winH
	if maxY <= 0 {
		top := (srcH - cropH) / 2
		return image.Rect(0, top, srcW, top+cropH)
	}

	prefY := float64(maxY) * 0.35
	bestY := int(math.Round(prefY))
	bestScore := -1.0
	for y := 0; y <= maxY; y++ {
		energy := prefix[y+winH] - prefix[y]
		dist := math.Abs(float64(y)-prefY) / math.Max(1.0, float64(maxY))
		score := energy * (1.0 + 0.15*(1.0-dist))
		if score > bestScore {
			bestScore = score
			bestY = y
		}
	}

	top := clampInt(int(math.Round((float64(bestY)/float64(maxY))*float64(srcH-cropH))), 0, srcH-cropH)
	return image.Rect(0, top, srcW, top+cropH)
}

func cropRGBA(src *image.RGBA, r image.Rectangle) *image.RGBA {
	w, h := r.Dx(), r.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		srcOff := (r.Min.Y+y)*src.Stride + r.Min.X*4
		dstOff := y * dst.Stride
		copy(dst.Pix[dstOff:dstOff+w*4], src.Pix[srcOff:srcOff+w*4])
	}
	return dst
}

func catmullRom(t float64) float64 {
	t = math.Abs(t)
	if t <= 1.0 {
		return (1.5*t-2.5)*t*t + 1.0
	}
	if t < 2.0 {
		return ((-0.5*t+2.5)*t-4.0)*t + 2.0
	}
	return 0
}

// resizeCatmullRom performs a separable two-pass Catmull-Rom resize.
func resizeCatmullRom(src *image.RGBA, dstW, dstH int) *image.RGBA {
	srcW, srcH := src.Bounds().Dx(), src.Bounds().Dy()
	if srcW == dstW && srcH == dstH {
		return src
	}

	// Pass 1: Horizontal (srcW x srcH -> dstW x srcH)
	tmp := image.NewRGBA(image.Rect(0, 0, dstW, srcH))
	xScale := float64(srcW) / float64(dstW)
	xSupport := math.Max(2.0, 2.0*xScale)
	xInvScale := math.Min(1.0, 1.0/xScale)

	for dx := 0; dx < dstW; dx++ {
		center := (float64(dx)+0.5)*xScale - 0.5
		left := max(0, int(math.Floor(center-xSupport)))
		right := min(srcW-1, int(math.Ceil(center+xSupport)))
		weights := make([]float64, right-left+1)
		wSum := 0.0
		for i, sx := 0, left; sx <= right; i, sx = i+1, sx+1 {
			w := catmullRom((float64(sx) - center) * xInvScale)
			weights[i] = w
			wSum += w
		}
		if wSum == 0 {
			wSum = 1
		}
		for sy := 0; sy < srcH; sy++ {
			var r, g, b float64
			rowOff := sy * src.Stride
			for i, sx := 0, left; sx <= right; i, sx = i+1, sx+1 {
				w := weights[i]
				off := rowOff + sx*4
				r += float64(src.Pix[off]) * w
				g += float64(src.Pix[off+1]) * w
				b += float64(src.Pix[off+2]) * w
			}
			dOff := sy*tmp.Stride + dx*4
			tmp.Pix[dOff] = clampByte(r / wSum)
			tmp.Pix[dOff+1] = clampByte(g / wSum)
			tmp.Pix[dOff+2] = clampByte(b / wSum)
			tmp.Pix[dOff+3] = 255
		}
	}

	// Pass 2: Vertical (dstW x srcH -> dstW x dstH)
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	yScale := float64(srcH) / float64(dstH)
	ySupport := math.Max(2.0, 2.0*yScale)
	yInvScale := math.Min(1.0, 1.0/yScale)

	for dy := 0; dy < dstH; dy++ {
		center := (float64(dy)+0.5)*yScale - 0.5
		top := max(0, int(math.Floor(center-ySupport)))
		bottom := min(srcH-1, int(math.Ceil(center+ySupport)))
		weights := make([]float64, bottom-top+1)
		wSum := 0.0
		for i, sy := 0, top; sy <= bottom; i, sy = i+1, sy+1 {
			w := catmullRom((float64(sy) - center) * yInvScale)
			weights[i] = w
			wSum += w
		}
		if wSum == 0 {
			wSum = 1
		}
		dRowOff := dy * dst.Stride
		for dx := 0; dx < dstW; dx++ {
			var r, g, b float64
			for i, sy := 0, top; sy <= bottom; i, sy = i+1, sy+1 {
				w := weights[i]
				off := sy*tmp.Stride + dx*4
				r += float64(tmp.Pix[off]) * w
				g += float64(tmp.Pix[off+1]) * w
				b += float64(tmp.Pix[off+2]) * w
			}
			dOff := dRowOff + dx*4
			dst.Pix[dOff] = clampByte(r / wSum)
			dst.Pix[dOff+1] = clampByte(g / wSum)
			dst.Pix[dOff+2] = clampByte(b / wSum)
			dst.Pix[dOff+3] = 255
		}
	}
	return dst
}

func applyColorAdjustments(img *image.RGBA, sat, contrast float64) {
	for i := 0; i < len(img.Pix); i += 4 {
		r := float64(img.Pix[i])
		g := float64(img.Pix[i+1])
		b := float64(img.Pix[i+2])

		if math.Abs(sat-1.0) > 1e-3 {
			luma := 0.299*r + 0.587*g + 0.114*b
			r = luma + (r-luma)*sat
			g = luma + (g-luma)*sat
			b = luma + (b-luma)*sat
		}
		if math.Abs(contrast-1.0) > 1e-3 {
			r = (r-128.0)*contrast + 128.0
			g = (g-128.0)*contrast + 128.0
			b = (b-128.0)*contrast + 128.0
		}

		img.Pix[i] = clampByte(r)
		img.Pix[i+1] = clampByte(g)
		img.Pix[i+2] = clampByte(b)
	}
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
