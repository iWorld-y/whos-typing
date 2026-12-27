//go:build !darwin

// 非 macOS 平台不安装 macOS 顶部应用菜单委托。
package app

func setupApplicationMenu() {}

func installSessionMenuDelegate(func()) func() { return func() {} }
