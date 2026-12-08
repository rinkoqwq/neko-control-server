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
		ss.configure(e.SpectrumSource)
	})

	return ss
}

// SetInitialProfile configures the initial spectrum source during startup.
func (ss *SpectrumService) SetInitialProfile(p *rigprofile.Profile) {
	if p == nil {
		ss.configure("auto")
		return
	}
	ss.configure(p.Data.SpectrumSource)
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

func (ss *SpectrumService) configure(sourceMode string) {
	mode := resolveSpectrumSource(sourceMode, ss.rig.SupportsSpectrum())
	switch mode {
	case "icom":
		log.Printf("[Spectrum] Configured source: icom")
		ss.hub.SetSource(spectrum.NewIcomSource(ss.rig))
	case "mock":
		ss.mu.Lock()
		freq := ss.lastFreq
		ss.mu.Unlock()
		log.Printf("[Spectrum] Configured source: mock")
		ss.hub.SetSource(spectrum.NewMockSource(freq))
	default:
		log.Printf("[Spectrum] Disabled for active profile (mode=%q)", sourceMode)
		ss.hub.SetSource(nil)
	}
}

func resolveSpectrumSource(configured string, rigSupportsSpectrum bool) string {
	switch strings.ToLower(strings.TrimSpace(configured)) {
	case "none", "off", "disabled":
		return "none"
	case "mock":
		return "mock"
	case "icom":
		if rigSupportsSpectrum {
			return "icom"
		}
		return "none"
	case "", "auto":
		if rigSupportsSpectrum {
			return "icom"
		}
		return "none"
	default:
		if rigSupportsSpectrum {
			return "icom"
		}
		return "none"
	}
}
