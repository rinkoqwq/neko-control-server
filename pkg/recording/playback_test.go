package recording

import (
	"sync"
	"testing"

	"go-rig-control/pkg/eventbus"
)

func TestPlayerDoubleStopDoesNotPanic(t *testing.T) {
	p := NewPlayer(eventbus.New())

	// Simulate an active playback state and hammer Stop() concurrently.
	p.mu.Lock()
	p.playing = true
	p.stopCh = make(chan struct{})
	p.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.Stop()
		}()
	}
	wg.Wait()

	// Stopping when idle should also be safe.
	p.setDone()
	p.Stop()
	p.Stop()
}
