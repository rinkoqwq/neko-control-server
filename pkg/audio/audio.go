// Package audio provides server-side audio capture and playback via miniaudio (malgo),
// with WebRTC and WebSocket transport for browser-based audio passthrough.
package audio

import (
	"encoding/binary"
	"fmt"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/gen2brain/malgo"
)

// CaptureSource provides PCM int16 audio frames captured from a sound card or rig stream.
type CaptureSource interface {
	Start() error
	Stop()
	Frames() <-chan []int16
	Stats() CaptureStats
	Close()
}

// PlaybackSink accepts PCM int16 audio frames for playback to a sound card or rig stream.
type PlaybackSink interface {
	Start() error
	Stop()
	WritePCM(pcm []int16)
	Stats() PlayerStats
	Close()
}

// DrainableSink is an optional interface implemented by sinks that can flush queued TX audio.
type DrainableSink interface {
	Drain(timeoutMs int) error
}

// NoopPlayer discards TX audio frames (used when a rig network session is RX-only).
type NoopPlayer struct{}

func (NoopPlayer) Start() error       { return nil }
func (NoopPlayer) Stop()              {}
func (NoopPlayer) WritePCM([]int16)   {}
func (NoopPlayer) Stats() PlayerStats { return PlayerStats{} }
func (NoopPlayer) Close()             {}

// CaptureStats holds capture-side health counters.
type CaptureStats struct {
	DroppedFrames uint64 `json:"droppedFrames"`
}

// PlayerStats holds playback-side health counters.
type PlayerStats struct {
	Underruns uint64 `json:"underruns"`
	Overflows uint64 `json:"overflows"`
	BufferMs  float64 `json:"bufferMs"`
}

const (
	Channels      = 1
	FrameDuration = 20 // ms
)

func frameSize(sampleRate uint32) int {
	return int(sampleRate) * FrameDuration / 1000
}

func bytesPerFrame(sampleRate uint32) int {
	return frameSize(sampleRate) * Channels * 2
}

// ListDevices enumerates and prints all available audio devices.
func ListDevices() error {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return fmt.Errorf("failed to init context: %w", err)
	}
	defer ctx.Uninit()
	defer ctx.Free()

	fmt.Println("=== Capture (Microphone) Devices ===")
	captureDevices, err := ctx.Devices(malgo.Capture)
	if err != nil {
		return fmt.Errorf("failed to enumerate capture devices: %w", err)
	}
	for i, d := range captureDevices {
		def := ""
		if d.IsDefault != 0 {
			def = " [DEFAULT]"
		}
		fmt.Printf("  [%d] %s%s\n", i, d.Name(), def)
	}

	fmt.Println()
	fmt.Println("=== Playback (Speaker) Devices ===")
	playbackDevices, err := ctx.Devices(malgo.Playback)
	if err != nil {
		return fmt.Errorf("failed to enumerate playback devices: %w", err)
	}
	for i, d := range playbackDevices {
		def := ""
		if d.IsDefault != 0 {
			def = " [DEFAULT]"
		}
		fmt.Printf("  [%d] %s%s\n", i, d.Name(), def)
	}

	return nil
}

// AudioDeviceInfo describes an audio device for JSON serialization.
type AudioDeviceInfo struct {
	Index     int    `json:"index"`
	Name      string `json:"name"`
	IsDefault bool   `json:"is_default"`
}

var (
	cachedCapture  []AudioDeviceInfo
	cachedPlayback []AudioDeviceInfo
	deviceCacheMu  sync.Mutex
)

// ListDevicesJSON returns capture and playback device lists as structs.
// Results are cached after the first call. Pass refresh=true to re-enumerate.
func ListDevicesJSON(refresh bool) (capture, playback []AudioDeviceInfo, err error) {
	deviceCacheMu.Lock()
	defer deviceCacheMu.Unlock()

	if !refresh && cachedCapture != nil {
		return cachedCapture, cachedPlayback, nil
	}

	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to init context: %w", err)
	}

	captureDevs, err := ctx.Devices(malgo.Capture)
	if err != nil {
		ctx.Uninit()
		ctx.Free()
		return nil, nil, fmt.Errorf("failed to enumerate capture devices: %w", err)
	}
	capture = make([]AudioDeviceInfo, len(captureDevs))
	for i, d := range captureDevs {
		capture[i] = AudioDeviceInfo{Index: i, Name: d.Name(), IsDefault: d.IsDefault != 0}
	}

	playbackDevs, err := ctx.Devices(malgo.Playback)
	if err != nil {
		ctx.Uninit()
		ctx.Free()
		return nil, nil, fmt.Errorf("failed to enumerate playback devices: %w", err)
	}
	playback = make([]AudioDeviceInfo, len(playbackDevs))
	for i, d := range playbackDevs {
		playback[i] = AudioDeviceInfo{Index: i, Name: d.Name(), IsDefault: d.IsDefault != 0}
	}

	ctx.Uninit()
	ctx.Free()

	cachedCapture = capture
	cachedPlayback = playback
	return capture, playback, nil
}

