// Package hamlib provides Go bindings for Hamlib via Cgo.
// Hamlib is a library for controlling amateur radio transceivers and receivers.
package hamlib

/*
#cgo CFLAGS: -I/usr/local/include
#cgo LDFLAGS: -L/usr/local/lib -lhamlib
#include <hamlib/rig.h>
#include <stdlib.h>
#include <string.h>

// Cgo cannot access C union fields directly, so we use helper functions.
static int value_get_int(value_t *v) { return v->i; }
static void value_set_int(value_t *v, int i) { v->i = i; }
static float value_get_float(value_t *v) { return v->f; }
static void value_set_float(value_t *v, float f) { v->f = f; }
static const char* value_get_cs(value_t *v) { return v->cs; }
static void value_set_str(value_t *v, char *s) { v->s = s; }

// rig_list_foreach callback: collect model entries into a static array.
typedef struct {
    int model;
    char mfg_name[128];
    char model_name[128];
    int port_type;
    int has_net_auth;
    int supports_stream;
    int supports_spectrum;
} rig_list_entry_t;

#define MAX_RIG_ENTRIES 4096
rig_list_entry_t rig_list_buf[MAX_RIG_ENTRIES];
int rig_list_count = 0;

static int caps_has_confparam(const struct rig_caps *caps, const char *name) {
    if (!caps || !caps->cfgparams) return 0;
    for (int i = 0; caps->cfgparams[i].token != RIG_CONF_END; i++) {
        if (caps->cfgparams[i].name && strcmp(caps->cfgparams[i].name, name) == 0) {
            return 1;
        }
    }
    return 0;
}

static int collect_rig_cb(const struct rig_caps *caps, void *data) {
    (void)data;
    if (rig_list_count < MAX_RIG_ENTRIES) {
        rig_list_buf[rig_list_count].model = caps->rig_model;
        strncpy(rig_list_buf[rig_list_count].mfg_name, caps->mfg_name, 127);
        rig_list_buf[rig_list_count].mfg_name[127] = 0;
        strncpy(rig_list_buf[rig_list_count].model_name, caps->model_name, 127);
        rig_list_buf[rig_list_count].model_name[127] = 0;
        rig_list_buf[rig_list_count].port_type = (int)caps->port_type;
        rig_list_buf[rig_list_count].has_net_auth = caps_has_confparam(caps, "net_username");
        rig_list_buf[rig_list_count].supports_stream = (caps->stream_open != NULL) ? 1 : 0;
        rig_list_buf[rig_list_count].supports_spectrum =
            (((caps->has_set_func & RIG_FUNC_SPECTRUM) != 0) ||
             (caps->spectrum_scopes[0].name != NULL)) ? 1 : 0;
        rig_list_count++;
    }
    return 1;
}

static int do_list_rigs() {
    rig_list_count = 0;
    rig_load_all_backends();
    return rig_list_foreach(collect_rig_cb, NULL);
}

static int rig_port_type_of(RIG *rig) {
    if (!rig || !rig->caps) return RIG_PORT_NONE;
    return (int)rig->caps->port_type;
}
*/
import "C"
import (
	"errors"
	"fmt"
	"sync"
	"unsafe"
)

// ---------------------------------------------------------------------------
// Model IDs
// ---------------------------------------------------------------------------

const (
	ModelDummy     = C.RIG_MODEL_DUMMY
	ModelNetRigctl = C.RIG_MODEL_NETRIGCTL
)

// ---------------------------------------------------------------------------
// VFO selectors
// ---------------------------------------------------------------------------

const (
	VFONone    = C.RIG_VFO_NONE
	VFOA       = C.RIG_VFO_A
	VFOB       = C.RIG_VFO_B
	VFOC       = C.RIG_VFO_C
	VFOCurrent = C.RIG_VFO_CURR
	VFOTX      = C.RIG_VFO_TX
	VFORX      = C.RIG_VFO_RX
)

// ---------------------------------------------------------------------------
// Mode constants
// ---------------------------------------------------------------------------

const (
	ModeNone   = C.RIG_MODE_NONE
	ModeAM     = C.RIG_MODE_AM
	ModeCW     = C.RIG_MODE_CW
	ModeUSB    = C.RIG_MODE_USB
	ModeLSB    = C.RIG_MODE_LSB
	ModeRTTY   = C.RIG_MODE_RTTY
	ModeFM     = C.RIG_MODE_FM
	ModeWFM    = C.RIG_MODE_WFM
	ModeCWR    = C.RIG_MODE_CWR
	ModeRTTYR  = C.RIG_MODE_RTTYR
	ModeAMS    = C.RIG_MODE_AMS
	ModePktLSB = C.RIG_MODE_PKTLSB
	ModePktUSB = C.RIG_MODE_PKTUSB
	ModePktFM  = C.RIG_MODE_PKTFM
	ModeFMN    = C.RIG_MODE_FMN
	ModePktAM  = C.RIG_MODE_PKTAM
	ModeDSB    = C.RIG_MODE_DSB
	ModeFAX    = C.RIG_MODE_FAX
	ModeSAM    = C.RIG_MODE_SAM
	ModeSAL    = C.RIG_MODE_SAL
	ModeSAH    = C.RIG_MODE_SAH
)

// PassbandNormal requests the default passband for a mode.
const PassbandNormal = C.RIG_PASSBAND_NORMAL
// PassbandNoChange tells hamlib to leave the passband unchanged.
const PassbandNoChange = C.RIG_PASSBAND_NOCHANGE

// ---------------------------------------------------------------------------
// PTT state
// ---------------------------------------------------------------------------

const (
	PTTOff    = C.RIG_PTT_OFF
	PTTOn     = C.RIG_PTT_ON
	PTTOnMic  = C.RIG_PTT_ON_MIC
	PTTOnData = C.RIG_PTT_ON_DATA
)

// ---------------------------------------------------------------------------
// DCD state
// ---------------------------------------------------------------------------

const (
	DCDOff = C.RIG_DCD_OFF
	DCDOn  = C.RIG_DCD_ON
)

// ---------------------------------------------------------------------------
// Repeater shift
// ---------------------------------------------------------------------------

const (
	RPTShiftNone  = C.RIG_RPT_SHIFT_NONE
	RPTShiftMinus = C.RIG_RPT_SHIFT_MINUS
	RPTShiftPlus  = C.RIG_RPT_SHIFT_PLUS
)

// ---------------------------------------------------------------------------
// Split
// ---------------------------------------------------------------------------

const (
	SplitOff = C.RIG_SPLIT_OFF
	SplitOn  = C.RIG_SPLIT_ON
)

// ---------------------------------------------------------------------------
// Power stat
// ---------------------------------------------------------------------------

const (
	PowerOff     = C.RIG_POWER_OFF
	PowerOn      = C.RIG_POWER_ON
	PowerStandby = C.RIG_POWER_STANDBY
)

// ---------------------------------------------------------------------------
// Reset
// ---------------------------------------------------------------------------

const (
	ResetNone   = C.RIG_RESET_NONE
	ResetSoft   = C.RIG_RESET_SOFT
	ResetVFO    = C.RIG_RESET_VFO
	ResetMcall  = C.RIG_RESET_MCALL
	ResetMaster = C.RIG_RESET_MASTER
)

