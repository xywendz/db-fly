package bridge

import (
	"github.com/xywendz/db-fly/internal/platform/config"
	"github.com/xywendz/db-fly/internal/provider"
	"github.com/xywendz/db-fly/internal/selfupdate"
)

// ListHistory 返回最近的查询/导入历史（最新在前），limit<=0 表示全部。
func (b *Bridge) ListHistory(limit int) ([]config.QueryHistoryEntry, error) {
	return b.app.ListHistory(limit)
}

// ClearHistory 清空全部查询历史。
func (b *Bridge) ClearHistory() (bool, error) {
	if err := b.app.ClearHistory(); err != nil {
		return false, err
	}
	return true, nil
}

// ListSavedQueries 返回全部收藏。
func (b *Bridge) ListSavedQueries() ([]config.SavedQuery, error) {
	return b.app.ListSavedQueries()
}

// SaveSavedQuery 新增或更新收藏，名称必须唯一。
func (b *Bridge) SaveSavedQuery(q config.SavedQuery) (config.SavedQuery, error) {
	return b.app.SaveSavedQuery(q)
}

// DeleteSavedQuery 按 ID 或名称删除收藏。
func (b *Bridge) DeleteSavedQuery(nameOrID string) (bool, error) {
	if err := b.app.DeleteSavedQuery(nameOrID); err != nil {
		return false, err
	}
	return true, nil
}

// ListSavedFolders 返回全部收藏目录。
func (b *Bridge) ListSavedFolders() ([]string, error) {
	return b.app.ListSavedFolders()
}

// SaveSavedFolder 新建收藏目录。
func (b *Bridge) SaveSavedFolder(name string) ([]string, error) {
	return b.app.SaveSavedFolder(name)
}

// RenameSavedFolder 重命名收藏目录并迁移其中的收藏。
func (b *Bridge) RenameSavedFolder(oldName, newName string) ([]string, error) {
	return b.app.RenameSavedFolder(oldName, newName)
}

// DeleteSavedFolder 删除收藏目录并把其中收藏移回根目录。
func (b *Bridge) DeleteSavedFolder(name string) ([]string, error) {
	return b.app.DeleteSavedFolder(name)
}

// ListPreferences 返回当前偏好。
func (b *Bridge) ListPreferences() (config.Preferences, error) {
	return b.app.Preferences()
}

// SavePreferences 持久化偏好。
func (b *Bridge) SavePreferences(p config.Preferences) (bool, error) {
	if err := b.app.SavePreferences(p); err != nil {
		return false, err
	}
	return true, nil
}

// Info 返回运行时信息。
func (b *Bridge) Info() (AppInfo, error) {
	kinds := make([]string, 0)
	for _, k := range provider.Kinds() {
		kinds = append(kinds, string(k))
	}
	return AppInfo{
		Name:              "db-fly",
		Version:           b.version,
		DataDir:            b.dataDir,
		DefaultSQLitePath:  b.app.DefaultSQLitePath(),
		DefaultDownloadDir: b.app.DefaultDownloadPath(),
		SecretsName:        b.secretsName,
		Kinds:             kinds,
		Repository:        selfupdate.Repository,
	}, nil
}
