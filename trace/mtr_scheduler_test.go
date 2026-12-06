package trace

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nxtrace/NTrace-core/ipgeo"
	"github.com/nxtrace/NTrace-core/util"
)

// ---------------------------------------------------------------------------
// Mock TTL prober for scheduler tests
// ---------------------------------------------------------------------------

type mockTTLProber struct {
	mu       sync.Mutex
	probeFn  func(ctx context.Context, ttl int) (mtrProbeResult, error)
	resetFn  func() error
	resetCnt int32
	closeCnt int32
	probeCnt int32
	probeLog []int // ttl of each probe call
}

func (m *mockTTLProber) ProbeTTL(ctx context.Context, ttl int) (mtrProbeResult, error) {
	atomic.AddInt32(&m.probeCnt, 1)
	m.mu.Lock()
	m.probeLog = append(m.probeLog, ttl)
	m.mu.Unlock()
	if m.probeFn != nil {
		return m.probeFn(ctx, ttl)
	}
	return mtrProbeResult{TTL: ttl}, nil
}

func (m *mockTTLProber) Reset() error {
	atomic.AddInt32(&m.resetCnt, 1)
	if m.resetFn != nil {
		return m.resetFn()
	}
	return nil
}

func (m *mockTTLProber) Close() error {
	atomic.AddInt32(&m.closeCnt, 1)
	return nil
}

func (m *mockTTLProber) getProbeCount() int {
	return int(atomic.LoadInt32(&m.probeCnt))
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestScheduler_ResultBuildersUseBoundedHopCount(t *testing.T) {
	tests := []struct {
		name    string
		maxHops int
		want    int
	}{
		{name: "normal", maxHops: 7, want: 7},
		{name: "default", maxHops: -1, want: 30},
		{name: "excessive", maxHops: 1 << 20, want: maxMTRHopCount},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rt, err := newMTRSchedulerRuntime(
				context.Background(),
				&mockTTLProber{},
				NewMTRAggregator(),
				mtrSchedulerConfig{
					BeginHop:         1,
					MaxHops:          test.maxHops,
					HopInterval:      time.Millisecond,
					ParallelRequests: 1,
				},
				nil,
				nil,
			)
			if err != nil {
				t.Fatalf("newMTRSchedulerRuntime returned error: %v", err)
			}
			if rt.maxHops != test.want {
				t.Fatalf("rt.maxHops = %d, want %d", rt.maxHops, test.want)
			}
			if got := rt.knownFinalTTL.Load(); got != -1 {
				t.Fatalf("knownFinalTTL = %d, want -1", got)
			}

			if got := len(rt.timeoutProbeResult(test.want).Hops); got != test.want {
				t.Fatalf("timeoutProbeResult hop len = %d, want %d", got, test.want)
			}
			if got := len(rt.singleProbeResult(test.want, mtrProbeResult{TTL: test.want}).Hops); got != test.want {
				t.Fatalf("singleProbeResult hop len = %d, want %d", got, test.want)
			}
		})
	}
}

func TestScheduler_ResultBuildersBoundMalformedRuntime(t *testing.T) {
	rt := &mtrSchedulerRuntime{maxHops: 1 << 20}

	if got := len(rt.timeoutProbeResult(1).Hops); got != maxMTRHopCount {
		t.Fatalf("timeoutProbeResult hop len = %d, want %d", got, maxMTRHopCount)
	}
	if got := len(rt.singleProbeResult(1, mtrProbeResult{TTL: 1}).Hops); got != maxMTRHopCount {
		t.Fatalf("singleProbeResult hop len = %d, want %d", got, maxMTRHopCount)
	}
}

func TestScheduler_MaxPerHopCompletion(t *testing.T) {
	dstIP := net.ParseIP("10.0.0.5")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			// Simulate: TTL 3 is the destination
			if ttl == 3 {
				return mtrProbeResult{
					TTL:      ttl,
					Success:  true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      10 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))},
				RTT:     time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()
	var lastIter int
	var snapshotCount int32

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          30,
		HopInterval:      time.Millisecond,
		MaxPerHop:        3,
		ParallelRequests: 5,
		ProgressThrottle: time.Millisecond,
	}, func(iter int, stats []MTRHopStat) {
		atomic.AddInt32(&snapshotCount, 1)
		lastIter = iter
	}, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should complete: each active TTL (1..3) should have 3 probes
	if lastIter != 3 {
		t.Errorf("expected final iteration=3, got %d", lastIter)
	}

	stats := agg.Snapshot()
	if len(stats) < 3 {
		t.Fatalf("expected at least 3 stats rows, got %d", len(stats))
	}

	for _, s := range stats {
		if s.TTL >= 1 && s.TTL <= 3 {
			if s.Snt != 3 {
				t.Errorf("TTL %d: expected Snt=3, got %d", s.TTL, s.Snt)
			}
		}
	}

	if atomic.LoadInt32(&prober.closeCnt) != 1 {
		t.Error("prober.Close() not called")
	}
}

func TestScheduler_ContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	var probes int32
	prober := &mockTTLProber{
		probeFn: func(ctx context.Context, ttl int) (mtrProbeResult, error) {
			n := atomic.AddInt32(&probes, 1)
			if n >= 5 {
				cancel()
			}
			return mtrProbeResult{TTL: ttl}, nil
		},
	}

	agg := NewMTRAggregator()
	var snapshotCalled int32

	err := runMTRScheduler(ctx, prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          5,
		HopInterval:      time.Millisecond,
		MaxPerHop:        0, // unlimited
		ParallelRequests: 5,
		ProgressThrottle: time.Millisecond,
	}, func(_ int, _ []MTRHopStat) {
		atomic.AddInt32(&snapshotCalled, 1)
	}, nil)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	if atomic.LoadInt32(&prober.closeCnt) != 1 {
		t.Error("prober.Close() not called on cancel")
	}
}

func TestScheduler_DestinationDetection(t *testing.T) {
	dstIP := net.ParseIP("8.8.8.8")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl >= 5 {
				return mtrProbeResult{
					TTL:      ttl,
					Success:  true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      50 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
				RTT:     10 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          30,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		ParallelRequests: 1, // serialize to ensure dest detection before higher TTLs
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	// TTL 5 is the destination; higher TTLs should be disabled after detection.
	// With parallelism=1, at most TTL 6 could sneak in before the result is
	// processed (tick vs result race), so we allow a small margin.
	maxTTL := 0
	for _, s := range stats {
		if s.TTL > maxTTL {
			maxTTL = s.TTL
		}
	}
	if maxTTL > 6 {
		t.Errorf("expected max TTL <= 6 (destination detected at 5), got %d", maxTTL)
	}
}

func TestScheduler_Reset(t *testing.T) {
	var probes int32
	var resetOnce int32

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			atomic.AddInt32(&probes, 1)
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("1.1.1.1")},
				RTT:     5 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	var snapshotIters []int
	var iterMu sync.Mutex

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          2,
		HopInterval:      time.Millisecond,
		MaxPerHop:        4,
		ParallelRequests: 2,
		ProgressThrottle: time.Millisecond,
		IsResetRequested: func() bool {
			// Trigger reset after some probes have been done
			p := atomic.LoadInt32(&probes)
			if p >= 4 && atomic.CompareAndSwapInt32(&resetOnce, 0, 1) {
				return true
			}
			return false
		},
	}, func(iter int, _ []MTRHopStat) {
		iterMu.Lock()
		snapshotIters = append(snapshotIters, iter)
		iterMu.Unlock()
	}, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// After reset, iteration should restart from 0→1
	// Final iteration should be 4 (maxPerHop=4)
	iterMu.Lock()
	defer iterMu.Unlock()

	if len(snapshotIters) == 0 {
		t.Fatal("expected at least one snapshot")
	}
	lastIter := snapshotIters[len(snapshotIters)-1]
	if lastIter != 4 {
		t.Errorf("expected last iteration=4, got %d", lastIter)
	}

	// prober.Reset should have been called once
	if atomic.LoadInt32(&prober.resetCnt) != 1 {
		t.Errorf("expected 1 Reset call, got %d", atomic.LoadInt32(&prober.resetCnt))
	}
}

func TestScheduler_Pause(t *testing.T) {
	var pauseFlag int32
	var probes int32

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			n := atomic.AddInt32(&probes, 1)
			if n == 2 {
				// Pause after 2 probes, resume after 50ms
				atomic.StoreInt32(&pauseFlag, 1)
				go func() {
					time.Sleep(50 * time.Millisecond)
					atomic.StoreInt32(&pauseFlag, 0)
				}()
			}
			if n >= 10 {
				cancel()
			}
			return mtrProbeResult{TTL: ttl}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(ctx, prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          2,
		HopInterval:      time.Millisecond,
		MaxPerHop:        0, // unlimited, cancelled by ctx
		ParallelRequests: 2,
		ProgressThrottle: time.Millisecond,
		IsPaused:         func() bool { return atomic.LoadInt32(&pauseFlag) == 1 },
	}, nil, nil)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	// Should have probed at least 2 (before pause) + some more after resume
	p := atomic.LoadInt32(&probes)
	if p < 4 {
		t.Errorf("expected at least 4 probes (across pause), got %d", p)
	}
}

func TestScheduler_IterationIsMinSnt(t *testing.T) {
	// TTL 1 responds quickly, TTL 2 responds slowly
	var ttl1Count, ttl2Count int32

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 1 {
				atomic.AddInt32(&ttl1Count, 1)
				return mtrProbeResult{
					TTL:     1,
					Success: true,
					Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
					RTT:     1 * time.Millisecond,
				}, nil
			}
			atomic.AddInt32(&ttl2Count, 1)
			time.Sleep(10 * time.Millisecond) // slower
			return mtrProbeResult{
				TTL:     2,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.2")},
				RTT:     10 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()
	var finalIter int

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          2,
		HopInterval:      time.Millisecond,
		MaxPerHop:        3,
		ParallelRequests: 2,
		ProgressThrottle: time.Millisecond,
	}, func(iter int, _ []MTRHopStat) {
		finalIter = iter
	}, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Both TTLs should have 3 probes (MaxPerHop=3)
	if finalIter != 3 {
		t.Errorf("expected final iteration=3, got %d", finalIter)
	}
}

func TestScheduler_OnProbeCallback(t *testing.T) {
	dstIP := net.ParseIP("10.0.0.3")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 3 {
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      5 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr: &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
				RTT:  1 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	var callbackResults []mtrProbeResult
	var mu sync.Mutex

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          30,
		HopInterval:      time.Millisecond,
		MaxPerHop:        1,
		ParallelRequests: 5,
		ProgressThrottle: time.Millisecond,
	}, nil, func(result mtrProbeResult, _ int, _ time.Time) {
		mu.Lock()
		callbackResults = append(callbackResults, result)
		mu.Unlock()
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	// Should have callbacks for TTL 1, 2, 3 (dest stops further TTLs)
	if len(callbackResults) < 3 {
		t.Errorf("expected at least 3 onProbe callbacks, got %d", len(callbackResults))
	}
}

func TestScheduler_BeginHopGreaterThanMaxHops(t *testing.T) {
	prober := &mockTTLProber{}
	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         10,
		MaxHops:          5,
		HopInterval:      time.Millisecond,
		MaxPerHop:        1,
		ParallelRequests: 1,
	}, nil, nil)

	if err == nil {
		t.Fatal("expected error for beginHop > maxHops")
	}
}

func TestScheduler_ConcurrencyLimit(t *testing.T) {
	var maxConcurrent int32
	var current int32

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			c := atomic.AddInt32(&current, 1)
			// Track max concurrent
			for {
				old := atomic.LoadInt32(&maxConcurrent)
				if c <= old || atomic.CompareAndSwapInt32(&maxConcurrent, old, c) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond) // hold slot
			atomic.AddInt32(&current, -1)
			return mtrProbeResult{TTL: ttl}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          10,
		HopInterval:      time.Millisecond,
		MaxPerHop:        1,
		ParallelRequests: 3, // limit to 3 concurrent
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mc := atomic.LoadInt32(&maxConcurrent)
	if mc > 3 {
		t.Errorf("expected max concurrent <= 3, got %d", mc)
	}
	if mc < 1 {
		t.Error("expected at least 1 concurrent probe")
	}
}

