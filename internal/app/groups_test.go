package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/config"
	// SaveConnection 会校验 provider 是否注册；这里只注册 MySQL，避免把全部驱动拉进单元测试。
	_ "github.com/xywendz/db-fly/internal/provider/mysql"
)

func newGroupApp(t *testing.T) *App {
	t.Helper()
	store, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Connections = []domain.ConnectionConfig{
		{ID: "c1", Name: "c1", Kind: domain.KindMySQL, Host: "127.0.0.1", Port: 3306},
		{ID: "c2", Name: "c2", Kind: domain.KindMySQL, Host: "127.0.0.1", Port: 3306},
	}
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	return New(store, nil, nil)
}

func TestConnectionGroupValidation(t *testing.T) {
	a := newGroupApp(t)
	if _, err := a.SaveConnectionGroup("   "); err == nil {
		t.Fatal("空分组名应被拒绝")
	}
	long := strings.Repeat("组", maxConnectionGroupName+1)
	if _, err := a.SaveConnectionGroup(long); err == nil {
		t.Fatal("超长分组名应被拒绝")
	}
	groups, err := a.SaveConnectionGroup("  生产环境  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0] != "生产环境" {
		t.Fatalf("分组名未 trim 或未落库: %v", groups)
	}
	// 幂等：同名分组不重复添加。
	groups, err = a.SaveConnectionGroup("生产环境")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Fatalf("重复创建分组应幂等: %v", groups)
	}
}

func TestRenameConnectionGroupMigratesConnections(t *testing.T) {
	a := newGroupApp(t)
	if _, err := a.SaveConnectionGroup("生产"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveConnectionGroup("测试"); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.SetConnectionGroup("c1", "生产"); err != nil || !ok {
		t.Fatalf("移动连接失败: %v", err)
	}

	if _, err := a.RenameConnectionGroup("不存在", "新名"); err == nil {
		t.Fatal("重命名不存在的分组应报错")
	}
	if _, err := a.RenameConnectionGroup("生产", "测试"); err == nil {
		t.Fatal("重命名到已存在的分组应报错")
	}
	groups, err := a.RenameConnectionGroup("生产", "线上")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(groups, ",") != "线上,测试" {
		t.Fatalf("重命名后顺序应保持: %v", groups)
	}
	conns, err := a.ListConnections()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range conns {
		if c.Name == "c1" && c.Group != "线上" {
			t.Fatalf("组内连接未跟随重命名: %+v", c)
		}
	}
}

func TestDeleteConnectionGroupKeepsConnections(t *testing.T) {
	a := newGroupApp(t)
	if _, err := a.SaveConnectionGroup("临时"); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.SetConnectionGroup("c2", "临时"); err != nil || !ok {
		t.Fatalf("移动连接失败: %v", err)
	}
	groups, err := a.DeleteConnectionGroup("临时")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 0 {
		t.Fatalf("分组应已删除: %v", groups)
	}
	conns, err := a.ListConnections()
	if err != nil {
		t.Fatal(err)
	}
	if len(conns) != 2 {
		t.Fatalf("删除分组不应删除连接: %d", len(conns))
	}
	for _, c := range conns {
		if c.Group != "" {
			t.Fatalf("删除分组后连接应回落为未分组: %+v", c)
		}
	}
	if _, err := a.DeleteConnectionGroup("临时"); err == nil {
		t.Fatal("重复删除分组应报错")
	}
}

func TestMoveConnectionGroupOrder(t *testing.T) {
	a := newGroupApp(t)
	for _, name := range []string{"A", "B", "C"} {
		if _, err := a.SaveConnectionGroup(name); err != nil {
			t.Fatal(err)
		}
	}
	groups, err := a.MoveConnectionGroup("C", -1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(groups, "") != "ACB" {
		t.Fatalf("上移失败: %v", groups)
	}
	// 越界按幂等处理：返回当前顺序而不报错，避免菜单禁用态与竞态不一致。
	groups, err = a.MoveConnectionGroup("A", -1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(groups, "") != "ACB" {
		t.Fatalf("越界上移应保持顺序: %v", groups)
	}
	if _, err := a.MoveConnectionGroup("不存在", 1); err == nil {
		t.Fatal("移动不存在的分组应报错")
	}
}

func TestSetConnectionGroupRequiresExistingGroup(t *testing.T) {
	a := newGroupApp(t)
	if _, err := a.SetConnectionGroup("c1", "未建分组"); err == nil {
		t.Fatal("移入不存在的分组应报错（显式移动不隐式建组）")
	}
	if _, err := a.SaveConnectionGroup("生产"); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.SetConnectionGroup("c1", "生产"); err != nil || !ok {
		t.Fatalf("移入分组失败: %v", err)
	}
	if ok, err := a.SetConnectionGroup("c1", ""); err != nil || !ok {
		t.Fatalf("移出分组失败: %v", err)
	}
	if _, err := a.SetConnectionGroup("不存在", ""); err == nil {
		t.Fatal("移动不存在的连接应报错")
	}
}

// TestSaveConnectionRegistersGroup 保证「在连接表单里直接填新分组名」也能落到分组列表。
func TestSaveConnectionRegistersGroup(t *testing.T) {
	a := newGroupApp(t)
	c := domain.ConnectionConfig{
		Name: "新建连接", Kind: domain.KindMySQL, Host: "127.0.0.1", Port: 3306, Group: " 预发环境 ",
	}
	saved, err := a.SaveConnection(c, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Group != "预发环境" {
		t.Fatalf("分组名未归一化: %q", saved.Group)
	}
	groups, err := a.ListConnectionGroups()
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0] != "预发环境" {
		t.Fatalf("保存连接应自动登记分组: %v", groups)
	}
	// 分组名超长时保存连接应被拒绝，避免脏数据进入配置。
	c.Name = "另一个连接"
	c.Group = strings.Repeat("组", maxConnectionGroupName+1)
	if _, err := a.SaveConnection(c, "", false); err == nil {
		t.Fatal("超长分组名保存连接应报错")
	}
	var de *domain.Error
	if _, err := a.SaveConnection(c, "", false); !errors.As(err, &de) {
		t.Fatalf("应返回领域错误: %v", err)
	}
}
