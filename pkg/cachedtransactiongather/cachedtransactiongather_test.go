package cachedtransactiongather

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
)

type transactionalGathererFunc func() ([]*io_prometheus_client.MetricFamily, func(), error)

func (f transactionalGathererFunc) Gather() ([]*io_prometheus_client.MetricFamily, func(), error) {
	return f()
}

type gatherResult struct {
	metrics []*io_prometheus_client.MetricFamily
	err     error
}

func gatherAsync(gatherer prometheus.TransactionalGatherer) <-chan gatherResult {
	result := make(chan gatherResult, 1)
	go func() {
		metrics, done, err := gatherer.Gather()
		done()
		result <- gatherResult{metrics: metrics, err: err}
	}()
	return result
}

func waitGatherResult(t *testing.T, result <-chan gatherResult) gatherResult {
	t.Helper()
	select {
	case r := <-result:
		return r
	case <-time.After(time.Second):
		t.Fatal("gather did not return within one second")
		return gatherResult{}
	}
}

func metricFamily(name string) []*io_prometheus_client.MetricFamily {
	return []*io_prometheus_client.MetricFamily{{Name: &name}}
}

func assertMetricName(t *testing.T, result gatherResult, name string) {
	t.Helper()
	if result.err != nil {
		t.Fatalf("gather failed: %v", result.err)
	}
	if len(result.metrics) != 1 || *result.metrics[0].Name != name {
		t.Fatalf("expected metric %q, got %v", name, result.metrics)
	}
}

func TestConcurrentGatherOnlyCollectsOnce(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var calls int32
	gatherer := NewCachedTransactionGather(transactionalGathererFunc(func() ([]*io_prometheus_client.MetricFamily, func(), error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(started)
		}
		<-release
		return metricFamily("shared"), func() {}, nil
	}), 0, log.NewNopLogger())

	first := gatherAsync(gatherer)
	<-started

	const concurrentScrapes = 20
	results := make(chan gatherResult, concurrentScrapes)
	var ready sync.WaitGroup
	ready.Add(concurrentScrapes)
	begin := make(chan struct{})
	for i := 0; i < concurrentScrapes; i++ {
		go func() {
			ready.Done()
			<-begin
			metrics, done, err := gatherer.Gather()
			done()
			results <- gatherResult{metrics: metrics, err: err}
		}()
	}
	ready.Wait()
	close(begin)
	time.Sleep(20 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected one in-flight collection, got %d", got)
	}
	releaseOnce.Do(func() { close(release) })

	assertMetricName(t, waitGatherResult(t, first), "shared")
	for i := 0; i < concurrentScrapes; i++ {
		assertMetricName(t, waitGatherResult(t, results), "shared")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected concurrent scrapes to share one collection, got %d", got)
	}
}

func TestWithoutCacheNextGatherCollectsFreshData(t *testing.T) {
	var calls int32
	gatherer := NewCachedTransactionGather(transactionalGathererFunc(func() ([]*io_prometheus_client.MetricFamily, func(), error) {
		call := atomic.AddInt32(&calls, 1)
		return metricFamily(fmt.Sprintf("generation_%d", call)), func() {}, nil
	}), 0, log.NewNopLogger())

	assertMetricName(t, waitGatherResult(t, gatherAsync(gatherer)), "generation_1")
	assertMetricName(t, waitGatherResult(t, gatherAsync(gatherer)), "generation_2")
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("expected every sequential scrape to collect fresh data, got %d calls", got)
	}
	cached := gatherer.(*cachedTransactionGather)
	cached.lock.RLock()
	defer cached.lock.RUnlock()
	if cached.hasCache || cached.cache != nil {
		t.Fatal("cache disabled mode should not retain the previous collection")
	}
}

func TestExpiredCacheRefreshIsShared(t *testing.T) {
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseRefresh) })

	var calls int32
	gatherer := NewCachedTransactionGather(transactionalGathererFunc(func() ([]*io_prometheus_client.MetricFamily, func(), error) {
		call := atomic.AddInt32(&calls, 1)
		if call == 2 {
			close(refreshStarted)
			<-releaseRefresh
		}
		return metricFamily(fmt.Sprintf("generation_%d", call)), func() {}, nil
	}), time.Nanosecond, log.NewNopLogger())

	assertMetricName(t, waitGatherResult(t, gatherAsync(gatherer)), "generation_1")
	refresh := gatherAsync(gatherer)
	<-refreshStarted

	const concurrentScrapes = 20
	results := make(chan gatherResult, concurrentScrapes)
	for i := 0; i < concurrentScrapes; i++ {
		go func() {
			metrics, done, err := gatherer.Gather()
			done()
			results <- gatherResult{metrics: metrics, err: err}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("expected one shared refresh, got %d total collections", got)
	}
	releaseOnce.Do(func() { close(releaseRefresh) })

	assertMetricName(t, waitGatherResult(t, refresh), "generation_2")
	for i := 0; i < concurrentScrapes; i++ {
		assertMetricName(t, waitGatherResult(t, results), "generation_2")
	}
}

func TestFreshCacheIsReused(t *testing.T) {
	var calls int32
	gatherer := NewCachedTransactionGather(transactionalGathererFunc(func() ([]*io_prometheus_client.MetricFamily, func(), error) {
		atomic.AddInt32(&calls, 1)
		return metricFamily("cached"), func() {}, nil
	}), time.Hour, log.NewNopLogger())

	for i := 0; i < 10; i++ {
		assertMetricName(t, waitGatherResult(t, gatherAsync(gatherer)), "cached")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected fresh cache to avoid collections, got %d calls", got)
	}
}

func TestCollectionFailureDoesNotReturnStaleData(t *testing.T) {
	collectionErr := errors.New("collection failed")
	var calls int32
	gatherer := NewCachedTransactionGather(transactionalGathererFunc(func() ([]*io_prometheus_client.MetricFamily, func(), error) {
		atomic.AddInt32(&calls, 1)
		if atomic.LoadInt32(&calls) == 1 {
			return metricFamily("old"), func() {}, nil
		}
		return nil, func() {}, collectionErr
	}), time.Nanosecond, log.NewNopLogger())

	assertMetricName(t, waitGatherResult(t, gatherAsync(gatherer)), "old")
	result := waitGatherResult(t, gatherAsync(gatherer))
	if result.err != collectionErr {
		t.Fatalf("expected collection error, got %v", result.err)
	}
	if result.metrics != nil {
		t.Fatalf("failed collection returned stale metrics: %v", result.metrics)
	}
}
