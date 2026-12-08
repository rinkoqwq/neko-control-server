package spectrum

import (
	"context"
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"
)

// MockSource generates synthetic multi-carrier RF spectrum frames for testing and UI development.
type MockSource struct {
	mu       sync.RWMutex
	centerHz float64
	state    SourceState
	seq      atomic.Uint32
}

// NewMockSource creates a synthetic 475-bin 20fps spectrum source.
func NewMockSource(initialFreqHz float64) *MockSource {
	if initialFreqHz <= 0 {
		initialFreqHz = 7074000
	}
	return &MockSource{
		centerHz: initialFreqHz,
		state: SourceState{
			ScopeID: 0,
			Mode:    "center",
			SpanHz:  100000,
			RefDB:   0,
			Hold:    false,
		},
	}
}

func (m *MockSource) Name() string { return "mock" }

func (m *MockSource) Caps() Caps {
	return Caps{
		Source:      "mock",
		Bins:        475,
		NominalFPS:  20,
		Scopes:      []ScopeInfo{{ID: 0, Name: "Main"}},
		Modes:       []string{"center", "fixed"},
		SpansHz:     []float64{5000, 10000, 20000, 50000, 100000, 200000, 500000},
		CanHold:     true,
		CanMode:     true,
		CanSpan:     true,
		CanRef:      true,
		SignalMinDB: -60,
		SignalMaxDB: 0,
	}
}

func (m *MockSource) State() SourceState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state
}

func (m *MockSource) OnFreq(freqHz float64) {
	if freqHz <= 0 {
		return
	}
	m.mu.Lock()
	m.centerHz = freqHz
	m.mu.Unlock()
}

func (m *MockSource) ApplyControl(cmd ControlCmd) (SourceState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch cmd.Type {
	case "setSpan":
		if cmd.SpanHz > 0 {
			m.state.SpanHz = cmd.SpanHz
		}
	case "setMode":
		if cmd.Mode == "center" || cmd.Mode == "fixed" {
			m.state.Mode = cmd.Mode
		}
	case "setRef":
		m.state.RefDB = cmd.RefDB
	case "setHold":
		m.state.Hold = cmd.Hold
	}
	return m.state, nil
}

func (m *MockSource) Run(ctx context.Context, emit func(Frame)) error {
	const binsCount = 475
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	start := time.Now()
	rng := rand.New(rand.NewSource(42))

	type carrier struct {
		offsetHz float64
		widthHz  float64
		amp      float64
		phase    float64
	}
	carriers := []carrier{
		{offsetHz: -28000, widthHz: 1800, amp: 120, phase: 0.2},
		{offsetHz: 1500, widthHz: 2400, amp: 155, phase: 1.1},
		{offsetHz: 18500, widthHz: 600, amp: 135, phase: 2.3},
		{offsetHz: 34000, widthHz: 2600, amp: 95, phase: 3.7},
	}

	var lastBins []byte

	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			t := now.Sub(start).Seconds()
			m.mu.RLock()
			center := m.centerHz
			st := m.state
			m.mu.RUnlock()

			fixed := st.Mode == "fixed"
			span := st.SpanHz
			if span <= 0 {
				span = 100000
			}
			lowEdge := center - span/2
			highEdge := center + span/2

			bins := make([]byte, binsCount)
			if st.Hold && len(lastBins) == binsCount {
				copy(bins, lastBins)
			} else {
				refShift := float64(st.RefDB) * 2.5
				for i := 0; i < binsCount; i++ {
					relHz := (float64(i)/float64(binsCount-1) - 0.5) * span
					v := 32.0 + rng.Float64()*14.0 + refShift
					for _, c := range carriers {
						fading := 0.72 + 0.28*math.Sin(t*1.3+c.phase)
						d := (relHz - c.offsetHz) / c.widthHz
						v += c.amp * fading * math.Exp(-0.5*d*d)
					}
					if v < 0 {
						v = 0
					} else if v > 255 {
						v = 255
					}
					bins[i] = byte(v)
				}
				lastBins = bins
			}

			freqA, freqB := center, span
			if fixed {
				freqA, freqB = lowEdge, highEdge
			}

			emit(Frame{
				Seq:  uint16(m.seq.Add(1)),
				TsMs: uint32(now.Sub(start).Milliseconds()),
				Meta: FrameMeta{
					ScopeID:     0,
					AxisKnown:   true,
					FixedMode:   fixed,
					FreqA:       freqA,
					FreqB:       freqB,
					SignalMinDB: -60,
					SignalMaxDB: 0,
				},
				Bins: bins,
			})
		}
	}
}
