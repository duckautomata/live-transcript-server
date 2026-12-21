package server

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"live-transcript-server/internal/model"
	"live-transcript-server/internal/ws"

	"github.com/gorilla/websocket"
)

// benchLineCount is the transcript size the sync benchmarks use: a long
// stream, the case a reconnect storm hurts most.
const benchLineCount = 10_000

// benchWords is the vocabulary benchSegments draws from. Varied words keep
// the payload about as compressible as real speech; the repeated sentence the
// benchmark used to send compressed far better than any real transcript.
var benchWords = strings.Fields(`the a and to of I you it that is was in for on this with
	what we they be have not so just like know do but okay yeah right think get
	going there here one now really game chat stream play time people thing want
	good actually gonna look see oh wait about would can then out up because all
	maybe these those were said little bit more why how where when which them
	well guys thank thanks everybody today tomorrow yesterday music boss level`)

// benchSegments returns one line's segments JSON in the worker's shape.
func benchSegments(r *rand.Rand, lineID int) json.RawMessage {
	var sb strings.Builder
	sb.WriteByte('[')
	for s := range 1 + r.IntN(3) {
		if s > 0 {
			sb.WriteByte(',')
		}
		words := make([]string, 6+r.IntN(14))
		for i := range words {
			words[i] = benchWords[r.IntN(len(benchWords))]
		}
		text, _ := json.Marshal(strings.Join(words, " "))
		fmt.Fprintf(&sb, `{"timestamp":%d,"text":%s}`, lineID*4000+s*1000, text)
	}
	sb.WriteByte(']')
	return json.RawMessage(sb.String())
}

// benchLines returns n consecutive transcript lines, the same every run.
func benchLines(n int) []model.Line {
	r := rand.New(rand.NewPCG(1, 2))
	lines := make([]model.Line, n)
	for i := range lines {
		lines[i] = model.Line{
			ID:             i,
			Timestamp:      i * 4,
			Segments:       benchSegments(r, i),
			MediaAvailable: i%2 == 0,
			FileID:         fmt.Sprintf("file%06d", i),
		}
	}
	return lines
}

// benchDialer negotiates permessage-deflate the way every browser does.
// websocket.DefaultDialer does not, so a benchmark using it never measured the
// compression a real viewer's connection pays for.
var benchDialer = &websocket.Dialer{EnableCompression: true, HandshakeTimeout: 45 * time.Second}

// syncBench is a channel holding a benchLineCount-line live stream, served
// over a real listener.
type syncBench struct {
	app      *App
	mux      *http.ServeMux
	key      string
	streamID string
	wsURL    string
	nextLine int
	rand     *rand.Rand
}

func newSyncBench(b *testing.B) *syncBench {
	b.Helper()
	key := "bench-channel"
	app, mux := setupTestApp(b, []string{key})
	ctx := context.Background()

	streamID := "bench-stream"
	if err := app.Store.UpsertStream(ctx, &model.Stream{
		ChannelID: key, StreamID: streamID, StreamTitle: "Benchmark stream",
		StartTime: "1700000000", IsLive: true, MediaType: "audio",
	}); err != nil {
		b.Fatalf("upsert stream: %v", err)
	}
	if err := app.Store.ReplaceTranscript(ctx, key, streamID, benchLines(benchLineCount)); err != nil {
		b.Fatalf("seed transcript: %v", err)
	}

	server := httptest.NewServer(mux)
	b.Cleanup(server.Close)
	return &syncBench{
		app:      app,
		mux:      mux,
		key:      key,
		streamID: streamID,
		wsURL:    "ws" + strings.TrimPrefix(server.URL, "http") + "/" + key + "/websocket",
		nextLine: benchLineCount,
		rand:     rand.New(rand.NewPCG(3, 4)),
	}
}

