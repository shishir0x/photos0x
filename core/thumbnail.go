package core

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// maxThumbnailDecodeDim bounds full-frame image decoding to avoid multi-GB
	// transient RGBA allocations when multiple workers process huge photos.
	maxThumbnailDecodeDim = 6000
	maxExifHeaderScan     = 128 * 1024
)

var supportedThumbnailExts = map[string]bool{
	".jpg":  true,
	".jpeg": true,
	".png":  true,
	".gif":  true,
}

// GenerateThumbnail produces a data URL (data:image/jpeg;base64,...) for image files resized
// to fit within maxDim x maxDim pixels. Returns empty string if unsupported or on error.
func GenerateThumbnail(filePath string, maxDim int) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	if !supportedThumbnailExts[ext] {
		return ""
	}
	if maxDim <= 0 {
		maxDim = 40
	}

	f, err := os.Open(filePath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	var img image.Image

	// Fast path for JPEG: extract embedded EXIF thumbnail from APP1 if present,
	// avoiding a full multi-megapixel decode.
	if ext == ".jpg" || ext == ".jpeg" {
		if thumbBytes := extractJPEGExifThumbnail(f); len(thumbBytes) > 0 {
			if decoded, err := jpeg.Decode(bytes.NewReader(thumbBytes)); err == nil {
				img = decoded
			}
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil && img == nil {
			return ""
		}
	}

	if img == nil {
		// Quick config check to avoid loading huge images into memory
		cfg, _, err := image.DecodeConfig(f)
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxThumbnailDecodeDim || cfg.Height > maxThumbnailDecodeDim {
			return ""
		}

		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return ""
		}

		img, _, err = image.Decode(f)
		if err != nil {
			return ""
		}
	}

	bounds := img.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 {
		return ""
	}

	var targetW, targetH int
	if w > h {
		targetW = maxDim
		targetH = max(1, (h*maxDim)/w)
	} else {
		targetH = maxDim
		targetW = max(1, (w*maxDim)/h)
	}

	dst := downsampleToRGBA(img, targetW, targetH)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 65}); err != nil {
		return ""
	}

	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

// downsampleToRGBA resizes img into targetW x targetH using direct pixel
// access for common decoded formats to avoid per-pixel interface allocations.
func downsampleToRGBA(img image.Image, targetW, targetH int) *image.RGBA {
	bounds := img.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, targetW, targetH))

	switch src := img.(type) {
	case *image.RGBA:
		for y := 0; y < targetH; y++ {
			srcY := bounds.Min.Y + (y * h / targetH)
			dstRow := y * dst.Stride
			for x := 0; x < targetW; x++ {
				srcX := bounds.Min.X + (x * w / targetW)
				sOff := src.PixOffset(srcX, srcY)
				dOff := dstRow + x*4
				copy(dst.Pix[dOff:dOff+4], src.Pix[sOff:sOff+4])
			}
		}
	case *image.NRGBA:
		for y := 0; y < targetH; y++ {
			srcY := bounds.Min.Y + (y * h / targetH)
			dstRow := y * dst.Stride
			for x := 0; x < targetW; x++ {
				srcX := bounds.Min.X + (x * w / targetW)
				sOff := src.PixOffset(srcX, srcY)
				dOff := dstRow + x*4
				copy(dst.Pix[dOff:dOff+4], src.Pix[sOff:sOff+4])
			}
		}
	case *image.YCbCr:
		for y := 0; y < targetH; y++ {
			srcY := bounds.Min.Y + (y * h / targetH)
			dstRow := y * dst.Stride
			for x := 0; x < targetW; x++ {
				srcX := bounds.Min.X + (x * w / targetW)
				yOff := src.YOffset(srcX, srcY)
				cOff := src.COffset(srcX, srcY)
				r, g, b := color.YCbCrToRGB(src.Y[yOff], src.Cb[cOff], src.Cr[cOff])
				dOff := dstRow + x*4
				dst.Pix[dOff] = r
				dst.Pix[dOff+1] = g
				dst.Pix[dOff+2] = b
				dst.Pix[dOff+3] = 255
			}
		}
	default:
		for y := 0; y < targetH; y++ {
			srcY := bounds.Min.Y + (y * h / targetH)
			for x := 0; x < targetW; x++ {
				srcX := bounds.Min.X + (x * w / targetW)
				dst.Set(x, y, img.At(srcX, srcY))
			}
		}
	}

	return dst
}

// extractJPEGExifThumbnail scans the JPEG header APP1 (Exif) segment for an
// embedded thumbnail JPEG (SOI 0xFFD8 .. EOI 0xFFD9).
func extractJPEGExifThumbnail(r io.Reader) []byte {
	buf := make([]byte, maxExifHeaderScan)
	n, err := io.ReadFull(r, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil
	}
	buf = buf[:n]
	if len(buf) < 4 || buf[0] != 0xFF || buf[1] != 0xD8 {
		return nil
	}

	pos := 2
	for pos+4 <= len(buf) {
		if buf[pos] != 0xFF {
			break
		}
		marker := buf[pos+1]
		if marker == 0xDA || marker == 0xD9 { // SOS or EOI
			break
		}
		if marker == 0x00 || (marker >= 0xD0 && marker <= 0xD7) {
			pos += 2
			continue
		}
		segLen := int(binary.BigEndian.Uint16(buf[pos+2 : pos+4]))
		if segLen < 2 || pos+2+segLen > len(buf) {
			break
		}
		if marker == 0xE1 && segLen > 8 && bytes.Equal(buf[pos+4:pos+10], []byte("Exif\x00\x00")) {
			exifData := buf[pos+10 : pos+2+segLen]
			soi := bytes.Index(exifData, []byte{0xFF, 0xD8, 0xFF})
			if soi >= 0 {
				eoi := bytes.LastIndex(exifData[soi:], []byte{0xFF, 0xD9})
				if eoi > 0 {
					return exifData[soi : soi+eoi+2]
				}
			}
		}
		pos += 2 + segLen
	}
	return nil
}

