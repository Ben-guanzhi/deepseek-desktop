package main

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
)

// TestContextSetGet 验证 Context 的 Set/Get 基本读写。
// 对应论文 §3.2 coeffect get/set。
func TestContextSetGet(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	ctx.Set("key1", "value1")
	got := ctx.Get("key1")
	if got != "value1" {
		t.Fatalf("Get('key1') = %v, want 'value1'", got)
	}

	// 不存在的 key 返回 nil
	if ctx.Get("nonexistent") != nil {
		t.Fatalf("Get('nonexistent') should be nil")
	}
}

// TestContextUndo 验证 revertible effects（对应论文 §3.1）。
// Set 返回逆操作，执行后恢复旧值。
func TestContextUndo(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	ctx.Set("key1", "old")
	undo := ctx.Set("key1", "new")
	if ctx.Get("key1") != "new" {
		t.Fatalf("After Set, Get('key1') = %v, want 'new'", ctx.Get("key1"))
	}
	undo() // 恢复旧值
	if ctx.Get("key1") != "old" {
		t.Fatalf("After undo, Get('key1') = %v, want 'old'", ctx.Get("key1"))
	}
}

// TestContextLIFO 验证 twisted composition（对应论文 §3.1 Theorem 16）。
// 多个 Set 的 undo 应按 LIFO（逆序）执行。
func TestContextLIFO(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	ctx.Set("key1", "v0")
	u1 := ctx.Set("key1", "v1")
	u2 := ctx.Set("key1", "v2")

	// LIFO：先撤 v2，再撤 v1
	u2()
	if ctx.Get("key1") != "v1" {
		t.Fatalf("After u2, Get('key1') = %v, want 'v1'", ctx.Get("key1"))
	}
	u1()
	if ctx.Get("key1") != "v0" {
		t.Fatalf("After u1, Get('key1') = %v, want 'v0'", ctx.Get("key1"))
	}
}

// TestContextDependency 验证依赖解析（对应论文 §3.2 satisfaction）。
func TestContextDependency(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	// 未提供依赖时，Resolve 应失败
	if err := ctx.Resolve([]Dependency{{Key: "settings"}}); err == nil {
		t.Fatal("Resolve should fail when dependency not provided")
	}

	// 提供依赖后，Resolve 应成功
	ctx.Set("settings", struct{}{})
	if err := ctx.Resolve([]Dependency{{Key: "settings"}}); err != nil {
		t.Fatalf("Resolve should succeed when dependency provided: %v", err)
	}
}

// TestContextIntercept 验证拦截（对应论文 §3.2 Σinter，右偏）。
// 拦截器覆盖组件提供的值。移除拦截器后恢复原始值。
func TestContextIntercept(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	ctx.Set("settings", "original")
	// 注册拦截器：将值覆盖为 "intercepted"
	undoIntercept := ctx.Intercept("settings", func(key string, value any) any {
		return "intercepted"
	})
	if ctx.Get("settings") != "intercepted" {
		t.Fatalf("With interceptor, Get('settings') = %v, want 'intercepted'", ctx.Get("settings"))
	}
	// 移除拦截器后恢复原始值
	undoIntercept()
	if ctx.Get("settings") != "original" {
		t.Fatalf("After undoIntercept, Get('settings') = %v, want 'original'", ctx.Get("settings"))
	}
}

// TestContextInterceptRestoreOld 验证 undo 能恢复被替换的旧拦截器（右偏链的逆操作）。
func TestContextInterceptRestoreOld(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	ctx.Set("settings", "base")
	// 旧拦截器：值加前缀 "A:"
	oldInter := ctx.Intercept("settings", func(key string, value any) any {
		return "A:" + value.(string)
	})
	if got := ctx.Get("settings"); got != "A:base" {
		t.Fatalf("old interceptor: got %v, want 'A:base'", got)
	}
	// 新拦截器替换旧拦截器：值加前缀 "B:"
	undoNew := ctx.Intercept("settings", func(key string, value any) any {
		return "B:" + value.(string)
	})
	if got := ctx.Get("settings"); got != "B:base" {
		t.Fatalf("new interceptor: got %v, want 'B:base'", got)
	}
	// 移除新拦截器：应恢复旧拦截器（右偏链回退）
	undoNew()
	if got := ctx.Get("settings"); got != "A:base" {
		t.Fatalf("after undoNew: got %v, want 'A:base' (old restored)", got)
	}
	// 移除旧拦截器：恢复原始值
	oldInter()
	if got := ctx.Get("settings"); got != "base" {
		t.Fatalf("after oldInter: got %v, want 'base'", got)
	}
}

