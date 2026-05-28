package main

import (
	"encoding/json"
	"log"
	"net/http"

	"github.com/gorilla/websocket"

	"go-rig-control/pkg/eventbus"
)

// HubService owns the WebSocket hub and handles client connections.
// It subscribes to events for broadcasting and routes commands to RigService.
type HubService struct {
	rig  *RigService
	poll *PollService
	hub  *hub
}

// NewHubService creates the hub service and subscribes to events.
func NewHubService(bus *eventbus.Bus, rig *RigService, poll *PollService) *HubService {
	hs := &HubService{
		rig:  rig,
		poll: poll,
		hub:  newHub(),
	}

	// Subscribe: broadcast rig state updates to all WS clients
	eventbus.Subscribe(bus, func(e eventbus.RigStateUpdated) {
		if len(e.Items) > 0 {
			hs.hub.broadcast(outMsg{Type: "update", Data: e.Items})
		}
	})

	// Subscribe: broadcast caps changes to all WS clients
	eventbus.Subscribe(bus, func(e eventbus.CapsChanged) {
		hs.hub.broadcast(map[string]interface{}{
			"type":          "caps",
			"allFuncs":      e.AllFuncs,
			"allLevels":     e.AllLevels,
			"funcs":         e.Funcs,
			"levels":        e.Levels,
			"activeProfile": e.ActiveProfile,
		})
	})

	// Subscribe: broadcast recording playback state changes to all WS clients
	eventbus.Subscribe(bus, func(e eventbus.PlaybackStateChanged) {
		hs.hub.broadcast(map[string]interface{}{
			"type":  "playback",
			"state": e.State,
			"id":    e.ID,
			"name":  e.Name,
		})
	})

	return hs
}

// HandleWS handles a WebSocket connection upgrade and read loop.
func (hs *HubService) HandleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade: %v", err)
		return
	}
	c := &client{conn: conn}
	hs.hub.add(c)
	defer func() {
		hs.hub.remove(c)
		conn.Close()
	}()

	log.Printf("client connected: %s", r.RemoteAddr)

	// Send capabilities and full state on connect
	hs.sendCaps(c)
	hs.poll.PollFull()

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

		if err := hs.rig.HandleCommand(msg); err != nil {
			c.send(outMsg{Type: "error", Msg: err.Error()})
		}
		// After a command, push quick state so the UI feels responsive
		hs.poll.PollQuick()
	}
}

// sendCaps sends the current rig capabilities to a single client.
func (hs *HubService) sendCaps(c *client) {
	c.send(hs.rig.CapsSnapshot())
}
