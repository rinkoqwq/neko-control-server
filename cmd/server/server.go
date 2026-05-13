package main

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v4"

	"go-rig-control/pkg/audio"
	"go-rig-control/pkg/hamlib"
	"go-rig-control/pkg/rigprofile"
)

// FuncEntry describes a rig function to monitor.
type FuncEntry struct {
	Name    string `json:"name"`
	Setting uint64 `json:"-"`
	CanSet  bool   `json:"canSet"`
}

// LevelEntry describes a rig level to monitor.
type LevelEntry struct {
	Name     string `json:"name"`
	Setting  uint64 `json:"-"`
	IsFloat  bool   `json:"isFloat"`
	ReadOnly bool   `json:"readOnly"`
	CanSet   bool   `json:"canSet"`
}

// outMsg is the wrapper sent to the frontend.
type outMsg struct {
	Type string        `json:"type"`
	Data []interface{} `json:"data,omitempty"`
	Msg  string        `json:"message,omitempty"`
}

// inMsg is the command received from the frontend.
type inMsg struct {
	Type     string  `json:"type"`
	Value    float64 `json:"value"`
	Mode     string  `json:"mode,omitempty"`
	Passband int64   `json:"passband,omitempty"`
	VFO      string  `json:"vfo,omitempty"`
	Func     string  `json:"func,omitempty"`
	Level    string  `json:"level,omitempty"`
}

// iceServerJSON is the JSON-friendly representation sent to the browser.
type iceServerJSON struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// alwaysReadLevels are meter levels polled regardless of active profile.
var alwaysReadLevels = map[string]bool{
	"STRENGTH": true,
	"SWR":      true,
	"ALC":      true,
}

type server struct {
	rig    *hamlib.Rig
	rigMu  sync.RWMutex
	pollMu sync.Mutex // prevents pollQuick and pollFull from overlapping
	hub    *hub

	allFuncCaps     []FuncEntry  // full rig capabilities (unfiltered)
	allLevelCaps    []LevelEntry
	funcs           []FuncEntry  // active subset (filtered by profile)
	levels          []LevelEntry
	activeProfileID int64
	rigProfileStore *rigprofile.Store

	currentModel    uint32 // track for reconnect optimization
	currentPort     string
	currentBaudRate int
	currentStopBits int

	// pttOn is accessed atomically — no mutex needed.
	pttOn atomic.Bool

	// Audio session management
	captureIdx  int
	playbackIdx int
	sampleRate  uint32
	iceServers  []webrtc.ICEServer

	audioMu        sync.Mutex
	webrtcSession  *audio.WebRTCSession
	wsAudioSession *audio.WSSession

	// Cloudlog radio data sync
	cloudlog *cloudlogSync
}

// capsFromRig reads the rig's capabilities bitmasks and returns the
// supported functions and levels. Returns nil slices if rig is nil.
func capsFromRig(rig *hamlib.Rig) ([]FuncEntry, []LevelEntry) {
	if rig == nil {
		return nil, nil
	}

	funcCaps := rig.GetFuncCaps()
	var funcs []FuncEntry
	for _, c := range funcCaps {
		if c.CanGet {
			funcs = append(funcs, FuncEntry{Name: c.Name, Setting: c.Bit, CanSet: c.CanSet})
		}
	}

	levelCaps := rig.GetLevelCaps()
	var levels []LevelEntry
	for _, c := range levelCaps {
		if c.CanGet {
			levels = append(levels, LevelEntry{
				Name: c.Name, Setting: c.Bit,
				IsFloat: c.IsFloat, ReadOnly: c.ReadOnly, CanSet: c.CanSet,
			})
		}
	}

	if funcs != nil || levels != nil {
		var fNames, lNames []string
		for _, f := range funcs {
			fNames = append(fNames, f.Name)
		}
		for _, l := range levels {
			tag := l.Name
			if l.ReadOnly {
				tag += "(R)"
			}
			lNames = append(lNames, tag)
		}
		log.Printf("[Caps] Funcs: %v", fNames)
		log.Printf("[Caps] Levels: %v", lNames)
	}

	return funcs, levels
}

// applyProfile filters allCaps by the given profile.
// nil profile = use all caps (no filtering).
// Caller must hold rigMu write lock or be in single-threaded init.
func (s *server) applyProfile(p *rigprofile.Profile) {
	if p == nil {
		s.funcs = s.allFuncCaps
		s.levels = s.allLevelCaps
		s.activeProfileID = 0
		return
	}

	s.activeProfileID = p.ID

	funcSet := make(map[string]bool, len(p.Data.Funcs))
	for _, name := range p.Data.Funcs {
		funcSet[name] = true
	}
	s.funcs = nil
	for _, f := range s.allFuncCaps {
		if funcSet[f.Name] {
			s.funcs = append(s.funcs, f)
		}
	}

	levelSet := make(map[string]bool, len(p.Data.Levels))
	for _, name := range p.Data.Levels {
		levelSet[name] = true
	}
	s.levels = nil
	for _, l := range s.allLevelCaps {
		if levelSet[l.Name] || alwaysReadLevels[l.Name] {
			s.levels = append(s.levels, l)
		}
	}
}

