package spectrum

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"go-rig-control/pkg/hamlib"
)

// IcomRigBridge abstracts RigService methods needed by IcomSource without circular imports.
type IcomRigBridge interface {
	WithRigRead(fn func(rig *hamlib.Rig, vfo uint32) error) error
	WithRigWrite(fn func(rig *hamlib.Rig, vfo uint32) error) error
	SetSpectrumCallback(cb hamlib.SpectrumCallback)
	ClearSpectrumCallback()
	GetSpectrumCaps() hamlib.SpectrumCaps
	IsNetworkPort() bool
}

// IcomSource streams spectrum scope lines from an Icom transceiver via Hamlib callbacks.
type IcomSource struct {
	rig IcomRigBridge

	mu            sync.RWMutex
	caps          Caps
	state         SourceState
	stateObserver func(SourceState)
	warnOnce      sync.Once
}

// NewIcomSource creates a Hamlib-backed Icom spectrum source.
func NewIcomSource(rig IcomRigBridge) *IcomSource {
	rawCaps := rig.GetSpectrumCaps()
	scopes := make([]ScopeInfo, 0, len(rawCaps.Scopes))
	for _, sc := range rawCaps.Scopes {
		scopes = append(scopes, ScopeInfo{ID: sc.ID, Name: sc.Name})
	}
	nominalFPS := 6.0
	if rig.IsNetworkPort() {
		nominalFPS = 18.0
	}
	caps := Caps{
		Source:      "icom",
		Bins:        475,
		NominalFPS:  nominalFPS,
		Scopes:      scopes,
		Modes:       append([]string(nil), rawCaps.Modes...),
		SpansHz:     append([]float64(nil), rawCaps.SpansHz...),
		CanHold:     rawCaps.CanHold,
		CanMode:     rawCaps.CanMode,
		CanSpan:     rawCaps.CanSpan,
		CanRef:      rawCaps.CanRef,
		SignalMinDB: -60,
		SignalMaxDB: 0,
	}
	st := SourceState{Mode: "center"}
	if len(scopes) > 0 {
		st.ScopeID = scopes[0].ID
	}
	if len(rawCaps.SpansHz) > 0 {
		st.SpanHz = rawCaps.SpansHz[len(rawCaps.SpansHz)/2]
	}

	return &IcomSource{rig: rig, caps: caps, state: st}
}

func (s *IcomSource) Name() string { return "icom" }

func (s *IcomSource) Caps() Caps {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.caps
}

func (s *IcomSource) State() SourceState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

func (s *IcomSource) SetStateObserver(fn func(SourceState)) {
	s.mu.Lock()
	s.stateObserver = fn
	s.mu.Unlock()
}

func (s *IcomSource) notifyState() {
	s.mu.RLock()
	cb, st := s.stateObserver, s.state
	s.mu.RUnlock()
	if cb != nil {
		cb(st)
	}
}

func (s *IcomSource) refreshInitialState() {
	_ = s.rig.WithRigRead(func(rig *hamlib.Rig, vfo uint32) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.caps.CanMode {
			if m, err := rig.GetLevelInt(vfo, hamlib.LevelSpectrumMode); err == nil {
				if name := hamlib.SpectrumMode(m).String(); name != "none" {
					s.state.Mode = name
				}
			}
		}
		if s.caps.CanSpan {
			if sp, err := rig.GetLevelInt(vfo, hamlib.LevelSpectrumSpan); err == nil && sp > 0 {
				s.state.SpanHz = float64(sp)
			}
		}
		if s.caps.CanRef {
			if ref, err := rig.GetLevelFloat(vfo, hamlib.LevelSpectrumRef); err == nil {
				s.state.RefDB = ref
			}
		}
		if s.caps.CanHold {
			if hold, err := rig.GetFunc(vfo, hamlib.FuncSpectrumHold); err == nil {
				s.state.Hold = hold
			}
		}
		return nil
	})
	s.notifyState()
}

// ApplyControl dispatches a live spectrum control command to the Icom transceiver.
func (s *IcomSource) ApplyControl(cmd ControlCmd) (SourceState, error) {
	var writeFn func(*hamlib.Rig, uint32) error
	var applyState func(*SourceState)

	switch cmd.Type {
	case "setSpan":
		if cmd.SpanHz <= 0 {
			return s.State(), fmt.Errorf("invalid spanHz: %v", cmd.SpanHz)
		}
		writeFn = func(rig *hamlib.Rig, vfo uint32) error {
			return rig.SetLevelInt(vfo, hamlib.LevelSpectrumSpan, int(cmd.SpanHz))
		}
		applyState = func(st *SourceState) { st.SpanHz = cmd.SpanHz }

	case "setMode":
		m := hamlib.ParseSpectrumMode(cmd.Mode)
		if m == hamlib.SpectrumModeNone {
			return s.State(), fmt.Errorf("unsupported spectrum mode: %q", cmd.Mode)
		}
		writeFn = func(rig *hamlib.Rig, vfo uint32) error {
			return rig.SetLevelInt(vfo, hamlib.LevelSpectrumMode, int(m))
		}
		applyState = func(st *SourceState) { st.Mode = m.String() }

	case "setRef":
		writeFn = func(rig *hamlib.Rig, vfo uint32) error {
			return rig.SetLevelFloat(vfo, hamlib.LevelSpectrumRef, cmd.RefDB)
		}
		applyState = func(st *SourceState) { st.RefDB = cmd.RefDB }

	case "setHold":
		writeFn = func(rig *hamlib.Rig, vfo uint32) error {
			return rig.SetFunc(vfo, hamlib.FuncSpectrumHold, cmd.Hold)
		}
		applyState = func(st *SourceState) { st.Hold = cmd.Hold }

	case "setScope":
		applyState = func(st *SourceState) { st.ScopeID = cmd.ScopeID }

	default:
		return s.State(), fmt.Errorf("unknown spectrum control command: %q", cmd.Type)
	}

	if writeFn != nil {
		if err := s.rig.WithRigWrite(writeFn); err != nil {
			return s.State(), err
		}
	}

	s.mu.Lock()
	applyState(&s.state)
	st := s.state
	s.mu.Unlock()
	return st, nil
}

