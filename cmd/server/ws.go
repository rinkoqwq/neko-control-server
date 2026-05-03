package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/gorilla/websocket"

	"go-rig-control/pkg/hamlib"
)

// handleCommand processes a single command from a client.
func (s *server) handleCommand(msg inMsg) error {
	s.rigMu.RLock()
	defer s.rigMu.RUnlock()
	if s.rig == nil {
		return fmt.Errorf("rig not connected")
	}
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
			pb = hamlib.PassbandNoChange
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

// sendCaps sends the current rig capabilities to a single client.
func (s *server) sendCaps(c *client) {
	s.rigMu.RLock()
	allFuncs := s.allFuncCaps
	allLevels := s.allLevelCaps
	funcs := s.funcs
	levels := s.levels
	activeProfile := s.activeProfileID
	s.rigMu.RUnlock()
	if allFuncs == nil {
		allFuncs = []FuncEntry{}
	}
	if allLevels == nil {
		allLevels = []LevelEntry{}
	}
	if funcs == nil {
		funcs = []FuncEntry{}
	}
	if levels == nil {
		levels = []LevelEntry{}
	}
	c.send(map[string]interface{}{
		"type":          "caps",
		"allFuncs":      allFuncs,
		"allLevels":     allLevels,
		"funcs":         funcs,
		"levels":        levels,
		"activeProfile": activeProfile,
	})
}

// broadcastCaps sends the current rig capabilities to all connected clients.
func (s *server) broadcastCaps() {
	s.rigMu.RLock()
	allFuncs := s.allFuncCaps
	allLevels := s.allLevelCaps
	funcs := s.funcs
	levels := s.levels
	activeProfile := s.activeProfileID
	s.rigMu.RUnlock()
	if allFuncs == nil {
		allFuncs = []FuncEntry{}
	}
	if allLevels == nil {
		allLevels = []LevelEntry{}
	}
	if funcs == nil {
		funcs = []FuncEntry{}
	}
	if levels == nil {
		levels = []LevelEntry{}
	}
	s.hub.broadcast(map[string]interface{}{
		"type":          "caps",
		"allFuncs":      allFuncs,
		"allLevels":     allLevels,
		"funcs":         funcs,
		"levels":        levels,
		"activeProfile": activeProfile,
	})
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

	// Send capabilities and full state on connect
	s.sendCaps(c)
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
