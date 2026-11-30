package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubProfile 在临时目录构造一个最小 DSH profile（package.json + 市场 + node_modules）。
func stubProfile(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv(envDSHProfile, dir)

	// 市场注册表
	market := map[string]any{
		"schema": "dsh-market/discovery-compatibility-cache/v1",
		"entries": map[string]any{
			"dsh-providers-hub": map[string]any{"facts": map[string]any{"version": "2.18.261107"}},
			"dsh-cosplay":       map[string]any{"facts": map[string]any{"version": "0.5.1"}},
			"dsh-meme":          map[string]any{"facts": map[string]any{"version": "0.1.76"}},
		},
	}
	mkdir(t, filepath.Join(dir, ".dsh-market"))
	writeJSON(t, filepath.Join(dir, ".dsh-market", "discovery-compatibility-v1.json"), market)

	// profile package.json（预装一个 bundle：dsh-codearts）
	pkg := map[string]any{
		"name": "dsh-profile-desktop",
		"dependencies": map[string]string{
			"dsh-codearts": "1.2.10",
		},
		"dsh": map[string]any{
			"profile": map[string]any{
				"bundles": []string{"dsh-codearts"},
			},
		},
	}
	writeJSON(t, filepath.Join(dir, "package.json"), pkg)
	return dir
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// writeInstalledPkg 在 profile 的 node_modules/<name> 写入插件 package.json。
func writeInstalledPkg(t *testing.T, dir, name string, bundle bool) {
	t.Helper()
	pkgDir := installedPackageDir(dir, name)
	mkdir(t, pkgDir)
	dsh := map[string]any{}
	if bundle {
		dsh["bundle"] = map[string]any{}
	}
	writeJSON(t, filepath.Join(pkgDir, "package.json"), map[string]any{
		"name":    name,
		"version": "1.0.0",
		"dsh":     dsh,
	})
}

// pkgNameFromSpec 从 pnpm 包规格（name@version / @scope/name@version / name）提取裸包名。
func pkgNameFromSpec(spec string) string {
	if i := strings.LastIndex(spec, "@"); i > 0 {
		return spec[:i]
	}
	return spec
}

// stubPnpm 替换 pnpmRunner 为桩，记录调用；返回还原函数。
func stubPnpm(t *testing.T, fn func(dir string, args ...string)) (restore func()) {
	t.Helper()
	prev := pnpmRunner
	pnpmRunner = func(dir string, args ...string) error {
		fn(dir, args...)
		return nil
	}
	return func() { pnpmRunner = prev }
}

func TestListMarketPlugins(t *testing.T) {
	stubProfile(t)
	plugins, err := ListMarketPlugins()
	if err != nil {
		t.Fatalf("ListMarketPlugins: %v", err)
	}
	if len(plugins) != 3 {
		t.Fatalf("期望 3 个市场插件，实际 %d", len(plugins))
	}
	names := map[string]string{}
	for _, p := range plugins {
		names[p.Name] = p.Version
	}
	if names["dsh-providers-hub"] != "2.18.261107" {
		t.Fatalf("dsh-providers-hub 版本不符: %v", names)
	}
}

func TestListInstalledPlugins(t *testing.T) {
	stubProfile(t)
	installed, err := ListInstalledPlugins()
	if err != nil {
		t.Fatalf("ListInstalledPlugins: %v", err)
	}
	if len(installed) != 1 {
		t.Fatalf("期望 1 个已安装插件，实际 %d", len(installed))
	}
	if installed[0].Name != "dsh-codearts" || !installed[0].Enabled {
		t.Fatalf("dsh-codearts 应已安装且启用: %+v", installed[0])
	}
}

func TestInstallPluginBundle(t *testing.T) {
	dir := stubProfile(t)
	var calls []string
	restore := stubPnpm(t, func(d string, args ...string) {
		calls = append(calls, args...)
		writeInstalledPkg(t, dir, pkgNameFromSpec(args[len(args)-1]), true)
	})
	defer restore()

	if err := InstallPlugin("dsh-providers-hub", "2.18.261107"); err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}
	// pnpm 应被调用 add 插件
	if len(calls) < 2 || calls[0] != "add" || calls[1] != "dsh-providers-hub@2.18.261107" {
		t.Fatalf("pnpm 调用不符: %v", calls)
	}
	// bundle 应被加入 dsh.profile.bundles
	pkg, err := readProfilePkg(dir)
	if err != nil {
		t.Fatalf("readProfilePkg: %v", err)
	}
	if pkg.DSH == nil || pkg.DSH.Profile == nil {
		t.Fatal("profile.DSH.Profile 缺失")
	}
	found := false
	for _, b := range pkg.DSH.Profile.Bundles {
		if b == "dsh-providers-hub" {
			found = true
		}
	}
	if !found {
		t.Fatalf("dsh-providers-hub 应已加入 bundles: %v", pkg.DSH.Profile.Bundles)
	}
}