// ---------------------------------------------------------------------------
// VFO operations
// ---------------------------------------------------------------------------

const (
	VFOOpNone     = C.RIG_OP_NONE
	VFOOpCopy     = C.RIG_OP_CPY
	VFOOpXchg     = C.RIG_OP_XCHG
	VFOOpFromVFO  = C.RIG_OP_FROM_VFO
	VFOOpToVFO    = C.RIG_OP_TO_VFO
	VFOOpMCL      = C.RIG_OP_MCL
	VFOOpUp       = C.RIG_OP_UP
	VFOOpDown     = C.RIG_OP_DOWN
	VFOOpBandUp   = C.RIG_OP_BAND_UP
	VFOOpBandDown = C.RIG_OP_BAND_DOWN
	VFOOpLeft     = C.RIG_OP_LEFT
	VFOOpRight    = C.RIG_OP_RIGHT
	VFOOpTune     = C.RIG_OP_TUNE
	VFOOpToggle   = C.RIG_OP_TOGGLE
)

// ---------------------------------------------------------------------------
// Scan
// ---------------------------------------------------------------------------

const (
	ScanNone = C.RIG_SCAN_NONE
	ScanMem  = C.RIG_SCAN_MEM
	ScanSLCT = C.RIG_SCAN_SLCT
	ScanPrio = C.RIG_SCAN_PRIO
	ScanProg = C.RIG_SCAN_PROG
	ScanDelta = C.RIG_SCAN_DELTA
	ScanVFO  = C.RIG_SCAN_VFO
	ScanStop = C.RIG_SCAN_STOP
)

// ---------------------------------------------------------------------------
// Level constants (setting_t)
// ---------------------------------------------------------------------------

const (
	LevelNone        = C.RIG_LEVEL_NONE
	LevelPreamp      = C.RIG_LEVEL_PREAMP
	LevelATT         = C.RIG_LEVEL_ATT
	LevelVoxDelay    = C.RIG_LEVEL_VOXDELAY
	LevelAF          = C.RIG_LEVEL_AF
	LevelRF          = C.RIG_LEVEL_RF
	LevelSQL         = C.RIG_LEVEL_SQL
	LevelIF          = C.RIG_LEVEL_IF
	LevelAPF         = C.RIG_LEVEL_APF
	LevelNR          = C.RIG_LEVEL_NR
	LevelPBTIn       = C.RIG_LEVEL_PBT_IN
	LevelPBTOut      = C.RIG_LEVEL_PBT_OUT
	LevelCWPitch     = C.RIG_LEVEL_CWPITCH
	LevelRFPower     = C.RIG_LEVEL_RFPOWER
	LevelMicGain     = C.RIG_LEVEL_MICGAIN
	LevelKeySpd      = C.RIG_LEVEL_KEYSPD
	LevelNotchF      = C.RIG_LEVEL_NOTCHF
	LevelComp        = C.RIG_LEVEL_COMP
	LevelAGC         = C.RIG_LEVEL_AGC
	LevelBkInDL      = C.RIG_LEVEL_BKINDL
	LevelBalance     = C.RIG_LEVEL_BALANCE
	LevelMeter       = C.RIG_LEVEL_METER
	LevelVoxGain     = C.RIG_LEVEL_VOXGAIN
	LevelAntiVox     = C.RIG_LEVEL_ANTIVOX
	LevelSlopeLow    = C.RIG_LEVEL_SLOPE_LOW
	LevelSlopeHigh   = C.RIG_LEVEL_SLOPE_HIGH
	LevelBkInDlyMs   = C.RIG_LEVEL_BKIN_DLYMS
	LevelRawStr      = C.RIG_LEVEL_RAWSTR
	LevelSWR         = C.RIG_LEVEL_SWR
	LevelALC         = C.RIG_LEVEL_ALC
	LevelStrength    = C.RIG_LEVEL_STRENGTH
	LevelRFPowerMeter = C.RIG_LEVEL_RFPOWER_METER
	LevelCompMeter   = C.RIG_LEVEL_COMP_METER
	LevelVDMeter     = C.RIG_LEVEL_VD_METER
	LevelIDMeter     = C.RIG_LEVEL_ID_METER
	LevelNotchFRaw   = C.RIG_LEVEL_NOTCHF_RAW
	LevelMonitorGain = C.RIG_LEVEL_MONITOR_GAIN
	LevelNB          = C.RIG_LEVEL_NB
	LevelUSBAF       = C.RIG_LEVEL_USB_AF
	LevelUSBAFInput  = C.RIG_LEVEL_USB_AF_INPUT
	LevelAGCTime     = C.RIG_LEVEL_AGC_TIME

	LevelFloatList    = C.RIG_LEVEL_FLOAT_LIST
	LevelReadonlyList = C.RIG_LEVEL_READONLY_LIST
)

// ---------------------------------------------------------------------------
// Function constants (setting_t for rig_set_func/rig_get_func)
// ---------------------------------------------------------------------------

const (
	FuncNone    = C.RIG_FUNC_NONE
	FuncFAGC    = C.RIG_FUNC_FAGC
	FuncNB      = C.RIG_FUNC_NB
	FuncCOMP    = C.RIG_FUNC_COMP
	FuncVOX     = C.RIG_FUNC_VOX
	FuncTONE    = C.RIG_FUNC_TONE
	FuncTSQL    = C.RIG_FUNC_TSQL
	FuncSBKIN   = C.RIG_FUNC_SBKIN
	FuncFBKIN   = C.RIG_FUNC_FBKIN
	FuncANF     = C.RIG_FUNC_ANF
	FuncNR      = C.RIG_FUNC_NR
	FuncAIP     = C.RIG_FUNC_AIP
	FuncAPF     = C.RIG_FUNC_APF
	FuncMON     = C.RIG_FUNC_MON
	FuncMN      = C.RIG_FUNC_MN
	FuncRF      = C.RIG_FUNC_RF
	FuncARO     = C.RIG_FUNC_ARO
	FuncLOCK    = C.RIG_FUNC_LOCK
	FuncMUTE    = C.RIG_FUNC_MUTE
	FuncVSC     = C.RIG_FUNC_VSC
	FuncREV     = C.RIG_FUNC_REV
	FuncSQL     = C.RIG_FUNC_SQL
	FuncABM     = C.RIG_FUNC_ABM
	FuncBC      = C.RIG_FUNC_BC
	FuncMBC     = C.RIG_FUNC_MBC
	FuncRIT     = C.RIG_FUNC_RIT
	FuncAFC     = C.RIG_FUNC_AFC
	FuncSATMODE = C.RIG_FUNC_SATMODE
	FuncSCOPE   = C.RIG_FUNC_SCOPE
)

// ---------------------------------------------------------------------------
// Parm constants
// ---------------------------------------------------------------------------

const (
	ParmNone       = C.RIG_PARM_NONE
	ParmANN        = C.RIG_PARM_ANN
	ParmAPO        = C.RIG_PARM_APO
	ParmBacklight  = C.RIG_PARM_BACKLIGHT
	ParmBeep       = C.RIG_PARM_BEEP
	ParmTime       = C.RIG_PARM_TIME
	ParmBat        = C.RIG_PARM_BAT
	ParmKeylight   = C.RIG_PARM_KEYLIGHT
)

