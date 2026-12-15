package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestStatusSnapshotIdleCheckKeepsWebFreshWithoutRewriting(t *testing.T) {
	isolatedGatewayConfig(t)
	now := time.Now()
	start := now.Add(-30 * time.Second).Unix()
	snap := statusSnapshot{UpdatedAt: start, AlertSource: alertSourceSnapshot,
		Accounts: []accountSnapshot{{Path: "workbuddy-test.json", State: "active"}}}
	if wrote, err := persistStatusSnapshot(snap); err != nil || !wrote {
		t.Fatalf("initial write = %t, %v", wrote, err)
	}
	before, err := os.ReadFile(statusSnapshotFile)
	if err != nil {
		t.Fatal(err)
	}
	oldInfo, err := os.Stat(statusSnapshotFile)
	if err != nil {
		t.Fatal(err)
	}
	snap.UpdatedAt = now.Unix()
	if wrote, err := persistStatusSnapshot(snap); err != nil || wrote {
		t.Fatalf("unchanged check wrote = %t, %v", wrote, err)
	}
	after, err := os.ReadFile(statusSnapshotFile)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(statusSnapshotFile)
	if err != nil || !os.SameFile(oldInfo, info) || !bytes.Equal(before, after) {
		t.Fatal("unchanged status must leave the existing file untouched")
	}
	for _, tc := range []struct {
		path string
		fn   http.HandlerFunc
	}{
		{"/admin/api/status", handleWebUIStatus},
		{"/admin/api/models", handleWebUIModels},
		{"/admin/api/account-alerts", handleWebUIAccountAlerts},
	} {
		rec := httptest.NewRecorder()
		tc.fn.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		var body struct {
			Stale *bool `json:"stale"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Stale == nil || *body.Stale {
			t.Fatalf("%s should see the successful check, HTTP %d: %s", tc.path, rec.Code, rec.Body)
		}
	}
	cached, err := readStatusSnapshot()
	if err != nil || cached.UpdatedAt != start || cached.checkedAt != now.Unix() || !cached.isStale(now.Add(16*time.Second)) {
		t.Fatalf("check and file times should be distinct, and old checks still go stale: %+v, %v", cached, err)
	}

	snap.UpdatedAt = start + int64(statusWriteInterval/time.Second)
	if wrote, err := persistStatusSnapshot(snap); err != nil || !wrote {
		t.Fatalf("idle status must still be written at the deadline: wrote=%t err=%v", wrote, err)
	}
	after, err = os.ReadFile(statusSnapshotFile)
	var disk statusSnapshot
	if err != nil || json.Unmarshal(after, &disk) != nil || disk.UpdatedAt != snap.UpdatedAt || disk.checkedAt != 0 {
		t.Fatalf("file should retain the existing JSON format and new write time: %s, %v", after, err)
	}
}

func TestStatusSnapshotCooldownExpiryAndWriteRetry(t *testing.T) {
	isolateAdminFeatures(t)
	now := time.Now().Truncate(time.Second)
	accounts = []*Account{{Path: "workbuddy-test.json", Auth: &StoredAuth{}, CooldownUntil: now.Add(2 * time.Second)}}
	initial := buildStatusSnapshot(now, "snapshot-test")
	if wrote, err := persistStatusSnapshot(initial); err != nil || !wrote || initial.Accounts[0].State != "cooldown" {
		t.Fatalf("initial cooldown snapshot: wrote=%t err=%v state=%s", wrote, err, initial.Accounts[0].State)
	}
	next := buildStatusSnapshot(now.Add(statusCheckInterval), "snapshot-test")
	if next.Accounts[0].State != "active" {
		t.Fatalf("clock crossing cooldown deadline must update state: %+v", next.Accounts)
	}
	tmp := statusSnapshotFile + ".tmp"
	if err := os.Mkdir(tmp, 0700); err != nil {
		t.Fatal(err)
	}
	if wrote, err := persistStatusSnapshot(next); err == nil || wrote {
		t.Fatalf("failed write was reported as success: wrote=%t err=%v", wrote, err)
	}
	before, err := readStatusSnapshot()
	if err != nil || before.Accounts[0].State != "cooldown" || before.checkedAt != initial.UpdatedAt {
		t.Fatalf("failed write must not advance freshness or replace the last complete snapshot: %+v, %v", before, err)
	}
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if wrote, err := persistStatusSnapshot(next); err != nil || !wrote {
		t.Fatalf("next check must retry the change: wrote=%t err=%v", wrote, err)
	}
	got, err := readStatusSnapshot()
	if err != nil || got.Accounts[0].State != "active" || got.UpdatedAt != next.UpdatedAt {
		t.Fatalf("cooldown expiry must be visible immediately after retry: %+v, %v", got, err)
	}
	if err := os.Remove(statusSnapshotFile); err != nil {
		t.Fatal(err)
	}
	if wrote, err := persistStatusSnapshot(next); err != nil || !wrote {
		t.Fatalf("a missing snapshot must be recreated even if content is unchanged: wrote=%t err=%v", wrote, err)
	}
}
