package spectrum

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.bug.st/serial"

	"go-rig-control/pkg/hamlib"
)

const (
	DefaultESP32Baud   = 921600
	DefaultYaesuSpanHz = 200_000
	ESP32Bins          = 850

	esp32MaxFrameLen   = 4600
	esp32NominalLen    = 4096
	esp32BugMaxLen     = 4160
	esp32MaxBufBytes   = 65536
	esp32KeepTailBytes = 4096
	esp32NoDataTimeout = 4 * time.Second
	yaesuCATSyncPeriod = 3 * time.Second
)

var esp32Magic = []byte{0x66, 0xCC, 0xFF}

// yaesuSpansHz maps Yaesu SS05 span index (0..9) to span in Hz.
var yaesuSpansHz = []float64{
	1_000, 2_000, 5_000, 10_000, 20_000,
	50_000, 100_000, 200_000, 500_000, 1_000_000,
}

// yaesuScopeStyle preserves the transceiver's scope layout (W/F L/N/S or 3DSS)
// when switching between center, cursor, and fixed modes.
type yaesuScopeStyle int

const (
	yaesuStyleWFL  yaesuScopeStyle = iota // W/F (L): 3=CENTER, 6=CURSOR, 9=FIX
	yaesuStyleWFN                         // W/F (N): 4=CENTER, 7=CURSOR, A=FIX
	yaesuStyleWFS                         // W/F (S): 5=CENTER, 8=CURSOR, B=FIX
	yaesuStyle3DSS                        // 3DSS:    0=CENTER, 1=CURSOR, 2=FIX
)

// yaesuModes is the single source of truth for FTDX10 SS06 P3 codes (0x00..0x0B).
var yaesuModes = [12]struct {
	ch    byte
	mode  string
	style yaesuScopeStyle
}{
	{'0', "center", yaesuStyle3DSS},
	{'1', "cursor", yaesuStyle3DSS},
	{'2', "fixed", yaesuStyle3DSS},
	{'3', "center", yaesuStyleWFL},
	{'4', "center", yaesuStyleWFN},
	{'5', "center", yaesuStyleWFS},
	{'6', "cursor", yaesuStyleWFL},
	{'7', "cursor", yaesuStyleWFN},
	{'8', "cursor", yaesuStyleWFS},
	{'9', "fixed", yaesuStyleWFL},
	{'A', "fixed", yaesuStyleWFN},
	{'B', "fixed", yaesuStyleWFS},
}

// YaesuCATRig provides serialized access to the active Hamlib rig handle owned by RigService.
type YaesuCATRig interface {
	WithRigRead(fn func(rig *hamlib.Rig, vfo uint32) error) error
	WithRigWrite(fn func(rig *hamlib.Rig, vfo uint32) error) error
}

// YaesuESP32Config configures a YaesuESP32Source.
type YaesuESP32Config struct {
	Port           string
	Baud           int
	FallbackSpanHz int
}

// YaesuESP32Source reads 850-bin spectrum frames from an ESP32 USB-CDC adapter
// attached to a Yaesu FTDX10 ACC SPI bus, decoding in-band scope metadata and
// synchronizing controls via the existing Hamlib CAT connection.
type YaesuESP32Source struct {
	cfg YaesuESP32Config
	rig YaesuCATRig

	mu            sync.RWMutex
	hold          bool
	txPaused      bool
	centerHz      float64
	spanHz        float64
	mode          string
	scopeStyle    yaesuScopeStyle
	styleSynced   bool
	hasFrameMeta  bool
	refDB         float32
	stateObserver func(SourceState)
}

// NewYaesuESP32Source creates a new Yaesu ESP32 spectrum source.
func NewYaesuESP32Source(cfg YaesuESP32Config, rig YaesuCATRig, initialFreq float64) *YaesuESP32Source {
	if cfg.Baud <= 0 {
		cfg.Baud = DefaultESP32Baud
	}
	if cfg.FallbackSpanHz <= 0 {
		cfg.FallbackSpanHz = DefaultYaesuSpanHz
	}
	return &YaesuESP32Source{
		cfg:      cfg,
		rig:      rig,
		centerHz: initialFreq,
		spanHz:   float64(cfg.FallbackSpanHz),
		mode:     "center",
	}
}

