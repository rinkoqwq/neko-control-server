package audio

import (
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/hraban/opus"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// WebRTCSession represents a single WebRTC session with bidirectional audio.
type WebRTCSession struct {
	pc         *webrtc.PeerConnection
	capture    CaptureSource
	player     PlaybackSink
	encoder    *opus.Encoder
	decoder    *opus.Decoder
	track      *webrtc.TrackLocalStaticSample
	sampleRate uint32
	stopCh     chan struct{}
	stopOnce   sync.Once
}

// NewWebRTCSession creates a new WebRTC audio session backed by local malgo sound devices.
// captureIdx/playbackIdx < 0 means use default device.
func NewWebRTCSession(captureIdx, playbackIdx int, sampleRate uint32, iceServers []webrtc.ICEServer) (*WebRTCSession, error) {
	capture, err := NewAudioCapture(captureIdx, sampleRate)
	if err != nil {
		return nil, fmt.Errorf("failed to create audio capture: %w", err)
	}

	player, err := NewAudioPlayer(playbackIdx, sampleRate)
	if err != nil {
		capture.Close()
		return nil, fmt.Errorf("failed to create audio player: %w", err)
	}

	session, err := NewWebRTCSessionWithIO(capture, player, sampleRate, iceServers)
	if err != nil {
		capture.Close()
		player.Close()
		return nil, err
	}
	return session, nil
}

// NewWebRTCSessionWithIO creates a WebRTC audio session using caller-supplied CaptureSource and PlaybackSink.
func NewWebRTCSessionWithIO(capture CaptureSource, player PlaybackSink, sampleRate uint32, iceServers []webrtc.ICEServer) (*WebRTCSession, error) {
	enc, err := opus.NewEncoder(int(sampleRate), Channels, opus.AppVoIP)
	if err != nil {
		return nil, fmt.Errorf("failed to create opus encoder: %w", err)
	}
	enc.SetBitrate(64000)
	enc.SetInBandFEC(true)
	enc.SetPacketLossPerc(10)

	dec, err := opus.NewDecoder(int(sampleRate), Channels)
	if err != nil {
		return nil, fmt.Errorf("failed to create opus decoder: %w", err)
	}

	config := webrtc.Configuration{
		ICEServers: iceServers,
	}

	pc, err := webrtc.NewPeerConnection(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create peer connection: %w", err)
	}

	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypeOpus,
			ClockRate: 48000,
			Channels:  2, // Opus in WebRTC SDP is always negotiated as stereo (2)
		},
		"audio",
		"server-mic",
	)
	if err != nil {
		pc.Close()
		return nil, fmt.Errorf("failed to create audio track: %w", err)
	}

	rtpSender, err := pc.AddTrack(track)
	if err != nil {
		pc.Close()
		return nil, fmt.Errorf("failed to add track: %w", err)
	}

	// Read incoming RTCP packets (needed to keep the connection alive)
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := rtpSender.Read(buf); err != nil {
				return
			}
		}
	}()

	s := &WebRTCSession{
		pc:         pc,
		capture:    capture,
		player:     player,
		encoder:    enc,
		decoder:    dec,
		track:      track,
		sampleRate: sampleRate,
		stopCh:     make(chan struct{}),
	}

	pc.OnTrack(func(remoteTrack *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		log.Printf("[WebRTC] Received remote track: codec=%s", remoteTrack.Codec().MimeType)
		if remoteTrack.Codec().MimeType != webrtc.MimeTypeOpus {
			log.Printf("[WebRTC] Ignoring non-Opus track: %s", remoteTrack.Codec().MimeType)
			return
		}
		go s.handleRemoteTrack(remoteTrack)
	})

	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		log.Printf("[WebRTC] ICE connection state: %s", state.String())
		if state == webrtc.ICEConnectionStateFailed || state == webrtc.ICEConnectionStateDisconnected || state == webrtc.ICEConnectionStateClosed {
			s.Stop()
		}
	})

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("[WebRTC] Connection state: %s", state.String())
	})

	return s, nil
}

