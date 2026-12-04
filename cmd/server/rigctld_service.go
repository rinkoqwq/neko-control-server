package main

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"

	"go-rig-control/pkg/eventbus"
	"go-rig-control/pkg/hamlib"
	"go-rig-control/pkg/settingstore"
)

// RigctldService provides a rigctld-compatible TCP server.
// All rig access goes through RigService.
type RigctldService struct {
	rig *RigService

	mu      sync.Mutex
	enabled bool
	addr    string
	ln      net.Listener
	conns   map[net.Conn]struct{}
}

// NewRigctldService creates the rigctld service and subscribes to settings updates.
func NewRigctldService(bus *eventbus.Bus, rig *RigService) *RigctldService {
	rs := &RigctldService{
		rig:   rig,
		conns: make(map[net.Conn]struct{}),
	}
	if bus != nil {
		eventbus.Subscribe(bus, func(e eventbus.SettingsChanged) {
			if s, ok := e.Settings.(settingstore.Settings); ok {
				rs.ApplySettings(s.RigctldEnabled, s.RigctldAddr)
			}
		})
	}
	return rs
}

// ApplySettings starts, stops, or restarts the rigctld TCP server based on settings.
// No-op if the effective enabled state and listen address have not changed.
func (rs *RigctldService) ApplySettings(enabled bool, addr string) {
	addr = strings.TrimSpace(addr)
	if !enabled || addr == "" {
		enabled = false
		addr = ""
	}

	rs.mu.Lock()
	defer rs.mu.Unlock()

	if !enabled && !rs.enabled && rs.ln == nil {
		return
	}
	if enabled && rs.enabled && rs.addr == addr && rs.ln != nil {
		return
	}

	wasRunning := rs.ln != nil
	rs.stopLocked()

	if !enabled {
		if wasRunning {
			log.Println("[rigctld] Stopped")
		}
		return
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("[rigctld] Failed to listen on %s: %v", addr, err)
		return
	}

	rs.ln = ln
	rs.enabled = true
	rs.addr = addr
	log.Printf("[rigctld] Listening on %s", ln.Addr().String())
	go rs.serve(ln)
}

// Start launches the TCP server on addr.
func (rs *RigctldService) Start(addr string) {
	rs.ApplySettings(addr != "", addr)
}

// Stop closes the rigctld TCP listener and any active client connections.
func (rs *RigctldService) Stop() {
	rs.ApplySettings(false, "")
}

// ListenAddr returns the actual bound address (useful when listening on ":0"), or "" if stopped.
func (rs *RigctldService) ListenAddr() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.ln == nil {
		return ""
	}
	return rs.ln.Addr().String()
}

func (rs *RigctldService) stopLocked() {
	if rs.ln != nil {
		rs.ln.Close()
		rs.ln = nil
	}
	for conn := range rs.conns {
		conn.Close()
		delete(rs.conns, conn)
	}
	rs.enabled = false
	rs.addr = ""
}

func (rs *RigctldService) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("[rigctld] Accept error: %v", err)
			continue
		}
		rs.mu.Lock()
		if rs.ln != ln {
			rs.mu.Unlock()
			conn.Close()
			return
		}
		rs.conns[conn] = struct{}{}
		rs.mu.Unlock()
		go rs.handleConn(conn)
	}
}

func (rs *RigctldService) handleConn(conn net.Conn) {
	defer func() {
		rs.mu.Lock()
		delete(rs.conns, conn)
		rs.mu.Unlock()
		conn.Close()
	}()
	addr := conn.RemoteAddr().String()
	log.Printf("[rigctld] Client connected: %s", addr)
	defer log.Printf("[rigctld] Client disconnected: %s", addr)

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}

		resp, quit := rs.dispatch(line)
		if resp != "" {
			conn.Write([]byte(resp))
		}
		if quit {
			return
		}
	}
}

