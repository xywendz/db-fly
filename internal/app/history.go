package app

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/config"
	"github.com/xywendz/db-fly/internal/provider"
)

const (
	// maxHistoryEntries 是本地历史默认保留的条数（最新在前，超出即丢弃最旧记录）。
	maxHistoryEntries = 500
	maxHistoryText    = 4000
	// maxHistoryStatements 限制单条历史里保留的语句条数，避免一次批量导入
	// 把整个历史文件撑爆；被截断时会在末尾标注语句总数。
	maxHistoryStatements = 20
)

// recordHistory 保存可重放的完整语句。写入失败不影响查询本身的结果。
func (a *App) recordHistory(e config.QueryHistoryEntry) {
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	if len(e.Text) > maxHistoryText {
		e.Text = truncateUTF8(e.Text, maxHistoryText) + "…"
	}
	_ = a.mutateHistory(func(items []config.QueryHistoryEntry) ([]config.QueryHistoryEntry, error) {
		return config.AppendHistoryEntries(items, e, maxHistoryEntries), nil
	})
}

// truncateUTF8 按字节上限截断文本，但不会把多字节字符切成非法 UTF-8。
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// recordStatementsHistory 记录一次「多语句操作」（结构变更 / 数据回写 / 导入）的完整语句文本。
// 语句由各数据库模块生成，通用层只负责拼接与裁剪，不参与方言拼接。
func (a *App) recordStatementsHistory(e config.QueryHistoryEntry, statements []string) {
	e.Text = joinStatements(statements)
	a.recordHistory(e)
}

