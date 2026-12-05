package airplay

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Session struct {
	metadata              MetadataSupport
	lastMetadata          TrackMetadata
	lastArtwork           [32]byte
	artworkSent           bool
	legacy                bool
	aesKey, aesIV         []byte
	active                atomic.Bool
	ctrl                  *control
	event                 net.Conn
	data, rtcp            *net.UDPConn
	target, controlTarget *net.UDPAddr
	clock                 *clockServer
	secret                []byte
	seq                   uint16
	stamp, ssrc           uint32
	origin                uint32
	counter               uint64
	lead                  time.Duration
	flushedAt             time.Time
	done                  chan struct{}
	once                  sync.Once
	wg                    sync.WaitGroup
	mu                    sync.Mutex
	packets               map[uint16][]byte
	failure               error
}

func dial(device Device, id string) (*control, error) {
	return dialContext(context.Background(), device, id)
}

func dialContext(ctx context.Context, device Device, id string) (*control, error) {
	if device.Port < 1 || device.Port > 65535 || net.ParseIP(device.Address) == nil {
		return nil, errors.New("invalid AirPlay endpoint")
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, e := d.DialContext(ctx, "tcp4", net.JoinHostPort(device.Address, strconv.Itoa(device.Port)))
	if e != nil {
		return nil, e
	}
	c := &control{conn: conn, rw: conn, reader: bufio.NewReader(conn), id: strings.ToUpper(id), url: "rtsp://" + net.JoinHostPort(device.Address, strconv.Itoa(device.Port)) + "/" + strconv.FormatInt(time.Now().UnixNano(), 10)}
	c.legacy = device.Type == "AirPlay 1"
	if c.legacy {
		c.url = "rtsp://" + conn.LocalAddr().(*net.TCPAddr).IP.String() + "/" + strconv.FormatInt(time.Now().UnixNano(), 10)
		return c, nil
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if _, e = c.request("GET", "/info", "", nil, nil); e != nil {
		conn.Close()
		return nil, e
	}
	return c, nil
}
func Connect(ctx context.Context, device Device, id string, cred *Credentials) (*Session, error) {
	return tryEndpoints(ctx, device, func(ctx context.Context, d Device) (*Session, error) { return connectOne(ctx, d, id, cred) })
}

func connectOne(ctx context.Context, device Device, id string, cred *Credentials) (s *Session, err error) {
	if device.Type == "AirPlay 1" {
		return connectRAOP(ctx, device, id, true)
	}
	if cred != nil {
		id = cred.ID
	}
	c, e := dialContext(ctx, device, id)
	if e != nil {
		return nil, e
	}
	s = &Session{metadata: device.Metadata, ctrl: c, done: make(chan struct{}), packets: map[uint16][]byte{}, lead: time.Second}
	ok := false
	defer func(session *Session) {
		if !ok {
			session.Close()
		}
	}(s)
	stop := context.AfterFunc(ctx, func() { c.conn.Close() })
	defer stop()
	secret, e := authenticate(c, cred)
	if e != nil {
		return nil, e
	}
	s.secret = secret
	c.encrypt(secret)
	local := c.conn.LocalAddr().(*net.TCPAddr).IP
	peer := net.ParseIP(device.Address)
	clockID, _ := strconv.ParseUint(id, 16, 64)
	s.clock, e = startClock(local, peer, clockID, device.Features&(1<<41) != 0)
	if e != nil {
		return nil, e
	}
	for _, dst := range []**net.UDPConn{&s.data, &s.rtcp} {
		*dst, e = net.ListenUDP("udp4", &net.UDPAddr{IP: local})
		if e != nil {
			return nil, e
		}
	}
	uuid := fmt.Sprintf("%s-%s-%s-%s-%s", Identity()[:8], Identity()[:4], Identity()[:4], Identity()[:4], Identity()[:12])
	mac := []string{}
	for i := 0; i+2 <= len(id); i += 2 {
		mac = append(mac, id[i:i+2])
	}
	setup := map[string]any{"deviceID": strings.Join(mac, ":"), "sessionUUID": uuid, "name": "Harmonia", "timingProtocol": "NTP", "timingPort": s.clock.event.LocalAddr().(*net.UDPAddr).Port}
	if s.clock.ptp {
		delete(setup, "timingPort")
		setup["timingProtocol"] = "PTP"
		setup["macAddress"] = strings.Join(mac, ":")
		setup["groupUUID"] = uuid
		setup["groupContainsGroupLeader"] = false
		peerInfo := map[string]any{"ID": uuid, "ClockID": clockID, "DeviceType": 0, "SupportsClockPortMatchingOverride": false, "Addresses": []any{local.String()}}
		setup["timingPeerInfo"] = peerInfo
		setup["timingPeerList"] = []any{peerInfo}
	}
	response, e := c.property("SETUP", "", setup)
	if e != nil {
		if s.clock.fallbackErr != nil {
			return nil, fmt.Errorf("AirPlay 2 NTP setup failed after PTP ports were denied (%v): %w", s.clock.fallbackErr, e)
		}
		return nil, e
	}
	// Session-level SETUP already allocated receiver resources, even if later setup fails.
	s.active.Store(true)
	if port := number(response["eventPort"]); port > 0 && port <= 65535 {
		d := net.Dialer{Timeout: 5 * time.Second}
		s.event, e = d.DialContext(ctx, "tcp4", net.JoinHostPort(device.Address, strconv.Itoa(int(port))))
		if e != nil {
			return nil, e
		}
		s.wg.Add(1)
		go s.events()
	}
	if _, e = c.request("RECORD", "", "", nil, nil); e != nil {
		return nil, e
	}
	if s.clock.ptp {
		if _, e = c.request("SETPEERS", "", "application/x-apple-binary-plist", plist([]any{device.Address, local.String()}), nil); e != nil {
			return nil, e
		}
	}
	s.ssrc = uint32(time.Now().UnixNano())
	s.stamp = s.ssrc
	s.seq = uint16(s.ssrc)
	stream := map[string]any{"type": 96, "audioFormat": 0x40000, "ct": 2, "sr": SampleRate, "spf": Frames, "shk": secret[:32], "controlPort": s.rtcp.LocalAddr().(*net.UDPAddr).Port, "dataPort": s.data.LocalAddr().(*net.UDPAddr).Port, "latencyMin": 11025, "latencyMax": 88200, "audioMode": "default", "isMedia": true, "supportsDynamicStreamID": false, "streamConnectionID": uint64(s.ssrc)}
	response, e = c.property("SETUP", "", map[string]any{"streams": []any{stream}})
	if e != nil {
		return nil, e
	}
	streams, valid := response["streams"].([]any)
	if !valid || len(streams) != 1 {
		return nil, errors.New("receiver did not negotiate a single audio stream")
	}
	v, valid := streams[0].(map[string]any)
	if !valid {
		return nil, errors.New("invalid stream response")
	}
	dp, cp := number(v["dataPort"]), number(v["controlPort"])
	if dp == 0 || dp > 65535 || cp == 0 || cp > 65535 {
		return nil, errors.New("invalid receiver audio ports")
	}
	s.target = &net.UDPAddr{IP: peer, Port: int(dp)}
	s.controlTarget = &net.UDPAddr{IP: peer, Port: int(cp)}
	if low := number(v["latencyMin"]); low > 0 {
		s.lead = max(s.lead, time.Duration(low)*time.Second/SampleRate)
	}
	if s.lead > 2*time.Second {
		return nil, errors.New("receiver latency exceeds realtime sender window")
	}
	if s.clock.ptp {
		s.ssrc = 0
	}
	s.wg.Add(2)
	go s.retransmits()
	go s.feedback()
	s.active.Store(true)
	ok = true
	return s, nil
}
func number(v any) uint64 { n, _ := v.(uint64); return n }
func (s *Session) fail(e error) {
	s.mu.Lock()
	if s.failure == nil {
		s.failure = e
	}
	s.mu.Unlock()
}
func (s *Session) err() error {
	s.mu.Lock()
	err := s.failure
	s.mu.Unlock()
	if err == nil && s.clock != nil {
		err = s.clock.err()
	}
	return err
}
func (s *Session) events() {
	defer s.wg.Done()
	wire := newSecure(s.event, s.secret, true)
	reader := bufio.NewReader(wire)
	for {
		m, e := readMessage(reader)
		if e != nil {
			select {
			case <-s.done:
				return
			default:
				s.fail(fmt.Errorf("AirPlay event channel: %w", e))
				return
			}
		}
		reply := "RTSP/1.0 200 OK\r\nServer: Harmonia\r\n"
		if seq := m.header.Get("CSeq"); seq != "" {
			reply += "CSeq: " + seq + "\r\n"
		}
		reply += "\r\n"
		_ = s.event.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if e = writeAll(wire, []byte(reply)); e != nil {
			s.fail(e)
			return
		}
	}
}
func (s *Session) feedback() {
	defer s.wg.Done()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			method, path := "POST", "/feedback"
			if s.legacy {
				method, path = "OPTIONS", "*"
			}
			if _, e := s.ctrl.request(method, path, "", nil, nil); e != nil {
				s.fail(e)
				return
			}
		}
	}
}
func (s *Session) retransmits() {
	defer s.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, addr, e := s.rtcp.ReadFromUDP(buf)
		if e != nil {
			return
		}
		if n < 8 || !addr.IP.Equal(s.target.IP) || buf[1]&0x7f != 0x55 {
			continue
		}
		start := binary.BigEndian.Uint16(buf[4:])
		count := min(int(binary.BigEndian.Uint16(buf[6:])), 512)
		for i := 0; i < count; i++ {
			s.mu.Lock()
			b := s.packets[start+uint16(i)]
			if b != nil {
				// Like OwnTone, resend original RTP on the audio channel: some
				// receivers ignore control-channel encapsulated retransmissions.
				if _, err := s.data.WriteToUDP(b, s.target); err != nil {
					s.mu.Unlock()
					s.fail(err)
					return
				}
			}
			s.mu.Unlock()
		}
	}
}
func (s *Session) Volume(volume int) error {
	db := -144.0
	if volume > 0 {
		db = -30 + float64(min(volume, 100))*0.3
	}
	_, e := s.ctrl.request("SET_PARAMETER", "", "text/parameters", []byte(fmt.Sprintf("volume: %.6f\r\n", db)), nil)
	return e
}
func (s *Session) syncAudio(stamp uint32, at time.Time, first bool) error {
	size := 20
	if s.clock.ptp {
		size = 28
	}
	b := make([]byte, size)
	b[0] = 0x80
	if first {
		b[0] = 0x90
	}
	b[1] = 0xd4
	binary.BigEndian.PutUint16(b[2:], 7) // AirPlay sync flags, not an RTCP length
	latency := uint32(s.lead * SampleRate / time.Second)
	if s.clock.ptp {
		binary.BigEndian.PutUint16(b[2:], 6)
		binary.BigEndian.PutUint32(b[4:], stamp-latency)
		binary.BigEndian.PutUint32(b[16:], stamp-11025)
		b[1] = 0xd7
		binary.BigEndian.PutUint64(b[8:], uint64(at.Add(-s.lead).UnixNano()))
		binary.BigEndian.PutUint64(b[20:], s.clock.id)
	} else {
		// Match the audible position to its clock instant, and advertise the
		// current transmission head (ahead by the receiver's buffer lead).
		binary.BigEndian.PutUint32(b[4:], stamp-latency)
		binary.BigEndian.PutUint32(b[16:], stamp)
		binary.BigEndian.PutUint64(b[8:], ntp(at.Add(-s.lead)))
	}
	_, e := s.rtcp.WriteToUDP(b, s.controlTarget)
	return e
}

