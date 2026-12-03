package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"go-rig-control/pkg/eventbus"
	"go-rig-control/pkg/hamlib"
	"go-rig-control/pkg/rigprofile"
)

// ErrRigNotConnected is returned when a rig operation is attempted without an open rig.
var ErrRigNotConnected = errors.New("rig not connected")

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
	Seq      uint64  `json:"seq,omitempty"`
}

// alwaysReadLevels are meter levels polled regardless of active profile.
var alwaysReadLevels = map[string]bool{
	"STRENGTH": true,
	"SWR":      true,
	"ALC":      true,
}

// RigService owns all rig state: the hamlib.Rig pointer, capabilities,
// profile filtering, and the reconnect logic.
//
// Lock ordering: always acquire mu before capsMu if both are needed.
// mu serializes all Hamlib Cgo calls (Hamlib rig handles are not thread-safe).
// capsMu protects metadata snapshots so UI/rigctld status queries don't block on serial I/O.
type RigService struct {
	bus *eventbus.Bus

	mu  sync.Mutex
	rig *hamlib.Rig

	capsMu          sync.RWMutex
	connected       bool
	rigInfo         string
	allFuncCaps     []FuncEntry
	allLevelCaps    []LevelEntry
	funcs           []FuncEntry // active subset (filtered by profile)
	levels          []LevelEntry
	activeProfileID int64

	rigProfileStore *rigprofile.Store

	currentModel    uint32
	currentPort     string
	currentBaudRate int
	currentStopBits int

	// pendingCmds tracks queued or in-flight interactive commands so
	// background polling yields the serial lock immediately.
	pendingCmds atomic.Int32
	// writeSeq increments whenever a write/config change happens on the rig.
	// Pollers compare writeSeq before and after a poll cycle and drop stale snapshots.
	writeSeq atomic.Uint64
}

// NewRigService creates the service. Does NOT open a rig — call LoadProfile() or LoadFallback() after.
func NewRigService(bus *eventbus.Bus, store *rigprofile.Store) *RigService {
	return &RigService{
		bus:             bus,
		rigProfileStore: store,
	}
}

// BeginCommand marks an interactive command as pending so background polls yield.
func (rs *RigService) BeginCommand() {
	rs.pendingCmds.Add(1)
}

// EndCommand marks a pending interactive command as completed.
func (rs *RigService) EndCommand() {
	rs.pendingCmds.Add(-1)
}

// HasPendingCommands returns true if any interactive command is waiting or running.
func (rs *RigService) HasPendingCommands() bool {
	return rs.pendingCmds.Load() > 0
}

// WriteSeq returns the current rig write generation counter.
func (rs *RigService) WriteSeq() uint64 {
	return rs.writeSeq.Load()
}

// BumpWriteSeq increments and returns the write generation counter.
func (rs *RigService) BumpWriteSeq() uint64 {
	return rs.writeSeq.Add(1)
}

// WithRig executes fn under the exclusive rig mutex. Returns ErrRigNotConnected if rig is nil.
// Used by PollService for polling and recording playback for PTT.
func (rs *RigService) WithRig(fn func(rig *hamlib.Rig, vfo uint32) error) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig == nil {
		return ErrRigNotConnected
	}
	return fn(rs.rig, hamlib.VFOCurrent)
}

// WithRigWrite executes a priority write operation under the exclusive rig mutex,
// signaling pollers to yield and invalidating any in-flight poll snapshots.
func (rs *RigService) WithRigWrite(fn func(rig *hamlib.Rig, vfo uint32) error) error {
	rs.BeginCommand()
	defer rs.EndCommand()
	rs.BumpWriteSeq()

	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig == nil {
		return ErrRigNotConnected
	}
	err := fn(rs.rig, hamlib.VFOCurrent)
	rs.BumpWriteSeq()
	return err
}

// WithRigReturning is like WithRig but returns a string. Used by RigctldService read commands.
func (rs *RigService) WithRigReturning(fn func(rig *hamlib.Rig, vfo uint32) string) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig == nil {
		return "RPRT -8\n" // RIG_EPROTO
	}
	return fn(rs.rig, hamlib.VFOCurrent)
}

// WithRigWriteReturning is like WithRigReturning for rigctld write commands.
// It prioritizes the command over polling and bumps writeSeq to invalidate stale poll snapshots.
func (rs *RigService) WithRigWriteReturning(fn func(rig *hamlib.Rig, vfo uint32) string) string {
	rs.BeginCommand()
	defer rs.EndCommand()
	rs.BumpWriteSeq()

	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig == nil {
		return "RPRT -8\n" // RIG_EPROTO
	}
	resp := fn(rs.rig, hamlib.VFOCurrent)
	rs.BumpWriteSeq()
	return resp
}