// TestMtrAddrToIP verifies the helper function.
func TestMtrAddrToIP(t *testing.T) {
	ip := net.ParseIP("1.2.3.4")

	if got := mtrAddrToIP(&net.IPAddr{IP: ip}); !got.Equal(ip) {
		t.Errorf("IPAddr: got %v, want %v", got, ip)
	}
	if got := mtrAddrToIP(&net.UDPAddr{IP: ip}); !got.Equal(ip) {
		t.Errorf("UDPAddr: got %v, want %v", got, ip)
	}
	if got := mtrAddrToIP(&net.TCPAddr{IP: ip}); !got.Equal(ip) {
		t.Errorf("TCPAddr: got %v, want %v", got, ip)
	}
	if got := mtrAddrToIP(nil); got != nil {
		t.Errorf("nil: got %v, want nil", got)
	}
}

// ---------------------------------------------------------------------------
// P1: Error budget tests
// ---------------------------------------------------------------------------

func TestScheduler_ErrorBudgetExhausted(t *testing.T) {
	// Every call to ProbeTTL returns an error.
	// With MaxConsecErrors=3, MaxPerHop=2, each TTL should eventually
	// complete because every 3 consecutive errors count as one completed timeout.
	errAlways := errors.New("always fail")
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{TTL: ttl}, errAlways
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          2,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		MaxConsecErrors:  3,
		ParallelRequests: 2,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("expected nil (completed), got %v", err)
	}

	// Each TTL should have 2 completed (timeout) events, each requiring 3 errors.
	// So total probes = 2 TTLs * 2 completions * 3 errors = 12.
	totalProbes := prober.getProbeCount()
	if totalProbes < 12 {
		t.Errorf("expected at least 12 probes (2 TTLs * 2 * 3 errors), got %d", totalProbes)
	}
}

func TestScheduler_ErrorBudgetEmitsOnProbe(t *testing.T) {
	// When error budget is exhausted, the synthetic timeout must also fire
	// the onProbe callback so that raw MTR sees the same record count as
	// the aggregator Snt.
	errAlways := errors.New("always fail")
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{TTL: ttl}, errAlways
		},
	}

	agg := NewMTRAggregator()

	var mu sync.Mutex
	var rawRecords []mtrProbeResult
	var diagnostics []error

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		MaxConsecErrors:  3,
		OnProbeError:     func(err error) { diagnostics = append(diagnostics, err) },
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
	}, nil, func(result mtrProbeResult, _ int, _ time.Time) {
		mu.Lock()
		rawRecords = append(rawRecords, result)
		mu.Unlock()
	})

	if err != nil {
		t.Fatalf("expected nil (completed), got %v", err)
	}
	if len(diagnostics) != 6 {
		t.Fatalf("expected 6 retry diagnostics, got %d", len(diagnostics))
	}
	for _, diagnostic := range diagnostics {
		if !errors.Is(diagnostic, errAlways) {
			t.Fatalf("diagnostic lost the probe error: %v", diagnostic)
		}
	}

	mu.Lock()
	defer mu.Unlock()

	// MaxPerHop=2, each requiring MaxConsecErrors=3 → 2 onProbe calls for TTL 1.
	if len(rawRecords) != 2 {
		t.Errorf("expected 2 onProbe callbacks (synthetic timeouts), got %d", len(rawRecords))
	}
	for i, r := range rawRecords {
		if r.TTL != 1 {
			t.Errorf("record[%d]: expected TTL=1, got %d", i, r.TTL)
		}
		if r.Success {
			t.Errorf("record[%d]: expected Success=false for timeout", i)
		}
	}
}

func TestMTROptionsOnProbeEmitsCountedProbeEvents(t *testing.T) {
	errAlways := errors.New("always fail")
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 1 {
				return mtrProbeResult{
					TTL:     ttl,
					Success: true,
					Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
					RTT:     50 * time.Millisecond,
				}, nil
			}
			return mtrProbeResult{TTL: ttl}, errAlways
		},
	}

	var mu sync.Mutex
	var events []MTRProbeEvent
	onProbe := mtrProbeCallbackFromOptions(MTROptions{
		OnProbe: func(event MTRProbeEvent) {
			mu.Lock()
			events = append(events, event)
			mu.Unlock()
		},
	})

	agg := NewMTRAggregator()
	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          2,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		MaxConsecErrors:  1,
		ParallelRequests: 2,
		ProgressThrottle: time.Millisecond,
	}, nil, onProbe)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	totalSnt := 0
	for _, s := range agg.Snapshot() {
		totalSnt += s.Snt
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != totalSnt {
		t.Fatalf("events=%d, want total Snt=%d", len(events), totalSnt)
	}
	var success, timeout int
	for _, event := range events {
		if event.Timestamp.IsZero() {
			t.Fatalf("event timestamp should be set: %+v", event)
		}
		if event.TTL == 1 && event.Success && event.RTT == 50*time.Millisecond {
			success++
		}
		if event.TTL == 2 && !event.Success {
			timeout++
		}
	}
	if success != 2 || timeout != 2 {
		t.Fatalf("success events=%d timeout events=%d, want 2 and 2", success, timeout)
	}
}

func TestMTROptionsOnProbeUsesCompletionTimestampBeforeSyncMetadata(t *testing.T) {
	ClearCaches()

	probeDone := make(chan time.Time, 1)
	geoStarted := make(chan struct{}, 1)
	releaseGeo := make(chan struct{})
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			probeDone <- time.Now()
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("9.9.9.246")},
				RTT:     50 * time.Millisecond,
			}, nil
		},
	}

	events := make(chan MTRProbeEvent, 1)
	done := make(chan error, 1)
	go func() {
		done <- runMTRScheduler(context.Background(), prober, NewMTRAggregator(), mtrSchedulerConfig{
			BeginHop:         1,
			MaxHops:          1,
			HopInterval:      time.Millisecond,
			MaxPerHop:        1,
			ParallelRequests: 1,
			ProgressThrottle: time.Millisecond,
			FillGeo:          true,
			BaseConfig: Config{
				IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
					select {
					case geoStarted <- struct{}{}:
					default:
					}
					<-releaseGeo
					return &ipgeo.IPGeoData{Asnumber: "64512"}, nil
				},
			},
		}, nil, mtrProbeCallbackFromOptions(MTROptions{
			OnProbe: func(event MTRProbeEvent) {
				events <- event
			},
		}))
	}()

	var returnedAt time.Time
	select {
	case returnedAt = <-probeDone:
	case <-time.After(time.Second):
		t.Fatal("probe did not complete")
	}
	select {
	case <-geoStarted:
	case <-time.After(time.Second):
		t.Fatal("sync metadata lookup did not start")
	}
	time.Sleep(20 * time.Millisecond)
	releaseAt := time.Now()
	close(releaseGeo)

	var event MTRProbeEvent
	select {
	case event = <-events:
	case <-time.After(time.Second):
		t.Fatal("OnProbe event was not emitted")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runMTRScheduler error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not finish")
	}

	if event.Timestamp.Before(returnedAt) {
		t.Fatalf("event timestamp %s is before ProbeTTL returned at %s", event.Timestamp, returnedAt)
	}
	if !event.Timestamp.Before(releaseAt) {
		t.Fatalf("event timestamp %s should precede metadata release at %s", event.Timestamp, releaseAt)
	}
}

func TestSchedulerSyntheticTimeoutOnProbeUsesDoneAt(t *testing.T) {
	doneAt := time.Date(2026, 5, 20, 12, 0, 0, 123, time.UTC)
	var event MTRProbeEvent
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
	}, nil, mtrProbeCallbackFromOptions(MTROptions{
		OnProbe: func(e MTRProbeEvent) {
			event = e
		},
	}))
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	rt.recordSyntheticTimeout(1, doneAt)

	if event.TTL != 1 || event.Success {
		t.Fatalf("synthetic timeout event = %+v, want TTL=1 Success=false", event)
	}
	if !event.Timestamp.Equal(doneAt) {
		t.Fatalf("event timestamp = %s, want %s", event.Timestamp, doneAt)
	}
	if stats := rt.agg.Snapshot(); len(stats) != 1 || stats[0].Snt != 1 {
		t.Fatalf("synthetic timeout stats = %+v, want one counted send", stats)
	}
}

func TestScheduler_ErrorResetsOnSuccess(t *testing.T) {
	// Pattern: fail, fail, succeed, fail, fail, succeed — should never hit budget.
	var calls int32

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			n := atomic.AddInt32(&calls, 1)
			if n%3 != 0 { // every 3rd call succeeds
				return mtrProbeResult{TTL: ttl}, errors.New("fail")
			}
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
				RTT:     1 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2, // need 2 successful
		MaxConsecErrors:  3, // budget = 3 consecutive
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("expected nil (completed via successes), got %v", err)
	}

	stats := agg.Snapshot()
	found := false
	for _, s := range stats {
		if s.TTL == 1 && s.Snt >= 2 {
			found = true
		}
	}
	if !found {
		t.Error("TTL 1 should have at least 2 successful probes in aggregator")
	}
}

// ---------------------------------------------------------------------------
// P2: Fallback geo/hostname propagation tests
// ---------------------------------------------------------------------------

func TestScheduler_FallbackGeoCarriedToAggregator(t *testing.T) {
	fakeGeo := &ipgeo.IPGeoData{
		Asnumber: "AS13335",
		Country:  "美国",
		Prov:     "加利福尼亚",
		City:     "旧金山",
		Owner:    "Cloudflare",
	}

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{
				TTL:      ttl,
				Success:  true,
				Addr:     &net.IPAddr{IP: net.ParseIP("1.1.1.1")},
				RTT:      5 * time.Millisecond,
				Hostname: "one.one.one.one",
				Geo:      fakeGeo,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		MaxPerHop:        1,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true, // should NOT re-fetch since probe carries Geo
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	if len(stats) == 0 {
		t.Fatal("expected at least 1 stat row")
	}

	s := stats[0]
	if s.Host != "one.one.one.one" {
		t.Errorf("expected Host='one.one.one.one', got %q", s.Host)
	}
	if s.Geo == nil {
		t.Fatal("expected Geo to be set, got nil")
	}
	if s.Geo.Asnumber != "AS13335" {
		t.Errorf("expected ASN='AS13335', got %q", s.Geo.Asnumber)
	}
}

func TestBuildMTRRawRecordFromProbe_PreResolvedGeo(t *testing.T) {
	fakeGeo := &ipgeo.IPGeoData{
		Asnumber:  "AS9808",
		Country:   "中国",
		CountryEn: "China",
		City:      "广州",
		CityEn:    "Guangzhou",
		Owner:     "ChinaMobile",
	}

	pr := mtrProbeResult{
		TTL:      3,
		Success:  true,
		Addr:     &net.IPAddr{IP: net.ParseIP("120.196.165.24")},
		RTT:      8 * time.Millisecond,
		Hostname: "bras-vlan365.gd.gd",
		Geo:      fakeGeo,
	}

	rec := buildMTRRawRecordFromProbe(5, pr, Config{Lang: "cn"})

	if rec.ASN != "AS9808" {
		t.Errorf("expected ASN='AS9808', got %q", rec.ASN)
	}
	if rec.Host != "bras-vlan365.gd.gd" {
		t.Errorf("expected Host='bras-vlan365.gd.gd', got %q", rec.Host)
	}
	if rec.City != "广州" {
		t.Errorf("expected City='广州', got %q", rec.City)
	}
	if rec.Country != "中国" {
		t.Errorf("expected Country='中国', got %q", rec.Country)
	}
	if rec.Owner != "ChinaMobile" {
		t.Errorf("expected Owner='ChinaMobile', got %q", rec.Owner)
	}
}

func TestBuildMTRRawRecordFromProbe_NoGeoNoSource_NoHostname(t *testing.T) {
	// When probe has no pre-resolved geo and config has no IPGeoSource/RDNS,
	// record should still have IP/RTT but no geo/host fields.
	pr := mtrProbeResult{
		TTL:     2,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.5")},
		RTT:     3 * time.Millisecond,
	}

	rec := buildMTRRawRecordFromProbe(1, pr, Config{})

	if rec.IP != "10.0.0.5" {
		t.Errorf("expected IP='10.0.0.5', got %q", rec.IP)
	}
	if rec.ASN != "" || rec.Host != "" || rec.Country != "" {
		t.Errorf("expected empty geo/host fields, got ASN=%q Host=%q Country=%q",
			rec.ASN, rec.Host, rec.Country)
	}
}

func TestScheduler_AsyncMetadataSnapshotsBeforeGeoCompletes(t *testing.T) {
	releaseGeo := make(chan struct{})
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("1.1.1.1")},
				RTT:     5 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()
	firstSnapshot := make(chan []MTRHopStat, 1)
	done := make(chan error, 1)

	go func() {
		done <- runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
			BeginHop:         1,
			MaxHops:          1,
			HopInterval:      time.Millisecond,
			MaxPerHop:        1,
			ParallelRequests: 1,
			ProgressThrottle: time.Millisecond,
			FillGeo:          true,
			AsyncMetadata:    true,
			BaseConfig: Config{
				IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
					<-releaseGeo
					return &ipgeo.IPGeoData{Asnumber: "64512"}, nil
				},
				Timeout: time.Second,
			},
		}, func(_ int, stats []MTRHopStat) {
			if len(stats) == 0 {
				return
			}
			select {
			case firstSnapshot <- stats:
			default:
			}
		}, nil)
	}()

	var initial []MTRHopStat
	select {
	case initial = <-firstSnapshot:
	case <-time.After(time.Second):
		t.Fatal("did not receive initial async snapshot")
	}

	if len(initial) != 1 {
		t.Fatalf("initial snapshot rows = %d, want 1", len(initial))
	}
	if initial[0].Geo != nil {
		t.Fatalf("initial snapshot geo = %+v, want nil before async metadata completes", initial[0].Geo)
	}
	if initial[0].Snt != 1 {
		t.Fatalf("initial snapshot Snt = %d, want 1", initial[0].Snt)
	}

	close(releaseGeo)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runMTRScheduler error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not finish after releasing async metadata")
	}

	finalStats := agg.Snapshot()
	if len(finalStats) != 1 {
		t.Fatalf("final snapshot rows = %d, want 1", len(finalStats))
	}
	if finalStats[0].Geo == nil || finalStats[0].Geo.Asnumber != "64512" {
		t.Fatalf("final geo = %+v, want ASN 64512", finalStats[0].Geo)
	}
	if finalStats[0].Snt != 1 || finalStats[0].Received != 1 {
		t.Fatalf("final stats changed unexpectedly: Snt=%d Received=%d", finalStats[0].Snt, finalStats[0].Received)
	}
}