// TestContextIsolation 验证隔离层（对应论文 §3.2 Σiso，两层 ρ/σ）。
// 子层写操作只影响自身；读操作先查自身层，未命中回退父层。
func TestContextIsolation(t *testing.T) {
	root := NewAppContext()
	defer root.Close()

	root.Set("shared", "root-value")

	// 创建隔离层（子上下文 σ）
	iso := root.Isolate()
	defer iso.Close()

	// 读操作回退到父层：子层未写 shared，读到父层值
	if got := iso.Get("shared"); got != "root-value" {
		t.Fatalf("iso.Get('shared') = %v, want 'root-value'", got)
	}

	// 子层写操作只影响自身层，不泄漏到父层
	iso.Set("shared", "iso-value")
	if got := iso.Get("shared"); got != "iso-value" {
		t.Fatalf("after iso.Set, iso.Get('shared') = %v, want 'iso-value'", got)
	}
	// 父层不受影响
	if got := root.Get("shared"); got != "root-value" {
		t.Fatalf("after iso.Set, root.Get('shared') = %v, want 'root-value'", got)
	}

	// 子层写入新 key，父层不可见
	iso.Set("private", 42)
	if got := iso.Get("private"); got != 42 {
		t.Fatalf("iso.Get('private') = %v, want 42", got)
	}
	if root.Has("private") {
		t.Fatal("root should not see isolated 'private' key")
	}
}

// TestContextIsolationInterceptor 验证隔离层的拦截器右偏链。
// 子层自身有拦截器时优先于父层；子层无拦截器时回退父层拦截器。
func TestContextIsolationInterceptor(t *testing.T) {
	root := NewAppContext()
	defer root.Close()

	root.Set("model", "deepseek-chat")
	root.Intercept("model", func(key string, value any) any {
		return "parent-override:" + value.(string)
	})

	iso := root.Isolate()
	defer iso.Close()

	// 子层无拦截器：回退到父层拦截器
	if got := iso.Get("model"); got != "parent-override:deepseek-chat" {
		t.Fatalf("iso.Get('model') = %v, want 'parent-override:deepseek-chat'", got)
	}

	// 子层注册自己的拦截器：覆盖父层（右偏，自身层优先）
	iso.Intercept("model", func(key string, value any) any {
		return "iso-override:" + value.(string)
	})
	if got := iso.Get("model"); got != "iso-override:deepseek-chat" {
		t.Fatalf("iso.Get('model') = %v, want 'iso-override:deepseek-chat'", got)
	}
	// 父层仍用其自己的拦截器
	if got := root.Get("model"); got != "parent-override:deepseek-chat" {
		t.Fatalf("root.Get('model') = %v, want 'parent-override:deepseek-chat'", got)
	}
}

// TestContextHasAndResolve 验证 Has 与 Resolve 在隔离链上的依赖解析。
func TestContextHasAndResolve(t *testing.T) {
	root := NewAppContext()
	defer root.Close()

	root.Set("settings", struct{}{})
	iso := root.Isolate()
	defer iso.Close()

	// 子层可解析父层依赖（satisfaction：∀𝑘∈𝑑. 𝑘∈dom(𝜎)）
	if err := iso.Resolve([]Dependency{{Key: "settings"}}); err != nil {
		t.Fatalf("iso.Resolve should succeed via parent: %v", err)
	}
	if !iso.Has("settings") {
		t.Fatal("iso.Has('settings') should be true via parent")
	}
	// 不存在的依赖应失败
	if err := iso.Resolve([]Dependency{{Key: "missing"}}); err == nil {
		t.Fatal("iso.Resolve should fail for missing dependency")
	}
}

// TestContextIndependence 验证独立 key（对应论文 §3.4 Theorem 47）。
func TestContextIndependence(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	if !ctx.IsIndependent("settings", "sessions") {
		t.Fatal("settings and sessions should be independent")
	}
	if ctx.IsIndependent("settings", "settings") {
		t.Fatal("same key should not be independent")
	}
}

