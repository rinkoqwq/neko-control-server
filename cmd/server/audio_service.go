package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/pion/webrtc/v4"

	"go-rig-control/pkg/audio"
	"go-rig-control/pkg/eventbus"
	"go-rig-control/pkg/settingstore"
)

// buildICEServers constructs Pion WebRTC ICE server entries from STUN/TURN settings.
func buildICEServers(stunURL, turnURL, turnUser, turnPass string) []webrtc.ICEServer {
	var servers []webrtc.ICEServer
	if u := strings.TrimSpace(stunURL); u != "" {
		servers = append(servers, webrtc.ICEServer{
			URLs: []string{u},
		})
	}
	if u := strings.TrimSpace(turnURL); u != "" {
		srv := webrtc.ICEServer{
			URLs: []string{u},
		}
		if user := strings.TrimSpace(turnUser); user != "" {
			srv.Username = user
			srv.Credential = turnPass
			srv.CredentialType = webrtc.ICECredentialTypePassword
		}
		servers = append(servers, srv)
	}
	return servers
}

func iceServersEqual(a, b []webrtc.ICEServer) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !slices.Equal(a[i].URLs, b[i].URLs) ||
			a[i].Username != b[i].Username ||
			a[i].Credential != b[i].Credential ||
			a[i].CredentialType != b[i].CredentialType {
			return false
		}
	}
	return true
}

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
	rig            *RigService
	audioSource    string // "local" | "rig"
	captureIdx     int
	playbackIdx    int
	sampleRate     uint32
	iceServers     []webrtc.ICEServer
	webrtcSession  *audio.WebRTCSession
	wsAudioSession *audio.WSSession
}

// NewAudioService creates the audio service and subscribes to events.
func NewAudioService(bus *eventbus.Bus, rig *RigService, iceServers []webrtc.ICEServer) *AudioService {
	as := &AudioService{
		rig:         rig,
		audioSource: "local",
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
			as.audioSource = "local"
			as.captureIdx = -1
			as.playbackIdx = -1
			as.sampleRate = 48000
			return
		}

		nextSource := e.AudioSource
		if nextSource != "rig" {
			nextSource = "local"
		}

		audioChanged := as.audioSource != nextSource ||
			as.captureIdx != e.CaptureIdx ||
			as.playbackIdx != e.PlaybackIdx ||
			as.sampleRate != e.SampleRate ||
			(nextSource == "rig" && e.Reconnected)
		if audioChanged {
			as.stopAllAudioSessions()
		}
		as.audioSource = nextSource
		as.captureIdx = e.CaptureIdx
		as.playbackIdx = e.PlaybackIdx
		if e.SampleRate > 0 {
			as.sampleRate = e.SampleRate
		}
	})

	// Subscribe: update ICE servers when app settings change
	eventbus.Subscribe(bus, func(e eventbus.SettingsChanged) {
		if s, ok := e.Settings.(settingstore.Settings); ok {
			as.UpdateICEServers(s.StunURL, s.TurnURL, s.TurnUser, s.TurnPass)
		}
	})

	return as
}

// UpdateICEServers dynamically updates the STUN/TURN configuration for subsequent WebRTC sessions.
func (as *AudioService) UpdateICEServers(stunURL, turnURL, turnUser, turnPass string) {
	next := buildICEServers(stunURL, turnURL, turnUser, turnPass)

	as.mu.Lock()
	if iceServersEqual(as.iceServers, next) {
		as.mu.Unlock()
		return
	}
	as.iceServers = next
	as.mu.Unlock()

	if len(next) == 0 {
		log.Println("[Audio] Updated ICE servers: none")
		return
	}
	var urls []string
	for _, s := range next {
		urls = append(urls, s.URLs...)
	}
	log.Printf("[Audio] Updated ICE servers: %v", urls)
}

// SetInitialConfig sets the audio device config during init (before events start).
func (as *AudioService) SetInitialConfig(audioSource string, captureIdx, playbackIdx int, sampleRate uint32) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if audioSource == "rig" {
		as.audioSource = "rig"
	} else {
		as.audioSource = "local"
	}
	as.captureIdx = captureIdx
	as.playbackIdx = playbackIdx
	if sampleRate > 0 {
		as.sampleRate = sampleRate
	}
}

