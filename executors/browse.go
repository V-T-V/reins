package executors

// BrowseExecutor 接口（实现由 build tag 切换）。
//
//   - 有 chromedp 编译（build tag browse）：真实 chromedp headless 浏览器
//   - 默认：返回"不可用"的 stub
//
// 这样无 Chrome 环境的机器也能编译整个项目。
type BrowseExecutor interface {
	Executor
}
