package core

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateThumbnail(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Create a valid test PNG image
	imgPath := filepath.Join(tempDir, "test.png")
	img := image.NewRGBA(image.Rect(0, 0, 100, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 100; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	f, err := os.Create(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	// Generate thumbnail
	thumb := GenerateThumbnail(imgPath, 40)
	if thumb == "" {
		t.Fatal("expected non-empty thumbnail for valid PNG")
	}
	if !strings.HasPrefix(thumb, "data:image/jpeg;base64,") {
		t.Fatalf("expected data URL prefix, got %s", thumb[:min(30, len(thumb))])
	}

	// 2. Unsupported file extension
	txtPath := filepath.Join(tempDir, "test.txt")
	_ = os.WriteFile(txtPath, []byte("not an image"), 0o644)
	if thumbTxt := GenerateThumbnail(txtPath, 40); thumbTxt != "" {
		t.Fatalf("expected empty thumbnail for text file, got %s", thumbTxt)
	}

	// 3. Non-existent file
	if thumbMissing := GenerateThumbnail(filepath.Join(tempDir, "missing.png"), 40); thumbMissing != "" {
		t.Fatalf("expected empty thumbnail for missing file, got %s", thumbMissing)
	}
}

func buildJPEGWithExifThumbnail(t testing.TB, mainW, mainH, thumbW, thumbH int) []byte {
	t.Helper()
	var mainBuf bytes.Buffer
	mainImg := image.NewRGBA(image.Rect(0, 0, mainW, mainH))
	if err := jpeg.Encode(&mainBuf, mainImg, &jpeg.Options{Quality: 50}); err != nil {
		t.Fatal(err)
	}
	mainBytes := mainBuf.Bytes()

	var thumbBuf bytes.Buffer
	thumbImg := image.NewRGBA(image.Rect(0, 0, thumbW, thumbH))
	if err := jpeg.Encode(&thumbBuf, thumbImg, &jpeg.Options{Quality: 50}); err != nil {
		t.Fatal(err)
	}
	thumbBytes := thumbBuf.Bytes()

	// Wrap thumbBytes inside APP1 "Exif\x00\x00" right after SOI (0xFF 0xD8).
	var app1 bytes.Buffer
	app1.Write([]byte{0xFF, 0xE1})
	segLen := uint16(2 + 6 + len(thumbBytes))
	_ = binary.Write(&app1, binary.BigEndian, segLen)
	app1.WriteString("Exif\x00\x00")
	app1.Write(thumbBytes)

	var out bytes.Buffer
	out.Write(mainBytes[:2])
	out.Write(app1.Bytes())
	out.Write(mainBytes[2:])
	return out.Bytes()
}

func TestGenerateThumbnail_ExifFastPath(t *testing.T) {
	p := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(p, buildJPEGWithExifThumbnail(t, 1200, 900, 160, 120), 0o600); err != nil {
		t.Fatal(err)
	}
	thumb := GenerateThumbnail(p, 48)
	if !strings.HasPrefix(thumb, "data:image/jpeg;base64,") {
		t.Fatalf("expected valid thumbnail data URL, got %q", thumb)
	}
}

func BenchmarkGenerateThumbnail_ExifJPEG(b *testing.B) {
	p := filepath.Join(b.TempDir(), "large.jpg")
	if err := os.WriteFile(p, buildJPEGWithExifThumbnail(b, 2000, 1500, 160, 120), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if thumb := GenerateThumbnail(p, 48); thumb == "" {
			b.Fatal("empty thumbnail")
		}
	}
}

func BenchmarkGenerateThumbnail_PlainJPEG(b *testing.B) {
	p := filepath.Join(b.TempDir(), "plain.jpg")
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2000, 1500)), &jpeg.Options{Quality: 75}); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if thumb := GenerateThumbnail(p, 48); thumb == "" {
			b.Fatal("empty thumbnail")
		}
	}
}