// ---------------------------------------------------------------------------
// Debug levels
// ---------------------------------------------------------------------------

const (
	DebugNone    = C.RIG_DEBUG_NONE
	DebugBug     = C.RIG_DEBUG_BUG
	DebugErr     = C.RIG_DEBUG_ERR
	DebugWarn    = C.RIG_DEBUG_WARN
	DebugVerbose = C.RIG_DEBUG_VERBOSE
	DebugTrace   = C.RIG_DEBUG_TRACE
)

// ---------------------------------------------------------------------------
// Error type
// ---------------------------------------------------------------------------

const (
	ErrTimeout = -int(C.RIG_ETIMEOUT)
	ErrIO      = -int(C.RIG_EIO)
	ErrProto   = -int(C.RIG_EPROTO)
	ErrNavail  = -int(C.RIG_ENAVAIL)
)

type Error struct {
	Code    int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("hamlib: %s (code %d)", e.Message, e.Code)
}

// IsTimeout reports whether err is a Hamlib timeout error (-RIG_ETIMEOUT).
func IsTimeout(err error) bool {
	var he *Error
	return errors.As(err, &he) && (he.Code == ErrTimeout || he.Code == -ErrTimeout)
}

// IsNavail reports whether err is a Hamlib unavailable/closing error (-RIG_ENAVAIL).
func IsNavail(err error) bool {
	var he *Error
	return errors.As(err, &he) && (he.Code == ErrNavail || he.Code == -ErrNavail)
}

// IsProto reports whether err is a Hamlib protocol error (-RIG_EPROTO).
func IsProto(err error) bool {
	var he *Error
	return errors.As(err, &he) && (he.Code == ErrProto || he.Code == -ErrProto)
}

func checkError(code C.int) error {
	if code == C.RIG_OK {
		return nil
	}
	msg := C.GoString(C.rigerror(code))
	return &Error{Code: int(code), Message: msg}
}

// LevelIsFloat returns true if the given level setting uses a float value.
func LevelIsFloat(level uint64) bool {
	return (level & LevelFloatList) != 0
}

// SetDebugLevel sets the global Hamlib debug verbosity.
func SetDebugLevel(level int) {
	C.rig_set_debug(C.enum_rig_debug_level_e(level))
}

// Version returns the Hamlib library version string.
func Version() string {
	return C.GoString(C.rig_version())
}

// ===========================================================================
// Rig type
// ===========================================================================

// Rig represents an opened amateur radio transceiver connection.
type Rig struct {
	handle *C.RIG

	streamMu sync.Mutex
	streams  map[*Stream]struct{}

	spectrumMu        sync.Mutex
	spectrumCB        SpectrumCallback
	spectrumHandle    uintptr
	spectrumHandlePtr unsafe.Pointer
}

// OpenConfig holds all parameters used to open a rig connection (serial, network, or Icom Network).
type OpenConfig struct {
	Model            uint32
	Port             string // Serial device path or network host/IP
	BaudRate         int
	StopBits         int
	EnableAsync      bool // Enables Hamlib async_data_handler on serial ports (required for serial Icom spectrum)
	NetUsername      string
	NetPassword      string
	NetControlPort   int
	NetRadioIndex    int // >= 0 selects radio by index; < 0 selects by NetRadioName/model name
	NetRadioName     string
	NetSampleRate    int
	NetTXEnable      *bool // nil defaults to true
	NetAutoReconnect bool
}

// Open initializes and opens a connection to a rig with the given model ID.
func Open(model uint32) (*Rig, error) {
	return OpenWithConfig(OpenConfig{Model: model})
}

// OpenWithPort initializes a rig with the given serial/network port and opens it.
// baudRate and stopBits are optional — pass 0 to use the rig's default values.
func OpenWithPort(model uint32, port string, baudRate, stopBits int) (*Rig, error) {
	return OpenWithConfig(OpenConfig{
		Model:    model,
		Port:     port,
		BaudRate: baudRate,
		StopBits: stopBits,
	})
}

// netSampleRateIndex maps Hz to Hamlib Icom Network's net_sample_rate combo index:
// 0=48000, 1=24000, 2=16000, 3=12000, 4=8000.
func netSampleRateIndex(hz int) int {
	switch hz {
	case 48000:
		return 0
	case 24000:
		return 1
	case 16000:
		return 2
	case 12000:
		return 3
	case 8000:
		return 4
	default:
		return 0
	}
}

// OpenWithConfig initializes a rig using serial or network configuration and opens it.
func OpenWithConfig(cfg OpenConfig) (*Rig, error) {
	handle := C.rig_init(C.rig_model_t(cfg.Model))
	if handle == nil {
		return nil, fmt.Errorf("hamlib: rig_init failed for model %d", cfg.Model)
	}

	cleanupOnErr := func(err error) (*Rig, error) {
		C.rig_cleanup(handle)
		return nil, err
	}

	lookupToken := func(name string) C.hamlib_token_t {
		cName := C.CString(name)
		defer C.free(unsafe.Pointer(cName))
		return C.rig_token_lookup(handle, cName)
	}

	setConf := func(name, value string) error {
		tok := lookupToken(name)
		if tok == C.RIG_CONF_END {
			return fmt.Errorf("unknown conf token %q", name)
		}
		cVal := C.CString(value)
		defer C.free(unsafe.Pointer(cVal))
		return checkError(C.rig_set_conf(handle, tok, cVal))
	}

	setConfIfSupported := func(name, value string) error {
		tok := lookupToken(name)
		if tok == C.RIG_CONF_END {
			return nil
		}
		cVal := C.CString(value)
		defer C.free(unsafe.Pointer(cVal))
		return checkError(C.rig_set_conf(handle, tok, cVal))
	}

	if cfg.Port != "" {
		if err := setConf("rig_pathname", cfg.Port); err != nil {
			return cleanupOnErr(fmt.Errorf("hamlib: set rig_pathname: %w", err))
		}
	}

	// Only apply serial port settings when the rig backend actually uses a serial port.
	if C.rig_port_type_of(handle) == C.RIG_PORT_SERIAL {
		if cfg.BaudRate > 0 {
			if err := setConf("serial_speed", fmt.Sprintf("%d", cfg.BaudRate)); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set serial_speed: %w", err))
			}
		}
		if cfg.StopBits > 0 {
			if err := setConf("stop_bits", fmt.Sprintf("%d", cfg.StopBits)); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set stop_bits: %w", err))
			}
		}
		if cfg.EnableAsync {
			// Serial Icom spectrum requires async_data_handler enabled before rig_open.
			// Custom/network backends (Icom Network 3095-3100) deliver async frames on their
			// own CI-V receive thread and must NOT set async=1.
			if err := setConfIfSupported("async", "1"); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set async: %w", err))
			}
		}
	}

	// Network-managed rig parameters (e.g. Icom RS-BA1/LAN Network models).
	if lookupToken("net_username") != C.RIG_CONF_END {
		if cfg.NetUsername != "" {
			if err := setConf("net_username", cfg.NetUsername); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set net_username: %w", err))
			}
		}
		if cfg.NetPassword != "" {
			if err := setConf("net_password", cfg.NetPassword); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set net_password: %w", err))
			}
		}
		if cfg.NetControlPort > 0 {
			if err := setConfIfSupported("net_control_port", fmt.Sprintf("%d", cfg.NetControlPort)); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set net_control_port: %w", err))
			}
		}
		if cfg.NetRadioName != "" {
			if err := setConfIfSupported("net_radio_name", cfg.NetRadioName); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set net_radio_name: %w", err))
			}
			_ = setConfIfSupported("net_radio_index", "-1")
		} else if cfg.NetRadioIndex >= 0 {
			if err := setConfIfSupported("net_radio_index", fmt.Sprintf("%d", cfg.NetRadioIndex)); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set net_radio_index: %w", err))
			}
		}
		if cfg.NetSampleRate > 0 {
			rateIdx := netSampleRateIndex(cfg.NetSampleRate)
			if err := setConfIfSupported("net_sample_rate", fmt.Sprintf("%d", rateIdx)); err != nil {
				return cleanupOnErr(fmt.Errorf("hamlib: set net_sample_rate: %w", err))
			}
		}
		txEnable := "1"
		if cfg.NetTXEnable != nil && !*cfg.NetTXEnable {
			txEnable = "0"
		}
		if err := setConfIfSupported("net_tx_enable", txEnable); err != nil {
			return cleanupOnErr(fmt.Errorf("hamlib: set net_tx_enable: %w", err))
		}
		autoReconn := "0"
		if cfg.NetAutoReconnect {
			autoReconn = "1"
		}
		if err := setConfIfSupported("net_auto_reconnect", autoReconn); err != nil {
			return cleanupOnErr(fmt.Errorf("hamlib: set net_auto_reconnect: %w", err))
		}
	}

	if err := checkError(C.rig_open(handle)); err != nil {
		return cleanupOnErr(err)
	}
	return &Rig{
		handle:  handle,
		streams: make(map[*Stream]struct{}),
	}, nil
}