// openSessionIO creates the capture source and playback sink for the current audio source.
// Must be called WITHOUT holding as.mu to avoid lock-ordering conflicts with RigService.mu.
func (as *AudioService) openSessionIO(audioSource string, captureIdx, playbackIdx int, sampleRate uint32) (audio.CaptureSource, audio.PlaybackSink, error) {
	if audioSource == "rig" {
		if as.rig == nil {
			return nil, nil, fmt.Errorf("rig service unavailable for rig audio streaming")
		}
		rx, tx, err := as.rig.OpenAudioStreams(sampleRate)
		if err != nil {
			return nil, nil, err
		}
		capture := audio.NewHamlibCapture(rx, sampleRate)
		var player audio.PlaybackSink
		if tx != nil {
			player = audio.NewHamlibPlayer(tx, sampleRate)
		} else {
			player = audio.NoopPlayer{}
		}
		return capture, player, nil
	}

	capture, err := audio.NewAudioCapture(captureIdx, sampleRate)
	if err != nil {
		return nil, nil, fmt.Errorf("capture: %w", err)
	}
	player, err := audio.NewAudioPlayer(playbackIdx, sampleRate)
	if err != nil {
		capture.Close()
		return nil, nil, fmt.Errorf("player: %w", err)
	}
	return capture, player, nil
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
	as.mu.Lock()
	iceServers := append([]webrtc.ICEServer(nil), as.iceServers...)
	as.mu.Unlock()

	jsServers := make([]iceServerJSON, 0, len(iceServers))
	for _, srv := range iceServers {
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
	audioSource := as.audioSource
	captureIdx := as.captureIdx
	playbackIdx := as.playbackIdx
	sampleRate := as.sampleRate
	iceServers := append([]webrtc.ICEServer(nil), as.iceServers...)
	as.mu.Unlock()

	capture, player, err := as.openSessionIO(audioSource, captureIdx, playbackIdx, sampleRate)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to open audio IO: %v", err), http.StatusInternalServerError)
		return
	}

	session, err := audio.NewWebRTCSessionWithIO(capture, player, sampleRate, iceServers)
	if err != nil {
		capture.Close()
		player.Close()
		http.Error(w, fmt.Sprintf("Failed to create session: %v", err), http.StatusInternalServerError)
		return
	}

	as.mu.Lock()
	as.stopAllAudioSessions()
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
	audioSource := as.audioSource
	captureIdx := as.captureIdx
	playbackIdx := as.playbackIdx
	sampleRate := as.sampleRate
	as.mu.Unlock()

	capture, player, err := as.openSessionIO(audioSource, captureIdx, playbackIdx, sampleRate)
	if err != nil {
		log.Printf("[WS-Audio] Failed to open audio IO: %v", err)
		conn.Close()
		return
	}

	wsSession, err := audio.NewWSSessionWithIO(conn, capture, player, sampleRate)
	if err != nil {
		capture.Close()
		player.Close()
		log.Printf("[WS-Audio] Failed to create session: %v", err)
		conn.Close()
		return
	}

	as.mu.Lock()
	as.stopAllAudioSessions()
	as.wsAudioSession = wsSession
	as.mu.Unlock()

	log.Printf("[WS-Audio] Client connected (source=%s rate=%d)", audioSource, sampleRate)

	// Run blocks until connection closes
	wsSession.Run()

	as.mu.Lock()
	if as.wsAudioSession == wsSession {
		as.wsAudioSession = nil
	}
	as.mu.Unlock()

	log.Println("[WS-Audio] Client disconnected")
}

// OpenRecordingSink returns a PlaybackSink for transmitting a voice recording.
// When AudioSource is "rig", it borrows the active session's Hamlib TX player if the sample rate matches,
// or opens a temporary Hamlib TX stream otherwise. When "local", it opens the configured local playback device.
func (as *AudioService) OpenRecordingSink(sampleRate uint32) (audio.PlaybackSink, error) {
	as.mu.Lock()
	audioSource := as.audioSource
	playbackIdx := as.playbackIdx
	if audioSource == "rig" {
		if as.webrtcSession != nil && as.webrtcSession.SampleRate() == sampleRate {
			if hp, ok := as.webrtcSession.Player().(*audio.HamlibPlayer); ok {
				as.mu.Unlock()
				return audio.BorrowedSink{Sink: hp}, nil
			}
		}
		if as.wsAudioSession != nil && as.wsAudioSession.SampleRate() == sampleRate {
			if hp, ok := as.wsAudioSession.Player().(*audio.HamlibPlayer); ok {
				as.mu.Unlock()
				return audio.BorrowedSink{Sink: hp}, nil
			}
		}
	}
	as.mu.Unlock()

	if audioSource == "rig" {
		if as.rig == nil {
			return nil, fmt.Errorf("rig service unavailable for rig TX stream")
		}
		tx, err := as.rig.OpenAudioTXStream(sampleRate)
		if err != nil {
			return nil, err
		}
		return audio.NewHamlibPlayer(tx, sampleRate), nil
	}

	return audio.NewAudioPlayer(playbackIdx, sampleRate)
}

// PlaybackIdx returns the current playback device index.
func (as *AudioService) PlaybackIdx() int {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.playbackIdx
}