func (s *YaesuESP32Source) Name() string { return "yaesu-esp32" }

func (s *YaesuESP32Source) Caps() Caps {
	return Caps{
		Source:      s.Name(),
		Bins:        ESP32Bins,
		NominalFPS:  28,
		Modes:       []string{"center", "cursor", "fixed"},
		SpansHz:     append([]float64(nil), yaesuSpansHz...),
		CanHold:     true,
		CanMode:     true,
		CanSpan:     true,
		CanRef:      true,
		SignalMinDB: -130,
		SignalMaxDB: -10,
	}
}

func (s *YaesuESP32Source) State() SourceState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stateLocked()
}

func (s *YaesuESP32Source) stateLocked() SourceState {
	return SourceState{
		Mode:   s.mode,
		SpanHz: s.spanHz,
		RefDB:  s.refDB,
		Hold:   s.hold,
	}
}

func (s *YaesuESP32Source) SetStateObserver(fn func(SourceState)) {
	s.mu.Lock()
	s.stateObserver = fn
	s.mu.Unlock()
}

func (s *YaesuESP32Source) notifyState() {
	s.mu.RLock()
	cb := s.stateObserver
	st := s.stateLocked()
	s.mu.RUnlock()
	if cb != nil {
		cb(st)
	}
}

func (s *YaesuESP32Source) OnFreq(freqHz float64) {
	if freqHz <= 0 {
		return
	}
	s.mu.Lock()
	s.centerHz = freqHz
	s.mu.Unlock()
}

func (s *YaesuESP32Source) OnPTT(tx bool) {
	s.mu.Lock()
	s.txPaused = tx
	s.mu.Unlock()
}

