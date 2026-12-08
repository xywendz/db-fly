package app

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/config"
)

const (
	// maxConnectionGroupName 限制分组名长度（按字符计数），避免侧栏被超长名称撑开。
	maxConnectionGroupName = 40
	// maxConnectionGroups 限制分组数量，避免资源管理器出现不可用的长列表。
	maxConnectionGroups = 100
)

// normalizeConnectionGroupName 统一分组名的空白处理与校验。
// 分组名同时是连接的引用键，因此必须是稳定的短字符串（见 project.md 8.2 不变量）。
func normalizeConnectionGroupName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", domain.NewError(domain.CodeValidation, "connection_group", "分组名称不能为空")
	}
	if utf8.RuneCountInString(name) > maxConnectionGroupName {
		return "", domain.NewError(domain.CodeValidation, "connection_group",
			"分组名称不能超过 %d 个字符", maxConnectionGroupName)
	}
	return name, nil
}

// ListConnectionGroups 返回全部连接分组（按展示顺序，已补齐旧配置中隐含的分组）。
func (a *App) ListConnectionGroups() ([]string, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	return config.CollectConnectionGroups(cfg), nil
}

// SaveConnectionGroup 新建分组：同名视为已存在（幂等），新分组追加到列表末尾。
func (a *App) SaveConnectionGroup(name string) ([]string, error) {
	name, err := normalizeConnectionGroupName(name)
	if err != nil {
		return nil, err
	}
	var groups []string
	err = a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureConnectionGroups(cfg)
		if !config.HasConnectionGroup(cfg, name) && len(cfg.ConnectionGroups) >= maxConnectionGroups {
			return domain.NewError(domain.CodeValidation, "connection_group",
				"分组数量已达上限（%d）", maxConnectionGroups)
		}
		config.AddConnectionGroup(cfg, name)
		groups = config.CollectConnectionGroups(cfg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return groups, nil
}

// RenameConnectionGroup 重命名分组，并同步迁移组内连接的引用。
func (a *App) RenameConnectionGroup(oldName, newName string) ([]string, error) {
	oldName = strings.TrimSpace(oldName)
	newName, err := normalizeConnectionGroupName(newName)
	if err != nil {
		return nil, err
	}
	if oldName == newName {
		return a.ListConnectionGroups()
	}
	var groups []string
	err = a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureConnectionGroups(cfg)
		if !config.HasConnectionGroup(cfg, oldName) {
			return domain.NewError(domain.CodeNotFound, "connection_group", "分组 %q 不存在", oldName)
		}
		if config.HasConnectionGroup(cfg, newName) {
			return domain.NewError(domain.CodeValidation, "connection_group", "分组 %q 已存在", newName)
		}
		config.RenameConnectionGroup(cfg, oldName, newName)
		groups = config.CollectConnectionGroups(cfg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return groups, nil
}

// DeleteConnectionGroup 删除分组，组内连接回落为「未分组」（连接本身保留）。
func (a *App) DeleteConnectionGroup(name string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, domain.NewError(domain.CodeValidation, "connection_group", "分组名称不能为空")
	}
	var groups []string
	err := a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureConnectionGroups(cfg)
		if !config.HasConnectionGroup(cfg, name) {
			return domain.NewError(domain.CodeNotFound, "connection_group", "分组 %q 不存在", name)
		}
		config.RemoveConnectionGroup(cfg, name)
		config.AddSyncTombstone(cfg, domain.SyncTombGroup, name, time.Now())
		groups = config.CollectConnectionGroups(cfg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return groups, nil
}

// MoveConnectionGroup 调整分组顺序：delta<0 上移，delta>0 下移。
// 已处于边界时按幂等处理（返回当前顺序），避免菜单禁用态与并发操作产生报错。
func (a *App) MoveConnectionGroup(name string, delta int) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, domain.NewError(domain.CodeValidation, "connection_group", "分组名称不能为空")
	}
	var groups []string
	err := a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureConnectionGroups(cfg)
		if !config.HasConnectionGroup(cfg, name) {
			return domain.NewError(domain.CodeNotFound, "connection_group", "分组 %q 不存在", name)
		}
		config.MoveConnectionGroup(cfg, name, delta)
		groups = config.CollectConnectionGroups(cfg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return groups, nil
}

// SetConnectionGroup 把连接移入分组；group 为空表示移出分组（回到根层级）。
// 显式移动不会隐式创建分组，避免手滑拼写产生脏分组。
func (a *App) SetConnectionGroup(nameOrID, group string) (bool, error) {
	group = strings.TrimSpace(group)
	c, err := a.cfgOf(nameOrID)
	if err != nil {
		return false, err
	}
	if group != "" {
		if _, err := normalizeConnectionGroupName(group); err != nil {
			return false, err
		}
	}
	err = a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureConnectionGroups(cfg)
		if group != "" && !config.HasConnectionGroup(cfg, group) {
			return domain.NewError(domain.CodeNotFound, "connection_group", "分组 %q 不存在", group)
		}
		if !config.SetConnectionGroup(cfg, c.ID, group) {
			return domain.NewError(domain.CodeNotFound, "connection", "连接 %q 不存在", nameOrID)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return true, nil
}