// joinStatements 把语句列表拼成一条可读文本：丢弃空语句与重复分号，
// 超过上限时只保留前 maxHistoryStatements 条，并在末尾标注语句总数。
func joinStatements(statements []string) string {
	cleaned := make([]string, 0, len(statements))
	for _, stmt := range statements {
		stmt = strings.TrimSuffix(strings.TrimSpace(stmt), ";")
		if stmt != "" {
			cleaned = append(cleaned, stmt)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	limit := len(cleaned)
	note := ""
	if limit > maxHistoryStatements {
		limit = maxHistoryStatements
		note = fmt.Sprintf("\n-- …（共 %d 条语句，仅保留前 %d 条）", len(cleaned), limit)
	}
	return strings.Join(cleaned[:limit], ";\n") + note
}

// languageOfScript 把脚本格式映射为历史条目使用的查询语言，便于表现层按语言高亮与重放。
func languageOfScript(format string) domain.QueryLanguage {
	switch format {
	case "mongo_command":
		return domain.LangMongoFilter
	case "redis_command":
		return domain.LangRedis
	case "es_command":
		return domain.LangESDSL
	default:
		return domain.LangSQL
	}
}

// languageOfCaps 由能力声明推导默认查询语言，通用层不按数据库类型分支。
func languageOfCaps(caps domain.CapabilitySet) domain.QueryLanguage {
	switch {
	case caps.Has(domain.CapKeyValues):
		return domain.LangRedis
	case caps.Has(domain.CapMongoFilter):
		return domain.LangMongoFilter
	case caps.Has(domain.CapESDSL):
		return domain.LangESDSL
	default:
		return domain.LangSQL
	}
}

// languageOfKind 是 languageOfCaps 的按连接类型入口，供没有会话的场景（如导入日志）使用。
func languageOfKind(kind domain.Kind) domain.QueryLanguage {
	caps, err := provider.Capabilities(kind)
	if err != nil {
		return domain.LangSQL
	}
	return languageOfCaps(caps)
}

// statementText 返回本次查询实际执行的语句文本：自定义查询直接用输入，
// 「浏览表数据」（Text 为空、由模块生成方言语句）则向模块索取生成的语句，
// 保证历史里始终留有可追溯的 SQL / 命令，而不是空记录。
func statementText(sess domain.Session, q domain.Query) string {
	if text := strings.TrimSpace(q.Text); text != "" {
		return text
	}
	renderer, ok := sess.Query().(domain.StatementRenderer)
	if !ok {
		return ""
	}
	text, err := renderer.RenderStatement(q)
	if err != nil {
		return ""
	}
	return text
}

// ListHistory 返回最近的查询/导入记录（最新在前）。limit<=0 表示全部。
func (a *App) ListHistory(limit int) ([]config.QueryHistoryEntry, error) {
	items, err := a.History.Load()
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > len(items) {
		limit = len(items)
	}
	out := make([]config.QueryHistoryEntry, limit)
	copy(out, items[:limit])
	return out, nil
}

// ClearHistory 清空全部查询历史。
func (a *App) ClearHistory() error {
	return a.mutateHistory(func([]config.QueryHistoryEntry) ([]config.QueryHistoryEntry, error) {
		return nil, nil
	})
}

// ListSavedQueries 返回全部收藏。
func (a *App) ListSavedQueries() ([]config.SavedQuery, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	out := make([]config.SavedQuery, len(cfg.SavedQueries))
	copy(out, cfg.SavedQueries)
	return out, nil
}

// SaveSavedQuery 新增或更新收藏。名称（在目录内）必须唯一且非空；
// 内容允许为空（占位/待编辑）；未显式标注数据库类型时按连接自动推断。
func (a *App) SaveSavedQuery(q config.SavedQuery) (config.SavedQuery, error) {
	q.Name = strings.TrimSpace(q.Name)
	q.Folder = strings.TrimSpace(q.Folder)
	if q.Name == "" {
		return q, domain.NewError(domain.CodeValidation, "saved_query", "收藏名称不能为空")
	}
	if q.Language == "" {
		q.Language = string(domain.LangSQL)
	}
	if q.ID == "" {
		q.ID = NewID()
	}
	q.UpdatedAt = time.Now()
	err := a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureSavedFolders(cfg)
		if q.Kind == "" && q.Connection != "" {
			if c, ok := config.FindConnection(cfg, q.Connection); ok {
				q.Kind = string(c.Kind)
			}
		}
		for _, existing := range cfg.SavedQueries {
			if existing.Name == q.Name && existing.Folder == q.Folder && existing.ID != q.ID {
				return domain.NewError(domain.CodeValidation, "saved_query",
					"目录 %q 中已存在收藏 %q", q.Folder, q.Name)
			}
		}
		config.AddSavedFolder(cfg, q.Folder)
		config.UpsertSavedQuery(cfg, q)
		return nil
	})
	if err != nil {
		return config.SavedQuery{}, err
	}
	return q, nil
}

// DeleteSavedQuery 按 ID 或名称删除收藏。目录会保留，便于继续收藏。
func (a *App) DeleteSavedQuery(nameOrID string) error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	var removedID string
	for _, q := range cfg.SavedQueries {
		if q.ID == nameOrID || q.Name == nameOrID {
			removedID = q.ID
			break
		}
	}
	return a.mutateConfig(func(cfg *config.Config) error {
		if !config.RemoveSavedQuery(cfg, nameOrID) {
			return domain.NewError(domain.CodeNotFound, "saved_query",
				"收藏 %q 不存在", nameOrID)
		}
		if removedID != "" {
			config.AddSyncTombstone(cfg, domain.SyncTombQuery, removedID, time.Now())
		}
		return nil
	})
}

// ListSavedFolders 返回全部收藏目录，包含旧配置中仅由收藏引用的目录。
func (a *App) ListSavedFolders() ([]string, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	return config.CollectSavedFolders(cfg), nil
}

// SaveSavedFolder 新建目录；同名目录视为已存在，直接返回当前列表。
func (a *App) SaveSavedFolder(name string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, domain.NewError(domain.CodeValidation, "saved_folder", "目录名称不能为空")
	}
	var folders []string
	err := a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureSavedFolders(cfg)
		config.AddSavedFolder(cfg, name)
		folders = config.CollectSavedFolders(cfg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return folders, nil
}