// Run opens the ESP32 USB-CDC port and streams 850-bin frames until ctx is canceled.
func (s *YaesuESP32Source) Run(ctx context.Context, emit func(Frame)) error {
	if strings.TrimSpace(s.cfg.Port) == "" {
		return errors.New("yaesu-esp32: spectrum serial port is not configured")
	}

	catDone := make(chan struct{})
	go func() {
		defer close(catDone)
		s.catSyncLoop(ctx)
	}()
	defer func() { <-catDone }()

	backoff := 500 * time.Millisecond
	const maxBackoff = 5 * time.Second

	for ctx.Err() == nil {
		port, err := serial.Open(s.cfg.Port, &serial.Mode{
			BaudRate: s.cfg.Baud,
			DataBits: 8,
			Parity:   serial.NoParity,
			StopBits: serial.OneStopBit,
		})
		if err == nil {
			log.Printf("[Spectrum/YaesuESP32] Opened %s @ %d bps", s.cfg.Port, s.cfg.Baud)
			backoff = 500 * time.Millisecond
			_ = port.SetReadTimeout(250 * time.Millisecond)
			err = s.readLoop(ctx, port, emit)
			_ = port.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("[Spectrum/YaesuESP32] %s error: %v (retrying in %s)", s.cfg.Port, err, backoff)
		}
		if !sleepCtx(ctx, backoff) {
			return nil
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return nil
}

func (s *YaesuESP32Source) readLoop(ctx context.Context, port serial.Port, emit func(Frame)) error {
	var buf []byte
	chunk := make([]byte, 8192)
	lastFrameAt := time.Now()
	var seq uint16

	for ctx.Err() == nil {
		n, err := port.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			if len(buf) > esp32MaxBufBytes {
				buf = append(buf[:0], buf[len(buf)-esp32KeepTailBytes:]...)
			}
			var pkts []esp32Packet
			pkts, buf = parseESP32Frames(buf)
			if len(pkts) > 0 {
				lastFrameAt = time.Now()
				for _, pkt := range pkts {
					seq++
					s.emitFrame(seq, pkt, emit)
				}
			}
		}
		if err != nil {
			return err
		}
		if time.Since(lastFrameAt) > esp32NoDataTimeout {
			return fmt.Errorf("no valid frames received for %s", esp32NoDataTimeout)
		}
	}
	return nil
}

// ftdx10FrameMeta holds per-frame scope geometry from FTDX10 ACC SPI payload[2900..3050]:
//
//	2917      : SS06 mode/style byte (0x00..0x0B)
//	3030      : high nibble = mode (0=center, 4=cursor, 8=fixed), low nibble = span idx (0..9)
//	3038..3041: VFO-A frequency (uint32 BE, Hz)
//	3046..3049: scope anchor frequency (uint32 BE, Hz) — Center: VFO; Cursor/Fixed: left edge
type ftdx10FrameMeta struct {
	mode    string
	style   yaesuScopeStyle
	spanHz  float64
	vfoHz   float64
	startHz float64
}

type esp32Packet struct {
	bins    []byte
	meta    ftdx10FrameMeta
	hasMeta bool
}

func (s *YaesuESP32Source) emitFrame(seq uint16, pkt esp32Packet, emit func(Frame)) {
	var stateChanged bool

	s.mu.Lock()
	if pkt.hasMeta {
		s.hasFrameMeta = true
		if s.mode != pkt.meta.mode {
			s.mode = pkt.meta.mode
			stateChanged = true
		}
		if s.scopeStyle != pkt.meta.style || !s.styleSynced {
			s.scopeStyle = pkt.meta.style
			s.styleSynced = true
		}
		if pkt.meta.spanHz > 0 && s.spanHz != pkt.meta.spanHz {
			s.spanHz = pkt.meta.spanHz
			stateChanged = true
		}
		if pkt.meta.vfoHz > 0 {
			s.centerHz = pkt.meta.vfoHz
		}
	}
	hold, txPaused := s.hold, s.txPaused
	centerHz, spanHz, mode := s.centerHz, s.spanHz, s.mode
	s.mu.Unlock()

	if stateChanged {
		s.notifyState()
	}
	if hold {
		return
	}

	var axisKnown, fixed bool
	var freqA, freqB float64
	if pkt.hasMeta && (pkt.meta.mode == "cursor" || pkt.meta.mode == "fixed") && pkt.meta.startHz > 0 && spanHz > 0 {
		axisKnown, fixed = true, true
		freqA, freqB = pkt.meta.startHz, pkt.meta.startHz+spanHz
	} else if centerHz > 0 && spanHz > 0 {
		axisKnown = true
		if mode == "fixed" {
			fixed = true
			freqA, freqB = centerHz-spanHz/2, centerHz+spanHz/2
		} else {
			freqA, freqB = centerHz, spanHz
		}
	}

	emit(Frame{
		Seq:  seq,
		TsMs: uint32(time.Now().UnixMilli()),
		Meta: FrameMeta{
			AxisKnown:   axisKnown,
			FixedMode:   fixed,
			TXPaused:    txPaused,
			FreqA:       freqA,
			FreqB:       freqB,
			SignalMinDB: -130,
			SignalMaxDB: -10,
		},
		Bins: pkt.bins,
	})
}

// parseESP32Frames extracts complete XOR-verified frames (66 CC FF | len BE | xor | payload)
// and returns them alongside the unconsumed tail of buf.
func parseESP32Frames(buf []byte) ([]esp32Packet, []byte) {
	var frames []esp32Packet
	pos := 0

	for len(buf)-pos >= 6 {
		idx := bytes.Index(buf[pos:], esp32Magic)
		if idx < 0 {
			pos = max(pos, len(buf)-2)
			break
		}
		pos += idx
		if len(buf)-pos < 6 {
			break
		}

		frameLen := int(binary.BigEndian.Uint16(buf[pos+3 : pos+5]))
		if frameLen < ESP32Bins || frameLen > esp32MaxFrameLen {
			pos++
			continue
		}
		if frameLen >= esp32NominalLen+1 && frameLen <= esp32BugMaxLen {
			frameLen = esp32NominalLen
		}

		totalLen := 6 + frameLen
		if len(buf)-pos < totalLen {
			break
		}

		payload := buf[pos+6 : pos+totalLen]
		var calcXOR byte
		for _, b := range payload {
			calcXOR ^= b
		}
		if calcXOR != buf[pos+5] {
			pos++
			continue
		}

		bins := make([]byte, ESP32Bins)
		for i := 0; i < ESP32Bins; i++ {
			bins[i] = ^payload[i]
		}
		meta, hasMeta := parseFTDX10Meta(payload)
		frames = append(frames, esp32Packet{bins: bins, meta: meta, hasMeta: hasMeta})
		pos += totalLen
	}

	if pos > 0 {
		rem := copy(buf, buf[pos:])
		buf = buf[:rem]
	}
	return frames, buf
}

// parseFTDX10Meta decodes and cross-validates the FTDX10 metadata block in a 4096B payload.
func parseFTDX10Meta(payload []byte) (ftdx10FrameMeta, bool) {
	if len(payload) < 3050 {
		return ftdx10FrameMeta{}, false
	}

	mode, style, ok := parseYaesuModeCodeByte(payload[2917])
	if !ok {
		return ftdx10FrameMeta{}, false
	}

	b3030 := payload[3030]
	spanIdx := int(b3030 & 0x0F)
	if spanIdx >= len(yaesuSpansHz) {
		return ftdx10FrameMeta{}, false
	}
	var nibMode string
	switch b3030 >> 4 {
	case 0x0:
		nibMode = "center"
	case 0x4:
		nibMode = "cursor"
	case 0x8:
		nibMode = "fixed"
	default:
		return ftdx10FrameMeta{}, false
	}
	if nibMode != mode {
		return ftdx10FrameMeta{}, false
	}

	vfo := binary.BigEndian.Uint32(payload[3038:3042])
	start := binary.BigEndian.Uint32(payload[3046:3050])
	if vfo < 30_000 || vfo > 75_000_000 || start > 75_000_000 {
		return ftdx10FrameMeta{}, false
	}
	if (mode == "cursor" || mode == "fixed") && start < 30_000 {
		return ftdx10FrameMeta{}, false
	}

	return ftdx10FrameMeta{
		mode:    mode,
		style:   style,
		spanHz:  yaesuSpansHz[spanIdx],
		vfoHz:   float64(vfo),
		startHz: float64(start),
	}, true
}

func (s *YaesuESP32Source) catSyncLoop(ctx context.Context) {
	if s.rig == nil {
		return
	}
	s.syncFromCAT()

	ticker := time.NewTicker(yaesuCATSyncPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.syncFromCAT()
		}
	}
}

