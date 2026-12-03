package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"

	"github.com/pion/webrtc/v4"

	"go-rig-control/pkg/audio"
	"go-rig-control/pkg/eventbus"
)

// iceServerJSON is the JSON-friendly representation sent to the browser.
type iceServerJSON struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// AudioService owns audio session management (WebRTC and WebSocket).
// Subscribes to ProfileChanged to update device config.
type AudioService struct {
	mu             sync.Mutex
	captureIdx     int
	playbackIdx    int
	sampleRate     uint32
	iceServers     []webrtc.ICEServer
	webrtcSession  *audio.WebRTCSession
	wsAudioSession *audio.WSSession
}

// NewAudioService creates the audio service and subscribes to events.
func NewAudioService(bus *eventbus.Bus, iceServers []webrtc.ICEServer) *AudioService {
	as := &AudioService{
		captureIdx:  -1,
		playbackIdx: -1,
		sampleRate:  48000,
		iceServers:  iceServers,
	}

	// Subscribe: update audio config when profile changes
	eventbus.Subscribe(bus, func(e eventbus.ProfileChanged) {
		as.mu.Lock()
		defer as.mu.Unlock()

		if e.Disconnected {
			as.stopAllAudioSessions()
			as.captureIdx = -1
			as.playbackIdx = -1
			as.sampleRate = 48000
			return
		}

		audioChanged := as.captureIdx != e.CaptureIdx ||
			as.playbackIdx != e.PlaybackIdx ||
			as.sampleRate != e.SampleRate
		if audioChanged {
			as.stopAllAudioSessions()
		}
		as.captureIdx = e.CaptureIdx
		as.playbackIdx = e.PlaybackIdx
		if e.SampleRate > 0 {
			as.sampleRate = e.SampleRate
		}
	})

	return as
}

// SetInitialConfig sets the audio device config during init (before events start).
func (as *AudioService) SetInitialConfig(captureIdx, playbackIdx int, sampleRate uint32) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.captureIdx = captureIdx
	as.playbackIdx = playbackIdx
	if sampleRate > 0 {
		as.sampleRate = sampleRate
	}
}

// StopAll stops any active audio sessions.
func (as *AudioService) StopAll() {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.stopAllAudioSessions()
}

// stopAllAudioSessions stops any active WebRTC or WebSocket audio session.
// Caller must hold mu.
func (as *AudioService) stopAllAudioSessions() {
	if as.webrtcSession != nil {
		as.webrtcSession.Stop()
		as.webrtcSession = nil
	}
	if as.wsAudioSession != nil {
		as.wsAudioSession.Stop()
		as.wsAudioSession = nil
	}
}

// HandleConfig handles GET /audio/config.
func (as *AudioService) HandleConfig(w http.ResponseWriter, r *http.Request) {
	var jsServers []iceServerJSON
	for _, srv := range as.iceServers {
		js := iceServerJSON{URLs: srv.URLs}
		if srv.Username != "" {
			js.Username = srv.Username
			if cred, ok := srv.Credential.(string); ok {
				js.Credential = cred
			}
		}
		jsServers = append(jsServers, js)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"iceServers": jsServers,
	})
}

// HandleOffer handles POST /audio/offer (WebRTC SDP exchange).
func (as *AudioService) HandleOffer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var offer webrtc.SessionDescription
	if err := json.NewDecoder(r.Body).Decode(&offer); err != nil {
		http.Error(w, fmt.Sprintf("Failed to parse offer: %v", err), http.StatusBadRequest)
		return
	}

	as.mu.Lock()
	as.stopAllAudioSessions()

	session, err := audio.NewWebRTCSession(as.captureIdx, as.playbackIdx, as.sampleRate, as.iceServers)
	if err != nil {
		as.mu.Unlock()
		http.Error(w, fmt.Sprintf("Failed to create session: %v", err), http.StatusInternalServerError)
		return
	}
	as.webrtcSession = session
	as.mu.Unlock()

	cleanupSession := func() {
		session.Stop()
		as.mu.Lock()
		if as.webrtcSession == session {
			as.webrtcSession = nil
		}
		as.mu.Unlock()
	}

	answer, err := session.HandleOffer(offer)
	if err != nil {
		cleanupSession()
		http.Error(w, fmt.Sprintf("Failed to handle offer: %v", err), http.StatusInternalServerError)
		return
	}

	if err := session.Start(); err != nil {
		cleanupSession()
		http.Error(w, fmt.Sprintf("Failed to start session: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(answer)
}

// HandleDisconnect handles POST /audio/disconnect.
func (as *AudioService) HandleDisconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	as.mu.Lock()
	as.stopAllAudioSessions()
	as.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"disconnected"}`))
}

// HandleStats handles GET /audio/stats.
func (as *AudioService) HandleStats(w http.ResponseWriter, r *http.Request) {
	as.mu.Lock()
	session := as.webrtcSession
	as.mu.Unlock()

	if session == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"active":false}`))
		return
	}

	stats := session.Stats()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"active":  true,
		"capture": stats.Capture,
		"player":  stats.Player,
	})
}

// HandleWS handles WebSocket audio connections.
func (as *AudioService) HandleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := audio.WSUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[WS-Audio] Upgrade error: %v", err)
		return
	}

	as.mu.Lock()
	as.stopAllAudioSessions()

	wsSession, err := audio.NewWSSession(conn, as.captureIdx, as.playbackIdx, as.sampleRate)
	if err != nil {
		as.mu.Unlock()
		log.Printf("[WS-Audio] Failed to create session: %v", err)
		conn.Close()
		return
	}
	as.wsAudioSession = wsSession
	as.mu.Unlock()

	log.Println("[WS-Audio] Client connected")

	// Run blocks until connection closes
	wsSession.Run()

	as.mu.Lock()
	if as.wsAudioSession == wsSession {
		as.wsAudioSession = nil
	}
	as.mu.Unlock()

	log.Println("[WS-Audio] Client disconnected")
}

// PlaybackIdx returns the current playback device index.
func (as *AudioService) PlaybackIdx() int {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.playbackIdx
}
