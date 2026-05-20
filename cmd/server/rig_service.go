package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"

	"go-rig-control/pkg/eventbus"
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

// alwaysReadLevels are meter levels polled regardless of active profile.
var alwaysReadLevels = map[string]bool{
	"STRENGTH": true,
	"SWR":      true,
	"ALC":      true,
}

// RigService owns all rig state: the hamlib.Rig pointer, capabilities,
// profile filtering, and the reconnect logic.
type RigService struct {
	bus *eventbus.Bus

	mu   sync.RWMutex
	rig  *hamlib.Rig

	allFuncCaps  []FuncEntry
	allLevelCaps []LevelEntry
	funcs        []FuncEntry  // active subset (filtered by profile)
	levels       []LevelEntry

	activeProfileID int64
	rigProfileStore *rigprofile.Store

	currentModel    uint32
	currentPort     string
	currentBaudRate int
	currentStopBits int
}

// NewRigService creates the service. Does NOT open a rig — call LoadProfile() or LoadFallback() after.
func NewRigService(bus *eventbus.Bus, store *rigprofile.Store) *RigService {
	return &RigService{
		bus:             bus,
		rigProfileStore: store,
	}
}

// WithRig executes fn under a read lock. Returns error if rig is nil.
// Used by PollService for polling and HubService for commands.
func (rs *RigService) WithRig(fn func(rig *hamlib.Rig, vfo uint32) error) error {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if rs.rig == nil {
		return fmt.Errorf("rig not connected")
	}
	return fn(rs.rig, hamlib.VFOCurrent)
}

// WithRigReturning is like WithRig but returns a string. Used by RigctldService.
func (rs *RigService) WithRigReturning(fn func(rig *hamlib.Rig, vfo uint32) string) string {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if rs.rig == nil {
		return "RPRT -8\n" // RIG_EPROTO
	}
	return fn(rs.rig, hamlib.VFOCurrent)
}

// WithRigAndCaps provides rig access plus the current filtered caps under one read lock.
// Used by PollService which needs both the rig and the filtered levels/funcs.
// fn is not called if rig is nil.
func (rs *RigService) WithRigAndCaps(fn func(rig *hamlib.Rig, vfo uint32, levels []LevelEntry, funcs []FuncEntry)) {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if rs.rig == nil {
		return
	}
	fn(rs.rig, hamlib.VFOCurrent, rs.levels, rs.funcs)
}

// IsConnected returns true if a rig is currently open.
func (rs *RigService) IsConnected() bool {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return rs.rig != nil
}

// GetInfo returns the rig info string, or "No rig" if disconnected.
func (rs *RigService) GetInfo() string {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if rs.rig == nil {
		return "No rig"
	}
	return rs.rig.GetInfo()
}

// Rig returns the raw rig pointer and whether it's nil. Caller must hold no locks.
// Used for dump_state which needs multiple method calls.
func (rs *RigService) RigLocked() (*hamlib.Rig, func()) {
	rs.mu.RLock()
	return rs.rig, rs.mu.RUnlock
}

// CapsSnapshot returns the current capabilities for sending to a client.
func (rs *RigService) CapsSnapshot() map[string]interface{} {
	rs.mu.RLock()
	allFuncs := rs.allFuncCaps
	allLevels := rs.allLevelCaps
	funcs := rs.funcs
	levels := rs.levels
	activeProfile := rs.activeProfileID
	rs.mu.RUnlock()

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

	return map[string]interface{}{
		"type":          "caps",
		"allFuncs":      allFuncs,
		"allLevels":     allLevels,
		"funcs":         funcs,
		"levels":        levels,
		"activeProfile": activeProfile,
	}
}

