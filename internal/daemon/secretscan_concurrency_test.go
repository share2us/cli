package daemon

import (
	"sync"
	"testing"
)

// Approval checks scan for secrets from several goroutines at once (parallel tool-call hooks, a hosted session's
// permission prompts), with no daemon-side lock since cli-core v0.98.1. Run with -race.
func TestHasSecretIsSafeConcurrently(t *testing.T) {
	var wg sync.WaitGroup
	missed := make(chan struct{}, 32)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !hasSecret("aws_access_key_id = AKIAIOSFODNN7EXAMPLE") || hasSecret("ls -la") {
				missed <- struct{}{}
			}
		}()
	}
	wg.Wait()
	if len(missed) > 0 {
		t.Fatalf("%d concurrent scans gave the wrong answer", len(missed))
	}
}
