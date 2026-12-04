package recording

import (
	"bytes"
	"encoding/binary"
	"log"
	"os"
	"sync"
	"time"

	"go-rig-control/pkg/audio"
	"go-rig-control/pkg/eventbus"
)

// Player handles playback of WAV recordings through the rig with PTT control.
type Player struct {
	bus *eventbus.Bus

	mu      sync.Mutex
	playing bool
	stopCh  chan struct{}
}

// NewPlayer creates a new recording player.
func NewPlayer(bus *eventbus.Bus) *Player {
	return &Player{bus: bus}
}

// IsPlaying returns whether a recording is currently being played.
func (p *Player) IsPlaying() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.playing
}

// Play starts playback of a WAV file through the specified local audio device with PTT control.
func (p *Player) Play(wavPath string, name string, id int64, playbackIdx int, pttDelayMs int, setPTT func(bool) error) error {
	return p.PlayWithSink(wavPath, name, id, pttDelayMs, setPTT, func(sampleRate uint32) (audio.PlaybackSink, error) {
		return audio.NewAudioPlayer(playbackIdx, sampleRate)
	})
}

// PlayWithSink starts playback of a WAV file using a caller-provided PlaybackSink factory.
func (p *Player) PlayWithSink(wavPath string, name string, id int64, pttDelayMs int, setPTT func(bool) error, openSink func(sampleRate uint32) (audio.PlaybackSink, error)) error {
	p.mu.Lock()
	if p.playing {
		p.mu.Unlock()
		return nil // already playing, ignore
	}
	p.playing = true
	stopCh := make(chan struct{})
	p.stopCh = stopCh
	p.mu.Unlock()

	// Read WAV file
	data, err := os.ReadFile(wavPath)
	if err != nil {
		p.setDone()
		return err
	}

	// Parse header
	header, err := parseWAVHeader(bytes.NewReader(data))
	if err != nil {
		p.setDone()
		return err
	}

	// Extract PCM data (skip 44-byte header)
	pcmData := data[44:]
	sampleRate := header.SampleRate

	if pttDelayMs <= 0 {
		pttDelayMs = 200
	}

	// Start playback in goroutine
	go p.playbackLoop(stopCh, pcmData, sampleRate, name, id, pttDelayMs, setPTT, openSink)

	return nil
}

// Stop stops the current playback and releases PTT.
func (p *Player) Stop() {
	p.mu.Lock()
	if !p.playing || p.stopCh == nil {
		p.mu.Unlock()
		return
	}
	close(p.stopCh)
	p.stopCh = nil
	p.mu.Unlock()
	// The goroutine will handle PTT OFF and cleanup
}

func (p *Player) setDone() {
	p.mu.Lock()
	p.playing = false
	p.stopCh = nil
	p.mu.Unlock()
}

func (p *Player) playbackLoop(stopCh <-chan struct{}, pcmData []byte, sampleRate uint32, name string, id int64, pttDelayMs int, setPTT func(bool) error, openSink func(sampleRate uint32) (audio.PlaybackSink, error)) {
	defer p.setDone()

	// Publish playing state
	eventbus.Publish(p.bus, eventbus.PlaybackStateChanged{
		State: "playing",
		ID:    id,
		Name:  name,
	})

	defer func() {
		eventbus.Publish(p.bus, eventbus.PlaybackStateChanged{
			State: "stopped",
			ID:    id,
			Name:  name,
		})
	}()

	// Open playback sink (local sound card or Hamlib rig TX stream)
	player, err := openSink(sampleRate)
	if err != nil {
		log.Printf("[Recording] Failed to create audio player: %v", err)
		return
	}
	defer player.Close()

	if err := player.Start(); err != nil {
		log.Printf("[Recording] Failed to start audio player: %v", err)
		return
	}
	defer player.Stop()

	// PTT ON
	if err := setPTT(true); err != nil {
		log.Printf("[Recording] Failed to set PTT ON: %v", err)
		return
	}

	// Ensure PTT OFF on exit
	defer func() {
		if err := setPTT(false); err != nil {
			log.Printf("[Recording] Failed to set PTT OFF: %v", err)
		}
	}()

	// Wait for PTT stabilization
	select {
	case <-stopCh:
		return
	case <-time.After(time.Duration(pttDelayMs) * time.Millisecond):
	}

	// Calculate frame parameters
	frameDuration := 20 // ms
	samplesPerFrame := int(sampleRate) * frameDuration / 1000
	bytesPerFrame := samplesPerFrame * 2 // 16-bit mono

	// Feed PCM data frame by frame
	for offset := 0; offset < len(pcmData); offset += bytesPerFrame {
		select {
		case <-stopCh:
			log.Printf("[Recording] Playback stopped by user")
			return
		default:
		}

		end := offset + bytesPerFrame
		if end > len(pcmData) {
			end = len(pcmData)
		}

		// Convert bytes to int16 slice
		frameBytes := pcmData[offset:end]
		samples := make([]int16, len(frameBytes)/2)
		for i := range samples {
			samples[i] = int16(binary.LittleEndian.Uint16(frameBytes[i*2 : i*2+2]))
		}

		player.WritePCM(samples)

		// Pace the writing to match real-time
		time.Sleep(time.Duration(frameDuration) * time.Millisecond)
	}

	// Wait for buffer to drain before releasing PTT
	if drainable, ok := player.(audio.DrainableSink); ok {
		_ = drainable.Drain(500)
	} else {
		time.Sleep(100 * time.Millisecond)
	}

	log.Printf("[Recording] Playback completed: %s", name)
}
