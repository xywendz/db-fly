package config

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
)

func TestSyncStateStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := NewSyncStateStore(dir)

	first, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if first.DeviceID == "" {
		t.Fatal("首次加载应生成设备 ID")
	}
	second, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if first.DeviceID != second.DeviceID {
		t.Fatalf("设备 ID 应持久化: %q != %q", first.DeviceID, second.DeviceID)
	}

	want := SyncState{
		DeviceID:      first.DeviceID,
		GistID:        "g1",
		Login:         "octocat",
		LastSuccessAt: time.Date(2026, 12, 8, 1, 2, 3, 0, time.UTC),
		LastETag:      `"v1"`,
		BaseHash:      "deadbeef",
	}
	if err := s.Save(want); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.GistID != "g1" || got.Login != "octocat" || got.LastETag != `"v1"` || got.BaseHash != "deadbeef" || !got.LastSuccessAt.Equal(want.LastSuccessAt) {
		t.Fatalf("同步状态回读异常: %+v", got)
	}
}

func TestSyncStateStoreBaseRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := NewSyncStateStore(dir)

	base, err := s.LoadBase()
	if err != nil {
		t.Fatal(err)
	}
	if len(base.Connections) != 0 || base.Schema != domain.SyncSchemaVersion {
		t.Fatalf("空基线异常: %+v", base)
	}

	want := domain.EmptySyncPayload()
	want.Connections = []domain.ConnectionConfig{{ID: "c1", Name: "local", Password: "secret"}}
	want.ConnectionGroups = []string{"prod"}
	if err := s.SaveBase(want); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadBase()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Connections) != 1 || got.Connections[0].Password != "" || len(got.ConnectionGroups) != 1 {
		t.Fatalf("基线回读异常: %+v", got)
	}
	if _, err := filepath.Abs(filepath.Join(dir, FileSyncBase)); err != nil {
		t.Fatal(err)
	}
}