// PortType returns the Hamlib port type name for this opened rig (e.g. "serial", "custom").
func (r *Rig) PortType() string {
	if r == nil || r.handle == nil {
		return "none"
	}
	return portTypeName(C.rig_port_type_of(r.handle))
}

// Close closes any active streams, closes the rig connection, and releases resources.
func (r *Rig) Close() error {
	if r.handle == nil {
		return nil
	}
	r.detachSpectrumBeforeClose()
	r.closeAllStreams()
	err := checkError(C.rig_close(r.handle))
	C.rig_cleanup(r.handle)
	r.handle = nil
	r.freeSpectrumAfterClose()
	return err
}

// ===========================================================================
// Configuration
// ===========================================================================

// SetConf sets a configuration parameter by name.
func (r *Rig) SetConf(name, value string) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	tok := C.rig_token_lookup(r.handle, cName)
	cVal := C.CString(value)
	defer C.free(unsafe.Pointer(cVal))
	return checkError(C.rig_set_conf(r.handle, tok, cVal))
}

// GetInfo returns the rig's info string.
func (r *Rig) GetInfo() string {
	info := C.rig_get_info(r.handle)
	if info == nil {
		return ""
	}
	return C.GoString(info)
}

// ===========================================================================
// Frequency
// ===========================================================================

// SetFreq sets the frequency (Hz) on the specified VFO.
func (r *Rig) SetFreq(vfo uint32, freq float64) error {
	return checkError(C.rig_set_freq(r.handle, C.vfo_t(vfo), C.freq_t(freq)))
}

// GetFreq returns the frequency (Hz) on the specified VFO.
func (r *Rig) GetFreq(vfo uint32) (float64, error) {
	var freq C.freq_t
	err := checkError(C.rig_get_freq(r.handle, C.vfo_t(vfo), &freq))
	return float64(freq), err
}

// ===========================================================================
// Mode
// ===========================================================================

// SetMode sets the mode and passband width on the specified VFO.
func (r *Rig) SetMode(vfo uint32, mode uint64, width int64) error {
	return checkError(C.rig_set_mode(r.handle, C.vfo_t(vfo), C.rmode_t(mode), C.pbwidth_t(width)))
}

// GetMode returns the mode and passband width on the specified VFO.
func (r *Rig) GetMode(vfo uint32) (mode uint64, width int64, err error) {
	var cMode C.rmode_t
	var cWidth C.pbwidth_t
	err = checkError(C.rig_get_mode(r.handle, C.vfo_t(vfo), &cMode, &cWidth))
	return uint64(cMode), int64(cWidth), err
}

// ===========================================================================
// VFO
// ===========================================================================

// SetVFO selects the active VFO.
func (r *Rig) SetVFO(vfo uint32) error {
	return checkError(C.rig_set_vfo(r.handle, C.vfo_t(vfo)))
}

// GetVFO returns the currently active VFO.
func (r *Rig) GetVFO() (uint32, error) {
	var vfo C.vfo_t
	err := checkError(C.rig_get_vfo(r.handle, &vfo))
	return uint32(vfo), err
}

// GetVFOInfo returns freq, mode, width, split and satmode for a given VFO.
func (r *Rig) GetVFOInfo(vfo uint32) (freq float64, mode uint64, width int64, split int, satmode int, err error) {
	var cFreq C.freq_t
	var cMode C.rmode_t
	var cWidth C.pbwidth_t
	var cSplit C.split_t
	var cSat C.int
	err = checkError(C.rig_get_vfo_info(r.handle, C.vfo_t(vfo), &cFreq, &cMode, &cWidth, &cSplit, &cSat))
	return float64(cFreq), uint64(cMode), int64(cWidth), int(cSplit), int(cSat), err
}

// ===========================================================================
// PTT / DCD
// ===========================================================================

// SetPTT sets the PTT (Push-To-Talk) state.
func (r *Rig) SetPTT(vfo uint32, ptt int) error {
	return checkError(C.rig_set_ptt(r.handle, C.vfo_t(vfo), C.ptt_t(ptt)))
}

// GetPTT returns the PTT state.
func (r *Rig) GetPTT(vfo uint32) (int, error) {
	var ptt C.ptt_t
	err := checkError(C.rig_get_ptt(r.handle, C.vfo_t(vfo), &ptt))
	return int(ptt), err
}

// GetDCD returns the DCD (squelch) state.
func (r *Rig) GetDCD(vfo uint32) (int, error) {
	var dcd C.dcd_t
	err := checkError(C.rig_get_dcd(r.handle, C.vfo_t(vfo), &dcd))
	return int(dcd), err
}

// ===========================================================================
// Repeater
// ===========================================================================

// SetRptrShift sets the repeater shift (none / minus / plus).
func (r *Rig) SetRptrShift(vfo uint32, shift int) error {
	return checkError(C.rig_set_rptr_shift(r.handle, C.vfo_t(vfo), C.rptr_shift_t(shift)))
}

// GetRptrShift returns the repeater shift.
func (r *Rig) GetRptrShift(vfo uint32) (int, error) {
	var shift C.rptr_shift_t
	err := checkError(C.rig_get_rptr_shift(r.handle, C.vfo_t(vfo), &shift))
	return int(shift), err
}