// HandleOffer processes an SDP offer and returns an SDP answer.
func (s *WebRTCSession) HandleOffer(offer webrtc.SessionDescription) (*webrtc.SessionDescription, error) {
	if err := s.pc.SetRemoteDescription(offer); err != nil {
		return nil, fmt.Errorf("failed to set remote description: %w", err)
	}

	answer, err := s.pc.CreateAnswer(nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create answer: %w", err)
	}

	gatherComplete := webrtc.GatheringCompletePromise(s.pc)

	if err = s.pc.SetLocalDescription(answer); err != nil {
		return nil, fmt.Errorf("failed to set local description: %w", err)
	}

	select {
	case <-gatherComplete:
		log.Println("[WebRTC] ICE gathering complete")
	case <-time.After(3 * time.Second):
		log.Println("[WebRTC] ICE gathering timed out, proceeding with available candidates")
	}

	localDesc := s.pc.LocalDescription()
	return localDesc, nil
}

// Start begins the audio capture and encoding pipeline.
func (s *WebRTCSession) Start() error {
	if err := s.capture.Start(); err != nil {
		return fmt.Errorf("failed to start capture: %w", err)
	}
	if err := s.player.Start(); err != nil {
		return fmt.Errorf("failed to start player: %w", err)
	}
	go s.captureLoop()
	return nil
}

// captureLoop reads PCM frames from mic, encodes to Opus, and sends via WebRTC.
func (s *WebRTCSession) captureLoop() {
	log.Println("[WebRTC] Capture loop started")
	opusBuf := make([]byte, 1024)

	for {
		select {
		case <-s.stopCh:
			log.Println("[WebRTC] Capture loop stopped")
			return
		case pcm := <-s.capture.Frames():
			n, err := s.encoder.Encode(pcm, opusBuf)
			if err != nil {
				log.Printf("[WebRTC] Opus encode error: %v", err)
				continue
			}

			data := make([]byte, n)
			copy(data, opusBuf[:n])

			if err := s.track.WriteSample(media.Sample{
				Data:     data,
				Duration: time.Duration(FrameDuration) * time.Millisecond,
			}); err != nil {
				log.Printf("[WebRTC] WriteSample error: %v", err)
			}
		}
	}
}

// handleRemoteTrack reads Opus RTP packets from the browser, decodes, and plays on speaker.
func (s *WebRTCSession) handleRemoteTrack(track *webrtc.TrackRemote) {
	log.Println("[WebRTC] Remote track handler started")
	pcmBuf := make([]int16, frameSize(s.sampleRate)*Channels)

	for {
		select {
		case <-s.stopCh:
			log.Println("[WebRTC] Remote track handler stopped")
			return
		default:
		}

		rtp, _, err := track.ReadRTP()
		if err != nil {
			log.Printf("[WebRTC] ReadRTP error: %v", err)
			return
		}

		n, err := s.decoder.Decode(rtp.Payload, pcmBuf)
		if err != nil {
			log.Printf("[WebRTC] Opus decode error: %v", err)
			continue
		}

		s.player.WritePCM(pcmBuf[:n*Channels])
	}
}

// Stop stops the session and releases resources.
func (s *WebRTCSession) Stop() {
	s.stopOnce.Do(func() {
		log.Println("[WebRTC] Stopping session...")
		close(s.stopCh)
		s.capture.Stop()
		s.player.Stop()
		s.pc.Close()
		s.capture.Close()
		s.player.Close()
		log.Println("[WebRTC] Session stopped")
	})
}

// SessionStats holds a combined snapshot of WebRTC session health.
type SessionStats struct {
	Capture CaptureStats `json:"capture"`
	Player  PlayerStats  `json:"player"`
}

// Stats returns a snapshot of the session's health counters.
func (s *WebRTCSession) Stats() SessionStats {
	return SessionStats{
		Capture: s.capture.Stats(),
		Player:  s.player.Stats(),
	}
}

// Player returns the underlying PlaybackSink for optional reuse (e.g. recording playback).
func (s *WebRTCSession) Player() PlaybackSink {
	return s.player
}

// SampleRate returns the session audio sample rate in Hz.
func (s *WebRTCSession) SampleRate() uint32 {
	return s.sampleRate
}