func TestScheduler_AsyncMetadataDedupesAndCachesByIP(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	var lookupCount int32
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("8.8.8.8")},
				RTT:     5 * time.Millisecond,
			}, nil
		},
	}

	err := runMTRScheduler(context.Background(), prober, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          2,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		ParallelRequests: 2,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			IPGeoSource: CachedGeoSource(geoCacheTestDescriptor(func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				atomic.AddInt32(&lookupCount, 1)
				time.Sleep(50 * time.Millisecond)
				return &ipgeo.IPGeoData{Asnumber: "64513"}, nil
			})),
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("runMTRScheduler error: %v", err)
	}

	if got := atomic.LoadInt32(&lookupCount); got != 1 {
		t.Fatalf("metadata lookup count = %d, want 1", got)
	}
}

func TestScheduler_AsyncMetadataGeoPatchesBeforeBlockedRDNS(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	oldLookupPTR := lookupMTRPTR
	releasePTR := make(chan struct{})
	ptrStarted := make(chan struct{})
	var releaseOnce sync.Once
	var ptrStartedOnce sync.Once
	lookupMTRPTR = func(ctx context.Context, _ string, _ *util.PTRResolver) []string {
		ptrStartedOnce.Do(func() { close(ptrStarted) })
		select {
		case <-releasePTR:
			return []string{"ptr.example."}
		case <-ctx.Done():
			return nil
		}
	}
	t.Cleanup(func() {
		lookupMTRPTR = oldLookupPTR
		releaseOnce.Do(func() { close(releasePTR) })
	})

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("8.8.8.81")},
				RTT:     5 * time.Millisecond,
			}, nil
		},
	}
	agg := NewMTRAggregator()
	done := make(chan error, 1)
	go func() {
		done <- runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
			BeginHop:         1,
			MaxHops:          1,
			HopInterval:      time.Millisecond,
			MaxPerHop:        1,
			ParallelRequests: 1,
			ProgressThrottle: time.Millisecond,
			FillGeo:          true,
			AsyncMetadata:    true,
			BaseConfig: Config{
				RDNS: true,
				IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
					return &ipgeo.IPGeoData{Asnumber: "64512"}, nil
				},
				Timeout: time.Second,
			},
		}, nil, nil)
	}()

	select {
	case <-ptrStarted:
	case <-time.After(time.Second):
		t.Fatal("PTR lookup did not start")
	}
	waitForMetadataGeo(t, agg, "64512")

	select {
	case err := <-done:
		t.Fatalf("scheduler finished before PTR release: %v", err)
	default:
	}
	releaseOnce.Do(func() { close(releasePTR) })

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runMTRScheduler error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not finish after PTR release")
	}
}

func TestScheduler_AsyncMetadataDN42GeoWaitsForHost(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	oldLookupPTR := lookupMTRPTR
	lookupMTRPTR = func(_ context.Context, _ string, _ *util.PTRResolver) []string {
		return []string{"router.dn42."}
	}
	t.Cleanup(func() {
		lookupMTRPTR = oldLookupPTR
	})

	queryCh := make(chan string, 1)
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			DN42: true,
			RDNS: true,
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				queryCh <- ip
				return &ipgeo.IPGeoData{Asnumber: "4242420001"}, nil
			},
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	result := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
		RTT:     5 * time.Millisecond,
	}
	rt.agg.Update(rt.singleProbeResult(1, result), 1)
	rt.maybeLaunchMetadataLookup(result)
	if len(rt.metadataGeoInFlight) != 0 {
		t.Fatal("DN42 geo lookup should wait for host lookup")
	}

	processMetadataResults(t, rt, 2)

	select {
	case got := <-queryCh:
		if got != "10.0.0.1,router.dn42" {
			t.Fatalf("DN42 geo query = %q, want ip,host", got)
		}
	default:
		t.Fatal("DN42 geo source was not called")
	}
	stats := rt.agg.Snapshot()
	if len(stats) != 1 || stats[0].Host != "router.dn42" {
		t.Fatalf("host patch = %+v, want router.dn42", stats)
	}
	if stats[0].Geo == nil || stats[0].Geo.Asnumber != "4242420001" {
		t.Fatalf("geo patch = %+v, want ASN 4242420001", stats)
	}
}

func TestScheduler_AsyncMetadataDN42EmptyHostFallsBackToIPGeo(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	oldLookupPTR := lookupMTRPTR
	lookupMTRPTR = func(_ context.Context, _ string, _ *util.PTRResolver) []string {
		return nil
	}
	t.Cleanup(func() {
		lookupMTRPTR = oldLookupPTR
	})

	queryCh := make(chan string, 1)
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			DN42: true,
			RDNS: true,
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				queryCh <- ip
				return &ipgeo.IPGeoData{Asnumber: "4242420002"}, nil
			},
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	result := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.2")},
		RTT:     5 * time.Millisecond,
	}
	rt.agg.Update(rt.singleProbeResult(1, result), 1)
	rt.maybeLaunchMetadataLookup(result)
	processMetadataResults(t, rt, mtrAsyncMetadataMaxRetries+2)

	select {
	case got := <-queryCh:
		if got != "10.0.0.2" {
			t.Fatalf("DN42 geo query = %q, want IP-only fallback", got)
		}
	default:
		t.Fatal("DN42 geo source was not called")
	}
	stats := rt.agg.Snapshot()
	if len(stats) != 1 {
		t.Fatalf("stats rows = %d, want 1", len(stats))
	}
	if stats[0].Host != "" {
		t.Fatalf("host = %q, want empty PTR fallback", stats[0].Host)
	}
	if stats[0].Geo == nil || stats[0].Geo.Asnumber != "4242420002" {
		t.Fatalf("geo patch = %+v, want ASN 4242420002", stats[0].Geo)
	}
}

func TestScheduler_AsyncMetadataLimitsGeoConcurrency(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	var current int32
	var maxSeen int32
	var lookupCount int32
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP(fmt.Sprintf("8.8.4.%d", ttl))},
				RTT:     5 * time.Millisecond,
			}, nil
		},
	}

	err := runMTRScheduler(context.Background(), prober, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          8,
		HopInterval:      time.Millisecond,
		MaxPerHop:        1,
		ParallelRequests: 8,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				atomic.AddInt32(&lookupCount, 1)
				inFlight := atomic.AddInt32(&current, 1)
				for {
					seen := atomic.LoadInt32(&maxSeen)
					if inFlight <= seen || atomic.CompareAndSwapInt32(&maxSeen, seen, inFlight) {
						break
					}
				}
				time.Sleep(40 * time.Millisecond)
				atomic.AddInt32(&current, -1)
				return &ipgeo.IPGeoData{Asnumber: "64512"}, nil
			},
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("runMTRScheduler error: %v", err)
	}
	if got := atomic.LoadInt32(&lookupCount); got != 8 {
		t.Fatalf("metadata lookup count = %d, want 8", got)
	}
	if got := atomic.LoadInt32(&maxSeen); got > mtrAsyncMetadataGeoConcurrency {
		t.Fatalf("max concurrent geo lookups = %d, want <= %d", got, mtrAsyncMetadataGeoConcurrency)
	}
}

func TestScheduler_AsyncMetadataUsesGeoCacheWithoutSourceLookup(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	const ip = "8.8.8.82"
	var lookupCount int32
	geoSource := CachedGeoSource(geoCacheTestDescriptor(func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
		atomic.AddInt32(&lookupCount, 1)
		return &ipgeo.IPGeoData{Asnumber: "CACHE"}, nil
	}))
	if _, err := geoSource(ip, time.Second, "", false); err != nil {
		t.Fatalf("seed geo cache: %v", err)
	}
	atomic.StoreInt32(&lookupCount, 0)
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP(ip)},
				RTT:     5 * time.Millisecond,
			}, nil
		},
	}
	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		MaxPerHop:        1,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			IPGeoSource: geoSource,
			Timeout:     time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("runMTRScheduler error: %v", err)
	}
	if got := atomic.LoadInt32(&lookupCount); got != 0 {
		t.Fatalf("metadata source lookup count = %d, want 0", got)
	}
	stats := agg.Snapshot()
	if len(stats) != 1 || stats[0].Geo == nil || stats[0].Geo.Asnumber != "CACHE" {
		t.Fatalf("cached geo stats = %+v, want CACHE", stats)
	}
}

func processMetadataResults(t *testing.T, rt *mtrSchedulerRuntime, want int) {
	t.Helper()
	for i := 0; i < want; i++ {
		select {
		case mr := <-rt.metadataCh:
			rt.processMetadataResult(mr)
		case <-time.After(time.Second):
			t.Fatalf("metadata result %d/%d did not finish", i+1, want)
		}
	}
}

func setMTRMetadataNowForTest(t *testing.T, now *time.Time) {
	t.Helper()
	oldNow := mtrMetadataNow
	mtrMetadataNow = func() time.Time {
		return *now
	}
	t.Cleanup(func() {
		mtrMetadataNow = oldNow
	})
}

func waitForMetadataGeo(t *testing.T, agg *MTRAggregator, asn string) {
	t.Helper()
	deadline := time.After(time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		for _, stat := range agg.Snapshot() {
			if stat.Geo != nil && stat.Geo.Asnumber == asn {
				return
			}
		}
		select {
		case <-deadline:
			t.Fatalf("metadata geo %q did not patch stats: %+v", asn, agg.Snapshot())
		case <-tick.C:
		}
	}
}

func TestScheduler_AsyncMetadataIgnoresOldGenerationAfterReset(t *testing.T) {
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	bare := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("9.9.9.9")},
		RTT:     5 * time.Millisecond,
	}

	rt.agg.Update(rt.singleProbeResult(1, bare), 1)
	rt.metadataGeoInFlight["9.9.9.9"] = 0

	rt.generation = 1
	clear(rt.metadataGeoInFlight)
	clear(rt.metadataCache)
	rt.agg.Reset()
	rt.agg.Update(rt.singleProbeResult(1, bare), 1)
	rt.metadataGeoInFlight["9.9.9.9"] = 1

	rt.processMetadataResult(mtrMetadataResult{
		patch: mtrMetadataPatch{
			ip:  "9.9.9.9",
			geo: &ipgeo.IPGeoData{Asnumber: "OLD"},
		},
		kind: mtrMetadataKindGeo,
		gen:  0,
	})

	stats := rt.agg.Snapshot()
	if len(stats) != 1 {
		t.Fatalf("stats rows after old generation patch = %d, want 1", len(stats))
	}
	if stats[0].Geo != nil {
		t.Fatalf("old generation metadata should be ignored, got %+v", stats[0].Geo)
	}

	rt.processMetadataResult(mtrMetadataResult{
		patch: mtrMetadataPatch{
			ip:  "9.9.9.9",
			geo: &ipgeo.IPGeoData{Asnumber: "NEW"},
		},
		kind: mtrMetadataKindGeo,
		gen:  1,
	})

	stats = rt.agg.Snapshot()
	if stats[0].Geo == nil || stats[0].Geo.Asnumber != "NEW" {
		t.Fatalf("latest geo = %+v, want NEW", stats[0].Geo)
	}
}

