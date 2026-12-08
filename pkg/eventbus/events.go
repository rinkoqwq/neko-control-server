package eventbus

// RigStateUpdated is published after each poll cycle with the latest readings.
// Freq/Mode may be zero/empty if the poll didn't read them (pollQuick skips mode).
type RigStateUpdated struct {
	Freq  float64
	Mode  string // "" if not read this cycle
	PTT   bool
	Items []any // the []interface{} items that get broadcast to WS clients
}

func (RigStateUpdated) eventTag() {}

// ProfileChanged is published when the active rig profile changes.
// Disconnected=true means the rig was disconnected (no active profile).
type ProfileChanged struct {
	ProfileID      int64
	RigModel       uint32
	RigModelName   string
	AudioSource    string // "local" | "rig"
	CaptureIdx     int
	PlaybackIdx    int
	SampleRate     uint32
	SpectrumSource string // "" | "auto" | "none" | "icom" | "mock"
	SpectrumPort   string
	SpectrumBaud   int
	SpectrumSpanHz int
	Reconnected    bool // true when the rig connection was reopened
	Disconnected   bool // true when profile is nil (rig disconnected)
}

func (ProfileChanged) eventTag() {}

// SettingsChanged is published when app settings are saved.
type SettingsChanged struct {
	Settings any // settingstore.Settings — use any to avoid import cycle
}

func (SettingsChanged) eventTag() {}

// CapsChanged is published when rig capabilities change
// (connect/disconnect/profile switch).
type CapsChanged struct {
	AllFuncs          any
	AllLevels         any
	Funcs             any
	Levels            any
	ActiveProfile     int64
	SpectrumAvailable bool
}

func (CapsChanged) eventTag() {}

// PlaybackStateChanged is published when recording playback state changes.
type PlaybackStateChanged struct {
	State string // "playing" | "stopped"
	ID    int64
	Name  string
}

func (PlaybackStateChanged) eventTag() {}
