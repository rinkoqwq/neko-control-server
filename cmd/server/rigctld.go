package main

import (
	"bufio"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"

	"go-rig-control/pkg/hamlib"
)

func (s *server) startRigctld(addr string) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("[rigctld] Failed to listen on %s: %v", addr, err)
	}
	log.Printf("[rigctld] Listening on %s", addr)
	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Printf("[rigctld] Accept error: %v", err)
			continue
		}
		go s.handleRigctldConn(conn)
	}
}

func (s *server) handleRigctldConn(conn net.Conn) {
	defer conn.Close()
	addr := conn.RemoteAddr().String()
	log.Printf("[rigctld] Client connected: %s", addr)
	defer log.Printf("[rigctld] Client disconnected: %s", addr)

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}

		resp, quit := s.rigctldDispatch(line)
		if resp != "" {
			conn.Write([]byte(resp))
		}
		if quit {
			return
		}
	}
}

// rigctldDispatch parses one protocol line and returns the response text.
// Short commands: f, F 14074000, M USB 2400, etc.
// Long commands:  \get_freq, \set_freq 14074000, \dump_state, etc.
func (s *server) rigctldDispatch(line string) (resp string, quit bool) {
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
		return s.rigctldExec(cmd, args)
	}

	// Short command: first byte is the command letter
	cmd := string(line[0])
	args := ""
	if len(line) > 1 {
		args = strings.TrimSpace(line[1:])
	}
	return s.rigctldExec(cmd, args)
}

func (s *server) rigctldExec(cmd, args string) (string, bool) {
	switch cmd {
	// --- get ---
	case "f", "\\get_freq":
		return s.rigctldGetFreq(), false
	case "m", "\\get_mode":
		return s.rigctldGetMode(), false
	case "t", "\\get_ptt":
		return s.rigctldGetPTT(), false
	case "v", "\\get_vfo":
		return s.rigctldGetVFO(), false
	case "s", "\\get_split_vfo":
		return s.rigctldGetSplitVFO(), false
	case "i", "\\get_split_freq":
		return s.rigctldGetSplitFreq(), false
	case "x", "\\get_split_mode":
		return s.rigctldGetSplitMode(), false
	case "l", "\\get_level":
		return s.rigctldGetLevel(args), false
	case "u", "\\get_func":
		return s.rigctldGetFunc(args), false
	case "j", "\\get_rit":
		return s.rigctldGetRIT(), false
	case "z", "\\get_xit":
		return s.rigctldGetXIT(), false

	// --- set ---
	case "F", "\\set_freq":
		return s.rigctldSetFreq(args), false
	case "M", "\\set_mode":
		return s.rigctldSetMode(args), false
	case "T", "\\set_ptt":
		return s.rigctldSetPTT(args), false
	case "V", "\\set_vfo":
		return s.rigctldSetVFO(args), false
	case "S", "\\set_split_vfo":
		return s.rigctldSetSplitVFO(args), false
	case "I", "\\set_split_freq":
		return s.rigctldSetSplitFreq(args), false
	case "X", "\\set_split_mode":
		return s.rigctldSetSplitMode(args), false
	case "L", "\\set_level":
		return s.rigctldSetLevel(args), false
	case "U", "\\set_func":
		return s.rigctldSetFunc(args), false
	case "J", "\\set_rit":
		return s.rigctldSetRIT(args), false
	case "Z", "\\set_xit":
		return s.rigctldSetXIT(args), false

	// --- special ---
	case "w", "\\get_powerstat":
		return s.rigctldGetPowerStat(), false
	case "W", "\\set_powerstat":
		return rprt(0), false
	case "_", "\\get_info":
		return s.rigctldGetInfo(), false
	case "\\dump_state":
		return s.rigctldDumpState(), false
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

func (s *server) withRig(fn func(rig *hamlib.Rig, vfo uint32) string) string {
	s.rigMu.RLock()
	defer s.rigMu.RUnlock()
	if s.rig == nil {
		return rprt(-8) // RIG_EPROTO
	}
	return fn(s.rig, hamlib.VFOCurrent)
}

// ---------------------------------------------------------------------------
// get commands — return value(s), one per line; RPRT on error
// ---------------------------------------------------------------------------

func (s *server) rigctldGetFreq() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		freq, err := rig.GetFreq(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%.0f\n", freq)
	})
}

func (s *server) rigctldGetMode() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		mode, width, err := rig.GetMode(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%s\n%d\n", hamlib.ModeName(mode), width)
	})
}

func (s *server) rigctldGetPTT() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		ptt, err := rig.GetPTT(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n", ptt)
	})
}

