package im

import (
	"testing"
	"time"
)

func TestReconnectBackoffBounds(t *testing.T) {
	for attempt, base := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second} {
		for range 20 {
			delay := ReconnectBackoff(attempt)
			if delay < base*8/10 || delay > base*12/10 {
				t.Fatalf("attempt %d delay %v", attempt, delay)
			}
		}
	}
}