const ptpProbeTimeout = 5 * time.Second

// Flush runs after the old Stream has exited. Keep the negotiated transport,
// clock and encryption counter, but discard every packet from the old segment.
func (s *Session) Flush() error {
	if err := s.err(); err != nil {
		return err
	}
	if !s.ctrl.mu.TryLock() {
		return errors.New("AirPlay control channel busy during pause")
	}
	defer s.ctrl.mu.Unlock()
	s.mu.Lock()
	clear(s.packets)
	s.mu.Unlock()
	s.flushedAt = time.Now()
	headers := map[string]string{"RTP-Info": fmt.Sprintf("seq=%d;rtptime=%d", s.seq, s.stamp)}
	_, err := s.ctrl.exchange("FLUSH", "", "", nil, headers, 500*time.Millisecond)
	return err
}

func (s *Session) Resume() error {
	if err := s.err(); err != nil {
		return err
	}
	if _, last := s.clock.probeTimes(); s.clock.ptp && time.Since(last) >= ptpProbeTimeout {
		return errors.New("paused AirPlay clock expired")
	}
	// Probe the control connection even on receivers that disable all metadata.
	method, path := "POST", "/feedback"
	if s.legacy {
		method, path = "OPTIONS", "*"
	}
	if !s.ctrl.mu.TryLock() {
		return errors.New("paused AirPlay control channel busy")
	}
	defer s.ctrl.mu.Unlock()
	if _, err := s.ctrl.exchange(method, path, "", nil, nil, time.Second); err != nil {
		return err
	}
	s.stamp += uint32(max(1, time.Since(s.flushedAt)*SampleRate/time.Second))
	return nil
}

