package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
)

//go:embed schema.sql
var schemaSQL string

type Store struct {
	db  *sql.DB
	log *slog.Logger

	// Monit httpd credentials: stored only if storeCreds is set, sealed by creds.
	storeCreds bool
	creds      *credentialSealer

	// notifier receives notifications after the data is committed (may be nil).
	notifier Notifier
}

func (s *Store) SetNotifier(n Notifier) { s.notifier = n }

func (s *Store) emit(ns ...Notification) {
	if s.notifier == nil {
		return
	}
	for _, n := range ns {
		s.notifier.Notify(n)
	}
}

// SetCredentials configures how the Monit httpd credentials found in the
// reports are stored. With store=false they are discarded (pre-0.5.0 behaviour).
func (s *Store) SetCredentials(store bool, sealer *credentialSealer) {
	s.storeCreds = store
	s.creds = sealer
}

func OpenStore(ctx context.Context, dsn string, maxConns int, log *slog.Logger) (*Store, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("database connection: %w", err)
	}
	return &Store{db: db, log: log}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Migrate(ctx context.Context) error {
	for _, stmt := range strings.Split(schemaSQL, ";") {
		stmt = stripComments(stmt)
		if stmt == "" {
			continue
		}
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migration: %w\n%s", err, stmt)
		}
	}
	// Columns added after 0.1.0, for databases that already exist.
	if err := s.ensureColumn(ctx, "hosts", "offline_since", "DATETIME(3) NULL DEFAULT NULL AFTER last_seen"); err != nil {
		return fmt.Errorf("migration hosts.offline_since: %w", err)
	}
	if err := s.ensureColumn(ctx, "hosts", "httpd_username", "VARCHAR(255) NOT NULL DEFAULT '' AFTER httpd_ssl"); err != nil {
		return fmt.Errorf("migration hosts.httpd_username: %w", err)
	}
	if err := s.ensureColumn(ctx, "hosts", "httpd_password", "VARCHAR(1024) NOT NULL DEFAULT '' AFTER httpd_username"); err != nil {
		return fmt.Errorf("migration hosts.httpd_password: %w", err)
	}
	return nil
}