// SetRptrOffs sets the repeater offset frequency (Hz).
func (r *Rig) SetRptrOffs(vfo uint32, offs int64) error {
	return checkError(C.rig_set_rptr_offs(r.handle, C.vfo_t(vfo), C.shortfreq_t(offs)))
}

// GetRptrOffs returns the repeater offset frequency (Hz).
func (r *Rig) GetRptrOffs(vfo uint32) (int64, error) {
	var offs C.shortfreq_t
	err := checkError(C.rig_get_rptr_offs(r.handle, C.vfo_t(vfo), &offs))
	return int64(offs), err
}

// ===========================================================================
// CTCSS / DCS
// ===========================================================================

// SetCTCSSTone sets the CTCSS sub-audible tone frequency (tenths of Hz, e.g. 885 = 88.5 Hz).
func (r *Rig) SetCTCSSTone(vfo uint32, tone uint32) error {
	return checkError(C.rig_set_ctcss_tone(r.handle, C.vfo_t(vfo), C.tone_t(tone)))
}

// GetCTCSSTone returns the CTCSS sub-audible tone frequency.
func (r *Rig) GetCTCSSTone(vfo uint32) (uint32, error) {
	var tone C.tone_t
	err := checkError(C.rig_get_ctcss_tone(r.handle, C.vfo_t(vfo), &tone))
	return uint32(tone), err
}

// SetCTCSSSQL sets the CTCSS squelch tone frequency.
func (r *Rig) SetCTCSSSQL(vfo uint32, tone uint32) error {
	return checkError(C.rig_set_ctcss_sql(r.handle, C.vfo_t(vfo), C.tone_t(tone)))
}

// GetCTCSSSQL returns the CTCSS squelch tone frequency.
func (r *Rig) GetCTCSSSQL(vfo uint32) (uint32, error) {
	var tone C.tone_t
	err := checkError(C.rig_get_ctcss_sql(r.handle, C.vfo_t(vfo), &tone))
	return uint32(tone), err
}

// SetDCSCode sets the DCS code.
func (r *Rig) SetDCSCode(vfo uint32, code uint32) error {
	return checkError(C.rig_set_dcs_code(r.handle, C.vfo_t(vfo), C.tone_t(code)))
}

// GetDCSCode returns the DCS code.
func (r *Rig) GetDCSCode(vfo uint32) (uint32, error) {
	var code C.tone_t
	err := checkError(C.rig_get_dcs_code(r.handle, C.vfo_t(vfo), &code))
	return uint32(code), err
}

// SetDCSSQL sets the DCS squelch code.
func (r *Rig) SetDCSSQL(vfo uint32, code uint32) error {
	return checkError(C.rig_set_dcs_sql(r.handle, C.vfo_t(vfo), C.tone_t(code)))
}

// GetDCSSQL returns the DCS squelch code.
func (r *Rig) GetDCSSQL(vfo uint32) (uint32, error) {
	var code C.tone_t
	err := checkError(C.rig_get_dcs_sql(r.handle, C.vfo_t(vfo), &code))
	return uint32(code), err
}

// ===========================================================================
// Split operation
// ===========================================================================

// SetSplitFreq sets the transmit frequency for split operation.
func (r *Rig) SetSplitFreq(vfo uint32, freq float64) error {
	return checkError(C.rig_set_split_freq(r.handle, C.vfo_t(vfo), C.freq_t(freq)))
}

// GetSplitFreq returns the transmit frequency for split operation.
func (r *Rig) GetSplitFreq(vfo uint32) (float64, error) {
	var freq C.freq_t
	err := checkError(C.rig_get_split_freq(r.handle, C.vfo_t(vfo), &freq))
	return float64(freq), err
}

// SetSplitMode sets the transmit mode and passband for split operation.
func (r *Rig) SetSplitMode(vfo uint32, mode uint64, width int64) error {
	return checkError(C.rig_set_split_mode(r.handle, C.vfo_t(vfo), C.rmode_t(mode), C.pbwidth_t(width)))
}

// GetSplitMode returns the transmit mode and passband for split operation.
func (r *Rig) GetSplitMode(vfo uint32) (mode uint64, width int64, err error) {
	var cMode C.rmode_t
	var cWidth C.pbwidth_t
	err = checkError(C.rig_get_split_mode(r.handle, C.vfo_t(vfo), &cMode, &cWidth))
	return uint64(cMode), int64(cWidth), err
}

// SetSplitFreqMode sets transmit frequency, mode and passband in one call.
func (r *Rig) SetSplitFreqMode(vfo uint32, freq float64, mode uint64, width int64) error {
	return checkError(C.rig_set_split_freq_mode(r.handle, C.vfo_t(vfo), C.freq_t(freq), C.rmode_t(mode), C.pbwidth_t(width)))
}

// GetSplitFreqMode returns transmit frequency, mode and passband.
func (r *Rig) GetSplitFreqMode(vfo uint32) (freq float64, mode uint64, width int64, err error) {
	var cFreq C.freq_t
	var cMode C.rmode_t
	var cWidth C.pbwidth_t
	err = checkError(C.rig_get_split_freq_mode(r.handle, C.vfo_t(vfo), &cFreq, &cMode, &cWidth))
	return float64(cFreq), uint64(cMode), int64(cWidth), err
}

// SetSplitVFO enables/disables split and sets the TX VFO.
func (r *Rig) SetSplitVFO(rxVFO uint32, split int, txVFO uint32) error {
	return checkError(C.rig_set_split_vfo(r.handle, C.vfo_t(rxVFO), C.split_t(split), C.vfo_t(txVFO)))
}

// GetSplitVFO returns the split state and TX VFO.
func (r *Rig) GetSplitVFO(rxVFO uint32) (split int, txVFO uint32, err error) {
	var cSplit C.split_t
	var cTxVFO C.vfo_t
	err = checkError(C.rig_get_split_vfo(r.handle, C.vfo_t(rxVFO), &cSplit, &cTxVFO))
	return int(cSplit), uint32(cTxVFO), err
}

// ===========================================================================
// RIT / XIT
// ===========================================================================

// SetRIT sets the RIT offset (Hz).
func (r *Rig) SetRIT(vfo uint32, rit int64) error {
	return checkError(C.rig_set_rit(r.handle, C.vfo_t(vfo), C.shortfreq_t(rit)))
}

// GetRIT returns the RIT offset (Hz).
func (r *Rig) GetRIT(vfo uint32) (int64, error) {
	var rit C.shortfreq_t
	err := checkError(C.rig_get_rit(r.handle, C.vfo_t(vfo), &rit))
	return int64(rit), err
}

// SetXIT sets the XIT offset (Hz).
func (r *Rig) SetXIT(vfo uint32, xit int64) error {
	return checkError(C.rig_set_xit(r.handle, C.vfo_t(vfo), C.shortfreq_t(xit)))
}

// GetXIT returns the XIT offset (Hz).
func (r *Rig) GetXIT(vfo uint32) (int64, error) {
	var xit C.shortfreq_t
	err := checkError(C.rig_get_xit(r.handle, C.vfo_t(vfo), &xit))
	return int64(xit), err
}

// ===========================================================================
// Tuning step
// ===========================================================================

// SetTS sets the tuning step (Hz).
func (r *Rig) SetTS(vfo uint32, ts int64) error {
	return checkError(C.rig_set_ts(r.handle, C.vfo_t(vfo), C.shortfreq_t(ts)))
}

