package main

import (
	"sync"
	"sync/atomic"
	"time"

	"go-rig-control/pkg/eventbus"
	"go-rig-control/pkg/hamlib"
)

// outMsg is the wrapper sent to the frontend.
type outMsg struct {
	Type string        `json:"type"`
	Data []interface{} `json:"data,omitempty"`
	Msg  string        `json:"message,omitempty"`
}

// PollService owns the polling tickers and reads rig state through RigService.
// After each poll, it publishes a RigStateUpdated event.
type PollService struct {
	bus *eventbus.Bus
	rig *RigService

	pollMu sync.Mutex
	pttOn  atomic.Bool
}

// NewPollService creates a new poll service.
func NewPollService(bus *eventbus.Bus, rig *RigService) *PollService {
	return &PollService{
		bus: bus,
		rig: rig,
	}
}

// Start launches the two polling goroutines.
func (ps *PollService) Start(quickMs, slowMs int) {
	go func() {
		ticker := time.NewTicker(time.Duration(quickMs) * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			ps.PollQuick()
		}
	}()

	go func() {
		ticker := time.NewTicker(time.Duration(slowMs) * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			ps.PollFull()
		}
	}()
}

// PollQuick reads fast-changing state (freq, PTT, S-meter, TX meters)
// and publishes a RigStateUpdated event. Called at the fast interval (~1s)
// and after WS commands for immediate feedback.
func (ps *PollService) PollQuick() {
	if !ps.pollMu.TryLock() {
		return
	}
	defer ps.pollMu.Unlock()

	var items []interface{}
	var currentFreq float64
	var tx bool

	ps.rig.WithRigAndCaps(func(rig *hamlib.Rig, vfo uint32, levels []LevelEntry, _ []FuncEntry) {
		// Frequency
		if freq, err := rig.GetFreq(vfo); err == nil {
			currentFreq = freq
			items = append(items, map[string]interface{}{
				"param": "frequency",
				"value": freq,
			})
		}

		// PTT
		if ptt, err := rig.GetPTT(vfo); err == nil {
			tx = ptt != hamlib.PTTOff
			ps.pttOn.Store(tx)
			items = append(items, map[string]interface{}{
				"param": "ptt",
				"value": ptt,
			})
		}

		// S-meter and TX meters (dynamic from caps)
		for _, l := range levels {
			if !l.ReadOnly {
				continue
			}
			if l.Name != "STRENGTH" && !tx {
				continue
			}
			if l.IsFloat {
				if val, err := rig.GetLevelFloat(vfo, l.Setting); err == nil {
					items = append(items, map[string]interface{}{
						"param": "level",
						"name":  l.Name,
						"value": val,
					})
				}
			} else {
				if val, err := rig.GetLevelInt(vfo, l.Setting); err == nil {
					items = append(items, map[string]interface{}{
						"param": "level",
						"name":  l.Name,
						"value": val,
					})
				}
			}
		}
	})

	if len(items) > 0 {
		eventbus.Publish(ps.bus, eventbus.RigStateUpdated{
			Freq:  currentFreq,
			Mode:  "", // pollQuick doesn't read mode
			PTT:   tx,
			Items: items,
		})
	}
}

// PollFull reads all rig state (mode, VFO, functions, controllable levels)
// and publishes a RigStateUpdated event. Called at the slow interval (~5s)
// and on WS client connect.
func (ps *PollService) PollFull() {
	if !ps.pollMu.TryLock() {
		return
	}
	defer ps.pollMu.Unlock()

	var items []interface{}
	var currentFreq float64
	var currentMode string

	ps.rig.WithRigAndCaps(func(rig *hamlib.Rig, vfo uint32, levels []LevelEntry, funcs []FuncEntry) {
		// Frequency (include in full poll too so first connect gets everything)
		if freq, err := rig.GetFreq(vfo); err == nil {
			currentFreq = freq
			items = append(items, map[string]interface{}{
				"param": "frequency",
				"value": freq,
			})
		}

		// Mode
		if mode, _, err := rig.GetMode(vfo); err == nil {
			currentMode = hamlib.ModeName(mode)
			items = append(items, map[string]interface{}{
				"param": "mode",
				"mode":  currentMode,
			})
		}

		// VFO
		if v, err := rig.GetVFO(); err == nil {
			items = append(items, map[string]interface{}{
				"param": "vfo",
				"vfo":   hamlib.VFOName(v),
			})
		}

		// PTT
		if ptt, err := rig.GetPTT(vfo); err == nil {
			ps.pttOn.Store(ptt != hamlib.PTTOff)
			items = append(items, map[string]interface{}{
				"param": "ptt",
				"value": ptt,
			})
		}

		// Functions
		for _, f := range funcs {
			if on, err := rig.GetFunc(vfo, f.Setting); err == nil {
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
		for _, l := range levels {
			if l.ReadOnly {
				continue
			}
			if l.IsFloat {
				if val, err := rig.GetLevelFloat(vfo, l.Setting); err == nil {
					items = append(items, map[string]interface{}{
						"param": "level",
						"name":  l.Name,
						"value": val,
					})
				}
			} else {
				if val, err := rig.GetLevelInt(vfo, l.Setting); err == nil {
					items = append(items, map[string]interface{}{
						"param": "level",
						"name":  l.Name,
						"value": val,
					})
				}
			}
		}
	})

	if len(items) > 0 {
		eventbus.Publish(ps.bus, eventbus.RigStateUpdated{
			Freq:  currentFreq,
			Mode:  currentMode,
			PTT:   ps.pttOn.Load(),
			Items: items,
		})
	}
}
