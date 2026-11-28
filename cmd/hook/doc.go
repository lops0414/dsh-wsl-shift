//go:build !(linux && cgo)

// 该文件保证 cmd/hook 在非 linux、或未开启 cgo 时仍是一个可构建的空 main 包，
// 这样 `go build ./...` 在 Windows 侧不会因为“所有文件都被构建约束排除”而报错。
package main

func main() {}
