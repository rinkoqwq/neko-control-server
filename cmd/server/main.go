// WebSocket-based rig control server.
//
// Periodically polls the rig state via Cgo/Hamlib and pushes updates
// to all connected WebSocket clients. Accepts control commands from clients.
//
// Usage:
//
//	go run ./cmd/server -model 1
//	go run ./cmd/server -model 3085 -port /dev/ttyUSB0 -listen :8080
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"go-rig-control/pkg/hamlib"
)

// ---------------------------------------------------------------------------
// Configuration: which functions & levels to poll / expose to the frontend.
// TODO: make this user-configurable at runtime (API / config file).
// ---------------------------------------------------------------------------

// FuncEntry describes a rig function to monitor.
type FuncEntry struct {
	Name    string `json:"name"`
	Setting uint64 `json:"-"`
}

// LevelEntry describes a rig level to monitor.
type LevelEntry struct {
	Name    string `json:"name"`
	Setting uint64 `json:"-"`
	IsFloat bool   `json:"isFloat"`
	// IsMeter marks read-only meter levels (STRENGTH, SWR, ALC, etc.)
	IsMeter bool `json:"isMeter"`
}

// defaultFuncs is the default list of functions exposed to the frontend.
// Users will be able to customise this list later.
func defaultFuncs() []FuncEntry {
	return []FuncEntry{
		{"NB", hamlib.FuncNB},
		{"COMP", hamlib.FuncCOMP},
		{"VOX", hamlib.FuncVOX},
		{"TONE", hamlib.FuncTONE},
		{"TSQL", hamlib.FuncTSQL},
		{"SBKIN", hamlib.FuncSBKIN},
		{"FBKIN", hamlib.FuncFBKIN},
		{"ANF", hamlib.FuncANF},
		{"NR", hamlib.FuncNR},
		{"MON", hamlib.FuncMON},
		{"LOCK", hamlib.FuncLOCK},
		{"MUTE", hamlib.FuncMUTE},
		{"RIT", hamlib.FuncRIT},
		{"AFC", hamlib.FuncAFC},
	}
}

// defaultLevels is the default list of levels exposed to the frontend.
func defaultLevels() []LevelEntry {
	return []LevelEntry{
		// Controllable float levels
		{"AF", hamlib.LevelAF, true, false},
		{"RF", hamlib.LevelRF, true, false},
		{"SQL", hamlib.LevelSQL, true, false},
		{"APF", hamlib.LevelAPF, true, false},
		{"NR", hamlib.LevelNR, true, false},
		{"NB", hamlib.LevelNB, true, false},
		{"RFPOWER", hamlib.LevelRFPower, true, false},
		{"MICGAIN", hamlib.LevelMicGain, true, false},
		{"COMP", hamlib.LevelComp, true, false},
		{"VOXGAIN", hamlib.LevelVoxGain, true, false},
		{"ANTIVOX", hamlib.LevelAntiVox, true, false},
		{"MONITOR_GAIN", hamlib.LevelMonitorGain, true, false},
		// Controllable int levels
		{"PREAMP", hamlib.LevelPreamp, false, false},
		{"ATT", hamlib.LevelATT, false, false},
		{"AGC", hamlib.LevelAGC, false, false},
		{"CWPITCH", hamlib.LevelCWPitch, false, false},
		{"KEYSPD", hamlib.LevelKeySpd, false, false},
		{"NOTCHF", hamlib.LevelNotchF, false, false},
		// Read-only meters
		{"STRENGTH", hamlib.LevelStrength, false, true},
		{"SWR", hamlib.LevelSWR, true, true},
		{"ALC", hamlib.LevelALC, true, true},
		{"RFPOWER_METER", hamlib.LevelRFPowerMeter, true, true},
		{"COMP_METER", hamlib.LevelCompMeter, true, true},
		{"VD_METER", hamlib.LevelVDMeter, true, true},
		{"ID_METER", hamlib.LevelIDMeter, true, true},
	}
}

// ---------------------------------------------------------------------------
// WebSocket hub: manages connected clients
// ---------------------------------------------------------------------------

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

type client struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (c *client) send(msg interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteJSON(msg)
}

type hub struct {
	mu      sync.Mutex
	clients map[*client]struct{}
}

func newHub() *hub {
	return &hub{clients: make(map[*client]struct{})}
}

func (h *hub) add(c *client) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

func (h *hub) remove(c *client) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *hub) broadcast(msg interface{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if err := c.send(msg); err != nil {
			c.conn.Close()
			delete(h.clients, c)
		}
	}
}

// ---------------------------------------------------------------------------
// JSON message types (frontend <-> backend)
// ---------------------------------------------------------------------------

// outMsg is the wrapper sent to the frontend.
type outMsg struct {
	Type string        `json:"type"`
	Data []interface{} `json:"data,omitempty"`
	Msg  string        `json:"message,omitempty"`
}