// HandleCommand processes a single rig command from a client.
func (rs *RigService) HandleCommand(msg inMsg) error {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if rs.rig == nil {
		return fmt.Errorf("rig not connected")
	}
	vfo := uint32(hamlib.VFOCurrent)

	switch msg.Type {
	case "setFreq":
		return rs.rig.SetFreq(vfo, msg.Value)

	case "setMode":
		mode := hamlib.ParseMode(strings.ToUpper(msg.Mode))
		if mode == hamlib.ModeNone {
			return fmt.Errorf("unknown mode: %s", msg.Mode)
		}
		pb := msg.Passband
		if pb < 0 {
			pb = hamlib.PassbandNoChange
		}
		return rs.rig.SetMode(vfo, mode, pb)

	case "setVFO":
		v := hamlib.ParseVFO(strings.ToUpper(msg.VFO))
		return rs.rig.SetVFO(v)

	case "setPTT":
		ptt := hamlib.PTTOff
		if msg.Value != 0 {
			ptt = hamlib.PTTOn
		}
		return rs.rig.SetPTT(vfo, ptt)

	case "setFunc":
		fn := hamlib.ParseFunc(strings.ToUpper(msg.Func))
		if fn == hamlib.FuncNone {
			return fmt.Errorf("unknown function: %s", msg.Func)
		}
		return rs.rig.SetFunc(vfo, fn, msg.Value != 0)

	case "setLevel":
		lv := hamlib.ParseLevel(strings.ToUpper(msg.Level))
		if lv == hamlib.LevelNone {
			return fmt.Errorf("unknown level: %s", msg.Level)
		}
		if hamlib.LevelIsFloat(lv) {
			return rs.rig.SetLevelFloat(vfo, lv, float32(msg.Value))
		}
		return rs.rig.SetLevelInt(vfo, lv, int(msg.Value))

	default:
		return fmt.Errorf("unknown command: %s", msg.Type)
	}
}

// HandleSendCommand handles the POST /api/rig/send-command HTTP endpoint.
func (rs *RigService) HandleSendCommand(w http.ResponseWriter, r *http.Request) {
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

	rs.mu.RLock()
	rig := rs.rig
	rs.mu.RUnlock()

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
// Caller must hold mu write lock or be in single-threaded init.
func (rs *RigService) applyProfile(p *rigprofile.Profile) {
	if p == nil {
		rs.funcs = rs.allFuncCaps
		rs.levels = rs.allLevelCaps
		rs.activeProfileID = 0
		return
	}

	rs.activeProfileID = p.ID

	funcSet := make(map[string]bool, len(p.Data.Funcs))
	for _, name := range p.Data.Funcs {
		funcSet[name] = true
	}
	rs.funcs = nil
	for _, f := range rs.allFuncCaps {
		if funcSet[f.Name] {
			rs.funcs = append(rs.funcs, f)
		}
	}

	levelSet := make(map[string]bool, len(p.Data.Levels))
	for _, name := range p.Data.Levels {
		levelSet[name] = true
	}
	rs.levels = nil
	for _, l := range rs.allLevelCaps {
		if levelSet[l.Name] || alwaysReadLevels[l.Name] {
			rs.levels = append(rs.levels, l)
		}
	}
}

// publishCaps publishes a CapsChanged event with current state. Caller should not hold mu.
func (rs *RigService) publishCaps() {
	snap := rs.CapsSnapshot()
	eventbus.Publish(rs.bus, eventbus.CapsChanged{
		AllFuncs:      snap["allFuncs"],
		AllLevels:     snap["allLevels"],
		Funcs:         snap["funcs"],
		Levels:        snap["levels"],
		ActiveProfile: snap["activeProfile"].(int64),
	})
}

// ApplyFullProfile applies a profile's rig, audio, and func/level settings.
// It reconnects the rig only if model or port changed. nil = disconnect.
// Publishes ProfileChanged and CapsChanged events.
func (rs *RigService) ApplyFullProfile(p *rigprofile.Profile) {
	if p == nil {
		rs.mu.Lock()
		if rs.rig != nil {
			rs.rig.Close()
			rs.rig = nil
		}
		rs.allFuncCaps = nil
		rs.allLevelCaps = nil
		rs.applyProfile(nil)
		rs.mu.Unlock()

		eventbus.Publish(rs.bus, eventbus.ProfileChanged{
			Disconnected: true,
		})
		rs.publishCaps()
		return
	}

	// Check if rig reconnect is needed
	rs.mu.RLock()
	oldModel := rs.currentModel
	oldPort := rs.currentPort
	oldBaud := rs.currentBaudRate
	oldStop := rs.currentStopBits
	rs.mu.RUnlock()

	needReconnect := uint32(p.Data.RigModel) != oldModel || p.Data.SerialPort != oldPort || p.Data.BaudRate != oldBaud || p.Data.StopBits != oldStop

	if needReconnect {
		if err := rs.reconnectRig(uint32(p.Data.RigModel), p.Data.SerialPort, p.Data.BaudRate, p.Data.StopBits); err != nil {
			log.Printf("[Profile] Rig reconnect failed: %v", err)
		}
	}

	rs.mu.Lock()
	rs.applyProfile(p)
	rs.mu.Unlock()

	sampleRate := uint32(p.Data.SampleRate)
	if sampleRate == 0 {
		sampleRate = 48000
	}

	eventbus.Publish(rs.bus, eventbus.ProfileChanged{
		ProfileID:    p.ID,
		RigModel:     uint32(p.Data.RigModel),
		RigModelName: rigModelName(uint32(p.Data.RigModel)),
		CaptureIdx:   p.Data.CaptureDevice,
		PlaybackIdx:  p.Data.PlaybackDevice,
		SampleRate:   sampleRate,
		Disconnected: false,
	})
	rs.publishCaps()
}

// reconnectRig closes the current rig and opens a new one with the given model/port.
func (rs *RigService) reconnectRig(model uint32, port string, baudRate, stopBits int) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	if rs.rig != nil {
		rs.rig.Close()
		rs.rig = nil
	}
	rs.funcs = nil
	rs.levels = nil
	rs.allFuncCaps = nil
	rs.allLevelCaps = nil
	rs.currentModel = model
	rs.currentPort = port
	rs.currentBaudRate = baudRate
	rs.currentStopBits = stopBits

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

	rs.rig = rig
	rs.allFuncCaps, rs.allLevelCaps = capsFromRig(rig)
	// Re-apply current profile against new caps
	if rs.activeProfileID > 0 && rs.rigProfileStore != nil {
		if p, _ := rs.rigProfileStore.Get(rs.activeProfileID); p != nil {
			rs.applyProfile(p)
		} else {
			rs.applyProfile(nil)
		}
	} else {
		rs.applyProfile(nil)
	}
	log.Printf("[Profile] Rig connected: model=%d port=%q info=%q", model, port, rig.GetInfo())
	return nil
}

