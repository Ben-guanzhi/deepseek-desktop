package main

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"
)

// component 是一个依赖感知的注册组件（对应论文 §3.2 coeffect specification 的具象化）。
// 组件提供 key，可声明依赖（它消费的 provider key）；卸载时 consumer 须先于 provider。
type component struct {
	key       string
	dependsOn []string // 该组件消费的 key（provider keys），卸载时须先于这些 provider
	dispose   func()   // 逆操作（可为 nil，表示无资源需释放）

	// permanentlyInactive 表示该组件因参与依赖环被永久失活（论文 §6.5）。
	// 永久失活的组件不再被卸载（不执行 dispose），也不会被补偿性地按 LIFO 清理。
	permanentlyInactive bool
}

// CycleError 报告依赖环（论文 §6.5）。
// 环上的组件被标记为永久失活：其满足谓词（𝜎⊧𝑑）永不可能为真，既不该被卸载
// （执行 dispose），也不该被静默地按 LIFO 补偿性卸载——按 §6.1，补偿必须针对更粗的
// 等价性重新建立交换性，而这里没有该论证。该错误让调用方显式处理（拆分环、修改依赖声明等）。
type CycleError struct {
	// Components 是被判为永久失活的组件 key（按注册顺序）。
	Components []string
}

// Error 实现 error 接口。
func (e *CycleError) Error() string {
	return fmt.Sprintf("依赖环：组件 %v 被永久失活（论文 §6.5：环使组件永久失活，不可补偿性卸载）", e.Components)
}

// AppContext 统一上下文：封装所有共享状态，提供服务依赖声明、解析、拦截和隔离能力。
// 对应 shi-spatiotemporal-composability 论文 §3.3 Context Paradigm：
//   - Context 是组件与环境的唯一中介（Γ∞ ≝ 𝜇Γ. Γ × (Γ → Γ) × Σ）
//   - 所有变更通过 ctx.effect 统一入口（Set 即 effect，返回显式逆操作）
//   - 支持拦截（Σinter，右偏元数据）和隔离（Σiso，两层 ρ/σ）
//   - 组件注册可声明依赖，关闭时按依赖拓扑序卸载（§3.4 Theorem 70）
type AppContext struct {
	mu sync.RWMutex

	// parent 指向隔离层的父上下文；根上下文为 nil。
	// 隔离语义（§3.2 Σiso）：子层写操作只影响自身，读操作先查自身层再回退父层。
	parent *AppContext

	// store 是上下文的核心存储，key 由服务注册（对应论文的 coeffect context Σ）。
	store map[string]any

	// interceptors 存储每个 key 的拦截器（右偏元数据，拦截器覆盖组件值）。
	interceptors map[string]func(key string, value any) any

	// disposers 是 LIFO 逆操作栈（对应论文 §3.1 revertible effects / twisted composition）。
	// 用于无依赖信息的简单逆操作；关闭时按 LIFO 逆序执行。
	disposers []func()

	// components 是依赖感知注册的组件；关闭时按依赖拓扑序执行（consumer 先于 provider）。
	components []component

	// permanentlyInactive 记录因依赖环被标记为永久失活的组件 key（论文 §6.5）。
	// 依赖环可仅凭声明预测，运行期据此报告；Close 之后仍可查询，便于调用方显式处理。
	permanentlyInactive []string

	// ctx / cancel 使 AppContext 本身实现标准库 context.Context：
	// Close() 时 cancel()，后台协程（如团队调度器）可直接 select c.ctx.Done()。
	ctx    context.Context
	cancel context.CancelFunc
}

// NewAppContext 创建根上下文。
func NewAppContext() *AppContext {
	goCtx, cancel := context.WithCancel(context.Background())
	return &AppContext{
		store:               make(map[string]any),
		interceptors:        make(map[string]func(key string, value any) any),
		disposers:           make([]func(), 0, 8),
		components:          make([]component, 0, 8),
		permanentlyInactive: make([]string, 0, 4),
		ctx:                 goCtx,
		cancel:              cancel,
	}
}

