package main

import (
	"log"
	"net/http"
	"strings"
	"sync"

	"go-rig-control/pkg/eventbus"
	"go-rig-control/pkg/rigprofile"
	"go-rig-control/pkg/spectrum"
)

type spectrumProfileCfg struct {
	source string
	port   string
	baud   int
	spanHz int
}

// SpectrumService coordinates spectrum source lifecycle with RigService and EventBus.
type SpectrumService struct {
	rig *RigService
	hub *spectrum.Hub

	mu       sync.Mutex
	lastFreq float64
}

// NewSpectrumService creates the spectrum service and subscribes to rig/profile events.
func NewSpectrumService(bus *eventbus.Bus, rig *RigService) *SpectrumService {
	ss := &SpectrumService{
		rig: rig,
		hub: spectrum.NewHub(),
	}

	// Ensure active spectrum source stops cleanly before RigService closes/reopens the Hamlib handle.
	rig.SetBeforeCloseHook(func() {
		ss.hub.SetSource(nil)
	})

	eventbus.Subscribe(bus, func(e eventbus.RigStateUpdated) {
		if e.Freq > 0 {
			ss.mu.Lock()
			ss.lastFreq = e.Freq
			ss.mu.Unlock()
			ss.hub.OnFreq(e.Freq)
		}
		ss.hub.OnPTT(e.PTT)
	})

	eventbus.Subscribe(bus, func(e eventbus.ProfileChanged) {
		if e.Disconnected {
			ss.hub.SetSource(nil)
			return
		}
		ss.configure(spectrumProfileCfg{
			source: e.SpectrumSource,
			port:   e.SpectrumPort,
			baud:   e.SpectrumBaud,
			spanHz: e.SpectrumSpanHz,
		})
	})

	return ss
}

// SetInitialProfile configures the initial spectrum source during startup.
func (ss *SpectrumService) SetInitialProfile(p *rigprofile.Profile) {
	if p == nil {
		ss.configure(spectrumProfileCfg{source: "auto"})
		return
	}
	ss.configure(spectrumProfileCfg{
		source: p.Data.SpectrumSource,
		port:   p.Data.SpectrumPort,
		baud:   p.Data.SpectrumBaud,
		spanHz: p.Data.SpectrumSpanHz,
	})
}

// Stop shuts down the spectrum hub and any active source.
func (ss *SpectrumService) Stop() {
	ss.hub.Stop()
}

// HandleWS serves the /spectrum WebSocket endpoint.
func (ss *SpectrumService) HandleWS(w http.ResponseWriter, r *http.Request) {
	ss.hub.HandleWS(w, r)
}

// HandleStatus serves GET /api/spectrum/status.
func (ss *SpectrumService) HandleStatus(w http.ResponseWriter, r *http.Request) {
	ss.hub.HandleStatus(w, r)
}

func (ss *SpectrumService) configure(cfg spectrumProfileCfg) {
	mode := resolveSpectrumSource(cfg.source, ss.rig.SupportsSpectrum(), cfg.port)
	switch mode {
	case "icom":
		log.Printf("[Spectrum] Configured source: icom")
		ss.hub.SetSource(spectrum.NewIcomSource(ss.rig))
	case "yaesu-esp32":
		ss.mu.Lock()
		freq := ss.lastFreq
		ss.mu.Unlock()
		log.Printf("[Spectrum] Configured source: yaesu-esp32 (port=%q baud=%d fallbackSpan=%d)",
			cfg.port, cfg.baud, cfg.spanHz)
		ss.hub.SetSource(spectrum.NewYaesuESP32Source(spectrum.YaesuESP32Config{
			Port:           strings.TrimSpace(cfg.port),
			Baud:           cfg.baud,
			FallbackSpanHz: cfg.spanHz,
		}, ss.rig, freq))
	case "mock":
		ss.mu.Lock()
		freq := ss.lastFreq
		ss.mu.Unlock()
		log.Printf("[Spectrum] Configured source: mock")
		ss.hub.SetSource(spectrum.NewMockSource(freq))
	default:
		log.Printf("[Spectrum] Disabled for active profile (mode=%q)", cfg.source)
		ss.hub.SetSource(nil)
	}
}

func resolveSpectrumSource(configured string, rigSupportsSpectrum bool, spectrumPort string) string {
	switch strings.ToLower(strings.TrimSpace(configured)) {
	case "none", "off", "disabled":
		return "none"
	case "mock":
		return "mock"
	case "yaesu-esp32", "yaesu_esp32", "esp32":
		if strings.TrimSpace(spectrumPort) != "" {
			return "yaesu-esp32"
		}
		return "none"
	case "icom":
		if rigSupportsSpectrum {
			return "icom"
		}
		return "none"
	case "", "auto":
		if rigSupportsSpectrum {
			return "icom"
		}
		if strings.TrimSpace(spectrumPort) != "" {
			return "yaesu-esp32"
		}
		return "none"
	default:
		if rigSupportsSpectrum {
			return "icom"
		}
		return "none"
	}
}
