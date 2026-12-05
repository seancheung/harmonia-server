package airplay

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"
)

func TestNTPSyncTracksTransmissionHead(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	s := &Session{clock: &clockServer{}, rtcp: sender, controlTarget: receiver.LocalAddr().(*net.UDPAddr), lead: time.Second}
	start := time.Unix(1700000000, 0)
	// Include wraparound: subtraction is modulo 2^32, never clamped to zero.
	for i, stamp := range []uint32{100, 100 + SampleRate} {
		audible := start.Add(time.Duration(i) * time.Second)
		if err := s.syncAudio(stamp, audible, i == 0); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 100)
		receiver.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := receiver.ReadFromUDP(b)
		if err != nil {
			t.Fatal(err)
		}
		if n != 20 || b[1] != 0xd4 || binary.BigEndian.Uint16(b[2:]) != 7 {
			t.Fatalf("bad sync header: %x", b[:n])
		}
		if got := binary.BigEndian.Uint32(b[16:]); got != stamp {
			t.Fatalf("transmission head=%d, want %d", got, stamp)
		}
		if got := binary.BigEndian.Uint32(b[4:]); got != stamp-uint32(SampleRate) {
			t.Fatalf("incorrect audible position: %d", got)
		}
		if got := binary.BigEndian.Uint64(b[8:]); got != ntp(audible.Add(-time.Second)) {
			t.Fatal("clock instant does not match audible position")
		}
	}
}

func TestNTPDoesNotAdvanceWithoutTiming(t *testing.T) {
	s := &Session{clock: &clockServer{}}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	advanced := false
	err := s.Stream(ctx, bytes.NewReader(make([]byte, PCMBytes)), func(time.Duration) { advanced = true })
	if !errors.Is(err, context.DeadlineExceeded) || advanced {
		t.Fatalf("error=%v advanced=%v", err, advanced)
	}
	s.clock.recordProbe(time.Now())
	if err := s.waitForClock(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPTPStartupAcceptsSpacedDelayProbes(t *testing.T) {
	// A recent successful reply remains valid while the clock settles, even
	// when delay requests are spaced more than one second apart.
	c := &clockServer{ptp: true}
	c.recordProbe(time.Now().Add(-1500 * time.Millisecond))
	s := &Session{clock: c}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := s.waitForClock(ctx); err != nil {
		t.Fatalf("fresh PTP exchange rejected: %v", err)
	}
}

func TestPTPSetupCountsExistingStableTimeAndResetsAfterProbeLoss(t *testing.T) {
	c := &clockServer{ptp: true}
	s := &Session{clock: c}
	now := time.Now()
	c.recordProbe(now.Add(-3 * time.Second))
	c.recordProbe(now)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := s.waitForClock(ctx); err != nil {
		t.Fatal("repeated settling after setup:", err)
	}

	c = &clockServer{ptp: true}
	s.clock = c
	c.recordProbe(now.Add(-10 * time.Second))
	c.recordProbe(now)
	ctx, stop := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer stop()
	if err := s.waitForClock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stale probe was used to bypass settling: %v", err)
	}
}
