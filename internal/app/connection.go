package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/adrg/xdg"
	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/audit"
	"github.com/xywendz/db-fly/internal/platform/config"
	"github.com/xywendz/db-fly/internal/platform/credential"
	"github.com/xywendz/db-fly/internal/provider"
)

// DefaultSQLitePath 返回 SQLite 留空文件路径时使用的默认库：用户数据目录下的 default.db。
// 配置目录由命令行 --data-dir 指定时，默认库也落在同一目录，便于整体备份与清理。
func (a *App) DefaultSQLitePath() string {
	dir := filepath.Dir(a.Config.Path())
	return filepath.Join(dir, "default.db")
}

// DefaultDownloadPath 返回平台识别出的用户下载目录，作为导出目录的默认值。
// Windows 走 Known Folder（跟随“下载”文件夹被重定向的情况），macOS/Linux 尊重 XDG_DOWNLOAD_DIR。
func (a *App) DefaultDownloadPath() string {
	return xdg.UserDirs.Download
}

// resolveSQLiteHost 把 SQLite 的空路径解析为数据目录下的默认库文件。
// 只在会话建立时解析、不回写连接配置，因此跨设备同步不会把本机绝对路径带过去。
func (a *App) resolveSQLiteHost(c domain.ConnectionConfig) domain.ConnectionConfig {
	if c.Kind != domain.KindSQLite {
		return c
	}
	path := strings.TrimSpace(c.Params["file"])
	if path == "" {
		path = strings.TrimSpace(c.Host)
	}
	if path != "" {
		return c
	}
	c.Host = a.DefaultSQLitePath()
	return c
}

// ListConnections 返回全部连接定义（不含密码）。
func (a *App) ListConnections() ([]domain.ConnectionConfig, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	out := make([]domain.ConnectionConfig, len(cfg.Connections))
	copy(out, cfg.Connections)
	for i := range out {
		out[i].Password = ""
	}
	return out, nil
}

// ConnectionPassword 按需返回已保存连接的凭证明文，供编辑表单「显示密码」使用。
// 列表接口始终剔除密码；只有显式调用本接口才会从凭证库读取。
func (a *App) ConnectionPassword(nameOrID string) (string, error) {
	c, err := a.cfgOf(nameOrID)
	if err != nil {
		return "", err
	}
	full, err := a.withPassword(c)
	if err != nil {
		return "", err
	}
	return full.Password, nil
}

// Preferences 返回当前用户偏好。
func (a *App) Preferences() (config.Preferences, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return config.Preferences{}, err
	}
	return cfg.Preferences, nil
}

// SaveConnection 新增或更新连接。
// password 为空且 replacePassword=false 时保留已有凭证（适用于编辑表单不重填密码）。
// replacePassword=true 且 password 为空时表示清空密码。
func (a *App) SaveConnection(c domain.ConnectionConfig, password string, replacePassword bool) (domain.ConnectionConfig, error) {
	if err := ValidateConnection(c); err != nil {
		return domain.ConnectionConfig{}, err
	}
	if _, err := provider.Get(c.Kind); err != nil {
		return domain.ConnectionConfig{}, err
	}

	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	cfg, err := a.loadConfig()
	if err != nil {
		return domain.ConnectionConfig{}, err
	}
	isNew := c.ID == ""
	if isNew {
		c.ID = NewID()
	}
	for _, existing := range cfg.Connections {
		if existing.Name == c.Name && existing.ID != c.ID {
			return domain.ConnectionConfig{}, domain.NewError(domain.CodeValidation, "connection",
				"连接名称 %q 已存在", c.Name)
		}
	}
	if c.TimeoutSec <= 0 {
		c.TimeoutSec = 15
	}
	// 分组名归一化：空字符串表示未分组（直接显示在资源管理器根层级）。
	// 连接表单允许直接填写新分组名，因此这里把新分组登记到分组列表，保证树形视图可展开。
	c.Group = strings.TrimSpace(c.Group)
	if c.Group != "" {
		group, err := normalizeConnectionGroupName(c.Group)
		if err != nil {
			return domain.ConnectionConfig{}, err
		}
		c.Group = group
	}
	c.Password = ""
	c.UpdatedAt = time.Now()

	if replacePassword || password != "" {
		if password == "" {
			if err := a.Secrets.Delete(c.SecretKey()); err != nil && !errors.Is(err, credential.ErrNotFound) {
				return domain.ConnectionConfig{}, err
			}
		} else if err := a.Secrets.Put(c.SecretKey(), password); err != nil {
			return domain.ConnectionConfig{}, err
		}
	} else if isNew {
		if err := a.Secrets.Put(c.SecretKey(), ""); err != nil {
			return domain.ConnectionConfig{}, err
		}
	}

	// 先补齐旧配置中隐含的分组（顺序稳定），再写入连接与分组引用：
	// 这样「在连接表单里填新分组名」会把新分组追加到列表末尾，而不是按名称插到中间。
	config.EnsureConnectionGroups(cfg)
	config.UpsertConnection(cfg, c)
	if c.Group != "" {
		config.AddConnectionGroup(cfg, c.Group)
	}
	if err := a.saveConfig(cfg); err != nil {
		return domain.ConnectionConfig{}, err
	}
	a.DropSession(c.ID)
	a.Audit.Log(audit.Entry{Connection: c.Name, Kind: string(c.Kind), Action: "save_connection", OK: true})
	return c, nil
}

