// WebSocket-based rig control server.
//
// Periodically polls the rig state via Cgo/Hamlib and pushes updates
// to all connected WebSocket clients. Accepts control commands from clients.
//
// Usage:
//
//	go run ./cmd/server
//	go run ./cmd/server -listen :8080
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pion/webrtc/v4"

	"go-rig-control/pkg/audio"
	"go-rig-control/pkg/eqstore"
	"go-rig-control/pkg/hamlib"
	"go-rig-control/pkg/rigprofile"
	"go-rig-control/pkg/settingstore"
)

func main() {
	listen := flag.String("listen", ":8080", "HTTP listen address")
	quickMs := flag.Int("quick-poll", 1000, "Fast polling interval in ms (freq, PTT, S-meter)")
	slowMs := flag.Int("slow-poll", 5000, "Slow polling interval in ms (mode, VFO, funcs, levels)")
	debug := flag.Int("debug", hamlib.DebugNone, "Hamlib debug level (0-5)")
	staticDir := flag.String("static", "../client/dist/neko-control/browser", "Path to static web files")
	listDevices := flag.Bool("list-devices", false, "List available audio devices and exit")
	stunURL := flag.String("stun", "stun:stun.cloudflare.com:3478", "STUN server URL")
	turnURL := flag.String("turn-url", "", "TURN server URL (e.g. turn:example.com:3478)")
	turnUser := flag.String("turn-user", "", "TURN server username")
	turnPass := flag.String("turn-pass", "", "TURN server password")
	dbPath := flag.String("db", "neko.db", "Path to SQLite database")
	rigctldAddr := flag.String("rigctld", ":4532", "rigctld TCP listen address (empty to disable)")

	// Fallback flags: used when no active profile exists
	model := flag.Uint("model", 0, "Hamlib rig model ID (fallback when no profile)")
	port := flag.String("port", "", "Serial port (fallback when no profile)")
	captureIdx := flag.Int("capture", -1, "Capture device index (fallback when no profile)")
	playbackIdx := flag.Int("playback", -1, "Playback device index (fallback when no profile)")

	flag.Parse()

	// List audio devices mode
	if *listDevices {
		if err := audio.ListDevices(); err != nil {
			log.Fatal(err)
		}
		os.Exit(0)
	}

	hamlib.SetDebugLevel(*debug)

	// Build ICE servers
	var iceServers []webrtc.ICEServer
	if *stunURL != "" {
		iceServers = append(iceServers, webrtc.ICEServer{
			URLs: []string{*stunURL},
		})
	}
	if *turnURL != "" {
		iceServers = append(iceServers, webrtc.ICEServer{
			URLs:           []string{*turnURL},
			Username:       *turnUser,
			Credential:     *turnPass,
			CredentialType: webrtc.ICECredentialTypePassword,
		})
	}
	for _, s := range iceServers {
		log.Printf("ICE server: %v", s.URLs)
	}

	// Open rig profile store
	rigProfileStore, err := rigprofile.Open(*dbPath)
	if err != nil {
		log.Fatalf("Failed to open rig profile database: %v", err)
	}
	defer rigProfileStore.Close()

	srv := &server{
		hub:             newHub(),
		rigProfileStore: rigProfileStore,
		captureIdx:      -1,
		playbackIdx:     -1,
		sampleRate:      48000,
		iceServers:      iceServers,
		cloudlog:        newCloudlogSync(),
	}

	// Load active profile and connect rig (if any)
	if activeProfile, err := rigProfileStore.GetActive(); err == nil && activeProfile != nil {
		log.Printf("[Profile] Loading active profile: id=%d name=%q model=%d port=%q baud=%d stop=%d",
			activeProfile.ID, activeProfile.Name, activeProfile.Data.RigModel, activeProfile.Data.SerialPort,
			activeProfile.Data.BaudRate, activeProfile.Data.StopBits)
		srv.captureIdx = activeProfile.Data.CaptureDevice
		srv.playbackIdx = activeProfile.Data.PlaybackDevice
		if activeProfile.Data.SampleRate > 0 {
			srv.sampleRate = uint32(activeProfile.Data.SampleRate)
		}

		srv.currentModel = uint32(activeProfile.Data.RigModel)
		srv.currentPort = activeProfile.Data.SerialPort
		srv.currentBaudRate = activeProfile.Data.BaudRate
		srv.currentStopBits = activeProfile.Data.StopBits

		var rig *hamlib.Rig
		if activeProfile.Data.SerialPort != "" {
			rig, err = hamlib.OpenWithPort(uint32(activeProfile.Data.RigModel), activeProfile.Data.SerialPort, activeProfile.Data.BaudRate, activeProfile.Data.StopBits)
		} else {
			rig, err = hamlib.Open(uint32(activeProfile.Data.RigModel))
		}
		if err != nil {
			log.Printf("WARNING: Failed to open rig: %v — starting without rig", err)
		} else {
			srv.rig = rig
			defer rig.Close()
			log.Printf("Rig opened: model=%d port=%q info=%q", activeProfile.Data.RigModel, activeProfile.Data.SerialPort, rig.GetInfo())
		}
		srv.allFuncCaps, srv.allLevelCaps = capsFromRig(srv.rig)
		srv.applyProfile(activeProfile)
		srv.cloudlog.setRadioName(rigModelName(uint32(activeProfile.Data.RigModel)))
	} else if *model > 0 {
		// CLI fallback: no active profile but -model was specified
		log.Printf("[CLI] Using fallback flags: model=%d port=%q capture=%d playback=%d", *model, *port, *captureIdx, *playbackIdx)
		srv.captureIdx = *captureIdx
		srv.playbackIdx = *playbackIdx
		srv.currentModel = uint32(*model)
		srv.currentPort = *port

		var rig *hamlib.Rig
		if *port != "" {
			rig, err = hamlib.OpenWithPort(uint32(*model), *port, 0, 0)
		} else {
			rig, err = hamlib.Open(uint32(*model))
		}
		if err != nil {
			log.Printf("WARNING: Failed to open rig: %v — starting without rig", err)
		} else {
			srv.rig = rig
			defer rig.Close()
			log.Printf("Rig opened: model=%d port=%q info=%q", *model, *port, rig.GetInfo())
		}
		srv.allFuncCaps, srv.allLevelCaps = capsFromRig(srv.rig)
		srv.applyProfile(nil)
		srv.cloudlog.setRadioName(rigModelName(uint32(*model)))
	} else {
		log.Println("[Profile] No active profile — starting disconnected")
	}
	log.Printf("Audio config: capture=%d, playback=%d, sampleRate=%d", srv.captureIdx, srv.playbackIdx, srv.sampleRate)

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

	// HTTP routes — rig control
	http.HandleFunc("/rig", srv.handleWS)

	// HTTP routes — audio passthrough
	http.HandleFunc("/audio/config", srv.handleAudioConfig)
	http.HandleFunc("/audio/offer", srv.handleAudioOffer)
	http.HandleFunc("/audio/disconnect", srv.handleAudioDisconnect)
	http.HandleFunc("/audio/ws", srv.handleAudioWS)
	http.HandleFunc("/audio/stats", srv.handleAudioStats)

	// HTTP routes — mic EQ profiles
	eqStore, err := eqstore.Open(*dbPath)
	if err != nil {
		log.Fatalf("Failed to open EQ database: %v", err)
	}
	defer eqStore.Close()
	eqStore.RegisterRoutes(http.DefaultServeMux)

	// HTTP routes — app settings
	appSettings, err := settingstore.Open(*dbPath)
	if err != nil {
		log.Fatalf("Failed to open settings database: %v", err)
	}
	defer appSettings.Close()
	appSettings.RegisterRoutes(http.DefaultServeMux, func(s settingstore.Settings) {
		srv.cloudlog.updateSettings(s)
	})

	// HTTP routes — rig profiles
	rigProfileStore.RegisterRoutes(http.DefaultServeMux, func(p *rigprofile.Profile) {
		srv.applyFullProfile(p)
	})

	// HTTP routes — device enumeration
	http.HandleFunc("/api/devices/rigs", srv.handleDevicesRigs)
	http.HandleFunc("/api/devices/audio", srv.handleDevicesAudio)
	http.HandleFunc("/api/devices/serial", srv.handleDevicesSerial)

	// HTTP routes — raw command
	http.HandleFunc("/api/rig/send-command", srv.handleSendCommand)

	// HTTP routes — Cloudlog sync
	srv.cloudlog.updateSettings(appSettings.Get())
	http.HandleFunc("/api/cloudlog/test", srv.handleCloudlogTest)
	http.HandleFunc("/api/cloudlog/stations", srv.handleCloudlogStations)

	log.Printf("Database: %s", *dbPath)

	// rigctld-compatible TCP server
	if *rigctldAddr != "" {
		go srv.startRigctld(*rigctldAddr)
	}

	// Static files
	http.Handle("/", http.FileServer(http.Dir(*staticDir)))

	// Graceful shutdown
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Println("Shutting down...")
		srv.audioMu.Lock()
		srv.stopAllAudioSessions()
		srv.audioMu.Unlock()
		os.Exit(0)
	}()

	log.Printf("Listening on %s (quick %dms, slow %dms, static from %s)", *listen, *quickMs, *slowMs, *staticDir)
	log.Fatal(http.ListenAndServe(*listen, nil))
}