// dispatch parses one protocol line and returns the response text.
// Short commands: f, F 14074000, M USB 2400, etc.
// Long commands:  \get_freq, \set_freq 14074000, \dump_state, etc.
func (rs *RigctldService) dispatch(line string) (resp string, quit bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", false
	}

	// Long command: starts with '\'
	if line[0] == '\\' {
		parts := strings.SplitN(line, " ", 2)
		cmd := parts[0]
		args := ""
		if len(parts) > 1 {
			args = parts[1]
		}
		return rs.exec(cmd, args)
	}

	// Short command: first byte is the command letter
	cmd := string(line[0])
	args := ""
	if len(line) > 1 {
		args = strings.TrimSpace(line[1:])
	}
	return rs.exec(cmd, args)
}

func (rs *RigctldService) exec(cmd, args string) (string, bool) {
	switch cmd {
	// --- get ---
	case "f", "\\get_freq":
		return rs.getFreq(), false
	case "m", "\\get_mode":
		return rs.getMode(), false
	case "t", "\\get_ptt":
		return rs.getPTT(), false
	case "v", "\\get_vfo":
		return rs.getVFO(), false
	case "s", "\\get_split_vfo":
		return rs.getSplitVFO(), false
	case "i", "\\get_split_freq":
		return rs.getSplitFreq(), false
	case "x", "\\get_split_mode":
		return rs.getSplitMode(), false
	case "l", "\\get_level":
		return rs.getLevel(args), false
	case "u", "\\get_func":
		return rs.getFunc(args), false
	case "j", "\\get_rit":
		return rs.getRIT(), false
	case "z", "\\get_xit":
		return rs.getXIT(), false

	// --- set ---
	case "F", "\\set_freq":
		return rs.setFreq(args), false
	case "M", "\\set_mode":
		return rs.setMode(args), false
	case "T", "\\set_ptt":
		return rs.setPTT(args), false
	case "V", "\\set_vfo":
		return rs.setVFO(args), false
	case "S", "\\set_split_vfo":
		return rs.setSplitVFO(args), false
	case "I", "\\set_split_freq":
		return rs.setSplitFreq(args), false
	case "X", "\\set_split_mode":
		return rs.setSplitMode(args), false
	case "L", "\\set_level":
		return rs.setLevel(args), false
	case "U", "\\set_func":
		return rs.setFunc(args), false
	case "J", "\\set_rit":
		return rs.setRIT(args), false
	case "Z", "\\set_xit":
		return rs.setXIT(args), false

	// --- special ---
	case "w", "\\get_powerstat":
		return rs.getPowerStat(), false
	case "W", "\\set_powerstat":
		return rprt(0), false
	case "_", "\\get_info":
		return rs.getInfo(), false
	case "\\dump_state":
		return rs.dumpState(), false
	case "\\chk_vfo":
		return "CHKVFO 0\n", false
	case "q", "Q", "\\quit":
		return "RPRT 0\n", true

	default:
		return rprt(-4), false // RIG_ENIMPL
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func rprt(code int) string {
	return fmt.Sprintf("RPRT %d\n", code)
}

func errCode(err error) int {
	if he, ok := err.(*hamlib.Error); ok {
		return he.Code
	}
	return -1
}

func (rs *RigctldService) withRig(fn func(rig *hamlib.Rig, vfo uint32) string) string {
	return rs.rig.WithRigReturning(fn)
}

func (rs *RigctldService) withRigWrite(fn func(rig *hamlib.Rig, vfo uint32) string) string {
	return rs.rig.WithRigWriteReturning(fn)
}

// ---------------------------------------------------------------------------
// get commands — return value(s), one per line; RPRT on error
// ---------------------------------------------------------------------------

func (rs *RigctldService) getFreq() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		freq, err := rig.GetFreq(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%.0f\n", freq)
	})
}

func (rs *RigctldService) getMode() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		mode, width, err := rig.GetMode(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%s\n%d\n", hamlib.ModeName(mode), width)
	})
}

func (rs *RigctldService) getPTT() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		ptt, err := rig.GetPTT(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n", ptt)
	})
}

func (rs *RigctldService) getVFO() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		v, err := rig.GetVFO()
		if err != nil {
			return rprt(errCode(err))
		}
		return hamlib.VFOName(v) + "\n"
	})
}

