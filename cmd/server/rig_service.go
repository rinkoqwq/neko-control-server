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

	"go-rig-control/pkg/audio"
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

	capsMu              sync.RWMutex
	connected           bool
	rigInfo             string
	rigSupportsSpectrum bool
	spectrumAvailable   bool
	allFuncCaps         []FuncEntry
	allLevelCaps        []LevelEntry
	funcs               []FuncEntry // active subset (filtered by profile)
	levels              []LevelEntry
	activeProfileID     int64

	rigProfileStore *rigprofile.Store

	beforeCloseMu   sync.Mutex
	beforeCloseHook func()

	currentCfg rigConnKey
	rxOnlyMode bool

	// pendingCmds tracks queued or in-flight interactive commands so
	// background polling yields the serial lock immediately.
	pendingCmds atomic.Int32
	// writeSeq increments whenever a write/config change happens on the rig.
	// Pollers compare writeSeq before and after a poll cycle and drop stale snapshots.
	writeSeq atomic.Uint64
}

// rigConnKey is a comparable snapshot of connection parameters used to detect reconnect triggers.
type rigConnKey struct {
	model            uint32
	port             string
	baudRate         int
	stopBits         int
	enableAsync      bool
	netUsername      string
	netPassword      string
	netControlPort   int
	netRadioIndex    int
	netRadioName     string
	netSampleRate    int
	netTXEnable      bool
	netAutoReconnect bool
}

func (k rigConnKey) toOpenConfig() hamlib.OpenConfig {
	txEnable := k.netTXEnable
	return hamlib.OpenConfig{
		Model:            k.model,
		Port:             k.port,
		BaudRate:         k.baudRate,
		StopBits:         k.stopBits,
		EnableAsync:      k.enableAsync,
		NetUsername:      k.netUsername,
		NetPassword:      k.netPassword,
		NetControlPort:   k.netControlPort,
		NetRadioIndex:    k.netRadioIndex,
		NetRadioName:     k.netRadioName,
		NetSampleRate:    k.netSampleRate,
		NetTXEnable:      &txEnable,
		NetAutoReconnect: k.netAutoReconnect,
	}
}

func normalizeNetSampleRate(rate int) int {
	switch rate {
	case 48000, 24000, 16000, 12000, 8000:
		return rate
	default:
		return 48000
	}
}

func profileToConnKey(p *rigprofile.Profile) rigConnKey {
	radioIdx := 0
	if p.Data.NetRadioIndex != nil {
		radioIdx = *p.Data.NetRadioIndex
	}
	txEnable := true
	if p.Data.NetTXEnable != nil {
		txEnable = *p.Data.NetTXEnable
	}
	model := uint32(p.Data.RigModel)
	specMode := strings.ToLower(strings.TrimSpace(p.Data.SpectrumSource))
	enableAsync := rigModelSupportsSerialSpectrum(model) &&
		specMode != "none" && specMode != "off" && specMode != "disabled" &&
		specMode != "mock" && specMode != "yaesu-esp32" && specMode != "yaesu_esp32" && specMode != "esp32"
	return rigConnKey{
		model:            model,
		port:             strings.TrimSpace(p.Data.SerialPort),
		baudRate:         p.Data.BaudRate,
		stopBits:         p.Data.StopBits,
		enableAsync:      enableAsync,
		netUsername:      p.Data.NetUsername,
		netPassword:      p.Data.NetPassword,
		netControlPort:   p.Data.NetControlPort,
		netRadioIndex:    radioIdx,
		netRadioName:     strings.TrimSpace(p.Data.NetRadioName),
		netSampleRate:    normalizeNetSampleRate(p.Data.SampleRate),
		netTXEnable:      txEnable,
		netAutoReconnect: p.Data.NetAutoReconnect,
	}
}

func resolveAudioSource(p *rigprofile.Profile) string {
	if p == nil {
		return "local"
	}
	switch p.Data.AudioSource {
	case "rig", "local":
		return p.Data.AudioSource
	default:
		model := uint32(p.Data.RigModel)
		if model != hamlib.ModelDummy && rigModelSupportsStream(model) {
			return "rig"
		}
		return "local"
	}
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

// WithRigRead is an alias for WithRig used by spectrum sources.
func (rs *RigService) WithRigRead(fn func(rig *hamlib.Rig, vfo uint32) error) error {
	return rs.WithRig(fn)
}

// SetBeforeCloseHook registers a callback invoked before closing or reconnecting the Hamlib rig.
func (rs *RigService) SetBeforeCloseHook(fn func()) {
	rs.beforeCloseMu.Lock()
	rs.beforeCloseHook = fn
	rs.beforeCloseMu.Unlock()
}

func (rs *RigService) runBeforeCloseHook() {
	rs.beforeCloseMu.Lock()
	fn := rs.beforeCloseHook
	rs.beforeCloseMu.Unlock()
	if fn != nil {
		fn()
	}
}

// SetSpectrumCallback registers a spectrum callback on the active rig.
func (rs *RigService) SetSpectrumCallback(cb hamlib.SpectrumCallback) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig != nil {
		rs.rig.SetSpectrumCallback(cb)
	}
}

