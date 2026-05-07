// CLI tool for controlling amateur radio transceivers via Hamlib.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"go-rig-control/pkg/hamlib"
)

var (
	fModel = flag.Uint("model", uint(hamlib.ModelDummy), "Hamlib rig model ID (1=Dummy, 2=NetRigctl)")
	fPort  = flag.String("port", "", "Serial port or network address")
	fDebug = flag.Int("debug", hamlib.DebugNone, "Debug level (0-5)")
	fVFO   = flag.String("vfo", "curr", "VFO to use (curr, A, B)")
)

func main() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, `Usage: rigctl [flags] <command> [args]

Commands:
  info                  Show rig info
  get freq              Get frequency
  get mode              Get mode and passband
  get vfo               Get active VFO
  get ptt               Get PTT status
  get strength          Get signal strength
  set freq <hz>         Set frequency in Hz
  set rit <hz>          Set RIT offset in Hz
  set xit <hz>          Set XIT offset in Hz
  set mode <mode> [bw]  Set mode (AM,FM,USB,LSB,CW,...)
  set vfo <A|B>         Switch VFO
  set ptt <on|off>      Set PTT
  shell                 Interactive shell

Flags:
`)
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(1)
	}

	hamlib.SetDebugLevel(*fDebug)

	rig := openRig()
	defer rig.Close()

	vfo := parseVFO(*fVFO)
	args := flag.Args()

	switch args[0] {
	case "info":
		cmdInfo(rig)
	case "get":
		if len(args) < 2 {
			die("usage: rigctl get <freq|mode|vfo|ptt|strength>")
		}
		cmdGet(rig, vfo, args[1])
	case "set":
		if len(args) < 3 {
			die("usage: rigctl set <freq|mode|vfo|ptt> <value>")
		}
		cmdSet(rig, vfo, args[1], args[2:])
	case "shell":
		cmdShell(rig, vfo)
	default:
		die("unknown command: %s", args[0])
	}
}

func openRig() *hamlib.Rig {
	var rig *hamlib.Rig
	var err error
	if *fPort != "" {
		rig, err = hamlib.OpenWithPort(uint32(*fModel), *fPort, 0, 0)
	} else {
		rig, err = hamlib.Open(uint32(*fModel))
	}
	if err != nil {
		log.Fatalf("Failed to open rig: %v", err)
	}
	return rig
}

func parseVFO(s string) uint32 {
	switch strings.ToUpper(s) {
	case "A", "VFOA":
		return hamlib.VFOA
	case "B", "VFOB":
		return hamlib.VFOB
	default:
		return hamlib.VFOCurrent
	}
}

func cmdInfo(rig *hamlib.Rig) {
	fmt.Printf("Info: %s\n", rig.GetInfo())
	if freq, err := rig.GetFreq(hamlib.VFOCurrent); err == nil {
		fmt.Printf("Freq: %.0f Hz (%.6f MHz)\n", freq, freq/1e6)
	}
	if mode, width, err := rig.GetMode(hamlib.VFOCurrent); err == nil {
		fmt.Printf("Mode: %s  Passband: %d Hz\n", hamlib.ModeName(mode), width)
	}
	if vfo, err := rig.GetVFO(); err == nil {
		fmt.Printf("VFO:  %s\n", hamlib.VFOName(vfo))
	}
	if ptt, err := rig.GetPTT(hamlib.VFOCurrent); err == nil {
		fmt.Printf("PTT:  %s\n", pttStr(ptt))
	}
	if s, err := rig.GetStrength(hamlib.VFOCurrent); err == nil {
		fmt.Printf("S-Meter: %d dB (rel S9)\n", s)
	}
}

func cmdGet(rig *hamlib.Rig, vfo uint32, what string) {
	switch what {
	case "freq", "frequency":
		freq, err := rig.GetFreq(vfo)
		chk(err)
		fmt.Printf("%.0f\n", freq)
	case "mode":
		mode, width, err := rig.GetMode(vfo)
		chk(err)
		fmt.Printf("%s %d\n", hamlib.ModeName(mode), width)
	case "vfo":
		v, err := rig.GetVFO()
		chk(err)
		fmt.Println(hamlib.VFOName(v))
	case "ptt":
		ptt, err := rig.GetPTT(vfo)
		chk(err)
		fmt.Println(pttStr(ptt))
	case "strength", "signal", "smeter":
		s, err := rig.GetStrength(vfo)
		chk(err)
		fmt.Printf("%d dB\n", s)
	case "rit":
		rit, err := rig.GetRIT(vfo)
		chk(err)
		fmt.Printf("%d Hz\n", rit)
	case "xit":
		xit, err := rig.GetXIT(vfo)
		chk(err)
		fmt.Printf("%d Hz\n", xit)
	default:
		fmt.Fprintf(os.Stderr, "unknown get target: %s\n", what)
	}
}

