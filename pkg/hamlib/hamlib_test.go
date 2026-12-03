package hamlib

import (
	"sync"
	"testing"
)

func TestListRigsConcurrent(t *testing.T) {
	const workers = 16
	var wg sync.WaitGroup
	counts := make([]int, workers)

	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			rigs := ListRigs()
			counts[i] = len(rigs)
			if len(rigs) > 0 {
				// Mutate returned copy to verify cache isolation.
				rigs[0].ModelName = "mutated"
			}
		}()
	}
	wg.Wait()

	if counts[0] == 0 {
		t.Fatal("expected at least one Hamlib rig model")
	}
	for i := 1; i < workers; i++ {
		if counts[i] != counts[0] {
			t.Fatalf("worker %d saw %d rigs, expected %d", i, counts[i], counts[0])
		}
	}

	fresh := ListRigs()
	if fresh[0].ModelName == "mutated" {
		t.Fatal("ListRigs returned shared slice instead of isolated copy")
	}
}

func TestSendRawEmptyCommand(t *testing.T) {
	rig, err := Open(ModelDummy)
	if err != nil {
		t.Fatalf("Open(ModelDummy): %v", err)
	}
	defer rig.Close()

	if _, err := rig.SendRaw(nil); err == nil {
		t.Fatal("expected error for empty raw command, got nil")
	}
}
