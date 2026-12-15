package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDeviceLifecycle(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if _, err := s.GetDevice(ctx, "gone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	id := "11111111111111111111111111111111"
	if err := s.UpsertDevice(ctx, Device{ID: id, Name: "first", Platform: "windows"}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	d, err := s.GetDevice(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if d.Mode != "assisted" {
		t.Fatalf("default mode must be assisted, got %q", d.Mode)
	}
	firstUnix := d.FirstSeenAt.Unix()
	if d.LastSeenAt.Unix() != firstUnix {
		t.Fatalf("first insert must stamp both columns identically")
	}

	// Travel one hour forward and re-register: identity fields refresh,
	// first_seen stays.
	nowFunc = func() time.Time { return time.Unix(firstUnix+3600, 0) }
	t.Cleanup(func() { nowFunc = time.Now })
	if err := s.UpsertDevice(ctx, Device{ID: id, Name: "second", Platform: "linux"}); err != nil {
		t.Fatalf("upsert 2: %v", err)
	}
	d, err = s.GetDevice(ctx, id)
	if err != nil {
		t.Fatalf("get 2: %v", err)
	}
	if d.Name != "second" || d.Platform != "linux" {
		t.Fatalf("identity fields must refresh: %+v", d)
	}
	if d.FirstSeenAt.Unix() != firstUnix {
		t.Fatalf("first_seen must not change: got %d want %d", d.FirstSeenAt.Unix(), firstUnix)
	}
	if d.LastSeenAt.Unix() != firstUnix+3600 {
		t.Fatalf("last_seen must update: got %d want %d", d.LastSeenAt.Unix(), firstUnix+3600)
	}

	// Mode follows the agent (ADR-004): an explicit mode updates the row;
	// the list ordering stays deterministic (second device an hour later).
	nowFunc = func() time.Time { return time.Unix(firstUnix+7200, 0) }
	id2 := "22222222222222222222222222222222"
	if err := s.UpsertDevice(ctx, Device{ID: id2, Name: "m", Mode: "managed"}); err != nil {
		t.Fatalf("upsert managed: %v", err)
	}
	if err := s.UpsertDevice(ctx, Device{ID: id2, Name: "m2", Mode: "assisted"}); err != nil {
		t.Fatalf("upsert assisted: %v", err)
	}
	d2, err := s.GetDevice(ctx, id2)
	if err != nil {
		t.Fatalf("get managed: %v", err)
	}
	if d2.Mode != "assisted" {
		t.Fatalf("mode must follow the agent, got %q", d2.Mode)
	}

	list, err := s.ListDevices(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("want 2 devices, got %d", len(list))
	}
	if list[0].ID != id2 || list[1].ID != id {
		t.Fatalf("list must be newest-first: [%s %s]", list[0].ID, list[1].ID)
	}
}

func TestConcurrentUpserts(t *testing.T) {
	s := openTest(t)
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("%032x", i)
			err := s.UpsertDevice(context.Background(), Device{ID: id, Name: "n", Platform: "p"})
			if err != nil {
				t.Errorf("upsert %s: %v", id, err)
			}
		}(i)
	}
	wg.Wait()

	list, err := s.ListDevices(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 25 {
		t.Fatalf("want 25 devices, got %d", len(list))
	}
}

func TestMetaAndAudit(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if _, err := s.MetaGet(ctx, "admin_totp_secret"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unset meta: %v, want ErrNotFound", err)
	}
	if err := s.MetaSet(ctx, "admin_totp_secret", "ABC234"); err != nil {
		t.Fatal(err)
	}
	if err := s.MetaSet(ctx, "admin_totp_secret", "XYZ789"); err != nil {
		t.Fatal(err)
	}
	v, err := s.MetaGet(ctx, "admin_totp_secret")
	if err != nil || v != "XYZ789" {
		t.Fatalf("meta get: (%q, %v)", v, err)
	}

	if err := s.Audit(ctx, "admin", "admin.login", "ok"); err != nil {
		t.Fatal(err)
	}
	if err := s.Audit(ctx, "admin-failed", "admin.login_failed", "bad code"); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListAudit(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("audit rows %d, want 2", len(list))
	}
	if list[0].Action != "admin.login_failed" || list[0].Actor != "admin-failed" {
		t.Fatalf("newest first expected, got %+v", list[0])
	}
}

func TestAdminAccount(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if _, err := s.AdminAccount(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("fresh store: %v, want ErrNotFound", err)
	}
	u := AdminUser{
		Username:     "admin",
		PasswordHash: "argon2id$v=19$m=65536,t=3,p=1$c2FsdA$aGFzaA",
		TOTPSecret:   "JBSWY3DPEHPK3PXP",
	}
	if err := s.AdminAccountCreate(ctx, u); err != nil {
		t.Fatal(err)
	}
	got, err := s.AdminAccount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Username != "admin" || got.PasswordHash != u.PasswordHash || got.TOTPSecret != u.TOTPSecret || got.TOTPOn {
		t.Fatalf("account roundtrip: %+v", got)
	}
	// A second create must fail (setup runs exactly once).
	if err := s.AdminAccountCreate(ctx, AdminUser{Username: "x", PasswordHash: "h", TOTPSecret: "S"}); err == nil {
		t.Fatal("second create must fail")
	}
	if err := s.AdminAccountConfirmTOTP(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = s.AdminAccount(ctx)
	if err != nil || !got.TOTPOn {
		t.Fatalf("after confirm: %+v err %v", got, err)
	}
}

func TestResetDeviceKey(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id := "77777777777777777777777777777777"
	if err := s.SetDevicePubKey(ctx, id, []byte(strings.Repeat("k", 32))); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetDeviceKey(ctx, id); err != nil {
		t.Fatal(err)
	}
	pk, err := s.DevicePubKey(ctx, id)
	if err != nil || pk != nil {
		t.Fatalf("after reset: (%v, %v), want (nil, nil)", pk, err)
	}
	if err := s.ResetDeviceKey(ctx, "no-such"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
}

func TestDevicePubKeyTOFU(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id := "99999999999999999999999999999999"

	// Unknown device: (nil, nil) — the TOFU path, not an error.
	pk, err := s.DevicePubKey(ctx, id)
	if err != nil || pk != nil {
		t.Fatalf("unknown device: (%v, %v), want (nil, nil)", pk, err)
	}

	first := []byte(strings.Repeat("a", 32))
	if err := s.SetDevicePubKey(ctx, id, first); err != nil {
		t.Fatalf("set: %v", err)
	}
	pk, err = s.DevicePubKey(ctx, id)
	if err != nil || !bytes.Equal(pk, first) {
		t.Fatalf("after set: (%v, %v)", pk, err)
	}

	// Rotation (operator-approved reset path): overwrite wins.
	second := []byte(strings.Repeat("b", 32))
	if err := s.SetDevicePubKey(ctx, id, second); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	pk, _ = s.DevicePubKey(ctx, id)
	if !bytes.Equal(pk, second) {
		t.Fatalf("rotation must overwrite, got %x", pk)
	}

	// A later UpsertHost (hub registration) must preserve the key.
	if err := s.UpsertHost(ctx, id, "lab", "windows", "managed", ""); err != nil {
		t.Fatalf("upsert host: %v", err)
	}
	pk, _ = s.DevicePubKey(ctx, id)
	if !bytes.Equal(pk, second) {
		t.Fatal("UpsertHost must not clobber the public key")
	}

	if err := s.SetDevicePubKey(ctx, id, nil); err == nil {
		t.Fatal("empty key must be rejected")
	}
}

func TestWoLMACUpsert(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id := "22222222222222222222222222222222"

	// Fresh registration with a MAC.
	if err := s.UpsertHost(ctx, id, "pc", "windows", "managed", "AA:BB:CC:DD:EE:FF"); err != nil {
		t.Fatal(err)
	}
	d, err := s.GetDevice(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.WoLMAC != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("stored mac %q as-is (hub normalizes)", d.WoLMAC)
	}

	// An update without a MAC (old agent, no wol support) must not erase it.
	if err := s.UpsertHost(ctx, id, "pc", "windows", "managed", ""); err != nil {
		t.Fatal(err)
	}
	d, _ = s.GetDevice(ctx, id)
	if d.WoLMAC != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("empty mac erased stored value: %q", d.WoLMAC)
	}

	// A new MAC (interface changed) overwrites.
	if err := s.UpsertHost(ctx, id, "pc", "windows", "managed", "112233445566"); err != nil {
		t.Fatal(err)
	}
	d, _ = s.GetDevice(ctx, id)
	if d.WoLMAC != "112233445566" {
		t.Fatalf("new mac ignored: %q", d.WoLMAC)
	}

	// A fresh device without MAC has an empty field, not a default MAC.
	id2 := "33333333333333333333333333333333"
	if err := s.UpsertHost(ctx, id2, "laptop", "linux", "managed", ""); err != nil {
		t.Fatal(err)
	}
	d, _ = s.GetDevice(ctx, id2)
	if d.WoLMAC != "" {
		t.Fatalf("fresh device mac = %q, want empty", d.WoLMAC)
	}
}

func TestSessionRecords(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	recs := []SessionRecord{
		{DeviceID: "d1", Controller: "c1", Transport: "relay",
			StartedAt: 1000, EndedAt: 1065, DurationMS: 65000,
			BytesTX: 1 << 20, InputEvents: 42, InputBad: 1, Actions: 2, Transfers: 1, Terms: 1, Audios: 1},
		{DeviceID: "d1", Controller: "c2", Transport: "p2p",
			StartedAt: 2000, EndedAt: 2010, DurationMS: 10000, BytesTX: -1},
		{DeviceID: "d2", Controller: "c1",
			StartedAt: 3000, EndedAt: 3005, DurationMS: 5000, BytesTX: 512},
	}
	for _, r := range recs {
		if err := s.InsertSession(ctx, r); err != nil {
			t.Fatalf("insert %+v: %v", r, err)
		}
	}

	all, err := s.ListSessions(ctx, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("got %d rows, want 3", len(all))
	}
	// Newest first.
	if all[0].DeviceID != "d2" || all[2].Controller != "c1" {
		t.Fatalf("order wrong: %+v", all)
	}
	r := all[2]
	if r.Transport != "relay" || r.DurationMS != 65000 || r.BytesTX != 1<<20 ||
		r.InputEvents != 42 || r.InputBad != 1 || r.Actions != 2 ||
		r.Transfers != 1 || r.Terms != 1 || r.Audios != 1 {
		t.Fatalf("round-trip mismatch: %+v", r)
	}

	one, err := s.ListSessions(ctx, 0, "d1")
	if err != nil {
		t.Fatal(err)
	}
	if len(one) != 2 || one[0].Controller != "c2" || one[1].Controller != "c1" {
		t.Fatalf("device filter wrong: %+v", one)
	}
	if none, _ := s.ListSessions(ctx, 0, "zzz"); len(none) != 0 {
		t.Fatal("unknown device must yield nothing")
	}
	// Limit is honored.
	if few, _ := s.ListSessions(ctx, 1, ""); len(few) != 1 {
		t.Fatal("limit ignored")
	}
}