func cmdSet(rig *hamlib.Rig, vfo uint32, what string, vals []string) {
	switch what {
	case "freq", "frequency":
		f, err := strconv.ParseFloat(vals[0], 64)
		if err != nil {
			die("invalid frequency: %s", vals[0])
		}
		chk(rig.SetFreq(vfo, f))
		fmt.Printf("Frequency set to %.0f Hz\n", f)
	case "mode":
		mode := hamlib.ParseMode(strings.ToUpper(vals[0]))
		if mode == hamlib.ModeNone {
			die("unknown mode: %s", vals[0])
		}
		var width int64 = hamlib.PassbandNormal
		if len(vals) > 1 {
			w, err := strconv.ParseInt(vals[1], 10, 64)
			if err != nil {
				die("invalid bandwidth: %s", vals[1])
			}
			width = w
		}
		chk(rig.SetMode(vfo, mode, width))
		fmt.Printf("Mode set to %s\n", hamlib.ModeName(mode))
	case "vfo":
		v := parseVFO(vals[0])
		chk(rig.SetVFO(v))
		fmt.Printf("VFO set to %s\n", hamlib.VFOName(v))
	case "ptt":
		var ptt int
		switch strings.ToLower(vals[0]) {
		case "on", "1", "true":
			ptt = hamlib.PTTOn
		case "off", "0", "false":
			ptt = hamlib.PTTOff
		default:
			die("invalid ptt value: %s (use on/off)", vals[0])
		}
		chk(rig.SetPTT(vfo, ptt))
		fmt.Printf("PTT set to %s\n", pttStr(ptt))
	case "rit":
		rit, err := strconv.ParseInt(vals[0], 10, 64)
		chk(err)
		chk(rig.SetRIT(vfo, rit))
		fmt.Printf("RIT set to %d Hz\n", rit)
	case "xit":
		xit, err := strconv.ParseInt(vals[0], 10, 64)
		chk(err)
		chk(rig.SetXIT(vfo, xit))
		fmt.Printf("XIT set to %d Hz\n", xit)
	default:
		fmt.Fprintf(os.Stderr, "unknown set target: %s\n", what)
	}
}

func cmdShell(rig *hamlib.Rig, vfo uint32) {
	fmt.Println("Rig control shell. Type 'help' for commands, 'quit' to exit.")
	scanner := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("rig> ")
		if !scanner.Scan() {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		cmd := strings.ToLower(parts[0])

		switch cmd {
		case "quit", "exit", "q":
			fmt.Println("73!")
			return
		case "help", "h", "?":
			printShellHelp()
		case "info", "i":
			cmdInfo(rig)
		case "freq", "f":
			if len(parts) > 1 {
				cmdSet(rig, vfo, "freq", parts[1:])
			} else {
				cmdGet(rig, vfo, "freq")
			}
		case "rit", "r":
			if len(parts) > 1 {
				cmdSet(rig, vfo, "rit", parts[1:])
			} else {
				cmdGet(rig, vfo, "rit")
			}
		case "xit", "x":
			if len(parts) > 1 {
				cmdSet(rig, vfo, "xit", parts[1:])
			} else {
				cmdGet(rig, vfo, "xit")
			}
		case "mode", "m":
			if len(parts) > 1 {
				cmdSet(rig, vfo, "mode", parts[1:])
			} else {
				cmdGet(rig, vfo, "mode")
			}
		case "vfo", "v":
			if len(parts) > 1 {
				nv := parseVFO(parts[1])
				if err := rig.SetVFO(nv); err != nil {
					fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				} else {
					vfo = nv
					fmt.Printf("VFO set to %s\n", hamlib.VFOName(nv))
				}
			} else {
				cmdGet(rig, vfo, "vfo")
			}
		case "ptt", "t":
			if len(parts) > 1 {
				cmdSet(rig, vfo, "ptt", parts[1:])
			} else {
				cmdGet(rig, vfo, "ptt")
			}
		case "strength", "s", "smeter":
			cmdGet(rig, vfo, "strength")
		default:
			fmt.Printf("Unknown command: %s (type 'help')\n", cmd)
		}
	}
}

func printShellHelp() {
	fmt.Println(`Commands:
  info     (i)          Show all rig info
  freq     (f) [hz]     Get or set frequency
  mode     (m) [mode]   Get or set mode (AM,FM,USB,LSB,CW,...)
  vfo      (v) [A|B]    Get or set VFO
  ptt      (t) [on|off] Get or set PTT
  strength (s)          Get signal strength
  help     (h)          Show this help
  quit     (q)          Exit`)
}

func pttStr(ptt int) string {
	if ptt == hamlib.PTTOff {
		return "OFF"
	}
	return "ON"
}

func chk(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	}
}

func die(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