// TestContextLIFOClose 验证 Close 按 LIFO 逆序执行逆操作（对应论文 §3.1 Theorem 16）。
func TestContextLIFOClose(t *testing.T) {
	ctx := NewAppContext()
	// 压入逆操作
	var order []string
	ctx.PushDisposer(func() { order = append(order, "A") })
	ctx.PushDisposer(func() { order = append(order, "B") })
	ctx.PushDisposer(func() { order = append(order, "C") })
	ctx.Close()
	// LIFO：C, B, A
	if len(order) != 3 || order[0] != "C" || order[1] != "B" || order[2] != "A" {
		t.Fatalf("Close order = %v, want [C B A]", order)
	}
}

// TestContextObservationalEquivalence 验证观测等价（对应论文 §3.3 Def 31）。
// 两个状态等价 = 对每个 key 的读操作产生相同结果。
func TestContextObservationalEquivalence(t *testing.T) {
	ctx1 := NewAppContext()
	defer ctx1.Close()
	ctx2 := NewAppContext()
	defer ctx2.Close()

	// 两个 context 内容相同 => 观测等价
	ctx1.Set("a", 1)
	ctx1.Set("b", "x")
	ctx2.Set("a", 1)
	ctx2.Set("b", "x")

	// 验证对每个 key 的读操作结果一致
	if ctx1.Get("a") != ctx2.Get("a") {
		t.Fatal("observational equivalence violated for key 'a'")
	}
	if ctx1.Get("b") != ctx2.Get("b") {
		t.Fatal("observational equivalence violated for key 'b'")
	}
}

// TestContextRegisterCloseOrder 验证依赖感知关闭顺序（对应论文 §3.4 Theorem 70 有序性）。
// 若 A 声明消费 B（A 是 consumer），则 A 先于 B 卸载；provider 严格晚于 consumer。
func TestContextRegisterCloseOrder(t *testing.T) {
	ctx := NewAppContext()
	var order []string
	// 链：A(provider) ← B(consumer of A) ← C(consumer of B)
	ctx.Register("A", 1, nil, func() { order = append(order, "A") })
	ctx.Register("B", 2, []Dependency{{Key: "A"}}, func() { order = append(order, "B") })
	ctx.Register("C", 3, []Dependency{{Key: "B"}}, func() { order = append(order, "C") })
	ctx.Close()
	// 期望：C（最上 consumer）→ B → A（最底 provider）
	want := []string{"C", "B", "A"}
	if len(order) != 3 || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] {
		t.Fatalf("close order = %v, want %v", order, want)
	}
}

// TestContextRegisterDiamondOrder 验证菱形依赖的关闭顺序（Theorem 70）。
// D 依赖 B、C，B、C 均依赖 A：D 最先，B/C 次之，A（根 provider）最后。
func TestContextRegisterDiamondOrder(t *testing.T) {
	ctx := NewAppContext()
	var order []string
	ctx.Register("A", 1, nil, func() { order = append(order, "A") })
	ctx.Register("B", 2, []Dependency{{Key: "A"}}, func() { order = append(order, "B") })
	ctx.Register("C", 3, []Dependency{{Key: "A"}}, func() { order = append(order, "C") })
	ctx.Register("D", 4, []Dependency{{Key: "B"}, {Key: "C"}}, func() { order = append(order, "D") })
	ctx.Close()
	if len(order) != 4 {
		t.Fatalf("close order len = %d, want 4: %v", len(order), order)
	}
	// D 最先卸载（最上 consumer）
	if order[0] != "D" {
		t.Fatalf("order[0] = %q, want 'D'", order[0])
	}
	// A（根 provider）最后卸载
	if order[3] != "A" {
		t.Fatalf("order[3] = %q, want 'A'", order[3])
	}
	// B、C 在 A 之前
	posA := -1
	for i, k := range order {
		if k == "A" {
			posA = i
		}
	}
	for _, k := range []string{"B", "C"} {
		for i, v := range order {
			if v == k && i > posA {
				t.Fatalf("%q should unload before 'A'", k)
			}
		}
	}
}

// TestContextStartupRollback 验证启动失败自动回滚（revertible effects）。
// 已注册组件的逆操作全部执行，且重复 Close 安全（幂等）。
func TestContextStartupRollback(t *testing.T) {
	ctx := NewAppContext()
	var closed []string
	ctx.Register("X", 1, nil, func() { closed = append(closed, "X") })
	ctx.Register("Y", 2, nil, func() { closed = append(closed, "Y") })

	// 模拟 setup 中途失败：ctx.Close() 回滚所有已注册的逆操作
	ctx.Close()
	if len(closed) != 2 || closed[0] != "X" || closed[1] != "Y" {
		t.Fatalf("rollback order = %v, want [X Y]", closed)
	}
	// 回滚后重复 Close 应安全（无 panic、无重复执行）
	ctx.Close()
	if len(closed) != 2 {
		t.Fatalf("Close is not idempotent: closed=%v", closed)
	}
}

