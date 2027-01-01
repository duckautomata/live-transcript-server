// Package media wraps the server's ffmpeg invocations and raw-audio merging.
package media

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// Processor is the ffmpeg seam. It replaces the old mutable package-level
// Ffmpeg* function vars: tests substitute a fake Processor instead of
// swapping globals.
//
// Every method takes a context and stops (killing ffmpeg) when it ends, so a
// caller that gives up does not leave an encode burning CPU behind it.
type Processor interface {
	// Convert transcodes inputPath into outputPath, dropping any video
	// stream.
	Convert(ctx context.Context, inputPath, outputPath string) error

	// Remux rewrites inputPath's container into outputPath without
	// re-encoding.
	Remux(ctx context.Context, inputPath, outputPath string) error

	// Trim copies the [start, end) span of inputPath (seconds) into
	// outputPath without re-encoding.
	Trim(ctx context.Context, inputPath, outputPath string, start, end float64) error

	// ExtractFrames writes the first video frame of inputPath to every output
	// as WebP, decoding the input once.
	ExtractFrames(ctx context.Context, inputPath string, outputs []FrameOutput) error
}

// FrameOutput is one image written by ExtractFrames.
type FrameOutput struct {
	Path string

	// MaxSide caps the longer side in pixels, with the aspect ratio preserved.
	// Capping the longer side rather than the height gives a vertical video a
	// thumbnail as large as a widescreen one. 0 keeps the video's own size, and
	// a frame is never enlarged.
	MaxSide int
}

// FFmpeg implements Processor by shelling out to the ffmpeg binary on PATH.
// exec.Command fails naturally where ffmpeg is absent.
type FFmpeg struct{}

var _ Processor = FFmpeg{}

// runFFmpeg runs ffmpeg with args under ctx. When ctx ends first, the process
// is killed and the returned error wraps ctx's error rather than the bare
// "signal: killed": callers tell a caller that went away from a real ffmpeg
// failure with errors.Is(err, context.Canceled).
func runFFmpeg(ctx context.Context, what string, args ...string) error {
	output, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput() // Capture both stdout and stderr
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("ffmpeg %s stopped: %w", what, ctxErr)
	}
	return fmt.Errorf("ffmpeg %s failed: %w, output: %s", what, err, string(output))
}

func (FFmpeg) Remux(ctx context.Context, inputPath, outputPath string) error {
	return runFFmpeg(ctx, "conversion",
		"-i", inputPath,
		"-c", "copy",
		"-movflags", "+faststart",
		"-y",
		outputPath)
}

func (FFmpeg) Convert(ctx context.Context, inputPath, outputPath string) error {
	// -vn disables video recording, keeping only the audio channel
	return runFFmpeg(ctx, "conversion", "-i", inputPath, "-vn", "-movflags", "+faststart", "-y", outputPath)
}

func (FFmpeg) ExtractFrames(ctx context.Context, inputPath string, outputs []FrameOutput) error {
	return runFFmpeg(ctx, "frame extraction", frameArgs(inputPath, outputs)...)
}

// frameArgs builds the ffmpeg arguments for ExtractFrames: the frame is split
// into one scaled copy per output.
func frameArgs(inputPath string, outputs []FrameOutput) []string {
	var graph strings.Builder
	fmt.Fprintf(&graph, "[0:v]split=%d", len(outputs))
	for i := range outputs {
		fmt.Fprintf(&graph, "[in%d]", i)
	}
	for i, out := range outputs {
		size := ""
		if out.MaxSide > 0 {
			size = fmt.Sprintf("w='min(%[1]d,iw)':h='min(%[1]d,ih)':force_original_aspect_ratio=decrease:flags=lanczos:", out.MaxSide)
		}
		// WebP is always read as BT.601, while HD video is BT.709. ffmpeg does
		// not convert between them by itself, which visibly shifts the colors.
		fmt.Fprintf(&graph, ";[in%d]scale=%sout_color_matrix=bt601:out_range=tv[out%d]", i, size, i)
	}

	args := []string{"-hide_banner", "-loglevel", "error", "-i", inputPath, "-filter_complex", graph.String()}
	for i, out := range outputs {
		args = append(args,
			"-map", fmt.Sprintf("[out%d]", i),
			"-frames:v", "1",
			"-c:v", "libwebp", // the default for .webp is the animation encoder
			"-pix_fmt", "yuv420p",
			"-quality", "75",
			"-y",
			out.Path)
	}
	return args
}

func (FFmpeg) Trim(ctx context.Context, inputPath, outputPath string, start, end float64) error {
	duration := end - start
	if duration <= 0 {
		return fmt.Errorf("invalid duration: %f", duration)
	}

	return runFFmpeg(ctx, "trim",
		"-ss", fmt.Sprintf("%f", start),
		"-i", inputPath,
		"-t", fmt.Sprintf("%f", duration),
		"-c", "copy",
		"-avoid_negative_ts", "make_zero",
		"-movflags", "+faststart",
		"-y",
		outputPath)
}

// ChangeExtension replaces path's extension with newExt.
// example/name.abc -> example/name.def
func ChangeExtension(path, newExt string) string {
	if !strings.HasPrefix(newExt, ".") {
		newExt = "." + newExt
	}
	oldExt := filepath.Ext(path)
	return strings.TrimSuffix(path, oldExt) + newExt
}