// RemoveConnection 删除连接及其凭证。
func (a *App) RemoveConnection(nameOrID string) error {
	c, err := a.cfgOf(nameOrID)
	if err != nil {
		return err
	}
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	if !config.RemoveConnection(cfg, c.ID) {
		return domain.NewError(domain.CodeNotFound, "connection", "连接 %q 不存在", nameOrID)
	}
	config.AddSyncTombstone(cfg, domain.SyncTombConnection, c.ID, time.Now())
	if err := a.saveConfig(cfg); err != nil {
		return err
	}
	a.DropSession(c.ID)
	if err := a.Secrets.Delete(c.SecretKey()); err != nil && !errors.Is(err, credential.ErrNotFound) {
		return err
	}
	a.Audit.Log(audit.Entry{Connection: c.Name, Kind: string(c.Kind), Action: "remove_connection", OK: true})
	return nil
}

// TestConnection 使用表单中的临时参数测试连通性，不写入配置、不进入会话缓存。
func (a *App) TestConnection(ctx context.Context, c domain.ConnectionConfig, password string) (domain.ServerInfo, error) {
	if err := ValidateConnection(c); err != nil {
		return domain.ServerInfo{}, err
	}
	c = a.resolveSQLiteHost(c)
	c.Password = password
	openCtx, cancel := context.WithTimeout(ctx, c.EffectiveTimeout())
	defer cancel()

	s, err := provider.Open(openCtx, c)
	if err != nil {
		a.Audit.Log(audit.Entry{Connection: c.Name, Kind: string(c.Kind), Action: "test_connection", OK: false, Error: err.Error()})
		return domain.ServerInfo{}, err
	}
	defer s.Close()

	info, err := s.ServerInfo(ctx)
	if err != nil {
		return domain.ServerInfo{}, err
	}
	a.Audit.Log(audit.Entry{Connection: c.Name, Kind: string(c.Kind), Action: "test_connection", OK: true})
	return info, nil
}

// TestSavedConnection 测试已保存的连接（自动读取凭证）。
func (a *App) TestSavedConnection(ctx context.Context, nameOrID string) (domain.ServerInfo, error) {
	c, err := a.cfgOf(nameOrID)
	if err != nil {
		return domain.ServerInfo{}, err
	}
	full, err := a.withPassword(c)
	if err != nil {
		return domain.ServerInfo{}, err
	}
	return a.TestConnection(ctx, full, full.Password)
}

// KindCapabilities 返回某数据库类型的能力集合，供表现层动态生成菜单。
func KindCapabilities(k domain.Kind) (domain.CapabilitySet, error) {
	return provider.Capabilities(k)
}