func (rs *RigctldService) getSplitVFO() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		split, txVFO, err := rig.GetSplitVFO(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n%s\n", split, hamlib.VFOName(txVFO))
	})
}

func (rs *RigctldService) getSplitFreq() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		freq, err := rig.GetSplitFreq(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%.0f\n", freq)
	})
}

func (rs *RigctldService) getSplitMode() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		mode, width, err := rig.GetSplitMode(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%s\n%d\n", hamlib.ModeName(mode), width)
	})
}

func (rs *RigctldService) getLevel(args string) string {
	if args == "" {
		return rprt(-1)
	}
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		lv := hamlib.ParseLevel(strings.ToUpper(args))
		if lv == hamlib.LevelNone {
			return rprt(-1)
		}
		if hamlib.LevelIsFloat(lv) {
			val, err := rig.GetLevelFloat(vfo, lv)
			if err != nil {
				return rprt(errCode(err))
			}
			return fmt.Sprintf("%f\n", val)
		}
		val, err := rig.GetLevelInt(vfo, lv)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n", val)
	})
}

func (rs *RigctldService) getFunc(args string) string {
	if args == "" {
		return rprt(-1)
	}
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		fn := hamlib.ParseFunc(strings.ToUpper(args))
		if fn == hamlib.FuncNone {
			return rprt(-1)
		}
		on, err := rig.GetFunc(vfo, fn)
		if err != nil {
			return rprt(errCode(err))
		}
		if on {
			return "1\n"
		}
		return "0\n"
	})
}

func (rs *RigctldService) getRIT() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		rit, err := rig.GetRIT(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n", rit)
	})
}

func (rs *RigctldService) getXIT() string {
	return rs.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		xit, err := rig.GetXIT(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n", xit)
	})
}

func (rs *RigctldService) getPowerStat() string {
	if !rs.rig.IsConnected() {
		return "0\n"
	}
	return "1\n"
}

func (rs *RigctldService) getInfo() string {
	return rs.rig.GetInfo() + "\n"
}

// ---------------------------------------------------------------------------
// set commands — return RPRT <code>
// ---------------------------------------------------------------------------

