package audio

import (
	"encoding/binary"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hraban/opus"
)

// WSUpgrader is the WebSocket upgrader for audio connections.
var WSUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// WSSession represents a WebSocket-based audio session with Opus encoding.
type WSSession struct {
	conn       *websocket.Conn
	capture    CaptureSource
	player     PlaybackSink
	encoder    *opus.Encoder
	decoder    *opus.Decoder
	sampleRate uint32
	stopCh     chan struct{}
	stopOnce   sync.Once
}

// NewWSSession creates a new WebSocket audio session backed by local malgo sound devices.
func NewWSSession(conn *websocket.Conn, captureIdx, playbackIdx int, sampleRate uint32) (*WSSession, error) {
	capture, err := NewAudioCapture(captureIdx, sampleRate)
	if err != nil {
		return nil, fmt.Errorf("failed to create audio capture: %w", err)
	}

	player, err := NewAudioPlayer(playbackIdx, sampleRate)
	if err != nil {
		capture.Close()
		return nil, fmt.Errorf("failed to create audio player: %w", err)
	}

	session, err := NewWSSessionWithIO(conn, capture, player, sampleRate)
	if err != nil {
		capture.Close()
		player.Close()
		return nil, err
	}
	return session, nil
}

// NewWSSessionWithIO creates a WebSocket audio session using caller-supplied CaptureSource and PlaybackSink.
func NewWSSessionWithIO(conn *websocket.Conn, capture CaptureSource, player PlaybackSink, sampleRate uint32) (*WSSession, error) {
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

	return &WSSession{
		conn:       conn,
		capture:    capture,
		player:     player,
		encoder:    enc,
		decoder:    dec,
		sampleRate: sampleRate,
		stopCh:     make(chan struct{}),
	}, nil
}

// Player returns the underlying PlaybackSink for optional reuse (e.g. recording playback).
func (ws *WSSession) Player() PlaybackSink {
	return ws.player
}

// SampleRate returns the session audio sample rate in Hz.
func (ws *WSSession) SampleRate() uint32 {
	return ws.sampleRate
}

// Run starts the bidirectional audio pipeline and blocks until the session ends.
func (ws *WSSession) Run() {
	if err := ws.capture.Start(); err != nil {
		log.Printf("[WS-Audio] Failed to start capture: %v", err)
		ws.Stop()
		return
	}
	if err := ws.player.Start(); err != nil {
		log.Printf("[WS-Audio] Failed to start player: %v", err)
		ws.Stop()
		return
	}

	go ws.sendLoop()
	ws.recvLoop() // blocks until connection closes
}

// sendLoop reads PCM from mic, encodes to Opus, sends via WebSocket.
func (ws *WSSession) sendLoop() {
	log.Println("[WS-Audio] Send loop started")
	opusBuf := make([]byte, 1024)
	ticker := time.NewTicker(time.Duration(FrameDuration) * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ws.stopCh:
			log.Println("[WS-Audio] Send loop stopped")
			return
		case pcm := <-ws.capture.Frames():
			n, err := ws.encoder.Encode(pcm, opusBuf)
			if err != nil {
				log.Printf("[WS-Audio] Opus encode error: %v", err)
				continue
			}

			// 4-byte LE length prefix + Opus frame data
			frame := make([]byte, 4+n)
			binary.LittleEndian.PutUint32(frame[:4], uint32(n))
			copy(frame[4:], opusBuf[:n])

			if err := ws.conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				log.Printf("[WS-Audio] Write error: %v", err)
				ws.Stop()
				return
			}
		}
	}
}

// recvLoop reads Opus frames from WebSocket, decodes to PCM, plays on speaker.
func (ws *WSSession) recvLoop() {
	log.Println("[WS-Audio] Recv loop started")
	pcmBuf := make([]int16, frameSize(ws.sampleRate)*Channels*3)

	for {
		select {
		case <-ws.stopCh:
			log.Println("[WS-Audio] Recv loop stopped")
			return
		default:
		}

		_, data, err := ws.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				log.Printf("[WS-Audio] Read error: %v", err)
			}
			ws.Stop()
			return
		}

		if len(data) < 4 {
			continue
		}

		opusLen := int(binary.LittleEndian.Uint32(data[:4]))
		if opusLen <= 0 || 4+opusLen > len(data) {
			continue
		}
		opusData := data[4 : 4+opusLen]

		n, err := ws.decoder.Decode(opusData, pcmBuf)
		if err != nil {
			log.Printf("[WS-Audio] Opus decode error: %v", err)
			continue
		}

		ws.player.WritePCM(pcmBuf[:n*Channels])
	}
}

// Stop stops the session and releases all resources.
func (ws *WSSession) Stop() {
	ws.stopOnce.Do(func() {
		log.Println("[WS-Audio] Stopping session...")
		close(ws.stopCh)
		ws.capture.Stop()
		ws.player.Stop()
		ws.conn.Close()
		ws.capture.Close()
		ws.player.Close()
		log.Println("[WS-Audio] Session stopped")
	})
}