// resolveDeviceID looks up a device ID by index for the given device type.
func resolveDeviceID(ctx *malgo.AllocatedContext, kind malgo.DeviceType, index int) (*malgo.DeviceID, string, error) {
	devices, err := ctx.Devices(kind)
	if err != nil {
		return nil, "", fmt.Errorf("failed to enumerate devices: %w", err)
	}
	if index < 0 || index >= len(devices) {
		return nil, "", fmt.Errorf("device index %d out of range (0-%d)", index, len(devices)-1)
	}
	id := devices[index].ID
	return &id, devices[index].Name(), nil
}

// AudioCapture captures PCM audio from the server's microphone via malgo.
type AudioCapture struct {
	ctx    *malgo.AllocatedContext
	device *malgo.Device

	sampleRate    uint32
	frameSz       int
	bytesPerFrame int

	mu      sync.Mutex
	buf     []byte // accumulation buffer
	frameCh chan []int16

	droppedFrames atomic.Uint64
}

// NewAudioCapture creates a new microphone capture instance.
// deviceIndex < 0 means use default device.
func NewAudioCapture(deviceIndex int, sampleRate uint32) (*AudioCapture, error) {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, err
	}

	ac := &AudioCapture{
		ctx:           ctx,
		sampleRate:    sampleRate,
		frameSz:       frameSize(sampleRate),
		bytesPerFrame: bytesPerFrame(sampleRate),
		frameCh:       make(chan []int16, 10),
	}

	deviceConfig := malgo.DefaultDeviceConfig(malgo.Capture)
	deviceConfig.Capture.Format = malgo.FormatS16
	deviceConfig.Capture.Channels = Channels
	deviceConfig.SampleRate = sampleRate
	deviceConfig.PeriodSizeInMilliseconds = FrameDuration
	deviceConfig.Alsa.NoMMap = 1

	if deviceIndex >= 0 {
		id, name, err := resolveDeviceID(ctx, malgo.Capture, deviceIndex)
		if err != nil {
			ctx.Uninit()
			ctx.Free()
			return nil, fmt.Errorf("capture device: %w", err)
		}
		log.Printf("[AudioCapture] Using device [%d]: %s", deviceIndex, name)
		var pinner runtime.Pinner
		pinner.Pin(id)
		defer pinner.Unpin()
		deviceConfig.Capture.DeviceID = unsafe.Pointer(id)
	} else {
		log.Println("[AudioCapture] Using default capture device")
	}

	callbacks := malgo.DeviceCallbacks{
		Data: ac.onCaptureData,
	}

	device, err := malgo.InitDevice(ctx.Context, deviceConfig, callbacks)
	if err != nil {
		ctx.Uninit()
		ctx.Free()
		return nil, err
	}

	ac.device = device
	return ac, nil
}

// onCaptureData is called by malgo when microphone data is available.
func (ac *AudioCapture) onCaptureData(_, pInputSamples []byte, framecount uint32) {
	ac.mu.Lock()
	defer ac.mu.Unlock()

	sampleBytes := framecount * Channels * 2
	ac.buf = append(ac.buf, pInputSamples[:sampleBytes]...)

	for len(ac.buf) >= ac.bytesPerFrame {
		pcm := make([]int16, ac.frameSz*Channels)
		for i := 0; i < len(pcm); i++ {
			pcm[i] = int16(binary.LittleEndian.Uint16(ac.buf[i*2 : i*2+2]))
		}
		ac.buf = ac.buf[ac.bytesPerFrame:]

		select {
		case ac.frameCh <- pcm:
		default:
			ac.droppedFrames.Add(1)
		}
	}
}

// Start begins capturing audio from the microphone.
func (ac *AudioCapture) Start() error {
	log.Println("[AudioCapture] Starting microphone capture")
	return ac.device.Start()
}

// Stop stops capturing audio.
func (ac *AudioCapture) Stop() {
	log.Println("[AudioCapture] Stopping microphone capture")
	ac.device.Stop()
}

// Frames returns a channel that emits PCM int16 frames (960 samples each at 48kHz).
func (ac *AudioCapture) Frames() <-chan []int16 {
	return ac.frameCh
}

