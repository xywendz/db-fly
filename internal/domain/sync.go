// 同步载荷与合并规则。
//
// 这里只放纯函数：不依赖网络、文件系统或 Wails，方便用单元测试穷举
// 多设备并发修改（新增/删除/修改/冲突/ tombstone 过期）的组合。
package domain

import (
	"encoding/json"
	"sort"
	"time"
)

// SyncSchemaVersion 是同步载荷的版本号。结构不兼容时递增，旧版本数据会被忽略。
const SyncSchemaVersion = 1

// SyncTombstoneKind 标识删除记录对应的数据类型。
type SyncTombstoneKind string

const (
	SyncTombConnection SyncTombstoneKind = "connection"
	SyncTombGroup      SyncTombstoneKind = "group"
	SyncTombFolder     SyncTombstoneKind = "folder"
	SyncTombQuery      SyncTombstoneKind = "query"
)

// SyncTombstone 是一条删除标记。没有它，另一台设备无法区分
// "对端没有这条记录" 和 "对端删掉了这条记录"。
type SyncTombstone struct {
	Kind      SyncTombstoneKind `json:"kind"`
	ID        string            `json:"id"`
	DeletedAt time.Time         `json:"deleted_at"`
}

// SyncSavedQuery 是收藏脚本在同步载荷中的表示，字段与 config.SavedQuery 一致。
// 在 domain 中单独定义是为了避免 domain -> config 的反向依赖。
type SyncSavedQuery struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Folder     string    `json:"folder,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	Connection string    `json:"connection,omitempty"`
	Database   string    `json:"database,omitempty"`
	Collection string    `json:"collection,omitempty"`
	Language   string    `json:"language,omitempty"`
	Text       string    `json:"text"`
	UpdatedAt  time.Time `json:"updated_at,omitzero"`
}

// SyncPayload 是 Gist 中保存的完整同步载荷。
//
// 只包含非敏感的用户元数据：连接密码、查询历史、偏好设置与审计日志都不在载荷里。
// 同步失败时各设备仍保留自己的凭证与本地历史。
type SyncPayload struct {
	Schema           int                `json:"schema"`
	DeviceID         string             `json:"device_id"`
	UpdatedAt        time.Time          `json:"updated_at,omitzero"`
	Connections      []ConnectionConfig `json:"connections"`
	ConnectionGroups []string           `json:"connection_groups"`
	SavedFolders     []string           `json:"saved_folders"`
	SavedQueries     []SyncSavedQuery   `json:"saved_queries"`
	Tombstones       []SyncTombstone    `json:"tombstones"`
	// Passwords 是加密后的连接密码，键为连接 ID；连接与收藏本身保持明文。
	Passwords map[string]string `json:"passwords,omitempty"`
}

// EmptySyncPayload 返回切片均已初始化的空载荷，便于 JSON 直接遍历。
func EmptySyncPayload() SyncPayload {
	return SyncPayload{
		Schema:           SyncSchemaVersion,
		Connections:      []ConnectionConfig{},
		ConnectionGroups: []string{},
		SavedFolders:     []string{},
		SavedQueries:     []SyncSavedQuery{},
		Tombstones:       []SyncTombstone{},
		Passwords:        map[string]string{},
	}
}

// SanitizeForSync 去掉所有不应离开本机的字段，并归一化空切片。
func SanitizeForSync(p SyncPayload) SyncPayload {
	out := EmptySyncPayload()
	out.DeviceID = p.DeviceID
	out.UpdatedAt = p.UpdatedAt
	out.Connections = make([]ConnectionConfig, 0, len(p.Connections))
	for _, c := range p.Connections {
		c.Password = "" // 凭证只存在本机加密凭证库中
		out.Connections = append(out.Connections, c)
	}
	out.ConnectionGroups = append([]string{}, p.ConnectionGroups...)
	out.SavedFolders = append([]string{}, p.SavedFolders...)
	out.SavedQueries = append([]SyncSavedQuery{}, p.SavedQueries...)
	out.Passwords = make(map[string]string, len(p.Passwords))
	for id, sealed := range p.Passwords {
		if id != "" && sealed != "" {
			out.Passwords[id] = sealed
		}
	}
	for _, t := range p.Tombstones {
		if t.ID == "" || t.DeletedAt.IsZero() {
			continue
		}
		out.Tombstones = append(out.Tombstones, t)
	}
	return out
}

// tombstoneTTL 是删除标记的保留时长：超过后旧删除不会再压过新的同名记录。
const tombstoneTTL = 90 * 24 * time.Hour

// MergeSync 以 base 为共同祖先，把 local 与 remote 合并成新载荷。
//
// 规则：
//   - 双方一致 → 直接取；
//   - 只有一方相对 base 变化 → 取变化方；
//   - 双方都改 → 时间戳新者胜；时间相同或都缺失时用规范化 JSON 字典序裁决，保证收敛；
//   - 删除 vs 修改 → 修改优先（避免误删数据），修改时间早于删除时间除外；
//   - tombstone 超过 90 天后被清除。
func MergeSync(base, local, remote SyncPayload, now time.Time) SyncPayload {
	out := EmptySyncPayload()
	out.DeviceID = local.DeviceID
	out.UpdatedAt = now

	bt := tombstonesByKind(base.Tombstones)
	lt := tombstonesByKind(local.Tombstones)
	rt := tombstonesByKind(remote.Tombstones)

	var tombs map[string]time.Time

	out.Connections, tombs = mergeRecords(base.Connections, local.Connections, remote.Connections,
		bt[SyncTombConnection], lt[SyncTombConnection], rt[SyncTombConnection],
		func(c ConnectionConfig) string { return c.ID },
		func(c ConnectionConfig) time.Time { return c.UpdatedAt },
		func(a, b ConnectionConfig) bool { return canonicalJSON(a) == canonicalJSON(b) },
		func(a, _ ConnectionConfig) ConnectionConfig { return a }, now)
	collectTombstones(&out, SyncTombConnection, tombs)

	out.ConnectionGroups, tombs = mergeNames(base.ConnectionGroups, local.ConnectionGroups, remote.ConnectionGroups,
		bt[SyncTombGroup], lt[SyncTombGroup], rt[SyncTombGroup], now)
	collectTombstones(&out, SyncTombGroup, tombs)

	out.SavedFolders, tombs = mergeNames(base.SavedFolders, local.SavedFolders, remote.SavedFolders,
		bt[SyncTombFolder], lt[SyncTombFolder], rt[SyncTombFolder], now)
	collectTombstones(&out, SyncTombFolder, tombs)

	out.SavedQueries, tombs = mergeRecords(base.SavedQueries, local.SavedQueries, remote.SavedQueries,
		bt[SyncTombQuery], lt[SyncTombQuery], rt[SyncTombQuery],
		func(q SyncSavedQuery) string { return q.ID },
		func(q SyncSavedQuery) time.Time { return q.UpdatedAt },
		func(a, b SyncSavedQuery) bool { return canonicalJSON(a) == canonicalJSON(b) },
		func(a, _ SyncSavedQuery) SyncSavedQuery { return a }, now)
	collectTombstones(&out, SyncTombQuery, tombs)

	out.Passwords = mergePasswords(base.Passwords, local.Passwords, remote.Passwords)
	// 连接被删除后不再保留其密码密文。
	live := make(map[string]bool, len(out.Connections))
	for _, c := range out.Connections {
		live[c.ID] = true
	}
	for id := range out.Passwords {
		if !live[id] {
			delete(out.Passwords, id)
		}
	}

	sort.Slice(out.Tombstones, func(i, j int) bool {
		if out.Tombstones[i].Kind != out.Tombstones[j].Kind {
			return out.Tombstones[i].Kind < out.Tombstones[j].Kind
		}
		return out.Tombstones[i].ID < out.Tombstones[j].ID
	})
	return out
}

func collectTombstones(out *SyncPayload, kind SyncTombstoneKind, tombs map[string]time.Time) {
	for id, at := range tombs {
		out.Tombstones = append(out.Tombstones, SyncTombstone{Kind: kind, ID: id, DeletedAt: at})
	}
}

func canonicalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func tombstonesByKind(list []SyncTombstone) map[SyncTombstoneKind]map[string]time.Time {
	out := map[SyncTombstoneKind]map[string]time.Time{}
	for _, t := range list {
		m := out[t.Kind]
		if m == nil {
			m = map[string]time.Time{}
			out[t.Kind] = m
		}
		if cur, ok := m[t.ID]; !ok || t.DeletedAt.After(cur) {
			m[t.ID] = t.DeletedAt
		}
	}
	return out
}

// syncState 描述某条记录在一台设备上的状态：存在、已删除、从未出现。
type syncState[T any] struct {
	present bool
	record  T
	at      time.Time
	deleted bool
}

func stateOf[T any](records []T, tombs map[string]time.Time, idOf func(T) string, timeOf func(T) time.Time) map[string]syncState[T] {
	out := map[string]syncState[T]{}
	for _, r := range records {
		id := idOf(r)
		out[id] = syncState[T]{present: true, record: r, at: timeOf(r)}
	}
	for id, at := range tombs {
		if _, ok := out[id]; ok {
			continue
		}
		out[id] = syncState[T]{deleted: true, at: at}
	}
	return out
}

func sameState[T any](a, b syncState[T], equal func(T, T) bool) bool {
	if a.present != b.present || a.deleted != b.deleted {
		return false
	}
	if a.present {
		return equal(a.record, b.record)
	}
	return true
}

// mergeRecords 是各类型集合共用的三方合并实现。
func mergeRecords[T any](
	base, local, remote []T,
	baseT, localT, remoteT map[string]time.Time,
	idOf func(T) string,
	timeOf func(T) time.Time,
	equal func(T, T) bool,
	mergeFields func(T, T) T,
	now time.Time,
) ([]T, map[string]time.Time) {
	bs := stateOf(base, baseT, idOf, timeOf)
	ls := stateOf(local, localT, idOf, timeOf)
	rs := stateOf(remote, remoteT, idOf, timeOf)

	ids := map[string]struct{}{}
	for id := range bs {
		ids[id] = struct{}{}
	}
	for id := range ls {
		ids[id] = struct{}{}
	}
	for id := range rs {
		ids[id] = struct{}{}
	}

	merged := make([]T, 0, len(ids))
	tombs := map[string]time.Time{}
	for id := range ids {
		b, l, r := bs[id], ls[id], rs[id]
		winner := resolveState(b, l, r, equal, mergeFields)
		switch {
		case winner.present:
			merged = append(merged, winner.record)
		case winner.deleted && !winner.at.IsZero() && now.Sub(winner.at) <= tombstoneTTL:
			tombs[id] = winner.at
		}
	}
	sort.Slice(merged, func(i, j int) bool { return idOf(merged[i]) < idOf(merged[j]) })
	return merged, tombs
}

// mergeNames 合并分组/目录这类有序名称列表：保留本机顺序，再补上对端新增项。
// 各设备落地同一份合并结果后顺序自然收敛。
func mergeNames(base, local, remote []string, baseT, localT, remoteT map[string]time.Time, now time.Time) ([]string, map[string]time.Time) {
	identity := func(s string) string { return s }
	zeroTime := func(string) time.Time { return time.Time{} }
	merged, tombs := mergeRecords(base, local, remote, baseT, localT, remoteT,
		identity, zeroTime, func(a, b string) bool { return a == b },
		func(a, _ string) string { return a }, now)
	present := make(map[string]bool, len(merged))
	for _, name := range merged {
		present[name] = true
	}
	out := make([]string, 0, len(merged))
	seen := map[string]bool{}
	for _, list := range [][]string{local, remote, base} {
		for _, name := range list {
			if present[name] && !seen[name] {
				out = append(out, name)
				seen[name] = true
			}
		}
	}
	return out, tombs
}

// mergePasswords 合并加密后的密码：任一方有就保留；双方都有且不同时用
// 密文字典序对称裁决，保证两端收敛到同一份值。
func mergePasswords(base, local, remote map[string]string) map[string]string {
	out := make(map[string]string)
	ids := make(map[string]struct{})
	for _, m := range []map[string]string{base, local, remote} {
		for id := range m {
			ids[id] = struct{}{}
		}
	}
	for id := range ids {
		l, r := local[id], remote[id]
		var chosen string
		switch {
		case l == "" || r == "":
			chosen = l
			if chosen == "" {
				chosen = r
			}
			if chosen == "" {
				chosen = base[id]
			}
		case l == r:
			chosen = l
		case l > r:
			chosen = l
		default:
			chosen = r
		}
		if chosen != "" {
			out[id] = chosen
		}
	}
	return out
}

func resolveState[T any](base, local, remote syncState[T], equal func(T, T) bool, mergeFields func(T, T) T) syncState[T] {
	if sameState(local, remote, equal) {
		return local
	}
	if sameState(base, local, equal) {
		return remote
	}
	if sameState(base, remote, equal) {
		return local
	}

	// 双方都变了。修改优先于删除；同为删除取较新的时间。
	if local.deleted && remote.present {
		if remote.at.Equal(local.at) || remote.at.After(local.at) {
			return remote
		}
		return local
	}
	if remote.deleted && local.present {
		if local.at.Equal(remote.at) || local.at.After(remote.at) {
			return local
		}
		return remote
	}
	if local.deleted && remote.deleted {
		if local.at.After(remote.at) {
			return local
		}
		return remote
	}

	if local.at.After(remote.at) {
		return local
	}
	if remote.at.After(local.at) {
		return remote
	}
	// 时间完全相同：用规范化 JSON 字典序做对称裁决，两端都会得到同一结果。
	if canonicalJSON(local.record) >= canonicalJSON(remote.record) {
		return syncState[T]{present: true, record: mergeFields(local.record, remote.record), at: local.at}
	}
	return syncState[T]{present: true, record: mergeFields(remote.record, local.record), at: remote.at}
}