func stripComments(stmt string) string {
	var b strings.Builder
	for _, line := range strings.Split(stmt, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

// trunc cuts a string to n characters without breaking UTF-8, so that an
// INSERT does not fail in strict mode on unusual values.
func trunc(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

func nz(t time.Time, fallback time.Time) time.Time {
	if t.IsZero() {
		return fallback
	}
	return t
}

// SaveReport stores a report in a single transaction: host, current state
// of the services (upsert + removal of those dropped from monitrc) and events.
func (s *Store) SaveReport(ctx context.Context, r *Report, remoteAddr string) error {
	var err error
	for attempt := 1; attempt <= 4; attempt++ {
		err = s.saveReportTx(ctx, r, remoteAddr)
		if err == nil || !retryable(err) || ctx.Err() != nil {
			return err
		}
		s.log.Debug("database conflict, retrying", "host", r.Server.LocalHostname, "attempt", attempt, "err", err)
		time.Sleep(time.Duration(attempt*attempt) * 20 * time.Millisecond)
	}
	return err
}

// retryable: deadlock, lock wait timeout, or two concurrent registrations
// of the same monit_id (duplicate key on the host INSERT).
func retryable(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1213, 1205, 1062:
			return true
		}
	}
	return false
}

func (s *Store) saveReportTx(ctx context.Context, r *Report, remoteAddr string) error {
	// Millisecond precision: it must match DATETIME(3), because updated_at is
	// used to detect services that are no longer reported.
	now := time.Now().UTC().Truncate(time.Millisecond)

	// READ COMMITTED: no gap locks, which under REPEATABLE READ deadlock
	// concurrent registrations of new hosts.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	hostID, offlineSince, err := s.upsertHost(ctx, tx, r, remoteAddr, now)
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	if offlineSince != nil {
		msg := fmt.Sprintf("Monit resumed sending reports after %s of silence", fmtDur(now.Sub(*offlineSince)))
		if err := insertBmonEvent(ctx, tx, hostID, StateSucceeded, msg, now); err != nil {
			return fmt.Errorf("online event: %w", err)
		}
	}
	// Services already stored for the host: their status before this report
	// (to classify the events) and the ids of those no longer reported.
	existing, err := loadServices(ctx, tx, hostID)
	if err != nil {
		return fmt.Errorf("previous status: %w", err)
	}
	if err := s.upsertServices(ctx, tx, hostID, r.Services, now); err != nil {
		return fmt.Errorf("services: %w", err)
	}
	// Delete by primary key, and only when a service really disappeared from
	// monitrc. A range DELETE on every report deadlocked with concurrent reports.
	if stale := staleServiceIDs(existing, r.Services); len(stale) > 0 {
		q := `DELETE FROM services WHERE id IN (?` + strings.Repeat(",?", len(stale)-1) + `)`
		if _, err := tx.ExecContext(ctx, q, stale...); err != nil {
			return fmt.Errorf("services cleanup: %w", err)
		}
	}
	if err := s.syncGroups(ctx, tx, hostID, r.Groups); err != nil {
		return fmt.Errorf("groups: %w", err)
	}
	svcGroups := map[string][]string{}
	for g, svcs := range r.Groups {
		for _, sv := range svcs {
			svcGroups[sv] = append(svcGroups[sv], g)
		}
	}
	initializing := make(map[string]bool, len(r.Services))
	for _, sv := range r.Services {
		if sv.Monitor == 2 {
			initializing[sv.Name] = true
		}
	}
	var notes []Notification
	for _, e := range r.Events {
		res, err := tx.ExecContext(ctx, `
			INSERT IGNORE INTO events
			  (host_id, service, service_type, event_id, state, action, message, collected_at, received_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			hostID, trunc(e.Service, 255), e.ServiceType, e.ID, e.State, e.Action,
			e.Message, nz(e.CollectedAt, now), now)
		if err != nil {
			return fmt.Errorf("event: %w", err)
		}
		// 0 rows: already stored (resent from Monit's eventqueue), already notified.
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		prev, known := existing[e.Service]
		if kind, ok := classifyEvent(e, prev.status, known, initializing[e.Service]); ok {
			notes = append(notes, Notification{
				Kind: kind, HostID: hostID, Host: r.Server.LocalHostname, Remote: remoteAddr, Groups: svcGroups[e.Service],
				Service: e.Service, ServiceType: e.ServiceType, EventID: e.ID,
				Message: e.Message, Time: nz(e.CollectedAt, now),
			})
		}
	}
	if offlineSince != nil {
		notes = append([]Notification{{
			Kind: KindHostUp, Host: r.Server.LocalHostname, Remote: remoteAddr,
			Duration: now.Sub(*offlineSince), Time: now,
		}}, notes...)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if offlineSince != nil {
		s.log.Info("host back online", "host", r.Server.LocalHostname, "remote", remoteAddr,
			"offline_since", offlineSince.Format(time.RFC3339), "duration", fmtDur(now.Sub(*offlineSince)))
	}
	s.emit(notes...)
	return nil
}

type storedService struct {
	id     uint64
	status int64
}

// loadServices reads the services stored for a host (a plain consistent read:
// the host row is already locked FOR UPDATE, so no other report of the same
// host can change them meanwhile).
func loadServices(ctx context.Context, tx *sql.Tx, hostID uint64) (map[string]storedService, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name, status FROM services WHERE host_id = ?`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]storedService{}
	for rows.Next() {
		var name string
		var sv storedService
		if err := rows.Scan(&sv.id, &name, &sv.status); err != nil {
			return nil, err
		}
		m[name] = sv
	}
	return m, rows.Err()
}

func staleServiceIDs(existing map[string]storedService, reported []Service) []any {
	seen := make(map[string]bool, len(reported))
	for _, sv := range reported {
		seen[trunc(sv.Name, 255)] = true
	}
	var ids []any
	for name, sv := range existing {
		if !seen[name] {
			ids = append(ids, sv.id)
		}
	}
	return ids
}

// upsertHost also returns offline_since if the host was marked offline
// (and is now back online with this report).
func (s *Store) upsertHost(ctx context.Context, tx *sql.Tx, r *Report, remoteAddr string, now time.Time) (uint64, *time.Time, error) {
	var (
		id       uint64
		prevName string
		prevInc  int64
		prevAddr string
		offline  sql.NullTime
	)
	err := tx.QueryRowContext(ctx,
		`SELECT id, hostname, incarnation, remote_addr, offline_since FROM hosts WHERE monit_id = ? FOR UPDATE`,
		r.MonitID).Scan(&id, &prevName, &prevInc, &prevAddr, &offline)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, nil, err
	}

	hostname := trunc(r.Server.LocalHostname, 255)

	user, password := "", ""
	if s.storeCreds && r.Server.HttpdPassword != "" {
		sealed, err := s.creds.Seal(r.Server.HttpdPassword, r.MonitID)
		if err != nil {
			s.log.Warn("httpd credentials not stored", "host", hostname, "err", err)
		} else {
			user, password = trunc(r.Server.HttpdUser, 255), sealed
		}
	}

	args := []any{
		hostname, r.Incarnation, trunc(r.Version, 32), r.Server.Poll, r.Server.Uptime,
		trunc(r.Server.ControlFile, 512),
		trunc(r.Platform.Name, 64), trunc(r.Platform.Release, 128), trunc(r.Platform.Version, 255),
		trunc(r.Platform.Machine, 32), r.Platform.CPU, r.Platform.MemoryKB, r.Platform.SwapKB,
		trunc(r.Server.HttpdAddress, 255), r.Server.HttpdPort, r.Server.HttpdSSL, user, password,
		trunc(remoteAddr, 45), len(r.Services), r.FailedCount(), now,
	}

	if !found {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO hosts
			  (hostname, incarnation, monit_version, poll_interval, monit_uptime, control_file,
			   os_name, os_release, os_version, machine, cpu_count, memory_kb, swap_kb,
			   httpd_address, httpd_port, httpd_ssl, httpd_username, httpd_password,
			   remote_addr, services_total, services_failed,
			   last_seen, monit_id, first_seen)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			append(args, r.MonitID, now)...)
		if err != nil {
			return 0, nil, err
		}
		lid, _ := res.LastInsertId()
		s.log.Info("new host registered", "host", hostname, "monit_id", r.MonitID, "remote", remoteAddr)
		return uint64(lid), nil, nil
	}

	// Same monit_id but a different hostname: almost always a cloned VM with
	// the same ~/.monit.id, so two hosts keep "stealing" the same row.
	if prevName != hostname {
		s.log.Warn("hostname changed for the same monit_id (cloned VM? regenerate .monit.id with 'monit -r')",
			"monit_id", r.MonitID, "before", prevName, "now", hostname,
			"remote_before", prevAddr, "remote_now", remoteAddr)
	}
	if prevInc != r.Incarnation {
		s.log.Info("monit restarted", "host", hostname, "incarnation", r.Incarnation)
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE hosts SET
		  hostname=?, incarnation=?, monit_version=?, poll_interval=?, monit_uptime=?, control_file=?,
		  os_name=?, os_release=?, os_version=?, machine=?, cpu_count=?, memory_kb=?, swap_kb=?,
		  httpd_address=?, httpd_port=?, httpd_ssl=?, httpd_username=?, httpd_password=?,
		  remote_addr=?, services_total=?, services_failed=?,
		  last_seen=?, offline_since=NULL
		WHERE id=?`, append(args, id)...)
	if err != nil {
		return 0, nil, err
	}
	if offline.Valid {
		t := offline.Time.UTC()
		return id, &t, nil
	}
	return id, nil, nil
}

// Events generated by Bmon itself (not by Monit): service = "Monit", event_id = 0.
const (
	BmonEventService = "Monit"
	BmonEventID      = 0
	StateSucceeded   = 0
	StateFailed      = 1
	StateChanged     = 2
	StateChangedNot  = 3
)

func insertBmonEvent(ctx context.Context, ex interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, hostID uint64, state int, msg string, now time.Time) error {
	_, err := ex.ExecContext(ctx, `
		INSERT IGNORE INTO events
		  (host_id, service, service_type, event_id, state, action, message, collected_at, received_at)
		VALUES (?, ?, 5, ?, ?, 1, ?, ?, ?)`,
		hostID, BmonEventService, BmonEventID, state, msg, now, now)
	return err
}

func fmtDur(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return d.String()
	}
	h, m := int(d.Hours()), int(d.Minutes())%60
	if h >= 24 {
		return fmt.Sprintf("%dd %dh %dm", h/24, h%24, m)
	}
	if h > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	if sec := int(d.Seconds()) % 60; sec != 0 {
		return fmt.Sprintf("%dm %ds", m, sec)
	}
	return fmt.Sprintf("%dm", m)
}

// OfflinePolicy: a host is offline when it has not sent a report for more
// than max(MinSilence, Cycles × poll_interval). Nothing is reported until the
// collector itself has been running that long (after a collector restart
// every host would otherwise look stale).
type OfflinePolicy struct {
	Cycles     int
	MinSilence time.Duration
	Started    time.Time
}

func (p OfflinePolicy) threshold(poll int64) time.Duration {
	t := time.Duration(int64(p.Cycles)*poll) * time.Second
	if t < p.MinSilence {
		t = p.MinSilence
	}
	return t
}

// CheckOffline marks silent hosts as offline and returns how many were
// marked in this round.
func (s *Store) CheckOffline(ctx context.Context, p OfflinePolicy) (int, error) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, hostname, remote_addr, poll_interval, last_seen
		FROM hosts WHERE offline_since IS NULL AND last_seen < ?`, now.Add(-p.MinSilence))
	if err != nil {
		return 0, err
	}
	type cand struct {
		id       uint64
		name     string
		addr     string
		poll     int64
		lastSeen time.Time
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.name, &c.addr, &c.poll, &c.lastSeen); err != nil {
			rows.Close()
			return 0, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	marked := 0
	for _, c := range cands {
		thr := p.threshold(c.poll)
		ref := c.lastSeen
		if p.Started.After(ref) {
			ref = p.Started
		}
		if now.Sub(ref) < thr {
			continue
		}
		// The last_seen condition avoids marking a host offline when its report
		// arrived between the SELECT and this UPDATE.
		res, err := s.db.ExecContext(ctx,
			`UPDATE hosts SET offline_since = ? WHERE id = ? AND offline_since IS NULL AND last_seen = ?`,
			c.lastSeen, c.id, c.lastSeen)
		if err != nil {
			return marked, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		silence := now.Sub(c.lastSeen)
		msg := fmt.Sprintf("No report from Monit for %s (last report %s UTC, threshold %s)",
			fmtDur(silence), c.lastSeen.Format("2006-01-02 15:04:05"), fmtDur(thr))
		if err := insertBmonEvent(ctx, s.db, c.id, StateFailed, msg, now); err != nil {
			return marked, err
		}
		marked++
		s.emit(Notification{
			Kind: KindHostDown, Host: c.name, Remote: c.addr,
			LastReport: c.lastSeen, Duration: silence, Threshold: thr, Time: now,
		})
		s.log.Warn("host offline: no report from Monit", "host", c.name, "remote", c.addr,
			"last_report", c.lastSeen.Format(time.RFC3339), "silence", fmtDur(silence), "threshold", fmtDur(thr))
	}
	return marked, nil
}

func (s *Store) CountOffline(ctx context.Context) (total, offline int, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(offline_since IS NOT NULL), 0) FROM hosts`).Scan(&total, &offline)
	return
}

// ensureColumn adds a column if it is missing (MySQL has no ADD COLUMN IF NOT EXISTS).
func (s *Store) ensureColumn(ctx context.Context, table, column, def string) error {
	var n int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`,
		table, column).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	s.log.Info("schema upgrade", "table", table, "column", column)
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE `%s` ADD COLUMN `%s` %s", table, column, def))
	return err
}

