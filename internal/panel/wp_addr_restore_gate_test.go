package panel

// 两条"把站从别处搬回来"的路，必须在台账落定之后对一遍 WordPress 地址。
//
// 踩过：站点删了从回收站恢复，或者从备份整站导回来，端口/域名往往跟当初不一样
// （80 被别的站占了会换端口、域名不一定还解析到这台机器）。WordPress 把地址记在
// 自己库里，一打开就 301 甩回老地址——站回来了、页面打不开，用户只会说"恢复没成功"。
//
// 改站那条路早就接了同步（handlers_api.go 的 apiSitesUpdate），这两条漏了。
// 这里用 AST 把"漏了"钉住：函数体里必须真调 syncWordPressForSiteLocked。
// 为什么是 Locked 那份：两条路的 handler 都在 storeGuard 的全局写锁里，
// 用 syncWordPressForSite 会重入同一把锁、当场自锁（`D-20261223-17` 踩过的那种）。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func bodyCallsFunc(file, fn, want string) (bool, bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		return false, false
	}
	found := false
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name == nil || fd.Name.Name != fn || fd.Body == nil {
			continue
		}
		found = true
		hit := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel != nil && sel.Sel.Name == want {
				hit = true
			}
			if id, ok := n.(*ast.Ident); ok && id.Name == want {
				hit = true
			}
			return true
		})
		return hit, true
	}
	return false, found
}

func TestRestorePathsSyncWordPressAddr(t *testing.T) {
	cases := []struct{ file, fn string }{
		{"trash.go", "rebuildSiteFromTrash"},
		// 备份恢复补的是"整个流程末尾"，不是建站那一步：
		// 站先建、库后导，建站时库还是空的，同步放在那儿必然读到"表不存在"（真机验出来的）。
		{"backup_restore_inplace.go", "runRestoreSteps"},
	}
	for _, c := range cases {
		hit, found := bodyCallsFunc(c.file, c.fn, "syncWordPressForSiteLocked")
		if !found {
			t.Fatalf("%s 里找不到函数 %s（改名了就把这条测试一起改）", c.file, c.fn)
		}
		if !hit {
			t.Errorf("%s 的 %s 没调 syncWordPressForSiteLocked：恢复出来的站端口/域名一变，"+
				"WordPress 库里的地址就过期了，打开会被 301 甩回老地址", c.file, c.fn)
		}
	}
	// 反过来钉住容易犯的错：别把同步挪回 importOneSite——那一步库还没导回来，
	// 真机上直接报 "Table 'xxx.wp_options' doesn't exist"。
	if hit, found := bodyCallsFunc("backup_import.go", "importOneSite", "syncWordPressForSiteLocked"); found && hit {
		t.Errorf("importOneSite 里不该对 WordPress 地址：这一步只建站，库要等 importOneDB 才导回来，" +
			"现在同步只会读到\"表不存在\"。放到 runRestoreSteps 末尾")
	}
}
