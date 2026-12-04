package hamlib

/*
#cgo CFLAGS: -I/usr/local/include
#cgo LDFLAGS: -L/usr/local/lib -lhamlib
#include <hamlib/rig.h>
*/
import "C"
import (
	"fmt"
	"sync"
	"unsafe"
)

// StreamType identifies the kind of Hamlib data stream.
type StreamType int

const (
	StreamAudioRX StreamType = C.RIG_STREAM_TYPE_AUDIO_RX
	StreamAudioTX StreamType = C.RIG_STREAM_TYPE_AUDIO_TX
	StreamIQRX    StreamType = C.RIG_STREAM_TYPE_IQ_RX
	StreamIQTX    StreamType = C.RIG_STREAM_TYPE_IQ_TX
)

// StreamFormat identifies the sample format bitmask for a Hamlib stream.
type StreamFormat uint32

const (
	StreamFormatPCMS16 StreamFormat = C.RIG_STREAM_FORMAT_PCM_S16
	StreamFormatPCMF32 StreamFormat = C.RIG_STREAM_FORMAT_PCM_F32
)

// StreamStats holds cumulative counters reported by rig_stream_get_stats().
type StreamStats struct {
	Overruns        uint32
	Underruns       uint32
	Gaps            uint32
	LinkLoss        uint32
	RemoteOverruns  uint32
	RemoteUnderruns uint32
	FailReason      uint32
}

// Stream represents an open Hamlib audio or I/Q stream tied to a Rig.
type Stream struct {
	rig       *Rig
	rigHandle *C.RIG

	mu     sync.Mutex
	handle *C.rig_stream_t
	closed bool

	// ioWG tracks in-flight C calls (Read/Write/Drain/Stats) so Close()
	// waits for all callers to return before Rig.Close() destroys the C RIG.
	ioWG sync.WaitGroup
}

// SupportsAudioStream reports whether the opened rig advertises RX and TX audio streams.
func (r *Rig) SupportsAudioStream() (rx bool, tx bool) {
	if r == nil || r.handle == nil {
		return false, false
	}
	count := int(C.rig_stream_caps_count(r.handle))
	for i := 0; i < count; i++ {
		caps := C.rig_stream_caps_at(r.handle, C.int(i))
		if caps == nil {
			continue
		}
		switch StreamType(caps._type) {
		case StreamAudioRX:
			rx = true
		case StreamAudioTX:
			tx = true
		}
	}
	return rx, tx
}

// OpenAudioStream opens a PCM S16 audio stream (RX or TX) on the rig.
// frameSamples may be 0 to use the backend default.
func (r *Rig) OpenAudioStream(streamType StreamType, sampleRate int, channels int, frameSamples int) (*Stream, error) {
	if r == nil || r.handle == nil {
		return nil, fmt.Errorf("hamlib: rig not open")
	}

	cfg := C.rig_stream_config_alloc()
	if cfg == nil {
		return nil, fmt.Errorf("hamlib: rig_stream_config_alloc failed")
	}
	defer C.rig_stream_config_free(cfg)

	cfg._type = C.rig_stream_type_t(streamType)
	cfg.format = C.rig_stream_format_t(StreamFormatPCMS16)
	cfg.sample_rate = C.int32_t(sampleRate)
	cfg.channels = C.int32_t(channels)
	cfg.frame_samples = C.int32_t(frameSamples)

	var cStream *C.rig_stream_t
	if err := checkError(C.rig_stream_open(r.handle, cfg, &cStream)); err != nil {
		return nil, err
	}

	s := &Stream{
		rig:       r,
		rigHandle: r.handle,
		handle:    cStream,
	}
	r.registerStream(s)
	return s, nil
}

func (r *Rig) registerStream(s *Stream) {
	r.streamMu.Lock()
	if r.streams == nil {
		r.streams = make(map[*Stream]struct{})
	}
	r.streams[s] = struct{}{}
	r.streamMu.Unlock()
}

func (r *Rig) unregisterStream(s *Stream) {
	r.streamMu.Lock()
	delete(r.streams, s)
	r.streamMu.Unlock()
}