// Stats returns a snapshot of capture health counters.
func (ac *AudioCapture) Stats() CaptureStats {
	return CaptureStats{
		DroppedFrames: ac.droppedFrames.Load(),
	}
}

// Close releases all resources.
func (ac *AudioCapture) Close() {
	ac.device.Uninit()
	ac.ctx.Uninit()
	ac.ctx.Free()
}

// AudioPlayer plays PCM audio through the server's speaker via malgo.
type AudioPlayer struct {
	ctx    *malgo.AllocatedContext
	device *malgo.Device

	sampleRate uint32

	mu  sync.Mutex
	buf []byte

	underruns atomic.Uint64
	overflows atomic.Uint64
}

// NewAudioPlayer creates a new speaker playback instance.
// deviceIndex < 0 means use default device.
func NewAudioPlayer(deviceIndex int, sampleRate uint32) (*AudioPlayer, error) {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, err
	}

	ap := &AudioPlayer{
		ctx:        ctx,
		sampleRate: sampleRate,
	}

	deviceConfig := malgo.DefaultDeviceConfig(malgo.Playback)
	deviceConfig.Playback.Format = malgo.FormatS16
	deviceConfig.Playback.Channels = Channels
	deviceConfig.SampleRate = sampleRate
	deviceConfig.PeriodSizeInMilliseconds = FrameDuration
	deviceConfig.Alsa.NoMMap = 1

	if deviceIndex >= 0 {
		id, name, err := resolveDeviceID(ctx, malgo.Playback, deviceIndex)
		if err != nil {
			ctx.Uninit()
			ctx.Free()
			return nil, fmt.Errorf("playback device: %w", err)
		}
		log.Printf("[AudioPlayer] Using device [%d]: %s", deviceIndex, name)
		var pinner runtime.Pinner
		pinner.Pin(id)
		defer pinner.Unpin()
		deviceConfig.Playback.DeviceID = unsafe.Pointer(id)
	} else {
		log.Println("[AudioPlayer] Using default playback device")
	}

	callbacks := malgo.DeviceCallbacks{
		Data: ap.onPlaybackData,
	}

	device, err := malgo.InitDevice(ctx.Context, deviceConfig, callbacks)
	if err != nil {
		ctx.Uninit()
		ctx.Free()
		return nil, err
	}

	ap.device = device
	return ap, nil
}

// onPlaybackData is called by malgo when it needs audio data to play.
func (ap *AudioPlayer) onPlaybackData(pOutputSample, _ []byte, framecount uint32) {
	ap.mu.Lock()
	defer ap.mu.Unlock()

	need := int(framecount * Channels * 2)
	if len(ap.buf) >= need {
		copy(pOutputSample, ap.buf[:need])
		ap.buf = ap.buf[need:]
	} else {
		n := copy(pOutputSample, ap.buf)
		for i := n; i < need; i++ {
			pOutputSample[i] = 0
		}
		ap.buf = ap.buf[:0]
		ap.underruns.Add(1)
	}
}

// Start begins playback on the speaker.
func (ap *AudioPlayer) Start() error {
	log.Println("[AudioPlayer] Starting speaker playback")
	return ap.device.Start()
}

// Stop stops playback.
func (ap *AudioPlayer) Stop() {
	log.Println("[AudioPlayer] Stopping speaker playback")
	ap.device.Stop()
}

// WritePCM queues PCM int16 samples for playback.
func (ap *AudioPlayer) WritePCM(pcm []int16) {
	raw := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(raw[i*2:], uint16(s))
	}

	ap.mu.Lock()
	defer ap.mu.Unlock()

	maxBuf := int(ap.sampleRate) * Channels * 2 / 2
	if len(ap.buf)+len(raw) > maxBuf {
		excess := len(ap.buf) + len(raw) - maxBuf
		if excess > len(ap.buf) {
			ap.buf = ap.buf[:0]
		} else {
			ap.buf = ap.buf[excess:]
		}
		ap.overflows.Add(1)
	}
	ap.buf = append(ap.buf, raw...)
}

// Close releases all resources.
func (ap *AudioPlayer) Close() {
	ap.device.Uninit()
	ap.ctx.Uninit()
	ap.ctx.Free()
}

// Stats returns a snapshot of playback health counters.
func (ap *AudioPlayer) Stats() PlayerStats {
	ap.mu.Lock()
	bufBytes := len(ap.buf)
	ap.mu.Unlock()
	bufMs := float64(bufBytes) / float64(ap.sampleRate*Channels*2) * 1000
	return PlayerStats{
		Underruns: ap.underruns.Load(),
		Overflows: ap.overflows.Load(),
		BufferMs:  bufMs,
	}
}