// Isolate 创建隔离层（对应论文 §3.2 Σiso，两层 ρ/σ 结构）。
// 子上下文的写操作只影响自身层；读操作优先查自身层，未命中回退到父层。
// 父层（ρ）是共享状态，子层（σ）是组件的私有视图——组件的 effect 不会泄漏到共享表。
func (c *AppContext) Isolate() *AppContext {
	goCtx, cancel := context.WithCancel(c)
	return &AppContext{
		parent:              c,
		store:               make(map[string]any),
		interceptors:        make(map[string]func(key string, value any) any),
		disposers:           make([]func(), 0, 4),
		components:          make([]component, 0, 4),
		permanentlyInactive: make([]string, 0, 4),
		ctx:                 goCtx,
		cancel:              cancel,
	}
}

// ── context.Context 接口（使 AppContext 可作为标准上下文传递/取消）──

func (c *AppContext) Deadline() (time.Time, bool) { return c.ctx.Deadline() }
func (c *AppContext) Done() <-chan struct{}       { return c.ctx.Done() }
func (c *AppContext) Err() error                  { return c.ctx.Err() }
func (c *AppContext) Value(key any) any           { return c.ctx.Value(key) }

// Get 读取 key 的值。优先查自身层，未命中回退父层。不存在的 key 返回 nil。
// 对应论文 §3.2 coeffect get：读取操作不触发效果，无副作用。
// 拦截器右偏：自身层拦截器优先，否则使用父层拦截器。
func (c *AppContext) Get(key string) any {
	val, found := c.lookupValue(key)
	if !found {
		return nil
	}
	if fn := c.lookupInterceptor(key); fn != nil {
		return fn(key, val)
	}
	return val
}

// lookupValue 从当前层向上查找值，返回是否存在。
func (c *AppContext) lookupValue(key string) (any, bool) {
	c.mu.RLock()
	v, ok := c.store[key]
	c.mu.RUnlock()
	if ok {
		return v, true
	}
	if c.parent != nil {
		return c.parent.lookupValue(key)
	}
	return nil, false
}

// lookupInterceptor 从当前层向上查找拦截器（自身层优先，右偏）。
func (c *AppContext) lookupInterceptor(key string) func(string, any) any {
	c.mu.RLock()
	fn, ok := c.interceptors[key]
	c.mu.RUnlock()
	if ok {
		return fn
	}
	if c.parent != nil {
		return c.parent.lookupInterceptor(key)
	}
	return nil
}

// Has 判断 key 是否在当前上下文链中可解析（存在）。
func (c *AppContext) Has(key string) bool {
	_, ok := c.lookupValue(key)
	return ok
}

// Set 设置 key 的值。对应论文 §3.3：ctx.set 就是 ctx.effect。
// 在隔离层上调用时只写自身层（σ），不会泄漏到父层（ρ）。
// 返回一个逆操作（undo），使得可以恢复到旧值（revertible effect）。
func (c *AppContext) Set(key string, value any) (undo func()) {
	c.mu.Lock()
	old, had := c.store[key]
	c.store[key] = value
	c.mu.Unlock()

	// 返回逆操作：恢复到旧值（若原不存在则删除）
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if had {
			c.store[key] = old
		} else {
			delete(c.store, key)
		}
	}
}

// Register 依赖感知注册组件（对应论文 §3.2 coeffect specification 与 §3.4 Theorem 70）。
//   - key：组件提供的 key
//   - value：组件的值
//   - deps：组件声明的依赖（它消费的 provider keys）；用于关闭时的卸载排序
//   - dispose：关闭逆操作（可为 nil，表示无资源需释放）
//
// 关闭时保证 consumer 先于其声明的 provider 卸载（Theorem 70 有序性）。
//
// **重复注册同一 key**（审计 C1，2026-11-16）：论文 Σ 的约束是「cannot
// provide twice」。实现保留 last-writer-wins（setup 序列需要覆盖场景），
// 但必须有**显式告警**——静默覆盖正是「假装没问题」的反模式。
func (c *AppContext) Register(key string, value any, deps []Dependency, dispose func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.store[key]; exists {
		log.Printf("AppContext.Register：key %q 被重复注册（覆盖旧值）——论文 Σ 约束是 cannot provide twice，请检查组件图", key)
	}
	c.store[key] = value
	depKeys := make([]string, len(deps))
	for i, d := range deps {
		depKeys[i] = d.Key
	}
	c.components = append(c.components, component{
		key:       key,
		dependsOn: depKeys,
		dispose:   dispose,
	})
}