func (rs *RigctldService) setFreq(args string) string {
	freq, err := strconv.ParseFloat(strings.TrimSpace(args), 64)
	if err != nil {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetFreq(vfo, freq); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setMode(args string) string {
	parts := strings.Fields(args)
	if len(parts) < 2 {
		return rprt(-1)
	}
	mode := hamlib.ParseMode(strings.ToUpper(parts[0]))
	if mode == hamlib.ModeNone {
		return rprt(-1)
	}
	width, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetMode(vfo, mode, width); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setPTT(args string) string {
	ptt, err := strconv.Atoi(strings.TrimSpace(args))
	if err != nil {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetPTT(vfo, ptt); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setVFO(args string) string {
	v := hamlib.ParseVFO(strings.ToUpper(strings.TrimSpace(args)))
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetVFO(v); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setSplitVFO(args string) string {
	parts := strings.Fields(args)
	if len(parts) < 2 {
		return rprt(-1)
	}
	split, err := strconv.Atoi(parts[0])
	if err != nil {
		return rprt(-1)
	}
	txVFO := hamlib.ParseVFO(strings.ToUpper(parts[1]))
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetSplitVFO(vfo, split, txVFO); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setSplitFreq(args string) string {
	freq, err := strconv.ParseFloat(strings.TrimSpace(args), 64)
	if err != nil {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetSplitFreq(vfo, freq); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setSplitMode(args string) string {
	parts := strings.Fields(args)
	if len(parts) < 2 {
		return rprt(-1)
	}
	mode := hamlib.ParseMode(strings.ToUpper(parts[0]))
	if mode == hamlib.ModeNone {
		return rprt(-1)
	}
	width, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetSplitMode(vfo, mode, width); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setLevel(args string) string {
	parts := strings.Fields(args)
	if len(parts) < 2 {
		return rprt(-1)
	}
	lv := hamlib.ParseLevel(strings.ToUpper(parts[0]))
	if lv == hamlib.LevelNone {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if hamlib.LevelIsFloat(lv) {
			val, err := strconv.ParseFloat(parts[1], 32)
			if err != nil {
				return rprt(-1)
			}
			if err := rig.SetLevelFloat(vfo, lv, float32(val)); err != nil {
				return rprt(errCode(err))
			}
		} else {
			val, err := strconv.Atoi(parts[1])
			if err != nil {
				return rprt(-1)
			}
			if err := rig.SetLevelInt(vfo, lv, val); err != nil {
				return rprt(errCode(err))
			}
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setFunc(args string) string {
	parts := strings.Fields(args)
	if len(parts) < 2 {
		return rprt(-1)
	}
	fn := hamlib.ParseFunc(strings.ToUpper(parts[0]))
	if fn == hamlib.FuncNone {
		return rprt(-1)
	}
	val, err := strconv.Atoi(parts[1])
	if err != nil {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetFunc(vfo, fn, val != 0); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setRIT(args string) string {
	rit, err := strconv.ParseInt(strings.TrimSpace(args), 10, 64)
	if err != nil {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetRIT(vfo, rit); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (rs *RigctldService) setXIT(args string) string {
	xit, err := strconv.ParseInt(strings.TrimSpace(args), 10, 64)
	if err != nil {
		return rprt(-1)
	}
	return rs.withRigWrite(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetXIT(vfo, xit); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

// ---------------------------------------------------------------------------
// \dump_state — rig capabilities dump (protocol version 0)
// ---------------------------------------------------------------------------

func (rs *RigctldService) dumpState() string {
	rig, unlock := rs.rig.RigLocked()
	defer unlock()

	var b strings.Builder

	if rig == nil {
		// Minimal valid dump_state when no rig is connected
		b.WriteString("0\n0\n0\n")
		b.WriteString("0 0 0 0 0 0 0\n") // rx end
		b.WriteString("0 0 0 0 0 0 0\n") // tx end
		b.WriteString("0 0\n")            // tuning steps end
		b.WriteString("0 0\n")            // filters end
		b.WriteString("0\n0\n0\n0\n")     // max_rit, max_xit, max_ifshift, announces
		b.WriteString("0\n")              // preamp end
		b.WriteString("0\n")              // attenuator end
		b.WriteString("0x0\n0x0\n0x0\n0x0\n0x0\n0x0\n") // has_get/set func/level/parm
		return b.String()
	}

	// Protocol version
	b.WriteString("0\n")
	// Rig model
	fmt.Fprintf(&b, "%d\n", rig.RigModel())
	// ITU region
	b.WriteString("0\n")

	// RX range: claim 30 kHz – 200 MHz, all modes
	b.WriteString("30000.000000 199999999.000000 0x1fffffffff -1 -1 0x0 0x0\n")
	b.WriteString("0 0 0 0 0 0 0\n")

	// TX range
	b.WriteString("30000.000000 199999999.000000 0x1fffffffff 5000 100000 0x0 0x0\n")
	b.WriteString("0 0 0 0 0 0 0\n")

	// Tuning steps (none)
	b.WriteString("0 0\n")
	// Filters (none)
	b.WriteString("0 0\n")

	// max_rit, max_xit, max_ifshift, announces
	fmt.Fprintf(&b, "%d\n%d\n%d\n0\n", rig.MaxRIT(), rig.MaxXIT(), rig.MaxIFShift())

	// Preamp list (none) + end marker
	b.WriteString("0\n")
	// Attenuator list (none) + end marker
	b.WriteString("0\n")

	// Capability bitmasks
	fmt.Fprintf(&b, "0x%x\n", rig.HasGetFunc())
	fmt.Fprintf(&b, "0x%x\n", rig.HasSetFunc())
	fmt.Fprintf(&b, "0x%x\n", rig.HasGetLevel())
	fmt.Fprintf(&b, "0x%x\n", rig.HasSetLevel())
	fmt.Fprintf(&b, "0x%x\n", rig.HasGetParm())
	fmt.Fprintf(&b, "0x%x\n", rig.HasSetParm())

	return b.String()
}