func TestScheduler_ResetCancelsMetadataGeneration(t *testing.T) {
	started := make(chan struct{})
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		IsResetRequested: func() bool { return true },
		BaseConfig: Config{
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				close(started)
				time.Sleep(time.Second)
				return &ipgeo.IPGeoData{Asnumber: "STALE"}, nil
			},
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	rt.maybeLaunchMetadataLookup(mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("1.0.0.1")},
	})

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("metadata lookup did not start")
	}

	rt.handleReset()

	select {
	case stale := <-rt.metadataCh:
		t.Fatalf("stale metadata result should be dropped after reset: %+v", stale)
	case <-time.After(120 * time.Millisecond):
	}
	if len(rt.metadataGeoInFlight) != 0 || len(rt.metadataHostInFlight) != 0 {
		t.Fatalf("metadata in-flight after reset: geo=%d host=%d, want 0",
			len(rt.metadataGeoInFlight), len(rt.metadataHostInFlight))
	}
}

func TestScheduler_ResetRefreshesSourceAfterInvalidatingOldWork(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	var proberReset atomic.Bool
	prober := &mockTTLProber{
		resetFn: func() error {
			proberReset.Store(true)
			return nil
		},
	}
	var sourceGeneration atomic.Int32
	sourceGeneration.Store(1)
	var sourceCalls atomic.Int32
	var refreshCalls atomic.Int32
	resetRequested := true
	var rt *mtrSchedulerRuntime
	var oldGenerationCtx context.Context

	rt, err := newMTRSchedulerRuntime(context.Background(), prober, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		IsResetRequested: func() bool {
			requested := resetRequested
			resetRequested = false
			return requested
		},
		BaseConfig: Config{
			DN42: true,
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				sourceCalls.Add(1)
				if sourceGeneration.Load() == 1 {
					return &ipgeo.IPGeoData{Asnumber: "OLD"}, nil
				}
				return &ipgeo.IPGeoData{Asnumber: "NEW"}, nil
			},
			RefreshIPGeoSource: func() {
				refreshCalls.Add(1)
				if oldGenerationCtx.Err() == nil {
					t.Error("source refreshed before canceling the old metadata context")
				}
				if rt.generationCtx != oldGenerationCtx {
					t.Error("new metadata context published before source refresh completed")
				}
				if proberReset.Load() {
					t.Error("prober reset before source refresh")
				}
				sourceGeneration.Store(2)
			},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}
	oldGenerationCtx = rt.generationCtx
	rt.inFlight = 1
	rt.states[1].inFlightCount = 1
	rt.handleReset()

	if oldGenerationCtx.Err() == nil {
		t.Fatal("reset did not cancel the previous metadata generation")
	}
	if rt.generationCtx == oldGenerationCtx || rt.generationCtx.Err() != nil {
		t.Fatal("reset did not publish a fresh metadata context after cleanup")
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("source refresh calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&prober.resetCnt); got != 1 {
		t.Fatalf("prober reset calls = %d, want 1", got)
	}

	rt.processResult(mtrCompletedProbe{
		ttl: 1,
		gen: 0,
		result: mtrProbeResult{
			TTL:     1,
			Success: true,
			Addr:    &net.IPAddr{IP: net.ParseIP("172.20.0.4")},
			RTT:     time.Millisecond,
			Geo:     &ipgeo.IPGeoData{Asnumber: "STALE"},
		},
	})
	if stats := rt.agg.Snapshot(); len(stats) != 0 {
		t.Fatalf("old-generation probe survived reset: %+v", stats)
	}
	if got := sourceCalls.Load(); got != 0 {
		t.Fatalf("old-generation probe triggered %d source calls, want 0", got)
	}

	rt.inFlight = 1
	rt.states[1].inFlightCount = 1
	rt.processResult(mtrCompletedProbe{
		ttl: 1,
		gen: rt.generation,
		result: mtrProbeResult{
			TTL:     1,
			Success: true,
			Addr:    &net.IPAddr{IP: net.ParseIP("172.20.0.4")},
			RTT:     time.Millisecond,
		},
	})
	stats := rt.agg.Snapshot()
	if len(stats) != 1 || stats[0].Geo == nil || stats[0].Geo.Asnumber != "NEW" {
		t.Fatalf("post-reset stats = %+v, want refreshed NEW metadata", stats)
	}
	if got := sourceCalls.Load(); got != 1 {
		t.Fatalf("post-reset source calls = %d, want 1", got)
	}
}

func TestScheduler_AsyncMetadataRetriesEmptyGeoLookupImmediatelyThenStops(t *testing.T) {
	var lookupCount int32
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				atomic.AddInt32(&lookupCount, 1)
				return nil, errors.New("metadata unavailable")
			},
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	result := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("1.0.0.2")},
	}
	rt.maybeLaunchMetadataLookup(result)
	processMetadataResults(t, rt, mtrAsyncMetadataMaxRetries+1)

	if got, want := atomic.LoadInt32(&lookupCount), int32(mtrAsyncMetadataMaxRetries+1); got != want {
		t.Fatalf("lookup count = %d, want %d", got, want)
	}
	if !rt.metadataGeoRetriesExhausted("1.0.0.2") {
		t.Fatal("empty geo result should exhaust geo retries")
	}

	rt.maybeLaunchMetadataLookup(result)
	if len(rt.metadataGeoInFlight) != 0 {
		t.Fatal("exhausted geo retries should suppress later retries")
	}
	if got, want := atomic.LoadInt32(&lookupCount), int32(mtrAsyncMetadataMaxRetries+1); got != want {
		t.Fatalf("lookup count after exhaustion = %d, want %d", got, want)
	}
}

func TestScheduler_AsyncMetadataGeoRetriesAfterCooldown(t *testing.T) {
	now := time.Unix(1, 0)
	setMTRMetadataNowForTest(t, &now)

	var lookupCount int32
	failures := int32(mtrAsyncMetadataMaxRetries + 1)
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				if atomic.AddInt32(&lookupCount, 1) <= failures {
					return nil, errors.New("metadata unavailable")
				}
				return &ipgeo.IPGeoData{Asnumber: "64500"}, nil
			},
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	result := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("1.0.0.2")},
	}
	rt.agg.Update(rt.singleProbeResult(1, result), 1)
	rt.maybeLaunchMetadataLookup(result)
	processMetadataResults(t, rt, int(failures))

	rt.maybeLaunchMetadataLookup(result)
	if len(rt.metadataGeoInFlight) != 0 {
		t.Fatal("geo retries should stay suppressed during cooldown")
	}
	if got := atomic.LoadInt32(&lookupCount); got != failures {
		t.Fatalf("lookup count during cooldown = %d, want %d", got, failures)
	}

	now = now.Add(mtrAsyncMetadataRetryCooldown + time.Nanosecond)
	rt.maybeLaunchMetadataLookup(result)
	processMetadataResults(t, rt, 1)

	if got, want := atomic.LoadInt32(&lookupCount), failures+1; got != want {
		t.Fatalf("lookup count after cooldown = %d, want %d", got, want)
	}
	stats := rt.agg.Snapshot()
	if len(stats) != 1 || stats[0].Geo == nil || stats[0].Geo.Asnumber != "64500" {
		t.Fatalf("geo patch after cooldown = %+v, want ASN 64500", stats)
	}
	if rt.metadataGeoRetriesExhausted("1.0.0.2") {
		t.Fatal("successful geo retry should clear retry exhaustion")
	}
}

func TestScheduler_AsyncMetadataHostRetriesAfterCooldown(t *testing.T) {
	now := time.Unix(1, 0)
	setMTRMetadataNowForTest(t, &now)
	oldLookupPTR := lookupMTRPTR
	var lookupCount int32
	failures := int32(mtrAsyncMetadataMaxRetries + 1)
	lookupMTRPTR = func(_ context.Context, _ string, _ *util.PTRResolver) []string {
		if atomic.AddInt32(&lookupCount, 1) <= failures {
			return nil
		}
		return []string{"dns.example"}
	}
	t.Cleanup(func() {
		lookupMTRPTR = oldLookupPTR
	})

	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			RDNS:    true,
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	result := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("9.9.9.9")},
	}
	rt.agg.Update(rt.singleProbeResult(1, result), 1)
	rt.maybeLaunchMetadataLookup(result)
	processMetadataResults(t, rt, int(failures))

	rt.maybeLaunchMetadataLookup(result)
	if len(rt.metadataHostInFlight) != 0 {
		t.Fatal("host retries should stay suppressed during cooldown")
	}
	if got := atomic.LoadInt32(&lookupCount); got != failures {
		t.Fatalf("PTR lookup count during cooldown = %d, want %d", got, failures)
	}

	now = now.Add(mtrAsyncMetadataRetryCooldown + time.Nanosecond)
	rt.maybeLaunchMetadataLookup(result)
	processMetadataResults(t, rt, 1)

	if got, want := atomic.LoadInt32(&lookupCount), failures+1; got != want {
		t.Fatalf("PTR lookup count after cooldown = %d, want %d", got, want)
	}
	stats := rt.agg.Snapshot()
	if len(stats) != 1 || stats[0].Host != "dns.example" {
		t.Fatalf("host patch after cooldown = %+v, want dns.example", stats)
	}
	if rt.metadataHostRetriesExhausted("9.9.9.9") {
		t.Fatal("successful host retry should clear retry exhaustion")
	}
}

func TestScheduler_AsyncMetadataGeoRetriesAfterInitialTimeout(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	var mu sync.Mutex
	var gotTimeouts []time.Duration
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			NumMeasurements: 1,
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				mu.Lock()
				gotTimeouts = append(gotTimeouts, timeout)
				attempt := len(gotTimeouts)
				mu.Unlock()
				if attempt == 1 {
					return nil, context.DeadlineExceeded
				}
				return &ipgeo.IPGeoData{Asnumber: "64515"}, nil
			},
			Timeout: 80 * time.Millisecond,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	result := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("1.0.0.3")},
	}
	rt.agg.Update(rt.singleProbeResult(1, result), 1)
	rt.maybeLaunchMetadataLookup(result)
	select {
	case mr := <-rt.metadataCh:
		rt.processMetadataResult(mr)
	case <-time.After(time.Second):
		t.Fatal("initial metadata result did not finish")
	}
	processMetadataResults(t, rt, 1)

	mu.Lock()
	timeouts := append([]time.Duration(nil), gotTimeouts...)
	mu.Unlock()
	if len(timeouts) != 2 {
		t.Fatalf("geo timeouts = %v, want two attempts", timeouts)
	}
	firstFloor := geoTimeoutForAttempt(0)
	if timeouts[0] < firstFloor-500*time.Millisecond || timeouts[0] > firstFloor {
		t.Fatalf("first geo timeout = %s, want near %s", timeouts[0], firstFloor)
	}
	retryFloor := geoTimeoutForAttempt(1)
	if timeouts[1] < retryFloor-500*time.Millisecond || timeouts[1] > retryFloor {
		t.Fatalf("retry geo timeout = %s, want near %s", timeouts[1], retryFloor)
	}
	stats := rt.agg.Snapshot()
	if len(stats) != 1 || stats[0].Geo == nil || stats[0].Geo.Asnumber != "64515" {
		t.Fatalf("geo patch = %+v, want ASN 64515", stats)
	}
}

func TestScheduler_AsyncMetadataUsesGeoTimeoutFloor(t *testing.T) {
	if got, want := mtrMetadataLookupTimeout(mtrMetadataKindGeo, 80*time.Millisecond, 1, 0), geoTimeoutForAttempt(0); got != want {
		t.Fatalf("mtrMetadataLookupTimeout(geo, 80ms, 1, 0) = %s, want %s", got, want)
	}
	if got, want := mtrMetadataLookupTimeout(mtrMetadataKindGeo, 80*time.Millisecond, 1, 1), geoTimeoutForAttempt(1); got != want {
		t.Fatalf("mtrMetadataLookupTimeout(geo, 80ms, 1, 1) = %s, want %s", got, want)
	}
	if got, want := mtrMetadataLookupTimeout(mtrMetadataKindHost, 80*time.Millisecond, 1, 1), geoTimeoutForAttempt(0); got != want {
		t.Fatalf("mtrMetadataLookupTimeout(host, 80ms, 1, 1) = %s, want %s", got, want)
	}
	if got, want := mtrMetadataLookupTimeout(mtrMetadataKindGeo, 6*time.Second, 1, 1), 6*time.Second; got != want {
		t.Fatalf("mtrMetadataLookupTimeout(geo, 6s, 1, 1) = %s, want %s", got, want)
	}
	if got, want := mtrMetadataLookupTimeout(mtrMetadataKindGeo, 80*time.Millisecond, 2, int(^uint(0)>>1)), 12*time.Second; got != want {
		t.Fatalf("mtrMetadataLookupTimeout(geo, 80ms, 2, max int) = %s, want %s", got, want)
	}
}

