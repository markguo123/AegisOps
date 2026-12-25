package k8sgateway

import (
	"errors"
	"sync"
	"time"
)

var ErrStreamLeaseRevoked = errors.New("gateway: stream lease expired or revoked")

// StreamRegistry owns connection lifetimes after authoritative authorization.
// Register's close function must close the actual upstream/downstream transport,
// including hijacked upgraded connections, rather than only its request context.
type StreamRegistry struct {
	mu     sync.Mutex
	leases map[string]*streamLease
	closed bool
}
type streamLease struct {
	revoked bool
	expires time.Time
	streams map[*streamConnection]struct{}
	timer   *time.Timer
}
type streamConnection struct {
	once  sync.Once
	close func()
}

func (s *streamConnection) stop() { s.once.Do(s.close) }
func NewStreamRegistry() *StreamRegistry {
	return &StreamRegistry{leases: make(map[string]*streamLease)}
}

// Register and Revoke serialize on the same lock. A revocation that arrives
// during upstream dial installs a tombstone before that dial can register.
// Register takes ownership of closeTransport and closes it on rejection too.
func (r *StreamRegistry) Register(leaseID string, expires time.Time, closeTransport func()) (func(), error) {
	r.mu.Lock()
	if r.closed || leaseID == "" || closeTransport == nil || !expires.After(time.Now()) || expires.After(time.Now().Add(120*time.Second)) {
		r.mu.Unlock()
		if closeTransport != nil {
			closeTransport()
		}
		return nil, ErrStreamLeaseRevoked
	}
	lease := r.leases[leaseID]
	if lease != nil && (lease.revoked || !lease.expires.Equal(expires)) {
		r.mu.Unlock()
		closeTransport()
		return nil, ErrStreamLeaseRevoked
	}
	if lease == nil {
		lease = &streamLease{expires: expires, streams: make(map[*streamConnection]struct{})}
		r.leases[leaseID] = lease
		lease.timer = time.AfterFunc(time.Until(expires), func() { r.expire(leaseID, lease) })
	}
	connection := &streamConnection{close: closeTransport}
	lease.streams[connection] = struct{}{}
	r.mu.Unlock()
	return func() {
		connection.stop()
		r.mu.Lock()
		delete(lease.streams, connection)
		r.mu.Unlock()
	}, nil
}
func (r *StreamRegistry) expire(id string, expected *streamLease) {
	r.mu.Lock()
	if r.leases[id] != expected {
		r.mu.Unlock()
		return
	}
	expected.revoked = true
	connections := make([]*streamConnection, 0, len(expected.streams))
	for c := range expected.streams {
		connections = append(connections, c)
	}
	r.mu.Unlock()
	for _, c := range connections {
		c.stop()
	}
	r.mu.Lock()
	if r.leases[id] == expected {
		delete(r.leases, id)
	}
	r.mu.Unlock()
}

// Revoke returns only after closing registered transports. Unknown leases get
// a tombstone for the maximum permitted lease lifetime to fence an in-flight dial.
func (r *StreamRegistry) Revoke(id string) {
	if id == "" {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	lease := r.leases[id]
	if lease == nil {
		lease = &streamLease{expires: time.Now().Add(120 * time.Second), streams: make(map[*streamConnection]struct{})}
		r.leases[id] = lease
		lease.timer = time.AfterFunc(time.Until(lease.expires), func() { r.expire(id, lease) })
	}
	lease.revoked = true
	connections := make([]*streamConnection, 0, len(lease.streams))
	for c := range lease.streams {
		connections = append(connections, c)
	}
	r.mu.Unlock()
	for _, c := range connections {
		c.stop()
	}
}
func (r *StreamRegistry) Close() {
	r.mu.Lock()
	r.closed = true
	var connections []*streamConnection
	for _, lease := range r.leases {
		lease.revoked = true
		lease.timer.Stop()
		for c := range lease.streams {
			connections = append(connections, c)
		}
	}
	r.leases = make(map[string]*streamLease)
	r.mu.Unlock()
	for _, c := range connections {
		c.stop()
	}
}
