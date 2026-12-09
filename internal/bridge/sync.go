package bridge

import (
	"github.com/xywendz/db-fly/internal/app"
)

// GitHub 设备码登录与后台同步。默认情况未登录时所有同步调用会立即返回，
// 不需要前端做额外状态判断。
func (b *Bridge) SyncStatus() app.SyncStatus                { return b.app.SyncStatus() }
func (b *Bridge) SyncLoginStart() (app.LoginSession, error) { return b.app.SyncLoginStart() }
func (b *Bridge) SyncLoginPoll() (app.LoginSession, error)  { return b.app.SyncLoginPoll() }
func (b *Bridge) SyncLoginCancel()                          { b.app.SyncLoginCancel() }
func (b *Bridge) SyncLogout() error                         { return b.app.SyncLogout() }
func (b *Bridge) SyncNow() error                            { return b.app.SyncNow() }
func (b *Bridge) SyncSetGistID(id string) error             { return b.app.SyncSetGistID(id) }
func (b *Bridge) SyncSetPassword(password string) error     { return b.app.SyncSetPassword(password) }
func (b *Bridge) SyncSetPasswordSync(enabled bool) error    { return b.app.SyncSetPasswordSync(enabled) }
func (b *Bridge) SyncPassword() (string, error)             { return b.app.SyncPassword() }
func (b *Bridge) SyncNotifyActive()                         { b.app.SyncNotifyActive() }
