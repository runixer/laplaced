package calc

import (
	"context"
	"runtime/metrics"
	"time"

	"go.starlark.net/starlark"
)

const (
	heapMetric       = "/memory/classes/heap/objects:bytes"
	heapPollInterval = 5 * time.Millisecond
)

// startGuards cancels the thread when ctx ends (timeout or caller
// cancellation) or when the process heap grows more than maxGrowth bytes
// above its level at start. Starlark has no allocation accounting of its
// own: upstream only caps a single repetition ("a"*n) at 1 GiB, so a loop
// that keeps doubling a string is caught here, typically within one or two
// doublings past the limit. The returned func stops the guards.
func startGuards(ctx context.Context, thread *starlark.Thread, maxGrowth uint64, reason *cancelReason) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	sample := []metrics.Sample{{Name: heapMetric}}
	metrics.Read(sample)
	base := heapBytes(sample)

	go func() {
		defer close(stopped)
		ticker := time.NewTicker(heapPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				reason.set(KindTimeout)
				thread.Cancel("timeout")
				return
			case <-ticker.C:
				metrics.Read(sample)
				if cur := heapBytes(sample); cur > base && cur-base > maxGrowth {
					reason.set(KindMemory)
					thread.Cancel("memory limit exceeded")
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func heapBytes(s []metrics.Sample) uint64 {
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}