func (s *YaesuESP32Source) syncFromCAT() {
	if s.rig == nil {
		return
	}

	s.mu.RLock()
	inBandMeta := s.hasFrameMeta
	needFreq := s.centerHz <= 0
	s.mu.RUnlock()

	var (
		gotSpan, gotRef, gotMode, gotFreq bool
		newSpan                           float64
		newRef                            float32
		newMode                           string
		newStyle                          yaesuScopeStyle
		newFreq                           float64
	)

	err := s.rig.WithRigRead(func(rig *hamlib.Rig, vfo uint32) error {
		if !isYaesuRig(rig) {
			return nil
		}
		if rep, err := rig.SendRawWithTerm([]byte("SS04;"), ';'); err == nil {
			if db, ok := parseYaesuSS04(string(rep)); ok {
				newRef, gotRef = float32(db), true
			}
		}
		// Once in-band SPI metadata is flowing, span/mode/VFO update at 25 fps;
		// only SS04 (Ref Level) needs periodic CAT polling.
		if inBandMeta {
			return nil
		}
		if needFreq {
			if f, err := rig.GetFreq(vfo); err == nil && f > 0 {
				newFreq, gotFreq = f, true
			}
		}
		if rep, err := rig.SendRawWithTerm([]byte("SS05;"), ';'); err == nil {
			if hz, ok := parseYaesuSS05(string(rep)); ok {
				newSpan, gotSpan = hz, true
			}
		}
		if rep, err := rig.SendRawWithTerm([]byte("SS06;"), ';'); err == nil {
			if m, st, ok := parseYaesuSS06(string(rep)); ok {
				newMode, newStyle, gotMode = m, st, true
			}
		}
		return nil
	})
	if err != nil || (!gotSpan && !gotRef && !gotMode && !gotFreq) {
		return
	}

	changed := false
	s.mu.Lock()
	if gotFreq && s.centerHz <= 0 {
		s.centerHz = newFreq
	}
	if gotSpan && s.spanHz != newSpan {
		s.spanHz, changed = newSpan, true
	}
	if gotRef && math.Abs(float64(s.refDB-newRef)) > 0.01 {
		s.refDB, changed = newRef, true
	}
	if gotMode {
		s.scopeStyle, s.styleSynced = newStyle, true
		if s.mode != newMode {
			s.mode, changed = newMode, true
		}
	}
	s.mu.Unlock()

	if changed {
		s.notifyState()
	}
}

