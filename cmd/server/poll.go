package main

import "go-rig-control/pkg/hamlib"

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

	var currentFreq float64

	// Frequency
	if freq, err := s.rig.GetFreq(vfo); err == nil {
		currentFreq = freq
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

	if currentFreq > 0 {
		s.cloudlog.sync(uint64(currentFreq), "")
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

	var currentFreq float64
	var currentMode string

	// Frequency (include in full poll too so first connect gets everything)
	if freq, err := s.rig.GetFreq(vfo); err == nil {
		currentFreq = freq
		items = append(items, map[string]interface{}{
			"param": "frequency",
			"value": freq,
		})
	}

	// Mode
	if mode, _, err := s.rig.GetMode(vfo); err == nil {
		currentMode = hamlib.ModeName(mode)
		items = append(items, map[string]interface{}{
			"param": "mode",
			"mode":  currentMode,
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

	s.cloudlog.sync(uint64(currentFreq), currentMode)
}