// postLine commits the next line through the worker endpoint, which is what
// invalidates a cached sync in production.
func (sb *syncBench) postLine(b *testing.B) {
	b.Helper()
	body, _ := json.Marshal(model.Line{ID: sb.nextLine, Timestamp: sb.nextLine * 4, Segments: benchSegments(sb.rand, sb.nextLine)})
	req := httptest.NewRequest(http.MethodPost, "/"+sb.key+"/line/"+sb.streamID, bytes.NewReader(body))
	req.Header.Set("X-API-Key", sb.app.ApiKey)
	rec := httptest.NewRecorder()
	sb.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		b.Fatalf("post line %d: %d %s", sb.nextLine, rec.Code, rec.Body.String())
	}
	sb.nextLine++
}

// connectAndSync dials, reads until the full sync arrives and hangs up. It
// checks the event by prefix rather than decoding the multi-megabyte payload,
// so the client's own JSON work does not swamp the server's.
func (sb *syncBench) connectAndSync() error {
	conn, _, err := benchDialer.Dial(sb.wsURL, nil)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		if bytes.HasPrefix(data, []byte(`{"event":"sync"`)) {
			return nil
		}
	}
}

// BenchmarkSync measures one viewer connecting and receiving the full sync of
// a 10k-line transcript, over a connection that negotiates compression.
//
//   - unchanged: nothing was written since the last connect.
//   - afterLine: a line was committed before every connect, so the sync has to
//     be rebuilt each time - the steady state of a live stream.
func BenchmarkSync(b *testing.B) {
	b.Run("unchanged", func(b *testing.B) {
		sb := newSyncBench(b)
		b.ReportAllocs()
		for b.Loop() {
			if err := sb.connectAndSync(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("afterLine", func(b *testing.B) {
		sb := newSyncBench(b)
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			sb.postLine(b)
			b.StartTimer()
			if err := sb.connectAndSync(); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkSyncStorm measures a reconnect storm: a line is committed, then
// stormClients viewers connect at once. One op is the wall time until every
// one of them holds the full sync.
func BenchmarkSyncStorm(b *testing.B) {
	const stormClients = 50
	sb := newSyncBench(b)
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		sb.postLine(b)
		b.StartTimer()

		var wg sync.WaitGroup
		errs := make(chan error, stormClients)
		for range stormClients {
			wg.Go(func() {
				if err := sb.connectAndSync(); err != nil {
					errs <- err
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			b.Fatal(err)
		}
	}
}

// BenchmarkSyncCompression compresses the 10k-line sync payload once at each
// candidate permessage-deflate level, reporting the time per message and the
// bytes it puts on the wire. This is the cost behind the wsCompressionLevel
// choice.
func BenchmarkSyncCompression(b *testing.B) {
	payload, err := json.Marshal(ws.Message{Event: ws.EventSync, Data: ws.EventSyncData{
		StreamID: "bench-stream", StreamTitle: "Benchmark stream", StartTime: "1700000000",
		IsLive: true, MediaType: "audio", Transcript: benchLines(benchLineCount),
	}})
	if err != nil {
		b.Fatal(err)
	}
	levels := []struct {
		name  string
		level int
	}{
		{"BestSpeed", flate.BestSpeed},
		{"Default", flate.DefaultCompression},
		{"BestCompression", flate.BestCompression},
	}
	for _, l := range levels {
		b.Run(l.name, func(b *testing.B) {
			var out countingWriter
			fw, err := flate.NewWriter(&out, l.level)
			if err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				out = 0
				fw.Reset(&out)
				if _, err := fw.Write(payload); err != nil {
					b.Fatal(err)
				}
				if err := fw.Flush(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(out), "wire-B/msg")
			b.ReportMetric(float64(len(payload)), "json-B/msg")
		})
	}
}

// countingWriter counts the bytes written to it and keeps none.
type countingWriter int

func (c *countingWriter) Write(p []byte) (int, error) {
	*c += countingWriter(len(p))
	return len(p), nil
}

var _ io.Writer = (*countingWriter)(nil)