func (r *Rig) closeAllStreams() {
	r.streamMu.Lock()
	active := make([]*Stream, 0, len(r.streams))
	for s := range r.streams {
		active = append(active, s)
	}
	r.streamMu.Unlock()

	for _, s := range active {
		_ = s.Close()
	}
}

func (s *Stream) acquireIO() (*C.RIG, *C.rig_stream_t, bool) {
	s.mu.Lock()
	if s.closed || s.handle == nil || s.rigHandle == nil {
		s.mu.Unlock()
		return nil, nil, false
	}
	rigH := s.rigHandle
	streamH := s.handle
	s.ioWG.Add(1)
	s.mu.Unlock()
	return rigH, streamH, true
}

// Read reads up to len(buf) bytes of PCM data from an RX stream.
// timeoutMs < 0 blocks until data arrives or stream closes; 0 polls; > 0 bounds wait.
func (s *Stream) Read(buf []byte, timeoutMs int) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	rigH, streamH, ok := s.acquireIO()
	if !ok {
		return 0, &Error{Code: ErrNavail, Message: "stream closed"}
	}
	defer s.ioWG.Done()

	var bytesRead C.size_t
	rc := C.rig_stream_read(
		rigH,
		streamH,
		unsafe.Pointer(&buf[0]),
		C.size_t(len(buf)),
		&bytesRead,
		C.int(timeoutMs),
		nil,
	)
	if err := checkError(rc); err != nil {
		return int(bytesRead), err
	}
	return int(bytesRead), nil
}

// Write writes PCM bytes to a TX stream.
func (s *Stream) Write(buf []byte, timeoutMs int) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	rigH, streamH, ok := s.acquireIO()
	if !ok {
		return 0, &Error{Code: ErrNavail, Message: "stream closed"}
	}
	defer s.ioWG.Done()

	var bytesWritten C.size_t
	rc := C.rig_stream_write(
		rigH,
		streamH,
		unsafe.Pointer(&buf[0]),
		C.size_t(len(buf)),
		&bytesWritten,
		C.int(timeoutMs),
		nil,
	)
	if err := checkError(rc); err != nil {
		return int(bytesWritten), err
	}
	return int(bytesWritten), nil
}

// Drain blocks until the TX ring drains or timeoutMs elapses.
func (s *Stream) Drain(timeoutMs int) error {
	rigH, streamH, ok := s.acquireIO()
	if !ok {
		return &Error{Code: ErrNavail, Message: "stream closed"}
	}
	defer s.ioWG.Done()

	return checkError(C.rig_stream_drain(rigH, streamH, C.int(timeoutMs)))
}

// Stats returns cumulative stream health counters.
func (s *Stream) Stats() StreamStats {
	rigH, streamH, ok := s.acquireIO()
	if !ok {
		return StreamStats{}
	}
	defer s.ioWG.Done()

	var st C.struct_rig_stream_stats
	if C.rig_stream_get_stats(rigH, streamH, &st) != C.RIG_OK {
		return StreamStats{}
	}
	return StreamStats{
		Overruns:        uint32(st.overruns),
		Underruns:       uint32(st.underruns),
		Gaps:            uint32(st.gaps),
		LinkLoss:        uint32(st.link_loss),
		RemoteOverruns:  uint32(st.remote_overruns),
		RemoteUnderruns: uint32(st.remote_underruns),
		FailReason:      uint32(st.fail_reason),
	}
}

// Close closes the Hamlib stream and waits for all in-flight I/O calls to finish.
// Safe to call concurrently or multiple times.
func (s *Stream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.ioWG.Wait()
		return nil
	}
	s.closed = true
	rigH := s.rigHandle
	streamH := s.handle
	s.handle = nil
	s.mu.Unlock()

	var err error
	if rigH != nil && streamH != nil {
		// rig_stream_close wakes any thread blocked in rig_stream_read and waits for it.
		err = checkError(C.rig_stream_close(rigH, streamH))
	}
	s.ioWG.Wait()

	if s.rig != nil {
		s.rig.unregisterStream(s)
	}
	return err
}
