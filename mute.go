package main

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"
)

// Muted services (Bmon-web: Status → host → Action → No notify). Bmon-web writes the table
// (host_id, service, until; until NULL = no end, times in UTC); the collector reads it
// (BMON_MUTES_TABLE, e.g. bmon_web.service_mutes) every MutesRefresh and drops the "service
// failed" notifications of the muted services, and the "service OK" that closes a failure it
// dropped (an OK without its failed would only be noise). Events are stored as usual.

const MutesRefresh = 30 * time.Second

var mutesTableRe = regexp.MustCompile(`^[A-Za-z0-9_$]+(\.[A-Za-z0-9_$]+)?$`)

type muteKey struct {
	host    uint64
	service string
}

// Mutes is a Notifier in front of the others (emergency, schedule, Slack).
type Mutes struct {
	inner   Notifier
	load    func(context.Context) (map[muteKey]bool, error)
	log     *slog.Logger
	now     func() time.Time
	mu      sync.Mutex
	muted   map[muteKey]bool
	loaded  bool
	dropped map[string]time.Time // failures not notified because muted: their OK is dropped too
}

func NewMutes(inner Notifier, load func(context.Context) (map[muteKey]bool, error), log *slog.Logger) *Mutes {
	return &Mutes{inner: inner, load: load, log: log, now: time.Now, muted: map[muteKey]bool{}, dropped: map[string]time.Time{}}
}

func droppedKey(n Notification) string {
	return fmt.Sprintf("%d\x00%s\x00%d", n.HostID, n.Service, n.EventID)
}

func (m *Mutes) Notify(n Notification) {
	if n.Kind != KindServiceFailed && n.Kind != KindServiceOK {
		m.inner.Notify(n)
		return
	}
	m.mu.Lock()
	key := droppedKey(n)
	switch {
	case n.Kind == KindServiceOK && !m.dropped[key].IsZero():
		delete(m.dropped, key)
		m.mu.Unlock()
		m.log.Info("notification muted: recovery of a muted failure", "host", n.Host, "service", n.Service)
		return
	case n.Kind == KindServiceFailed && m.muted[muteKey{n.HostID, n.Service}]:
		m.dropped[key] = m.now()
		m.mu.Unlock()
		m.log.Info("notification muted", "host", n.Host, "service", n.Service, "message", n.Message)
		return
	}
	m.mu.Unlock()
	m.inner.Notify(n)
}

// Refresh reloads the muted services; on error the previous list is kept.
func (m *Mutes) Refresh(ctx context.Context) {
	set, err := m.load(ctx)
	if err != nil {
		m.log.Warn("cannot read the muted services: the previous list is kept", "err", err)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.loaded || len(set) != len(m.muted) {
		m.log.Info("muted services", "count", len(set))
	}
	m.muted, m.loaded = set, true
	// forget failures that never recovered after a week
	for k, t := range m.dropped {
		if m.now().Sub(t) > 7*24*time.Hour {
			delete(m.dropped, k)
		}
	}
}

func (m *Mutes) Run(ctx context.Context) {
	t := time.NewTicker(MutesRefresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Refresh(ctx)
		}
	}
}

// LoadMutes reads the services muted now from table (database.table).
func (s *Store) LoadMutes(table string) func(context.Context) (map[muteKey]bool, error) {
	return func(ctx context.Context) (map[muteKey]bool, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		rows, err := s.db.QueryContext(ctx,
			"SELECT host_id, service FROM "+table+" WHERE until IS NULL OR until > UTC_TIMESTAMP(3)")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[muteKey]bool{}
		for rows.Next() {
			var k muteKey
			if err := rows.Scan(&k.host, &k.service); err != nil {
				return nil, err
			}
			out[k] = true
		}
		return out, rows.Err()
	}
}
