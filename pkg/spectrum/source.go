package spectrum

import "context"

// ScopeInfo describes a selectable spectrum scope channel (e.g. 0=Main, 1=Sub).
type ScopeInfo struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// Caps describes the static capabilities of the active spectrum source.
type Caps struct {
	Source      string      `json:"source"`
	Bins        int         `json:"bins"`
	NominalFPS  float64     `json:"nominalFps"`
	Scopes      []ScopeInfo `json:"scopes,omitempty"`
	Modes       []string    `json:"modes,omitempty"`
	SpansHz     []float64   `json:"spansHz,omitempty"`
	CanHold     bool        `json:"canHold"`
	CanMode     bool        `json:"canMode"`
	CanSpan     bool        `json:"canSpan"`
	CanRef      bool        `json:"canRef"`
	SignalMinDB float64     `json:"signalMinDb"`
	SignalMaxDB float64     `json:"signalMaxDb"`
}

// SourceState represents mutable source-side spectrum settings.
type SourceState struct {
	ScopeID int     `json:"scopeId"`
	Mode    string  `json:"mode,omitempty"`
	SpanHz  float64 `json:"spanHz,omitempty"`
	RefDB   float32 `json:"refDb"`
	Hold    bool    `json:"hold"`
}

// ControlCmd is a client-initiated spectrum control message.
type ControlCmd struct {
	Type    string  `json:"type"`
	SpanHz  float64 `json:"spanHz,omitempty"`
	Mode    string  `json:"mode,omitempty"`
	RefDB   float32 `json:"refDb,omitempty"`
	Hold    bool    `json:"hold,omitempty"`
	ScopeID int     `json:"scopeId,omitempty"`
}

// FrameMeta holds per-frame frequency axis and scope metadata embedded in binary frames.
type FrameMeta struct {
	ScopeID     uint8
	AxisKnown   bool
	FixedMode   bool // false: FreqA=centerHz, FreqB=spanHz; true: FreqA=lowEdgeHz, FreqB=highEdgeHz
	TXPaused    bool
	FreqA       float64
	FreqB       float64
	SignalMinDB float64
	SignalMaxDB float64
}

// Frame is a single normalized spectrum line (0..255 where 255 is strongest).
type Frame struct {
	Seq  uint16
	TsMs uint32
	Meta FrameMeta
	Bins []byte
}

// Source produces normalized spectrum frames until ctx is canceled or a fatal error occurs.
type Source interface {
	Name() string
	Caps() Caps
	Run(ctx context.Context, emit func(Frame)) error
}

// Controller is optionally implemented by sources supporting live rig-side spectrum controls.
type Controller interface {
	State() SourceState
	ApplyControl(cmd ControlCmd) (SourceState, error)
}

// PTTListener is optionally implemented by sources that pause/resync around TX (e.g. Yaesu FT-710).
type PTTListener interface {
	OnPTT(tx bool)
}

// FreqListener is optionally implemented by sources that build frequency axes from CAT state.
type FreqListener interface {
	OnFreq(freqHz float64)
}

// StateObservable is optionally implemented by sources that push asynchronous state changes
// (e.g. front-panel knob adjustments polled from CAT).
type StateObservable interface {
	SetStateObserver(fn func(SourceState))
}
