package hamlib

/*
#include <hamlib/rig.h>
#include <stdint.h>
#include <stdlib.h>

extern void hamlibRegisterSpectrumCB(RIG *rig, void *arg);
*/
import "C"
import (
	"runtime/cgo"
	"unsafe"
)

// Spectrum scope function & level constants.
const (
	FuncSpectrum     = C.RIG_FUNC_SPECTRUM
	FuncSpectrumHold = C.RIG_FUNC_SPECTRUM_HOLD

	LevelSpectrumMode = C.RIG_LEVEL_SPECTRUM_MODE
	LevelSpectrumSpan = C.RIG_LEVEL_SPECTRUM_SPAN
	LevelSpectrumRef  = C.RIG_LEVEL_SPECTRUM_REF
)

// SpectrumMode mirrors enum rig_spectrum_mode_e.
type SpectrumMode int

const (
	SpectrumModeNone         SpectrumMode = C.RIG_SPECTRUM_MODE_NONE
	SpectrumModeCenter       SpectrumMode = C.RIG_SPECTRUM_MODE_CENTER
	SpectrumModeFixed        SpectrumMode = C.RIG_SPECTRUM_MODE_FIXED
	SpectrumModeCenterScroll SpectrumMode = C.RIG_SPECTRUM_MODE_CENTER_SCROLL
	SpectrumModeFixedScroll  SpectrumMode = C.RIG_SPECTRUM_MODE_FIXED_SCROLL
)

var spectrumModeNames = []struct {
	mode SpectrumMode
	name string
}{
	{SpectrumModeCenter, "center"},
	{SpectrumModeFixed, "fixed"},
	{SpectrumModeCenterScroll, "center_scroll"},
	{SpectrumModeFixedScroll, "fixed_scroll"},
}

// String returns a short canonical name for a SpectrumMode.
func (m SpectrumMode) String() string {
	for _, e := range spectrumModeNames {
		if e.mode == m {
			return e.name
		}
	}
	return "none"
}

// ParseSpectrumMode converts a short canonical name back to SpectrumMode.
func ParseSpectrumMode(s string) SpectrumMode {
	for _, e := range spectrumModeNames {
		if e.name == s {
			return e.mode
		}
	}
	return SpectrumModeNone
}

// SpectrumScope describes one spectrum scope channel on a rig (e.g. 0=Main, 1=Sub).
type SpectrumScope struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// SpectrumCaps summarizes a rig's declared spectrum scope capabilities.
type SpectrumCaps struct {
	Supported bool            `json:"supported"`
	Scopes    []SpectrumScope `json:"scopes,omitempty"`
	Modes     []string        `json:"modes,omitempty"`
	SpansHz   []float64       `json:"spans_hz,omitempty"`
	CanHold   bool            `json:"can_hold"`
	CanMode   bool            `json:"can_mode"`
	CanSpan   bool            `json:"can_span"`
	CanRef    bool            `json:"can_ref"`
}

// SpectrumLine is a Go-owned copy of a single Hamlib rig_spectrum_line delivery.
type SpectrumLine struct {
	ID                int
	DataLevelMin      int
	DataLevelMax      int
	SignalStrengthMin float64
	SignalStrengthMax float64
	Mode              SpectrumMode
	CenterFreq        float64
	SpanFreq          float64
	LowEdgeFreq       float64
	HighEdgeFreq      float64
	Data              []byte
}

// SpectrumCallback receives copied spectrum lines from Hamlib's async/network thread.
// Implementations MUST NOT call back into any Rig method or acquire the Rig CAT lock.
type SpectrumCallback func(line SpectrumLine)

//export goSpectrumCallback
func goSpectrumCallback(handleVal C.uintptr_t, line *C.struct_rig_spectrum_line) C.int {
	if handleVal == 0 || line == nil {
		return C.RIG_OK
	}
	r, ok := cgo.Handle(uintptr(handleVal)).Value().(*Rig)
	if !ok || r == nil {
		return C.RIG_OK
	}

	r.spectrumMu.Lock()
	cb := r.spectrumCB
	r.spectrumMu.Unlock()
	if cb == nil {
		return C.RIG_OK
	}

	n := int(line.spectrum_data_length)
	if n <= 0 || line.spectrum_data == nil {
		return C.RIG_OK
	}
	n = min(n, C.HAMLIB_MAX_SPECTRUM_DATA)

	cb(SpectrumLine{
		ID:                int(line.id),
		DataLevelMin:      int(line.data_level_min),
		DataLevelMax:      int(line.data_level_max),
		SignalStrengthMin: float64(line.signal_strength_min),
		SignalStrengthMax: float64(line.signal_strength_max),
		Mode:              SpectrumMode(line.spectrum_mode),
		CenterFreq:        float64(line.center_freq),
		SpanFreq:          float64(line.span_freq),
		LowEdgeFreq:       float64(line.low_edge_freq),
		HighEdgeFreq:      float64(line.high_edge_freq),
		Data:              C.GoBytes(unsafe.Pointer(line.spectrum_data), C.int(n)),
	})
	return C.RIG_OK
}