// Intercept 为指定 key 注册拦截器（对应论文 §3.2 Σinter）。
// 拦截器是右偏的：拦截器返回值覆盖组件提供的值。
// 返回逆操作以移除拦截器；若注册前已有旧拦截器，逆操作会恢复旧拦截器。
func (c *AppContext) Intercept(key string, fn func(key string, value any) any) (undo func()) {
	c.mu.Lock()
	old, had := c.interceptors[key]
	c.interceptors[key] = fn
	c.mu.Unlock()

	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if had {
			c.interceptors[key] = old
		} else {
			delete(c.interceptors, key)
		}
	}
}

// PushDisposer 压入一个逆操作到 LIFO 栈（对应论文 §3.1 twisted composition）。
// 用于无依赖信息的简单逆操作；关闭时按 LIFO 逆序执行。
func (c *AppContext) PushDisposer(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disposers = append(c.disposers, fn)
}

// Close 关闭当前上下文。
//   - 依赖感知组件：按依赖拓扑序执行（consumer 先于 provider，对应 Theorem 70）
//   - 简单逆操作：按 LIFO 逆序执行（对应 Theorem 16）
//
// 若组件间存在依赖环（论文 §6.5），环上组件被标记为「永久失活」：它们不再被卸载
// （不执行 dispose），也不会被静默地按 LIFO 补偿性卸载；Close 返回 CycleError 报告
// 这些组件，供调用方显式处理（拆分环、修改依赖声明等）。环外组件仍按拓扑逆序卸载。
//
// 隔离层只关闭自身层的逆操作，不触碰父层（父层生命周期独立管理）。
//
// 重要：逆操作在**释放锁之后**执行。若持锁回调，任何 dispose 内部再调用
// Get/Set/Has（RWMutex 不可重入）都会死锁；论文的「逆操作独立于上下文状态」
// 也要求执行期不持有中介自身的锁。
func (c *AppContext) Close() error {
	c.mu.Lock()
	components := c.components
	disposers := c.disposers
	order, inactive := c.closeOrderLocked(components)
	// 标记并登记永久失活的组件（论文 §6.5），Close 之后仍可查询。
	c.components = nil
	c.disposers = nil
	var inactiveKeys []string
	if len(inactive) > 0 {
		for _, idx := range inactive {
			components[idx].permanentlyInactive = true
		}
		inactiveKeys = componentKeys(components, inactive)
		c.permanentlyInactive = append(c.permanentlyInactive, inactiveKeys...)
	}
	c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}

	// 依赖感知组件：consumer 先于 provider 卸载（Theorem 70）；环上组件已永久失活，跳过
	for _, idx := range order {
		if fn := components[idx].dispose; fn != nil {
			fn()
		}
	}
	// 无依赖信息的简单逆操作：LIFO（Theorem 16）
	for i := len(disposers) - 1; i >= 0; i-- {
		disposers[i]()
	}

	// 论文 §6.5：依赖环使组件永久失活，须报告而非静默补偿。
	if len(inactiveKeys) > 0 {
		return &CycleError{Components: inactiveKeys}
	}
	return nil
}

// closeOrderLocked 计算依赖感知卸载顺序（基于传入的组件快照，不触碰 c.mu）。
// 若组件 A 声明消费 B（A.dependsOn 含 B.key），则 A 先于 B 卸载（边 A→B）。
// 采用 Kahn 拓扑排序（Theorem 70 的有序性、Theorem 73 的 ≺ 无环假设）。
//
// 论文 §6.5：依赖环使环上组件永久失活——它们的满足谓词（𝜎⊧𝑑）永不可能为真，
// 且这一条件可仅凭依赖声明预测。因此检测到环时**不再**回退 LIFO 补偿性卸载
// （补偿必须针对更粗的等价性重新建立交换性，见 §6.1，此处不成立）：
//   - order：Kahn 已给出的、可安全卸载的环外组件索引（consumer 先于 provider）；
//   - inactive：无法在无环序中定位的组件索引，即被判为永久失活的组件
//     （环成员，以及仍被环成员依赖因而无法安全撤回的 provider）。
func (c *AppContext) closeOrderLocked(components []component) (order []int, inactive []int) {
	n := len(components)
	if n == 0 {
		return nil, nil
	}

	// key -> 组件索引
	keyIdx := make(map[string]int, n)
	for i, comp := range components {
		keyIdx[comp.key] = i
	}

	// 边 A→B：A（consumer）先于 B（provider）卸载
	indeg := make([]int, n)
	adj := make([][]int, n)
	for i, comp := range components {
		for _, dep := range comp.dependsOn {
			if j, ok := keyIdx[dep]; ok && j != i {
				adj[i] = append(adj[i], j)
				indeg[j]++
			}
		}
	}

	// Kahn：入度 0 的节点先处理
	queue := make([]int, 0, n)
	for i := 0; i < n; i++ {
		if indeg[i] == 0 {
			queue = append(queue, i)
		}
	}
	placed := make([]bool, n)
	order = make([]int, 0, n)
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		placed[v] = true
		order = append(order, v)
		for _, w := range adj[v] {
			indeg[w]--
			if indeg[w] == 0 {
				queue = append(queue, w)
			}
		}
	}
	if len(order) != n {
		// 存在依赖环（论文 §6.5）：未进入 order 的组件永久失活，不参与卸载。
		inactive = make([]int, 0, n-len(order))
		for i := 0; i < n; i++ {
			if !placed[i] {
				inactive = append(inactive, i)
			}
		}
	}
	return order, inactive
}