func TestScheduler_AsyncMetadataGeoFailureDoesNotBlockHostPatch(t *testing.T) {
	oldLookupPTR := lookupMTRPTR
	lookupMTRPTR = func(_ context.Context, _ string, _ *util.PTRResolver) []string {
		return []string{"dns.example."}
	}
	t.Cleanup(func() {
		lookupMTRPTR = oldLookupPTR
	})

	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				return nil, errors.New("metadata unavailable")
			},
			RDNS:    true,
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	result := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("9.9.9.9")},
		RTT:     5 * time.Millisecond,
	}
	rt.agg.Update(rt.singleProbeResult(1, result), 1)
	rt.maybeLaunchMetadataLookup(result)
	processMetadataResults(t, rt, mtrAsyncMetadataMaxRetries+2)

	stats := rt.agg.Snapshot()
	if len(stats) != 1 || stats[0].Host != "dns.example" {
		t.Fatalf("host patch = %+v, want dns.example", stats)
	}
	if stats[0].Geo != nil {
		t.Fatalf("geo = %+v, want nil after geo failure", stats[0].Geo)
	}
	if !rt.metadataGeoRetriesExhausted("9.9.9.9") {
		t.Fatal("geo failure should exhaust geo retries")
	}
	if rt.metadataHostRetriesExhausted("9.9.9.9") {
		t.Fatal("geo failure should not exhaust host retries")
	}
}

func TestScheduler_AsyncMetadataHostFailureDoesNotBlockGeoPatch(t *testing.T) {
	oldLookupPTR := lookupMTRPTR
	lookupMTRPTR = func(_ context.Context, _ string, _ *util.PTRResolver) []string {
		return nil
	}
	t.Cleanup(func() {
		lookupMTRPTR = oldLookupPTR
	})

	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			RDNS: true,
			IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
				return &ipgeo.IPGeoData{Asnumber: "64514"}, nil
			},
			Timeout: time.Second,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntime error: %v", err)
	}

	result := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("9.9.9.9")},
		RTT:     5 * time.Millisecond,
	}
	rt.agg.Update(rt.singleProbeResult(1, result), 1)
	rt.maybeLaunchMetadataLookup(result)
	processMetadataResults(t, rt, mtrAsyncMetadataMaxRetries+2)

	stats := rt.agg.Snapshot()
	if len(stats) != 1 || stats[0].Geo == nil || stats[0].Geo.Asnumber != "64514" {
		t.Fatalf("geo patch = %+v, want ASN 64514", stats)
	}
	if stats[0].Host != "" {
		t.Fatalf("host = %q, want empty after host failure", stats[0].Host)
	}
	if !rt.metadataHostRetriesExhausted("9.9.9.9") {
		t.Fatal("host failure should exhaust host retries")
	}
	if rt.metadataGeoRetriesExhausted("9.9.9.9") {
		t.Fatal("host failure should not exhaust geo retries")
	}
}

func TestLookupMTRMetadataDN42BypassesRFCFilter(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	var gotQuery string
	patch := lookupMTRMetadata(&net.IPAddr{IP: net.ParseIP("10.0.0.1")}, Config{
		DN42: true,
		IPGeoSource: func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
			gotQuery = ip
			return &ipgeo.IPGeoData{Asnumber: "424242"}, nil
		},
	})
	if gotQuery != "10.0.0.1" {
		t.Fatalf("DN42 geo query = %q, want raw private IP", gotQuery)
	}
	if patch.geo == nil || patch.geo.Asnumber != "424242" {
		t.Fatalf("DN42 metadata geo = %+v, want DN42 result", patch.geo)
	}
}

func TestScheduler_AsyncMetadataNaturalCompletionUsesBoundedContext(t *testing.T) {
	ClearCaches()
	t.Cleanup(ClearCaches)

	var lookupCount atomic.Int32
	slowSource := func(ip string, timeout time.Duration, lang string, maptrace bool) (*ipgeo.IPGeoData, error) {
		if lookupCount.Add(1) == 1 {
			time.Sleep(timeout)
			return nil, context.DeadlineExceeded
		}
		return &ipgeo.IPGeoData{Asnumber: "64514"}, nil
	}
	descriptor := geoCacheTestDescriptor(slowSource)
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("4.4.4.4")},
				RTT:     5 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()
	start := time.Now()
	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          1,
		HopInterval:      time.Millisecond,
		MaxPerHop:        1,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
		FillGeo:          true,
		AsyncMetadata:    true,
		BaseConfig: Config{
			NumMeasurements: 1,
			IPGeoSource:     slowSource,
			IPGeoDescriptor: func() ipgeo.SourceDescriptor { return descriptor },
			Timeout:         80 * time.Millisecond,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("runMTRScheduler error: %v", err)
	}

	elapsed := time.Since(start)
	floor := geoTimeoutForAttempt(0)
	if elapsed < floor-500*time.Millisecond {
		t.Fatalf("runMTRScheduler elapsed = %s, want metadata timeout floor near %s", elapsed, floor)
	}
	if elapsed > floor+2*time.Second {
		t.Fatalf("runMTRScheduler elapsed = %s, want async metadata bounded near first timeout and immediate retry", elapsed)
	}
	if got := lookupCount.Load(); got != 2 {
		t.Fatalf("geo lookup count = %d, want one timed-out attempt and one successful retry", got)
	}
	stats := agg.Snapshot()
	if len(stats) != 1 || stats[0].Geo == nil || stats[0].Geo.Asnumber != "64514" {
		t.Fatalf("final metadata = %+v, want successful retry before natural completion", stats)
	}
}

// ---------------------------------------------------------------------------
// End-to-end: raw record count matches aggregator Snt under error budget
// ---------------------------------------------------------------------------

func TestScheduler_RawRecordCountMatchesAggSnt_ErrorBudget(t *testing.T) {
	// Simulate a mix of successes and persistent errors across 2 TTLs.
	// TTL 1: always succeeds. TTL 2: always errors.
	// With MaxPerHop=3 and MaxConsecErrors=2, both TTLs should complete
	// and the raw callback count per TTL must equal the aggregator Snt.

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 1 {
				return mtrProbeResult{
					TTL:     1,
					Success: true,
					Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
					RTT:     5 * time.Millisecond,
				}, nil
			}
			return mtrProbeResult{TTL: 2}, errors.New("persistent failure")
		},
	}

	agg := NewMTRAggregator()

	var mu sync.Mutex
	rawCountByTTL := map[int]int{}

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          2,
		HopInterval:      time.Millisecond,
		MaxPerHop:        3,
		MaxConsecErrors:  2,
		ParallelRequests: 1,
		ProgressThrottle: time.Millisecond,
	}, nil, func(result mtrProbeResult, _ int, _ time.Time) {
		mu.Lock()
		rawCountByTTL[result.TTL]++
		mu.Unlock()
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
	}

	mu.Lock()
	defer mu.Unlock()

	for ttl := 1; ttl <= 2; ttl++ {
		rawCount := rawCountByTTL[ttl]
		snt := sntByTTL[ttl]
		if rawCount != snt {
			t.Errorf("TTL %d: raw callback count (%d) != aggregator Snt (%d)",
				ttl, rawCount, snt)
		}
		if snt != 3 {
			t.Errorf("TTL %d: expected Snt=3, got %d", ttl, snt)
		}
	}
}

// ---------------------------------------------------------------------------
// RDNS-only: IPGeoSource=nil && RDNS=true enters fetchIPData path
// ---------------------------------------------------------------------------

func TestBuildMTRRawRecordFromProbe_RDNSOnlyPath(t *testing.T) {
	// With IPGeoSource=nil and RDNS=true, the function should enter the
	// fetchIPData path (not skip it). We use 127.0.0.1 which typically
	// resolves to "localhost" via PTR. Even if RDNS fails in CI, the test
	// verifies the code path doesn't panic and the record is well-formed.
	pr := mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: net.ParseIP("127.0.0.1")},
		RTT:     1 * time.Millisecond,
	}

	rec := buildMTRRawRecordFromProbe(1, pr, Config{
		RDNS:        true,
		IPGeoSource: nil, // no geo source — only RDNS
		Lang:        "en",
	})

	// Basic sanity: record must have IP and RTT regardless.
	if rec.IP != "127.0.0.1" {
		t.Errorf("expected IP='127.0.0.1', got %q", rec.IP)
	}
	if rec.RTTMs <= 0 {
		t.Errorf("expected positive RTTMs, got %f", rec.RTTMs)
	}
	// Geo fields should be empty (no IPGeoSource).
	if rec.ASN != "" {
		t.Errorf("expected empty ASN with no geo source, got %q", rec.ASN)
	}
	// Host may or may not be set depending on system RDNS for 127.0.0.1.
	// The key assertion is that we reached here without panic/skip.
	t.Logf("RDNS-only path: Host=%q (may vary by system)", rec.Host)
}

// ---------------------------------------------------------------------------
// Destination folding tests
// ---------------------------------------------------------------------------

