package domain

import (
	"testing"
	"time"
)

var (
	syncT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	syncT1 = syncT0.Add(time.Hour)
	syncT2 = syncT0.Add(2 * time.Hour)
	syncT3 = syncT0.Add(3 * time.Hour)
)

func syncConn(id, name string, at time.Time) ConnectionConfig {
	return ConnectionConfig{ID: id, Name: name, UpdatedAt: at}
}

func syncPayload(conns []ConnectionConfig, tombs ...SyncTombstone) SyncPayload {
	p := EmptySyncPayload()
	p.Connections = conns
	p.Tombstones = tombs
	return p
}

func syncFindConn(list []ConnectionConfig, id string) (ConnectionConfig, bool) {
	for _, c := range list {
		if c.ID == id {
			return c, true
		}
	}
	return ConnectionConfig{}, false
}

func TestSanitizeForSync(t *testing.T) {
	p := EmptySyncPayload()
	p.Connections = []ConnectionConfig{{ID: "c1", Password: "secret"}}
	p.Tombstones = []SyncTombstone{
		{Kind: SyncTombConnection, ID: "gone", DeletedAt: syncT1},
		{Kind: SyncTombConnection, ID: "bad"},
	}

	got := SanitizeForSync(p)
	if got.Connections[0].Password != "" {
		t.Fatalf("连接密码不应进入同步载荷: %+v", got.Connections[0])
	}
	if len(got.Tombstones) != 1 {
		t.Fatalf("无时间 tombstone 应丢弃，得到 %d 条", len(got.Tombstones))
	}
}

func TestMergeSyncOneSideChanges(t *testing.T) {
	base := syncPayload([]ConnectionConfig{syncConn("c1", "old", syncT0)})
	local := syncPayload([]ConnectionConfig{syncConn("c1", "local", syncT1)})
	remote := syncPayload([]ConnectionConfig{syncConn("c1", "old", syncT0)})

	got := MergeSync(base, local, remote, syncT2)
	if c, ok := syncFindConn(got.Connections, "c1"); !ok || c.Name != "local" {
		t.Fatalf("应取本地修改，得到 %+v", got.Connections)
	}
	got = MergeSync(base, remote, local, syncT2)
	if c, ok := syncFindConn(got.Connections, "c1"); !ok || c.Name != "local" {
		t.Fatalf("对称场景应取远端修改，得到 %+v", got.Connections)
	}
}

func TestMergeSyncBothChangedNewerWins(t *testing.T) {
	base := syncPayload([]ConnectionConfig{syncConn("c1", "old", syncT0)})
	local := syncPayload([]ConnectionConfig{syncConn("c1", "local", syncT1)})
	remote := syncPayload([]ConnectionConfig{syncConn("c1", "remote", syncT2)})

	got := MergeSync(base, local, remote, syncT3)
	if c, _ := syncFindConn(got.Connections, "c1"); c.Name != "remote" {
		t.Fatalf("较新的远端修改应胜出，得到 %q", c.Name)
	}
}

func TestMergeSyncTieIsDeterministic(t *testing.T) {
	base := syncPayload([]ConnectionConfig{syncConn("c1", "old", syncT0)})
	local := syncPayload([]ConnectionConfig{syncConn("c1", "local", syncT1)})
	remote := syncPayload([]ConnectionConfig{syncConn("c1", "remote", syncT1)})

	a := MergeSync(base, local, remote, syncT2)
	b := MergeSync(base, remote, local, syncT2)
	if canonicalJSON(a) != canonicalJSON(b) {
		t.Fatalf("时间相同时两端必须收敛:\nA=%s\nB=%s", canonicalJSON(a), canonicalJSON(b))
	}
}

func TestMergeSyncDeleteVersusEdit(t *testing.T) {
	base := syncPayload([]ConnectionConfig{syncConn("c1", "old", syncT0)})

	local := syncPayload(nil, SyncTombstone{Kind: SyncTombConnection, ID: "c1", DeletedAt: syncT1})
	remote := syncPayload([]ConnectionConfig{syncConn("c1", "edited", syncT2)})
	got := MergeSync(base, local, remote, syncT3)
	if c, ok := syncFindConn(got.Connections, "c1"); !ok || c.Name != "edited" {
		t.Fatalf("修改应优先于更早的删除，得到 %+v", got.Connections)
	}
	if len(got.Tombstones) != 0 {
		t.Fatalf("复活后不应残留 tombstone: %+v", got.Tombstones)
	}

	local = syncPayload(nil, SyncTombstone{Kind: SyncTombConnection, ID: "c1", DeletedAt: syncT3})
	remote = syncPayload([]ConnectionConfig{syncConn("c1", "edited", syncT2)})
	got = MergeSync(base, local, remote, syncT3.Add(time.Hour))
	if _, ok := syncFindConn(got.Connections, "c1"); ok {
		t.Fatalf("较新的删除应胜出，得到 %+v", got.Connections)
	}
	if len(got.Tombstones) != 1 {
		t.Fatalf("应保留一条 tombstone: %+v", got.Tombstones)
	}
}

func TestMergeSyncGroupsUnion(t *testing.T) {
	base := EmptySyncPayload()
	base.ConnectionGroups = []string{"g1"}
	local := EmptySyncPayload()
	local.ConnectionGroups = []string{"g1", "g2"}
	remote := EmptySyncPayload()
	remote.ConnectionGroups = []string{"g1", "g3"}

	got := MergeSync(base, local, remote, syncT3)
	if len(got.ConnectionGroups) != 3 {
		t.Fatalf("分组应取并集，得到 %+v", got.ConnectionGroups)
	}
	found := map[string]bool{}
	for _, g := range got.ConnectionGroups {
		found[g] = true
	}
	for _, want := range []string{"g1", "g2", "g3"} {
		if !found[want] {
			t.Fatalf("缺少分组 %q: %+v", want, got.ConnectionGroups)
		}
	}
}

func TestMergeSyncSavedQueries(t *testing.T) {
	base := EmptySyncPayload()
	base.SavedQueries = []SyncSavedQuery{{ID: "q1", Name: "old", UpdatedAt: syncT0}}
	local := EmptySyncPayload()
	local.SavedQueries = []SyncSavedQuery{{ID: "q1", Name: "local", UpdatedAt: syncT1}}
	remote := EmptySyncPayload()
	remote.SavedQueries = []SyncSavedQuery{{ID: "q1", Name: "remote", UpdatedAt: syncT2}}

	got := MergeSync(base, local, remote, syncT3)
	if len(got.SavedQueries) != 1 || got.SavedQueries[0].Name != "remote" {
		t.Fatalf("收藏脚本应按更新时间合并，得到 %+v", got.SavedQueries)
	}
}

func TestMergeSyncPrunesOldTombstones(t *testing.T) {
	base, local, remote := EmptySyncPayload(), EmptySyncPayload(), EmptySyncPayload()
	remote.Tombstones = []SyncTombstone{{Kind: SyncTombConnection, ID: "old", DeletedAt: syncT0.Add(-100 * 24 * time.Hour)}}

	got := MergeSync(base, local, remote, syncT0)
	if len(got.Tombstones) != 0 {
		t.Fatalf("超过 90 天的 tombstone 应清除: %+v", got.Tombstones)
	}
}