// SupportsSpectrum reports whether the opened rig declares spectrum scope support.
func (r *Rig) SupportsSpectrum() bool {
	if r == nil || r.handle == nil || r.handle.caps == nil {
		return false
	}
	c := r.handle.caps
	return (uint64(c.has_set_func)&FuncSpectrum) != 0 || c.spectrum_scopes[0].name != nil
}

// GetSpectrumCaps reads the rig's static spectrum capabilities directly from Hamlib rig_caps.
func (r *Rig) GetSpectrumCaps() SpectrumCaps {
	if r == nil || r.handle == nil || r.handle.caps == nil {
		return SpectrumCaps{}
	}
	c := r.handle.caps
	setFuncs := uint64(c.has_set_func)
	setLevels := uint64(c.has_set_level)
	caps := SpectrumCaps{
		Supported: r.SupportsSpectrum(),
		CanHold:   (setFuncs & FuncSpectrumHold) != 0,
		CanMode:   (setLevels & LevelSpectrumMode) != 0,
		CanSpan:   (setLevels & LevelSpectrumSpan) != 0,
		CanRef:    (setLevels & LevelSpectrumRef) != 0,
	}

	for _, sc := range c.spectrum_scopes {
		if sc.name == nil {
			break
		}
		caps.Scopes = append(caps.Scopes, SpectrumScope{ID: int(sc.id), Name: C.GoString(sc.name)})
	}
	for _, m := range c.spectrum_modes {
		sm := SpectrumMode(m)
		if sm == SpectrumModeNone {
			break
		}
		caps.Modes = append(caps.Modes, sm.String())
	}
	for _, sp := range c.spectrum_spans {
		if sp <= 0 {
			break
		}
		caps.SpansHz = append(caps.SpansHz, float64(sp))
	}

	return caps
}

// SetSpectrumCallback registers or replaces the Go callback receiving spectrum lines.
// The underlying cgo.Handle stays pinned until Rig.Close finishes rig_close, preventing UAF
// if Hamlib's async/network thread fires concurrently with callback changes.
func (r *Rig) SetSpectrumCallback(cb SpectrumCallback) {
	if r == nil || r.handle == nil {
		return
	}
	r.spectrumMu.Lock()
	r.spectrumCB = cb
	needRegister := r.spectrumHandle == 0
	if needRegister {
		h := cgo.NewHandle(r)
		ptr := C.malloc(C.size_t(unsafe.Sizeof(C.uintptr_t(0))))
		*(*C.uintptr_t)(ptr) = C.uintptr_t(uintptr(h))
		r.spectrumHandle = uintptr(h)
		r.spectrumHandlePtr = ptr
	}
	ptr := r.spectrumHandlePtr
	r.spectrumMu.Unlock()

	if needRegister {
		C.hamlibRegisterSpectrumCB(r.handle, ptr)
	}
}

// ClearSpectrumCallback detaches the Go callback without freeing the pinned cgo.Handle.
func (r *Rig) ClearSpectrumCallback() {
	if r == nil {
		return
	}
	r.spectrumMu.Lock()
	r.spectrumCB = nil
	r.spectrumMu.Unlock()
}

// detachSpectrumBeforeClose unregisters the C callback prior to rig_close.
func (r *Rig) detachSpectrumBeforeClose() {
	r.ClearSpectrumCallback()
	if r.handle != nil {
		C.hamlibRegisterSpectrumCB(r.handle, nil)
	}
}

// freeSpectrumAfterClose releases the pinned cgo.Handle and C arg memory after rig_close
// has joined all Hamlib background threads.
func (r *Rig) freeSpectrumAfterClose() {
	r.spectrumMu.Lock()
	h := r.spectrumHandle
	ptr := r.spectrumHandlePtr
	r.spectrumHandle = 0
	r.spectrumHandlePtr = nil
	r.spectrumCB = nil
	r.spectrumMu.Unlock()

	if h != 0 {
		cgo.Handle(h).Delete()
	}
	if ptr != nil {
		C.free(ptr)
	}
}