// writeYaesuCAT sends setCmd to a connected Yaesu rig and optionally reads back readCmd.
func (s *YaesuESP32Source) writeYaesuCAT(setCmd, readCmd string, settle time.Duration) (reply string, err error) {
	if s.rig == nil {
		return "", nil
	}
	applied := false
	err = s.rig.WithRigWrite(func(rig *hamlib.Rig, _ uint32) error {
		if !isYaesuRig(rig) {
			return nil
		}
		applied = true
		if setCmd != "" {
			if err := rig.SendRawNoReply([]byte(setCmd)); err != nil {
				return err
			}
			if settle > 0 {
				time.Sleep(settle)
			}
		}
		if readCmd != "" {
			if rep, err := rig.SendRawWithTerm([]byte(readCmd), ';'); err == nil {
				reply = string(rep)
			}
		}
		return nil
	})
	if err != nil && applied {
		return "", err
	}
	return reply, nil
}

// ApplyControl handles interactive scope control commands from WebSocket clients.
func (s *YaesuESP32Source) ApplyControl(cmd ControlCmd) (SourceState, error) {
	switch cmd.Type {
	case "setHold":
		s.mu.Lock()
		s.hold = cmd.Hold
		st := s.stateLocked()
		s.mu.Unlock()
		return st, nil

	case "setSpan":
		if cmd.SpanHz <= 0 {
			return s.State(), fmt.Errorf("invalid spanHz: %v", cmd.SpanHz)
		}
		idx := nearestYaesuSpanIndex(cmd.SpanHz)
		targetHz := yaesuSpansHz[idx]
		rep, err := s.writeYaesuCAT(fmt.Sprintf("SS05%d0000;", idx), "SS05;", 0)
		if err != nil {
			return s.State(), fmt.Errorf("set yaesu span: %w", err)
		}
		if actual, ok := parseYaesuSS05(rep); ok {
			targetHz = actual
		}
		s.mu.Lock()
		s.spanHz = targetHz
		st := s.stateLocked()
		s.mu.Unlock()
		return st, nil

	case "setRef":
		db := min(max(math.Round(float64(cmd.RefDB)*2)/2, -30.0), 30.0)
		rep, err := s.writeYaesuCAT(formatYaesuSS04Set(db), "SS04;", 0)
		if err != nil {
			return s.State(), fmt.Errorf("set yaesu ref level: %w", err)
		}
		if actual, ok := parseYaesuSS04(rep); ok {
			db = actual
		}
		s.mu.Lock()
		s.refDB = float32(db)
		st := s.stateLocked()
		s.mu.Unlock()
		return st, nil

	case "setMode":
		s.mu.RLock()
		style, styleSynced := s.scopeStyle, s.styleSynced
		s.mu.RUnlock()

		if !styleSynced {
			if rep, _ := s.writeYaesuCAT("", "SS06;", 0); rep != "" {
				if _, detected, ok := parseYaesuSS06(rep); ok {
					style, styleSynced = detected, true
				}
			}
		}
		codeChar, normMode, ok := yaesuModeChar(cmd.Mode, style)
		if !ok {
			return s.State(), fmt.Errorf("unsupported yaesu mode %q (expected center, cursor, fixed)", cmd.Mode)
		}
		rep, err := s.writeYaesuCAT(fmt.Sprintf("SS06%c0000;", codeChar), "SS06;", 30*time.Millisecond)
		if err != nil {
			return s.State(), fmt.Errorf("set yaesu scope mode: %w", err)
		}
		if actual, actualStyle, ok := parseYaesuSS06(rep); ok {
			normMode, style, styleSynced = actual, actualStyle, true
		}

		s.mu.Lock()
		s.mode = normMode
		if styleSynced {
			s.scopeStyle, s.styleSynced = style, true
		}
		st := s.stateLocked()
		s.mu.Unlock()
		return st, nil

	default:
		return s.State(), fmt.Errorf("unsupported control command: %s", cmd.Type)
	}
}