// openRig attempts to open the rig and updates caps. Caller must hold mu.
func (rs *RigService) openRig(model uint32, port string, baudRate, stopBits int) {
	rs.currentModel = model
	rs.currentPort = port
	rs.currentBaudRate = baudRate
	rs.currentStopBits = stopBits

	var rig *hamlib.Rig
	var err error
	if port != "" {
		rig, err = hamlib.OpenWithPort(model, port, baudRate, stopBits)
	} else {
		rig, err = hamlib.Open(model)
	}
	if err != nil {
		log.Printf("WARNING: Failed to open rig: %v — starting without rig", err)
	} else {
		rs.rig = rig
		log.Printf("Rig opened: model=%d port=%q info=%q", model, port, rig.GetInfo())
	}
	rs.allFuncCaps, rs.allLevelCaps = capsFromRig(rs.rig)
}

// LoadProfile opens a rig from a profile (used during init).
// Does NOT publish events — the init phase is single-threaded.
func (rs *RigService) LoadProfile(p *rigprofile.Profile) {
	log.Printf("[Profile] Loading active profile: id=%d name=%q model=%d port=%q baud=%d stop=%d",
		p.ID, p.Name, p.Data.RigModel, p.Data.SerialPort,
		p.Data.BaudRate, p.Data.StopBits)

	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.openRig(uint32(p.Data.RigModel), p.Data.SerialPort, p.Data.BaudRate, p.Data.StopBits)
	rs.applyProfile(p)
}

// LoadFallback opens a rig from CLI flags (used during init when no profile exists).
// Does NOT publish events — the init phase is single-threaded.
func (rs *RigService) LoadFallback(model uint32, port string, baudRate, stopBits int) {
	log.Printf("[CLI] Using fallback flags: model=%d port=%q", model, port)

	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.openRig(model, port, baudRate, stopBits)
	rs.applyProfile(nil)
}

// Close closes the rig connection if open.
func (rs *RigService) Close() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig != nil {
		rs.rig.Close()
		rs.rig = nil
	}
}

// rigModelName returns the human-readable name for a rig model ID.
func rigModelName(model uint32) string {
	for _, r := range hamlib.ListRigs() {
		if uint32(r.Model) == model {
			return r.ModelName
		}
	}
	return ""
}
