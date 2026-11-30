// TodoPanel 待办清单面板（A5，对齐 DSH tool-todo / Claude Code todoWrite）。
//
// 数据来源：Go 端 `todos` 表（每会话一份、整体覆盖），打开会话时拉取，
// 并在工具循环结束后刷新（`onRefresh` 由 App 在每轮 settle 后调用）。
//
// 设计要点：
//   - 只读展示 + 状态图例：清单由**模型**维护，用户不改（改了会与模型认知不一致）。
//     这是与「用户可编辑 todo」类工具的关键区别——DSH 的 todo 也是模型独占。
//   - 空清单不渲染（避免长期占屏）。
//   - 未完成项排在前面（pending/in_progress），已完成/已取消折叠在底部。
export interface TodoItemView {
  text: string
  // 后端是自由字符串（模型维护，可能写入未知状态）——组件侧有兜底渲染
  //（STATUS_META 查不到时回退 pending 样式），因此放宽为 string 而不是
  // 把后端契约收窄成字面量并集（审计 C5：类型必须如实反映数据来源）。
  status: string
}

const STATUS_META: Record<string, { mark: string; label: string }> = {
  pending: { mark: '☐', label: '待办' },
  in_progress: { mark: '◐', label: '进行中' },
  completed: { mark: '☑', label: '已完成' },
  cancelled: { mark: '✕', label: '已取消' },
}

interface TodoPanelProps {
  items: TodoItemView[]
  refreshing?: boolean
}

export default function TodoPanel({ items, refreshing }: TodoPanelProps) {
  if (!items || items.length === 0) return null
  const order = (s: string) => (s === 'pending' || s === 'in_progress' ? 0 : 1)
  const sorted = [...items].sort((a, b) => order(a.status) - order(b.status))
  const done = items.filter((i) => i.status === 'completed' || i.status === 'cancelled').length
  const active = items.length - done

  return (
    <div className="todo-panel" role="region" aria-label="任务清单">
      <div className="todo-head">
        <span className="todo-title">📋 任务清单</span>
        <span className="todo-count">
          {active > 0 ? `${active} 项进行中` : '全部完成'}
          <span className="todo-total"> / {items.length}</span>
        </span>
        {refreshing && <span className="todo-refresh">刷新中…</span>}
      </div>
      <ul className="todo-list">
        {sorted.map((it, i) => {
          const meta = STATUS_META[it.status] ?? STATUS_META.pending
          const cls = it.status === 'completed' ? 'todo-item done'
            : it.status === 'cancelled' ? 'todo-item cancelled'
            : it.status === 'in_progress' ? 'todo-item active' : 'todo-item'
          return (
            <li key={`${i}-${it.text}`} className={cls}>
              <span className="todo-mark" aria-hidden="true">{meta.mark}</span>
              <span className="todo-text">{it.text}</span>
              <span className="todo-status">{meta.label}</span>
            </li>
          )
        })}
      </ul>
    </div>
  )
}