// Dependency 声明一个依赖：key 必须存在。
// 对应论文 §3.2 coeffect specification 的 satisfaction（𝜎 ⊧ 𝑑）。
type Dependency struct {
	Key string
}

// Resolve 检查并解析依赖。若所有依赖的 key 都存在，返回 nil；否则返回缺失的 key。
// 对应论文 §3.2 satisfaction（∀𝑘∈𝑑. 𝑘∈dom(𝜎)）的可判定性。
func (c *AppContext) Resolve(deps []Dependency) error {
	for _, d := range deps {
		if !c.Has(d.Key) {
			return fmt.Errorf("依赖未满足：key %q 不存在", d.Key)
		}
	}
	return nil
}

// IsIndependent 验证两个组件 key 是否独立（对应论文 §3.4 Theorem 47，witnessed key）。
// 独立 ⟺ P_A ∩ S_B = ⌀ 且 P_B ∩ S_A = ⌀，其中 P_X = 组件 X 提供的 key 集合（单 key），
// S_X = X 声明的依赖集合。若一方未注册为组件，仍检查已注册方的依赖声明——
// 消费一个未注册组件的 key 同样破坏独立性（P_B ∩ S_A ≠ ⌀，只是 B 尚未提供）；
// 双方都未注册时回退到 map 键隔离（不同 key 即独立）。
func (c *AppContext) IsIndependent(keyA, keyB string) bool {
	if keyA == keyB {
		return false
	}
	compA, okA := c.lookupComponent(keyA)
	compB, okB := c.lookupComponent(keyB)
	// 声明式检查（逐边）：任一方已注册且声明消费对方的 key 则不独立。
	// 修复（2026-11-16）：原先要求双方都已注册——单方注册、另一方只是
	// 未注册 key 时，注册方的依赖声明被静默忽略（Theorem 47 读取不完整）。
	if okA && contains(compA.dependsOn, keyB) {
		return false
	}
	if okB && contains(compB.dependsOn, keyA) {
		return false
	}
	return true
}

// lookupComponent 按 key 查找已注册组件（未注册返回 false）。
func (c *AppContext) lookupComponent(key string) (component, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, comp := range c.components {
		if comp.key == key {
			return comp, true
		}
	}
	return component{}, false
}

// contains 判断 slice 是否包含目标字符串。
func contains(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

// componentKeys 按注册顺序取出索引集合对应的组件 key（用于报告永久失活）。
func componentKeys(components []component, idxs []int) []string {
	keys := make([]string, 0, len(idxs))
	for _, i := range idxs {
		keys = append(keys, components[i].key)
	}
	return keys
}

// PermanentlyInactive 返回因依赖环被标记为永久失活的组件 key（论文 §6.5）。
// Close 之后仍可查询，便于调用方审计/显式处理（拆分环、修改依赖声明等）。
func (c *AppContext) PermanentlyInactive() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]string(nil), c.permanentlyInactive...)
}

// GetTyped 类型安全读取：返回 key 的值并断言为类型 T（对应论文 §3.3「coeffect at a key」的
// 类型族 𝒱𝑘——编译期类型参数 T，运行时断言 key 的值确为 T）。不匹配时返回 ok=false。
func GetTyped[T any](c *AppContext, key string) (T, bool) {
	v := c.Get(key)
	t, ok := v.(T)
	return t, ok
}