func (s *server) rigctldGetVFO() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		v, err := rig.GetVFO()
		if err != nil {
			return rprt(errCode(err))
		}
		return hamlib.VFOName(v) + "\n"
	})
}

func (s *server) rigctldGetSplitVFO() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		split, txVFO, err := rig.GetSplitVFO(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n%s\n", split, hamlib.VFOName(txVFO))
	})
}

func (s *server) rigctldGetSplitFreq() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		freq, err := rig.GetSplitFreq(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%.0f\n", freq)
	})
}

func (s *server) rigctldGetSplitMode() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		mode, width, err := rig.GetSplitMode(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%s\n%d\n", hamlib.ModeName(mode), width)
	})
}

func (s *server) rigctldGetLevel(args string) string {
	if args == "" {
		return rprt(-1)
	}
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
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

func (s *server) rigctldGetFunc(args string) string {
	if args == "" {
		return rprt(-1)
	}
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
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

func (s *server) rigctldGetRIT() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		rit, err := rig.GetRIT(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n", rit)
	})
}

func (s *server) rigctldGetXIT() string {
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		xit, err := rig.GetXIT(vfo)
		if err != nil {
			return rprt(errCode(err))
		}
		return fmt.Sprintf("%d\n", xit)
	})
}

func (s *server) rigctldGetPowerStat() string {
	s.rigMu.RLock()
	defer s.rigMu.RUnlock()
	if s.rig == nil {
		return "0\n"
	}
	return "1\n"
}

func (s *server) rigctldGetInfo() string {
	s.rigMu.RLock()
	defer s.rigMu.RUnlock()
	if s.rig == nil {
		return "No rig\n"
	}
	return s.rig.GetInfo() + "\n"
}

// ---------------------------------------------------------------------------
// set commands — return RPRT <code>
// ---------------------------------------------------------------------------

func (s *server) rigctldSetFreq(args string) string {
	freq, err := strconv.ParseFloat(strings.TrimSpace(args), 64)
	if err != nil {
		return rprt(-1)
	}
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetFreq(vfo, freq); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetMode(args string) string {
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
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetMode(vfo, mode, width); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetPTT(args string) string {
	ptt, err := strconv.Atoi(strings.TrimSpace(args))
	if err != nil {
		return rprt(-1)
	}
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetPTT(vfo, ptt); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetVFO(args string) string {
	v := hamlib.ParseVFO(strings.ToUpper(strings.TrimSpace(args)))
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetVFO(v); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetSplitVFO(args string) string {
	parts := strings.Fields(args)
	if len(parts) < 2 {
		return rprt(-1)
	}
	split, err := strconv.Atoi(parts[0])
	if err != nil {
		return rprt(-1)
	}
	txVFO := hamlib.ParseVFO(strings.ToUpper(parts[1]))
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetSplitVFO(vfo, split, txVFO); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetSplitFreq(args string) string {
	freq, err := strconv.ParseFloat(strings.TrimSpace(args), 64)
	if err != nil {
		return rprt(-1)
	}
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetSplitFreq(vfo, freq); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetSplitMode(args string) string {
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
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetSplitMode(vfo, mode, width); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetLevel(args string) string {
	parts := strings.Fields(args)
	if len(parts) < 2 {
		return rprt(-1)
	}
	lv := hamlib.ParseLevel(strings.ToUpper(parts[0]))
	if lv == hamlib.LevelNone {
		return rprt(-1)
	}
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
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

func (s *server) rigctldSetFunc(args string) string {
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
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetFunc(vfo, fn, val != 0); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetRIT(args string) string {
	rit, err := strconv.ParseInt(strings.TrimSpace(args), 10, 64)
	if err != nil {
		return rprt(-1)
	}
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetRIT(vfo, rit); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

func (s *server) rigctldSetXIT(args string) string {
	xit, err := strconv.ParseInt(strings.TrimSpace(args), 10, 64)
	if err != nil {
		return rprt(-1)
	}
	return s.withRig(func(rig *hamlib.Rig, vfo uint32) string {
		if err := rig.SetXIT(vfo, xit); err != nil {
			return rprt(errCode(err))
		}
		return rprt(0)
	})
}

// ---------------------------------------------------------------------------
// \dump_state — rig capabilities dump (protocol version 0)
// ---------------------------------------------------------------------------

func (s *server) rigctldDumpState() string {
	s.rigMu.RLock()
	defer s.rigMu.RUnlock()

	var b strings.Builder

	if s.rig == nil {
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

	rig := s.rig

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
