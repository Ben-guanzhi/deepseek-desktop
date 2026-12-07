package main

// scheduled_jobs 的持久化方法（GAP_PLAN B4）。
//
// 无独立互斥：SessionStore 的 SQLite 连接池（MaxOpenConns=4）+ SQLite 单写者
// 已保证写安全；调度器 tick 是单 goroutine 串行调用。
// 读取走 ListJobs/DueJobs；写入走 InsertJob/MarkJobRan/SetJobEnabled/DeleteJob。

import (
	"time"
)

// InsertJob 插入一条作业。
func (s *SessionStore) InsertJob(j ScheduledJob) error {
	var hour, minute, interval, runAt, maxRuns any
	if j.Hour != nil {
		hour = *j.Hour
	}
	if j.Minute != nil {
		minute = *j.Minute
	}
	if j.IntervalMinutes != nil {
		interval = *j.IntervalMinutes
	}
	if j.RunAtMs != nil {
		runAt = *j.RunAtMs
	}
	if j.MaxRuns != nil {
		maxRuns = *j.MaxRuns
	}
	_, err := s.db.Exec(
		`INSERT INTO scheduled_jobs
		 (id, owner_session_id, name, prompt, kind, hour, minute, interval_minutes,
		  run_at_ms, last_run_ms, next_run_ms, enabled, run_count, max_runs, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.OwnerSessionID, j.Name, j.Prompt, j.Kind,
		hour, minute, interval, runAt,
		j.LastRunMs, j.NextRunMs, boolToInt(j.Enabled), j.RunCount, maxRuns, j.CreatedAt,
	)
	return err
}

// ListJobs 全部作业（按 next_run 升序）。
func (s *SessionStore) ListJobs() ([]ScheduledJob, error) {
	rows, err := s.db.Query(
		`SELECT id, owner_session_id, name, prompt, kind, hour, minute, interval_minutes,
		        run_at_ms, last_run_ms, next_run_ms, enabled, run_count, max_runs, created_at
		 FROM scheduled_jobs ORDER BY next_run_ms ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScheduledJob
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// DueJobs 到点未触发的作业（enabled 且 next_run <= now）。
func (s *SessionStore) DueJobs(now int64) ([]ScheduledJob, error) {
	rows, err := s.db.Query(
		`SELECT id, owner_session_id, name, prompt, kind, hour, minute, interval_minutes,
		        run_at_ms, last_run_ms, next_run_ms, enabled, run_count, max_runs, created_at
		 FROM scheduled_jobs WHERE enabled=1 AND next_run_ms <= ? ORDER BY next_run_ms ASC`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScheduledJob
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// MarkJobRan 触发后推进状态（last_run / next_run / run_count）。
func (s *SessionStore) MarkJobRan(jobID string, nextRunMs int64) error {
	_, err := s.db.Exec(
		`UPDATE scheduled_jobs SET last_run_ms=?, next_run_ms=?, run_count=run_count+1 WHERE id=?`,
		time.Now().UnixMilli(), nextRunMs, jobID)
	return err
}

// SetJobEnabled 启用/停用。
func (s *SessionStore) SetJobEnabled(jobID string, enabled bool) error {
	_, err := s.db.Exec(`UPDATE scheduled_jobs SET enabled=? WHERE id=?`, boolToInt(enabled), jobID)
	return err
}

// RescheduleJob 重新启用时重算 next_run（ResumeScheduledJob 用）。
func (s *SessionStore) RescheduleJob(jobID string, nextRunMs int64) error {
	_, err := s.db.Exec(
		`UPDATE scheduled_jobs SET enabled=1, next_run_ms=? WHERE id=?`, nextRunMs, jobID)
	return err
}

// DeleteJob 删除作业。
func (s *SessionStore) DeleteJob(jobID string) error {
	_, err := s.db.Exec(`DELETE FROM scheduled_jobs WHERE id=?`, jobID)
	return err
}

// DeleteJobsBySession 级联清理：删除会话时连带删掉它名下的作业
// （会话没了作业无处落 prompt，保留只会永远失败）。
func (s *SessionStore) DeleteJobsBySession(sessionID string) error {
	_, err := s.db.Exec(`DELETE FROM scheduled_jobs WHERE owner_session_id=?`, sessionID)
	return err
}