func TestScheduler_HigherTTLDestinationRepliesDiscarded(t *testing.T) {
	// Destination is at TTL 3. Higher TTLs also return the destination IP
	// but with a small delay, ensuring TTL 3's result is processed first
	// (setting knownFinalTTL=3). The delayed higher-TTL probes are now
	// DISCARDED — not folded into TTL 3.
	dstIP := net.ParseIP("10.0.0.99")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl > 3 {
				// Higher TTLs return destination but after a delay,
				// so TTL 3's result is processed first.
				time.Sleep(30 * time.Millisecond)
				return mtrProbeResult{
					TTL:      ttl,
					Success:  true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      time.Duration(ttl) * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl == 3 {
				return mtrProbeResult{
					TTL:      ttl,
					Success:  true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      time.Duration(ttl) * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
				RTT:     time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	var mu sync.Mutex
	probeByTTL := map[int]int{}

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          6,
		HopInterval:      time.Millisecond,
		MaxPerHop:        3,
		ParallelRequests: 6, // enough to launch TTLs 1-6 simultaneously
		ProgressThrottle: time.Millisecond,
	}, nil, func(result mtrProbeResult, _ int, _ time.Time) {
		mu.Lock()
		probeByTTL[result.TTL]++
		mu.Unlock()
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
	}

	// TTL 3 (finalTTL) should have ONLY its own probes — Snt == MaxPerHop (no fold)
	if sntByTTL[3] != 3 {
		t.Errorf("TTL 3 (final): expected Snt == 3 (own probes only, no fold), got %d", sntByTTL[3])
	}

	// TTLs above final should NOT appear in aggregator (discarded)
	for ttl := 4; ttl <= 6; ttl++ {
		if sntByTTL[ttl] > 0 {
			t.Errorf("TTL %d: expected Snt=0 (discarded), got %d", ttl, sntByTTL[ttl])
		}
	}

	// onProbe callbacks must NOT fire for discarded higher-TTL results
	mu.Lock()
	defer mu.Unlock()
	for ttl := 4; ttl <= 6; ttl++ {
		if probeByTTL[ttl] > 0 {
			t.Errorf("onProbe: TTL %d should have 0 callbacks (discarded), got %d", ttl, probeByTTL[ttl])
		}
	}
	// Also verify that NO folded callbacks appeared at TTL 3 from higher-TTL probes:
	// TTL 3's callback count must equal its Snt.
	if probeByTTL[3] != sntByTTL[3] {
		t.Errorf("onProbe: TTL 3 callback count (%d) != Snt (%d); suggests folded callbacks leaked", probeByTTL[3], sntByTTL[3])
	}
}

func TestScheduler_DiscardedDestinationRepliesCannotExceedMaxPerHop(t *testing.T) {
	// With discard semantics, higher TTL destination replies are discarded
	// entirely, so they can never push finalTTL's Snt above MaxPerHop.
	dstIP := net.ParseIP("10.0.0.99")

	var probeCount int32
	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			atomic.AddInt32(&probeCount, 1)
			if ttl >= 2 {
				// All TTLs >= 2 hit destination
				return mtrProbeResult{
					TTL:      ttl,
					Success:  true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      5 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
				RTT:     1 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          10,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2, // strict cap
		ParallelRequests: 10,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	for _, s := range stats {
		if s.TTL == 2 {
			// TTL 2 is the finalTTL; higher TTL destination replies are
			// discarded entirely, so Snt must equal exactly MaxPerHop
			// (only own probes counted).
			if s.Snt > 2 {
				t.Errorf("TTL 2 (final): Snt=%d exceeds MaxPerHop=2 (discard violation)", s.Snt)
			}
		}
	}

	// Verify no higher TTLs have stats in the aggregator
	for _, s := range stats {
		if s.TTL > 2 && s.IP == dstIP.String() {
			t.Errorf("TTL %d: should not have dst-ip stats (discarded), got Snt=%d", s.TTL, s.Snt)
		}
	}
}

func TestScheduler_NonDestinationRepliesOnDisabledHigherTTLDiscarded(t *testing.T) {
	// If a higher TTL (after being disabled) returns a non-destination IP,
	// that reply should be silently discarded — not folded, not recorded.
	// Higher TTLs are delayed so TTL 3 (destination) is processed first.
	dstIP := net.ParseIP("10.0.0.99")

	var mu sync.Mutex
	var probeResults []mtrProbeResult

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 3 {
				// TTL 3 is destination — returns quickly
				return mtrProbeResult{
					TTL:      ttl,
					Success:  true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      5 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl > 3 {
				// Higher TTLs return a non-destination intermediate IP
				// after a delay, so they arrive after TTL 3 sets disabled.
				time.Sleep(30 * time.Millisecond)
				return mtrProbeResult{
					TTL:     ttl,
					Success: true,
					Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.50")},
					RTT:     3 * time.Millisecond,
				}, nil
			}
			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0." + fmt.Sprintf("%d", ttl))},
				RTT:     time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          6,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		ParallelRequests: 6, // all TTLs may launch before destination detected
		ProgressThrottle: time.Millisecond,
	}, nil, func(result mtrProbeResult, _ int, _ time.Time) {
		mu.Lock()
		probeResults = append(probeResults, result)
		mu.Unlock()
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Non-destination replies from disabled TTLs (4, 5, 6) with IP 10.0.0.50
	// should have been discarded. Check that the aggregator has no entries
	// for TTLs > 3 with the intermediate IP.
	stats := agg.Snapshot()
	for _, s := range stats {
		if s.TTL > 3 && s.IP == "10.0.0.50" {
			t.Errorf("TTL %d: non-destination reply (10.0.0.50) should have been discarded, but appeared in aggregator", s.TTL)
		}
	}
}

func TestScheduler_FinalTTLLowered_MigratesStatsToNewFinal(t *testing.T) {
	// Scenario: higher TTL (12) returns destination first, establishing
	// knownFinalTTL=12. Then a lower TTL (7) returns destination, lowering
	// knownFinalTTL to 7. The stats already recorded at TTL 12 must be
	// migrated to TTL 7 — no ghost row at TTL 12 should remain.
	dstIP := net.ParseIP("10.0.0.99")

	var mu sync.Mutex
	callOrder := map[int]int{} // ttl → order of first return
	var callSeq int32

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			mu.Lock()
			if callOrder[ttl] == 0 {
				callOrder[ttl] = int(atomic.AddInt32(&callSeq, 1))
			}
			mu.Unlock()

			if ttl == 12 {
				// TTL 12 returns destination quickly
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      3 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl == 7 {
				// TTL 7 returns destination after a delay,
				// ensuring TTL 12 is processed first.
				time.Sleep(50 * time.Millisecond)
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      5 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			// Intermediate hops
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr: &net.IPAddr{IP: net.ParseIP("10.0.0." + fmt.Sprintf("%d", ttl))},
				RTT:  time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          15,
		HopInterval:      time.Millisecond,
		MaxPerHop:        3,
		ParallelRequests: 15,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	ipByTTL := map[int]string{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
		ipByTTL[s.TTL] = s.IP
	}

	// TTL 12 should have NO stats — cleared when finalTTL lowered to 7
	if sntByTTL[12] > 0 {
		t.Errorf("TTL 12 should have 0 stats after clearing, got Snt=%d (ghost row!)", sntByTTL[12])
	}

	// TTL 7 (new final) should have stats (its own probes only)
	if sntByTTL[7] < 3 {
		t.Errorf("TTL 7 (final): expected Snt >= 3, got %d", sntByTTL[7])
	}

	// Only one row should have the destination IP
	dstIPRows := 0
	for _, s := range stats {
		if s.IP == "10.0.0.99" {
			dstIPRows++
			if s.TTL != 7 {
				t.Errorf("destination IP found at TTL %d, expected only at TTL 7", s.TTL)
			}
		}
	}
	if dstIPRows == 0 {
		t.Error("expected at least one row with destination IP")
	}
	if dstIPRows > 1 {
		t.Errorf("expected exactly 1 dst-ip row (at TTL 7), got %d (duplicate!)", dstIPRows)
	}
}

func TestScheduler_FinalTTLLowered_ChainMigration(t *testing.T) {
	// Chain scenario: TTL 12 → final. Then TTL 9 → final (migrates 12→9).
	// Then TTL 7 → final (migrates 9→7). All stats end up at TTL 7.
	dstIP := net.ParseIP("10.0.0.99")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 12 {
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      3 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl == 9 {
				time.Sleep(30 * time.Millisecond)
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      4 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl == 7 {
				time.Sleep(60 * time.Millisecond)
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      5 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr: &net.IPAddr{IP: net.ParseIP("10.0.0." + fmt.Sprintf("%d", ttl))},
				RTT:  time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          15,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		ParallelRequests: 15,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	for _, s := range stats {
		if s.IP == "10.0.0.99" && s.TTL != 7 {
			t.Errorf("destination IP at TTL %d, expected only at TTL 7 after chain lowering", s.TTL)
		}
	}

	// TTLs 9 and 12 should not have dst-ip stats (cleared during lowering)
	for _, s := range stats {
		if (s.TTL == 9 || s.TTL == 12) && s.IP == "10.0.0.99" {
			t.Errorf("TTL %d: ghost row with dst-ip after chain lowering", s.TTL)
		}
	}
}

// ---------------------------------------------------------------------------
// New regression tests: discard over-final destination replies
// ---------------------------------------------------------------------------

func TestScheduler_LateHigherTTLDestinationReply_Discarded_NoSntBump(t *testing.T) {
	// Scheduler dispatches multiple TTLs concurrently.
	// TTL 3 hits destination first → sets knownFinalTTL=3 and disables >3.
	// Later: originTTL=5 returns destination reply (late) → MUST be discarded.
	dstIP := net.ParseIP("10.0.0.99")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 3 {
				// Destination — returns fast
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      3 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl == 5 {
				// Late destination reply — delayed so TTL 3 is processed first
				time.Sleep(40 * time.Millisecond)
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      8 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr: &net.IPAddr{IP: net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))},
				RTT:  time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	var mu sync.Mutex
	var callbackCount int
	callbackByTTL := make(map[int]int)

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          6,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		ParallelRequests: 6,
		ProgressThrottle: time.Millisecond,
	}, nil, func(result mtrProbeResult, _ int, _ time.Time) {
		mu.Lock()
		callbackCount++
		callbackByTTL[result.TTL]++
		mu.Unlock()
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
	}

	// Final hop TTL 3 should have exactly MaxPerHop (2) Snt — no bump from TTL 5
	if sntByTTL[3] != 2 {
		t.Errorf("TTL 3 (final): expected Snt=2 (MaxPerHop, own probes only), got %d", sntByTTL[3])
	}

	// TTL 5 should have 0 Snt — discarded
	if sntByTTL[5] > 0 {
		t.Errorf("TTL 5: expected Snt=0 (discarded late dst reply), got %d", sntByTTL[5])
	}

	// The delayed over-boundary result must not emit a callback. Other higher
	// TTL callbacks may have been emitted before the destination edge became
	// known; the subsequent path_end update tells streaming consumers to filter
	// them and the sticky destination clears them from the final snapshot.
	mu.Lock()
	if callbackByTTL[5] != 0 {
		t.Errorf("TTL 5 emitted %d callbacks after the path edge was known", callbackByTTL[5])
	}
	if callbackCount < sntByTTL[1]+sntByTTL[2]+sntByTTL[3] {
		t.Errorf("callback count (%d) is below retained Snt", callbackCount)
	}
	mu.Unlock()
}

func TestScheduler_DiscardedOverFinal_DoesNotEmitOnProbe(t *testing.T) {
	// Provide onProbe hook that appends all records.
	// Trigger late over-final destination reply.
	// Assert no record appended for discarded result.
	dstIP := net.ParseIP("10.0.0.99")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 2 {
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      5 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl > 2 {
				time.Sleep(30 * time.Millisecond)
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      10 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr: &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
				RTT:  1 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	var mu sync.Mutex
	var records []MTRProbeEvent
	onProbe := mtrProbeCallbackFromOptions(MTROptions{
		OnProbe: func(event MTRProbeEvent) {
			mu.Lock()
			records = append(records, event)
			mu.Unlock()
		},
	})

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          5,
		HopInterval:      time.Millisecond,
		MaxPerHop:        2,
		ParallelRequests: 5,
		ProgressThrottle: time.Millisecond,
	}, nil, onProbe)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	// No record should have TTL > 2 (all discarded)
	for i, r := range records {
		if r.TTL > 2 {
			t.Errorf("record[%d]: TTL %d should not have been emitted (discarded over-final)", i, r.TTL)
		}
	}

	// Record count must match aggregator Snt sum
	stats := agg.Snapshot()
	totalSnt := 0
	for _, s := range stats {
		totalSnt += s.Snt
	}
	if len(records) != totalSnt {
		t.Errorf("record count (%d) != total Snt (%d); 1:1 onProbe/Snt invariant violated", len(records), totalSnt)
	}
}

func TestScheduler_FinalTTLLowering_Chain_WithMaxPerHop_NoGhostRow_StableStats(t *testing.T) {
	// Construct deterministic RTT samples with chain lowering:
	// Provisional final at TTL 12 → lowered to 9 → lowered to 7.
	// MaxPerHop=3 (small). Verify no ghost rows, stats stable.
	dstIP := net.ParseIP("10.0.0.99")

	// RTT values for deterministic stat validation
	rttMap := map[int][]time.Duration{
		7:  {5 * time.Millisecond, 6 * time.Millisecond, 7 * time.Millisecond},
		9:  {10 * time.Millisecond, 11 * time.Millisecond},
		12: {20 * time.Millisecond},
	}
	var mu sync.Mutex
	callCountByTTL := map[int]int{}

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			mu.Lock()
			callCountByTTL[ttl]++
			n := callCountByTTL[ttl]
			mu.Unlock()

			if ttl == 12 {
				// First to return destination
				rtt := 20 * time.Millisecond
				if n <= len(rttMap[12]) {
					rtt = rttMap[12][n-1]
				}
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      rtt,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl == 9 {
				time.Sleep(30 * time.Millisecond)
				rtt := 11 * time.Millisecond
				if n <= len(rttMap[9]) {
					rtt = rttMap[9][n-1]
				}
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      rtt,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl == 7 {
				time.Sleep(60 * time.Millisecond)
				rtt := 7 * time.Millisecond
				if n <= len(rttMap[7]) {
					rtt = rttMap[7][n-1]
				}
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      rtt,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr: &net.IPAddr{IP: net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))},
				RTT:  time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          15,
		HopInterval:      time.Millisecond,
		MaxPerHop:        3,
		ParallelRequests: 15,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	ipByTTL := map[int]string{}
	var finalHopStat *MTRHopStat
	for i, s := range stats {
		sntByTTL[s.TTL] = s.Snt
		ipByTTL[s.TTL] = s.IP
		if s.TTL == 7 && s.IP == dstIP.String() {
			finalHopStat = &stats[i]
		}
	}

	// No ghost rows at TTL 12 or 9 with destination IP
	for _, ttl := range []int{12, 9} {
		if ipByTTL[ttl] == dstIP.String() {
			t.Errorf("TTL %d: ghost row with dst-ip after chain migration", ttl)
		}
	}

	// Final hop is TTL 7
	if finalHopStat == nil {
		t.Fatal("expected final hop at TTL 7 with destination IP")
	}

	// Snt <= MaxPerHop
	if finalHopStat.Snt > 3 {
		t.Errorf("TTL 7 (final): Snt=%d exceeds MaxPerHop=3", finalHopStat.Snt)
	}

	// Snt must be > 0 (at least the migrated + own)
	if finalHopStat.Snt == 0 {
		t.Error("TTL 7 (final): Snt=0, expected > 0 after chain lowering")
	}

	// Avg should be reasonable (> 0 and not NaN)
	if finalHopStat.Avg <= 0 {
		t.Errorf("TTL 7 (final): Avg=%f, expected > 0 (stable stats)", finalHopStat.Avg)
	}

	// StDev should be non-negative
	if finalHopStat.StDev < 0 {
		t.Errorf("TTL 7 (final): StDev=%f, expected >= 0 (stable stats)", finalHopStat.StDev)
	}

	// Destination IP should appear exactly once across all stats rows
	dstIPCount := 0
	for _, s := range stats {
		if s.IP == dstIP.String() {
			dstIPCount++
			if s.TTL != 7 {
				t.Errorf("destination IP found at TTL %d, expected only at TTL 7", s.TTL)
			}
		}
	}
	if dstIPCount != 1 {
		t.Errorf("expected exactly 1 row with dst-ip (at TTL 7), got %d", dstIPCount)
	}
}

// ---------------------------------------------------------------------------
// Regression: final hop Snt must NOT exceed other hops
// ---------------------------------------------------------------------------

func TestScheduler_FinalHopSntNotInflated_NoLowering(t *testing.T) {
	// Simple case: destination is at TTL 5, no lowering occurs.
	// All active TTLs should have equal Snt after completion.
	dstIP := net.ParseIP("10.0.0.99")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 5 {
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      5 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr: &net.IPAddr{IP: net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))},
				RTT:  time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          30,
		HopInterval:      time.Millisecond,
		MaxPerHop:        5,
		ParallelRequests: 30,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
	}

	// All active TTLs (1-5) should have exactly MaxPerHop Snt
	for ttl := 1; ttl <= 5; ttl++ {
		if sntByTTL[ttl] != 5 {
			t.Errorf("TTL %d: Snt=%d, expected 5 (MaxPerHop)", ttl, sntByTTL[ttl])
		}
	}
}

func TestScheduler_FinalHopSntNotInflated_WithLowering(t *testing.T) {
	// Lowering scenario: TTL 8 hits destination first, then TTL 5 lowers it.
	// After completion, TTL 5 (final) should have Snt == MaxPerHop, same as
	// other hops — NOT inflated by migrated data from TTL 8.
	dstIP := net.ParseIP("10.0.0.99")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			if ttl == 8 {
				// Returns destination quickly (discovered first as provisional final)
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      3 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			if ttl == 5 {
				// Real final — returns after delay so TTL 8 is processed first
				time.Sleep(30 * time.Millisecond)
				return mtrProbeResult{
					TTL: ttl, Success: true,
					Addr:     &net.IPAddr{IP: dstIP},
					RTT:      5 * time.Millisecond,
					Response: &MTRProbeResponse{Kind: MTRResponseDestination},
				}, nil
			}
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr: &net.IPAddr{IP: net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))},
				RTT:  time.Duration(ttl) * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          15,
		HopInterval:      time.Millisecond,
		MaxPerHop:        4,
		ParallelRequests: 15,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
	}

	// All active TTLs (1-5) should have exactly MaxPerHop Snt
	for ttl := 1; ttl <= 5; ttl++ {
		if sntByTTL[ttl] != 4 {
			t.Errorf("TTL %d: Snt=%d, expected 4 (MaxPerHop, no inflation)", ttl, sntByTTL[ttl])
		}
	}

	// Old provisional final (TTL 8) should have NO data (cleared, not migrated)
	if sntByTTL[8] > 0 {
		t.Errorf("TTL 8 (old provisional final): Snt=%d, expected 0 (cleared)", sntByTTL[8])
	}
}

// ---------------------------------------------------------------------------
// Multi in-flight per hop: high-loss hops should accumulate Snt equally
// ---------------------------------------------------------------------------

func TestScheduler_SaturatedCapacitySharesProbesAcrossReadyHops(t *testing.T) {
	prober := &mockTTLProber{}
	workers := newMTRWorkerSession(t.Context())
	defer workers.shutdown(func() { _ = prober.Close() })
	rt, err := newMTRSchedulerRuntimeWithSession(workers, prober, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:          5,
		MaxHops:           8,
		HopInterval:       time.Second,
		MaxInFlightPerHop: 3,
		ParallelRequests:  2,
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntimeWithSession returned error: %v", err)
	}

	rt.scheduleReady()
	for launched := rt.inFlight; launched < 12; launched++ {
		select {
		case completed := <-rt.resultCh:
			rt.processResult(completed)
		case <-time.After(time.Second):
			t.Fatal("probe did not finish")
		}
		// All hops become due while the previous probes occupy the global slots.
		for ttl := rt.beginHop; ttl <= rt.maxHops; ttl++ {
			rt.states[ttl].nextAt = time.Time{}
		}
		rt.scheduleReady()
		if got := rt.inFlight; got != rt.parallelism {
			t.Fatalf("in-flight probes = %d, want %d", got, rt.parallelism)
		}
	}

	for ttl := rt.beginHop; ttl <= rt.maxHops; ttl++ {
		state := rt.states[ttl]
		if got := state.completed + state.inFlightCount; got != 3 {
			t.Errorf("TTL %d: dispatched probes = %d, want 3 under saturated capacity", ttl, got)
		}
	}
}

func TestScheduler_SchedulingContinuesAfterDestinationBoundsShrink(t *testing.T) {
	prober := &mockTTLProber{}
	workers := newMTRWorkerSession(t.Context())
	defer workers.shutdown(func() { _ = prober.Close() })
	rt, err := newMTRSchedulerRuntimeWithSession(workers, prober, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:         5,
		MaxHops:          8,
		HopInterval:      time.Second,
		ParallelRequests: 2,
	}, nil, nil)
	if err != nil {
		t.Fatalf("newMTRSchedulerRuntimeWithSession returned error: %v", err)
	}

	rt.scheduleReady()
	for range 2 {
		select {
		case completed := <-rt.resultCh:
			rt.processResult(completed)
		case <-time.After(time.Second):
			t.Fatal("probe did not finish")
		}
	}
	rt.observeProbeResponse(5, &MTRProbeResponse{Kind: MTRResponseDestination})
	rt.states[5].nextAt = time.Time{}
	rt.scheduleReady()
	if got := rt.states[5].inFlightCount; got != 1 {
		t.Fatalf("destination in-flight probes = %d, want 1 after the active TTL range shrinks", got)
	}
	for ttl := 6; ttl <= rt.maxHops; ttl++ {
		if got := rt.states[ttl].inFlightCount; got != 0 {
			t.Errorf("disabled TTL %d: in-flight probes = %d, want 0", ttl, got)
		}
	}
}

func TestScheduler_MultiInFlightPerHop_HighLossEqualSnt(t *testing.T) {
	// This test reproduces the original bug: when each TTL allows only 1
	// in-flight probe and nextAt is based on completion time, a TTL with
	// high packet loss (simulated by long timeout) accumulates Snt much
	// slower than a low-loss TTL.
	//
	// With the multi-in-flight fix (inFlightCount counter + nextAt based on
	// launch time), all TTLs should complete with equal Snt = MaxPerHop.
	dstIP := net.ParseIP("10.0.0.5")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			// TTL 1: fast responder (no loss)
			// TTL 2: 80% loss (simulated as 80% of probes sleeping 200ms = "timeout")
			// TTL 3: destination, fast
			ip := net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))
			var response *MTRProbeResponse
			if ttl == 3 {
				ip = dstIP
				response = &MTRProbeResponse{Kind: MTRResponseDestination}
			}

			if ttl == 2 {
				// Simulate high RTT / timeout — takes longer than other hops.
				// With multi-in-flight, the scheduler should still keep up.
				time.Sleep(50 * time.Millisecond)
			}

			return mtrProbeResult{
				TTL:      ttl,
				Success:  true,
				Addr:     &net.IPAddr{IP: ip},
				RTT:      5 * time.Millisecond,
				Response: response,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:          1,
		MaxHops:           30,
		HopInterval:       10 * time.Millisecond,
		MaxPerHop:         10,
		MaxInFlightPerHop: 3,
		ParallelRequests:  30,
		ProgressThrottle:  time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
	}

	// All active TTLs should have exactly MaxPerHop probes
	for ttl := 1; ttl <= 3; ttl++ {
		if sntByTTL[ttl] != 10 {
			t.Errorf("TTL %d: Snt=%d, expected 10 (MaxPerHop)", ttl, sntByTTL[ttl])
		}
	}
}

func TestScheduler_MultiInFlightPerHop_TimeoutHopsKeepUp(t *testing.T) {
	// Simulate real packet loss: some probes return quickly (RTT), others
	// "time out" by sleeping the full timeout duration. With multi-in-flight,
	// the slow (timed-out) hop should still reach MaxPerHop because the
	// scheduler launches new probes while old ones are still in-flight.
	dstIP := net.ParseIP("10.0.0.10")

	var ttl2Calls int32

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			ip := net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))
			var response *MTRProbeResponse
			if ttl == 5 {
				ip = dstIP
				response = &MTRProbeResponse{Kind: MTRResponseDestination}
			}

			if ttl == 3 {
				// 50% of probes "time out" (take a long time)
				n := atomic.AddInt32(&ttl2Calls, 1)
				if n%2 == 0 {
					time.Sleep(100 * time.Millisecond) // "timeout"
					// Return as no-reply (timeout)
					return mtrProbeResult{TTL: ttl}, nil
				}
			}

			return mtrProbeResult{
				TTL:      ttl,
				Success:  true,
				Addr:     &net.IPAddr{IP: ip},
				RTT:      2 * time.Millisecond,
				Response: response,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:          1,
		MaxHops:           30,
		HopInterval:       10 * time.Millisecond,
		MaxPerHop:         6,
		MaxInFlightPerHop: 3,
		ParallelRequests:  30,
		ProgressThrottle:  time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
	}

	// All TTLs should complete with MaxPerHop probes
	for ttl := 1; ttl <= 5; ttl++ {
		if sntByTTL[ttl] != 6 {
			t.Errorf("TTL %d: Snt=%d, expected 6 (MaxPerHop)", ttl, sntByTTL[ttl])
		}
	}
}

func TestScheduler_NextAtBasedOnLaunchTime(t *testing.T) {
	// Verify that the scheduler doesn't wait for probe completion to set nextAt.
	// If a probe takes 200ms and hopInterval is 10ms, a second probe for the same
	// TTL should launch ~10ms after the first (not 210ms after).
	var launches []time.Time
	var mu sync.Mutex

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			mu.Lock()
			launches = append(launches, time.Now())
			mu.Unlock()

			// Simulate slow probe (timeout-like)
			time.Sleep(200 * time.Millisecond)

			return mtrProbeResult{
				TTL:     ttl,
				Success: true,
				Addr:    &net.IPAddr{IP: net.ParseIP("10.0.0.1")},
				RTT:     200 * time.Millisecond,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:          1,
		MaxHops:           1,
		HopInterval:       50 * time.Millisecond,
		MaxPerHop:         3,
		MaxInFlightPerHop: 3,
		ParallelRequests:  10,
		ProgressThrottle:  time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(launches) < 3 {
		t.Fatalf("expected 3 launches, got %d", len(launches))
	}

	// With launch-based nextAt and hopInterval=50ms, launches 2 and 3 should
	// start ~50ms and ~100ms after launch 1 respectively, NOT 250ms and 500ms
	// (which would be the case with completion-based nextAt).
	for i := 1; i < len(launches); i++ {
		gap := launches[i].Sub(launches[i-1])
		// Allow generous tolerance (50ms interval + scheduling jitter up to 50ms)
		if gap > 150*time.Millisecond {
			t.Errorf("gap between launch %d and %d: %v (expected < 150ms with launch-based nextAt)",
				i-1, i, gap)
		}
	}
}

func TestScheduler_MaxPerHopRespectedWithMultiInFlight(t *testing.T) {
	// Ensure that with multiple in-flight probes per hop, we never exceed
	// MaxPerHop in the final Snt count. The scheduler should stop launching
	// when completed + inFlightCount >= MaxPerHop.
	dstIP := net.ParseIP("10.0.0.3")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			// All probes take some time to complete
			time.Sleep(30 * time.Millisecond)

			ip := net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))
			var response *MTRProbeResponse
			if ttl == 3 {
				ip = dstIP
				response = &MTRProbeResponse{Kind: MTRResponseDestination}
			}
			return mtrProbeResult{
				TTL:      ttl,
				Success:  true,
				Addr:     &net.IPAddr{IP: ip},
				RTT:      5 * time.Millisecond,
				Response: response,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:          1,
		MaxHops:           30,
		HopInterval:       5 * time.Millisecond,
		MaxPerHop:         4,
		MaxInFlightPerHop: 5, // higher than MaxPerHop to test the guard
		ParallelRequests:  30,
		ProgressThrottle:  time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	for _, s := range stats {
		if s.TTL >= 1 && s.TTL <= 3 {
			if s.Snt > 4 {
				t.Errorf("TTL %d: Snt=%d exceeds MaxPerHop=4", s.TTL, s.Snt)
			}
			if s.Snt != 4 {
				t.Errorf("TTL %d: Snt=%d, expected exactly 4 (MaxPerHop)", s.TTL, s.Snt)
			}
		}
	}
}

func TestScheduler_SingleInFlightPerHopConfig(t *testing.T) {
	// When MaxInFlightPerHop=1, behavior should match the old single-inflight
	// mode (for backward compatibility verification). The test just ensures
	// completion without error.
	dstIP := net.ParseIP("10.0.0.3")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			ip := net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))
			var response *MTRProbeResponse
			if ttl == 3 {
				ip = dstIP
				response = &MTRProbeResponse{Kind: MTRResponseDestination}
			}
			return mtrProbeResult{
				TTL:      ttl,
				Success:  true,
				Addr:     &net.IPAddr{IP: ip},
				RTT:      1 * time.Millisecond,
				Response: response,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:          1,
		MaxHops:           30,
		HopInterval:       time.Millisecond,
		MaxPerHop:         3,
		MaxInFlightPerHop: 1, // explicit single in-flight
		ParallelRequests:  5,
		ProgressThrottle:  time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	for _, s := range stats {
		if s.TTL >= 1 && s.TTL <= 3 && s.Snt != 3 {
			t.Errorf("TTL %d: Snt=%d, expected 3", s.TTL, s.Snt)
		}
	}
}

func TestScheduler_DynamicMaxInFlightPerHop(t *testing.T) {
	// Verify that when MaxInFlightPerHop is not explicitly set, the scheduler
	// computes it as ceil(timeout / hopInterval) + 1. With a large timeout
	// relative to hopInterval, the dynamic value should be high enough that
	// even fully-timing-out hops keep up with fast hops.
	//
	// Setup: timeout=500ms, hopInterval=50ms → dynamic = ceil(500/50)+1 = 11.
	// TTL 2 always "times out" (sleeps 500ms); TTL 1,3 are fast.
	// MaxPerHop=8: with dynamic=11, all 8 probes for TTL 2 can be in-flight
	// simultaneously, so TTL 2 completes at roughly the same wall-clock as
	// the fast hops.
	dstIP := net.ParseIP("10.0.0.3")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			ip := net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))
			var response *MTRProbeResponse
			if ttl == 3 {
				ip = dstIP
				response = &MTRProbeResponse{Kind: MTRResponseDestination}
			}
			if ttl == 2 {
				time.Sleep(500 * time.Millisecond) // full "timeout"
			}
			return mtrProbeResult{
				TTL:      ttl,
				Success:  true,
				Addr:     &net.IPAddr{IP: ip},
				RTT:      2 * time.Millisecond,
				Response: response,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          30,
		HopInterval:      50 * time.Millisecond,
		Timeout:          500 * time.Millisecond, // → dynamic maxInFlightPerHop = 11
		MaxPerHop:        8,
		ParallelRequests: 30,
		ProgressThrottle: time.Millisecond,
		// MaxInFlightPerHop intentionally 0 → dynamic
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	sntByTTL := map[int]int{}
	for _, s := range stats {
		sntByTTL[s.TTL] = s.Snt
	}

	for ttl := 1; ttl <= 3; ttl++ {
		if sntByTTL[ttl] != 8 {
			t.Errorf("TTL %d: Snt=%d, expected 8 (MaxPerHop)", ttl, sntByTTL[ttl])
		}
	}
}

func TestScheduler_DynamicMaxInFlightPerHop_SmallTimeout(t *testing.T) {
	// With timeout < hopInterval, dynamic = ceil(t/h)+1 = 1+1 = 2, not 1.
	// This ensures at least 2 slots so pipelining still works.
	dstIP := net.ParseIP("10.0.0.2")

	prober := &mockTTLProber{
		probeFn: func(_ context.Context, ttl int) (mtrProbeResult, error) {
			ip := net.ParseIP(fmt.Sprintf("10.0.0.%d", ttl))
			var response *MTRProbeResponse
			if ttl == 2 {
				ip = dstIP
				response = &MTRProbeResponse{Kind: MTRResponseDestination}
			}
			return mtrProbeResult{
				TTL: ttl, Success: true,
				Addr:     &net.IPAddr{IP: ip},
				RTT:      1 * time.Millisecond,
				Response: response,
			}, nil
		},
	}

	agg := NewMTRAggregator()

	err := runMTRScheduler(context.Background(), prober, agg, mtrSchedulerConfig{
		BeginHop:         1,
		MaxHops:          30,
		HopInterval:      100 * time.Millisecond,
		Timeout:          50 * time.Millisecond, // timeout < hopInterval → dynamic = 2
		MaxPerHop:        3,
		ParallelRequests: 10,
		ProgressThrottle: time.Millisecond,
	}, nil, nil)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stats := agg.Snapshot()
	for _, s := range stats {
		if s.TTL >= 1 && s.TTL <= 2 && s.Snt != 3 {
			t.Errorf("TTL %d: Snt=%d, expected 3", s.TTL, s.Snt)
		}
	}
}

func TestSchedulerUsesExplicitResponseSemanticsForPathEnd(t *testing.T) {
	dstIP := net.ParseIP("203.0.113.10")
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:  1,
		MaxHops:   4,
		MaxPerHop: 2,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// A matching responder address without protocol evidence is not a path end.
	rt.processProbeSuccess(1, mtrProbeResult{
		TTL:     1,
		Success: true,
		Addr:    &net.IPAddr{IP: dstIP},
		RTT:     time.Millisecond,
	}, time.Now())
	if got := rt.pathTracker.pathEnd(); got != nil {
		t.Fatalf("target-IP response without semantics path end = %#v, want nil", got)
	}

	// A Time Exceeded response from the target address is still transit.
	rt.processProbeSuccess(2, mtrProbeResult{
		TTL:      2,
		Success:  true,
		Addr:     &net.IPAddr{IP: dstIP},
		RTT:      time.Millisecond,
		Response: &MTRProbeResponse{Kind: MTRResponseTransit, Description: "ICMP Time Exceeded"},
	}, time.Now())
	if got := rt.pathTracker.pathEnd(); got != nil {
		t.Fatalf("target-IP transit path end = %#v, want nil", got)
	}
	if rt.states[3].disabled || rt.states[4].disabled {
		t.Fatal("target-IP transit disabled higher TTLs")
	}

	// TCP/UDP destination evidence may legitimately come from another address.
	rt.processProbeSuccess(3, mtrProbeResult{
		TTL:      3,
		Success:  true,
		Addr:     &net.TCPAddr{IP: net.ParseIP("198.51.100.44"), Port: 443},
		RTT:      2 * time.Millisecond,
		Response: &MTRProbeResponse{Kind: MTRResponseDestination, Description: "TCP RST"},
	}, time.Now())
	assertMTRPathEnd(t, rt.pathTracker.pathEnd(), 3, StopReasonDestination)
	if !rt.states[4].disabled {
		t.Fatal("different-source destination did not disable higher TTLs")
	}
}

func TestSchedulerProvisionalEdgeDropsDisabledInFlightWithoutSpendingBudget(t *testing.T) {
	var changes []*StopReason
	agg := NewMTRAggregator()
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, agg, mtrSchedulerConfig{
		BeginHop:  1,
		MaxHops:   4,
		MaxPerHop: 2,
		OnPathEnd: func(reason *StopReason) {
			changes = append(changes, reason)
		},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Preserve one already-counted high-TTL sample, then model another probe
	// that was in flight when a lower provisional edge was observed.
	rt.processProbeSuccess(4, mtrProbeResult{
		TTL:      4,
		Success:  true,
		Addr:     &net.IPAddr{IP: net.ParseIP("192.0.2.4")},
		RTT:      4 * time.Millisecond,
		Response: &MTRProbeResponse{Kind: MTRResponseTransit},
	}, time.Now())
	rt.states[4].inFlightCount = 1
	rt.inFlight = 1

	rt.processProbeSuccess(2, mtrProbeResult{
		TTL:      2,
		Success:  true,
		Addr:     &net.IPAddr{IP: net.ParseIP("192.0.2.2")},
		RTT:      2 * time.Millisecond,
		Response: &MTRProbeResponse{Kind: MTRResponseUnreachable, Marker: "!H"},
	}, time.Now())
	assertMTRPathEnd(t, rt.pathTracker.pathEnd(), 2, StopReasonUnreachable)
	if got := rt.snapshotStats(); len(got) == 0 || got[len(got)-1].TTL > 2 {
		t.Fatalf("provisional snapshot leaked higher TTLs: %#v", got)
	}
	if got := agg.Snapshot(); got[len(got)-1].TTL != 4 {
		t.Fatalf("provisional filtering destroyed higher stats: %#v", got)
	}

	rt.processResult(mtrCompletedProbe{
		ttl: 4,
		result: mtrProbeResult{
			TTL:      4,
			Success:  true,
			Addr:     &net.IPAddr{IP: net.ParseIP("192.0.2.40")},
			Response: &MTRProbeResponse{Kind: MTRResponseDestination},
		},
		gen:    rt.generation,
		doneAt: time.Now(),
	})
	if got := rt.states[4].completed; got != 1 {
		t.Fatalf("disabled in-flight result spent budget: completed=%d, want 1", got)
	}

	rt.processProbeSuccess(2, mtrProbeResult{
		TTL:      2,
		Success:  true,
		Addr:     &net.IPAddr{IP: net.ParseIP("192.0.2.2")},
		RTT:      2 * time.Millisecond,
		Response: &MTRProbeResponse{Kind: MTRResponseTransit},
	}, time.Now())
	if got := rt.pathTracker.pathEnd(); got != nil {
		t.Fatalf("transit did not reopen provisional edge: %#v", got)
	}
	if rt.states[4].disabled {
		t.Fatal("reopened TTL remained disabled")
	}
	if !rt.canLaunchProbe(4, time.Now()) {
		t.Fatal("discarded high-TTL probe was not eligible for refill")
	}
	if got := rt.snapshotStats(); len(got) == 0 || got[len(got)-1].TTL != 4 {
		t.Fatalf("reopened snapshot did not restore preserved high TTL: %#v", got)
	}
	if len(changes) != 2 || changes[0] == nil || changes[0].Reason != StopReasonUnreachable || changes[1] != nil {
		t.Fatalf("path changes = %#v, want unreachable then nil", changes)
	}
}

func TestSchedulerOnlyNaturalBoundedCompletionReportsMaxHops(t *testing.T) {
	var natural []*StopReason
	rt, err := newMTRSchedulerRuntime(context.Background(), &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:  1,
		MaxHops:   3,
		MaxPerHop: 1,
		OnPathEnd: func(reason *StopReason) {
			natural = append(natural, reason)
		},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for ttl := 1; ttl <= 3; ttl++ {
		rt.states[ttl].completed = 1
	}
	if !rt.isDone() {
		t.Fatal("fully-budgeted scheduler did not complete")
	}
	if len(natural) != 0 || rt.pathTracker.pathEnd() != nil {
		t.Fatalf("isDone mutated path end: callbacks=%#v state=%#v", natural, rt.pathTracker.pathEnd())
	}
	rt.finishRun()
	if len(natural) != 1 {
		t.Fatalf("natural path changes = %#v, want one max_hops", natural)
	}
	assertMTRPathEnd(t, natural[0], 3, StopReasonMaxHops)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var canceled []*StopReason
	cancelRT, err := newMTRSchedulerRuntime(ctx, &mockTTLProber{}, NewMTRAggregator(), mtrSchedulerConfig{
		BeginHop:  1,
		MaxHops:   3,
		MaxPerHop: 1,
		OnPathEnd: func(reason *StopReason) {
			canceled = append(canceled, reason)
		},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cancelRT.handleCancel(); !errors.Is(err, context.Canceled) {
		t.Fatalf("handleCancel() = %v, want context.Canceled", err)
	}
	if len(canceled) != 0 || cancelRT.pathTracker.pathEnd() != nil {
		t.Fatalf("cancel fabricated path end: callbacks=%#v state=%#v", canceled, cancelRT.pathTracker.pathEnd())
	}
}