// TestContextRecoveryExactness 验证恢复精确性（对应论文 §3.4 Theorem 68）。
// 每个逆操作恰好撤销其自身贡献，不重复、不遗漏。
func TestContextRecoveryExactness(t *testing.T) {
	ctx := NewAppContext()
	// 共享状态：每个组件的"贡献"是 map 中的一个 key
	contrib := map[string]int{"alpha": 1, "beta": 2, "gamma": 3}
	ctx.Register("alpha", 1, nil, func() { delete(contrib, "alpha") })
	ctx.Register("beta", 2, nil, func() { delete(contrib, "beta") })
	ctx.Register("gamma", 3, nil, func() { delete(contrib, "gamma") })
	ctx.Close()
	if len(contrib) != 0 {
		t.Fatalf("recovery not exact: leftover contributions %v", contrib)
	}
}

// TestContextConfluence 验证合流性（对应论文 §3.4 Theorem 80）。
// 不同注册顺序但依赖结构相同，关闭后到达同一静默状态（唯一正规形）。
func TestContextConfluence(t *testing.T) {
	run := func(register func(*AppContext, *[]string)) []string {
		ctx := NewAppContext()
		var order []string
		register(ctx, &order)
		ctx.Close()
		return order
	}
	// 注册顺序 1：A, B, C（链式，provider 先注册）
	o1 := run(func(ctx *AppContext, order *[]string) {
		ctx.Register("A", 1, nil, func() { *order = append(*order, "A") })
		ctx.Register("B", 2, []Dependency{{Key: "A"}}, func() { *order = append(*order, "B") })
		ctx.Register("C", 3, []Dependency{{Key: "B"}}, func() { *order = append(*order, "C") })
	})
	// 注册顺序 2：C, B, A（consumer 先注册，依赖结构相同）
	o2 := run(func(ctx *AppContext, order *[]string) {
		ctx.Register("C", 3, []Dependency{{Key: "B"}}, func() { *order = append(*order, "C") })
		ctx.Register("B", 2, []Dependency{{Key: "A"}}, func() { *order = append(*order, "B") })
		ctx.Register("A", 1, nil, func() { *order = append(*order, "A") })
	})
	// 合流：两种历史到达同一静默状态（唯一正规形）
	if len(o1) != 3 || len(o2) != 3 {
		t.Fatalf("confluence violated: o1=%v o2=%v", o1, o2)
	}
	for i := range o1 {
		if o1[i] != o2[i] {
			t.Fatalf("confluence violated: o1=%v o2=%v", o1, o2)
		}
	}
	// 且该正规形符合有序性：consumer 先于 provider
	want := []string{"C", "B", "A"}
	for i := range o1 {
		if o1[i] != want[i] {
			t.Fatalf("normal form = %v, want %v", o1, want)
		}
	}
}

// TestContextDependencyCyclePermanentlyInactive 验证依赖环的处理（论文 §6.5）。
// 依赖环使环上组件永久失活：Close 不得静默地按 LIFO 卸载它们（不执行 dispose），
// 而是返回 CycleError 报告，并在 PermanentlyInactive 中标记。
func TestContextDependencyCyclePermanentlyInactive(t *testing.T) {
	ctx := NewAppContext()
	var closed []string
	// A 与 B 互相依赖（环）；各自记录 dispose 是否被调用。
	ctx.Register("A", 1, []Dependency{{Key: "B"}}, func() { closed = append(closed, "A") })
	ctx.Register("B", 2, []Dependency{{Key: "A"}}, func() { closed = append(closed, "B") })

	err := ctx.Close()

	// 环上组件被永久失活：dispose 不得执行（不得静默回退 LIFO）。
	if len(closed) != 0 {
		t.Fatalf("环上组件不应被卸载，实际卸载顺序 = %v", closed)
	}

	// 必须报告依赖环，而不是静默吞掉。
	var cyc *CycleError
	if !errors.As(err, &cyc) {
		t.Fatalf("Close 应返回 *CycleError，实际 = %v", err)
	}
	got := map[string]bool{}
	for _, k := range cyc.Components {
		got[k] = true
	}
	if !got["A"] || !got["B"] {
		t.Fatalf("CycleError 应报告环上组件 A 与 B，实际 = %v", cyc.Components)
	}

	// 状态已标记为永久失活，Close 之后仍可查询。
	inactive := ctx.PermanentlyInactive()
	if len(inactive) != 2 || !contains(inactive, "A") || !contains(inactive, "B") {
		t.Fatalf("PermanentlyInactive = %v, want [A B]", inactive)
	}
}

