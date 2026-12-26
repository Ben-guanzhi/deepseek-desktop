package main

// errdefs.go — 显式能力边界（ErrUnsupported）与并发冲突（SessionConflictError）类型。
//
// 借鉴「不把『没有』说成零」：不支持/未开启的能力必须与「参数写错」区分，
// 模型和 RPC 客户端据此决定是否值得修正参数重试（参数错可重试，能力未开启重试无意义）。
// 乐观并发冲突则让客户端知道「不是你没写，而是你的基线过期了」，附当前版本供重读后重试。

import (
	"errors"
	"fmt"
)

// ErrUnsupported 能力不受当前平台/环境支持，或对应功能开关未开启。
var ErrUnsupported = errors.New("unsupported")

// UnsupportedError 携带结构化能力名与原因的不支持错误；支持 errors.Is(err, ErrUnsupported)。
type UnsupportedError struct {
	Feature string `json:"feature"`
	Reason  string `json:"reason"`
}

func (e *UnsupportedError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("[unsupported] %s 不受支持", e.Feature)
	}
	return fmt.Sprintf("[unsupported] %s: %s", e.Feature, e.Reason)
}

func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupported }

func (e *UnsupportedError) Unwrap() error { return ErrUnsupported }

// unsupportedf 构造一个 ErrUnsupported（轻量文本原因）。
func unsupportedf(feature, format string, args ...any) error {
	return &UnsupportedError{Feature: feature, Reason: fmt.Sprintf(format, args...)}
}

// SessionConflictError 乐观并发冲突：expectedRevision/Nonce 与当前库中版本不一致。
type SessionConflictError struct {
	SessionID        string `json:"sessionId"`
	ExpectedRevision int64  `json:"expectedRevision"`
	CurrentRevision  int64  `json:"currentRevision"`
	ExpectedNonce    string `json:"expectedNonce,omitempty"`
	CurrentNonce     string `json:"currentNonce,omitempty"`
}

func (e *SessionConflictError) Error() string {
	return fmt.Sprintf("会话已被并发修改（基线 revision=%d，当前 revision=%d）；请重新获取会话后再提交", e.ExpectedRevision, e.CurrentRevision)
}

// rpcCodeForError 把错误归类为稳定的 RPC 机器码，供客户端编程分支处理。
func rpcCodeForError(err error, fallback string) string {
	if err == nil {
		return ""
	}
	var conflict *SessionConflictError
	if errors.As(err, &conflict) {
		return "revision_conflict"
	}
	if errors.Is(err, ErrUnsupported) {
		return "unsupported"
	}
	return fallback
}
