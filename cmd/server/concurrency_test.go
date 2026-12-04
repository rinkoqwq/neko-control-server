package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"go-rig-control/pkg/eventbus"
	"go-rig-control/pkg/hamlib"
	"go-rig-control/pkg/rigprofile"
)

func TestRigServiceConcurrencyAndReconnectSafety(t *testing.T) {
	bus := eventbus.New()
	rigSvc := NewRigService(bus, nil)
	defer rigSvc.Close()

	rigSvc.LoadFallback(hamlib.ModelDummy, "", 0, 0)

	pollSvc := NewPollService(bus, rigSvc)
	pollSvc.Start(20, 40)
	defer pollSvc.Stop()

	rigctldSvc := NewRigctldService(bus, rigSvc)

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Concurrent WS-like commands
	wg.Add(1)
	go func() {
		defer wg.Done()
		freq := 14200000.0
		for {
			select {
			case <-stop:
				return
			default:
				freq += 1000
				_ = rigSvc.HandleCommand(inMsg{Type: "setFreq", Value: freq})
			}
		}
	}()

	// Concurrent rigctld reads/writes
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = rigctldSvc.dispatch("f")
				_, _ = rigctldSvc.dispatch("F 14074000")
				_, _ = rigctldSvc.dispatch("\\dump_state")
			}
		}
	}()

	// Concurrent /api/rig/send-command calls (previously vulnerable to UAF during reconnect)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				req := httptest.NewRequest(http.MethodPost, "/api/rig/send-command", bytes.NewBufferString(`{"command":"FA;"}`))
				w := httptest.NewRecorder()
				rigSvc.HandleSendCommand(w, req)
			}
		}
	}()

	// Concurrent disconnect / reconnect via ApplyFullProfile
	wg.Add(1)
	go func() {
		defer wg.Done()
		dummyProfile := &rigprofile.Profile{
			ID:   1,
			Name: "dummy",
			Data: rigprofile.ProfileData{RigModel: hamlib.ModelDummy},
		}
		for i := 0; i < 6; i++ {
			rigSvc.ApplyFullProfile(nil)
			time.Sleep(10 * time.Millisecond)
			rigSvc.ApplyFullProfile(dummyProfile)
			time.Sleep(10 * time.Millisecond)
		}
	}()

	time.Sleep(250 * time.Millisecond)
	close(stop)
	wg.Wait()
}

func TestFrequencyBurstNoBounceAndAckOrdering(t *testing.T) {
	bus := eventbus.New()
	rigSvc := NewRigService(bus, nil)
	defer rigSvc.Close()

	rigSvc.LoadFallback(hamlib.ModelDummy, "", 0, 0)
	if err := rigSvc.HandleCommand(inMsg{Type: "setFreq", Value: 14200000}); err != nil {
		t.Fatalf("initial setFreq failed: %v", err)
	}

	pollSvc := NewPollService(bus, rigSvc)
	// Aggressive polling to maximize chance of stale snapshots if anti-bounce were broken.
	pollSvc.Start(25, 50)
	defer pollSvc.Stop()

	hubSvc := NewHubService(bus, rigSvc, pollSvc)
	defer hubSvc.Stop()

	srv := httptest.NewServer(http.HandlerFunc(hubSvc.HandleWS))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.Close()

	// Rapidly step frequency 20 times (+1 kHz each) from 14.200 MHz to 14.220 MHz.
	const steps = 20
	const finalFreq = 14200000.0 + steps*1000.0
	for seq := 1; seq <= steps; seq++ {
		msg := inMsg{
			Type:  "setFreq",
			Value: 14200000.0 + float64(seq)*1000.0,
			Seq:   uint64(seq),
		}
		if err := conn.WriteJSON(msg); err != nil {
			t.Fatalf("write seq %d: %v", seq, err)
		}
	}

	// Read messages until we see ack for seq=20, then verify subsequent frequency update equals finalFreq.
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	ackedFinal := false
	gotPostAckFreq := false

	for !gotPostAckFreq {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ws (ackedFinal=%v): %v", ackedFinal, err)
		}
		var msg map[string]interface{}
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}

		switch msg["type"] {
		case "ack":
			if msg["cmd"] == "setFreq" {
				seq := uint64(msg["seq"].(float64))
				if seq >= steps {
					ackedFinal = true
				}
			}
		case "update":
			if !ackedFinal {
				continue
			}
			items, _ := msg["data"].([]interface{})
			for _, rawItem := range items {
				item, _ := rawItem.(map[string]interface{})
				if item["param"] == "frequency" {
					got := item["value"].(float64)
					if got != finalFreq {
						t.Fatalf("frequency bounced after final ack: got %.0f, want %.0f", got, finalFreq)
					}
					gotPostAckFreq = true
				}
			}
		}
	}

	// Confirm the rig itself is tuned to finalFreq.
	var actualFreq float64
	if err := rigSvc.WithRig(func(rig *hamlib.Rig, vfo uint32) error {
		var err error
		actualFreq, err = rig.GetFreq(vfo)
		return err
	}); err != nil {
		t.Fatalf("GetFreq: %v", err)
	}
	if actualFreq != finalFreq {
		t.Fatalf("rig actual freq = %.0f, want %.0f", actualFreq, finalFreq)
	}
}