// Run enables RIG_FUNC_SPECTRUM on the radio and streams normalized frames until ctx is done.
func (s *IcomSource) Run(ctx context.Context, emit func(Frame)) error {
	// Small drop-oldest buffer between Hamlib's C callback thread and Go emitter.
	lineCh := make(chan hamlib.SpectrumLine, 4)

	s.rig.SetSpectrumCallback(func(line hamlib.SpectrumLine) {
		select {
		case lineCh <- line:
		default:
			select {
			case <-lineCh:
			default:
			}
			select {
			case lineCh <- line:
			default:
			}
		}
	})

	defer func() {
		s.rig.ClearSpectrumCallback()
		_ = s.rig.WithRigWrite(func(rig *hamlib.Rig, vfo uint32) error {
			return rig.SetFunc(vfo, hamlib.FuncSpectrum, false)
		})
	}()

	if err := s.rig.WithRigWrite(func(rig *hamlib.Rig, vfo uint32) error {
		return rig.SetFunc(vfo, hamlib.FuncSpectrum, true)
	}); err != nil {
		return fmt.Errorf("icom spectrum enable: %w", err)
	}

	s.refreshInitialState()
	startTime := time.Now()
	isNet := s.rig.IsNetworkPort()
	var seq uint16

	for {
		select {
		case <-ctx.Done():
			return nil
		case line := <-lineCh:
			if len(line.Data) == 0 {
				continue
			}

			s.mu.RLock()
			multiScope := len(s.caps.Scopes) > 1
			selectedScope := s.state.ScopeID
			s.mu.RUnlock()
			if multiScope && line.ID != selectedScope {
				continue
			}

			if isNet && len(line.Data) < 300 {
				s.warnOnce.Do(func() {
					log.Printf("[Spectrum] WARNING: Icom Network delivered only %d bins (<300); "+
						"if right edge is missing, rebuild Hamlib with patches/hamlib/0001-icom-network-civ-frame-max-1024.patch",
						len(line.Data))
				})
			}

			bins := normalizeSpectrumLine(line.Data, line.DataLevelMin, line.DataLevelMax)
			fixed := line.Mode == hamlib.SpectrumModeFixed || line.Mode == hamlib.SpectrumModeFixedScroll

			var freqA, freqB float64
			var axisKnown bool
			if fixed {
				freqA, freqB = line.LowEdgeFreq, line.HighEdgeFreq
				axisKnown = freqA > 0 && freqB > freqA
			} else {
				freqA, freqB = line.CenterFreq, line.SpanFreq
				axisKnown = freqA > 0 && freqB > 0
			}

			stateChanged := false
			if axisKnown {
				s.mu.Lock()
				s.caps.Bins = len(bins)
				if m := line.Mode.String(); m != "none" && s.state.Mode != m {
					s.state.Mode = m
					stateChanged = true
				}
				if !fixed && freqB > 0 && s.state.SpanHz != freqB {
					s.state.SpanHz = freqB
					stateChanged = true
				}
				if line.SignalStrengthMax > line.SignalStrengthMin {
					s.caps.SignalMinDB = line.SignalStrengthMin
					s.caps.SignalMaxDB = line.SignalStrengthMax
				}
				s.mu.Unlock()
			}
			if stateChanged {
				s.notifyState()
			}

			seq++
			emit(Frame{
				Seq:  seq,
				TsMs: uint32(time.Since(startTime).Milliseconds()),
				Meta: FrameMeta{
					ScopeID:     uint8(line.ID & 0x03),
					AxisKnown:   axisKnown,
					FixedMode:   fixed,
					FreqA:       freqA,
					FreqB:       freqB,
					SignalMinDB: line.SignalStrengthMin,
					SignalMaxDB: line.SignalStrengthMax,
				},
				Bins: bins,
			})
		}
	}
}

func normalizeSpectrumLine(raw []byte, levelMin, levelMax int) []byte {
	out := make([]byte, len(raw))
	if levelMax <= levelMin {
		levelMin, levelMax = 0, 160
	}
	span := levelMax - levelMin
	for i, b := range raw {
		v := min(max(int(b), levelMin), levelMax)
		out[i] = byte((v - levelMin) * 255 / span)
	}
	return out
}