// inMsg is the command received from the frontend.
type inMsg struct {
	Type     string  `json:"type"`
	Value    float64 `json:"value"`
	Mode     string  `json:"mode,omitempty"`
	Passband int64   `json:"passband,omitempty"`
	VFO      string  `json:"vfo,omitempty"`
	Func     string  `json:"func,omitempty"`
	Level    string  `json:"level,omitempty"`
}

// ---------------------------------------------------------------------------
// Server
// ---------------------------------------------------------------------------

type server struct {
	rig    *hamlib.Rig
	hub    *hub
	funcs  []FuncEntry
	levels []LevelEntry
	mu     sync.Mutex // serialises rig access

	pttOn bool // cached PTT state, used to decide which meters to poll
}

// pollQuick reads fast-changing state (freq, PTT, S-meter, TX meters)
// and broadcasts to all clients. Called at the fast interval (~1s).
func (s *server) pollQuick() {
	s.mu.Lock()
	defer s.mu.Unlock()

	var items []interface{}
	vfo := uint32(hamlib.VFOCurrent)

	// Frequency
	if freq, err := s.rig.GetFreq(vfo); err == nil {
		items = append(items, map[string]interface{}{
			"param": "frequency",
			"value": freq,
		})
	}

	// PTT
	if ptt, err := s.rig.GetPTT(vfo); err == nil {
		s.pttOn = ptt != hamlib.PTTOff
		items = append(items, map[string]interface{}{
			"param": "ptt",
			"value": ptt,
		})
	}

	// S-meter (always)
	if val, err := s.rig.GetLevelInt(vfo, hamlib.LevelStrength); err == nil {
		items = append(items, map[string]interface{}{
			"param": "level",
			"name":  "STRENGTH",
			"value": val,
		})
	}

	// TX meters: only poll when transmitting to reduce serial traffic
	if s.pttOn {
		if val, err := s.rig.GetLevelFloat(vfo, hamlib.LevelSWR); err == nil {
			items = append(items, map[string]interface{}{
				"param": "level",
				"name":  "SWR",
				"value": val,
			})
		}
		if val, err := s.rig.GetLevelFloat(vfo, hamlib.LevelALC); err == nil {
			items = append(items, map[string]interface{}{
				"param": "level",
				"name":  "ALC",
				"value": val,
			})
		}
		if val, err := s.rig.GetLevelFloat(vfo, hamlib.LevelRFPowerMeter); err == nil {
			items = append(items, map[string]interface{}{
				"param": "level",
				"name":  "RFPOWER_METER",
				"value": val,
			})
		}
		if val, err := s.rig.GetLevelFloat(vfo, hamlib.LevelCompMeter); err == nil {
			items = append(items, map[string]interface{}{
				"param": "level",
				"name":  "COMP_METER",
				"value": val,
			})
		}
	}

	if len(items) > 0 {
		s.hub.broadcast(outMsg{Type: "update", Data: items})
	}
}

// pollFull reads all rig state (mode, VFO, functions, controllable levels)
// and broadcasts to all clients. Called at the slow interval (~5s).
func (s *server) pollFull() {
	s.mu.Lock()
	defer s.mu.Unlock()

	var items []interface{}
	vfo := uint32(hamlib.VFOCurrent)

	// Frequency (include in full poll too so first connect gets everything)
	if freq, err := s.rig.GetFreq(vfo); err == nil {
		items = append(items, map[string]interface{}{
			"param": "frequency",
			"value": freq,
		})
	}

	// Mode
	if mode, _, err := s.rig.GetMode(vfo); err == nil {
		items = append(items, map[string]interface{}{
			"param": "mode",
			"mode":  hamlib.ModeName(mode),
		})
	}

	// VFO
	if v, err := s.rig.GetVFO(); err == nil {
		items = append(items, map[string]interface{}{
			"param": "vfo",
			"vfo":   hamlib.VFOName(v),
		})
	}

	// PTT
	if ptt, err := s.rig.GetPTT(vfo); err == nil {
		s.pttOn = ptt != hamlib.PTTOff
		items = append(items, map[string]interface{}{
			"param": "ptt",
			"value": ptt,
		})
	}

	// Functions
	for _, f := range s.funcs {
		if on, err := s.rig.GetFunc(vfo, f.Setting); err == nil {
			v := 0
			if on {
				v = 1
			}
			items = append(items, map[string]interface{}{
				"param": "function",
				"name":  f.Name,
				"value": v,
			})
		}
	}

	// Controllable levels (skip meters — they are polled in pollQuick)
	for _, l := range s.levels {
		if l.IsMeter {
			continue
		}
		if l.IsFloat {
			if val, err := s.rig.GetLevelFloat(vfo, l.Setting); err == nil {
				items = append(items, map[string]interface{}{
					"param": "level",
					"name":  l.Name,
					"value": val,
				})
			}
		} else {
			if val, err := s.rig.GetLevelInt(vfo, l.Setting); err == nil {
				items = append(items, map[string]interface{}{
					"param": "level",
					"name":  l.Name,
					"value": val,
				})
			}
		}
	}

	if len(items) > 0 {
		s.hub.broadcast(outMsg{Type: "update", Data: items})
	}
}

