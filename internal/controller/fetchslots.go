package controller

import (
	"math/rand/v2"
	"sync"
	"time"
)

// fetchSlots keeps one git host, or one namespace, from occupying every worker
// (T10): a host may use half of them, a namespace all but one. A sync that gets no
// slot is requeued instead of waiting in a worker. A nil *fetchSlots sets no limit.
type fetchSlots struct {
	mu                    sync.Mutex
	perHost, perNamespace int
	hosts, namespaces     map[string]int
}

func newFetchSlots(workers int) *fetchSlots {
	return &fetchSlots{
		perHost: max(1, workers/2), hosts: map[string]int{},
		perNamespace: max(1, workers-1), namespaces: map[string]int{},
	}
}

// acquire takes a slot of the host and one of the namespace, or neither. release
// may be called repeatedly.
func (s *fetchSlots) acquire(host, namespace string) (release func(), ok bool) {
	if s == nil {
		return func() {}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hosts[host] >= s.perHost || s.namespaces[namespace] >= s.perNamespace {
		return nil, false
	}
	s.hosts[host]++
	s.namespaces[namespace]++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.hosts[host]--; s.hosts[host] == 0 {
			delete(s.hosts, host)
		}
		if s.namespaces[namespace]--; s.namespaces[namespace] == 0 {
			delete(s.namespaces, namespace)
		}
	}), true
}

// slotRetry is when a sync that got no slot tries again; jittered so that waiting
// syncs do not come back all at once.
func slotRetry() time.Duration { return time.Second + rand.N(time.Second) }
