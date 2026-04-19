// Package audio provides server-side audio capture and playback via miniaudio (malgo),
// with WebRTC and WebSocket transport for browser-based audio passthrough.
package audio

import (
	"encoding/binary"
	"fmt"
	"log"
	"runtime"
	"sync"
	"unsafe"

	"github.com/gen2brain/malgo"
)

const (
	SampleRate    = 48000
	Channels      = 1
	FrameDuration = 20                                   // ms
	FrameSize     = SampleRate * FrameDuration / 1000    // 960 samples per frame
	BytesPerFrame = FrameSize * Channels * 2             // 2 bytes per s16 sample
)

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

	mu      sync.Mutex
	buf     []byte // accumulation buffer
	frameCh chan []int16
}

// NewAudioCapture creates a new microphone capture instance.
// deviceIndex < 0 means use default device.
func NewAudioCapture(deviceIndex int) (*AudioCapture, error) {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, err
	}

	ac := &AudioCapture{
		ctx:     ctx,
		frameCh: make(chan []int16, 10),
	}

	deviceConfig := malgo.DefaultDeviceConfig(malgo.Capture)
	deviceConfig.Capture.Format = malgo.FormatS16
	deviceConfig.Capture.Channels = Channels
	deviceConfig.SampleRate = SampleRate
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

	for len(ac.buf) >= BytesPerFrame {
		pcm := make([]int16, FrameSize*Channels)
		for i := 0; i < len(pcm); i++ {
			pcm[i] = int16(binary.LittleEndian.Uint16(ac.buf[i*2 : i*2+2]))
		}
		ac.buf = ac.buf[BytesPerFrame:]

		select {
		case ac.frameCh <- pcm:
		default:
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

	mu  sync.Mutex
	buf []byte
}

// NewAudioPlayer creates a new speaker playback instance.
// deviceIndex < 0 means use default device.
func NewAudioPlayer(deviceIndex int) (*AudioPlayer, error) {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, err
	}

	ap := &AudioPlayer{
		ctx: ctx,
	}

	deviceConfig := malgo.DefaultDeviceConfig(malgo.Playback)
	deviceConfig.Playback.Format = malgo.FormatS16
	deviceConfig.Playback.Channels = Channels
	deviceConfig.SampleRate = SampleRate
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

	maxBuf := SampleRate * Channels * 2 / 2
	if len(ap.buf)+len(raw) > maxBuf {
		excess := len(ap.buf) + len(raw) - maxBuf
		if excess > len(ap.buf) {
			ap.buf = ap.buf[:0]
		} else {
			ap.buf = ap.buf[excess:]
		}
	}
	ap.buf = append(ap.buf, raw...)
}

// Close releases all resources.
func (ap *AudioPlayer) Close() {
	ap.device.Uninit()
	ap.ctx.Uninit()
	ap.ctx.Free()
}
