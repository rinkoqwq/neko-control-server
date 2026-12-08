package hamlib

/*
#include <hamlib/rig.h>
#include <stdint.h>
#include <stdlib.h>

extern void hamlibRegisterSpectrumCB(RIG *rig, void *arg);
extern int hamlibRigSupportsSpectrum(RIG *rig);
extern int hamlibRigSpectrumScopeCount(RIG *rig);
extern int hamlibRigSpectrumScopeAt(RIG *rig, int idx, int *idOut, const char **nameOut);
extern int hamlibRigSpectrumModeCount(RIG *rig);
extern int hamlibRigSpectrumModeAt(RIG *rig, int idx);
extern int hamlibRigSpectrumSpanCount(RIG *rig);
extern double hamlibRigSpectrumSpanAt(RIG *rig, int idx);
extern int hamlibRigSpectrumAvgCount(RIG *rig);
extern int hamlibRigSpectrumAvgAt(RIG *rig, int idx, int *idOut, const char **nameOut);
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

	LevelSpectrumMode     = C.RIG_LEVEL_SPECTRUM_MODE
	LevelSpectrumSpan     = C.RIG_LEVEL_SPECTRUM_SPAN
	LevelSpectrumEdgeLow  = C.RIG_LEVEL_SPECTRUM_EDGE_LOW
	LevelSpectrumEdgeHigh = C.RIG_LEVEL_SPECTRUM_EDGE_HIGH
	LevelSpectrumSpeed    = C.RIG_LEVEL_SPECTRUM_SPEED
	LevelSpectrumRef      = C.RIG_LEVEL_SPECTRUM_REF
	LevelSpectrumAvg      = C.RIG_LEVEL_SPECTRUM_AVG
	LevelSpectrumAtt      = C.RIG_LEVEL_SPECTRUM_ATT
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

// String returns a short canonical name for a SpectrumMode.
func (m SpectrumMode) String() string {
	switch m {
	case SpectrumModeCenter:
		return "center"
	case SpectrumModeFixed:
		return "fixed"
	case SpectrumModeCenterScroll:
		return "center_scroll"
	case SpectrumModeFixedScroll:
		return "fixed_scroll"
	default:
		return "none"
	}
}

// ParseSpectrumMode converts a short canonical name back to SpectrumMode.
func ParseSpectrumMode(s string) SpectrumMode {
	switch s {
	case "center":
		return SpectrumModeCenter
	case "fixed":
		return SpectrumModeFixed
	case "center_scroll":
		return SpectrumModeCenterScroll
	case "fixed_scroll":
		return SpectrumModeFixedScroll
	default:
		return SpectrumModeNone
	}
}

// SpectrumScope describes one spectrum scope channel on a rig (e.g. 0=Main, 1=Sub).
type SpectrumScope struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// SpectrumAvgMode describes a rig-supported spectrum averaging mode.
type SpectrumAvgMode struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// SpectrumCaps summarizes a rig's declared spectrum scope capabilities.
type SpectrumCaps struct {
	Supported bool              `json:"supported"`
	Scopes    []SpectrumScope   `json:"scopes,omitempty"`
	Modes     []string          `json:"modes,omitempty"`
	SpansHz   []float64         `json:"spans_hz,omitempty"`
	AvgModes  []SpectrumAvgMode `json:"avg_modes,omitempty"`
	CanHold   bool              `json:"can_hold"`
	CanMode   bool              `json:"can_mode"`
	CanSpan   bool              `json:"can_span"`
	CanRef    bool              `json:"can_ref"`
	CanSpeed  bool              `json:"can_speed"`
	CanAvg    bool              `json:"can_avg"`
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
	h := cgo.Handle(uintptr(handleVal))
	r, ok := h.Value().(*Rig)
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
	if n > C.HAMLIB_MAX_SPECTRUM_DATA {
		n = C.HAMLIB_MAX_SPECTRUM_DATA
	}
	data := C.GoBytes(unsafe.Pointer(line.spectrum_data), C.int(n))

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
		Data:              data,
	})
	return C.RIG_OK
}

// SupportsSpectrum reports whether the opened rig declares spectrum scope support.
func (r *Rig) SupportsSpectrum() bool {
	if r == nil || r.handle == nil {
		return false
	}
	return C.hamlibRigSupportsSpectrum(r.handle) != 0
}

// GetSpectrumCaps reads the rig's static spectrum capabilities from Hamlib caps.
func (r *Rig) GetSpectrumCaps() SpectrumCaps {
	if r == nil || r.handle == nil {
		return SpectrumCaps{}
	}
	setFuncs := r.HasSetFunc()
	setLevels := r.HasSetLevel()
	caps := SpectrumCaps{
		Supported: C.hamlibRigSupportsSpectrum(r.handle) != 0,
		CanHold:   (setFuncs & FuncSpectrumHold) != 0,
		CanMode:   (setLevels & LevelSpectrumMode) != 0,
		CanSpan:   (setLevels & LevelSpectrumSpan) != 0,
		CanRef:    (setLevels & LevelSpectrumRef) != 0,
		CanSpeed:  (setLevels & LevelSpectrumSpeed) != 0,
		CanAvg:    (setLevels & LevelSpectrumAvg) != 0,
	}

	scCount := int(C.hamlibRigSpectrumScopeCount(r.handle))
	for i := 0; i < scCount; i++ {
		var id C.int
		var name *C.char
		if C.hamlibRigSpectrumScopeAt(r.handle, C.int(i), &id, &name) != 0 && name != nil {
			caps.Scopes = append(caps.Scopes, SpectrumScope{
				ID:   int(id),
				Name: C.GoString(name),
			})
		}
	}

	mCount := int(C.hamlibRigSpectrumModeCount(r.handle))
	for i := 0; i < mCount; i++ {
		m := SpectrumMode(C.hamlibRigSpectrumModeAt(r.handle, C.int(i)))
		if m != SpectrumModeNone {
			caps.Modes = append(caps.Modes, m.String())
		}
	}

	spCount := int(C.hamlibRigSpectrumSpanCount(r.handle))
	for i := 0; i < spCount; i++ {
		hz := float64(C.hamlibRigSpectrumSpanAt(r.handle, C.int(i)))
		if hz > 0 {
			caps.SpansHz = append(caps.SpansHz, hz)
		}
	}

	avgCount := int(C.hamlibRigSpectrumAvgCount(r.handle))
	for i := 0; i < avgCount; i++ {
		var id C.int
		var name *C.char
		if C.hamlibRigSpectrumAvgAt(r.handle, C.int(i), &id, &name) != 0 && name != nil {
			caps.AvgModes = append(caps.AvgModes, SpectrumAvgMode{
				ID:   int(id),
				Name: C.GoString(name),
			})
		}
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
