package bridge

// ListConnectionGroups 返回全部连接分组（按资源管理器展示顺序）。
func (b *Bridge) ListConnectionGroups() ([]string, error) {
	return b.app.ListConnectionGroups()
}

// SaveConnectionGroup 新建分组；同名分组视为已存在（幂等），返回最新分组列表。
func (b *Bridge) SaveConnectionGroup(name string) ([]string, error) {
	return b.app.SaveConnectionGroup(name)
}

// RenameConnectionGroup 重命名分组，并同步迁移组内连接的引用。
func (b *Bridge) RenameConnectionGroup(oldName, newName string) ([]string, error) {
	return b.app.RenameConnectionGroup(oldName, newName)
}

// DeleteConnectionGroup 删除分组，组内连接回落为「未分组」（连接本身保留）。
func (b *Bridge) DeleteConnectionGroup(name string) ([]string, error) {
	return b.app.DeleteConnectionGroup(name)
}

// MoveConnectionGroup 调整分组顺序：delta<0 上移，delta>0 下移。
func (b *Bridge) MoveConnectionGroup(name string, delta int) ([]string, error) {
	return b.app.MoveConnectionGroup(name, delta)
}

// SetConnectionGroup 把连接移入分组；group 为空表示移出分组（回到根层级）。
func (b *Bridge) SetConnectionGroup(nameOrID, group string) (bool, error) {
	return b.app.SetConnectionGroup(nameOrID, group)
}