// GetTS returns the tuning step (Hz).
func (r *Rig) GetTS(vfo uint32) (int64, error) {
	var ts C.shortfreq_t
	err := checkError(C.rig_get_ts(r.handle, C.vfo_t(vfo), &ts))
	return int64(ts), err
}

// ===========================================================================
// Antenna
// ===========================================================================

// SetAnt selects the antenna.
func (r *Rig) SetAnt(vfo uint32, ant uint32) error {
	var option C.value_t
	C.value_set_int(&option, 0)
	return checkError(C.rig_set_ant(r.handle, C.vfo_t(vfo), C.ant_t(ant), option))
}

// GetAnt returns the current antenna selection.
func (r *Rig) GetAnt(vfo uint32, ant uint32) (antCurr uint32, antTx uint32, antRx uint32, err error) {
	var option C.value_t
	var cCurr, cTx, cRx C.ant_t
	err = checkError(C.rig_get_ant(r.handle, C.vfo_t(vfo), C.ant_t(ant), &option, &cCurr, &cTx, &cRx))
	return uint32(cCurr), uint32(cTx), uint32(cRx), err
}

// ===========================================================================
// Level (int / float depending on the level)
// ===========================================================================

// SetLevelInt sets an integer-valued level.
func (r *Rig) SetLevelInt(vfo uint32, level uint64, val int) error {
	var cVal C.value_t
	C.value_set_int(&cVal, C.int(val))
	return checkError(C.rig_set_level(r.handle, C.vfo_t(vfo), C.setting_t(level), cVal))
}

// GetLevelInt returns an integer-valued level.
func (r *Rig) GetLevelInt(vfo uint32, level uint64) (int, error) {
	var val C.value_t
	err := checkError(C.rig_get_level(r.handle, C.vfo_t(vfo), C.setting_t(level), &val))
	if err != nil {
		return 0, err
	}
	return int(C.value_get_int(&val)), nil
}

// SetLevelFloat sets a float-valued level.
func (r *Rig) SetLevelFloat(vfo uint32, level uint64, val float32) error {
	var cVal C.value_t
	C.value_set_float(&cVal, C.float(val))
	return checkError(C.rig_set_level(r.handle, C.vfo_t(vfo), C.setting_t(level), cVal))
}

// GetLevelFloat returns a float-valued level.
func (r *Rig) GetLevelFloat(vfo uint32, level uint64) (float32, error) {
	var val C.value_t
	err := checkError(C.rig_get_level(r.handle, C.vfo_t(vfo), C.setting_t(level), &val))
	if err != nil {
		return 0, err
	}
	return float32(C.value_get_float(&val)), nil
}

// GetStrength returns the signal strength in dB relative to S9.
func (r *Rig) GetStrength(vfo uint32) (int, error) {
	return r.GetLevelInt(vfo, LevelStrength)
}

// ===========================================================================
// Function on/off
// ===========================================================================

// SetFunc enables or disables a rig function.
func (r *Rig) SetFunc(vfo uint32, fn uint64, status bool) error {
	st := C.int(0)
	if status {
		st = 1
	}
	return checkError(C.rig_set_func(r.handle, C.vfo_t(vfo), C.setting_t(fn), st))
}

// GetFunc returns whether a rig function is enabled.
func (r *Rig) GetFunc(vfo uint32, fn uint64) (bool, error) {
	var st C.int
	err := checkError(C.rig_get_func(r.handle, C.vfo_t(vfo), C.setting_t(fn), &st))
	return st != 0, err
}

// ===========================================================================
// Parameter
// ===========================================================================

// SetParmInt sets an integer-valued parameter.
func (r *Rig) SetParmInt(parm uint64, val int) error {
	var cVal C.value_t
	C.value_set_int(&cVal, C.int(val))
	return checkError(C.rig_set_parm(r.handle, C.setting_t(parm), cVal))
}

// GetParmInt returns an integer-valued parameter.
func (r *Rig) GetParmInt(parm uint64) (int, error) {
	var val C.value_t
	err := checkError(C.rig_get_parm(r.handle, C.setting_t(parm), &val))
	if err != nil {
		return 0, err
	}
	return int(C.value_get_int(&val)), nil
}

// SetParmFloat sets a float-valued parameter.
func (r *Rig) SetParmFloat(parm uint64, val float32) error {
	var cVal C.value_t
	C.value_set_float(&cVal, C.float(val))
	return checkError(C.rig_set_parm(r.handle, C.setting_t(parm), cVal))
}

// GetParmFloat returns a float-valued parameter.
func (r *Rig) GetParmFloat(parm uint64) (float32, error) {
	var val C.value_t
	err := checkError(C.rig_get_parm(r.handle, C.setting_t(parm), &val))
	if err != nil {
		return 0, err
	}
	return float32(C.value_get_float(&val)), nil
}

// ===========================================================================
// Memory channel
// ===========================================================================

// SetMem sets the current memory channel number.
func (r *Rig) SetMem(vfo uint32, ch int) error {
	return checkError(C.rig_set_mem(r.handle, C.vfo_t(vfo), C.int(ch)))
}

// GetMem returns the current memory channel number.
func (r *Rig) GetMem(vfo uint32) (int, error) {
	var ch C.int
	err := checkError(C.rig_get_mem(r.handle, C.vfo_t(vfo), &ch))
	return int(ch), err
}

// SetBank selects the memory bank.
func (r *Rig) SetBank(vfo uint32, bank int) error {
	return checkError(C.rig_set_bank(r.handle, C.vfo_t(vfo), C.int(bank)))
}

// ===========================================================================
// VFO operations
// ===========================================================================

// VFOOp performs a VFO operation (copy, exchange, up, down, etc).
func (r *Rig) VFOOp(vfo uint32, op int) error {
	return checkError(C.rig_vfo_op(r.handle, C.vfo_t(vfo), C.vfo_op_t(op)))
}

// ===========================================================================
// Scan
// ===========================================================================

// Scan starts or stops a scan.
func (r *Rig) Scan(vfo uint32, scan int, ch int) error {
	return checkError(C.rig_scan(r.handle, C.vfo_t(vfo), C.scan_t(scan), C.int(ch)))
}

// ===========================================================================
// Power control
// ===========================================================================

// SetPowerStat sets the rig power status (on/off/standby).
func (r *Rig) SetPowerStat(status int) error {
	return checkError(C.rig_set_powerstat(r.handle, C.powerstat_t(status)))
}

// GetPowerStat returns the rig power status.
func (r *Rig) GetPowerStat() (int, error) {
	var status C.powerstat_t
	err := checkError(C.rig_get_powerstat(r.handle, &status))
	return int(status), err
}

// Reset performs a rig reset.
func (r *Rig) Reset(reset int) error {
	return checkError(C.rig_reset(r.handle, C.reset_t(reset)))
}

// ===========================================================================
// Morse / Voice / DTMF
// ===========================================================================

// SendMorse sends a Morse code message.
func (r *Rig) SendMorse(vfo uint32, msg string) error {
	cMsg := C.CString(msg)
	defer C.free(unsafe.Pointer(cMsg))
	return checkError(C.rig_send_morse(r.handle, C.vfo_t(vfo), cMsg))
}