func (s *Session) clockTimeout(message string) error {
	_, last := s.clock.probeTimes()
	status := "no successful timing replies"
	if !last.IsZero() {
		status = fmt.Sprintf("last successful timing reply %s ago", time.Since(last).Round(time.Millisecond))
	}
	return &timingError{message: message, detail: fmt.Sprintf("local=%s receiver=%s clock=%016x; %s", s.clock.event.LocalAddr(), s.clock.peer, s.clock.id, status)}
}

func (s *Session) waitForClock(ctx context.Context) error {
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := s.err(); err != nil {
			return err
		}
		first, last := s.clock.probeTimes()
		if !last.IsZero() && (!s.clock.ptp || (time.Since(last) < ptpProbeTimeout && time.Since(first) >= 2500*time.Millisecond)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			if s.clock.ptp {
				return s.clockTimeout("receiver did not synchronize with AirPlay PTP clock (UDP 319/320)")
			}
			return errors.New("receiver accepted AirPlay NTP setup but sent no timing requests; audio playback has not started")
		case <-tick.C:
		}
	}
}

// ErrSessionNotStarted permits one fresh session after a receiver closes the
// event socket during setup. Never replay audio that has already been sent.
var ErrSessionNotStarted = errors.New("AirPlay session closed before audio started")

