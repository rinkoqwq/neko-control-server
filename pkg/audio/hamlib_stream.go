package audio

import (
	"encoding/binary"
	"log"
	"sync"
	"sync/atomic"

	"go-rig-control/pkg/hamlib"
)

// HamlibCapture implements CaptureSource by reading PCM S16 audio from a Hamlib RX stream.
type HamlibCapture struct {
	stream        *hamlib.Stream
	sampleRate    uint32
	frameSz       int
	bytesPerFrame int

	frameCh chan []int16

	startOnce sync.Once
	stopOnce  sync.Once
	closeOnce sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}

	droppedFrames atomic.Uint64
}

// NewHamlibCapture creates a CaptureSource backed by an opened Hamlib RX audio stream.
func NewHamlibCapture(stream *hamlib.Stream, sampleRate uint32) *HamlibCapture {
	return &HamlibCapture{
		stream:        stream,
		sampleRate:    sampleRate,
		frameSz:       frameSize(sampleRate),
		bytesPerFrame: bytesPerFrame(sampleRate),
		frameCh:       make(chan []int16, 16),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
}

// Start spawns the background goroutine that reads PCM frames from the Hamlib RX stream.
func (hc *HamlibCapture) Start() error {
	hc.startOnce.Do(func() {
		log.Printf("[HamlibCapture] Starting RX audio stream (%d Hz)", hc.sampleRate)
		go hc.readLoop()
	})
	return nil
}

func (hc *HamlibCapture) readLoop() {
	defer close(hc.doneCh)

	readBuf := make([]byte, hc.bytesPerFrame*2)
	acc := make([]byte, 0, hc.bytesPerFrame*4)

	for {
		select {
		case <-hc.stopCh:
			return
		default:
		}

		n, err := hc.stream.Read(readBuf, 100)
		if n > 0 {
			acc = append(acc, readBuf[:n]...)
			for len(acc) >= hc.bytesPerFrame {
				pcm := make([]int16, hc.frameSz*Channels)
				for i := range pcm {
					pcm[i] = int16(binary.LittleEndian.Uint16(acc[i*2 : i*2+2]))
				}
				// Shift remaining bytes to the front to avoid unbounded slice growth.
				rem := copy(acc, acc[hc.bytesPerFrame:])
				acc = acc[:rem]

				select {
				case hc.frameCh <- pcm:
				default:
					hc.droppedFrames.Add(1)
				}
			}
		}

		if err != nil {
			if hamlib.IsTimeout(err) {
				continue
			}
			select {
			case <-hc.stopCh:
			default:
				log.Printf("[HamlibCapture] RX stream ended: %v", err)
			}
			return
		}
	}
}

// Stop signals the read loop to exit and closes the underlying Hamlib stream.
func (hc *HamlibCapture) Stop() {
	hc.stopOnce.Do(func() {
		log.Println("[HamlibCapture] Stopping RX audio stream")
		close(hc.stopCh)
		_ = hc.stream.Close()
	})
}

// Frames returns a channel emitting 20ms PCM int16 frames.
func (hc *HamlibCapture) Frames() <-chan []int16 {
	return hc.frameCh
}

// Stats returns capture drop/overrun counters.
func (hc *HamlibCapture) Stats() CaptureStats {
	st := hc.stream.Stats()
	return CaptureStats{
		DroppedFrames: hc.droppedFrames.Load() + uint64(st.Overruns) + uint64(st.Gaps),
	}
}

// Close stops reading, closes the stream, and waits for the reader goroutine to exit.
func (hc *HamlibCapture) Close() {
	hc.closeOnce.Do(func() {
		hc.Stop()
		// Only wait on doneCh if Start() actually launched readLoop.
		started := true
		hc.startOnce.Do(func() {
			started = false
		})
		if started {
			<-hc.doneCh
		}
	})
}

// HamlibPlayer implements PlaybackSink by writing PCM S16 audio to a Hamlib TX stream.
type HamlibPlayer struct {
	stream     *hamlib.Stream
	sampleRate uint32

	writeMu   sync.Mutex
	closed    bool
	closeOnce sync.Once

	overflows atomic.Uint64
}

// NewHamlibPlayer creates a PlaybackSink backed by an opened Hamlib TX audio stream.
func NewHamlibPlayer(stream *hamlib.Stream, sampleRate uint32) *HamlibPlayer {
	return &HamlibPlayer{
		stream:     stream,
		sampleRate: sampleRate,
	}
}

// Start logs TX stream readiness (stream is active once opened by Hamlib).
func (hp *HamlibPlayer) Start() error {
	log.Printf("[HamlibPlayer] Starting TX audio stream (%d Hz)", hp.sampleRate)
	return nil
}

// Stop marks the player stopped.
func (hp *HamlibPlayer) Stop() {
	hp.writeMu.Lock()
	hp.closed = true
	hp.writeMu.Unlock()
}

// WritePCM converts int16 samples to little-endian PCM S16 and writes them to the Hamlib TX stream.
func (hp *HamlibPlayer) WritePCM(pcm []int16) {
	if len(pcm) == 0 {
		return
	}
	raw := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(raw[i*2:], uint16(s))
	}

	hp.writeMu.Lock()
	defer hp.writeMu.Unlock()
	if hp.closed {
		return
	}

	if _, err := hp.stream.Write(raw, 100); err != nil {
		count := hp.overflows.Add(1)
		if count == 1 || count%100 == 0 {
			log.Printf("[HamlibPlayer] TX stream write error (#%d): %v", count, err)
		}
	}
}

// Drain waits for queued TX samples to finish playing out to the radio.
func (hp *HamlibPlayer) Drain(timeoutMs int) error {
	return hp.stream.Drain(timeoutMs)
}

// Stats returns TX stream health counters.
func (hp *HamlibPlayer) Stats() PlayerStats {
	st := hp.stream.Stats()
	return PlayerStats{
		Underruns: uint64(st.Underruns) + uint64(st.RemoteUnderruns),
		Overflows: hp.overflows.Load() + uint64(st.Overruns) + uint64(st.RemoteOverruns),
		BufferMs:  0,
	}
}

// Close stops writing and closes the underlying Hamlib TX stream.
func (hp *HamlibPlayer) Close() {
	hp.closeOnce.Do(func() {
		log.Println("[HamlibPlayer] Closing TX audio stream")
		hp.Stop()
		_ = hp.stream.Close()
	})
}

// BorrowedSink wraps an existing PlaybackSink without closing it on Stop/Close.
// Used when recording playback temporarily reuses an active live audio session's TX stream.
type BorrowedSink struct {
	Sink PlaybackSink
}

func (b BorrowedSink) Start() error       { return nil }
func (b BorrowedSink) Stop()              {}
func (b BorrowedSink) WritePCM(p []int16) { b.Sink.WritePCM(p) }
func (b BorrowedSink) Stats() PlayerStats { return b.Sink.Stats() }
func (b BorrowedSink) Close()             {}
func (b BorrowedSink) Drain(timeoutMs int) error {
	if d, ok := b.Sink.(DrainableSink); ok {
		return d.Drain(timeoutMs)
	}
	return nil
}