func isYaesuRig(rig *hamlib.Rig) bool {
	return rig != nil && strings.Contains(strings.ToLower(rig.MfgName()), "yaesu")
}

func parseYaesuModeCodeByte(b byte) (string, yaesuScopeStyle, bool) {
	if int(b) >= len(yaesuModes) {
		return "", yaesuStyleWFL, false
	}
	e := yaesuModes[b]
	return e.mode, e.style, true
}

func parseYaesuSS05(reply string) (float64, bool) {
	idx := strings.Index(reply, "SS05")
	if idx < 0 || idx+5 > len(reply) {
		return 0, false
	}
	d := int(reply[idx+4] - '0')
	if d < 0 || d >= len(yaesuSpansHz) {
		return 0, false
	}
	return yaesuSpansHz[d], true
}

func parseYaesuSS04(reply string) (float64, bool) {
	idx := strings.Index(reply, "SS04")
	if idx < 0 {
		return 0, false
	}
	rest := reply[idx+4:]
	if semi := strings.IndexByte(rest, ';'); semi >= 0 {
		rest = rest[:semi]
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
	return v, err == nil
}

func formatYaesuSS04Set(db float64) string {
	db = min(max(math.Round(db*2)/2, -30.0), 30.0)
	if db == 0 {
		db = 0 // avoid "-00.0"
	}
	return fmt.Sprintf("SS04%+05.1f;", db)
}

func parseYaesuSS06(reply string) (string, yaesuScopeStyle, bool) {
	idx := strings.Index(reply, "SS06")
	if idx < 0 || idx+5 > len(reply) {
		return "", yaesuStyleWFL, false
	}
	c := reply[idx+4]
	switch {
	case c >= '0' && c <= '9':
		return parseYaesuModeCodeByte(c - '0')
	case c == 'A' || c == 'a':
		return parseYaesuModeCodeByte(10)
	case c == 'B' || c == 'b':
		return parseYaesuModeCodeByte(11)
	default:
		return "", yaesuStyleWFL, false
	}
}

func yaesuModeChar(name string, style yaesuScopeStyle) (byte, string, bool) {
	var canonical string
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "center", "center_scroll":
		canonical = "center"
	case "cursor":
		canonical = "cursor"
	case "fixed", "fix", "fixed_scroll":
		canonical = "fixed"
	default:
		return 0, "", false
	}
	for _, e := range yaesuModes {
		if e.mode == canonical && e.style == style {
			return e.ch, canonical, true
		}
	}
	return 0, "", false
}

func nearestYaesuSpanIndex(targetHz float64) int {
	bestIdx := 0
	bestDiff := math.Abs(yaesuSpansHz[0] - targetHz)
	for i := 1; i < len(yaesuSpansHz); i++ {
		if diff := math.Abs(yaesuSpansHz[i] - targetHz); diff < bestDiff {
			bestDiff, bestIdx = diff, i
		}
	}
	return bestIdx
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