type groupMember struct{ group, service string }

// syncGroups writes the host's groups only when they changed (groups change
// only when monitrc is edited), deleting and inserting single rows by primary
// key. Rewriting them on every report caused lock contention between hosts.
func (s *Store) syncGroups(ctx context.Context, tx *sql.Tx, hostID uint64, groups map[string][]string) error {
	want := map[groupMember]bool{}
	for g, svcs := range groups {
		for _, sv := range svcs {
			want[groupMember{trunc(g, 255), trunc(sv, 255)}] = true
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT group_name, service FROM service_groups WHERE host_id = ?`, hostID)
	if err != nil {
		return err
	}
	have := map[groupMember]bool{}
	for rows.Next() {
		var m groupMember
		if err := rows.Scan(&m.group, &m.service); err != nil {
			rows.Close()
			return err
		}
		have[m] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for m := range have {
		if !want[m] {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM service_groups WHERE host_id = ? AND group_name = ? AND service = ?`,
				hostID, m.group, m.service); err != nil {
				return err
			}
		}
	}
	for m := range want {
		if !have[m] {
			if _, err := tx.ExecContext(ctx,
				`INSERT IGNORE INTO service_groups (host_id, group_name, service) VALUES (?, ?, ?)`,
				hostID, m.group, m.service); err != nil {
				return err
			}
		}
	}
	return nil
}

