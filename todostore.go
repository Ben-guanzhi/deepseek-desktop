package main

// 待办清单持久化（schema v11 / GAP_PLAN A5）。
//
// 独立表 todos(session_id PK, items_json, updated_at)：
//   - 每会话一份、整体覆盖（模型每次给完整列表）；
//   - 不进 messages 树 → 不参与分支/投影、不计 token；
//   - 随会话删除级联（FOREIGN KEY ON DELETE CASCADE）。
//
// 读取走 GetTodoList（前端打开会话时拉取）；写入走 SetTodoList（工具调用时）。
// 无锁：单会话单写者（同会话严格串行），跨会话无共享行。

import (
	"database/sql"
	"encoding/json"
	"time"
)

// SetTodoList 覆盖写入某会话的待办清单。
func (s *SessionStore) SetTodoList(sessionID string, items []todoItem) error {
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		`INSERT INTO todos (session_id, items_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET items_json=excluded.items_json, updated_at=excluded.updated_at`,
		sessionID, string(data), time.Now().UnixMilli(),
	)
	return err
}

// ClearTodoList 删除某会话的待办清单（模型显式清空时用）。
func (s *SessionStore) ClearTodoList(sessionID string) error {
	_, err := s.db.Exec(`DELETE FROM todos WHERE session_id=?`, sessionID)
	return err
}

// GetTodoList 读取某会话的待办清单（无记录时返回空切片，不报错）。
func (s *SessionStore) GetTodoList(sessionID string) ([]todoItem, error) {
	var raw string
	err := s.db.QueryRow(`SELECT items_json FROM todos WHERE session_id=?`, sessionID).Scan(&raw)
	if err == sql.ErrNoRows {
		return []todoItem{}, nil
	}
	if err != nil {
		return nil, err
	}
	var items []todoItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		// 数据损坏时按空处理：清单是辅助信息，不该让打开会话失败
		return []todoItem{}, nil
	}
	return items, nil
}
