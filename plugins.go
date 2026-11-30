package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// 插件管理：在 DSH profile 中自由安装/卸载/启用 dsh-providers-hub 等插件。
// 安装机制与 DSH 插件管理器一致：在 profile 目录执行 pnpm add/remove 维护
// package.json 依赖，并将声明了 dsh.bundle 的插件加入 dsh.profile.bundles 启用。
// 市场注册表：<profile>/.dsh-market/discovery-compatibility-v1.json。

// MarketPlugin 市场可安装插件。
type MarketPlugin struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// InstalledPlugin 已安装插件。
type InstalledPlugin struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Enabled bool   `json:"enabled"` // 是否在 dsh.profile.bundles 中（启用）
}

// hubProfileDir 返回 DSH profile 目录（测试可用 DSH_DESKTOP_PROFILE 覆盖）。
func hubProfileDir() string {
	if d := os.Getenv(envDSHProfile); d != "" {
		return d
	}
	return filepath.Join(hubHome(), "profiles", "desktop")
}

// hubMarketDir 返回市场缓存目录。
func hubMarketDir() string {
	return filepath.Join(hubProfileDir(), ".dsh-market")
}

// pluginNameRe 校验插件名（npm 作用域包名或普通包名）。
var pluginNameRe = regexp.MustCompile(`^(@[a-z0-9][a-z0-9-]*/)?[a-z0-9][a-z0-9._-]*$`)

// pluginVersionRe 校验版本号（宽松：字母数字和 .-+）。
var pluginVersionRe = regexp.MustCompile(`^[0-9a-zA-Z][0-9a-zA-Z.\-+]*$`)

// marketDiscovery 市场注册表结构。
type marketDiscovery struct {
	Schema  string `json:"schema"`
	Entries map[string]struct {
		CheckedAt int64 `json:"checkedAt"`
		Facts     struct {
			Version string `json:"version"`
		} `json:"facts"`
	} `json:"entries"`
}