// ClearSpectrumCallback detaches the spectrum callback on the active rig.
func (rs *RigService) ClearSpectrumCallback() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig != nil {
		rs.rig.ClearSpectrumCallback()
	}
}

// GetSpectrumCaps returns the active rig's Hamlib spectrum capabilities.
func (rs *RigService) GetSpectrumCaps() hamlib.SpectrumCaps {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig == nil {
		return hamlib.SpectrumCaps{}
	}
	return rs.rig.GetSpectrumCaps()
}

// SupportsSpectrum reports whether the currently open rig supports Hamlib spectrum scope streaming.
func (rs *RigService) SupportsSpectrum() bool {
	rs.capsMu.RLock()
	defer rs.capsMu.RUnlock()
	return rs.connected && rs.rigSupportsSpectrum
}

// IsNetworkPort reports whether the currently open rig uses a network/custom port (e.g. Icom Network).
func (rs *RigService) IsNetworkPort() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig == nil {
		return false
	}
	pt := rs.rig.PortType()
	return pt == "custom" || pt == "network" || pt == "udp_network"
}

// CapsSnapshot returns the current capabilities for sending to a client.
func (rs *RigService) CapsSnapshot() map[string]interface{} {
	rs.capsMu.RLock()
	allFuncs := append([]FuncEntry(nil), rs.allFuncCaps...)
	allLevels := append([]LevelEntry(nil), rs.allLevelCaps...)
	funcs := append([]FuncEntry(nil), rs.funcs...)
	levels := append([]LevelEntry(nil), rs.levels...)
	activeProfile := rs.activeProfileID
	spectrumAvailable := rs.spectrumAvailable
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
		"type":              "caps",
		"allFuncs":          allFuncs,
		"allLevels":         allLevels,
		"funcs":             funcs,
		"levels":            levels,
		"activeProfile":     activeProfile,
		"spectrumAvailable": spectrumAvailable,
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
		rs.spectrumAvailable = resolveSpectrumSource("auto", rs.connected && rs.rigSupportsSpectrum, "") != "none"
		return
	}

	rs.activeProfileID = p.ID
	rs.spectrumAvailable = resolveSpectrumSource(p.Data.SpectrumSource, rs.connected && rs.rigSupportsSpectrum, p.Data.SpectrumPort) != "none"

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
		AllFuncs:          snap["allFuncs"],
		AllLevels:         snap["allLevels"],
		Funcs:             snap["funcs"],
		Levels:            snap["levels"],
		ActiveProfile:     snap["activeProfile"].(int64),
		SpectrumAvailable: snap["spectrumAvailable"].(bool),
	})
}

// OpenAudioStreams opens Hamlib RX (and optionally TX) PCM S16 audio streams on the active rig.
// The CAT mutex is only held during rig_stream_open; subsequent Read/Write calls never lock RigService.mu.
func (rs *RigService) OpenAudioStreams(sampleRate uint32) (rx *hamlib.Stream, tx *hamlib.Stream, err error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig == nil {
		return nil, nil, ErrRigNotConnected
	}

	rxCap, txCap := rs.rig.SupportsAudioStream()
	if !rxCap {
		return nil, nil, fmt.Errorf("active rig does not support Hamlib RX audio streaming")
	}

	frameSamples := int(sampleRate) * audio.FrameDuration / 1000
	rx, err = rs.rig.OpenAudioStream(hamlib.StreamAudioRX, int(sampleRate), audio.Channels, frameSamples)
	if err != nil {
		return nil, nil, fmt.Errorf("open rig RX audio stream: %w", err)
	}

	if txCap && !rs.rxOnlyMode {
		tx, err = rs.rig.OpenAudioStream(hamlib.StreamAudioTX, int(sampleRate), audio.Channels, frameSamples)
		if err != nil {
			log.Printf("[RigAudio] TX audio stream unavailable (continuing in RX-only mode): %v", err)
			tx = nil
		}
	}
	return rx, tx, nil
}

