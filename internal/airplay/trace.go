package airplay

import (
	"context"
	"fmt"
	"log"
	"time"
)

type traceContextKey struct{}

type PlaybackTrace struct {
	output, track string
	generation    uint64
	started       time.Time
}

func WithPlaybackTrace(ctx context.Context, output, track string, generation uint64, started time.Time) context.Context {
	return context.WithValue(ctx, traceContextKey{}, &PlaybackTrace{output, track, generation, started})
}

func TraceFrom(ctx context.Context) *PlaybackTrace {
	trace, _ := ctx.Value(traceContextKey{}).(*PlaybackTrace)
	return trace
}

func (t *PlaybackTrace) Log(stage string, since time.Time, detail string, args ...any) {
	if t == nil {
		return
	}
	now := time.Now()
	log.Printf("AirPlay trace output=%s track=%s generation=%d stage=%s duration_ms=%d elapsed_ms=%d %s",
		t.output, t.track, t.generation, stage, now.Sub(since).Milliseconds(), now.Sub(t.started).Milliseconds(), fmt.Sprintf(detail, args...))
}