// ListMarketPlugins 从 DSH 市场注册表列出可安装插件。
func ListMarketPlugins() ([]MarketPlugin, error) {
	data, err := os.ReadFile(marketDiscoveryPath())
	if err != nil {
		return nil, fmt.Errorf("读取市场注册表失败: %w", err)
	}
	var disc marketDiscovery
	if err := json.Unmarshal(data, &disc); err != nil {
		return nil, fmt.Errorf("解析市场注册表失败: %w", err)
	}
	out := make([]MarketPlugin, 0, len(disc.Entries))
	for name, e := range disc.Entries {
		out = append(out, MarketPlugin{Name: name, Version: e.Facts.Version})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// marketDiscoveryPath 返回市场注册表路径；优先 compatibility，其次 github。
func marketDiscoveryPath() string {
	dir := hubMarketDir()
	candidates := []string{
		filepath.Join(dir, "discovery-compatibility-v1.json"),
		filepath.Join(dir, "discovery-github-compatibility-v1.json"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return candidates[0]
}

// profilePackage DSH profile 的 package.json 结构。
type profilePackage struct {
	Name         string            `json:"name"`
	Dependencies map[string]string `json:"dependencies"`
	DSH          *struct {
		Profile *struct {
			Bundles []string `json:"bundles"`
		} `json:"profile"`
	} `json:"dsh"`
}

// readProfilePkg 读取 profile 的 package.json。
func readProfilePkg(dir string) (profilePackage, error) {
	var pkg profilePackage
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return pkg, err
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return pkg, err
	}
	return pkg, nil
}

// writeProfilePkg 原子写回 profile 的 package.json。
func writeProfilePkg(dir string, pkg profilePackage) error {
	data, err := json.MarshalIndent(pkg, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(dir, "package.json"), data, 0o600)
}

// ListInstalledPlugins 列出 profile 已安装插件（dependencies）及其启用状态。
func ListInstalledPlugins() ([]InstalledPlugin, error) {
	pkg, err := readProfilePkg(hubProfileDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	enabled := map[string]bool{}
	if pkg.DSH != nil && pkg.DSH.Profile != nil {
		for _, b := range pkg.DSH.Profile.Bundles {
			enabled[b] = true
		}
	}
	out := make([]InstalledPlugin, 0, len(pkg.Dependencies))
	for name, ver := range pkg.Dependencies {
		out = append(out, InstalledPlugin{
			Name:    name,
			Version: strings.TrimPrefix(ver, "^"),
			Enabled: enabled[name],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// pnpmRunner 可注入的 pnpm 执行器（测试中替换为桩，避免真实安装）。
var pnpmRunner = func(dir string, args ...string) error {
	cmd := exec.Command("pnpm", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("pnpm %s 失败: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// runPnpm 在指定目录执行 pnpm。
func runPnpm(dir string, args ...string) error {
	return pnpmRunner(dir, args...)
}

// installedPackageDir 返回已安装插件的包目录（含作用域路径）。
func installedPackageDir(dir, name string) string {
	if strings.HasPrefix(name, "@") {
		parts := strings.SplitN(name, "/", 2)
		return filepath.Join(dir, "node_modules", parts[0], parts[1])
	}
	return filepath.Join(dir, "node_modules", name)
}

// isBundlePackage 判断已安装插件是否声明了 dsh.bundle（应加入 bundles 启用）。
func isBundlePackage(dir, name string) bool {
	data, err := os.ReadFile(filepath.Join(installedPackageDir(dir, name), "package.json"))
	if err != nil {
		return false
	}
	var pkg struct {
		DSH *struct {
			Bundle *struct{} `json:"bundle"`
		} `json:"dsh"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return false
	}
	return pkg.DSH != nil && pkg.DSH.Bundle != nil
}

// bundlesAdd 向 dsh.profile.bundles 追加插件名（幂等）。
func bundlesAdd(pkg *profilePackage, name string) {
	if pkg.DSH == nil {
		pkg.DSH = &struct {
			Profile *struct {
				Bundles []string `json:"bundles"`
			} `json:"profile"`
		}{}
	}
	if pkg.DSH.Profile == nil {
		pkg.DSH.Profile = &struct {
			Bundles []string `json:"bundles"`
		}{}
	}
	for _, b := range pkg.DSH.Profile.Bundles {
		if b == name {
			return
		}
	}
	pkg.DSH.Profile.Bundles = append(pkg.DSH.Profile.Bundles, name)
}

// bundlesRemove 从 dsh.profile.bundles 移除插件名（幂等）。
func bundlesRemove(pkg *profilePackage, name string) {
	if pkg.DSH == nil || pkg.DSH.Profile == nil {
		return
	}
	filtered := pkg.DSH.Profile.Bundles[:0]
	for _, b := range pkg.DSH.Profile.Bundles {
		if b != name {
			filtered = append(filtered, b)
		}
	}
	pkg.DSH.Profile.Bundles = filtered
}

// InstallPlugin 在 DSH profile 中安装插件（pnpm add），若其为 bundle 则启用。
// version 为空时安装最新版。
func InstallPlugin(name, version string) error {
	if !pluginNameRe.MatchString(name) {
		return fmt.Errorf("非法插件名 %q", name)
	}
	if version != "" && !pluginVersionRe.MatchString(version) {
		return fmt.Errorf("非法版本 %q", version)
	}
	dir := hubProfileDir()
	spec := name
	if version != "" {
		spec = name + "@" + version
	}
	if err := runPnpm(dir, "add", spec); err != nil {
		return err
	}
	if isBundlePackage(dir, name) {
		pkg, err := readProfilePkg(dir)
		if err != nil {
			return err
		}
		bundlesAdd(&pkg, name)
		return writeProfilePkg(dir, pkg)
	}
	return nil
}

// UninstallPlugin 从 DSH profile 卸载插件（pnpm remove），并从 bundles 移除。
func UninstallPlugin(name string) error {
	if !pluginNameRe.MatchString(name) {
		return fmt.Errorf("非法插件名 %q", name)
	}
	dir := hubProfileDir()
	if err := runPnpm(dir, "remove", name); err != nil {
		return err
	}
	pkg, err := readProfilePkg(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	bundlesRemove(&pkg, name)
	return writeProfilePkg(dir, pkg)
}

// SetPluginEnabled 启停插件（维护 dsh.profile.bundles）。
func SetPluginEnabled(name string, enabled bool) error {
	if !pluginNameRe.MatchString(name) {
		return fmt.Errorf("非法插件名 %q", name)
	}
	dir := hubProfileDir()
	pkg, err := readProfilePkg(dir)
	if err != nil {
		return err
	}
	if enabled {
		bundlesAdd(&pkg, name)
	} else {
		bundlesRemove(&pkg, name)
	}
	return writeProfilePkg(dir, pkg)
}
