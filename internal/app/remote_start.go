package app

import (
	"context"
	"io"
	"time"

	"github.com/harmonia/harmonia-server/internal/airplay"
)

// On a cold start, decoder and receiver setup can fail independently. Cancel
// the sibling and join both before transferring resources or starting a retry.
func (r *Remote) prepareStart(ctx context.Context, track Track, path string, saved RemoteSaved, generation uint64, connect func(context.Context) (remoteSession, error)) (remoteSession, bool, io.Reader, func(), error) {
	ctx, cancel := context.WithCancelCause(ctx)
	trace := airplay.TraceFrom(ctx)
	haveHeld := r.releaseHeld(true)

	var session remoteSession
	dial := func() {
		start := time.Now()
		s, err := connect(ctx)
		trace.Log("connect", start, "err=%v", err)
		if err != nil {
			cancel(err)
			return
		}
		session = s
	}
	var connected chan struct{}
	if !haveHeld {
		connected = make(chan struct{})
		go func() {
			defer close(connected)
			dial()
		}()
	}
	start := time.Now()
	pcm, release, err := r.openPCM(ctx, track, path, saved)
	trace.Log("pcm_ready", start, "err=%v", err)
	if err != nil {
		cancel(remoteTrackError{err})
	}
	if connected != nil {
		<-connected
	}

	reused := false
	r.mu.Lock()
	// Leave a warm session available if this selection was superseded.
	if haveHeld && ctx.Err() == nil && generation == r.generation {
		if r.held != nil && time.Now().Before(r.holdUntil) {
			session, r.held = r.held, nil
			reused = true
		} else {
			r.mu.Unlock()
			r.releaseHeld(true)
			dial()
			r.mu.Lock()
		}
	}
	if generation != r.generation {
		cancel(context.Canceled)
	}
	if cause := context.Cause(ctx); cause != nil {
		r.mu.Unlock()
		if session != nil {
			session.Close()
		}
		if release != nil {
			release()
		}
		return nil, false, nil, nil, cause
	}
	r.session = session
	r.mu.Unlock()
	return session, reused, pcm, func() { cancel(nil); release() }, nil
}
