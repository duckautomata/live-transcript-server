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

	// ExtractFrame writes a single frame of inputPath into outputPath,
	// scaled to the given height with aspect ratio preserved.
	ExtractFrame(ctx context.Context, inputPath, outputPath string, height int) error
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

func (FFmpeg) ExtractFrame(ctx context.Context, inputPath, outputPath string, height int) error {
	// -vf "scale=-1:height" maintains aspect ratio while setting height
	scaleFilter := fmt.Sprintf("scale=-1:%d", height)

	return runFFmpeg(ctx, "frame extraction",
		"-i", inputPath,
		"-vframes", "1",
		"-vf", scaleFilter,
		"-q:v", "5", // Standard quality for jpeg
		"-y",
		outputPath)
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