// CapsCopy returns copies of the active filtered levels and funcs without blocking on serial I/O.
func (rs *RigService) CapsCopy() ([]LevelEntry, []FuncEntry) {
	rs.capsMu.RLock()
	defer rs.capsMu.RUnlock()

	levels := make([]LevelEntry, len(rs.levels))
	copy(levels, rs.levels)
	funcs := make([]FuncEntry, len(rs.funcs))
	copy(funcs, rs.funcs)
	return levels, funcs
}

// IsConnected returns true if a rig is currently open.
func (rs *RigService) IsConnected() bool {
	rs.capsMu.RLock()
	defer rs.capsMu.RUnlock()
	return rs.connected
}

// GetInfo returns the cached rig info string, or "No rig" if disconnected.
func (rs *RigService) GetInfo() string {
	rs.capsMu.RLock()
	defer rs.capsMu.RUnlock()
	if !rs.connected {
		return "No rig"
	}
	return rs.rigInfo
}

// RigLocked acquires the exclusive rig mutex and returns the raw rig pointer with an unlock func.
// Used for dump_state which reads multiple capability fields.
func (rs *RigService) RigLocked() (*hamlib.Rig, func()) {
	rs.mu.Lock()
	return rs.rig, rs.mu.Unlock
}

// CapsSnapshot returns the current capabilities for sending to a client.
func (rs *RigService) CapsSnapshot() map[string]interface{} {
	rs.capsMu.RLock()
	allFuncs := append([]FuncEntry(nil), rs.allFuncCaps...)
	allLevels := append([]LevelEntry(nil), rs.allLevelCaps...)
	funcs := append([]FuncEntry(nil), rs.funcs...)
	levels := append([]LevelEntry(nil), rs.levels...)
	activeProfile := rs.activeProfileID
	rs.capsMu.RUnlock()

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
	return rs.WithRigWrite(func(rig *hamlib.Rig, vfo uint32) error {
		switch msg.Type {
		case "setFreq":
			return rig.SetFreq(vfo, msg.Value)

		case "setMode":
			mode := hamlib.ParseMode(strings.ToUpper(msg.Mode))
			if mode == hamlib.ModeNone {
				return fmt.Errorf("unknown mode: %s", msg.Mode)
			}
			pb := msg.Passband
			if pb < 0 {
				pb = hamlib.PassbandNoChange
			}
			return rig.SetMode(vfo, mode, pb)

		case "setVFO":
			v := hamlib.ParseVFO(strings.ToUpper(msg.VFO))
			return rig.SetVFO(v)

		case "setPTT":
			ptt := hamlib.PTTOff
			if msg.Value != 0 {
				ptt = hamlib.PTTOn
			}
			return rig.SetPTT(vfo, ptt)

		case "setFunc":
			fn := hamlib.ParseFunc(strings.ToUpper(msg.Func))
			if fn == hamlib.FuncNone {
				return fmt.Errorf("unknown function: %s", msg.Func)
			}
			return rig.SetFunc(vfo, fn, msg.Value != 0)

		case "setLevel":
			lv := hamlib.ParseLevel(strings.ToUpper(msg.Level))
			if lv == hamlib.LevelNone {
				return fmt.Errorf("unknown level: %s", msg.Level)
			}
			if hamlib.LevelIsFloat(lv) {
				return rig.SetLevelFloat(vfo, lv, float32(msg.Value))
			}
			return rig.SetLevelInt(vfo, lv, int(msg.Value))

		default:
			return fmt.Errorf("unknown command: %s", msg.Type)
		}
	})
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

	var reply []byte
	err := rs.WithRigWrite(func(rig *hamlib.Rig, _ uint32) error {
		var sendErr error
		reply, sendErr = rig.SendRaw([]byte(body.Command))
		return sendErr
	})
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		if errors.Is(err, ErrRigNotConnected) {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			log.Printf("[SendCommand] error: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
		}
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

// applyProfileLocked filters allCaps by the given profile.
// nil profile = use all caps (no filtering).
// Caller must hold capsMu write lock.
func (rs *RigService) applyProfileLocked(p *rigprofile.Profile) {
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

// publishCaps publishes a CapsChanged event with current state. Caller should not hold mu or capsMu.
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
// It reconnects the rig only if model, port, baud rate, or stop bits changed. nil = disconnect.
// Publishes ProfileChanged and CapsChanged events.
func (rs *RigService) ApplyFullProfile(p *rigprofile.Profile) {
	rs.BeginCommand()
	rs.BumpWriteSeq()

	if p == nil {
		rs.mu.Lock()
		if rs.rig != nil {
			rs.rig.Close()
			rs.rig = nil
		}
		rs.currentModel = 0
		rs.currentPort = ""
		rs.currentBaudRate = 0
		rs.currentStopBits = 0

		rs.capsMu.Lock()
		rs.connected = false
		rs.rigInfo = ""
		rs.allFuncCaps = nil
		rs.allLevelCaps = nil
		rs.applyProfileLocked(nil)
		rs.capsMu.Unlock()
		rs.mu.Unlock()

		rs.BumpWriteSeq()
		rs.EndCommand()

		eventbus.Publish(rs.bus, eventbus.ProfileChanged{
			Disconnected: true,
		})
		rs.publishCaps()
		return
	}

	rs.mu.Lock()
	needReconnect := uint32(p.Data.RigModel) != rs.currentModel ||
		p.Data.SerialPort != rs.currentPort ||
		p.Data.BaudRate != rs.currentBaudRate ||
		p.Data.StopBits != rs.currentStopBits ||
		rs.rig == nil

	if needReconnect {
		if err := rs.reconnectRigLocked(uint32(p.Data.RigModel), p.Data.SerialPort, p.Data.BaudRate, p.Data.StopBits); err != nil {
			log.Printf("[Profile] Rig reconnect failed: %v", err)
		}
	}

	rs.capsMu.Lock()
	rs.applyProfileLocked(p)
	rs.capsMu.Unlock()
	rs.mu.Unlock()

	rs.BumpWriteSeq()
	rs.EndCommand()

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

// reconnectRigLocked closes the current rig and opens a new one. Caller must hold mu.
func (rs *RigService) reconnectRigLocked(model uint32, port string, baudRate, stopBits int) error {
	if rs.rig != nil {
		rs.rig.Close()
		rs.rig = nil
	}
	rs.currentModel = model
	rs.currentPort = port
	rs.currentBaudRate = baudRate
	rs.currentStopBits = stopBits

	rs.capsMu.Lock()
	rs.connected = false
	rs.rigInfo = ""
	rs.funcs = nil
	rs.levels = nil
	rs.allFuncCaps = nil
	rs.allLevelCaps = nil
	rs.capsMu.Unlock()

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
	info := rig.GetInfo()
	allFuncs, allLevels := capsFromRig(rig)

	rs.capsMu.Lock()
	rs.connected = true
	rs.rigInfo = info
	rs.allFuncCaps = allFuncs
	rs.allLevelCaps = allLevels
	rs.capsMu.Unlock()

	log.Printf("[Profile] Rig connected: model=%d port=%q info=%q", model, port, info)
	return nil
}

// openRigLocked attempts to open the rig and updates caps. Caller must hold mu.
func (rs *RigService) openRigLocked(model uint32, port string, baudRate, stopBits int) {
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

	var info string
	if err != nil {
		log.Printf("WARNING: Failed to open rig: %v — starting without rig", err)
	} else {
		rs.rig = rig
		info = rig.GetInfo()
		log.Printf("Rig opened: model=%d port=%q info=%q", model, port, info)
	}

	allFuncs, allLevels := capsFromRig(rs.rig)
	rs.capsMu.Lock()
	rs.connected = rs.rig != nil
	rs.rigInfo = info
	rs.allFuncCaps = allFuncs
	rs.allLevelCaps = allLevels
	rs.capsMu.Unlock()
}

// LoadProfile opens a rig from a profile (used during init).
// Does NOT publish events — the init phase is single-threaded.
func (rs *RigService) LoadProfile(p *rigprofile.Profile) {
	log.Printf("[Profile] Loading active profile: id=%d name=%q model=%d port=%q baud=%d stop=%d",
		p.ID, p.Name, p.Data.RigModel, p.Data.SerialPort,
		p.Data.BaudRate, p.Data.StopBits)

	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.openRigLocked(uint32(p.Data.RigModel), p.Data.SerialPort, p.Data.BaudRate, p.Data.StopBits)
	rs.capsMu.Lock()
	rs.applyProfileLocked(p)
	rs.capsMu.Unlock()
}

// LoadFallback opens a rig from CLI flags (used during init when no profile exists).
// Does NOT publish events — the init phase is single-threaded.
func (rs *RigService) LoadFallback(model uint32, port string, baudRate, stopBits int) {
	log.Printf("[CLI] Using fallback flags: model=%d port=%q", model, port)

	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.openRigLocked(model, port, baudRate, stopBits)
	rs.capsMu.Lock()
	rs.applyProfileLocked(nil)
	rs.capsMu.Unlock()
}

// Close closes the rig connection if open.
func (rs *RigService) Close() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig != nil {
		rs.rig.Close()
		rs.rig = nil
	}
	rs.capsMu.Lock()
	rs.connected = false
	rs.rigInfo = ""
	rs.capsMu.Unlock()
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
