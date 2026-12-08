package main

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"go-rig-control/pkg/eventbus"
)

const commandQuickPollDelay = 200 * time.Millisecond

type ackTarget struct {
	client *client
	seq    uint64
}

type queuedCmd struct {
	client    *client
	msg       inMsg
	extraAcks []ackTarget
}

// HubService owns the WebSocket hub and handles client connections.
// It subscribes to events for broadcasting and routes commands to RigService
// through a non-blocking coalescing command worker.
type HubService struct {
	rig  *RigService
	poll *PollService
	hub  *hub

	cmdMu     sync.Mutex
	cmdQueue  []queuedCmd
	cmdNotify chan struct{}
	stopCh    chan struct{}
	stopOnce  sync.Once
}

// NewHubService creates the hub service, subscribes to events, and starts the command worker.
func NewHubService(bus *eventbus.Bus, rig *RigService, poll *PollService) *HubService {
	hs := &HubService{
		rig:       rig,
		poll:      poll,
		hub:       newHub(),
		cmdNotify: make(chan struct{}, 1),
		stopCh:    make(chan struct{}),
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
			"type":              "caps",
			"allFuncs":          e.AllFuncs,
			"allLevels":         e.AllLevels,
			"funcs":             e.Funcs,
			"levels":            e.Levels,
			"activeProfile":     e.ActiveProfile,
			"spectrumAvailable": e.SpectrumAvailable,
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

	go hs.commandLoop()

	return hs
}

// Stop shuts down the command worker and closes all active WS clients.
func (hs *HubService) Stop() {
	hs.stopOnce.Do(func() {
		close(hs.stopCh)
		hs.hub.closeAll()
	})
}

// enqueueCommand pushes a client command onto the worker queue without blocking the WS reader.
// Consecutive/queued setFreq commands are coalesced so rapid tuning only sends the latest target.
func (hs *HubService) enqueueCommand(c *client, msg inMsg) {
	select {
	case <-hs.stopCh:
		return
	default:
	}

	hs.cmdMu.Lock()
	if msg.Type == "setFreq" {
		coalesced := false
		for i := range hs.cmdQueue {
			if hs.cmdQueue[i].msg.Type == "setFreq" {
				prev := hs.cmdQueue[i]
				extra := prev.extraAcks
				if prev.msg.Seq > 0 && prev.client != c {
					extra = append(extra, ackTarget{client: prev.client, seq: prev.msg.Seq})
				}
				// Move updated setFreq to the tail so ordering against intervening commands is preserved.
				hs.cmdQueue = append(hs.cmdQueue[:i], hs.cmdQueue[i+1:]...)
				hs.cmdQueue = append(hs.cmdQueue, queuedCmd{
					client:    c,
					msg:       msg,
					extraAcks: extra,
				})
				coalesced = true
				break
			}
		}
		if !coalesced {
			hs.rig.BeginCommand()
			hs.cmdQueue = append(hs.cmdQueue, queuedCmd{client: c, msg: msg})
		}
	} else {
		hs.rig.BeginCommand()
		hs.cmdQueue = append(hs.cmdQueue, queuedCmd{client: c, msg: msg})
	}
	hs.cmdMu.Unlock()

	// Bump writeSeq immediately on enqueue so any in-flight poll drops its stale snapshot.
	hs.rig.BumpWriteSeq()

	select {
	case hs.cmdNotify <- struct{}{}:
	default:
	}
}

func (hs *HubService) popCommand() (queuedCmd, bool) {
	hs.cmdMu.Lock()
	defer hs.cmdMu.Unlock()
	if len(hs.cmdQueue) == 0 {
		return queuedCmd{}, false
	}
	cmd := hs.cmdQueue[0]
	hs.cmdQueue = hs.cmdQueue[1:]
	return cmd, true
}

func (hs *HubService) hasQueuedCommands() bool {
	hs.cmdMu.Lock()
	defer hs.cmdMu.Unlock()
	return len(hs.cmdQueue) > 0
}

func (hs *HubService) commandLoop() {
	for {
		select {
		case <-hs.stopCh:
			// Release any remaining pending command markers on shutdown.
			hs.cmdMu.Lock()
			rem := len(hs.cmdQueue)
			hs.cmdQueue = nil
			hs.cmdMu.Unlock()
			for i := 0; i < rem; i++ {
				hs.rig.EndCommand()
			}
			return
		case <-hs.cmdNotify:
			for {
				cmd, ok := hs.popCommand()
				if !ok {
					break
				}

				err := hs.rig.HandleCommand(cmd.msg)
				hs.rig.EndCommand()

				if err != nil {
					cmd.client.send(outMsg{Type: "error", Msg: err.Error()})
				}

				// Send ack so clients know this command (and any coalesced predecessors) finished.
				if cmd.msg.Seq > 0 {
					cmd.client.send(outMsg{
						Type:  "ack",
						Cmd:   cmd.msg.Type,
						Seq:   cmd.msg.Seq,
						Value: cmd.msg.Value,
					})
				}
				for _, target := range cmd.extraAcks {
					target.client.send(outMsg{
						Type:  "ack",
						Cmd:   cmd.msg.Type,
						Seq:   target.seq,
						Value: cmd.msg.Value,
					})
				}

				// Schedule a debounced quick poll once the burst drains.
				if cmd.msg.Type == "setMode" && err == nil {
					go hs.poll.PollMode()
				}
				if !hs.hasQueuedCommands() {
					hs.poll.ScheduleQuickPoll(commandQuickPollDelay)
				}
			}
		}
	}
}

// HandleWS handles a WebSocket connection upgrade and read loop.
func (hs *HubService) HandleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade: %v", err)
		return
	}
	c := newClient(conn)
	hs.hub.add(c)
	defer func() {
		hs.hub.remove(c)
		c.close()
	}()

	log.Printf("client connected: %s", r.RemoteAddr)

	// Send capabilities immediately and trigger an async full poll for initial state.
	hs.sendCaps(c)
	go hs.poll.PollFull()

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

		hs.enqueueCommand(c, msg)
	}
}

// sendCaps sends the current rig capabilities to a single client.
func (hs *HubService) sendCaps(c *client) {
	c.send(hs.rig.CapsSnapshot())
}
