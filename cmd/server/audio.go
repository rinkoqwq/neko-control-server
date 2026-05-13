package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"

	"github.com/pion/webrtc/v4"

	"go-rig-control/pkg/audio"
)

// stopAllAudioSessions stops any active WebRTC or WebSocket audio session.
// Caller must hold audioMu.
func (s *server) stopAllAudioSessions() {
	if s.webrtcSession != nil {
		s.webrtcSession.Stop()
		s.webrtcSession = nil
	}
	if s.wsAudioSession != nil {
		s.wsAudioSession.Stop()
		s.wsAudioSession = nil
	}
}

func (s *server) handleAudioConfig(w http.ResponseWriter, r *http.Request) {
	var jsServers []iceServerJSON
	for _, srv := range s.iceServers {
		js := iceServerJSON{URLs: srv.URLs}
		if srv.Username != "" {
			js.Username = srv.Username
			js.Credential = srv.Credential.(string)
		}
		jsServers = append(jsServers, js)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"iceServers": jsServers,
	})
}

func (s *server) handleAudioOffer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var offer webrtc.SessionDescription
	if err := json.NewDecoder(r.Body).Decode(&offer); err != nil {
		http.Error(w, fmt.Sprintf("Failed to parse offer: %v", err), http.StatusBadRequest)
		return
	}

	s.audioMu.Lock()
	s.stopAllAudioSessions()

	session, err := audio.NewWebRTCSession(s.captureIdx, s.playbackIdx, s.sampleRate, s.iceServers)
	if err != nil {
		s.audioMu.Unlock()
		http.Error(w, fmt.Sprintf("Failed to create session: %v", err), http.StatusInternalServerError)
		return
	}
	s.webrtcSession = session
	s.audioMu.Unlock()

	answer, err := session.HandleOffer(offer)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to handle offer: %v", err), http.StatusInternalServerError)
		return
	}

	if err := session.Start(); err != nil {
		http.Error(w, fmt.Sprintf("Failed to start session: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(answer)
}

func (s *server) handleAudioDisconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	s.audioMu.Lock()
	s.stopAllAudioSessions()
	s.audioMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"disconnected"}`))
}

func (s *server) handleAudioStats(w http.ResponseWriter, r *http.Request) {
	s.audioMu.Lock()
	session := s.webrtcSession
	s.audioMu.Unlock()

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

func (s *server) handleAudioWS(w http.ResponseWriter, r *http.Request) {
	conn, err := audio.WSUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[WS-Audio] Upgrade error: %v", err)
		return
	}

	s.audioMu.Lock()
	s.stopAllAudioSessions()

	wsSession, err := audio.NewWSSession(conn, s.captureIdx, s.playbackIdx, s.sampleRate)
	if err != nil {
		s.audioMu.Unlock()
		log.Printf("[WS-Audio] Failed to create session: %v", err)
		conn.Close()
		return
	}
	s.wsAudioSession = wsSession
	s.audioMu.Unlock()

	log.Println("[WS-Audio] Client connected")

	// Run blocks until connection closes
	wsSession.Run()

	s.audioMu.Lock()
	if s.wsAudioSession == wsSession {
		s.wsAudioSession = nil
	}
	s.audioMu.Unlock()

	log.Println("[WS-Audio] Client disconnected")
}