// RenameSavedFolder 重命名目录，并把目录下收藏迁移到新名称。
func (a *App) RenameSavedFolder(oldName, newName string) ([]string, error) {
	oldName, newName = strings.TrimSpace(oldName), strings.TrimSpace(newName)
	if oldName == "" || newName == "" {
		return nil, domain.NewError(domain.CodeValidation, "saved_folder", "目录名称不能为空")
	}
	if oldName == newName {
		return a.ListSavedFolders()
	}
	var folders []string
	err := a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureSavedFolders(cfg)
		if !config.HasSavedFolder(cfg, oldName) {
			return domain.NewError(domain.CodeNotFound, "saved_folder", "目录 %q 不存在", oldName)
		}
		if config.HasSavedFolder(cfg, newName) {
			return domain.NewError(domain.CodeValidation, "saved_folder", "目录 %q 已存在", newName)
		}
		for _, q := range cfg.SavedQueries {
			if q.Folder != oldName {
				continue
			}
			for _, other := range cfg.SavedQueries {
				if other.Folder == newName && other.Name == q.Name {
					return domain.NewError(domain.CodeValidation, "saved_folder",
						"目录 %q 中已存在收藏 %q", newName, q.Name)
				}
			}
		}
		config.RenameSavedFolder(cfg, oldName, newName)
		folders = config.CollectSavedFolders(cfg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return folders, nil
}

// rootNameTaken 判断名称在移动目标（根目录或待删除目录）中是否已被占用。
func rootNameTaken(items []config.SavedQuery, name, oldFolder string, skip int) bool {
	for i, q := range items {
		if i == skip || (q.Folder != "" && q.Folder != oldFolder) {
			continue
		}
		if q.Name == name {
			return true
		}
	}
	return false
}

// uniqueRootName 为移回根目录的收藏生成不重复的名称，避免覆盖同名收藏。
func uniqueRootName(items []config.SavedQuery, name, oldFolder string, skip int) string {
	if !rootNameTaken(items, name, oldFolder, skip) {
		return name
	}
	base := fmt.Sprintf("%s（原目录 %s）", name, oldFolder)
	if !rootNameTaken(items, base, oldFolder, skip) {
		return base
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s（原目录 %s %d）", name, oldFolder, n)
		if !rootNameTaken(items, candidate, oldFolder, skip) {
			return candidate
		}
	}
}

// DeleteSavedFolder 删除目录，并把目录下收藏移回根目录（不删除收藏本身）。
func (a *App) DeleteSavedFolder(name string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, domain.NewError(domain.CodeValidation, "saved_folder", "目录名称不能为空")
	}
	var folders []string
	err := a.mutateConfig(func(cfg *config.Config) error {
		config.EnsureSavedFolders(cfg)
		if !config.HasSavedFolder(cfg, name) {
			return domain.NewError(domain.CodeNotFound, "saved_folder", "目录 %q 不存在", name)
		}
		for i := range cfg.SavedQueries {
			if cfg.SavedQueries[i].Folder != name {
				continue
			}
			cfg.SavedQueries[i].Name = uniqueRootName(cfg.SavedQueries, cfg.SavedQueries[i].Name, name, i)
		}
		config.RemoveSavedFolder(cfg, name)
		config.AddSyncTombstone(cfg, domain.SyncTombFolder, name, time.Now())
		folders = config.CollectSavedFolders(cfg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return folders, nil
}

// SavePreferences 持久化 GUI/CLI 共享偏好。
func (a *App) SavePreferences(p config.Preferences) error {
	if p.MaxRows <= 0 {
		p.MaxRows = domain.DefaultMaxRows
	}
	return a.mutateConfig(func(cfg *config.Config) error {
		cfg.Preferences = p
		return nil
	})
}
