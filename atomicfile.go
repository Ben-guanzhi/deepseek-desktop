package main

import (
	"os"
	"path/filepath"
)

// atomicWriteFile 以「写临时文件 → fsync 内容 → 原子重命名 → fsync 目录」的方式写入文件。
// 临时文件与目标在同一目录，确保 os.Rename 是同一文件系统内的原子操作，
// 避免因进程崩溃/断电导致部分写入可见；fsync 确保数据与目录条目落盘。
//
// 注意：Go 在 Windows 上的 os.Rename 使用 MoveFileEx(MOVEFILE_REPLACE_EXISTING)，
// 本就能原子替换已存在文件；旧实现「先 os.Remove(path) 再 Rename」反而制造
// 「rename 失败 → 原配置已丢失」的窗口（见 ANALYSIS.md §1.3 / §2 C7），已移除。
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".deepseek-desktop-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	// CreateTemp 默认 0600；Windows 的 chmod 仅能清只读位，其余权限由 ACL 决定。
	// 显式 Chmod 让 perm 参数真正生效（旧实现从未调用，0600 是碰巧得来的）。
	if perm != 0 {
		_ = tmp.Chmod(perm)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}

	// os.Rename 在 Windows 亦可原子替换已存在目标（MoveFileEx REPLACE_EXISTING）。
	// 失败时原文件完好、仅清理临时文件，绝不提前删除目标。
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return syncDir(dir)
}

// syncDir fsync 目录，确保重命名后的目录条目本身持久化。
func syncDir(dir string) error {
	dirFile, err := os.Open(dir)
	if err != nil {
		// 某些平台不允许打开目录做 Sync；此时数据已落盘，忽略即可。
		return nil
	}
	defer dirFile.Close()
	_ = dirFile.Sync()
	return nil
}