const serviceCols = 12

func (s *Store) upsertServices(ctx context.Context, tx *sql.Tx, hostID uint64, svcs []Service, now time.Time) error {
	const chunk = 500
	for start := 0; start < len(svcs); start += chunk {
		end := min(start+chunk, len(svcs))
		part := svcs[start:end]

		var q strings.Builder
		q.WriteString(`INSERT INTO services
			(host_id, name, type, status, status_hint, monitor, monitor_mode, pending_action,
			 collected_at, status_changed_at, data, updated_at) VALUES `)
		args := make([]any, 0, len(part)*serviceCols)
		for i, sv := range part {
			if i > 0 {
				q.WriteByte(',')
			}
			q.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?)")
			data, err := json.Marshal(sv.Data)
			if err != nil {
				return fmt.Errorf("serializing %q: %w", sv.Name, err)
			}
			args = append(args, hostID, trunc(sv.Name, 255), sv.Type, sv.Status, sv.StatusHint,
				sv.Monitor, sv.MonitorMode, sv.PendingAction, nz(sv.CollectedAt, now), now,
				string(data), now)
		}
		// Order matters: status_changed_at must be evaluated BEFORE status is updated.
		// After a Monit start/reload the services are reported for a cycle or two
		// as initializing (monitor=2) with status 0 before being checked again:
		// in that case the last known status is kept, otherwise a failing service
		// would look OK and its re-sent failure event would be notified again.
		q.WriteString(` ON DUPLICATE KEY UPDATE
			status_changed_at = IF(VALUES(monitor) = 2 AND VALUES(status) = 0, status_changed_at,
				IF(status <> VALUES(status), VALUES(status_changed_at), status_changed_at)),
			status = IF(VALUES(monitor) = 2 AND VALUES(status) = 0, status, VALUES(status)),
			type = VALUES(type), status_hint = VALUES(status_hint),
			monitor = VALUES(monitor), monitor_mode = VALUES(monitor_mode),
			pending_action = VALUES(pending_action), collected_at = VALUES(collected_at),
			data = VALUES(data), updated_at = VALUES(updated_at)`)
		if _, err := tx.ExecContext(ctx, q.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// PurgeEvents deletes events older than retention, in batches to avoid
// holding long locks.
func (s *Store) PurgeEvents(ctx context.Context, retention time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-retention)
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, `DELETE FROM events WHERE collected_at < ? LIMIT 5000`, cutoff)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < 5000 {
			return total, nil
		}
	}
}

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }
