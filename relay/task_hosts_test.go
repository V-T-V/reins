package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// 任务三模块的依赖面(2027-01-01 下一轮 P2:依赖收窄)钉在源码形状上。
//
// 三个模块(taskLifecycle / taskDispatcher / taskResultHandler)此前都只拿着整个 *Relay;现在各自只依赖一个小接口
// (lifecycleHost / dispatchHost / resultHost)。编译器管得住「伸手拿接口里没有的」;这里管另外两件事:
// 模块的结构体不许退回 *Relay;接口里不许留着模块已经不用的方法(接口是按「调用方实际用到的方法」定的)。

var taskModuleShapes = []struct {
	module string   // 模块类型名
	host   string   // 它只许依赖的接口
	files  []string // 模块的文件(接口的每个方法都得在这里被调到)
}{
	{module: "taskLifecycle", host: "lifecycleHost", files: []string{"task_lifecycle.go"}},
	{module: "taskDispatcher", host: "dispatchHost", files: []string{"task_dispatcher.go", "task_delivery.go"}},
	{module: "taskResultHandler", host: "resultHost", files: []string{"task_result.go", "task_frames.go", "task_ownership.go"}},
}

// TestTaskModulesDependOnlyOnTheirHostInterface 三个模块的结构体里只有一个字段,类型是它自己的依赖接口。
func TestTaskModulesDependOnlyOnTheirHostInterface(t *testing.T) {
	for _, m := range taskModuleShapes {
		declared := 0
		for _, f := range m.files {
			for _, decl := range parseRelayFile(t, f).Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name.Name != m.module {
						continue
					}
					declared++
					st, ok := ts.Type.(*ast.StructType)
					if !ok {
						t.Fatalf("%s 应是结构体", m.module)
					}
					if st.Fields == nil || len(st.Fields.List) != 1 {
						t.Fatalf("%s 应恰好只有一个字段(它的依赖接口),实际 %d 个", m.module, len(st.Fields.List))
					}
					ft, ok := st.Fields.List[0].Type.(*ast.Ident)
					if !ok || ft.Name != m.host {
						t.Fatalf("%s 只许依赖 %s(2027-01-01 下一轮 P2:依赖收窄),实际字段类型是 %s", m.module, m.host, typeName(st.Fields.List[0].Type))
					}
				}
			}
		}
		if declared != 1 {
			t.Fatalf("%s 应恰好声明一次,实际 %d 次", m.module, declared)
		}
	}
}

// TestEveryHostInterfaceMethodIsUsedByItsModule 依赖接口里只列模块真用到的方法:哪个方法在模块的文件里一次都没被调,
// 就该从接口里删掉——留着不用的,接口会慢慢长回整个 Relay。
func TestEveryHostInterfaceMethodIsUsedByItsModule(t *testing.T) {
	for _, m := range taskModuleShapes {
		called := map[string]bool{}
		var methods []string
		for _, f := range m.files {
			file := parseRelayFile(t, f)
			for _, decl := range file.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name.Name != m.host {
						continue
					}
					it, ok := ts.Type.(*ast.InterfaceType)
					if !ok {
						t.Fatalf("%s 应是接口", m.host)
					}
					for _, field := range it.Methods.List {
						for _, name := range field.Names {
							methods = append(methods, name.Name)
						}
					}
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					called[sel.Sel.Name] = true
				}
				return true
			})
		}
		if len(methods) == 0 {
			t.Fatalf("没找到 %s 的接口 %s", m.module, m.host)
		}
		for _, name := range methods {
			if !called[name] {
				t.Errorf("%s 列了 %s(),但 %s 的文件里一次都没调——从接口里删掉它", m.host, name, m.module)
			}
		}
	}
}

// parseRelayFile 解析 relay 包里的一个源文件(go test 的工作目录就是包目录)。
func parseRelayFile(t *testing.T, name string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(".", name), nil, 0)
	if err != nil {
		t.Fatalf("解析 %s: %v", name, err)
	}
	return file
}

// typeName 把字段类型打印出来(报错用)。
func typeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return "*" + typeName(e.X)
	case *ast.SelectorExpr:
		return typeName(e.X) + "." + e.Sel.Name
	}
	return "另一种类型"
}