// StopMorse stops Morse code sending.
func (r *Rig) StopMorse(vfo uint32) error {
	return checkError(C.rig_stop_morse(r.handle, C.vfo_t(vfo)))
}

// WaitMorse waits for Morse sending to complete.
func (r *Rig) WaitMorse(vfo uint32) error {
	return checkError(C.rig_wait_morse(r.handle, C.vfo_t(vfo)))
}

// SendVoiceMem plays a voice memory channel.
func (r *Rig) SendVoiceMem(vfo uint32, ch int) error {
	return checkError(C.rig_send_voice_mem(r.handle, C.vfo_t(vfo), C.int(ch)))
}

// SendDTMF sends DTMF digits.
func (r *Rig) SendDTMF(vfo uint32, digits string) error {
	cDigits := C.CString(digits)
	defer C.free(unsafe.Pointer(cDigits))
	return checkError(C.rig_send_dtmf(r.handle, C.vfo_t(vfo), cDigits))
}

// RecvDTMF receives DTMF digits.
func (r *Rig) RecvDTMF(vfo uint32) (string, error) {
	buf := make([]byte, 128)
	length := C.int(len(buf))
	err := checkError(C.rig_recv_dtmf(r.handle, C.vfo_t(vfo), (*C.char)(unsafe.Pointer(&buf[0])), &length))
	if err != nil {
		return "", err
	}
	return string(buf[:int(length)]), nil
}

// ===========================================================================
// Transceive mode
// ===========================================================================

// SetTrn enables/disables transceive mode.
func (r *Rig) SetTrn(trn int) error {
	return checkError(C.rig_set_trn(r.handle, C.int(trn)))
}

// GetTrn returns the transceive mode status.
func (r *Rig) GetTrn() (int, error) {
	var trn C.int
	err := checkError(C.rig_get_trn(r.handle, &trn))
	return int(trn), err
}

// ===========================================================================
// Power conversion
// ===========================================================================

// Power2mW converts a power float [0.0..1.0] to milliwatts.
func (r *Rig) Power2mW(power float32, freq float64, mode uint64) (uint32, error) {
	var mw C.uint
	err := checkError(C.rig_power2mW(r.handle, &mw, C.float(power), C.freq_t(freq), C.rmode_t(mode)))
	return uint32(mw), err
}

// MW2Power converts milliwatts to a power float [0.0..1.0].
func (r *Rig) MW2Power(mw uint32, freq float64, mode uint64) (float32, error) {
	var power C.float
	err := checkError(C.rig_mW2power(r.handle, &power, C.uint(mw), C.freq_t(freq), C.rmode_t(mode)))
	return float32(power), err
}

// ===========================================================================
// Passband helpers
// ===========================================================================

// PassbandNormalWidth returns the normal passband width (Hz) for a given mode.
func (r *Rig) PassbandNormalWidth(mode uint64) int64 {
	return int64(C.rig_passband_normal(r.handle, C.rmode_t(mode)))
}

// PassbandNarrow returns the narrow passband width (Hz) for a given mode.
func (r *Rig) PassbandNarrow(mode uint64) int64 {
	return int64(C.rig_passband_narrow(r.handle, C.rmode_t(mode)))
}

// PassbandWide returns the wide passband width (Hz) for a given mode.
func (r *Rig) PassbandWide(mode uint64) int64 {
	return int64(C.rig_passband_wide(r.handle, C.rmode_t(mode)))
}

// ===========================================================================
// Rig model enumeration
// ===========================================================================

// RigInfo describes a registered Hamlib rig model.
type RigInfo struct {
	Model            int    `json:"model"`
	MfgName          string `json:"mfg_name"`
	ModelName        string `json:"model_name"`
	PortType         string `json:"port_type"`
	HasNetAuth       bool   `json:"has_net_auth"`
	SupportsStream   bool   `json:"supports_stream"`
	SupportsSpectrum bool   `json:"supports_spectrum"`
}

func portTypeName(pt C.int) string {
	switch pt {
	case C.RIG_PORT_NONE:
		return "none"
	case C.RIG_PORT_SERIAL:
		return "serial"
	case C.RIG_PORT_NETWORK:
		return "network"
	case C.RIG_PORT_UDP_NETWORK:
		return "udp_network"
	case C.RIG_PORT_USB:
		return "usb"
	case C.RIG_PORT_CUSTOM:
		return "custom"
	default:
		return "other"
	}
}

var (
	listRigsOnce  sync.Once
	listRigsCache []RigInfo
)

// ListRigs returns all registered Hamlib rig models.
// Results are cached because supported Hamlib models are static for the process lifetime.
func ListRigs() []RigInfo {
	listRigsOnce.Do(func() {
		C.do_list_rigs()
		count := int(C.rig_list_count)
		cache := make([]RigInfo, count)
		for i := 0; i < count; i++ {
			e := C.rig_list_buf[i]
			cache[i] = RigInfo{
				Model:            int(e.model),
				MfgName:          C.GoString(&e.mfg_name[0]),
				ModelName:        C.GoString(&e.model_name[0]),
				PortType:         portTypeName(e.port_type),
				HasNetAuth:       e.has_net_auth != 0,
				SupportsStream:   e.supports_stream != 0,
				SupportsSpectrum: e.supports_spectrum != 0,
			}
		}
		listRigsCache = cache
	})
	out := make([]RigInfo, len(listRigsCache))
	copy(out, listRigsCache)
	return out
}

// ===========================================================================
// String conversion utilities
// ===========================================================================

// ModeName returns the human-readable name for a mode constant.
func ModeName(mode uint64) string {
	return C.GoString(C.rig_strrmode(C.rmode_t(mode)))
}

// VFOName returns the human-readable name for a VFO constant.
func VFOName(vfo uint32) string {
	return C.GoString(C.rig_strvfo(C.vfo_t(vfo)))
}

// FuncName returns the name for a function constant.
func FuncName(fn uint64) string {
	return C.GoString(C.rig_strfunc(C.setting_t(fn)))
}

// LevelName returns the name for a level constant.
func LevelName(level uint64) string {
	return C.GoString(C.rig_strlevel(C.setting_t(level)))
}

// ParmName returns the name for a parameter constant.
func ParmName(parm uint64) string {
	return C.GoString(C.rig_strparm(C.setting_t(parm)))
}

// VFOOpName returns the name for a VFO operation.
func VFOOpName(op int) string {
	return C.GoString(C.rig_strvfop(C.vfo_op_t(op)))
}

// ScanName returns the name for a scan type.
func ScanName(scan int) string {
	return C.GoString(C.rig_strscan(C.scan_t(scan)))
}

// RptrShiftName returns the name for a repeater shift.
func RptrShiftName(shift int) string {
	return C.GoString(C.rig_strptrshift(C.rptr_shift_t(shift)))
}

// ParseMode parses a mode name string (e.g. "USB", "FM") into a mode constant.
func ParseMode(name string) uint64 {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return uint64(C.rig_parse_mode(cName))
}

// ParseVFO parses a VFO name string into a VFO constant.
func ParseVFO(name string) uint32 {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return uint32(C.rig_parse_vfo(cName))
}