// handleCommand processes a single command from a client.
func (s *server) handleCommand(msg inMsg) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	vfo := uint32(hamlib.VFOCurrent)

	switch msg.Type {
	case "setFreq":
		return s.rig.SetFreq(vfo, msg.Value)

	case "setMode":
		mode := hamlib.ParseMode(strings.ToUpper(msg.Mode))
		if mode == hamlib.ModeNone {
			return fmt.Errorf("unknown mode: %s", msg.Mode)
		}
		pb := msg.Passband
		if pb < 0 {
			pb = hamlib.PassbandNormal
		}
		return s.rig.SetMode(vfo, mode, pb)

	case "setVFO":
		v := hamlib.ParseVFO(strings.ToUpper(msg.VFO))
		return s.rig.SetVFO(v)

	case "setPTT":
		ptt := hamlib.PTTOff
		if msg.Value != 0 {
			ptt = hamlib.PTTOn
		}
		return s.rig.SetPTT(vfo, ptt)

	case "setFunc":
		fn := hamlib.ParseFunc(strings.ToUpper(msg.Func))
		if fn == hamlib.FuncNone {
			return fmt.Errorf("unknown function: %s", msg.Func)
		}
		return s.rig.SetFunc(vfo, fn, msg.Value != 0)

	case "setLevel":
		lv := hamlib.ParseLevel(strings.ToUpper(msg.Level))
		if lv == hamlib.LevelNone {
			return fmt.Errorf("unknown level: %s", msg.Level)
		}
		if hamlib.LevelIsFloat(lv) {
			return s.rig.SetLevelFloat(vfo, lv, float32(msg.Value))
		}
		return s.rig.SetLevelInt(vfo, lv, int(msg.Value))

	default:
		return fmt.Errorf("unknown command: %s", msg.Type)
	}
}

// handleWS handles a WebSocket connection.
func (s *server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade: %v", err)
		return
	}
	c := &client{conn: conn}
	s.hub.add(c)
	defer func() {
		s.hub.remove(c)
		conn.Close()
	}()

	log.Printf("client connected: %s", r.RemoteAddr)

	// Send full state immediately on connect
	s.pollFull()

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				log.Printf("ws read: %v", err)
			}
			return
		}

		var msg inMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			c.send(outMsg{Type: "error", Msg: "invalid JSON"})
			continue
		}

		if err := s.handleCommand(msg); err != nil {
			c.send(outMsg{Type: "error", Msg: err.Error()})
		}
		// After a command, push quick state so the UI feels responsive
		s.pollQuick()
	}
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func main() {
	model := flag.Uint("model", uint(hamlib.ModelDummy), "Hamlib rig model ID")
	port := flag.String("port", "", "Serial port or network address")
	listen := flag.String("listen", ":8080", "HTTP listen address")
	quickMs := flag.Int("quick-poll", 1000, "Fast polling interval in ms (freq, PTT, S-meter)")
	slowMs := flag.Int("slow-poll", 5000, "Slow polling interval in ms (mode, VFO, funcs, levels)")
	debug := flag.Int("debug", hamlib.DebugNone, "Hamlib debug level (0-5)")
	staticDir := flag.String("static", "./web", "Path to static web files")
	flag.Parse()

	hamlib.SetDebugLevel(*debug)

	// Open rig
	var rig *hamlib.Rig
	var err error
	if *port != "" {
		rig, err = hamlib.OpenWithPort(uint32(*model), *port)
	} else {
		rig, err = hamlib.Open(uint32(*model))
	}
	if err != nil {
		log.Fatalf("Failed to open rig: %v", err)
	}
	defer rig.Close()

	log.Printf("Rig opened: model=%d info=%q", *model, rig.GetInfo())

	srv := &server{
		rig:    rig,
		hub:    newHub(),
		funcs:  defaultFuncs(),
		levels: defaultLevels(),
	}

	// Fast polling: freq, PTT, S-meter, TX meters
	go func() {
		ticker := time.NewTicker(time.Duration(*quickMs) * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			srv.pollQuick()
		}
	}()

	// Slow polling: mode, VFO, functions, controllable levels
	go func() {
		ticker := time.NewTicker(time.Duration(*slowMs) * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			srv.pollFull()
		}
	}()

	// HTTP routes
	http.HandleFunc("/rig", srv.handleWS)
	http.Handle("/", http.FileServer(http.Dir(*staticDir)))

	log.Printf("Listening on %s (quick %dms, slow %dms, static from %s)", *listen, *quickMs, *slowMs, *staticDir)
	log.Fatal(http.ListenAndServe(*listen, nil))
}