func TestInstallPluginNonBundle(t *testing.T) {
	dir := stubProfile(t)
	var calls []string
	restore := stubPnpm(t, func(d string, args ...string) {
		calls = append(calls, args...)
		writeInstalledPkg(t, dir, pkgNameFromSpec(args[len(args)-1]), false)
	})
	defer restore()

	if err := InstallPlugin("dsh-meme", ""); err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}
	pkg, _ := readProfilePkg(dir)
	if pkg.DSH != nil && pkg.DSH.Profile != nil {
		for _, b := range pkg.DSH.Profile.Bundles {
			if b == "dsh-meme" {
				t.Fatalf("非 bundle 插件不应加入 bundles: %v", pkg.DSH.Profile.Bundles)
			}
		}
	}
}

func TestUninstallPlugin(t *testing.T) {
	dir := stubProfile(t)
	var calls []string
	restore := stubPnpm(t, func(d string, args ...string) {
		calls = append(calls, args...)
	})
	defer restore()

	if err := UninstallPlugin("dsh-codearts"); err != nil {
		t.Fatalf("UninstallPlugin: %v", err)
	}
	if len(calls) < 2 || calls[0] != "remove" || calls[1] != "dsh-codearts" {
		t.Fatalf("pnpm 调用不符: %v", calls)
	}
	pkg, _ := readProfilePkg(dir)
	if pkg.DSH != nil && pkg.DSH.Profile != nil {
		for _, b := range pkg.DSH.Profile.Bundles {
			if b == "dsh-codearts" {
				t.Fatalf("卸载后应移出 bundles: %v", pkg.DSH.Profile.Bundles)
			}
		}
	}
}

func TestSetPluginEnabled(t *testing.T) {
	dir := stubProfile(t)
	// 启用一个新 bundle
	if err := SetPluginEnabled("dsh-cosplay", true); err != nil {
		t.Fatalf("SetPluginEnabled true: %v", err)
	}
	pkg, _ := readProfilePkg(dir)
	has := func(name string) bool {
		for _, b := range pkg.DSH.Profile.Bundles {
			if b == name {
				return true
			}
		}
		return false
	}
	if !has("dsh-cosplay") {
		t.Fatalf("启用后应含 dsh-cosplay: %v", pkg.DSH.Profile.Bundles)
	}
	// 禁用 dsh-codearts
	if err := SetPluginEnabled("dsh-codearts", false); err != nil {
		t.Fatalf("SetPluginEnabled false: %v", err)
	}
	pkg, _ = readProfilePkg(dir)
	if has("dsh-codearts") {
		t.Fatalf("禁用后应移除 dsh-codearts: %v", pkg.DSH.Profile.Bundles)
	}
}

func TestPluginNameValidation(t *testing.T) {
	restore := stubPnpm(t, func(d string, args ...string) {})
	defer restore()
	if err := InstallPlugin("../../etc/passwd", ""); err == nil {
		t.Fatal("非法插件名应被拒绝")
	}
	if err := UninstallPlugin("a b"); err == nil {
		t.Fatal("含空格插件名应被拒绝")
	}
	if err := InstallPlugin("dsh-cosplay", "1.0; rm -rf"); err == nil {
		t.Fatal("非法版本应被拒绝")
	}
}
