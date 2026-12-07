package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
)

func TestMutes(t *testing.T) {
	rec := &recorder{}
	set := map[muteKey]bool{{7, "postfix"}: true}
	var fail error
	m := NewMutes(rec, func(context.Context) (map[muteKey]bool, error) { return set, fail }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.Refresh(context.Background())

	svc := func(k Kind, host uint64, service string, ev int64) Notification {
		return Notification{Kind: k, HostID: host, Host: "h", Service: service, EventID: ev}
	}
	// muted service: failure and its recovery dropped
	m.Notify(svc(KindServiceFailed, 7, "postfix", 1))
	m.Notify(svc(KindServiceOK, 7, "postfix", 1))
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("muted service notified: %v", got)
	}
	// same name on another host, and other kinds: passed on
	m.Notify(svc(KindServiceFailed, 8, "postfix", 1))
	m.Notify(Notification{Kind: KindHostDown, HostID: 7, Host: "h"})
	if got := rec.take(); len(got) != 2 {
		t.Fatalf("expected 2 notifications, got %d", len(got))
	}
	// failure notified before the mute: its recovery is still notified
	m.Notify(svc(KindServiceFailed, 7, "nginx", 2))
	set = map[muteKey]bool{{7, "postfix"}: true, {7, "nginx"}: true}
	m.Refresh(context.Background())
	m.Notify(svc(KindServiceOK, 7, "nginx", 2))
	if got := rec.take(); len(got) != 2 || got[1].Kind != KindServiceOK {
		t.Fatalf("recovery of a notified failure must pass: %v", got)
	}
	// failure while muted, mute removed before the recovery: the OK is still dropped
	m.Notify(svc(KindServiceFailed, 7, "nginx", 3))
	set = map[muteKey]bool{}
	m.Refresh(context.Background())
	m.Notify(svc(KindServiceOK, 7, "nginx", 3))
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("OK of a muted failure must be dropped: %v", got)
	}
	// unmuted: notified again
	m.Notify(svc(KindServiceFailed, 7, "postfix", 4))
	if got := rec.take(); len(got) != 1 {
		t.Fatalf("unmuted service not notified")
	}
	// database error: the previous list is kept
	set = map[muteKey]bool{{7, "postfix"}: true}
	m.Refresh(context.Background())
	fail = errors.New("db down")
	m.Refresh(context.Background())
	m.Notify(svc(KindServiceFailed, 7, "postfix", 5))
	if got := rec.take(); len(got) != 0 {
		t.Fatal("mute lost after a failed refresh")
	}
}

func TestMutesTableName(t *testing.T) {
	for _, ok := range []string{"bmon_web.service_mutes", "service_mutes"} {
		if !mutesTableRe.MatchString(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"bmon_web.service_mutes; DROP", "a.b.c", "", "x y"} {
		if mutesTableRe.MatchString(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
