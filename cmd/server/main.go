// WebSocket-based rig control server.
//
// Periodically polls the rig state via Cgo/Hamlib and pushes updates
// to all connected WebSocket clients. Accepts control commands from clients.
//
// Usage:
//
//	go run ./cmd/server
//	go run ./cmd/server -listen :8080
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"

	"go-rig-control/pkg/audio"
	"go-rig-control/pkg/eqstore"
	"go-rig-control/pkg/hamlib"
	"go-rig-control/pkg/rigprofile"
)

// ---------------------------------------------------------------------------
// Configuration: which functions & levels to poll / expose to the frontend.
// ---------------------------------------------------------------------------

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

	funcSet := make(map[string]bool, len(p.Funcs))
	for _, name := range p.Funcs {
		funcSet[name] = true
	}
	s.funcs = nil
	for _, f := range s.allFuncCaps {
		if funcSet[f.Name] {
			s.funcs = append(s.funcs, f)
		}
	}

	levelSet := make(map[string]bool, len(p.Levels))
	for _, name := range p.Levels {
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

		s.broadcastCaps()
		return
	}

	// Check if rig reconnect is needed
	s.rigMu.RLock()
	oldModel := s.currentModel
	oldPort := s.currentPort
	s.rigMu.RUnlock()

	needReconnect := uint32(p.RigModel) != oldModel || p.SerialPort != oldPort

	if needReconnect {
		if err := s.reconnectRig(uint32(p.RigModel), p.SerialPort); err != nil {
			log.Printf("[Profile] Rig reconnect failed: %v", err)
		}
	}

	s.rigMu.Lock()
	s.applyProfile(p)
	s.rigMu.Unlock()

	// Update audio config
	s.audioMu.Lock()
	audioChanged := s.captureIdx != p.CaptureDevice || s.playbackIdx != p.PlaybackDevice || s.sampleRate != uint32(p.SampleRate)
	if audioChanged {
		s.stopAllAudioSessions()
	}
	s.captureIdx = p.CaptureDevice
	s.playbackIdx = p.PlaybackDevice
	if p.SampleRate > 0 {
		s.sampleRate = uint32(p.SampleRate)
	}
	s.audioMu.Unlock()

	s.broadcastCaps()
}

// ---------------------------------------------------------------------------
// WebSocket hub: manages connected clients
// ---------------------------------------------------------------------------

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

type client struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (c *client) send(msg interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteJSON(msg)
}

type hub struct {
	mu      sync.Mutex
	clients map[*client]struct{}
}

func newHub() *hub {
	return &hub{clients: make(map[*client]struct{})}
}

func (h *hub) add(c *client) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

func (h *hub) remove(c *client) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *hub) broadcast(msg interface{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if err := c.send(msg); err != nil {
			c.conn.Close()
			delete(h.clients, c)
		}
	}
}

// ---------------------------------------------------------------------------
// JSON message types (frontend <-> backend)
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// Server
// ---------------------------------------------------------------------------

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

	currentModel uint32 // track for reconnect optimization
	currentPort  string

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
}

// pollQuick reads fast-changing state (freq, PTT, S-meter, TX meters)
// and broadcasts to all clients. Called at the fast interval (~1s).
func (s *server) pollQuick() {
	if !s.pollMu.TryLock() {
		return
	}
	defer s.pollMu.Unlock()

	s.rigMu.RLock()
	defer s.rigMu.RUnlock()
	if s.rig == nil {
		return
	}
	var items []interface{}
	vfo := uint32(hamlib.VFOCurrent)

	// Frequency
	if freq, err := s.rig.GetFreq(vfo); err == nil {
		items = append(items, map[string]interface{}{
			"param": "frequency",
			"value": freq,
		})
	}

	// PTT
	if ptt, err := s.rig.GetPTT(vfo); err == nil {
		tx := ptt != hamlib.PTTOff
		s.pttOn.Store(tx)
		items = append(items, map[string]interface{}{
			"param": "ptt",
			"value": ptt,
		})
	}

	// S-meter and TX meters (dynamic from caps)
	tx := s.pttOn.Load()
	for _, l := range s.levels {
		if !l.ReadOnly {
			continue
		}
		if l.Name != "STRENGTH" && !tx {
			continue
		}
		if l.IsFloat {
			if val, err := s.rig.GetLevelFloat(vfo, l.Setting); err == nil {
				items = append(items, map[string]interface{}{
					"param": "level",
					"name":  l.Name,
					"value": val,
				})
			}
		} else {
			if val, err := s.rig.GetLevelInt(vfo, l.Setting); err == nil {
				items = append(items, map[string]interface{}{
					"param": "level",
					"name":  l.Name,
					"value": val,
				})
			}
		}
	}

	if len(items) > 0 {
		s.hub.broadcast(outMsg{Type: "update", Data: items})
	}
}

// pollFull reads all rig state (mode, VFO, functions, controllable levels)
// and broadcasts to all clients. Called at the slow interval (~5s).
func (s *server) pollFull() {
	if !s.pollMu.TryLock() {
		return
	}
	defer s.pollMu.Unlock()

	s.rigMu.RLock()
	defer s.rigMu.RUnlock()
	if s.rig == nil {
		return
	}
	var items []interface{}
	vfo := uint32(hamlib.VFOCurrent)

	// Frequency (include in full poll too so first connect gets everything)
	if freq, err := s.rig.GetFreq(vfo); err == nil {
		items = append(items, map[string]interface{}{
			"param": "frequency",
			"value": freq,
		})
	}

	// Mode
	if mode, _, err := s.rig.GetMode(vfo); err == nil {
		items = append(items, map[string]interface{}{
			"param": "mode",
			"mode":  hamlib.ModeName(mode),
		})
	}

	// VFO
	if v, err := s.rig.GetVFO(); err == nil {
		items = append(items, map[string]interface{}{
			"param": "vfo",
			"vfo":   hamlib.VFOName(v),
		})
	}

	// PTT
	if ptt, err := s.rig.GetPTT(vfo); err == nil {
		s.pttOn.Store(ptt != hamlib.PTTOff)
		items = append(items, map[string]interface{}{
			"param": "ptt",
			"value": ptt,
		})
	}

	// Functions
	for _, f := range s.funcs {
		if on, err := s.rig.GetFunc(vfo, f.Setting); err == nil {
			v := 0
			if on {
				v = 1
			}
			items = append(items, map[string]interface{}{
				"param": "function",
				"name":  f.Name,
				"value": v,
			})
		}
	}

	// Controllable levels (skip meters — they are polled in pollQuick)
	for _, l := range s.levels {
		if l.ReadOnly {
			continue
		}
		if l.IsFloat {
			if val, err := s.rig.GetLevelFloat(vfo, l.Setting); err == nil {
				items = append(items, map[string]interface{}{
					"param": "level",
					"name":  l.Name,
					"value": val,
				})
			}
		} else {
			if val, err := s.rig.GetLevelInt(vfo, l.Setting); err == nil {
				items = append(items, map[string]interface{}{
					"param": "level",
					"name":  l.Name,
					"value": val,
				})
			}
		}
	}

	if len(items) > 0 {
		s.hub.broadcast(outMsg{Type: "update", Data: items})
	}
}

// handleCommand processes a single command from a client.
// No application-level lock — Hamlib serialises CAT I/O internally.
func (s *server) handleCommand(msg inMsg) error {
	s.rigMu.RLock()
	defer s.rigMu.RUnlock()
	if s.rig == nil {
		return fmt.Errorf("rig not connected")
	}
	vfo := uint32(hamlib.VFOCurrent)

	switch msg.Type {
	case "setFreq":
		return s.rig.SetFreq(vfo, msg.Value)

	case "setMode":
		mode := hamlib.ParseMode(strings.ToUpper(msg.Mode))
		if mode == hamlib.ModeNone {
			return fmt.Errorf("unknown mode: %s", msg.Mode)
		}
		pb := msg.Passband
		if pb < 0 {
			pb = hamlib.PassbandNoChange
		}
		return s.rig.SetMode(vfo, mode, pb)

	case "setVFO":
		v := hamlib.ParseVFO(strings.ToUpper(msg.VFO))
		return s.rig.SetVFO(v)

	case "setPTT":
		ptt := hamlib.PTTOff
		if msg.Value != 0 {
			ptt = hamlib.PTTOn
		}
		return s.rig.SetPTT(vfo, ptt)

	case "setFunc":
		fn := hamlib.ParseFunc(strings.ToUpper(msg.Func))
		if fn == hamlib.FuncNone {
			return fmt.Errorf("unknown function: %s", msg.Func)
		}
		return s.rig.SetFunc(vfo, fn, msg.Value != 0)

	case "setLevel":
		lv := hamlib.ParseLevel(strings.ToUpper(msg.Level))
		if lv == hamlib.LevelNone {
			return fmt.Errorf("unknown level: %s", msg.Level)
		}
		if hamlib.LevelIsFloat(lv) {
			return s.rig.SetLevelFloat(vfo, lv, float32(msg.Value))
		}
		return s.rig.SetLevelInt(vfo, lv, int(msg.Value))

	default:
		return fmt.Errorf("unknown command: %s", msg.Type)
	}
}

// sendCaps sends the current rig capabilities to a single client.
func (s *server) sendCaps(c *client) {
	s.rigMu.RLock()
	allFuncs := s.allFuncCaps
	allLevels := s.allLevelCaps
	funcs := s.funcs
	levels := s.levels
	activeProfile := s.activeProfileID
	s.rigMu.RUnlock()
	if allFuncs == nil {
		allFuncs = []FuncEntry{}
	}
	if allLevels == nil {
		allLevels = []LevelEntry{}
	}
	if funcs == nil {
		funcs = []FuncEntry{}
	}
	if levels == nil {
		levels = []LevelEntry{}
	}
	c.send(map[string]interface{}{
		"type":          "caps",
		"allFuncs":      allFuncs,
		"allLevels":     allLevels,
		"funcs":         funcs,
		"levels":        levels,
		"activeProfile": activeProfile,
	})
}

// broadcastCaps sends the current rig capabilities to all connected clients.
func (s *server) broadcastCaps() {
	s.rigMu.RLock()
	allFuncs := s.allFuncCaps
	allLevels := s.allLevelCaps
	funcs := s.funcs
	levels := s.levels
	activeProfile := s.activeProfileID
	s.rigMu.RUnlock()
	if allFuncs == nil {
		allFuncs = []FuncEntry{}
	}
	if allLevels == nil {
		allLevels = []LevelEntry{}
	}
	if funcs == nil {
		funcs = []FuncEntry{}
	}
	if levels == nil {
		levels = []LevelEntry{}
	}
	s.hub.broadcast(map[string]interface{}{
		"type":          "caps",
		"allFuncs":      allFuncs,
		"allLevels":     allLevels,
		"funcs":         funcs,
		"levels":        levels,
		"activeProfile": activeProfile,
	})
}

// handleWS handles a WebSocket connection.
func (s *server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade: %v", err)
		return
	}
	c := &client{conn: conn}
	s.hub.add(c)
	defer func() {
		s.hub.remove(c)
		conn.Close()
	}()

	log.Printf("client connected: %s", r.RemoteAddr)

	// Send capabilities and full state on connect
	s.sendCaps(c)
	s.pollFull()

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				log.Printf("ws read: %v", err)
			}
			return
		}

		var msg inMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			c.send(outMsg{Type: "error", Msg: "invalid JSON"})
			continue
		}

		if err := s.handleCommand(msg); err != nil {
			c.send(outMsg{Type: "error", Msg: err.Error()})
		}
		// After a command, push quick state so the UI feels responsive
		s.pollQuick()
	}
}

// ---------------------------------------------------------------------------
// Audio session management
// ---------------------------------------------------------------------------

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

// reconnectRig closes the current rig and opens a new one with the given model/port.
func (s *server) reconnectRig(model uint32, port string) error {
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

	var rig *hamlib.Rig
	var err error
	if port != "" {
		rig, err = hamlib.OpenWithPort(model, port)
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

func (s *server) handleDevicesRigs(w http.ResponseWriter, r *http.Request) {
	rigs := hamlib.ListRigs()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rigs)
}

func (s *server) handleDevicesAudio(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "true"
	capture, playback, err := audio.ListDevicesJSON(refresh)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if capture == nil {
		capture = []audio.AudioDeviceInfo{}
	}
	if playback == nil {
		playback = []audio.AudioDeviceInfo{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"capture":  capture,
		"playback": playback,
	})
}

func (s *server) handleDevicesSerial(w http.ResponseWriter, r *http.Request) {
	patterns := []string{"/dev/ttyUSB*", "/dev/ttyACM*", "/dev/ttyS*", "/dev/ttyAMA*"}
	var ports []string
	for _, p := range patterns {
		matches, _ := filepath.Glob(p)
		ports = append(ports, matches...)
	}
	if ports == nil {
		ports = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ports)
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func main() {
	listen := flag.String("listen", ":8080", "HTTP listen address")
	quickMs := flag.Int("quick-poll", 1000, "Fast polling interval in ms (freq, PTT, S-meter)")
	slowMs := flag.Int("slow-poll", 5000, "Slow polling interval in ms (mode, VFO, funcs, levels)")
	debug := flag.Int("debug", hamlib.DebugNone, "Hamlib debug level (0-5)")
	staticDir := flag.String("static", "../client/dist/neko-control/browser", "Path to static web files")
	listDevices := flag.Bool("list-devices", false, "List available audio devices and exit")
	stunURL := flag.String("stun", "stun:stun.cloudflare.com:3478", "STUN server URL")
	turnURL := flag.String("turn-url", "", "TURN server URL (e.g. turn:example.com:3478)")
	turnUser := flag.String("turn-user", "", "TURN server username")
	turnPass := flag.String("turn-pass", "", "TURN server password")
	dbPath := flag.String("db", "neko.db", "Path to SQLite database")

	// Fallback flags: used when no active profile exists
	model := flag.Uint("model", 0, "Hamlib rig model ID (fallback when no profile)")
	port := flag.String("port", "", "Serial port (fallback when no profile)")
	captureIdx := flag.Int("capture", -1, "Capture device index (fallback when no profile)")
	playbackIdx := flag.Int("playback", -1, "Playback device index (fallback when no profile)")

	flag.Parse()

	// List audio devices mode
	if *listDevices {
		if err := audio.ListDevices(); err != nil {
			log.Fatal(err)
		}
		os.Exit(0)
	}

	hamlib.SetDebugLevel(*debug)

	// Build ICE servers
	var iceServers []webrtc.ICEServer
	if *stunURL != "" {
		iceServers = append(iceServers, webrtc.ICEServer{
			URLs: []string{*stunURL},
		})
	}
	if *turnURL != "" {
		iceServers = append(iceServers, webrtc.ICEServer{
			URLs:           []string{*turnURL},
			Username:       *turnUser,
			Credential:     *turnPass,
			CredentialType: webrtc.ICECredentialTypePassword,
		})
	}
	for _, s := range iceServers {
		log.Printf("ICE server: %v", s.URLs)
	}

	// Open rig profile store
	rigProfileStore, err := rigprofile.Open(*dbPath)
	if err != nil {
		log.Fatalf("Failed to open rig profile database: %v", err)
	}
	defer rigProfileStore.Close()

	srv := &server{
		hub:             newHub(),
		rigProfileStore: rigProfileStore,
		captureIdx:      -1,
		playbackIdx:     -1,
		sampleRate:      48000,
		iceServers:      iceServers,
	}

	// Load active profile and connect rig (if any)
	if activeProfile, err := rigProfileStore.GetActive(); err == nil && activeProfile != nil {
		log.Printf("[Profile] Loading active profile: id=%d name=%q model=%d port=%q",
			activeProfile.ID, activeProfile.Name, activeProfile.RigModel, activeProfile.SerialPort)
		srv.captureIdx = activeProfile.CaptureDevice
		srv.playbackIdx = activeProfile.PlaybackDevice
		if activeProfile.SampleRate > 0 {
			srv.sampleRate = uint32(activeProfile.SampleRate)
		}

		srv.currentModel = uint32(activeProfile.RigModel)
		srv.currentPort = activeProfile.SerialPort

		var rig *hamlib.Rig
		if activeProfile.SerialPort != "" {
			rig, err = hamlib.OpenWithPort(uint32(activeProfile.RigModel), activeProfile.SerialPort)
		} else {
			rig, err = hamlib.Open(uint32(activeProfile.RigModel))
		}
		if err != nil {
			log.Printf("WARNING: Failed to open rig: %v — starting without rig", err)
		} else {
			srv.rig = rig
			defer rig.Close()
			log.Printf("Rig opened: model=%d port=%q info=%q", activeProfile.RigModel, activeProfile.SerialPort, rig.GetInfo())
		}
		srv.allFuncCaps, srv.allLevelCaps = capsFromRig(srv.rig)
		srv.applyProfile(activeProfile)
	} else if *model > 0 {
		// CLI fallback: no active profile but -model was specified
		log.Printf("[CLI] Using fallback flags: model=%d port=%q capture=%d playback=%d", *model, *port, *captureIdx, *playbackIdx)
		srv.captureIdx = *captureIdx
		srv.playbackIdx = *playbackIdx
		srv.currentModel = uint32(*model)
		srv.currentPort = *port

		var rig *hamlib.Rig
		if *port != "" {
			rig, err = hamlib.OpenWithPort(uint32(*model), *port)
		} else {
			rig, err = hamlib.Open(uint32(*model))
		}
		if err != nil {
			log.Printf("WARNING: Failed to open rig: %v — starting without rig", err)
		} else {
			srv.rig = rig
			defer rig.Close()
			log.Printf("Rig opened: model=%d port=%q info=%q", *model, *port, rig.GetInfo())
		}
		srv.allFuncCaps, srv.allLevelCaps = capsFromRig(srv.rig)
		srv.applyProfile(nil)
	} else {
		log.Println("[Profile] No active profile — starting disconnected")
	}
	log.Printf("Audio config: capture=%d, playback=%d, sampleRate=%d", srv.captureIdx, srv.playbackIdx, srv.sampleRate)

	// Fast polling: freq, PTT, S-meter, TX meters
	go func() {
		ticker := time.NewTicker(time.Duration(*quickMs) * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			srv.pollQuick()
		}
	}()

	// Slow polling: mode, VFO, functions, controllable levels
	go func() {
		ticker := time.NewTicker(time.Duration(*slowMs) * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			srv.pollFull()
		}
	}()

	// HTTP routes — rig control
	http.HandleFunc("/rig", srv.handleWS)

	// HTTP routes — audio passthrough
	http.HandleFunc("/audio/config", srv.handleAudioConfig)
	http.HandleFunc("/audio/offer", srv.handleAudioOffer)
	http.HandleFunc("/audio/disconnect", srv.handleAudioDisconnect)
	http.HandleFunc("/audio/ws", srv.handleAudioWS)

	// HTTP routes — mic EQ profiles
	eqStore, err := eqstore.Open(*dbPath)
	if err != nil {
		log.Fatalf("Failed to open EQ database: %v", err)
	}
	defer eqStore.Close()
	eqStore.RegisterRoutes(http.DefaultServeMux)

	// HTTP routes — rig profiles
	rigProfileStore.RegisterRoutes(http.DefaultServeMux, func(p *rigprofile.Profile) {
		srv.applyFullProfile(p)
	})

	// HTTP routes — device enumeration
	http.HandleFunc("/api/devices/rigs", srv.handleDevicesRigs)
	http.HandleFunc("/api/devices/audio", srv.handleDevicesAudio)
	http.HandleFunc("/api/devices/serial", srv.handleDevicesSerial)

	log.Printf("Database: %s", *dbPath)

	// Static files
	http.Handle("/", http.FileServer(http.Dir(*staticDir)))

	// Graceful shutdown
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Println("Shutting down...")
		srv.audioMu.Lock()
		srv.stopAllAudioSessions()
		srv.audioMu.Unlock()
		os.Exit(0)
	}()

	log.Printf("Listening on %s (quick %dms, slow %dms, static from %s)", *listen, *quickMs, *slowMs, *staticDir)
	log.Fatal(http.ListenAndServe(*listen, nil))
}
