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
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"go-rig-control/pkg/audio"
	"go-rig-control/pkg/eqstore"
	"go-rig-control/pkg/eventbus"
	"go-rig-control/pkg/hamlib"
	"go-rig-control/pkg/recording"
	"go-rig-control/pkg/rigprofile"
	"go-rig-control/pkg/settingstore"
	"go-rig-control/pkg/tlscert"
)

func main() {
	listen := flag.String("listen", ":8080", "HTTP listen address")
	quickMs := flag.Int("quick-poll", 1000, "Fast polling interval in ms (freq, PTT, S-meter)")
	slowMs := flag.Int("slow-poll", 5000, "Slow polling interval in ms (mode, VFO, funcs, levels)")
	debug := flag.Int("debug", hamlib.DebugNone, "Hamlib debug level (0-5)")
	staticDir := flag.String("static", "./frontend", "Path to static web files")
	listDevices := flag.Bool("list-devices", false, "List available audio devices and exit")
	stunURL := flag.String("stun", "stun:stun.cloudflare.com:3478", "STUN server URL")
	turnURL := flag.String("turn-url", "", "TURN server URL (e.g. turn:example.com:3478)")
	turnUser := flag.String("turn-user", "", "TURN server username")
	turnPass := flag.String("turn-pass", "", "TURN server password")
	dbPath := flag.String("db", "neko.db", "Path to SQLite database")
	rigctldAddr := flag.String("rigctld", ":4532", "rigctld TCP listen address (empty to disable)")
	recordingDir := flag.String("recording-dir", "./data/recordings", "Path to recording storage")
	tlsListen := flag.String("tls-listen", ":8443", "HTTPS listen address (empty to disable)")
	tlsDir := flag.String("tls-dir", "./data/tls", "Directory for the TLS certificate and key")

	// Fallback flags: used when no active profile exists
	model := flag.Uint("model", 0, "Hamlib rig model ID (fallback when no profile)")
	port := flag.String("port", "", "Serial port (fallback when no profile)")
	captureIdx := flag.Int("capture", -1, "Capture device index (fallback when no profile)")
	playbackIdx := flag.Int("playback", -1, "Playback device index (fallback when no profile)")

	flag.Parse()

	explicitFlags := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) {
		explicitFlags[f.Name] = true
	})

	// List audio devices mode
	if *listDevices {
		if err := audio.ListDevices(); err != nil {
			log.Fatal(err)
		}
		os.Exit(0)
	}

	hamlib.SetDebugLevel(*debug)

	// -----------------------------------------------------------------------
	// Storage layer
	// -----------------------------------------------------------------------

	db, err := sql.Open("sqlite", *dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		log.Fatalf("Failed to open database: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	rigProfileStore, err := rigprofile.Open(db)
	if err != nil {
		log.Fatalf("Failed to init rig profile store: %v", err)
	}

	eqStore, err := eqstore.Open(db)
	if err != nil {
		log.Fatalf("Failed to init EQ store: %v", err)
	}

	appSettings, err := settingstore.Open(db)
	if err != nil {
		log.Fatalf("Failed to init settings store: %v", err)
	}

	recordingStore, err := recording.Open(db, *recordingDir)
	if err != nil {
		log.Fatalf("Failed to init recording store: %v", err)
	}

	// Merge persisted AppSettings with any explicitly passed CLI flags.
	effectiveSettings := appSettings.Get()
	if explicitFlags["quick-poll"] {
		effectiveSettings.QuickPollMs = *quickMs
	}
	if explicitFlags["slow-poll"] {
		effectiveSettings.SlowPollMs = *slowMs
	}
	if explicitFlags["stun"] {
		effectiveSettings.StunURL = *stunURL
	}
	if explicitFlags["turn-url"] {
		effectiveSettings.TurnURL = *turnURL
	}
	if explicitFlags["turn-user"] {
		effectiveSettings.TurnUser = *turnUser
	}
	if explicitFlags["turn-pass"] {
		effectiveSettings.TurnPass = *turnPass
	}
	if explicitFlags["rigctld"] {
		effectiveSettings.RigctldEnabled = *rigctldAddr != ""
		effectiveSettings.RigctldAddr = *rigctldAddr
	}
	effectiveSettings = effectiveSettings.Normalize()

	iceServers := buildICEServers(
		effectiveSettings.StunURL,
		effectiveSettings.TurnURL,
		effectiveSettings.TurnUser,
		effectiveSettings.TurnPass,
	)
	for _, s := range iceServers {
		log.Printf("ICE server: %v", s.URLs)
	}

	// -----------------------------------------------------------------------
	// Event bus — the backbone connecting all services
	// -----------------------------------------------------------------------

	bus := eventbus.New()

	// -----------------------------------------------------------------------
	// Services
	// -----------------------------------------------------------------------

	rigSvc := NewRigService(bus, rigProfileStore)
	defer rigSvc.Close()

	pollSvc := NewPollService(bus, rigSvc)
	hubSvc := NewHubService(bus, rigSvc, pollSvc)

	audioSvc := NewAudioService(bus, rigSvc, iceServers)
	spectrumSvc := NewSpectrumService(bus, rigSvc)
	cloudlogSvc := NewCloudlogService(bus)
	rigctldSvc := NewRigctldService(bus, rigSvc)
	recordingPlayer := recording.NewPlayer(bus)

	// -----------------------------------------------------------------------
	// Load initial state
	// -----------------------------------------------------------------------

	// Initialize cloudlog with effective settings
	cloudlogSvc.UpdateSettings(effectiveSettings)

	if activeProfile, err := rigProfileStore.GetActive(); err == nil && activeProfile != nil {
		rigSvc.LoadProfile(activeProfile)
		sampleRate := uint32(activeProfile.Data.SampleRate)
		if sampleRate == 0 {
			sampleRate = 48000
		}
		audioSvc.SetInitialConfig(
			resolveAudioSource(activeProfile),
			activeProfile.Data.CaptureDevice,
			activeProfile.Data.PlaybackDevice,
			sampleRate,
		)
		spectrumSvc.SetInitialProfile(activeProfile)
		cloudlogSvc.setRadioName(rigModelName(uint32(activeProfile.Data.RigModel)))
	} else if *model > 0 {
		rigSvc.LoadFallback(uint32(*model), *port, 0, 0)
		fallbackAudioSource := "local"
		if rigModelSupportsStream(uint32(*model)) {
			fallbackAudioSource = "rig"
		}
		audioSvc.SetInitialConfig(fallbackAudioSource, *captureIdx, *playbackIdx, 48000)
		spectrumSvc.SetInitialProfile(nil)
		cloudlogSvc.setRadioName(rigModelName(uint32(*model)))
	} else {
		log.Println("[Profile] No active profile — starting disconnected")
	}

	log.Printf("Database: %s", *dbPath)

	// -----------------------------------------------------------------------
	// Start pollers
	// -----------------------------------------------------------------------

	pollSvc.Start(effectiveSettings.QuickPollMs, effectiveSettings.SlowPollMs)

	// -----------------------------------------------------------------------
	// HTTP routes — rig control & spectrum (WebSocket)
	// -----------------------------------------------------------------------

	http.HandleFunc("/rig", hubSvc.HandleWS)
	http.HandleFunc("/spectrum", spectrumSvc.HandleWS)
	http.HandleFunc("/api/spectrum/status", spectrumSvc.HandleStatus)

	// -----------------------------------------------------------------------
	// HTTP routes — audio
	// -----------------------------------------------------------------------

	http.HandleFunc("/audio/config", audioSvc.HandleConfig)
	http.HandleFunc("/audio/offer", audioSvc.HandleOffer)
	http.HandleFunc("/audio/disconnect", audioSvc.HandleDisconnect)
	http.HandleFunc("/audio/ws", audioSvc.HandleWS)
	http.HandleFunc("/audio/stats", audioSvc.HandleStats)

	// -----------------------------------------------------------------------
	// HTTP routes — EQ profiles (self-contained)
	// -----------------------------------------------------------------------

	eqStore.RegisterRoutes(http.DefaultServeMux)

	// -----------------------------------------------------------------------
	// HTTP routes — app settings (callback publishes event)
	// -----------------------------------------------------------------------

	appSettings.RegisterRoutes(http.DefaultServeMux, func(s settingstore.Settings) {
		eventbus.Publish(bus, eventbus.SettingsChanged{Settings: s})
	})

	// -----------------------------------------------------------------------
	// HTTP routes — rig profiles (callback applies profile via RigService)
	// -----------------------------------------------------------------------

	rigProfileStore.RegisterRoutes(http.DefaultServeMux, func(p *rigprofile.Profile) {
		rigSvc.ApplyFullProfile(p)
	})

	// -----------------------------------------------------------------------
	// HTTP routes — recordings (callback triggers playback via RigService)
	// -----------------------------------------------------------------------

	recordingStore.RegisterRoutes(http.DefaultServeMux,
		func(id int64) error {
			info, err := recordingStore.Get(id)
			if err != nil {
				return err
			}
			wavPath := recordingStore.FilePath(id)

			pttDelay := 200
			if p, _ := rigProfileStore.GetActive(); p != nil && p.Data.PlayPTTDelayMs > 0 {
				pttDelay = p.Data.PlayPTTDelayMs
			}

			setPTT := func(on bool) error {
				return rigSvc.WithRigWrite(func(rig *hamlib.Rig, vfo uint32) error {
					ptt := hamlib.PTTOff
					if on {
						ptt = hamlib.PTTOn
					}
					return rig.SetPTT(vfo, ptt)
				})
			}

			return recordingPlayer.PlayWithSink(wavPath, info.Name, info.ID, pttDelay, setPTT, audioSvc.OpenRecordingSink)
		},
		func() error {
			recordingPlayer.Stop()
			return nil
		},
	)

	// -----------------------------------------------------------------------
	// HTTP routes — device enumeration (stateless)
	// -----------------------------------------------------------------------

	http.HandleFunc("/api/devices/rigs", handleDevicesRigs)
	http.HandleFunc("/api/devices/audio", handleDevicesAudio)
	http.HandleFunc("/api/devices/serial", handleDevicesSerial)

	// -----------------------------------------------------------------------
	// HTTP routes — raw command + cloudlog
	// -----------------------------------------------------------------------

	http.HandleFunc("/api/rig/send-command", rigSvc.HandleSendCommand)
	http.HandleFunc("/api/cloudlog/test", cloudlogSvc.HandleTest)
	http.HandleFunc("/api/cloudlog/stations", cloudlogSvc.HandleStations)

	// -----------------------------------------------------------------------
	// rigctld-compatible TCP server
	// -----------------------------------------------------------------------

	rigctldSvc.ApplySettings(effectiveSettings.RigctldEnabled, effectiveSettings.RigctldAddr)

	// -----------------------------------------------------------------------
	// Static files
	// -----------------------------------------------------------------------

	http.Handle("/", http.FileServer(http.Dir(*staticDir)))

	// -----------------------------------------------------------------------
	// HTTPS (optional; self-signed certificate is created when none is saved)
	// -----------------------------------------------------------------------

	var tlsSrv *http.Server
	if *tlsListen != "" {
		tlsMgr, err := tlscert.Open(*tlsDir)
		if err != nil {
			log.Fatalf("TLS setup failed: %v", err)
		}
		tlsMgr.SetListen(*listen, *tlsListen)
		tlsMgr.Register(http.DefaultServeMux)
		st := tlsMgr.Status()
		log.Printf("This computer: %s", st.LocalURL)
		for _, u := range st.LANURLs {
			log.Printf("Other devices: %s", u)
		}
		tlsSrv = &http.Server{
			Addr:    *tlsListen,
			Handler: http.DefaultServeMux,
			TLSConfig: &tls.Config{
				MinVersion:     tls.VersionTLS12,
				GetCertificate: tlsMgr.GetCertificate,
			},
		}
	} else {
		tlscert.RegisterDisabled(http.DefaultServeMux, *listen)
		log.Printf("HTTPS disabled")
	}

	// -----------------------------------------------------------------------
	// Graceful shutdown
	// -----------------------------------------------------------------------

	srv := &http.Server{
		Addr:    *listen,
		Handler: http.DefaultServeMux,
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSig()

	go func() {
		<-sigCtx.Done()
		log.Println("Shutting down...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if tlsSrv != nil {
			if err := tlsSrv.Shutdown(shutdownCtx); err != nil {
				log.Printf("HTTPS server shutdown error: %v", err)
			}
		}
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP server shutdown error: %v", err)
		}
	}()

	if tlsSrv != nil {
		go func() {
			if err := tlsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("HTTPS server error: %v", err)
			}
		}()
	}

	log.Printf("Listening on %s (quick %dms, slow %dms, static from %s)", *listen, effectiveSettings.QuickPollMs, effectiveSettings.SlowPollMs, *staticDir)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("HTTP server error: %v", err)
	}

	// Clean up services in reverse dependency order before deferred rigSvc.Close() and db.Close().
	spectrumSvc.Stop()
	rigctldSvc.Stop()
	pollSvc.Stop()
	hubSvc.Stop()
	recordingPlayer.Stop()
	audioSvc.StopAll()
	log.Println("Shutdown complete")
}