// applyFullProfile applies a profile's rig, audio, and func/level settings.
// It reconnects the rig only if model or port changed. nil = disconnect.
func (s *server) applyFullProfile(p *rigprofile.Profile) {
	if p == nil {
		s.rigMu.Lock()
		if s.rig != nil {
			s.rig.Close()
			s.rig = nil
		}
		s.allFuncCaps = nil
		s.allLevelCaps = nil
		s.applyProfile(nil)
		s.rigMu.Unlock()

		s.audioMu.Lock()
		s.stopAllAudioSessions()
		s.captureIdx = -1
		s.playbackIdx = -1
		s.sampleRate = 48000
		s.audioMu.Unlock()

		s.cloudlog.setRadioName("")
		s.broadcastCaps()
		return
	}

	// Check if rig reconnect is needed
	s.rigMu.RLock()
	oldModel := s.currentModel
	oldPort := s.currentPort
	oldBaud := s.currentBaudRate
	oldStop := s.currentStopBits
	s.rigMu.RUnlock()

	needReconnect := uint32(p.Data.RigModel) != oldModel || p.Data.SerialPort != oldPort || p.Data.BaudRate != oldBaud || p.Data.StopBits != oldStop

	if needReconnect {
		if err := s.reconnectRig(uint32(p.Data.RigModel), p.Data.SerialPort, p.Data.BaudRate, p.Data.StopBits); err != nil {
			log.Printf("[Profile] Rig reconnect failed: %v", err)
		}
	}

	s.cloudlog.setRadioName(rigModelName(uint32(p.Data.RigModel)))

	s.rigMu.Lock()
	s.applyProfile(p)
	s.rigMu.Unlock()

	// Update audio config
	s.audioMu.Lock()
	audioChanged := s.captureIdx != p.Data.CaptureDevice || s.playbackIdx != p.Data.PlaybackDevice || s.sampleRate != uint32(p.Data.SampleRate)
	if audioChanged {
		s.stopAllAudioSessions()
	}
	s.captureIdx = p.Data.CaptureDevice
	s.playbackIdx = p.Data.PlaybackDevice
	if p.Data.SampleRate > 0 {
		s.sampleRate = uint32(p.Data.SampleRate)
	}
	s.audioMu.Unlock()

	s.broadcastCaps()
}

// reconnectRig closes the current rig and opens a new one with the given model/port.
func (s *server) reconnectRig(model uint32, port string, baudRate, stopBits int) error {
	s.rigMu.Lock()
	defer s.rigMu.Unlock()

	if s.rig != nil {
		s.rig.Close()
		s.rig = nil
	}
	s.funcs = nil
	s.levels = nil
	s.allFuncCaps = nil
	s.allLevelCaps = nil
	s.currentModel = model
	s.currentPort = port
	s.currentBaudRate = baudRate
	s.currentStopBits = stopBits

	var rig *hamlib.Rig
	var err error
	if port != "" {
		rig, err = hamlib.OpenWithPort(model, port, baudRate, stopBits)
	} else {
		rig, err = hamlib.Open(model)
	}
	if err != nil {
		log.Printf("[Profile] Failed to open rig model=%d port=%q: %v", model, port, err)
		return err
	}

	s.rig = rig
	s.allFuncCaps, s.allLevelCaps = capsFromRig(rig)
	// Re-apply current profile against new caps
	if s.activeProfileID > 0 && s.rigProfileStore != nil {
		if p, _ := s.rigProfileStore.Get(s.activeProfileID); p != nil {
			s.applyProfile(p)
		} else {
			s.applyProfile(nil)
		}
	} else {
		s.applyProfile(nil)
	}
	log.Printf("[Profile] Rig connected: model=%d port=%q info=%q", model, port, rig.GetInfo())
	return nil
}

func rigModelName(model uint32) string {
	for _, r := range hamlib.ListRigs() {
		if uint32(r.Model) == model {
			return r.ModelName
		}
	}
	return ""
}

func (s *server) handleSendCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Command string `json:"command"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Command == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid or empty command"})
		return
	}

	s.rigMu.RLock()
	rig := s.rig
	s.rigMu.RUnlock()

	if rig == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "rig not connected"})
		return
	}

	reply, err := rig.SendRaw([]byte(body.Command))
	if err != nil {
		log.Printf("[SendCommand] error: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"reply": string(reply)})
}
