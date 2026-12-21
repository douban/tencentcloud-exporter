package cachedtransactiongather

import (
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
)

// NewCachedTransactionGather creates a gatherer which coalesces concurrent
// scrapes into one underlying collection. A positive cacheInterval also caches
// successful results; without it, every new collection returns fresh data.
func NewCachedTransactionGather(
	gather prometheus.TransactionalGatherer,
	cacheInterval time.Duration,
	logger log.Logger,
) prometheus.TransactionalGatherer {
	return &cachedTransactionGather{
		gather:        gather,
		cacheInterval: cacheInterval,
		logger:        logger,
	}
}

type collectionCall struct {
	done    chan struct{}
	metrics []*io_prometheus_client.MetricFamily
	err     error
}

type cachedTransactionGather struct {
	gather prometheus.TransactionalGatherer

	cache    []*io_prometheus_client.MetricFamily
	hasCache bool

	nextCollectionTime time.Time
	cacheInterval      time.Duration
	inflight           *collectionCall

	lock sync.RWMutex

	logger log.Logger
}

func (c *cachedTransactionGather) Gather() ([]*io_prometheus_client.MetricFamily, func(), error) {
	c.lock.Lock()
	if c.inflight != nil {
		call := c.inflight
		c.lock.Unlock()
		<-call.done
		return call.metrics, func() {}, call.err
	}
	if c.cacheInterval > 0 && c.hasCache && time.Now().Before(c.nextCollectionTime) {
		defer c.lock.Unlock()
		return c.cache, func() {}, nil
	}

	call := &collectionCall{done: make(chan struct{})}
	c.inflight = call
	c.lock.Unlock()
	return c.collect(call)
}

func (c *cachedTransactionGather) collect(call *collectionCall) ([]*io_prometheus_client.MetricFamily, func(), error) {
	begin := time.Now()
	metrics, done, err := c.gather.Gather()
	if done != nil {
		done()
	}
	duration := time.Since(begin)

	c.lock.Lock()
	if c.cacheInterval > 0 {
		if err == nil {
			c.cache = metrics
			c.hasCache = true
			c.nextCollectionTime = time.Now().Add(c.cacheInterval)
		} else {
			c.cache = nil
			c.hasCache = false
		}
	}
	call.metrics = metrics
	call.err = err
	c.inflight = nil
	close(call.done)
	c.lock.Unlock()

	if err != nil {
		level.Error(c.logger).Log("msg", "Collect all products failed", "duration_seconds", duration.Seconds(), "err", err)
		return nil, func() {}, err
	}
	level.Info(c.logger).Log("msg", "Collect all products done", "duration_seconds", duration.Seconds())
	return metrics, func() {}, nil
}