// Stream reports the scheduled position, not proof of audible receiver output.
func (s *Session) Stream(ctx context.Context, pcm io.Reader, progress func(time.Duration)) (err error) {
	s.origin = s.stamp
	initialCounter := s.counter
	resumed := !s.flushedAt.IsZero()
	s.flushedAt = time.Time{}
	defer func() {
		if err != nil && ctx.Err() == nil && ((resumed && s.counter == initialCounter) || (s.counter == 0 && errors.Is(s.err(), io.EOF))) {
			err = fmt.Errorf("%w: %w", ErrSessionNotStarted, err)
		}
	}()
	trace := TraceFrom(ctx)
	clockStart := time.Now()
	clockErr := s.waitForClock(ctx)
	trace.Log("clock", clockStart, "ptp=%t err=%v", s.clock != nil && s.clock.ptp, clockErr)
	if clockErr != nil {
		return clockErr
	}
	packetStart := time.Now()
	var start time.Time
	var samples int64
	lastSync := time.Time{}
	buf := make([]byte, PCMBytes)
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		if e := s.err(); e != nil {
			return e
		}
		if _, last := s.clock.probeTimes(); s.clock.ptp && time.Since(last) > ptpProbeTimeout {
			return s.clockTimeout("AirPlay PTP timing exchanges stopped")
		}
		n, e := io.ReadFull(pcm, buf)
		if e != nil && e != io.EOF && e != io.ErrUnexpectedEOF {
			return e
		}
		if n == 0 {
			break
		}
		if n%4 != 0 {
			return errors.New("unaligned PCM input")
		}
		clear(buf[n:])
		if start.IsZero() {
			start = time.Now().Add(s.lead)
		}
		audible := start.Add(time.Duration(samples) * time.Second / SampleRate)
		sendAt := audible.Add(-s.lead)
		if e := waitUntil(ctx, sendAt); e != nil {
			return e
		}
		if time.Since(sendAt) > 300*time.Millisecond {
			return errors.New("audio decoder underrun; retry playback")
		}
		if time.Since(lastSync) >= time.Second {
			if e = s.syncAudio(s.stamp, audible, lastSync.IsZero()); e != nil {
				return e
			}
			lastSync = time.Now()
		}
		var packet []byte
		if s.legacy {
			packet, e = raopPacket(s.aesKey, s.aesIV, s.seq, s.stamp, s.ssrc, buf)
		} else {
			packet, e = audioPacket(s.secret[:32], s.seq, s.stamp, s.ssrc, s.counter, buf)
		}
		if e != nil {
			return e
		}
		if s.counter == initialCounter {
			packet[1] |= 0x80
		}
		s.mu.Lock()
		s.packets[s.seq] = packet
		delete(s.packets, s.seq-512)
		s.mu.Unlock()
		if _, e = s.data.WriteToUDP(packet, s.target); e != nil {
			return e
		}
		if s.counter == initialCounter {
			trace.Log("first_packet", packetStart, "receiver_lead_ms=%d", s.lead.Milliseconds())
		}
		s.seq++
		s.stamp += Frames
		s.counter++
		samples += int64(n / 4)
		elapsed := time.Since(start)
		if elapsed > 0 {
			progress(min(elapsed, time.Duration(samples)*time.Second/SampleRate))
		}
		if n < PCMBytes {
			break
		}
	}
	if start.IsZero() {
		return errors.New("decoder produced no audio")
	}
	end := start.Add(time.Duration(samples) * time.Second / SampleRate)
	for time.Now().Before(end) {
		if e := s.err(); e != nil {
			return e
		}
		if e := waitUntil(ctx, minTime(end, time.Now().Add(50*time.Millisecond))); e != nil {
			return e
		}
		progress(min(max(time.Duration(0), time.Since(start)), time.Duration(samples)*time.Second/SampleRate))
	}
	return nil
}
func waitUntil(ctx context.Context, at time.Time) error {
	delay := time.Until(at)
	if delay <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func (s *Session) Close() {
	s.once.Do(func() {
		close(s.done)
		if s.ctrl != nil {
			if s.active.Load() && s.ctrl.mu.TryLock() {
				_, _ = s.ctrl.exchange("TEARDOWN", "", "", nil, nil, 500*time.Millisecond)
				s.ctrl.mu.Unlock()
			}
			s.ctrl.conn.Close()
		}
		if s.event != nil {
			s.event.Close()
		}
		if s.data != nil {
			s.data.Close()
		}
		if s.rtcp != nil {
			s.rtcp.Close()
		}
		if s.clock != nil {
			s.clock.close()
		}
		s.wg.Wait()
	})
}
func (s *Session) Stop() { _, _ = s.ctrl.request("TEARDOWN", "", "", nil, nil); s.Close() }