// TestContextDependencyCycleOutsideUnloaded 验证环外组件仍按拓扑逆序卸载（论文 §6.5）。
// A↔B 成环；C 消费 A（环上 provider），D 独立。C、D 不属环，应正常卸载。
func TestContextDependencyCycleOutsideUnloaded(t *testing.T) {
	ctx := NewAppContext()
	var order []string
	ctx.Register("A", 1, []Dependency{{Key: "B"}}, func() { order = append(order, "A") })
	ctx.Register("B", 2, []Dependency{{Key: "A"}}, func() { order = append(order, "B") })
	ctx.Register("C", 3, []Dependency{{Key: "A"}}, func() { order = append(order, "C") })
	ctx.Register("D", 4, nil, func() { order = append(order, "D") })

	var cyc *CycleError
	if err := ctx.Close(); !errors.As(err, &cyc) {
		t.Fatalf("Close 应报告依赖环，实际 = %v", err)
	}
	// 环上组件 A、B 永久失活（不卸载）；环外组件 C、D 卸载。
	if len(order) != 2 || order[0] != "C" || order[1] != "D" {
		t.Fatalf("环外组件卸载顺序 = %v, want [C D]", order)
	}
	// 报告中只含 A、B（环成员）。
	if len(cyc.Components) != 2 || !contains(cyc.Components, "A") || !contains(cyc.Components, "B") {
		t.Fatalf("CycleError 应只报告环上组件 A、B，实际 = %v", cyc.Components)
	}
}

// TestContextIndependencePermutation 验证成对独立效应可在任意置换下恢复（对应论文 Theorem 43）。
// 组件互相独立（无依赖边）时，无论以何种注册（撤销）顺序关闭，
// 每个组件恰好撤销一次，最终到达同一静默状态。
func TestContextIndependencePermutation(t *testing.T) {
	keys := []string{"A", "B", "C"}
	// 全部 6 种置换
	perms := [][]int{
		{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0},
	}
	for _, perm := range perms {
		ctx := NewAppContext()
		state := map[string]int{"A": 1, "B": 2, "C": 3}
		for _, idx := range perm {
			k := keys[idx]
			ctx.Register(k, idx, nil, func() { state[k] = 0 })
		}
		ctx.Close()
		// 每个槽位恰好恢复（任意置换下均可）
		if state["A"] != 0 || state["B"] != 0 || state["C"] != 0 {
			t.Fatalf("perm %v: not fully reverted: %v", perm, state)
		}
	}
}

// TestContextDistinctKeysIndependent 验证不同 key 上的操作自动独立（对应论文 Theorem 45）。
// 在 key A 上的 Set/Intercept 不影响 key B 的读取。
func TestContextDistinctKeysIndependent(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	ctx.Set("a", 1)
	ctx.Set("b", 2)

	// 修改 a 不影响 b
	ctx.Set("a", 100)
	if ctx.Get("b") != 2 {
		t.Fatal("Set at key 'a' affected key 'b'")
	}

	// 在 a 上注册拦截器，不影响 b 的读取
	undoInter := ctx.Intercept("a", func(key string, val any) any { return "overridden" })
	if ctx.Get("a") != "overridden" {
		t.Fatal("interceptor at 'a' not applied")
	}
	if ctx.Get("b") != 2 {
		t.Fatal("interceptor at 'a' affected key 'b'")
	}
	undoInter()
	if ctx.Get("b") != 2 {
		t.Fatal("undo interceptor at 'a' affected key 'b'")
	}
}

