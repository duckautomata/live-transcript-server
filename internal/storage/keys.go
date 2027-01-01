package storage

import "fmt"

// This file is the single home for storage key construction. Every key in the
// bucket (or under LocalStorage.BaseDir) follows the layout
// {channel}/{streamID}/{kind}/{file}; building keys here keeps the layout in
// one place instead of scattered fmt.Sprintf calls.

// RawKey returns the key for a raw audio chunk.
func RawKey(channel, stream, fileID string) string {
	return fmt.Sprintf("%s/%s/raw/%s.raw", channel, stream, fileID)
}

// AudioKey returns the key for a converted m4a audio chunk.
func AudioKey(channel, stream, fileID string) string {
	return fmt.Sprintf("%s/%s/audio/%s.m4a", channel, stream, fileID)
}

// FrameSize names one of the sizes a video frame is stored in. Its value is the
// suffix that tells the files of one frame apart.
type FrameSize string

const (
	FrameFull   FrameSize = ""   // the video's own resolution
	FrameMedium FrameSize = "_m" // thumbnail for high-density screens
	FrameThumb  FrameSize = "_t" // thumbnail
)

// FrameKey returns the key for an extracted video frame in the given size.
func FrameKey(channel, stream, fileID string, size FrameSize) string {
	return fmt.Sprintf("%s/%s/frame/%s%s.webp", channel, stream, fileID, size)
}

// ClipKey returns the key for a clip. ext includes the leading dot
// (e.g. ".mp4").
func ClipKey(channel, stream, id, ext string) string {
	return fmt.Sprintf("%s/%s/clips/%s%s", channel, stream, id, ext)
}

// StreamPrefix returns the object-listing prefix covering everything under a
// stream. The trailing slash matters: without it, prefix "chan/123" also
// matches sibling streams like "chan/1234" (prefix aliasing), so existence
// probes and folder deletes would hit the wrong stream.
func StreamPrefix(channel, stream string) string {
	return fmt.Sprintf("%s/%s/", channel, stream)
}

// RawPrefix returns the object-listing prefix covering a stream's raw audio
// chunks. See StreamPrefix for why the trailing slash is required.
func RawPrefix(channel, stream string) string {
	return fmt.Sprintf("%s/%s/raw/", channel, stream)
}

// RetentionMarkerKey returns the key of the small object written under a
// stream's RawPrefix when the stream starts on object storage. The server
// reconciles its database with the bucket by probing RawPrefix: a stream with
// nothing left there has been aged out by the bucket's lifecycle rule. A
// stream that stores no media (mediaType "none") would otherwise always look
// aged out, so the marker gives every stream an object under RawPrefix that
// the lifecycle rule expires on the same clock as the media. Nothing reads its
// contents, and it never collides with a chunk, whose names are random IDs
// ending in ".raw".
func RetentionMarkerKey(channel, stream string) string {
	return fmt.Sprintf("%s/%s/raw/_retention-marker.txt", channel, stream)
}
