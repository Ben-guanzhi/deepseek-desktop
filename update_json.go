package main

// update_json.go · 更新设置的极简 JSON 字段读取。
//
// 只为 update.json 这一个固定结构的文件服务，避免为一个三字段配置引入
// 结构体与反射开销。解析失败一律返回「未找到」——配置损坏不应阻断启动。

import (
	"encoding/json"
	"strings"
)

// jsonBoolField 从 JSON 文本中读取布尔字段。
func jsonBoolField(s, key string) (bool, bool) {
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return false, false
	}
	v, ok := m[key].(bool)
	return v, ok
}

// jsonStringField 从 JSON 文本中读取字符串字段。
func jsonStringField(s, key string) (string, bool) {
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return "", false
	}
	v, ok := m[key].(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(v), true
}