// TestContextProgress 验证 Progress（对应论文 Theorem 73）：Close 必终止、无死锁，
// 到达静默状态；重复 Close 幂等。
func TestContextProgress(t *testing.T) {
	ctx := NewAppContext()
	const n = 2000
	var ran int32
	for i := 0; i < n; i++ {
		idx := i
		ctx.Register(fmt.Sprintf("k%d", idx), idx, nil, func() { atomic.AddInt32(&ran, 1) })
	}
	// 应终止（无死锁）且所有逆操作执行
	ctx.Close()
	if int(ran) != n {
		t.Fatalf("progress: ran %d/%d disposers", ran, n)
	}
	// 静默：重复 Close 无操作、不重复执行
	ctx.Close()
	if int(ran) != n {
		t.Fatalf("Close not idempotent: ran %d", ran)
	}
}

// TestContextGetTyped 验证类型安全读取（对应论文 §3.3 类型族 𝒱𝑘）。
// 编译期类型参数 T + 运行时断言；类型不匹配返回 ok=false。
func TestContextGetTyped(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	ctx.Set("model", "deepseek-chat")
	ctx.Set("count", 42)
	ctx.Set("enabled", true)

	// 类型匹配：成功
	if s, ok := GetTyped[string](ctx, "model"); !ok || s != "deepseek-chat" {
		t.Fatalf("GetTyped[string]('model') = %q, %v; want 'deepseek-chat', true", s, ok)
	}
	if n, ok := GetTyped[int](ctx, "count"); !ok || n != 42 {
		t.Fatalf("GetTyped[int]('count') = %d, %v; want 42, true", n, ok)
	}

	// 类型不匹配：ok=false
	if _, ok := GetTyped[int](ctx, "model"); ok {
		t.Fatal("GetTyped[int]('model') should be ok=false (type mismatch)")
	}
	// key 不存在：ok=false
	if _, ok := GetTyped[string](ctx, "missing"); ok {
		t.Fatal("GetTyped('missing') should be ok=false")
	}
}

// TestContextDeclarationIndependence 验证声明式独立性（对应论文 §3.4 Theorem 47 witnessed key）。
// 独立 ⟺ P_A ∩ S_B = ⌀ 且 P_B ∩ S_A = ⌀，由组件声明的提供/消费集合计算。
func TestContextDeclarationIndependence(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	// A 提供 key "A"，消费 "B"；B 提供 key "B"，无依赖
	ctx.Register("A", 1, []Dependency{{Key: "B"}}, nil)
	ctx.Register("B", 2, nil, nil)

	// A 消费 B ⟹ P_B ∩ S_A = {B} ≠ ⌀ ⟹ 不独立
	if ctx.IsIndependent("A", "B") {
		t.Fatal("A depends on B, should NOT be independent (P_B ∩ S_A = {B})")
	}

	// C 提供 "C"，无依赖；与 A 无交叉 ⟹ 独立
	ctx.Register("C", 3, nil, nil)
	if !ctx.IsIndependent("A", "C") {
		t.Fatal("A and C should be independent (P_A∩S_C=⌀, P_C∩S_A=⌀)")
	}
	if !ctx.IsIndependent("B", "C") {
		t.Fatal("B and C should be independent")
	}

	// 未注册 key：回退 map 键隔离
	if !ctx.IsIndependent("A", "unknown") {
		t.Fatal("unregistered key should fall back to key-isolation (independent)")
	}
	// 同 key：不独立
	if ctx.IsIndependent("A", "A") {
		t.Fatal("same key should not be independent")
	}
}

// TestContextIndependentConsidersUnregisteredDep（审计 B8，2026-11-16）：
// IsIndependent 的逐边检查——A 已注册且声明消费 "B"，但 B 尚未注册为组件时，
// 独立性判定不得静默忽略 A 的依赖声明（修复前要求双方都已注册才检查）。
func TestContextIndependentConsidersUnregisteredDep(t *testing.T) {
	ctx := NewAppContext()
	defer ctx.Close()

	// A 提供 key "A"，消费 "B"；B 只是一个未注册的 key
	ctx.Register("A", 1, []Dependency{{Key: "B"}}, nil)

	// A 声明消费 "B"（即使 B 尚无组件）⟹ P_B ∩ S_A = {B} ≠ ⌀ ⟹ 不独立
	if ctx.IsIndependent("A", "B") {
		t.Fatal("A declares a dependency on key B — must NOT be independent even though B is unregistered")
	}
	// 与既不相干也未注册的 key 仍独立
	if !ctx.IsIndependent("A", "unrelated") {
		t.Fatal("A vs unrelated unregistered key should be independent")
	}
}