// OpenAudioTXStream opens a Hamlib TX PCM S16 audio stream for transmitting audio (e.g. voice recordings).
func (rs *RigService) OpenAudioTXStream(sampleRate uint32) (*hamlib.Stream, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig == nil {
		return nil, ErrRigNotConnected
	}
	if rs.rxOnlyMode {
		return nil, fmt.Errorf("rig network session is connected in RX-only mode")
	}
	_, txCap := rs.rig.SupportsAudioStream()
	if !txCap {
		return nil, fmt.Errorf("active rig does not support Hamlib TX audio streaming")
	}
	frameSamples := int(sampleRate) * audio.FrameDuration / 1000
	tx, err := rs.rig.OpenAudioStream(hamlib.StreamAudioTX, int(sampleRate), audio.Channels, frameSamples)
	if err != nil {
		return nil, fmt.Errorf("open rig TX audio stream: %w", err)
	}
	return tx, nil
}

// ApplyFullProfile applies a profile's rig, audio, and func/level settings.
// It reconnects the rig only if connection parameters changed. nil = disconnect.
// Publishes ProfileChanged and CapsChanged events.
func (rs *RigService) ApplyFullProfile(p *rigprofile.Profile) {
	rs.BeginCommand()
	rs.BumpWriteSeq()

	if p == nil {
		rs.runBeforeCloseHook()

		rs.mu.Lock()
		if rs.rig != nil {
			rs.rig.Close()
			rs.rig = nil
		}
		rs.currentCfg = rigConnKey{}
		rs.rxOnlyMode = false

		rs.capsMu.Lock()
		rs.connected = false
		rs.rigInfo = ""
		rs.rigSupportsSpectrum = false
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

	nextCfg := profileToConnKey(p)

	rs.mu.Lock()
	needReconnect := nextCfg != rs.currentCfg || rs.rig == nil
	rs.mu.Unlock()

	if needReconnect {
		// Stop spectrum streaming cleanly before closing/reopening the Hamlib handle.
		rs.runBeforeCloseHook()
	}

	rs.mu.Lock()
	needReconnect = nextCfg != rs.currentCfg || rs.rig == nil
	if needReconnect {
		if err := rs.reconnectRigLocked(nextCfg); err != nil {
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
		ProfileID:      p.ID,
		RigModel:       uint32(p.Data.RigModel),
		RigModelName:   rigModelName(uint32(p.Data.RigModel)),
		AudioSource:    resolveAudioSource(p),
		CaptureIdx:     p.Data.CaptureDevice,
		PlaybackIdx:    p.Data.PlaybackDevice,
		SampleRate:     sampleRate,
		SpectrumSource: p.Data.SpectrumSource,
		SpectrumPort:   p.Data.SpectrumPort,
		SpectrumBaud:   p.Data.SpectrumBaud,
		SpectrumSpanHz: p.Data.SpectrumSpanHz,
		Reconnected:    needReconnect,
		Disconnected:   false,
	})
	rs.publishCaps()
}

// openRigHandle opens a Hamlib rig with cfg. For network rigs that reject TX audio reservation
// (e.g. when tuned to WFM broadcast or using an RX-only account), it falls back to RX-only mode.
func openRigHandle(cfg rigConnKey) (*hamlib.Rig, bool, error) {
	openCfg := cfg.toOpenConfig()
	rig, err := hamlib.OpenWithConfig(openCfg)
	if err == nil {
		return rig, !cfg.netTXEnable, nil
	}

	// Fallback: if this is a network-auth rig with TX enabled and handshake failed with protocol error,
	// retry once with net_tx_enable=0 so RX control and audio still work.
	if cfg.netTXEnable && rigModelHasNetAuth(cfg.model) && hamlib.IsProto(err) {
		log.Printf("[Profile] Network rig open with TX audio failed (%v); retrying in RX-only mode", err)
		rxOnly := false
		openCfg.NetTXEnable = &rxOnly
		rig2, err2 := hamlib.OpenWithConfig(openCfg)
		if err2 == nil {
			return rig2, true, nil
		}
		return nil, false, err2
	}

	return nil, false, err
}

// reconnectRigLocked closes the current rig and opens a new one. Caller must hold mu.
func (rs *RigService) reconnectRigLocked(cfg rigConnKey) error {
	if rs.rig != nil {
		rs.rig.Close()
		rs.rig = nil
	}
	rs.currentCfg = cfg
	rs.rxOnlyMode = false

	rs.capsMu.Lock()
	rs.connected = false
	rs.rigInfo = ""
	rs.rigSupportsSpectrum = false
	rs.funcs = nil
	rs.levels = nil
	rs.allFuncCaps = nil
	rs.allLevelCaps = nil
	rs.capsMu.Unlock()

	rig, rxOnly, err := openRigHandle(cfg)
	if err != nil {
		log.Printf("[Profile] Failed to open rig model=%d port=%q: %v", cfg.model, cfg.port, err)
		return err
	}

	rs.rig = rig
	rs.rxOnlyMode = rxOnly
	info := rig.GetInfo()
	supportsSpec := rig.SupportsSpectrum()
	allFuncs, allLevels := capsFromRig(rig)

	rs.capsMu.Lock()
	rs.connected = true
	rs.rigInfo = info
	rs.rigSupportsSpectrum = supportsSpec
	rs.allFuncCaps = allFuncs
	rs.allLevelCaps = allLevels
	rs.capsMu.Unlock()

	log.Printf("[Profile] Rig connected: model=%d port=%q rxOnly=%v spectrum=%v info=%q", cfg.model, cfg.port, rxOnly, supportsSpec, info)
	return nil
}

// openRigLocked attempts to open the rig and updates caps. Caller must hold mu.
func (rs *RigService) openRigLocked(cfg rigConnKey) {
	rs.currentCfg = cfg
	rs.rxOnlyMode = false

	rig, rxOnly, err := openRigHandle(cfg)

	var info string
	var supportsSpec bool
	if err != nil {
		log.Printf("WARNING: Failed to open rig: %v — starting without rig", err)
	} else {
		rs.rig = rig
		rs.rxOnlyMode = rxOnly
		info = rig.GetInfo()
		supportsSpec = rig.SupportsSpectrum()
		log.Printf("Rig opened: model=%d port=%q rxOnly=%v spectrum=%v info=%q", cfg.model, cfg.port, rxOnly, supportsSpec, info)
	}

	allFuncs, allLevels := capsFromRig(rs.rig)
	rs.capsMu.Lock()
	rs.connected = rs.rig != nil
	rs.rigInfo = info
	rs.rigSupportsSpectrum = supportsSpec
	rs.allFuncCaps = allFuncs
	rs.allLevelCaps = allLevels
	rs.capsMu.Unlock()
}

// LoadProfile opens a rig from a profile (used during init).
// Does NOT publish events — the init phase is single-threaded.
func (rs *RigService) LoadProfile(p *rigprofile.Profile) {
	log.Printf("[Profile] Loading active profile: id=%d name=%q model=%d port=%q baud=%d stop=%d audio=%s",
		p.ID, p.Name, p.Data.RigModel, p.Data.SerialPort,
		p.Data.BaudRate, p.Data.StopBits, resolveAudioSource(p))

	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.openRigLocked(profileToConnKey(p))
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
	rs.openRigLocked(rigConnKey{
		model:       model,
		port:        port,
		baudRate:    baudRate,
		stopBits:    stopBits,
		enableAsync: rigModelSupportsSerialSpectrum(model),
		netTXEnable: true,
	})
	rs.capsMu.Lock()
	rs.applyProfileLocked(nil)
	rs.capsMu.Unlock()
}

// Close closes the rig connection if open.
func (rs *RigService) Close() {
	rs.runBeforeCloseHook()

	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.rig != nil {
		rs.rig.Close()
		rs.rig = nil
	}
	rs.rxOnlyMode = false
	rs.capsMu.Lock()
	rs.connected = false
	rs.rigInfo = ""
	rs.rigSupportsSpectrum = false
	rs.spectrumAvailable = false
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

func rigModelHasNetAuth(model uint32) bool {
	for _, r := range hamlib.ListRigs() {
		if uint32(r.Model) == model {
			return r.HasNetAuth
		}
	}
	return false
}

func rigModelSupportsStream(model uint32) bool {
	for _, r := range hamlib.ListRigs() {
		if uint32(r.Model) == model {
			return r.SupportsStream
		}
	}
	return false
}

// rigModelSupportsSerialSpectrum returns true only for serial-port models that declare
// spectrum scope support (e.g. USB CI-V Icom). Custom/network models deliver async frames
// via their own network session thread and must not enable serial async_data_handler.
func rigModelSupportsSerialSpectrum(model uint32) bool {
	for _, r := range hamlib.ListRigs() {
		if uint32(r.Model) == model {
			return r.SupportsSpectrum && r.PortType == "serial"
		}
	}
	return false
}
