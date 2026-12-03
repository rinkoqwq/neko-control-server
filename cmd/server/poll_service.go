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
	Type  string        `json:"type"`
	Data  []interface{} `json:"data,omitempty"`
	Msg   string        `json:"message,omitempty"`
	Cmd   string        `json:"cmd,omitempty"`
	Seq   uint64        `json:"seq,omitempty"`
	Value float64       `json:"value,omitempty"`
}

// PollService owns the polling tickers and reads rig state through RigService.
// After each poll, it publishes a RigStateUpdated event.
type PollService struct {
	bus *eventbus.Bus
	rig *RigService

	pollMu sync.Mutex
	pttOn  atomic.Bool

	schedMu    sync.Mutex
	quickTimer *time.Timer

	stopCh   chan struct{}
	stopOnce sync.Once
}

// NewPollService creates a new poll service.
func NewPollService(bus *eventbus.Bus, rig *RigService) *PollService {
	return &PollService{
		bus:    bus,
		rig:    rig,
		stopCh: make(chan struct{}),
	}
}

// Start launches the two polling goroutines.
func (ps *PollService) Start(quickMs, slowMs int) {
	if quickMs <= 0 {
		quickMs = 1000
	}
	if slowMs <= 0 {
		slowMs = 5000
	}

	go func() {
		ticker := time.NewTicker(time.Duration(quickMs) * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ps.stopCh:
				return
			case <-ticker.C:
				ps.PollQuick()
			}
		}
	}()

	go func() {
		ticker := time.NewTicker(time.Duration(slowMs) * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ps.stopCh:
				return
			case <-ticker.C:
				ps.PollFull()
			}
		}
	}()
}

// Stop halts all background polling tickers and any pending debounced poll.
func (ps *PollService) Stop() {
	ps.stopOnce.Do(func() {
		close(ps.stopCh)
		ps.schedMu.Lock()
		if ps.quickTimer != nil {
			ps.quickTimer.Stop()
			ps.quickTimer = nil
		}
		ps.schedMu.Unlock()
	})
}

// ScheduleQuickPoll schedules a debounced PollQuick after delay.
// Rapid consecutive calls coalesce into a single quick poll after the burst settles.
func (ps *PollService) ScheduleQuickPoll(delay time.Duration) {
	select {
	case <-ps.stopCh:
		return
	default:
	}

	ps.schedMu.Lock()
	defer ps.schedMu.Unlock()

	if ps.quickTimer != nil {
		ps.quickTimer.Reset(delay)
		return
	}
	ps.quickTimer = time.AfterFunc(delay, func() {
		select {
		case <-ps.stopCh:
			return
		default:
		}
		ps.PollQuick()
	})
}

func (ps *PollService) shouldYield(startSeq uint64) bool {
	select {
	case <-ps.stopCh:
		return true
	default:
	}
	return ps.rig.HasPendingCommands() || ps.rig.WriteSeq() != startSeq
}

// PollQuick reads fast-changing state (freq, PTT, S-meter, TX meters)
// and publishes a RigStateUpdated event. Called at the fast interval (~1s)
// and via debounced ScheduleQuickPoll after WS commands.
func (ps *PollService) PollQuick() {
	if !ps.rig.IsConnected() || ps.rig.HasPendingCommands() {
		return
	}
	if !ps.pollMu.TryLock() {
		return
	}
	defer ps.pollMu.Unlock()

	startSeq := ps.rig.WriteSeq()
	if ps.shouldYield(startSeq) {
		return
	}

	levels, _ := ps.rig.CapsCopy()

	var items []interface{}
	var currentFreq float64
	var tx bool

	// Frequency
	if ps.shouldYield(startSeq) {
		return
	}
	if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
		if freq, err := rig.GetFreq(vfo); err == nil {
			currentFreq = freq
			items = append(items, map[string]interface{}{
				"param": "frequency",
				"value": freq,
			})
		}
		return nil
	}); err != nil {
		return
	}

	// PTT
	if ps.shouldYield(startSeq) {
		return
	}
	if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
		if ptt, err := rig.GetPTT(vfo); err == nil {
			tx = ptt != hamlib.PTTOff
			ps.pttOn.Store(tx)
			items = append(items, map[string]interface{}{
				"param": "ptt",
				"value": ptt,
			})
		}
		return nil
	}); err != nil {
		return
	}

	// S-meter and TX meters (dynamic from caps)
	for _, l := range levels {
		if !l.ReadOnly {
			continue
		}
		if l.Name != "STRENGTH" && !tx {
			continue
		}
		if ps.shouldYield(startSeq) {
			return
		}
		l := l
		if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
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
			return nil
		}); err != nil {
			return
		}
	}

	// Drop stale snapshot if any write occurred during this poll cycle.
	if ps.shouldYield(startSeq) {
		return
	}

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
// and on WS client connect. Yields immediately between serial reads if an
// interactive command arrives.
func (ps *PollService) PollFull() {
	if !ps.rig.IsConnected() || ps.rig.HasPendingCommands() {
		return
	}
	if !ps.pollMu.TryLock() {
		return
	}
	defer ps.pollMu.Unlock()

	startSeq := ps.rig.WriteSeq()
	if ps.shouldYield(startSeq) {
		return
	}

	levels, funcs := ps.rig.CapsCopy()

	var items []interface{}
	var currentFreq float64
	var currentMode string

	// Frequency (include in full poll too so first connect gets everything)
	if ps.shouldYield(startSeq) {
		return
	}
	if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
		if freq, err := rig.GetFreq(vfo); err == nil {
			currentFreq = freq
			items = append(items, map[string]interface{}{
				"param": "frequency",
				"value": freq,
			})
		}
		return nil
	}); err != nil {
		return
	}

	// Mode
	if ps.shouldYield(startSeq) {
		return
	}
	if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
		if mode, _, err := rig.GetMode(vfo); err == nil {
			currentMode = hamlib.ModeName(mode)
			items = append(items, map[string]interface{}{
				"param": "mode",
				"mode":  currentMode,
			})
		}
		return nil
	}); err != nil {
		return
	}

	// VFO
	if ps.shouldYield(startSeq) {
		return
	}
	if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
		if v, err := rig.GetVFO(); err == nil {
			items = append(items, map[string]interface{}{
				"param": "vfo",
				"vfo":   hamlib.VFOName(v),
			})
		}
		return nil
	}); err != nil {
		return
	}

	// PTT
	if ps.shouldYield(startSeq) {
		return
	}
	if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
		if ptt, err := rig.GetPTT(vfo); err == nil {
			ps.pttOn.Store(ptt != hamlib.PTTOff)
			items = append(items, map[string]interface{}{
				"param": "ptt",
				"value": ptt,
			})
		}
		return nil
	}); err != nil {
		return
	}

	// Functions
	for _, f := range funcs {
		if ps.shouldYield(startSeq) {
			return
		}
		f := f
		if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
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
			return nil
		}); err != nil {
			return
		}
	}

	// Controllable levels (skip meters — they are polled in pollQuick)
	for _, l := range levels {
		if l.ReadOnly {
			continue
		}
		if ps.shouldYield(startSeq) {
			return
		}
		l := l
		if err := ps.rig.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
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
			return nil
		}); err != nil {
			return
		}
	}

	// Drop stale snapshot if any write occurred during this poll cycle.
	if ps.shouldYield(startSeq) {
		return
	}

	if len(items) > 0 {
		eventbus.Publish(ps.bus, eventbus.RigStateUpdated{
			Freq:  currentFreq,
			Mode:  currentMode,
			PTT:   ps.pttOn.Load(),
			Items: items,
		})
	}
}
