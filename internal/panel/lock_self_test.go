package panel

// 自管锁闸门（静态）：handler 自己调 storeMu.Lock() 的路由，必须在 pathSelfLocked 里登记。
//
// 不登记会怎样：storeGuard 先替它拿了全局写锁，handler 里再要一次——同一把锁不可重入，
// 当场自死。请求永远不返回，锁永远不放，之后所有请求全部「等锁超时」。
// 2026-12-23 就是这样栽在 POST /api/files/lift 上的：真机上文件已经搬完了、
// 首页都好了，可响应回不来，接着上传、解压、查站点全报「面板正忙」。
//
// 为什么不能靠 lock_reentry_test.go 那组运行时测试抓：那组测的是相反的一面——
// 外层已经拿着写锁时，handler 不许再要。自管锁的路由恰好是外层不拿、handler 自己拿，
// 运行时去模拟外层持锁只会得到假失败。所以"两边是否配上了"只能静态看。
//
// 用 AST 而不是正则：注释里写着「这里千万别再 storeMu.Lock()」的代码到处都是，
// 按文本匹配会全是误报。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var handlerIdentRe = regexp.MustCompile(`^api[A-Z][A-Za-z0-9_]*$`)

// 路由模板里的 {id} / {name} 这类占位符，判断前要换成具体值。
var routePlaceholderRe = regexp.MustCompile(`\{[a-z]+\}`)

// takesStoreLock 这个函数体里是不是真的调了 storeMu.Lock()。
func takesStoreLock(fd *ast.FuncDecl) bool {
	if fd.Body == nil {
		return false
	}
	hit := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if ok && id.Name == "storeMu" && sel.Sel.Name == "Lock" {
			hit = true
			return false
		}
		return true
	})
	return hit
}

// lastAPIIdent 从 handler 表达式（apiAuth(filesGate(apiFilesLift))）里取出最里层的那个 api 函数名。
func lastAPIIdent(e ast.Expr) string {
	name := ""
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && handlerIdentRe.MatchString(id.Name) {
			name = id.Name
		}
		return true
	})
	return name
}

func TestSelfLockedRoutesAreRegistered(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("解析源码失败：%v", err)
	}
	pkg, ok := pkgs["panel"]
	if !ok {
		t.Fatal("没找到 panel 包")
	}

	selfLockers := map[string]bool{} // handler 名 → 体里真调了 storeMu.Lock()
	for _, f := range pkg.Files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil {
				continue
			}
			if takesStoreLock(fd) {
				selfLockers[fd.Name.Name] = true
			}
		}
	}

	type route struct{ method, path, handler string }
	var routes []route
	for _, f := range pkg.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "HandleFunc" {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "mux" {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			spec, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			parts := strings.SplitN(spec, " ", 2)
			if len(parts) != 2 || !strings.HasPrefix(parts[1], "/api") {
				return true
			}
			fn := lastAPIIdent(call.Args[1])
			if fn != "" {
				routes = append(routes, route{parts[0], parts[1], fn})
			}
			return true
		})
	}
	if len(routes) == 0 {
		t.Fatal("一条路由都没解析出来，闸门自己坏了")
	}

	var bad []string
	for _, rt := range routes {
		if !selfLockers[rt.handler] {
			continue
		}
		// pathSelfLocked 是按真实请求路径判断的（里面有 /api/sites/\d+/ai/ 这种正则），
		// 直接把路由模板塞进去，{id} 匹配不上 \d+，会造出一堆假失败。
		// 统一把模板里的占位符换成 1 再去问。
		concrete := routePlaceholderRe.ReplaceAllString(rt.path, "1")
		if pathSelfLocked(rt.method, concrete) {
			continue
		}
		bad = append(bad, rt.method+" "+rt.path+"（"+rt.handler+"）")
	}
	if len(bad) > 0 {
		t.Fatalf("这些 handler 自己会拿 storeMu.Lock()，但路径没登记进 pathSelfLocked，"+
			"上线就是自锁死（响应不回、之后全站等锁超时）：\n  %s\n"+
			"补法：在 server.go 的 pathSelfLocked 里加一条，写清它为什么要自管锁。",
			strings.Join(bad, "\n  "))
	}
}
