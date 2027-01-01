package media

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// runTestFFmpeg runs ffmpeg for a test's own setup and returns its stdout.
func runTestFFmpeg(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error"}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg %v: %v", args, err)
	}
	return out
}

// webpSize reads the dimensions of a still, lossy WebP from its header. Any
// other kind, an animation included, fails the test.
func webpSize(t *testing.T, path string) (width, height int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if len(data) < 30 || string(data[:4]) != "RIFF" || string(data[8:16]) != "WEBPVP8 " {
		t.Fatalf("%s is not a still lossy WebP (header %q)", filepath.Base(path), data[:min(len(data), 16)])
	}
	return int(binary.LittleEndian.Uint16(data[26:]) & 0x3fff), int(binary.LittleEndian.Uint16(data[28:]) & 0x3fff)
}

// The size cap applies to the longer side, so a vertical stream's thumbnails
// are as large as a widescreen one's, and a small video is never enlarged.
func TestExtractFramesSizes(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}

	type dims struct{ w, h int }
	tests := []struct {
		name                string
		video               string
		thumb, medium, full dims
	}{
		{"widescreen", "1280x720", dims{180, 101}, dims{320, 180}, dims{1280, 720}},
		{"vertical", "720x1280", dims{101, 180}, dims{180, 320}, dims{720, 1280}},
		{"smaller than medium", "256x144", dims{180, 101}, dims{256, 144}, dims{256, 144}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			in := filepath.Join(dir, "in.raw")
			runTestFFmpeg(t, "-f", "lavfi", "-i", "testsrc2=s="+test.video+":r=10:d=0.5", "-c:v", "mpeg2video", "-f", "mpegts", in)

			thumb, medium, full := in+"_t.webp", in+"_m.webp", in+".webp"
			err := FFmpeg{}.ExtractFrames(context.Background(), in, []FrameOutput{
				{Path: thumb, MaxSide: 180},
				{Path: medium, MaxSide: 320},
				{Path: full},
			})
			if err != nil {
				t.Fatalf("ExtractFrames: %v", err)
			}
			for path, want := range map[string]dims{thumb: test.thumb, medium: test.medium, full: test.full} {
				if w, h := webpSize(t, path); w != want.w || h != want.h {
					t.Errorf("%s is %dx%d, want %dx%d", filepath.Base(path), w, h, want.w, want.h)
				}
			}
		})
	}
}

// HD video stores its colors as BT.709 and WebP as BT.601. Copied across
// without converting, this green comes out about 20 levels too bright.
func TestExtractFramesKeepsColors(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}

	dir := t.TempDir()
	in := filepath.Join(dir, "in.raw")
	runTestFFmpeg(t, "-f", "lavfi", "-i", "color=c=0x00C000:s=1280x720:r=10:d=0.5",
		"-vf", "scale=out_color_matrix=bt709:out_range=tv,format=yuv420p",
		"-c:v", "mpeg2video", "-q:v", "1", "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
		"-f", "mpegts", in)

	full, thumb := in+".webp", in+"_t.webp"
	if err := (FFmpeg{}).ExtractFrames(context.Background(), in, []FrameOutput{{Path: full}, {Path: thumb, MaxSide: 180}}); err != nil {
		t.Fatalf("ExtractFrames: %v", err)
	}
	for _, path := range []string{full, thumb} {
		// Read back the way a browser does: always as BT.601.
		rgb := runTestFFmpeg(t, "-i", path, "-vf", "scale=in_color_matrix=bt601:in_range=tv,format=rgb24", "-f", "rawvideo", "-")
		if len(rgb) < 3 {
			t.Fatalf("%s decoded to %d bytes", filepath.Base(path), len(rgb))
		}
		for i, want := range []int{0x00, 0xC0, 0x00} {
			if got := int(rgb[i]); got < want-6 || got > want+6 {
				t.Errorf("%s: first pixel is %v, want about [0 192 0]", filepath.Base(path), rgb[:3])
				break
			}
		}
	}
}