// ParseFunc parses a function name string into a setting constant.
func ParseFunc(name string) uint64 {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return uint64(C.rig_parse_func(cName))
}

// ParseLevel parses a level name string into a setting constant.
func ParseLevel(name string) uint64 {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return uint64(C.rig_parse_level(cName))
}

// ParseParm parses a parameter name string into a setting constant.
func ParseParm(name string) uint64 {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return uint64(C.rig_parse_parm(cName))
}

// ParseVFOOp parses a VFO operation name string into a vfo_op constant.
func ParseVFOOp(name string) int {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return int(C.rig_parse_vfo_op(cName))
}

// ParseScan parses a scan name string into a scan constant.
func ParseScan(name string) int {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return int(C.rig_parse_scan(cName))
}

// ParseRptrShift parses a repeater shift string.
func ParseRptrShift(name string) int {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return int(C.rig_parse_rptr_shift(cName))
}

// SendRaw sends raw bytes to the rig and returns the reply terminated by LF (0x0a).
// Not supported on backend-managed custom transports (e.g. Icom Network), where
// Hamlib's rig_send_raw operates on an invalid serial fd (-1) and aborts.
func (r *Rig) SendRaw(cmd []byte) ([]byte, error) {
	return r.SendRawWithTerm(cmd, 0x0a)
}

// SendRawWithTerm sends raw bytes to the rig and reads a reply terminated by term (e.g. ';' for Yaesu/Kenwood).
func (r *Rig) SendRawWithTerm(cmd []byte, term byte) ([]byte, error) {
	if len(cmd) == 0 {
		return nil, fmt.Errorf("hamlib: empty raw command")
	}
	if C.rig_port_type_of(r.handle) == C.RIG_PORT_CUSTOM {
		return nil, fmt.Errorf("hamlib: SendRaw is not supported on backend-managed network rigs")
	}
	reply := make([]byte, 512)
	cTerm := C.uchar(term)
	rc := C.rig_send_raw(r.handle,
		(*C.uchar)(unsafe.Pointer(&cmd[0])), C.int(len(cmd)),
		(*C.uchar)(unsafe.Pointer(&reply[0])), C.int(len(reply)),
		&cTerm)
	if rc < 0 {
		return nil, checkError(rc)
	}
	n := int(rc)
	if n > len(reply) {
		n = len(reply)
	}
	for n > 0 && reply[n-1] == 0 {
		n--
	}
	return reply[:n], nil
}

// SendRawNoReply sends raw bytes to the rig without waiting for a response.
func (r *Rig) SendRawNoReply(cmd []byte) error {
	if len(cmd) == 0 {
		return fmt.Errorf("hamlib: empty raw command")
	}
	if C.rig_port_type_of(r.handle) == C.RIG_PORT_CUSTOM {
		return fmt.Errorf("hamlib: SendRaw is not supported on backend-managed network rigs")
	}
	rc := C.rig_send_raw(r.handle,
		(*C.uchar)(unsafe.Pointer(&cmd[0])), C.int(len(cmd)),
		nil, 0, nil)
	if rc < 0 {
		return checkError(rc)
	}
	return nil
}

// ===========================================================================
// Rig capabilities (bitmask accessors for rigctld dump_state)
// ===========================================================================

// RigModel returns the rig model ID from the capabilities.
func (r *Rig) RigModel() uint32 { return uint32(r.handle.caps.rig_model) }

// MfgName returns the manufacturer name from the rig capabilities (e.g. "Yaesu", "Icom").
func (r *Rig) MfgName() string {
	if r.handle == nil || r.handle.caps == nil || r.handle.caps.mfg_name == nil {
		return ""
	}
	return C.GoString(r.handle.caps.mfg_name)
}

// HasGetFunc returns the bitmask of gettable functions.
func (r *Rig) HasGetFunc() uint64 { return uint64(r.handle.caps.has_get_func) }

// HasSetFunc returns the bitmask of settable functions.
func (r *Rig) HasSetFunc() uint64 { return uint64(r.handle.caps.has_set_func) }

// HasGetLevel returns the bitmask of gettable levels.
func (r *Rig) HasGetLevel() uint64 { return uint64(r.handle.caps.has_get_level) }

// HasSetLevel returns the bitmask of settable levels.
func (r *Rig) HasSetLevel() uint64 { return uint64(r.handle.caps.has_set_level) }

// HasGetParm returns the bitmask of gettable parameters.
func (r *Rig) HasGetParm() uint64 { return uint64(r.handle.caps.has_get_parm) }

// HasSetParm returns the bitmask of settable parameters.
func (r *Rig) HasSetParm() uint64 { return uint64(r.handle.caps.has_set_parm) }

// MaxRIT returns the maximum RIT offset in Hz.
func (r *Rig) MaxRIT() int64 { return int64(r.handle.caps.max_rit) }

// MaxXIT returns the maximum XIT offset in Hz.
func (r *Rig) MaxXIT() int64 { return int64(r.handle.caps.max_xit) }

// MaxIFShift returns the maximum IF shift in Hz.
func (r *Rig) MaxIFShift() int64 { return int64(r.handle.caps.max_ifshift) }

// FuncCap describes a rig function capability.
type FuncCap struct {
	Name   string `json:"name"`
	Bit    uint64 `json:"-"`
	CanGet bool   `json:"canGet"`
	CanSet bool   `json:"canSet"`
}

// LevelCap describes a rig level capability.
type LevelCap struct {
	Name     string `json:"name"`
	Bit      uint64 `json:"-"`
	CanGet   bool   `json:"canGet"`
	CanSet   bool   `json:"canSet"`
	IsFloat  bool   `json:"isFloat"`
	ReadOnly bool   `json:"readOnly"`
}

// GetFuncCaps returns all function capabilities supported by the rig.
func (r *Rig) GetFuncCaps() []FuncCap {
	getFunc := uint64(r.handle.caps.has_get_func)
	setFunc := uint64(r.handle.caps.has_set_func)
	combined := getFunc | setFunc

	var result []FuncCap
	for i := 0; i < 64; i++ {
		bit := uint64(1) << uint(i)
		if combined&bit == 0 {
			continue
		}
		name := FuncName(bit)
		if name == "" {
			continue
		}
		result = append(result, FuncCap{
			Name:   name,
			Bit:    bit,
			CanGet: getFunc&bit != 0,
			CanSet: setFunc&bit != 0,
		})
	}
	return result
}

// GetLevelCaps returns all level capabilities supported by the rig.
func (r *Rig) GetLevelCaps() []LevelCap {
	getLevel := uint64(r.handle.caps.has_get_level)
	setLevel := uint64(r.handle.caps.has_set_level)
	combined := getLevel | setLevel

	var result []LevelCap
	for i := 0; i < 64; i++ {
		bit := uint64(1) << uint(i)
		if combined&bit == 0 {
			continue
		}
		name := LevelName(bit)
		if name == "" {
			continue
		}
		result = append(result, LevelCap{
			Name:     name,
			Bit:      bit,
			CanGet:   getLevel&bit != 0,
			CanSet:   setLevel&bit != 0,
			IsFloat:  LevelIsFloat(bit),
			ReadOnly: bit&LevelReadonlyList != 0,
		})
	}
	return result
}
